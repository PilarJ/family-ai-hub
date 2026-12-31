// Package todo has the tasks of people: private and shared, once or repeated.
// Work for agents is package tasks.
package todo

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/recur"

	"github.com/jackc/pgx/v5"
)

const (
	Kind       = "todo"
	KindSeries = "todo_series"

	Open      = "open"
	Done      = "done"
	Skipped   = "skipped"
	Cancelled = "cancelled"
)

func init() {
	core.Register(
		core.Kind{Name: Kind, Module: domain.ModTodo, Label: i18n.T("Úkol"), Table: "todos", URL: "/todos/", Tool: "todo_get"},
		// A series is reached through its occurrences.
		core.Kind{Name: KindSeries, Module: domain.ModTodo, Label: i18n.T("Opakování"), Table: "todo_series", URL: "/todos/series/", Needs: "todo_get",
			Refs: []string{"template.about"}},
	)
}

// Person is one of the people a task is for.
type Person struct {
	Name    string     `json:"name"`
	Display string     `json:"display_name"`
	DoneAt  *time.Time `json:"done_at,omitempty"` // when each does it alone
	id      string
}

// Todo is a task as it is returned.
type Todo struct {
	core.Object
	Status       string      `json:"status"`
	Note         string      `json:"note,omitempty"`
	Priority     string      `json:"priority"`
	DueDate      *recur.Date `json:"due_date,omitempty"` // local day
	DueAt        *time.Time  `json:"due_at,omitempty"`   // exact time, UTC
	Due          string      `json:"due"`                // as people say it
	TimeZone     string      `json:"time_zone"`
	Overdue      bool        `json:"overdue"`
	People       []Person    `json:"people"`
	Everyone     bool        `json:"everyone"` // each does it alone; otherwise one is enough
	RemindBefore []int       `json:"remind_before"`
	RemindAt     []time.Time `json:"remind_at,omitempty"`
	SeriesID     string      `json:"series_id,omitempty"`
	Occurrence   string      `json:"occurrence,omitempty"`
	Repeats      string      `json:"repeats,omitempty"` // in words
	DoneOn       *recur.Date `json:"done_on,omitempty"`
	ClosedAt     *time.Time  `json:"closed_at,omitempty"`
	ClosedBy     string      `json:"closed_by,omitempty"`

	Info string `json:"info,omitempty"` // what another module keeps about the task, as it is now
	Hint string `json:"hint,omitempty"` // what else a change concerns

	edited bool
}

const todoColumns = core.Columns + `, t.status, t.note, t.priority, t.due_date::text, t.due_at, t.tz, t.everyone, t.remind_before, t.remind_at,
	coalesce(t.series_id::text,''), coalesce(t.occurrence,''), t.edited, t.done_on::text, t.closed_at, coalesce(cb.display_name,''),
	ts.rule, ts.after_done,
	coalesce((SELECT array_agg(p.id::text ORDER BY tp.position) FROM todo_people tp JOIN principals p ON p.id=tp.principal_id WHERE tp.todo_id=t.object_id),'{}'),
	coalesce((SELECT array_agg(p.name ORDER BY tp.position) FROM todo_people tp JOIN principals p ON p.id=tp.principal_id WHERE tp.todo_id=t.object_id),'{}'),
	coalesce((SELECT array_agg(p.display_name ORDER BY tp.position) FROM todo_people tp JOIN principals p ON p.id=tp.principal_id WHERE tp.todo_id=t.object_id),'{}'),
	coalesce((SELECT array_agg(tp.done_at ORDER BY tp.position) FROM todo_people tp WHERE tp.todo_id=t.object_id),'{}')`

const todoFrom = core.From + ` JOIN todos t ON t.object_id=o.id LEFT JOIN principals cb ON cb.id=t.closed_by LEFT JOIN todo_series ts ON ts.object_id=t.series_id `

func scan(c *ops.Call, r pgx.CollectableRow) (t Todo, err error) {
	var due, doneOn *string
	var rule *recur.Series
	var after *recur.Interval
	var ids, names, shown []string
	var done []*time.Time
	if err = r.Scan(append(t.Dest(), &t.Status, &t.Note, &t.Priority, &due, &t.DueAt, &t.TimeZone, &t.Everyone, &t.RemindBefore, &t.RemindAt,
		&t.SeriesID, &t.Occurrence, &t.edited, &doneOn, &t.ClosedAt, &t.ClosedBy, &rule, &after, &ids, &names, &shown, &done)...); err != nil {
		return t, err
	}
	t.Object.Done(c.ID)
	if t.DueDate, err = date(due); err != nil {
		return t, err
	}
	if t.DoneOn, err = date(doneOn); err != nil {
		return t, err
	}
	utc(t.DueAt)
	utc(t.ClosedAt)
	for i := range t.RemindAt {
		utc(&t.RemindAt[i])
	}
	t.People = make([]Person, len(ids))
	for i := range ids {
		utc(done[i])
		t.People[i] = Person{Name: names[i], Display: shown[i], DoneAt: done[i], id: ids[i]}
	}
	switch {
	case rule != nil && rule.Rule != nil:
		t.Repeats = rule.Rule.Describe()
	case after != nil:
		t.Repeats = after.Describe()
	}
	t.words(c)
	return t, nil
}

// words fills what depends on the present moment.
func (t *Todo) words(c *ops.Call) {
	t.Due = i18n.T("bez termínu")
	t.Overdue = false
	if t.DueDate == nil {
		return
	}
	t.Due = c.When(*t.DueDate, t.DueAt)
	if t.Status == Open {
		if t.DueAt != nil {
			t.Overdue = t.DueAt.Before(c.Now)
		} else {
			t.Overdue = t.DueDate.Before(recur.DateOf(c.Now, c.Location))
		}
	}
}

func date(s *string) (*recur.Date, error) {
	if s == nil {
		return nil, nil
	}
	d, err := recur.ParseDate(*s)
	return &d, err
}

func utc(t *time.Time) {
	if t != nil {
		*t = t.UTC()
	}
}

// Text is the sentence for a person.
func (t Todo) Text() string {
	state := map[string]string{Open: "", Done: i18n.T(", hotovo"), Skipped: i18n.T(", přeskočeno"), Cancelled: i18n.T(", zrušeno")}[t.Status]
	s := fmt.Sprintf(i18n.T("Úkol „%s“, %s%s. Vidí: %s."), t.Title, t.Due, state, t.Visibility)
	if len(t.People) > 0 {
		s += i18n.T(" Pro: ") + strings.Join(t.shown(), ", ") + "."
	}
	if t.Info != "" {
		s += " " + t.Info
	}
	if t.Hint != "" {
		s += " " + t.Hint
	}
	return s
}

func (t Todo) shown() []string {
	out := make([]string, len(t.People))
	for i, p := range t.People {
		out[i] = p.Display
	}
	return out
}

func (t Todo) mine(principalID string) bool {
	if len(t.People) == 0 {
		return t.SpaceKind == domain.SpacePrivate && t.AuthorID == principalID
	}
	for _, p := range t.People {
		if p.id == principalID {
			return p.DoneAt == nil || !t.Everyone
		}
	}
	return false
}

// Get reads a task the caller can see.
func Get(ctx context.Context, c *ops.Call, id string) (Todo, error) {
	if !core.ValidID(id) {
		return Todo{}, domain.ErrNotFound
	}
	list, err := query(ctx, c, `o.id=@id`, ``, pgx.NamedArgs{"id": id})
	if err != nil {
		return Todo{}, err
	}
	if len(list) == 0 {
		return Todo{}, domain.ErrNotFound
	}
	t := list[0]
	return t, t.describe(ctx, c)
}

// describe asks the modules for what they keep about the task. It is derived at
// every reading and never stored in the note, so that it cannot grow stale.
func (t *Todo) describe(ctx context.Context, c *ops.Call) error {
	var parts []string
	for _, h := range hooks {
		if h.Info == nil {
			continue
		}
		s, err := h.Info(ctx, c, *t)
		if err != nil {
			return err
		}
		if s != "" {
			parts = append(parts, s)
		}
	}
	t.Info = strings.Join(parts, " ")
	return nil
}

// query is the only reader of tasks: visibility is in it, not in its callers.
func query(ctx context.Context, c *ops.Call, where, tail string, args pgx.NamedArgs) ([]Todo, error) {
	rows, err := c.Tx.Query(ctx, `SELECT `+todoColumns+todoFrom+` WHERE `+core.Visible("o")+` AND (`+where+`) `+tail, core.Args(c, args))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Todo, error) { return scan(c, r) })
}

// lock reads a task for a change, serialised with every other change of it.
func lock(ctx context.Context, c *ops.Call, id string, version int) (Todo, error) {
	// Everywhere the series first and its occurrences after it, so that two
	// changes of one series wait for each other instead of colliding.
	seen, err := Get(ctx, c, id)
	if err != nil {
		return Todo{}, err
	}
	if seen.SeriesID != "" {
		if _, err := core.LockSystem(ctx, c, seen.SeriesID); err != nil && !errors.Is(err, domain.ErrNotFound) {
			return Todo{}, err
		}
	}
	if _, err := core.Lock(ctx, c, Kind, id, version); err != nil {
		return Todo{}, err
	}
	t, err := Get(ctx, c, id)
	if err == nil && t.SeriesID != seen.SeriesID {
		err = domain.ErrVersionConflict // the series was split meanwhile
	}
	return t, err
}

// Lock holds a task the way every change of it does, its series first, for a
// module that changes its own records together with the task.
func Lock(ctx context.Context, c *ops.Call, id string) (Todo, error) { return lock(ctx, c, id, 0) }

// mayWork: who may complete, skip and postpone. The people of the task may,
// also a child; a shared device sees only what was published for it.
func (t Todo) mayWork(c *ops.Call) error {
	if t.Writable || t.mine(c.ID.Principal.ID) || c.ID.Principal.SharedDevice() {
		return nil
	}
	for _, p := range t.People {
		if p.id == c.ID.Principal.ID {
			return nil
		}
	}
	return domain.ErrForbidden.WithMessage(i18n.T("Tento úkol je pro někoho jiného a v tomto prostoru nemůžete měnit cizí úkoly."))
}

func (t Todo) mayEdit() error {
	if !t.Writable {
		return domain.ErrForbidden
	}
	return nil
}

// plan writes the reminders the task should have now.
func plan(ctx context.Context, c *ops.Call, t Todo) error { return planned(ctx, c, t, false) }

// planned is plan; catchUp also brings up what was due while the Hub was off.
func planned(ctx context.Context, c *ops.Call, t Todo, catchUp bool) error {
	if t.Status != Open {
		return notify.Cancel(ctx, c, t.ID, "")
	}
	recipients, err := t.recipients(ctx, c)
	if err != nil {
		return err
	}
	var plans []notify.Plan
	for _, who := range recipients {
		plans = append(plans, notify.Holding(who, t.Occurrence))
		if t.DueAt != nil {
			for _, m := range t.RemindBefore {
				// A reminder asked for at the same moment says it: one is told once.
				if slices.ContainsFunc(t.RemindAt, t.DueAt.Add(-time.Duration(m)*time.Minute).Equal) {
					continue
				}
				plans = append(plans, notify.Plan{Recipient: who, Occurrence: t.Occurrence, Key: fmt.Sprint(-m),
					At: t.DueAt.Add(-time.Duration(m) * time.Minute), Exact: m == 0, Latest: *t.DueAt, CatchUp: catchUp})
			}
		}
		for _, at := range t.RemindAt {
			plans = append(plans, notify.Plan{Recipient: who, Occurrence: t.Occurrence, Key: "at " + at.UTC().Format(time.RFC3339), At: at, Exact: true, CatchUp: catchUp})
		}
	}
	return notify.Replace(ctx, c, t.ID, Kind, plans)
}

// recipients: the people of the task who have not done it; with nobody named
// its author; a task a shared device wrote down reminds the parents.
func (t Todo) recipients(ctx context.Context, c *ops.Call) ([]string, error) {
	var out []string
	for _, p := range t.People {
		if p.DoneAt == nil {
			out = append(out, p.id)
		}
	}
	if len(t.People) > 0 {
		return out, nil
	}
	rows, err := c.Tx.Query(ctx, `SELECT p.id::text FROM memberships m JOIN principals p ON p.id=m.principal_id
		WHERE m.space_id=$1 AND m.revoked_at IS NULL AND p.status='active' AND p.profile IN ('adult','child')
		AND (p.id=$2 OR (m.role='parent' AND EXISTS(SELECT 1 FROM principals a WHERE a.id=$2 AND a.profile NOT IN ('adult','child'))))`,
		t.SpaceID, t.AuthorID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// Hook lets another module follow the end of tasks it is linked to: a service
// task writes the service done, a child's one asks for an approval. It runs in
// the same transaction.
type Hook struct {
	Done     func(ctx context.Context, c *ops.Call, t Todo) error
	Reopened func(ctx context.Context, c *ops.Call, t Todo) error
	// Skipped follows an occurrence left out; an error keeps it open.
	Skipped func(ctx context.Context, c *ops.Call, t Todo) error
	// Open follows a task that is open again, also one that was cancelled or skipped.
	Open func(ctx context.Context, c *ops.Call, t Todo) error
	// Moved follows a new term of one task. move says the caller asked for
	// what hangs on the term to move too; the hint tells them what happened.
	Moved func(ctx context.Context, c *ops.Call, t Todo, move bool) (hint string, err error)
	// Stale tells that what the task was made for is gone, though the task has
	// not heard yet: nobody is reminded of it.
	Stale func(ctx context.Context, c *ops.Call, t Todo) (bool, error)
	// Info is shown with the task and only there.
	Info func(ctx context.Context, c *ops.Call, t Todo) (string, error)
}

var hooks []Hook

// OnChange is called while the program starts.
func OnChange(h Hook) { hooks = append(hooks, h) }
