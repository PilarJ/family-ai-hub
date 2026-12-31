package inventory

import (
	"context"
	"slices"
	"strings"

	"familyhub/internal/assets"
	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/recur"
)

// lockTree serialises every change of what is inside what, before any record is
// locked. Two boxes put into each other at once cannot both pass the check.
func lockTree(ctx context.Context, c *ops.Call) error {
	_, err := c.Tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('inventory.tree'))`)
	return err
}

// fits keeps one rule for places: whoever sees a thing also may see where it
// is. A shared thing never goes into a private or narrower place.
func fits(child core.Object, parent Item) bool {
	return child.SpaceID == parent.SpaceID || child.SpaceKind == domain.SpacePrivate ||
		child.SpaceKind == domain.SpaceParents && parent.SpaceKind == domain.SpaceFamily
}

var errNarrower = domain.ErrInvalid.WithMessage(i18n.T("Toto místo nevidí všichni, kdo vidí věc. Zvolte místo sdílené aspoň stejně."))

func clean(list []string) []string {
	out := []string{}
	for _, s := range list {
		if s = strings.Join(strings.Fields(s), " "); s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

func body(aliases []string, note string) string {
	return strings.Join(append(slices.Clone(aliases), note), "\n")
}

// Saved is the answer of a change.
type Saved struct {
	Ask
	Item     *Item           `json:"item,omitempty"`
	Reminder *notify.Planned `json:"reminder,omitempty"`
}

func (s Saved) Text() string {
	if t := s.text(); t != "" {
		return t
	}
	t := s.Item.Text()
	if s.Reminder != nil && s.Reminder.At != nil {
		t += i18n.T(" Upozornění na vrácení je naplánované.")
	}
	return t
}

func saved(ctx context.Context, c *ops.Call, id string) (Saved, error) {
	it, err := Get(ctx, c, id)
	if err != nil {
		return Saved{}, err
	}
	c.Source(it.above...) // named in the answer
	return Saved{Ask: answered, Item: &it}, nil
}

// link sets the card of property a thing belongs to; empty removes it.
func link(ctx context.Context, c *ops.Call, id, ref string) (*Question, error) {
	if _, err := c.Tx.Exec(ctx, `DELETE FROM object_links WHERE from_id=$1 AND relation='about'`, id); err != nil {
		return nil, err
	}
	if strings.TrimSpace(ref) == "" {
		return nil, nil
	}
	if !c.May(ctx, "asset_get") {
		return nil, domain.ErrNotFound.WithMessage(i18n.T("Karta majetku není dostupná."))
	}
	a, q, err := assets.Resolve(ctx, c, ref)
	if err != nil {
		return nil, err
	}
	if q != nil {
		out := &Question{Question: q.Question, Field: "asset", Choices: []Choice{}}
		for _, ch := range q.Choices {
			out.Choices = append(out.Choices, Choice{ID: ch.ID, Name: ch.Name})
		}
		return out, nil
	}
	return nil, core.Link(ctx, c, id, a.ID, "about")
}

// CreateIn are the parameters of a new thing or place.
type CreateIn struct {
	Name     string   `json:"name" desc:"Název: Náhradní klíče, Modrý box, Chodba." max:"200"`
	Type     string   `json:"type,omitempty" desc:"house=dům, room=místnost, cabinet=skříň, box, thing=věc (výchozí)." enum:"house,room,cabinet,box,thing"`
	In       string   `json:"in,omitempty" desc:"Kde je: ID nebo název místa, v libovolném pádu." max:"200"`
	Aliases  []string `json:"aliases,omitempty" desc:"Jak se tomu doma ještě říká." max:"20"`
	Quantity *int     `json:"quantity,omitempty" desc:"Množství, výchozí 1." min:"0" max:"1000000"`
	Unit     string   `json:"unit,omitempty" desc:"Jednotka: ks, balení." max:"20"`
	Note     string   `json:"note,omitempty" desc:"Poznámka." max:"2000"`
	Asset    string   `json:"asset,omitempty" desc:"Karta majetku, ke které patří (ID nebo název)." max:"200"`
	Space    string   `json:"space,omitempty" desc:"Kdo to uvidí: slug z whoami. Bez něj podle místa, jinak jen vy."`
	Quiet    bool     `json:"quiet,omitempty" desc:"Citlivé: nikdy na sdíleném panelu ani hlasem."`
}

// Create adds a thing or a place.
func Create(ctx context.Context, c *ops.Call, in CreateIn) (Saved, error) {
	if in.Type == "" {
		in.Type = "thing"
	}
	quantity := 1
	if in.Quantity != nil {
		quantity = *in.Quantity
	}
	if err := lockTree(ctx, c); err != nil {
		return Saved{}, err
	}
	var parent *Item
	space := in.Space
	if strings.TrimSpace(in.In) != "" {
		list, err := visible(ctx, c)
		if err != nil {
			return Saved{}, err
		}
		p, q, err := resolve(list, in.In, "to", func(i Item) bool { return holds(i.Type, in.Type) })
		if err != nil || q != nil {
			return Saved{Ask: asking(q)}, err
		}
		parent = &p
		if space == "" {
			space = p.Space
		}
	}
	aliases := clean(in.Aliases)
	o, err := core.Insert(ctx, c, core.New{Kind: Kind, Space: space, Title: in.Name, Body: body(aliases, in.Note), Quiet: in.Quiet})
	if err != nil {
		return Saved{}, err
	}
	var parentID *string
	if parent != nil {
		if !fits(o, *parent) {
			return Saved{}, errNarrower
		}
		parentID = &parent.ID
	}
	if _, err := c.Tx.Exec(ctx, `INSERT INTO inv_items(object_id,type,parent_id,aliases,quantity,unit,note) VALUES($1,$2,$3,$4,$5,$6,$7)`,
		o.ID, in.Type, parentID, aliases, quantity, in.Unit, in.Note); err != nil {
		return Saved{}, err
	}
	if in.Asset != "" {
		q, err := link(ctx, c, o.ID, in.Asset)
		if err != nil {
			return Saved{}, err
		}
		if q != nil {
			// Nothing may be written with a question.
			return Saved{}, domain.ErrInvalid.WithMessage(q.Question)
		}
	}
	return saved(ctx, c, o.ID)
}

// UpdateIn changes a thing; only what is given. Where it is changes Move.
type UpdateIn struct {
	ID       string    `json:"id" desc:"ID věci."`
	Version  int       `json:"version,omitempty" desc:"Verze, kterou jsi viděl. Nepovinné."`
	Name     *string   `json:"name,omitempty" desc:"Nový název." max:"200"`
	Aliases  *[]string `json:"aliases,omitempty" desc:"Všechny přezdívky (nahradí staré)." max:"20"`
	Quantity *int      `json:"quantity,omitempty" desc:"Množství." min:"0" max:"1000000"`
	Unit     *string   `json:"unit,omitempty" desc:"Jednotka." max:"20"`
	Note     *string   `json:"note,omitempty" desc:"Poznámka." max:"2000"`
	Asset    *string   `json:"asset,omitempty" desc:"Karta majetku, prázdná ji odpojí." max:"200"`
	Quiet    *bool     `json:"quiet,omitempty" desc:"Nikdy na panelu ani hlasem."`
	Archived *bool     `json:"archived,omitempty" desc:"Vyřadit (vyhozené, prodané) nebo vrátit. Obsah vyřazeného místa zůstane o úroveň výš."`
}

func set[T any](dst *T, v *T) {
	if v != nil {
		*dst = *v
	}
}

// Update changes a thing.
func Update(ctx context.Context, c *ops.Call, in UpdateIn) (Saved, error) {
	if err := lockTree(ctx, c); err != nil {
		return Saved{}, err
	}
	o, err := core.LockWritable(ctx, c, Kind, in.ID, in.Version)
	if err != nil {
		return Saved{}, err
	}
	it, err := Get(ctx, c, o.ID)
	if err != nil {
		return Saved{}, err
	}
	if in.Aliases != nil {
		it.Aliases = clean(*in.Aliases)
	}
	if it.Aliases == nil {
		it.Aliases = []string{}
	}
	set(&it.Quantity, in.Quantity)
	set(&it.Unit, in.Unit)
	set(&it.Note, in.Note)
	if _, err := c.Tx.Exec(ctx, `UPDATE inv_items SET aliases=$2, quantity=$3, unit=$4, note=$5 WHERE object_id=$1`,
		o.ID, it.Aliases, it.Quantity, it.Unit, it.Note); err != nil {
		return Saved{}, err
	}
	if in.Asset != nil {
		q, err := link(ctx, c, o.ID, *in.Asset)
		if err != nil {
			return Saved{}, err
		}
		if q != nil {
			return Saved{}, domain.ErrInvalid.WithMessage(q.Question)
		}
	}
	if in.Archived != nil && *in.Archived && it.ArchivedAt == nil {
		if err := empty(ctx, c, o.ID); err != nil {
			return Saved{}, err
		}
		if err := notify.Cancel(ctx, c, o.ID, ""); err != nil {
			return Saved{}, err
		}
	}
	text := body(it.Aliases, it.Note)
	if err := core.Update(ctx, c, &o, core.Change{Title: in.Name, Quiet: in.Quiet, Archived: in.Archived, Body: &text}, "updated", nil); err != nil {
		return Saved{}, err
	}
	return saved(ctx, c, o.ID)
}

// empty puts the contents of a discarded place one level up, also what the
// caller does not see, and says nothing about it: neither the answer nor the
// history of the place may tell that something was there.
func empty(ctx context.Context, c *ops.Call, id string) error {
	if _, err := c.Tx.Exec(ctx, `INSERT INTO inv_moves(item_id,at,from_id,to_id)
		SELECT i.object_id, $2, $1, p.parent_id FROM inv_items i, inv_items p WHERE i.parent_id=$1 AND p.object_id=$1`, id, c.Now); err != nil {
		return err
	}
	_, err := c.Tx.Exec(ctx, `UPDATE inv_items SET parent_id=(SELECT parent_id FROM inv_items WHERE object_id=$1) WHERE parent_id=$1`, id)
	return err
}

// MoveIn puts a thing somewhere else.
type MoveIn struct {
	Item string `json:"item" desc:"Co se přesouvá: ID nebo název v libovolném pádu („vrtáky“)." max:"200"`
	To   string `json:"to" desc:"Kam: ID nebo název místa („do modrého boxu“ → „modrého boxu“)." max:"200"`
}

// Moved is the answer of a move.
type Moved struct {
	Saved
}

func (m Moved) Text() string {
	if t := m.text(); t != "" {
		return t
	}
	return i18n.T("Přesunuto. ") + m.Item.Text()
}

// Relocate moves a thing with everything in it.
func Relocate(ctx context.Context, c *ops.Call, in MoveIn) (Moved, error) {
	var out Moved
	if err := lockTree(ctx, c); err != nil {
		return out, err
	}
	list, err := visible(ctx, c)
	if err != nil {
		return out, err
	}
	it, q, err := resolve(list, in.Item, "item", func(Item) bool { return true })
	if err != nil || q != nil {
		out.Ask = asking(q)
		return out, err
	}
	to, q, err := resolve(list, in.To, "to", func(p Item) bool { return p.ID != it.ID && holds(p.Type, it.Type) })
	if err != nil || q != nil {
		out.Ask = asking(q)
		return out, err
	}
	o, err := core.Lock(ctx, c, Kind, it.ID, 0)
	if err != nil {
		return out, err
	}
	// A shared microphone moves what was published for it.
	if !o.Writable && !c.ID.Principal.SharedDevice() {
		return out, domain.ErrForbidden
	}
	if !fits(o, to) {
		return out, errNarrower
	}
	if it.parent != to.ID {
		var cycle bool
		if err := c.Tx.QueryRow(ctx, `WITH RECURSIVE up(id) AS (SELECT $1::uuid
				UNION SELECT i.parent_id FROM inv_items i JOIN up ON i.object_id=up.id WHERE i.parent_id IS NOT NULL)
			SELECT EXISTS(SELECT 1 FROM up WHERE id=$2)`, to.ID, it.ID).Scan(&cycle); err != nil {
			return out, err
		}
		if cycle {
			return out, domain.ErrStateConflict.WithMessage(i18n.T("Místo nejde vložit samo do sebe ani do něčeho, co je v něm."))
		}
		if _, err := c.Tx.Exec(ctx, `INSERT INTO inv_moves(item_id,at,principal_id,from_id,to_id)
			VALUES($1,$2,$3,nullif($4,'')::uuid,$5)`, o.ID, c.Now, c.ID.Principal.ID, it.parent, to.ID); err != nil {
			return out, err
		}
		if _, err := c.Tx.Exec(ctx, `UPDATE inv_items SET parent_id=$2 WHERE object_id=$1`, o.ID, to.ID); err != nil {
			return out, err
		}
		if err := core.Update(ctx, c, &o, core.Change{}, "moved", nil); err != nil {
			return out, err
		}
	}
	out.Saved, err = saved(ctx, c, o.ID)
	return out, err
}

// LendIn lends a thing out.
type LendIn struct {
	Item     string `json:"item" desc:"ID nebo název věci." max:"200"`
	To       string `json:"to" desc:"Komu." max:"200"`
	ReturnOn string `json:"return_on,omitempty" desc:"Do kdy vrátit (RRRR-MM-DD). Jen když to uživatel řekl; v ten den přijde upozornění." max:"10"`
}

// Lend records who has a thing and plans the reminder of its return.
func Lend(ctx context.Context, c *ops.Call, in LendIn) (Saved, error) {
	to := strings.Join(strings.Fields(in.To), " ")
	if to == "" {
		return Saved{}, domain.ErrInvalid.WithMessage(i18n.T("Komu věc půjčujete?"))
	}
	today := recur.DateOf(c.Now, c.Location)
	var back *string
	var day recur.Date
	if in.ReturnOn != "" {
		var err error
		if day, err = recur.ParseDate(in.ReturnOn); err != nil || day.Before(today) {
			return Saved{}, domain.ErrInvalid.WithMessage(i18n.T("Termín vrácení napište jako RRRR-MM-DD, nejdřív dnes."))
		}
		s := day.String()
		back = &s
	}
	it, o, q, err := locked(ctx, c, in.Item)
	if err != nil || q != nil {
		return Saved{Ask: asking(q)}, err
	}
	if it.LentOn != nil {
		return Saved{}, domain.ErrStateConflict.WithMessage(i18n.T("Věc už je půjčená. Nejdřív zapište vrácení."))
	}
	if _, err := c.Tx.Exec(ctx, `INSERT INTO inv_loans(item_id,lent_to,lent_on,return_on) VALUES($1,$2,$3::text::date,$4::text::date)`,
		o.ID, to, today.String(), back); err != nil {
		return Saved{}, err
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE inv_items SET lent_to=$2, lent_on=$3::text::date, return_on=$4::text::date WHERE object_id=$1`,
		o.ID, to, today.String(), back); err != nil {
		return Saved{}, err
	}
	if err := core.Update(ctx, c, &o, core.Change{}, "lent", nil); err != nil {
		return Saved{}, err
	}
	var plans []notify.Plan
	if back != nil {
		at, err := recur.LocalTime(day, "09:00", c.Location)
		if err != nil {
			return Saved{}, err
		}
		if at.Before(c.Now) {
			at = c.Now
		}
		plans = []notify.Plan{{Recipient: c.ID.Principal.ID, Key: "return", At: at}}
	}
	if err := notify.Replace(ctx, c, o.ID, Kind, plans); err != nil {
		return Saved{}, err
	}
	out, err := saved(ctx, c, o.ID)
	if err != nil {
		return out, err
	}
	r, err := notify.Status(ctx, c, o.ID)
	out.Reminder = &r
	return out, err
}

// locked resolves and locks a thing for a change by an adult.
func locked(ctx context.Context, c *ops.Call, ref string) (Item, core.Object, *Question, error) {
	list, err := visible(ctx, c)
	if err != nil {
		return Item{}, core.Object{}, nil, err
	}
	it, q, err := resolve(list, ref, "item", func(Item) bool { return true })
	if err != nil || q != nil {
		return it, core.Object{}, q, err
	}
	o, err := core.LockWritable(ctx, c, Kind, it.ID, 0)
	if err != nil {
		return it, o, nil, err
	}
	// Read again under the lock: somebody may have lent it meanwhile.
	it, err = Get(ctx, c, o.ID)
	return it, o, nil, err
}

// ReturnIn brings a lent thing back.
type ReturnIn struct {
	Item string `json:"item" desc:"ID nebo název věci." max:"200"`
	// Version refuses a return meant for an earlier loan.
	Version int `json:"version,omitempty" desc:"Verze věci, kterou jsi viděl. Když se mezitím změnila, nic se nezapíše."`
}

// Return records that a lent thing is home again.
func Return(ctx context.Context, c *ops.Call, in ReturnIn) (Saved, error) {
	it, o, q, err := locked(ctx, c, in.Item)
	if err != nil || q != nil {
		return Saved{Ask: asking(q)}, err
	}
	if it.LentOn == nil {
		return saved(ctx, c, o.ID)
	}
	if in.Version != 0 && in.Version != it.Version {
		return Saved{}, domain.ErrVersionConflict
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE inv_loans SET returned_on=$2::text::date WHERE item_id=$1 AND returned_on IS NULL`,
		o.ID, recur.DateOf(c.Now, c.Location).String()); err != nil {
		return Saved{}, err
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE inv_items SET lent_to='', lent_on=NULL, return_on=NULL WHERE object_id=$1`, o.ID); err != nil {
		return Saved{}, err
	}
	if err := core.Update(ctx, c, &o, core.Change{}, "returned", nil); err != nil {
		return Saved{}, err
	}
	if err := notify.Cancel(ctx, c, o.ID, ""); err != nil {
		return Saved{}, err
	}
	return saved(ctx, c, o.ID)
}
