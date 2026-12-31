package web

import (
	"context"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"familyhub/internal/famtest"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
)

func init() {
	unconfirmed["/notices/confirm"] = "marks own reminders as read"
	unconfirmed["/notices/{id}"] = "own reminder"
	unconfirmed["/notices/settings"] = "own quiet hours"
	unconfirmed["/notices/late"] = "when a late reminder is dropped, not who may sign in"
	unconfirmed["/notices/devices"] = "own phone, proved by a code read on it"
	unconfirmed["/notices/devices/{id}/verify"] = "own phone, proved by a code read on it"
	unconfirmed["/notices/devices/{id}/remove"] = "ends deliveries"
}

type fakePhones struct{ sent []ops.PushMessage }

func (p *fakePhones) PushServices(context.Context) (ops.Phones, error) {
	return ops.Phones{Services: []string{"mobile_app_telefon_adam"}}, nil
}

func (p *fakePhones) Push(_ context.Context, m ops.PushMessage) error {
	p.sent = append(p.sent, m)
	return nil
}

func TestNoticeSettings(t *testing.T) {
	a, w := moduleApp(t)
	page := a.status(a.get("adam", "/notices/settings"), http.StatusOK)
	has(t, page, "Home Assistant není připojený", `href="/settings/home"`, `action="/notices/late"`, `value="120"`)
	other := a.status(a.get("bara", "/notices/settings"), http.StatusOK)
	has(t, other, "Home Assistant není připojený", "vlastník domácnosti")
	lacks(t, other, `action="/notices/late"`)

	a.status(a.post("adam", "/notices/settings", "quiet_from", "22:30", "quiet_to", "06:30"), http.StatusSeeOther)
	has(t, a.status(a.get("adam", "/notices/settings"), http.StatusOK), `value="22:30"`)
	a.status(a.post("adam", "/notices/settings", "quiet_from", "x", "quiet_to", "06:30"), http.StatusBadRequest)
	a.status(a.post("adam", "/notices/late", "minutes", "30"), http.StatusSeeOther)
	has(t, a.status(a.get("adam", "/notices/settings"), http.StatusOK), `value="30"`)
	a.status(a.post("bara", "/notices/late", "minutes", "30"), http.StatusForbidden)

	phones := &fakePhones{}
	w.Runner.Env.Push = phones
	has(t, a.status(a.get("adam", "/notices/settings"), http.StatusOK), `value="mobile_app_telefon_adam"`, "telefon adam")
	a.status(a.post("adam", "/notices/devices", "service", "mobile_app_telefon_adam", "name", "Můj mobil"), http.StatusSeeOther)
	code := regexp.MustCompile(`\d{6}`).FindString(phones.sent[0].Body)
	setup := famtest.Do[notify.Setup](w, "adam", "notify_setup", nil)
	device := "/notices/devices/" + setup.Devices[0].ID
	wrong := "000000"
	if code == wrong {
		wrong = "111111"
	}
	has(t, a.status(a.post("adam", device+"/verify", "code", wrong), http.StatusBadRequest), "Kód nesouhlasí", "čeká na kód")
	a.status(a.post("bara", device+"/verify", "code", code), http.StatusNotFound)
	a.status(a.post("adam", device+"/verify", "code", code), http.StatusSeeOther)
	has(t, a.status(a.get("adam", "/notices/settings"), http.StatusOK), "ověřený", "Můj mobil")
	// Z93: the world's address opens on this computer only, said on the phone
	// page and where a reminder is planned, without offering to add a phone.
	has(t, a.status(a.get("adam", "/notices/settings"), http.StatusOK), "nepovede do Hubu")
	planned := a.status(a.get("adam", created(t, a, "adam", "title", "Zalít", "date", "2027-12-30", "time", "19:30", "space", "private:adam")), http.StatusOK)
	has(t, planned, "nepovede do Hubu")
	lacks(t, planned, "Připojit telefon")
	a.status(a.post("adam", device+"/remove"), http.StatusSeeOther)
	lacks(t, a.status(a.get("adam", "/notices/settings"), http.StatusOK), "Můj mobil")
}

func TestNoticeInbox(t *testing.T) {
	a, w := moduleApp(t)
	has(t, a.status(a.get("adam", "/notices"), http.StatusOK), "Žádná upozornění")
	path := created(t, a, "adam", "title", "Vzít léky", "date", "2026-12-30", "time", "19:30", "space", "private:adam")
	created(t, a, "adam", "title", "Zamknout", "date", "2026-12-30", "time", "19:30", "space", "private:adam")
	w.SetClock("2026-12-30 19:30")
	w.Must((&notify.Worker{Runner: w.Runner}).Tick(t.Context()))
	page := a.status(a.get("adam", "/notices"), http.StatusOK)
	has(t, page, "Vzít léky", "Zamknout", "Upozornění (2)", `value="done"`, `value="snooze15"`, "Hub: doručeno", `href="`+path+`"`)
	lacks(t, a.status(a.get("bara", "/notices"), http.StatusOK), "Vzít léky")

	items := famtest.Do[notify.Inbox](w, "adam", "notice_list", nil).Items
	i := slices.IndexFunc(items, func(n notify.InboxItem) bool { return n.Title == "Vzít léky" })
	one := "/notices/" + items[i].ID
	a.status(a.post("bara", one, "action", "done"), http.StatusNotFound)
	a.status(a.post("adam", one, "action", "done"), http.StatusSeeOther)
	has(t, a.status(a.get("adam", "/todos?view=done"), http.StatusOK), "Vzít léky")
	a.status(a.post("adam", "/notices/confirm", sent(t, a.status(a.get("adam", "/notices"), http.StatusOK), "/notices/confirm", "")...), http.StatusSeeOther)
	page = a.status(a.get("adam", "/notices"), http.StatusOK)
	lacks(t, page, "Upozornění (", `value="done"`)
	if !strings.Contains(a.status(a.get("adam", "/notices?all=1"), http.StatusOK), "vyřízeno") {
		t.Error("confirmed ones are not listed")
	}
}
