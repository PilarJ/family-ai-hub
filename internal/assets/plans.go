package assets

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"familyhub/internal/core"
	"familyhub/internal/czech"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/identity"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/recur"
	"familyhub/internal/todo"

	"github.com/jackc/pgx/v5"
)

func init() {
	notify.RegisterJob(notify.Job{Name: "assets.plans", Next: notify.Every(time.Hour), Run: checkAll})
	todo.OnChange(todo.Hook{Done: taskDone, Reopened: taskReopened, Open: taskOpen})
}

// Rule is when a work is due again. Every value was said by a person.
type Rule struct {
	NextDate    string   `json:"next_date,omitempty"`
	EveryMonths int      `json:"every_months,omitempty"`
	EveryDays   int      `json:"every_days,omitempty"`
	FixedDates  []string `json:"fixed_dates,omitempty"` // MM-DD, every year
	NextKm      int      `json:"next_km,omitempty"`
	EveryKm     int      `json:"every_km,omitempty"`
	NextHours   int      `json:"next_hours,omitempty"`
	EveryHours  int      `json:"every_hours,omitempty"`
	LeadDays    int      `json:"lead_days,omitempty"`
	LeadKm      int      `json:"lead_km,omitempty"`
	LeadHours   int      `json:"lead_hours,omitempty"`
}

// State is the last time it was done and the next term.
type State struct {
	BaseOn    *recur.Date `json:"base_on,omitempty"`
	BaseKm    *float64    `json:"base_km,omitempty"`
	BaseHours *float64    `json:"base_hours,omitempty"`
	BaseLog   string      `json:"base_log,omitempty"`
	DueOn     *recur.Date `json:"due_on,omitempty"`
	DueKm     *float64    `json:"due_km,omitempty"`
	DueHours  *float64    `json:"due_hours,omitempty"`
	// Off is kept only in what a record remembers of the plan before it: the
	// plan was switched off then.
	Off bool `json:"off,omitempty"`
	// Spent says that the term the rule names outright (next_date, next_km,
	// next_hours) has been met, so that only the interval counts from then on.
	SpentDate  bool `json:"spent_date,omitempty"`
	SpentKm    bool `json:"spent_km,omitempty"`
	SpentHours bool `json:"spent_hours,omitempty"`
	// MetOn is the term the last work met. Other fixed dates do not ask for that
	// occasion again.
	MetOn *recur.Date `json:"met_on,omitempty"`
}

func (r Rule) byDate() bool {
	return r.NextDate != "" || r.EveryMonths > 0 || r.EveryDays > 0 || len(r.FixedDates) > 0
}
func (r Rule) byKm() bool    { return r.NextKm > 0 || r.EveryKm > 0 }
func (r Rule) byHours() bool { return r.NextHours > 0 || r.EveryHours > 0 }
func (r Rule) repeats() bool {
	return r.EveryMonths > 0 || r.EveryDays > 0 || len(r.FixedDates) > 0 || r.EveryKm > 0 || r.EveryHours > 0
}

func (r Rule) check() error {
	bad := domain.ErrInvalid.WithMessage
	if !r.byDate() && !r.byKm() && !r.byHours() {
		return bad(i18n.T("Plán potřebuje aspoň jednu podmínku: datum, interval, kilometry nebo motohodiny. Prahy určuje uživatel, nevymýšlej je."))
	}
	if r.NextDate != "" {
		if _, err := recur.ParseDate(r.NextDate); err != nil {
			return bad(i18n.T("next_date napište jako RRRR-MM-DD."))
		}
	}
	for _, d := range r.FixedDates {
		if _, err := time.Parse("2006-01-02", "2000-"+d); err != nil {
			return bad(i18n.T("fixed_dates napište jako MM-DD, například 04-01."))
		}
	}
	if len(r.FixedDates) > 0 && (r.EveryMonths > 0 || r.EveryDays > 0) {
		return bad(i18n.T("Buď pevné termíny v roce, nebo interval od posledního provedení."))
	}
	return nil
}

// fixedAfter is the first of the yearly dates after a day.
func (r Rule) fixedAfter(d recur.Date) *recur.Date {
	var best *recur.Date
	for year := d.Year; year <= d.Year+1; year++ {
		for _, md := range r.FixedDates {
			t, err := time.Parse("2006-01-02", fmt.Sprintf("2000-%s", md))
			if err != nil {
				continue
			}
			// 29 February in a common year is 1 March.
			c := recur.DateOf(time.Date(year, t.Month(), t.Day(), 0, 0, 0, 0, time.UTC), time.UTC)
			if c.After(d) && (best == nil || c.Before(*best)) {
				best = &c
			}
		}
	}
	return best
}

func (r Rule) interval(from recur.Date) *recur.Date {
	if r.EveryMonths == 0 && r.EveryDays == 0 {
		return nil
	}
	d := recur.Interval{Months: r.EveryMonths, Days: r.EveryDays}.Next(from)
	return &d
}

func plus(base *float64, every int) *float64 {
	if base == nil || every == 0 {
		return nil
	}
	v := *base + float64(every)
	return &v
}

func explicit(v int) *float64 {
	if v == 0 {
		return nil
	}
	f := float64(v)
	return &f
}

// sameOccasion is how many days around a yearly term still mean it: a spring
// change of tyres six weeks early is this spring's.
const sameOccasion = 45

// start is the state of a new or changed plan.
func (r Rule) start(s State, today recur.Date) State {
	s.DueOn, s.DueKm, s.DueHours = nil, plus(s.BaseKm, r.EveryKm), plus(s.BaseHours, r.EveryHours)
	switch {
	case r.NextDate != "" && !s.SpentDate:
		if d, err := recur.ParseDate(r.NextDate); err == nil {
			s.DueOn = &d
		}
	case len(r.FixedDates) > 0:
		from := today.AddDays(-1)
		if s.BaseOn != nil {
			from = *s.BaseOn
		}
		if met := s.MetOn; met != nil && met.AddDays(sameOccasion).After(from) {
			from = met.AddDays(sameOccasion)
		}
		s.DueOn = r.fixedAfter(from)
	case s.BaseOn != nil:
		s.DueOn = r.interval(*s.BaseOn)
	}
	if v := explicit(r.NextKm); v != nil && !s.SpentKm {
		s.DueKm = v
	}
	if v := explicit(r.NextHours); v != nil && !s.SpentHours {
		s.DueHours = v
	}
	return s
}

// done is what a performed work tells a plan.
type done struct {
	ID        string
	On        recur.Date
	Km, Hours *float64
}

// advance counts the next term from a performed work. A yearly term follows the
// term, not the day it was done, so a late spring change leaves autumn alone.
func (r Rule) advance(s State, d done) State {
	n := State{BaseOn: &d.On, BaseKm: d.Km, BaseHours: d.Hours, BaseLog: d.ID,
		DueKm: plus(d.Km, r.EveryKm), DueHours: plus(d.Hours, r.EveryHours), SpentDate: true, SpentKm: true, SpentHours: true}
	switch {
	case len(r.FixedDates) > 0:
		term := d.On
		if s.DueOn != nil {
			term = *s.DueOn
		}
		n.MetOn = &term
		n.DueOn = r.fixedAfter(term)
		if n.DueOn != nil && !n.DueOn.After(d.On) {
			n.DueOn = r.fixedAfter(d.On)
		}
	default:
		n.DueOn = r.interval(d.On)
	}
	return n
}

// fillers say that something was done, not what.
var fillers = czech.Vector("výměna vyměnit vyměnil vyměnili měnil měnila měnili měnit udělal udělali replace replaced change changed changing did done")

// sameWork: every meaningful word of the planned work is in the performed one.
func sameWork(planned, performed string) bool {
	want := slices.DeleteFunc(czech.Vector(planned), func(t string) bool { return slices.Contains(fillers, t) })
	if len(want) == 0 {
		want = czech.Vector(planned)
	}
	have := czech.Vector(performed)
	return len(want) > 0 && !slices.ContainsFunc(want, func(t string) bool { return !slices.Contains(have, t) })
}

// Plan of maintenance.
type Plan struct {
	core.Object
	AssetID string `json:"asset_id"`
	Asset   string `json:"asset"`
	Work    string `json:"work"`
	Rule    Rule   `json:"rule"`
	State   State  `json:"next"`
	Active  bool   `json:"active"`
	// Condition: ok, soon (within 30 days), due, unknown, finished.
	Condition string `json:"condition"`
	Info      string `json:"info"` // the same in words
	// Due is the day the work is really due: the first condition reached. The
	// lead of the task is not it. Empty when the conditions name no day.
	Due    string `json:"due,omitempty"`
	TodoID string `json:"todo_id,omitempty"`
	// TaskTells: the open task names the same term, so the two are one line.
	TaskTells bool `json:"-"`

	taskApart  bool // it names another day
	todoStatus string
	reached    bool // a counter is at its threshold, set by judge
}

const planFrom = core.From + ` JOIN maintenance_plans p ON p.object_id=o.id JOIN objects ao ON ao.id=p.asset_id LEFT JOIN todos t ON t.object_id=p.todo_id `

// queryPlans is the only reader of plans. A plan is seen by who sees its asset.
func queryPlans(ctx context.Context, c *ops.Call, where string, args pgx.NamedArgs) ([]Plan, error) {
	columns := core.Columns + `, p.asset_id::text, ao.title, p.work, p.rule, p.state, p.active, ` + linkID("p.todo_id", "see_tasks") +
		`, coalesce(t.status,'')`
	all := pgx.NamedArgs{"see_tasks": seesTasks(ctx, c)}
	maps.Copy(all, args)
	rows, err := c.Tx.Query(ctx, `SELECT `+columns+planFrom+` WHERE `+core.Visible("o")+` AND (`+where+`) ORDER BY ao.title, p.work`,
		core.Args(c, all))
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (p Plan, err error) {
		err = r.Scan(append(p.Dest(), &p.AssetID, &p.Asset, &p.Work, &p.Rule, &p.State, &p.Active, &p.TodoID, &p.todoStatus)...)
		p.Object.Done(c.ID)
		return p, err
	})
	if err != nil {
		return nil, err
	}
	for i := range list {
		if err := list[i].judge(ctx, c); err != nil {
			return nil, err
		}
		if list[i].todoStatus != todo.Open {
			list[i].TodoID = ""
		}
		// Who may not read the services does not learn of one here.
		if !c.May(ctx, "service_log_list") {
			list[i].State.BaseLog = ""
		}
	}
	return list, nil
}

// judge says where a plan stands now. A value that is missing or old is an
// honest unknown, never zero.
func (p *Plan) judge(ctx context.Context, c *ops.Call) error {
	p.reached = false
	if !p.Active {
		p.Condition, p.Info = "finished", i18n.T("Plán je ukončený.")
		return nil
	}
	today := recur.DateOf(c.Now, c.Location)
	var due, soon bool
	var info, missing []string
	defer p.setDue(today)
	if p.Rule.byDate() {
		switch d := p.State.DueOn; {
		// A one-time date that was met leaves nothing to wait for.
		case d == nil && p.State.BaseOn != nil && p.Rule.EveryMonths == 0 && p.Rule.EveryDays == 0 && len(p.Rule.FixedDates) == 0:
		case d == nil:
			missing = append(missing, i18n.T("chybí datum posledního provedení"))
		default:
			info = append(info, i18n.T("do ")+czDate(*d))
			due = !d.AddDays(-p.Rule.LeadDays).After(today)
			soon = !d.AddDays(-30).After(today)
		}
	}
	for _, m := range []struct {
		metric string
		on     bool
		at     *float64
		every  int
		lead   int
		name   string
	}{{metricKm, p.Rule.byKm(), p.State.DueKm, p.Rule.EveryKm, p.Rule.LeadKm, i18n.T("tachometru")},
		{metricHours, p.Rule.byHours(), p.State.DueHours, p.Rule.EveryHours, p.Rule.LeadHours, i18n.T("motohodin")}} {
		if !m.on || m.at == nil && m.every == 0 && p.State.BaseOn != nil {
			continue
		}
		if m.at == nil {
			missing = append(missing, i18n.T("chybí stav ")+m.name+i18n.T(" při posledním provedení"))
			continue
		}
		info = append(info, i18n.T("při ")+number(*m.at)+" "+units[m.metric])
		now, err := latest(ctx, c, p.AssetID, m.metric)
		if err != nil {
			return err
		}
		switch {
		// Counters only grow, so even an old value proves a threshold crossed.
		case now != nil && now.Value >= *m.at-float64(m.lead):
			due, p.reached = true, true
		case now == nil:
			missing = append(missing, i18n.T("chybí aktuální stav ")+m.name)
		case !now.Fresh:
			missing = append(missing, i18n.T("stav ")+m.name+i18n.T(" je starý"))
		}
	}
	switch {
	case due:
		p.Condition = "due"
		// A counter came first: the date no longer says when.
		if d := p.State.DueOn; p.reached && p.Rule.byDate() && d != nil && d.After(today) {
			info[0] = i18n.T("kalendářně ") + info[0]
		}
		info = append([]string{i18n.T("čeká na provedení")}, info...)
	case len(missing) > 0:
		p.Condition = "unknown"
		info = append(info, i18n.T("neznámý stav: ")+strings.Join(missing, ", ")+i18n.T("; lze doplnit (asset_reading_add, service_log_create)"))
	case soon:
		p.Condition = "soon"
	default:
		p.Condition = "ok"
	}
	p.Info = strings.Join(info, ", ")
	return nil
}

// setDue: a day that has passed stays, a counter at its threshold means today
// at the latest, else the date of the plan.
func (p *Plan) setDue(today recur.Date) {
	d := p.State.DueOn
	if p.reached && (d == nil || d.After(today)) {
		d = &today
	}
	if d == nil || !p.Rule.byDate() && !p.reached {
		p.Due = ""
		return
	}
	p.Due = d.String()
}

func czDate(d recur.Date) string { return d.In(time.UTC).Format(i18n.T("2. 1. 2006")) }

// ownerCall acts with the rights the author of a record has now.
func ownerCall(ctx context.Context, c *ops.Call, authorID string) (*ops.Call, error) {
	id, err := identity.Load(ctx, c.Tx, authorID)
	if errors.Is(err, domain.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	id.ConnectionKind = domain.ConnSession
	return c.As(id), nil
}

// lockPlan holds the asset and then the plan for the rest of the transaction,
// always in this order.
func lockPlan(ctx context.Context, c *ops.Call, id string) (p Plan, asset core.Object, err error) {
	var assetID string
	err = c.Tx.QueryRow(ctx, `SELECT asset_id::text FROM maintenance_plans WHERE object_id=$1`, id).Scan(&assetID)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, asset, domain.ErrNotFound
	}
	if err != nil {
		return p, asset, err
	}
	if asset, err = core.LockSystem(ctx, c, assetID); err != nil {
		return p, asset, err
	}
	if p.Object, err = core.LockSystem(ctx, c, id); err != nil {
		return p, asset, err
	}
	p.AssetID, p.Asset = assetID, asset.Title
	// A new statement: what another transaction finished meanwhile is seen.
	err = c.Tx.QueryRow(ctx, `SELECT p.work, p.rule, p.state, p.active, coalesce(p.todo_id::text,''), coalesce(t.status,'')
		FROM maintenance_plans p LEFT JOIN todos t ON t.object_id=p.todo_id WHERE p.object_id=$1`, id).
		Scan(&p.Work, &p.Rule, &p.State, &p.Active, &p.TodoID, &p.todoStatus)
	return p, asset, err
}

func savePlan(ctx context.Context, c *ops.Call, p Plan) error {
	_, err := c.Tx.Exec(ctx, `UPDATE maintenance_plans SET state=$2, active=$3, todo_id=nullif($4,'')::uuid WHERE object_id=$1`,
		p.ID, p.State, p.Active, p.TodoID)
	return err
}

// check raises the one task of a plan when any of its conditions is met.
// Running it again, or twice at once, changes nothing.
func check(ctx context.Context, c *ops.Call, planID string) error {
	return checked(ctx, c, planID, false)
}

// checked is check; job says that nobody is looking: a task made after the hour
// of its reminder, such as after an outage, is then reminded of at once.
func checked(ctx context.Context, c *ops.Call, planID string, job bool) error {
	p, asset, err := lockPlan(ctx, c, planID)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil || !p.Active || asset.ArchivedAt != nil {
		return err
	}
	today := recur.DateOf(c.Now, c.Location)
	if p.TodoID != "" {
		if p.todoStatus == todo.Open {
			return align(ctx, c, p)
		}
		if p.todoStatus == todo.Done {
			return nil
		}
		// Skipped or cancelled: quiet until the next yearly term comes.
		if len(p.Rule.FixedDates) == 0 || p.State.DueOn == nil {
			return nil
		}
		next := p.Rule.fixedAfter(*p.State.DueOn)
		if next == nil || next.AddDays(-p.Rule.LeadDays).After(today) {
			return nil
		}
		// A date named once has passed with its term; a later recount does
		// not bring it back.
		p.State.DueOn, p.TodoID, p.State.SpentDate = next, "", true
		if err := savePlan(ctx, c, p); err != nil {
			return err
		}
	}
	if err := p.judge(ctx, c); err != nil {
		return err
	}
	if p.Condition != "due" || !c.ModuleOn(ctx, domain.ModTodo) {
		return nil
	}
	owner, err := ownerCall(ctx, c, p.AuthorID)
	if err != nil || owner == nil {
		return err
	}
	space, ok := owner.ID.RoleIn(p.SpaceID)
	if !ok || !space.CanWrite() {
		return nil
	}
	day, ok2, err := p.taskDay(ctx, c)
	if err != nil {
		return err
	}
	if !ok2 {
		day = today
	}
	remind, err := taskReminders(c, day)
	if err != nil {
		return err
	}
	missed := false
	if job && len(remind) == 0 && p.State.DueOn != nil && !p.State.DueOn.After(today) {
		// The Hub was off at the hour of the reminder: it is told late, or
		// shown as missed.
		remind, missed = []string{p.State.DueOn.String() + "T09:00"}, true
	}
	t, err := todo.Create(ctx, owner, todo.CreateIn{Title: p.taskTitle(), Due: day.String(), Space: space.Space.Slug,
		About: p.AssetID, Note: p.taskNote(), RemindAt: remind, Quiet: asset.Quiet || p.Quiet, CatchUp: missed})
	if err != nil {
		return err
	}
	p.TodoID = t.ID
	if err := savePlan(ctx, c, p); err != nil {
		return err
	}
	if _, err := c.Tx.Exec(ctx, `INSERT INTO maintenance_tasks(todo_id,plan_id,work,title,day) VALUES($1,$2,$3,$4,$5::text::date)`,
		t.ID, p.ID, p.Work, t.Title, day.String()); err != nil {
		return err
	}
	return core.Event(ctx, c, p.ID, "due", map[string]any{"todo": t.ID})
}

func (p Plan) taskTitle() string {
	title := []rune(p.Work + " – " + p.Asset)
	return string(title[:min(len(title), 300)])
}

var taskNotePrefix = i18n.T("Plán údržby: ")

func (p Plan) taskNote() string { return taskNotePrefix + p.Info }

// ownNote tells a note the Hub wrote, in either language of the interface.
func ownNote(note string) bool {
	return strings.HasPrefix(note, "Plán údržby: ") || strings.HasPrefix(note, "Maintenance plan: ")
}

// taskReminders: at nine on the day of the task, when that is still ahead.
func taskReminders(c *ops.Call, day recur.Date) ([]string, error) {
	at, err := recur.LocalTime(day, "09:00", c.Location)
	if err != nil || !at.After(c.Now) {
		return []string{}, err
	}
	return []string{day.String() + "T09:00"}, nil
}

// taskDay is the day the task of the plan is due, the same for a new and for a
// changed one: today once a counter is reached, whatever the date says, else the
// date while it is ahead. false: the conditions name no day.
func (p Plan) taskDay(ctx context.Context, c *ops.Call) (recur.Date, bool, error) {
	p.Active = true
	if err := p.judge(ctx, c); err != nil {
		return recur.Date{}, false, err
	}
	today := recur.DateOf(c.Now, c.Location)
	switch d := p.State.DueOn; {
	case p.reached:
		return today, true, nil
	case d != nil && d.After(today):
		return *d, true, nil
	case d != nil:
		return today, true, nil
	}
	return recur.Date{}, false, nil
}

// statement is what a task raised by a plan says.
type statement struct{ PlanID, Work, Title string }

func stated(ctx context.Context, c *ops.Call, todoID string) (s statement, ok bool, err error) {
	err = c.Tx.QueryRow(ctx, `SELECT plan_id::text, work, title FROM maintenance_tasks WHERE todo_id=$1`, todoID).
		Scan(&s.PlanID, &s.Work, &s.Title)
	if errors.Is(err, pgx.ErrNoRows) {
		return s, false, nil
	}
	return s, err == nil, err
}

// holdTasks locks the open tasks of some plans. It runs before their asset is
// locked: completing a task holds the task first.
func holdTasks(ctx context.Context, c *ops.Call, column, id string) error {
	rows, err := c.Tx.Query(ctx, `SELECT p.todo_id::text FROM maintenance_plans p JOIN todos t ON t.object_id=p.todo_id
		WHERE p.`+column+`=$1 AND t.status=$2 ORDER BY 1`, id, todo.Open)
	if err != nil {
		return err
	}
	tasks, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, task := range tasks {
		if _, err := core.LockSystem(ctx, c, task); err != nil && !errors.Is(err, domain.ErrNotFound) {
			return err
		}
	}
	return nil
}

// follow brings the open task of a changed plan up to date, so that completing
// it records the work the task names. p is the plan as it is now, was as it
// stood before.
func follow(ctx context.Context, c *ops.Call, was, p Plan) error {
	if p.TodoID == "" || p.todoStatus != todo.Open {
		return nil
	}
	_, ok, err := stated(ctx, c, p.TodoID)
	if err != nil || !ok {
		return err // somebody's own task stays as they wrote it
	}
	in := todo.UpdateIn{ID: p.TodoID}
	renamed := p.Work != was.Work || p.Asset != was.Asset
	if title := p.taskTitle(); renamed {
		in.Title = &title
	}
	day, ok, err := p.taskDay(ctx, c)
	if err != nil {
		return err
	}
	old, had, err := was.taskDay(ctx, c)
	if err != nil {
		return err
	}
	var due, hubs string
	if err := c.Tx.QueryRow(ctx, `SELECT coalesce(t.due_date::text,''), m.day::text FROM todos t JOIN maintenance_tasks m ON m.todo_id=t.object_id
		WHERE t.object_id=$1`, p.TodoID).Scan(&due, &hubs); err != nil {
		return err
	}
	// The plan names another day, or the task still stands where the Hub put it
	// and the conditions no longer do.
	if ok && (!had || old != day || due == hubs && offDay(c, due, day)) {
		text := day.String()
		remind, err := taskReminders(c, day)
		if err != nil {
			return err
		}
		in.Due, in.RemindAt = &text, &remind
	}
	if p.Quiet && !was.Quiet {
		in.Quiet = &p.Quiet
	}
	if err := p.judge(ctx, c); err != nil {
		return err
	}
	var note string
	if err := c.Tx.QueryRow(ctx, `SELECT note FROM todos WHERE object_id=$1`, p.TodoID).Scan(&note); err != nil {
		return err
	}
	// A note somebody rewrote stays theirs.
	if fresh := p.taskNote(); ownNote(note) && note != fresh {
		in.Note = &fresh
	}
	if in.Title == nil && in.Due == nil && in.Note == nil && in.Quiet == nil {
		return nil
	}
	t, err := todo.Update(ctx, c, in)
	if err != nil {
		return err
	}
	if in.Due != nil {
		if _, err := c.Tx.Exec(ctx, `UPDATE maintenance_tasks SET day=$2::text::date WHERE todo_id=$1`, p.TodoID, *in.Due); err != nil {
			return err
		}
	}
	if !renamed {
		return nil
	}
	_, err = c.Tx.Exec(ctx, `UPDATE maintenance_tasks SET work=$2, title=$3 WHERE todo_id=$1`, p.TodoID, p.Work, t.Title)
	return err
}

// followAsset carries a new name or sensitivity of an asset into the open tasks
// of its plans.
func followAsset(ctx context.Context, c *ops.Call, was, now core.Object) error {
	if was.Title == now.Title && was.Quiet == now.Quiet {
		return nil
	}
	rows, err := c.Tx.Query(ctx, `SELECT object_id::text FROM maintenance_plans WHERE asset_id=$1 AND todo_id IS NOT NULL ORDER BY 1`, now.ID)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, id := range ids {
		p, _, err := lockPlan(ctx, c, id)
		if err != nil {
			return err
		}
		old := p
		old.Asset, old.Quiet = was.Title, was.Quiet
		p.Quiet = now.Quiet || p.Quiet
		if err := follow(ctx, c, old, p); err != nil {
			return err
		}
	}
	return nil
}

// align keeps the open task of a plan on the day its conditions name, when
// what they are judged by has changed: a counter reached, or a reading that was
// a mistake. A day somebody chose stays.
func align(ctx context.Context, c *ops.Call, p Plan) error {
	day, ok, err := p.taskDay(ctx, c)
	if err != nil || !ok || !c.ModuleOn(ctx, domain.ModTodo) {
		return err
	}
	// The asset is held already, so a task somebody holds is left for next time.
	var due string
	err = c.Tx.QueryRow(ctx, `SELECT t.due_date::text FROM objects o JOIN todos t ON t.object_id=o.id JOIN maintenance_tasks m ON m.todo_id=o.id
		WHERE o.id=$1 AND t.status=$2 AND t.due_date=m.day FOR UPDATE OF o SKIP LOCKED`, p.TodoID, todo.Open).Scan(&due)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil || !offDay(c, due, day) {
		return err
	}
	return retime(ctx, c, p, day)
}

// offDay tells whether a task due on due is on another day than day. Two days
// that are not ahead say the same: it is waiting.
func offDay(c *ops.Call, due string, day recur.Date) bool {
	today := recur.DateOf(c.Now, c.Location).String()
	return due != day.String() && (due > today || day.String() > today)
}

func planIDs(ctx context.Context, c *ops.Call, where string, args ...any) ([]string, error) {
	rows, err := c.Tx.Query(ctx, `SELECT p.object_id::text FROM maintenance_plans p JOIN objects o ON o.id=p.object_id
		WHERE o.deleted_at IS NULL AND p.active AND `+where+` ORDER BY p.object_id`, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// checkAsset looks at the plans of one asset after something about it changed.
func checkAsset(ctx context.Context, c *ops.Call, assetID string) error {
	ids, err := planIDs(ctx, c, `p.asset_id=$1`, assetID)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := check(ctx, c, id); err != nil {
			return err
		}
	}
	return nil
}

// checkAll is the regular job: fresh sensor values, then the plans. One broken
// record does not stop the others.
func checkAll(ctx context.Context, c *ops.Call) error {
	if !c.ModuleOn(ctx, domain.ModAssets) {
		return nil
	}
	rows, err := c.Tx.Query(ctx, `SELECT o.id::text, o.author_id::text FROM assets a JOIN objects o ON o.id=a.object_id
		WHERE o.deleted_at IS NULL AND o.archived_at IS NULL AND (a.km_alias<>'' OR a.hours_alias<>'') ORDER BY o.id`)
	if err != nil {
		return err
	}
	type sensor struct{ ID, Author string }
	sensors, err := pgx.CollectRows(rows, pgx.RowToStructByPos[sensor])
	if err != nil {
		return err
	}
	for _, s := range sensors {
		err := c.Nested(ctx, func(c *ops.Call) error {
			owner, err := ownerCall(ctx, c, s.Author)
			if err != nil || owner == nil {
				return err
			}
			a, err := Get(ctx, owner, s.ID)
			if errors.Is(err, domain.ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			for _, m := range []string{metricKm, metricHours} {
				if _, err := pull(ctx, owner, a, m); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			slog.WarnContext(ctx, "asset sensor not read", "asset", s.ID, "err_type", fmt.Sprintf("%T", err))
		}
	}
	ids, err := planIDs(ctx, c, `true`)
	if err != nil {
		return err
	}
	var left error
	for _, id := range ids {
		if err := c.Nested(ctx, func(c *ops.Call) error { return checked(ctx, c, id, true) }); err != nil {
			slog.WarnContext(ctx, "maintenance plan not checked", "plan", id, "err_type", fmt.Sprintf("%T", err))
			left = notify.ErrRetry
		}
	}
	return left
}

// apply moves a plan by a performed work and remembers on the record where the
// plan stood, so that reopening the task or a correction can take it back.
func apply(ctx context.Context, c *ops.Call, planID string, d done) error {
	p, _, err := lockPlan(ctx, c, planID)
	if err != nil {
		return err
	}
	before := p.State
	before.Off = !p.Active
	p.State, p.TodoID = p.Rule.advance(before, d), ""
	// A plan switched off stays off; the work is recorded all the same.
	p.Active = p.Active && p.Rule.repeats()
	if err := savePlan(ctx, c, p); err != nil {
		return err
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE service_logs SET plan_id=$2, plan_before=$3 WHERE object_id=$1`, d.ID, p.ID, before); err != nil {
		return err
	}
	return core.Update(ctx, c, &p.Object, core.Change{}, "performed", map[string]any{"log": d.ID, "on": d.On.String()})
}

// planByTodo is the plan whose open task this is.
func planByTodo(ctx context.Context, c *ops.Call, todoID string) (string, error) {
	var id string
	err := c.Tx.QueryRow(ctx, `SELECT p.object_id::text FROM maintenance_plans p JOIN objects o ON o.id=p.object_id
		WHERE p.todo_id=$1 AND o.deleted_at IS NULL`, todoID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// taskDone runs once, in the transaction that completed the task. The record
// says what the task said, whatever the plan says by now.
func taskDone(ctx context.Context, c *ops.Call, t todo.Todo) error {
	current, err := planByTodo(ctx, c, t.ID)
	if err != nil {
		return err
	}
	says, raised, err := stated(ctx, c, t.ID)
	if err != nil {
		return err
	}
	on := recur.DateOf(c.Now, c.Location)
	if t.DoneOn != nil {
		on = *t.DoneOn
	}
	l := Log{DoneOn: on}
	err = c.Tx.QueryRow(ctx, `SELECT object_id::text, asset_id::text, done_on::text, work, part, odometer, hours FROM service_logs WHERE todo_id=$1`, t.ID).
		Scan(&l.ID, &l.AssetID, scanDate{&l.DoneOn}, &l.Work, &l.Part, &l.Odometer, &l.Hours)
	written := false
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		if !raised {
			return nil // an ordinary task about a thing writes no record
		}
		if err := c.Tx.QueryRow(ctx, `SELECT asset_id::text FROM maintenance_plans WHERE object_id=$1`, says.PlanID).Scan(&l.AssetID); err != nil {
			return err
		}
		asset, err := core.LockSystem(ctx, c, l.AssetID)
		if errors.Is(err, domain.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		l.Work = says.Work
		if t.Title != says.Title {
			title := []rune(strings.TrimSuffix(t.Title, " – "+asset.Title))
			l.Work = string(title[:min(len(title), 200)])
		}
		by := &core.Owner{SpaceID: asset.SpaceID, AuthorID: asset.AuthorID}
		if c.ID != nil {
			by.AuthorID = c.ID.Principal.ID
		}
		if l.ID, err = insertLog(ctx, c, l, by, t.ID, true); err != nil {
			return err
		}
		written = true
	case err != nil:
		return err
	}
	if current != "" {
		p, _, err := lockPlan(ctx, c, current)
		if err != nil {
			return err
		}
		if !written || sameWork(p.Work, l.Work) {
			if err := apply(ctx, c, current, done{ID: l.ID, On: l.DoneOn, Km: l.Odometer, Hours: l.Hours}); err != nil {
				return err
			}
			return check(ctx, c, current)
		}
		// The plan means another work by now: it has not been done.
		p.TodoID = ""
		if err := savePlan(ctx, c, p); err != nil {
			return err
		}
	}
	if !written {
		return nil
	}
	if err := moveByLog(ctx, c, l); err != nil {
		return err
	}
	return checkAsset(ctx, c, l.AssetID)
}

// taskReopened takes back what completing did to the plan. A record nobody
// touched goes away; one that somebody wrote or edited is their work and stays,
// still linked, so that completing again writes no second one.
func taskReopened(ctx context.Context, c *ops.Call, t todo.Todo) error {
	var logID, planID, assetID string
	err := c.Tx.QueryRow(ctx, `SELECT s.object_id::text, coalesce(s.plan_id::text,''), s.asset_id::text
		FROM service_logs s JOIN objects o ON o.id=s.object_id WHERE s.todo_id=$1 AND o.deleted_at IS NULL`, t.ID).
		Scan(&logID, &planID, &assetID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// Asset, plan, record. The record is judged only once it is held, so that a
	// correction or a file that came meanwhile is seen.
	if _, err := core.LockSystem(ctx, c, assetID); err != nil {
		return err
	}
	var p Plan
	if planID != "" {
		if p, _, err = lockPlan(ctx, c, planID); err != nil {
			return err
		}
	}
	o, err := core.LockSystem(ctx, c, logID)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var planNow string
	var auto bool
	var before *State
	err = c.Tx.QueryRow(ctx, `SELECT coalesce(s.plan_id::text,''), s.auto
			AND NOT EXISTS(SELECT 1 FROM files f WHERE f.object_id=s.object_id), s.plan_before
		FROM service_logs s WHERE s.object_id=$1 AND s.todo_id=$2`, logID, t.ID).Scan(&planNow, &auto, &before)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if planNow != planID {
		return domain.ErrVersionConflict // the record moved to a plan meanwhile
	}
	if planID != "" && before != nil {
		if p.TodoID != "" && p.TodoID != t.ID && p.todoStatus == todo.Open || p.State.BaseLog != logID {
			return domain.ErrStateConflict.WithMessage(i18n.T("Plán už se posunul dál, proto tenhle úkol znovu otevřít nejde. Opravte servisní záznam."))
		}
		p.State, p.TodoID, p.Active = *before, t.ID, !before.Off
		p.State.Off = false
		if p.State, err = restored(ctx, c, p, p.State); err != nil {
			return err
		}
		// A task that names another work than the plan now does is not its task.
		says, raised, err := stated(ctx, c, t.ID)
		if err != nil {
			return err
		}
		if raised && !sameWork(p.Work, says.Work) {
			p.TodoID = ""
		}
		if err := savePlan(ctx, c, p); err != nil {
			return err
		}
		if err := core.Update(ctx, c, &p.Object, core.Change{}, "reopened", map[string]any{"todo": t.ID}); err != nil {
			return err
		}
		if _, err := c.Tx.Exec(ctx, `UPDATE service_logs SET plan_id=NULL, plan_before=NULL WHERE object_id=$1`, logID); err != nil {
			return err
		}
	}
	if !auto {
		return nil
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE service_logs SET todo_id=NULL WHERE object_id=$1`, logID); err != nil {
		return err
	}
	return core.Delete(ctx, c, &o)
}

// taskOpen takes a task of a plan back: a plan has one open task of its work.
// It follows any way of reopening, also of one skipped or cancelled.
func taskOpen(ctx context.Context, c *ops.Call, t todo.Todo) error {
	says, raised, err := stated(ctx, c, t.ID)
	if err != nil || !raised {
		return err
	}
	p, _, err := lockPlan(ctx, c, says.PlanID)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil || !sameWork(p.Work, says.Work) {
		return err // a task for what the plan no longer asks stands on its own
	}
	if p.TodoID != "" && p.TodoID != t.ID && p.todoStatus == todo.Open {
		return domain.ErrStateConflict.WithMessage(i18n.T("Plán údržby už má na tuto práci nový úkol. Dokončete ten, nebo ho nejdřív zrušte."))
	}
	p.TodoID, p.todoStatus = t.ID, todo.Open
	if err := savePlan(ctx, c, p); err != nil {
		return err
	}
	// Its day may be from before a change of the plan.
	day, ok, err := p.taskDay(ctx, c)
	if err != nil || !ok || t.DueDate == nil || !offDay(c, t.DueDate.String(), day) {
		return err
	}
	return retime(ctx, c, p, day)
}

// retime moves the open task of a plan with the rights its author has now.
func retime(ctx context.Context, c *ops.Call, p Plan, day recur.Date) error {
	owner, err := ownerCall(ctx, c, p.AuthorID)
	if err != nil || owner == nil {
		return err
	}
	if space, ok := owner.ID.RoleIn(p.SpaceID); !ok || !space.CanWrite() {
		return nil
	}
	due := day.String()
	remind, err := taskReminders(c, day)
	if err != nil {
		return err
	}
	if _, err = todo.Update(ctx, owner, todo.UpdateIn{ID: p.TodoID, Due: &due, RemindAt: &remind}); err != nil {
		return err
	}
	_, err = c.Tx.Exec(ctx, `UPDATE maintenance_tasks SET day=$2::text::date WHERE todo_id=$1`, p.TodoID, due)
	return err
}

// scanDate reads a date column given as text.
type scanDate struct{ d *recur.Date }

func (s scanDate) Scan(src any) error {
	v, ok := src.(string)
	if !ok {
		return fmt.Errorf("assets: date of type %T", src)
	}
	d, err := recur.ParseDate(v)
	*s.d = d
	return err
}

// PlanIn are the conditions of a plan.
type PlanIn struct {
	NextDate    *string   `json:"next_date,omitempty" desc:"Konkrétní příští termín RRRR-MM-DD." max:"10"`
	EveryMonths *int      `json:"every_months,omitempty" desc:"Opakovat po tolika měsících od posledního provedení." min:"0" max:"600"`
	EveryDays   *int      `json:"every_days,omitempty" desc:"Opakovat po tolika dnech." min:"0" max:"3660"`
	FixedDates  *[]string `json:"fixed_dates,omitempty" desc:"Pevné termíny v roce MM-DD, například 04-01 a 11-01 pro přezutí." max:"12"`
	NextKm      *int      `json:"next_km,omitempty" desc:"Konkrétní stav tachometru pro příště." min:"0" max:"10000000"`
	EveryKm     *int      `json:"every_km,omitempty" desc:"Opakovat po tolika km." min:"0" max:"1000000"`
	NextHours   *int      `json:"next_hours,omitempty" desc:"Konkrétní stav motohodin pro příště." min:"0" max:"10000000"`
	EveryHours  *int      `json:"every_hours,omitempty" desc:"Opakovat po tolika motohodinách." min:"0" max:"1000000"`
	LeadDays    *int      `json:"lead_days,omitempty" desc:"Založit úkol tolik dní před termínem." min:"0" max:"365"`
	LeadKm      *int      `json:"lead_km,omitempty" desc:"Založit úkol tolik km před prahem." min:"0" max:"100000"`
	LeadHours   *int      `json:"lead_hours,omitempty" desc:"Založit úkol tolik motohodin před prahem." min:"0" max:"10000"`
}

func (in PlanIn) apply(r *Rule) {
	set(&r.NextDate, in.NextDate)
	set(&r.EveryMonths, in.EveryMonths)
	set(&r.EveryDays, in.EveryDays)
	set(&r.FixedDates, in.FixedDates)
	set(&r.NextKm, in.NextKm)
	set(&r.EveryKm, in.EveryKm)
	set(&r.NextHours, in.NextHours)
	set(&r.EveryHours, in.EveryHours)
	set(&r.LeadDays, in.LeadDays)
	set(&r.LeadKm, in.LeadKm)
	set(&r.LeadHours, in.LeadHours)
}

// PlanCreateIn are the parameters of a new plan.
type PlanCreateIn struct {
	Asset    string `json:"asset" desc:"ID, název nebo přezdívka majetku." max:"200"`
	Work     string `json:"work" desc:"Co se má udělat: výměna oleje, přezutí, revize kotle." max:"200"`
	LastDone string `json:"last_done,omitempty" desc:"Kdy se to dělalo naposledy (RRRR-MM-DD), když to není v záznamech." max:"10"`
	LastKm   *int   `json:"last_km,omitempty" desc:"Stav tachometru tehdy." min:"0" max:"10000000"`
	PlanIn
}

// PlanSaved is the answer of a change of a plan.
type PlanSaved struct {
	Ask
	Plan *Plan `json:"plan,omitempty"`
}

func (s PlanSaved) Text() string {
	if t := s.text(); t != "" {
		return t
	}
	return s.Plan.line()
}

func (p *Plan) line() string { return fmt.Sprintf("%s – %s: %s.", p.Asset, p.Work, p.Info) }

func getPlan(ctx context.Context, c *ops.Call, id string) (*Plan, error) {
	if !core.ValidID(id) {
		return nil, domain.ErrNotFound
	}
	list, err := queryPlans(ctx, c, `o.id=@id`, pgx.NamedArgs{"id": id})
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, domain.ErrNotFound
	}
	return &list[0], nil
}

// CreatePlan adds a plan. The last known work of the same name is its start.
func CreatePlan(ctx context.Context, c *ops.Call, in PlanCreateIn) (PlanSaved, error) {
	a, q, err := Resolve(ctx, c, in.Asset)
	if err != nil || q != nil {
		return PlanSaved{Ask: asking(q)}, err
	}
	if _, err := core.LockWritable(ctx, c, Kind, a.ID, 0); err != nil {
		return PlanSaved{}, err
	}
	var rule Rule
	in.PlanIn.apply(&rule)
	if err := rule.check(); err != nil {
		return PlanSaved{}, err
	}
	var s State
	if in.LastDone != "" {
		d, err := pastDay(c, in.LastDone)
		if err != nil {
			return PlanSaved{}, err
		}
		s.BaseOn = &d
		if in.LastKm != nil {
			v := float64(*in.LastKm)
			s.BaseKm = &v
		}
	} else {
		logs, err := queryLogs(ctx, c, `l.asset_id=@asset`, pgx.NamedArgs{"asset": a.ID})
		if err != nil {
			return PlanSaved{}, err
		}
		if i := slices.IndexFunc(logs, func(l Log) bool { return sameWork(in.Work, l.Work+" "+l.Part) }); i >= 0 {
			l := logs[i]
			s = State{BaseOn: &l.DoneOn, BaseKm: l.Odometer, BaseHours: l.Hours, BaseLog: l.ID}
		}
	}
	s = rule.start(s, recur.DateOf(c.Now, c.Location))
	o, err := core.Insert(ctx, c, core.New{Kind: KindPlan, Container: a.ID, Title: in.Work})
	if err != nil {
		return PlanSaved{}, err
	}
	if _, err := c.Tx.Exec(ctx, `INSERT INTO maintenance_plans(object_id,asset_id,work,rule,state) VALUES($1,$2,$3,$4,$5)`,
		o.ID, a.ID, o.Title, rule, s); err != nil {
		return PlanSaved{}, err
	}
	if err := check(ctx, c, o.ID); err != nil {
		return PlanSaved{}, err
	}
	p, err := getPlan(ctx, c, o.ID)
	return PlanSaved{Ask: answered, Plan: p}, err
}

// PlanUpdateIn changes a plan.
type PlanUpdateIn struct {
	ID      string  `json:"id" desc:"ID plánu."`
	Version int     `json:"version,omitempty" desc:"Verze, kterou jsi viděl. Nepovinné."`
	Work    *string `json:"work,omitempty" desc:"Nový název práce." max:"200"`
	Active  *bool   `json:"active,omitempty" desc:"false = plán ukončit."`
	PlanIn
}

// recount counts anew only what depends on something that really changed: a
// term given outright, or an interval that is not what it was.
func (in PlanUpdateIn) recount(was, r Rule, s *State, today recur.Date) (changed bool) {
	if in.NextDate != nil {
		s.SpentDate = false
	}
	if in.NextKm != nil {
		s.SpentKm = false
	}
	if in.NextHours != nil {
		s.SpentHours = false
	}
	fresh := r.start(*s, today)
	fixed := !sameDates(was.FixedDates, r.FixedDates)
	if in.NextDate != nil || r.EveryMonths != was.EveryMonths || r.EveryDays != was.EveryDays || fixed {
		due := fresh.DueOn
		// A term that was waiting and still is one of the dates has not been met,
		// however close the last performance was.
		if old := s.DueOn; in.NextDate == nil && fixed && old != nil && (s.MetOn == nil || old.After(*s.MetOn)) {
			if t := r.fixedAfter(old.AddDays(-1)); t != nil && *t == *old && (due == nil || old.Before(*due)) {
				due = old
			}
		}
		s.DueOn, changed = due, true
	}
	if in.NextKm != nil || r.EveryKm != was.EveryKm {
		s.DueKm, changed = fresh.DueKm, true
	}
	if in.NextHours != nil || r.EveryHours != was.EveryHours {
		s.DueHours, changed = fresh.DueHours, true
	}
	return changed
}

// sameDates: the order in which yearly dates are listed means nothing.
func sameDates(a, b []string) bool {
	sorted := func(s []string) []string { s = slices.Clone(s); slices.Sort(s); return slices.Compact(s) }
	return slices.Equal(sorted(a), sorted(b))
}

// corrected carries a corrected record into a plan that counts from it. Only
// what follows from a corrected value is counted again, and a term somebody has
// named since stays. before is how the plan stood when the work was recorded,
// nil for a plan that started from a record it found.
func (r Rule) corrected(s State, before *State, was, l Log, today recur.Date) State {
	var fresh State
	if before != nil {
		fresh = r.advance(*before, done{ID: l.ID, On: l.DoneOn, Km: l.Odometer, Hours: l.Hours})
	} else {
		from := s
		from.BaseOn, from.BaseKm, from.BaseHours = &l.DoneOn, l.Odometer, l.Hours
		fresh = r.start(from, today)
	}
	same := func(a, b *float64) bool { return a == b || a != nil && b != nil && *a == *b }
	if l.DoneOn != was.DoneOn {
		s.BaseOn = &l.DoneOn
		if r.NextDate == "" || s.SpentDate {
			s.DueOn, s.MetOn = fresh.DueOn, fresh.MetOn
		}
	}
	if !same(l.Odometer, was.Odometer) {
		s.BaseKm = l.Odometer
		if r.NextKm == 0 || s.SpentKm {
			s.DueKm = fresh.DueKm
		}
	}
	if !same(l.Hours, was.Hours) {
		s.BaseHours = l.Hours
		if r.NextHours == 0 || s.SpentHours {
			s.DueHours = fresh.DueHours
		}
	}
	return s
}

// remembered brings a change of the plan into the states its records keep, so
// that reopening a task does not bring back what was changed since.
func remembered(ctx context.Context, c *ops.Call, p Plan, was Rule, in PlanUpdateIn) error {
	rows, err := c.Tx.Query(ctx, `SELECT object_id::text, plan_before FROM service_logs WHERE plan_id=$1 AND plan_before IS NOT NULL`, p.ID)
	if err != nil {
		return err
	}
	type kept struct {
		ID    string
		State State
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[kept])
	if err != nil {
		return err
	}
	today := recur.DateOf(c.Now, c.Location)
	for _, k := range list {
		in.recount(was, p.Rule, &k.State, today)
		if in.Active != nil {
			k.State.Off = !*in.Active
		}
		if _, err := c.Tx.Exec(ctx, `UPDATE service_logs SET plan_before=$2 WHERE object_id=$1`, k.ID, k.State); err != nil {
			return err
		}
	}
	return nil
}

// UpdatePlan changes conditions; the next term is counted anew from the last
// performance.
func UpdatePlan(ctx context.Context, c *ops.Call, in PlanUpdateIn) (PlanSaved, error) {
	// The asset is locked before the plan, as everywhere.
	if _, err := getPlan(ctx, c, in.ID); err != nil {
		return PlanSaved{}, err
	}
	if err := holdTasks(ctx, c, "object_id", in.ID); err != nil {
		return PlanSaved{}, err
	}
	p, _, err := lockPlan(ctx, c, in.ID)
	if err != nil {
		return PlanSaved{}, err
	}
	o, err := core.LockWritable(ctx, c, KindPlan, in.ID, in.Version)
	if err != nil {
		return PlanSaved{}, err
	}
	p.Object = o
	was := p
	in.PlanIn.apply(&p.Rule)
	if err := p.Rule.check(); err != nil {
		return PlanSaved{}, err
	}
	set(&p.Work, in.Work)
	set(&p.Active, in.Active)
	changed := in.recount(was.Rule, p.Rule, &p.State, recur.DateOf(c.Now, c.Location))
	// A task put aside was for what the plan said then.
	if (changed || p.Work != was.Work) && p.todoStatus != todo.Open {
		p.TodoID = ""
	}
	if err := remembered(ctx, c, p, was.Rule, in); err != nil {
		return PlanSaved{}, err
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE maintenance_plans SET work=$2, rule=$3 WHERE object_id=$1`, p.ID, p.Work, p.Rule); err != nil {
		return PlanSaved{}, err
	}
	if err := savePlan(ctx, c, p); err != nil {
		return PlanSaved{}, err
	}
	if err := core.Update(ctx, c, &p.Object, core.Change{Title: in.Work}, "updated", map[string]any{"rule": p.Rule, "active": p.Active}); err != nil {
		return PlanSaved{}, err
	}
	if err := follow(ctx, c, was, p); err != nil {
		return PlanSaved{}, err
	}
	if err := check(ctx, c, p.ID); err != nil {
		return PlanSaved{}, err
	}
	out, err := getPlan(ctx, c, p.ID)
	return PlanSaved{Ask: answered, Plan: out}, err
}

// PlanListIn narrows the plans.
type PlanListIn struct {
	Asset    string `json:"asset,omitempty" desc:"Jen pro tento majetek (ID, název, přezdívka)." max:"200"`
	Inactive bool   `json:"inactive,omitempty" desc:"Zahrnout ukončené."`
}

// Plans is a list.
type Plans struct {
	Ask
	Items []Plan `json:"items"`
}

func (l Plans) Text() string {
	if t := l.text(); t != "" {
		return t
	}
	if len(l.Items) == 0 {
		return i18n.T("Žádné plány údržby.")
	}
	var b strings.Builder
	for i := range l.Items {
		b.WriteString(l.Items[i].line() + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// ListPlans lists plans with their condition now.
func ListPlans(ctx context.Context, c *ops.Call, in PlanListIn) (Plans, error) {
	assetID := ""
	if in.Asset != "" {
		a, q, err := Resolve(ctx, c, in.Asset)
		if err != nil || q != nil {
			return Plans{Ask: asking(q), Items: []Plan{}}, err
		}
		assetID = a.ID
	}
	items, err := queryPlans(ctx, c, `(@asset='' OR p.asset_id::text=@asset) AND (@inactive OR (p.active AND ao.archived_at IS NULL))`,
		pgx.NamedArgs{"asset": assetID, "inactive": in.Inactive})
	if items == nil {
		items = []Plan{}
	}
	return Plans{Ask: answered, Items: items}, err
}
