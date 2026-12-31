// Package agenda puts together what waits for a person: tasks, events, service,
// expirations, meals and shopping. Each module contributes with its own rights and wording; the
// agenda only sorts it.
package agenda

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"
	"familyhub/internal/recur"
)

// Sections of the answer. Counts are never added together.
const (
	Mine       = "mine"       // my duties of the period
	Unassigned = "unassigned" // shared and nobody's yet
	Overdue    = "overdue"    // mine and nobody's, older than the period or past their time
	Others     = "others"     // of other people, only when asked for
	Events     = "events"
	Notices    = "notices"  // expirations, service that is close
	Meals      = "meals"    // what is planned to be eaten
	Shopping   = "shopping" // lists with something to buy
)

// Item is one line of the agenda.
type Item struct {
	ID      string     `json:"id"`
	Kind    string     `json:"kind"`
	Space   string     `json:"space"`
	Title   string     `json:"title"`
	Date    recur.Date `json:"date"`
	At      *time.Time `json:"at,omitempty"`  // UTC, empty for a whole day
	End     *time.Time `json:"end,omitempty"` // events
	Local   string     `json:"local"`         // the time as people say it
	People  []string   `json:"people,omitempty"`
	Note    string     `json:"note,omitempty"`
	Version int        `json:"version"`
	URL     string     `json:"-"`
	Section string     `json:"-"`
}

// Period is [From, To) in local days.
type Period struct {
	From, To   recur.Date
	Start, End time.Time
	Everyone   bool // also what belongs to other people
	// Only, when not nil, are the tools of the providers to ask: a summary of
	// chosen parts does not read, nor miss, the others.
	Only []string
	// Skip are the tools of providers whose part the caller gets elsewhere.
	Skip []string
}

// Provider is a module's part. Tool is the operation the caller needs for it.
type Provider struct {
	Tool  string
	Items func(ctx context.Context, c *ops.Call, p Period) ([]Item, error)
}

// ErrPartial comes with items of a provider that could not say all: there is
// more than can be read, or something cannot be judged. The others still answer
// and the agenda says it is not complete.
var ErrPartial = errors.New("agenda: the part is not whole")

var providers []Provider

// Register is called while the program starts.
func Register(p Provider) { providers = append(providers, p) }

// Day is the answer.
type Day struct {
	From       recur.Date `json:"from"`
	To         recur.Date `json:"to"` // the last day
	Now        time.Time  `json:"now"`
	TimeZone   string     `json:"time_zone"`
	Mine       []Item     `json:"mine"`
	Unassigned []Item     `json:"unassigned"`
	Overdue    []Item     `json:"overdue"`
	Others     []Item     `json:"others,omitempty"`
	Events     []Item     `json:"events"`
	Notices    []Item     `json:"notices"`
	Meals      []Item     `json:"meals,omitempty"`
	Shopping   []Item     `json:"shopping,omitempty"`
	Missing    []string   `json:"missing,omitempty"` // tools whose part is not whole
}

// NewPeriod covers days from the given one.
func NewPeriod(c *ops.Call, from recur.Date, days int) Period {
	to := from.AddDays(days)
	return Period{From: from, To: to, Start: from.In(c.Location), End: to.In(c.Location)}
}

// Get collects the agenda of the caller.
func Get(ctx context.Context, c *ops.Call, p Period) (Day, error) {
	d, _, err := collect(ctx, c, p, false)
	return d, err
}

// Collect is Get for a summary: a source that fails is left out and named by
// its tool, and the others still answer. The answer is then not complete.
func Collect(ctx context.Context, c *ops.Call, p Period) (Day, []string, error) {
	return collect(ctx, c, p, true)
}

func collect(ctx context.Context, c *ops.Call, p Period, tolerant bool) (Day, []string, error) {
	var failed []string
	d := Day{From: p.From, To: p.To.AddDays(-1), Now: c.Now, TimeZone: c.Location.String(),
		Mine: []Item{}, Unassigned: []Item{}, Overdue: []Item{}, Events: []Item{}, Notices: []Item{}}
	for _, provider := range providers {
		if (p.Only != nil && !slices.Contains(p.Only, provider.Tool)) || slices.Contains(p.Skip, provider.Tool) || !c.May(ctx, provider.Tool) {
			continue
		}
		var items []Item
		var err error
		if tolerant {
			// In a savepoint: a failed statement must not break the other sources.
			err = c.Nested(ctx, func(c *ops.Call) (err error) {
				items, err = provider.Items(ctx, c, p)
				return err
			})
		} else {
			items, err = provider.Items(ctx, c, p)
		}
		if errors.Is(err, ErrPartial) {
			d.Missing, failed, err = append(d.Missing, provider.Tool), append(failed, provider.Tool), nil
		}
		if err != nil {
			if !tolerant || ctx.Err() != nil {
				return d, failed, err
			}
			failed = append(failed, provider.Tool)
			continue
		}
		for _, it := range items {
			if it.Local == "" {
				it.Local = c.When(it.Date, it.At)
			}
			switch it.Section {
			case Mine:
				d.Mine = append(d.Mine, it)
			case Unassigned:
				d.Unassigned = append(d.Unassigned, it)
			case Overdue:
				d.Overdue = append(d.Overdue, it)
			case Others:
				if p.Everyone {
					d.Others = append(d.Others, it)
				}
			case Events:
				d.Events = append(d.Events, it)
			case Notices:
				d.Notices = append(d.Notices, it)
			case Meals:
				d.Meals = append(d.Meals, it)
			case Shopping:
				d.Shopping = append(d.Shopping, it)
			default:
				return d, failed, fmt.Errorf("agenda: unknown section %q", it.Section)
			}
		}
	}
	for _, list := range [][]Item{d.Mine, d.Unassigned, d.Overdue, d.Others, d.Events, d.Notices, d.Meals, d.Shopping} {
		slices.SortStableFunc(list, func(a, b Item) int {
			if n := a.Date.Compare(b.Date); n != 0 {
				return n
			}
			return cmp.Or(cmp.Compare(order(a), order(b)), cmp.Compare(a.Title, b.Title), cmp.Compare(a.ID, b.ID))
		})
	}
	return d, failed, nil
}

func order(i Item) int64 {
	if i.At == nil {
		return 0 // whole-day items first
	}
	return i.At.Unix()
}

// Text says the agenda in a few lines.
func (d Day) Text() string {
	var b strings.Builder
	part := func(name string, items []Item) {
		if len(items) == 0 {
			return
		}
		fmt.Fprintf(&b, "%s (%d): ", name, len(items))
		for i, it := range items {
			if i > 0 {
				b.WriteString("; ")
			}
			b.WriteString(it.Local + " " + it.Title)
			if len(it.People) > 0 {
				b.WriteString(" [" + strings.Join(it.People, ", ") + "]")
			}
		}
		b.WriteString(".\n")
	}
	part(i18n.T("Moje"), d.Mine)
	part(i18n.T("Společné bez řešitele"), d.Unassigned)
	part(i18n.T("Po termínu"), d.Overdue)
	part(i18n.T("Ostatní"), d.Others)
	part(i18n.T("Události"), d.Events)
	part(i18n.T("Blíží se"), d.Notices)
	part(i18n.T("Jídlo"), d.Meals)
	part(i18n.T("Nákup"), d.Shopping)
	if len(d.Missing) > 0 {
		b.WriteString(i18n.T("Výpis není úplný: záznamů je příliš mnoho, nebo u něčeho chybí údaje.\n"))
	}
	if b.Len() == 0 {
		return i18n.T("Nic nečeká.")
	}
	return strings.TrimRight(b.String(), "\n")
}

type getIn struct {
	Date     string `json:"date,omitempty" desc:"První den, RRRR-MM-DD. Bez něj dnešek v časové zóně domácnosti."`
	Days     int    `json:"days,omitempty" desc:"Počet dní, výchozí 1, na týden 7." min:"1" max:"62"`
	Everyone bool   `json:"everyone,omitempty" desc:"Přidat i úkoly přidělené ostatním, které vidím."`
}

// Ops of the agenda. It is always there and shows the modules that are on.
func Ops() []ops.Op {
	return []ops.Op{ops.Define(ops.Meta{Name: "agenda_get", Title: i18n.T("Co mě čeká"), Route: "GET /v1/agenda", Kind: ops.Read, Profiles: ops.AllUse,
		Description: i18n.T("Jediný dotaz na „co mě dnes čeká“, „co máme tento týden“. Vrací odděleně moje povinnosti, společné úkoly bez řešitele, resty po termínu, události, blížící se termíny, naplánované jídlo a seznamy s něčím k nakoupení. Počty nesčítej. Nevolej vedle toho todo_list ani event_list.")},
		func(ctx context.Context, c *ops.Call, in getIn) (Day, error) {
			from := recur.DateOf(c.Now, c.Location)
			if in.Date != "" {
				var err error
				if from, err = recur.ParseDate(in.Date); err != nil {
					return Day{}, domain.ErrInvalid.WithMessage(i18n.T("Datum napište jako RRRR-MM-DD."))
				}
			}
			p := NewPeriod(c, from, max(in.Days, 1))
			p.Everyone = in.Everyone || c.ID.Principal.SharedDevice()
			return Get(ctx, c, p)
		})}
}

// URLOf is the page of a record.
func URLOf(kind, id string) string { return core.KindOf(kind).URL + id }
