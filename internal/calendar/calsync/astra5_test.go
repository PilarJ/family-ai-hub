package calsync

import (
	"fmt"
	"strings"
	"testing"

	"familyhub/internal/calendar"
	"familyhub/internal/famtest"
	"familyhub/internal/todo"
)

// davFile is the name of the file that holds the event.
func davFile(dav *fakeDAV, title string) (name string) {
	dav.mu.Lock()
	defer dav.mu.Unlock()
	for href, o := range dav.items {
		if strings.Contains(o.data, "SUMMARY:"+title) {
			name = strings.TrimPrefix(href, davCal)
		}
	}
	return name
}

// blocked is time blocked for a task, known on both sides.
func blocked(t *testing.T, h hub) (todo.Todo, calendar.Event) {
	t.Helper()
	task := famtest.Do[todo.Todo](h.World, "adam", "todo_create", famtest.Args{"title": "Smlouva"})
	famtest.Do[calendar.Saved](h.World, "adam", "event_create", famtest.Args{"title": "Smlouva", "start": "2027-01-07T09:00",
		"calendar": h.cal, "todo_id": task.ID})
	h.sync()
	return task, h.find("Smlouva")
}

// Z69: blocked time does not turn into a series on its own, whichever side
// makes it repeat; a person says, and nothing is left half tied.
func TestBlockedTimeMadeRepeatingOverThere(t *testing.T) {
	for _, hubToo := range []bool{false, true} {
		for _, keepHub := range []bool{false, true} {
			t.Run(fmt.Sprint("hub changed ", hubToo, " keep hub ", keepHub), func(t *testing.T) {
				dav := newDAV()
				h, _ := davHub(t, dav)
				h.sync()
				h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
				task, ev := blocked(t, h)
				file := davFile(dav, "Smlouva")
				if hubToo {
					famtest.Do[calendar.Saved](h.World, "adam", "event_update", famtest.Args{"id": ev.ID, "version": ev.Version, "place": "Doma"})
				}
				dav.put(file, strings.Replace(dav.get(file), "SUMMARY:", "RRULE:FREQ=WEEKLY;COUNT=3\r\nSUMMARY:", 1))
				h.sync()
				h.sync()
				list := h.conflictList()
				if len(list) != 1 || h.find("Smlouva").TodoID != task.ID || h.find("Smlouva").SeriesID != "" {
					t.Fatalf("not asked: %+v, %+v", list, h.find("Smlouva"))
				}
				if !strings.Contains(strings.Join(list[0].Remote.Changes, " "), "vazba na úkol") {
					t.Errorf("not told what goes: %v", list[0].Remote.Changes)
				}
				h.Must(h.s.Resolve(ctx, h.IDs["adam"], list[0].ID, keepHub, list[0].Seen))
				h.sync()
				h.sync()
				events := h.events("2027-01-01", 62)
				var links int
				h.Must(h.Pool.QueryRow(ctx, `SELECT count(*) FROM object_links WHERE to_id=$1 AND relation='blocks'`, task.ID).Scan(&links))
				if keepHub {
					if len(events) != 1 || strings.Contains(dav.get(file), "FREQ=WEEKLY") || links != 1 {
						t.Errorf("here %v, links %d, there:\n%s", events, links, dav.get(file))
					}
				} else if len(events) != 3 || h.find("Smlouva").TodoID != "" || links != 0 {
					t.Errorf("here %v, task %q, links %d", events, h.find("Smlouva").TodoID, links)
				}
				// The term of the task moves either way.
				famtest.Do[todo.Saved](h.World, "adam", "todo_update", famtest.Args{"id": task.ID,
					"version": famtest.Do[todo.Todo](h.World, "adam", "todo_get", famtest.Args{"id": task.ID}).Version,
					"due":     "2027-01-09T10:00", "move_event": true})
				if left := h.conflictList(); len(left) != 0 {
					t.Errorf("open: %+v", left)
				}
			})
		}
	}
}
