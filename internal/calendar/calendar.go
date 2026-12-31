// Package calendar has the calendars of the household and their events. An
// event has a start and an end; a task (package todo) has a completion.
package calendar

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

	"github.com/jackc/pgx/v5"
)

const (
	KindCalendar = "calendar"
	KindEvent    = "event"

	Active    = "active"
	Cancelled = "cancelled"
)

func init() {
	core.Register(
		core.Kind{Name: KindCalendar, Module: domain.ModCalendar, Label: i18n.T("Kalendář"), Table: "calendars", URL: "/calendar/calendars/", Tool: "calendar_list"},
		core.Kind{Name: KindEvent, Module: domain.ModCalendar, Label: i18n.T("Událost"), Table: "events", URL: "/events/", Tool: "event_get", See: seesEvent},
	)
}

// seesEvent applies the rule of query also to a search, the history and files.
// A record that has no event row yet is being made.
func seesEvent(ctx context.Context, c *ops.Call, id string) (shown bool, err error) {
	err = c.Tx.QueryRow(ctx, `SELECT NOT EXISTS(SELECT 1 FROM events e WHERE e.object_id=@id AND NOT `+copiedShown+`)`,
		copiedArgs(ctx, c, pgx.NamedArgs{"id": id})).Scan(&shown)
	return shown, err
}

// Calendar is a set of events in one space.
type Calendar struct {
	core.Object
	Note     string `json:"note,omitempty"`
	ReadOnly bool   `json:"read_only,omitempty"` // filled from outside, events cannot be changed here
	Archived bool   `json:"archived,omitempty"`  // hidden from the choice when writing
	// Connected is the kind of the service it is kept in step with (google,
	// caldav, ics); empty for a calendar only in the Hub.
	Connected string `json:"connected,omitempty"`
	Person    string `json:"person,omitempty"`  // whose it is; empty = common
	Default   bool   `json:"default,omitempty"` // new events of its space go here

	PersonID, PersonLogin string `json:"-"`
}

// Event is an event, or one occurrence of a series.
type Event struct {
	core.Object
	CalendarID string `json:"calendar_id"`
	Calendar   string `json:"calendar"`
	// CalendarPerson is whose calendar it is in: the event concerns them too,
	// without being among People.
	CalendarPerson string      `json:"calendar_person,omitempty"`
	Status         string      `json:"status"`
	AllDay         bool        `json:"all_day"`
	Start          string      `json:"start"` // local: 2026-12-31 or 2026-12-31T10:00
	End            string      `json:"end"`   // of whole days the last day
	StartAt        *time.Time  `json:"start_at,omitempty"`
	EndAt          *time.Time  `json:"end_at,omitempty"`
	When           string      `json:"when"` // as people say it
	TimeZone       string      `json:"time_zone"`
	Place          string      `json:"place,omitempty"`
	Note           string      `json:"note,omitempty"`
	Repeats        string      `json:"repeats,omitempty"`
	Rule           *recur.Rule `json:"rule,omitempty"`
	Occurrence     string      `json:"occurrence,omitempty"` // key of this occurrence of a series
	SeriesID       string      `json:"series_id,omitempty"`  // of a changed occurrence: its series
	People         []string    `json:"people"`
	Pickup         string      `json:"pickup,omitempty"`
	RemindBefore   []int       `json:"remind_before"`
	Prepare        bool        `json:"prepare,omitempty"`
	TodoID         string      `json:"todo_id,omitempty"`
	Locked         bool        `json:"locked,omitempty"` // can be changed only where it came from
	// Dropped are the exceptions of a series that its new shape no longer has,
	// only in the answer to the change that dropped them.
	Dropped []Dropped `json:"dropped_exceptions,omitempty"`

	row row
}

// sensitive: the event itself, its calendar or its series is marked so.
func (ev Event) sensitive() bool { return ev.Quiet || ev.row.calQuiet || ev.row.seriesQuiet }

// Dropped is one exception of a series that no longer applies.
type Dropped struct {
	Occurrence string `json:"occurrence"`          // its key in the old series
	Cancelled  bool   `json:"cancelled,omitempty"` // it was a cancelled occurrence
	ID         string `json:"id,omitempty"`        // of a changed one: kept as a cancelled event
	Title      string `json:"title,omitempty"`
	When       string `json:"when"`
}

// row is an event as stored.
type row struct {
	Spec
	calendarID, uid, masterID, key string
	todoID, pickupID               string
	people                         []string // principal ids
	remind                         []int
	prepare, locked, readOnly      bool
	overridden                     []string // occurrence keys of a series that have their own record
	calQuiet, seriesQuiet          bool     // sensitivity taken over from the calendar and the series
	ownQuiet                       bool     // of a changed occurrence: marked sensitive itself
	source                         string   // the task whose title or term the event took
	defaultID                      string   // told when nobody is named, when not the author
	calPersonID                    string   // whose calendar it is in
}

const eventColumns = core.Columns + `, e.calendar_id::text, cal.title, cl.read_only, e.status, e.all_day, e.start_date::text, e.start_time, e.start_later, e.tz, e.days, e.minutes,
	e.rule, e.start_counts, e.exdates, e.rdates, e.place, e.note, e.uid, coalesce(e.master_id::text,''), e.occurrence,
	coalesce(e.todo_id::text,''), coalesce(e.pickup_id::text,''), coalesce(pu.display_name,''), e.remind_before, e.prepare, e.locked,
	coalesce((SELECT array_agg(p.id::text ORDER BY ep.position) FROM event_people ep JOIN principals p ON p.id=ep.principal_id WHERE ep.event_id=e.object_id),'{}'),
	coalesce((SELECT array_agg(p.display_name ORDER BY ep.position) FROM event_people ep JOIN principals p ON p.id=ep.principal_id WHERE ep.event_id=e.object_id),'{}'),
	coalesce((SELECT array_agg(x.occurrence) FROM events x JOIN objects xo ON xo.id=x.object_id WHERE x.master_id=e.object_id AND xo.deleted_at IS NULL),'{}'),
	cal.quiet, coalesce((SELECT mo.quiet FROM objects mo WHERE mo.id=e.master_id), false), e.own_quiet, coalesce(e.copied_from::text,''),
	coalesce(e.default_id::text,''), coalesce(cl.person_id::text,''), coalesce(calp.display_name,'')`

const eventFrom = core.From + ` JOIN events e ON e.object_id=o.id JOIN calendars cl ON cl.object_id=e.calendar_id
	JOIN objects cal ON cal.id=e.calendar_id AND cal.deleted_at IS NULL LEFT JOIN principals pu ON pu.id=e.pickup_id
	LEFT JOIN principals calp ON calp.id=cl.person_id `

func scanEvent(c *ops.Call, r pgx.CollectableRow) (ev Event, err error) {
	var day string
	x := &ev.row
	if err = r.Scan(append(ev.Dest(), &ev.CalendarID, &ev.Calendar, &x.readOnly, &ev.Status, &x.AllDay, &day, &x.Time, &x.Later, &x.TZ, &x.Days, &x.Minutes,
		&x.Rule, &x.StartCounts, &x.ExDates, &x.RDates, &x.Place, &x.Note, &x.uid, &x.masterID, &x.key,
		&x.todoID, &x.pickupID, &ev.Pickup, &x.remind, &x.prepare, &x.locked, &x.people, &ev.People, &x.overridden, &x.calQuiet, &x.seriesQuiet,
		&x.ownQuiet, &x.source, &x.defaultID, &x.calPersonID, &ev.CalendarPerson)...); err != nil {
		return ev, err
	}
	ev.Object.Done(c.ID)
	if x.Date, err = recur.ParseDate(day); err != nil {
		return ev, err
	}
	x.calendarID, x.Title, x.Cancelled = ev.CalendarID, ev.Title, ev.Status == Cancelled
	ev.AllDay, ev.TimeZone, ev.Place, ev.Note, ev.Rule = x.AllDay, x.TZ, x.Place, x.Note, x.Rule
	ev.RemindBefore, ev.Prepare, ev.TodoID, ev.SeriesID, ev.Occurrence = x.remind, x.prepare, x.todoID, x.masterID, x.key
	ev.Locked = x.locked || x.readOnly
	if x.Rule != nil {
		ev.Repeats = x.Rule.Describe()
	}
	loc, err := time.LoadLocation(x.TZ)
	if err != nil {
		return ev, err
	}
	at := x.Date.In(loc)
	if x.Time != "" {
		if at, err = recur.LocalTime(x.Date, x.Time, loc); err != nil {
			return ev, err
		}
	}
	ev.show(c, x.occurrence(x.Key(), x.Date, at, loc, c.Location))
	return ev, nil
}

// show puts the term of one occurrence into the answer.
func (ev *Event) show(c *ops.Call, o Occurrence) {
	if o.AllDay {
		ev.Start, ev.End, ev.StartAt, ev.EndAt = o.Date.String(), o.Last.String(), nil, nil
		ev.When = c.When(o.Date, nil)
		if o.Last != o.Date {
			ev.When += " – " + c.When(o.Last, nil)
		}
		return
	}
	start, end := o.Start, o.End
	ev.StartAt, ev.EndAt = &start, &end
	ev.Start, ev.End = start.In(o.ownZone).Format("2006-01-02T15:04"), end.In(o.ownZone).Format("2006-01-02T15:04")
	ev.When = c.When(recur.Date{}, &start)
	if recur.DateOf(start, c.Location) == recur.DateOf(end, c.Location) {
		ev.When += "–" + end.In(c.Location).Format("15:04")
	} else {
		ev.When += " – " + c.When(recur.Date{}, &end)
	}
}

// day is the first local day of what is shown.
func (ev Event) day(loc *time.Location) recur.Date {
	if ev.StartAt != nil {
		return recur.DateOf(*ev.StartAt, loc)
	}
	d, _ := recur.ParseDate(ev.Start)
	return d
}

// A device, and what is put together to be said aloud, is not shown what an
// event copied from a task it does not see itself.
var copiedShown = `(NOT @device::boolean OR e.copied_from IS NULL OR @tasks::boolean
	AND EXISTS(SELECT 1 FROM objects src WHERE src.id=e.copied_from AND ` + core.Visible("src") + `))`

// copiedArgs are the parameters of copiedShown together with the query's own.
func copiedArgs(ctx context.Context, c *ops.Call, args pgx.NamedArgs) pgx.NamedArgs {
	args["device"] = c.ID != nil && (c.ID.Aloud || c.ID.Principal.SharedDevice())
	args["tasks"] = c.May(ctx, "todo_get")
	return core.Args(c, args)
}

// query is the only reader of events: visibility is in it, not in its callers.
func query(ctx context.Context, c *ops.Call, where, tail string, args pgx.NamedArgs) ([]Event, error) {
	rows, err := c.Tx.Query(ctx, `SELECT `+eventColumns+eventFrom+` WHERE `+core.Visible("o")+` AND `+copiedShown+` AND (`+where+`) `+tail, copiedArgs(ctx, c, args))
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Event, error) { return scanEvent(c, r) })
	if err != nil {
		return nil, err
	}
	return list, hideTasks(ctx, c, list)
}

// hideTasks leaves the link to a task only to those who may read the task.
func hideTasks(ctx context.Context, c *ops.Call, list []Event) error {
	var ids []string
	for _, ev := range list {
		if ev.TodoID != "" {
			ids = append(ids, ev.TodoID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	var seen []string
	if c.May(ctx, "todo_get") {
		rows, err := c.Tx.Query(ctx, `SELECT o.id::text FROM objects o WHERE o.id=ANY(@ids::uuid[]) AND `+core.Visible("o"),
			core.Args(c, pgx.NamedArgs{"ids": ids}))
		if err != nil {
			return err
		}
		if seen, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return err
		}
	}
	for i := range list {
		if !slices.Contains(seen, list[i].TodoID) {
			list[i].TodoID = ""
		}
	}
	return nil
}

// Get reads an event the caller can see.
func Get(ctx context.Context, c *ops.Call, id string) (Event, error) {
	if !core.ValidID(id) {
		return Event{}, domain.ErrNotFound
	}
	list, err := query(ctx, c, `o.id=@id`, ``, pgx.NamedArgs{"id": id})
	if err != nil {
		return Event{}, err
	}
	if len(list) == 0 {
		return Event{}, domain.ErrNotFound
	}
	return list[0], nil
}

// system reads an event for the Hub's own work, with nobody's rights.
func system(ctx context.Context, c *ops.Call, id string) (Event, error) {
	rows, err := c.Tx.Query(ctx, `SELECT `+eventColumns+eventFrom+` WHERE o.id=$1 AND o.deleted_at IS NULL`, id)
	if err != nil {
		return Event{}, err
	}
	ev, err := pgx.CollectExactlyOneRow(rows, func(r pgx.CollectableRow) (Event, error) { return scanEvent(c, r) })
	if errors.Is(err, pgx.ErrNoRows) {
		err = domain.ErrNotFound
	}
	return ev, err
}

// Filter narrows a list of occurrences.
type Filter struct {
	Calendar, Person, Query string // person is a principal id

	concerns []string // events of any of these principals, for the overlaps
}

// maxEvents bounds the records one range is computed from. A part is never
// passed off as the whole calendar. A variable for tests.
var maxEvents = 3000

// maxOccurrences bounds what one range is unfolded to: long events of daily
// series make hundreds each. A variable for tests.
var maxOccurrences = 10000

// Between lists the occurrences the caller can see in the window, by start.
// More of them than can be read is an error: this caller can ask for less.
func Between(ctx context.Context, c *ops.Call, w Window, f Filter) ([]Event, error) {
	list, whole, err := Read(ctx, c, w, f)
	if err == nil && !whole {
		return nil, invalid(i18n.T("V tomto období je příliš mnoho událostí. Zvolte kratší období nebo jeden kalendář."))
	}
	return list, err
}

// Read is Between for callers that cannot ask for less and must not fail: it
// says whether the list is whole. A list cut short has the earliest ones.
func Read(ctx context.Context, c *ops.Call, w Window, f Filter) (out []Event, whole bool, err error) {
	all := shelf{size: maxOccurrences}
	whole, err = unfold(ctx, c, w, f, func(_ Occurrence, at place, event func() *Event) {
		if all.takes(at) {
			all.put(at, event())
		}
	})
	if err != nil {
		return nil, false, err
	}
	return all.events(), whole && !all.cut, nil
}

// Days is Read by day: under every day of the window the events that reach into
// it, at most perDay of them, so that a full day hides nothing of a later one.
func Days(ctx context.Context, c *ops.Call, w Window, f Filter, perDay int) (map[recur.Date][]Event, bool, error) {
	var dates []recur.Date
	for d := w.From; d.Before(w.To); d = d.AddDays(1) {
		dates = append(dates, d)
	}
	shelves := make([]shelf, len(dates))
	whole, err := unfold(ctx, c, w, f, func(o Occurrence, at place, event func() *Event) {
		for i, d := range dates {
			if d.Before(o.Date) || d.After(o.Last) && d != o.Date {
				continue
			}
			shelves[i].size = perDay
			if shelves[i].takes(at) {
				shelves[i].put(at, event())
			}
		}
	})
	if err != nil {
		return nil, false, err
	}
	out := map[recur.Date][]Event{}
	for i, d := range dates {
		out[d] = shelves[i].events()
		whole = whole && !shelves[i].cut
	}
	return out, whole, nil
}

// place orders occurrences: by local day, whole days first, then by the moment
// whatever its zone.
type place struct {
	day    recur.Date
	moment int64
	title  string
}

func (a place) compare(b place) int {
	return cmp.Or(a.day.Compare(b.day), cmp.Compare(a.moment, b.moment), strings.Compare(a.title, b.title))
}

type shelved struct {
	at place
	ev *Event
}

// shelf keeps the first size events of however many are put on it; those of one
// place stay in the order they came.
type shelf struct {
	size int
	list []shelved
	last *place // nothing from here on gets onto the shelf
	cut  bool   // something did not
}

func (s *shelf) takes(at place) bool {
	if s.last != nil && at.compare(*s.last) >= 0 {
		s.cut = true
		return false
	}
	return true
}

func (s *shelf) put(at place, ev *Event) {
	s.list = append(s.list, shelved{at, ev})
	if len(s.list) >= 2*s.size {
		s.trim()
	}
}

func (s *shelf) trim() {
	slices.SortStableFunc(s.list, func(a, b shelved) int { return a.at.compare(b.at) })
	if len(s.list) > s.size {
		clear(s.list[s.size:])
		s.list, s.cut = s.list[:s.size], true
		s.last = &s.list[s.size-1].at
	}
}

func (s *shelf) events() (out []Event) {
	s.trim()
	for _, x := range s.list {
		out = append(out, *x.ev)
	}
	return out
}

// unfold reads the events of the window and hands over their occurrences one by
// one; event makes the whole record, only for those that are kept.
func unfold(ctx context.Context, c *ops.Call, w Window, f Filter, add func(Occurrence, place, func() *Event)) (whole bool, err error) {
	where := []string{`e.status='active' AND e.span_from < @to::text::date AND (e.span_to IS NULL OR e.span_to >= @from::text::date)`}
	args := pgx.NamedArgs{"from": w.From.String(), "to": w.To.AddDays(3).String(), "limit": maxEvents + 1}
	if f.Calendar != "" {
		if !core.ValidID(f.Calendar) {
			return false, domain.ErrNotFound
		}
		where, args["calendar"] = append(where, `e.calendar_id=@calendar`), f.Calendar
	}
	if f.Person != "" {
		where, args["who"] = append(where, `(e.pickup_id=@who OR EXISTS(SELECT 1 FROM event_people ep WHERE ep.event_id=e.object_id AND ep.principal_id=@who)
			OR cl.person_id=@who OR (sp.kind='private' AND o.author_id=@who))`), f.Person
	}
	if len(f.concerns) > 0 {
		where, args["concerns"] = append(where, `(e.pickup_id=ANY(@concerns::uuid[])
			OR EXISTS(SELECT 1 FROM event_people ep WHERE ep.event_id=e.object_id AND ep.principal_id=ANY(@concerns::uuid[]))
			OR cl.person_id=ANY(@concerns::uuid[]) OR (sp.kind='private' AND o.author_id=ANY(@concerns::uuid[])))`), f.concerns
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		where, args["q"] = append(where, `position(lower(@q) in lower(o.title||' '||e.place||' '||e.note))>0`), q
	}
	list, err := query(ctx, c, strings.Join(where, " AND "), `ORDER BY e.span_from, o.id LIMIT @limit`, args)
	if err != nil {
		return false, err
	}
	if whole = len(list) <= maxEvents; !whole {
		list = list[:maxEvents]
	}
	for _, ev := range list {
		occurrences, all, err := ev.row.unfold(w, ev.row.overridden)
		if err != nil {
			return false, fmt.Errorf("calendar: event %s: %w", ev.ID, err)
		}
		whole = whole && all
		for _, o := range occurrences {
			at := place{day: o.Date, title: ev.Title}
			if !o.AllDay {
				at.moment = o.Start.Unix()
			}
			var one *Event
			add(o, at, func() *Event {
				if one == nil {
					x := ev
					if ev.row.Rule != nil || len(ev.row.RDates) > 0 {
						x.Occurrence = o.Key
					}
					x.show(c, o)
					one = &x
				}
				return one
			})
		}
	}
	return whole, nil
}

// Concerns are the names of those the event is about: its people and whose
// calendar it is in.
func (ev Event) Concerns() []string {
	if ev.CalendarPerson == "" || slices.Contains(ev.People, ev.CalendarPerson) {
		return ev.People
	}
	return append(slices.Clone(ev.People), ev.CalendarPerson)
}

// Text is the sentence for a person.
func (ev Event) Text() string {
	s := fmt.Sprintf(i18n.T("Událost „%s“, %s"), ev.Title, ev.When)
	if ev.Status == Cancelled {
		s += i18n.T(", zrušena")
	}
	if who := ev.Concerns(); len(who) > 0 {
		s += i18n.T(". Pro: ") + strings.Join(who, ", ")
	}
	if ev.Pickup != "" {
		s += i18n.T(". Vyzvedává: ") + ev.Pickup
	}
	return s + fmt.Sprintf(i18n.T(". Kalendář %s, vidí: %s."), ev.Calendar, ev.Visibility)
}

// GetCalendar reads a calendar the caller can see.
func GetCalendar(ctx context.Context, c *ops.Call, id string) (Calendar, error) {
	if !core.ValidID(id) {
		return Calendar{}, domain.ErrNotFound
	}
	list, err := calendars(ctx, c, `o.id=@id`, pgx.NamedArgs{"id": id})
	if err != nil {
		return Calendar{}, err
	}
	if len(list) == 0 {
		return Calendar{}, domain.ErrNotFound
	}
	return list[0], nil
}

func calendars(ctx context.Context, c *ops.Call, where string, args pgx.NamedArgs) ([]Calendar, error) {
	rows, err := c.Tx.Query(ctx, `SELECT `+core.Columns+`, cl.note, cl.read_only, o.archived_at IS NOT NULL, coalesce(cl.person_id::text,''),
		coalesce(per.display_name,''), coalesce(per.name,''), coalesce(cl.default_for=o.space_id,false),
		coalesce((SELECT a.provider FROM cal_bindings b JOIN cal_accounts a ON a.id=b.account_id WHERE b.calendar_id=cl.object_id LIMIT 1),'')`+
		core.From+` JOIN calendars cl ON cl.object_id=o.id LEFT JOIN principals per ON per.id=cl.person_id
		WHERE `+core.Visible("o")+` AND (`+where+`) ORDER BY o.created_at, o.id`, core.Args(c, args))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (x Calendar, err error) {
		err = r.Scan(append(x.Dest(), &x.Note, &x.ReadOnly, &x.Archived, &x.PersonID, &x.Person, &x.PersonLogin, &x.Default, &x.Connected)...)
		x.Object.Done(c.ID)
		return x, err
	})
}

// Calendars the caller can see.
func Calendars(ctx context.Context, c *ops.Call) ([]Calendar, error) {
	return calendars(ctx, c, "true", nil)
}

// NewCalendar creates a calendar in a space the caller may write to.
func NewCalendar(ctx context.Context, c *ops.Call, name, space, note string, quiet bool) (Calendar, error) {
	o, err := core.Insert(ctx, c, core.New{Kind: KindCalendar, Space: space, Title: name, Body: note, Quiet: quiet})
	if err != nil {
		return Calendar{}, err
	}
	if _, err := c.Tx.Exec(ctx, `INSERT INTO calendars(object_id,note) VALUES($1,$2)`, o.ID, note); err != nil {
		return Calendar{}, err
	}
	return GetCalendar(ctx, c, o.ID)
}

// byDefault is who is told, and who prepares, when the event names nobody.
func (ev Event) byDefault() string {
	if ev.row.defaultID != "" {
		return ev.row.defaultID
	}
	return ev.AuthorID
}
