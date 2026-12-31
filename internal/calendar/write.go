package calendar

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"
	"familyhub/internal/recur"
	"familyhub/internal/todo"

	"github.com/jackc/pgx/v5"
)

const (
	scopeThis   = "this"
	scopeFuture = "future"
	scopeAll    = "all"

	maxDays    = 366
	maxMinutes = 31 * 24 * 60
)

// Repeat describes a repetition of an event.
type Repeat struct {
	Freq       string   `json:"freq" desc:"daily, weekly, monthly nebo yearly." enum:"daily,weekly,monthly,yearly"`
	Interval   int      `json:"interval,omitempty" desc:"Každý kolikátý den, týden, měsíc, rok; výchozí 1." min:"1" max:"1000"`
	Weekdays   []string `json:"weekdays,omitempty" desc:"Dny mo, tu, we, th, fr, sa, su; u měsíců i s pořadím (1mo, -1fr)." max:"14"`
	MonthDays  []int    `json:"month_days,omitempty" desc:"Dny v měsíci, -1 je poslední." max:"31"`
	Months     []int    `json:"months,omitempty" desc:"Měsíce 1–12." max:"12"`
	WeekParity string   `json:"week_parity,omitempty" desc:"Jen sudé (even) nebo liché (odd) týdny. Do jiných kalendářů se taková série nezapíše." enum:"even,odd"`
	Until      string   `json:"until,omitempty" desc:"Poslední den série RRRR-MM-DD."`
	Count      int      `json:"count,omitempty" desc:"Počet výskytů." min:"1" max:"10000"`
}

func (r Repeat) rule() (*recur.Rule, error) {
	out := recur.Rule{Freq: r.Freq, Interval: r.Interval, Weekdays: r.Weekdays, MonthDays: r.MonthDays, Months: r.Months,
		WeekParity: r.WeekParity, Count: r.Count}
	if r.Until != "" {
		d, err := recur.ParseDate(r.Until)
		if err != nil {
			return nil, invalid(i18n.T("Konec série napište jako RRRR-MM-DD."))
		}
		out.Until = &d
	}
	if err := out.Validate(); err != nil {
		return nil, invalid(domain.AsError(err).Message)
	}
	return &out, nil
}

func invalid(msg string) error { return domain.ErrInvalid.WithMessage(msg) }

var termHelp = i18n.T("Začátek a konec pište místním časem: RRRR-MM-DD je celý den, RRRR-MM-DDTHH:MM přesný čas.")

type term struct {
	day   recur.Date
	clock string
	at    time.Time // the moment given with its offset; zero for a local time
}

// parseTerm reads a start or end. A time alone keeps the day given in "day".
func parseTerm(s string, day recur.Date, loc *time.Location) (term, error) {
	s = strings.TrimSpace(s)
	if len(s) > 16 {
		at, err := time.Parse(time.RFC3339, s)
		if err != nil {
			return term{}, invalid(termHelp)
		}
		return term{recur.DateOf(at, loc), at.In(loc).Format("15:04"), at}, nil
	}
	d, clock, timed := strings.Cut(strings.Replace(s, " ", "T", 1), "T")
	if !timed && len(s) == 5 && strings.Contains(s, ":") && !day.IsZero() {
		d, clock, timed = day.String(), s, true
	}
	out := term{clock: clock}
	var err error
	if out.day, err = recur.ParseDate(d); err != nil {
		return term{}, invalid(termHelp)
	}
	if timed {
		if _, err := recur.LocalTime(out.day, clock, loc); err != nil {
			return term{}, invalid(termHelp)
		}
	}
	return out, nil
}

func zone(c *ops.Call, name string) (*time.Location, error) {
	if name == "" {
		return c.Location, nil
	}
	loc, err := time.LoadLocation(name)
	if err != nil || name == "Local" {
		return nil, invalid(i18n.T("Neznámá časová zóna. Použijte název jako Europe/Prague."))
	}
	return loc, nil
}

// setTerm changes start and end of s. Empty values keep what was; a new start
// without an end keeps the length.
func setTerm(c *ops.Call, s *Spec, start, end string) error {
	loc, err := zone(c, s.TZ)
	if err != nil {
		return err
	}
	s.TZ = loc.String()
	fresh := s.Date.IsZero()
	allDay, days, mins := s.AllDay, max(s.Days, 1), s.Minutes
	if start != "" {
		t, err := parseTerm(start, s.Date, loc)
		if err != nil {
			return err
		}
		if fresh || (t.clock == "") != allDay {
			days, mins = 1, 60
		}
		allDay, s.Date, s.Time, s.Later = t.clock == "", t.day, t.clock, false
		if !t.at.IsZero() {
			s.SetStart(t.at, loc)
		}
	}
	if s.Date.IsZero() {
		return invalid(i18n.T("Chybí začátek události."))
	}
	if end != "" {
		t, err := parseTerm(end, s.Date, loc)
		if err != nil {
			return err
		}
		if (t.clock == "") != allDay {
			return invalid(i18n.T("Začátek i konec musí být oba celý den, nebo oba s časem."))
		}
		if allDay {
			days = 0
			for d := s.Date; !d.After(t.day) && days <= maxDays; d = d.AddDays(1) {
				days++
			}
			if days == 0 {
				return invalid(i18n.T("Konec je před začátkem."))
			}
		} else {
			from, _ := instant(s.Date, s.Time, s.Later, loc)
			to := t.at
			if to.IsZero() {
				to, _ = recur.LocalTime(t.day, t.clock, loc)
				// A time read twice may mean the second one, after the start.
				if second, ok := recur.SecondReading(t.day, t.clock, loc); ok && to.Before(from) {
					to = second
				}
			}
			if to.Before(from) {
				return invalid(i18n.T("Konec je před začátkem."))
			}
			mins = int(to.Sub(from) / time.Minute)
		}
	}
	s.AllDay = allDay
	if allDay {
		s.Days, s.Minutes = days, 0
	} else {
		s.Days, s.Minutes = 1, mins
	}
	if s.Days > maxDays || s.Minutes > maxMinutes {
		return invalid(i18n.T("Událost je příliš dlouhá."))
	}
	return nil
}

// save writes the module's row of a new or changed event.
func save(ctx context.Context, c *ops.Call, id string, x row) error {
	from, to := x.span()
	var until *string
	if to != nil {
		s := to.String()
		until = &s
	}
	status := Active
	if x.Cancelled {
		status = Cancelled
	}
	remind, ex, rd, who := x.remind, x.ExDates, x.RDates, x.people
	if remind == nil {
		remind = []int{}
	}
	if ex == nil {
		ex = []string{}
	}
	if rd == nil {
		rd = []string{}
	}
	if who == nil {
		who = []string{}
	}
	if _, err := c.Tx.Exec(ctx, `INSERT INTO events(object_id,calendar_id,status,all_day,start_date,start_time,tz,days,minutes,rule,start_counts,exdates,rdates,
			span_from,span_to,place,note,uid,master_id,occurrence,todo_id,pickup_id,remind_before,prepare,locked,start_later,own_quiet,copied_from,default_id)
		VALUES($1,$2,$3,$4,$5::text::date,$6,$7,$8,$9,$10,$11,$12,$13,$14::text::date,$15::text::date,$16,$17,$18,nullif($19,'')::uuid,$20,
			nullif($21,'')::uuid,nullif($22,'')::uuid,$23,$24,$25,$26,$27,nullif($28,'')::uuid,nullif($29,'')::uuid)
		ON CONFLICT (object_id) DO UPDATE SET status=excluded.status, all_day=excluded.all_day, start_date=excluded.start_date,
			start_time=excluded.start_time, tz=excluded.tz, days=excluded.days, minutes=excluded.minutes, rule=excluded.rule,
			start_counts=excluded.start_counts, exdates=excluded.exdates, rdates=excluded.rdates, span_from=excluded.span_from,
			span_to=excluded.span_to, place=excluded.place, note=excluded.note, pickup_id=excluded.pickup_id,
			remind_before=excluded.remind_before, prepare=excluded.prepare, locked=excluded.locked, uid=excluded.uid,
			start_later=excluded.start_later, own_quiet=excluded.own_quiet, copied_from=excluded.copied_from, default_id=excluded.default_id`,
		id, x.calendarID, status, x.AllDay, x.Date.String(), x.Time, x.TZ, max(x.Days, 1), x.Minutes, x.Rule, x.StartCounts, ex, rd,
		from.String(), until, x.Place, x.Note, x.uid, x.masterID, x.key, x.todoID, x.pickupID, remind, x.prepare, x.locked, x.Later && x.Rule == nil && !x.AllDay,
		x.ownQuiet, x.source, x.defaultID); err != nil {
		return err
	}
	if _, err := c.Tx.Exec(ctx, `DELETE FROM event_people WHERE event_id=$1`, id); err != nil {
		return err
	}
	_, err := c.Tx.Exec(ctx, `INSERT INTO event_people(event_id,principal_id,position)
		SELECT $1, p.id, p.n FROM unnest($2::uuid[]) WITH ORDINALITY AS p(id,n)`, id, who)
	return err
}

func body(x row) string { return x.Place + "\n" + x.Note }

// insert makes a new event record.
func insert(ctx context.Context, c *ops.Call, x row, quiet bool) (string, error) {
	o, err := core.Insert(ctx, c, core.New{Kind: KindEvent, Container: x.calendarID, Title: x.Title, Body: body(x), Quiet: quiet})
	if err != nil {
		return "", err
	}
	x.Title = o.Title
	if x.uid == "" {
		x.uid = o.ID + "@familyhub"
	}
	if err := save(ctx, c, o.ID, x); err != nil {
		return "", err
	}
	return o.ID, nil
}

// change writes a changed event and its common record.
func change(ctx context.Context, c *ops.Call, o *core.Object, x row, quiet *bool, action string, detail map[string]any) error {
	var was Spec
	var day string
	var once bool
	if err := c.Tx.QueryRow(ctx, `SELECT all_day, start_date::text, start_time, rule IS NULL AND cardinality(rdates)=0
		FROM events WHERE object_id=$1`, o.ID).Scan(&was.AllDay, &day, &was.Time, &once); err != nil {
		return err
	}
	var err error
	if was.Date, err = recur.ParseDate(day); err != nil {
		return err
	}
	if err := save(ctx, c, o.ID, x); err != nil {
		return err
	}
	// Moved to another time it is the same occurrence, under another name.
	if once && x.Rule == nil && len(x.RDates) == 0 && was.Key() != x.Key() {
		if err := rename(ctx, c, o.ID, was.Key(), x.Spec); err != nil {
			return err
		}
	}
	b := body(x)
	return core.Update(ctx, c, o, core.Change{Title: &x.Title, Quiet: quiet, Body: &b}, action, detail)
}

// CreateIn are the parameters of a new event.
type CreateIn struct {
	Title        string   `json:"title,omitempty" desc:"Název, krátce. Jen u todo_id ho lze vynechat (převezme se z úkolu)." max:"300"`
	Calendar     string   `json:"calendar,omitempty" desc:"ID kalendáře z calendar_list. Bez něj se použije výchozí kalendář prostoru space."`
	CalendarOf   string   `json:"calendar_of,omitempty" desc:"Bez calendar: do kalendáře tohoto člověka („do Evina kalendáře“; jméno, me = můj). Když ho nemá nebo jich má víc bez výchozího, zápis se odmítne." max:"100"`
	Space        string   `json:"space,omitempty" desc:"Bez calendar: komu má být vidět (slug z whoami). Bez obojího je soukromá."`
	Start        string   `json:"start,omitempty" desc:"Začátek místním časem: RRRR-MM-DD = celodenní, RRRR-MM-DDTHH:MM = přesný čas." max:"40"`
	End          string   `json:"end,omitempty" desc:"Konec; u celodenní poslední den. Bez něj hodina, resp. jeden den." max:"40"`
	TimeZone     string   `json:"time_zone,omitempty" desc:"IANA zóna, jen když se liší od domácnosti." max:"60"`
	Place        string   `json:"place,omitempty" desc:"Místo." max:"300"`
	Note         string   `json:"note,omitempty" desc:"Poznámka." max:"4000"`
	People       []string `json:"people,omitempty" desc:"Koho se událost týká (jména lidí s přístupem do prostoru, me = já). Jediný člověk s vlastním připojeným kalendářem: bez calendar se zapíše do něj." max:"20"`
	Pickup       string   `json:"pickup,omitempty" desc:"Kdo vyzvedává." max:"100"`
	RemindBefore []int    `json:"remind_before,omitempty" desc:"Upozornit tolik minut před začátkem. Jen u přesného času, bez uvedení se neupozorňuje." max:"10"`
	Prepare      bool     `json:"prepare,omitempty" desc:"Den předem založit úkol na přípravu."`
	Repeat       *Repeat  `json:"repeat,omitempty" desc:"Opakování."`
	TodoID       string   `json:"todo_id,omitempty" desc:"„Zablokuj mi čas“ na úkol: ID úkolu. Vznikne nejvýš jedna propojená událost; smazání události úkol nesplní ani nesmaže."`
	ShownDue     *string  `json:"shown_due,omitempty" desc:"Jen pro formuláře s todo_id: termín úkolu, jak byl do start předvyplněný (RFC 3339 s offsetem, u celého dne RRRR-MM-DD). Start shodný s termínem úkolu se převezme z úkolu; když se úkol mezitím posunul a start zůstal předvyplněný, zápis se odmítne." max:"40"`
	Quiet        bool     `json:"quiet,omitempty" desc:"Citlivé: nikdy na sdíleném panelu ani hlasem."`
}

// within tells whether everybody who sees the space also sees the other one.
func within(ctx context.Context, c *ops.Call, space, other string) (ok bool, err error) {
	err = c.Tx.QueryRow(ctx, `SELECT NOT EXISTS(SELECT principal_id FROM memberships WHERE space_id=$1 AND revoked_at IS NULL
		EXCEPT SELECT principal_id FROM memberships WHERE space_id=$2 AND revoked_at IS NULL)`, space, other).Scan(&ok)
	return ok, err
}

// Create makes an event.
func Create(ctx context.Context, c *ops.Call, in CreateIn) (Event, error) {
	// Set when the event takes something over from its task, from this space.
	copiedFrom := ""
	x := row{Spec: Spec{Title: in.Title, Place: strings.TrimSpace(in.Place), Note: in.Note, TZ: in.TimeZone}, prepare: in.Prepare, todoID: in.TodoID}
	if in.TodoID != "" {
		if !c.May(ctx, "todo_get") {
			return Event{}, domain.ErrNotFound
		}
		t, err := todo.Get(ctx, c, in.TodoID)
		if err != nil {
			return Event{}, err
		}
		if t.Status != todo.Open {
			return Event{}, domain.ErrStateConflict.WithMessage(i18n.T("Úkol už není otevřený."))
		}
		if in.Repeat != nil {
			return Event{}, invalid(i18n.T("Zablokovaný čas na úkol se neopakuje."))
		}
		// One at a time: the second of two requests waits and then sees the first.
		if _, err := c.Tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('calendar.block.'||$1::text,0))`, t.ID); err != nil {
			return Event{}, err
		}
		var have string
		if err := c.Tx.QueryRow(ctx, `SELECT coalesce((SELECT e.object_id::text FROM events e JOIN objects o ON o.id=e.object_id
			WHERE e.todo_id=$1 AND e.status='active' AND e.master_id IS NULL AND o.deleted_at IS NULL),'')`, t.ID).Scan(&have); err != nil {
			return Event{}, err
		}
		if have != "" {
			// The id belongs only to those who can see that event.
			msg := i18n.T("Na tento úkol už čas zablokovaný je.")
			if _, err := Get(ctx, c, have); err == nil {
				msg += i18n.T(" Přesuňte tu událost (event_update, id ") + have + ")."
			} else if domain.AsError(err).Code != domain.ErrNotFound.Code {
				return Event{}, err
			}
			return Event{}, domain.ErrStateConflict.WithMessage(msg)
		}
		// The term of the task: its moment with the offset, or its day.
		due := ""
		switch {
		case t.DueAt != nil:
			due = t.DueAt.Format(time.RFC3339)
		case t.DueDate != nil:
			due = t.DueDate.String()
		}
		// Here and not in the form, which would read the task a moment earlier:
		// the term compared is the one taken over.
		if in.ShownDue != nil {
			// Read as the term itself will be, in any form it may be written.
			wall := func(x term) string { return OccurrenceKey(x.day, x.clock) }
			local := due
			if t.DueAt != nil {
				local = wall(term{day: recur.DateOf(*t.DueAt, c.Location), clock: t.DueAt.In(c.Location).Format("15:04")})
			}
			// With an offset a term says which of two equal wall clock times it
			// is, when the clocks go back.
			isDue := func(x term) bool {
				if !x.at.IsZero() {
					return t.DueAt != nil && x.at.Equal(*t.DueAt)
				}
				return wall(x) == local
			}
			// In the zone it will be written in: the same clock elsewhere is
			// another moment.
			loc, err := zone(c, x.TZ)
			if err != nil {
				return Event{}, err
			}
			start, err1 := parseTerm(in.Start, recur.Date{}, loc)
			if err1 == nil && start.at.IsZero() && start.clock != "" && loc.String() != c.Location.String() {
				start.at, err1 = recur.LocalTime(start.day, start.clock, loc)
				start.day, start.clock = recur.DateOf(start.at, c.Location), start.at.In(c.Location).Format("15:04")
			}
			shown, err2 := parseTerm(*in.ShownDue, recur.Date{}, c.Location)
			asShown := err1 == nil && err2 == nil && wall(start) == wall(shown) &&
				(start.at.IsZero() || shown.at.IsZero() || start.at.Equal(shown.at))
			switch {
			case asShown && !isDue(shown):
				return Event{}, domain.ErrStateConflict.WithMessage(i18n.T("Termín úkolu se mezitím změnil. Otevřete formulář z úkolu znovu."))
			case err1 == nil && isDue(start):
				in.Start = ""
			}
		}
		if x.Title == "" || in.Start == "" && due != "" {
			copiedFrom, x.source = t.SpaceID, t.ID
			in.Quiet = in.Quiet || t.Quiet
		}
		if x.Title == "" {
			x.Title = t.Title
		}
		if in.Calendar == "" && in.Space == "" {
			in.Space = t.Space
		}
		if in.Start == "" {
			in.Start = due
		}
	}
	if err := setTerm(c, &x.Spec, in.Start, in.End); err != nil {
		return Event{}, err
	}
	var cal Calendar
	var err error
	if in.Calendar != "" {
		cal, err = GetCalendar(ctx, c, in.Calendar)
	} else {
		cal, err = chosenCalendar(ctx, c, in)
	}
	if err != nil {
		return Event{}, err
	}
	if cal.ReadOnly {
		return Event{}, domain.ErrForbidden.WithMessage(i18n.T("Tento kalendář se jen čte z jiné služby. Zapište událost do jiného."))
	}
	if copiedFrom != "" {
		ok, err := within(ctx, c, cal.SpaceID, copiedFrom)
		if err != nil {
			return Event{}, err
		}
		if !ok {
			return Event{}, invalid(i18n.T("Kalendář vidí víc lidí než úkol, proto z něj nic nepřevezmu. Zadejte title a start sami, nebo zapište do užšího prostoru."))
		}
	}
	x.calendarID = cal.ID
	if in.Repeat != nil {
		if x.Rule, err = in.Repeat.rule(); err != nil {
			return Event{}, err
		}
		if err := anchor(&x.Spec, c.Location); err != nil {
			return Event{}, err
		}
	}
	if err := people(ctx, c, cal.SpaceID, &x, &in.People, &in.Pickup); err != nil {
		return Event{}, err
	}
	if err := setReminders(&x, in.RemindBefore); err != nil {
		return Event{}, err
	}
	id, err := insert(ctx, c, x, in.Quiet)
	if err != nil {
		return Event{}, err
	}
	if in.TodoID != "" {
		if err := core.Link(ctx, c, id, in.TodoID, "blocks"); err != nil {
			return Event{}, err
		}
	}
	if err := refresh(ctx, c, id); err != nil {
		return Event{}, err
	}
	if err := sendSoon(ctx, c, cal.ID); err != nil {
		return Event{}, err
	}
	return Get(ctx, c, id)
}

// anchor moves the start of a series to its first real occurrence.
func anchor(s *Spec, household *time.Location) error {
	if s.Rule == nil {
		return nil
	}
	first, ok, err := s.Series().Next(s.Date.In(household).Add(-48 * time.Hour))
	if err != nil {
		return err
	}
	if !ok {
		return invalid(i18n.T("Opakování nemá žádný výskyt. Zkontrolujte dny a konec série."))
	}
	s.Date = first.Date
	return nil
}

func setReminders(x *row, list []int) error {
	for _, m := range list {
		if m < 0 || m > 60*24*60 {
			return invalid(i18n.T("Předstih upozornění je 0 až 86400 minut (60 dní)."))
		}
	}
	x.remind = slices.Clone(list)
	slices.Sort(x.remind)
	x.remind = slices.Compact(x.remind)
	if len(x.remind) > 0 && x.AllDay {
		return invalid(i18n.T("Upozornění v minutách potřebuje událost s přesným časem. U celodenní použijte přípravu den předem (prepare)."))
	}
	return nil
}

// people resolves the names among those who can read the calendar.
func people(ctx context.Context, c *ops.Call, spaceID string, x *row, names *[]string, pickup *string) error {
	if names != nil {
		x.people = nil
		for _, n := range *names {
			p, err := core.FindReader(ctx, c, spaceID, n)
			if err != nil {
				return err
			}
			if !slices.Contains(x.people, p.ID) {
				x.people = append(x.people, p.ID)
			}
		}
	}
	if pickup != nil {
		x.pickupID = ""
		if *pickup != "" {
			p, err := core.FindReader(ctx, c, spaceID, *pickup)
			if err != nil {
				return err
			}
			x.pickupID = p.ID
		}
	}
	return nil
}

// UpdateIn changes an event. Only what is given changes.
type UpdateIn struct {
	ID           string    `json:"id" desc:"ID události."`
	Version      int       `json:"version" desc:"Verze, kterou jsi viděl." min:"1"`
	Scope        string    `json:"scope,omitempty" desc:"U série: this = jen výskyt occurrence, future = ten a další, all = celá série. Pro future a all pošlete id a verzi série (series_id), ne upraveného výskytu." enum:"this,future,all"`
	Occurrence   string    `json:"occurrence,omitempty" desc:"Klíč výskytu z event_list (pole occurrence), nutný pro this a future."`
	Title        *string   `json:"title,omitempty" desc:"Nový název." max:"300"`
	Start        string    `json:"start,omitempty" desc:"Nový začátek; bez end se délka zachová. Samotné HH:MM změní jen čas." max:"40"`
	End          string    `json:"end,omitempty" desc:"Nový konec." max:"40"`
	Place        *string   `json:"place,omitempty" desc:"Místo." max:"300"`
	Note         *string   `json:"note,omitempty" desc:"Poznámka." max:"4000"`
	People       *[]string `json:"people,omitempty" desc:"Koho se týká, [] = nikoho." max:"20"`
	Pickup       *string   `json:"pickup,omitempty" desc:"Kdo vyzvedává, prázdné = nikdo." max:"100"`
	RemindBefore *[]int    `json:"remind_before,omitempty" desc:"Upozornění v minutách předem, [] = žádné." max:"10"`
	Prepare      *bool     `json:"prepare,omitempty" desc:"Den předem založit úkol na přípravu."`
	Repeat       *Repeat   `json:"repeat,omitempty" desc:"Nové opakování, jen se scope future nebo all."`
	Quiet        *bool     `json:"quiet,omitempty" desc:"Citlivé: nikdy na panelu ani hlasem."`
	MoveTask     bool      `json:"move_task,omitempty" desc:"U zablokovaného času posunout s událostí i termín úkolu. Bez toho se úkol nemění."`
	// source is the task the new term is taken over from. It has to be in place
	// before anything is made from the changed event.
	source string
}

// target is the record a change or cancellation really applies to.
type target struct {
	o     core.Object
	ev    Event
	scope string
	key   string
}

// resolve locks the event and settles what "this", "future" and "all" mean.
func resolve(ctx context.Context, c *ops.Call, id, scope, key string, version int) (target, error) {
	t := target{scope: scope, key: key}
	// The series first, then its changed occurrence, whichever was asked for.
	seen, err := Get(ctx, c, id)
	if err != nil {
		return t, err
	}
	if seen.SeriesID != "" {
		if _, err := core.LockSystem(ctx, c, seen.SeriesID); err != nil {
			return t, err
		}
	}
	if t.o, err = core.LockWritable(ctx, c, KindEvent, id, version); err != nil {
		return t, err
	}
	if t.ev, err = Get(ctx, c, id); err != nil {
		return t, err
	}
	if t.ev.SeriesID != seen.SeriesID {
		return t, domain.ErrVersionConflict // the series was split meanwhile
	}
	if t.ev.Locked {
		return t, domain.ErrForbidden.WithMessage(i18n.T("Tato událost přišla z jiného kalendáře, který se jen čte. Změňte ji tam."))
	}
	if t.ev.SeriesID != "" && (scope == scopeFuture || scope == scopeAll) {
		// The version seen was that of the occurrence and says nothing about
		// the series: it must not be written over on the strength of it.
		if version > 0 {
			return t, domain.ErrVersionConflict.WithMessage(i18n.T("Celou sérii nebo „tento a další“ měňte přes sérii: načtěte ji (event_get s id ") +
				t.ev.SeriesID + i18n.T(") a pošlete její id a verzi."))
		}
		// A changed occurrence stands for its series from here on.
		t.key = t.ev.row.key
		if t.o, err = core.LockWritable(ctx, c, KindEvent, t.ev.SeriesID, 0); err != nil {
			return t, err
		}
		if t.ev, err = Get(ctx, c, t.o.ID); err != nil {
			return t, err
		}
	}
	if t.ev.Status == Cancelled {
		return t, domain.ErrStateConflict.WithMessage(i18n.T("Zrušená událost se nemění."))
	}
	switch {
	case t.ev.row.Rule == nil && len(t.ev.row.RDates) == 0:
		t.scope = ""
	case t.scope == "" && key != "":
		t.scope = scopeThis
	case t.scope == "":
		return t, invalid(i18n.T("Událost se opakuje: uveďte scope (this, future, all) a u this a future i occurrence."))
	}
	if t.scope == scopeThis || t.scope == scopeFuture {
		if t.key == "" {
			return t, invalid(i18n.T("Uveďte occurrence: klíč výskytu z event_list."))
		}
		if _, ok := t.ev.row.At(t.key, c.Location); !ok {
			return t, domain.ErrNotFound.WithMessage(i18n.T("Série takový výskyt nemá."))
		}
		if t.scope == scopeFuture && t.key == t.ev.row.Key() {
			t.scope = scopeAll
		}
	}
	return t, nil
}

// overrides are the records of changed occurrences of a series, by their key.
func overrides(ctx context.Context, c *ops.Call, masterID string) (map[string]string, error) {
	rows, err := c.Tx.Query(ctx, `SELECT e.occurrence, e.object_id::text FROM events e JOIN objects o ON o.id=e.object_id
		WHERE e.master_id=$1 AND o.deleted_at IS NULL`, masterID)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	var key, id string
	_, err = pgx.ForEachRow(rows, []any{&key, &id}, func() error { out[key] = id; return nil })
	return out, err
}

// drop takes a changed occurrence out of its series. It stays as a cancelled
// event of its own, so that its history and attachments are not lost.
func drop(ctx context.Context, c *ops.Call, id string) error {
	o, err := core.LockSystem(ctx, c, id)
	if err != nil {
		return err
	}
	// What was kept for the occurrence goes back to the series, under the name
	// the occurrence has there.
	if err := passBack(ctx, c, id); err != nil {
		return err
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE events SET status='cancelled', was_master=master_id, was_occurrence=occurrence,
		master_id=NULL, occurrence='' WHERE object_id=$1`, id); err != nil {
		return err
	}
	if err := core.Update(ctx, c, &o, core.Change{}, "cancelled", map[string]any{"by": "series"}); err != nil {
		return err
	}
	return refreshGone(ctx, c, id)
}

func dropAll(ctx context.Context, c *ops.Call, masterID, fromKey string) error {
	have, err := overrides(ctx, c, masterID)
	if err != nil {
		return err
	}
	for key, id := range have {
		if key >= fromKey {
			if err := drop(ctx, c, id); err != nil {
				return err
			}
		}
	}
	return nil
}

// fit carries the exceptions of a series over to its new shape in x: those
// from "from" on whose original key the new rule still has. Changed occurrences
// that stay are not touched; the rest is dropped and returned.
func fit(ctx context.Context, c *ops.Call, x *row, seriesID, from string, exdates, rdates []string) ([]Dropped, error) {
	var gone []Dropped
	lost := func(d Dropped) {
		day, clock, _ := strings.Cut(d.Occurrence, "T")
		if parsed, err := recur.ParseDate(day); err == nil {
			d.When = strings.TrimSpace(c.When(parsed, nil) + " " + clock)
		}
		gone = append(gone, d)
	}
	x.ExDates, x.RDates = nil, nil
	for _, k := range rdates {
		// An extra date stands by itself; it only has to be of the same sort.
		if strings.Contains(k, "T") != x.AllDay {
			x.RDates = append(x.RDates, k)
		} else {
			lost(Dropped{Occurrence: k})
		}
	}
	for _, k := range exdates {
		if x.has(k, c.Location) {
			x.ExDates = append(x.ExDates, k)
		} else {
			lost(Dropped{Occurrence: k, Cancelled: true})
		}
	}
	have, err := overrides(ctx, c, seriesID)
	if err != nil {
		return nil, err
	}
	for key, id := range have {
		if key < from || x.has(key, c.Location) {
			continue
		}
		ev, err := Get(ctx, c, id)
		if err != nil && domain.AsError(err).Code != domain.ErrNotFound.Code {
			return nil, err
		}
		d := Dropped{Occurrence: key, ID: ev.ID, Title: ev.Title}
		if err := drop(ctx, c, id); err != nil {
			return nil, err
		}
		lost(d)
	}
	slices.SortFunc(gone, func(a, b Dropped) int { return strings.Compare(a.Occurrence, b.Occurrence) })
	return gone, nil
}

// quieten applies the new sensitivity of a series to its changed occurrences:
// each is sensitive when the series is or when it was marked itself.
func quieten(ctx context.Context, c *ops.Call, seriesID string, quiet bool) error {
	have, err := overrides(ctx, c, seriesID)
	if err != nil {
		return err
	}
	for _, id := range have {
		o, err := core.LockSystem(ctx, c, id)
		if err != nil {
			return err
		}
		want := quiet
		if !want {
			if err := c.Tx.QueryRow(ctx, `SELECT own_quiet FROM events WHERE object_id=$1`, id).Scan(&want); err != nil {
				return err
			}
		}
		if o.Quiet == want {
			continue
		}
		if err := core.Update(ctx, c, &o, core.Change{Quiet: &want}, "updated", nil); err != nil {
			return err
		}
		if err := refresh(ctx, c, id); err != nil {
			return err
		}
	}
	return nil
}

// apply puts the given changes into x.
func (in UpdateIn) apply(ctx context.Context, c *ops.Call, spaceID string, x *row) error {
	if in.Title != nil {
		x.Title = *in.Title
	}
	if in.Place != nil {
		x.Place = strings.TrimSpace(*in.Place)
	}
	if in.Note != nil {
		x.Note = *in.Note
	}
	if in.Prepare != nil {
		x.prepare = *in.Prepare
	}
	if in.source != "" {
		x.source = in.source
	}
	if err := setTerm(c, &x.Spec, in.Start, in.End); err != nil {
		return err
	}
	if err := people(ctx, c, spaceID, x, in.People, in.Pickup); err != nil {
		return err
	}
	// What is set stays, also while a whole day has no moment for it.
	if in.RemindBefore == nil {
		return nil
	}
	return setReminders(x, *in.RemindBefore)
}

// Update changes an event: one occurrence, a series from here on, or all of it.
// The hint says what happened to a task whose time the event blocks.
func Update(ctx context.Context, c *ops.Call, in UpdateIn) (Event, string, error) {
	if in.MoveTask && c.May(ctx, "todo_update") {
		if err := lockTask(ctx, c, in.ID); err != nil {
			return Event{}, "", err
		}
	}
	t, err := resolve(ctx, c, in.ID, in.Scope, in.Occurrence, in.Version)
	if err != nil {
		return Event{}, "", err
	}
	if in.Repeat != nil && (t.scope == scopeThis || t.ev.SeriesID != "") {
		return Event{}, "", invalid(i18n.T("Opakování se mění pro celou sérii (scope all) nebo od výskytu (scope future)."))
	}
	if in.Repeat != nil && t.ev.row.todoID != "" {
		return Event{}, "", invalid(i18n.T("Zablokovaný čas na úkol se neopakuje."))
	}
	before := t.ev
	id := t.o.ID
	var dropped []Dropped
	switch t.scope {
	case scopeThis:
		have, err := overrides(ctx, c, id)
		if err != nil {
			return Event{}, "", err
		}
		if other := have[t.key]; other != "" {
			return Event{}, "", ownRecord(other)
		}
		id, err = in.override(ctx, c, t)
		if err != nil {
			return Event{}, "", err
		}
	case scopeFuture:
		if id, dropped, err = in.split(ctx, c, t); err != nil {
			return Event{}, "", err
		}
	default:
		x := t.ev.row
		oldKey, oldRule := x.Key(), x.Rule
		exdates, rdates := x.ExDates, x.RDates
		if t.ev.SeriesID != "" && in.Quiet != nil {
			x.ownQuiet = *in.Quiet
		}
		if t.ev.row.seriesQuiet {
			// An occurrence of a sensitive series cannot be less so.
			yes := true
			in.Quiet = &yes
		}
		if err := in.apply(ctx, c, t.o.SpaceID, &x); err != nil {
			return Event{}, "", err
		}
		if in.Repeat != nil {
			if x.Rule, err = in.Repeat.rule(); err != nil {
				return Event{}, "", err
			}
		}
		if in.Start != "" || in.Repeat != nil {
			// Cancelled days must not move the start of the new shape.
			x.ExDates, x.RDates = nil, nil
			if err := anchor(&x.Spec, c.Location); err != nil {
				return Event{}, "", err
			}
		}
		if x.Key() != oldKey || x.Rule != oldRule {
			x.StartCounts = false
			if dropped, err = fit(ctx, c, &x, id, "", exdates, rdates); err != nil {
				return Event{}, "", err
			}
		} else {
			x.ExDates, x.RDates = exdates, rdates
		}
		detail := map[string]any{}
		if in.Start != "" || in.End != "" {
			detail["start_from"], detail["start_to"] = oldKey, x.Key()
		}
		was := t.o.Quiet
		if err := change(ctx, c, &t.o, x, in.Quiet, "updated", detail); err != nil {
			return Event{}, "", err
		}
		if t.o.Quiet != was {
			if err := quieten(ctx, c, id, t.o.Quiet); err != nil {
				return Event{}, "", err
			}
		}
		if err := refresh(ctx, c, id); err != nil {
			return Event{}, "", err
		}
	}
	if err := sendSoon(ctx, c, before.CalendarID); err != nil {
		return Event{}, "", err
	}
	ev, err := Get(ctx, c, id)
	if err != nil {
		return ev, "", err
	}
	ev.Dropped = dropped
	hint := ""
	// Asked for, the task follows also when the event moved before.
	if before.TodoID != "" && (ev.Start != before.Start || in.MoveTask) && c.May(ctx, "todo_get") {
		if hint, err = moveTask(ctx, c, before.TodoID, ev, in.MoveTask); err != nil {
			return ev, "", err
		}
	}
	return ev, hint, nil
}

// single is one occurrence of a series as an event of its own.
func single(c *ops.Call, s Spec, key string) (Spec, error) {
	o, _ := s.At(key, c.Location)
	loc, err := zone(c, s.TZ)
	if err != nil {
		return s, err
	}
	s.Rule, s.RDates, s.ExDates, s.StartCounts = nil, nil, nil, false
	if s.AllDay {
		s.Date = o.Date
	} else {
		s.SetStart(o.Start, loc)
	}
	return s, nil
}

// ownRecord refuses a write meant for an occurrence through its series when the
// occurrence has a record of its own: who writes has not seen that record.
func ownRecord(id string) error {
	return domain.ErrVersionConflict.WithMessage(i18n.T("Tento výskyt už má vlastní záznam: načtěte ho (event_get s id ") +
		id + i18n.T(") a pošlete jeho id a verzi."))
}

// override gives one occurrence its own record with the changes.
func (in UpdateIn) override(ctx context.Context, c *ops.Call, t target) (string, error) {
	x := t.ev.row
	var err error
	if x.Spec, err = single(c, x.Spec, t.key); err != nil {
		return "", err
	}
	x.masterID, x.key, x.todoID = t.o.ID, t.key, ""
	x.defaultID = t.ev.byDefault()
	if err := in.apply(ctx, c, t.o.SpaceID, &x); err != nil {
		return "", err
	}
	// Never less sensitive than the series; its own mark is kept apart.
	x.ownQuiet = in.Quiet != nil && *in.Quiet
	quiet := t.o.Quiet || x.ownQuiet
	id, err := insert(ctx, c, x, quiet)
	if err != nil {
		return "", err
	}
	// The series changed too: it no longer has this occurrence.
	if err := core.Update(ctx, c, &t.o, core.Change{}, "occurrence.changed", map[string]any{"occurrence": t.key}); err != nil {
		return "", err
	}
	if err := passOn(ctx, c, t.o.ID, t.key, id, x.Spec.Key()); err != nil {
		return "", err
	}
	if err := refresh(ctx, c, id); err != nil {
		return "", err
	}
	return id, refresh(ctx, c, t.o.ID)
}

// split ends the series before the occurrence and starts a changed one there.
func (in UpdateIn) split(ctx context.Context, c *ops.Call, t target) (string, []Dropped, error) {
	x := t.ev.row
	past, next, err := x.Series().SplitAt(t.key)
	if err != nil {
		return "", nil, err
	}
	rest := x
	// The time blocked for a task stays with the first part; a series made
	// over there may hold one.
	rest.uid, rest.todoID = "", ""
	rest.defaultID = t.ev.byDefault()
	rest.Date, rest.Time, rest.Rule, rest.ExDates, rest.RDates, rest.StartCounts = next.Start, next.Time, next.Rule, next.ExDates, next.RDates, next.StartCounts
	moved := in.Start != "" || in.Repeat != nil
	if err := in.apply(ctx, c, t.o.SpaceID, &rest); err != nil {
		return "", nil, err
	}
	if in.Repeat != nil {
		if rest.Rule, err = in.Repeat.rule(); err != nil {
			return "", nil, err
		}
	}
	if moved {
		rest.ExDates, rest.RDates, rest.StartCounts = nil, nil, false
		if err := anchor(&rest.Spec, c.Location); err != nil {
			return "", nil, err
		}
	}
	quiet := t.o.Quiet
	if in.Quiet != nil {
		quiet = *in.Quiet
	}
	var dropped []Dropped
	if moved {
		if dropped, err = fit(ctx, c, &rest, t.o.ID, t.key, next.ExDates, next.RDates); err != nil {
			return "", nil, err
		}
	}
	id, err := insert(ctx, c, rest, quiet)
	if err != nil {
		return "", nil, err
	}
	// What is left from here on belongs to the new series.
	if _, err := c.Tx.Exec(ctx, `UPDATE events e SET master_id=$2, uid=m.uid FROM events m WHERE e.master_id=$1 AND e.occurrence>=$3 AND m.object_id=$2`,
		t.o.ID, id, t.key); err != nil {
		return "", nil, err
	}
	// So does all that was kept for those occurrences.
	if err := passOnFrom(ctx, c, t.o.ID, t.key, id); err != nil {
		return "", nil, err
	}
	if quiet != t.o.Quiet {
		if err := quieten(ctx, c, id, quiet); err != nil {
			return "", nil, err
		}
	}
	x.Date, x.Time, x.Rule, x.ExDates, x.RDates, x.StartCounts = past.Start, past.Time, past.Rule, past.ExDates, past.RDates, past.StartCounts
	if err := change(ctx, c, &t.o, x, nil, "series.split", map[string]any{"from": t.key, "next": id}); err != nil {
		return "", nil, err
	}
	if err := refresh(ctx, c, t.o.ID); err != nil {
		return "", nil, err
	}
	return id, dropped, refresh(ctx, c, id)
}

// lockTask holds the task whose time the event blocks before the event itself:
// everywhere the task first, the same order as a change of the task.
func lockTask(ctx context.Context, c *ops.Call, eventID string) error {
	ev, err := Get(ctx, c, eventID)
	if err != nil || ev.TodoID == "" {
		return err
	}
	t, err := todo.Get(ctx, c, ev.TodoID)
	if err != nil {
		if domain.AsError(err).Code == domain.ErrNotFound.Code {
			return nil
		}
		return err
	}
	for _, id := range []string{t.SeriesID, t.ID} {
		if id == "" {
			continue
		}
		if _, err := core.LockSystem(ctx, c, id); err != nil && domain.AsError(err).Code != domain.ErrNotFound.Code {
			return err
		}
	}
	return nil
}

// moveTask moves the term of the task whose time the event blocks, or says
// that it stayed.
func moveTask(ctx context.Context, c *ops.Call, todoID string, ev Event, move bool) (string, error) {
	t, err := todo.Get(ctx, c, todoID)
	if err != nil {
		if domain.AsError(err).Code == domain.ErrNotFound.Code {
			return "", nil
		}
		return "", err
	}
	if t.Status != todo.Open {
		return "", nil
	}
	if ev.StartAt != nil && t.DueAt != nil && t.DueAt.Equal(*ev.StartAt) ||
		ev.StartAt == nil && t.DueAt == nil && t.DueDate != nil && t.DueDate.String() == ev.Start {
		return "", nil // the term is the event's already
	}
	if !c.May(ctx, "todo_update") {
		return fmt.Sprintf(i18n.T("Termín úkolu „%s“ zůstal (%s): tento účet úkoly upravovat nesmí."), t.Title, t.Due), nil
	}
	if !move {
		return fmt.Sprintf(i18n.T("Termín úkolu „%s“ zůstal (%s). Má se posunout také? Zavolejte znovu s move_task=true, nebo todo_update."), t.Title, t.Due), nil
	}
	due := ev.Start
	if ev.StartAt != nil {
		due = ev.StartAt.Format(time.RFC3339)
	}
	if _, err := todo.Update(ctx, c, todo.UpdateIn{ID: t.ID, Version: t.Version, Due: &due}); err != nil {
		return "", err
	}
	return i18n.T("Termín úkolu „") + t.Title + i18n.T("“ se posunul s událostí."), nil
}

// CancelIn cancels an event.
type CancelIn struct {
	ID         string `json:"id" desc:"ID události."`
	Version    int    `json:"version,omitempty" desc:"Verze, kterou jsi viděl. Nepovinné."`
	Scope      string `json:"scope,omitempty" desc:"U série: this = jen výskyt occurrence, future = ten a další, all = celá série. S version pošlete u future a all id série (series_id)." enum:"this,future,all"`
	Occurrence string `json:"occurrence,omitempty" desc:"Klíč výskytu z event_list."`
}

// Cancel cancels an event. A task linked to it stays as it is.
func Cancel(ctx context.Context, c *ops.Call, in CancelIn) (Event, error) {
	t, err := resolve(ctx, c, in.ID, in.Scope, in.Occurrence, in.Version)
	if err != nil {
		return Event{}, err
	}
	direct := t.ev.SeriesID != ""
	if direct {
		// Cancelling a changed occurrence takes the day out of its series.
		key := t.ev.row.key
		if t, err = resolve(ctx, c, t.ev.SeriesID, scopeAll, "", 0); err != nil {
			return Event{}, err
		}
		t.scope, t.key = scopeThis, key
	}
	x := t.ev.row
	switch t.scope {
	case scopeThis:
		have, err := overrides(ctx, c, t.o.ID)
		if err != nil {
			return Event{}, err
		}
		if other := have[t.key]; other != "" {
			if !direct && in.Version > 0 {
				return Event{}, ownRecord(other)
			}
			if err := drop(ctx, c, other); err != nil {
				return Event{}, err
			}
		}
		x.ExDates = append(slices.Clone(x.ExDates), t.key)
		if err := change(ctx, c, &t.o, x, nil, "occurrence.cancelled", map[string]any{"occurrence": t.key}); err != nil {
			return Event{}, err
		}
	case scopeFuture:
		past, _, err := x.Series().SplitAt(t.key)
		if err != nil {
			return Event{}, err
		}
		if err := dropAll(ctx, c, t.o.ID, t.key); err != nil {
			return Event{}, err
		}
		x.Date, x.Time, x.Rule, x.ExDates, x.RDates, x.StartCounts = past.Start, past.Time, past.Rule, past.ExDates, past.RDates, past.StartCounts
		if err := change(ctx, c, &t.o, x, nil, "series.ended", map[string]any{"from": t.key}); err != nil {
			return Event{}, err
		}
	default:
		x.Cancelled = true
		if err := dropAll(ctx, c, t.o.ID, ""); err != nil {
			return Event{}, err
		}
		if err := change(ctx, c, &t.o, x, nil, "cancelled", nil); err != nil {
			return Event{}, err
		}
	}
	if err := refresh(ctx, c, t.o.ID); err != nil {
		return Event{}, err
	}
	if err := sendSoon(ctx, c, t.ev.CalendarID); err != nil {
		return Event{}, err
	}
	ev, err := Get(ctx, c, t.o.ID)
	if err == nil && t.scope == scopeThis {
		if o, ok := t.ev.row.At(t.key, c.Location); ok {
			ev.show(c, o)
			ev.Occurrence, ev.Status = t.key, Cancelled
		}
	}
	return ev, err
}

// Conflict is another event of the same people at the same time.
type Conflict struct {
	ID         string   `json:"id"`
	Occurrence string   `json:"occurrence,omitempty"`
	Title      string   `json:"title"`
	When       string   `json:"when"`
	People     []string `json:"people"`
}

const (
	conflictDays = 62
	maxConflicts = 10
)

// who an event concerns: its people, the one who picks up and whose calendar it
// is in; a private event
// without names concerns its owner.
func (ev Event) who() []string {
	out := slices.Clone(ev.row.people)
	if ev.row.pickupID != "" {
		out = append(out, ev.row.pickupID)
	}
	if p := ev.row.calPersonID; p != "" && !slices.Contains(out, p) {
		out = append(out, p)
	}
	if len(out) == 0 && ev.SpaceKind == domain.SpacePrivate {
		out = append(out, ev.byDefault())
	}
	return out
}

// Conflicts finds overlapping events of the same people, among those the
// caller can see, and says whether it could look at all of them. It never
// refuses anything.
func Conflicts(ctx context.Context, c *ops.Call, ev Event) (out []Conflict, whole bool, err error) {
	who := ev.who()
	if ev.Status != Active || len(who) == 0 {
		return nil, true, nil
	}
	from := recur.DateOf(c.Now, c.Location)
	if ev.row.Date.After(from) {
		from = ev.row.Date
	}
	w := Window{from, from.AddDays(conflictDays), c.Location}
	mine, err := ev.row.Occurrences(w, ev.row.overridden)
	if err != nil || len(mine) == 0 {
		return nil, true, err
	}
	others, whole, err := Read(ctx, c, w, Filter{concerns: who})
	if err != nil {
		return nil, false, err
	}
	once := ev.row.Rule == nil && len(ev.row.RDates) == 0
	for _, other := range others {
		theirs := other.who()
		if !slices.ContainsFunc(who, func(p string) bool { return slices.Contains(theirs, p) }) {
			continue
		}
		start, end := other.interval(c.Location)
		// Only the very same occurrence is no collision.
		if slices.ContainsFunc(mine, func(m Occurrence) bool {
			same := other.ID == ev.ID && (once || other.Occurrence == m.Key)
			return !same && m.Start.Before(end) && start.Before(m.End)
		}) {
			if len(out) == maxConflicts {
				return out, false, nil // the first ones are enough to warn, but there are more
			}
			out = append(out, Conflict{other.ID, other.Occurrence, other.Title, other.When, other.Concerns()})
		}
	}
	return out, whole, nil
}

func (ev Event) interval(loc *time.Location) (time.Time, time.Time) {
	if ev.StartAt != nil {
		return *ev.StartAt, *ev.EndAt
	}
	from, _ := recur.ParseDate(ev.Start)
	to, _ := recur.ParseDate(ev.End)
	return from.In(loc), to.AddDays(1).In(loc)
}
