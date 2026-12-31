// Package settings is the one place for what the owner sets up in the browser:
// the Home Assistant connection, the entity list and the remote access. The
// private web and ./hub write these files, the services only read them and take
// changes without a restart.
package settings

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"familyhub/internal/home"
	"familyhub/internal/i18n"
	"familyhub/internal/safefile"
)

// The files, split by who may read them: every service mounts only the
// subdirectories it needs. shared/ holds nothing secret and is all the
// internet-facing service sees.
const (
	HAFile          = "ha/ha.json"
	HATokenFile     = "ha/ha_token"
	EntitiesFile    = "shared/entities.json"
	TunnelFile      = "shared/tunnel.json"
	TunnelTokenFile = "tunnel/tunnel_token"
	CandidateFile   = "shared/public_check.json"

	// PollInterval is how often the services look for changes.
	PollInterval = 3 * time.Second

	maxFileBytes = 1 << 20
)

// Dir is the settings directory.
type Dir string

func (d Dir) path(name string) string { return filepath.Join(string(d), name) }

// read returns nil for a missing file.
func (d Dir) read(name string) ([]byte, error) {
	f, err := safefile.Open(d.path(name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxFileBytes))
	if err == nil && raw == nil {
		raw = []byte{}
	}
	return raw, err
}

func (d Dir) secret(name string) (string, error) {
	raw, err := d.read(name)
	return strings.TrimSpace(string(raw)), err
}

// WriteFile replaces a file atomically: a reader sees the old or the new
// content, also after a crash.
func WriteFile(path string, data []byte, mode os.FileMode) error {
	tmp, err := prepare(path, data, mode)
	if err != nil {
		return err
	}
	defer os.Remove(tmp) // no-op after the rename
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// prepare writes data durably beside path, ready to be renamed over it. All
// that a full disk can stop happens here.
func prepare(path string, data []byte, mode os.FileMode) (tmp string, err error) {
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return "", err
	}
	defer func() {
		f.Close()
		if err != nil {
			os.Remove(f.Name())
		}
	}()
	if err = f.Chmod(mode); err != nil {
		return "", err
	}
	if _, err = f.Write(data); err != nil {
		return "", err
	}
	return f.Name(), f.Sync()
}

func syncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// subdir makes sure the subdirectory of name is there.
func (d Dir) subdir(name string) error {
	if err := os.Mkdir(filepath.Dir(d.path(name)), 0o700); err == nil {
		return syncDir(string(d))
	} else if !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}

func (d Dir) write(name string, data []byte) error {
	if err := d.subdir(name); err != nil {
		return err
	}
	return WriteFile(d.path(name), data, 0o600)
}

func (d Dir) writeJSON(name string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return d.write(name, append(raw, '\n'))
}

func (d Dir) remove(name string) error {
	err := os.Remove(d.path(name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil // nothing to remove, maybe not even the subdirectory
	}
	if err != nil {
		return err
	}
	return syncDir(filepath.Dir(d.path(name)))
}

// ---- Home Assistant ----

// HA is the connection to Home Assistant; the zero value is "not connected".
type HA struct {
	URL   string `json:"url"`
	Token string `json:"-"`
}

func (h HA) Connected() bool { return h.URL != "" && h.Token != "" }

func (d Dir) haURL() (string, error) {
	raw, err := d.read(HAFile)
	if err != nil || raw == nil {
		return "", err
	}
	var h HA
	if err := json.Unmarshal(raw, &h); err != nil {
		return "", fmt.Errorf("%s: %w", HAFile, err)
	}
	u, err := home.ParseHAURL(h.URL)
	if err != nil {
		return "", fmt.Errorf("%s: %w", HAFile, err)
	}
	return u, nil
}

// haFile is ha.json. It holds the pair, so that one rename replaces both; before
// 1.1 the token was in HATokenFile only.
type haFile struct {
	URL   string `json:"url"`
	Token string `json:"token,omitempty"`
}

func (d Dir) haFile() (haFile, error) {
	var h haFile
	raw, err := d.read(HAFile)
	if err != nil || raw == nil {
		return h, err
	}
	if err := json.Unmarshal(raw, &h); err != nil {
		// The error may quote the content, which holds the token.
		return haFile{}, fmt.Errorf(i18n.T("%s: soubor je poškozený"), HAFile)
	}
	if h.URL, err = home.ParseHAURL(h.URL); err != nil {
		return haFile{}, fmt.Errorf("%s: %w", HAFile, err)
	}
	h.Token = strings.TrimSpace(h.Token)
	return h, nil
}

// HA reads the address and the token as a pair: a token must never be sent to
// an address it was not saved for.
func (d Dir) HA() (HA, error) {
	before, err := d.haFile()
	if err != nil || before.URL == "" {
		return HA{}, err
	}
	if before.Token != "" {
		return HA{URL: before.URL, Token: before.Token}, nil
	}
	token, err := d.secret(HATokenFile)
	if err != nil {
		return HA{}, err
	}
	// A save may have run between the two reads.
	after, err := d.haFile()
	if err != nil {
		return HA{}, err
	}
	if after.Token != "" {
		return HA{URL: after.URL, Token: after.Token}, nil
	}
	if before != after || token == "" {
		return HA{}, errors.New(i18n.T("adresa a token Home Assistantu k sobě nepatří"))
	}
	return HA{URL: after.URL, Token: token}, nil
}

// haWrites lets one save, removal or healing run at a time.
var haWrites sync.Mutex

// SaveHA replaces the pair by one rename of ha.json: that is the moment the
// change takes effect. HATokenFile, which the simulator mounts and older
// releases read, is prepared before it and moved into place after it. An error
// means that nothing changed, except home.ErrNotSynced: the change is in force
// and SyncHA finishes the rest.
func (d Dir) SaveHA(rawURL, token string) error {
	u, err := home.ParseHAURL(rawURL)
	if err != nil {
		return err
	}
	if token = strings.TrimSpace(token); token == "" {
		return errors.New(i18n.T("chybí token Home Assistantu"))
	}
	raw, err := json.MarshalIndent(haFile{u, token}, "", "  ")
	if err != nil {
		return err
	}
	haWrites.Lock()
	defer haWrites.Unlock()
	if err := d.subdir(HAFile); err != nil {
		return err
	}
	tokenCopy, err := prepare(d.path(HATokenFile), []byte(token), 0o600)
	if err != nil {
		return err
	}
	defer os.Remove(tokenCopy) // no-op after the rename
	file, err := prepare(d.path(HAFile), append(raw, '\n'), 0o600)
	if err != nil {
		return err
	}
	defer os.Remove(file)
	if err := os.Rename(file, d.path(HAFile)); err != nil {
		return err
	}
	err = os.Rename(tokenCopy, d.path(HATokenFile))
	if err = errors.Join(err, syncDir(filepath.Dir(d.path(HAFile)))); err != nil {
		return fmt.Errorf("%w: %w", home.ErrNotSynced, err)
	}
	return nil
}

// RemoveHA takes the copy of the token away first and ha.json, the moment the
// connection ends, last: a failure before it leaves the connection in force and
// SyncHA brings the copy back.
func (d Dir) RemoveHA() error {
	haWrites.Lock()
	defer haWrites.Unlock()
	// In the layout of before the copy is the only token: ha.json takes it over
	// first, so that the connection does not break halfway.
	if h, err := d.haFile(); err == nil && h.URL != "" && h.Token == "" {
		if h.Token, err = d.secret(HATokenFile); err == nil && h.Token != "" {
			if err := d.writeJSON(HAFile, h); err != nil {
				return err
			}
		}
	}
	if err := d.remove(HATokenFile); err != nil {
		return err
	}
	err := os.Remove(d.path(HAFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := syncDir(filepath.Dir(d.path(HAFile))); err != nil {
		return fmt.Errorf("%w: %w", home.ErrNotSynced, err)
	}
	return nil
}

// SyncHA brings HATokenFile in line with ha.json. Without a token in ha.json the
// file is left alone: it is the token itself (layout of before) or the one the
// simulator was given.
func (d Dir) SyncHA() error {
	haWrites.Lock()
	defer haWrites.Unlock()
	h, err := d.haFile()
	if err != nil || h.Token == "" {
		return err
	}
	if have, err := d.secret(HATokenFile); err == nil && have == h.Token {
		return nil
	}
	return d.write(HATokenFile, []byte(h.Token))
}

// ---- entities ----

func (d Dir) Entities() ([]home.Entity, error) {
	list, err := home.LoadEntities(d.path(EntitiesFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return list, err
}

func (d Dir) SaveEntities(list []home.Entity) error {
	if list == nil {
		list = []home.Entity{}
	}
	if err := home.CheckEntities(list); err != nil {
		return err
	}
	return d.writeJSON(EntitiesFile, list)
}

// ---- remote access ----

// Tunnel is the remote access; the zero value is "off".
type Tunnel struct {
	PublicURL string `json:"public_url"`
	Enabled   bool   `json:"enabled"`
}

func (d Dir) Tunnel() (Tunnel, error) {
	raw, err := d.read(TunnelFile)
	if err != nil || raw == nil {
		return Tunnel{}, err
	}
	var t Tunnel
	if err := json.Unmarshal(raw, &t); err != nil {
		return Tunnel{}, fmt.Errorf("%s: %w", TunnelFile, err)
	}
	// ./hub reads this file with a pattern. Unmarshal takes keys in any case,
	// escaped or twice: only the exact form is accepted, so both read the same.
	var compact bytes.Buffer
	exact, err := json.Marshal(t)
	if err == nil {
		err = json.Compact(&compact, raw)
	}
	if err != nil || !bytes.Equal(compact.Bytes(), exact) {
		return Tunnel{}, fmt.Errorf("%s: unexpected form", TunnelFile)
	}
	if t.PublicURL != "" || t.Enabled {
		given := t.PublicURL
		if t.PublicURL, err = ParsePublicURL(given); err != nil || !strings.EqualFold(given, t.PublicURL) {
			return Tunnel{}, fmt.Errorf("%s: invalid public address", TunnelFile)
		}
	}
	return t, nil
}

func (d Dir) SaveTunnel(t Tunnel) error { return d.writeJSON(TunnelFile, t) }

// TunnelToken is "" when there is none.
func (d Dir) TunnelToken() (string, error) { return d.secret(TunnelTokenFile) }

func (d Dir) TunnelTokenPath() string { return d.path(TunnelTokenFile) }

func (d Dir) SaveTunnelToken(token string) error { return d.write(TunnelTokenFile, []byte(token)) }

func (d Dir) RemoveTunnelToken() error { return d.remove(TunnelTokenFile) }

// Candidate is a public address the private web wants to enable and asks the
// running public service about. It enables nothing: that is TunnelFile alone.
type Candidate struct {
	Nonce     string    `json:"nonce"`
	PublicURL string    `json:"public_url"`
	At        time.Time `json:"at"`
}

func (d Dir) SaveCandidate(c Candidate) error { return d.writeJSON(CandidateFile, c) }

// Candidate is the zero value when there is none.
func (d Dir) Candidate() (Candidate, error) {
	var c Candidate
	raw, err := d.read(CandidateFile)
	if err != nil || raw == nil {
		return c, err
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return Candidate{}, fmt.Errorf("%s: %w", CandidateFile, err)
	}
	if u, err := ParsePublicURL(c.PublicURL); err != nil || u != c.PublicURL || c.Nonce == "" {
		return Candidate{}, fmt.Errorf("%s: unexpected content", CandidateFile)
	}
	return c, nil
}

func (d Dir) RemoveCandidate() error { return d.remove(CandidateFile) }

// The same rules as ./hub tunnel enable (scripts/hub.d/ops.sh).
var (
	publicURLPattern   = regexp.MustCompile(`^https://[a-z0-9][a-z0-9.-]*\.[a-z]{2,}$`)
	tunnelTokenPattern = regexp.MustCompile(`^[A-Za-z0-9+/=_-]{40,}$`)
)

// ParsePublicURL accepts https://name.domain without a path or port.
func ParsePublicURL(s string) (string, error) {
	s = strings.ToLower(strings.TrimRight(strings.TrimSpace(s), "/"))
	if u, err := url.Parse(s); err != nil || u.Host == "" || !publicURLPattern.MatchString(s) {
		return "", errors.New(i18n.T("Veřejná adresa musí mít tvar https://jméno.doména, bez cesty a portu."))
	}
	return s, nil
}

// ParseTunnelToken also takes the whole install command Cloudflare offers. The
// error never repeats the input.
func ParseTunnelToken(s string) (string, error) {
	fields := strings.Fields(s)
	for _, f := range fields {
		if len(fields) > 1 && !strings.HasPrefix(f, "eyJ") {
			continue
		}
		if tunnelTokenPattern.MatchString(f) {
			return f, nil
		}
	}
	return "", errors.New(i18n.T("To nevypadá jako token tunelu. Zkopírujte dlouhý řetězec začínající eyJ."))
}

// ---- polling ----

// Cached rereads a setting at most once per interval. A broken file keeps the
// last good value and is logged once.
type Cached[T any] struct {
	name  string
	every time.Duration
	load  func() (T, error)

	mu      sync.Mutex
	value   T
	at      time.Time
	failing bool
}

func NewCached[T any](name string, every time.Duration, load func() (T, error)) *Cached[T] {
	return &Cached[T]{name: name, every: every, load: load}
}

func (c *Cached[T]) Get() T {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.at.IsZero() && time.Since(c.at) < c.every {
		return c.value
	}
	c.at = time.Now()
	v, err := c.load()
	switch {
	case err != nil:
		if !c.failing {
			slog.Error("broken setting, keeping the last good one", "setting", c.name, "err", err)
		}
	default:
		if c.failing {
			slog.Info("setting readable again", "setting", c.name)
		}
		c.value = v
	}
	c.failing = err != nil
	return c.value
}
