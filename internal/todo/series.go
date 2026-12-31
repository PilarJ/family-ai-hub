package todo

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"time"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/identity"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/recur"

	"github.com/jackc/pgx/v5"
)

// Occurrences of a fixed series exist this far ahead, and always at least the
// next one. More are computed when their time comes.
const (
	ahead    = 62 * 24 * time.Hour
	refill   = 31 * 24 * time.Hour
	maxAhead = 100
)

func init() {
	notify.RegisterJob(notify.Job{Name: "todo.series", Next: notify.Every(time.Hour), Run: refillAll, Narrows: true})
}

type series struct {
	object    core.Object
	rule      *recur.Series
	after     *recur.Interval
	tpl       Template
	turn      int
	generated *time.Time
	ended     *time.Time
	moved     *recur.Date // the day an edit gave the series explicitly
	// refit are waiting occurrences an edit of the series brings up to date. They
	// keep their ID, files and history; those left at the end are taken away.
	refit map[string]bool
	// kept are occurrences among them that stay; each holds its turn.
	kept map[string]bool
	// keep leaves the people of an occurrence brought up to date as they are.
	keep bool
}

// lead is the longest reminder ahead: occurrences have to exist before it.
func (s *series) lead() time.Duration {
	return time.Duration(slices.Max(append([]int{0}, s.tpl.RemindBefore...))) * time.Minute
}

// startSeries stores the repetition and makes its first occurrences.
func startSeries(ctx context.Context, c *ops.Call, o core.Object, tpl Template, r Repeat, d *due) (Todo, error) {
	rule, after, err := r.parts()
	if err != nil {
		return Todo{}, err
	}
	if d == nil {
		loc, err := zone(c, tpl.TZ)
		if err != nil {
			return Todo{}, err
		}
		d = &due{day: recur.DateOf(c.Now, loc)}
	}
	s := series{object: o, tpl: tpl, after: after}
	if rule != nil {
		s.rule = &recur.Series{Start: d.day, Time: tpl.Time, TZ: tpl.TZ, Rule: rule}
	} else if err := d.future(c); err != nil {
		return Todo{}, err
	}
	if _, err := c.Tx.Exec(ctx, `INSERT INTO todo_series(object_id,rule,after_done,template) VALUES($1,$2,$3,$4)`, o.ID, s.rule, s.after, s.tpl); err != nil {
		return Todo{}, err
	}
	var first Todo
	if after != nil {
		first, err = s.occurrence(ctx, c, recur.Occurrence{Key: key(d.day, tpl.Time), Date: d.day}, d)
	} else {
		first, err = s.generate(ctx, c)
		if err == nil && first.ID == "" {
			err = domain.ErrInvalid.WithMessage(i18n.T("Opakování nemá žádný budoucí výskyt. Zkontrolujte dny a konec série."))
		}
	}
	return first, err
}

func key(d recur.Date, clock string) string {
	if clock == "" {
		return d.String()
	}
	return d.String() + "T" + clock
}

// lockSeries holds the series for the rest of the transaction: the job, two
// people and an edit cannot make its occurrences at once.
func lockSeries(ctx context.Context, c *ops.Call, id string) (s series, err error) {
	if s.object, err = core.LockSystem(ctx, c, id); err != nil {
		return s, err
	}
	err = c.Tx.QueryRow(ctx, `SELECT rule, after_done, template, turn, generated_to, ended_at FROM todo_series WHERE object_id=$1`, id).
		Scan(&s.rule, &s.after, &s.tpl, &s.turn, &s.generated, &s.ended)
	return s, err
}

// generate makes the missing occurrences of a fixed series and returns the
// first new one. Running it again changes nothing.
func (s *series) generate(ctx context.Context, c *ops.Call) (first Todo, err error) {
	if s.rule == nil || s.ended != nil {
		return first, nil
	}
	loc, err := time.LoadLocation(s.rule.TZ)
	if err != nil {
		return first, err
	}
	from := recur.DateOf(c.Now, loc).In(loc)
	if s.rule.Time != "" {
		from = c.Now
	}
	carriesOn := s.generated != nil
	if carriesOn {
		from = *s.generated // also what fell due while the Hub was off
	}
	to := c.Now.Add(ahead + s.lead())
	list := []recur.Occurrence{}
	if from.Before(to) {
		if list, err = s.rule.Between(from, to, maxAhead); err != nil {
			return first, err
		}
	}
	if len(list) == maxAhead {
		to = list[maxAhead-1].At.Add(time.Second)
	}
	if len(list) == 0 {
		var waiting bool
		if err := c.Tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM todos WHERE series_id=$1 AND status='open' AND due_date >= $2::text::date
			AND NOT object_id::text=ANY($3::text[]))`, s.object.ID, recur.DateOf(c.Now, loc).String(), slices.AppendSeq([]string{}, maps.Keys(s.refit))).Scan(&waiting); err != nil {
			return first, err
		}
		if !waiting {
			next, ok, err := s.rule.Next(later(from, to).Add(-time.Second))
			if err != nil {
				return first, err
			}
			if ok {
				list, to = append(list, next), next.At.Add(time.Second)
			}
		}
	}
	for _, o := range list {
		d := &due{day: o.Date, time: s.rule.Time}
		if !o.AllDay {
			at := o.At
			d.at = &at
		}
		t, err := s.occurrence(ctx, c, o, d)
		if err != nil {
			return first, err
		}
		if carriesOn && t.Status == Open && t.DueAt != nil {
			if err := planned(ctx, c, t, true); err != nil {
				return first, err
			}
		}
		if first.ID == "" {
			first = t
		}
	}
	if s.generated == nil || to.After(*s.generated) {
		s.generated = &to
	}
	_, err = c.Tx.Exec(ctx, `UPDATE todo_series SET generated_to=$2, turn=$3 WHERE object_id=$1`, s.object.ID, s.generated, s.turn)
	return first, err
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// occurrence makes one task of the series unless that day has one already.
func (s *series) occurrence(ctx context.Context, c *ops.Call, o recur.Occurrence, d *due) (Todo, error) {
	// A day may hold more than one after an interval: the waiting one stands for it.
	var have, number string
	var taken bool
	err := c.Tx.QueryRow(ctx, `SELECT t.object_id::text, split_part(t.occurrence,'#',2),
			EXISTS(SELECT 1 FROM todos x WHERE x.series_id=$1 AND x.object_id<>t.object_id AND left(x.occurrence,10)=left($2,10) AND split_part(x.occurrence,'#',2)='')
		FROM todos t WHERE t.series_id=$1 AND left(t.occurrence,10)=left($2,10)
		ORDER BY t.object_id::text=ANY($3::text[]) DESC, t.status='open' DESC, t.occurrence LIMIT 1`,
		s.object.ID, o.Key, slices.AppendSeq([]string{}, maps.Keys(s.refit))).Scan(&have, &number, &taken)
	if err == nil && !s.refit[have] {
		if s.kept[have] {
			delete(s.kept, have)
			if s.tpl.Rotate {
				s.turn++
			}
		}
		return reload(ctx, c, have)
	}
	if err == nil {
		delete(s.refit, have)
		tpl, err := s.next(ctx, c)
		if err != nil {
			return Todo{}, err
		}
		if tpl, err = s.asBefore(ctx, c, have, tpl); err != nil {
			return Todo{}, err
		}
		if taken {
			o.Key += "#" + number
		}
		return apply(ctx, c, have, tpl, d, o.Key)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Todo{}, err
	}
	return s.create(ctx, c, o, d)
}

// create makes a new task of the series.
func (s *series) create(ctx context.Context, c *ops.Call, o recur.Occurrence, d *due) (Todo, error) {
	tpl, err := s.next(ctx, c)
	if err != nil {
		return Todo{}, err
	}
	obj, err := core.Insert(ctx, c, core.New{Kind: Kind, Title: tpl.Title, Body: tpl.Note, Quiet: tpl.Quiet,
		By: &core.Owner{SpaceID: s.object.SpaceID, AuthorID: s.object.AuthorID}})
	if err != nil {
		return Todo{}, err
	}
	if err := about(ctx, c, obj.ID, tpl); err != nil {
		return Todo{}, err
	}
	return insert(ctx, c, obj, tpl, d, nil, s.object.ID, o.Key)
}

// next is what the next occurrence looks like; with rotation it takes a turn.
func (s *series) next(ctx context.Context, c *ops.Call) (tpl Template, err error) {
	tpl = s.tpl
	if tpl.People, err = s.stillThere(ctx, c); err != nil {
		return tpl, err
	}
	if tpl.Rotate && len(tpl.People) > 0 {
		tpl.People = []string{tpl.People[s.turn%len(tpl.People)]}
		s.turn++
	}
	tpl.Everyone = tpl.Everyone && len(tpl.People) > 0
	return tpl, nil
}

// asBefore keeps who an occurrence was given to when the edit is not about
// that. Who has lost the space is left out all the same.
func (s *series) asBefore(ctx context.Context, c *ops.Call, id string, tpl Template) (Template, error) {
	if !s.keep {
		return tpl, nil
	}
	rows, err := c.Tx.Query(ctx, `SELECT principal_id::text FROM todo_people WHERE todo_id=$1 ORDER BY position`, id)
	if err != nil {
		return tpl, err
	}
	had, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return tpl, err
	}
	readers, err := core.Readers(ctx, &ops.Call{Tx: c.Tx, Now: c.Now}, s.object.SpaceID)
	if err != nil {
		return tpl, err
	}
	stays := slices.DeleteFunc(slices.Clone(had), func(id string) bool {
		return !slices.ContainsFunc(readers, func(p core.Person) bool { return p.ID == id })
	})
	if len(stays) > 0 || len(had) == 0 {
		tpl.People = stays
		tpl.Everyone = s.tpl.Everyone && len(stays) > 0
	}
	return tpl, nil
}

// apply gives a waiting occurrence the present look and day of its series.
func apply(ctx context.Context, c *ops.Call, id string, tpl Template, d *due, key string) (Todo, error) {
	o, err := core.LockSystem(ctx, c, id)
	if err != nil {
		return Todo{}, err
	}
	var was string
	if err := c.Tx.QueryRow(ctx, `SELECT coalesce(occurrence,'') FROM todos WHERE object_id=$1`, id).Scan(&was); err != nil {
		return Todo{}, err
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE todos SET note=$2, priority=$3, due_date=$4::text::date, due_at=$5, tz=$6, everyone=$7, remind_before=$8, occurrence=$9
		WHERE object_id=$1`, id, tpl.Note, tpl.Priority, d.day.String(), d.at, tpl.TZ, tpl.Everyone, tpl.RemindBefore, key); err != nil {
		return Todo{}, err
	}
	if err := notify.Renumbered(ctx, c, id, was, key); err != nil {
		return Todo{}, err
	}
	if err := setPeople(ctx, c, id, tpl.People); err != nil {
		return Todo{}, err
	}
	if err := core.Update(ctx, c, &o, core.Change{Title: &tpl.Title, Body: &tpl.Note, Quiet: &tpl.Quiet}, bySeries, nil); err != nil {
		return Todo{}, err
	}
	t, err := reload(ctx, c, id)
	if err != nil {
		return t, err
	}
	return t, plan(ctx, c, t)
}

// bySeries is the event of a change that came from the series.
const bySeries = "updated.series"

func about(ctx context.Context, c *ops.Call, id string, tpl Template) error {
	if tpl.About != "" {
		// Already checked when the series was made; the record may be gone since.
		if _, err := c.Tx.Exec(ctx, `INSERT INTO object_links(from_id,to_id,relation,created_at)
			SELECT $1, id, 'about', $3 FROM objects WHERE id=$2 AND deleted_at IS NULL ON CONFLICT DO NOTHING`, id, tpl.About, c.Now); err != nil {
			return err
		}
	}
	return nil
}

// stillThere leaves out people who lost the space meanwhile.
func (s *series) stillThere(ctx context.Context, c *ops.Call) ([]string, error) {
	readers, err := core.Readers(ctx, &ops.Call{Tx: c.Tx, Now: c.Now}, s.object.SpaceID)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, id := range s.tpl.People {
		if slices.ContainsFunc(readers, func(p core.Person) bool { return p.ID == id }) {
			out = append(out, id)
		}
	}
	return out, nil
}

// nextAfter continues the series after an occurrence was done or skipped.
func nextAfter(ctx context.Context, c *ops.Call, t Todo, on recur.Date) error {
	s, err := lockSeries(ctx, c, t.SeriesID)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil || s.ended != nil {
		return err
	}
	if s.after == nil {
		_, err := s.generate(ctx, c)
		return err
	}
	loc, err := time.LoadLocation(s.tpl.TZ)
	if err != nil {
		return err
	}
	d := &due{day: s.after.Next(on), time: s.tpl.Time}
	// Written down long after it was done: the next one is due at once, today.
	if today := recur.DateOf(c.Now, loc); d.day.Before(today) {
		d.day = today
	}
	if d.time != "" {
		at, err := recur.LocalTime(d.day, d.time, loc)
		if err != nil {
			return err
		}
		d.at = &at
	}
	// One open occurrence at a time. Its day says nothing about which one it is:
	// done early, the next one may fall on the day of the one just done.
	var waiting bool
	if err := c.Tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM todos WHERE series_id=$1 AND status='open')`, t.SeriesID).Scan(&waiting); err != nil || waiting {
		return err
	}
	occurrence, err := s.freeKey(ctx, c, d)
	if err != nil {
		return err
	}
	next, err := s.create(ctx, c, recur.Occurrence{Key: occurrence, Date: d.day}, d)
	if err != nil {
		return err
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE todos SET follows=$2 WHERE object_id=$1`, next.ID, t.ID); err != nil {
		return err
	}
	_, err = c.Tx.Exec(ctx, `UPDATE todo_series SET turn=$2 WHERE object_id=$1`, t.SeriesID, s.turn)
	return err
}

// freeKey is the identity of a new occurrence of an interval: its day, numbered
// when the series has had that day already.
func (s *series) freeKey(ctx context.Context, c *ops.Call, d *due) (string, error) {
	for n := 1; ; n++ {
		suffix, occurrence := "", key(d.day, d.time)
		if n > 1 {
			suffix = strconv.Itoa(n)
			occurrence += "#" + suffix
		}
		var taken bool
		err := c.Tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM todos WHERE series_id=$1 AND left(occurrence,10)=$2 AND split_part(occurrence,'#',2)=$3)`,
			s.object.ID, d.day.String(), suffix).Scan(&taken)
		if err != nil || !taken {
			return occurrence, err
		}
	}
}

// withdrawNext takes back the open follow-up of an interval when the occurrence
// before it is reopened: only one may wait. One that was done meanwhile stays,
// and then the older cannot be opened again.
func withdrawNext(ctx context.Context, c *ops.Call, t Todo) error {
	if t.SeriesID == "" || t.Status == Cancelled {
		return nil
	}
	s, err := lockSeries(ctx, c, t.SeriesID)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil || s.after == nil {
		return err
	}
	rows, err := c.Tx.Query(ctx, `WITH RECURSIVE later(id) AS (
			SELECT object_id FROM todos WHERE follows=$2
			UNION SELECT n.object_id FROM todos n JOIN later ON n.follows=later.id)
		SELECT object_id::text, status, edited,
			EXISTS(SELECT 1 FROM todo_people p WHERE p.todo_id=object_id AND p.done_at IS NOT NULL),
			object_id IN (SELECT id FROM later) FROM todos
		WHERE series_id=$1 AND object_id<>$2 AND (status='open' OR object_id IN (SELECT id FROM later)) ORDER BY occurrence`,
		t.SeriesID, t.ID)
	if err != nil {
		return err
	}
	type follow struct {
		ID, Status string
		Edited     bool
		Started    bool
		Follows    bool // made by closing this one, or one after it
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[follow])
	if err != nil {
		return err
	}
	for _, f := range list {
		if !f.Follows {
			return domain.ErrStateConflict.WithMessage(i18n.T("V opakování už čeká jiný výskyt. Nejdřív ho dokončete nebo přeskočte."))
		}
		if f.Started && f.Status == Open {
			return domain.ErrStateConflict.WithMessage(i18n.T("Další výskyt už někdo zčásti splnil, proto tenhle znovu otevřít nejde."))
		}
		if f.Status == Done {
			return domain.ErrStateConflict.WithMessage(i18n.T("Další výskyt už je hotový, proto tenhle znovu otevřít nejde. Založte nový úkol."))
		}
		if f.Edited && !t.Writable {
			return domain.ErrForbidden.WithMessage(i18n.T("Další výskyt už někdo upravil. Znovu otevřít tenhle může jen ten, kdo smí úkoly měnit."))
		}
	}
	if len(list) == 0 {
		return nil
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE todo_series SET turn=greatest(turn-1,0) WHERE object_id=$1`, t.SeriesID); err != nil {
		return err
	}
	var open []string
	for _, f := range list {
		if f.Status == Open {
			open = append(open, f.ID)
		}
	}
	return retire(ctx, c, open, true)
}

// waiting are open occurrences from a day on that follow the series: nobody
// changed them on their own or did a part of them.
func (s *series) waiting(ctx context.Context, c *ops.Call, from string) (map[string]bool, error) {
	rows, err := c.Tx.Query(ctx, `SELECT t.object_id::text FROM todos t WHERE t.series_id=$1 AND t.status='open' AND t.occurrence>=$2 AND NOT t.edited
		AND NOT EXISTS (SELECT 1 FROM todo_people p WHERE p.todo_id=t.object_id AND p.done_at IS NOT NULL)`, s.object.ID, from)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[string])
	out := map[string]bool{}
	for _, id := range list {
		out[id] = true
	}
	return out, err
}

// between are the occurrences from the first prepared anew on that are not
// prepared again.
func (s *series) between(ctx context.Context, c *ops.Call) (map[string]bool, error) {
	ids := slices.AppendSeq([]string{}, maps.Keys(s.refit))
	rows, err := c.Tx.Query(ctx, `SELECT object_id::text FROM todos WHERE series_id=$1 AND NOT object_id::text=ANY($2::text[])
		AND occurrence >= (SELECT min(occurrence) FROM todos WHERE object_id::text=ANY($2::text[]))`, s.object.ID, ids)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[string])
	out := map[string]bool{}
	for _, id := range list {
		out[id] = true
	}
	return out, err
}

// others are the open occurrences besides t, all of which go when the series
// turns into an interval, and the first of them. One somebody has partly done
// stops that.
func (s *series) others(ctx context.Context, c *ops.Call, t Todo) (list map[string]bool, first string, err error) {
	rows, err := c.Tx.Query(ctx, `SELECT t.object_id::text, EXISTS (SELECT 1 FROM todo_people p WHERE p.todo_id=t.object_id AND p.done_at IS NOT NULL)
		FROM todos t WHERE t.series_id=$1 AND t.status='open' AND t.object_id<>$2 ORDER BY t.occurrence`, s.object.ID, t.ID)
	if err != nil {
		return nil, "", err
	}
	list = map[string]bool{}
	var id string
	var started, partly bool
	if _, err := pgx.ForEachRow(rows, []any{&id, &started}, func() error {
		if first == "" {
			first = id
		}
		list[id], partly = true, partly || started
		return nil
	}); err != nil {
		return nil, "", err
	}
	if partly {
		return nil, "", domain.ErrStateConflict.WithMessage(i18n.T("Jeden z otevřených výskytů už někdo zčásti splnil. Nejdřív ho dokončete nebo přeskočte."))
	}
	return list, first, nil
}

// retire takes open occurrences away. One that was only prepared disappears; one
// with a file, a note in its history or a link stays as cancelled. free gives
// its day back to the series.
func retire(ctx context.Context, c *ops.Call, list []string, free bool) error {
	if len(list) == 0 {
		return nil
	}
	slices.Sort(list)
	// A reminder may be going out right now: its result is waited for, and the
	// records are held first, as everywhere.
	for _, q := range []string{`SELECT 1 FROM objects WHERE id=ANY($1::uuid[]) ORDER BY id FOR UPDATE`,
		`SELECT 1 FROM notices WHERE object_id=ANY($1::uuid[]) ORDER BY id FOR UPDATE`} {
		if _, err := c.Tx.Exec(ctx, q, list); err != nil {
			return err
		}
	}
	if _, err := c.Tx.Exec(ctx, `DELETE FROM objects o WHERE o.id=ANY($1::uuid[])
		AND NOT EXISTS (SELECT 1 FROM files f WHERE f.object_id=o.id)
		AND NOT EXISTS (SELECT 1 FROM object_links l WHERE l.to_id=o.id)
		AND NOT EXISTS (SELECT 1 FROM notices n WHERE n.object_id=o.id AND (n.state NOT IN ('planned','cancelled') OR n.sent_at IS NOT NULL OR n.key='snooze'))
		AND NOT EXISTS (SELECT 1 FROM object_events e WHERE e.object_id=o.id AND e.action NOT IN ('created',$2))
		AND NOT EXISTS (SELECT 1 FROM todo_people p WHERE p.todo_id=o.id AND p.done_at IS NOT NULL)`, list, bySeries); err != nil {
		return err
	}
	for _, id := range list {
		o, err := core.LockSystem(ctx, c, id)
		if errors.Is(err, domain.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		var by *string
		if c.ID != nil {
			by = &c.ID.Principal.ID
		}
		if _, err := c.Tx.Exec(ctx, `UPDATE todos SET status='cancelled', closed_at=$2, closed_by=$3,
			series_id=CASE WHEN $4 THEN NULL ELSE series_id END WHERE object_id=$1`, id, c.Now, by, free); err != nil {
			return err
		}
		if err := core.Update(ctx, c, &o, core.Change{}, Cancelled, nil); err != nil {
			return err
		}
		if err := notify.Cancel(ctx, c, id, ""); err != nil {
			return err
		}
	}
	return nil
}

// finishLeft ends the tasks that wait only for people who cannot read them any
// more: they left the space or their account is disabled, and nobody edits the
// task. The regular job calls it.
func finishLeft(ctx context.Context, c *ops.Call) error {
	rows, err := c.Tx.Query(ctx, `SELECT t.object_id::text, coalesce(t.series_id::text,'') FROM todos t JOIN objects o ON o.id=t.object_id
		WHERE t.status='open' AND t.everyone AND o.deleted_at IS NULL
		AND EXISTS (SELECT 1 FROM todo_people p WHERE p.todo_id=t.object_id AND p.done_at IS NOT NULL)
		AND EXISTS (SELECT 1 FROM todo_people p WHERE p.todo_id=t.object_id AND p.done_at IS NULL
			AND NOT EXISTS (SELECT 1 FROM memberships m JOIN principals pr ON pr.id=m.principal_id
				WHERE m.space_id=o.space_id AND m.principal_id=p.principal_id AND m.revoked_at IS NULL AND pr.status='active'))
		ORDER BY t.series_id, t.object_id`)
	if err != nil {
		return err
	}
	type waiting struct{ ID, Series string }
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[waiting])
	if err != nil {
		return err
	}
	var left error
	for _, x := range list {
		err := c.Nested(ctx, func(c *ops.Call) error { return finishOne(ctx, c, x.ID, x.Series) })
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			slog.ErrorContext(ctx, "task not finished", "task", x.ID, "code", domain.AsError(err).Code)
			left = notify.ErrRetry
		}
	}
	return left
}

// finishOne holds the series and then the task, and reads who has access again.
// It acts as one of those who did it, or else as anybody who reads the space.
func finishOne(ctx context.Context, c *ops.Call, id, seriesID string) error {
	if seriesID != "" {
		if _, err := core.LockSystem(ctx, c, seriesID); err != nil && !errors.Is(err, domain.ErrNotFound) {
			return err
		}
	}
	o, err := core.LockSystem(ctx, c, id)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	readers, err := core.Readers(ctx, &ops.Call{Tx: c.Tx, Now: c.Now}, o.SpaceID)
	if err != nil || len(readers) == 0 {
		return err
	}
	reads := map[string]bool{}
	for _, p := range readers {
		reads[p.ID] = true
	}
	actor := readers[0].ID
	var did string
	err = c.Tx.QueryRow(ctx, `SELECT principal_id::text FROM todo_people WHERE todo_id=$1 AND done_at IS NOT NULL
		AND principal_id::text=ANY($2::text[]) ORDER BY done_at DESC, position LIMIT 1`, id, slices.Collect(maps.Keys(reads))).Scan(&did)
	switch {
	case err == nil:
		actor = did
	case !errors.Is(err, pgx.ErrNoRows):
		return err
	}
	me, err := identity.Load(ctx, c.Tx, actor)
	if err != nil {
		return err
	}
	c = c.As(me)
	t, err := Get(ctx, c, id)
	if err != nil || !t.allDone(reads) {
		return err
	}
	_, err = finish(ctx, c, t)
	return err
}

// refillAll is the regular job. One broken series does not stop the others.
func refillAll(ctx context.Context, c *ops.Call) error {
	rows, err := c.Tx.Query(ctx, `SELECT s.object_id::text FROM todo_series s JOIN objects o ON o.id=s.object_id
		WHERE s.rule IS NOT NULL AND s.ended_at IS NULL AND o.deleted_at IS NULL AND (s.generated_to IS NULL OR s.generated_to < $1::timestamptz
			+ make_interval(mins => coalesce((SELECT max(m::int) FROM jsonb_array_elements_text(s.template->'remind_before') m),0))) ORDER BY 1`, c.Now.Add(refill))
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	var left error
	for _, id := range list {
		err := c.Nested(ctx, func(c *ops.Call) error {
			s, err := lockSeries(ctx, c, id)
			if err == nil {
				_, err = s.generate(ctx, c)
			}
			return err
		})
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			slog.ErrorContext(ctx, "series not continued", "series", id, "code", domain.AsError(err).Code)
			left = notify.ErrRetry
		}
	}
	return errors.Join(left, finishLeft(ctx, c))
}
