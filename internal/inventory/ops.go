package inventory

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
	notify.Register(Kind, notify.Source{Text: noticeText})
	agenda.Register(agenda.Provider{Tool: "inventory_find", Items: agendaItems})
	assets.RegisterSection(assets.Section{Key: "inventory", Title: i18n.T("Kde co k tomu leží"), Tool: "inventory_find", Items: section})
}

func noticeText(ctx context.Context, c *ops.Call, n notify.Notice) (notify.Message, bool, error) {
	it, err := Get(ctx, c, n.ObjectID)
	if err != nil {
		if domain.AsError(err).Code == domain.ErrNotFound.Code {
			return notify.Message{}, false, nil
		}
		return notify.Message{}, false, err
	}
	if it.ReturnOn == nil || it.ArchivedAt != nil {
		return notify.Message{}, false, nil
	}
	return notify.Message{Title: i18n.T("Vrácení: ") + it.Title, Body: i18n.T("Půjčeno: ") + it.LentTo + i18n.T(", vrátit do ") + czDate(*it.ReturnOn) + ".",
		URL: agenda.URLOf(Kind, it.ID), Public: it.SpaceKind == domain.SpaceFamily && !it.Quiet}, true, nil
}

func agendaItems(ctx context.Context, c *ops.Call, p agenda.Period) ([]agenda.Item, error) {
	list, err := Find(ctx, c, FindIn{Lent: true})
	if err != nil {
		return nil, err
	}
	today := recur.DateOf(c.Now, c.Location)
	current := !today.Before(p.From) && today.Before(p.To)
	var out []agenda.Item
	for _, i := range list.Items {
		if i.ReturnOn == nil {
			continue
		}
		d := *i.ReturnOn
		if !d.Before(p.From) && d.Before(p.To) || current && d.Before(today) {
			out = append(out, agenda.Item{ID: i.ID, Kind: Kind, Space: i.Space, Title: i18n.T("Vrácení: ") + i.Title, Date: d,
				Version: i.Version, URL: agenda.URLOf(Kind, i.ID), Section: agenda.Notices})
		}
	}
	return out, nil
}

func section(ctx context.Context, c *ops.Call, assetID string) ([]assets.SectionItem, error) {
	list, err := Find(ctx, c, FindIn{})
	if err != nil {
		return nil, err
	}
	var out []assets.SectionItem
	for _, i := range list.Items {
		if i.AssetID == assetID {
			out = append(out, assets.SectionItem{Title: i.Title, Meta: i.Where(), URL: agenda.URLOf(Kind, i.ID)})
		}
	}
	return out, nil
}

type idIn struct {
	ID string `json:"id" desc:"ID věci nebo místa."`
}

// Ops of the module.
func Ops() []ops.Op {
	m := func(name, title, route string, kind ops.Kind, who []domain.Profile, desc string) ops.Meta {
		return ops.Meta{Name: name, Title: title, Route: route, Module: domain.ModInventory, Kind: kind, Profiles: who, Description: desc}
	}
	return []ops.Op{
		ops.Define(m("inventory_create", i18n.T("Zapsat věc nebo místo"), "POST /v1/inventory", ops.Create, ops.Adults,
			i18n.T("Zapíše dům, místnost, skříň, box nebo věc a kde je. Nejdřív ověř přes inventory_find, že už není zapsaná. NEPOUŽÍVEJ pro auta a spotřebiče se servisem (asset_create) ani doklady (doc_create).")), Create),
		ops.Define(m("inventory_find", i18n.T("Kde co leží"), "GET /v1/inventory", ops.Read, ops.AllUse,
			i18n.T("Na „kam jsem dal náhradní klíče“, „co je v modrém boxu“, „co máme půjčené“. Vrací cestu od domu k místu.")), Find),
		ops.Define(m("inventory_get", i18n.T("Karta věci"), "GET /v1/inventory/{id}", ops.Read, ops.AllUse,
			i18n.T("Jedna věc nebo místo s obsahem, historií přesunů a zápůjček.")),
			func(ctx context.Context, c *ops.Call, in idIn) (Card, error) { return GetCard(ctx, c, in.ID) }),
		ops.Define(m("inventory_update", i18n.T("Upravit věc"), "PATCH /v1/inventory/{id}", ops.Change, ops.Adults,
			i18n.T("Změna názvu, přezdívek, množství, poznámky nebo vyřazení. Přesun na jiné místo dělá inventory_move.")), Update),
		ops.Define(m("inventory_move", i18n.T("Přesunout věc"), "POST /v1/inventory-moves", ops.Change, ops.Speak,
			i18n.T("„Přesunul jsem vrtáky do modrého boxu.“ Jedno volání s názvy, Hub je dohledá sám. Když odpověď má status question, nic se nepřesunulo: polož uživateli právě tu otázku s uvedenými volbami a zavolej znovu s ID.")), Relocate),
		ops.Define(m("inventory_lend", i18n.T("Půjčit věc"), "POST /v1/inventory-loans", ops.Change, ops.Adults,
			i18n.T("Zapíše, komu je věc půjčená a případně do kdy; v den vrácení upozorní.")), Lend),
		ops.Define(m("inventory_return", i18n.T("Věc se vrátila"), "POST /v1/inventory-returns", ops.Change, ops.Adults,
			i18n.T("Zapíše vrácení půjčené věci a zruší upozornění.")), Return),
	}
}
