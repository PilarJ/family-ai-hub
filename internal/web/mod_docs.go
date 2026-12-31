package web

import (
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"familyhub/internal/core"
	"familyhub/internal/docs"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"
	"familyhub/internal/todo"
)

func init() {
	registerModule(webModule{
		Key: domain.ModDocs, Href: "/docs", Label: i18n.T("Doklady a záruky"), Tool: "doc_list", Order: 90,
		Pages: []string{"docs_list", "docs_one", "docs_warranties", "docs_warranty"},
		Routes: func(u *UI, on func(string, handler)) {
			on("GET /docs", u.docList)
			on("POST /docs", u.docCreate)
			on("GET /docs/{id}", u.docOne)
			on("POST /docs/{id}", u.docUpdate)
			on("POST /docs/{id}/number", u.docNumber)
			on("POST /docs/{id}/replace", u.docReplace)
			on("GET /warranties", u.warrantyList)
			on("POST /warranties", u.warrantyCreate)
			on("GET /warranties/{id}", u.warrantyOne)
			on("POST /warranties/{id}", u.warrantyUpdate)
			on("POST /warranties/{id}/claims", u.warrantyClaim)
			on("POST /warranties/{id}/claim-steps", u.warrantyStep)
			on("POST /warranties/{id}/replace", u.warrantyReplace)
			on("POST /warranties/{id}/task", u.warrantyTask)
		},
		Today: docsToday,
	})
}

func docsToday(u *UI, r *http.Request, id *domain.Identity) (*todayCard, error) {
	list, err := ops.Run[docs.DocList](r.Context(), u.cfg.Modules, id, "doc_list", map[string]any{"ending_days": 30})
	if err != nil {
		return nil, err
	}
	ending, err := ops.Run[docs.WarrantyList](r.Context(), u.cfg.Modules, id, "warranty_list", map[string]any{"ending_days": 30})
	if err != nil {
		return nil, err
	}
	card := &todayCard{Title: i18n.T("Brzy končí"), Href: "/docs"}
	for _, d := range list.Items {
		meta, tone := "", "warn"
		if d.ValidTo != nil {
			meta = i18n.T("platí do ") + d.ValidTo.String()
			if d.DaysLeft != nil && *d.DaysLeft < 0 {
				meta, tone = i18n.T("platnost skončila"), "bad"
			}
		}
		if d.NoticeBy != nil {
			meta = strings.TrimPrefix(meta+i18n.T(", vypovědět do ")+d.NoticeBy.String(), ", ")
		}
		card.Items = append(card.Items, todayItem{Text: d.Title, Meta: meta, Href: "/docs/" + d.ID, Tone: tone})
	}
	for _, w := range ending.Items {
		card.Items = append(card.Items, todayItem{Text: i18n.T("Záruka: ") + w.Title, Meta: until() + w.ValidTo.String(), Href: "/warranties/" + w.ID, Tone: "warn"})
	}
	if len(card.Items) == 0 {
		return nil, nil
	}
	return card, nil
}

type docListView struct {
	Items  []docs.Document
	Types  []option
	Spaces []spaceOption
	May    bool
	Key    string
	All    bool
}

var docTexts = []string{"number", "issuer", "issued_on", "valid_to", "notice_by", "note"}

func docTypes() (out []option) {
	for _, t := range docs.Types {
		out = append(out, option{t, docs.TypeNames[t]})
	}
	return out
}

func (u *UI) docList(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	v := docListView{Types: docTypes(), Spaces: writableSpaces(id), Key: formKey(), All: r.URL.Query().Get("all") == "1",
		May: u.cfg.Modules.May(r.Context(), id, "doc_create")}
	list, err := ops.Run[docs.DocList](r.Context(), u.cfg.Modules, id, "doc_list", map[string]any{"all": v.All, "query": r.URL.Query().Get("q")})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	v.Items = list.Items
	u.render(w, r, id, http.StatusOK, "docs_list", i18n.T("Doklady"), domain.ModDocs, v)
}

// leadForm reads "30, 7"; an empty field keeps the default.
func leadForm(r *http.Request, args map[string]any) error {
	raw := commaList(formText(r, "lead_days"))
	if len(raw) == 0 {
		return nil
	}
	days := []int{}
	for _, s := range raw {
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil {
			return domain.ErrInvalid.WithMessage(i18n.T("Předstihy napište jako čísla dní oddělená čárkou."))
		}
		days = append(days, n)
	}
	args["lead_days"] = days
	return nil
}

func (u *UI) docCreate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	args, err := formArgs(r, append([]string{"type", "title", "person", "about", "space"}, docTexts...), nil)
	if err == nil {
		err = leadForm(r, args)
	}
	var saved docs.DocSaved
	if err == nil {
		saved, err = ops.Run[docs.DocSaved](r.Context(), u.cfg.Modules, id, "doc_create", args)
	}
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, "/docs/"+url.PathEscape(saved.ID)+"?msg=saved")
}

type docView struct {
	D      docs.Document
	Files  []core.File
	Spaces []spaceOption
	Types  []option
	Leads  string
	Number string // only after it was asked for
	May    bool
	Author bool
}

func leadText(days []int) string {
	out := make([]string, len(days))
	for i, d := range days {
		out[i] = strconv.Itoa(d)
	}
	return strings.Join(out, ", ")
}

// author tells whether the caller made the record.
func (u *UI) author(r *http.Request, id *domain.Identity, tool, objectID string) (bool, error) {
	var mine bool
	err := u.cfg.Modules.Within(r.Context(), id, tool, "", ops.Read, func(c *ops.Call) error {
		o, err := core.Load(r.Context(), c, "", objectID)
		mine = o.AuthorID == id.Principal.ID
		return err
	})
	return mine, err
}

func (u *UI) showDoc(w http.ResponseWriter, r *http.Request, id *domain.Identity, number string) {
	d, err := ops.Run[docs.Document](r.Context(), u.cfg.Modules, id, "doc_get", map[string]any{"id": r.PathValue("id")})
	v := docView{D: d, Number: number, Spaces: writableSpaces(id), Types: docTypes(), Leads: leadText(d.LeadDays)}
	if err == nil {
		v.Files, err = u.filesOf(r, id, d.ID)
	}
	if err == nil {
		v.Author, err = u.author(r, id, "doc_get", d.ID)
	}
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	v.May = d.Writable && u.cfg.Modules.May(r.Context(), id, "doc_update")
	u.render(w, r, id, http.StatusOK, "docs_one", d.Title, domain.ModDocs, v)
}

func (u *UI) docOne(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	u.showDoc(w, r, id, "")
}

func (u *UI) docNumber(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	n, err := ops.Run[docs.Number](r.Context(), u.cfg.Modules, id, "doc_number", map[string]any{"id": r.PathValue("id")})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.showDoc(w, r, id, n.Number)
}

func docPage(r *http.Request) string { return "/docs/" + url.PathEscape(r.PathValue("id")) }

func (u *UI) docUpdate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	f := r.PostFormValue
	args := map[string]any{"id": r.PathValue("id"), "version": formVersion(r), "title": f("title"), "type": f("type"), "person": f("person"),
		"issuer": f("issuer"), "issued_on": f("issued_on"), "valid_to": f("valid_to"), "notice_by": f("notice_by"), "note": f("note"),
		"archived": f("archived") != ""}
	// The number is never sent to the page, so an empty field keeps it.
	if v := formText(r, "number"); v != "" {
		args["number"] = v
	}
	if v := f("space"); v != "" && v != f("was_space") {
		args["space"] = v
	}
	err := leadForm(r, args)
	var d docs.Document
	if err == nil {
		d, err = ops.Run[docs.Document](r.Context(), u.cfg.Modules, id, "doc_get", map[string]any{"id": r.PathValue("id")})
	}
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	onlyChanged(r, args, map[string]string{"title": oneLine(d.Title), "person": oneLine(d.Person), "issuer": oneLine(d.Issuer), "note": d.Note})
	u.albumDone(w, r, id, "doc_update", args, docPage(r))
}

func (u *UI) docReplace(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	args, err := formArgs(r, append([]string{"title"}, docTexts...), nil)
	var saved docs.DocSaved
	if err == nil {
		args["id"] = r.PathValue("id")
		saved, err = ops.Run[docs.DocSaved](r.Context(), u.cfg.Modules, id, "doc_replace", args)
	}
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, "/docs/"+url.PathEscape(saved.ID)+"?msg=saved")
}

type warrantyListView struct {
	Items    []docs.Warranty
	Invoices []docs.Document
	Spaces   []spaceOption
	May      bool
	Key      string
}

func (u *UI) warrantyList(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	v := warrantyListView{Spaces: writableSpaces(id), Key: formKey(), May: u.cfg.Modules.May(r.Context(), id, "warranty_create")}
	list, err := ops.Run[docs.WarrantyList](r.Context(), u.cfg.Modules, id, "warranty_list", map[string]any{"all": r.URL.Query().Get("all") == "1"})
	v.Items = list.Items
	if err == nil {
		var inv docs.DocList
		inv, err = ops.Run[docs.DocList](r.Context(), u.cfg.Modules, id, "doc_list", map[string]any{"type": "invoice"})
		v.Invoices = inv.Items
	}
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.render(w, r, id, http.StatusOK, "docs_warranties", i18n.T("Záruky"), domain.ModDocs, v)
}

// warrantyRun runs a change of a warranty; a question is shown to the person.
func (u *UI) warrantyRun(w http.ResponseWriter, r *http.Request, id *domain.Identity, op string, args map[string]any, err error) {
	var saved docs.WarrantySaved
	if err == nil {
		saved, err = ops.Run[docs.WarrantySaved](r.Context(), u.cfg.Modules, id, op, args)
	}
	if err == nil && saved.Question != "" {
		err = domain.ErrInvalid.WithMessage(saved.Question)
	}
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, "/warranties/"+url.PathEscape(saved.Warranty.ID)+"?msg=saved")
}

func endFields(r *http.Request, args map[string]any) {
	if r.PostFormValue("end_unknown") != "" {
		args["end_unknown"] = true
	}
	if r.PostFormValue("keep_end") != "" {
		args["keep_end"] = true
	}
}

func months(args map[string]any) {
	if n, ok := args["months"].(float64); ok {
		args["months"] = int(n)
	}
}

func (u *UI) warrantyCreate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	args, err := formArgs(r, []string{"name", "asset", "invoice", "purchased_on", "shop", "serial", "conditions", "valid_to", "space"}, []string{"months"})
	if err == nil {
		months(args)
		endFields(r, args)
		err = leadForm(r, args)
	}
	u.warrantyRun(w, r, id, "warranty_create", args, err)
}

type warrantyView struct {
	W        docs.Warranty
	Files    []core.File
	Invoices []docs.Document
	Spaces   []spaceOption
	Leads    string
	May      bool
	Author   bool
	CanTask  bool
}

func (u *UI) warrantyOne(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	wr, err := ops.Run[docs.Warranty](r.Context(), u.cfg.Modules, id, "warranty_get", map[string]any{"id": r.PathValue("id")})
	v := warrantyView{W: wr, Spaces: writableSpaces(id), Leads: leadText(wr.LeadDays)}
	if err == nil {
		v.Files, err = u.filesOf(r, id, wr.ID)
	}
	if err == nil {
		v.Author, err = u.author(r, id, "warranty_get", wr.ID)
	}
	if err == nil {
		var inv docs.DocList
		inv, err = ops.Run[docs.DocList](r.Context(), u.cfg.Modules, id, "doc_list", map[string]any{"type": "invoice"})
		v.Invoices = inv.Items
		// A retired or replaced invoice is still the one that is linked.
		if now := wr.Invoice; err == nil && now != nil && !slices.ContainsFunc(v.Invoices, func(d docs.Document) bool { return d.ID == now.ID }) {
			var d docs.Document
			d.ID, d.Title = now.ID, now.Title
			v.Invoices = append(v.Invoices, d)
		}
	}
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	v.May = wr.Writable && u.cfg.Modules.May(r.Context(), id, "warranty_update")
	v.CanTask = v.May && u.cfg.Modules.May(r.Context(), id, "todo_create")
	u.render(w, r, id, http.StatusOK, "docs_warranty", wr.Title, domain.ModDocs, v)
}

func (u *UI) warrantyUpdate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	f := r.PostFormValue
	args := map[string]any{"id": r.PathValue("id"), "version": formVersion(r), "name": f("name"), "purchased_on": f("purchased_on"),
		"shop": f("shop"), "serial": f("serial"), "conditions": f("conditions"), "valid_to": f("valid_to"),
		"archived": f("archived") != ""}
	if v := f("space"); v != "" && v != f("was_space") {
		args["space"] = v
	}
	// Sent only when changed: an invoice the person is not shown stays.
	if v := f("invoice"); v != f("was_invoice") {
		args["invoice"] = v
	}
	err := leadForm(r, args)
	var wr docs.Warranty
	if err == nil {
		wr, err = ops.Run[docs.Warranty](r.Context(), u.cfg.Modules, id, "warranty_get", map[string]any{"id": r.PathValue("id")})
	}
	if err == nil {
		onlyChanged(r, args, map[string]string{"name": oneLine(wr.Title), "shop": oneLine(wr.Shop), "serial": oneLine(wr.Serial),
			"conditions": wr.Conditions})
	}
	u.warrantyRun(w, r, id, "warranty_update", args, err)
}

func (u *UI) warrantyClaim(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	args, err := formArgs(r, []string{"problem", "opened_on"}, nil)
	if err == nil {
		args["id"] = r.PathValue("id")
	}
	u.warrantyRun(w, r, id, "warranty_claim_add", args, err)
}

func (u *UI) warrantyStep(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	args, err := formArgs(r, []string{"state", "note"}, nil)
	if err == nil {
		args["id"] = r.PathValue("id")
		args["claim_id"], err = strconv.Atoi(r.PostFormValue("claim_id"))
		if err != nil {
			err = domain.ErrInvalid
		}
	}
	u.warrantyRun(w, r, id, "warranty_claim_step", args, err)
}

func (u *UI) warrantyReplace(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	args, err := formArgs(r, []string{"name", "serial", "replaced_on", "valid_to"}, []string{"months"})
	if err == nil {
		args["id"] = r.PathValue("id")
		months(args)
		endFields(r, args)
	}
	u.warrantyRun(w, r, id, "warranty_replace", args, err)
}

func (u *UI) warrantyTask(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	args, err := formArgs(r, []string{"due"}, nil)
	var t todo.Todo
	if err == nil {
		args["id"] = r.PathValue("id")
		t, err = ops.Run[todo.Todo](r.Context(), u.cfg.Modules, id, "warranty_task", args)
	}
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, "/todos/"+url.PathEscape(t.ID)+"?msg=saved")
}

// until is "do " of an end date; in the service plans the same word means "by".
func until() string {
	if i18n.English {
		return "until "
	}
	return "do "
}
