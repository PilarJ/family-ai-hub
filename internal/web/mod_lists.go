package web

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/lists"
	"familyhub/internal/ops"
)

func init() {
	registerModule(webModule{
		Key: domain.ModLists, Href: "/lists", Label: i18n.T("Nákup"), Main: true, Tool: "list_list", Order: 30,
		Pages:  []string{"lists_all", "lists_one", "lists_item", "lists_history"},
		Routes: listRoutes,
		Today:  listsToday,
	})
}

func listRoutes(u *UI, on func(string, handler)) {
	on("GET /lists", u.listsAll)
	on("POST /lists", u.listCreate)
	on("GET /lists/{id}", u.listOne)
	on("GET /lists/{id}/history", u.listHistory)
	on("POST /lists/{id}/add", u.listAdd)
	on("POST /lists/{id}/check", u.listMove("list_item_check"))
	on("POST /lists/{id}/uncheck", u.listMove("list_item_uncheck"))
	on("POST /lists/{id}/undo", u.listUndo)
	on("POST /lists/{id}/merge", u.listMerge)
	on("POST /lists/{id}/settings", u.listSettings)
	on("GET /list-items/{id}", u.listItem)
	on("POST /list-items/{id}", u.listItemSave)
	on("POST /list-items/{id}/remove", u.listItemRemove)
}

func listPath(id string) string { return "/lists/" + url.PathEscape(id) }

// things is "1 věc", "2 věci", "5 věcí".
func things(n int) string {
	switch {
	case n == 1:
		return i18n.T("1 věc")
	case n >= 2 && n <= 4:
		return fmt.Sprintf(i18n.T("%d věci"), n)
	}
	return fmt.Sprintf(i18n.T("%d věcí"), n)
}

func listsToday(u *UI, r *http.Request, id *domain.Identity) (*todayCard, error) {
	all, err := ops.Run[lists.Lists](r.Context(), u.cfg.Modules, id, "list_list", map[string]any{})
	if err != nil {
		return nil, err
	}
	card := &todayCard{Title: i18n.T("Nákup"), Href: "/lists", Empty: i18n.T("Nic k nakoupení.")}
	for _, l := range all.Items {
		if l.Open > 0 {
			card.Items = append(card.Items, todayItem{Text: l.Title, Meta: things(l.Open), Href: listPath(l.ID)})
		}
	}
	return card, nil
}

type listsView struct {
	Lists    []lists.Summary
	Spaces   []spaceOption
	Archived bool
	Key      string
}

func (u *UI) listsAll(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	v := listsView{Archived: r.URL.Query().Get("archived") == "1", Key: "web-" + rand.Text(),
		Spaces: spaces(id, func(a domain.Access) bool { return a.CanWrite() && a.Space.Kind != domain.SpaceWork })}
	all, err := ops.Run[lists.Lists](r.Context(), u.cfg.Modules, id, "list_list", map[string]any{"archived": v.Archived})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	v.Lists = all.Items
	u.render(w, r, id, http.StatusOK, "lists_all", i18n.T("Nákupní seznamy"), domain.ModLists, v)
}

func (u *UI) listCreate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	l, err := ops.Run[lists.Summary](r.Context(), u.cfg.Modules, id, "list_create",
		map[string]any{"name": formText(r, "name"), "space": r.PostFormValue("space"), "request_id": r.PostFormValue("key")})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, listPath(l.ID)+"?msg=saved")
}

type listSection struct {
	Name  string
	Items []lists.Item
}

type shoppingView struct {
	L                 lists.List
	Sections          []listSection
	Bought            []lists.Item
	Similar           [][]lists.Item
	CanShop, CanWrite bool
	Archived          bool
	Key               string
	// At is when the page was made: taking back the last batch from it does
	// not touch what was done since.
	At string
}

func (u *UI) listOne(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	u.renderList(w, r, id, r.PathValue("id"), http.StatusOK, "")
}

// staleMessage is shown with the fresh state when a button was pressed on a page
// that somebody else's change made old.
var staleMessage = i18n.T("Mezitím to někdo změnil, nic se nezapsalo. Tady je aktuální stav, zkontrolujte ho a potvrďte znovu.")

// conflict is the message of an error that is answered with the fresh state.
func conflict(err error) (string, bool) {
	e := domain.AsError(err)
	switch {
	case e.Code == domain.ErrVersionConflict.Code:
		return staleMessage, true
	case e.Status == http.StatusConflict:
		return e.Message, true
	}
	return "", false
}

func (u *UI) renderList(w http.ResponseWriter, r *http.Request, id *domain.Identity, list string, status int, problem string) {
	l, err := ops.Run[lists.List](r.Context(), u.cfg.Modules, id, "list_get", map[string]any{"id": list})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	a, _ := id.RoleIn(l.SpaceID)
	v := shoppingView{L: l, CanWrite: l.Writable, CanShop: l.Writable || a.Role == domain.RoleMember,
		Archived: l.ArchivedAt != nil, Key: "web-" + rand.Text(),
		At: u.cfg.Modules.Env.Now().Format(time.RFC3339Nano)}
	for _, i := range l.Items {
		if i.State != lists.Open {
			v.Bought = append(v.Bought, i)
			continue
		}
		if n := len(v.Sections); n == 0 || v.Sections[n-1].Name != i.Section {
			v.Sections = append(v.Sections, listSection{Name: i.Section})
		}
		s := &v.Sections[len(v.Sections)-1]
		s.Items = append(s.Items, i)
	}
	if v.CanWrite {
		v.Similar = lists.Similar(l.Items)
	}
	u.renderProblem(w, r, id, status, "lists_one", l.Title, domain.ModLists, problem, v)
}

// listAdd takes one line, or several separated by commas.
func (u *UI) listAdd(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	var items []lists.ItemIn
	for _, line := range strings.Split(strings.ReplaceAll(formText(r, "text"), "\n", ", "), ", ") {
		if line = strings.TrimSpace(line); line != "" {
			items = append(items, lists.ItemIn{Text: line, Section: formText(r, "section")})
		}
	}
	list := r.PathValue("id")
	_, err := ops.Run[lists.Added](r.Context(), u.cfg.Modules, id, "list_item_add",
		map[string]any{"list": list, "items": items, "request_id": r.PostFormValue("key")})
	u.listDone(w, r, id, list, err)
}

func (u *UI) listDone(w http.ResponseWriter, r *http.Request, id *domain.Identity, list string, err error) {
	if problem, ok := conflict(err); ok {
		u.renderList(w, r, id, list, http.StatusConflict, problem)
		return
	}
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, listPath(list)+"?msg=saved")
}

func (u *UI) listMove(op string) handler {
	return func(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
		// A form that arrives late finds another version and changes nothing.
		in := map[string]any{"ids": r.PostForm["id"], "request_id": r.PostFormValue("request_id")}
		if v := formVersion(r); v != 0 {
			in["version"] = v
		}
		_, err := ops.Run[lists.Changed](r.Context(), u.cfg.Modules, id, op, in)
		u.listDone(w, r, id, r.PathValue("id"), err)
	}
}

func (u *UI) listUndo(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	// The batch the page showed; a form without one must not pick another.
	batch, err := strconv.ParseInt(r.PostFormValue("batch"), 10, 64)
	if err != nil || batch == 0 {
		u.renderList(w, r, id, r.PathValue("id"), http.StatusConflict, staleMessage)
		return
	}
	ch, err := ops.Run[lists.Changed](r.Context(), u.cfg.Modules, id, "list_item_uncheck",
		map[string]any{"list": r.PathValue("id"), "at": r.PostFormValue("at"), "batch": batch, "request_id": r.PostFormValue("key")})
	// Everything it meant was changed later: show how it is now.
	if err == nil && len(ch.Items) > 0 && !slices.ContainsFunc(ch.Items, func(i lists.Item) bool { return i.State == lists.Open }) {
		u.renderList(w, r, id, r.PathValue("id"), http.StatusConflict, staleMessage)
		return
	}
	u.listDone(w, r, id, r.PathValue("id"), err)
}

func (u *UI) listMerge(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	var versions []int
	for _, s := range r.PostForm["version"] {
		v, _ := strconv.Atoi(s)
		versions = append(versions, v)
	}
	_, err := ops.Run[lists.Item](r.Context(), u.cfg.Modules, id, "list_item_merge",
		map[string]any{"ids": r.PostForm["id"], "versions": versions})
	u.listDone(w, r, id, r.PathValue("id"), err)
}

func (u *UI) listSettings(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	in := map[string]any{"id": r.PathValue("id"), "version": formVersion(r)}
	if name := formText(r, "name"); name != "" {
		in["name"] = name
	}
	if a := r.PostFormValue("archived"); a != "" {
		in["archived"] = a == "1"
	}
	err := u.cfg.Modules.Within(r.Context(), id, "list_get", "", ops.Read, func(c *ops.Call) error {
		l, err := lists.Get(r.Context(), c, r.PathValue("id"))
		onlyChanged(r, in, map[string]string{"name": oneLine(l.Title)})
		return err
	})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	_, err = ops.Run[lists.Summary](r.Context(), u.cfg.Modules, id, "list_update", in)
	u.listDone(w, r, id, r.PathValue("id"), err)
}

type listItemView struct {
	I        lists.Item
	Quantity string
	Unit     string
	CanWrite bool
}

func (u *UI) loadItem(ctx context.Context, id *domain.Identity, itemID string) (it lists.Item, err error) {
	err = u.cfg.Modules.Within(ctx, id, "list_get", "", ops.Read, func(c *ops.Call) (err error) {
		it, err = lists.GetItem(ctx, c, itemID)
		return err
	})
	return it, err
}

func quantityText(q *float64) string {
	if q == nil {
		return ""
	}
	return i18n.Decimal(strconv.FormatFloat(*q, 'f', -1, 64))
}

// shownUnit is the unit as the form of an item shows it and sends it back.
func shownUnit(it lists.Item) string {
	q := 0.0
	if it.Quantity != nil {
		q = *it.Quantity
	}
	return lists.UnitName(it.Unit, q)
}

func (u *UI) listItem(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	u.renderItem(w, r, id, http.StatusOK, "")
}

func (u *UI) renderItem(w http.ResponseWriter, r *http.Request, id *domain.Identity, status int, problem string) {
	it, err := u.loadItem(r.Context(), id, r.PathValue("id"))
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.renderProblem(w, r, id, status, "lists_item", it.Title, domain.ModLists, problem,
		listItemView{I: it, Quantity: quantityText(it.Quantity), Unit: shownUnit(it), CanWrite: it.Writable})
}

// listItemSave sends only what differs, so that moving an item to a section does
// not count as a change of its amount.
func (u *UI) listItemSave(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	it, err := u.loadItem(r.Context(), id, r.PathValue("id"))
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	in := map[string]any{"id": it.ID, "version": formVersion(r)}
	for name, have := range map[string]string{"name": oneLine(it.Title), "unit": oneLine(shownUnit(it)), "section": oneLine(it.Section), "note": oneLine(it.Note)} {
		if v := formText(r, name); v != have && (name != "name" || v != "") {
			in[name] = v
		}
	}
	if v := formText(r, "quantity"); v != quantityText(it.Quantity) {
		q := 0.0
		if v != "" {
			if q, err = strconv.ParseFloat(strings.Replace(v, ",", ".", 1), 64); err != nil || q < 0 || q != q {
				u.fail(w, r, id, domain.ErrInvalid.WithMessage(i18n.T("Množství napište číslem.")))
				return
			}
		}
		in["quantity"] = q
	}
	_, err = ops.Run[lists.Item](r.Context(), u.cfg.Modules, id, "list_item_update", in)
	if problem, ok := conflict(err); ok {
		u.renderItem(w, r, id, http.StatusConflict, problem)
		return
	}
	u.listDone(w, r, id, it.ListID, err)
}

func (u *UI) listItemRemove(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	ch, err := ops.Run[lists.Changed](r.Context(), u.cfg.Modules, id, "list_item_remove",
		map[string]any{"ids": []string{r.PathValue("id")}, "version": formVersion(r)})
	if problem, ok := conflict(err); ok {
		u.renderItem(w, r, id, http.StatusConflict, problem)
		return
	}
	if err != nil || len(ch.Items) == 0 {
		u.fail(w, r, id, err)
		return
	}
	u.listDone(w, r, id, ch.Items[0].ListID, nil)
}

var listActions = map[string]string{
	"created": i18n.T("přidáno"), "quantity": i18n.T("upraveno množství"), "updated": i18n.T("upraveno"), "checked": i18n.T("koupeno"),
	"unchecked": i18n.T("vráceno na seznam"), "removed": i18n.T("odstraněno"), "merged": i18n.T("sloučeno"),
}

type listHistoryView struct {
	Path    string
	Entries []lists.Entry
}

func (u *UI) listHistory(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	v := listHistoryView{Path: listPath(r.PathValue("id"))}
	err := u.cfg.Modules.Within(r.Context(), id, "list_get", "", ops.Read, func(c *ops.Call) (err error) {
		v.Entries, err = lists.History(r.Context(), c, r.PathValue("id"))
		return err
	})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	for i := range v.Entries {
		if s := listActions[v.Entries[i].Action]; s != "" {
			v.Entries[i].Action = s
		}
	}
	u.render(w, r, id, http.StatusOK, "lists_history", i18n.T("Historie seznamu"), domain.ModLists, v)
}
