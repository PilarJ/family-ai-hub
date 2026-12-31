package apps

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"familyhub/internal/egress"
	"familyhub/internal/i18n"
)

// Base images of packaged apps, pinned by digest.
const (
	NodeImage   = "node:24-alpine@sha256:deb5d6677935319519001805859a80efb24b45a7e9e291f574809f3b938eba6f"
	PythonImage = "python:3.14-alpine@sha256:9d944bbbe74e157fd2489f44c5217fdf29c5edde90a11f1a99626570ae0ce193"
)

const (
	appUser    = "65532:65532"
	bridgeDir  = "/hub-bridge"
	bridgeHubd = bridgeDir + "/hubd"
)

// Registries an install step may reach, and nothing else.
var registries = map[string][]string{
	KindNPM:  {"registry.npmjs.org:443"},
	KindPyPI: {"pypi.org:443", "files.pythonhosted.org:443"},
}

// Secrets are handed to the helper in a file of their own, once per install.
type Secrets struct {
	Env        map[string]string `json:"env,omitempty"`
	BridgeKey  string            `json:"bridge_key,omitempty"` // the gateway presents it
	ProxyKey   string            `json:"proxy_key,omitempty"`  // of the egress proxy
	InstallKey string            `json:"install_key,omitempty"`
}

// ImageConfig is what "docker image inspect" says about the pinned image. It is
// untrusted: only the fields below are read.
type ImageConfig struct {
	ID          string   `json:"Id"`
	RepoDigests []string `json:"RepoDigests"`
	Config      ImageRuntime
}

// ImageRuntime is how the image starts.
type ImageRuntime struct {
	Entrypoint []string
	Cmd        []string
	User       string
	Volumes    map[string]struct{}
}

// Pinned is the exact image that runs: by the digest of the registry, under the
// name asked for, or by the id the owner allowed.
func (c *ImageConfig) Pinned(reference string) (string, error) {
	if imageID.MatchString(reference) {
		return reference, nil
	}
	if strings.Contains(reference, "@") && imagePattern.MatchString(reference) {
		return reference, nil
	}
	repo := reference
	if i := strings.LastIndexByte(repo, ':'); i > strings.LastIndexByte(repo, '/') {
		repo = repo[:i]
	}
	// Docker names the images of its own registry without it.
	for _, prefix := range []string{"docker.io/", "index.docker.io/"} {
		if rest, found := strings.CutPrefix(repo, prefix); found {
			repo = strings.TrimPrefix(rest, "library/")
		}
	}
	for _, d := range c.RepoDigests {
		if strings.HasPrefix(d, repo+"@sha256:") && imagePattern.MatchString(d) {
			return d, nil
		}
	}
	return "", errors.New(i18n.T("u obrazu nelze zjistit otisk"))
}

// RenderInput is everything a project is made of.
type RenderInput struct {
	Env        string // environment of the Hub, part of every name
	ID         string // of the app's server: its identity
	Revision   int
	Definition Definition
	HubImage   string
	Egress     string       // host:port of the egress proxy on the app's network
	Secrets    Secrets      // values of this app
	Image      *ImageConfig // for image and http
}

// Project is the name of the Compose project and its network.
func Project(env, slug string) string { return "familyhub-" + env + "-app-" + slug }

// Volume names a volume of one app. It holds part of the identity: a later app
// of the same name does not inherit the data.
func VolumeName(env, slug, id, suffix string) string {
	return Project(env, slug) + "-" + id[:8] + "-" + suffix
}

// Labels on everything of an app. The helper finds by them what really runs.
const (
	LabelEnv  = "cz.familyhub.env"
	LabelApp  = "cz.familyhub.app"
	LabelSpec = "cz.familyhub.spec"
	LabelSlug = "cz.familyhub.slug"
)

// renderVersion changes when containers have to be made anew after an update of
// the Hub.
const renderVersion = 1

// Spec identifies exactly what should run.
func Spec(w Wanted) string {
	raw, _ := json.Marshal([]any{renderVersion, w.ID, w.Revision, w.Definition})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

var userPattern = regexp.MustCompile(`^([0-9]{1,10})(:([0-9]{1,10}))?$`)

// numericUser rebuilds the user of an image from its numbers; root is refused.
// Without a group Docker would use group 0.
func numericUser(user string) (string, error) {
	bad := errors.New(i18n.T("obraz neurčuje číselného uživatele a skupinu jiné než root"))
	m := userPattern.FindStringSubmatch(user)
	if m == nil {
		return "", bad
	}
	group := m[3]
	if group == "" {
		group = m[1]
	}
	uid, err := strconv.ParseUint(m[1], 10, 32)
	gid, err2 := strconv.ParseUint(group, 10, 32)
	if err != nil || err2 != nil || uid == 0 || gid == 0 || uid >= math.MaxUint32 || gid >= math.MaxUint32 {
		return "", bad
	}
	return strconv.FormatUint(uid, 10) + ":" + strconv.FormatUint(gid, 10), nil
}

// words takes over a command line of an image.
func words(list []string) ([]string, error) {
	if len(list) > 64 {
		return nil, errors.New(i18n.T("příkaz obrazu je příliš dlouhý"))
	}
	for _, w := range list {
		if len(w) > 4096 || !plain(w) {
			return nil, errors.New(i18n.T("příkaz obrazu obsahuje nepovolené znaky"))
		}
	}
	return slices.Clone(list), nil
}

type composeService struct {
	Image       string            `json:"image"`
	PullPolicy  string            `json:"pull_policy,omitempty"`
	Profiles    []string          `json:"profiles,omitempty"`
	User        string            `json:"user"`
	ReadOnly    bool              `json:"read_only"`
	Init        bool              `json:"init"`
	CapDrop     []string          `json:"cap_drop"`
	SecurityOpt []string          `json:"security_opt"`
	PidsLimit   int               `json:"pids_limit"`
	MemLimit    string            `json:"mem_limit"`
	MemswapMax  string            `json:"memswap_limit"`
	CPUs        string            `json:"cpus"`
	Restart     string            `json:"restart"`
	Tmpfs       []string          `json:"tmpfs"`
	Logging     map[string]any    `json:"logging"`
	Networks    map[string]any    `json:"networks"`
	Volumes     []string          `json:"volumes"`
	Labels      map[string]string `json:"labels"`
	Environment map[string]string `json:"environment"`
	WorkingDir  string            `json:"working_dir,omitempty"`
	Entrypoint  []string          `json:"entrypoint,omitempty"`
	Command     []string          `json:"command,omitempty"`
}

func proxyEnv(env map[string]string, user, key, proxy, alias string) {
	url := "http://" + user + ":" + key + "@" + proxy
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		env[name] = url
	}
	env["NO_PROXY"], env["no_proxy"] = "localhost,"+alias, "localhost,"+alias
}

// escape doubles "$" in every value: Compose would replace variables in it.
func escape(values []string) []string {
	out := slices.Clone(values)
	for i := range out {
		out[i] = strings.ReplaceAll(out[i], "$", "$$")
	}
	return out
}

func container(image, memory, cpus string, tmp string) composeService {
	env := map[string]string{"HOME": "/tmp"}
	if i18n.English {
		env["HUB_LANG"] = "en" // the hubd of the bridge runs in this container
	}
	return composeService{Image: image, User: appUser, ReadOnly: true, Init: true,
		CapDrop: []string{"ALL"}, SecurityOpt: []string{"no-new-privileges:true"}, PidsLimit: 128,
		MemLimit: memory, MemswapMax: memory, CPUs: cpus, Restart: "unless-stopped", Tmpfs: []string{tmp},
		Logging:     map[string]any{"driver": "json-file", "options": map[string]string{"max-size": "5m", "max-file": "2"}},
		Environment: env}
}

// Render returns the Compose file of one app, as JSON (which Compose reads as
// YAML). It holds the app's secrets: keep it private.
func Render(in RenderInput) ([]byte, error) {
	d := in.Definition
	if err := d.Check(); err != nil {
		return nil, err
	}
	if !envName.MatchString(in.Env) || in.HubImage == "" || !idPattern.MatchString(in.ID) {
		return nil, errors.New(i18n.T("chybí jméno prostředí, identita aplikace nebo obraz Hubu"))
	}
	image, entry := "", slices.Clone(d.Command)
	args := slices.Clone(d.Args)
	switch d.Kind {
	case KindImage, KindHTTP:
		if in.Image == nil {
			return nil, errors.New(i18n.T("chybí popis obrazu"))
		}
		var err error
		if _, err = in.Image.Pinned(d.Reference); err != nil {
			return nil, err
		}
		// The very image that was inspected, no name that could move.
		if image = in.Image.ID; !imageID.MatchString(image) {
			return nil, errors.New(i18n.T("obraz nemá platný otisk"))
		}
		// Docker would give any other declared volume an anonymous one: without
		// a limit, outside backups, left behind.
		for path := range in.Image.Config.Volumes {
			if path != "/data" {
				return nil, fmt.Errorf(i18n.T("obraz vyžaduje vlastní svazek %q; místní aplikace smí ukládat jen do /data"), path)
			}
		}
	case KindNPM:
		image = NodeImage
	case KindPyPI:
		image = PythonImage
	}
	app := container(image, d.Memory, d.CPUs, "/tmp:size=64m,noexec,nosuid,nodev,mode=1777")
	if d.Kind == KindImage || d.Kind == KindHTTP {
		// What the helper has not pulled, Compose must not: it would use the
		// owner's sign-in at the registry.
		app.PullPolicy = "never"
	}
	app.Networks = map[string]any{"app": map[string]any{"aliases": []string{d.Alias()}}}
	app.Volumes = []string{"data:/data"}
	if d.ImageUser {
		if in.Image == nil {
			return nil, errors.New(i18n.T("vlastního uživatele lze použít jen u obrazu"))
		}
		user, err := numericUser(in.Image.Config.User)
		if err != nil {
			return nil, err
		}
		app.User = user
	}

	p := Project(in.Env, d.Slug)
	labels := map[string]string{LabelEnv: in.Env, LabelApp: in.ID, LabelSlug: d.Slug,
		LabelSpec: Spec(Wanted{ID: in.ID, Definition: d, Revision: in.Revision})}
	app.Labels = labels
	volumes := map[string]any{"data": map[string]any{"name": VolumeName(in.Env, d.Slug, in.ID, "data"), "external": true}}
	services := map[string]composeService{}

	switch d.Kind {
	case KindImage:
		if len(entry) == 0 {
			var err error
			if entry, err = words(in.Image.Config.Entrypoint); err != nil {
				return nil, err
			}
			if len(args) == 0 {
				if args, err = words(in.Image.Config.Cmd); err != nil {
					return nil, err
				}
			}
		}
		if len(entry)+len(args) == 0 {
			return nil, errors.New(i18n.T("obraz neurčuje program ke spuštění"))
		}
		app.Entrypoint = slices.Concat([]string{bridgeHubd, "mcp-bridge", "--"}, entry, args)
	case KindHTTP:
		app.Entrypoint, app.Command = entry, args
	case KindNPM, KindPyPI:
		name, _ := d.Package()
		run, install := "npm-run", []string{"npm", "install", "--ignore-scripts", "--omit=dev", "--no-audit", "--no-fund",
			"--save-exact", "--prefix", "/code", d.Reference}
		if d.Kind == KindPyPI {
			run, install = "pypi-run", []string{"pip", "install", "--only-binary=:all:", "--no-cache-dir", "--upgrade",
				"--target", "/code", "--report", "/code/report.json", d.Reference}
		}
		app.Entrypoint = slices.Concat([]string{bridgeHubd, "mcp-bridge", "--", bridgeHubd, "apps", run, "/code", name, "--"}, args)
		app.Volumes = append(app.Volumes, "code:/code:ro")
		app.WorkingDir = "/data"
		if d.Kind == KindPyPI {
			app.Environment["PYTHONPATH"] = "/code"
		}
		volumes["code"] = map[string]any{"name": VolumeName(in.Env, d.Slug, in.ID, "code"), "external": true}

		step := container(image, "512M", "1", "/tmp:size=512m,nosuid,nodev,mode=1777")
		step.Profiles, step.Restart, step.Labels = []string{"install"}, "no", labels
		step.Networks = map[string]any{"app": map[string]any{}}
		step.Volumes = []string{"code:/code"}
		step.Entrypoint = escape(install)
		step.Environment["npm_config_cache"] = "/tmp/npm"
		proxyEnv(step.Environment, d.Slug+"-install", in.Secrets.InstallKey, in.Egress, d.Alias())
		services["install"] = step
	}

	env := app.Environment
	for _, name := range d.Secrets {
		if !plain(in.Secrets.Env[name]) {
			return nil, errors.New(i18n.T("tajný údaj obsahuje nepovolené znaky"))
		}
		env[name] = strings.ReplaceAll(in.Secrets.Env[name], "$", "$$")
	}
	if d.Kind != KindHTTP {
		app.Volumes = append(app.Volumes, "bridge:"+bridgeDir+":ro")
		volumes["bridge"] = map[string]any{"name": "familyhub-" + in.Env + "-bridge", "external": true}
		env["HUB_BRIDGE_KEY"], env["HUB_LISTEN"] = in.Secrets.BridgeKey, ":"+strconv.Itoa(bridgePort)
	}
	if d.Internet || len(d.LAN) > 0 {
		proxyEnv(env, d.Slug, in.Secrets.ProxyKey, in.Egress, d.Alias())
	}
	app.Entrypoint, app.Command = escape(app.Entrypoint), escape(app.Command)
	services["app"] = app

	return json.MarshalIndent(map[string]any{
		"name":     p,
		"services": services,
		// "internal" alone still gives the host an address on the network, so the
		// app would reach what listens there. An engine that does not know the
		// option refuses to create the network: nothing runs unprotected.
		"networks": map[string]any{"app": map[string]any{"name": p, "internal": true, "labels": labels,
			"driver_opts": map[string]string{"com.docker.network.bridge.gateway_mode_ipv4": "isolated"}}},
		"volumes": volumes,
	}, "", "  ")
}

// Installed is an app the helper has set up.
type Installed struct {
	Definition Definition
	Secrets    Secrets
}

// Rules are the egress rules of all installed apps. An app without permission
// has none.
func Rules(apps []Installed) []egress.App {
	out := []egress.App{}
	for _, a := range apps {
		d := a.Definition
		if d.Internet || len(d.LAN) > 0 {
			rule := egress.App{Name: d.Slug, KeySHA256: egress.HashKey(a.Secrets.ProxyKey), Internet: d.Internet}
			for _, entry := range d.LAN {
				if normal, err := lanEntry(entry); err == nil {
					rule.LAN = append(rule.LAN, normal)
				}
			}
			out = append(out, rule)
		}
		if hosts := registries[d.Kind]; hosts != nil && a.Secrets.InstallKey != "" {
			out = append(out, egress.App{Name: d.Slug + "-install", KeySHA256: egress.HashKey(a.Secrets.InstallKey),
				Only: slices.Clone(hosts)})
		}
	}
	return out
}
