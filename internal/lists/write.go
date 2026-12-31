package lists

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"familyhub/internal/core"
	"familyhub/internal/czech"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"

	"github.com/jackc/pgx/v5"
)

// CreateIn are the parameters of a new list.
type CreateIn struct {
	Name  string `json:"name" desc:"Název seznamu, například Lidl nebo Drogerie." max:"100"`
	Space string `json:"space,omitempty" desc:"Kdo seznam uvidí: slug z whoami. Bez něj je soukromý."`
	Quiet bool   `json:"quiet,omitempty" desc:"Citlivé (dárky): nikdy na sdíleném panelu ani hlasem."`
}

// Create makes a list.
func Create(ctx context.Context, c *ops.Call, in CreateIn) (Summary, error) {
	o, err := core.Insert(ctx, c, core.New{Kind: Kind, Space: in.Space, Title: in.Name, Quiet: in.Quiet})
	if err != nil {
		return Summary{}, err
	}
	if _, err := c.Tx.Exec(ctx, `INSERT INTO shopping_lists(object_id) VALUES($1)`, o.ID); err != nil {
		return Summary{}, err
	}
	return Summary{Object: o}, nil
}

// UpdateListIn renames or archives a list.
type UpdateListIn struct {
	ID       string  `json:"id" desc:"ID seznamu."`
	Version  int     `json:"version" desc:"Verze, kterou jsi viděl." min:"1"`
	Name     *string `json:"name,omitempty" desc:"Nový název." max:"100"`
	Archived *bool   `json:"archived,omitempty" desc:"true = schovat seznam, false = vrátit."`
}

// UpdateList changes a list.
func UpdateList(ctx context.Context, c *ops.Call, in UpdateListIn) (Summary, error) {
	o, err := core.LockWritable(ctx, c, Kind, in.ID, in.Version)
	if err != nil {
		return Summary{}, err
	}
	if in.Archived != nil && *in.Archived {
		// The next item without a list starts a new default.
		if _, err := c.Tx.Exec(ctx, `UPDATE shopping_lists SET default_space=NULL WHERE object_id=$1`, o.ID); err != nil {
			return Summary{}, err
		}
	}
	if err := core.Update(ctx, c, &o, core.Change{Title: in.Name, Archived: in.Archived}, "updated", nil); err != nil {
		return Summary{}, err
	}
	return summary(ctx, c, o.ID)
}

// mayShop: who may add and buy. Besides those who write in the space also a
// child of the family and a shared device the list was published for.
func mayShop(c *ops.Call, o core.Object) bool {
	if o.Writable || c.ID.Principal.SharedDevice() {
		return true
	}
	a, ok := c.ID.RoleIn(o.SpaceID)
	return ok && a.Role == domain.RoleMember
}

// openList locks a list for adding. Every addition to one list waits here, so
// two people adding the same goods see each other.
func openList(ctx context.Context, c *ops.Call, ref string) (core.Object, error) {
	id, err := listID(ctx, c, ref)
	if err != nil {
		return core.Object{}, err
	}
	o, err := core.Lock(ctx, c, Kind, id, 0)
	if err != nil {
		return o, err
	}
	if !mayShop(c, o) {
		return o, domain.ErrForbidden.WithMessage(i18n.T("Na tento seznam nemůžete zapisovat."))
	}
	if o.ArchivedAt != nil {
		return o, domain.ErrStateConflict.WithMessage(i18n.T("Seznam je v archivu. Nejdřív ho vraťte."))
	}
	return o, nil
}

// listID resolves an id, a name or nothing, which is the default list.
func listID(ctx context.Context, c *ops.Call, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if core.ValidID(ref) {
		return ref, nil
	}
	if ref == "" {
		return defaultList(ctx, c)
	}
	all, err := All(ctx, c, false)
	if err != nil {
		return "", err
	}
	var found, names []string
	for _, l := range all.Items {
		names = append(names, l.Title)
		if czech.Normalize(l.Title) == czech.Normalize(ref) {
			found = append(found, l.ID)
		}
	}
	if len(found) == 1 {
		return found[0], nil
	}
	return "", domain.ErrInvalid.WithMessage(i18n.T("Takový seznam neznám, nebo jich je víc se stejným názvem. Seznamy: ") + strings.Join(names, ", ") + ".")
}

// HoldDefault keeps anybody else from making the default list until the end of
// the transaction. Take it before the list itself.
func HoldDefault(ctx context.Context, c *ops.Call) error {
	_, err := c.Tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('lists.default'))`)
	return err
}

// defaultList is the family's "Nákup", made on first use by somebody who may
// write in the family space.
func defaultList(ctx context.Context, c *ops.Call) (string, error) {
	i := slices.IndexFunc(c.ID.Access, func(a domain.Access) bool { return a.Space.Kind == domain.SpaceFamily })
	if i < 0 {
		return "", domain.ErrInvalid.WithMessage(i18n.T("Uveďte, na který seznam to patří."))
	}
	family := c.ID.Access[i]
	if err := HoldDefault(ctx, c); err != nil {
		return "", err
	}
	var id string
	err := c.Tx.QueryRow(ctx, `SELECT o.id::text FROM objects o JOIN shopping_lists l ON l.object_id=o.id
		WHERE l.default_space=@space AND `+core.Visible("o"), core.Args(c, pgx.NamedArgs{"space": family.Space.ID})).Scan(&id)
	if !errors.Is(err, pgx.ErrNoRows) {
		return id, err
	}
	if !family.CanWrite() || c.ID.Principal.SharedDevice() {
		return "", domain.ErrForbidden.WithMessage(i18n.T("Společný nákupní seznam ještě není, nebo sem nesmíte zapisovat."))
	}
	s, err := Create(ctx, c, CreateIn{Name: DefaultName, Space: family.Space.Slug})
	if err != nil {
		return "", err
	}
	_, err = c.Tx.Exec(ctx, `UPDATE shopping_lists SET default_space=$2 WHERE object_id=$1`, s.ID, family.Space.ID)
	return s.ID, err
}

// ItemIn is one thing to add.
type ItemIn struct {
	Text     string   `json:"text,omitempty" desc:"Jak to zaznělo: „dvě mléka“, „2 l mléka“, „půl kila mouky“. Množství a jednotku z něj Hub přečte sám." max:"200"`
	Name     string   `json:"name,omitempty" desc:"Nebo jen název, když množství posíláš zvlášť." max:"200"`
	Quantity *float64 `json:"quantity,omitempty" desc:"Množství." min:"0.001" max:"100000"`
	Unit     string   `json:"unit,omitempty" desc:"Jednotka: ks, g, kg, ml, l, bal, lahev… Bez ní ks." max:"20"`
	Section  string   `json:"section,omitempty" desc:"Oddělení v obchodě, například Mléčné." max:"60"`
	Note     string   `json:"note,omitempty" desc:"Poznámka: značka, druh." max:"500"`
}

// line is the name, amount and unit an ItemIn means.
func (in ItemIn) line() (Line, error) {
	l := Line{Name: strings.Join(strings.Fields(in.Name), " ")}
	if l.Name == "" {
		l = ParseLine(in.Text)
	}
	if in.Quantity != nil {
		q, unit := unitOf(in.Unit, *in.Quantity)
		l.Quantity, l.Unit = &q, unit
	}
	if l.Name == "" || utf8.RuneCountInString(l.Name) > 200 || matchKey(l.Name) == "" {
		return l, domain.ErrInvalid.WithMessage(i18n.T("Chybí, co se má koupit."))
	}
	return l, nil
}

// AddIn adds one or many things.
type AddIn struct {
	List  string   `json:"list,omitempty" desc:"ID nebo název seznamu. Bez něj společný seznam Nákup." max:"100"`
	Items []ItemIn `json:"items" desc:"Co přidat; víc věcí pošli najednou." max:"100"`
}

// Candidates are items that may be the same goods as a newly added one.
type Candidates struct {
	ItemID string `json:"item_id"` // the new item
	With   []Item `json:"with"`
}

// Added tells what the addition did.
type Added struct {
	ListID  string       `json:"list_id"`
	List    string       `json:"list"`
	Added   []Item       `json:"added"`
	Merged  []Item       `json:"merged"`  // the amount was added to what was there
	Present []Item       `json:"present"` // was there already, nothing changed
	Similar []Candidates `json:"similar"`
}

// Text confirms the writing.
func (a Added) Text() string {
	var parts []string
	say := func(label string, items []Item) {
		if len(items) == 0 {
			return
		}
		s := make([]string, len(items))
		for i, it := range items {
			s[i] = it.Summary
		}
		parts = append(parts, label+": "+strings.Join(s, ", ")+".")
	}
	say(i18n.T("Zapsáno"), a.Added)
	say(i18n.T("Přičteno"), a.Merged)
	say(i18n.T("Už tam je"), a.Present)
	out := i18n.T("Seznam „") + a.List + i18n.T("“. ") + strings.Join(parts, " ")
	if len(a.Similar) > 0 {
		out += i18n.T(" Na seznamu je něco podobného, nabídni sloučení (list_item_merge).")
	}
	return out + i18n.T(" Jen zapsáno na seznam, nic se neobjednává.")
}

// Add writes things on a list. The same goods in a compatible unit are summed;
// whatever is uncertain is added on its own and reported as similar.
func Add(ctx context.Context, c *ops.Call, in AddIn) (Added, error) {
	out := Added{Added: []Item{}, Merged: []Item{}, Present: []Item{}, Similar: []Candidates{}}
	list, err := openList(ctx, c, in.List)
	if err != nil {
		return out, err
	}
	out.ListID, out.List = list.ID, list.Title
	for _, req := range in.Items {
		l, err := req.line()
		if err != nil {
			return out, err
		}
		open, err := query(ctx, c, `i.list_id=@list AND i.state='open'`, `ORDER BY i.seq`, pgx.NamedArgs{"list": list.ID})
		if err != nil {
			return out, err
		}
		key, note, section := matchKey(l.Name), strings.TrimSpace(req.Note), strings.TrimSpace(req.Section)
		var same *Item
		var like []Item
		for n := range open {
			o := &open[n]
			// What an export wrote stays the export's: adding to it would be lost
			// with its next change.
			fits := o.key == key && !o.exported && czech.Normalize(o.Note) == czech.Normalize(note) &&
				(o.Quantity == nil) == (l.Quantity == nil) && sameFamily(*o, Item{Quantity: l.Quantity, Unit: l.Unit})
			switch {
			case fits && same == nil:
				same = o
			case alike(o.key, key):
				like = append(like, *o)
			}
		}
		switch {
		case same != nil && l.Quantity == nil:
			out.Present = append(out.Present, *same)
		case same != nil:
			_, have := base(same.Unit)
			_, more := base(l.Unit)
			q := round(*same.Quantity + *l.Quantity*more/have)
			if q > maxQuantity {
				return out, domain.ErrInvalid.WithMessage(i18n.T("Tolik se na seznam nevejde."))
			}
			if _, err := c.Tx.Exec(ctx, `UPDATE list_items SET quantity=$2, need_at=$3 WHERE object_id=$1`, same.ID, q, c.Now); err != nil {
				return out, err
			}
			if err := core.Update(ctx, c, &same.Object, core.Change{}, "quantity", nil); err != nil {
				return out, err
			}
			it, err := GetItem(ctx, c, same.ID)
			if err != nil {
				return out, err
			}
			out.Merged = append(out.Merged, it)
		default:
			it, err := insert(ctx, c, list.ID, l, section, note, "")
			if err != nil {
				return out, err
			}
			out.Added = append(out.Added, it)
			if len(like) > 0 {
				out.Similar = append(out.Similar, Candidates{ItemID: it.ID, With: like})
			}
		}
	}
	return out, nil
}

// insert creates an item in a list the caller locked and may add to.
func insert(ctx context.Context, c *ops.Call, listID string, l Line, section, note, sourceID string) (Item, error) {
	o, err := core.Insert(ctx, c, core.New{Kind: KindItem, Container: listID, Title: l.Name, Body: note, Allow: true})
	if err != nil {
		return Item{}, err
	}
	if _, err := c.Tx.Exec(ctx, `INSERT INTO list_items(object_id,list_id,match_key,quantity,unit,section,note,source_id)
		VALUES($1,$2,$3,$4,$5,$6,$7,nullif($8,'')::uuid)`, o.ID, listID, matchKey(o.Title), l.Quantity, l.Unit, section, note, sourceID); err != nil {
		return Item{}, err
	}
	return GetItem(ctx, c, o.ID)
}

// asksMore says whether the new amount is anything but the old one or less of it.
func asksMore(old, now Item) bool {
	if old.Quantity == nil || now.Quantity == nil {
		return old.Quantity != now.Quantity
	}
	family, factor := base(old.Unit)
	nowFamily, nowFactor := base(now.Unit)
	return family != nowFamily || round(*now.Quantity*nowFactor) > round(*old.Quantity*factor)
}

// lockItem reads an item for a change, after its list: the order every change
// of a list keeps, so they cannot wait for each other in a circle.
func lockItem(ctx context.Context, c *ops.Call, id string) (Item, error) {
	it, err := GetItem(ctx, c, id)
	if err != nil {
		return it, err
	}
	if _, err := core.Lock(ctx, c, Kind, it.ListID, 0); err != nil {
		return it, err
	}
	if _, err := core.Lock(ctx, c, KindItem, id, 0); err != nil {
		return it, err
	}
	return GetItem(ctx, c, id)
}

// UpdateIn changes an item. Only what is given changes.
type UpdateIn struct {
	ID       string   `json:"id" desc:"ID položky."`
	Version  int      `json:"version" desc:"Verze, kterou jsi viděl. Když ji mezitím někdo změnil, nic se nezapíše." min:"1"`
	Name     *string  `json:"name,omitempty" desc:"Nový název." max:"200"`
	Quantity *float64 `json:"quantity,omitempty" desc:"Nové množství, 0 ho smaže." min:"0" max:"100000"`
	Unit     *string  `json:"unit,omitempty" desc:"Nová jednotka." max:"20"`
	Section  *string  `json:"section,omitempty" desc:"Oddělení, prázdné ho smaže." max:"60"`
	Note     *string  `json:"note,omitempty" desc:"Poznámka, prázdná ji smaže." max:"500"`
}

// Update changes an item.
func Update(ctx context.Context, c *ops.Call, in UpdateIn) (Item, error) {
	it, err := lockItem(ctx, c, in.ID)
	if err != nil {
		return it, err
	}
	if !it.Writable {
		return it, domain.ErrForbidden
	}
	if in.Version != it.Version {
		return it, domain.ErrVersionConflict
	}
	name := it.Title
	if in.Name != nil {
		if name = strings.Join(strings.Fields(*in.Name), " "); matchKey(name) == "" {
			return it, domain.ErrInvalid.WithMessage(i18n.T("Chybí název."))
		}
	}
	q, unit := it.Quantity, it.Unit
	if in.Unit != nil {
		unit = *in.Unit
	}
	if in.Quantity != nil {
		q = in.Quantity
	}
	switch {
	case q == nil || *q == 0:
		q, unit = nil, ""
	default:
		// Without a new amount the unit is only renamed, never converted.
		v, u := unitOf(unit, *q)
		if in.Quantity == nil {
			v = *q
		}
		q, unit = &v, u
	}
	set := func(dst *string, v *string) {
		if v != nil {
			*dst = strings.TrimSpace(*v)
		}
	}
	before := it
	// Moving to another section is not a change of what is to be bought.
	edited := it.edited || in.Name != nil || in.Quantity != nil || in.Unit != nil || in.Note != nil
	set(&it.Section, in.Section)
	set(&it.Note, in.Note)
	needAt := before.needAt
	if matchKey(name) != before.key || it.Note != before.Note || asksMore(before, Item{Quantity: q, Unit: unit}) {
		needAt = &c.Now
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE list_items SET match_key=$2, quantity=$3, unit=$4, section=$5, note=$6, edited=$7, need_at=$8 WHERE object_id=$1`,
		it.ID, matchKey(name), q, unit, it.Section, it.Note, edited, needAt); err != nil {
		return it, err
	}
	if err := core.Update(ctx, c, &it.Object, core.Change{Title: &name, Body: &it.Note}, "updated", nil); err != nil {
		return it, err
	}
	return GetItem(ctx, c, it.ID)
}

// Changed is the answer of buying, returning and removing.
type Changed struct {
	Items []Item `json:"items"` // as they are now
	// Stale are items of an older request that were left as they are: since its
	// time they ask for more or for something else.
	Stale []string `json:"stale,omitempty"`
}

// Text names the items with their state.
func (ch Changed) Text() string {
	if len(ch.Items) == 0 {
		return i18n.T("Nebylo co změnit.")
	}
	state := map[string]string{Open: i18n.T("k nakoupení"), Bought: i18n.T("koupeno"), Removed: i18n.T("odstraněno")}
	out := make([]string, len(ch.Items))
	for i, it := range ch.Items {
		out[i] = it.Summary + " – " + state[it.State]
	}
	text := strings.Join(out, ", ") + "."
	if len(ch.Stale) > 0 {
		text += i18n.T(" Co se mezitím zvětšilo nebo změnilo, zůstalo na seznamu; zkontrolujte množství.")
	}
	return text
}

// CheckIn marks items bought.
type CheckIn struct {
	IDs     []string `json:"ids" desc:"ID položek."`
	Version int      `json:"version,omitempty" desc:"Verze položky, jen u jedné. Už koupená položka je v pořádku i se starou verzí."`
	At      string   `json:"at,omitempty" desc:"Kdy se to stalo (RFC 3339), když změnu posíláš až po návratu online. Starší než poslední změna stavu se nepoužije; položka, která od té doby chce víc nebo něco jiného, zůstane na seznamu. Posíláš-li čas jen na vteřiny, přidej u jedné položky i version, kterou jsi viděl."`
}

// Check marks items bought. It can be repeated.
func Check(ctx context.Context, c *ops.Call, in CheckIn) (Changed, error) {
	return move(ctx, c, in.IDs, Bought, in.At, in.Version)
}

// UncheckIn returns items among those to buy.
type UncheckIn struct {
	IDs  []string `json:"ids,omitempty" desc:"ID položek."`
	List string   `json:"list,omitempty" desc:"Místo ids: ID seznamu, vrátí poslední hromadně koupené nebo odstraněné položky (zpět)." max:"100"`
	// Version refuses a wish made before somebody else's change.
	Version int    `json:"version,omitempty" desc:"Verze položky, jen u jedné v ids. Když se mezitím znovu koupila nebo odstranila, nic se nevrátí."`
	At      string `json:"at,omitempty" desc:"Kdy se to stalo (RFC 3339), pro změny poslané až po návratu online."`
	// Batch refuses a wish about another batch than the one that was seen.
	Batch int64 `json:"batch,omitempty" desc:"Jen s list: batch z list_get. Když mezitím přibyla nebo ubyla jiná dávka, nic se nevrátí."`
}

// lastBatch is the latest check or removal of a list that has not been taken back.
func lastBatch(ctx context.Context, c *ops.Call, listID string) (n int64, err error) {
	err = c.Tx.QueryRow(ctx, `SELECT coalesce(max(batch),0) FROM list_items WHERE list_id=$1 AND state<>'open'`, listID).Scan(&n)
	return n, err
}

// Uncheck returns bought or removed items, or takes back the last batch of a list.
func Uncheck(ctx context.Context, c *ops.Call, in UncheckIn) (Changed, error) {
	if (len(in.IDs) == 0) == (in.List == "") {
		return Changed{}, domain.ErrInvalid.WithMessage(i18n.T("Zadejte ids, nebo list."))
	}
	if in.List == "" {
		return move(ctx, c, in.IDs, Open, in.At, in.Version)
	}
	if c.ID.Principal.SharedDevice() {
		return Changed{}, domain.ErrForbidden.WithMessage(i18n.T("Sdílené zařízení vrací jen jmenované položky."))
	}
	o, err := core.Lock(ctx, c, Kind, in.List, 0)
	if err != nil {
		return Changed{}, err
	}
	batch, err := lastBatch(ctx, c, o.ID)
	if err != nil {
		return Changed{}, err
	}
	if in.Batch != 0 && in.Batch != batch {
		return Changed{}, domain.ErrVersionConflict
	}
	last, err := query(ctx, c, `i.list_id=@list AND i.batch=@batch`, `ORDER BY i.seq`, pgx.NamedArgs{"list": o.ID, "batch": batch})
	if err != nil {
		return Changed{}, err
	}
	ids := make([]string, len(last))
	for i, it := range last {
		ids[i] = it.ID
	}
	return move(ctx, c, ids, Open, in.At, 0)
}

// RemoveIn takes items off a list.
type RemoveIn struct {
	IDs     []string `json:"ids" desc:"ID položek."`
	Version int      `json:"version,omitempty" desc:"Verze položky, jen u jedné. Když se mezitím změnila, nic se neodstraní."`
	At      string   `json:"at,omitempty" desc:"Kdy se to stalo (RFC 3339), když změnu posíláš až po návratu online. Starší než poslední změna stavu se nepoužije; položka, která od té doby chce víc nebo něco jiného, zůstane na seznamu. Posíláš-li čas jen na vteřiny, přidej u jedné položky i version, kterou jsi viděl."`
}

// Remove takes items off a list; list_item_uncheck brings them back.
func Remove(ctx context.Context, c *ops.Call, in RemoveIn) (Changed, error) {
	return move(ctx, c, in.IDs, Removed, in.At, in.Version)
}

// move sets the state of items. The change asked for later wins, whatever order
// the requests arrive in.
func move(ctx context.Context, c *ops.Call, ids []string, to, at string, version int) (Changed, error) {
	out := Changed{Items: []Item{}}
	when := c.Now
	if at != "" {
		t, err := time.Parse(time.RFC3339, at)
		if err != nil {
			return out, domain.ErrInvalid.WithMessage(i18n.T("Čas napište jako RFC 3339, například 2026-12-30T18:05:00+01:00."))
		}
		if t.Before(when) {
			when = t.UTC()
		}
	}
	if version != 0 && len(ids) != 1 {
		return out, domain.ErrInvalid.WithMessage(i18n.T("Verzi lze zadat jen u jedné položky."))
	}
	var batch int64
	if to != Open {
		if err := c.Tx.QueryRow(ctx, `SELECT nextval('list_batches')`).Scan(&batch); err != nil {
			return out, err
		}
	}
	// Lists in one order, so two calls over two lists cannot block each other.
	items := make([]Item, 0, len(ids))
	for _, id := range ids {
		it, err := GetItem(ctx, c, id)
		if err != nil {
			return out, err
		}
		items = append(items, it)
	}
	ordered := slices.Clone(items)
	slices.SortFunc(ordered, func(a, b Item) int { return strings.Compare(a.ListID+a.ID, b.ListID+b.ID) })
	for _, it := range ordered {
		list, err := core.Lock(ctx, c, Kind, it.ListID, 0)
		if err != nil {
			return out, err
		}
		allowed := mayShop(c, list)
		if to == Removed {
			allowed = list.Writable
		}
		if !allowed {
			return out, domain.ErrForbidden
		}
	}
	for _, id := range ids {
		it, err := lockItem(ctx, c, id)
		if err != nil {
			return out, err
		}
		// A client that names the version it sees has seen the item as it is.
		// That settles what a time in whole seconds cannot: the order within one.
		seen := version != 0 && version == it.Version
		moved := when
		if seen && it.stateAt != nil && when.Before(*it.stateAt) && it.stateAt.Sub(when) < time.Second {
			moved = *it.stateAt
		}
		switch {
		case it.stateAt != nil && moved.Before(*it.stateAt):
			// Something newer happened; the old wish is done with.
		case to != Open && at != "" && !seen && it.State == Open && it.needAt != nil && it.needAt.After(when):
			// What was bought or given up was less than the list asks for now.
			if len(ids) == 1 {
				return out, domain.ErrVersionConflict.WithMessage(i18n.T("Mezitím se to změnilo, na seznamu je teď ") + it.Summary + i18n.T(". Nic se nezapsalo."))
			}
			out.Stale = append(out.Stale, id)
		case it.State == to:
			if _, err := c.Tx.Exec(ctx, `UPDATE list_items SET state_at=$2 WHERE object_id=$1`, id, moved); err != nil {
				return out, err
			}
		default:
			if version != 0 && version != it.Version {
				return out, domain.ErrVersionConflict
			}
			if it.State == Removed {
				if err := readopt(ctx, c, it); err != nil {
					return out, err
				}
			}
			var boughtAt *time.Time
			var boughtBy *string
			if to == Bought {
				boughtAt, boughtBy = &moved, &c.ID.Principal.ID
			}
			if _, err := c.Tx.Exec(ctx, `UPDATE list_items SET state=$2, state_at=$3, batch=nullif($4::bigint,0), bought_at=$5, bought_by=$6
				WHERE object_id=$1`, id, to, moved, batch, boughtAt, boughtBy); err != nil {
				return out, err
			}
			action := map[string]string{Open: "unchecked", Bought: "checked", Removed: "removed"}[to]
			if err := core.Update(ctx, c, &it.Object, core.Change{}, action, nil); err != nil {
				return out, err
			}
		}
		if it, err = GetItem(ctx, c, id); err != nil {
			return out, err
		}
		out.Items = append(out.Items, it)
	}
	return out, nil
}

// MergeIn joins items into the first one.
type MergeIn struct {
	IDs      []string `json:"ids" desc:"ID otevřených položek téhož seznamu; první zůstane, ostatní se do ní sečtou."`
	Versions []int    `json:"versions,omitempty" desc:"Verze položek, které jsi viděl, v pořadí ids. Když se některá mezitím změnila, nic se nesloučí."`
}

// Merge adds the amounts and notes of items to the first one. The caller says
// they are the same goods; units that cannot be added are still refused.
func Merge(ctx context.Context, c *ops.Call, in MergeIn) (Item, error) {
	if len(in.Versions) != 0 && len(in.Versions) != len(in.IDs) {
		return Item{}, domain.ErrInvalid.WithMessage(i18n.T("Verzí musí být stejně jako ids."))
	}
	var ids []string
	seen := map[string]int{}
	for n, id := range in.IDs {
		if slices.Contains(ids, id) {
			continue
		}
		ids = append(ids, id)
		if len(in.Versions) > 0 {
			seen[id] = in.Versions[n]
		}
	}
	if len(ids) < 2 {
		return Item{}, domain.ErrInvalid.WithMessage(i18n.T("Sloučit jde aspoň dvě položky."))
	}
	// Which list each item is on never changes, so it is read before locking:
	// two merges across lists would otherwise wait for each other's list.
	listID := ""
	for _, id := range ids {
		it, err := GetItem(ctx, c, id)
		if err != nil {
			return it, err
		}
		if listID != "" && it.ListID != listID {
			return it, domain.ErrStateConflict.WithMessage(i18n.T("Sloučit jde jen otevřené položky jednoho seznamu."))
		}
		listID = it.ListID
	}
	into, err := lockItem(ctx, c, ids[0])
	if err != nil {
		return into, err
	}
	if !into.Writable {
		return into, domain.ErrForbidden
	}
	q, unit, notes := into.Quantity, into.Unit, []string{into.Note}
	for n, id := range ids {
		it := into
		if n > 0 {
			if it, err = lockItem(ctx, c, id); err != nil {
				return into, err
			}
		}
		if v, known := seen[id]; known && v != it.Version {
			return into, domain.ErrVersionConflict
		}
		if it.State != Open {
			return into, domain.ErrStateConflict.WithMessage(i18n.T("Sloučit jde jen otevřené položky jednoho seznamu."))
		}
		if n == 0 {
			continue
		}
		if it.Note != "" && !slices.Contains(notes, it.Note) {
			notes = append(notes, it.Note)
		}
		switch {
		case it.Quantity == nil:
		case q == nil:
			q, unit = it.Quantity, it.Unit
		default:
			a, have := base(unit)
			b, more := base(it.Unit)
			if a != b {
				return into, domain.ErrStateConflict.WithMessage(i18n.T("Jednotky ") + unit + i18n.T(" a ") + it.Unit + i18n.T(" sečíst nejde."))
			}
			v := round(*q + *it.Quantity*more/have)
			q = &v
		}
		// No batch: undo must not bring back what is now counted elsewhere.
		if _, err := c.Tx.Exec(ctx, `UPDATE list_items SET state='removed', state_at=$2, batch=NULL, edited=true WHERE object_id=$1`, id, c.Now); err != nil {
			return into, err
		}
		if err := core.Update(ctx, c, &it.Object, core.Change{}, "merged", map[string]any{"into": into.ID}); err != nil {
			return into, err
		}
	}
	note := strings.Trim(strings.Join(notes, "; "), "; ")
	needAt := into.needAt
	if note != into.Note || asksMore(into, Item{Quantity: q, Unit: unit}) {
		needAt = &c.Now
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE list_items SET quantity=$2, unit=$3, note=$4, edited=true, need_at=$5 WHERE object_id=$1`, into.ID, q, unit, note, needAt); err != nil {
		return into, err
	}
	if err := core.Update(ctx, c, &into.Object, core.Change{Body: &note}, "quantity", nil); err != nil {
		return into, err
	}
	return GetItem(ctx, c, into.ID)
}
