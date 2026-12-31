package todo

import (
	"context"
	"maps"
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
	scopeThis   = "this"
	scopeFuture = "future"
	scopeAll    = "all"
)

// UpdateIn changes a task. Only what is given changes.
type UpdateIn struct {
	ID           string    `json:"id" desc:"ID úkolu."`
	Version      int       `json:"version" desc:"Verze, kterou jsi viděl. Když ji mezitím někdo změnil, nic se nezapíše." min:"1"`
	Scope        string    `json:"scope,omitempty" desc:"U opakovaného: this = jen tento výskyt (výchozí), future = tento a další, all = celá série. Hotové se nemění nikdy." enum:"this,future,all"`
	Title        *string   `json:"title,omitempty" desc:"Nový název." max:"300"`
	Note         *string   `json:"note,omitempty" desc:"Nový popis, prázdný ho smaže." max:"4000"`
	Due          *string   `json:"due,omitempty" desc:"Nový termín (skutečné přesunutí úkolu, ne odklad upozornění), stejný zápis jako u todo_create. Prázdný termín zruší." max:"40"`
	Priority     *string   `json:"priority,omitempty" desc:"Důležitost." enum:"low,normal,high"`
	Assignees    *[]string `json:"assignees,omitempty" desc:"Noví řešitelé, [] = nikdo." max:"20"`
	Everyone     *bool     `json:"everyone,omitempty" desc:"Splní každý zvlášť, nebo stačí jeden."`
	Rotate       *bool     `json:"rotate,omitempty" desc:"Střídání lidí v sérii; jen se scope future nebo all."`
	RemindBefore *[]int    `json:"remind_before,omitempty" desc:"Upozornění v minutách předem, [] = žádné." max:"10"`
	RemindAt     *[]string `json:"remind_at,omitempty" desc:"Upozornění v přesných časech, [] = žádné." max:"10"`
	Repeat       *Repeat   `json:"repeat,omitempty" desc:"Nové opakování; jen u opakovaného úkolu se scope future nebo all."`
	Quiet        *bool     `json:"quiet,omitempty" desc:"Citlivé: nikdy na panelu ani hlasem."`
	MoveEvent    bool      `json:"move_event,omitempty" desc:"S novým termínem posunout i zablokovaný čas v kalendáři. Bez toho událost zůstane."`
}

// Update changes a task, or a series from here on or as a whole.
func Update(ctx context.Context, c *ops.Call, in UpdateIn) (Todo, error) {
	t, err := lock(ctx, c, in.ID, in.Version)
	if err != nil {
		return t, err
	}
	if err := t.mayEdit(); err != nil {
		return t, err
	}
	if t.SeriesID == "" {
		if in.Scope != "" && in.Scope != scopeThis {
			return t, domain.ErrInvalid.WithMessage(i18n.T("Tento úkol se neopakuje, scope vynechte."))
		}
		if in.Repeat != nil {
			return t, domain.ErrInvalid.WithMessage(i18n.T("Jednorázový úkol na sérii změnit nejde. Založte nový s opakováním a tento zrušte."))
		}
	}
	if in.Scope == scopeFuture || in.Scope == scopeAll {
		return asSeries(ctx, c, t, func() (Todo, error) { return updateSeries(ctx, c, t, in) })
	}
	if in.Repeat != nil || in.Rotate != nil {
		return t, domain.ErrInvalid.WithMessage(i18n.T("Opakování a střídání se mění pro celou sérii (scope all) nebo od tohoto výskytu (scope future)."))
	}
	if t.Status != Open {
		return t, domain.ErrStateConflict.WithMessage(i18n.T("Uzavřený úkol se nemění. Nejdřív ho znovu otevřete."))
	}
	return updateOne(ctx, c, t, in)
}

// asSeries runs a change of a series and counts it as a change of every occurrence
// it has, a closed one too: a client knows only the version of the occurrence it
// shows, and who holds one from before must not overwrite or end the series. The
// task returned says its version after that. The caller holds the series.
func asSeries(ctx context.Context, c *ops.Call, t Todo, change func() (Todo, error)) (Todo, error) {
	rows, err := c.Tx.Query(ctx, `SELECT object_id::text FROM todos WHERE series_id=$1`, t.SeriesID)
	if err != nil {
		return t, err
	}
	all, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return t, err
	}
	got, err := change()
	if err != nil {
		return got, err
	}
	// One that was only prepared and went away is not there to be counted.
	if _, err := c.Tx.Exec(ctx, `UPDATE objects SET version=version+1 WHERE id=ANY($1::uuid[]) AND deleted_at IS NULL`, all); err != nil {
		return got, err
	}
	now, err := reload(ctx, c, got.ID)
	now.Hint = got.Hint
	return now, err
}

func updateOne(ctx context.Context, c *ops.Call, t Todo, in UpdateIn) (Todo, error) {
	loc, err := zone(c, t.TimeZone)
	if err != nil {
		return t, err
	}
	d := &due{at: t.DueAt}
	if t.DueDate != nil {
		d.day = *t.DueDate
	} else {
		d = nil
	}
	before := slices.Clone(t.RemindBefore)
	if in.Due != nil {
		had := t.DueAt != nil
		if d, err = parseDue(*in.Due, c.Now, loc); err != nil {
			return t, err
		}
		if err := d.future(c); err != nil {
			return t, err
		}
		switch exact := d != nil && d.at != nil; {
		case exact && !had && in.RemindBefore == nil && len(before) == 0:
			before = []int{0}
		case !exact:
			before = []int{}
		}
	}
	if in.RemindBefore != nil {
		if before, err = minutes(*in.RemindBefore); err != nil {
			return t, err
		}
	}
	if len(before) > 0 && (d == nil || d.at == nil) {
		return t, domain.ErrInvalid.WithMessage(i18n.T("Předstih v minutách potřebuje termín s přesným časem."))
	}
	at := t.RemindAt
	if in.RemindAt != nil {
		if at, err = reminders(*in.RemindAt, loc); err != nil {
			return t, err
		}
	}
	if at == nil {
		at = []time.Time{}
	}
	who := make([]string, len(t.People))
	for i, p := range t.People {
		who[i] = p.id
	}
	if in.Assignees != nil {
		list, err := people(ctx, c, t.SpaceID, *in.Assignees)
		if err != nil {
			return t, err
		}
		who = ids(list)
	}
	set(&t.Everyone, in.Everyone)
	set(&t.Note, in.Note)
	if in.Priority != nil && *in.Priority != "" {
		t.Priority = *in.Priority
	}
	if err := (Template{People: who, Everyone: t.Everyone}).check(); err != nil {
		return t, err
	}
	var day *string
	var when *time.Time
	if d != nil {
		s := d.day.String()
		day, when = &s, d.at
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE todos SET note=$2, priority=$3, due_date=$4::text::date, due_at=$5, everyone=$6, remind_before=$7, remind_at=$8,
		edited = series_id IS NOT NULL WHERE object_id=$1`, t.ID, t.Note, t.Priority, day, when, t.Everyone, before, at); err != nil {
		return t, err
	}
	if err := setPeople(ctx, c, t.ID, who); err != nil {
		return t, err
	}
	detail := map[string]any{}
	if in.Due != nil {
		detail["due_from"], detail["due_to"] = text(t.DueDate, t.DueAt), ""
		if d != nil {
			detail["due_to"] = text(&d.day, d.at)
		}
	}
	if err := core.Update(ctx, c, &t.Object, core.Change{Title: in.Title, Quiet: in.Quiet, Body: &t.Note}, "updated", detail); err != nil {
		return t, err
	}
	if t, err = Get(ctx, c, t.ID); err != nil {
		return t, err
	}
	if t.allDone(nil) {
		return finish(ctx, c, t)
	}
	if err := plan(ctx, c, t); err != nil || in.Due == nil {
		return t, err
	}
	for _, h := range hooks {
		if h.Moved == nil {
			continue
		}
		hint, err := h.Moved(ctx, c, t, in.MoveEvent)
		if err != nil {
			return t, err
		}
		if hint != "" {
			t.Hint = strings.TrimSpace(t.Hint + " " + hint)
		}
	}
	return t, t.describe(ctx, c) // the hooks may have changed it
}

// allDone: somebody has done it and nobody who has to is left, which a change
// of who that is can bring about. reads holds those who can still read the
// task; nil takes all of its people.
func (t Todo) allDone(reads map[string]bool) bool {
	return t.Status == Open && t.Everyone &&
		slices.ContainsFunc(t.People, func(p Person) bool { return p.DoneAt != nil }) &&
		!slices.ContainsFunc(t.People, func(p Person) bool { return p.DoneAt == nil && (reads == nil || reads[p.id]) })
}

// finish closes a task everybody has done. Every change of the people of an
// open task ends here, and so does the loss of their access.
func finish(ctx context.Context, c *ops.Call, t Todo) (Todo, error) {
	on, err := t.today(c)
	if err != nil {
		return t, err
	}
	return closeAs(ctx, c, t, Done, on)
}

func text(d *recur.Date, at *time.Time) string {
	switch {
	case at != nil:
		return at.UTC().Format(time.RFC3339)
	case d != nil:
		return d.String()
	}
	return ""
}

func set[T any](dst *T, v *T) {
	if v != nil {
		*dst = *v
	}
}

// updateSeries changes what future occurrences look like. Those already closed
// stay as they were; open ones that somebody changed on their own as well.
func updateSeries(ctx context.Context, c *ops.Call, t Todo, in UpdateIn) (Todo, error) {
	if in.MoveEvent && in.Due != nil {
		return t, domain.ErrInvalid.WithMessage(i18n.T("U celé série se zablokovaný čas v kalendáři neposouvá. Vynechte move_event, nebo posuňte jen jeden výskyt (scope this)."))
	}
	if in.RemindAt != nil {
		return t, domain.ErrInvalid.WithMessage(i18n.T("Přesné časy upozornění jdou měnit jen u jednoho výskytu."))
	}
	s, err := lockSeries(ctx, c, t.SeriesID)
	if err != nil {
		return t, err
	}
	if s.ended != nil {
		return t, domain.ErrStateConflict.WithMessage(i18n.T("Tato série už skončila."))
	}
	loc, err := zone(c, s.tpl.TZ)
	if err != nil {
		return t, err
	}
	from := ""
	if in.Scope == scopeFuture && s.rule != nil {
		from, _, _ = strings.Cut(t.Occurrence, "#") // the rule knows no numbers
	}
	next := s
	next.moved = nil
	next.tpl.People = slices.Clone(s.tpl.People)
	if in.Assignees != nil {
		list, err := people(ctx, c, t.SpaceID, *in.Assignees)
		if err != nil {
			return t, err
		}
		next.tpl.People = ids(list)
	}
	set(&next.tpl.Title, in.Title)
	set(&next.tpl.Note, in.Note)
	set(&next.tpl.Everyone, in.Everyone)
	set(&next.tpl.Rotate, in.Rotate)
	set(&next.tpl.Quiet, in.Quiet)
	if in.Priority != nil && *in.Priority != "" {
		next.tpl.Priority = *in.Priority
	}
	if err := next.tpl.check(); err != nil {
		return t, err
	}
	var before *recur.Series
	if s.rule != nil {
		rule := *s.rule
		next.rule = &rule
		if from != "" {
			old, rest, err := s.rule.SplitAt(from)
			if err != nil {
				return t, public(err)
			}
			_, some, err := old.Next(old.Start.AddDays(-2).In(loc))
			if err != nil {
				return t, err
			}
			if some { // otherwise this is the first occurrence and the whole series changes
				before = &old
			}
			next.rule = &rest
		}
	}
	if in.Due != nil {
		d, err := parseDue(*in.Due, c.Now, loc)
		if err != nil {
			return t, err
		}
		if d == nil {
			return t, domain.ErrInvalid.WithMessage(i18n.T("Opakovaný úkol termín potřebuje."))
		}
		had := next.tpl.Time != ""
		next.tpl.Time = d.time
		if !d.only {
			next.moved = &d.day
		}
		if next.rule != nil {
			next.rule.Time = d.time
			if next.moved != nil {
				next.rule.Start = d.day
			}
		}
		switch {
		case d.time == "":
			next.tpl.RemindBefore = []int{}
		case !had && in.RemindBefore == nil:
			next.tpl.RemindBefore = []int{0}
		}
	}
	if in.RemindBefore != nil {
		if next.tpl.RemindBefore, err = minutes(*in.RemindBefore); err != nil {
			return t, err
		}
	}
	if len(next.tpl.RemindBefore) > 0 && next.tpl.Time == "" {
		return t, domain.ErrInvalid.WithMessage(i18n.T("Předstih v minutách potřebuje termín s přesným časem."))
	}
	if in.Repeat != nil {
		rule, after, err := in.Repeat.parts()
		if err != nil {
			return t, err
		}
		next.after, next.rule = after, nil
		if rule != nil {
			start := recur.DateOf(c.Now, loc)
			if t.DueDate != nil && (from != "" || t.DueDate.After(start)) {
				start = *t.DueDate
			}
			if next.moved != nil {
				start = *next.moved
			}
			next.rule = &recur.Series{Start: start, Time: next.tpl.Time, TZ: next.tpl.TZ, Rule: rule}
		}
	}
	// Who does which occurrence is given out again only when the edit is about
	// that: the people, the rotation, the rule or the days.
	was, now := slices.Clone(s.tpl.People), slices.Clone(next.tpl.People)
	if !next.tpl.Rotate {
		slices.Sort(was)
		slices.Sort(now)
	}
	next.keep = in.Repeat == nil && next.tpl.Rotate == s.tpl.Rotate && slices.Equal(was, now) &&
		(next.moved == nil || t.DueDate != nil && *next.moved == *t.DueDate)
	if before != nil {
		return splitSeries(ctx, c, t, s, next, *before, from)
	}
	return replaceSeries(ctx, c, t, next, in.Repeat != nil)
}

// splitSeries ends the old series before this occurrence and starts a new one
// with it. History stays with the old one.
func splitSeries(ctx context.Context, c *ops.Call, t Todo, old, next series, before recur.Series, from string) (Todo, error) {
	if _, err := c.Tx.Exec(ctx, `UPDATE todo_series SET rule=$2 WHERE object_id=$1`, old.object.ID, before); err != nil {
		return t, err
	}
	o, err := core.Insert(ctx, c, core.New{Kind: KindSeries, Title: next.tpl.Title, Body: next.tpl.Note, Quiet: next.tpl.Quiet,
		By: &core.Owner{SpaceID: old.object.SpaceID, AuthorID: old.object.AuthorID}})
	if err != nil {
		return t, err
	}
	// origin_id keeps who made the first one, such as a plan of care.
	if _, err := c.Tx.Exec(ctx, `INSERT INTO todo_series(object_id,rule,after_done,template,turn,origin_id)
		SELECT $1,$2,$3,$4,$5,coalesce(origin_id,object_id) FROM todo_series WHERE object_id=$6`,
		o.ID, next.rule, next.after, next.tpl, old.turn, old.object.ID); err != nil {
		return t, err
	}
	// What was done early or changed on its own goes with the new series, so that
	// its day is not made twice.
	if _, err := c.Tx.Exec(ctx, `UPDATE todos SET series_id=$2 WHERE series_id=$1 AND occurrence>=$3`, old.object.ID, o.ID, from); err != nil {
		return t, err
	}
	if err := core.Update(ctx, c, &old.object, core.Change{}, "split", map[string]any{"at": from, "next": o.ID}); err != nil {
		return t, err
	}
	next.object, next.generated = o, nil
	return next.rebuild(ctx, c, t)
}

func replaceSeries(ctx context.Context, c *ops.Call, t Todo, next series, repeat bool) (Todo, error) {
	if _, err := c.Tx.Exec(ctx, `UPDATE todo_series SET rule=$2, after_done=$3, template=$4 WHERE object_id=$1`,
		next.object.ID, next.rule, next.after, next.tpl); err != nil {
		return t, err
	}
	if err := core.Update(ctx, c, &next.object, core.Change{Title: &next.tpl.Title, Body: &next.tpl.Note, Quiet: &next.tpl.Quiet}, "updated",
		map[string]any{"repeat": repeat}); err != nil {
		return t, err
	}
	next.generated = nil
	return next.rebuild(ctx, c, t)
}

// rebuild prepares the waiting occurrences anew after a change of the series.
// It returns the task the person was looking at, or the first one instead of it.
func (s *series) rebuild(ctx context.Context, c *ops.Call, t Todo) (Todo, error) {
	loc, err := time.LoadLocation(s.tpl.TZ)
	if err != nil {
		return t, err
	}
	today := recur.DateOf(c.Now, loc)
	if s.after != nil {
		// One open occurrence: it keeps its day and takes the new look.
		others, left, err := s.others(ctx, c, t)
		if err != nil {
			return t, err
		}
		if t.Status != Open {
			if left == "" {
				return t, nil
			}
			if t, err = reload(ctx, c, left); err != nil {
				return t, err
			}
		}
		d := &due{day: today, time: s.tpl.Time}
		if t.DueDate != nil {
			d.day = *t.DueDate
		}
		if s.moved != nil {
			d.day = *s.moved
		}
		if d.time != "" {
			at, err := recur.LocalTime(d.day, d.time, loc)
			if err != nil {
				return t, err
			}
			d.at = &at
		}
		s.refit = others
		s.refit[t.ID] = true // also one changed on its own: it is the only one
		s.back()
		delete(s.refit, t.ID)
		// It keeps its ID on the new day, and its identity while the day stays.
		occurrence := t.Occurrence
		if !strings.HasPrefix(occurrence, d.day.String()) {
			if occurrence, err = s.freeKey(ctx, c, d); err != nil {
				return t, err
			}
		}
		if _, err := c.Tx.Exec(ctx, `UPDATE todos SET edited=false WHERE object_id=$1`, t.ID); err != nil {
			return t, err
		}
		tpl, err := s.next(ctx, c)
		if err != nil {
			return t, err
		}
		if tpl, err = s.asBefore(ctx, c, t.ID, tpl); err != nil {
			return t, err
		}
		first, err := apply(ctx, c, t.ID, tpl, d, occurrence)
		if err != nil {
			return t, err
		}
		if err := retire(ctx, c, slices.Collect(maps.Keys(s.refit)), true); err != nil {
			return t, err
		}
		if _, err := c.Tx.Exec(ctx, `UPDATE todo_series SET turn=$2, generated_to=NULL WHERE object_id=$1`, s.object.ID, s.turn); err != nil {
			return t, err
		}
		if first.allDone(nil) {
			// What was left to do was taken off; the interval goes on from today.
			return finish(ctx, c, first)
		}
		return first, nil
	}
	if s.refit, err = s.waiting(ctx, c, today.String()); err != nil {
		return t, err
	}
	if s.kept, err = s.between(ctx, c); err != nil {
		return t, err
	}
	s.back()
	// Today's occurrence whose time has passed is not done yet, so it stays too.
	var passed bool
	if err := c.Tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM todos WHERE object_id::text=ANY($1::text[]) AND due_at<$2)`,
		slices.AppendSeq([]string{}, maps.Keys(s.refit)), c.Now).Scan(&passed); err != nil {
		return t, err
	}
	if passed {
		from := today.In(loc)
		s.generated = &from
	}
	first, err := s.generate(ctx, c)
	if err != nil {
		return t, err
	}
	if err := retire(ctx, c, slices.Collect(maps.Keys(s.refit)), true); err != nil {
		return t, err
	}
	// Those the new rule did not come to have had their turns too.
	if s.tpl.Rotate && len(s.kept) > 0 {
		s.turn += len(s.kept)
		if _, err := c.Tx.Exec(ctx, `UPDATE todo_series SET turn=$2 WHERE object_id=$1`, s.object.ID, s.turn); err != nil {
			return t, err
		}
	}
	same, err := Get(ctx, c, t.ID)
	if err == nil && (same.Status == t.Status || first.ID == "") {
		return same, nil
	}
	if first.ID == "" {
		return t, domain.ErrInvalid.WithMessage(i18n.T("Opakování by po změně nemělo žádný budoucí výskyt."))
	}
	return first, nil
}

// back returns the turns of the occurrences from the first that is prepared
// anew: of those, and of those in between that stay as they are.
func (s *series) back() {
	if s.tpl.Rotate {
		s.turn = max(0, s.turn-len(s.refit)-len(s.kept))
	}
}

// CancelIn ends a task without it being done.
type CancelIn struct {
	ID      string `json:"id" desc:"ID úkolu."`
	Version int    `json:"version,omitempty" desc:"Verze, kterou jsi viděl. Nepovinné."`
	Scope   string `json:"scope,omitempty" desc:"U opakovaného: this = jen tento výskyt (výchozí), future = tento a další, all = celá série. Hotové zůstanou v historii." enum:"this,future,all"`
}

// Cancel ends a task, or its series.
func Cancel(ctx context.Context, c *ops.Call, in CancelIn) (Todo, error) {
	t, err := lock(ctx, c, in.ID, in.Version)
	if err != nil {
		return t, err
	}
	if err := t.mayEdit(); err != nil {
		return t, err
	}
	wide := in.Scope == scopeFuture || in.Scope == scopeAll
	if wide && t.SeriesID == "" {
		return t, domain.ErrInvalid.WithMessage(i18n.T("Tento úkol se neopakuje, scope vynechte."))
	}
	if !wide && t.Status != Open {
		if t.Status == Cancelled {
			return t, nil
		}
		return t, domain.ErrStateConflict.WithMessage(i18n.T("Uzavřený úkol zrušit nejde."))
	}
	if wide {
		return asSeries(ctx, c, t, func() (Todo, error) { return cancel(ctx, c, t, in) })
	}
	return cancel(ctx, c, t, in)
}

func cancel(ctx context.Context, c *ops.Call, t Todo, in CancelIn) (Todo, error) {
	wide := in.Scope == scopeFuture || in.Scope == scopeAll
	if t.Status == Open {
		status := Cancelled
		if !wide && t.SeriesID != "" {
			status = Skipped // the series goes on
		}
		if wide {
			// Ended first, so that closing this one makes no other.
			if err := endSeries(ctx, c, t, in.Scope); err != nil {
				return t, err
			}
		}
		on, err := t.today(c)
		if err != nil {
			return t, err
		}
		return closeAs(ctx, c, t, status, on)
	}
	return t, endSeries(ctx, c, t, in.Scope)
}

func endSeries(ctx context.Context, c *ops.Call, t Todo, scope string) error {
	s, err := lockSeries(ctx, c, t.SeriesID)
	if err != nil {
		return err
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE todo_series SET ended_at=coalesce(ended_at,$2) WHERE object_id=$1`, t.SeriesID, c.Now); err != nil {
		return err
	}
	from := ""
	if scope == scopeFuture {
		from = t.Occurrence
	}
	// The task itself stays as a record of the decision.
	rows, err := c.Tx.Query(ctx, `SELECT object_id::text FROM todos WHERE series_id=$1 AND status='open' AND occurrence>=$2 AND object_id<>$3`, t.SeriesID, from, t.ID)
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	if err := retire(ctx, c, list, false); err != nil {
		return err
	}
	return core.Update(ctx, c, &s.object, core.Change{}, "ended", nil)
}
