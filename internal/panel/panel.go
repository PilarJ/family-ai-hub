// Package panel answers the Home Assistant integration: one reading for the
// whole shared dashboard, made with the rights of the panel account, and what
// the owner publishes for such an account.
package panel

import (
	"context"
	"time"

	"familyhub/internal/album"
	"familyhub/internal/assets"
	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/lists"
	"familyhub/internal/ops"
	"familyhub/internal/recur"
	"familyhub/internal/subs"
	"familyhub/internal/todo"

	"github.com/jackc/pgx/v5"
)

const (
	maxTasks    = 200
	MaxTerms    = 1000 // occurrences the calendar of terms gets
	maxLists    = 20
	maxBought   = 20
	soonDays    = 30 // what the service and expiry numbers count
	listingDays = 90 // what the calendar of terms gets
)

// Summary is everything the dashboard shows in one snapshot. A part that is
// switched off or was not published is null, never an empty or zero one, so
// that the dashboard can say "not available" instead of "nothing".
type Summary struct {
	GeneratedAt time.Time `json:"generated_at"`
	TimeZone    string    `json:"time_zone"`
	Today       string    `json:"today"`
	Space       string    `json:"space"` // the family space, for writing
	Tasks       *Tasks    `json:"tasks"`
	Shopping    *Shopping `json:"shopping"`
	Service     *Service  `json:"service"`
	// Calendar and Energy say that their own operations may be asked.
	Calendar      bool `json:"calendar"`
	Energy        bool `json:"energy"`
	Payments30d   *int `json:"payments_30d"`
	MemoriesToday *int `json:"memories_today"`
}

// Tasks are the published open tasks. Today and Overdue are never summed.
type Tasks struct {
	Today   int        `json:"today"`
	Overdue int        `json:"overdue"`
	NextDue *time.Time `json:"next_due"`
	CanAdd  bool       `json:"can_add"` // only with the whole module published
	Items   []Task     `json:"items"`
	More    bool       `json:"more"`
	// Terms are all open tasks with a term, every occurrence of a series, for a
	// calendar; Items shows of a series only the next. TermsUntil, when set, is
	// the first day that is not all there.
	Terms      []Task `json:"terms"`
	TermsUntil string `json:"terms_until,omitempty"`
}

// Task is an open task without its note.
type Task struct {
	ID       string     `json:"id"`
	Version  int        `json:"version"`
	Title    string     `json:"title"`
	DueDate  string     `json:"due_date,omitempty"`
	DueAt    *time.Time `json:"due_at,omitempty"`
	Everyone bool       `json:"everyone,omitempty"` // each does it alone; a panel cannot tick it
}

// Shopping has the lists and what is on them.
type Shopping struct {
	Open int `json:"open"`
	// AddTo is the list new items go to. Empty = nothing to add to: a panel
	// cannot make the first list, a person does.
	AddTo string     `json:"add_to,omitempty"`
	Lists []ShopList `json:"lists"`
	Items []ShopItem `json:"items"` // open ones and the lately bought, to take back
}

type ShopList struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Open int    `json:"open"`
}

type ShopItem struct {
	ID      string `json:"id"`
	Version int    `json:"version"`
	Summary string `json:"summary"`
	ListID  string `json:"list_id"`
	State   string `json:"state"` // open or bought
}

// Service has the coming maintenance and expirations; the two numbers are apart.
type Service struct {
	Due30      int        `json:"due_30d"`
	Expiring30 int        `json:"expiries_30d"`
	Items      []Upcoming `json:"items"`
}

type Upcoming struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Date  string `json:"date"`
	// TaskID is the open task of the same term, when the caller sees it.
	TaskID string `json:"task_id,omitempty"`
}

func summary(ctx context.Context, c *ops.Call, _ struct{}) (Summary, error) {
	today := recur.DateOf(c.Now, c.Location)
	out := Summary{GeneratedAt: c.Now, TimeZone: c.Location.String(), Today: today.String()}
	for _, a := range c.ID.Access {
		if a.Space.Kind == domain.SpaceFamily {
			out.Space = a.Space.Slug
		}
	}
	// whole: the module is published as such; false = only single records of it.
	whole := map[string]bool{}
	rows, err := c.Tx.Query(ctx, `SELECT module, bool_or(object_id IS NULL) FROM publications WHERE principal_id=$1 GROUP BY module`, c.ID.Principal.ID)
	if err != nil {
		return out, err
	}
	var module string
	var all bool
	if _, err := pgx.ForEachRow(rows, []any{&module, &all}, func() error { whole[module] = all; return nil }); err != nil {
		return out, err
	}
	shown := func(module, tool string) bool {
		_, published := whole[module]
		return published && c.May(ctx, tool)
	}
	if shown(domain.ModTodo, "todo_list") {
		if out.Tasks, err = tasks(ctx, c); err != nil {
			return out, err
		}
		out.Tasks.CanAdd = whole[domain.ModTodo] && c.May(ctx, "todo_create")
	}
	if shown(domain.ModLists, "list_list") {
		if out.Shopping, err = shopping(ctx, c); err != nil {
			return out, err
		}
	}
	if shown(domain.ModAssets, "asset_due") {
		if out.Service, err = service(ctx, c); err != nil {
			return out, err
		}
	}
	out.Calendar = shown(domain.ModCalendar, "event_list")
	out.Energy = shown(domain.ModEnergy, "energy_recommendation")
	if shown(domain.ModSubs, "sub_calendar") {
		k, err := subs.Payments(ctx, c, subs.CalendarIn{From: today.String(), To: today.AddDays(soonDays - 1).String()})
		if err != nil {
			return out, err
		}
		n := len(k.Payments)
		out.Payments30d = &n
	}
	if shown(domain.ModAlbum, "moments_on_this_day") {
		d, err := album.OnThisDay(ctx, c, album.OnThisDayIn{})
		if err != nil {
			return out, err
		}
		n := len(d.Items)
		out.MemoriesToday = &n
	}
	return out, nil
}

func tasks(ctx context.Context, c *ops.Call) (*Tasks, error) {
	n, err := todo.CountOpen(ctx, c)
	if err != nil {
		return nil, err
	}
	list, err := todo.Find(ctx, c, todo.ListIn{View: "open", Limit: maxTasks})
	if err != nil {
		return nil, err
	}
	terms, err := todo.Terms(ctx, c, MaxTerms+1)
	if err != nil {
		return nil, err
	}
	out := &Tasks{Today: n.Today, Overdue: n.Overdue, NextDue: n.Next, Items: []Task{}, More: list.More, Terms: []Task{}}
	for _, t := range list.Items {
		out.Items = append(out.Items, shown(t))
	}
	if len(terms) > MaxTerms {
		cut := terms[MaxTerms]
		if cut.DueAt != nil {
			out.TermsUntil = recur.DateOf(*cut.DueAt, c.Location).String()
		} else {
			out.TermsUntil = cut.DueDate.String()
		}
		terms = terms[:MaxTerms]
	}
	for _, t := range terms {
		out.Terms = append(out.Terms, shown(t))
	}
	return out, nil
}

// shown is a task as the panel gets it.
func shown(t todo.Todo) Task {
	item := Task{ID: t.ID, Version: t.Version, Title: t.Title, DueAt: t.DueAt, Everyone: t.Everyone}
	if t.DueDate != nil {
		item.DueDate = t.DueDate.String()
	}
	return item
}

func shopping(ctx context.Context, c *ops.Call) (*Shopping, error) {
	all, err := lists.All(ctx, c, false)
	if err != nil {
		return nil, err
	}
	out := &Shopping{Lists: []ShopList{}, Items: []ShopItem{}}
	for _, s := range all.Items[:min(len(all.Items), maxLists)] {
		// The default list comes first and is where new things go.
		if out.AddTo == "" && c.May(ctx, "list_item_add") {
			out.AddTo = s.ID
		}
		l, err := lists.Get(ctx, c, s.ID)
		if err != nil {
			return nil, err
		}
		out.Open += l.Open
		out.Lists = append(out.Lists, ShopList{ID: s.ID, Name: s.Title, Open: l.Open})
		bought := 0
		for _, i := range l.Items {
			if i.State == lists.Bought {
				if bought++; bought > maxBought {
					continue
				}
			}
			out.Items = append(out.Items, ShopItem{ID: i.ID, Version: i.Version, Summary: i.Summary, ListID: s.ID, State: i.State})
		}
	}
	return out, nil
}

func service(ctx context.Context, c *ops.Call) (*Service, error) {
	soon, err := assets.Upcoming(ctx, c, assets.DueIn{Days: soonDays})
	if err != nil {
		return nil, err
	}
	later, err := assets.Upcoming(ctx, c, assets.DueIn{Days: listingDays})
	if err != nil {
		return nil, err
	}
	out := &Service{Due30: soon.ServicesCount, Expiring30: soon.ExpiriesCount, Items: []Upcoming{}}
	for _, p := range later.Services {
		item := Upcoming{ID: p.ID, Title: p.TermTitle(), Date: p.Due}
		if p.TaskTells {
			item.TaskID = p.TodoID
		}
		out.Items = append(out.Items, item)
	}
	for _, e := range later.Expiries {
		out.Items = append(out.Items, Upcoming{ID: e.AssetID + ":" + e.Kind + ":" + e.Label, Title: e.Name() + " – " + e.Asset, Date: e.ValidTo.String()})
	}
	return out, nil
}

// Container is a single list or calendar of the family that can be published
// without the rest of its module.
type Container struct {
	ID, Module, Kind, Title string
}

// Containers lists what can be published one by one.
func Containers(ctx context.Context, c *ops.Call) ([]Container, error) {
	rows, err := c.Tx.Query(ctx, `SELECT o.id::text, o.module, o.kind, o.title FROM objects o JOIN spaces sp ON sp.id=o.space_id
		WHERE o.kind IN ('list','calendar') AND sp.kind='family' AND NOT o.quiet AND o.archived_at IS NULL AND `+core.Visible("o")+`
		ORDER BY o.module, o.title, o.id`, core.Args(c, nil))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Container])
}

// Published are the publications of a device: module -> ids of single records,
// with "" for the module as a whole.
func Published(ctx context.Context, c *ops.Call, deviceID string) (map[string]map[string]bool, error) {
	rows, err := c.Tx.Query(ctx, `SELECT module, coalesce(object_id::text,'') FROM publications WHERE principal_id=$1`, deviceID)
	if err != nil {
		return nil, err
	}
	out := map[string]map[string]bool{}
	var module, object string
	_, err = pgx.ForEachRow(rows, []any{&module, &object}, func() error {
		if out[module] == nil {
			out[module] = map[string]bool{}
		}
		out[module][object] = true
		return nil
	})
	return out, err
}

// Ops is the one reading of the panel. Only a panel account may call it, so the
// integration cannot be set up with the token of a person.
func Ops() []ops.Op {
	return []ops.Op{
		ops.Define(ops.Meta{Name: "panel_summary", Title: i18n.T("Souhrn pro nástěnku"), Route: "GET /v1/panel/summary", Kind: ops.Read,
			Profiles:    []domain.Profile{domain.ProfilePanel},
			Description: i18n.T("Jedno čtení pro integraci Home Assistantu: zveřejněné úkoly, nákup a servis s počty. Jen pro účet nástěnného panelu.")}, summary),
	}
}
