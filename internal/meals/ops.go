package meals

import (
	"context"
	"strings"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"
)

type getIn struct {
	ID string `json:"id" desc:"ID receptu."`
}

type findIn struct {
	Query    string `json:"query,omitempty" desc:"Část názvu." max:"200"`
	Archived bool   `json:"archived,omitempty" desc:"true = recepty v archivu."`
}

// Recipes is the answer of recipe_list.
type Recipes struct {
	Items []Recipe `json:"items"`
}

func (r Recipes) Text() string {
	if len(r.Items) == 0 {
		return i18n.T("Žádné recepty.")
	}
	names := make([]string, len(r.Items))
	for i, x := range r.Items {
		names[i] = x.Title
	}
	return i18n.T("Recepty: ") + strings.Join(names, ", ") + "."
}

type planIn struct {
	Date  string `json:"date,omitempty" desc:"Kterýkoli den týdne RRRR-MM-DD, výchozí dnes." max:"10"`
	Space string `json:"space,omitempty" desc:"Čí jídelníček (slug z whoami), výchozí rodinný."`
	Day   bool   `json:"only_day,omitempty" desc:"true = jen zadaný den („co bude dnes k večeři“)."`
}

type noIn struct{}

// Ops of the module.
func Ops() []ops.Op {
	m := func(name, title, route string, kind ops.Kind, who []domain.Profile, desc string) ops.Meta {
		return ops.Meta{Name: name, Title: title, Route: route, Module: domain.ModMeals, Kind: kind, Profiles: who, Description: desc}
	}
	return []ops.Op{
		ops.Define(m("recipe_create", i18n.T("Nový recept"), "POST /v1/recipes", ops.Create, ops.People,
			i18n.T("Uloží vlastní recept s porcemi a surovinami. Složení (contains) vyplň jen podle údaje od uživatele.")), CreateRecipe),
		ops.Define(m("recipe_list", i18n.T("Recepty"), "GET /v1/recipes", ops.Read, ops.AllUse, i18n.T("Uložené recepty rodiny: vyber z nich pro meal_plan_set.")),
			func(ctx context.Context, c *ops.Call, in findIn) (Recipes, error) {
				list, err := queryRecipes(ctx, c, `(o.archived_at IS NOT NULL)=@archived AND (@q='' OR o.title ILIKE '%'||@q||'%')`,
					map[string]any{"archived": in.Archived, "q": in.Query})
				if list == nil {
					list = []Recipe{}
				}
				return Recipes{list}, err
			}),
		ops.Define(m("recipe_get", i18n.T("Recept"), "GET /v1/recipes/{id}", ops.Read, ops.AllUse, i18n.T("Jeden recept se surovinami, porcemi a postupem („jak se dělá…“).")),
			func(ctx context.Context, c *ops.Call, in getIn) (Recipe, error) { return GetRecipe(ctx, c, in.ID) }),
		ops.Define(m("recipe_update", i18n.T("Upravit recept"), "PATCH /v1/recipes/{id}", ops.Change, ops.People,
			i18n.T("Změní název, porce, suroviny nebo postup, nebo recept archivuje.")), UpdateRecipe),
		ops.Define(m("meal_plan_get", i18n.T("Jídelníček"), "GET /v1/meal-plan", ops.Read, ops.AllUse,
			i18n.T("Týdenní jídelníček po dnech: „co budeme jíst“. Ukazuje porušená omezení a neznámé složení; neznámé nikdy nepovažuj za bezpečné.")),
			func(ctx context.Context, c *ops.Call, in planIn) (Week, error) {
				w, err := readWeek(ctx, c, in.Date, in.Space)
				if err != nil || !in.Day {
					return w, err
				}
				d, err := day(c, in.Date)
				for _, x := range w.Days {
					if x.Date == d {
						w.Days = []DayPlan{x}
					}
				}
				return w, err
			}),
		ops.Define(m("meal_plan_set", i18n.T("Naplánovat jídlo"), "PUT /v1/meal-plan", ops.Change, ops.People,
			i18n.T("Dá jídlo (recept nebo jen název) na den a denní dobu, případně místo vyprázdní. Nákup tím nezmění.")), SetMeal),
		ops.Define(m("meal_shopping_preview", i18n.T("Náhled nákupu z jídelníčku"), "GET /v1/meal-shopping", ops.Read, ops.People,
			i18n.T("Co podle jídelníčku a potvrzených zásob chybí a čím se to liší od minulého zápisu na seznam. Nic nezapisuje. Ukaž to uživateli a teprve po jeho souhlasu volej meal_shopping_export. Seznam z jiného prostoru než jídelníček musí uživatel sám jmenovat (list).")), Preview),
		ops.Define(m("meal_shopping_export", i18n.T("Zapsat na nákup"), "POST /v1/meal-shopping", ops.Change, ops.People,
			i18n.T("Zapíše na nákupní seznam, co ukázal náhled; token je z meal_shopping_preview, list stejný jako v náhledu. JEN po výslovném potvrzení uživatele; řekni mu, kdo seznam uvidí (list_visibility).")), Export),
		ops.Define(m("meal_stock_set", i18n.T("Potvrdit zásobu"), "PUT /v1/meal-stock", ops.Change, ops.People,
			i18n.T("Zapíše, co uživatel potvrdil, že doma je (nebo už není). Zásoby nikdy neodhaduj.")), SetStock),
		ops.Define(m("meal_stock_list", i18n.T("Zásoby"), "GET /v1/meal-stock", ops.Read, ops.AllUse, i18n.T("Potvrzené zásoby v kuchyni, které se odečítají z nákupu.")),
			func(ctx context.Context, c *ops.Call, _ noIn) (StockList, error) { return stockList(ctx, c) }),
		ops.Define(ops.Removing(m("meal_restriction_set", i18n.T("Omezení ve stravě"), "PUT /v1/meal-restrictions", ops.Change, ops.Adults,
			i18n.T("Uloží, co některý člověk nesmí jíst. Jen podle výslovného údaje."))), SetRestriction),
		ops.Define(m("meal_restriction_list", i18n.T("Omezení ve stravě"), "GET /v1/meal-restrictions", ops.Read, ops.AllUse,
			i18n.T("Zadaná omezení ve stravě: kdo co nesmí jíst.")),
			func(ctx context.Context, c *ops.Call, _ noIn) (Restrictions, error) { return restrictionList(ctx, c) }),
	}
}
