package todo

import (
	"context"
	"time"

	"familyhub/internal/core"
	"familyhub/internal/ops"
	"familyhub/internal/recur"

	"github.com/jackc/pgx/v5"
)

// Counts are the numbers of open tasks a shared dashboard shows. They overlap
// (a passed time of today is in both) and are never added together.
type Counts struct {
	Today   int        // open with today's local date
	Overdue int        // older days and today's passed times
	Next    *time.Time // the soonest coming term; a whole day counts from its start
}

// CountOpen counts what the caller can see.
func CountOpen(ctx context.Context, c *ops.Call) (out Counts, err error) {
	today := recur.DateOf(c.Now, c.Location)
	var at *time.Time
	var date *string
	err = c.Tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE `+day+`=@today::text::date), count(*) FILTER (WHERE `+overdue+`),
			min(t.due_at) FILTER (WHERE t.due_at>=@now),
			(min(t.due_date) FILTER (WHERE t.due_at IS NULL AND t.due_date>@today::text::date))::text
		FROM objects o JOIN todos t ON t.object_id=o.id WHERE `+core.Visible("o")+` AND t.status='open'`,
		core.Args(c, pgx.NamedArgs{"home": c.Location.String(), "today": today.String(), "now": c.Now})).Scan(&out.Today, &out.Overdue, &at, &date)
	if err != nil {
		return out, err
	}
	if date != nil {
		d, err := recur.ParseDate(*date)
		if err != nil {
			return out, err
		}
		if start := d.In(c.Location); at == nil || start.Before(*at) {
			at = &start
		}
	}
	if at != nil {
		t := at.UTC()
		out.Next = &t
	}
	return out, nil
}
