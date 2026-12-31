package digest_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"familyhub/internal/agenda"
	"familyhub/internal/assets"
	"familyhub/internal/calendar"
	"familyhub/internal/core"
	"familyhub/internal/digest"
	"familyhub/internal/domain"
	"familyhub/internal/energy"
	"familyhub/internal/famtest"
	"familyhub/internal/kids"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/subs"
	"familyhub/internal/todo"
)

var catalog = ops.NewCatalog(core.Ops(), agenda.Ops(), notify.Ops(), todo.Ops(), calendar.Ops(),
	assets.Ops(), subs.Ops(), kids.Ops(), energy.Ops(), digest.Ops())

type args = famtest.Args

var broken bool

func init() {
	agenda.Register(agenda.Provider{Tool: "event_list", Items: func(ctx context.Context, c *ops.Call, _ agenda.Period) ([]agenda.Item, error) {
		if !broken {
			return nil, nil
		}
		_, err := c.Tx.Exec(ctx, `SELECT * FROM no_such_table`)
		return nil, err
	}})
}

type phones struct {
	mu   sync.Mutex
	sent []ops.PushMessage
}

func (p *phones) PushServices(context.Context) (ops.Phones, error) {
	return ops.Phones{Instance: "a", Services: []string{"mobile_app_adam"}}, nil
}

func (p *phones) Push(_ context.Context, m ops.PushMessage) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sent = append(p.sent, m)
	return nil
}

func (p *phones) take() []ops.PushMessage {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.sent
	p.sent = nil
	return out
}

// sky is Home Assistant with one approved value.
type sky struct{ down bool }

func (s *sky) Read(_ context.Context, _ *domain.Identity, alias string) (domain.HomeState, error) {
	if s.down || alias != "pocasi" {
		return domain.HomeState{}, errors.New("unreachable")
	}
	return domain.HomeState{Alias: alias, Label: "Venku", Value: "3", Unit: "°C"}, nil
}

func (s *sky) Aliases(context.Context, *domain.Identity) ([]domain.HomeState, error) {
	return []domain.HomeState{{Alias: "pocasi", Label: "Venku"}}, nil
}

func task(w *famtest.World, who, title, space string, quiet bool) {
	w.T.Helper()
	famtest.Do[todo.Saved](w, who, "todo_create", args{"title": title, "space": space, "due": w.Clock().In(famtest.Prague).Format("2006-01-02"), "quiet": quiet})
}

func get(w *famtest.World, who, audience string) digest.Digest {
	w.T.Helper()
	a := args{}
	if audience != "" {
		a["audience"] = audience
	}
	return famtest.Do[digest.Digest](w, who, "digest_get", a)
}

func part(d digest.Digest, key string) []string {
	for _, p := range d.Parts {
		if p.Key == key {
			return p.Items
		}
	}
	return nil
}

func TestAudiences(t *testing.T) {
	w := famtest.New(t, catalog)
	task(w, "adam", "Vynést koš", "family", false)
	task(w, "adam", "Koupit dárek", "family", true)
	task(w, "adam", "Zavolat lékaři", "private:adam", false)
	famtest.Do[any](w, "adam", "event_create", args{"title": "Terapie", "start": "2026-12-30T21:00", "space": "private:adam"})
	famtest.Do[any](w, "adam", "event_create", args{"title": "Kroužek", "start": "2026-12-30T20:00", "space": "family", "people": []string{"dite"}, "pickup": "bara"})

	mine := get(w, "adam", "")
	all := mine.Text()
	for _, want := range []string{"Vynést koš", "Koupit dárek", "Zavolat lékaři", "20:00 Kroužek (Dítě) – vyzvedává Bára", "Terapie"} {
		if !strings.Contains(all, want) {
			t.Errorf("own digest lacks %q: %s", want, all)
		}
	}
	for _, x := range []struct{ who, audience string }{{"adam", "family"}, {"panel", ""}, {"hlas", "me"}} {
		if x.who != "adam" {
			before := get(w, x.who, x.audience)
			if len(before.Parts) != 0 {
				t.Errorf("%s before publishing: %s", x.who, before.Text())
			}
			for _, m := range []string{domain.ModDigest, domain.ModTodo, domain.ModCalendar} {
				w.Publish(x.who, m)
			}
		}
		d := get(w, x.who, x.audience)
		text := d.Text()
		if d.Audience != digest.Family || !strings.Contains(text, "Vynést koš") || !strings.Contains(text, "Kroužek") {
			t.Errorf("%s: %s", x.who, text)
		}
		for _, secret := range []string{"dárek", "lékaři", "Terapie"} {
			if strings.Contains(text, secret) {
				t.Errorf("%s hears %q", x.who, secret)
			}
		}
		if len(part(d, "tasks")) != 1 || len(part(d, "events")) != 1 {
			t.Errorf("%s: counts give private things away: %s", x.who, text)
		}
	}
	if d := get(w, "cizi", ""); len(d.Parts) != 0 {
		t.Errorf("stranger: %s", d.Text())
	}
	if got := get(w, "dite", "").Text(); strings.Contains(got, "lékaři") || !strings.Contains(got, "Kroužek") {
		t.Errorf("child: %s", got)
	}
}

func TestFailedSourceIsNamed(t *testing.T) {
	w := famtest.New(t, catalog)
	task(w, "adam", "Vynést koš", "family", false)
	home := &sky{}
	w.Runner.Env.Home = home
	w.Refused("adam", "digest_settings_set", args{"weather_alias": "sklep"}, domain.ErrInvalid)
	famtest.Do[digest.Saved](w, "adam", "digest_settings_set", args{"weather_alias": "pocasi"})
	d := get(w, "adam", "")
	if d.Incomplete || !slices.Equal(part(d, "weather"), []string{"Venku 3 °C"}) {
		t.Fatalf("complete: %+v", d)
	}
	home.down, broken = true, true
	defer func() { broken = false }()
	d = get(w, "adam", "")
	if !d.Incomplete || !slices.Equal(d.Failed, []string{"kalendář", "počasí"}) || part(d, "weather") != nil || len(part(d, "tasks")) != 1 {
		t.Fatalf("failed: %+v", d)
	}
	if !strings.Contains(d.Text(), "není úplný, chybí: kalendář, počasí") {
		t.Error(d.Text())
	}
}

func TestOneMessageAfterRestart(t *testing.T) {
	w := famtest.New(t, catalog)
	p := &phones{}
	w.Runner.Env.Push = p
	dev := famtest.Do[notify.Device](w, "adam", "notify_device_add", args{"service": "mobile_app_adam"})
	code := p.take()[0].Body
	famtest.Do[notify.Verified](w, "adam", "notify_device_verify", args{"id": dev.ID, "code": code[strings.LastIndex(code, " ")+1:]})
	tick := func() {
		w.T.Helper()
		w.Must((&notify.Worker{Runner: w.Runner}).Tick(context.Background()))
	}
	inbox := func() []notify.InboxItem {
		return famtest.Do[notify.Inbox](w, "adam", "notice_list", nil).Items
	}

	task(w, "adam", "Zavolat lékaři", "private:adam", false)
	saved := famtest.Do[digest.Saved](w, "adam", "digest_settings_set", args{"enabled": true, "time": "7:00", "channel": "phone"})
	if saved.Time != "07:00" || saved.Delivery.At == nil || !saved.Delivery.At.Equal(famtest.Local(t, "2026-12-31 07:00")) {
		t.Fatalf("planned: %+v", saved.Delivery)
	}
	tick()
	if len(p.take()) != 0 {
		t.Fatal("too early")
	}
	// The Hub was down over two mornings and comes back half an hour late.
	w.SetClock("2027-01-01 07:30")
	tick()
	tick()
	sent := p.take()
	if len(sent) != 1 || sent[0].Title != "Family AI Hub" || strings.Contains(sent[0].Body, "lékař") {
		t.Fatalf("one general message: %+v", sent)
	}
	if in := inbox(); len(in) != 2 || in[0].State != "sent" || in[1].State != "missed" || strings.Contains(in[1].Body, "lékař") {
		t.Fatalf("inbox: %+v", in)
	}

	// Only the family's: the phone may show it.
	famtest.Do[any](w, "adam", "digest_settings_set", args{"sections": []string{"events", "service"}})
	w.SetClock("2027-01-02 07:00")
	tick()
	sent = p.take()
	if len(sent) != 1 || sent[0].Title != "Ranní přehled" || sent[0].Body != "Dnes nic nečeká." {
		t.Fatalf("public: %+v", sent)
	}

	// The hub channel stays off the phone, another day is not sent at all.
	famtest.Do[any](w, "adam", "digest_settings_set", args{"channel": "hub", "days": []int{7}})
	w.SetClock("2027-01-03 07:00") // a Sunday
	tick()
	if len(p.take()) != 0 {
		t.Fatal("the phone rang")
	}
	before := len(inbox())
	w.Advance(24 * time.Hour)
	tick()
	if len(p.take()) != 0 || len(inbox()) > before {
		t.Fatal("sent on a day nobody chose")
	}

	famtest.Do[any](w, "adam", "digest_settings_set", args{"enabled": false})
	var planned int
	w.Must(w.Pool.QueryRow(t.Context(), `SELECT count(*) FROM notices WHERE state='planned' AND kind='digest'`).Scan(&planned))
	if planned != 0 {
		t.Fatal("still planned")
	}
}

func TestPersonsSettingsAreTheirs(t *testing.T) {
	w := famtest.New(t, catalog)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if _, err := famtest.Try[digest.Saved](w, "dite", "digest_settings_set", args{"enabled": true}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if got := famtest.Do[digest.Saved](w, "adam", "digest_settings_get", nil); got.Enabled {
		t.Error("another person's settings")
	}
	w.Refused("panel", "digest_settings_set", args{"enabled": true}, domain.ErrForbidden)
	w.Refused("adam", "digest_settings_set", args{"time": "25:00"}, domain.ErrInvalid)
	w.Refused("adam", "digest_settings_set", args{"days": []int{8}}, domain.ErrInvalid)
}

func TestServiceAndPayments(t *testing.T) {
	w := famtest.New(t, catalog)
	for _, x := range []struct {
		name, space string
		quiet       bool
	}{{"Rodinné auto", "family", false}, {"Dárkové kolo", "family", true}, {"Moje motorka", "private:adam", false}} {
		famtest.Do[any](w, "adam", "asset_create", args{"type": "other", "name": x.name, "space": x.space, "quiet": x.quiet})
		famtest.Do[any](w, "adam", "asset_expiry_set", args{"asset": x.name, "kind": "stk", "valid_to": "2027-01-05"})
	}
	famtest.Do[any](w, "adam", "sub_create", args{"service": "Tajný nástroj", "amount": 10, "period": "monthly", "next_payment": "2027-01-03", "cancel_by": "2026-12-30"})

	mine := get(w, "adam", "")
	if len(part(mine, "service")) != 3 || len(part(mine, "payments")) != 1 {
		t.Fatalf("own: %s", mine.Text())
	}
	d := get(w, "adam", "family")
	if got := part(d, "service"); len(got) != 1 || !strings.HasPrefix(got[0], "Rodinné auto") || part(d, "payments") != nil {
		t.Fatalf("family: %s", d.Text())
	}
}
