// Package lists has the shopping lists of the household. A list and each of its
// items are records of core, so who sees them, their history and what a shared
// device may show are decided there.
//
// For other modules (all of them run inside the caller's ops.Call and with the
// caller's rights):
//
//   - AddFrom writes the needs of a source record, such as a meal plan, into a
//     list and on a repeated export changes only the difference.
//     A confirmed Stock of the source's module is taken into account there and
//     in Exports, without writing anything for it.
//   - Get reads a list with its items, All lists the lists with open counts,
//     ParseLine splits "půl kila mouky" into name, quantity and unit.
package lists

import (
	"context"
	"fmt"
	"strings"
	"time"

	"familyhub/internal/agenda"
	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"
	"familyhub/internal/recur"

	"github.com/jackc/pgx/v5"
)

const (
	Kind     = "list"
	KindItem = "list_item"

	Open    = "open"
	Bought  = "bought"
	Removed = "removed"

	// DefaultName is the list made on first use.

	recentBought = 50
)

var DefaultName = i18n.T("Nákup")

func init() {
	agenda.Register(agenda.Provider{Tool: "list_list", Items: agendaItems})
	core.Register(
		core.Kind{Name: Kind, Module: domain.ModLists, Label: i18n.T("Seznam"), Table: "shopping_lists", URL: "/lists/", Tool: "list_get"},
		core.Kind{Name: KindItem, Module: domain.ModLists, Label: i18n.T("Položka nákupu"), Table: "list_items", URL: "/list-items/", Tool: "list_get"},
	)
}

// Item is one line of a list. Title is the name, Author who added it.
type Item struct {
	core.Object
	ListID   string     `json:"list_id"`
	Summary  string     `json:"summary"` // name with the amount, one line
	Quantity *float64   `json:"quantity,omitempty"`
	Unit     string     `json:"unit,omitempty"`
	Section  string     `json:"section,omitempty"`
	Note     string     `json:"note,omitempty"`
	State    string     `json:"state"` // open, bought, removed
	BoughtAt *time.Time `json:"bought_at,omitempty"`
	BoughtBy string     `json:"bought_by,omitempty"`
	SourceID string     `json:"source_id,omitempty"`

	key     string
	stateAt *time.Time
	needAt  *time.Time
	edited  bool
	// exported also when the caller may not see the source.
	exported bool
}

// Text is the summary.
func (i Item) Text() string { return i.Summary }

// Summary is a list without its items.
type Summary struct {
	core.Object
	Default bool `json:"default,omitempty"`
	Open    int  `json:"open"`
}

// List is a list with its items: the open ones first, by section, then what was
// bought lately.
type List struct {
	Summary
	Items []Item `json:"items"`
	// Batch names what list_item_uncheck with list would take back now.
	Batch int64 `json:"batch,omitempty"`
}

// Text groups the open items by section.
func (l List) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, i18n.T("Seznam „%s“: k nakoupení %d."), l.Title, l.Open)
	section := "\x00"
	for _, i := range l.Items {
		if i.State != Open {
			continue
		}
		if i.Section != section {
			section = i.Section
			name := section
			if name == "" {
				name = i18n.T("Ostatní")
			}
			b.WriteString("\n" + name + ":")
		}
		b.WriteString("\n- " + i.Summary)
	}
	return b.String()
}

// Lists is the answer of list_list.
type Lists struct {
	Items []Summary `json:"items"`
}

// Text names the lists.
func (l Lists) Text() string {
	if len(l.Items) == 0 {
		return i18n.T("Žádné nákupní seznamy.")
	}
	out := make([]string, len(l.Items))
	for i, s := range l.Items {
		out[i] = fmt.Sprintf("%s (%d)", s.Title, s.Open)
	}
	return i18n.T("Seznamy a počet věcí k nakoupení: ") + strings.Join(out, ", ") + "."
}

// query is the only reader of items: visibility is in it, not in its callers.
func query(ctx context.Context, c *ops.Call, where, tail string, args pgx.NamedArgs) ([]Item, error) {
	rows, err := c.Tx.Query(ctx, `SELECT `+core.Columns+`, i.list_id::text, i.match_key, i.quantity::float8, i.unit, i.section, i.note, i.state,
			i.state_at, i.bought_at, coalesce(bb.display_name,''),
			coalesce((SELECT src.id::text FROM objects src WHERE src.id=i.source_id AND `+core.Visible("src")+`),''), i.edited, i.source_id IS NOT NULL, i.need_at`+
		core.From+` JOIN list_items i ON i.object_id=o.id LEFT JOIN principals bb ON bb.id=i.bought_by
		WHERE `+core.Visible("o")+` AND (`+where+`) `+tail, core.Args(c, args))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (i Item, err error) {
		if err = r.Scan(append(i.Dest(), &i.ListID, &i.key, &i.Quantity, &i.Unit, &i.Section, &i.Note, &i.State,
			&i.stateAt, &i.BoughtAt, &i.BoughtBy, &i.SourceID, &i.edited, &i.exported, &i.needAt)...); err != nil {
			return i, err
		}
		i.Object.Done(c.ID)
		if i.BoughtAt != nil {
			t := i.BoughtAt.UTC()
			i.BoughtAt = &t
		}
		i.Summary = i.Title
		if i.Quantity != nil {
			i.Summary += " (" + amount(i.Quantity, i.Unit) + ")"
		}
		return i, nil
	})
}

// GetItem reads one item the caller can see.
func GetItem(ctx context.Context, c *ops.Call, id string) (Item, error) {
	if !core.ValidID(id) {
		return Item{}, domain.ErrNotFound
	}
	list, err := query(ctx, c, `o.id=@id`, ``, pgx.NamedArgs{"id": id})
	if err != nil {
		return Item{}, err
	}
	if len(list) == 0 {
		return Item{}, domain.ErrNotFound
	}
	return list[0], nil
}

// summaries reads lists; the count is of the items the caller can see.
func summaries(ctx context.Context, c *ops.Call, where string, args pgx.NamedArgs) ([]Summary, error) {
	rows, err := c.Tx.Query(ctx, `SELECT `+core.Columns+`, l.default_space IS NOT NULL,
			(SELECT count(*) FROM list_items i JOIN objects io ON io.id=i.object_id WHERE i.list_id=o.id AND i.state='open' AND `+core.Visible("io")+`)`+
		core.From+` JOIN shopping_lists l ON l.object_id=o.id WHERE `+core.Visible("o")+` AND (`+where+`)
		ORDER BY l.default_space IS NULL, o.title, o.id`, core.Args(c, args))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (s Summary, err error) {
		err = r.Scan(append(s.Dest(), &s.Default, &s.Open)...)
		s.Object.Done(c.ID)
		return s, err
	})
}

// All lists the lists the caller can see.
func All(ctx context.Context, c *ops.Call, archived bool) (Lists, error) {
	items, err := summaries(ctx, c, `(o.archived_at IS NOT NULL) = @archived`, pgx.NamedArgs{"archived": archived})
	return Lists{Items: items}, err
}

// agendaItems are the lists with something to buy, on the agenda of today.
func agendaItems(ctx context.Context, c *ops.Call, p agenda.Period) ([]agenda.Item, error) {
	today := recur.DateOf(c.Now, c.Location)
	if today.Before(p.From) || !today.Before(p.To) {
		return nil, nil
	}
	all, err := All(ctx, c, false)
	if err != nil {
		return nil, err
	}
	var out []agenda.Item
	for _, l := range all.Items {
		if l.Open > 0 {
			out = append(out, agenda.Item{ID: l.ID, Kind: Kind, Space: l.Space, Title: fmt.Sprintf(i18n.T("%s – k nakoupení %d"), l.Title, l.Open),
				Date: today, Version: l.Version, URL: agenda.URLOf(Kind, l.ID), Section: agenda.Shopping})
		}
	}
	return out, nil
}

func summary(ctx context.Context, c *ops.Call, id string) (Summary, error) {
	if !core.ValidID(id) {
		return Summary{}, domain.ErrNotFound
	}
	list, err := summaries(ctx, c, `o.id=@id`, pgx.NamedArgs{"id": id})
	if err != nil {
		return Summary{}, err
	}
	if len(list) == 0 {
		return Summary{}, domain.ErrNotFound
	}
	return list[0], nil
}

// Get reads a list with its items.
func Get(ctx context.Context, c *ops.Call, id string) (List, error) {
	s, err := summary(ctx, c, id)
	if err != nil {
		return List{}, err
	}
	items, err := query(ctx, c, `i.list_id=@list AND i.state='open'`, `ORDER BY i.section='', i.section, i.seq`, pgx.NamedArgs{"list": id})
	if err != nil {
		return List{}, err
	}
	bought, err := query(ctx, c, `i.list_id=@list AND i.state='bought'`, `ORDER BY i.bought_at DESC, i.seq LIMIT @limit`,
		pgx.NamedArgs{"list": id, "limit": recentBought})
	if err != nil {
		return List{}, err
	}
	batch, err := lastBatch(ctx, c, id)
	return List{Summary: s, Items: append(items, bought...), Batch: batch}, err
}

// Entry is one line of the history of a list.
type Entry struct {
	At     time.Time
	Who    string
	Action string
	Name   string
}

// History of a list and its items, newest first.
func History(ctx context.Context, c *ops.Call, listID string) ([]Entry, error) {
	if _, err := summary(ctx, c, listID); err != nil {
		return nil, err
	}
	rows, err := c.Tx.Query(ctx, `SELECT e.at, coalesce(p.display_name,'Hub'), e.action, o.title FROM object_events e
		JOIN objects o ON o.id=e.object_id LEFT JOIN principals p ON p.id=e.principal_id
		WHERE (o.id=@list OR o.container_id=@list) AND `+core.Visible("o")+` ORDER BY e.id DESC LIMIT 200`,
		core.Args(c, pgx.NamedArgs{"list": listID}))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Entry])
}

// Similar groups the open items of a list that may be the same goods, for the
// client to offer merging.
func Similar(items []Item) [][]Item {
	var out [][]Item
	used := map[string]bool{}
	for n, a := range items {
		if a.State != Open || used[a.ID] {
			continue
		}
		group := []Item{a}
		for _, b := range items[n+1:] {
			if b.State == Open && !used[b.ID] && alike(matchKey(a.Title), matchKey(b.Title)) && sameFamily(a, b) {
				group = append(group, b)
				used[b.ID] = true
			}
		}
		if len(group) > 1 {
			out = append(out, group)
		}
	}
	return out
}

// sameFamily: their amounts can be added, or one has none.
func sameFamily(a, b Item) bool {
	if a.Quantity == nil || b.Quantity == nil {
		return true
	}
	x, _ := base(a.Unit)
	y, _ := base(b.Unit)
	return x == y
}
