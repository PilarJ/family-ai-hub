// Package inventory knows where things are at home: house, room, cabinet, box,
// thing. The path of a thing is derived from its parents every time, so moving
// a box moves what is in it. A path, a count or a history is always built from
// what the caller may see.
package inventory

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"familyhub/internal/core"
	"familyhub/internal/czech"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/lists"
	"familyhub/internal/ops"
	"familyhub/internal/recur"

	"github.com/jackc/pgx/v5"
)

const Kind = "inv_item"

func init() {
	core.Register(core.Kind{Name: Kind, Module: domain.ModInventory, Label: i18n.T("Věc"), Table: "inv_items", URL: "/inventory/", Tool: "inventory_get"})
}

// Types from the largest.
var Types = []string{"house", "room", "cabinet", "box", "thing"}

var TypeNames = map[string]string{"house": i18n.T("dům"), "room": i18n.T("místnost"), "cabinet": i18n.T("skříň"), "box": "box", "thing": i18n.T("věc")}

var rank = map[string]int{"house": 4, "room": 3, "cabinet": 2, "box": 1, "thing": 0}

// holds says whether something of the child type can be put into the parent.
func holds(parent, child string) bool {
	return parent != "thing" && child != "house" && rank[parent] >= rank[child]
}

// Item is a thing or a place.
type Item struct {
	core.Object
	Type     string      `json:"type"`
	ParentID string      `json:"parent_id,omitempty"`
	Path     []string    `json:"path"` // from the house down to the place it is in
	Aliases  []string    `json:"aliases,omitempty"`
	Quantity int         `json:"quantity"`
	Unit     string      `json:"unit,omitempty"`
	Note     string      `json:"note,omitempty"`
	AssetID  string      `json:"asset_id,omitempty"` // the card of the household's property it belongs to
	LentTo   string      `json:"lent_to,omitempty"`
	LentOn   *recur.Date `json:"lent_on,omitempty"`
	ReturnOn *recur.Date `json:"return_on,omitempty"`
	Contents int         `json:"contents"` // how many things directly inside the caller sees

	parent string // as stored, whether visible or not

	above []string // IDs of the places in Path
}

// Where says the place in words.
func (i Item) Where() string {
	if len(i.Path) == 0 {
		return i18n.T("místo není zapsané")
	}
	return strings.Join(i.Path, " → ")
}

func (i Item) line() string {
	s := i.Title
	if i.Quantity != 1 {
		s += fmt.Sprintf(" (%d %s)", i.Quantity, lists.UnitName(i.Unit, float64(i.Quantity)))
	}
	s += ": " + i.Where()
	if i.LentTo != "" {
		s += i18n.T(" – půjčeno: ") + i.LentTo
		if i.ReturnOn != nil {
			s += i18n.T(", vrátit do ") + czDate(*i.ReturnOn)
		}
	} else if i.LentOn != nil {
		s += i18n.T(" – půjčeno")
	}
	return s
}

func (i Item) Text() string { return i.line() + i18n.T(". Vidí: ") + i.Visibility + "." }

// TypeName is for the web pages.
func (i Item) TypeName() string { return TypeNames[i.Type] }

func czDate(d recur.Date) string { return d.In(time.UTC).Format(i18n.T("2. 1. 2006")) }

func date(s *string) *recur.Date {
	if s == nil {
		return nil
	}
	d, err := recur.ParseDate(*s)
	if err != nil {
		return nil
	}
	return &d
}

// visible loads everything the caller sees. A household has hundreds of things,
// and names, paths and counts must all come from the same visible set.
func visible(ctx context.Context, c *ops.Call) ([]Item, error) {
	rows, err := c.Tx.Query(ctx, `SELECT `+core.Columns+`, i.type, coalesce(i.parent_id::text,''), i.aliases, i.quantity, i.unit, i.note,
		i.lent_to, i.lent_on::text, i.return_on::text,
		coalesce((SELECT l.to_id::text FROM object_links l JOIN objects ao ON ao.id=l.to_id
			WHERE l.from_id=o.id AND l.relation='about' AND `+core.Visible("ao")+` LIMIT 1),'')`+
		core.From+` JOIN inv_items i ON i.object_id=o.id WHERE `+core.Visible("o")+` ORDER BY o.title, o.created_at, o.id`, core.Args(c, nil))
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (i Item, err error) {
		var lent, back *string
		err = r.Scan(append(i.Dest(), &i.Type, &i.parent, &i.Aliases, &i.Quantity, &i.Unit, &i.Note, &i.LentTo, &lent, &back, &i.AssetID)...)
		i.Object.Done(c.ID)
		i.LentOn, i.ReturnOn = date(lent), date(back)
		return i, err
	})
	if err != nil {
		return nil, err
	}
	assetCard := c.May(ctx, "asset_get")
	at := map[string]int{}
	for n, i := range list {
		at[i.ID] = n
	}
	for n := range list {
		it := &list[n]
		it.Path = []string{}
		if p, ok := at[it.parent]; ok {
			it.ParentID = it.parent
			if it.ArchivedAt == nil {
				list[p].Contents++
			}
		}
		// A place the caller does not see ends the path, without a trace of it.
		seen := map[string]bool{it.ID: true}
		for p, ok := at[it.parent]; ok && !seen[list[p].ID]; p, ok = at[list[p].parent] {
			seen[list[p].ID] = true
			it.Path = append([]string{list[p].Title}, it.Path...)
			it.above = append(it.above, list[p].ID)
		}
		if !assetCard {
			it.AssetID = ""
		}
		if c.ID.Principal.SharedDevice() {
			it.Note = ""
			if it.LentTo != "" {
				it.LentTo = ""
			}
		}
	}
	return list, nil
}

func byID(list []Item, id string) (Item, bool) {
	n := slices.IndexFunc(list, func(i Item) bool { return i.ID == id })
	if n < 0 {
		return Item{}, false
	}
	return list[n], true
}

// Get reads one item the caller sees.
func Get(ctx context.Context, c *ops.Call, id string) (Item, error) {
	list, err := visible(ctx, c)
	if err != nil {
		return Item{}, err
	}
	if it, ok := byID(list, id); ok {
		return it, nil
	}
	return Item{}, domain.ErrNotFound
}

// Question is asked instead of guessing which thing was meant.
type Question struct {
	Question string   `json:"question"`
	Field    string   `json:"field"` // item or to
	Choices  []Choice `json:"choices"`
}

type Choice struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Where string `json:"where"`
}

// Ask is embedded in answers that may be a question. Then nothing was written.
type Ask struct {
	Status   string    `json:"status"` // ok, question
	Question *Question `json:"question,omitempty"`
}

var answered = Ask{Status: "ok"}

func asking(q *Question) Ask { return Ask{Status: "question", Question: q} }

func (a Ask) text() string {
	if a.Question == nil {
		return ""
	}
	return a.Question.Question + i18n.T(" (Nic jsem nezapsal.)")
}

func ask(found []Item, ref, field string) *Question {
	q := &Question{Field: field, Choices: []Choice{}}
	names := []string{}
	for _, i := range found {
		q.Choices = append(q.Choices, Choice{ID: i.ID, Name: i.Title, Where: i.Where()})
		names = append(names, i.Title+" ("+i.Where()+")")
	}
	q.Question = i18n.T("„") + ref + i18n.T("“ neurčuje jednu věc. Kterou myslíte: ") + strings.Join(names, ", ") + "?"
	return q
}

func names(i Item) []string { return append([]string{i.Title}, i.Aliases...) }

// match finds what a person named, in any case form. A name or an alias said
// whole wins; otherwise every word has to be in them. No guessing of typos: a
// wrong thing must not be moved.
func match(list []Item, ref string) []Item {
	want := czech.Vector(ref)
	if len(want) == 0 {
		return nil
	}
	var exact, loose []Item
	for _, i := range list {
		if slices.ContainsFunc(names(i), func(n string) bool { return slices.Equal(czech.Vector(n), want) }) {
			exact = append(exact, i)
		}
		have := czech.Vector(strings.Join(names(i), " "))
		if !slices.ContainsFunc(want, func(t string) bool { return !slices.Contains(have, t) }) {
			loose = append(loose, i)
		}
	}
	if len(exact) > 0 {
		return exact
	}
	return loose
}

// resolve finds the one item meant by an ID or words among those kept.
func resolve(list []Item, ref, field string, keep func(Item) bool) (Item, *Question, error) {
	ref = strings.TrimSpace(ref)
	if core.ValidID(ref) {
		i, ok := byID(list, ref)
		if !ok || !keep(i) {
			return Item{}, nil, domain.ErrNotFound
		}
		return i, nil, nil
	}
	found := match(slices.DeleteFunc(slices.Clone(list), func(i Item) bool { return i.ArchivedAt != nil || !keep(i) }), ref)
	switch len(found) {
	case 0:
		return Item{}, nil, domain.ErrNotFound.WithMessage(i18n.T("„") + ref + i18n.T("“ v inventáři nevidím."))
	case 1:
		return found[0], nil, nil
	}
	return Item{}, ask(found, ref, field), nil
}

// filler are words of a question that name nothing.
var filler = map[string]bool{"dal": true, "dala": true, "dali": true, "dalo": true, "mam": true, "mame": true, "mas": true,
	"lezi": true, "nachazi": true, "schoval": true, "schovala": true, "schovali": true, "ulozil": true, "ulozila": true,
	"ulozili": true, "uklidil": true, "uklidila": true, "polozil": true, "polozila": true, "najdu": true,
	"where": true, "is": true, "are": true, "the": true, "my": true, "our": true, "did": true, "put": true, "have": true, "we": true, "find": true}

// search ranks by the words of the question found in names and aliases.
func search(list []Item, text string) []Item {
	words := slices.DeleteFunc(czech.Words(text), func(w string) bool { return filler[w] })
	q := czech.NewQuery(strings.Join(words, " "), 16)
	best, found := 0, []Item{}
	for _, i := range list {
		switch score := q.Score(czech.Index(strings.Join(names(i), " "))); {
		case score == 0 || score < best:
		case score > best:
			best, found = score, []Item{i}
		default:
			found = append(found, i)
		}
	}
	return found
}

// FindIn narrows the list.
type FindIn struct {
	Query    string `json:"query,omitempty" desc:"Co hledáš, klidně celá otázka: „kam jsem dal náhradní klíče“." max:"200"`
	In       string `json:"in,omitempty" desc:"ID místa: jen to, co je přímo v něm." max:"36"`
	Lent     bool   `json:"lent,omitempty" desc:"Jen půjčené věci."`
	Archived bool   `json:"archived,omitempty" desc:"Zahrnout vyřazené."`
}

// List of items.
type List struct {
	Items []Item `json:"items"`
}

func (l List) Text() string {
	if len(l.Items) == 0 {
		return i18n.T("Nic takového v inventáři nevidím.")
	}
	lines := make([]string, len(l.Items))
	for n, i := range l.Items {
		lines[n] = i.line()
	}
	return strings.Join(lines, "\n")
}

// Find searches the inventory.
func Find(ctx context.Context, c *ops.Call, in FindIn) (List, error) {
	list, err := visible(ctx, c)
	if err != nil {
		return List{}, err
	}
	list = slices.DeleteFunc(list, func(i Item) bool {
		return !in.Archived && i.ArchivedAt != nil || in.Lent && i.LentOn == nil || in.In != "" && i.ParentID != in.In
	})
	if strings.TrimSpace(in.Query) != "" {
		list = search(list, in.Query)
	}
	if list == nil {
		list = []Item{}
	}
	return List{list}, nil
}

// Move is one line of the history of places. An empty place was none, or is one
// the caller does not see.
type Move struct {
	At   string `json:"at"`
	Who  string `json:"who,omitempty"`
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
}

// Loan is one time the thing was out of the house.
type Loan struct {
	LentTo     string      `json:"lent_to,omitempty"`
	LentOn     recur.Date  `json:"lent_on"`
	ReturnOn   *recur.Date `json:"return_on,omitempty"`
	ReturnedOn *recur.Date `json:"returned_on,omitempty"`
}

// Card is an item with its contents and history.
type Card struct {
	Item
	Inside []Item `json:"inside"`
	Moves  []Move `json:"moves"`
	Loans  []Loan `json:"loans"`
}

// GetCard reads the whole card.
func GetCard(ctx context.Context, c *ops.Call, id string) (Card, error) {
	list, err := visible(ctx, c)
	if err != nil {
		return Card{}, err
	}
	it, ok := byID(list, id)
	if !ok {
		return Card{}, domain.ErrNotFound
	}
	card := Card{Item: it, Inside: []Item{}, Moves: []Move{}, Loans: []Loan{}}
	for _, i := range list {
		if i.ParentID == id && i.ArchivedAt == nil {
			card.Inside = append(card.Inside, i)
		}
	}
	if c.ID.Principal.SharedDevice() {
		return card, nil
	}
	title := func(id string) string {
		i, _ := byID(list, id)
		return i.Title
	}
	rows, err := c.Tx.Query(ctx, `SELECT m.at, coalesce(p.display_name,'Hub'), coalesce(m.from_id::text,''), coalesce(m.to_id::text,'')
		FROM inv_moves m LEFT JOIN principals p ON p.id=m.principal_id WHERE m.item_id=$1 ORDER BY m.id DESC LIMIT 100`, id)
	if err != nil {
		return card, err
	}
	moves, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (m Move, err error) {
		var at time.Time
		var from, to string
		err = r.Scan(&at, &m.Who, &from, &to)
		m.At, m.From, m.To = at.In(c.Location).Format(i18n.T("2. 1. 2006 15:04")), title(from), title(to)
		return m, err
	})
	if err != nil {
		return card, err
	}
	card.Moves = append(card.Moves, moves...)
	rows, err = c.Tx.Query(ctx, `SELECT lent_to, lent_on::text, return_on::text, returned_on::text FROM inv_loans
		WHERE item_id=$1 ORDER BY id DESC LIMIT 100`, id)
	if err != nil {
		return card, err
	}
	loans, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (l Loan, err error) {
		var on string
		var back, returned *string
		err = r.Scan(&l.LentTo, &on, &back, &returned)
		if d := date(&on); d != nil {
			l.LentOn = *d
		}
		l.ReturnOn, l.ReturnedOn = date(back), date(returned)
		return l, err
	})
	card.Loans = append(card.Loans, loans...)
	return card, err
}
