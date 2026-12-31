// Package meals keeps recipes, the weekly plan, confirmed stock and dietary
// restrictions, and tells what has to be bought. Composition nobody entered is
// marked unknown and never guessed.
package meals

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"familyhub/internal/agenda"
	"familyhub/internal/core"
	"familyhub/internal/czech"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/lists"
	"familyhub/internal/ops"
	"familyhub/internal/recur"

	"github.com/jackc/pgx/v5"
)

// Kinds of the records.
const (
	KindRecipe      = "recipe"
	KindWeek        = "meal_week"
	KindRestriction = "diet"
	KindStock       = "stock"
)

// Meal is one slot of a day.
type Meal struct{ Key, Name string }

// Meals are the slots in the order of a day.
var Meals = []Meal{{"breakfast", i18n.T("Snídaně")}, {"snack", i18n.T("Svačina")}, {"lunch", i18n.T("Oběd")}, {"afternoon", i18n.T("Odpolední svačina")}, {"dinner", i18n.T("Večeře")}}

func mealName(key string) string {
	for _, m := range Meals {
		if m.Key == key {
			return m.Name
		}
	}
	return key
}

func init() {
	agenda.Register(agenda.Provider{Tool: "meal_plan_get", Items: agendaItems})
	core.Register(
		core.Kind{Name: KindRecipe, Module: domain.ModMeals, Label: i18n.T("Recept"), Table: "recipes", URL: "/meals/recipes/", Tool: "recipe_get"},
		core.Kind{Name: KindWeek, Module: domain.ModMeals, Label: i18n.T("Jídelníček"), Table: "meal_weeks", URL: "/meals/weeks/", Tool: "meal_plan_get"},
		core.Kind{Name: KindRestriction, Module: domain.ModMeals, Label: i18n.T("Omezení ve stravě"), Table: "meal_restrictions", URL: "/meals/restrictions/", Tool: "meal_restriction_list"},
		core.Kind{Name: KindStock, Module: domain.ModMeals, Label: i18n.T("Zásoba"), Table: "meal_stock", URL: "/meals/stock/", Tool: "meal_stock_list"},
	)
}

// agendaItems are the planned meals, one line a day, of the plan meal_plan_get
// shows without a space.
func agendaItems(ctx context.Context, c *ops.Call, p agenda.Period) ([]agenda.Item, error) {
	var out []agenda.Item
	for monday := Monday(p.From); monday.Before(p.To); monday = monday.AddDays(7) {
		w, err := GetWeek(ctx, c, monday, "")
		if errors.Is(err, domain.ErrNotFound) {
			return nil, nil // somebody without a plan of their own or of a family
		}
		if err != nil {
			return nil, err
		}
		for _, d := range w.Days {
			if len(d.Meals) == 0 || d.Date.Before(p.From) || !d.Date.Before(p.To) {
				continue
			}
			said := make([]string, len(d.Meals))
			for i, e := range d.Meals {
				said[i] = strings.ToLower(e.MealName) + " " + e.Title
				if len(e.Conflicts) > 0 {
					said[i] += i18n.T(" (pozor: ") + strings.Join(e.Conflicts, ", ") + ")"
				}
			}
			out = append(out, agenda.Item{ID: w.ID, Kind: KindWeek, Space: w.Space, Title: strings.Join(said, ", "), Date: d.Date,
				Version: w.Version, URL: "/meals", Section: agenda.Meals})
		}
	}
	return out, nil
}

// Ingredient of a recipe. Without Known the composition was not entered.
type Ingredient struct {
	Name     string   `json:"name"`
	Quantity *float64 `json:"quantity,omitempty"`
	Unit     string   `json:"unit,omitempty"`
	Known    bool     `json:"composition_known"`
	Contains []string `json:"contains,omitempty"`
}

// Summary is the name with the amount.
func (i Ingredient) Summary() string {
	if i.Quantity == nil {
		return i.Name
	}
	return i.Name + " (" + i18n.Decimal(strconv.FormatFloat(*i.Quantity, 'f', -1, 64)) + " " + lists.UnitName(i.Unit, *i.Quantity) + ")"
}

// Recipe is a dish for a number of portions.
type Recipe struct {
	core.Object
	Portions    int          `json:"portions"`
	Ingredients []Ingredient `json:"ingredients"`
	Steps       string       `json:"steps,omitempty"`
}

// Text reads the recipe.
func (r Recipe) Text() string {
	parts := make([]string, len(r.Ingredients))
	for i, in := range r.Ingredients {
		parts[i] = in.Summary()
	}
	out := fmt.Sprintf(i18n.T("Recept „%s“ na %s."), r.Title, portions(r.Portions))
	if len(parts) == 0 {
		return out + i18n.T(" Suroviny nejsou zadané.")
	}
	return out + i18n.T(" Suroviny: ") + strings.Join(parts, ", ") + "."
}

func portions(n int) string {
	switch {
	case n == 1:
		return i18n.T("1 porci")
	case n >= 2 && n <= 4:
		return fmt.Sprintf(i18n.T("%d porce"), n)
	}
	return fmt.Sprintf(i18n.T("%d porcí"), n)
}

func queryRecipes(ctx context.Context, c *ops.Call, where string, args pgx.NamedArgs) ([]Recipe, error) {
	rows, err := c.Tx.Query(ctx, `SELECT `+core.Columns+`, r.portions, r.ingredients, r.steps`+core.From+
		` JOIN recipes r ON r.object_id=o.id WHERE `+core.Visible("o")+` AND (`+where+`) ORDER BY lower(o.title), o.id`, core.Args(c, args))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (x Recipe, err error) {
		err = r.Scan(append(x.Dest(), &x.Portions, &x.Ingredients, &x.Steps)...)
		x.Object.Done(c.ID)
		if x.Ingredients == nil {
			x.Ingredients = []Ingredient{}
		}
		return x, err
	})
}

// GetRecipe reads a recipe the caller can see.
func GetRecipe(ctx context.Context, c *ops.Call, id string) (Recipe, error) {
	if !core.ValidID(id) {
		return Recipe{}, domain.ErrNotFound
	}
	list, err := queryRecipes(ctx, c, `o.id=@id`, pgx.NamedArgs{"id": id})
	if err != nil {
		return Recipe{}, err
	}
	if len(list) == 0 {
		return Recipe{}, domain.ErrNotFound
	}
	return list[0], nil
}

// findRecipe resolves an id or a name among the recipes usable in a week of a
// space: those of that space and the family ones, so that everybody who reads
// the plan can read what it names.
func findRecipe(ctx context.Context, c *ops.Call, ref, spaceID string) (Recipe, error) {
	all, err := queryRecipes(ctx, c, `o.archived_at IS NULL AND (o.space_id=@space OR sp.kind='family')`, pgx.NamedArgs{"space": spaceID})
	if err != nil {
		return Recipe{}, err
	}
	var found []Recipe
	for _, r := range all {
		if r.ID == ref {
			return r, nil
		}
		if czech.Normalize(r.Title) == czech.Normalize(strings.TrimSpace(ref)) {
			found = append(found, r)
		}
	}
	if len(found) == 1 {
		return found[0], nil
	}
	return Recipe{}, domain.ErrInvalid.WithMessage(i18n.T("Takový recept v tomto plánu nejde použít: neexistuje, je jich víc se stejným názvem, nebo je soukromý a plán je společný."))
}

// Restriction is what somebody must not eat.
type Restriction struct {
	core.Object
	Avoid []string `json:"avoid"`
}

func queryRestrictions(ctx context.Context, c *ops.Call, where string, args pgx.NamedArgs) ([]Restriction, error) {
	rows, err := c.Tx.Query(ctx, `SELECT `+core.Columns+`, x.avoid`+core.From+` JOIN meal_restrictions x ON x.object_id=o.id
		WHERE `+core.Visible("o")+` AND o.archived_at IS NULL AND (`+where+`) ORDER BY lower(o.title), o.id`, core.Args(c, args))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (x Restriction, err error) {
		err = r.Scan(append(x.Dest(), &x.Avoid)...)
		x.Object.Done(c.ID)
		return x, err
	})
}

// Stock is what is confirmed to be at home.
type Stock struct {
	core.Object
	Quantity *float64 `json:"quantity,omitempty"` // empty = enough
	Unit     string   `json:"unit,omitempty"`

	confirmed time.Time // when the state began
}

func queryStock(ctx context.Context, c *ops.Call, where string, args pgx.NamedArgs) ([]Stock, error) {
	rows, err := c.Tx.Query(ctx, `SELECT `+core.Columns+`, x.quantity::float8, x.unit, x.confirmed_at`+core.From+` JOIN meal_stock x ON x.object_id=o.id
		WHERE `+core.Visible("o")+` AND o.archived_at IS NULL AND (`+where+`) ORDER BY lower(o.title), o.id`, core.Args(c, args))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (x Stock, err error) {
		err = r.Scan(append(x.Dest(), &x.Quantity, &x.Unit, &x.confirmed)...)
		x.Object.Done(c.ID)
		return x, err
	})
}

// Entry is one planned dish.
type Entry struct {
	Meal     string `json:"meal"`
	MealName string `json:"meal_name"`
	Title    string `json:"title"`
	RecipeID string `json:"recipe_id,omitempty"`
	Portions int    `json:"portions"`
	// Conflicts name a restriction and the ingredient that breaks it; Unknown
	// the ingredients, or the whole dish, whose composition nobody entered.
	Conflicts []string `json:"conflicts,omitempty"`
	Unknown   []string `json:"unknown_composition,omitempty"`

	ingredients []Ingredient
	per         int
}

// DayPlan is one day of the week.
type DayPlan struct {
	Date  recur.Date `json:"date"`
	Name  string     `json:"day"`
	Meals []Entry    `json:"meals"`
}

// Week is the plan of a space for one week. Without an ID nothing was planned.
type Week struct {
	ID      string     `json:"id,omitempty"`
	Version int        `json:"version,omitempty"`
	Space   string     `json:"space"`
	Monday  recur.Date `json:"monday"`
	Days    []DayPlan  `json:"days"`
	// Visibility says who sees the stored plan.
	Visibility string `json:"visibility,omitempty"`
	// Unchecked: the caller may not read dietary restrictions, so a meal without
	// a warning is not said to suit everybody.
	Unchecked bool `json:"restrictions_unchecked,omitempty"`

	Writable  bool `json:"-"`
	spaceID   string
	spaceKind domain.SpaceKind
	listID    string
}

// DayNames start with Monday.
var DayNames = []string{i18n.T("pondělí"), i18n.T("úterý"), i18n.T("středa"), i18n.T("čtvrtek"), i18n.T("pátek"), i18n.T("sobota"), i18n.T("neděle")}

// Monday of the week of a day.
func Monday(d recur.Date) recur.Date { return d.AddDays(-((int(d.Weekday()) + 6) % 7)) }

// Text says the plan aloud.
func (w Week) Text() string {
	var b strings.Builder
	for _, d := range w.Days {
		if len(d.Meals) == 0 {
			continue
		}
		parts := make([]string, len(d.Meals))
		for i, e := range d.Meals {
			parts[i] = strings.ToLower(e.MealName) + " " + e.Title
			if len(e.Conflicts) > 0 {
				parts[i] += i18n.T(" (pozor: ") + strings.Join(e.Conflicts, ", ") + ")"
			}
			if len(e.Unknown) > 0 {
				parts[i] += i18n.T(" (složení neznámé)")
			}
		}
		fmt.Fprintf(&b, i18n.T("%s %d. %d.: %s.\n"), d.Name, d.Date.Day, int(d.Date.Month), strings.Join(parts, "; "))
	}
	if b.Len() == 0 {
		return i18n.T("Na tyto dny není nic naplánované.")
	}
	if w.Unchecked {
		b.WriteString(uncheckedNote)
	}
	return strings.TrimRight(b.String(), "\n")
}

var uncheckedNote = i18n.T("Omezení ve stravě nesmíte číst, proto u jídel nejsou zohledněná.")

func day(c *ops.Call, s string) (recur.Date, error) {
	if s == "" {
		return recur.DateOf(c.Now, c.Location), nil
	}
	d, err := recur.ParseDate(s)
	if err != nil || d.Year < 2000 || d.Year > 2200 {
		return d, domain.ErrInvalid.WithMessage(i18n.T("Datum napište jako RRRR-MM-DD."))
	}
	return d, nil
}

// planSpace is the space of a plan: the one named, else the family, else the
// caller's own.
func planSpace(c *ops.Call, name string) (domain.Access, error) {
	if name != "" {
		a, err := c.ID.ResolveSpace(name)
		if err != nil || a.Space.Kind == domain.SpaceWork {
			return a, domain.ErrNotFound.WithMessage(i18n.T("Takový prostor neexistuje nebo k němu nemáte přístup."))
		}
		return a, nil
	}
	for _, kind := range []domain.SpaceKind{domain.SpaceFamily, domain.SpacePrivate} {
		for _, a := range c.ID.Access {
			if a.Space.Kind == kind && (kind == domain.SpaceFamily || a.Space.Slug == "private:"+c.ID.Principal.Name) {
				return a, nil
			}
		}
	}
	return domain.Access{}, domain.ErrNotFound.WithMessage(i18n.T("Uveďte, čí jídelníček chcete."))
}

// GetWeek reads the plan of the week of a day. Reading never creates it.
func GetWeek(ctx context.Context, c *ops.Call, date recur.Date, space string) (Week, error) {
	a, err := planSpace(c, space)
	if err != nil {
		return Week{}, err
	}
	w := Week{Space: a.Space.Slug, Monday: Monday(date), spaceID: a.Space.ID, spaceKind: a.Space.Kind, Writable: a.CanWrite() && !c.ID.Principal.SharedDevice()}
	for i, name := range DayNames {
		w.Days = append(w.Days, DayPlan{Date: w.Monday.AddDays(i), Name: name, Meals: []Entry{}})
	}
	var o core.Object
	err = c.Tx.QueryRow(ctx, `SELECT `+core.Columns+`, coalesce(x.list_id::text,'')`+core.From+` JOIN meal_weeks x ON x.object_id=o.id
		WHERE x.space_id=@space AND x.monday=@monday::text::date AND `+core.Visible("o"),
		core.Args(c, pgx.NamedArgs{"space": a.Space.ID, "monday": w.Monday.String()})).Scan(append(o.Dest(), &w.listID)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return w, nil
	}
	if err != nil {
		return w, err
	}
	o.Done(c.ID)
	w.ID, w.Version, w.Visibility = o.ID, o.Version, o.Visibility
	return w, w.fill(ctx, c)
}

func (w *Week) fill(ctx context.Context, c *ops.Call) error {
	rows, err := c.Tx.Query(ctx, `SELECT day::text, meal, coalesce(recipe_id::text,''), title, portions FROM meal_entries WHERE week_id=$1`, w.ID)
	if err != nil {
		return err
	}
	type row struct {
		day string
		e   Entry
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (x row, err error) {
		err = r.Scan(&x.day, &x.e.Meal, &x.e.RecipeID, &x.e.Title, &x.e.Portions)
		return x, err
	})
	if err != nil {
		return err
	}
	recipes, err := queryRecipes(ctx, c, `o.id IN (SELECT recipe_id FROM meal_entries WHERE week_id=@week)`, pgx.NamedArgs{"week": w.ID})
	if err != nil {
		return err
	}
	// Restrictions are told only to who may read them.
	var diets []Restriction
	if c.May(ctx, "meal_restriction_list") {
		if diets, err = queryRestrictions(ctx, c, `o.space_id=@space OR sp.kind='family'`, pgx.NamedArgs{"space": w.spaceID}); err != nil {
			return err
		}
	} else {
		w.Unchecked = true
	}
	order := func(meal string) int { return slices.IndexFunc(Meals, func(m Meal) bool { return m.Key == meal }) }
	slices.SortFunc(list, func(a, b row) int { return order(a.e.Meal) - order(b.e.Meal) })
	for _, x := range list {
		e := x.e
		e.MealName = mealName(e.Meal)
		if e.RecipeID != "" {
			i := slices.IndexFunc(recipes, func(r Recipe) bool { return r.ID == e.RecipeID })
			if i < 0 {
				continue // not for this caller, without a trace
			}
			e.Title, e.ingredients, e.per = recipes[i].Title, recipes[i].Ingredients, recipes[i].Portions
		}
		check(c, &e, diets)
		for i := range w.Days {
			if w.Days[i].Date.String() == x.day {
				w.Days[i].Meals = append(w.Days[i].Meals, e)
			}
		}
	}
	return nil
}

// check marks what breaks a restriction and what nobody described. It matches
// only what was entered: the name of an ingredient and what it contains.
// An unknown composition is told also when there is no restriction yet. The
// restrictions an answer quotes are its sources.
func check(c *ops.Call, e *Entry, diets []Restriction) {
	if len(e.ingredients) == 0 {
		e.Unknown = []string{e.Title}
		return
	}
	for _, in := range e.ingredients {
		if !in.Known {
			e.Unknown = append(e.Unknown, in.Name)
		}
		for _, d := range diets {
			for _, avoid := range d.Avoid {
				if says(in.Name, avoid) || slices.ContainsFunc(in.Contains, func(s string) bool { return says(s, avoid) }) {
					c.Source(d.ID)
					e.Conflicts = append(e.Conflicts, fmt.Sprintf(i18n.T("%s: %s obsahuje %s"), d.Title, in.Name, avoid))
					break
				}
			}
		}
	}
}

// says: text has every word of term, whatever the form.
func says(text, term string) bool {
	have, want := czech.Tokens(text), czech.Tokens(term)
	if len(want) == 0 {
		return czech.Normalize(text) == czech.Normalize(term)
	}
	return !slices.ContainsFunc(want, func(t string) bool { return !slices.Contains(have, t) })
}

// lockWeek finds or creates the week of a space and holds it, so that two
// people planning at once follow each other.
// A nil version does not insist; 0 says the week must not exist yet.
func lockWeek(ctx context.Context, c *ops.Call, a domain.Access, monday recur.Date, version *int) (core.Object, error) {
	if !a.CanWrite() || c.ID.Principal.SharedDevice() {
		return core.Object{}, domain.ErrForbidden.WithMessage(i18n.T("Do tohoto jídelníčku nemůžete zapisovat."))
	}
	if _, err := c.Tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('meals.week:' || $1 || $2))`, a.Space.ID, monday.String()); err != nil {
		return core.Object{}, err
	}
	var id string
	err := c.Tx.QueryRow(ctx, `SELECT object_id::text FROM meal_weeks WHERE space_id=$1 AND monday=$2::text::date`, a.Space.ID, monday.String()).Scan(&id)
	switch {
	case err == nil && version != nil && *version == 0:
		return core.Object{}, domain.ErrVersionConflict
	case err == nil:
		seen := 0
		if version != nil {
			seen = *version
		}
		return core.LockWritable(ctx, c, KindWeek, id, seen)
	case !errors.Is(err, pgx.ErrNoRows):
		return core.Object{}, err
	case version != nil && *version != 0:
		return core.Object{}, domain.ErrVersionConflict
	}
	end := monday.AddDays(6)
	o, err := core.Insert(ctx, c, core.New{Kind: KindWeek, Space: a.Space.Slug,
		Title: fmt.Sprintf(i18n.T("Jídelníček %d. %d. – %d. %d. %d"), monday.Day, int(monday.Month), end.Day, int(end.Month), end.Year)})
	if err != nil {
		return o, err
	}
	_, err = c.Tx.Exec(ctx, `INSERT INTO meal_weeks(object_id,space_id,monday) VALUES($1,$2,$3::text::date)`, o.ID, a.Space.ID, monday.String())
	return o, err
}
