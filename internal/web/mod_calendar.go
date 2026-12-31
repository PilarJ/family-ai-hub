package web

import (
	"crypto/rand"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"familyhub/internal/agenda"
	"familyhub/internal/calendar"
	"familyhub/internal/calendar/calsync"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"
	"familyhub/internal/recur"
	"familyhub/internal/todo"
)

func init() {
	registerModule(webModule{
		Key: domain.ModCalendar, Href: "/calendar", Label: i18n.T("Kalendář"), Main: true, Tool: "event_list", Order: 20,
		Pages: []string{"calendar", "calendar_event", "calendar_new", "calendar_list", "calendar_detail",
			"calendar_connections", "calendar_account", "calendar_conflicts", "calendar_google"},
		Routes: func(u *UI, on func(string, handler)) {
			on("GET /calendar", u.calendarPage)
			on("GET /events/new", u.eventNew)
			on("POST /events", u.eventCreate)
			on("GET /events/{id}", u.eventPage)
			on("POST /events/{id}", u.eventSave)
			on("POST /events/{id}/cancel", u.eventCancel)
			on("GET /calendar/calendars/{$}", u.calendarList)
			on("POST /calendar/calendars/{$}", u.calendarCreate)
			on("GET /calendar/calendars/{id}", u.calendarDetail)
			on("POST /calendar/calendars/{id}", u.calendarSave)
			u.connectionRoutes(on)
		},
		Today: calendarToday,
	})
}

// now is the clock and zone the operations work with.
func (u *UI) familyNow() (time.Time, *time.Location) {
	env := u.cfg.Modules.Env
	return env.Now().In(env.Location), env.Location
}

func calendarToday(u *UI, r *http.Request, id *domain.Identity) (*todayCard, error) {
	list, err := ops.Run[calendar.List](r.Context(), u.cfg.Modules, id, "event_list", map[string]any{"days": 1, "limit": 8})
	card := &todayCard{Title: i18n.T("Dnes v kalendáři"), Href: "/calendar", Empty: i18n.T("Dnes žádné události.")}
	if errors.Is(err, domain.ErrInvalid) { // too many to read; the other cards go on
		card.Empty = i18n.T("Událostí je příliš mnoho, podívejte se do kalendáře.")
		return card, nil
	}
	if err != nil {
		return nil, err
	}
	if list.More {
		card.Note = i18n.T("Další dnešní události jsou v kalendáři.")
	}
	for _, ev := range list.Items {
		meta := i18n.T("celý den")
		if ev.StartAt != nil {
			_, loc := u.familyNow()
			meta = ev.StartAt.In(loc).Format("15:04") + "–" + ev.EndAt.In(loc).Format("15:04")
		}
		if ev.Pickup != "" {
			meta += i18n.T(", vyzvedává ") + ev.Pickup
		}
		card.Items = append(card.Items, todayItem{Text: ev.Title, Meta: meta, Href: eventPath(ev)})
	}
	return card, nil
}

func eventPath(ev calendar.Event) string {
	p := "/events/" + url.PathEscape(ev.ID)
	if ev.Occurrence != "" && ev.SeriesID == "" {
		p += "?occurrence=" + url.QueryEscape(ev.Occurrence)
	}
	return p
}

type calendarDay struct {
	Label  string
	Today  bool
	Events []calendarRow
}

type calendarRow struct {
	Time, Title, Meta, Href string
	at                      string // for sorting
}

type calendarView struct {
	Month            bool
	Partial          bool // there is more than could be read
	Title            string
	Prev, Next, Week string
	MonthLink        string
	Days             []calendarDay
	CanAdd           bool
	MayConnect       bool // may connect an account of their own
	Connected        bool // sees a calendar of another service
}

// maxDayEvents bounds the rows of the page: a long event makes one in every day
// it covers, so the number of events read does not. Fifty is far more than a
// household has in a day and keeps a month near 1 500 rows; a cap per day leaves
// no later day looking free. Tasks and terms are not counted.
const maxDayEvents = 50

var czechMonths = []string{i18n.T("leden"), i18n.T("únor"), i18n.T("březen"), i18n.T("duben"), i18n.T("květen"), i18n.T("červen"), i18n.T("červenec"), i18n.T("srpen"), i18n.T("září"), i18n.T("říjen"), i18n.T("listopad"), i18n.T("prosinec")}

func (u *UI) calendarPage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	now, loc := u.familyNow()
	today := recur.DateOf(now, loc)
	from, err := recur.ParseDate(r.URL.Query().Get("from"))
	if err != nil {
		from = today
	}
	month := r.URL.Query().Get("view") == "month"
	v := calendarView{Month: month, CanAdd: u.cfg.Modules.May(r.Context(), id, "event_create"), MayConnect: calsync.MayConnect(id)}
	var days int
	var prev, next recur.Date
	if month {
		from = recur.Date{Year: from.Year, Month: from.Month, Day: 1}
		next = recur.DateOf(time.Date(from.Year, from.Month+1, 1, 12, 0, 0, 0, loc), loc)
		prev = recur.DateOf(time.Date(from.Year, from.Month-1, 1, 12, 0, 0, 0, loc), loc)
		for d := from; d.Before(next); d = d.AddDays(1) {
			days++
		}
		v.Title = czechMonths[from.Month-1] + " " + strconv.Itoa(from.Year)
	} else {
		from = from.AddDays(-((int(from.In(loc).Weekday()) + 6) % 7))
		days, prev, next = 7, from.AddDays(-7), from.AddDays(7)
		v.Title = i18n.T("Týden od ") + from.In(loc).Format(i18n.T("2. 1. 2006"))
	}
	kind := "week"
	if month {
		kind = "month"
	}
	link := func(k string, d recur.Date) string { return "/calendar?view=" + k + "&from=" + d.String() }
	v.Prev, v.Next, v.Week, v.MonthLink = link(kind, prev), link(kind, next), link("week", from), link("month", from)
	var events map[recur.Date][]calendar.Event
	whole := true
	if v.MayConnect {
		list, err := u.calendars(r, id)
		if err != nil {
			u.fail(w, r, id, err)
			return
		}
		v.Connected = anyConnected(list)
	}
	err = u.cfg.Modules.Within(r.Context(), id, "event_list", "", ops.Read, func(c *ops.Call) (err error) {
		events, whole, err = calendar.Days(r.Context(), c, calendar.Window{From: from, To: from.AddDays(days), Loc: loc}, calendar.Filter{}, maxDayEvents)
		return err
	})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	others, complete, err := u.calendarOthers(r, id, from, days)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	v.Partial = !whole || !complete
	weekdays := []string{i18n.T("neděle"), i18n.T("pondělí"), i18n.T("úterý"), i18n.T("středa"), i18n.T("čtvrtek"), i18n.T("pátek"), i18n.T("sobota")}
	for i := 0; i < days; i++ {
		d := from.AddDays(i)
		day := calendarDay{Today: d == today, Label: weekdays[d.In(loc).Weekday()] + " " + d.In(loc).Format(i18n.T("2. 1."))}
		for _, ev := range events[d] {
			row := calendarRow{Time: i18n.T("celý den"), Title: ev.Title, Href: eventPath(ev)}
			if ev.StartAt != nil {
				row.Time = ev.StartAt.In(loc).Format("15:04") + "–" + ev.EndAt.In(loc).Format("15:04")
			}
			meta := []string{}
			if who := ev.Concerns(); len(who) > 0 {
				meta = append(meta, strings.Join(who, ", "))
			}
			if ev.Pickup != "" {
				meta = append(meta, i18n.T("vyzvedává ")+ev.Pickup)
			}
			if ev.Place != "" {
				meta = append(meta, ev.Place)
			}
			row.Meta = strings.Join(meta, " · ")
			day.Events = append(day.Events, row)
		}
		day.Events = append(day.Events, others[d]...)
		// A month shows only the days with something on.
		if len(day.Events) > 0 || !month || day.Today {
			v.Days = append(v.Days, day)
		}
	}
	u.render(w, r, id, http.StatusOK, "calendar", i18n.T("Kalendář"), domain.ModCalendar, v)
}

// calendarOthers are the tasks, service and expirations of the shown days, so
// that the calendar is one agenda. They stay what they are: nothing is copied.
func (u *UI) calendarOthers(r *http.Request, id *domain.Identity, from recur.Date, days int) (map[recur.Date][]calendarRow, bool, error) {
	out := map[recur.Date][]calendarRow{}
	if !u.cfg.Modules.May(r.Context(), id, "agenda_get") {
		return out, true, nil
	}
	// Without the events: the page has them already, and more of them.
	var day agenda.Day
	err := u.cfg.Modules.Within(r.Context(), id, "agenda_get", "", ops.Read, func(c *ops.Call) (err error) {
		p := agenda.NewPeriod(c, from, days)
		p.Everyone, p.Skip = true, []string{"event_list"}
		day, err = agenda.Get(r.Context(), c, p)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	_, loc := u.familyNow()
	for _, part := range []struct {
		name  string
		items []agenda.Item
	}{{i18n.T("úkol"), day.Overdue}, {i18n.T("úkol"), day.Mine}, {i18n.T("úkol"), day.Unassigned}, {i18n.T("úkol"), day.Others}, {i18n.T("termín"), day.Notices}} {
		for _, it := range part.items {
			row := calendarRow{Time: part.name, Title: it.Title, Href: it.URL}
			if it.At != nil {
				row.at = it.At.In(loc).Format("15:04")
				row.Time += " " + row.at
			}
			row.Meta = strings.Join(it.People, ", ")
			out[it.Date] = append(out[it.Date], row)
		}
	}
	for _, rows := range out { // those without a time first
		slices.SortStableFunc(rows, func(a, b calendarRow) int { return strings.Compare(a.at, b.at) })
	}
	return out, len(day.Missing) == 0, nil
}

type eventForm struct {
	Title, Date, Time, EndDate, EndTime, Place, Note, People, Pickup string
	Remind, Repeat, Until                                            string
	Prepare, Quiet                                                   bool
}

type eventView struct {
	Event           calendar.Saved
	Form            eventForm
	Series, CanEdit bool
	TaskTitle       string
	TaskDue         string
	Key, TodoID     string
	Shown           string // the term of the task as the form was filled in
	Targets         []option
	Dropped         []droppedRow
	RemindOptions   []option
	RepeatOptions   []option
}

// droppedRow is an exception a change of the series could not keep.
type droppedRow struct{ Text, Href string }

// droppedRows reads what the redirect after a change carries: the key of the
// occurrence, with the id of the kept record after "~".
func (u *UI) droppedRows(r *http.Request, id *domain.Identity) []droppedRow {
	var out []droppedRow
	for _, v := range r.URL.Query()["dropped"] {
		key, event, _ := strings.Cut(v, "~")
		day, clock, _ := strings.Cut(key, "T")
		d, err := recur.ParseDate(day)
		if err != nil || len(out) == 100 {
			continue
		}
		_, loc := u.familyNow()
		row := droppedRow{Text: strings.TrimSpace(d.In(loc).Format(i18n.T("2. 1. 2006")) + " " + clock)}
		if event != "" {
			kept, err := ops.Run[calendar.Saved](r.Context(), u.cfg.Modules, id, "event_get", map[string]any{"id": event})
			if err == nil {
				row.Text, row.Href = row.Text+" "+kept.Title, eventPath(kept.Event)
			}
		}
		out = append(out, row)
	}
	return out
}

var eventRemindOptions = []option{{"", i18n.T("neupozorňovat")}, {"0", i18n.T("v čas začátku")}, {"15", i18n.T("15 minut předem")}, {"60", i18n.T("hodinu předem")}, {"1440", i18n.T("den předem")}}

var repeatOptions = []option{{"", i18n.T("neopakovat")}, {"daily", i18n.T("každý den")}, {"weekly", i18n.T("každý týden")}, {"monthly", i18n.T("každý měsíc")}, {"yearly", i18n.T("každý rok")}}

// calendars are those the person sees, whether they may list them or not.
func (u *UI) calendars(r *http.Request, id *domain.Identity) ([]calendar.Calendar, error) {
	if !u.cfg.Modules.May(r.Context(), id, "calendar_list") {
		return nil, nil
	}
	list, err := ops.Run[struct {
		Items []calendar.Calendar `json:"items"`
	}](r.Context(), u.cfg.Modules, id, "calendar_list", map[string]any{})
	return list.Items, err
}

func anyConnected(list []calendar.Calendar) bool {
	return slices.ContainsFunc(list, func(c calendar.Calendar) bool { return c.Connected != "" })
}

// eventTargets offers connected calendars first and the default ones before the
// others; the first one is what a form left alone means.
func (u *UI) eventTargets(r *http.Request, id *domain.Identity) ([]option, error) {
	list, err := u.calendars(r, id)
	if err != nil {
		return nil, err
	}
	var out []option
	has := map[string]bool{}
	rank := func(c calendar.Calendar) int {
		switch {
		case c.Connected != "" && c.Default:
			return 0
		case c.Connected != "":
			return 1
		}
		return 2
	}
	slices.SortStableFunc(list, func(a, b calendar.Calendar) int { return rank(a) - rank(b) })
	for _, c := range list {
		if c.Writable && !c.ReadOnly && !c.Archived {
			label := c.Title + " (" + c.Visibility
			if c.Person != "" {
				label += ", " + c.Person
			}
			out = append(out, option{"cal:" + c.ID, label + ")"})
			has[c.Space] = true
		}
		if c.Connected != "" && c.Connected != calsync.ICS {
			has[c.Space] = true // no calendar only in the Hub beside it
		}
	}
	// Spaces without a calendar get one with the first event.
	for _, s := range spaces(id, func(a domain.Access) bool { return a.CanWrite() }) {
		if !has[s.Slug] {
			out = append(out, option{"space:" + s.Slug, s.Label})
		}
	}
	return out, nil
}

func (u *UI) eventNew(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	if !u.need(w, r, id, u.cfg.Modules.May(r.Context(), id, "event_create")) {
		return
	}
	targets, err := u.eventTargets(r, id)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	now, loc := u.familyNow()
	v := eventView{Targets: targets, RemindOptions: eventRemindOptions, RepeatOptions: repeatOptions, Key: "web-" + rand.Text(),
		Form: eventForm{Date: recur.DateOf(now, loc).String()}}
	if taskID := r.URL.Query().Get("todo"); taskID != "" { // "block my time" from a task: its term, its name as a hint
		t, err := runOp[todo.Saved](u, r, id, "todo_get", map[string]string{"id": taskID})
		if err != nil {
			u.fail(w, r, id, err)
			return
		}
		v.TodoID, v.Form.Title = t.ID, t.Title
		if date, clock := taskTerm(t.DueAt, t.DueDate, loc); date != "" {
			v.Form.Date, v.Form.Time, v.Shown = date, clock, date
			if t.DueAt != nil { // the moment, not only what the clock showed
				v.Shown = t.DueAt.In(loc).Format(time.RFC3339)
			}
		}
	}
	u.render(w, r, id, http.StatusOK, "calendar_new", i18n.T("Nová událost"), domain.ModCalendar, v)
}

// taskTerm is the term of a task as the form for blocking time shows it.
func taskTerm(at *time.Time, day *recur.Date, loc *time.Location) (date, clock string) {
	switch {
	case at != nil:
		return at.In(loc).Format(time.DateOnly), at.In(loc).Format("15:04")
	case day != nil:
		return day.String(), ""
	}
	return "", ""
}

func joinTerm(date, clock string) string {
	if date == "" || clock == "" {
		return date
	}
	return date + "T" + clock
}

func splitNames(s string) []string {
	out := []string{}
	for _, n := range strings.Split(s, ",") {
		if n = strings.TrimSpace(n); n != "" {
			out = append(out, n)
		}
	}
	return out
}

func (u *UI) eventCreate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	args := map[string]any{"title": formText(r, "title"), "start": joinTerm(formText(r, "date"), formText(r, "time")),
		"place": formText(r, "place"), "note": formText(r, "note"), "pickup": formText(r, "pickup"),
		"prepare": r.PostFormValue("prepare") == "1", "quiet": r.PostFormValue("quiet") == "1", "request_id": r.PostFormValue("key")}
	if names := splitNames(formText(r, "people")); len(names) > 0 {
		args["people"] = names
	}
	if target, ok := strings.CutPrefix(r.PostFormValue("target"), "cal:"); ok {
		args["calendar"] = target
	} else {
		args["space"] = strings.TrimPrefix(r.PostFormValue("target"), "space:")
	}
	endDate, endTime := formText(r, "end_date"), formText(r, "end_time")
	if endDate == "" && endTime != "" {
		endDate = formText(r, "date")
	}
	if endDate != "" {
		args["end"] = joinTerm(endDate, endTime)
	}
	if m, err := strconv.Atoi(r.PostFormValue("remind")); err == nil {
		args["remind_before"] = []int{m}
	}
	if freq := r.PostFormValue("repeat"); freq != "" {
		rep := map[string]any{"freq": freq}
		if until := formText(r, "until"); until != "" {
			rep["until"] = until
		}
		args["repeat"] = rep
	}
	if taskID := r.PostFormValue("todo_id"); taskID != "" {
		// A start left as it was filled in is taken over from the task by
		// event_create, which reads the task only once.
		args["todo_id"], args["shown_due"] = taskID, r.PostFormValue("shown")
	}
	saved, err := ops.Run[calendar.Saved](r.Context(), u.cfg.Modules, id, "event_create", args)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, "/events/"+url.PathEscape(saved.ID)+"?msg=saved")
}

func formOf(ev calendar.Event) eventForm {
	f := eventForm{Title: ev.Title, Place: ev.Place, Note: ev.Note, Pickup: ev.Pickup, People: strings.Join(ev.People, ", "),
		Prepare: ev.Prepare, Quiet: ev.Quiet}
	f.Date, f.Time, _ = strings.Cut(ev.Start, "T")
	f.EndDate, f.EndTime, _ = strings.Cut(ev.End, "T")
	if len(ev.RemindBefore) > 0 {
		f.Remind = strconv.Itoa(ev.RemindBefore[0])
	}
	return f
}

func (u *UI) eventPage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	var v eventView
	err := u.cfg.Modules.Within(r.Context(), id, "event_get", "", ops.Read, func(c *ops.Call) (err error) {
		if v.Event, err = calendar.One(r.Context(), c, r.PathValue("id"), r.URL.Query().Get("occurrence")); err != nil {
			return err
		}
		var whole bool
		v.Event.Conflicts, whole, err = calendar.Conflicts(r.Context(), c, v.Event.Event)
		v.Event.ConflictsUnknown = !whole
		return err
	})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	ev := v.Event.Event
	v.Dropped = u.droppedRows(r, id)
	v.Form = formOf(ev)
	v.Series = ev.Rule != nil && ev.SeriesID == ""
	v.CanEdit = ev.Writable && !ev.Locked && ev.Status == calendar.Active && u.cfg.Modules.May(r.Context(), id, "event_update")
	v.RemindOptions = eventRemindOptions
	if v.Form.Remind != "" && !slices.ContainsFunc(eventRemindOptions, func(o option) bool { return o.Value == v.Form.Remind }) {
		v.RemindOptions = append(slices.Clone(eventRemindOptions), option{v.Form.Remind, v.Form.Remind + i18n.T(" minut předem")})
	}
	v.RepeatOptions = append([]option{{"", i18n.T("beze změny")}}, repeatOptions[1:]...)
	if ev.TodoID != "" && u.cfg.Modules.May(r.Context(), id, "todo_get") {
		t, err := ops.Run[struct {
			Title string `json:"title"`
			Due   string `json:"due"`
		}](r.Context(), u.cfg.Modules, id, "todo_get", map[string]any{"id": ev.TodoID})
		if err == nil {
			v.TaskTitle, v.TaskDue = t.Title, t.Due
		}
	}
	u.render(w, r, id, http.StatusOK, "calendar_event", ev.Title, domain.ModCalendar, v)
}

func (u *UI) eventSave(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	version, _ := strconv.Atoi(r.PostFormValue("version"))
	remind := []int{}
	if m, err := strconv.Atoi(r.PostFormValue("remind")); err == nil {
		remind = []int{m}
	}
	scope := r.PostFormValue("scope")
	args := map[string]any{"id": r.PathValue("id"), "version": version, "title": formText(r, "title"), "place": formText(r, "place"),
		"note": formText(r, "note"), "pickup": formText(r, "pickup"), "people": splitNames(formText(r, "people")),
		"prepare": r.PostFormValue("prepare") == "1", "move_task": r.PostFormValue("move_task") == "1"}
	// Sent only when changed: a box ticked because of the series is not a mark
	// of the occurrence itself.
	if quiet := r.PostFormValue("quiet") == "1"; quiet != (r.PostFormValue("orig_quiet") == "1") {
		args["quiet"] = quiet
	}
	if formText(r, "remind") != formText(r, "orig_remind") {
		args["remind_before"] = remind
	}
	if scope != "" {
		args["scope"], args["occurrence"] = scope, r.PostFormValue("occurrence")
	}
	// Only a changed term travels; a whole series keeps its first day when just
	// the time changes.
	for _, part := range []struct{ name, date, clock string }{{"start", "date", "time"}, {"end", "end_date", "end_time"}} {
		date, clock := formText(r, part.date), formText(r, part.clock)
		was, wasClock := formText(r, "orig_"+part.date), formText(r, "orig_"+part.clock)
		if date == was && clock == wasClock {
			continue
		}
		term := joinTerm(date, clock)
		if scope == "all" && date == was && clock != "" {
			term = clock
		}
		args[part.name] = term
	}
	if freq := r.PostFormValue("repeat"); freq != "" && scope != "this" {
		rep := map[string]any{"freq": freq}
		if until := formText(r, "until"); until != "" {
			rep["until"] = until
		}
		args["repeat"] = rep
	}
	var shown eventForm
	err := u.cfg.Modules.Within(r.Context(), id, "event_get", "", ops.Read, func(c *ops.Call) error {
		ev, err := calendar.One(r.Context(), c, r.PathValue("id"), r.PostFormValue("occurrence"))
		shown = formOf(ev.Event)
		return err
	})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	onlyChanged(r, args, map[string]string{"title": oneLine(shown.Title), "place": oneLine(shown.Place), "note": shown.Note,
		"people": oneLine(shown.People), "pickup": oneLine(shown.Pickup), "prepare": ticked(shown.Prepare)})
	if args["move_task"] == false {
		delete(args, "move_task")
	}
	// Saving nothing about one occurrence would still make it an exception of
	// its series.
	rest := maps.Clone(args)
	for _, name := range []string{"id", "version", "scope", "occurrence"} {
		delete(rest, name)
	}
	if len(rest) == 0 {
		redirect(w, r, "/events/"+url.PathEscape(r.PathValue("id"))+"?msg=saved")
		return
	}
	saved, err := ops.Run[calendar.Saved](r.Context(), u.cfg.Modules, id, "event_update", args)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	gone := url.Values{"msg": {"changed"}}
	for _, d := range saved.Dropped {
		v := d.Occurrence
		if d.ID != "" {
			v += "~" + d.ID
		}
		gone.Add("dropped", v)
	}
	redirect(w, r, "/events/"+url.PathEscape(saved.ID)+"?"+gone.Encode())
}

func (u *UI) eventCancel(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	if r.PostFormValue("sure") != "1" {
		u.fail(w, r, id, domain.ErrInvalid.WithMessage(i18n.T("Zrušení potvrďte zaškrtnutím.")))
		return
	}
	version, _ := strconv.Atoi(r.PostFormValue("version"))
	args := map[string]any{"id": r.PathValue("id"), "version": version}
	if scope := r.PostFormValue("scope"); scope != "" {
		args["scope"], args["occurrence"] = scope, r.PostFormValue("occurrence")
	}
	if _, err := ops.Run[calendar.Saved](r.Context(), u.cfg.Modules, id, "event_cancel", args); err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, "/calendar?msg=changed")
}

type calendarsView struct {
	Items                         []calendar.Calendar
	Spaces                        []spaceOption
	CanAdd, MayConnect, Connected bool
}

func (u *UI) calendarList(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	list, err := ops.Run[struct {
		Items []calendar.Calendar `json:"items"`
	}](r.Context(), u.cfg.Modules, id, "calendar_list", map[string]any{})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.render(w, r, id, http.StatusOK, "calendar_list", i18n.T("Kalendáře"), domain.ModCalendar, calendarsView{
		Items: list.Items, Spaces: spaces(id, func(a domain.Access) bool { return a.CanWrite() }),
		CanAdd: u.cfg.Modules.May(r.Context(), id, "calendar_create"), MayConnect: calsync.MayConnect(id), Connected: anyConnected(list.Items)})
}

func (u *UI) calendarCreate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	_, err := ops.Run[calendar.Calendar](r.Context(), u.cfg.Modules, id, "calendar_create", map[string]any{
		"name": formText(r, "name"), "space": r.PostFormValue("space"), "quiet": r.PostFormValue("quiet") == "1",
		"request_id": r.PostFormValue("request_id")})
	u.calendarDone(w, r, id, err)
}

func (u *UI) calendarDone(w http.ResponseWriter, r *http.Request, id *domain.Identity, err error) {
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, "/calendar/calendars/?msg=saved")
}

type calendarDetailView struct {
	calendar.Calendar
	People []option
}

func (u *UI) calendarDetail(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	var cal calendar.Calendar
	err := u.cfg.Modules.Within(r.Context(), id, "calendar_list", "", ops.Read, func(c *ops.Call) (err error) {
		cal, err = calendar.GetCalendar(r.Context(), c, r.PathValue("id"))
		return err
	})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	v := calendarDetailView{Calendar: cal}
	if v.People, err = u.calendarPeople(r, id, cal.SpaceID); err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.render(w, r, id, http.StatusOK, "calendar_detail", cal.Title, domain.ModCalendar, v)
}

func (u *UI) calendarSave(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	version, _ := strconv.Atoi(r.PostFormValue("version"))
	args := map[string]any{"id": r.PathValue("id"), "version": version, "name": formText(r, "name"), "note": formText(r, "note"),
		"quiet": r.PostFormValue("quiet") == "1", "archived": r.PostFormValue("archived") == "1"}
	// Sent only when changed: whose it is may be somebody no longer offered.
	if person := r.PostFormValue("person"); person != r.PostFormValue("orig_person") {
		args["person"] = person
	}
	if on := r.PostFormValue("default"); on != r.PostFormValue("orig_default") {
		args["default"] = on == "1"
	}
	var cal calendar.Calendar
	err := u.cfg.Modules.Within(r.Context(), id, "calendar_list", "", ops.Read, func(c *ops.Call) (err error) {
		cal, err = calendar.GetCalendar(r.Context(), c, r.PathValue("id"))
		return err
	})
	if err == nil {
		onlyChanged(r, args, map[string]string{"name": oneLine(cal.Title), "note": cal.Note})
		_, err = ops.Run[calendar.Calendar](r.Context(), u.cfg.Modules, id, "calendar_update", args)
	}
	u.calendarDone(w, r, id, err)
}
