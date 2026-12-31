package connect_test

import (
	"context"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"familyhub/internal/calendar"
	"familyhub/internal/famtest"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
)

// A change of one occurrence, or of the rest of a series, moves its reminders
// to another record and keeps their IDs. A restore must still know them: what
// was said since the backup is not said again. The reminder statements of
// scripts/hub.d/carry.sh run against what the Hub itself wrote.
func TestRestoreKnowsTheReminderOfAChangedOccurrence(t *testing.T) {
	raw, err := os.ReadFile("../../scripts/hub.d/carry.sh")
	if err != nil {
		t.Fatal(err)
	}
	script := string(raw)
	// temporary table "copy cur_x 'columns' \ "query"" as the script fills it
	copied := func(name string) (columns, query string) {
		m := regexp.MustCompile(`copy ` + name + ` '([^']+)' \\\n\s+"([^"]+)"`).FindStringSubmatch(script)
		if m == nil {
			t.Fatal("carry.sh no longer copies", name)
		}
		return m[1], m[2]
	}
	_, told, found := strings.Cut(script, "-- A reminder told since the backup")
	told, _, _ = strings.Cut(told, "\nSQL\n")
	if !found {
		t.Fatal("carry.sh no longer carries reminders")
	}
	told = "-- " + told

	catalog := ops.NewCatalog(calendar.Ops(), notify.Ops())
	ctx := context.Background()
	for _, scope := range []string{"this", "future"} {
		for _, snoozed := range []bool{false, true} {
			t.Run(scope+map[bool]string{true: ", put off"}[snoozed], func(t *testing.T) {
				w := famtest.New(t, catalog)
				exec := func(q string) {
					t.Helper()
					_, err := w.Pool.Exec(ctx, q)
					w.Must(err)
				}
				tick := func() { t.Helper(); w.Must((&notify.Worker{Runner: w.Runner}).Tick(ctx)) }
				one := func(q string, a ...any) (s string) {
					t.Helper()
					w.Must(w.Pool.QueryRow(ctx, q, a...).Scan(&s))
					return s
				}
				ev := famtest.Do[calendar.Saved](w, "adam", "event_create", famtest.Args{"title": "Trénink", "start": "2027-01-01T09:00",
					"remind_before": []int{60}, "repeat": famtest.Args{"freq": "daily", "count": 3}})
				w.SetClock("2027-01-02 07:00")
				tick()
				// The second occurrence, so that "future" splits the series.
				notice := one(`SELECT id::text FROM notices WHERE occurrence='2027-01-02T09:00' AND state='planned'`)
				if snoozed {
					w.SetClock("2027-01-02 08:00")
					tick()
					famtest.Do[any](w, "adam", "notice_confirm", famtest.Args{"id": notice, "action": "snooze15"})
					notice = one(`SELECT id::text FROM notices WHERE key='snooze' AND state='planned'`)
				}
				exec(`CREATE TABLE bk_notices AS SELECT * FROM notices; CREATE TABLE bk_deliveries AS SELECT * FROM deliveries`)

				famtest.Do[calendar.Saved](w, "adam", "event_update", famtest.Args{"id": ev.ID, "version": ev.Version,
					"occurrence": "2027-01-02T09:00", "scope": scope, "title": "Zkouška"})
				w.SetClock("2027-01-02 08:00")
				if snoozed {
					w.SetClock("2027-01-02 08:15")
				}
				w.Advance(12345 * time.Millisecond)
				tick()
				if s := one(`SELECT state || ' ' || (object_id <> $2::uuid) FROM notices WHERE id=$1`, notice, ev.ID); s != "sent true" {
					t.Fatalf("told under the new record: %s", s)
				}

				var sql strings.Builder
				for _, name := range []string{"cur_notices", "cur_deliveries"} {
					columns, query := copied(name)
					sql.WriteString("CREATE TEMP TABLE " + name + " (" + columns + ") ON COMMIT DROP; INSERT INTO " + name + " " + query + ";\n")
				}
				sql.WriteString(`CREATE TEMP TABLE lineage ON COMMIT DROP AS SELECT true AS same;
					DELETE FROM deliveries; DELETE FROM notices;
					INSERT INTO notices SELECT * FROM bk_notices; INSERT INTO deliveries SELECT * FROM bk_deliveries;
					` + told)
				// One transaction: statements sent together share one.
				exec(sql.String())
				if s := one(`SELECT state FROM notices WHERE id=$1`, notice); s != "sent" {
					t.Errorf("after the restore it is %s and would be told again", s)
				}
			})
		}
	}
}
