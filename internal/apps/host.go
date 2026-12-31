package apps

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"

	"familyhub/internal/i18n"
	"familyhub/internal/settings"
)

// Files of the exchange with the helper, in settings/host.
const (
	RequestFile = "apps.json"        // written by api: the wanted state
	StatusFile  = "apps-status.json" // written by the helper
	SecretsDir  = "app-secrets"      // written by api, removed by the helper

	maxFileBytes = 1 << 20
)

// Wanted and reported states.
const (
	StateRunning = "running"
	StateStopped = "stopped"
	StateRemoved = "removed"
	StateFailed  = "failed" // reported only
)

// Wanted is one app as the owner wants it.
type Wanted struct {
	ID         string     `json:"id"` // of the server: the identity of the app
	Definition Definition `json:"definition"`
	// Revision grows with every change of the definition or its secrets: it is
	// a new install.
	Revision   int    `json:"revision"`
	State      string `json:"state"`
	RemoveData bool   `json:"remove_data,omitempty"`
}

// Request is the whole wanted state.
type Request struct {
	Apps []Wanted `json:"apps"`
}

// Why the helper stopped an app that is installed.
const (
	ReasonLimit      = "limit"      // its volumes are over the disk limit
	ReasonUnmeasured = "unmeasured" // their size cannot be measured
)

// Status is what the helper did.
type Status struct {
	ID       string `json:"id"`
	Slug     string `json:"slug"`
	Revision int    `json:"revision"`
	State    string `json:"state"`
	Pinned   string `json:"pinned,omitempty"`    // image with digest, or name and version
	LockHash string `json:"lock_hash,omitempty"` // of the installed packages
	Error    string `json:"error,omitempty"`
	// Reason tells apart why a StateFailed app stands: "" is a failed install or
	// start, otherwise one of the Reason constants. Error is only for reading.
	Reason string    `json:"reason,omitempty"`
	At     time.Time `json:"at"`
}

type statusFile struct {
	Apps []Status `json:"apps"`
}

// Dir is the settings/host directory.
type Dir string

func (d Dir) read(name string, dst any) (bool, error) {
	raw, err := ReadPlain(filepath.Join(string(d), name), maxFileBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err == nil {
		err = json.Unmarshal(raw, dst)
	}
	if err != nil {
		return false, fmt.Errorf("%s: %w", name, err)
	}
	return true, nil
}

// ReadPlain reads a file of a directory a container can write: only a plain file
// of at most limit bytes. A link is not followed and a pipe does not block.
func ReadPlain(path string, limit int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return nil, errors.New(i18n.T("není obyčejný soubor"))
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(raw)) > limit {
		err = errors.New(i18n.T("soubor je příliš velký"))
	}
	return raw, err
}

func (d Dir) write(name string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(string(d), name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return settings.WriteFile(path, append(raw, '\n'), 0o600)
}

// SaveRequest stores the wanted state.
func (d Dir) SaveRequest(r Request) error { return d.write(RequestFile, r) }

var idPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// MaxApps is how many apps the Hub runs at most. A request also lists removed
// ones until the helper is done with them.
const (
	MaxApps    = 16
	maxRequest = 64
)

// Check refuses a request the Hub cannot have written, as a whole.
func (r Request) Check() error {
	if len(r.Apps) > maxRequest {
		return errors.New(i18n.T("příliš mnoho aplikací"))
	}
	ids := map[string]bool{}
	for _, w := range r.Apps {
		if !idPattern.MatchString(w.ID) || ids[w.ID] || w.Revision < 1 ||
			w.State != StateRunning && w.State != StateStopped && w.State != StateRemoved {
			return errors.New(i18n.T("neplatná položka"))
		}
		ids[w.ID] = true
	}
	return nil
}

// Invalid says by id which apps must not run, and why. Each is judged alone:
// the others run, and this one can still be stopped and removed.
func (r Request) Invalid() map[string]string {
	out, names := map[string]string{}, map[string]bool{}
	for _, w := range r.Apps {
		if w.State == StateRemoved {
			continue
		}
		if err := w.Definition.Check(); err != nil {
			out[w.ID] = err.Error()
		} else if names[w.Definition.Slug] {
			out[w.ID] = i18n.T("Jinou aplikaci se stejnou zkratkou už Hub má.")
		} else if len(names) >= MaxApps {
			out[w.ID] = fmt.Sprintf(i18n.T("Hub spouští nejvýš %d místních aplikací. Některou odeberte."), MaxApps)
		} else {
			names[w.Definition.Slug] = true
		}
	}
	return out
}

// Request reads and checks the wanted state. A missing file is an error: it is
// not the same as wanting no apps.
func (d Dir) Request() (Request, error) {
	var r Request
	found, err := d.read(RequestFile, &r)
	if err == nil && !found {
		err = fs.ErrNotExist
	}
	if err == nil {
		err = r.Check()
	}
	if err != nil {
		return Request{}, fmt.Errorf("%s: %w", RequestFile, err)
	}
	return r, nil
}

// Statuses reads what the helper reported, by id. It is for showing only: the
// helper never decides by it.
func (d Dir) Statuses() (map[string]Status, error) {
	var f statusFile
	if _, err := d.read(StatusFile, &f); err != nil {
		return nil, err
	}
	out := map[string]Status{}
	for _, s := range f.Apps {
		out[s.ID] = s
	}
	return out, nil
}

// SaveStatuses replaces the report. Error texts may come from Docker or a
// package manager: they are cut and cleaned.
func (d Dir) SaveStatuses(list []Status) error {
	out := slices.Clone(list)
	for i := range out {
		out[i].Error = Clean(out[i].Error)
	}
	return d.write(StatusFile, statusFile{out})
}

// Clean makes the end of a program's output fit to keep and show.
func Clean(text string) string {
	text = text[max(0, len(text)-500):]
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(text, ""))
}

func secretsName(id string) (string, error) {
	if !idPattern.MatchString(id) {
		return "", errors.New(i18n.T("neplatná identita"))
	}
	return filepath.Join(SecretsDir, id+".env-json"), nil
}

// SaveSecrets hands the secrets of one app over to the helper.
func (d Dir) SaveSecrets(id string, s Secrets) error {
	name, err := secretsName(id)
	if err != nil {
		return err
	}
	return d.write(name, s)
}

// Secrets reads a handover file.
func (d Dir) Secrets(id string) (Secrets, error) {
	var s Secrets
	name, err := secretsName(id)
	if err != nil {
		return s, err
	}
	found, err := d.read(name, &s)
	if err == nil && !found {
		err = fs.ErrNotExist
	}
	return s, err
}

// RemoveSecrets deletes a handover file.
func (d Dir) RemoveSecrets(id string) error {
	name, err := secretsName(id)
	if err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(string(d), name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
