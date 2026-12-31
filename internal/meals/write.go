package meals

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/lists"
	"familyhub/internal/ops"

	"github.com/jackc/pgx/v5"
)

// IngredientIn is one ingredient as it is entered.
type IngredientIn struct {
	Text     string   `json:"text,omitempty" desc:"Surovina i s množstvím: „200 g mouky“, „2 vejce“, „sůl“." max:"200"`
	Name     string   `json:"name,omitempty" desc:"Nebo jen název, když množství posíláš zvlášť." max:"200"`
	Quantity *float64 `json:"quantity,omitempty" desc:"Množství." min:"0.001" max:"100000"`
	Unit     string   `json:"unit,omitempty" desc:"ks, g, kg, ml, l, bal…" max:"20"`
	Contains []string `json:"contains,omitempty" desc:"Co z hlídaných látek obsahuje (lepek, mléko, ořechy…). Jen podle údaje od uživatele nebo z obalu, NIKDY neodhaduj." max:"20"`
	Free     bool     `json:"free,omitempty" desc:"true = uživatel potvrdil, že žádnou hlídanou látku neobsahuje. Bez contains i free je složení neznámé."`
}

func ingredients(in []IngredientIn) ([]Ingredient, error) {
	out := make([]Ingredient, 0, len(in))
	for _, x := range in {
		_, _, line, _, err := lists.Need(lists.ItemIn{Text: x.Text, Name: x.Name, Quantity: x.Quantity, Unit: x.Unit})
		if err != nil {
			return nil, domain.ErrInvalid.WithMessage(i18n.T("U suroviny chybí název."))
		}
		contains, err := words(x.Contains)
		if err != nil {
			return nil, err
		}
		if x.Free && len(contains) > 0 {
			return nil, domain.ErrInvalid.WithMessage(i18n.T("Surovina nemůže zároveň něco obsahovat a být bez hlídaných látek."))
		}
		out = append(out, Ingredient{Name: line.Name, Quantity: line.Quantity, Unit: line.Unit, Known: x.Free || len(contains) > 0, Contains: contains})
	}
	return out, nil
}

// words cleans a short list of substances.
func words(in []string) (out []string, err error) {
	for _, s := range in {
		s = strings.Join(strings.Fields(s), " ")
		if utf8.RuneCountInString(s) > 60 {
			return nil, domain.ErrInvalid.WithMessage(i18n.T("Název látky může mít nejvýš 60 znaků."))
		}
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out, nil
}

// RecipeIn is a new recipe.
type RecipeIn struct {
	Name        string         `json:"name" desc:"Název jídla." max:"200"`
	Portions    int            `json:"portions" desc:"Pro kolik porcí jsou množství surovin." min:"1" max:"100"`
	Ingredients []IngredientIn `json:"ingredients,omitempty" desc:"Suroviny. Neznáš-li je, vynech; Hub je označí jako neznámé." max:"100"`
	Steps       string         `json:"steps,omitempty" desc:"Postup." max:"5000"`
	Space       string         `json:"space,omitempty" desc:"Slug z whoami. Bez něj rodinný, když do něj smíte psát, jinak soukromý."`
}

// CreateRecipe stores a recipe.
func CreateRecipe(ctx context.Context, c *ops.Call, in RecipeIn) (Recipe, error) {
	list, err := ingredients(in.Ingredients)
	if err != nil {
		return Recipe{}, err
	}
	space := in.Space
	if space == "" {
		if a, err := planSpace(c, ""); err == nil && a.CanWrite() {
			space = a.Space.Slug
		}
	}
	o, err := core.Insert(ctx, c, core.New{Kind: KindRecipe, Space: space, Title: in.Name, Body: body(list, in.Steps)})
	if err != nil {
		return Recipe{}, err
	}
	if _, err := c.Tx.Exec(ctx, `INSERT INTO recipes(object_id,portions,ingredients,steps) VALUES($1,$2,$3,$4)`,
		o.ID, in.Portions, list, in.Steps); err != nil {
		return Recipe{}, err
	}
	return GetRecipe(ctx, c, o.ID)
}

func body(list []Ingredient, steps string) string {
	var b strings.Builder
	for _, i := range list {
		b.WriteString(i.Name + "\n")
	}
	return b.String() + steps
}

// RecipeUpdateIn changes a recipe; what is left out stays.
type RecipeUpdateIn struct {
	ID          string          `json:"id" desc:"ID receptu."`
	Version     int             `json:"version" desc:"Verze, kterou jsi viděl." min:"1"`
	Name        *string         `json:"name,omitempty" desc:"Nový název." max:"200"`
	Portions    *int            `json:"portions,omitempty" desc:"Pro kolik porcí." min:"1" max:"100"`
	Ingredients *[]IngredientIn `json:"ingredients,omitempty" desc:"Všechny suroviny znovu." max:"100"`
	Steps       *string         `json:"steps,omitempty" desc:"Postup." max:"5000"`
	Archived    *bool           `json:"archived,omitempty" desc:"true = schovat do archivu."`
}

// UpdateRecipe changes a recipe. Plans that use it follow it.
func UpdateRecipe(ctx context.Context, c *ops.Call, in RecipeUpdateIn) (Recipe, error) {
	o, err := core.LockWritable(ctx, c, KindRecipe, in.ID, in.Version)
	if err != nil {
		return Recipe{}, err
	}
	r, err := GetRecipe(ctx, c, o.ID)
	if err != nil {
		return r, err
	}
	if in.Portions != nil {
		if *in.Portions < 1 || *in.Portions > 100 {
			return r, domain.ErrInvalid.WithMessage(i18n.T("Porcí může být 1 až 100."))
		}
		r.Portions = *in.Portions
	}
	if in.Ingredients != nil {
		if r.Ingredients, err = ingredients(*in.Ingredients); err != nil {
			return r, err
		}
	}
	if in.Steps != nil {
		r.Steps = *in.Steps
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE recipes SET portions=$2, ingredients=$3, steps=$4 WHERE object_id=$1`,
		o.ID, r.Portions, r.Ingredients, r.Steps); err != nil {
		return r, err
	}
	text := body(r.Ingredients, r.Steps)
	if err := core.Update(ctx, c, &o, core.Change{Title: in.Name, Archived: in.Archived, Body: &text}, "updated", nil); err != nil {
		return r, err
	}
	return GetRecipe(ctx, c, o.ID)
}

// PlanIn puts a dish into a slot or empties it.
type PlanIn struct {
	Date     string `json:"date" desc:"Den RRRR-MM-DD." max:"10"`
	Meal     string `json:"meal" desc:"breakfast = snídaně, snack = svačina, lunch = oběd, afternoon = odpolední svačina, dinner = večeře." enum:"breakfast,snack,lunch,afternoon,dinner"`
	Recipe   string `json:"recipe,omitempty" desc:"ID nebo název receptu." max:"200"`
	Title    string `json:"title,omitempty" desc:"Jídlo bez receptu (suroviny pak Hub nezná). Bez recipe i title se místo vyprázdní." max:"200"`
	Portions int    `json:"portions,omitempty" desc:"Kolik porcí; výchozí podle receptu, jinak 4." min:"1" max:"100"`
	Space    string `json:"space,omitempty" desc:"Čí jídelníček, výchozí rodinný."`
	Version  *int   `json:"version,omitempty" desc:"Verze týdne, kterou jsi viděl; 0 = týden ještě neměl existovat."`
}

// SetMeal changes one slot of the plan.
func SetMeal(ctx context.Context, c *ops.Call, in PlanIn) (Week, error) {
	d, err := day(c, in.Date)
	if err != nil {
		return Week{}, err
	}
	a, err := planSpace(c, in.Space)
	if err != nil {
		return Week{}, err
	}
	o, err := lockWeek(ctx, c, a, Monday(d), in.Version)
	if err != nil {
		return Week{}, err
	}
	var recipeID *string
	title, n := strings.Join(strings.Fields(in.Title), " "), in.Portions
	if in.Recipe != "" {
		r, err := findRecipe(ctx, c, in.Recipe, a.Space.ID)
		if err != nil {
			return Week{}, err
		}
		recipeID, title = &r.ID, ""
		if n == 0 {
			n = r.Portions
		}
	}
	if n == 0 {
		n = 4
	}
	if recipeID == nil && title == "" {
		_, err = c.Tx.Exec(ctx, `DELETE FROM meal_entries WHERE week_id=$1 AND day=$2::text::date AND meal=$3`, o.ID, d.String(), in.Meal)
	} else {
		_, err = c.Tx.Exec(ctx, `INSERT INTO meal_entries(week_id,day,meal,recipe_id,title,portions) VALUES($1,$2::text::date,$3,$4,$5,$6)
			ON CONFLICT (week_id,day,meal) DO UPDATE SET recipe_id=excluded.recipe_id, title=excluded.title, portions=excluded.portions`,
			o.ID, d.String(), in.Meal, recipeID, title, n)
	}
	if err != nil {
		return Week{}, err
	}
	if err := core.Update(ctx, c, &o, core.Change{}, "planned", map[string]any{"date": d.String(), "meal": in.Meal}); err != nil {
		return Week{}, err
	}
	return GetWeek(ctx, c, d, a.Space.Slug)
}

// StockIn confirms what is at home.
type StockIn struct {
	Name     string   `json:"name" desc:"Co doma je." max:"200"`
	Quantity *float64 `json:"quantity,omitempty" desc:"Kolik. Bez množství = je toho dost, nekupovat." min:"0.001" max:"100000"`
	Unit     string   `json:"unit,omitempty" desc:"ks, g, kg, ml, l, bal…" max:"20"`
	Space    string   `json:"space,omitempty" desc:"Čí zásoby, výchozí rodinné."`
	Remove   bool     `json:"remove,omitempty" desc:"true = už doma není."`
}

// Record names the record a write changed or removed.
type Record struct {
	ID         string `json:"id"`
	Version    int    `json:"version"`
	Visibility string `json:"visibility"`
	Removed    bool   `json:"removed,omitempty"`
}

func record(o core.Object) *Record {
	return &Record{ID: o.ID, Version: o.Version, Visibility: o.Visibility}
}

// removed deletes a record and says which it was.
func removed(ctx context.Context, c *ops.Call, o *core.Object) (*Record, error) {
	gone := &Record{ID: o.ID, Version: o.Version + 1, Visibility: o.Visibility, Removed: true}
	return gone, core.Delete(ctx, c, o)
}

// StockList is what is confirmed to be at home.
type StockList struct {
	Items   []Stock `json:"items"`
	Changed *Record `json:"changed,omitempty"` // only of a write
}

func (l StockList) Text() string {
	if len(l.Items) == 0 {
		return i18n.T("Žádné potvrzené zásoby.")
	}
	parts := make([]string, len(l.Items))
	for i, s := range l.Items {
		parts[i] = s.Title + " " + stockAmount(s)
	}
	return i18n.T("Doma: ") + strings.Join(parts, ", ") + "."
}

func stockAmount(s Stock) string {
	if s.Quantity == nil {
		return i18n.T("(dost)")
	}
	return "(" + i18n.Decimal(fmt.Sprintf("%g", *s.Quantity)) + " " + lists.UnitName(s.Unit, *s.Quantity) + ")"
}

func stockList(ctx context.Context, c *ops.Call) (StockList, error) {
	items, err := queryStock(ctx, c, `true`, nil)
	if items == nil {
		items = []Stock{}
	}
	return StockList{Items: items}, err
}

// existing finds the record of a space with the same name, under a lock that
// makes two people entering it at once follow each other.
func existing(ctx context.Context, c *ops.Call, kind, spaceID, name string) (string, error) {
	if _, err := c.Tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('meals.' || $1 || $2))`, kind, spaceID); err != nil {
		return "", err
	}
	rows, err := c.Tx.Query(ctx, `SELECT o.id::text, o.title FROM objects o WHERE o.kind=@kind AND o.space_id=@space
		AND o.archived_at IS NULL AND `+core.Visible("o"), core.Args(c, pgx.NamedArgs{"kind": kind, "space": spaceID}))
	if err != nil {
		return "", err
	}
	var id, title, found string
	_, err = pgx.ForEachRow(rows, []any{&id, &title}, func() error {
		if lists.NameKey(title) == lists.NameKey(name) {
			found = id
		}
		return nil
	})
	return found, err
}

// writable finds the space a record of the kitchen goes into.
func writable(c *ops.Call, name string) (domain.Access, error) {
	a, err := planSpace(c, name)
	if err == nil && (!a.CanWrite() || c.ID.Principal.SharedDevice()) {
		err = domain.ErrForbidden.WithMessage(i18n.T("Sem nemůžete zapisovat."))
	}
	return a, err
}

// SetStock confirms, changes or removes a stock.
func SetStock(ctx context.Context, c *ops.Call, in StockIn) (StockList, error) {
	a, err := writable(c, in.Space)
	if err != nil {
		return StockList{}, err
	}
	_, unit, line, total, err := lists.Need(lists.ItemIn{Name: in.Name, Quantity: in.Quantity, Unit: in.Unit})
	if err != nil {
		return StockList{}, err
	}
	id, err := existing(ctx, c, KindStock, a.Space.ID, line.Name)
	if err != nil {
		return StockList{}, err
	}
	var o core.Object
	var gone *Record
	name := lists.NameKey(line.Name)
	switch {
	case id != "":
		if o, err = core.LockWritable(ctx, c, KindStock, id, 0); err != nil {
			return StockList{}, err
		}
		if in.Remove {
			if _, err = c.Tx.Exec(ctx, `UPDATE meal_stock SET confirmed_at=$2 WHERE object_id=$1`, id, c.Now); err != nil {
				return StockList{}, err
			}
			gone, err = removed(ctx, c, &o)
			break
		}
		var same bool
		if same, err = stockIs(ctx, c, o, unit, total); err != nil || same {
			break // confirming the same again changes nothing
		}
		if _, err = c.Tx.Exec(ctx, `UPDATE meal_stock SET quantity=$2, unit=$3, confirmed_at=$4 WHERE object_id=$1`,
			id, line.Quantity, line.Unit, c.Now); err != nil {
			return StockList{}, err
		}
		err = core.Update(ctx, c, &o, core.Change{}, "confirmed", nil)
	case in.Remove:
		err = domain.ErrNotFound.WithMessage(i18n.T("Takovou zásobu neevidujeme."))
	default:
		if o, err = core.Insert(ctx, c, core.New{Kind: KindStock, Space: a.Space.Slug, Title: line.Name}); err != nil {
			return StockList{}, err
		}
		_, err = c.Tx.Exec(ctx, `INSERT INTO meal_stock(object_id,quantity,unit,name_key,confirmed_at) VALUES($1,$2,$3,$4,$5)`,
			o.ID, line.Quantity, line.Unit, name, c.Now)
	}
	if err != nil {
		return StockList{}, err
	}
	if gone == nil {
		gone = record(o)
	}
	out, err := stockList(ctx, c)
	out.Changed = gone
	return out, err
}

// stockIs tells whether a stock holds this amount already.
func stockIs(ctx context.Context, c *ops.Call, o core.Object, unit string, total *float64) (bool, error) {
	held, err := queryStock(ctx, c, `o.id=@id`, pgx.NamedArgs{"id": o.ID})
	if err != nil || len(held) == 0 {
		return false, err
	}
	s, err := said(held[0])
	if err != nil || s.Total == nil || total == nil {
		return err == nil && s.Total == nil && total == nil, err
	}
	return s.Unit == unit && *s.Total == *total, nil
}

// said is what a confirmed stock tells about bought goods.
func said(s Stock) (lists.Stock, error) {
	_, unit, _, total, err := lists.Need(lists.ItemIn{Name: s.Title, Quantity: s.Quantity, Unit: s.Unit})
	return lists.Stock{Key: lists.NameKey(s.Title), Unit: unit, Total: total, Since: s.confirmed}, err
}

// RestrictionIn says what somebody must not eat.
type RestrictionIn struct {
	Who    string   `json:"who" desc:"Koho se to týká, například jméno dítěte." max:"100"`
	Avoid  []string `json:"avoid,omitempty" desc:"Co nesmí: lepek, mléko, ořechy… Prázdné = omezení zrušit." max:"30"`
	Space  string   `json:"space,omitempty" desc:"Kdo to uvidí, výchozí rodinný prostor."`
	OnWall bool     `json:"show_on_devices,omitempty" desc:"true = smí se ukázat i na panelu a hlasem (jinak ne)."`
}

// Restrictions is the list of them.
type Restrictions struct {
	Items   []Restriction `json:"items"`
	Changed *Record       `json:"changed,omitempty"` // only of a write
}

func (l Restrictions) Text() string {
	if len(l.Items) == 0 {
		return i18n.T("Žádná omezení ve stravě nejsou zadaná.")
	}
	parts := make([]string, len(l.Items))
	for i, r := range l.Items {
		parts[i] = r.Title + ": " + strings.Join(r.Avoid, ", ")
	}
	return i18n.T("Omezení: ") + strings.Join(parts, "; ") + "."
}

func restrictionList(ctx context.Context, c *ops.Call) (Restrictions, error) {
	items, err := queryRestrictions(ctx, c, `true`, nil)
	if items == nil {
		items = []Restriction{}
	}
	return Restrictions{Items: items}, err
}

// SetRestriction stores what one person avoids.
func SetRestriction(ctx context.Context, c *ops.Call, in RestrictionIn) (Restrictions, error) {
	a, err := writable(c, in.Space)
	if err != nil {
		return Restrictions{}, err
	}
	avoid, err := words(in.Avoid)
	if err != nil {
		return Restrictions{}, err
	}
	id, err := existing(ctx, c, KindRestriction, a.Space.ID, in.Who)
	if err != nil {
		return Restrictions{}, err
	}
	quiet := !in.OnWall
	var o core.Object
	var gone *Record
	switch {
	case id != "":
		if o, err = core.LockWritable(ctx, c, KindRestriction, id, 0); err != nil {
			return Restrictions{}, err
		}
		if len(avoid) == 0 {
			gone, err = removed(ctx, c, &o)
			break
		}
		if _, err = c.Tx.Exec(ctx, `UPDATE meal_restrictions SET avoid=$2 WHERE object_id=$1`, id, avoid); err != nil {
			return Restrictions{}, err
		}
		err = core.Update(ctx, c, &o, core.Change{Quiet: &quiet}, "updated", nil)
	case len(avoid) == 0:
		err = domain.ErrNotFound.WithMessage(i18n.T("Takové omezení neevidujeme."))
	default:
		if o, err = core.Insert(ctx, c, core.New{Kind: KindRestriction, Space: a.Space.Slug, Title: in.Who, Quiet: quiet}); err != nil {
			return Restrictions{}, err
		}
		_, err = c.Tx.Exec(ctx, `INSERT INTO meal_restrictions(object_id,avoid) VALUES($1,$2)`, o.ID, avoid)
	}
	if err != nil {
		return Restrictions{}, err
	}
	if gone == nil {
		gone = record(o)
	}
	out, err := restrictionList(ctx, c)
	out.Changed = gone
	return out, err
}
