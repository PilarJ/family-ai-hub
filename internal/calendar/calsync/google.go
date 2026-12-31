package calsync

// Google Calendar API v3.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"familyhub/internal/calendar"
	"familyhub/internal/calendar/ical"
	"familyhub/internal/recur"
)

// Addresses of Google; tests point them at a simulator.
var (
	GoogleAPI   = "https://www.googleapis.com/calendar/v3"
	GoogleToken = "https://oauth2.googleapis.com/token"
	GoogleAuth  = "https://accounts.google.com/o/oauth2/v2/auth"
)

const googleScope = "https://www.googleapis.com/auth/calendar.events https://www.googleapis.com/auth/calendar.calendarlist.readonly"

type google struct {
	http      *http.Client
	secret    secret
	household *time.Location
	access    string
}

type gTime struct {
	Date     string `json:"date,omitempty"`
	DateTime string `json:"dateTime,omitempty"`
	TimeZone string `json:"timeZone,omitempty"`
}

type gEvent struct {
	ID          string   `json:"id,omitempty"`
	ETag        string   `json:"etag,omitempty"`
	ICalUID     string   `json:"iCalUID,omitempty"`
	Status      string   `json:"status,omitempty"`
	Summary     string   `json:"summary"`
	Location    string   `json:"location"`
	Description string   `json:"description"`
	Start       *gTime   `json:"start,omitempty"`
	End         *gTime   `json:"end,omitempty"`
	Recurrence  []string `json:"recurrence,omitzero"` // empty ends the repeating
	SeriesID    string   `json:"recurringEventId,omitempty"`
	Original    *gTime   `json:"originalStartTime,omitempty"`
}

type gPage struct {
	Items []gEvent `json:"items"`
	Next  string   `json:"nextPageToken"`
	Sync  string   `json:"nextSyncToken"`
}

// token trades the refresh token (or a fresh code) for an access token.
func googleTokenCall(ctx context.Context, hc *http.Client, form url.Values) (access, refresh string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, GoogleToken, strings.NewReader(form.Encode()))
	if err != nil {
		return "", "", ErrAnswer
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := hc.Do(req)
	if err != nil {
		return "", "", err
	}
	data, err := readAll(res)
	if err != nil {
		return "", "", err
	}
	if res.StatusCode == http.StatusBadRequest {
		return "", "", ErrAuth // invalid_grant: revoked or expired
	}
	if err := statusError(res.StatusCode); err != nil {
		return "", "", err
	}
	var out struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
	}
	if json.Unmarshal(data, &out) != nil || out.Access == "" {
		return "", "", ErrAnswer
	}
	return out.Access, out.Refresh, nil
}

// call makes one request. confirmed, if given, says what a successful change
// left there; out is filled by then.
func (p *google) call(ctx context.Context, method, path string, in, out any, ifMatch string, confirmed ...func() written) error {
	if p.access == "" {
		access, _, err := googleTokenCall(ctx, p.http, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {p.secret.Refresh},
			"client_id": {p.secret.ClientID}, "client_secret": {p.secret.ClientSecret}})
		if err != nil {
			return err
		}
		p.access = access
	}
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return err
		}
	}
	var status int
	send := func(ctx context.Context) (*written, error) {
		req, err := http.NewRequestWithContext(ctx, method, GoogleAPI+path, bytes.NewReader(body))
		if err != nil {
			return nil, ErrAnswer
		}
		req.Header.Set("Authorization", "Bearer "+p.access)
		if in != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if ifMatch != "" {
			req.Header.Set("If-Match", ifMatch)
		}
		res, err := p.http.Do(req)
		if err != nil {
			return nil, err
		}
		data, err := readAll(res)
		if err != nil {
			return nil, err
		}
		status = res.StatusCode
		if statusError(status) != nil || status == http.StatusConflict {
			return nil, nil
		}
		if out != nil && json.Unmarshal(data, out) != nil {
			return nil, ErrAnswer
		}
		if len(confirmed) == 0 {
			return nil, nil
		}
		w := confirmed[0]()
		return &w, nil
	}
	var err error
	if method == http.MethodGet {
		_, err = send(ctx)
	} else {
		err = changing(ctx, send)
	}
	if err != nil {
		return err
	}
	switch {
	case status == http.StatusConflict && method == http.MethodPost:
		return errIDTaken
	case status == http.StatusGone && method == http.MethodGet:
		return ErrCursorExpired
	case status == http.StatusGone && method == http.MethodDelete:
		return nil
	}
	return statusError(status)
}

func (p *google) Calendars(ctx context.Context) ([]Remote, error) {
	var out []Remote
	page := ""
	for range 20 {
		var list struct {
			Items []struct {
				ID      string `json:"id"`
				Summary string `json:"summary"`
				Role    string `json:"accessRole"`
			} `json:"items"`
			Next string `json:"nextPageToken"`
		}
		if err := p.call(ctx, http.MethodGet, "/users/me/calendarList?pageToken="+url.QueryEscape(page), nil, &list, ""); err != nil {
			return nil, err
		}
		for _, c := range list.Items {
			out = append(out, Remote{Ref: c.ID, Name: c.Summary, ReadOnly: c.Role != "writer" && c.Role != "owner"})
		}
		if page = list.Next; page == "" {
			break
		}
	}
	return out, nil
}

func (p *google) events(ctx context.Context, ref string, q url.Values) (list []gEvent, sync string, err error) {
	q.Set("maxResults", "2500")
	q.Set("showDeleted", "true")
	for range 40 {
		var page gPage
		if err := p.call(ctx, http.MethodGet, "/calendars/"+url.PathEscape(ref)+"/events?"+q.Encode(), nil, &page, ""); err != nil {
			return nil, "", err
		}
		list = append(list, page.Items...)
		if page.Next == "" {
			return list, page.Sync, nil
		}
		q.Set("pageToken", page.Next)
	}
	return nil, "", ErrAnswer
}

// series reads one event with all its changed occurrences.
func (p *google) series(ctx context.Context, ref, id string) ([]gEvent, error) {
	var master gEvent
	if err := p.call(ctx, http.MethodGet, "/calendars/"+url.PathEscape(ref)+"/events/"+url.PathEscape(id), nil, &master, ""); err != nil {
		return nil, err
	}
	if master.Status == "cancelled" || master.ICalUID == "" || len(master.Recurrence) == 0 {
		return []gEvent{master}, nil
	}
	parts, _, err := p.events(ctx, ref, url.Values{"iCalUID": {master.ICalUID}})
	return parts, err
}

// tag of a series is made of the tags of all its parts.
func gTag(parts []gEvent) string {
	tags := make([]string, len(parts))
	for i, e := range parts {
		tags[i] = e.ID + "=" + e.ETag
	}
	slices.Sort(tags)
	raw, _ := json.Marshal(tags)
	return string(raw)
}

func (p *google) Changes(ctx context.Context, q Request) (Delta, error) {
	d := Delta{Full: q.Cursor == ""}
	query := url.Values{"singleEvents": {"false"}}
	if d.Full {
		query.Set("timeMin", q.From.UTC().Format(time.RFC3339))
		query.Set("timeMax", q.To.UTC().Format(time.RFC3339))
	} else {
		query.Set("syncToken", q.Cursor)
	}
	list, sync, err := p.events(ctx, q.Ref, query)
	if err != nil {
		return d, err
	}
	d.Cursor = sync
	groups := map[string][]gEvent{}
	for _, e := range list {
		id := e.ID
		if e.SeriesID != "" {
			id = e.SeriesID
		}
		groups[id] = append(groups[id], e)
	}
	seen := map[string]bool{}
	add := func(id string, parts []gEvent) {
		i := slices.IndexFunc(parts, func(e gEvent) bool { return e.ID == id })
		if i < 0 {
			return // only occurrences, outside the range
		}
		seen[id] = true
		if parts[i].Status == "cancelled" {
			d.Deleted = append(d.Deleted, id)
			return
		}
		if d.Full {
			d.Present = append(d.Present, id)
		}
		if tag := gTag(parts); q.Known[id] != tag {
			it := Item{Href: id, ETag: tag}
			var ok bool
			it.Res, ok = p.resource(parts[i], parts)
			it.Bad = !ok
			it.Raw = gRaw(parts[i])
			d.Items = append(d.Items, it)
		}
	}
	for id, parts := range groups {
		i := slices.IndexFunc(parts, func(e gEvent) bool { return e.ID == id })
		if i >= 0 && parts[i].Status == "cancelled" {
			d.Deleted = append(d.Deleted, id)
			seen[id] = true
			continue
		}
		// An incremental answer holds only what changed, and a listing by dates
		// leaves out occurrences moved away: fetch the whole series.
		if !d.Full && (i < 0 || len(parts[i].Recurrence) > 0 || parts[i].SeriesID != "") || d.Full && i >= 0 && len(parts[i].Recurrence) > 0 {
			var err error
			if parts, err = p.series(ctx, q.Ref, id); err != nil {
				return d, err
			}
		}
		add(id, parts)
	}
	// What the Hub has in the range and the listing left out is asked for by name:
	// it may only have moved out of the range.
	for _, id := range q.InRange {
		if !d.Full || seen[id] {
			continue
		}
		parts, err := p.series(ctx, q.Ref, id)
		switch {
		case errors.Is(err, ErrGone), errors.Is(err, ErrCursorExpired): // 404 and 410
			d.Deleted = append(d.Deleted, id)
		case errors.Is(err, ErrAuth): // refused: it stays
			d.Present = append(d.Present, id)
		case err != nil:
			return d, err
		default:
			add(id, parts)
		}
	}
	slices.SortFunc(d.Items, func(a, b Item) int { return strings.Compare(a.Href, b.Href) })
	return d, nil
}

// gRaw keeps the tag of the main event for conditional requests.
func gRaw(e gEvent) string {
	raw, _ := json.Marshal(map[string]string{"etag": e.ETag}) // strings cannot fail
	return string(raw)
}

// spec reads one Google event through the iCalendar reader's rules of time.
func (p *google) spec(e gEvent) (calendar.Spec, bool, bool) {
	s := calendar.Spec{Title: e.Summary, Place: e.Location, Note: e.Description, Days: 1}
	if e.Start == nil || e.End == nil {
		return s, false, false
	}
	if e.Start.Date != "" {
		from, err1 := recur.ParseDate(e.Start.Date)
		to, err2 := recur.ParseDate(e.End.Date)
		if err1 != nil || err2 != nil {
			return s, false, false
		}
		s.AllDay, s.Date, s.TZ = true, from, p.household.String()
		s.Days = 0
		for d := from; d.Before(to) && s.Days < 366; d = d.AddDays(1) {
			s.Days++
		}
		s.Days = max(s.Days, 1)
		return s, false, true
	}
	from, err1 := time.Parse(time.RFC3339, e.Start.DateTime)
	to, err2 := time.Parse(time.RFC3339, e.End.DateTime)
	if err1 != nil || err2 != nil {
		return s, false, false
	}
	loc, locked := p.household, false
	if e.Start.TimeZone != "" {
		if l, ok := zoneByName(e.Start.TimeZone); ok {
			loc = l
		} else {
			locked = true
		}
	}
	s.SetStart(from, loc)
	s.Minutes = max(int(to.Sub(from)/time.Minute), 0)
	return s, locked, true
}

func (p *google) resource(master gEvent, parts []gEvent) (calendar.Resource, bool) {
	s, locked, ok := p.spec(master)
	res := calendar.Resource{UID: identityOf(master), Locked: locked}
	if !ok {
		return res, false
	}
	// The recurrence lines are iCalendar: read them with the same code.
	if len(master.Recurrence) > 0 {
		lines, err := gLines(master, s)
		if err != nil {
			return res, false
		}
		from, ok := single(lines, p.household)
		if !ok {
			return res, false
		}
		s.Rule, s.StartCounts, s.ExDates, s.RDates = from.Master.Rule, from.Master.StartCounts, from.Master.ExDates, from.Master.RDates
		res.Locked = res.Locked || from.Locked
	}
	res.Master = s
	// Whether the occurrences of the series can be told; not so of a rule the
	// Hub does not read.
	known := len(master.Recurrence) == 0 || !res.Locked
	for _, e := range parts {
		if e.SeriesID == "" || e.Original == nil {
			continue
		}
		k, ok := gKey(e, s)
		if !ok {
			res.Locked = true
			continue
		}
		// One left behind by a change of the series is no occurrence of it and
		// is not passed off as one. A write of the series takes it away.
		if day, _, _ := strings.Cut(k, "T"); known {
			d, err := recur.ParseDate(day)
			if err != nil || len(master.Recurrence) == 0 || !occurs(res.Master, d, k, p.household) {
				continue
			}
		}
		if e.Status == "cancelled" {
			res.Master.ExDates = append(res.Master.ExDates, k)
			continue
		}
		o, locked, ok := p.spec(e)
		if !ok {
			res.Locked = true
			continue
		}
		res.Locked = res.Locked || locked
		if res.Overrides == nil {
			res.Overrides = map[string]calendar.Spec{}
		}
		res.Overrides[k] = o
	}
	return res, true
}

// gLines is the repetition of a series as iCalendar text.
func gLines(master gEvent, s calendar.Spec) ([]byte, error) {
	start, err := timeProp("DTSTART", s.AllDay, s.TZ, calendar.OccurrenceKey(s.Date, s.Time))
	if err != nil {
		return nil, err
	}
	lines := append([]string{"BEGIN:VCALENDAR", "BEGIN:VEVENT", "UID:x", gLine(start)}, master.Recurrence...)
	return []byte(strings.Join(append(lines, "END:VEVENT", "END:VCALENDAR", ""), "\n")), nil
}

// gLine writes a property as Google takes its recurrence lines.
func gLine(p ical.Prop) string {
	line := p.Name
	for _, x := range p.Params {
		line += ";" + x.Name + "=" + x.Values[0]
	}
	return line + ":" + p.Value
}

// gKey is the key of an occurrence in its series.
func gKey(e gEvent, s calendar.Spec) (string, bool) {
	if e.Original == nil {
		return "", false
	}
	if e.Original.Date != "" {
		return e.Original.Date, true
	}
	at, err := time.Parse(time.RFC3339, e.Original.DateTime)
	loc, ok := zoneByName(s.TZ)
	if err != nil || !ok {
		return "", false
	}
	return at.In(loc).Format(keyTime), true
}

// said reads an event with its exact times.
func (p *google) said(e gEvent) (*said, bool) {
	s, _, ok := p.spec(e)
	if !ok {
		return nil, false
	}
	out := &said{spec: s}
	if s.AllDay {
		return out, true
	}
	from, err1 := time.Parse(time.RFC3339, e.Start.DateTime)
	to, err2 := time.Parse(time.RFC3339, e.End.DateTime)
	out.from, out.to = from, to
	return out, err1 == nil && err2 == nil
}

// basis is what Google says of a series that is going to be written as s.
func (p *google) basis(master gEvent, parts []gEvent, s calendar.Spec) (b basis) {
	b.series, _ = p.said(master)
	if b.series != nil && len(master.Recurrence) > 0 {
		if lines, err := gLines(master, b.series.spec); err == nil {
			if root, err := ical.Parse(lines); err == nil {
				for _, c := range root.Children {
					b.added = newReading(root, p.household).added(c, s)
				}
			}
		}
	}
	b.parts = map[string]*said{}
	for _, e := range parts {
		if k, ok := gKey(e, s); ok && e.SeriesID != "" && e.Status != "cancelled" {
			b.parts[k], _ = p.said(e)
		}
	}
	return b
}

// gTimes names the start and end of a timed event.
func gTimes(e *gEvent, s calendar.Spec, from, to time.Time) error {
	if s.AllDay {
		return nil
	}
	loc, err := time.LoadLocation(s.TZ)
	if err != nil {
		return ErrUnsupported
	}
	e.Start = &gTime{DateTime: from.In(loc).Format(time.RFC3339), TimeZone: s.TZ}
	e.End = &gTime{DateTime: to.In(loc).Format(time.RFC3339), TimeZone: s.TZ}
	return nil
}

func gBody(s calendar.Spec) (gEvent, error) {
	e := gEvent{Summary: s.Title, Location: s.Place, Description: s.Note}
	if s.AllDay {
		e.Start, e.End = &gTime{Date: s.Date.String()}, &gTime{Date: s.Date.AddDays(max(s.Days, 1)).String()}
		return e, nil
	}
	loc, err := time.LoadLocation(s.TZ)
	if err != nil {
		return e, ErrUnsupported
	}
	at, err := startOf(s, loc)
	if err != nil {
		return e, ErrUnsupported
	}
	e.Start = &gTime{DateTime: at.In(loc).Format(time.RFC3339), TimeZone: s.TZ}
	e.End = &gTime{DateTime: at.Add(time.Duration(s.Minutes) * time.Minute).In(loc).Format(time.RFC3339), TimeZone: s.TZ}
	return e, nil
}

var errIDTaken = errors.New("calsync: the id is taken")

// An event of the Hub gets an id made from its identity, so that a write whose
// answer was lost is recognised when it is read back.
var ownID = regexp.MustCompile(`^fh([0-9a-f]{8})([0-9a-f]{4})([0-9a-f]{4})([0-9a-f]{4})([0-9a-f]{12})$`)

func googleID(uid string) string {
	if own, ok := strings.CutSuffix(uid, "@familyhub"); ok {
		if id := "fh" + strings.ReplaceAll(own, "-", ""); ownID.MatchString(id) {
			return id
		}
	}
	id := make([]byte, 16)
	_, _ = rand.Read(id) // never fails
	return "fx" + hex.EncodeToString(id)
}

// identity of an event as the Hub knows it.
func identityOf(e gEvent) string {
	if m := ownID.FindStringSubmatch(e.ID); m != nil {
		return strings.Join(m[1:], "-") + "@familyhub"
	}
	return e.ICalUID
}

// instanceID is how Google names one occurrence of a series: by its original
// start, to the second.
func instanceID(series, key string, t timing) (string, error) {
	if t.series.AllDay {
		return series + "_" + strings.ReplaceAll(key, "-", ""), nil
	}
	due, err := t.due(key)
	if err != nil {
		return "", err
	}
	return series + "_" + due.UTC().Format("20060102T150405Z"), nil
}

func (p *google) Put(ctx context.Context, ref string, it Item) (Item, error) {
	s := it.Res.Master
	body, err := gBody(s)
	if err != nil {
		return it, err
	}
	base := "/calendars/" + url.PathEscape(ref) + "/events"
	// now is what is there; cur says it the way the Hub reads it.
	var now []gEvent
	var master gEvent
	var cur calendar.Resource
	tags := map[string]string{} // id -> etag, of the parts the Hub knows of
	wrote := false
	var t timing
	// write names in body the times and the repetition the series will have over
	// what Google says of it now.
	write := func(from basis) (err error) {
		if t, err = newTiming(s, from); err != nil {
			return err
		}
		if err := gTimes(&body, s, t.from, t.to); err != nil {
			return err
		}
		body.Recurrence = nil
		if s.Rule == nil && len(s.RDates) == 0 {
			return nil
		}
		if s.Rule != nil {
			rule, err := s.Series().RRULE()
			if err != nil {
				return ErrUnsupported
			}
			body.Recurrence = []string{"RRULE:" + rule}
		}
		for _, d := range []struct {
			name string
			keys []string
		}{{"EXDATE", s.ExDates}, {"RDATE", s.RDates}} {
			props, err := t.dates(d.name, d.keys)
			if err != nil {
				return err
			}
			for _, x := range props {
				body.Recurrence = append(body.Recurrence, gLine(x))
			}
		}
		return nil
	}
	// there says what a confirmed change left there.
	there := func(saved *gEvent, isMaster bool) func() written {
		return func() written {
			if isMaster {
				master = *saved
				if it.Href == "" {
					it.Href = saved.ID
				}
			}
			tags[saved.ID] = saved.ETag
			now := it
			now.ETag, now.Raw, now.Res.UID = tagOf(tags), gRaw(master), identityOf(master)
			return written{item: now}
		}
	}
	// under holds while the series over there still has the occurrences this
	// write was made from: an occurrence is written under no other series. The
	// service cannot make one write conditional on another event, so a change
	// between this look and the write is found by the reading back.
	under := func() error {
		var at gEvent
		err := p.call(ctx, http.MethodGet, base+"/"+url.PathEscape(it.Href), nil, &at, "")
		if errors.Is(err, ErrGone) {
			return ErrPrecondition
		}
		if err == nil && !sameOccurrences(master, at) {
			return ErrPrecondition
		}
		return err
	}
	// failed tells the caller what did arrive.
	failed := func(err error) (Item, error) {
		if !wrote {
			return it, err
		}
		it.ETag, it.Raw, it.Res.UID = tagOf(tags), gRaw(master), identityOf(master)
		return it, &partial{err}
	}
	if it.Href == "" {
		if err := write(basis{}); err != nil {
			return it, err
		}
		body.ID = googleID(it.Res.UID)
		var saved gEvent
		err := p.call(ctx, http.MethodPost, base, body, &saved, "", there(&saved, true))
		if errors.Is(err, errIDTaken) {
			body.ID = googleID("") // an id of a deleted event cannot be used again
			err = p.call(ctx, http.MethodPost, base, body, &saved, "", there(&saved, true))
		}
		if err != nil {
			return it, err
		}
		wrote = true
	} else {
		var err error
		now, err = p.series(ctx, ref, it.Href)
		if errors.Is(err, ErrGone) || errors.Is(err, ErrCursorExpired) {
			return it, ErrPrecondition // deleted over there: the next reading says so
		}
		if err != nil {
			return it, err
		}
		i := slices.IndexFunc(now, func(e gEvent) bool { return e.ID == it.Href })
		// The tag stands for the series and every changed occurrence.
		if i < 0 || gTag(now) != it.ETag {
			return it, ErrPrecondition
		}
		master = now[i]
		cur, _ = p.resource(master, now)
		for _, e := range now {
			tags[e.ID] = e.ETag
		}
		if err := write(p.basis(master, now, s)); err != nil {
			return it, err
		}
		if body.Recurrence == nil && len(master.Recurrence) > 0 {
			body.Recurrence = []string{} // left out, PATCH would keep it
		}
		if !same(cur.Master, it.Res.Master) {
			// PATCH leaves what the Hub does not know (guests, colours) as it was,
			// and times it does not name keep their form.
			if sameTime(cur.Master, it.Res.Master) {
				body.Start, body.End = nil, nil
			}
			var saved gEvent
			if err := p.call(ctx, http.MethodPatch, base+"/"+url.PathEscape(it.Href), body, &saved, master.ETag, there(&saved, true)); err != nil {
				return it, err
			}
			master, wrote = saved, true
			tags[master.ID] = master.ETag
		}
	}
	for _, key := range slices.Sorted(maps.Keys(it.Res.Overrides)) {
		o := it.Res.Overrides[key]
		if have, ok := cur.Overrides[key]; ok && same(have, o) {
			continue
		}
		id, err := instanceID(it.Href, key, t)
		if err != nil {
			return failed(err)
		}
		part, err := gBody(o)
		if err != nil {
			return failed(err)
		}
		// What the occurrence said before; one nobody had changed takes place
		// when the series says.
		before, changed := cur.Overrides[key]
		if !changed {
			before = s
			day, clock, _ := strings.Cut(key, "T")
			if before.Date, err = recur.ParseDate(day); err != nil {
				return failed(ErrUnsupported)
			}
			before.Time, before.Later = clock, false
		}
		due, err := t.due(key)
		if err != nil {
			return failed(err)
		}
		from, to, err := t.span(o, t.parts[key], due)
		if err == nil {
			err = gTimes(&part, o, from, to)
		}
		if err != nil {
			return failed(err)
		}
		// Cancelled over there, it has to be brought back, with its times.
		part.Status = "confirmed"
		if it.Href != "" && sameTime(before, o) && !slices.Contains(cur.Master.ExDates, key) {
			part.Start, part.End = nil, nil
		}
		path := base + "/" + url.PathEscape(id)
		var found, saved gEvent
		if err := p.call(ctx, http.MethodGet, path, nil, &found, ""); err != nil {
			return failed(vanished(err))
		}
		// A changed occurrence must still say what it said a moment ago, and
		// one nobody had changed what the series makes of it. The tag of the
		// request is that of what was compared.
		if i := slices.IndexFunc(now, func(e gEvent) bool { return e.ID == id }); i >= 0 {
			before, _, _ := p.spec(now[i])
			after, _, _ := p.spec(found)
			if now[i].Status != found.Status || !same(before, after) {
				return failed(ErrPrecondition)
			}
		} else if !untouched(t, master, key, found) {
			return failed(ErrPrecondition)
		}
		if err := under(); err != nil {
			return failed(err)
		}
		if err := p.call(ctx, http.MethodPatch, path, part, &saved, found.ETag, there(&saved, false)); err != nil {
			return failed(vanished(err))
		}
		wrote = true
		tags[saved.ID] = saved.ETag
	}
	// What was changed or cancelled over there and is not so here goes back to
	// what the series says, or is cancelled: also an occurrence the series no
	// longer has. Writing only what the Hub has would leave it there for good.
	for _, e := range now {
		if it.Href == "" || e.ID == it.Href {
			continue
		}
		key, ok := gKey(e, s)
		if _, kept := it.Res.Overrides[key]; !ok || kept {
			continue
		}
		path := base + "/" + url.PathEscape(e.ID)
		o, read := seriesAt(s, key)
		if !read {
			continue
		}
		// Cancelled here, or no longer an occurrence of the series at all.
		if slices.Contains(s.ExDates, key) || (s.Rule == nil && len(s.RDates) == 0) || !occurs(s, o.Date, key, p.household) {
			if e.Status == "cancelled" {
				continue
			}
			if err := under(); err != nil {
				return failed(err)
			}
			err := p.call(ctx, http.MethodDelete, path, nil, nil, e.ETag)
			if err != nil && !errors.Is(err, ErrGone) {
				return failed(err)
			}
			wrote = true
			continue
		}
		if was, _, ok := p.spec(e); ok && e.Status != "cancelled" && same(was, o) {
			continue
		}
		part, err := gBody(o)
		if err == nil && !o.AllDay {
			var due time.Time
			if due, err = t.due(key); err == nil {
				err = gTimes(&part, o, due, due.Add(t.to.Sub(t.from)))
			}
		}
		if err != nil {
			return failed(err)
		}
		part.Status = "confirmed"
		var saved gEvent
		if err := under(); err != nil {
			return failed(err)
		}
		if err := p.call(ctx, http.MethodPatch, path, part, &saved, e.ETag, there(&saved, false)); err != nil {
			return failed(vanished(err))
		}
		wrote = true
		tags[saved.ID] = saved.ETag
	}
	// Read the series back: what is there now is the answer, content, identity
	// and tag from the one reading, and the engine compares it with what was to
	// be written. Changed by somebody meanwhile so that it cannot be read, or
	// deleted, it is not taken for written.
	parts, err := p.series(ctx, ref, it.Href)
	if errors.Is(err, ErrGone) || errors.Is(err, ErrCursorExpired) {
		return failed(ErrPrecondition)
	}
	if err != nil {
		return failed(err)
	}
	i := slices.IndexFunc(parts, func(e gEvent) bool { return e.ID == it.Href })
	if i < 0 || parts[i].Status == "cancelled" {
		return failed(ErrPrecondition)
	}
	got, ok := p.resource(parts[i], parts)
	if !ok {
		return failed(ErrPrecondition)
	}
	it.ETag, it.Raw, it.Res = gTag(parts), gRaw(parts[i]), got
	return it, nil
}

// vanished reads "not found" of one occurrence as a change over there: the
// series no longer has it, and the calendar is still where it was.
func vanished(err error) error {
	if errors.Is(err, ErrGone) {
		return ErrPrecondition
	}
	return err
}

// sameOccurrences tells whether two readings of a series have their
// occurrences at the same times.
func sameOccurrences(a, b gEvent) bool {
	at := func(x, y *gTime) bool { return x == nil && y == nil || x != nil && y != nil && *x == *y }
	return b.Status != "cancelled" && at(a.Start, b.Start) && at(a.End, b.End) && slices.Equal(a.Recurrence, b.Recurrence)
}

// untouched tells whether there is still the occurrence at key as the series
// has it.
func untouched(t timing, series gEvent, key string, there gEvent) bool {
	o, ok := seriesAt(t.series, key)
	if !ok {
		return false
	}
	want, err := gBody(o)
	if err == nil && !o.AllDay {
		var due time.Time
		if due, err = t.due(key); err == nil {
			err = gTimes(&want, o, due, due.Add(t.to.Sub(t.from)))
		}
	}
	at := func(a, b *gTime) bool {
		if a == nil || b == nil || a.Date != b.Date {
			return false
		}
		if a.Date != "" {
			return true
		}
		x, err1 := time.Parse(time.RFC3339, a.DateTime)
		y, err2 := time.Parse(time.RFC3339, b.DateTime)
		return err1 == nil && err2 == nil && x.Equal(y)
	}
	return err == nil && there.Status != "cancelled" && there.Summary == series.Summary && there.Location == series.Location &&
		there.Description == series.Description && at(there.Start, want.Start) && at(there.End, want.End)
}

// occurs tells whether the series has an occurrence at key.
func occurs(s calendar.Spec, day recur.Date, key string, household *time.Location) bool {
	s.ExDates = nil
	list, err := s.Occurrences(calendar.Window{From: day.AddDays(-2), To: day.AddDays(3), Loc: household}, nil)
	return err == nil && slices.ContainsFunc(list, func(o calendar.Occurrence) bool { return o.Key == key })
}

// sameTime tells whether two parts take place at the same time, as far as the
// Hub can say it.
func sameTime(a, b calendar.Spec) bool {
	return a.AllDay == b.AllDay && a.Date == b.Date && a.Time == b.Time && a.TZ == b.TZ && a.Later == b.Later &&
		a.Days == b.Days && a.Minutes == b.Minutes
}

// same tells whether two parts of an event say the same.
func same(a, b calendar.Spec) bool {
	return calendar.Resource{Master: a}.Hash() == calendar.Resource{Master: b}.Hash()
}

func tagOf(tags map[string]string) string {
	parts := make([]gEvent, 0, len(tags))
	for id, etag := range tags {
		parts = append(parts, gEvent{ID: id, ETag: etag})
	}
	return gTag(parts)
}

func (p *google) Delete(ctx context.Context, ref string, it Item) error {
	now, err := p.series(ctx, ref, it.Href)
	switch {
	case errors.Is(err, ErrGone), errors.Is(err, ErrCursorExpired):
		return nil // already gone
	case err != nil:
		return err
	}
	i := slices.IndexFunc(now, func(e gEvent) bool { return e.ID == it.Href })
	if i < 0 || now[i].Status == "cancelled" {
		return nil
	}
	if gTag(now) != it.ETag {
		return ErrPrecondition
	}
	err = p.call(ctx, http.MethodDelete, "/calendars/"+url.PathEscape(ref)+"/events/"+url.PathEscape(it.Href), nil, nil, now[i].ETag)
	if errors.Is(err, ErrGone) {
		return nil
	}
	return err
}
