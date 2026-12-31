package lists

import (
	"context"
	"errors"

	"familyhub/internal/domain"
	"familyhub/internal/ops"
)

// Need says how an export knows a thing: Key is the same for the forms of one
// name in one kind of unit, Base that kind (g, ml, ks, bal…) and Total the
// amount in it, nil without an amount.
func Need(in ItemIn) (key, unit string, line Line, total *float64, err error) {
	line, err = in.line()
	if err != nil {
		return "", "", line, nil, err
	}
	family, factor := base(line.Unit)
	if line.Quantity != nil {
		t := round(*line.Quantity * factor)
		total = &t
	}
	return matchKey(line.Name) + "|" + family, family, line, total, nil
}

// NameKey is the same for the forms of one name, whatever the unit.
func NameKey(name string) string { return matchKey(name) }

// Amount writes an amount in the larger unit where it reads better: 1500 g is
// 1,5 kg.
func Amount(total float64, baseUnit string) (quantity float64, unit, text string) {
	unit = baseUnit
	switch {
	case baseUnit == "g" && total >= 1000:
		unit = "kg"
	case baseUnit == "ml" && total >= 1000:
		unit = "l"
	}
	q := in(total, unit)
	return *q, unit, amount(q, unit)
}

// Previous is what the last export of a source asked for.
type Previous struct {
	Name      string
	Base      string
	Quantity  *float64 // in Base
	Have      *float64 // amount of the item now, in Base
	State     string   // of the item: open, bought, removed; empty when it is gone
	Edited    bool
	Withdrawn bool
}

// Exports reads, without changing anything, what the source exported into a
// list, by the key of Need, less what of it is bought and in the stocks.
func Exports(ctx context.Context, c *ops.Call, listID, sourceID string, stocks []Stock) (map[string]Previous, error) {
	out := map[string]Previous{}
	if err := allowed(ctx, c, "list_get"); err != nil {
		return out, err
	}
	if _, err := summary(ctx, c, listID); err != nil {
		return out, err
	}
	records, _, err := recorded(ctx, c, listID, sourceID, stocks)
	if err != nil {
		return out, err
	}
	for key, x := range records {
		p := Previous{Quantity: x.quantity, Withdrawn: x.withdrawn}
		it, err := GetItem(ctx, c, x.itemID)
		switch {
		case errors.Is(err, domain.ErrNotFound):
		case err != nil:
			return out, err
		default:
			p.Name, p.State, p.Edited = it.Title, it.State, it.edited
			family, factor := base(it.Unit)
			p.Base = family
			if it.Quantity != nil {
				q := round(*it.Quantity * factor)
				p.Have = &q
			}
		}
		out[key] = p
	}
	return out, nil
}

// Find resolves a list without making one: an id or a name among all the caller
// sees, or with an empty ref the list that goes without saying within a space:
// its default one, else for a space other than the family the only one it has.
// An empty ID means that there is no such list (yet).
func Find(ctx context.Context, c *ops.Call, ref, spaceID string) (Summary, error) {
	if err := allowed(ctx, c, "list_get"); err != nil {
		return Summary{}, err
	}
	if ref != "" {
		id, err := listID(ctx, c, ref)
		if err != nil {
			return Summary{}, err
		}
		return summary(ctx, c, id)
	}
	all, err := All(ctx, c, false)
	if err != nil {
		return Summary{}, err
	}
	var own []Summary
	for _, s := range all.Items {
		if s.SpaceID != spaceID {
			continue
		}
		if s.Default {
			return s, nil
		}
		own = append(own, s)
	}
	// The family gets its own "Nákup" made rather than another list taken.
	if len(own) == 1 && own[0].SpaceKind != domain.SpaceFamily {
		return own[0], nil
	}
	return Summary{}, nil
}

// Hold locks a list for an export, so that what a preview computed stays true
// until it is written.
func Hold(ctx context.Context, c *ops.Call, id string) error {
	_, err := openList(ctx, c, id)
	return err
}
