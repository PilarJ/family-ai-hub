package web

// The search box in the header of every page. POST only, so that no query ends
// up in an address, the browser history or a log. The script asks for JSON;
// without it the same routes answer with pages.

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"familyhub/internal/core"
	"familyhub/internal/czech"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/search"
	"familyhub/internal/ui"
)

// searchBox is what the header needs to show the box.
type searchBox struct {
	Query   string
	CanSave bool
}

func canSearch(id *domain.Identity) bool {
	return id.CanUseTool(domain.ToolMemorySearch) || id.CanUseTool(domain.ToolTaskList)
}

// canKeep tells whether the person may store a private note.
func canKeep(id *domain.Identity) bool {
	a, err := id.ResolveSpace("")
	return err == nil && a.CanWrite() && id.CanUseTool(domain.ToolMemorySave)
}

// wantsJSON marks requests of the script.
func wantsJSON(r *http.Request) bool { return r.Header.Get("Accept") == "application/json" }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v) // the reader is gone if this fails
}

type searchItem struct {
	Href string `json:"href"`
	Text string `json:"text"`
	Meta string `json:"meta"`
	When string `json:"when"`
}

type searchView struct {
	Query  string
	Space  string // the chosen space, empty = all
	Spaces []spaceOption
	Items  []searchItem
	Notice string // why there is nothing to show
	Capped bool   // there may be more than shown
}

// find runs the search and words what the person should know.
func (u *UI) find(r *http.Request, id *domain.Identity, q domain.SearchQuery) (searchView, error) {
	text := q.Text
	v := searchView{Query: text, Space: q.Space, Spaces: spaces(id, readable), Items: []searchItem{}}
	switch {
	case strings.TrimSpace(text) == "":
		v.Notice = i18n.T("Napište, co hledáte.")
		return v, nil
	case utf8.RuneCountInString(text) > domain.MaxQuickRunes:
		v.Notice = i18n.T("Hledání bere nejvýš 200 znaků. Delší text můžete uložit jako poznámku.")
		return v, nil
	case len(czech.NewQuery(text, 1).Terms()) == 0:
		v.Notice = i18n.T("Jen z těchto slov se hledat nedá. Přidejte nějaké konkrétnější.")
		return v, nil
	}
	var more []domain.SearchSource
	if u.cfg.Modules != nil {
		more = append(more, core.Search{Runner: u.cfg.Modules})
	}
	hits, err := search.Find(r.Context(), id, q, u.cfg.Memories, u.cfg.Tasks, more...)
	if err != nil {
		return v, err
	}
	names := spaceNames(id)
	for _, h := range hits {
		item := searchItem{Text: h.Text}
		kind := i18n.T("Poznámka")
		if h.Kind == domain.HitTask {
			kind, item.Href = i18n.T("Úkol"), "/tasks/"+url.PathEscape(h.ID)
		} else if k := core.KindOf(h.Kind); k.Name != "" {
			kind, item.Href = k.Label, recordPath(h.Kind, h.ID)
		} else {
			item.Href = "/memories/" + url.PathEscape(h.ID)
		}
		parts := []string{kind, names[h.Space]}
		switch {
		case h.Kind == domain.HitTask:
			parts = append(parts, stateLabels[domain.TaskState(h.State)])
		case h.State == "archived":
			parts = append(parts, i18n.T("v archivu"))
		case h.State != "":
			parts = append(parts, i18n.T("návrh k potvrzení"))
		}
		item.Meta, item.When = strings.Join(parts, " · "), ui.LocalTime(h.At)
		v.Items = append(v.Items, item)
	}
	v.Capped = len(v.Items) == domain.MaxQuickLimit
	if len(v.Items) == 0 {
		v.Notice = i18n.T("Nic jsme nenašli.")
	}
	return v, nil
}

func (u *UI) searchPage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	if !u.need(w, r, id, canSearch(id) || u.cfg.Modules != nil) {
		return
	}
	u.render(w, r, id, http.StatusOK, "search", i18n.T("Hledání"), "", searchView{Notice: i18n.T("Napište do políčka nahoře, co hledáte.")})
}

func (u *UI) searchSubmit(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	if !u.need(w, r, id, canSearch(id) || u.cfg.Modules != nil) {
		return
	}
	q := domain.SearchQuery{Text: r.PostFormValue("q")}
	if !wantsJSON(r) {
		// The page shows as many as one search gives and can be narrowed.
		q.Limit, q.Space = domain.MaxQuickLimit, r.PostFormValue("space")
	}
	v, err := u.find(r, id, q)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	if wantsJSON(r) {
		notice := v.Notice
		if notice == "" {
			notice = i18n.T("Nalezeno: ") + strconv.Itoa(len(v.Items))
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": v.Items, "notice": notice})
		return
	}
	p := u.page(r, id, i18n.T("Hledání"), "", "", v)
	data := p.Data.(view)
	if data.Search != nil {
		data.Search.Query = v.Query
	}
	ui.Render(w, u.pages["search"], http.StatusOK, p)
}

// searchSave keeps the typed text as a private note.
func (u *UI) searchSave(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	if !u.need(w, r, id, canKeep(id)) {
		return
	}
	text := formText(r, "text")
	if err := checkText(text); err != nil {
		u.fail(w, r, id, err)
		return
	}
	m, err := u.cfg.Memories.Save(r.Context(), id, domain.MemoryInput{Text: text, Source: "web"})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	href := "/memories/" + url.PathEscape(m.ID)
	if wantsJSON(r) {
		writeJSON(w, http.StatusOK, map[string]string{"href": href, "message": i18n.T("Uloženo do vašich soukromých poznámek.")})
		return
	}
	redirect(w, r, href+"?msg=saved")
}
