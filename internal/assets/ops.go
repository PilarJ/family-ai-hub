package assets

import (
	"context"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"
)

var timeUTC = time.UTC

type idIn struct {
	ID string `json:"id" desc:"ID majetku."`
}

// Ops of the module. A shared microphone may add a record to what was published
// for it; everything else is changed by adults.
func Ops() []ops.Op {
	m := func(name, title, route string, kind ops.Kind, who []domain.Profile, desc string) ops.Meta {
		return ops.Meta{Name: name, Title: title, Route: route, Module: domain.ModAssets, Kind: kind, Profiles: who, Description: desc}
	}
	speak := []domain.Profile{domain.ProfileAdult, domain.ProfileVoice}
	return []ops.Op{
		ops.Define(m("asset_create", i18n.T("Přidat auto nebo zařízení"), "POST /v1/assets", ops.Create, ops.Adults,
			i18n.T("Založí auto, kolo, kotel, klimatizaci, bojler, FVE nebo spotřebič. Nejdřív ověř přes asset_list, že už neexistuje.")), Create),
		ops.Define(m("asset_list", i18n.T("Auta a zařízení"), "GET /v1/assets", ops.Read, ops.AllUse,
			i18n.T("Seznam majetku domácnosti s přezdívkami.")), Find),
		ops.Define(m("asset_get", i18n.T("Karta majetku"), "GET /v1/assets/{id}", ops.Read, ops.AllUse,
			i18n.T("Všechno o jednom autě nebo zařízení: stav, historie servisu, plány, expirace a náklady.")),
			func(ctx context.Context, c *ops.Call, in idIn) (Card, error) { return GetCard(ctx, c, in.ID) }),
		ops.Define(m("asset_update", i18n.T("Upravit majetek"), "PATCH /v1/assets/{id}", ops.Change, ops.Adults,
			i18n.T("Změna názvu, přezdívek, údajů, senzorů nebo vyřazení. Servis zapisuj přes service_log_create.")), Update),
		ops.Define(m("asset_reading_add", i18n.T("Zapsat stav tachometru"), "POST /v1/asset-readings", ops.Create, ops.Adults,
			i18n.T("Stav tachometru nebo motohodin, ručně nebo ze schváleného senzoru. Nikdy neodhaduj.")), AddReading),
		ops.Define(m("service_log_create", i18n.T("Zapsat provedený servis"), "POST /v1/service-logs", ops.Create, speak,
			i18n.T("HOTOVÁ práce na autě či zařízení: „u modrého auta jsem měnil přední stěrače“. Cena a km nejsou povinné. Příští termín nevymýšlej. Když odpověď má status question, nic se nezapsalo: polož uživateli právě tu jednu otázku s uvedenými volbami. open_tasks jen nabídni. NEPOUŽÍVEJ pro budoucí úkol (todo_create) ani pravidelnou údržbu (maintenance_plan_create).")), CreateLog),
		ops.Define(m("service_log_list", i18n.T("Servisní deník"), "GET /v1/service-logs", ops.Read, ops.AllUse,
			i18n.T("Záznamy servisu podle majetku a druhu práce; s id i dřívější hodnoty před opravami. Na „kdy naposledy“ použij service_last.")), ListLogs),
		ops.Define(m("service_log_update", i18n.T("Opravit servisní záznam"), "PATCH /v1/service-logs/{id}", ops.Change, ops.Adults,
			i18n.T("Oprava chyby v záznamu (staré hodnoty zůstanou v historii) nebo dodatečné propojení s úkolem (todo_id).")), UpdateLog),
		ops.Define(m("service_last", i18n.T("Kdy se to dělalo naposledy"), "GET /v1/service-last", ops.Read, ops.AllUse,
			i18n.T("Poslední provedení práce u konkrétního majetku se zdrojovým záznamem: „kdy jsme naposledy měnili olej v Octavii“.")), LastService),
		ops.Define(m("maintenance_plan_create", i18n.T("Naplánovat údržbu"), "POST /v1/maintenance-plans", ops.Create, ops.Adults,
			i18n.T("Pravidelná nebo budoucí údržba podle data, intervalu, km nebo motohodin, co nastane dřív. Prahy musí říct uživatel. Hub sám založí jeden úkol, až nastane čas.")), CreatePlan),
		ops.Define(m("maintenance_plan_list", i18n.T("Plány údržby"), "GET /v1/maintenance-plans", ops.Read, ops.AllUse,
			i18n.T("Plány a jejich stav; neznámý stav znamená, že chybí údaj, který lze doplnit.")), ListPlans),
		ops.Define(m("maintenance_plan_update", i18n.T("Upravit plán údržby"), "PATCH /v1/maintenance-plans/{id}", ops.Change, ops.Adults,
			i18n.T("Změna podmínek nebo ukončení plánu.")), UpdatePlan),
		ops.Define(m("asset_expiry_set", i18n.T("Uložit platnost"), "PUT /v1/asset-expiries", ops.Change, ops.Adults,
			i18n.T("STK, pojištění, dálniční známka, záruka: jen skutečné datum od uživatele nebo z dokladu.")), SetExpiry),
		ops.Define(m("asset_expiry_list", i18n.T("Platnosti a záruky"), "GET /v1/asset-expiries", ops.Read, ops.AllUse,
			i18n.T("Uložené konce platnosti, nejbližší první.")), ListExpiries),
		ops.Define(m("asset_costs", i18n.T("Náklady na servis"), "GET /v1/asset-costs", ops.Read, ops.People,
			i18n.T("Součty zapsaných cen po letech a měnách. Různé měny nesčítej.")), TotalCosts),
		ops.Define(m("asset_due", i18n.T("Co se blíží"), "GET /v1/asset-due", ops.Read, ops.AllUse,
			i18n.T("Údržba a platnosti, které nastanou do zadaného počtu dní (výchozí 30), s počty zvlášť pro servis a zvlášť pro expirace.")), Upcoming),
	}
}
