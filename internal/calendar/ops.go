package calendar

import (
	"context"
	"fmt"
	"strings"
	"time"

	"familyhub/internal/agenda"
	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/recur"
	"familyhub/internal/todo"

	"github.com/jackc/pgx/v5"
)

func init() {
	agenda.Register(agenda.Provider{Tool: "event_list", Items: agendaItems})
	todo.OnChange(todo.Hook{Moved: taskMoved, Stale: stale})
}

func agendaItems(ctx context.Context, c *ops.Call, p agenda.Period) ([]agenda.Item, error) {
	list, whole, err := Read(ctx, c, Window{p.From, p.To, c.Location}, Filter{})
	if err != nil {
		return nil, err
	}
	out := make([]agenda.Item, 0, len(list))
	for _, ev := range list {
		day := ev.day(c.Location)
		if day.Before(p.From) {
			day = p.From // it goes on from before
		}
		note := ev.Place
		if ev.Pickup != "" {
			note = strings.TrimSpace(note + i18n.T(" vyzvedává ") + ev.Pickup)
		}
		out = append(out, agenda.Item{ID: ev.ID, Kind: KindEvent, Space: ev.Space, Title: ev.Title, Date: day, At: ev.StartAt, End: ev.EndAt,
			Local: ev.When, People: ev.Concerns(), Note: note, Version: ev.Version, URL: core.KindOf(KindEvent).URL + ev.ID, Section: agenda.Events})
	}
	if !whole {
		return out, agenda.ErrPartial
	}
	return out, nil
}

// taskMoved follows a new term of a task: the blocked time moves with it only
// when asked to.
func taskMoved(ctx context.Context, c *ops.Call, t todo.Todo, move bool) (string, error) {
	if !c.May(ctx, "event_get") {
		return "", nil
	}
	list, err := query(ctx, c, `e.todo_id=@todo AND e.status='active' AND e.master_id IS NULL`, ``, pgx.NamedArgs{"todo": t.ID})
	if err != nil || len(list) == 0 {
		return "", err
	}
	ev := list[0]
	c.Source(ev.ID) // the hints tell of it, one of them without its ID
	if !c.May(ctx, "event_update") {
		return fmt.Sprintf(i18n.T("V kalendáři zůstal zablokovaný čas „%s“ (%s): tento účet události upravovat nesmí."), ev.Title, ev.When), nil
	}
	if !move || t.DueDate == nil || ev.Locked || !ev.Writable {
		return fmt.Sprintf(i18n.T("V kalendáři zůstal zablokovaný čas „%s“ (%s, id %s). Má se posunout také? Zopakujte změnu s move_event=true, nebo použijte event_update."),
			ev.Title, ev.When, ev.ID), nil
	}
	start := t.DueDate.String()
	if t.DueAt != nil {
		start = t.DueAt.Format(time.RFC3339)
	}
	// The event then says the term of its task, as when it took it at creation.
	moved, _, err := Update(ctx, c, UpdateIn{ID: ev.ID, Version: ev.Version, Start: start, source: t.ID})
	if err != nil {
		return "", err
	}
	return i18n.T("Zablokovaný čas v kalendáři se posunul na ") + moved.When + ".", nil
}

// Saved is the answer about one event.
type Saved struct {
	Event
	Reminder  notify.Planned `json:"reminder"`
	Conflicts []Conflict     `json:"conflicts,omitempty"`
	// ConflictsUnknown says that there were too many events to look at them all.
	ConflictsUnknown bool   `json:"conflicts_unknown,omitempty"`
	Hint             string `json:"hint,omitempty"`
	// Outgoing says what is still to be done in the connected calendar.
	Outgoing *Outgoing `json:"outgoing,omitempty"`
}

func (s Saved) Text() string {
	out := s.Event.Text()
	if len(s.Conflicts) > 0 {
		parts := make([]string, len(s.Conflicts))
		for i, x := range s.Conflicts {
			parts[i] = x.When + " " + x.Title
		}
		out += i18n.T(" Pozor, překrývá se: ") + strings.Join(parts, "; ") + "."
	}
	if len(s.Dropped) > 0 {
		parts := make([]string, len(s.Dropped))
		for i, x := range s.Dropped {
			switch {
			case x.Cancelled:
				parts[i] = x.When + i18n.T(" (zrušený výskyt)")
			case x.ID != "":
				parts[i] = x.When + " " + x.Title + i18n.T(" (změněný výskyt, uložen jako zrušený, id ") + x.ID + ")"
			default:
				parts[i] = x.When + i18n.T(" (termín navíc)")
			}
		}
		out += i18n.T(" Tyto výjimky v nové podobě série neplatí: ") + strings.Join(parts, "; ") + "."
	}
	if s.ConflictsUnknown {
		out += i18n.T(" Překryvy nejsou ověřené všechny, událostí je příliš mnoho.")
	}
	if s.Hint != "" {
		out += " " + s.Hint
	}
	if s.Outgoing != nil {
		out += " " + s.Outgoing.Note
	}
	if s.Reminder.Warning != "" {
		out += " " + s.Reminder.Warning
	}
	return out
}

func saved(ctx context.Context, c *ops.Call, ev Event, hint string, err error) (Saved, error) {
	if err != nil {
		return Saved{}, err
	}
	s := Saved{Event: ev, Hint: hint}
	if err := s.overlaps(ctx, c); err != nil {
		return s, err
	}
	if s.Outgoing, err = outgoing(ctx, c, ev); err != nil {
		return s, err
	}
	s.Reminder, err = notify.Status(ctx, c, ev.ID)
	return s, err
}

func (s *Saved) overlaps(ctx context.Context, c *ops.Call) error {
	found, whole, err := Conflicts(ctx, c, s.Event)
	s.Conflicts, s.ConflictsUnknown = found, !whole
	return err
}

// List of occurrences.
type List struct {
	Items []Event `json:"items"`
	More  bool    `json:"more"`
}

func (l List) Text() string {
	if len(l.Items) == 0 {
		return i18n.T("Žádné události.")
	}
	var b strings.Builder
	for _, ev := range l.Items {
		fmt.Fprintf(&b, "%s: %s", ev.When, ev.Title)
		if who := ev.Concerns(); len(who) > 0 {
			b.WriteString(" [" + strings.Join(who, ", ") + "]")
		}
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// ListIn narrows a list of events.
type ListIn struct {
	From     string `json:"from,omitempty" desc:"První den RRRR-MM-DD, bez něj dnešek."`
	Days     int    `json:"days,omitempty" desc:"Počet dní, výchozí 7." min:"1" max:"366"`
	Calendar string `json:"calendar,omitempty" desc:"Jen tento kalendář (ID)."`
	Person   string `json:"person,omitempty" desc:"Jen události tohoto člověka, me = moje." max:"100"`
	Query    string `json:"query,omitempty" desc:"Slova v názvu, místě nebo poznámce." max:"200"`
	Limit    int    `json:"limit,omitempty" desc:"Nejvyšší počet, výchozí 100." min:"1" max:"500"`
}

// Find lists occurrences in a period.
func Find(ctx context.Context, c *ops.Call, in ListIn) (List, error) {
	from := recur.DateOf(c.Now, c.Location)
	if in.From != "" {
		var err error
		if from, err = recur.ParseDate(in.From); err != nil {
			return List{}, invalid(i18n.T("Datum napište jako RRRR-MM-DD."))
		}
	}
	days, limit := in.Days, in.Limit
	if days == 0 {
		days = 7
	}
	if limit == 0 {
		limit = 100
	}
	f := Filter{Calendar: in.Calendar, Query: in.Query}
	switch in.Person {
	case "":
	case "me", "ja", "já":
		f.Person = c.ID.Principal.ID
	default:
		if err := c.Tx.QueryRow(ctx, `SELECT coalesce((SELECT id::text FROM principals WHERE name=lower($1) OR lower(display_name)=lower($1) LIMIT 1),
			'00000000-0000-0000-0000-000000000000')`, in.Person).Scan(&f.Person); err != nil {
			return List{}, err
		}
	}
	items, err := Between(ctx, c, Window{from, from.AddDays(days), c.Location}, f)
	if err != nil {
		return List{}, err
	}
	if items == nil {
		items = []Event{}
	}
	return List{Items: items[:min(len(items), limit)], More: len(items) > limit}, nil
}

type calendarList struct {
	Items []Calendar `json:"items"`
}

func (l calendarList) Text() string {
	if len(l.Items) == 0 {
		return i18n.T("Žádné kalendáře. První vznikne s první událostí.")
	}
	parts := make([]string, len(l.Items))
	for i, x := range l.Items {
		parts[i] = x.Title + " (" + x.Visibility + ")"
		if x.Person != "" {
			parts[i] += i18n.T(", čí je: ") + x.Person
		}
		if x.Connected != "" {
			parts[i] += i18n.T(", propojený: ") + x.Connected
		}
		if x.Default {
			parts[i] += i18n.T(", výchozí")
		}
		if x.ReadOnly {
			parts[i] += i18n.T(", jen ke čtení")
		}
	}
	return strings.Join(parts, "; ")
}

type calendarCreateIn struct {
	Name  string `json:"name" desc:"Název kalendáře." max:"300"`
	Space string `json:"space,omitempty" desc:"Kdo ho uvidí (slug z whoami), bez něj soukromý."`
	Note  string `json:"note,omitempty" desc:"Popis." max:"1000"`
	Quiet bool   `json:"quiet,omitempty" desc:"Citlivý: nikdy na panelu ani hlasem."`
}

type calendarUpdateIn struct {
	ID       string  `json:"id" desc:"ID kalendáře."`
	Version  int     `json:"version" desc:"Verze, kterou jsi viděl." min:"1"`
	Name     *string `json:"name,omitempty" desc:"Nový název." max:"300"`
	Note     *string `json:"note,omitempty" desc:"Popis." max:"1000"`
	Quiet    *bool   `json:"quiet,omitempty" desc:"Citlivý."`
	Archived *bool   `json:"archived,omitempty" desc:"Schovat z nabídky při zápisu."`
	Person   *string `json:"person,omitempty" desc:"Čí kalendář je: jméno člověka, který do něj vidí (me = můj), prázdné = společný." max:"100"`
	Default  *bool   `json:"default,omitempty" desc:"Výchozí pro nové události svého prostoru; dosavadní výchozí jím být přestane."`
}

func updateCalendar(ctx context.Context, c *ops.Call, in calendarUpdateIn) (Calendar, error) {
	if in.Default != nil {
		// Before the calendar itself, in the order of a new event.
		seen, err := GetCalendar(ctx, c, in.ID)
		if err != nil {
			return Calendar{}, err
		}
		if err := lockDefault(ctx, c, seen.SpaceID); err != nil {
			return Calendar{}, err
		}
	}
	if _, err := core.LockWritable(ctx, c, KindCalendar, in.ID, in.Version); err != nil {
		return Calendar{}, err
	}
	x, err := GetCalendar(ctx, c, in.ID)
	if err != nil {
		return x, err
	}
	if in.Note != nil {
		x.Note = *in.Note
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE calendars SET note=$2 WHERE object_id=$1`, x.ID, x.Note); err != nil {
		return x, err
	}
	if in.Person != nil {
		if err := SetPerson(ctx, c, x, *in.Person); err != nil {
			return x, err
		}
	}
	if in.Default != nil && *in.Default != x.Default {
		if err := SetDefault(ctx, c, x, *in.Default); err != nil {
			return x, err
		}
	}
	if err := core.Update(ctx, c, &x.Object, core.Change{Title: in.Name, Quiet: in.Quiet, Archived: in.Archived, Body: &x.Note}, "updated", nil); err != nil {
		return x, err
	}
	if in.Quiet != nil && *in.Quiet {
		if err := hushPrepared(ctx, c, x.ID); err != nil {
			return x, err
		}
	}
	return GetCalendar(ctx, c, x.ID)
}

type getIn struct {
	ID         string `json:"id" desc:"ID události."`
	Occurrence string `json:"occurrence,omitempty" desc:"Klíč výskytu série."`
}

// One reads an event, or one occurrence of it.
func One(ctx context.Context, c *ops.Call, id, occurrence string) (Saved, error) {
	ev, err := Get(ctx, c, id)
	if err != nil {
		return Saved{}, err
	}
	if occurrence != "" && ev.SeriesID == "" {
		// One with a record of its own is read as that record.
		have, err := overrides(ctx, c, ev.ID)
		if err != nil {
			return Saved{}, err
		}
		if own := have[occurrence]; own != "" {
			return One(ctx, c, own, "")
		}
		o, ok := ev.row.At(occurrence, c.Location)
		if !ok {
			return Saved{}, domain.ErrNotFound.WithMessage(i18n.T("Série takový výskyt nemá."))
		}
		ev.show(c, o)
		ev.Occurrence = occurrence
	}
	s := Saved{Event: ev}
	if s.Outgoing, err = outgoing(ctx, c, ev); err != nil {
		return s, err
	}
	s.Reminder, err = notify.Status(ctx, c, ev.ID)
	return s, err
}

// Ops of the module.
func Ops() []ops.Op {
	m := func(name, title, route string, kind ops.Kind, who []domain.Profile, desc string) ops.Meta {
		return ops.Meta{Name: name, Title: title, Route: route, Module: domain.ModCalendar, Kind: kind, Profiles: who, Description: desc}
	}
	return []ops.Op{
		ops.Define(m("calendar_list", i18n.T("Kalendáře"), "GET /v1/calendars", ops.Read, ops.AllUse,
			i18n.T("Kalendáře, které vidím, s ID pro event_create. Bývá jich víc: společné a jednotlivých lidí (person). connected = propojený s Googlem, iCloudem (caldav) nebo odběrem (ics), zápis se tam hned odešle; read_only = nejde do něj zapisovat; default = sem jdou nové události prostoru. Než zapíšeš „do Evina“ nebo „do školního“ kalendáře, vyber ho tady.")),
			func(ctx context.Context, c *ops.Call, _ struct{}) (calendarList, error) {
				list, err := Calendars(ctx, c)
				if list == nil {
					list = []Calendar{}
				}
				return calendarList{list}, err
			}),
		ops.Define(m("calendar_create", i18n.T("Nový kalendář"), "POST /v1/calendars", ops.Create, ops.Adults,
			i18n.T("Založí kalendář pro sebe nebo sdílený. Není potřeba před první událostí.")),
			func(ctx context.Context, c *ops.Call, in calendarCreateIn) (Calendar, error) {
				return NewCalendar(ctx, c, in.Name, in.Space, in.Note, in.Quiet)
			}),
		ops.Define(m("calendar_update", i18n.T("Upravit kalendář"), "PATCH /v1/calendars/{id}", ops.Change, ops.Adults,
			i18n.T("Název, popis, citlivost nebo schování kalendáře, čí je a jestli je výchozí.")), updateCalendar),
		ops.Define(m("event_list", i18n.T("Události"), "GET /v1/events", ops.Read, ops.AllUse,
			i18n.T("Události v období (každý výskyt série zvlášť). Událost má začátek a konec; úkol (todo_list) má splnění. Na „co mě dnes čeká“ použij agenda_get.")), Find),
		ops.Define(m("event_get", i18n.T("Detail události"), "GET /v1/events/{id}", ops.Read, ops.AllUse,
			i18n.T("Jedna událost podle ID, s verzí pro změnu a opakováním.")),
			func(ctx context.Context, c *ops.Call, in getIn) (Saved, error) {
				return One(ctx, c, in.ID, in.Occurrence)
			}),
		ops.Define(m("event_create", i18n.T("Nová událost"), "POST /v1/events", ops.Create, ops.People,
			i18n.T("Schůzka, kroužek, návštěva, akce se začátkem a koncem, také „zablokuj mi čas na úkol“ (todo_id). NEPOUŽÍVEJ na věc, která se má splnit (todo_create: úkol má stav hotovo, událost jen čas), hotový servis (service_log_create) ani práci pro AI (task_create). Domácnost mívá víc kalendářů: zmíní-li uživatel konkrétní, dej calendar (ID z calendar_list), u kalendáře člověka calendar_of; jinak stačí space a people. Řekni, do kterého kalendáře se zapsalo. Odpověď vrací i conflicts: překryvy stejných lidí; řekni je uživateli, zápis proběhl.")),
			func(ctx context.Context, c *ops.Call, in CreateIn) (Saved, error) {
				ev, err := Create(ctx, c, in)
				return saved(ctx, c, ev, "", err)
			}),
		ops.Define(m("event_update", i18n.T("Upravit událost"), "PATCH /v1/events/{id}", ops.Change, ops.People,
			i18n.T("Změna nebo přesun události. U série zvol scope a occurrence. U zablokovaného času na úkol se úkol nemění, pokud nedáš move_task=true.")),
			func(ctx context.Context, c *ops.Call, in UpdateIn) (Saved, error) {
				ev, hint, err := Update(ctx, c, in)
				return saved(ctx, c, ev, hint, err)
			}),
		ops.Define(m("event_cancel", i18n.T("Zrušit událost"), "POST /v1/events/{id}/cancel", ops.Change, ops.People,
			i18n.T("Událost se nekoná. U série scope this/future/all. Propojený úkol zůstane, nesplní se ani nesmaže.")),
			func(ctx context.Context, c *ops.Call, in CancelIn) (Saved, error) {
				ev, err := Cancel(ctx, c, in)
				if err != nil {
					return Saved{}, err
				}
				out, err := outgoing(ctx, c, ev)
				if err != nil {
					return Saved{}, err
				}
				r, err := notify.Status(ctx, c, ev.ID)
				return Saved{Event: ev, Reminder: r, Outgoing: out}, err
			}),
	}
}
