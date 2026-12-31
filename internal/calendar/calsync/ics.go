package calsync

// A read-only subscription: one address that answers with a whole calendar.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"familyhub/internal/calendar/ical"
	"familyhub/internal/i18n"
)

type icsFeed struct {
	http      *http.Client
	address   string
	household *time.Location
}

// feedURL accepts also the webcal form.
func feedURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if rest, ok := strings.CutPrefix(raw, "webcal://"); ok {
		return "https://" + rest
	}
	return raw
}

func (p *icsFeed) fetch(ctx context.Context, etag string) (*ical.Component, string, error) {
	address := p.address
	var res *http.Response
	// Feeds often move; a few hops on the same server are followed.
	for range 4 {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
		if err != nil {
			return nil, "", ErrAnswer
		}
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		if res, err = p.http.Do(req); err != nil {
			// The address is a secret: it must not travel on in the error.
			if u, ok := err.(*url.Error); ok {
				err = u.Err
			}
			return nil, "", err
		}
		to := res.Header.Get("Location")
		if res.StatusCode/100 != 3 || res.StatusCode == http.StatusNotModified || to == "" {
			break
		}
		res.Body.Close()
		next, err := req.URL.Parse(to)
		if err != nil || next.Host != req.URL.Host || next.Scheme != req.URL.Scheme {
			return nil, "", ErrAnswer
		}
		address = next.String()
	}
	data, err := readAll(res)
	if err != nil {
		return nil, "", err
	}
	if res.StatusCode == http.StatusNotModified {
		return nil, etag, nil
	}
	if res.StatusCode == http.StatusGone {
		return nil, "", ErrGone
	}
	if err := statusError(res.StatusCode); err != nil {
		return nil, "", err
	}
	root, err := ical.Parse(data)
	if err != nil {
		return nil, "", ErrAnswer
	}
	return root, res.Header.Get("ETag"), nil
}

func (p *icsFeed) Calendars(ctx context.Context) ([]Remote, error) {
	root, _, err := p.fetch(ctx, "")
	if err != nil {
		return nil, err
	}
	name := root.Text("X-WR-CALNAME")
	if name == "" {
		name = i18n.T("Odebíraný kalendář")
	}
	return []Remote{{Ref: "feed", Name: name, ReadOnly: true}}, nil
}

func (p *icsFeed) Changes(ctx context.Context, q Request) (Delta, error) {
	root, etag, err := p.fetch(ctx, q.Cursor)
	if err != nil {
		return Delta{}, err
	}
	if root == nil {
		return Delta{Cursor: q.Cursor}, nil
	}
	d := Delta{Full: true, Cursor: etag}
	// The tag of one event is a hash of its text without the time of export.
	texts := map[string][]string{}
	for _, c := range root.Children {
		if c.Name == "VEVENT" && c.Text("UID") != "" {
			own := ical.Component{Name: "VEVENT", Props: c.Without("DTSTAMP"), Children: c.Children}
			texts[c.Text("UID")] = append(texts[c.Text("UID")], string(own.Encode()))
		}
	}
	parsed := resources(root, p.household)
	for _, uid := range slices.Sorted(maps.Keys(texts)) {
		slices.Sort(texts[uid])
		sum := sha256.Sum256([]byte(strings.Join(texts[uid], "")))
		tag := hex.EncodeToString(sum[:16])
		d.Present = append(d.Present, uid)
		if q.Known[uid] == tag {
			continue
		}
		res, ok := parsed[uid]
		d.Items = append(d.Items, Item{Href: uid, ETag: tag, Res: res, Bad: !ok})
	}
	return d, nil
}

func (p *icsFeed) Put(context.Context, string, Item) (Item, error) { return Item{}, ErrUnsupported }
func (p *icsFeed) Delete(context.Context, string, Item) error      { return ErrUnsupported }
