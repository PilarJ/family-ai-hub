package calsync

import (
	"fmt"
	"testing"
	"time"

	"familyhub/internal/calendar"
	"familyhub/internal/famtest"
	"familyhub/internal/notify"
	"familyhub/internal/todo"
)

// Z85, Z87, Z88: whichever way an occurrence gets another record to stand for
// it, all that was kept for it goes along, whoever made the change.
func TestOccurrenceTakesAllAlong(t *testing.T) {
	for _, path := range []string{"hub this", "hub future", "there changed", "there back", "rule changed here"} {
		for _, done := range []bool{false, true} {
			for _, snoozed := range []bool{false, true} {
				t.Run(fmt.Sprint(path, " done ", done, " snoozed ", snoozed), func(t *testing.T) {
					g := newGoogle()
					h, _ := googleHub(t, g)
					h.sync()
					h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
					famtest.Do[calendar.Saved](h.World, "bara", "event_create", famtest.Args{"title": "Trénink", "start": "2027-01-07T17:00",
						"calendar": h.cal, "remind_before": []int{60}, "prepare": true, "repeat": famtest.Args{"freq": "weekly", "count": 3}})
					h.sync()
					tick := func() { h.Must((&notify.Worker{Runner: h.Runner}).Tick(ctx)) }
					// The record that stands for the second occurrence.
					now := func() calendar.Event {
						items := famtest.Do[calendar.List](h.World, "adam", "event_list", famtest.Args{"from": "2027-01-14", "days": 1, "calendar": h.cal}).Items
						if len(items) != 1 {
							t.Fatalf("on the day: %+v", items)
						}
						return items[0]
					}
					master := func() gEvent {
						g.mu.Lock()
						defer g.mu.Unlock()
						for _, e := range g.events {
							if e.SeriesID == "" {
								return *e
							}
						}
						t.Fatal("no series there")
						return gEvent{}
					}
					part := func() gEvent {
						m := master()
						return gEvent{ID: m.ID + "_20270114T160000Z", SeriesID: m.ID, ICalUID: m.ICalUID, Summary: "Koncert",
							Original: gTime2027("2027-01-14T17:00:00"), Start: gTime2027("2027-01-14T17:00:00"), End: gTime2027("2027-01-14T18:00:00")}
					}
					if path == "there back" {
						g.set(part())
						h.sync()
					}
					h.SetClock("2027-01-13 08:00")
					tick()
					prepared := func() (out []todo.Todo) {
						for _, x := range famtest.Do[todo.List](h.World, "bara", "todo_list", famtest.Args{"view": "all", "limit": 100}).Items {
							if x.DueDate != nil && x.DueDate.String() == "2027-01-13" && x.Status != todo.Cancelled {
								out = append(out, x)
							}
						}
						return out
					}
					before := prepared()
					if len(before) != 1 {
						t.Fatalf("prepared: %+v", before)
					}
					if done {
						famtest.Do[any](h.World, "bara", "todo_complete", famtest.Args{"id": before[0].ID, "version": before[0].Version})
					}
					h.SetClock("2027-01-14 16:00")
					h.Advance(12345 * time.Millisecond)
					tick()
					var notice string
					h.Must(h.Pool.QueryRow(ctx, `SELECT id::text FROM notices WHERE kind='event' AND state='sent' AND occurrence='2027-01-14T17:00'`).Scan(&notice))
					if snoozed {
						famtest.Do[any](h.World, "bara", "notice_confirm", famtest.Args{"id": notice, "action": "snooze15"})
					}
					h.Advance(12345 * time.Millisecond)
					ev := now()
					switch path {
					case "hub this", "hub future":
						scope := "this"
						if path == "hub future" {
							scope = "future"
						}
						famtest.Do[calendar.Saved](h.World, "adam", "event_update", famtest.Args{"id": ev.ID, "version": ev.Version,
							"occurrence": ev.Occurrence, "scope": scope, "place": "Hala"})
					case "rule changed here":
						// A changed occurrence the new rule keeps the day of but
						// not the time is dropped for the series'.
						famtest.Do[calendar.Saved](h.World, "adam", "event_update", famtest.Args{"id": ev.ID, "version": ev.Version,
							"occurrence": ev.Occurrence, "scope": "this", "place": "Hala"})
						whole := famtest.Do[calendar.Event](h.World, "adam", "event_get", famtest.Args{"id": ev.ID})
						famtest.Do[calendar.Saved](h.World, "adam", "event_update", famtest.Args{"id": ev.ID, "version": whole.Version,
							"occurrence": ev.Occurrence, "scope": "all", "start": "2027-01-07T18:00"})
					case "there changed":
						h.sync()
						g.set(part())
					case "there back":
						p := part()
						p.Summary = "Trénink"
						g.set(p)
					}
					h.sync()
					h.sync()
					tick()
					tick()
					ev = now()
					var said, others int
					h.Must(h.Pool.QueryRow(ctx, `SELECT count(*) FROM deliveries d JOIN notices n ON n.id=d.notice_id
						WHERE n.kind='event' AND n.key='-60' AND d.state='sent' AND d.at::date='2027-01-14'`).Scan(&said))
					h.Must(h.Pool.QueryRow(ctx, `SELECT count(*) FROM notices WHERE kind='event' AND principal_id<>$1 AND state<>'cancelled'`,
						h.IDs["bara"].Principal.ID).Scan(&others))
					// Put off, it is not said a second time as if it were new.
					want := 1
					if snoozed {
						want = 0
					}
					if path != "rule changed here" && said != want {
						t.Errorf("said %d times", said)
					}
					if others != 0 {
						t.Errorf("%d reminders for somebody else", others)
					}
					if snoozed {
						var waiting string
						h.Must(h.Pool.QueryRow(ctx, `SELECT coalesce(string_agg(object_id::text, ' '), '') FROM notices
							WHERE kind='event' AND key='snooze' AND state='planned'`).Scan(&waiting))
						if waiting != ev.ID && path != "rule changed here" {
							t.Errorf("put off for %q, stands %s", waiting, ev.ID)
						}
					}
					after := prepared()
					if len(after) != 1 || after[0].ID != before[0].ID || done != (after[0].Status == todo.Done) {
						t.Errorf("prepared: %+v", after)
					}
					about := famtest.Do[todo.List](h.World, "bara", "todo_list", famtest.Args{"view": "all", "about": ev.ID}).Items
					found := false
					for _, x := range about {
						found = found || x.ID == before[0].ID
					}
					if !found {
						t.Errorf("not among the tasks about the event: %+v", about)
					}
				})
			}
		}
	}
}
