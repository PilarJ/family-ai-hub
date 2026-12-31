package domain

import "familyhub/internal/i18n"
import "slices"

// The family modules (stages M6 to M15). The owner chooses which are on; a
// module that is off is neither shown nor offered, its data stay.
const (
	ModTodo      = "todo"
	ModCalendar  = "calendar"
	ModLists     = "lists"
	ModMeals     = "meals"
	ModDigest    = "digest"
	ModAssets    = "assets"
	ModInventory = "inventory"
	ModDocs      = "docs"
	ModEnergy    = "energy"
	ModPets      = "pets"
	ModKids      = "kids"
	ModSubs      = "subs"
	ModAlbum     = "album"
)

// ModuleInfo describes a module where the owner chooses.
type ModuleInfo struct {
	Key, Name, About string
	Default          bool // on until the owner chooses
}

var Modules = []ModuleInfo{
	{ModTodo, i18n.T("Úkoly a připomínky"), i18n.T("Osobní a společné úkoly, opakování, upozornění ve správný čas."), true},
	{ModCalendar, i18n.T("Kalendář"), i18n.T("Rodinný kalendář a společná agenda s úkoly."), true},
	{ModLists, i18n.T("Nákupní seznamy"), i18n.T("Společné seznamy s množstvím, také hlasem a z Home Assistantu."), true},
	{ModMeals, i18n.T("Jídelníček"), i18n.T("Recepty, týdenní plán a doplnění nákupu."), false},
	{ModDigest, i18n.T("Ranní přehled"), i18n.T("Co nás dnes čeká, na dotaz i ve zvolený čas."), false},
	{ModAssets, i18n.T("Garáž a servis"), i18n.T("Auta, kola, kotel a spotřebiče, servisní deník a plány údržby."), false},
	{ModInventory, i18n.T("Inventář"), i18n.T("Kde co leží, půjčené věci a jejich vrácení."), false},
	{ModDocs, i18n.T("Doklady a záruky"), i18n.T("Smlouvy, pojistky, faktury, konce platnosti a reklamace."), false},
	{ModEnergy, i18n.T("Energetický asistent"), i18n.T("Kdy se vyplatí prát, sušit a nabíjet. Jen radí."), false},
	{ModPets, i18n.T("Zvířata"), i18n.T("Krmení, venčení, veterinář a zásoby."), false},
	{ModKids, i18n.T("Dětské povinnosti"), i18n.T("Obrázkové úkoly, schválení rodičem a odměny."), false},
	{ModSubs, i18n.T("Předplatná"), i18n.T("Kalendář plateb, ceny, výpovědní lhůty a zkušební období."), false},
	{ModAlbum, i18n.T("Rodinné vzpomínky"), i18n.T("Alba, fotografie, výročí a časová osa."), false},
}

func KnownModule(key string) bool {
	return slices.ContainsFunc(Modules, func(m ModuleInfo) bool { return m.Key == key })
}

// moduleTools are the tools of the family modules by profile. Package ops fills
// it while the program starts, before anything is served.
var moduleTools = map[Profile]map[string]bool{}

// RegisterTool offers a module tool to profiles. For package ops only.
func RegisterTool(name string, profiles ...Profile) {
	for _, p := range profiles {
		if moduleTools[p] == nil {
			moduleTools[p] = map[string]bool{}
		}
		moduleTools[p][name] = true
	}
}

// KnownModuleTool tells whether any profile may be offered the module tool.
func KnownModuleTool(name string) bool {
	for _, tools := range moduleTools {
		if tools[name] {
			return true
		}
	}
	return false
}
