package worker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
)

// DemoVerifier checks the YAML shape of the demo configuration. The markers
// [demo:apply-fail] and [demo:rollback-fail] in a file force a failure.
type DemoVerifier struct {
	Dir      string
	failNext bool
}

func (v *DemoVerifier) Check(context.Context) error {
	if v.failNext {
		v.failNext = false
		return errors.New(i18n.T("demo: simulované selhání obnovy"))
	}
	return fs.WalkDir(os.DirFS(v.Dir), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name != "." && strings.HasPrefix(d.Name(), ".") {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || !strings.HasSuffix(name, ".yaml") || strings.HasPrefix(d.Name(), ".") || d.Name() == "secrets.yaml" {
			return nil
		}
		raw, err := fs.ReadFile(os.DirFS(v.Dir), name)
		if err != nil {
			return err
		}
		if bytes.Contains(raw, []byte("[demo:rollback-fail]")) {
			v.failNext = true // the check after the restore fails too
			return errors.New(i18n.T("demo: simulované selhání po nasazení"))
		}
		if bytes.Contains(raw, []byte("[demo:apply-fail]")) {
			return errors.New(i18n.T("demo: simulované selhání po nasazení"))
		}
		if err := checkYAML(string(raw)); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		return nil
	})
}

func (v *DemoVerifier) Unavailable(context.Context) ([]string, error) { return nil, nil }
func (v *DemoVerifier) SetBaseline([]string)                          {}
func (v *DemoVerifier) ReloadDomains(context.Context, []string) error { return nil }

// Confirm has nothing to ask in the demo: the files are the whole target.
func (v *DemoVerifier) Confirm(ctx context.Context, _ []domain.FileChange) error {
	// The markers also count for a successor that does not load again; looking
	// must not arm the failure of the next check.
	armed := v.failNext
	v.failNext = false
	err := v.Check(ctx)
	v.failNext = armed
	return err
}

var reloadDomains = []string{"automation", "script", "scene", "template"}

// errNoReloadService: a touched domain cannot be reloaded, for example before
// the first script exists. Whatever can be reloaded has been.
var errNoReloadService = errors.New(i18n.T("Home Assistant nenabízí službu pro nové načtení"))

// HAVerifier uses the Home Assistant REST API.
type HAVerifier struct {
	url, token string
	http       *http.Client
	broken     map[string]bool // unavailable automations and scripts before the reload
}

// NewHAVerifier takes the API root, e.g. http://supervisor/core.
func NewHAVerifier(haURL, token string) (*HAVerifier, error) {
	u, err := url.Parse(haURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New(i18n.T("neplatná adresa Home Assistantu"))
	}
	if token == "" {
		return nil, errors.New(i18n.T("chybí token Home Assistantu"))
	}
	return &HAVerifier{url: strings.TrimRight(haURL, "/"), token: token, http: &http.Client{
		Timeout:       2 * time.Minute,
		Transport:     directTransport(),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func unknown(err error) error { return fmt.Errorf("%w: %w", errUnknown, err) }

// errRefused: Home Assistant itself answered a reload with a failure.
var errRefused = errors.New(i18n.T("Home Assistant nové načtení odmítl"))

type statusError struct {
	path string
	code int
}

func (e *statusError) Error() string {
	return fmt.Sprintf(i18n.T("Home Assistant %s: stav %d"), e.path, e.code)
}

// refused tells an answer of Home Assistant from a timeout, a rate limit or a
// proxy that could not reach it.
func (e *statusError) refused() bool {
	switch e.code {
	case http.StatusRequestTimeout, http.StatusTooManyRequests,
		http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return false
	}
	return true
}

// call never puts response bodies into errors: they may quote configuration.
// Every failed call leaves the state unknown.
func (v *HAVerifier) call(ctx context.Context, method, path string, out any) error {
	var body io.Reader
	if method == http.MethodPost {
		body = strings.NewReader("{}")
	}
	req, err := http.NewRequestWithContext(ctx, method, v.url+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+v.token)
	req.Header.Set("Content-Type", "application/json")
	res, err := v.http.Do(req)
	if err != nil {
		return unknown(fmt.Errorf(i18n.T("Home Assistant nedostupný: %w"), err))
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return unknown(&statusError{path, res.StatusCode})
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 32<<20)).Decode(out); err != nil {
		return unknown(fmt.Errorf(i18n.T("Home Assistant %s: nečitelná odpověď"), path))
	}
	return nil
}

// running requires an instance that runs its own configuration.
func (v *HAVerifier) running(ctx context.Context) error {
	var cfg struct {
		State    string `json:"state"`
		SafeMode bool   `json:"safe_mode"`
		Recovery bool   `json:"recovery_mode"`
	}
	if err := v.call(ctx, http.MethodGet, "/api/config", &cfg); err != nil {
		return err
	}
	// Starting or in safe mode: what it would run cannot be told.
	if cfg.State != "RUNNING" || cfg.SafeMode {
		return unknown(errors.New(i18n.T("Home Assistant neběží v normálním režimu")))
	}
	// Recovery mode: it did not accept the configuration. Loading cannot help.
	if cfg.Recovery {
		return &mismatch{err: errors.New(i18n.T("Home Assistant běží v režimu obnovy, konfiguraci nepřijal"))}
	}
	return nil
}

func (v *HAVerifier) Check(ctx context.Context) error {
	if err := v.running(ctx); err != nil {
		return err
	}
	var res struct {
		Result string `json:"result"`
	}
	if err := v.call(ctx, http.MethodPost, "/api/config/core/check_config", &res); err != nil {
		return err
	}
	if res.Result != "valid" {
		return errors.New(i18n.T("Home Assistant hlásí neplatnou konfiguraci"))
	}
	return nil
}

func (v *HAVerifier) SetBaseline(broken []string) {
	v.broken = map[string]bool{}
	for _, id := range broken {
		v.broken[id] = true
	}
}

func (v *HAVerifier) Unavailable(ctx context.Context) ([]string, error) {
	states, err := v.unavailable(ctx)
	return slices.Sorted(maps.Keys(states)), err
}

// Reload loads every domain changes touch; without changes all there are.
func (v *HAVerifier) Reload(ctx context.Context, changes ...domain.FileChange) error {
	return v.reload(ctx, touchedDomains(changes), len(changes) > 0)
}

func (v *HAVerifier) ReloadDomains(ctx context.Context, domains []string) error {
	return v.reload(ctx, domains, true)
}

func (v *HAVerifier) reload(ctx context.Context, domains []string, every bool) error {
	var err error
	if v.broken, err = v.unavailable(ctx); err != nil {
		return err
	}
	if len(domains) == 0 {
		return nil // nothing that Home Assistant would run differently
	}
	var services []struct {
		Domain   string         `json:"domain"`
		Services map[string]any `json:"services"`
	}
	if err := v.call(ctx, http.MethodGet, "/api/services", &services); err != nil {
		return err
	}
	reloaded := 0
	for _, s := range services {
		if _, ok := s.Services["reload"]; !ok || !slices.Contains(domains, s.Domain) {
			continue
		}
		if err := v.call(ctx, http.MethodPost, "/api/services/"+s.Domain+"/reload", nil); err != nil {
			if status := (*statusError)(nil); errors.As(err, &status) && status.refused() {
				// Still unknown until what runs has been looked at.
				return fmt.Errorf("%w: %w", errRefused, err)
			}
			return err
		}
		reloaded++
	}
	if reloaded == 0 || (every && reloaded < len(domains)) {
		return errNoReloadService
	}
	return nil
}

// touchedDomains names the integrations that have to load changes again. A
// package may hold several. Without changes, or with something that cannot be
// told apart, it is all of them.
func touchedDomains(changes []domain.FileChange) []string {
	wanted, manual := changedConfigs(changes)
	if len(changes) == 0 || len(manual) > 0 {
		return reloadDomains
	}
	var out []string
	for ref := range wanted {
		out = append(out, ref.kind)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Confirm requires a running instance, no automation or script that stopped
// working with this reload (Home Assistant marks invalid ones unavailable) and
// every changed one loaded in exactly the expected form.
func (v *HAVerifier) Confirm(ctx context.Context, changes []domain.FileChange) error {
	if err := v.running(ctx); err != nil {
		return err
	}
	now, err := v.unavailable(ctx)
	if err != nil {
		return err
	}
	removed, err := v.removedByChange(ctx, changes)
	if err != nil {
		return err
	}
	// A domain that does not run the change yet is reported first.
	if err := v.confirmLoaded(ctx, changes); err != nil {
		return err
	}
	for id := range now {
		if !v.broken[id] && !removed[id] {
			return &mismatch{err: fmt.Errorf(i18n.T("po načtení je nedostupná entita %s"), id)}
		}
	}
	return nil
}

// removedByChange lists the entities the change deletes: Home Assistant keeps
// them as restored, unavailable states, which is not a failure.
func (v *HAVerifier) removedByChange(ctx context.Context, changes []domain.FileChange) (map[string]bool, error) {
	wanted, _ := changedConfigs(changes)
	states, err := v.states(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for ref, c := range wanted {
		for _, s := range states {
			if c.after == nil && s.Attributes["restored"] == true && s.isEntityOf(ref) {
				out[s.EntityID] = true
			}
		}
	}
	return out, nil
}

// confirmLoaded compares what Home Assistant runs (automation/config and
// script/config over the WebSocket API) with the expected configuration.
func (v *HAVerifier) confirmLoaded(ctx context.Context, changes []domain.FileChange) error {
	wanted, manual := changedConfigs(changes)
	if len(manual) > 0 {
		return errors.New(i18n.T("načtení nelze potvrdit: ") + truncate(strings.Join(manual, "; "), 300))
	}
	if len(wanted) == 0 {
		return nil
	}
	states, err := v.states(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	socket, err := dialHA(ctx, v.url, v.token)
	if err != nil {
		return unknown(err)
	}
	defer socket.close()
	// Every entity is asked, so that all domains still to be loaded are known.
	var stale []string
	var differs, down error
	for ref, c := range wanted {
		loaded := 0
		for _, s := range states {
			if !s.isEntityOf(ref) {
				continue
			}
			config, found, err := socket.loadedConfig(ref.kind+"/config", s.EntityID)
			if err != nil {
				return unknown(err)
			}
			if !found {
				continue
			}
			loaded++
			switch {
			case c.after == nil:
				stale, differs = append(stale, ref.kind), fmt.Errorf(i18n.T("%s je stále načtená"), ref)
			case !reflect.DeepEqual(normalizeConfig(config), c.after):
				stale, differs = append(stale, ref.kind), fmt.Errorf(i18n.T("%s běží s jinou konfigurací, než byla navržena"), ref)
			case s.State == "unavailable":
				down = fmt.Errorf(i18n.T("%s je po načtení nedostupná"), ref) // it is loaded
			}
		}
		if c.after != nil && loaded != 1 {
			stale, differs = append(stale, ref.kind), fmt.Errorf(i18n.T("%s po načtení v Home Assistantu není"), ref)
		}
	}
	slices.Sort(stale)
	if differs == nil {
		differs = down
	}
	if differs != nil {
		return &mismatch{domains: slices.Compact(stale), err: differs}
	}
	return nil
}

type entityState struct {
	EntityID   string         `json:"entity_id"`
	State      string         `json:"state"`
	Attributes map[string]any `json:"attributes"`
}

func (s entityState) isEntityOf(ref configRef) bool {
	if ref.kind == "script" {
		return s.EntityID == "script."+ref.id
	}
	return strings.HasPrefix(s.EntityID, "automation.") && fmt.Sprint(s.Attributes["id"]) == ref.id
}

func (v *HAVerifier) states(ctx context.Context) ([]entityState, error) {
	var states []entityState
	err := v.call(ctx, http.MethodGet, "/api/states", &states)
	return states, err
}

func (v *HAVerifier) unavailable(ctx context.Context) (map[string]bool, error) {
	states, err := v.states(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, s := range states {
		domain, _, _ := strings.Cut(s.EntityID, ".")
		if s.State == "unavailable" && (domain == "automation" || domain == "script") {
			out[s.EntityID] = true
		}
	}
	return out, nil
}

func base64Std(b []byte) string { return base64.StdEncoding.EncodeToString(b) }
