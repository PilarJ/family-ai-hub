package calsync

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"familyhub/internal/calendar"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
)

func code(err error) string {
	if err == nil {
		return ""
	}
	return domain.AsError(err).Code
}

func (h hub) create(who string, a famtest.Args) calendar.Saved {
	h.T.Helper()
	return famtest.Do[calendar.Saved](h.World, who, "event_create", a)
}

func (h hub) state(id string) string {
	h.T.Helper()
	if out := famtest.Do[calendar.Saved](h.World, "adam", "event_get", famtest.Args{"id": id}).Outgoing; out != nil {
		return out.State
	}
	return ""
}

// A change goes out with the next look of the loop, not with the next reading,
// but it does not shorten the pause after a failure.
func TestChangeIsSentAtOnce(t *testing.T) {
	dav := newDAV()
	h, front := davHub(t, dav)
	h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
	h.Must(h.s.Tick(ctx))
	saved := h.create("adam", famtest.Args{"title": "Zubař", "start": "2027-01-05T10:00", "space": "family"})
	if saved.Outgoing == nil || saved.Outgoing.State != calendar.OutWaiting || !strings.Contains(saved.Text(), "odešle") {
		t.Errorf("not said to be waiting: %+v", saved.Outgoing)
	}
	h.Advance(5 * time.Second)
	h.Must(h.s.Tick(ctx))
	if len(dav.all()) != 1 || h.state(saved.ID) != "" {
		t.Fatalf("not sent at once: %v, %q", dav.all(), h.state(saved.ID))
	}

	requests := 0
	front.set(func(w http.ResponseWriter, r *http.Request) bool { requests++; w.WriteHeader(503); return true })
	h.rename("Zubař", "Zubařka")
	h.Advance(5 * time.Second)
	_ = h.s.Tick(ctx)
	if requests == 0 || h.state(saved.ID) != calendar.OutFailed {
		t.Fatalf("the failure: %d requests, %q", requests, h.state(saved.ID))
	}
	h.rename("Zubařka", "Zubař 2")
	requests = 0
	for range 5 {
		h.Advance(5 * time.Second)
		_ = h.s.Tick(ctx)
	}
	if requests != 0 {
		t.Errorf("%d requests in the pause after a failure", requests)
	}
	front.set(nil)
	h.Advance(retry)
	h.Must(h.s.Tick(ctx))
	if h.state(saved.ID) != "" || !strings.Contains(strings.Join(dav.all(), ""), "Zubař 2") {
		t.Errorf("not sent after the pause: %q", h.state(saved.ID))
	}
	// With nothing changed here it is read every five minutes.
	front.set(func(http.ResponseWriter, *http.Request) bool { requests++; return false })
	requests = 0
	h.Advance(4 * time.Minute)
	h.Must(h.s.Tick(ctx))
	if requests != 0 {
		t.Error("read too soon")
	}
	h.Advance(2 * time.Minute)
	h.Must(h.s.Tick(ctx))
	if requests == 0 {
		t.Error("not read after five minutes")
	}
}

func TestNewEventGoesToTheConnectedCalendar(t *testing.T) {
	w := famtest.New(t, catalog)
	local := famtest.Do[calendar.Calendar](w, "adam", "calendar_create", famtest.Args{"name": "Místní", "space": "family"})
	front := httptest.NewTLSServer(newDAV())
	defer front.Close()
	h := hub{World: w, s: Service{Runner: w.Runner}}
	account, err := h.s.Connect(ctx, w.IDs["adam"], NewAccount{Provider: CalDAV, URL: front.URL, User: "u", Password: "heslo", AllowPrivate: true})
	w.Must(err)
	adam := w.IDs["adam"]
	choose := func(list ...Choice) {
		t.Helper()
		w.Must(h.s.ChooseAll(ctx, adam, account, list, 30, 365))
	}
	calendarOf := func(who string, a famtest.Args) string {
		t.Helper()
		a["title"], a["start"] = "x", "2027-01-05T10:00"
		return h.create(who, a).Calendar
	}
	// A connected calendar that is only read is never bypassed.
	choose(Choice{Remote: Remote{Ref: "/a", Name: "Rodina"}, Space: "family"})
	_, err = w.Runner.Do(ctx, adam, "event_create", []byte(`{"title":"x","start":"2027-01-05","space":"family"}`))
	if code(err) != domain.ErrForbidden.Code || !strings.Contains(domain.AsError(err).Message, "„Rodina“") {
		t.Errorf("beside a read-only connection: %v", err)
	}
	choose(Choice{Remote: Remote{Ref: "/b", Name: "Kroužky"}, Space: "family", Write: true},
		Choice{Remote: Remote{Ref: "/c", Name: "Bářin"}, Space: "family", Person: "bara", Write: true})
	if got := calendarOf("adam", famtest.Args{"space": "family"}); got != "Kroužky" {
		t.Errorf("the default is %s", got)
	}
	if got := calendarOf("adam", famtest.Args{"space": "family", "people": []string{"bara"}}); got != "Bářin" {
		t.Errorf("for Bára: %s", got)
	}
	if got := calendarOf("bara", famtest.Args{"calendar_of": "me"}); got != "Bářin" {
		t.Errorf("mine: %s", got)
	}
	if got := calendarOf("adam", famtest.Args{"space": "family", "people": []string{"bara", "adam"}}); got != "Kroužky" {
		t.Errorf("for two: %s", got)
	}
	if got := calendarOf("adam", famtest.Args{"calendar": local.ID}); got != "Místní" {
		t.Errorf("named: %s", got)
	}
	w.Refused("adam", "event_create", famtest.Args{"title": "x", "start": "2027-01-05", "calendar_of": "adam"}, domain.ErrInvalid)
	// The default can be moved, and there is one.
	defaults := func() (out []string) {
		for _, c := range famtest.Do[struct {
			Items []calendar.Calendar `json:"items"`
		}](w, "adam", "calendar_list", famtest.Args{}).Items {
			if c.Default {
				out = append(out, c.Title)
			}
			if c.Title == "Bářin" && (c.Person != "Bára" || c.Connected != CalDAV || c.ReadOnly) {
				t.Errorf("listed as %+v", c)
			}
			if c.Title == "Bářin" && !c.Default {
				famtest.Do[calendar.Calendar](w, "adam", "calendar_update", famtest.Args{"id": c.ID, "version": c.Version, "default": true})
			}
		}
		return out
	}
	if got := defaults(); !slices.Equal(got, []string{"Kroužky"}) {
		t.Errorf("defaults %v", got)
	}
	if got := defaults(); !slices.Equal(got, []string{"Bářin"}) {
		t.Errorf("defaults after the change %v", got)
	}
}

// Whose the calendar is counts without a word in the event or on the other side.
func TestEventsOfAPersonsCalendar(t *testing.T) {
	dav := newDAV()
	dav.put("a", single2027("a", "Porada", "20270105"))
	h, _ := davHub(t, dav)
	h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
	h.sync()
	cal := famtest.Do[struct {
		Items []calendar.Calendar `json:"items"`
	}](h.World, "adam", "calendar_list", famtest.Args{}).Items[0]
	famtest.Do[calendar.Calendar](h.World, "adam", "calendar_update", famtest.Args{"id": cal.ID, "version": cal.Version, "person": "bara"})
	before := dav.all()
	for who, n := range map[string]int{"bara": 1, "adam": 0} {
		if got := famtest.Do[calendar.List](h.World, "adam", "event_list", famtest.Args{"from": "2027-01-05", "person": who}).Items; len(got) != n {
			t.Errorf("%s: %d events", who, len(got))
		}
	}
	ev := h.find("Porada")
	if len(ev.People) != 0 || !slices.Equal(ev.Concerns(), []string{"Bára"}) {
		t.Errorf("people %v, concerns %v", ev.People, ev.Concerns())
	}
	// The meeting is at ten in Prague. Overlaps of the same person are found through the calendar too.
	other := famtest.Do[calendar.Calendar](h.World, "adam", "calendar_create", famtest.Args{"name": "Jiný", "space": "family"})
	saved := h.create("adam", famtest.Args{"title": "Zubař", "start": "2027-01-05T10:30", "end": "2027-01-05T10:45", "calendar": other.ID, "people": []string{"bara"}})
	if len(saved.Conflicts) != 1 {
		t.Errorf("conflicts %+v", saved.Conflicts)
	}
	saved = h.create("adam", famtest.Args{"title": "Trénink", "start": "2027-01-05T10:30", "end": "2027-01-05T10:45", "calendar": other.ID, "people": []string{"adam"}})
	if len(saved.Conflicts) != 0 {
		t.Errorf("conflicts of somebody else %+v", saved.Conflicts)
	}
	h.sync()
	if !slices.Equal(before, dav.all()) {
		t.Error("the other side was written to")
	}
}

func TestMembersKeepToTheirOwnAccounts(t *testing.T) {
	h, _ := conflictHub(t) // Adam's
	bara, adam := h.IDs["bara"], h.IDs["adam"]
	accounts, _, err := h.s.Status(ctx, adam)
	h.Must(err)
	account := accounts[0].ID
	conflict := h.conflictList()[0]
	if a, b, err := h.s.Status(ctx, bara); err != nil || len(a)+len(b) != 0 {
		t.Errorf("status of Bára: %v %v %v", a, b, err)
	}
	if list, err := h.s.Conflicts(ctx, bara); err != nil || len(list) != 0 {
		t.Errorf("conflicts of Bára: %v %v", list, err)
	}
	_, _, remotes := h.s.Remotes(ctx, bara, account)
	_, link := h.s.AuthURL(ctx, bara, account, "http://hub/back", "x")
	for name, err := range map[string]error{
		"remotes": remotes, "google": link,
		"choose":   h.s.Choose(ctx, bara, account, Remote{Ref: "/x", Name: "x"}, "family", 1, 1),
		"password": h.s.SetPassword(ctx, bara, account, "x"),
		"sign in":  h.s.SignIn(ctx, bara, account, "kod", "http://hub/back"),
		"remove":   h.s.Remove(ctx, bara, account),
		"write":    h.s.SetWrite(ctx, bara, h.binding, false),
		"unbind":   h.s.Unbind(ctx, bara, h.binding),
		"sync":     h.s.SyncNow(ctx, bara, h.binding),
		"keep hub": h.s.Resolve(ctx, bara, conflict.ID, true, conflict.Seen),
		"keep far": h.s.Resolve(ctx, bara, conflict.ID, false, conflict.Seen),
	} {
		if code(err) != domain.ErrNotFound.Code {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(h.conflictList()) != 1 || !h.status().Write {
		t.Error("something changed")
	}
	// The home network is the owner's.
	private := NewAccount{Provider: CalDAV, URL: "https://192.168.1.5", User: "u", Password: "p", AllowPrivate: true}
	if _, err := h.s.Connect(ctx, bara, private); code(err) != domain.ErrForbidden.Code {
		t.Errorf("a private address: %v", err)
	}
	private.AllowPrivate = false
	mine, err := h.s.Connect(ctx, bara, private)
	h.Must(err)
	if _, _, err := h.s.Remotes(ctx, bara, mine); code(err) != domain.ErrUnavailable.Code {
		t.Errorf("an unmarked private address: %v", err)
	}
	if err := h.s.Choose(ctx, bara, mine, Remote{Ref: "/x", Name: "x"}, "private:adam", 1, 1); err == nil {
		t.Error("into a space of somebody else")
	}
	// The owner of the installation sees and manages it.
	if a, _, err := h.s.Status(ctx, adam); err != nil || len(a) != 2 || a[0].Of+a[1].Of != "Bára" {
		t.Errorf("status of the owner: %+v %v", a, err)
	}
	h.Must(h.s.Choose(ctx, bara, mine, Remote{Ref: "/x", Name: "x"}, "family", 1, 1))
	h.Must(h.s.Remove(ctx, adam, mine))
}

func TestMemberUsesTheGoogleClientOfTheOwner(t *testing.T) {
	h, _ := googleHub(t, newGoogle())
	bara := h.IDs["bara"]
	account, err := h.s.Connect(ctx, bara, NewAccount{Provider: Google})
	h.Must(err)
	h.Must(h.s.SignIn(ctx, bara, account, "kod", "http://hub/back"))
	_, remotes, err := h.s.Remotes(ctx, bara, account)
	h.Must(err)
	h.Must(h.s.Choose(ctx, bara, account, remotes[0], "private:bara", 30, 365))
	_, bindings, err := h.s.Status(ctx, bara)
	h.Must(err)
	h.Must(h.s.SyncNow(ctx, bara, bindings[0].ID))
	// A disabled member's calendars stop.
	_, err = h.Pool.Exec(ctx, `UPDATE principals SET status='disabled' WHERE id=$1`, bara.Principal.ID)
	h.Must(err)
	if err := h.s.Sync(ctx, bindings[0].ID); err == nil {
		t.Error("synchronized for a disabled member")
	}
}
