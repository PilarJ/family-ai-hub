package lists

import (
	"context"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"
)

type getIn struct {
	ID string `json:"id" desc:"ID seznamu."`
}

type listIn struct {
	Archived bool `json:"archived,omitempty" desc:"true = seznamy v archivu."`
}

// Ops of the module.
func Ops() []ops.Op {
	m := func(name, title, route string, kind ops.Kind, who []domain.Profile, desc string) ops.Meta {
		return ops.Meta{Name: name, Title: title, Route: route, Module: domain.ModLists, Kind: kind, Profiles: who, Description: desc}
	}
	return []ops.Op{
		ops.Define(m("list_create", i18n.T("Nový nákupní seznam"), "POST /v1/lists", ops.Create, ops.People,
			i18n.T("Založí další nákupní seznam (podle obchodu nebo účelu). Na obyčejné přidání věci ho nepotřebuješ, list_item_add má výchozí seznam.")), Create),
		ops.Define(m("list_list", i18n.T("Nákupní seznamy"), "GET /v1/lists", ops.Read, ops.AllUse,
			i18n.T("Nákupní seznamy a počty věcí k nakoupení.")),
			func(ctx context.Context, c *ops.Call, in listIn) (Lists, error) { return All(ctx, c, in.Archived) }),
		ops.Define(m("list_get", i18n.T("Nákupní seznam"), "GET /v1/lists/{id}", ops.Read, ops.AllUse,
			i18n.T("Položky jednoho seznamu: nejdřív co koupit po odděleních, pak naposledy koupené. Každá má id, version, summary a state.")),
			func(ctx context.Context, c *ops.Call, in getIn) (List, error) { return Get(ctx, c, in.ID) }),
		ops.Define(m("list_update", i18n.T("Upravit seznam"), "PATCH /v1/lists/{id}", ops.Change, ops.People,
			i18n.T("Přejmenuje seznam nebo ho uloží do archivu.")), UpdateList),
		ops.Define(m("list_item_add", i18n.T("Přidat na nákup"), "POST /v1/list-items", ops.Create, ops.AllUse,
			i18n.T("Zapíše jednu nebo víc věcí na nákupní seznam: „přidej dvě mléka“, „na seznam půl kila mouky“. Jen píše na seznam, NIKDY nic neobjednává ani nekupuje. NEPOUŽÍVEJ pro úkoly a připomínky (todo_create). Když odpověď obsahuje similar, zeptej se, zda sloučit.")), Add),
		ops.Define(m("list_item_update", i18n.T("Upravit položku"), "PATCH /v1/list-items/{id}", ops.Change, ops.People,
			i18n.T("Změní název, množství, jednotku, oddělení nebo poznámku položky.")), Update),
		ops.Define(m("list_item_check", i18n.T("Koupeno"), "POST /v1/list-items/check", ops.Change, ops.AllUse,
			i18n.T("Odškrtne jednu nebo víc položek jako koupené. Dá se opakovat.")), Check),
		ops.Define(m("list_item_uncheck", i18n.T("Vrátit na seznam"), "POST /v1/list-items/uncheck", ops.Change, ops.AllUse,
			i18n.T("Vrátí koupené nebo odstraněné položky mezi ty k nakoupení. S list místo ids vrátí zpět poslední dávku.")), Uncheck),
		ops.Define(m("list_item_remove", i18n.T("Odstranit položku"), "POST /v1/list-items/remove", ops.Change, ops.People,
			i18n.T("Škrtne položky, které se kupovat nebudou. Vrátit je umí list_item_uncheck.")), Remove),
		ops.Define(m("list_item_merge", i18n.T("Sloučit položky"), "POST /v1/list-items/merge", ops.Change, ops.People,
			i18n.T("Sloučí stejné věci do jedné a sečte množství. Jen na výslovné přání.")), Merge),
	}
}
