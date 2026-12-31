package calsync

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"familyhub/internal/calendar"
	"familyhub/internal/famtest"
)

// sayHala writes the place of the event in the Hub.
func (h hub) sayHala(title string) {
	h.T.Helper()
	ev := h.find(title)
	args := famtest.Args{"id": ev.ID, "version": ev.Version, "place": "Hala"}
	if ev.Occurrence != "" {
		args["scope"], args["occurrence"] = "all", ev.Occurrence
	}
	famtest.Do[calendar.Saved](h.World, "adam", "event_update", args)
}

// runFindingAChange is a run that may end saying that the other side has
// changed under it: the next one finds both versions.
func (h hub) runFindingAChange() {
	h.T.Helper()
	if err := h.s.Sync(ctx, h.binding); err != nil && !errors.Is(err, ErrPrecondition) {
		h.T.Fatal(err)
	}
}

// bothKept: what was written here and what somebody said over there meanwhile
// are both kept for a person, and neither is written over the other.
func (h hub) bothKept(deleted bool, there func() string) {
	h.T.Helper()
	for range 3 {
		h.sync()
	}
	list := h.conflictList()
	if len(list) != 1 || list[0].Hub.Place != "Hala" || list[0].Remote.Deleted != deleted || !deleted && list[0].Remote.Place != "Park" {
		h.T.Fatalf("conflicts %+v", list)
	}
	if got := there(); !deleted && got != "Park" || deleted && got != "" {
		h.T.Errorf("over there %q", got)
	}
}

// Z65: somebody changes the event between our write and the reading that
// confirms it.
func TestGoogleChangeBetweenWriteAndReadingBack(t *testing.T) {
	for _, series := range []bool{false, true} {
		for _, after := range []int{0, 1} { // readings served before the change
			for _, deleted := range []bool{false, true} {
				for _, fresh := range []bool{false, true} {
					if after == 1 && !series {
						continue // a single event is one reading
					}
					t.Run(fmt.Sprint("series ", series, " after ", after, " deleted ", deleted, " new ", fresh), func(t *testing.T) {
						var rule []string
						if series {
							rule = []string{"RRULE:FREQ=WEEKLY;COUNT=3"}
						}
						g, h, front := googleLesson(t, rule...)
						title, id := "Kroužek", "s"
						if fresh {
							title, id = "Nová", ""
							args := famtest.Args{"title": title, "start": "2027-01-08T10:00", "calendar": h.cal, "place": "Hala"}
							if series {
								args["repeat"] = famtest.Args{"freq": "weekly", "count": 3}
							}
							famtest.Do[calendar.Saved](h.World, "adam", "event_create", args)
						} else {
							h.sayHala(title)
						}
						master := func() *gEvent {
							g.mu.Lock()
							defer g.mu.Unlock()
							for key, e := range g.events {
								if e.SeriesID == "" && (key == id || id == "" && e.Summary == title) {
									c := *e
									return &c
								}
							}
							return nil
						}
						wrote, seen, done := false, 0, false
						front.set(func(_ http.ResponseWriter, r *http.Request) bool {
							switch {
							case r.Method == http.MethodPatch || r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/events"):
								wrote = true
							case r.Method == http.MethodGet && wrote && !done:
								if seen == after {
									done = true
									e := *master()
									e.Location = "Park"
									if deleted {
										e.Status = "cancelled"
									}
									g.set(e)
								}
								seen++
							}
							return false
						})
						h.runFindingAChange()
						front.set(nil)
						if !done {
							t.Fatal("nothing changed meanwhile")
						}
						h.bothKept(deleted, func() string {
							if e := master(); e != nil && e.Status != "cancelled" {
								return e.Location
							}
							return ""
						})
					})
				}
			}
		}
	}
}

// The same for a CalDAV server that sends no tag with its answer to a write.
func TestCalDAVChangeBetweenWriteAndReadingBack(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		for _, fresh := range []bool{false, true} {
			t.Run(fmt.Sprint("deleted ", deleted, " new ", fresh), func(t *testing.T) {
				dav := newDAV()
				dav.put("a.ics", single2027("a@x", "Kroužek", "20270107"))
				// A calendar emptied altogether is refused as a fault.
				dav.put("z.ics", single2027("z@x", "Zůstává", "20270130"))
				h, front := davHub(t, dav)
				h.sync()
				h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
				title := "Kroužek"
				if fresh {
					title = "Nová"
					famtest.Do[calendar.Saved](h.World, "adam", "event_create",
						famtest.Args{"title": title, "start": "2027-01-08T10:00", "calendar": h.cal, "place": "Hala"})
				} else {
					h.sayHala(title)
				}
				file, wrote := "", false
				front.set(func(w http.ResponseWriter, r *http.Request) bool {
					switch {
					case r.Method == http.MethodPut:
						rec := httptest.NewRecorder()
						dav.ServeHTTP(rec, r)
						header := rec.Header().Clone()
						header.Del("ETag")
						maps.Copy(w.Header(), header)
						w.WriteHeader(rec.Code)
						_, _ = w.Write(rec.Body.Bytes())
						wrote = true
						return true
					case wrote && file == "":
						file = davFile(dav, title)
						if deleted {
							dav.remove(file)
						} else {
							dav.put(file, strings.Replace(dav.get(file), "LOCATION:Hala", "LOCATION:Park", 1))
						}
					}
					return false
				})
				h.runFindingAChange()
				front.set(nil)
				if file == "" {
					t.Fatal("nothing changed meanwhile")
				}
				h.bothKept(deleted, func() string {
					if name := davFile(dav, title); name != "" && strings.Contains(dav.get(name), "LOCATION:Park") {
						return "Park"
					} else if name != "" {
						return "other"
					}
					return ""
				})
			})
		}
	}
}
