package calsync

// Simulators of the three services, speaking the real protocols over httptest.
// No real account was ever used.

import (
	"cmp"
	"encoding/json"
	"encoding/xml"
	"familyhub/internal/recur"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"familyhub/internal/calendar/ical"
)

type object struct {
	data string
	etag string
	rev  int
}

// fakeDAV is a CalDAV server with one calendar.
type fakeDAV struct {
	mu      sync.Mutex
	rev     int
	items   map[string]*object
	deleted map[string]int // href -> revision
	status  int            // every request answers this
	expired int            // sync tokens below this are refused
	noETag  bool
	secret  string // the password it asks for; empty: "heslo"
	puts    int
}

const davHome = "/dav/calendars/u/"
const davCal = davHome + "rodina/"

func newDAV() *fakeDAV { return &fakeDAV{items: map[string]*object{}, deleted: map[string]int{}} }

func (f *fakeDAV) put(name, data string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.set(davCal+name, data)
}

func (f *fakeDAV) set(href, data string) {
	f.rev++
	f.items[href] = &object{data: data, etag: `"` + strconv.Itoa(f.rev) + `"`, rev: f.rev}
	delete(f.deleted, href)
}

func (f *fakeDAV) remove(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rev++
	delete(f.items, davCal+name)
	f.deleted[davCal+name] = f.rev
}

func (f *fakeDAV) get(name string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if o := f.items[davCal+name]; o != nil {
		return o.data
	}
	return ""
}

func (f *fakeDAV) all() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, o := range f.items {
		out = append(out, o.data)
	}
	slices.Sort(out)
	return out
}

func esc(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func response(href, props string) string {
	return "<d:response><d:href>" + href + "</d:href><d:propstat><d:prop>" + props +
		"</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>"
}

var hrefs = regexp.MustCompile(`<d:href>([^<]+)</d:href>`)
var syncToken = regexp.MustCompile(`<d:sync-token>tok-(\d+)</d:sync-token>`)

func (f *fakeDAV) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if user, password, ok := r.BasicAuth(); !ok || user != "u" || password != cmp.Or(f.secret, "heslo") {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if f.status != 0 {
		w.WriteHeader(f.status)
		return
	}
	body, _ := io.ReadAll(r.Body)
	req := string(body)
	multi := func(parts ...string) {
		w.WriteHeader(http.StatusMultiStatus)
		fmt.Fprint(w, `<?xml version="1.0"?><d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav" xmlns:s="http://calendarserver.org/ns/">`+
			strings.Join(parts, "")+`</d:multistatus>`)
	}
	switch {
	case r.URL.Path == "/.well-known/caldav":
		http.Redirect(w, r, "/dav/", http.StatusMovedPermanently)
	case r.Method == "PROPFIND" && strings.Contains(req, "current-user-principal"):
		multi(response("/dav/", "<d:current-user-principal><d:href>/dav/principals/u/</d:href></d:current-user-principal>"))
	case r.Method == "PROPFIND" && strings.Contains(req, "calendar-home-set"):
		multi(response(r.URL.Path, "<c:calendar-home-set><d:href>"+davHome+"</d:href></c:calendar-home-set>"))
	case r.Method == "PROPFIND" && r.URL.Path == davHome:
		multi(response(davHome, "<d:resourcetype><d:collection/></d:resourcetype>"),
			response(davCal, `<d:resourcetype><d:collection/><c:calendar/></d:resourcetype><d:displayname>Rodina</d:displayname>`+
				`<c:supported-calendar-component-set><c:comp name="VEVENT"/></c:supported-calendar-component-set>`+
				`<d:current-user-privilege-set><d:privilege><d:write/></d:privilege></d:current-user-privilege-set>`))
	case r.Method == "PROPFIND" && r.Header.Get("Depth") == "0":
		multi(response(davCal, fmt.Sprintf("<s:getctag>c%d</s:getctag><d:sync-token>tok-%d</d:sync-token>", f.rev, f.rev)))
	case r.Method == "PROPFIND":
		parts := []string{response(davCal, "<d:getetag/>")}
		for href, o := range f.items {
			parts = append(parts, response(href, "<d:getetag>"+esc(o.etag)+"</d:getetag>"))
		}
		multi(parts...)
	case r.Method == "REPORT" && strings.Contains(req, "sync-collection"):
		m := syncToken.FindStringSubmatch(req)
		since, _ := strconv.Atoi(m[1])
		if since < f.expired {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `<d:error xmlns:d="DAV:"><d:valid-sync-token/></d:error>`)
			return
		}
		parts := []string{}
		for href, o := range f.items {
			if o.rev > since {
				parts = append(parts, response(href, "<d:getetag>"+esc(o.etag)+"</d:getetag>"))
			}
		}
		for href, rev := range f.deleted {
			if rev > since {
				parts = append(parts, "<d:response><d:href>"+href+"</d:href><d:status>HTTP/1.1 404 Not Found</d:status></d:response>")
			}
		}
		multi(append(parts, fmt.Sprintf("<d:sync-token>tok-%d</d:sync-token>", f.rev))...)
	case r.Method == "REPORT":
		var parts []string
		for _, m := range hrefs.FindAllStringSubmatch(req, -1) {
			if o := f.items[m[1]]; o != nil {
				parts = append(parts, response(m[1], "<d:getetag>"+esc(o.etag)+"</d:getetag><c:calendar-data>"+esc(o.data)+"</c:calendar-data>"))
			}
		}
		multi(parts...)
	case r.Method == http.MethodGet && f.items[r.URL.Path] != nil:
		fmt.Fprint(w, f.items[r.URL.Path].data)
	case r.Method == http.MethodPut || r.Method == http.MethodDelete:
		o := f.items[r.URL.Path]
		if match := r.Header.Get("If-Match"); match != "" && (o == nil || o.etag != match) ||
			r.Header.Get("If-None-Match") == "*" && o != nil {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		if r.Method == http.MethodDelete {
			f.rev++
			delete(f.items, r.URL.Path)
			f.deleted[r.URL.Path] = f.rev
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// A strict server takes no zone without its definition.
		if undefined([]byte(req)) != "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.puts++
		f.set(r.URL.Path, req)
		if !f.noETag {
			w.Header().Set("ETag", f.items[r.URL.Path].etag)
		}
		w.WriteHeader(http.StatusCreated)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// fakeGoogle is the part of the Calendar API and OAuth that is used.
type fakeGoogle struct {
	mu      sync.Mutex
	rev     int
	events  map[string]*gEvent
	changed map[string]int
	gone    int // sync tokens below this get 410
}

func newGoogle() *fakeGoogle {
	return &fakeGoogle{events: map[string]*gEvent{}, changed: map[string]int{}}
}

func (f *fakeGoogle) set(e gEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.store(e)
}

func (f *fakeGoogle) store(e gEvent) *gEvent {
	f.rev++
	e.ETag = `"g` + strconv.Itoa(f.rev) + `"`
	if e.Status == "" {
		e.Status = "confirmed"
	}
	if e.ICalUID == "" {
		e.ICalUID = e.ID + "@google.com"
		if e.SeriesID != "" {
			e.ICalUID = e.SeriesID + "@google.com"
		}
	}
	f.events[e.ID], f.changed[e.ID] = &e, f.rev
	return &e
}

func (f *fakeGoogle) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	if r.URL.Path == "/token" {
		_ = r.ParseForm()
		if r.PostForm.Get("client_secret") != "tajemstvi" ||
			(r.PostForm.Get("grant_type") == "authorization_code" && r.PostForm.Get("code") != "kod") ||
			(r.PostForm.Get("grant_type") == "refresh_token" && r.PostForm.Get("refresh_token") != "obnova") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		reply(map[string]string{"access_token": "pristup", "refresh_token": "obnova"})
		return
	}
	if r.Header.Get("Authorization") != "Bearer pristup" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if r.URL.Path == "/users/me/calendarList" {
		reply(map[string]any{"items": []map[string]string{{"id": "rodina", "summary": "Rodina", "accessRole": "owner"}}})
		return
	}
	rest, ok := strings.CutPrefix(r.URL.Path, "/calendars/rodina/events")
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	id := strings.TrimPrefix(rest, "/")
	q := r.URL.Query()
	var in gEvent
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&in)
	}
	old := f.events[id]
	if old == nil {
		old = f.instance(id) // an occurrence exists before its first change
	}
	if m := r.Header.Get("If-Match"); m != "" && (old == nil || old.ETag != m) {
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}
	switch {
	case r.Method == http.MethodGet && id == "":
		since, _ := strconv.Atoi(q.Get("syncToken"))
		if q.Get("syncToken") != "" && since < f.gone {
			w.WriteHeader(http.StatusGone)
			return
		}
		out := gPage{Sync: strconv.Itoa(f.rev), Items: []gEvent{}}
		for key, e := range f.events {
			switch {
			case q.Get("iCalUID") != "":
				if e.ICalUID != q.Get("iCalUID") {
					continue
				}
			case q.Get("syncToken") != "":
				if f.changed[key] <= since {
					continue
				}
			case q.Get("timeMin") != "" && len(e.Recurrence) == 0 && e.Start != nil:
				// A full listing holds only what lies in the asked range.
				from, _ := time.Parse(time.RFC3339, q.Get("timeMin"))
				to, _ := time.Parse(time.RFC3339, q.Get("timeMax"))
				if at, err := time.Parse(time.RFC3339, e.Start.DateTime); err == nil && (at.Before(from) || at.After(to)) {
					continue
				}
			}
			out.Items = append(out.Items, *e)
		}
		reply(out)
	case r.Method == http.MethodGet && old != nil:
		reply(old)
	case r.Method == http.MethodPost && f.events[in.ID] != nil:
		w.WriteHeader(http.StatusConflict)
	case r.Method == http.MethodPost:
		reply(f.store(in))
	case r.Method == http.MethodPatch:
		if old == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		next := *old
		next.Summary, next.Location, next.Description = in.Summary, in.Location, in.Description
		// PATCH leaves what is not named as it was.
		if in.Start != nil {
			next.Start = in.Start
		}
		if in.End != nil {
			next.End = in.End
		}
		if in.Recurrence != nil {
			next.Recurrence = in.Recurrence
		}
		if in.Status != "" {
			next.Status = in.Status
		}
		reply(f.store(next))
	case r.Method == http.MethodDelete && old != nil:
		next := *old
		next.Status = "cancelled"
		f.store(next)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// instance is one not yet changed occurrence of a series.
func (f *fakeGoogle) instance(id string) *gEvent {
	series, at, ok := strings.Cut(id, "_")
	master := f.events[series]
	if !ok || master == nil {
		return nil
	}
	start, err := time.Parse("20060102T150405Z", at)
	if err != nil || !generates(*master, start) {
		return nil
	}
	// An occurrence is named by its start to the second: an added date by that
	// of its RDATE, any other by that of the start of the series.
	first, err := time.Parse(time.RFC3339, master.Start.DateTime)
	if err != nil {
		return nil
	}
	seconds := first.Second()
	prague, err := time.LoadLocation("Europe/Prague")
	if err != nil {
		return nil
	}
	minute := start.In(prague).Format("20060102T1504")
	for _, line := range master.Recurrence {
		if _, values, ok := strings.Cut(line, ":"); ok && strings.HasPrefix(line, "RDATE") {
			for v := range strings.SplitSeq(values, ",") {
				if strings.HasPrefix(v, minute) {
					seconds, _ = strconv.Atoi(v[len(minute):])
				}
			}
		}
	}
	if start.Second() != seconds {
		return nil
	}
	// An instance is told in the zone of its series.
	zone, in := "Europe/Prague", prague
	if l, err := time.LoadLocation(master.Start.TimeZone); err == nil && master.Start.TimeZone != "" {
		zone, in = master.Start.TimeZone, l
	}
	moment := &gTime{DateTime: start.In(in).Format(time.RFC3339), TimeZone: zone}
	from, err1 := time.Parse(time.RFC3339, master.Start.DateTime)
	to, err2 := time.Parse(time.RFC3339, master.End.DateTime)
	if err1 != nil || err2 != nil {
		return nil
	}
	end := &gTime{DateTime: start.Add(to.Sub(from)).In(in).Format(time.RFC3339), TimeZone: zone}
	return &gEvent{ID: id, SeriesID: series, Original: moment, ETag: `"virtual"`, ICalUID: master.ICalUID,
		Summary: master.Summary, Location: master.Location, Description: master.Description, Start: moment, End: end}
}

// generates tells whether the rule of the series, as it now is, has an
// occurrence starting then; one it leaves out by date counts. The reference
// names an instance by its time "according to the recurrence data"; that the
// service knows no other is taken from that and was not seen.
func generates(master gEvent, start time.Time) bool {
	p := &google{}
	p.household, _ = time.LoadLocation("Europe/Prague")
	res, ok := p.resource(master, nil)
	if !ok || res.Locked {
		return true
	}
	loc, ok := zoneByName(res.Master.TZ)
	if !ok {
		return true
	}
	day := recur.DateOf(start, loc)
	return occurs(res.Master, day, start.In(loc).Format(keyTime), p.household)
}

// fakeFeed is an ICS address.
type fakeFeed struct {
	mu     sync.Mutex
	text   string
	status int
}

func (f *fakeFeed) set(text string, status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.text, f.status = text, status
}

func (f *fakeFeed) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.status != 0 {
		w.WriteHeader(f.status)
		return
	}
	w.Header().Set("Content-Type", "text/calendar")
	fmt.Fprint(w, f.text)
}

// undefined is the first zone the object names and does not define; UTC is
// written with a Z and has none.
func undefined(data []byte) string {
	root, err := ical.Parse(data)
	if err != nil {
		return ""
	}
	defined := map[string]bool{}
	for _, c := range root.Children {
		if c.Name == "VTIMEZONE" {
			defined[c.Text("TZID")] = true
		}
	}
	for _, c := range root.Children {
		for _, p := range c.Props {
			if tz := p.Param("TZID"); tz != "" && !defined[tz] {
				return p.Name + ";TZID=" + tz
			}
		}
	}
	return ""
}
