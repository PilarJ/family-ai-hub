package web

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/inventory"
	"familyhub/internal/lists"
	"familyhub/internal/ops"
)

func init() {
	registerModule(webModule{
		Key: domain.ModInventory, Href: "/inventory", Label: i18n.T("Inventář"), Tool: "inventory_find", Order: 80,
		Pages: []string{"inventory_list", "inventory_item"},
		Routes: func(u *UI, on func(string, handler)) {
			on("GET /inventory", u.inventoryList)
			on("POST /inventory", u.inventoryCreate)
			on("GET /inventory/{id}", u.inventoryItem)
			on("POST /inventory/{id}", u.inventoryUpdate)
			on("POST /inventory/{id}/move", u.inventoryAct("inventory_move", "to"))
			on("POST /inventory/{id}/lend", u.inventoryAct("inventory_lend", "to", "return_on"))
			on("POST /inventory/{id}/return", u.inventoryAct("inventory_return"))
		},
		Today: inventoryToday,
	})
}

func inventoryToday(u *UI, r *http.Request, id *domain.Identity) (*todayCard, error) {
	list, err := ops.Run[inventory.List](r.Context(), u.cfg.Modules, id, "inventory_find", map[string]any{"lent": true})
	if err != nil {
		return nil, err
	}
	today := u.today()
	soon := u.cfg.Modules.Env.Now().In(u.cfg.Modules.Location).AddDate(0, 0, 7).Format("2006-01-02")
	card := &todayCard{Title: i18n.T("Půjčené věci"), Href: "/inventory"}
	for _, i := range list.Items {
		if i.ReturnOn == nil || i.ReturnOn.String() > soon {
			continue
		}
		tone := "warn"
		if i.ReturnOn.String() < today {
			tone = "bad"
		}
		card.Items = append(card.Items, todayItem{Text: i.Title, Meta: i18n.T("půjčeno: ") + i.LentTo + i18n.T(", vrátit ") + i.ReturnOn.String(),
			Href: "/inventory/" + i.ID, Tone: tone})
	}
	if len(card.Items) == 0 {
		return nil, nil
	}
	return card, nil
}

type inventoryListView struct {
	Items  []inventory.Item
	Places []inventory.Item
	Types  []option
	Spaces []spaceOption
	Query  string
	May    bool
	Key    string
}

// places are what something can be put into.
func places(items []inventory.Item, except string) (out []inventory.Item) {
	for _, i := range items {
		if i.Type != "thing" && i.ID != except {
			out = append(out, i)
		}
	}
	return out
}

func writableSpaces(id *domain.Identity) []spaceOption {
	return spaces(id, func(a domain.Access) bool { return a.CanWrite() && a.Space.Kind != domain.SpaceWork })
}

func (u *UI) inventoryList(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	v := inventoryListView{Query: r.URL.Query().Get("q"), Key: formKey(), Spaces: writableSpaces(id),
		May: u.cfg.Modules.May(r.Context(), id, "inventory_create")}
	all, err := ops.Run[inventory.List](r.Context(), u.cfg.Modules, id, "inventory_find", map[string]any{})
	v.Items, v.Places = all.Items, places(all.Items, "")
	if err == nil && v.Query != "" {
		var found inventory.List
		found, err = ops.Run[inventory.List](r.Context(), u.cfg.Modules, id, "inventory_find", map[string]any{"query": v.Query})
		v.Items = found.Items
	}
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	for _, t := range inventory.Types {
		v.Types = append(v.Types, option{t, inventory.TypeNames[t]})
	}
	u.render(w, r, id, http.StatusOK, "inventory_list", i18n.T("Inventář"), domain.ModInventory, v)
}

func (u *UI) inventoryCreate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	args, err := formArgs(r, []string{"name", "type", "in", "space", "note"}, []string{"quantity"})
	var saved inventory.Saved
	if err == nil {
		args["aliases"] = commaList(formText(r, "aliases"))
		saved, err = ops.Run[inventory.Saved](r.Context(), u.cfg.Modules, id, "inventory_create", args)
	}
	if err == nil && saved.Question != nil {
		err = domain.ErrInvalid.WithMessage(saved.Question.Question)
	}
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, "/inventory/"+url.PathEscape(saved.Item.ID)+"?msg=saved")
}

type inventoryItemView struct {
	Card   inventory.Card
	Places []inventory.Item
	Files  []core.File
	May    bool
	Today  string
}

func (u *UI) inventoryItem(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	card, err := ops.Run[inventory.Card](r.Context(), u.cfg.Modules, id, "inventory_get", map[string]any{"id": r.PathValue("id")})
	v := inventoryItemView{Card: card, Today: u.today()}
	if err == nil {
		v.Files, err = u.filesOf(r, id, card.ID)
	}
	if err == nil && card.Writable {
		var all inventory.List
		all, err = ops.Run[inventory.List](r.Context(), u.cfg.Modules, id, "inventory_find", map[string]any{})
		v.Places = places(all.Items, card.ID)
		v.May = u.cfg.Modules.May(r.Context(), id, "inventory_update")
	}
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.render(w, r, id, http.StatusOK, "inventory_item", card.Title, domain.ModInventory, v)
}

func (u *UI) inventoryUpdate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	f := r.PostFormValue
	quantity, err := strconv.Atoi(formText(r, "quantity"))
	if err != nil {
		u.fail(w, r, id, domain.ErrInvalid.WithMessage(i18n.T("Množství napište číslicemi.")))
		return
	}
	in := map[string]any{"id": r.PathValue("id"), "version": formVersion(r), "name": f("name"),
		"aliases": commaList(f("aliases")), "quantity": quantity, "unit": f("unit"), "note": f("note"), "quiet": f("quiet") != "",
		"archived": f("archived") != ""}
	card, err := ops.Run[inventory.Card](r.Context(), u.cfg.Modules, id, "inventory_get", map[string]any{"id": r.PathValue("id")})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	onlyChanged(r, in, map[string]string{"name": oneLine(card.Title), "aliases": oneLine(strings.Join(card.Aliases, ", ")),
		"unit": oneLine(lists.UnitName(card.Unit, float64(card.Quantity))), "note": card.Note})
	u.albumDone(w, r, id, "inventory_update", in, "/inventory/"+url.PathEscape(r.PathValue("id")))
}

// inventoryAct runs an operation about the item of the page.
func (u *UI) inventoryAct(op string, fields ...string) handler {
	return func(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
		args := map[string]any{"item": r.PathValue("id"), "request_id": r.PostFormValue("request_id")}
		for _, name := range fields {
			if v := formText(r, name); v != "" {
				args[name] = v
			}
		}
		if v := formVersion(r); v != 0 {
			args["version"] = v
		}
		u.albumDone(w, r, id, op, args, "/inventory/"+url.PathEscape(r.PathValue("id")))
	}
}
