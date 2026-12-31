package web

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"familyhub/internal/czech"
	"familyhub/internal/domain"
	"familyhub/internal/home"
	"familyhub/internal/i18n"
)

const entitiesPerPage = 40

// sensitiveDomains tell a burglar something; they are marked and never preselected.
var sensitiveDomains = map[string]string{
	"lock":                i18n.T("Prozradí, jestli je dům zabezpečený."),
	"alarm_control_panel": i18n.T("Prozradí, jestli je dům zabezpečený."),
	"camera":              i18n.T("Prozradí, jestli je dům zabezpečený."),
	"person":              i18n.T("Prozradí, kdo je doma."),
	"device_tracker":      i18n.T("Prozradí, kdo je doma."),
}

type entityRow struct {
	N                         int
	ID, Name, State, Unit     string
	Orig, Alias, Label, Stale string // Orig: the alias stored now, "" if not selected
	Selected, Voice, Missing  bool
	Attribute                 string
	Sensitive                 string // why, empty when it is not
	StaleOptions              []option
}

type entitiesView struct {
	Rows                    []entityRow
	Query                   string
	Only                    bool
	Page, Total, Selected   int
	Prev, Next, Unavailable string
	Broken                  bool
	Version                 string // of the stored list the page shows
}

// entitiesVersion tells one stored list from another.
func entitiesVersion(list []home.Entity) string {
	raw, _ := json.Marshal(list) // strings and numbers cannot fail
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

func sensitive(entityID string) string {
	d, _, _ := strings.Cut(entityID, ".")
	return sensitiveDomains[d]
}

// defaultAlias turns a name into an unused ASCII alias.
func defaultAlias(name, entityID string, used map[string]bool) string {
	slug := func(s string) string {
		parts := strings.FieldsFunc(czech.Normalize(s), func(r rune) bool { return (r < 'a' || r > 'z') && (r < '0' || r > '9') })
		out := strings.Join(parts, "_")
		return strings.TrimRight(out[:min(len(out), 40)], "_")
	}
	base := slug(name)
	if base == "" {
		_, object, _ := strings.Cut(entityID, ".")
		base = slug(object)
	}
	if base == "" {
		base = i18n.T("entita")
	}
	alias := base
	for i := 2; used[alias]; i++ {
		alias = base + "_" + strconv.Itoa(i)
	}
	return alias
}

// entityRows merges the stored selection with what Home Assistant offers.
// Selected entries come first, also those Home Assistant no longer knows.
func entityRows(selected []home.Entity, catalog []home.CatalogEntry) []entityRow {
	byID, used, taken := map[string]home.CatalogEntry{}, map[string]bool{}, map[string]bool{}
	for _, c := range catalog {
		byID[c.ID] = c
	}
	var rows []entityRow
	for _, e := range selected {
		c, known := byID[e.EntityID]
		name := c.Name
		if name == "" {
			name = e.Label
		}
		rows = append(rows, entityRow{ID: e.EntityID, Name: name, State: c.State, Unit: c.Unit, Orig: e.Alias,
			Alias: e.Alias, Label: e.Label, Stale: staleValue(e.StaleAfter), Selected: true, Voice: e.VoiceAllowed,
			Missing: !known, Attribute: e.Attribute})
		used[e.Alias], taken[e.EntityID] = true, true
	}
	rest := slices.Clone(catalog)
	slices.SortFunc(rest, func(a, b home.CatalogEntry) int {
		return strings.Compare(czech.Normalize(a.Name+" "+a.ID), czech.Normalize(b.Name+" "+b.ID))
	})
	for _, c := range rest {
		if taken[c.ID] {
			continue
		}
		name := c.Name
		if name == "" {
			name = c.ID
		}
		alias := defaultAlias(c.Name, c.ID, used)
		used[alias] = true
		rows = append(rows, entityRow{ID: c.ID, Name: name, State: c.State, Unit: c.Unit, Alias: alias, Label: name})
	}
	return rows
}

func entitiesPath(q string, only bool, page int) string {
	v := url.Values{}
	if q != "" {
		v.Set("q", q)
	}
	if only {
		v.Set("only", "1")
	}
	if page > 1 {
		v.Set("page", strconv.Itoa(page))
	}
	if len(v) == 0 {
		return "/settings/home/entities"
	}
	return "/settings/home/entities?" + v.Encode()
}

func (u *UI) entitiesPage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	q := r.URL.Query()
	v := entitiesView{Query: strings.TrimSpace(q.Get("q")), Only: q.Get("only") == "1"}
	selected, err := u.cfg.Settings.Entities()
	if err != nil {
		slog.ErrorContext(r.Context(), "settings", "err", err)
		v.Broken = true
	}
	v.Selected, v.Version = len(selected), entitiesVersion(selected)
	var catalog []home.CatalogEntry
	if c, err := u.cfg.HomeAdmin.Connection(r.Context()); err != nil {
		v.Unavailable = adapterSilent + i18n.T("Zkuste to za chvíli.")
	} else if !c.Connected {
		v.Unavailable = i18n.T("Home Assistant není připojen.")
	} else if catalog, err = u.cfg.HomeAdmin.Catalog(r.Context()); home.IsNotConnected(err) {
		v.Unavailable = i18n.T("Připojení se právě načítá. Za pár sekund stránku obnovte.")
	} else if err != nil {
		slog.WarnContext(r.Context(), "home catalog failed", "err", err)
		v.Unavailable = i18n.T("Seznam z Home Assistantu se nepodařilo načíst. Vyzkoušejte spojení.")
	}
	needle := czech.Normalize(v.Query)
	rows := slices.DeleteFunc(entityRows(selected, catalog), func(e entityRow) bool {
		return (v.Only && !e.Selected) ||
			!strings.Contains(czech.Normalize(e.ID+" "+e.Name+" "+e.Label+" "+e.Orig), needle)
	})
	v.Total = len(rows)
	pages := max(1, (len(rows)+entitiesPerPage-1)/entitiesPerPage)
	v.Page, _ = strconv.Atoi(q.Get("page"))
	v.Page = min(max(v.Page, 1), pages)
	rows = rows[min((v.Page-1)*entitiesPerPage, len(rows)):min(v.Page*entitiesPerPage, len(rows))]
	for i := range rows {
		rows[i].N, rows[i].Sensitive, rows[i].StaleOptions = i, sensitive(rows[i].ID), staleOptions(rows[i].Stale)
	}
	v.Rows = rows
	if v.Page > 1 {
		v.Prev = entitiesPath(v.Query, v.Only, v.Page-1)
	}
	if v.Page < pages {
		v.Next = entitiesPath(v.Query, v.Only, v.Page+1)
	}
	u.formPage(w, r, id, "settings_entities", i18n.T("Co smí Hub číst"), "", v)
}

// entitiesSave applies the rows of one screen; entries not on it stay.
func (u *UI) entitiesSave(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	u.saving.Lock()
	defer u.saving.Unlock()
	list, err := u.cfg.Settings.Entities()
	if err != nil {
		slog.ErrorContext(r.Context(), "settings: replacing a broken entity list", "err", err)
		list = nil
	}
	if r.PostFormValue("version") != entitiesVersion(list) {
		u.fail(w, r, id, domain.ErrStateConflict.WithMessage(i18n.T("Výběr se mezitím změnil jinde. Načtěte stránku znovu a úpravy zopakujte.")))
		return
	}
	if len(r.PostForm["row"]) > entitiesPerPage {
		u.fail(w, r, id, domain.ErrInvalid)
		return
	}
	// Every row is resolved against the list as it was shown, by the entity and
	// the alias it had there; only then is the result put together.
	var added []home.Entity
	changed, removed := map[int]home.Entity{}, map[int]bool{}
	for _, n := range r.PostForm["row"] {
		field := func(name string) string { return strings.TrimSpace(r.PostFormValue(name + "_" + n)) }
		orig, entityID := field("orig"), field("id")
		i := slices.IndexFunc(list, func(e home.Entity) bool { return e.EntityID == entityID && e.Alias == orig })
		if _, twice := changed[i]; twice || removed[i] {
			u.fail(w, r, id, domain.ErrInvalid)
			return
		}
		if field("include") != "1" {
			if i >= 0 {
				removed[i] = true
			}
			continue
		}
		e := home.Entity{EntityID: entityID, Alias: strings.ToLower(field("alias")), Label: field("label"),
			VoiceAllowed: field("voice") == "1", Attribute: field("attribute")}
		if stale := field("stale"); stale != "" {
			d, err := time.ParseDuration(stale)
			if err != nil || d < 0 {
				u.fail(w, r, id, domain.ErrInvalid)
				return
			}
			e.StaleAfter = home.Duration(d)
		}
		if e.Label == "" {
			e.Label = e.EntityID
		}
		if utf8.RuneCountInString(e.Label) > 100 {
			u.fail(w, r, id, domain.ErrInvalid.WithMessage(i18n.T("Název je delší než 100 znaků.")))
			return
		}
		if i >= 0 {
			e.Unit = list[i].Unit // set by hand or by the installer
			changed[i] = e
		} else {
			added = append(added, e)
		}
	}
	result := []home.Entity{}
	touched := map[string]bool{} // entities this save writes
	for i, e := range list {
		if next, ok := changed[i]; ok {
			e, touched[next.EntityID] = next, true
		}
		if !removed[i] {
			result = append(result, e)
		}
	}
	for _, e := range added {
		touched[e.EntityID] = true
		result = append(result, e)
	}
	list = result
	// A list made by hand may name one entity twice; this page never does.
	count := map[string]int{}
	for _, e := range list {
		count[e.EntityID]++
		if touched[e.EntityID] && count[e.EntityID] > 1 {
			u.fail(w, r, id, domain.ErrInvalid.WithMessage(fmt.Sprintf(i18n.T("Entita %s je vybraná dvakrát. Jednu z nich odškrtněte."), e.EntityID)))
			return
		}
	}
	used := map[string]bool{}
	for _, e := range list {
		if e.Alias == "" {
			continue
		}
		if used[e.Alias] {
			u.fail(w, r, id, domain.ErrInvalid.WithMessage(fmt.Sprintf(i18n.T("Zkratka %q je použitá dvakrát. Vraťte se a jednu přejmenujte."), e.Alias)))
			return
		}
		used[e.Alias] = true
	}
	for i := range list {
		if list[i].Alias == "" {
			list[i].Alias = defaultAlias(list[i].Label, list[i].EntityID, used)
			used[list[i].Alias] = true
		}
		if err := home.CheckEntities(list[i : i+1]); err != nil {
			u.fail(w, r, id, domain.ErrInvalid.WithMessage(fmt.Sprintf(
				i18n.T("Zkratka %q nejde použít: jen malá písmena bez diakritiky, číslice, _ a -, nejvýše 64 znaků."), list[i].Alias)))
			return
		}
	}
	if err := u.cfg.Settings.SaveEntities(list); err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.audited(r, id, "entities.save", "entities")
	page, _ := strconv.Atoi(r.PostFormValue("page"))
	to, _ := url.Parse(entitiesPath(r.PostFormValue("q"), r.PostFormValue("only") == "1", page))
	q := to.Query()
	q.Set("msg", "saved")
	to.RawQuery = q.Encode()
	redirect(w, r, to.String())
}
