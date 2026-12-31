package calsync

// CalDAV, RFC 4791 and 6578: what iCloud and Nextcloud speak.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/xml"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"familyhub/internal/i18n"
)

type caldav struct {
	http      *http.Client
	server    *url.URL
	user      string
	password  string
	household *time.Location
	now       func() time.Time
}

type davResponse struct {
	Href     string `xml:"href"`
	Status   string `xml:"status"`
	PropStat []struct {
		Status string  `xml:"status"`
		Prop   davProp `xml:"prop"`
	} `xml:"propstat"`
}

type davProp struct {
	Principal struct {
		Href string `xml:"href"`
	} `xml:"current-user-principal"`
	Home struct {
		Href string `xml:"href"`
	} `xml:"calendar-home-set"`
	DisplayName string `xml:"displayname"`
	Type        struct {
		Calendar *struct{} `xml:"calendar"`
	} `xml:"resourcetype"`
	Components []struct {
		Name string `xml:"name,attr"`
	} `xml:"supported-calendar-component-set>comp"`
	Privileges []struct {
		Write        *struct{} `xml:"write"`
		All          *struct{} `xml:"all"`
		WriteContent *struct{} `xml:"write-content"`
	} `xml:"current-user-privilege-set>privilege"`
	CTag      string `xml:"getctag"`
	SyncToken string `xml:"sync-token"`
	ETag      string `xml:"getetag"`
	Data      string `xml:"calendar-data"`
}

type multistatus struct {
	Responses []davResponse `xml:"response"`
	SyncToken string        `xml:"sync-token"`
}

// props are those found with status 200.
func (r davResponse) props() (davProp, bool) {
	for _, p := range r.PropStat {
		if strings.Contains(p.Status, " 200 ") {
			return p.Prop, true
		}
	}
	return davProp{}, false
}

const davNS = `xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav" xmlns:s="http://calendarserver.org/ns/"`

// sameOwner keeps the password with the server the owner named, or one of the
// same domain (iCloud answers with addresses of its partitions).
func (p *caldav) sameOwner(u *url.URL) bool {
	if u.Scheme != p.server.Scheme {
		return false
	}
	if u.Host == p.server.Host {
		return true
	}
	domain := func(host string) string {
		l := strings.Split(host, ".")
		if len(l) < 3 {
			return host
		}
		return strings.Join(l[len(l)-2:], ".")
	}
	a, b := domain(u.Hostname()), domain(p.server.Hostname())
	return a == b && u.Port() == p.server.Port() && a == "icloud.com"
}

func (p *caldav) request(ctx context.Context, method, ref string, body []byte, headers ...string) (*http.Response, []byte, error) {
	u, err := p.server.Parse(ref)
	if err != nil || !p.sameOwner(u) {
		return nil, nil, ErrAnswer
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, nil, ErrAnswer
	}
	req.SetBasicAuth(p.user, p.password)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := p.http.Do(req)
	if err != nil {
		return nil, nil, err
	}
	data, err := readAll(res)
	return res, data, err
}

func (p *caldav) dav(ctx context.Context, method, ref, depth, body string) (multistatus, error) {
	var out multistatus
	res, data, err := p.request(ctx, method, ref, []byte(`<?xml version="1.0" encoding="utf-8"?>`+body),
		"Depth", depth, "Content-Type", "application/xml; charset=utf-8")
	if err != nil {
		return out, err
	}
	if res.StatusCode != http.StatusMultiStatus {
		if method == "REPORT" && (res.StatusCode == http.StatusForbidden || res.StatusCode == http.StatusConflict) &&
			bytes.Contains(data, []byte("valid-sync-token")) {
			return out, ErrCursorExpired
		}
		if err := statusError(res.StatusCode); err != nil {
			return out, err
		}
		return out, ErrAnswer
	}
	if err := xml.Unmarshal(data, &out); err != nil {
		return out, ErrAnswer
	}
	return out, nil
}

func (p *caldav) property(ctx context.Context, ref, depth, props string) (multistatus, error) {
	return p.dav(ctx, "PROPFIND", ref, depth, `<d:propfind `+davNS+`><d:prop>`+props+`</d:prop></d:propfind>`)
}

// home walks from the server address to the collection of calendars.
func (p *caldav) home(ctx context.Context) (string, error) {
	start := p.server.Path
	if start == "" || start == "/" {
		// RFC 6764: the well-known address redirects to the service.
		res, _, err := p.request(ctx, http.MethodGet, "/.well-known/caldav", nil)
		if err != nil {
			return "", err
		}
		if to := res.Header.Get("Location"); res.StatusCode/100 == 3 && to != "" {
			start = to
		} else {
			start = "/"
		}
	}
	find := func(ref, props string, get func(davProp) string) (string, error) {
		ms, err := p.property(ctx, ref, "0", props)
		if err != nil {
			return "", err
		}
		for _, r := range ms.Responses {
			if prop, ok := r.props(); ok && get(prop) != "" {
				return get(prop), nil
			}
		}
		return "", ErrAnswer
	}
	principal, err := find(start, `<d:current-user-principal/>`, func(d davProp) string { return d.Principal.Href })
	if err != nil {
		return "", err
	}
	home, err := find(principal, `<c:calendar-home-set/>`, func(d davProp) string { return d.Home.Href })
	if err != nil {
		return "", err
	}
	// iCloud keeps the calendars on another host: follow it from here on.
	if u, err := p.server.Parse(home); err == nil && p.sameOwner(u) {
		return u.String(), nil
	}
	return "", ErrAnswer
}

func (p *caldav) Calendars(ctx context.Context) ([]Remote, error) {
	home, err := p.home(ctx)
	if err != nil {
		return nil, err
	}
	ms, err := p.property(ctx, home, "1", `<d:resourcetype/><d:displayname/><c:supported-calendar-component-set/><d:current-user-privilege-set/>`)
	if err != nil {
		return nil, err
	}
	var out []Remote
	for _, r := range ms.Responses {
		d, ok := r.props()
		if !ok || d.Type.Calendar == nil {
			continue
		}
		if len(d.Components) > 0 && !slices.ContainsFunc(d.Components, func(c struct {
			Name string `xml:"name,attr"`
		}) bool {
			return c.Name == "VEVENT"
		}) {
			continue
		}
		write := len(d.Privileges) == 0
		for _, pr := range d.Privileges {
			write = write || pr.Write != nil || pr.All != nil || pr.WriteContent != nil
		}
		u, err := p.server.Parse(home)
		if err != nil {
			return nil, ErrAnswer
		}
		if u, err = u.Parse(r.Href); err != nil {
			return nil, ErrAnswer
		}
		name := d.DisplayName
		if name == "" {
			name = i18n.T("Kalendář")
		}
		out = append(out, Remote{Ref: u.String(), Name: name, ReadOnly: !write})
	}
	return out, nil
}

// failed tells that the server could not say everything about a response: an
// error other than "not there", or a listing cut short.
func (r davResponse) failed() bool {
	bad := func(status string) bool {
		return status != "" && !strings.Contains(status, " 200 ") && !strings.Contains(status, " 404 ")
	}
	return bad(r.Status) || slices.ContainsFunc(r.PropStat, func(p struct {
		Status string  `xml:"status"`
		Prop   davProp `xml:"prop"`
	}) bool {
		return bad(p.Status)
	})
}

// gone asks for one resource by name. Only "not there" means it is gone; being
// refused does not.
func (p *caldav) gone(ctx context.Context, ref, href string) (bool, error) {
	u, err := p.server.Parse(ref)
	if err != nil {
		return false, ErrAnswer
	}
	if u, err = u.Parse(href); err != nil {
		return false, ErrAnswer
	}
	res, _, err := p.request(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return false, err
	}
	switch res.StatusCode {
	case http.StatusNotFound, http.StatusGone:
		return true, nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return false, nil
	}
	return false, statusError(res.StatusCode)
}

func (p *caldav) path(ref, href string) string {
	u, err := p.server.Parse(ref)
	if err != nil {
		return href
	}
	if u, err = u.Parse(href); err != nil {
		return href
	}
	return u.EscapedPath()
}

// Changes reads by sync-token where the server has one, otherwise by comparing
// the list of ETags.
func (p *caldav) Changes(ctx context.Context, q Request) (Delta, error) {
	var d Delta
	want := map[string]string{} // href -> etag
	self := p.path(q.Ref, "")
	token, incremental := strings.CutPrefix(q.Cursor, "token:")
	if incremental {
		ms, err := p.dav(ctx, "REPORT", q.Ref, "1", `<d:sync-collection `+davNS+`><d:sync-token>`+escape(token)+
			`</d:sync-token><d:sync-level>1</d:sync-level><d:prop><d:getetag/></d:prop></d:sync-collection>`)
		if err != nil {
			return d, err
		}
		for _, r := range ms.Responses {
			href := p.path(q.Ref, r.Href)
			switch prop, ok := r.props(); {
			case strings.Contains(r.Status, " 404 "):
				// Also said of what we may no longer see.
				if _, known := q.Known[href]; !known {
					d.Deleted = append(d.Deleted, href)
					break
				}
				gone, err := p.gone(ctx, q.Ref, href)
				if err != nil {
					return d, err
				}
				if gone {
					d.Deleted = append(d.Deleted, href)
				}
			case ok && href != self && q.Known[href] != prop.ETag:
				want[href] = prop.ETag
			}
		}
		d.Cursor = "token:" + ms.SyncToken
	} else {
		info, err := p.property(ctx, q.Ref, "0", `<s:getctag/><d:sync-token/>`)
		if err != nil {
			return d, err
		}
		var about davProp
		if len(info.Responses) > 0 {
			about, _ = info.Responses[0].props()
		}
		if about.SyncToken == "" && about.CTag != "" && q.Cursor == "ctag:"+about.CTag {
			d.Cursor = q.Cursor
			return d, nil
		}
		ms, err := p.property(ctx, q.Ref, "1", `<d:getetag/>`)
		if err != nil {
			return d, err
		}
		d.Full = true
		partly := false
		for _, r := range ms.Responses {
			partly = partly || r.failed()
			href := p.path(q.Ref, r.Href)
			if href == self || strings.Contains(r.Status, " 404 ") {
				continue
			}
			// Whatever else is listed exists, also what we were refused to read.
			d.Present = append(d.Present, href)
			prop, ok := r.props()
			if !ok || prop.ETag == "" {
				continue
			}
			if q.Known[href] != prop.ETag {
				want[href] = prop.ETag
			}
		}
		// What the listing leaves out may be hidden from us, not gone: each is
		// asked for by name. A listing with nothing at all is left to the guard
		// against an emptied calendar, unless it says it is incomplete.
		if partly || len(d.Present) > 0 {
			listed := map[string]bool{}
			for _, href := range d.Present {
				listed[href] = true
			}
			for _, href := range slices.Sorted(maps.Keys(q.Known)) {
				if listed[href] {
					continue
				}
				gone, err := p.gone(ctx, q.Ref, href)
				if err != nil {
					return d, err
				}
				if gone {
					d.Deleted = append(d.Deleted, href)
				} else {
					d.Present = append(d.Present, href)
				}
			}
		}
		switch {
		case about.SyncToken != "":
			d.Cursor = "token:" + about.SyncToken
		case about.CTag != "":
			d.Cursor = "ctag:" + about.CTag
		}
	}
	hrefs := make([]string, 0, len(want))
	for href := range want {
		hrefs = append(hrefs, href)
	}
	slices.Sort(hrefs)
	for batch := range slices.Chunk(hrefs, 100) {
		items, err := p.get(ctx, q.Ref, batch)
		if err != nil {
			return d, err
		}
		d.Items = append(d.Items, items...)
	}
	return d, nil
}

func escape(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func (p *caldav) get(ctx context.Context, ref string, hrefs []string) ([]Item, error) {
	var body strings.Builder
	body.WriteString(`<c:calendar-multiget ` + davNS + `><d:prop><d:getetag/><c:calendar-data/></d:prop>`)
	for _, h := range hrefs {
		body.WriteString("<d:href>" + escape(h) + "</d:href>")
	}
	body.WriteString(`</c:calendar-multiget>`)
	ms, err := p.dav(ctx, "REPORT", ref, "1", body.String())
	if err != nil {
		return nil, err
	}
	var out []Item
	for _, r := range ms.Responses {
		prop, ok := r.props()
		if !ok || prop.Data == "" {
			continue // gone between the two requests: the next reading says so
		}
		it := Item{Href: p.path(ref, r.Href), ETag: prop.ETag, Raw: prop.Data}
		var good bool
		it.Res, good = single([]byte(prop.Data), p.household)
		it.Bad = !good
		out = append(out, it)
	}
	return out, nil
}

func (p *caldav) Put(ctx context.Context, ref string, it Item) (Item, error) {
	data, err := encode(it.Res, it.Raw, p.now())
	if err != nil {
		return it, err
	}
	headers := []string{"Content-Type", "text/calendar; charset=utf-8"}
	if it.Href == "" {
		base := p.path(ref, "")
		if !strings.HasSuffix(base, "/") {
			base += "/"
		}
		it.Href = base + rand.Text() + ".ics"
		headers = append(headers, "If-None-Match", "*")
	} else {
		headers = append(headers, "If-Match", it.ETag)
	}
	u, err := p.server.Parse(ref)
	if err != nil {
		return it, ErrAnswer
	}
	target, err := u.Parse(it.Href)
	if err != nil {
		return it, ErrAnswer
	}
	var res *http.Response
	if err := changing(ctx, func(ctx context.Context) (_ *written, err error) {
		res, _, err = p.request(ctx, http.MethodPut, target.String(), data, headers...)
		if err != nil || statusError(res.StatusCode) != nil {
			return nil, err
		}
		sent := it
		sent.Raw, sent.ETag = string(data), res.Header.Get("ETag")
		// Without a tag the server may keep another text: only the reading
		// below says whether it is all there.
		return &written{item: sent, whole: sent.ETag != ""}, nil
	}); err != nil {
		return it, err
	}
	if err := statusError(res.StatusCode); err != nil {
		return it, err
	}
	it.Raw, it.ETag = string(data), res.Header.Get("ETag")
	if it.ETag == "" {
		// The server changed the text: read what it keeps.
		got, err := p.get(ctx, ref, []string{it.Href})
		if err != nil {
			return it, err
		}
		// Deleted or made unreadable meanwhile: not taken for written.
		if len(got) != 1 || got[0].Bad {
			return it, ErrPrecondition
		}
		it.ETag, it.Raw, it.Res = got[0].ETag, got[0].Raw, got[0].Res
	}
	return it, nil
}

func (p *caldav) Delete(ctx context.Context, ref string, it Item) error {
	u, err := p.server.Parse(ref)
	if err != nil {
		return ErrAnswer
	}
	target, err := u.Parse(it.Href)
	if err != nil {
		return ErrAnswer
	}
	var res *http.Response
	// A deletion whose outcome is lost is found again by the next reading.
	if err := changing(ctx, func(ctx context.Context) (_ *written, err error) {
		res, _, err = p.request(ctx, http.MethodDelete, target.String(), nil, "If-Match", it.ETag)
		return nil, err
	}); err != nil {
		return err
	}
	if res.StatusCode == http.StatusNotFound {
		return nil // already gone
	}
	return statusError(res.StatusCode)
}
