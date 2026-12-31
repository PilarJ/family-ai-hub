package web

import (
	"context"
	"crypto/rand"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/lists"
	"familyhub/internal/meals"
	"familyhub/internal/ops"
	"familyhub/internal/recur"
)

func init() {
	registerModule(webModule{
		Key: domain.ModMeals, Href: "/meals", Label: i18n.T("Jídelníček"), Tool: "meal_plan_get", Order: 35,
		Pages: []string{"meals_week", "meals_shopping", "meals_recipes", "meals_recipe", "meals_settings"},
		Routes: func(u *UI, on func(string, handler)) {
			on("GET /meals", u.mealWeek)
			on("POST /meals/plan", u.mealPlan)
			on("GET /meals/shopping", u.mealShopping)
			on("POST /meals/shopping", u.mealExport)
			on("GET /meals/recipes/{$}", u.mealRecipes)
			on("POST /meals/recipes/{$}", u.mealRecipeSave)
			on("GET /meals/recipes/{id}", u.mealRecipe)
			on("POST /meals/recipes/{id}", u.mealRecipeSave)
			on("GET /meals/settings", u.mealSettings)
			on("POST /meals/stock", u.mealStock)
			on("POST /meals/restrictions", u.mealRestriction)
			// Where a search result leads.
			for path, to := range map[string]string{"weeks": "/meals", "restrictions": "/meals/settings", "stock": "/meals/settings"} {
				on("GET /meals/"+path+"/{id}", func(w http.ResponseWriter, r *http.Request, _ *domain.Identity) { redirect(w, r, to) })
			}
		},
		Today: mealsToday,
	})
}

func mealsToday(u *UI, r *http.Request, id *domain.Identity) (*todayCard, error) {
	week, err := ops.Run[meals.Week](r.Context(), u.cfg.Modules, id, "meal_plan_get", map[string]any{"only_day": true})
	if err != nil {
		return nil, err
	}
	card := &todayCard{Title: i18n.T("Jídlo dnes"), Href: "/meals", Empty: i18n.T("Na dnešek není naplánované jídlo.")}
	for _, d := range week.Days {
		for _, e := range d.Meals {
			item := todayItem{Text: e.Title, Meta: e.MealName, Href: "/meals"}
			if len(e.Conflicts) > 0 {
				item.Meta, item.Tone = e.MealName+" · "+strings.Join(e.Conflicts, ", "), "bad"
			}
			card.Items = append(card.Items, item)
		}
	}
	return card, nil
}

type mealWeekView struct {
	Week             meals.Week
	Days             []mealDayView
	Meals            []meals.Meal
	Recipes          []meals.Recipe
	Prev, Next, Date string
	CanWrite         bool
}

type mealDayView struct {
	meals.DayPlan
	Label string
	Today bool
}

func (u *UI) mealWeek(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	q := r.URL.Query()
	week, err := ops.Run[meals.Week](r.Context(), u.cfg.Modules, id, "meal_plan_get", map[string]any{"date": q.Get("date"), "space": q.Get("space")})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	recipes, err := ops.Run[meals.Recipes](r.Context(), u.cfg.Modules, id, "recipe_list", map[string]any{})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	a, err := id.ResolveSpace(week.Space)
	v := mealWeekView{Week: week, Meals: meals.Meals, Recipes: recipes.Items, Date: week.Monday.String(),
		Prev: week.Monday.AddDays(-7).String(), Next: week.Monday.AddDays(7).String(),
		CanWrite: err == nil && a.CanWrite() && u.cfg.Modules.May(r.Context(), id, "meal_plan_set")}
	now, loc := u.familyNow()
	for _, d := range week.Days {
		v.Days = append(v.Days, mealDayView{DayPlan: d, Today: d.Date == recur.DateOf(now, loc),
			Label: d.Name + " " + strconv.Itoa(d.Date.Day) + ". " + strconv.Itoa(int(d.Date.Month)) + "."})
	}
	u.render(w, r, id, http.StatusOK, "meals_week", i18n.T("Jídelníček"), domain.ModMeals, v)
}

func weekPath(date, space string) string {
	return "/meals?" + url.Values{"date": {date}, "space": {space}}.Encode()
}

func (u *UI) mealPlan(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	portions, _ := strconv.Atoi(formText(r, "portions"))
	date, space := r.PostFormValue("date"), r.PostFormValue("space")
	in := map[string]any{"date": date, "space": space, "meal": r.PostFormValue("meal"), "recipe": r.PostFormValue("recipe"),
		"title": formText(r, "title"), "portions": portions}
	// The page of an unplanned week sends 0, which says it must still be so.
	if version, err := strconv.Atoi(r.PostFormValue("version")); err == nil {
		in["version"] = version
	}
	_, err := ops.Run[meals.Week](r.Context(), u.cfg.Modules, id, "meal_plan_set", in)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, weekPath(date, space)+"&msg=saved")
}

type mealShoppingView struct {
	S                      meals.Shopping
	Lists                  []lists.Summary
	Date, Space, List, Key string
	Back                   string
	CanWrite               bool
}

var mealChanges = map[string]string{"new": i18n.T("nově"), "more": i18n.T("přibylo"), "less": i18n.T("ubylo"), "same": i18n.T("beze změny")}

func (v mealShoppingView) Change(c string) string { return mealChanges[c] }

func (u *UI) mealShopping(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	q := r.URL.Query()
	v := mealShoppingView{Date: q.Get("date"), Space: q.Get("space"), List: q.Get("list"), Back: weekPath(q.Get("date"), q.Get("space")),
		Key:      "web-" + rand.Text(),
		CanWrite: u.may(r.Context(), id, "meal_shopping_export") && u.may(r.Context(), id, "list_item_add")}
	var err error
	v.S, err = ops.Run[meals.Shopping](r.Context(), u.cfg.Modules, id, "meal_shopping_preview",
		map[string]any{"date": v.Date, "space": v.Space, "list": v.List})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	if u.cfg.Modules.May(r.Context(), id, "list_list") {
		all, err := ops.Run[lists.Lists](r.Context(), u.cfg.Modules, id, "list_list", map[string]any{})
		if err != nil {
			u.fail(w, r, id, err)
			return
		}
		v.Lists = all.Items
	}
	u.render(w, r, id, http.StatusOK, "meals_shopping", i18n.T("Nákup z jídelníčku"), domain.ModMeals, v)
}

func (u *UI) mealExport(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	diff, err := ops.Run[lists.Diff](r.Context(), u.cfg.Modules, id, "meal_shopping_export", map[string]any{
		"date": r.PostFormValue("date"), "space": r.PostFormValue("space"), "list": r.PostFormValue("list"), "token": r.PostFormValue("token"), "request_id": r.PostFormValue("key")})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, listPath(diff.ListID)+"?msg=saved")
}

type mealRecipesView struct {
	Recipes []meals.Recipe
	Spaces  []spaceOption
	Key     string
}

func (u *UI) mealRecipes(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	list, err := ops.Run[meals.Recipes](r.Context(), u.cfg.Modules, id, "recipe_list", map[string]any{})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	v := mealRecipesView{Recipes: list.Items, Key: "web-" + rand.Text()}
	if u.cfg.Modules.May(r.Context(), id, "recipe_create") {
		v.Spaces = spaces(id, func(a domain.Access) bool { return a.CanWrite() && a.Space.Kind != domain.SpaceWork })
	}
	u.render(w, r, id, http.StatusOK, "meals_recipes", i18n.T("Recepty"), domain.ModMeals, v)
}

// ingredientLines writes the ingredients as the form takes them:
// "200 g mouky | lepek", "sůl | -", and without "|" an unknown composition.
func ingredientLines(list []meals.Ingredient) string {
	var out []string
	for _, i := range list {
		line := i.Name
		if i.Quantity != nil {
			line = quantityText(i.Quantity) + " " + lists.UnitName(i.Unit, *i.Quantity) + " " + i.Name
		}
		switch {
		case len(i.Contains) > 0:
			line += " | " + strings.Join(i.Contains, ", ")
		case i.Known:
			line += " | -"
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// parseIngredients reads the lines of the form. A line that stands as it was
// written out for an ingredient of before is that ingredient: free text cannot
// carry every name and unit, so only what somebody changed is read anew.
func parseIngredients(text string, before []meals.Ingredient) []map[string]any {
	out := []map[string]any{}
	before = slices.Clone(before)
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		what, contains, known := strings.Cut(line, "|")
		what = strings.TrimSpace(what)
		// The whole line first: a name may itself begin with the separator.
		same := slices.IndexFunc(before, func(old meals.Ingredient) bool { return ingredientLines([]meals.Ingredient{old}) == line })
		if what == "" && same < 0 {
			continue
		}
		in := map[string]any{"text": what}
		switch contains = strings.TrimSpace(contains); {
		case contains == "-":
			in["free"] = true
		case known && contains != "":
			in["contains"] = strings.Split(contains, ",")
		}
		if same >= 0 {
			old := before[same]
			in = map[string]any{"name": old.Name, "quantity": old.Quantity, "unit": old.Unit, "contains": old.Contains,
				"free": old.Known && len(old.Contains) == 0}
			before = slices.Delete(before, same, same+1)
		} else if i := slices.IndexFunc(before, func(old meals.Ingredient) bool { _, ok := amountOf(what, old); return ok }); i >= 0 {
			// The same name and unit with another amount or composition.
			q, _ := amountOf(what, before[i])
			delete(in, "text")
			in["name"], in["quantity"], in["unit"] = before[i].Name, q, before[i].Unit
			before = slices.Delete(before, i, i+1)
		}
		out = append(out, in)
	}
	return out
}

// amountOf reads "<amount> <unit> <name>" of an ingredient, or its bare name.
func amountOf(what string, old meals.Ingredient) (*float64, bool) {
	if old.Quantity == nil {
		return nil, what == old.Name
	}
	var number string
	var ok bool
	// English bends the unit by the amount, so either form may stand there.
	for _, unit := range []string{old.Unit, lists.UnitName(old.Unit, 1), lists.UnitName(old.Unit, 2)} {
		if number, ok = strings.CutSuffix(what, " "+unit+" "+old.Name); ok {
			break
		}
	}
	if !ok {
		return nil, false
	}
	q, err := strconv.ParseFloat(strings.Replace(number, ",", ".", 1), 64)
	return &q, err == nil && q > 0
}

type mealRecipeView struct {
	R     meals.Recipe
	Lines string
}

func (u *UI) mealRecipe(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	rec, err := ops.Run[meals.Recipe](r.Context(), u.cfg.Modules, id, "recipe_get", map[string]any{"id": r.PathValue("id")})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.render(w, r, id, http.StatusOK, "meals_recipe", rec.Title, domain.ModMeals, mealRecipeView{R: rec, Lines: ingredientLines(rec.Ingredients)})
}

func (u *UI) mealRecipeSave(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	portions, _ := strconv.Atoi(formText(r, "portions"))
	var before []meals.Ingredient
	var shown map[string]string
	if rid := r.PathValue("id"); rid != "" && r.PostFormValue("archived") == "" {
		old, err := ops.Run[meals.Recipe](r.Context(), u.cfg.Modules, id, "recipe_get", map[string]any{"id": rid})
		if err != nil {
			u.fail(w, r, id, err)
			return
		}
		before = old.Ingredients
		shown = map[string]string{"name": oneLine(old.Title), "steps": old.Steps}
	}
	in := map[string]any{"name": formText(r, "name"), "portions": portions, "steps": formText(r, "steps"),
		"ingredients": parseIngredients(formText(r, "ingredients"), before)}
	op := "recipe_create"
	if rid := r.PathValue("id"); rid != "" {
		op = "recipe_update"
		version, _ := strconv.Atoi(r.PostFormValue("version"))
		in["id"], in["version"] = rid, version
		onlyChanged(r, in, shown)
		if a := r.PostFormValue("archived"); a != "" {
			in = map[string]any{"id": rid, "version": version, "archived": a == "1"}
		}
	} else {
		in["space"], in["request_id"] = r.PostFormValue("space"), r.PostFormValue("key")
	}
	rec, err := ops.Run[meals.Recipe](r.Context(), u.cfg.Modules, id, op, in)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, "/meals/recipes/"+url.PathEscape(rec.ID)+"?msg=saved")
}

type mealSettingsView struct {
	Stock         []meals.Stock
	Restrictions  []meals.Restriction
	Spaces        []spaceOption
	CanStock, Can bool
}

func (v mealSettingsView) Amount(s meals.Stock) string {
	if s.Quantity == nil {
		return i18n.T("dost")
	}
	return quantityText(s.Quantity) + " " + lists.UnitName(s.Unit, *s.Quantity)
}

func (v mealSettingsView) Words(list []string) string { return strings.Join(list, ", ") }

func (u *UI) mealSettings(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	ctx := r.Context()
	stock, err := ops.Run[meals.StockList](ctx, u.cfg.Modules, id, "meal_stock_list", map[string]any{})
	if err == nil {
		var diets meals.Restrictions
		diets, err = ops.Run[meals.Restrictions](ctx, u.cfg.Modules, id, "meal_restriction_list", map[string]any{})
		if err == nil {
			v := mealSettingsView{Stock: stock.Items, Restrictions: diets.Items,
				Spaces: spaces(id, func(a domain.Access) bool { return a.CanWrite() && a.Space.Kind != domain.SpaceWork })}
			v.CanStock, v.Can = u.may(ctx, id, "meal_stock_set"), u.may(ctx, id, "meal_restriction_set")
			u.render(w, r, id, http.StatusOK, "meals_settings", i18n.T("Zásoby a omezení"), domain.ModMeals, v)
			return
		}
	}
	u.fail(w, r, id, err)
}

func (u *UI) may(ctx context.Context, id *domain.Identity, tool string) bool {
	return u.cfg.Modules.May(ctx, id, tool)
}

func (u *UI) mealStock(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	in := map[string]any{"name": formText(r, "name"), "unit": formText(r, "unit"), "space": r.PostFormValue("space"), "remove": r.PostFormValue("remove") == "1"}
	if s := formText(r, "quantity"); s != "" {
		q, err := strconv.ParseFloat(strings.Replace(s, ",", ".", 1), 64)
		if err != nil || !(q > 0) {
			u.fail(w, r, id, domain.ErrInvalid.WithMessage(i18n.T("Množství napište číslem.")))
			return
		}
		in["quantity"] = q
	}
	in["request_id"] = r.PostFormValue("request_id")
	_, err := ops.Run[meals.StockList](r.Context(), u.cfg.Modules, id, "meal_stock_set", in)
	u.done(w, r, id, "/meals/settings", err)
}

func (u *UI) mealRestriction(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	var avoid []string
	if s := formText(r, "avoid"); s != "" {
		avoid = strings.Split(s, ",")
	}
	_, err := ops.Run[meals.Restrictions](r.Context(), u.cfg.Modules, id, "meal_restriction_set", map[string]any{
		"request_id": r.PostFormValue("request_id"),
		"who":        formText(r, "who"), "avoid": avoid, "space": r.PostFormValue("space"), "show_on_devices": r.PostFormValue("devices") == "1"})
	u.done(w, r, id, "/meals/settings", err)
}
