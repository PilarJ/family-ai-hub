package calendar

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/identity"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/recur"
	"familyhub/internal/todo"

	"github.com/jackc/pgx/v5"
)

const (
	// Reminders exist this far ahead; the job adds the later ones.
	remindAhead = 62
	// Occurrences this recent are planned again, for what came due while the Hub
	// was off or a refresh kept failing.
	remindBack = 7
	// A task to prepare appears this many days before the event at the latest.
	prepareAhead = 7
)

func init() {
	notify.Register(KindEvent, notify.Source{Text: noticeText, Periods: true, Act: noticeAct, ActTools: map[string]string{"snooze15": "event_get"}})
	notify.RegisterJob(notify.Job{Name: "calendar.events", Next: notify.Every(time.Hour), Steps: refreshAll, Narrows: true})
}

// refreshAll is one step for every event with something to plan. A step each:
// whoever holds the locks of many events at once, such as an import, takes them
// in another order. Within a series the order is theirs: the series, then its
// occurrence. A step that fails is reported, so that the job comes back soon.
func refreshAll(ctx context.Context, c *ops.Call) ([]func(context.Context, *ops.Call) error, error) {
	if !c.ModuleOn(ctx, domain.ModCalendar) {
		return nil, nil
	}
	// Also events with tasks still to come: what changed while the module of
	// tasks was off, a cancelled event too, is compared once it is back.
	today := recur.DateOf(c.Now, c.Location)
	rows, err := c.Tx.Query(ctx, `SELECT coalesce(e.master_id,e.object_id)::text, e.object_id::text FROM events e JOIN objects o ON o.id=e.object_id
		WHERE o.deleted_at IS NULL AND (e.status='active' AND (e.prepare OR cardinality(e.remind_before)>0)
		AND (e.span_to IS NULL OR e.span_to>=$1::text::date)
		OR EXISTS(SELECT 1 FROM event_prep p JOIN todos t ON t.object_id=p.todo_id WHERE p.event_id=e.object_id AND t.status='open'))
		ORDER BY 1, e.occurrence`, today.AddDays(-remindBack).String())
	if err != nil {
		return nil, err
	}
	var steps []func(context.Context, *ops.Call) error
	var master, id string
	if _, err := pgx.ForEachRow(rows, []any{&master, &id}, func() error {
		master, id := master, id
		steps = append(steps, func(ctx context.Context, c *ops.Call) error {
			if _, err := core.LockSystem(ctx, c, master); err != nil {
				// Deleted since it was listed: nothing to plan.
				if domain.AsError(err).Code == domain.ErrNotFound.Code {
					return nil
				}
				return err
			}
			return refresh(ctx, c, id)
		})
		return nil
	}); err != nil {
		return nil, err
	}
	return steps, nil
}

// takesPlace tells whether the event has an occurrence on the day.
func (x row) takesPlace(day string, loc *time.Location) bool {
	d, err := recur.ParseDate(day)
	if err != nil {
		return false
	}
	list, err := x.Occurrences(Window{d.AddDays(-2), d.AddDays(3), loc}, nil)
	return err == nil && slices.ContainsFunc(list, func(o Occurrence) bool { return o.Date == d })
}

// stale tells that a preparation is for what is no longer there, which the job
// may not have carried over to the task yet: nobody is to be told of it.
func stale(ctx context.Context, c *ops.Call, t todo.Todo) (bool, error) {
	var id, day string
	err := c.Tx.QueryRow(ctx, `SELECT event_id::text, day::text FROM event_prep WHERE todo_id=$1`, t.ID).Scan(&id, &day)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	ev, err := system(ctx, c, id)
	if err != nil {
		if domain.AsError(err).Code == domain.ErrNotFound.Code {
			return true, nil
		}
		return false, err
	}
	return ev.Status != Active || !ev.row.takesPlace(day, c.Location), nil
}

// refresh makes the reminders and preparation tasks of an event match it. The
// event is held first, so that nothing is planned from a state that another
// transaction is just changing.
func refresh(ctx context.Context, c *ops.Call, id string) error {
	if _, err := core.LockSystem(ctx, c, id); err != nil {
		return err
	}
	ev, err := system(ctx, c, id)
	if err != nil {
		return err
	}
	if err := plan(ctx, c, ev); err != nil {
		return err
	}
	return prepare(ctx, c, ev)
}

// refreshGone ends what hangs on an event about to be deleted.
func refreshGone(ctx context.Context, c *ops.Call, id string) error {
	ev, err := system(ctx, c, id)
	if err != nil {
		return err
	}
	ev.Status = Cancelled
	if err := notify.Cancel(ctx, c, id, ""); err != nil {
		return err
	}
	return prepare(ctx, c, ev)
}

func plan(ctx context.Context, c *ops.Call, ev Event) error {
	var plans []notify.Plan
	if ev.Status == Active {
		today := recur.DateOf(c.Now, c.Location)
		list, err := ev.row.Occurrences(Window{today.AddDays(-remindBack), today.AddDays(remindAhead), c.Location}, ev.row.overridden)
		if err != nil {
			return err
		}
		recipients := slices.Clone(ev.row.people)
		if p := ev.row.pickupID; p != "" && !slices.Contains(recipients, p) {
			recipients = append(recipients, p)
		}
		if len(recipients) == 0 {
			recipients = []string{ev.byDefault()}
		}
		for _, o := range list[:min(len(list), 100+remindBack)] {
			// A whole day has no moment to be reminded before: what is set
			// waits until there is one again.
			before := ev.row.remind
			if o.AllDay {
				before = nil
			}
			for _, who := range recipients {
				plans = append(plans, notify.Holding(who, o.Key))
				for _, m := range before {
					at := o.Start.Add(-time.Duration(m) * time.Minute)
					// Due after the last change of the event: it was wanted then,
					// so it is made up. What had passed already stays silent.
					plans = append(plans, notify.Plan{Recipient: who, Occurrence: o.Key, Key: fmt.Sprint(-m),
						At: at, Exact: true, CatchUp: at.After(ev.UpdatedAt)})
				}
			}
		}
	}
	return notify.Replace(ctx, c, ev.ID, KindEvent, plans)
}

type preparation struct {
	key, day, todoID string
	open             bool // the task is still to be done
}

// made is what the Hub writes into a preparation task.
type made struct{ title, people, due string }

// prepare keeps one task for the day before each coming occurrence. It is a
// task of the module of tasks; with that module off nothing is made. The task
// follows the event: its name, its people and its day, in every field that
// nobody has changed on the task itself.
func prepare(ctx context.Context, c *ops.Call, ev Event) error {
	today := recur.DateOf(c.Now, c.Location)
	on := ev.Status == Active && ev.row.prepare
	rows, err := c.Tx.Query(ctx, `SELECT p.occurrence, p.day::text, coalesce(p.todo_id::text,''), coalesce(t.status='open',false)
		FROM event_prep p LEFT JOIN todos t ON t.object_id=p.todo_id WHERE p.event_id=$1 ORDER BY p.day`, ev.ID)
	if err != nil {
		return err
	}
	have, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (m preparation, err error) {
		return m, r.Scan(&m.key, &m.day, &m.todoID, &m.open)
	})
	if err != nil {
		return err
	}
	if !c.ModuleOn(ctx, domain.ModTodo) {
		// The module is only away: what was made waits for it as it is. A mark
		// of sensitivity is still passed on, it loses nothing.
		if ev.sensitive() || ev.row.source != "" {
			var ids []string
			for _, m := range have {
				ids = append(ids, m.todoID)
			}
			return hush(ctx, c, ids)
		}
		return nil
	}
	once := ev.row.Rule == nil && len(ev.row.RDates) == 0
	want := map[string]recur.Date{}
	if on {
		ahead := prepareAhead
		// The task of a single event goes with it, also far ahead.
		if once && slices.ContainsFunc(have, func(m preparation) bool { return m.open || m.day > today.String() }) {
			ahead = 400
		}
		list, err := ev.row.Occurrences(Window{today.AddDays(1), today.AddDays(ahead + 1), c.Location}, ev.row.overridden)
		if err != nil {
			return err
		}
		for _, o := range list {
			if o.Date.After(today) {
				want[o.Key] = o.Date
			}
		}
	}
	if len(want) == 0 && len(have) == 0 {
		return nil
	}
	// What holds a term or a title copied from a task is made sensitive too,
	// also what was made before the copy.
	hidden := ev.sensitive() || ev.row.source != ""
	if hidden {
		var ids []string
		for _, m := range have {
			ids = append(ids, m.todoID)
		}
		if err := hush(ctx, c, ids); err != nil {
			return err
		}
	}
	// New preparations are made for the default recipient. What exists is
	// looked after by them, and when they are gone or may no longer, by whoever
	// changes the event now.
	author, err := identity.Load(ctx, c.Tx, ev.byDefault())
	if err != nil {
		if domain.AsError(err).Code != domain.ErrNotFound.Code {
			return err
		}
		author = nil // the account is gone: nobody to prepare for
	}
	var hands []*domain.Identity
	for _, id := range []*domain.Identity{author, c.ID} {
		if id != nil {
			hands = append(hands, id)
		}
	}
	var people []string
	if ev.SpaceKind != domain.SpacePrivate {
		if people, err = names(ctx, c, ev.row.people); err != nil {
			return err
		}
		slices.Sort(people)
	}
	title := strings.TrimSpace(clip(i18n.T("Příprava: ")+ev.Title, 300))
	due := func(day recur.Date) string {
		out := day.AddDays(-1).String()
		if at, err := recur.LocalTime(day.AddDays(-1), "18:00", c.Location); err == nil && at.After(c.Now) {
			out += "T18:00"
		}
		return out
	}

	// What has no occurrence of its key any more goes to one of the same day (the
	// time changed), and that of a single event to wherever the event went.
	claimed := map[string]bool{}
	for _, m := range have {
		if _, ok := want[m.key]; ok {
			claimed[m.key] = true
		}
	}
	for i, m := range have {
		if _, ok := want[m.key]; ok {
			continue
		}
		for _, key := range slices.Sorted(maps.Keys(want)) {
			// Past its old day, a task still to be done goes on with the event.
			if claimed[key] || want[key].String() != m.day && !(once && (m.open || m.day > today.String())) {
				continue
			}
			if _, err := c.Tx.Exec(ctx, `UPDATE event_prep SET occurrence=$3 WHERE event_id=$1 AND occurrence=$2`, ev.ID, m.key, key); err != nil {
				return err
			}
			have[i].key, claimed[key] = key, true
			break
		}
	}

	for _, m := range have {
		day, keep := want[m.key]
		if keep {
			delete(want, m.key)
			next := made{title: title, people: strings.Join(people, ",")}
			if day.String() != m.day {
				next.due = due(day)
			}
			if err := follow(ctx, c, hands, ev.ID, m, day, next); err != nil {
				return err
			}
			continue
		}
		// Past preparations stay as history; of what is not there they do not,
		// however it went away, also when the module of tasks was away past
		// the day.
		if m.day <= today.String() && ev.Status == Active && ev.row.takesPlace(m.day, c.Location) {
			continue
		}
		if m.todoID != "" {
			done, err := anyOf(ctx, c, hands, func(c *ops.Call) error {
				_, err := todo.Cancel(ctx, c, todo.CancelIn{ID: m.todoID})
				return err
			})
			if err != nil {
				return err
			}
			if !done {
				// Done or cancelled by somebody, or no longer theirs to cancel:
				// the link stays, so that the same is not prepared twice.
				continue
			}
		}
		if _, err := c.Tx.Exec(ctx, `DELETE FROM event_prep WHERE event_id=$1 AND occurrence=$2`, ev.ID, m.key); err != nil {
			return err
		}
	}
	for key, day := range want {
		if author == nil {
			break
		}
		in := todo.CreateIn{Title: title, Due: due(day), Space: ev.Space, Quiet: hidden, About: ev.ID, Assignees: people}
		tag, err := c.Tx.Exec(ctx, `INSERT INTO event_prep(event_id,occurrence,day,made_title,made_people,made_due)
			VALUES($1,$2,$3::text::date,$4,$5,$6) ON CONFLICT DO NOTHING`, ev.ID, key, day.String(), title, strings.Join(people, ","), in.Due)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			continue
		}
		var id string
		err = c.Nested(ctx, func(c *ops.Call) error {
			t, err := todo.Create(ctx, c.As(author), in)
			id = t.ID
			return err
		})
		if err != nil {
			if domain.AsError(err).Status >= 500 {
				return err
			}
			continue // the author may no longer write there
		}
		if _, err := c.Tx.Exec(ctx, `UPDATE event_prep SET todo_id=$3 WHERE event_id=$1 AND occurrence=$2`, ev.ID, key, id); err != nil {
			return err
		}
	}
	return nil
}

// anyOf does f as the first of the identities that may; false when none may.
func anyOf(ctx context.Context, c *ops.Call, ids []*domain.Identity, f func(*ops.Call) error) (bool, error) {
	for _, id := range ids {
		err := c.Nested(ctx, func(c *ops.Call) error { return f(c.As(id)) })
		if err == nil {
			return true, nil
		}
		if domain.AsError(err).Status >= 500 {
			return false, err
		}
	}
	return false, nil
}

// follow brings an open preparation task up to its event, field by field: only
// one that still says what the Hub wrote there is written again. next.due is
// empty while the day stays.
func follow(ctx context.Context, c *ops.Call, hands []*domain.Identity, eventID string, m preparation, day recur.Date, next made) error {
	var was made
	if err := c.Tx.QueryRow(ctx, `UPDATE event_prep SET day=$3::text::date WHERE event_id=$1 AND occurrence=$2
		RETURNING made_title, made_people, made_due`, eventID, m.key, day.String()).Scan(&was.title, &was.people, &was.due); err != nil {
		return err
	}
	if next.due == "" {
		next.due = was.due
	}
	if m.todoID == "" || next == was {
		return nil
	}
	done, err := anyOf(ctx, c, hands, func(as *ops.Call) error {
		t, err := todo.Get(ctx, as, m.todoID)
		if err != nil || t.Status != todo.Open {
			return err
		}
		var people []string
		for _, p := range t.People {
			people = append(people, p.Name)
		}
		slices.Sort(people)
		has := made{title: t.Title, people: strings.Join(people, ",")}
		if t.DueDate != nil {
			has.due = t.DueDate.String()
		}
		if t.DueAt != nil {
			has.due += "T" + t.DueAt.In(c.Location).Format("15:04")
		}
		in := todo.UpdateIn{ID: t.ID, Version: t.Version}
		if next.title != was.title && has.title == was.title {
			in.Title = &next.title
		}
		if next.people != was.people && has.people == was.people {
			list := []string{}
			if next.people != "" {
				list = strings.Split(next.people, ",")
			}
			in.Assignees = &list
		}
		if next.due != was.due && has.due == was.due {
			in.Due = &next.due
		}
		if in.Title == nil && in.Assignees == nil && in.Due == nil {
			return nil
		}
		_, err = todo.Update(ctx, as, in)
		return err
	})
	if err != nil || !done {
		return err // not done: deleted, or nobody of them may write there
	}
	_, err = c.Tx.Exec(ctx, `UPDATE event_prep SET made_title=$3, made_people=$4, made_due=$5 WHERE event_id=$1 AND occurrence=$2`,
		eventID, m.key, next.title, next.people, next.due)
	return err
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// hush marks tasks sensitive: what was made from a sensitive source is so too.
// It never takes the mark away.
func hush(ctx context.Context, c *ops.Call, todoIDs []string) error {
	yes := true
	for _, id := range todoIDs {
		if id == "" {
			continue
		}
		o, err := core.LockSystem(ctx, c, id)
		if err != nil {
			if domain.AsError(err).Code == domain.ErrNotFound.Code {
				continue
			}
			return err
		}
		if o.Quiet {
			continue
		}
		if err := core.Update(ctx, c, &o, core.Change{Quiet: &yes}, "updated", nil); err != nil {
			return err
		}
	}
	return nil
}

// hushPrepared is hush for everything prepared from a calendar. It locks only
// the tasks: the caller holds the calendar, and writers of events wait for that.
func hushPrepared(ctx context.Context, c *ops.Call, calendarID string) error {
	rows, err := c.Tx.Query(ctx, `SELECT p.todo_id::text FROM event_prep p JOIN events e ON e.object_id=p.event_id
		WHERE e.calendar_id=$1 AND p.todo_id IS NOT NULL ORDER BY 1`, calendarID)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	return hush(ctx, c, ids)
}

// names are the logins of people who still have an account.
func names(ctx context.Context, c *ops.Call, ids []string) ([]string, error) {
	rows, err := c.Tx.Query(ctx, `SELECT name FROM principals WHERE id=ANY($1::uuid[]) AND status='active'`, ids)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// noticeText runs as the recipient, so a right taken away silences the reminder.
func noticeText(ctx context.Context, c *ops.Call, n notify.Notice) (notify.Message, bool, error) {
	ev, err := Get(ctx, c, n.ObjectID)
	if err != nil {
		if domain.AsError(err).Code == domain.ErrNotFound.Code {
			return notify.Message{}, false, nil
		}
		return notify.Message{}, false, err
	}
	o, ok := ev.row.At(n.Occurrence, c.Location)
	if ev.Status != Active || !ok || slices.Contains(ev.row.overridden, n.Occurrence) {
		return notify.Message{}, false, nil
	}
	// The task of the blocked time may remind at this very moment already. Only
	// a reminder that reaches the recipient counts. One that was delivered did;
	// one still waiting will only for who may read the task, with the module of
	// tasks on, and only then is ev.TodoID set.
	if ev.row.todoID != "" {
		doubled, err := notify.OnTime(ctx, c, ev.row.todoID, n, ev.TodoID == "")
		if err != nil {
			return notify.Message{}, false, err
		}
		if doubled {
			return notify.Message{}, false, nil
		}
	}
	ev.show(c, o)
	text := []string{i18n.T("Začátek: ") + ev.When}
	if ev.Place != "" {
		text = append(text, i18n.T("Místo: ")+ev.Place)
	}
	if ev.Pickup != "" {
		text = append(text, i18n.T("Vyzvedává: ")+ev.Pickup)
	}
	public := ev.SpaceKind == domain.SpaceFamily && !ev.sensitive()
	if public && ev.row.source != "" {
		// A phone is told through a Home Assistant other people use: what was
		// copied from a task goes there only when the task itself could.
		if err := c.Tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM objects o JOIN spaces s ON s.id=o.space_id
			LEFT JOIN objects k ON k.id=o.container_id WHERE o.id=$1 AND o.deleted_at IS NULL
			AND s.kind='family' AND NOT o.quiet AND NOT coalesce(k.quiet,false))`, ev.row.source).Scan(&public); err != nil {
			return notify.Message{}, false, err
		}
	}
	return notify.Message{Title: ev.Title, Body: strings.Join(text, "\n"), URL: core.KindOf(KindEvent).URL + ev.ID,
		Public:  public,
		Actions: []notify.Action{{Name: "snooze15", Label: i18n.T("Odložit 15 minut")}}}, true, nil
}

func noticeAct(ctx context.Context, c *ops.Call, n notify.Notice, action string) error {
	if action != "snooze15" {
		return domain.ErrInvalid.WithMessage(i18n.T("Neznámá akce upozornění."))
	}
	return notify.Snooze(ctx, c, n.ObjectID, KindEvent, n.Occurrence, n.Recipient, c.Now.Add(15*time.Minute))
}
