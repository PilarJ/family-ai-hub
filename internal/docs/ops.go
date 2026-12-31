package docs

import (
	"context"

	"familyhub/internal/agenda"
	"familyhub/internal/assets"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/recur"
)

func init() {
	notify.Register(Kind, notify.Source{Text: documentNotice})
	notify.Register(KindWarranty, notify.Source{Text: warrantyNotice})
	agenda.Register(agenda.Provider{Tool: "doc_list", Items: documentAgenda})
	agenda.Register(agenda.Provider{Tool: "warranty_list", Items: warrantyAgenda})
	assets.RegisterSection(assets.Section{Key: "documents", Title: i18n.T("Doklady a smlouvy"), Tool: "doc_list", Items: documentSection})
	assets.RegisterSection(assets.Section{Key: "warranties", Title: i18n.T("Nákup a záruka"), Tool: "warranty_list", Items: warrantySection})
}

// gone turns a record the recipient no longer sees into silence.
func gone(err error) error {
	if err != nil && domain.AsError(err).Code == domain.ErrNotFound.Code {
		return nil
	}
	return err
}

// A phone gets a general sentence only: a document never says more there.
func documentNotice(ctx context.Context, c *ops.Call, n notify.Notice) (notify.Message, bool, error) {
	d, err := oneDocument(ctx, c, n.ObjectID)
	if err != nil {
		return notify.Message{}, false, gone(err)
	}
	if d.Status != Current {
		return notify.Message{}, false, nil
	}
	body := ""
	if d.ValidTo != nil {
		body = i18n.T("Platí do ") + czDate(*d.ValidTo) + "."
	}
	if d.NoticeBy != nil {
		body += i18n.T(" Vypovědět do ") + czDate(*d.NoticeBy) + "."
	}
	return notify.Message{Title: d.Title, Body: body, URL: agenda.URLOf(Kind, d.ID)}, body != "", nil
}

func warrantyNotice(ctx context.Context, c *ops.Call, n notify.Notice) (notify.Message, bool, error) {
	w, err := oneWarranty(ctx, c, n.ObjectID)
	if err != nil {
		return notify.Message{}, false, gone(err)
	}
	if w.Status != Current || w.ValidTo == nil {
		return notify.Message{}, false, nil
	}
	return notify.Message{Title: i18n.T("Končí záruka: ") + w.Title, Body: i18n.T("Záruka do ") + czDate(*w.ValidTo) + ".",
		URL: agenda.URLOf(KindWarranty, w.ID), Public: w.SpaceKind == domain.SpaceFamily && !w.Quiet}, true, nil
}

func agendaItem(out []agenda.Item, p agenda.Period, kind, id, space, title string, d *recur.Date, version int) []agenda.Item {
	if d == nil || d.Before(p.From) || !d.Before(p.To) {
		return out
	}
	return append(out, agenda.Item{ID: id, Kind: kind, Space: space, Title: title, Date: *d, Version: version,
		URL: agenda.URLOf(kind, id), Section: agenda.Notices})
}

func documentAgenda(ctx context.Context, c *ops.Call, p agenda.Period) ([]agenda.Item, error) {
	var out []agenda.Item
	docs, err := ListDocuments(ctx, c, DocListIn{})
	if err != nil {
		return nil, err
	}
	for _, d := range docs.Items {
		out = agendaItem(out, p, Kind, d.ID, d.Space, i18n.T("Konec platnosti: ")+d.Title, d.ValidTo, d.Version)
		out = agendaItem(out, p, Kind, d.ID, d.Space, i18n.T("Lhůta výpovědi: ")+d.Title, d.NoticeBy, d.Version)
	}
	return out, nil
}

func warrantyAgenda(ctx context.Context, c *ops.Call, p agenda.Period) ([]agenda.Item, error) {
	var out []agenda.Item
	list, err := ListWarranties(ctx, c, WarrantyListIn{})
	if err != nil {
		return nil, err
	}
	for _, w := range list.Items {
		out = agendaItem(out, p, KindWarranty, w.ID, w.Space, i18n.T("Konec záruky: ")+w.Title, w.ValidTo, w.Version)
	}
	return out, nil
}

func documentSection(ctx context.Context, c *ops.Call, assetID string) ([]assets.SectionItem, error) {
	list, err := documents(ctx, c, `EXISTS(SELECT 1 FROM object_links l WHERE l.from_id=o.id AND l.to_id=@asset AND l.relation='about')`,
		map[string]any{"asset": assetID})
	var out []assets.SectionItem
	for _, d := range list {
		out = append(out, assets.SectionItem{Title: d.Title, Meta: d.line(), URL: agenda.URLOf(Kind, d.ID)})
	}
	return out, err
}

func warrantySection(ctx context.Context, c *ops.Call, assetID string) ([]assets.SectionItem, error) {
	list, err := warranties(ctx, c, `w.asset_id=@asset`, map[string]any{"asset": assetID})
	var out []assets.SectionItem
	for _, w := range list {
		out = append(out, assets.SectionItem{Title: w.Title, Meta: w.line(), URL: agenda.URLOf(KindWarranty, w.ID)})
	}
	return out, err
}

// Ops of the module. None is offered to a shared panel or microphone.
func Ops() []ops.Op {
	m := func(name, title, route string, kind ops.Kind, who []domain.Profile, desc string) ops.Meta {
		return ops.Meta{Name: name, Title: title, Route: route, Module: domain.ModDocs, Kind: kind, Profiles: who, Description: desc}
	}
	return []ops.Op{
		ops.Define(m("doc_create", i18n.T("Přidat doklad"), "POST /v1/documents", ops.Create, ops.Adults,
			i18n.T("Karta dokladu, smlouvy, pojistky, faktury nebo revize; sken není potřeba. Bez space je soukromá. Data jen skutečná. NEPOUŽÍVEJ pro záruku výrobku (warranty_create) ani opakované platby (sub_create).")), CreateDocument),
		ops.Define(m("doc_list", i18n.T("Doklady"), "GET /v1/documents", ops.Read, ops.People,
			i18n.T("Seznam dokladů a co kdy končí (ending_days). Čísla jsou zakrytá.")), ListDocuments),
		ops.Define(m("doc_get", i18n.T("Karta dokladu"), "GET /v1/documents/{id}", ops.Read, ops.People,
			i18n.T("Jeden doklad se zakrytým číslem. Celé číslo dává jen doc_number na výslovnou žádost.")),
			func(ctx context.Context, c *ops.Call, in idIn) (Document, error) { return GetDocument(ctx, c, in.ID) }),
		ops.Define(m("doc_number", i18n.T("Ukázat číslo dokladu"), "POST /v1/documents/{id}/number", ops.Change, ops.People,
			i18n.T("Celé číslo dokladu. Volej jen když se uživatel výslovně ptá na číslo; přístup se zapisuje do auditu.")), RevealNumber),
		ops.Define(ops.Moving(m("doc_update", i18n.T("Upravit doklad"), "PATCH /v1/documents/{id}", ops.Change, ops.Adults,
			i18n.T("Oprava údajů, sdílení (space) nebo vyřazení. Opravené datum přeplánuje upozornění. Nový doklad místo starého dělá doc_replace."))), UpdateDocument),
		ops.Define(m("doc_replace", i18n.T("Nahradit doklad novým"), "POST /v1/documents/{id}/replace", ops.Change, ops.Adults,
			i18n.T("Nový pas, nová smlouva: založí nový doklad a starý nechá jako nahrazený.")), ReplaceDocument),
		ops.Define(m("warranty_create", i18n.T("Zapsat záruku"), "POST /v1/warranties", ops.Create, ops.Adults,
			i18n.T("Nákup se zárukou. Konec záruky nikdy nepředpokládej: když ho neznáš, pošli to bez něj a polož uživateli otázku z odpovědi (status question, nic se nezapsalo).")), CreateWarranty),
		ops.Define(m("warranty_list", i18n.T("Záruky"), "GET /v1/warranties", ops.Read, ops.People,
			i18n.T("Záruky a blížící se konce (ending_days).")), ListWarranties),
		ops.Define(m("warranty_get", i18n.T("Karta záruky"), "GET /v1/warranties/{id}", ops.Read, ops.People,
			i18n.T("Jedna záruka s reklamacemi, fakturou a náhradami.")),
			func(ctx context.Context, c *ops.Call, in idIn) (Warranty, error) { return GetWarranty(ctx, c, in.ID) }),
		ops.Define(ops.Moving(m("warranty_update", i18n.T("Upravit záruku"), "PATCH /v1/warranties/{id}", ops.Change, ops.Adults,
			i18n.T("Oprava údajů; opravený konec záruky přeplánuje původní upozornění."))), UpdateWarranty),
		ops.Define(m("warranty_claim_add", i18n.T("Podat reklamaci"), "POST /v1/warranties/{id}/claims", ops.Change, ops.Adults,
			i18n.T("Zapíše reklamaci závady. Nic nikam neposílá.")), AddClaim),
		ops.Define(m("warranty_claim_step", i18n.T("Posunout reklamaci"), "POST /v1/warranties/{id}/claim-steps", ops.Change, ops.Adults,
			i18n.T("Zapíše nový stav nebo poznámku k reklamaci, historie zůstává.")), StepClaim),
		ops.Define(m("warranty_replace", i18n.T("Náhradní výrobek"), "POST /v1/warranties/{id}/replace", ops.Change, ops.Adults,
			i18n.T("Výrobek byl vyměněn: nová záruka navázaná na původní. Konec záruky se ptej, pokud nezazněl.")), ReplaceProduct),
		ops.Define(m("warranty_task", i18n.T("Úkol k záruce"), "POST /v1/warranties/{id}/task", ops.Change, ops.Adults,
			i18n.T("Založí jeden úkol před koncem záruky.")), Task),
	}
}
