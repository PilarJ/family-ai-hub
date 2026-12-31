package lists

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"

	"github.com/jackc/pgx/v5"
)

// Diff is what an export changed against the previous one of the same source.
type Diff struct {
	ListID    string `json:"list_id"`
	Added     []Item `json:"added"`
	Updated   []Item `json:"updated"`
	Removed   []Item `json:"removed"`
	Unchanged int    `json:"unchanged"`
	// Kept are items whose need changed but which a person bought, removed or
	// edited meanwhile; they were left as they are.
	Kept []Item `json:"kept"`
}

type need struct {
	line    Line
	section string
	note    string
	total   *float64 // in base units
}

type record struct {
	quantity  *float64
	itemID    string
	withdrawn bool
}

// AddFrom makes a list reflect what the source record needs; items is always
// the whole need of that source, so an empty one withdraws it. An item is
// known by its name and kind of unit. Only the difference against the previous
// export is applied: items a person added are never touched, those bought,
// removed or edited by a person stay as they are, and a raised need of a bought
// item adds just the rest. listID may be a name, or empty for the default list.
//
// stocks are what the source's need was already lowered by.
//
// The caller must be allowed to write in the list's space, to see the source
// and to use the operations of the lists that do the same by hand.
func AddFrom(ctx context.Context, c *ops.Call, listID, sourceID string, items []ItemIn, stocks []Stock) (Diff, error) {
	d := Diff{Added: []Item{}, Updated: []Item{}, Removed: []Item{}, Kept: []Item{}}
	if err := allowed(ctx, c, "list_get", "list_item_add"); err != nil {
		return d, err
	}
	if _, err := core.Load(ctx, c, "", sourceID); err != nil {
		return d, err
	}
	list, err := openList(ctx, c, listID)
	if err != nil {
		return d, err
	}
	if !list.Writable {
		return d, domain.ErrForbidden
	}
	d.ListID = list.ID

	needs, keys := map[string]*need{}, []string{}
	for _, in := range items {
		l, err := in.line()
		if err != nil {
			return d, err
		}
		family, factor := base(l.Unit)
		key := matchKey(l.Name) + "|" + family
		n := needs[key]
		if n == nil {
			n = &need{line: l, section: strings.TrimSpace(in.Section), note: strings.TrimSpace(in.Note)}
			needs[key], keys = n, append(keys, key)
		}
		if l.Quantity != nil {
			total := *l.Quantity * factor
			if n.total != nil {
				total += *n.total
			}
			total = round(total)
			n.total = &total
		}
	}

	before, counted, err := recorded(ctx, c, list.ID, sourceID, stocks)
	if err != nil {
		return d, err
	}
	// keep writes a record: with what of the bought goods is in a stock, so
	// that the next reading takes it away again.
	keep := func(key string, r record) error {
		if r.quantity != nil {
			q := round(*r.quantity + counted[key])
			r.quantity = &q
		}
		return remember(ctx, c, list.ID, sourceID, key, r)
	}

	// add writes an amount of a need as a new item of this source.
	add := func(n *need, total *float64) (string, error) {
		l := n.line
		if total != nil {
			l.Quantity = in(*total, l.Unit)
		}
		it, err := insert(ctx, c, list.ID, l, n.section, n.note, sourceID)
		if err != nil {
			return "", err
		}
		d.Added = append(d.Added, it)
		return it.ID, nil
	}

	for _, key := range keys {
		n := needs[key]
		old, known := before[key]
		now := record{quantity: n.total, itemID: old.itemID}
		more := 0.0
		if n.total != nil && old.quantity != nil {
			more = round(*n.total - *old.quantity)
		}
		switch {
		case !known:
			if now.itemID, err = add(n, n.total); err != nil {
				return d, err
			}
		case old.withdrawn && more > 0, !old.withdrawn && equal(old.quantity, n.total):
			if !old.withdrawn {
				d.Unchanged++
				continue
			}
			if now.itemID, err = add(n, &more); err != nil {
				return d, err
			}
		case old.withdrawn:
			d.Unchanged++
			continue
		default:
			it, err := exported(ctx, c, old.itemID)
			if err != nil {
				return d, err
			}
			switch {
			case it != nil && it.State == Open && !it.edited && it.Quantity != nil:
				_, factor := base(it.Unit)
				have := *it.Quantity * factor
				if round(have+more) <= 0 {
					if err := allowed(ctx, c, "list_item_remove"); err != nil {
						return d, err
					}
					if err := withdraw(ctx, c, it); err != nil {
						return d, err
					}
					d.Removed = append(d.Removed, *it)
					covered := round(*old.quantity - have)
					now = record{quantity: &covered, itemID: it.ID, withdrawn: true}
					break
				}
				if err := allowed(ctx, c, "list_item_update"); err != nil {
					return d, err
				}
				// The item holds the need rounded to its unit, so the change is
				// between the rounded needs: rounding never adds up.
				step := more
				if more != 0 {
					step = *in(*n.total, it.Unit)*factor - *in(*old.quantity, it.Unit)*factor
				}
				if _, err := c.Tx.Exec(ctx, `UPDATE list_items SET quantity=$2, need_at=CASE WHEN $3 THEN $4 ELSE need_at END WHERE object_id=$1`,
					it.ID, in(have+step, it.Unit), more > 0, c.Now); err != nil {
					return d, err
				}
				if err := core.Update(ctx, c, &it.Object, core.Change{}, "quantity", nil); err != nil {
					return d, err
				}
				changed, err := GetItem(ctx, c, it.ID)
				if err != nil {
					return d, err
				}
				d.Updated = append(d.Updated, changed)
			case it != nil && it.State == Bought:
				if more <= 0 {
					d.Kept = append(d.Kept, *it) // the record keeps what was bought
					continue
				}
				if now.itemID, err = add(n, &more); err != nil {
					return d, err
				}
			case it != nil:
				d.Kept = append(d.Kept, *it)
				if more <= 0 {
					continue // the record keeps what was asked for, as of a bought one
				}
			}
		}
		if err := keep(key, now); err != nil {
			return d, err
		}
	}

	// What the source no longer needs.
	gone := make([]string, 0, len(before))
	for key := range before {
		if needs[key] == nil {
			gone = append(gone, key)
		}
	}
	slices.Sort(gone)
	for _, key := range gone {
		old := before[key]
		if old.withdrawn {
			continue
		}
		it, err := exported(ctx, c, old.itemID)
		if err != nil {
			return d, err
		}
		if it == nil || it.State != Open || it.edited {
			continue // the record stays, so a returning need is not bought twice
		}
		if err := allowed(ctx, c, "list_item_remove"); err != nil {
			return d, err
		}
		covered := 0.0
		if old.quantity != nil && it.Quantity != nil {
			_, factor := base(it.Unit)
			covered = round(*old.quantity - *it.Quantity*factor)
		}
		if err := withdraw(ctx, c, it); err != nil {
			return d, err
		}
		d.Removed = append(d.Removed, *it)
		if covered+counted[key] > 0 {
			err = keep(key, record{quantity: &covered, itemID: it.ID, withdrawn: true})
		} else {
			_, err = c.Tx.Exec(ctx, `DELETE FROM list_exports WHERE list_id=$1 AND source_id=$2 AND item_key=$3`, list.ID, sourceID, key)
		}
		if err != nil {
			return d, err
		}
	}
	return d, nil
}

// exported reads the item of an export record; nil when it is gone.
func exported(ctx context.Context, c *ops.Call, id string) (*Item, error) {
	it, err := GetItem(ctx, c, id)
	if errors.Is(err, domain.ErrNotFound) {
		return nil, nil
	}
	return &it, err
}

func withdraw(ctx context.Context, c *ops.Call, it *Item) error {
	if _, err := c.Tx.Exec(ctx, `UPDATE list_items SET state='removed', state_at=$2, batch=NULL WHERE object_id=$1`, it.ID, c.Now); err != nil {
		return err
	}
	if err := core.Update(ctx, c, &it.Object, core.Change{}, "removed", nil); err != nil {
		return err
	}
	it.State = Removed
	return nil
}

// readopt is for a person bringing back an item of an export that was off the
// list. Its source counts it as asked for again, so the same need is not written
// a second time.
//
// One the export took back (no batch, not edited; a person's removal has a
// batch, a merge marks it edited) is theirs now and no later export touches it.
// One a person removed stays the export's: its record followed the need while
// the item was off the list, so it is raised to what the item says.
func readopt(ctx context.Context, c *ops.Call, it Item) error {
	var sourceID string
	var withdrawn bool
	err := c.Tx.QueryRow(ctx, `SELECT source_id::text, batch IS NULL AND NOT edited FROM list_items
		WHERE object_id=$1 AND source_id IS NOT NULL`, it.ID).Scan(&sourceID, &withdrawn)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	family, factor := base(it.Unit)
	var total *float64
	if it.Quantity != nil {
		t := round(*it.Quantity * factor)
		total = &t
	}
	if !withdrawn {
		_, err = c.Tx.Exec(ctx, `UPDATE list_exports SET quantity=greatest(quantity,$4) WHERE list_id=$1 AND source_id=$2 AND item_id=$3`,
			it.ListID, sourceID, it.ID, total)
		return err
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE list_items SET edited=true WHERE object_id=$1`, it.ID); err != nil {
		return err
	}
	_, err = c.Tx.Exec(ctx, `INSERT INTO list_exports AS e (list_id,source_id,item_key,quantity,item_id,withdrawn) VALUES($1,$2,$3,$4,$5,false)
		ON CONFLICT (list_id,source_id,item_key) DO UPDATE SET quantity=coalesce(e.quantity,0)+excluded.quantity,
			item_id=CASE WHEN e.withdrawn THEN excluded.item_id ELSE e.item_id END, withdrawn=false`,
		it.ListID, sourceID, it.key+"|"+family, total, it.ID)
	return err
}

func remember(ctx context.Context, c *ops.Call, listID, sourceID, key string, r record) error {
	_, err := c.Tx.Exec(ctx, `INSERT INTO list_exports(list_id,source_id,item_key,quantity,item_id,withdrawn) VALUES($1,$2,$3,$4,$5,$6)
		ON CONFLICT (list_id,source_id,item_key) DO UPDATE SET quantity=excluded.quantity, item_id=excluded.item_id, withdrawn=excluded.withdrawn`,
		listID, sourceID, key, r.quantity, r.itemID, r.withdrawn)
	return err
}

// in turns an amount of base units into the unit.
func in(total float64, unit string) *float64 {
	_, factor := base(unit)
	q := round(total / factor)
	return &q
}

func equal(a, b *float64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// allowed: another module reaches the lists only as far as the caller could by
// their operations; a switched off module has none.
func allowed(ctx context.Context, c *ops.Call, tools ...string) error {
	for _, tool := range tools {
		if !c.May(ctx, tool) {
			return domain.ErrForbidden.WithMessage(i18n.T("Nákupní seznamy jsou vypnuté nebo k tomu nemáte oprávnění."))
		}
	}
	return nil
}

// Stock is what a confirmed stock says about one name (NameKey): what had been
// bought until Since is in it, so an export must not count it on top of it.
type Stock struct {
	Key   string
	Unit  string   // base unit of Total
	Total *float64 // nil: whatever was bought, there being enough or nothing left
	Since time.Time
}

type purchase struct {
	name, family string
	amount       float64
	at           time.Time
}

// recorded reads what the source asked a list for. The stocks are a state the
// caller takes away from the need itself, so the part of the bought goods that
// is in them is left out of the records here: counted says how much by key, and
// a record of which nothing but that is left is not returned. Nothing is
// written, so the same stocks always give the same.
func recorded(ctx context.Context, c *ops.Call, listID, sourceID string, stocks []Stock) (
	records map[string]record, counted map[string]float64, err error) {
	records, counted = map[string]record{}, map[string]float64{}
	rows, err := c.Tx.Query(ctx, `SELECT item_key, quantity::float8, item_id::text, withdrawn FROM list_exports WHERE list_id=$1 AND source_id=$2`,
		listID, sourceID)
	if err != nil {
		return records, counted, err
	}
	var key string
	var r record
	if _, err := pgx.ForEachRow(rows, []any{&key, &r.quantity, &r.itemID, &r.withdrawn}, func() error {
		records[key] = r
		r = record{}
		return nil
	}); err != nil || len(stocks) == 0 {
		return records, counted, err
	}

	bought, err := query(ctx, c, `i.list_id=@list AND i.source_id=@source AND i.state='bought'`, ``,
		pgx.NamedArgs{"list": listID, "source": sourceID})
	if err != nil {
		return records, counted, err
	}
	in := map[string]bool{}          // items that are in a stock
	after := map[string][]purchase{} // bought since the last time all of the name was settled
	for _, it := range bought {
		if it.BoughtAt == nil {
			continue
		}
		family, factor := base(it.Unit)
		key := it.key + "|" + family
		amount := 0.0
		if it.Quantity != nil {
			amount = round(*it.Quantity * factor)
		}
		var settled time.Time
		for _, s := range stocks {
			if s.Key == it.key && s.Total == nil && s.Since.After(settled) {
				settled = s.Since
			}
		}
		if !it.BoughtAt.After(settled) {
			counted[key] += amount
			in[it.ID] = true
			continue
		}
		since := time.Time{}
		for _, s := range stocks {
			if s.Key == it.key && s.Total != nil && s.Unit == family && s.Since.After(since) {
				since = s.Since
			}
		}
		if it.Quantity != nil && !it.BoughtAt.After(since) {
			after[key] = append(after[key], purchase{it.key, family, amount, *it.BoughtAt})
			in[it.ID] = true
		}
	}
	// A stock holds only what was bought before it was confirmed, and each
	// purchase is in one stock: the oldest confirmation takes first.
	ordered := slices.SortedFunc(slices.Values(stocks), func(a, b Stock) int { return a.Since.Compare(b.Since) })
	for key, bought := range after {
		taken := 0.0
		for _, s := range ordered {
			if s.Key != bought[0].name || s.Total == nil || s.Unit != bought[0].family {
				continue
			}
			before := 0.0
			for _, p := range bought {
				if !p.at.After(s.Since) {
					before += p.amount
				}
			}
			taken += max(min(*s.Total, before-taken), 0)
		}
		counted[key] += taken
	}
	for key, r := range records {
		left := 0.0
		if r.quantity != nil {
			left = max(round(*r.quantity-counted[key]), 0)
			r.quantity = &left
			records[key] = r
		}
		if in[r.itemID] && left == 0 {
			delete(records, key)
		}
	}
	return records, counted, nil
}
