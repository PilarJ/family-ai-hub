package calendar

import (
	"context"

	"github.com/jackc/pgx/v5"

	"familyhub/internal/core"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/recur"
)

// An occurrence stays the same one when another record comes to stand for it:
// it is changed alone, the series is split, a calendar over there gives it its
// own record or takes that back. All the Hub keeps for it goes along, here and
// nowhere else: what was said or put off, what was prepared, done or not, and
// that the prepared task is about the event.

// passOn hands the occurrence of the record from, named occurrence there, to
// the record to, named as there.
func passOn(ctx context.Context, c *ops.Call, from, occurrence, to, as string) error {
	if err := notify.HandOver(ctx, c, from, occurrence, to, as); err != nil {
		return err
	}
	return passPrepared(ctx, c, from, to, `UPDATE event_prep p SET event_id=$2, occurrence=$4 WHERE p.event_id=$1 AND p.occurrence=$3
		AND NOT EXISTS(SELECT 1 FROM event_prep x WHERE x.event_id=$2 AND x.occurrence=$4) RETURNING coalesce(p.todo_id::text,'')`,
		from, to, occurrence, as)
}

// passBack returns to its series all that is kept for a changed occurrence that
// stops having a record of its own.
func passBack(ctx context.Context, c *ops.Call, id string) error {
	var series, occurrence, clock, day string
	var allDay bool
	err := c.Tx.QueryRow(ctx, `SELECT coalesce(master_id::text,''), occurrence, start_date::text, start_time, all_day
		FROM events WHERE object_id=$1`, id).Scan(&series, &occurrence, &day, &clock, &allDay)
	if err != nil || series == "" {
		return err
	}
	date, err := recur.ParseDate(day)
	if err != nil {
		return err
	}
	if err := passOn(ctx, c, id, Spec{Date: date, Time: clock, AllDay: allDay}.Key(), series, occurrence); err != nil {
		return err
	}
	// And the preparations made for it at times it has left since.
	return passPrepared(ctx, c, id, series, `UPDATE event_prep p SET event_id=$2 WHERE p.event_id=$1
		AND NOT EXISTS(SELECT 1 FROM event_prep x WHERE x.event_id=$2 AND x.occurrence=p.occurrence) RETURNING coalesce(p.todo_id::text,'')`,
		id, series)
}

// rename follows an event, or one changed occurrence, to the name of its new
// time: what was put off or delivered, and the preparation that goes with it
// (one done for a day that is over stays with that day). The task need not be
// on for this.
func rename(ctx context.Context, c *ops.Call, id, from string, to Spec) error {
	if err := notify.HandOver(ctx, c, id, from, id, to.Key()); err != nil {
		return err
	}
	_, err := c.Tx.Exec(ctx, `UPDATE event_prep p SET occurrence=$3 WHERE p.event_id=$1 AND p.occurrence=$2
		AND (p.day=$4::text::date OR p.day>$5::text::date OR EXISTS(SELECT 1 FROM todos t WHERE t.object_id=p.todo_id AND t.status='open'))
		AND NOT EXISTS(SELECT 1 FROM event_prep x WHERE x.event_id=$1 AND x.occurrence=$3)`,
		id, from, to.Key(), to.Date.String(), recur.DateOf(c.Now, c.Location).String())
	return err
}

// passOnFrom does so for every occurrence from the one given on; they keep
// their names.
func passOnFrom(ctx context.Context, c *ops.Call, from, occurrence, to string) error {
	if err := notify.HandOverFrom(ctx, c, from, to, occurrence); err != nil {
		return err
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE events SET was_master=$2 WHERE was_master=$1 AND was_occurrence>=$3`, from, to, occurrence); err != nil {
		return err
	}
	return passPrepared(ctx, c, from, to, `UPDATE event_prep SET event_id=$2 WHERE event_id=$1 AND occurrence>=$3
		RETURNING coalesce(todo_id::text,'')`, from, to, occurrence)
}

// passPrepared moves the preparations and, with them, the link the Hub made
// from each task to the event it prepares.
func passPrepared(ctx context.Context, c *ops.Call, from, to, move string, args ...any) error {
	rows, err := c.Tx.Query(ctx, move, args...)
	if err != nil {
		return err
	}
	tasks, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, task := range tasks {
		if task == "" {
			continue
		}
		// Only where the link still is: one taken off by hand stays off.
		var linked bool
		if err := c.Tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM object_links WHERE from_id=$1 AND to_id=$2 AND relation='about')`,
			task, from).Scan(&linked); err != nil {
			return err
		}
		if !linked {
			continue
		}
		if err := core.Unlink(ctx, c, task, from, "about"); err != nil {
			return err
		}
		if _, err := c.Tx.Exec(ctx, `INSERT INTO object_links(from_id,to_id,relation,created_at) VALUES($1,$2,'about',$3) ON CONFLICT DO NOTHING`,
			task, to, c.Now); err != nil {
			return err
		}
	}
	return nil
}
