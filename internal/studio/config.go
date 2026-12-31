// Package studio is the worker on the Mac Studio (or a Linux box): it runs
// Claude Code on an isolated copy of one allowed project and summarizes text
// with a local model. Everything that decides what may be touched comes from the
// local configuration file, never from the task.
package studio

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
)

const (
	SandboxAuto = "auto" // macOS sandbox-exec, required
	SandboxNone = "none" // explicit opt-out, the only choice on Linux

	maxDiffLimit     = domain.MaxProposalBytes / 2
	defaultDiffLimit = 256 << 10
)

// Duration reads "90s" or "10m" from JSON.
type Duration time.Duration

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return errors.New(i18n.T(`doba musí být řetězec, například "10m"`))
	}
	v, err := time.ParseDuration(s)
	if err != nil || v <= 0 {
		return fmt.Errorf(i18n.T("neplatná doba %q"), s)
	}
	*d = Duration(v)
	return nil
}

type Config struct {
	HubURL       string             `json:"hub_url"`
	Nodes        []NodeConfig       `json:"nodes"`
	Claude       ClaudeConfig       `json:"claude"`
	Projects     map[string]Project `json:"projects"`
	Inference    InferenceConfig    `json:"inference"`
	Sandbox      string             `json:"sandbox"`
	WorkDir      string             `json:"work_dir"`
	MaxDiffBytes int                `json:"max_diff_bytes"`

	path string
}

// NodeConfig is one registered node. Code and local text processing have
// different engines, so they are different nodes with their own tokens.
type NodeConfig struct {
	TokenFile string        `json:"token_file"`
	Engine    domain.Engine `json:"engine"`
	Handlers  []string      `json:"handlers"`
}

type ClaudeConfig struct {
	Path         string   `json:"path"`
	Model        string   `json:"model"`
	MaxTurns     int      `json:"max_turns"`
	MaxBudgetUSD float64  `json:"max_budget_usd"`
	Timeout      Duration `json:"timeout"`
	// Exactly one way to sign in. With a token or key file the CLI gets an empty
	// temporary HOME; use_login shares the HOME of the service account.
	OAuthTokenFile string `json:"oauth_token_file"`
	APIKeyFile     string `json:"api_key_file"`
	UseLogin       bool   `json:"use_login"`
}

type Project struct {
	Repo        string            `json:"repo"` // absolute path of a local git repository
	Ref         string            `json:"ref"`
	TestCommand []string          `json:"test_command"`
	TestTimeout Duration          `json:"test_timeout"`
	Env         map[string]string `json:"env"`
	// ReadPaths are directories under the home directory that tests may read,
	// for example a toolchain or a module cache.
	ReadPaths []string `json:"read_paths"`
}

type InferenceConfig struct {
	BaseURL    string   `json:"base_url"` // OpenAI compatible, ending with /v1
	Model      string   `json:"model"`
	Timeout    Duration `json:"timeout"`
	APIKeyFile string   `json:"api_key_file"`
}

func (c *Config) has(handler string) bool {
	return slices.ContainsFunc(c.Nodes, func(n NodeConfig) bool { return slices.Contains(n.Handlers, handler) })
}

// LoadConfig reads and validates the JSON file. Relative secret file paths are
// relative to the directory of the configuration.
func LoadConfig(path string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf(i18n.T("konfigurace: %w"), err)
	}
	defer f.Close()
	var c Config
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf(i18n.T("konfigurace: %w"), err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New(i18n.T("konfigurace: za objektem je další obsah"))
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	c.path = abs
	if err := c.normalize(); err != nil {
		return nil, fmt.Errorf(i18n.T("konfigurace: %w"), err)
	}
	return &c, nil
}

func (c *Config) normalize() error {
	dir := filepath.Dir(c.path)
	abs := func(p *string) {
		if *p != "" && !filepath.IsAbs(*p) {
			*p = filepath.Join(dir, *p)
		}
	}
	def := func(d *Duration, v time.Duration) {
		if *d == 0 {
			*d = Duration(v)
		}
	}
	if c.HubURL == "" {
		return errors.New(i18n.T("chybí hub_url"))
	}
	if len(c.Nodes) == 0 {
		return errors.New(i18n.T("chybí nodes"))
	}
	seen := map[string]bool{}
	for i := range c.Nodes {
		n := &c.Nodes[i]
		abs(&n.TokenFile)
		if n.TokenFile == "" || len(n.Handlers) == 0 {
			return errors.New(i18n.T("každý uzel potřebuje token_file a handlers"))
		}
		if n.Engine != domain.EngineLocal && n.Engine != domain.EngineCloud {
			return errors.New(i18n.T("engine musí být local nebo cloud"))
		}
		for _, h := range n.Handlers {
			if seen[h] {
				return fmt.Errorf(i18n.T("obsluha %q je uvedena dvakrát"), h)
			}
			seen[h] = true
			switch h {
			case domain.TaskCodePropose:
				// Claude Code sends the content to a cloud model.
				if n.Engine != domain.EngineCloud {
					return errors.New(i18n.T("code.propose_change posílá obsah do cloudu, uzel musí mít engine cloud"))
				}
			case domain.TaskTextSummarize:
			default:
				return fmt.Errorf(i18n.T("neznámá obsluha %q"), h)
			}
		}
	}
	switch c.Sandbox {
	case "":
		c.Sandbox = SandboxAuto
	case SandboxAuto, SandboxNone:
	default:
		return errors.New(i18n.T("sandbox musí být auto nebo none"))
	}
	if c.MaxDiffBytes == 0 {
		c.MaxDiffBytes = defaultDiffLimit
	}
	if c.MaxDiffBytes < 0 || c.MaxDiffBytes > maxDiffLimit {
		return fmt.Errorf(i18n.T("max_diff_bytes musí být nejvýše %d"), maxDiffLimit)
	}
	if c.WorkDir == "" {
		c.WorkDir = filepath.Join(os.TempDir(), fmt.Sprintf("familyhub-studio-%d", os.Getuid()))
	}
	abs(&c.WorkDir)

	if seen[domain.TaskCodePropose] {
		if c.Sandbox == SandboxAuto && runtime.GOOS != "darwin" {
			return errors.New(i18n.T(`mimo macOS není sandbox testů; spusťte worker v izolovaném účtu nebo kontejneru a nastavte "sandbox": "none"`))
		}
		cl := &c.Claude
		if !filepath.IsAbs(cl.Path) {
			return errors.New(i18n.T("claude.path musí být absolutní cesta"))
		}
		abs(&cl.OAuthTokenFile)
		abs(&cl.APIKeyFile)
		ways := 0
		for _, set := range []bool{cl.OAuthTokenFile != "", cl.APIKeyFile != "", cl.UseLogin} {
			if set {
				ways++
			}
		}
		if ways != 1 {
			return errors.New(i18n.T("claude: nastavte právě jedno z oauth_token_file, api_key_file, use_login"))
		}
		if cl.MaxTurns <= 0 {
			cl.MaxTurns = 30
		}
		if cl.MaxBudgetUSD <= 0 {
			cl.MaxBudgetUSD = 2
		}
		def(&cl.Timeout, 20*time.Minute)
		if len(c.Projects) == 0 {
			return errors.New(i18n.T("chybí projects"))
		}
		for alias, p := range c.Projects {
			if !filepath.IsAbs(p.Repo) {
				return fmt.Errorf(i18n.T("projekt %s: repo musí být absolutní cesta"), alias)
			}
			if p.Ref == "" || strings.HasPrefix(p.Ref, "-") {
				return fmt.Errorf(i18n.T("projekt %s: chybí nebo neplatný ref"), alias)
			}
			if len(p.TestCommand) == 0 || p.TestCommand[0] == "" {
				return fmt.Errorf(i18n.T("projekt %s: chybí test_command"), alias)
			}
			for _, rp := range p.ReadPaths {
				if !filepath.IsAbs(rp) {
					return fmt.Errorf(i18n.T("projekt %s: read_paths musí být absolutní"), alias)
				}
			}
			def(&p.TestTimeout, 10*time.Minute)
			c.Projects[alias] = p
		}
	}

	if seen[domain.TaskTextSummarize] {
		in := &c.Inference
		u, err := url.Parse(in.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" {
			return errors.New(i18n.T("inference.base_url musí být http(s) adresa"))
		}
		if in.Model == "" {
			return errors.New(i18n.T("chybí inference.model"))
		}
		in.BaseURL = strings.TrimRight(in.BaseURL, "/")
		abs(&in.APIKeyFile)
		def(&in.Timeout, 5*time.Minute)
	}
	return nil
}

// readSecret refuses files other users can read. The content is never logged.
func readSecret(path string) (string, error) {
	st, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf(i18n.T("soubor s tajemstvím: %w"), err)
	}
	if st.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf(i18n.T("soubor %s smí číst jen vlastník (chmod 600)"), path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf(i18n.T("soubor s tajemstvím: %w"), err)
	}
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return "", fmt.Errorf(i18n.T("soubor %s je prázdný"), path)
	}
	return s, nil
}
