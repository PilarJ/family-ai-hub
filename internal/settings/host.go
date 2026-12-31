package settings

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/release"
	"familyhub/internal/safefile"
)

// The exchange with the helper on the host (./hub update-agent). Only api and
// the helper see host/; each treats what the other wrote as untrusted.
const (
	UpdateFile    = "host/update.json"  // written here
	RequestFile   = "host/request.json" // written here
	HostPartsFile = "host/parts.json"   // written here
	StatusFile    = "host/status.json"  // written by the helper
	PartsFile     = "shared/parts.json" // written here, read by the services

	maxHostBytes = 64 << 10
)

// What the owner can ask of the helper.
const (
	ActionCheck  = "check"
	ActionUpdate = "update"
	ActionParts  = "parts"
	ActionPanel  = "panel" // the panel gate follows its record
)

// States of the helper. StateUnknown is one this version does not know.
const (
	StateIdle        = "idle"
	StateChecking    = "checking"
	StateDownloading = "downloading"
	StateUpdating    = "updating"
	StateParts       = "parts"
	StateUnknown     = "unknown"
)

// Results of the last operation.
const (
	ResultOK         = "ok"
	ResultFailed     = "failed"
	ResultRolledBack = "rolled_back"
	ResultRefused    = "refused"
)

var (
	actions = []string{ActionCheck, ActionUpdate, ActionParts, ActionPanel}
	states  = []string{StateIdle, StateChecking, StateDownloading, StateUpdating, StateParts}
	results = []string{ResultOK, ResultFailed, ResultRolledBack, ResultRefused}

	clockPattern = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)
	uuidPattern  = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// hostFile returns nil for a missing file and refuses one that is too large.
func (d Dir) hostFile(name string) ([]byte, error) {
	f, err := safefile.Open(d.path(name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxHostBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxHostBytes {
		return nil, fmt.Errorf(i18n.T("%s: soubor je příliš velký"), name)
	}
	return raw, nil
}

// readJSON fills dst and reports whether the file exists.
func (d Dir) readJSON(name string, dst any) (bool, error) {
	raw, err := d.hostFile(name)
	if err != nil || raw == nil {
		return false, err
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return false, fmt.Errorf("%s: %w", name, err)
	}
	return true, nil
}

// Update is how new versions get installed.
type Update struct {
	Mode        string `json:"mode"` // "manual" or "auto"
	WindowStart string `json:"window_start"`
	WindowEnd   string `json:"window_end"`
}

var defaultUpdate = Update{Mode: "manual", WindowStart: "03:00", WindowEnd: "05:00"}

// Check refuses a choice the helper must not get.
func (u Update) Check() error {
	switch {
	case u.Mode != "manual" && u.Mode != "auto":
		return errors.New(i18n.T("Vyberte ruční nebo automatickou aktualizaci."))
	case !clockPattern.MatchString(u.WindowStart) || !clockPattern.MatchString(u.WindowEnd):
		return errors.New(i18n.T("Časy zadejte ve tvaru 03:00."))
	case u.WindowStart == u.WindowEnd:
		return errors.New(i18n.T("Začátek a konec okna se musí lišit."))
	}
	return nil
}

// Update reads the choice; without one, or with a broken one, updates are manual.
func (d Dir) Update() (Update, error) {
	var u Update
	found, err := d.readJSON(UpdateFile, &u)
	if err == nil && found {
		err = u.Check()
	}
	if err != nil || !found {
		return defaultUpdate, err
	}
	return u, nil
}

// SaveUpdate stores the choice.
func (d Dir) SaveUpdate(u Update) error {
	if err := u.Check(); err != nil {
		return err
	}
	return d.writeJSON(UpdateFile, u)
}

// Request is one wish for the helper. It is valid for ten minutes.
type Request struct {
	ID      string    `json:"id"`
	Action  string    `json:"action"`
	Version string    `json:"version,omitempty"` // only for an update
	At      time.Time `json:"at"`
}

func (r Request) check() error {
	switch {
	case !uuidPattern.MatchString(r.ID) || !slices.Contains(actions, r.Action):
		return errors.New(i18n.T("neplatný požadavek"))
	case r.Action == ActionUpdate && !release.ValidVersion(r.Version), r.Action != ActionUpdate && r.Version != "":
		return errors.New(i18n.T("neplatná verze v požadavku"))
	}
	return nil
}

// Request reads the last wish; the zero value means none.
func (d Dir) Request() (Request, error) {
	var r Request
	found, err := d.readJSON(RequestFile, &r)
	if err == nil && found {
		err = r.check()
	}
	if err != nil {
		return Request{}, err
	}
	return r, nil
}

// SaveRequest writes a new wish, replacing the previous one.
func (d Dir) SaveRequest(action, version string, now time.Time) (Request, error) {
	var b [16]byte
	_, _ = rand.Read(b[:]) // never fails
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	r := Request{ID: fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:]),
		Action: action, Version: version, At: now.UTC().Truncate(time.Second)}
	if err := r.check(); err != nil {
		return Request{}, err
	}
	return r, d.writeJSON(RequestFile, r)
}

// HostStatus is what the helper reports, reduced to what can be believed.
type HostStatus struct {
	HelperSeen, LastCheck time.Time
	Installed             string
	Available             *Available
	CheckError            string
	State, RequestID      string
	Last                  *Operation
	FailedVersions        []string
	Company               *bool // whether the company part runs; nil if not reported
	// Cleanup: an operation is confirmed but not tidied up; until ./hub start
	// does it, the Hub sends no reminders and synchronizes no calendar.
	Cleanup bool
	// Panel is the panel gate as the helper sees it; nil if not reported.
	Panel *Panel
}

// Panel is what the helper reports of the panel gate.
type Panel struct {
	Address string // private IPv4 of this computer; empty when not known
	Port    int
	Running bool
	Problem string // why it does not run
}

// Available is a newer release the helper found.
type Available struct {
	Version, NotesURL string
	Published         time.Time
}

// Operation is how the last one ended.
type Operation struct {
	Action, Version, Result, Message string
	At                               time.Time
}

// HostStatus reads status.json; found is false while there is no usable one.
// Values that make no sense are dropped, texts are shortened.
func (d Dir) HostStatus() (status HostStatus, found bool, err error) {
	var raw struct {
		HelperSeen string `json:"helper_seen"`
		Installed  string `json:"installed"`
		Available  *struct {
			Version   string `json:"version"`
			NotesURL  string `json:"notes_url"`
			Published string `json:"published"`
		} `json:"available"`
		LastCheck  string `json:"last_check"`
		CheckError string `json:"check_error"`
		State      string `json:"state"`
		RequestID  string `json:"request_id"`
		Last       *struct {
			Action  string `json:"action"`
			Version string `json:"version"`
			Result  string `json:"result"`
			Message string `json:"message"`
			At      string `json:"at"`
		} `json:"last"`
		FailedVersions []string `json:"failed_versions"`
		Company        *bool    `json:"company"`
		Cleanup        bool     `json:"cleanup"`
		Panel          *struct {
			Address string `json:"address"`
			Port    int    `json:"port"`
			Running bool   `json:"running"`
			Problem string `json:"problem"`
		} `json:"panel"`
	}
	if found, err = d.readJSON(StatusFile, &raw); err != nil || !found {
		return HostStatus{}, false, err
	}
	s := HostStatus{HelperSeen: stamp(raw.HelperSeen), LastCheck: stamp(raw.LastCheck),
		Installed: version(raw.Installed), CheckError: plain(raw.CheckError), State: raw.State, Company: raw.Company, Cleanup: raw.Cleanup}
	if !slices.Contains(states, s.State) {
		s.State = StateUnknown
	}
	if uuidPattern.MatchString(raw.RequestID) {
		s.RequestID = raw.RequestID
	}
	if p := raw.Panel; p != nil {
		s.Panel = &Panel{Running: p.Running, Problem: plain(p.Problem)}
		// Shown as the address to type into Home Assistant: a home one only.
		if a, err := netip.ParseAddr(p.Address); err == nil && a.Is4() && a.IsPrivate() {
			s.Panel.Address = a.String()
		}
		if p.Port > 0 && p.Port < 65536 {
			s.Panel.Port = p.Port
		}
	}
	if a := raw.Available; a != nil && version(a.Version) != "" {
		s.Available = &Available{Version: a.Version, Published: stamp(a.Published)}
		if u, err := url.Parse(a.NotesURL); err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && len(a.NotesURL) <= 300 {
			s.Available.NotesURL = a.NotesURL
		}
	}
	if l := raw.Last; l != nil && slices.Contains(actions, l.Action) && slices.Contains(results, l.Result) {
		s.Last = &Operation{Action: l.Action, Version: version(l.Version), Result: l.Result, Message: plain(l.Message), At: stamp(l.At)}
	}
	for _, v := range raw.FailedVersions {
		if version(v) != "" && len(s.FailedVersions) < 50 {
			s.FailedVersions = append(s.FailedVersions, v)
		}
	}
	return s, true, nil
}

func stamp(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

func version(s string) string {
	if release.ValidVersion(s) {
		return s
	}
	return ""
}

// plain bounds a text and drops control and direction-changing characters.
func plain(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
	if runes := []rune(s); len(runes) > 500 {
		s = string(runes[:500])
	}
	return s
}

// Parts reads which optional parts are on; found is false until the owner has
// chosen on the web. A record of the part "mcp" alone, as ./hub writes it,
// chooses nothing about the others.
func (d Dir) Parts() (parts domain.Parts, found bool, err error) {
	var others struct{ Home, Studio, Company *bool }
	raw, err := d.hostFile(PartsFile)
	if err != nil || raw == nil {
		return domain.Parts{}, false, err
	}
	if err := errors.Join(json.Unmarshal(raw, &parts), json.Unmarshal(raw, &others)); err != nil {
		return domain.Parts{}, false, fmt.Errorf("%s: %w", PartsFile, err)
	}
	return parts, others.Home != nil || others.Studio != nil || others.Company != nil, nil
}

// SaveParts stores the choice, and since when the part "mcp" is on.
func (d Dir) SaveParts(p domain.Parts) error {
	record := struct {
		domain.Parts
		Since *time.Time `json:"mcp_since,omitempty"`
		// Chosen on the page Nástěnka, kept here.
		Panel *bool `json:"panel,omitempty"`
	}{Parts: p}
	raw, err := d.hostFile(PartsFile)
	if err != nil {
		return err
	}
	record.Panel = panelChoice(raw)
	if p.MCP {
		before, err := d.hostFile(PartsFile)
		if err != nil || !d.MCPOn() {
			before = nil // nothing to keep
		}
		at := switchedSince(before)
		record.Since = &at
	}
	return d.writeJSON(PartsFile, record)
}

type hostParts struct {
	Company bool `json:"company"`
}

// HostCompany reads what the helper was asked to run.
func (d Dir) HostCompany() (on, found bool, err error) {
	var p hostParts
	found, err = d.readJSON(HostPartsFile, &p)
	return p.Company && err == nil, found, err
}

// Company tells whether the company part runs on the host: as the helper
// reported it a moment ago, otherwise as last asked from the web or the
// terminal. known is false when neither says anything.
func (d Dir) Company(now time.Time) (on, known bool, err error) {
	// An unreadable report is the same as none.
	if s, found, serr := d.HostStatus(); serr == nil && found && s.Company != nil && now.Sub(s.HelperSeen) < 10*time.Minute {
		return *s.Company, true, nil
	}
	return d.HostCompany()
}

// SaveHostCompany records the company part alone, as ./hub does.
func (d Dir) SaveHostCompany(on bool) error {
	return d.writeJSON(HostPartsFile, hostParts{Company: on})
}
