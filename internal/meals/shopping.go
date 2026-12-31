package meals

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/lists"
	"familyhub/internal/ops"

	"github.com/jackc/pgx/v5"
)

// Line is one ingredient of the week after portions and stock.
type Line struct {
	Name     string   `json:"name"`
	Quantity *float64 `json:"quantity,omitempty"` // still missing
	Unit     string   `json:"unit,omitempty"`
	Summary  string   `json:"summary"`
	AtHome   string   `json:"at_home,omitempty"` // what the confirmed stock covers or says
	// Change against the last export: new, more, less, same, gone.
	Change string `json:"change"`
	Note   string `json:"note,omitempty"` // bought, removed or edited by a person meanwhile

	key   string
	base  string
	total *float64
}

// Shopping is the preview of what an export of a week would ask for.
type Shopping struct {
	Week   string `json:"week_id,omitempty"`
	ListID string `json:"list_id,omitempty"` // empty: none yet, or one has to be named
	List   string `json:"list,omitempty"`
	// ListVisibility says who will see what is written there.
	ListVisibility string   `json:"list_visibility,omitempty"`
	Missing        []Line   `json:"missing"` // to buy
	Covered        []Line   `json:"covered"` // the stock is enough
	Gone           []Line   `json:"gone"`    // exported before, not needed now
	Unknown        []string `json:"unknown"` // dishes whose ingredients nobody entered
	// Token confirms exactly this preview; give it to the export.
	Token string `json:"token"`
}

// Text reads the preview.
func (s Shopping) Text() string {
	var b strings.Builder
	if len(s.Missing) == 0 {
		b.WriteString(i18n.T("Podle jídelníčku nic nechybí."))
	} else {
		parts := make([]string, len(s.Missing))
		for i, l := range s.Missing {
			parts[i] = l.Summary
		}
		b.WriteString(i18n.T("Chybí: ") + strings.Join(parts, ", ") + ".")
	}
	if len(s.Gone) > 0 {
		b.WriteString(fmt.Sprintf(i18n.T(" Už není potřeba: %d."), len(s.Gone)))
	}
	if len(s.Unknown) > 0 {
		b.WriteString(i18n.T(" Bez surovin: ") + strings.Join(s.Unknown, ", ") + ".")
	}
	if s.List != "" {
		b.WriteString(i18n.T(" Seznam „") + s.List + i18n.T("“ uvidí: ") + s.ListVisibility + ".")
	}
	b.WriteString(i18n.T(" Na seznam se zapíše až po potvrzení."))
	return b.String()
}

// needs sums the ingredients of a week over its portions.
func needs(w Week) (out []Line, unknown []string, err error) {
	at := map[string]int{}
	for _, d := range w.Days {
		for _, e := range d.Meals {
			if len(e.ingredients) == 0 {
				if !slices.Contains(unknown, e.Title) {
					unknown = append(unknown, e.Title)
				}
				continue
			}
			factor := float64(e.Portions) / float64(e.per)
			for _, in := range e.ingredients {
				key, base, line, total, err := lists.Need(lists.ItemIn{Name: in.Name, Quantity: in.Quantity, Unit: in.Unit})
				if err != nil {
					return nil, nil, err
				}
				i, ok := at[key]
				if !ok {
					i = len(out)
					at[key] = i
					out = append(out, Line{Name: line.Name, key: key, base: base})
				}
				if total != nil {
					sum := *total * factor
					if out[i].total != nil {
						sum += *out[i].total
					}
					out[i].total = &sum
				}
			}
		}
	}
	return out, unknown, nil
}

// subtract takes away what is confirmed to be at home. Only amounts of one
// kind of unit are compared; anything else is shown and left to the person.
func subtract(l *Line, stock []Stock) (covered bool, err error) {
	name := lists.NameKey(l.Name)
	var have float64
	var counted bool
	var other []string
	for _, s := range stock {
		if lists.NameKey(s.Title) != name {
			continue
		}
		if s.Quantity == nil {
			l.AtHome = i18n.T("máme dost")
			return true, nil
		}
		_, base, _, total, err := lists.Need(lists.ItemIn{Name: s.Title, Quantity: s.Quantity, Unit: s.Unit})
		if err != nil {
			return false, err
		}
		if base == l.base && l.total != nil {
			have, counted = have+*total, true
			continue
		}
		_, _, text := lists.Amount(*total, base)
		other = append(other, text)
	}
	if counted {
		_, _, text := lists.Amount(have, l.base)
		l.AtHome = i18n.T("doma ") + text
		rest := *l.total - have
		if rest <= 0.0005 {
			return true, nil
		}
		l.total = &rest
	}
	if len(other) > 0 {
		l.AtHome = strings.TrimPrefix(l.AtHome+i18n.T(", doma také ")+strings.Join(other, i18n.T(" a "))+i18n.T(" (nesrovnáno)"), ", ")
	}
	return false, nil
}

// finish rounds what is counted in pieces up and writes the summary.
func (l *Line) finish() {
	l.Summary = l.Name
	if l.total == nil {
		return
	}
	t := *l.total
	if l.base != "g" && l.base != "ml" {
		t = math.Ceil(t - 0.0005)
	}
	t = math.Max(math.Round(t*1000)/1000, 0.001)
	l.total = &t
	q, unit, text := lists.Amount(t, l.base)
	l.Quantity, l.Unit = &q, unit
	l.Summary += " (" + text + ")"
}

// target is the list a week goes to: the one named, else the one of the last
// export, else the one of the week's space. A list of another space is never
// taken by itself. Without the right to read lists there is none.
func target(ctx context.Context, c *ops.Call, w Week, ref string) (lists.Summary, error) {
	if !c.May(ctx, "list_get") {
		if ref != "" {
			return lists.Summary{}, domain.ErrForbidden.WithMessage(i18n.T("Nákupní seznamy jsou vypnuté nebo k nim nemáte přístup."))
		}
		return lists.Summary{}, nil
	}
	if ref == "" && w.listID != "" {
		l, err := lists.Find(ctx, c, w.listID, "")
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			return lists.Summary{}, err
		}
		if err == nil && l.SpaceID == w.spaceID && l.ArchivedAt == nil {
			return l, nil
		}
	}
	return lists.Find(ctx, c, ref, w.spaceID)
}

// stocks reads what is at home for a week, and what that and what ran out say
// about goods bought before.
func stocks(ctx context.Context, c *ops.Call, w Week) ([]Stock, []lists.Stock, error) {
	at, err := queryStock(ctx, c, `o.space_id=@space OR sp.kind='family'`, pgx.NamedArgs{"space": w.spaceID})
	if err != nil {
		return nil, nil, err
	}
	out := make([]lists.Stock, len(at))
	for i, s := range at {
		if out[i], err = said(s); err != nil {
			return nil, nil, err
		}
	}
	// A removed stock is visible to nobody; only its name and time are read,
	// within spaces of the caller.
	spaces := []string{w.spaceID}
	for _, a := range c.ID.Access {
		if a.Space.Kind == domain.SpaceFamily {
			spaces = append(spaces, a.Space.ID)
		}
	}
	rows, err := c.Tx.Query(ctx, `SELECT x.name_key, x.confirmed_at FROM meal_stock x JOIN objects o ON o.id=x.object_id
		WHERE o.deleted_at IS NOT NULL AND o.space_id=ANY($1::uuid[])`, spaces)
	if err != nil {
		return nil, nil, err
	}
	gone, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (s lists.Stock, err error) {
		err = r.Scan(&s.Key, &s.Since)
		return s, err
	})
	return at, append(out, gone...), err
}

// preview computes the need of a week and its difference from the last export.
// It also returns what the export writes and the stocks that lowered it.
func preview(ctx context.Context, c *ops.Call, w Week, list string) (Shopping, []lists.ItemIn, []lists.Stock, error) {
	s := Shopping{Week: w.ID, Missing: []Line{}, Covered: []Line{}, Gone: []Line{}, Unknown: []string{}}
	l, err := target(ctx, c, w, list)
	if err != nil {
		return s, nil, nil, err
	}
	s.ListID, s.List, s.ListVisibility = l.ID, l.Title, l.Visibility
	if l.ID == "" && w.spaceKind == domain.SpaceFamily && c.May(ctx, "list_get") {
		s.List, s.ListVisibility = lists.DefaultName, i18n.T("celá rodina") // made by the export
	}
	all, unknown, err := needs(w)
	if err != nil {
		return s, nil, nil, err
	}
	s.Unknown = append(s.Unknown, unknown...)
	stock, settled, err := stocks(ctx, c, w)
	if err != nil {
		return s, nil, nil, err
	}
	before := map[string]lists.Previous{}
	if s.ListID != "" && w.ID != "" {
		if before, err = lists.Exports(ctx, c, s.ListID, w.ID, settled); err != nil {
			return s, nil, nil, err
		}
	}
	items := []lists.ItemIn{}
	seen := map[string]bool{}
	for _, l := range all {
		covered, err := subtract(&l, stock)
		if err != nil {
			return s, nil, nil, err
		}
		if covered {
			l.finish()
			s.Covered = append(s.Covered, l)
			continue
		}
		l.finish()
		seen[l.key] = true
		old, known := before[l.key]
		l.Change = "new"
		if known {
			l.Change = "same"
			switch {
			case l.total != nil && old.Quantity != nil && *l.total > *old.Quantity+0.0005:
				l.Change = "more"
			case l.total != nil && old.Quantity != nil && *l.total < *old.Quantity-0.0005:
				l.Change = "less"
			}
			l.Note = note(old)
		}
		s.Missing = append(s.Missing, l)
		items = append(items, lists.ItemIn{Name: l.Name, Quantity: l.Quantity, Unit: l.Unit})
	}
	for key, old := range before {
		if seen[key] || old.Withdrawn || old.Name == "" {
			continue
		}
		s.Gone = append(s.Gone, Line{Name: old.Name, Summary: old.Name, Change: "gone", Note: note(old), key: key})
	}
	slices.SortFunc(s.Gone, func(a, b Line) int { return strings.Compare(a.key, b.key) })
	// The token is of the difference as shown and of what it starts from.
	raw, err := json.Marshal(struct {
		Week, List, Audience string
		Items                []lists.ItemIn
		Missing, Gone        []Line
		Before               map[string]lists.Previous
	}{w.ID, s.ListID, s.ListVisibility, items, s.Missing, s.Gone, before})
	if err != nil {
		return s, nil, nil, err
	}
	sum := sha256.Sum256(raw)
	s.Token = hex.EncodeToString(sum[:16])
	return s, items, settled, nil
}

func note(p lists.Previous) string {
	switch {
	case p.State == lists.Bought:
		return i18n.T("už koupeno, přidá se jen to navíc")
	case p.State == lists.Removed:
		return i18n.T("škrtli jste ji, zůstane tak")
	case p.Edited:
		return i18n.T("upravili jste ji, zůstane tak")
	}
	return ""
}

// ShoppingIn names the week.
type ShoppingIn struct {
	Date  string `json:"date,omitempty" desc:"Kterýkoli den týdne RRRR-MM-DD, výchozí dnes." max:"10"`
	Space string `json:"space,omitempty" desc:"Čí jídelníček (slug z whoami), výchozí rodinný."`
	List  string `json:"list,omitempty" desc:"ID nebo název nákupního seznamu; výchozí ten z minulého exportu, jinak Nákup." max:"100"`
}

// Preview computes what would be bought. It writes nothing.
func Preview(ctx context.Context, c *ops.Call, in ShoppingIn) (Shopping, error) {
	w, err := readWeek(ctx, c, in.Date, in.Space)
	if err != nil {
		return Shopping{}, err
	}
	s, _, _, err := preview(ctx, c, w, in.List)
	return s, err
}

func readWeek(ctx context.Context, c *ops.Call, date, space string) (Week, error) {
	d, err := day(c, date)
	if err != nil {
		return Week{}, err
	}
	return GetWeek(ctx, c, d, space)
}

// ExportIn confirms a preview.
type ExportIn struct {
	ShoppingIn
	Token string `json:"token" desc:"token z meal_shopping_preview, který uživatel viděl a potvrdil." max:"64"`
}

// Exported is what the export changed on the list, and the week it came from.
type Exported struct {
	lists.Diff
	Week *Record `json:"week,omitempty"`
}

// Export writes the need of a week into a shopping list. Repeating it changes
// only the difference; what people added, bought or edited stays.
func Export(ctx context.Context, c *ops.Call, in ExportIn) (Exported, error) {
	var out Exported
	if !c.May(ctx, "list_get") || !c.May(ctx, "list_item_add") {
		return out, domain.ErrForbidden.WithMessage(i18n.T("Nákupní seznamy jsou vypnuté nebo na ně nemůžete zapisovat."))
	}
	w, err := readWeek(ctx, c, in.Date, in.Space)
	if err != nil {
		return out, err
	}
	if w.ID == "" {
		return out, domain.ErrNotFound.WithMessage(i18n.T("Na tento týden zatím nic naplánovaného není."))
	}
	o, err := core.LockWritable(ctx, c, KindWeek, w.ID, 0)
	if err != nil {
		return out, err
	}
	// Read again: the plan may have changed while this call waited for it.
	if w, err = readWeek(ctx, c, in.Date, in.Space); err != nil {
		return out, err
	}
	l, err := target(ctx, c, w, in.List)
	if err != nil {
		return out, err
	}
	if l.ID == "" && w.spaceKind == domain.SpaceFamily {
		// Nobody can make the default list now; one made a moment ago is seen.
		if err := lists.HoldDefault(ctx, c); err != nil {
			return out, err
		}
		if l, err = target(ctx, c, w, in.List); err != nil {
			return out, err
		}
	}
	switch {
	case l.ID != "":
		// The difference is computed again with the list held.
		if err := lists.Hold(ctx, c, l.ID); err != nil {
			return out, err
		}
	case w.spaceKind != domain.SpaceFamily:
		return out, domain.ErrInvalid.WithMessage(i18n.T("Vyberte nákupní seznam; sám Hub nic nezapíše mimo prostor jídelníčku."))
	}
	s, items, settled, err := preview(ctx, c, w, l.ID)
	if err != nil {
		return out, err
	}
	if s.Token != in.Token {
		return out, domain.ErrVersionConflict.WithMessage(i18n.T("Jídelníček, zásoby nebo seznam se mezitím změnily. Zkontrolujte nový náhled a potvrďte znovu."))
	}
	if out.Diff, err = lists.AddFrom(ctx, c, s.ListID, w.ID, items, settled); err != nil {
		return out, err
	}
	// Only a list of the week's own space is remembered and written into the
	// history: of a private one a shared week does not even say when it was used.
	if l.ID == "" || l.SpaceID == w.spaceID {
		if _, err := c.Tx.Exec(ctx, `UPDATE meal_weeks SET list_id=$2 WHERE object_id=$1`, w.ID, out.ListID); err != nil {
			return out, err
		}
		if err := core.Update(ctx, c, &o, core.Change{}, "exported", map[string]any{"list": out.ListID}); err != nil {
			return out, err
		}
	}
	out.Week = record(o)
	return out, nil
}
