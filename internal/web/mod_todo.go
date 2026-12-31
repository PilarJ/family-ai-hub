package web

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"familyhub/internal/agenda"
	"familyhub/internal/calendar"
	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"
	"familyhub/internal/recur"
	"familyhub/internal/todo"
	"familyhub/internal/ui"
)

func init() {
	registerModule(webModule{Key: domain.ModTodo, Href: "/todos", Label: i18n.T("Úkoly"), Main: true, Tool: "todo_list", Order: 10,
		Pages:  []string{"todo_list", "todo_form", "todo_edit", "todo_detail", "todo_templates"},
		Routes: todoRoutes, Today: (*UI).todoToday})
	flashes["todo_done"] = i18n.T("Hotovo.")
	flashes["todo_snoozed"] = i18n.T("Upozornění je odložené. Termín úkolu se nezměnil.")
	flashes["todo_skipped"] = i18n.T("Tentokrát se to přeskočilo.")
	flashes["todo_reopened"] = i18n.T("Úkol je znovu otevřený.")
}

func todoRoutes(u *UI, on func(string, handler)) {
	on("GET /todos", u.todoList)
	on("GET /todos/new", u.todoNew)
	on("GET /todos/templates", u.todoTemplates)
	on("POST /todos", u.todoCreate)
	on("GET /todos/series/{id}", u.todoSeries)
	on("GET /todos/edit/{id}", u.todoEditPage)
	on("GET /todos/{id}", u.todoDetail)
	on("POST /todos/{id}", u.todoUpdate)
	on("POST /todos/{id}/complete", u.todoComplete)
	on("POST /todos/{id}/snooze", u.todoSnooze)
	on("POST /todos/{id}/skip", u.todoStep("todo_skip", "todo_skipped"))
	on("POST /todos/{id}/reopen", u.todoStep("todo_reopen", "todo_reopened"))
	on("POST /todos/{id}/cancel", u.todoCancel)
}

func runOp[Out any](u *UI, r *http.Request, id *domain.Identity, name string, in any) (Out, error) {
	return ops.Run[Out](r.Context(), u.cfg.Modules, id, name, in)
}

// formProblem is the message to show next to a form that keeps the input. Other
// errors get the usual error page.
func formProblem(err error) (string, int, bool) {
	e := domain.AsError(err)
	switch e.Status {
	case http.StatusBadRequest, http.StatusConflict, http.StatusForbidden, http.StatusServiceUnavailable:
		return e.Message, e.Status, true
	}
	return "", 0, false
}

// formValues are the sent fields with line endings as they are stored.
func formValues(r *http.Request) url.Values {
	out := url.Values{}
	for k, list := range r.PostForm {
		for _, s := range list {
			out.Add(k, strings.ReplaceAll(s, "\r\n", "\n"))
		}
	}
	return out
}

// taskSpaces are where the person may write a task, private first.
func taskSpaces(id *domain.Identity) []spaceOption {
	return spaces(id, func(a domain.Access) bool { return a.CanWrite() && a.Space.Kind != domain.SpaceWork })
}

func spaceSlug(id *domain.Identity, kind domain.SpaceKind) string {
	for _, a := range id.Access {
		if a.Space.Kind == kind && a.CanWrite() {
			return a.Space.Slug
		}
	}
	return ""
}

// readersOf lists who sees the records of each of the given spaces.
func (u *UI) readersOf(r *http.Request, id *domain.Identity, slugs ...string) (map[string][]core.Person, error) {
	out := map[string][]core.Person{}
	err := u.cfg.Modules.Within(r.Context(), id, "todo_list", "", ops.Read, func(c *ops.Call) error {
		for _, slug := range slugs {
			a, err := id.ResolveSpace(slug)
			if err != nil {
				return err
			}
			if out[slug], err = core.Readers(r.Context(), c, a.Space.ID); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

func canWork(id *domain.Identity, t todo.Todo) bool {
	return t.Writable || slices.ContainsFunc(t.People, func(p todo.Person) bool { return p.Name == id.Principal.Name })
}

// canReopen: who only works on a task takes back a completion or an own skip,
// never a decision of somebody else.
func canReopen(id *domain.Identity, t todo.Todo) bool {
	return t.Status != todo.Open && canWork(id, t) && (t.Writable || t.Status == todo.Done ||
		t.Status == todo.Skipped && t.ClosedBy == id.Principal.DisplayName)
}

func shownNames(t todo.Todo) []string {
	names := make([]string, len(t.People))
	for i, p := range t.People {
		names[i] = p.Display
	}
	return names
}

// quickAdd is the short form on the first page and under the list.
type quickAdd struct {
	Key    string
	Spaces []spaceOption
}

func newQuickAdd(id *domain.Identity) *quickAdd {
	s := taskSpaces(id)
	if len(s) == 0 || !id.CanUseTool("todo_create") {
		return nil
	}
	return &quickAdd{Key: "web-" + rand.Text(), Spaces: s}
}

type dayPart struct {
	name, tone string
	items      []agenda.Item
}

// dayParts are shown apart and never added together.
func dayParts(d agenda.Day) []dayPart {
	return []dayPart{{i18n.T("Moje"), "", d.Mine}, {i18n.T("Společné bez řešitele"), "", d.Unassigned}, {i18n.T("Po termínu"), "bad", d.Overdue}}
}

func (u *UI) todoToday(r *http.Request, id *domain.Identity) (*todayCard, error) {
	card := &todayCard{Title: i18n.T("Úkoly"), Href: "/todos", Empty: i18n.T("Dnes na vás žádný úkol nečeká."), Quick: newQuickAdd(id)}
	day, err := runOp[agenda.Day](u, r, id, "agenda_get", struct{}{})
	if err != nil {
		return nil, err
	}
	for _, part := range dayParts(day) {
		heading := part.name
		for _, it := range part.items {
			if it.Kind != todo.Kind {
				continue
			}
			row := todayItem{Heading: heading, Text: it.Title, Href: it.URL, Meta: todoMeta(it.Local, it.People), Tone: part.tone}
			if mayTick(id, it) {
				row.Action, row.ActionLabel = it.URL+"/complete", i18n.T("Hotovo")
				row.Fields = []field{{"back", "/today"}, {"version", strconv.Itoa(it.Version)}}
			}
			card.Items = append(card.Items, row)
			heading = ""
		}
	}
	return card, nil
}

func todoMeta(when string, people []string) string {
	if len(people) > 0 {
		when += " · " + strings.Join(people, ", ")
	}
	return when
}

// mayTick: an agenda line of the caller's own duties, or of nobody's in a space
// where the caller may write.
func mayTick(id *domain.Identity, it agenda.Item) bool {
	if it.Section == agenda.Others {
		return false
	}
	a, err := id.ResolveSpace(it.Space)
	return err == nil && (a.CanWrite() || len(it.People) > 0)
}

type todoRow struct {
	Title, Meta, Href, Tag, Tone string
	Done                         bool // offer the button
	Version                      int  // of what the button confirms
}

type todoGroup struct {
	Title string
	Rows  []todoRow
}

type todoListView struct {
	View, Back     string
	Tabs           []option
	Groups         []todoGroup
	Quick          *quickAdd
	More, Everyone bool
}

var todoViews = []option{{"today", i18n.T("Dnes")}, {"week", i18n.T("Týden")}, {"overdue", i18n.T("Po termínu")}, {"open", i18n.T("Všechny otevřené")}, {"done", i18n.T("Hotovo")}}

func (u *UI) todoList(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	view := r.URL.Query().Get("view")
	if !slices.ContainsFunc(todoViews, func(o option) bool { return o.Value == view }) {
		view = "today"
	}
	v := todoListView{View: view, Back: "/todos?view=" + view, Tabs: todoViews, Everyone: r.URL.Query().Get("everyone") == "1", Quick: newQuickAdd(id)}
	var err error
	switch view {
	case "today":
		v.Groups, err = u.todoDay(r, id)
	case "week":
		v.Groups, err = u.todoWeek(r, id, v.Everyone)
	default:
		var found todo.List
		found, err = runOp[todo.List](u, r, id, "todo_list", todo.ListIn{View: view, Limit: 200})
		g := todoGroup{}
		for _, t := range found.Items {
			row := todoRow{Title: t.Title, Version: t.Version, Href: agenda.URLOf(todo.Kind, t.ID), Meta: todoMeta(t.Due, shownNames(t)), Tag: t.Visibility}
			if t.Repeats != "" {
				row.Meta += " · " + t.Repeats
			}
			if view == "done" && t.ClosedBy != "" {
				row.Meta += i18n.T(" · splněno: ") + t.ClosedBy
			}
			if t.Overdue {
				row.Tone = "bad"
			}
			row.Done = t.Status == todo.Open && canWork(id, t)
			g.Rows = append(g.Rows, row)
		}
		v.More = found.More
		if len(g.Rows) > 0 {
			v.Groups = []todoGroup{g}
		}
	}
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.render(w, r, id, http.StatusOK, "todo_list", i18n.T("Úkoly"), domain.ModTodo, v)
}

func (u *UI) todoDay(r *http.Request, id *domain.Identity) ([]todoGroup, error) {
	day, err := runOp[agenda.Day](u, r, id, "agenda_get", struct{}{})
	if err != nil {
		return nil, err
	}
	var out []todoGroup
	for _, part := range dayParts(day) {
		g := todoGroup{Title: part.name}
		for _, it := range part.items {
			if it.Kind == todo.Kind {
				g.Rows = append(g.Rows, todoRow{Title: it.Title, Version: it.Version, Href: it.URL, Meta: todoMeta(it.Local, it.People), Tone: part.tone, Done: mayTick(id, it)})
			}
		}
		if len(g.Rows) > 0 {
			out = append(out, g)
		}
	}
	return out, nil
}

var weekdayNames = [...]string{i18n.T("neděle"), i18n.T("pondělí"), i18n.T("úterý"), i18n.T("středa"), i18n.T("čtvrtek"), i18n.T("pátek"), i18n.T("sobota")}

// todoWeek shows seven days of the agenda, tasks and events together.
func (u *UI) todoWeek(r *http.Request, id *domain.Identity, everyone bool) ([]todoGroup, error) {
	week, err := runOp[agenda.Day](u, r, id, "agenda_get", map[string]any{"days": 7, "everyone": everyone})
	if err != nil {
		return nil, err
	}
	loc, err := time.LoadLocation(week.TimeZone)
	if err != nil {
		return nil, err
	}
	row := func(it agenda.Item, tag string) todoRow {
		when := i18n.T("celý den")
		if it.At != nil {
			when = it.At.In(loc).Format("15:04")
			if it.End != nil {
				when += "–" + it.End.In(loc).Format("15:04")
			}
		}
		return todoRow{Title: it.Title, Version: it.Version, Href: it.URL, Meta: todoMeta(when, it.People), Tag: tag,
			Done: it.Kind == todo.Kind && mayTick(id, it)}
	}
	var out []todoGroup
	old := todoGroup{Title: i18n.T("Po termínu")}
	for _, it := range week.Overdue {
		x := row(it, "")
		x.Meta, x.Tone = todoMeta(it.Local, it.People), "bad"
		old.Rows = append(old.Rows, x)
	}
	if len(old.Rows) > 0 {
		out = append(out, old)
	}
	parts := []struct {
		tag   string
		items []agenda.Item
	}{{i18n.T("událost"), week.Events}, {i18n.T("moje"), week.Mine}, {i18n.T("bez řešitele"), week.Unassigned}, {i18n.T("ostatní"), week.Others}, {i18n.T("blíží se"), week.Notices}}
	for d := week.From; !d.After(week.To); d = d.AddDays(1) {
		g := todoGroup{Title: weekdayNames[d.Weekday()] + " " + d.In(time.UTC).Format(i18n.T("2. 1."))}
		if d == week.From {
			g.Title = i18n.T("Dnes, ") + g.Title
		}
		for _, p := range parts {
			for _, it := range p.items {
				if it.Date == d {
					g.Rows = append(g.Rows, row(it, p.tag))
				}
			}
		}
		if len(g.Rows) > 0 {
			out = append(out, g)
		}
	}
	return out, nil
}

// todoForm carries what a form shows: the values as the browser sends them.
type todoForm struct {
	F               url.Values
	Action, Key     string
	Spaces          []spaceOption
	Readers         []spaceReaders
	People          []option // who can be assigned
	Weekdays        []option
	Reminds         []option
	ID              string
	Version         int
	Series          bool
	Visibility      string
	ChangedByOthers bool
	Current         []row // what others changed, after a conflict
}

type spaceReaders struct{ Label, Names string }

// Has tells whether a box is ticked or an option chosen.
func (f todoForm) Has(key, value string) bool { return slices.Contains(f.F[key], value) }

// Nth is the i-th value of a field sent several times.
func (f todoForm) Nth(key string, i int) string {
	if i < len(f.F[key]) {
		return f.F[key][i]
	}
	return ""
}

var weekdayOptions = []option{{"mo", i18n.T("pondělí")}, {"tu", i18n.T("úterý")}, {"we", i18n.T("středa")}, {"th", i18n.T("čtvrtek")}, {"fr", i18n.T("pátek")}, {"sa", i18n.T("sobota")}, {"su", i18n.T("neděle")}}

var remindOptions = []option{{"0", i18n.T("v daný čas")}, {"15", i18n.T("15 minut předem")}, {"60", i18n.T("hodinu předem")}, {"1440", i18n.T("den předem")}, {"10080", i18n.T("týden předem")}}

func (u *UI) newTodoForm(r *http.Request, id *domain.Identity, values url.Values) (todoForm, error) {
	f := todoForm{F: values, Action: "/todos", Key: "web-" + rand.Text(), Spaces: taskSpaces(id), Weekdays: weekdayOptions, Reminds: remindOptions}
	slugs := make([]string, len(f.Spaces))
	for i, s := range f.Spaces {
		slugs[i] = s.Slug
	}
	readers, err := u.readersOf(r, id, slugs...)
	if err != nil {
		return f, err
	}
	seen := map[string]bool{}
	for _, s := range f.Spaces {
		a, _ := id.ResolveSpace(s.Slug)
		var names []string
		for _, p := range readers[s.Slug] {
			names = append(names, p.Display)
			if a.Space.Kind != domain.SpacePrivate && !seen[p.Name] {
				seen[p.Name] = true
				f.People = append(f.People, option{p.Name, p.Display})
			}
		}
		f.Readers = append(f.Readers, spaceReaders{s.Label, strings.Join(names, ", ")})
	}
	return f, nil
}

func (u *UI) renderNewTodo(w http.ResponseWriter, r *http.Request, id *domain.Identity, status int, problem string, values url.Values) {
	f, err := u.newTodoForm(r, id, values)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.renderProblem(w, r, id, status, "todo_form", i18n.T("Nový úkol"), domain.ModTodo, problem, f)
}

func (u *UI) todoNew(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	if !u.need(w, r, id, id.CanUseTool("todo_create") && len(taskSpaces(id)) > 0) {
		return
	}
	values := url.Values{}
	// A link from another page may fill in the form; only sending it writes.
	for _, k := range []string{"title", "date", "space", "about", "quiet"} {
		if s := r.URL.Query().Get(k); s != "" {
			values.Set(k, s)
		}
	}
	if t, ok := todoTemplate(r.URL.Query().Get("template")); ok {
		values = t.values()
		if family := spaceSlug(id, domain.SpaceFamily); family != "" {
			values.Set("space", family)
		}
	}
	u.renderNewTodo(w, r, id, http.StatusOK, "", values)
}

// dueOf joins the date and time fields into what the operations understand: a
// time alone means today.
func dueOf(date, clock string) string {
	switch {
	case date == "":
		return clock
	case clock == "":
		return date
	}
	return date + "T" + clock
}

func nonEmpty(list []string) []string {
	out := []string{}
	for _, s := range list {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func numbers(list []string) ([]int, error) {
	out := []int{}
	for _, s := range nonEmpty(list) {
		n, err := strconv.Atoi(s)
		if err != nil {
			return nil, domain.ErrInvalid.WithMessage(i18n.T("Zadejte celé číslo."))
		}
		out = append(out, n)
	}
	return out, nil
}

func number(s string) (int, error) {
	n, err := numbers([]string{s})
	if err != nil || len(n) == 0 {
		return 0, err
	}
	return n[0], nil
}

var czechYearDate = regexp.MustCompile(`^(\d{1,2})\.\s*(\d{1,2})\.?$`)

func commaList(s string) []string {
	return nonEmpty(strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ';' }))
}

// repeatOf reads the repetition fields. Fields of another frequency are left
// out, as a page without scripts shows them all.
func repeatOf(f url.Values) (*todo.Repeat, error) {
	rep := &todo.Repeat{Freq: f.Get("freq")}
	if rep.Freq == "" {
		return nil, nil
	}
	var err error
	if rep.Freq == "after_done" {
		n, err := number(f.Get("after_n"))
		if err != nil {
			return nil, err
		}
		if n <= 0 {
			return nil, domain.ErrInvalid.WithMessage(i18n.T("Napište, za jak dlouho po splnění má úkol přijít znovu."))
		}
		switch f.Get("after_unit") {
		case "weeks":
			rep.AfterWeeks = n
		case "months":
			rep.AfterMonths = n
		case "years":
			rep.AfterYears = n
		default:
			rep.AfterDays = n
		}
		return rep, nil
	}
	if rep.Interval, err = number(f.Get("interval")); err != nil {
		return nil, err
	}
	switch rep.Freq {
	case "weekly":
		rep.Weekdays, rep.WeekParity = f["weekdays"], f.Get("week_parity")
	case "monthly":
		if rep.MonthDays, err = numbers(commaList(f.Get("month_days"))); err != nil {
			return nil, err
		}
	case "yearly":
		for _, s := range commaList(f.Get("year_dates")) {
			if m := czechYearDate.FindStringSubmatch(s); m != nil {
				s = twoDigits(m[2]) + "-" + twoDigits(m[1])
			}
			rep.YearDates = append(rep.YearDates, s)
		}
	}
	rep.Until = f.Get("until")
	rep.Count, err = number(f.Get("count"))
	return rep, err
}

func twoDigits(s string) string {
	if len(s) < 2 {
		return "0" + s
	}
	return s
}

func createInput(f url.Values) (todo.CreateIn, error) {
	in := todo.CreateIn{
		Title: f.Get("title"), Due: dueOf(f.Get("date"), f.Get("time")), Space: f.Get("space"),
		Assignees: nonEmpty(f["assignees"]), Everyone: f.Get("everyone") == "1", Note: f.Get("note"), Priority: f.Get("priority"),
		About: f.Get("about"), RemindAt: nonEmpty(f["remind_at"]), Rotate: f.Get("rotate") == "1", Quiet: f.Get("quiet") == "1",
	}
	if f.Get("noremind") == "1" {
		in.RemindBefore = &[]int{}
	} else if before := nonEmpty(f["remind_before"]); len(before) > 0 {
		n, err := numbers(before)
		if err != nil {
			return in, err
		}
		in.RemindBefore = &n
	}
	var err error
	in.Repeat, err = repeatOf(f)
	return in, err
}

// createArgs adds the key of the form, so that pressing twice makes one task.
type createArgs struct {
	todo.CreateIn
	RequestID string `json:"request_id,omitempty"`
}

func (u *UI) todoCreate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	values := formValues(r)
	in, err := createInput(values)
	var saved todo.Saved
	if err == nil {
		saved, err = runOp[todo.Saved](u, r, id, "todo_create", createArgs{in, values.Get("key")})
	}
	if err != nil {
		if problem, status, ok := formProblem(err); ok {
			u.renderNewTodo(w, r, id, status, problem, values)
			return
		}
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, agenda.URLOf(todo.Kind, saved.ID)+"?msg=created")
}

// snoozeArgs adds the key of the form.
type snoozeArgs struct {
	todo.SnoozeIn
	RequestID string `json:"request_id,omitempty"`
}

// todoSeries leads to the next occurrence, or to the last one of an ended series.
func (u *UI) todoSeries(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	for _, view := range []string{"open", "all"} {
		found, err := runOp[todo.List](u, r, id, "todo_list", todo.ListIn{View: view, Series: r.PathValue("id"), Limit: 1})
		if err != nil {
			u.fail(w, r, id, err)
			return
		}
		if len(found.Items) > 0 {
			redirect(w, r, agenda.URLOf(todo.Kind, found.Items[0].ID))
			return
		}
	}
	u.fail(w, r, id, domain.ErrNotFound)
}

type personState struct {
	Name, Display string
	DoneAt        *time.Time
	May           bool // offer to confirm for this person
}

type historyLine struct {
	At          time.Time
	Who, Action string
	Note        string
}

type linkedRecord struct{ Kind, Title, Href string }

type todoDetailView struct {
	T                             todo.Saved
	Path                          string
	Readers, Priority, Status     string
	People                        []personState
	Open, Series                  bool
	CanWork, CanEdit, CanSnooze   bool
	Done, Skip, Reopen, CanCancel bool
	History                       []historyLine
	Linked                        []linkedRecord
	Files                         []core.File
	Today                         string
	// Block opens a new event for the task, Blocked leads to the one there is.
	Block, Blocked string
}

var todoActions = map[string]string{
	"created": i18n.T("založeno"), "updated": i18n.T("upraveno"), "done": i18n.T("splněno"), "done.part": i18n.T("splněna jedna část"), "skipped": i18n.T("přeskočeno"),
	"cancelled": i18n.T("zrušeno"), "reopened": i18n.T("znovu otevřeno"), "snoozed": i18n.T("upozornění odloženo"), "file.added": i18n.T("přidán soubor"),
	"file.deleted": i18n.T("smazán soubor"), "split": i18n.T("opakování rozděleno"), "ended": i18n.T("opakování ukončeno"),
}

func historyNote(h core.HistoryItem) string {
	var d struct {
		Until, On string
		DueFrom   *string `json:"due_from"`
		DueTo     string  `json:"due_to"`
	}
	if json.Unmarshal(h.Detail, &d) != nil {
		return ""
	}
	when := func(s string) string {
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return ui.LocalTime(t)
		}
		if t, err := time.Parse(time.DateOnly, s); err == nil {
			return t.Format(i18n.T("2. 1. 2006"))
		}
		return i18n.T("bez termínu")
	}
	switch {
	case h.Action == "snoozed":
		return until() + when(d.Until)
	case h.Action == "done" && d.On != "":
		return i18n.T("dne ") + when(d.On)
	case d.DueFrom != nil:
		return i18n.T("termín: ") + when(*d.DueFrom) + " → " + when(d.DueTo)
	}
	return ""
}

var priorityNames = map[string]string{"low": i18n.T("nízká"), "normal": i18n.T("běžná"), "high": i18n.T("vysoká")}

var statusNames = map[string]string{todo.Open: i18n.T("otevřený"), todo.Done: i18n.T("hotový"), todo.Skipped: i18n.T("přeskočený"), todo.Cancelled: i18n.T("zrušený")}

func (u *UI) todoDetail(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	u.renderTodo(w, r, id, http.StatusOK, "")
}

func (u *UI) renderTodo(w http.ResponseWriter, r *http.Request, id *domain.Identity, status int, problem string) {
	t, err := runOp[todo.Saved](u, r, id, "todo_get", map[string]string{"id": r.PathValue("id")})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	v := todoDetailView{T: t, Path: agenda.URLOf(todo.Kind, t.ID), Open: t.Status == todo.Open, Series: t.SeriesID != "",
		CanWork: canWork(id, t.Todo), CanEdit: t.Writable, Priority: priorityNames[t.Priority], Status: statusNames[t.Status],
		Today: recur.DateOf(u.cfg.Modules.Env.Now(), u.cfg.Modules.Env.Location).String()}
	named, waiting := false, false
	for _, p := range t.People {
		me := p.Name == id.Principal.Name
		named, waiting = named || me, waiting || me && p.DoneAt == nil
		v.People = append(v.People, personState{p.Name, p.Display, p.DoneAt, v.Open && t.Everyone && p.DoneAt == nil && !me && t.Writable})
	}
	v.Done = v.Open && v.CanWork && (!t.Everyone || waiting)
	v.CanSnooze = v.Open && v.CanWork && (t.Reminder.At != nil || named || len(t.People) == 0)
	v.Skip = v.Open && v.Series && v.CanWork && (!t.Everyone || t.Writable)
	v.Reopen = canReopen(id, t.Todo)
	v.CanCancel = t.Writable && (v.Open || v.Series)
	history, err := runOp[struct{ Items []core.HistoryItem }](u, r, id, "record_history", map[string]string{"id": t.ID})
	if err == nil {
		var files struct{ Items []core.File }
		files, err = runOp[struct{ Items []core.File }](u, r, id, "record_files", map[string]string{"id": t.ID})
		v.Files = files.Items
	}
	if err == nil {
		err = u.cfg.Modules.Within(r.Context(), id, "record_history", "", ops.Read, func(c *ops.Call) error {
			a, err := id.ResolveSpace(t.Space)
			if err != nil {
				return err
			}
			readers, err := core.Readers(r.Context(), c, a.Space.ID)
			if err != nil {
				return err
			}
			names := make([]string, len(readers))
			for i, p := range readers {
				names[i] = p.Display
			}
			v.Readers = strings.Join(names, ", ")
			linked, err := core.Linked(r.Context(), c, t.ID, "")
			for _, o := range linked {
				k := core.KindOf(o.Kind)
				if k.URL != "" && c.May(r.Context(), k.Tool) {
					v.Linked = append(v.Linked, linkedRecord{k.Label, o.Title, k.URL + o.ID})
				}
			}
			return err
		})
	}
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	if v.Blocked, err = u.blockedTime(r, id, t.ID); err != nil {
		u.fail(w, r, id, err)
		return
	}
	if v.Blocked == "" && v.Open && u.cfg.Modules.May(r.Context(), id, "event_create") {
		v.Block = "/events/new?todo=" + url.QueryEscape(t.ID)
	}
	for _, h := range history.Items {
		v.History = append(v.History, historyLine{h.At, h.Who, label(todoActions, h.Action), historyNote(h)})
	}
	u.renderProblem(w, r, id, status, "todo_detail", t.Title, domain.ModTodo, problem, v)
}

// blockedTime is the page of the event that holds time for the task, if the
// caller may see it.
func (u *UI) blockedTime(r *http.Request, id *domain.Identity, taskID string) (page string, err error) {
	if !u.cfg.Modules.May(r.Context(), id, "event_get") {
		return "", nil
	}
	err = u.cfg.Modules.Within(r.Context(), id, "event_get", "", ops.Read, func(c *ops.Call) error {
		linked, err := core.Linked(r.Context(), c, taskID, "blocks")
		if err != nil {
			return err
		}
		for _, o := range linked {
			if o.Kind != calendar.KindEvent {
				continue
			}
			ev, err := calendar.One(r.Context(), c, o.ID, "")
			if err != nil {
				return err
			}
			if ev.Status == calendar.Active {
				page = agenda.URLOf(calendar.KindEvent, ev.ID)
				return nil
			}
		}
		return nil
	})
	return page, err
}

// todoBack returns to the list the button was pressed on.
func todoBack(r *http.Request, msg string) string {
	to := r.PostFormValue("back")
	if to != "/today" && to != "/todos" && !strings.HasPrefix(to, "/todos?view=") {
		to = agenda.URLOf(todo.Kind, url.PathEscape(r.PathValue("id")))
	}
	sep := "?"
	if strings.Contains(to, "?") {
		sep = "&"
	}
	return to + sep + "msg=" + msg
}

func (u *UI) todoRun(w http.ResponseWriter, r *http.Request, id *domain.Identity, op, msg string, in any) {
	if _, err := runOp[todo.Saved](u, r, id, op, in); err != nil {
		// Whatever list the button was on, the task itself shows what is true now.
		if problem, ok := conflict(err); ok {
			u.renderTodo(w, r, id, http.StatusConflict, problem)
			return
		}
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, todoBack(r, msg))
}

func (u *UI) todoComplete(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	u.todoRun(w, r, id, "todo_complete", "todo_done",
		todo.CompleteIn{ID: r.PathValue("id"), Version: formVersion(r), Person: r.PostFormValue("person"), DoneOn: r.PostFormValue("done_on")})
}

func (u *UI) todoSnooze(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	in := todo.SnoozeIn{ID: r.PathValue("id"), Until: r.PostFormValue("until")}
	if in.Until == "" {
		var err error
		if in.Minutes, err = number(r.PostFormValue("minutes")); err != nil {
			u.fail(w, r, id, err)
			return
		}
	}
	u.todoRun(w, r, id, "todo_snooze", "todo_snoozed", snoozeArgs{in, r.PostFormValue("request_id")})
}

func (u *UI) todoStep(op, msg string) handler {
	return func(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
		u.todoRun(w, r, id, op, msg, todo.SkipIn{ID: r.PathValue("id"), Version: formVersion(r)})
	}
}

func (u *UI) todoCancel(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	if r.PostFormValue("sure") != "1" {
		u.fail(w, r, id, domain.ErrInvalid.WithMessage(i18n.T("Zrušení potvrďte zaškrtnutím.")))
		return
	}
	u.todoRun(w, r, id, "todo_cancel", "cancelled", todo.CancelIn{ID: r.PathValue("id"), Version: formVersion(r), Scope: r.PostFormValue("scope")})
}

// The fields of the edit form that are compared with what it showed, so that
// only what the person changed is written.
var editFields = []struct{ name, label string }{
	{"title", i18n.T("název")}, {"date", i18n.T("den")}, {"time", i18n.T("čas")}, {"priority", i18n.T("důležitost")}, {"note", i18n.T("popis")},
	{"assignees", i18n.T("řešitelé")}, {"everyone", i18n.T("kdo plní")}, {"remind_before", i18n.T("předstih upozornění (minuty)")},
	{"remind_at", i18n.T("časy upozornění")}, {"quiet", i18n.T("citlivé")},
}

func editValues(t todo.Todo) url.Values {
	loc, err := time.LoadLocation(t.TimeZone)
	if err != nil {
		loc = time.UTC
	}
	f := url.Values{"title": {t.Title}, "note": {t.Note}, "priority": {t.Priority}}
	if t.DueDate != nil {
		f.Set("date", t.DueDate.String())
	}
	if t.DueAt != nil {
		f.Set("time", t.DueAt.In(loc).Format("15:04"))
	}
	for _, p := range t.People {
		f.Add("assignees", p.Name)
	}
	if t.Everyone {
		f.Set("everyone", "1")
	}
	for _, m := range t.RemindBefore {
		f.Add("remind_before", strconv.Itoa(m))
	}
	for _, at := range t.RemindAt {
		f.Add("remind_at", at.In(loc).Format("2006-01-02T15:04"))
	}
	if t.Quiet {
		f.Set("quiet", "1")
	}
	return f
}

// joined is one value of a field, whatever order the browser sent it in.
func joined(list []string) string {
	list = nonEmpty(list)
	slices.Sort(list)
	return strings.Join(list, ", ")
}

// withWas adds what is stored, to be compared after the form is sent back.
func withWas(values, stored url.Values) url.Values {
	for _, f := range editFields {
		values.Set("was_"+f.name, joined(stored[f.name]))
	}
	return values
}

func (u *UI) editForm(r *http.Request, id *domain.Identity, t todo.Todo, values url.Values) (todoForm, error) {
	f := todoForm{F: values, ID: t.ID, Version: t.Version, Action: agenda.URLOf(todo.Kind, t.ID), Weekdays: weekdayOptions,
		Series: t.SeriesID != "", Visibility: t.Visibility, Reminds: slices.Clone(remindOptions)}
	for _, m := range values["remind_before"] {
		if m != "" && !slices.ContainsFunc(f.Reminds, func(o option) bool { return o.Value == m }) {
			f.Reminds = append(f.Reminds, option{m, m + i18n.T(" minut předem")})
		}
	}
	a, err := id.ResolveSpace(t.Space)
	if err != nil {
		return f, domain.ErrNotFound
	}
	if a.Space.Kind != domain.SpacePrivate {
		readers, err := u.readersOf(r, id, t.Space)
		if err != nil {
			return f, err
		}
		for _, p := range readers[t.Space] {
			f.People = append(f.People, option{p.Name, p.Display})
		}
		// Somebody who has lost access is still one of those who are to do it,
		// until the person takes the tick away.
		for _, p := range t.People {
			if !slices.ContainsFunc(f.People, func(o option) bool { return o.Value == p.Name }) {
				f.People = append(f.People, option{p.Name, p.Display + i18n.T(" (už nemá přístup)")})
			}
		}
	}
	return f, nil
}

// editable loads a task the caller may change.
func (u *UI) editable(w http.ResponseWriter, r *http.Request, id *domain.Identity) (todo.Saved, bool) {
	t, err := runOp[todo.Saved](u, r, id, "todo_get", map[string]string{"id": r.PathValue("id")})
	if err != nil {
		u.fail(w, r, id, err)
		return t, false
	}
	return t, u.need(w, r, id, t.Writable && id.CanUseTool("todo_update"))
}

func (u *UI) todoEditPage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	t, ok := u.editable(w, r, id)
	if !ok {
		return
	}
	f, err := u.editForm(r, id, t.Todo, withWas(editValues(t.Todo), editValues(t.Todo)))
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.render(w, r, id, http.StatusOK, "todo_edit", i18n.T("Upravit úkol"), domain.ModTodo, f)
}

// updateInput makes the change out of what differs from the shown values.
func updateInput(taskID string, f url.Values) (in todo.UpdateIn, some bool, err error) {
	in = todo.UpdateIn{ID: taskID, Scope: f.Get("scope")}
	in.Version, _ = strconv.Atoi(f.Get("version"))
	changed := map[string]bool{}
	for _, x := range editFields {
		changed[x.name] = joined(f[x.name]) != f.Get("was_"+x.name)
		// A one-line field cannot hold a line break of the stored title.
		if x.name == "title" {
			changed[x.name] = changed[x.name] && f.Get(x.name) != oneLine(f.Get("was_"+x.name))
		}
		some = some || changed[x.name]
	}
	text := func(name string) *string {
		if !changed[name] {
			return nil
		}
		s := f.Get(name)
		return &s
	}
	yes := func(name string) *bool {
		if !changed[name] {
			return nil
		}
		b := f.Get(name) == "1"
		return &b
	}
	in.Title, in.Note, in.Priority = text("title"), text("note"), text("priority")
	in.Everyone, in.Quiet = yes("everyone"), yes("quiet")
	if changed["date"] || changed["time"] {
		due := dueOf(f.Get("date"), f.Get("time"))
		// A new time of a whole series must not move where the series starts.
		if (in.Scope == "future" || in.Scope == "all") && !changed["date"] && f.Get("time") != "" {
			due = f.Get("time")
		}
		in.Due = &due
	}
	if changed["assignees"] {
		list := nonEmpty(f["assignees"])
		in.Assignees = &list
	}
	if changed["remind_before"] {
		list, err := numbers(f["remind_before"])
		if err != nil {
			return in, false, err
		}
		in.RemindBefore = &list
	}
	if changed["remind_at"] {
		list := nonEmpty(f["remind_at"])
		in.RemindAt = &list
	}
	if in.Repeat, err = repeatOf(f); err != nil {
		return in, false, err
	}
	if s := f.Get("rotate"); s != "" {
		b := s == "1"
		in.Rotate = &b
	}
	return in, some || in.Repeat != nil || in.Rotate != nil, nil
}

func (u *UI) todoUpdate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	t, ok := u.editable(w, r, id)
	if !ok {
		return
	}
	values := formValues(r)
	in, some, err := updateInput(t.ID, values)
	if err == nil && some {
		_, err = runOp[todo.Saved](u, r, id, "todo_update", in)
	}
	if err == nil {
		redirect(w, r, agenda.URLOf(todo.Kind, t.ID)+"?msg=saved")
		return
	}
	problem, status, ok := formProblem(err)
	if !ok {
		u.fail(w, r, id, err)
		return
	}
	var others []row
	conflict := errors.Is(err, domain.ErrVersionConflict)
	if conflict {
		if t, ok = u.editable(w, r, id); !ok {
			return
		}
		// What the person did not touch takes the stored value; what they
		// changed stays as they wrote it, to be looked at and sent again.
		now := editValues(t.Todo)
		for _, x := range editFields {
			was := values.Get("was_" + x.name)
			if joined(now[x.name]) == was {
				continue
			}
			others = append(others, row{x.label, joined(now[x.name])})
			if joined(values[x.name]) == was {
				values[x.name] = now[x.name]
			}
		}
		withWas(values, now)
		problem = i18n.T("Úkol mezitím někdo změnil. Zatím se nic neuložilo. Vaše úpravy zůstaly ve formuláři, zkontrolujte je a uložte znovu.")
	}
	f, err := u.editForm(r, id, t.Todo, values)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	f.ChangedByOthers, f.Current = conflict, others
	if !conflict {
		// Keep the version the person was editing, so that a change of somebody
		// else is still noticed.
		f.Version = in.Version
	}
	u.renderProblem(w, r, id, status, "todo_edit", i18n.T("Upravit úkol"), domain.ModTodo, problem, f)
}

// taskTemplate only fills the form in; nothing is made from it by itself.
type taskTemplate struct {
	Key, Name, About string
	fields           url.Values
}

func (t taskTemplate) values() url.Values {
	f := url.Values{}
	for k, v := range t.fields {
		f[k] = slices.Clone(v)
	}
	return f
}

var taskTemplates = []taskTemplate{
	{"odpad", i18n.T("Svoz odpadu"), i18n.T("Večer před svozem připomene přistavit popelnice. Den a týdny upravte podle svozového kalendáře obce."),
		url.Values{"title": {i18n.T("Přistavit popelnice na svoz")}, "time": {"19:00"}, "freq": {"weekly"}, "weekdays": {"tu"}}},
	{"pes", i18n.T("Péče o psa"), i18n.T("Každodenní krmení a venčení."),
		url.Values{"title": {i18n.T("Nakrmit a vyvenčit psa")}, "time": {"18:00"}, "freq": {"daily"}}},
	{"krouzky", i18n.T("Věci na kroužky"), i18n.T("Den před kroužkem připravit, co je potřeba."),
		url.Values{"title": {i18n.T("Připravit věci na kroužek")}, "time": {"19:00"}, "freq": {"weekly"}, "weekdays": {"mo"}}},
	{"prezuti", i18n.T("Přezutí pneumatik"), i18n.T("Dvakrát do roka, 1. dubna a 1. listopadu. Data si upravte."),
		url.Values{"title": {i18n.T("Přezout auto")}, "freq": {"yearly"}, "year_dates": {i18n.T("1. 4., 1. 11.")}}},
	{"filtr", i18n.T("Výměna filtru"), i18n.T("Další termín se počítá od toho, kdy jste filtr skutečně vyměnili."),
		url.Values{"title": {i18n.T("Vyměnit filtr")}, "freq": {"after_done"}, "after_n": {"3"}, "after_unit": {"months"}}},
}

func todoTemplate(key string) (taskTemplate, bool) {
	i := slices.IndexFunc(taskTemplates, func(t taskTemplate) bool { return t.Key == key })
	if i < 0 {
		return taskTemplate{}, false
	}
	return taskTemplates[i], true
}

func (u *UI) todoTemplates(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	u.render(w, r, id, http.StatusOK, "todo_templates", i18n.T("Šablony úkolů"), domain.ModTodo, taskTemplates)
}
