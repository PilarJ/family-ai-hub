package digest_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"familyhub/internal/digest"
	"familyhub/internal/domain"
	"familyhub/internal/energy"
	"familyhub/internal/famtest"
	"familyhub/internal/home"
	"familyhub/internal/kids"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/todo"

	"github.com/jackc/pgx/v5/pgxpool"
)

var ctx = context.Background()

// house connects the real Home Assistant service: "venku" is for those with
// access to the home, "zahrada" also for the voice. Adam has that access.
func house(t *testing.T, w *famtest.World) {
	t.Helper()
	ha := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/api/states/")
		attributes := map[string]any{}
		state, unit := "7", "°C"
		switch id {
		case "sensor.buy", "sensor.sell":
			var list []any
			last := 24
			if id == "sensor.sell" {
				last = 21 // the rest of the day is missing
			}
			for h := 19; h < last; h++ {
				list = append(list, map[string]any{"start": time.Date(2026, 12, 30, h, 0, 0, 0, famtest.Prague).Format(time.RFC3339), "value": 30 - h})
			}
			state, unit, attributes["list"] = "1", "CZK/kWh", list
		}
		attributes["unit_of_measurement"] = unit
		_ = json.NewEncoder(rw).Encode(map[string]any{"entity_id": id, "state": state, "attributes": attributes, "last_reported": time.Now()})
	}))
	t.Cleanup(ha.Close)
	entities := []home.Entity{
		{Alias: "venku", EntityID: "sensor.venku", Label: "Venku"},
		{Alias: "zahrada", EntityID: "sensor.zahrada", Label: "Zahrada", VoiceAllowed: true},
		{Alias: "buy", EntityID: "sensor.buy", Label: "Cena", Attribute: "list"},
		{Alias: "buyvoice", EntityID: "sensor.buy", Label: "Cena", Attribute: "list", VoiceAllowed: true},
		{Alias: "sell", EntityID: "sensor.sell", Label: "Výkup", Attribute: "list"},
	}
	adapter, err := home.NewAdapter(home.AdapterConfig{Key: "k", Live: func() (string, string, []home.Entity) { return ha.URL, "t", entities }})
	w.Must(err)
	server := httptest.NewServer(adapter)
	t.Cleanup(server.Close)
	w.Runner.Home = home.NewService(home.ServiceConfig{Pool: w.Pool, AdapterURL: server.URL, AdapterKey: "k",
		Live: func() []home.Entity { return entities }})

	var space string
	w.Must(w.Pool.QueryRow(ctx, `INSERT INTO spaces(kind,slug,name) VALUES('home','home','home') RETURNING id`).Scan(&space))
	_, err = w.Pool.Exec(ctx, `INSERT INTO memberships(space_id,principal_id,role) VALUES($1,$2,'home_admin')`, space, w.IDs["adam"].Principal.ID)
	w.Must(err)
	w.IDs["adam"].Access = append(w.IDs["adam"].Access,
		domain.Access{Space: domain.Space{ID: space, Kind: domain.SpaceHome, Slug: "home"}, Role: domain.RoleHomeAdmin})
}

// phone connects and confirms Adam's phone.
func phone(w *famtest.World) *phones {
	w.T.Helper()
	p := &phones{}
	w.Runner.Env.Push = p
	dev := famtest.Do[notify.Device](w, "adam", "notify_device_add", args{"service": "mobile_app_adam"})
	code := p.take()[0].Body
	famtest.Do[notify.Verified](w, "adam", "notify_device_verify", args{"id": dev.ID, "code": code[strings.LastIndex(code, " ")+1:]})
	return p
}

func tick(w *famtest.World) {
	w.T.Helper()
	w.Must((&notify.Worker{Runner: w.Runner}).Tick(ctx))
}

func allow(w *famtest.World, who string, tools ...string) {
	w.T.Helper()
	_, err := w.Pool.Exec(ctx, `UPDATE principals SET allowed_tools=$2 WHERE id=$1`, w.IDs[who].Principal.ID, tools)
	w.Must(err)
	w.IDs[who].Principal.AllowedTools = tools
}

// D9: a value of Home Assistant leaves for a phone only when the voice may say
// it too, and is read only with home_read.
func TestHomeValuesAndTheirAudience(t *testing.T) {
	w := famtest.New(t, catalog)
	house(t, w)
	p := phone(w)
	set := args{"enabled": true, "time": "07:00", "channel": "phone", "sections": []string{"weather"}}
	morning := func(day, alias string) (title, body string) {
		t.Helper()
		set["weather_alias"] = alias
		famtest.Do[digest.Saved](w, "adam", "digest_settings_set", set)
		w.SetClock(day + " 07:00")
		tick(w)
		sent := p.take()
		if len(sent) != 1 {
			t.Fatalf("messages: %+v", sent)
		}
		return sent[0].Title, sent[0].Body
	}
	if title, body := morning("2026-12-31", "venku"); title != "Family AI Hub" || strings.Contains(body, "Venku") {
		t.Errorf("a value only for the home left for the phone: %s / %s", title, body)
	}
	if title, body := morning("2027-01-01", "zahrada"); title != "Ranní přehled" || !strings.Contains(body, "Zahrada 7 °C") {
		t.Errorf("a value for the voice: %s / %s", title, body)
	}

	allow(w, "adam", "digest_get", "digest_settings_get", "digest_settings_set", "notice_list")
	if got := part(get(w, "adam", ""), "weather"); got != nil {
		t.Error("read without home_read:", got)
	}
	w.Refused("adam", "digest_settings_set", args{"weather_alias": "venku"}, domain.ErrInvalid)
	w.SetClock("2027-01-02 07:00")
	tick(w)
	for _, m := range p.take() {
		if strings.Contains(m.Body, "Zahrada") {
			t.Error("sent without home_read:", m.Body)
		}
	}
}

// D9: the same for the energy outlook.
func TestEnergyValuesAndTheirAudience(t *testing.T) {
	w := famtest.New(t, catalog)
	house(t, w)
	p := phone(w)
	famtest.Do[energy.Stored](w, "adam", "energy_config_set", args{"config": args{"phases": 3, "roles": args{"price_buy": args{"alias": "buy"}}}})
	famtest.Do[digest.Saved](w, "adam", "digest_settings_set", args{"enabled": true, "time": "19:00", "channel": "phone", "sections": []string{"energy"}})
	w.SetClock("2026-12-30 19:00")
	if got := part(get(w, "adam", ""), "energy"); len(got) != 1 {
		t.Fatal(got)
	}
	famtest.Do[digest.Saved](w, "adam", "digest_settings_set", args{"time": "19:30"})
	w.SetClock("2026-12-30 19:30")
	tick(w)
	if sent := p.take(); len(sent) != 1 || strings.Contains(sent[0].Body, "Kč") {
		t.Errorf("a price only for the home left for the phone: %+v", sent)
	}
	allow(w, "adam", "digest_get", "energy_status")
	if got := part(get(w, "adam", ""), "energy"); got != nil {
		t.Error("told without home_read:", got)
	}
}

// D11: the digest is put together over its one connection and stores nothing.
func TestDigestUsesItsOneConnection(t *testing.T) {
	w := famtest.New(t, catalog)
	cfg := w.Pool.Config().Copy()
	cfg.MaxConns = 1
	one, err := pgxpool.NewWithConfig(ctx, cfg)
	w.Must(err)
	t.Cleanup(one.Close)
	w.Pool, w.Runner.Pool = one, one
	house(t, w)
	famtest.Do[digest.Saved](w, "adam", "digest_settings_set", args{"weather_alias": "venku"})
	short, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	res, err := w.Runner.Do(short, w.IDs["adam"], "digest_get", json.RawMessage(`{}`))
	if err != nil || short.Err() != nil {
		t.Fatal("the digest waited for a connection:", err, short.Err())
	}
	if got := part(res.Data.(digest.Digest), "weather"); !slices.Equal(got, []string{"Venku 7 °C"}) {
		t.Fatal("weather over the one connection:", got, res.Text)
	}
	var stored int
	w.Must(w.Pool.QueryRow(ctx, `SELECT count(*) FROM home_states`).Scan(&stored))
	if stored != 0 {
		t.Fatal("asking wrote the cache")
	}
}

// D10: quiet events must not fill the limit of the calendar before they are
// left out of what is read aloud.
func TestQuietEventsDoNotCrowdOutTheFamilyDigest(t *testing.T) {
	w := famtest.New(t, catalog)
	famtest.Do[any](w, "adam", "event_create", args{"title": "Dlouhé tajemství", "start": "2026-12-29", "end": "2026-12-30", "space": "family", "quiet": true})
	// More of them than the calendar reads at once, all beginning earlier.
	_, err := w.Pool.Exec(ctx, `WITH src AS (SELECT o AS o, e AS e FROM objects o JOIN events e ON e.object_id=o.id),
		made AS (INSERT INTO objects SELECT (jsonb_populate_record(src.o, jsonb_build_object('id', gen_random_uuid()))).* FROM src, generate_series(1,3100) RETURNING id)
		INSERT INTO events SELECT (jsonb_populate_record(src.e, jsonb_build_object('object_id', made.id, 'uid', made.id::text))).* FROM made, src`)
	w.Must(err)
	famtest.Do[any](w, "adam", "event_create", args{"title": "Kroužek", "start": "2026-12-30T20:00", "space": "family"})
	d := get(w, "adam", "family")
	if d.Incomplete || !slices.ContainsFunc(part(d, "events"), func(s string) bool { return strings.Contains(s, "Kroužek") }) {
		t.Fatalf("crowded out: %s", d.Text())
	}
}

// D13: after a long outage today's digest is made once; older ones are missed
// without their content.
func TestLongOutage(t *testing.T) {
	w := famtest.New(t, catalog)
	p := phone(w)
	task(w, "adam", "Zavolat lékaři", "private:adam", false)
	famtest.Do[digest.Saved](w, "adam", "digest_settings_set", args{"enabled": true, "time": "07:00", "channel": "phone"})
	tick(w)
	w.SetClock("2027-01-12 07:30")
	tick(w)
	w.Advance(4 * time.Hour) // the job runs again
	tick(w)
	if sent := p.take(); len(sent) != 1 {
		t.Fatalf("messages: %+v", sent)
	}
	var today, missed int
	for _, n := range famtest.Do[notify.Inbox](w, "adam", "notice_list", nil).Items {
		switch n.State {
		case "sent":
			today++
		case "missed":
			missed++
			if strings.Contains(n.Body, "lékař") {
				t.Error("old content: ", n.Body)
			}
		}
	}
	if today != 1 || missed == 0 {
		t.Fatalf("sent %d, missed %d", today, missed)
	}
}

// D13: switching on after the time of the day sends nothing for that day.
func TestSwitchingOnLaterSendsNothingForToday(t *testing.T) {
	w := famtest.New(t, catalog)
	p := phone(w)
	w.SetClock("2027-01-05 07:30")
	famtest.Do[digest.Saved](w, "adam", "digest_settings_set", args{"enabled": true, "time": "07:00", "channel": "phone"})
	tick(w)
	if sent := p.take(); len(sent) != 0 {
		t.Fatalf("sent: %+v", sent)
	}
}

// D14: the job that waited for a save must plan by what was saved.
func TestPlanningWaitsForTheSave(t *testing.T) {
	w := famtest.New(t, catalog)
	famtest.Do[digest.Saved](w, "adam", "digest_settings_set", args{"enabled": true, "time": "07:00"})
	save, err := w.Pool.Begin(ctx)
	w.Must(err)
	defer func() { _ = save.Rollback(ctx) }()
	_, err = save.Exec(ctx, `UPDATE objects SET version=version+1 WHERE kind='digest'`)
	w.Must(err)
	_, err = save.Exec(ctx, `UPDATE digest_settings SET at='08:00'`)
	w.Must(err)
	var pid int
	w.Must(save.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid))
	done := make(chan error, 1)
	go func() { done <- (&notify.Worker{Runner: w.Runner}).Tick(ctx) }()
	// Saved only once the job really waits for this transaction.
	short, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for waiting := false; !waiting; {
		w.Must(w.Pool.QueryRow(short, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE $1::int = ANY(pg_blocking_pids(pid)))`, pid).Scan(&waiting))
		select {
		case err := <-done:
			t.Fatal("the job did not wait for the save:", err)
		default:
		}
	}
	w.Must(save.Commit(ctx))
	w.Must(<-done)
	var old, fresh int
	w.Must(w.Pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE to_char(at AT TIME ZONE 'Europe/Prague','HH24:MI')='07:00'),
		count(*) FILTER (WHERE to_char(at AT TIME ZONE 'Europe/Prague','HH24:MI')='08:00') FROM notices WHERE state='planned'`).Scan(&old, &fresh))
	if old != 0 || fresh == 0 {
		t.Fatalf("planned at the old time %d, at the new %d", old, fresh)
	}
}

// D15: the children's duties are in it, with the rights of the kids board.
func TestChildrensDuties(t *testing.T) {
	w := famtest.New(t, catalog)
	famtest.Do[kids.Chores](w, "adam", "kids_chore_create", args{"title": "Uklidit hračky", "icon": "toys", "children": []string{"dite"}, "due": "2026-12-30", "approval": true})
	for _, who := range []string{"adam", "bara", "dite"} {
		d := get(w, who, "")
		if got := part(d, "kids"); !slices.Equal(got, []string{"Dítě: Uklidit hračky"}) {
			t.Errorf("%s: %v", who, got)
		}
		if strings.Contains(strings.Join(part(d, "tasks"), ";"), "Uklidit") {
			t.Errorf("%s hears it twice: %s", who, d.Text())
		}
	}
	if got := part(get(w, "cizi", ""), "kids"); got != nil {
		t.Error("stranger:", got)
	}
	if got := part(get(w, "panel", ""), "kids"); got != nil {
		t.Error("panel before publishing:", got)
	}
	w.Publish("panel", domain.ModDigest)
	w.Publish("panel", domain.ModKids)
	if got := part(get(w, "panel", ""), "kids"); len(got) != 1 {
		t.Error("panel:", got)
	}
	famtest.Do[kids.Ticked](w, "dite", "kids_done", args{"id": famtest.Do[kids.Board](w, "dite", "kids_board", nil).Children[0].Chores[0].TaskID})
	if got := part(get(w, "adam", ""), "kids"); !slices.Equal(got, []string{"Dítě: Uklidit hračky – čeká na schválení"}) {
		t.Error("waiting:", got)
	}
}

// D15: a shared device hears the start times it may ask for anyway.
func TestSharedDeviceEnergy(t *testing.T) {
	w := famtest.New(t, catalog)
	house(t, w)
	famtest.Do[energy.Stored](w, "adam", "energy_config_set", args{"config": args{"phases": 3, "roles": args{"price_buy": args{"alias": "buy"}}}})
	famtest.Do[energy.Record](w, "adam", "energy_appliance_create", args{"name": "pračka", "profile": []args{{"minutes": 60, "kw": 2}}})
	for _, who := range []string{"panel", "hlas"} {
		w.Publish(who, domain.ModDigest)
		if got := part(get(w, who, ""), "energy"); got != nil {
			t.Error(who, "before publishing:", got)
		}
		w.Publish(who, domain.ModEnergy)
		got := part(get(w, who, ""), "energy")
		if len(got) != 1 || !strings.Contains(got[0], "pračka nejlépe od 23:00") || strings.Contains(got[0], "Kč") {
			t.Error(who, got)
		}
	}
}

// D15: only the sources of the chosen sections are asked.
func TestOnlyChosenSourcesMakeItIncomplete(t *testing.T) {
	w := famtest.New(t, catalog)
	p := phone(w)
	task(w, "adam", "Vynést koš", "family", false)
	famtest.Do[digest.Saved](w, "adam", "digest_settings_set", args{"enabled": true, "time": "07:00", "channel": "phone", "sections": []string{"tasks"}})
	broken = true
	defer func() { broken = false }()
	w.SetClock("2026-12-31 07:00")
	tick(w)
	if sent := p.take(); len(sent) != 1 || strings.Contains(sent[0].Body, "úplný") {
		t.Fatalf("%+v", sent)
	}
}

// D19: a change tells the id, the version and who sees the record.
func TestSavedTellsTheRecord(t *testing.T) {
	w := famtest.New(t, catalog)
	first := famtest.Do[digest.Saved](w, "adam", "digest_settings_set", args{"enabled": true})
	second := famtest.Do[digest.Saved](w, "adam", "digest_settings_set", args{"time": "06:00"})
	if first.ID == "" || first.Version == 0 || first.Visibility != "jen vy" || second.ID != first.ID || second.Version <= first.Version {
		t.Fatalf("%+v %+v", first, second)
	}
}

// E3: the parents' queue of approvals is only in their own digest, and a phone
// gets no child's name and no chore from it.
func TestApprovalQueueStaysWithTheParent(t *testing.T) {
	w := famtest.New(t, catalog)
	p := phone(w)
	chore := famtest.Do[kids.Chores](w, "adam", "kids_chore_create", args{"title": "Uklidit hračky", "icon": "toys", "children": []string{"dite"}, "due": "2026-12-30", "approval": true}).Items[0]
	famtest.Do[kids.Ticked](w, "dite", "kids_done", args{"id": famtest.Do[kids.Board](w, "dite", "kids_board", nil).Children[0].Chores[0].TaskID})
	morning := func(at string) ops.PushMessage {
		t.Helper()
		famtest.Do[digest.Saved](w, "adam", "digest_settings_set", args{"enabled": true, "time": at[len(at)-5:], "channel": "phone", "sections": []string{"kids"}})
		w.SetClock(at)
		tick(w)
		sent := p.take()
		if len(sent) != 1 {
			t.Fatalf("messages: %+v", sent)
		}
		return sent[0]
	}
	general := func(m ops.PushMessage) {
		t.Helper()
		if text := m.Title + " " + m.Body; m.Title != "Family AI Hub" || strings.Contains(text, "Dítě") || strings.Contains(text, "Uklidit") {
			t.Error("the queue left for the phone:", text)
		}
	}
	general(morning("2026-12-30 20:00")) // the chore is still current
	famtest.Do[any](w, "adam", "kids_chore_update", args{"id": chore.ID, "version": famtest.Do[kids.Board](w, "adam", "kids_board", nil).Chores[0].Version, "active": false})
	general(morning("2026-12-31 07:00")) // only the queue knows of it now
	if got := part(get(w, "adam", ""), "kids"); !slices.Equal(got, []string{"Dítě: Uklidit hračky – čeká na schválení"}) {
		t.Error("own:", got)
	}
	w.Publish("panel", domain.ModDigest)
	w.Publish("panel", domain.ModKids)
	w.Publish("hlas", domain.ModDigest)
	w.Publish("hlas", domain.ModKids)
	for _, x := range []struct{ who, audience string }{{"adam", "family"}, {"bara", "family"}, {"panel", ""}, {"hlas", "me"}} {
		if got := part(get(w, x.who, x.audience), "kids"); got != nil {
			t.Error(x.who, x.audience, got)
		}
	}
}

// E7: yesterday's digest that waited over midnight is missed, not delivered,
// and stays in the inbox without its old content.
func TestOutageOverMidnightIsMissed(t *testing.T) {
	w := famtest.New(t, catalog)
	p := phone(w)
	task(w, "adam", "Zavolat lékaři", "private:adam", false)
	famtest.Do[digest.Saved](w, "adam", "digest_settings_set", args{"enabled": true, "time": "23:30", "channel": "phone"})
	w.SetClock("2026-12-31 00:10")
	tick(w)
	if sent := p.take(); len(sent) != 0 {
		t.Fatalf("sent: %+v", sent)
	}
	in := famtest.Do[notify.Inbox](w, "adam", "notice_list", nil)
	if len(in.Items) != 1 || in.Items[0].State != "missed" || !strings.Contains(in.Items[0].Body, "nebyl doručen včas") || strings.Contains(in.Items[0].Body, "lékař") {
		t.Fatalf("inbox: %+v", in.Items)
	}
}

// E14: a quiet occurrence must not take the place of an older one that may be
// told.
func TestQuietChoreDoesNotHideAnOlderOne(t *testing.T) {
	for name, quiet := range map[string]string{
		"occurrence": `UPDATE objects o SET quiet=true FROM todos t WHERE t.object_id=o.id AND t.due_date='2026-12-31'`,
		"container": `WITH box AS (INSERT INTO objects SELECT (jsonb_populate_record(o, jsonb_build_object('id', gen_random_uuid(), 'quiet', true))).*
			FROM objects o WHERE o.kind='chore' RETURNING id)
			UPDATE objects o SET container_id=box.id FROM todos t, box WHERE t.object_id=o.id AND t.due_date='2026-12-31'`,
	} {
		t.Run(name, func(t *testing.T) {
			w := famtest.New(t, catalog)
			famtest.Do[kids.Chores](w, "adam", "kids_chore_create", args{"title": "Zalít kytky", "icon": "plants", "children": []string{"dite"},
				"due": "2026-12-30", "repeat": args{"freq": "daily"}})
			w.SetClock("2026-12-31 08:00")
			tick(w)
			tag, err := w.Pool.Exec(ctx, quiet)
			w.Must(err)
			if tag.RowsAffected() != 1 {
				t.Fatal("no occurrence of today")
			}
			w.Publish("panel", domain.ModDigest)
			w.Publish("panel", domain.ModKids)
			for _, x := range []struct{ who, audience string }{{"adam", "family"}, {"panel", ""}} {
				if got := part(get(w, x.who, x.audience), "kids"); !slices.Equal(got, []string{"Dítě: Zalít kytky"}) {
					t.Error(x.who, got)
				}
			}
		})
	}
}

// G6: a gap in a series the voice may not read is not told to a phone either.
func TestGapOfAHiddenSeriesStaysInTheHub(t *testing.T) {
	w := famtest.New(t, catalog)
	house(t, w)
	p := phone(w)
	famtest.Do[energy.Stored](w, "adam", "energy_config_set", args{"config": args{"phases": 3,
		"roles": args{"price_buy": args{"alias": "buyvoice"}, "price_sell": args{"alias": "sell"}}}})
	famtest.Do[digest.Saved](w, "adam", "digest_settings_set", args{"enabled": true, "time": "19:00", "channel": "phone", "sections": []string{"energy"}})
	w.SetClock("2026-12-30 19:00")
	if d := get(w, "adam", ""); !d.Incomplete {
		t.Fatalf("the sell series has a gap: %+v", d)
	}
	tick(w)
	sent := p.take()
	if len(sent) != 1 || sent[0].Title != "Family AI Hub" || strings.Contains(sent[0].Body, "energie") {
		t.Errorf("messages: %+v", sent)
	}
}

// The time of a private task does not leave the Hub in the digest either when
// its blocked time in the family calendar moved with it.
func TestTimeOfAPrivateTaskStaysInTheHub(t *testing.T) {
	w := famtest.New(t, catalog)
	p := phone(w)
	secret := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Tajné", "space": "private:adam", "due": "2026-12-31 10:00"})
	famtest.Do[any](w, "adam", "event_create", args{"todo_id": secret.ID, "space": "family", "title": "Obsazeno", "start": "2026-12-31 12:00"})
	famtest.Do[digest.Saved](w, "adam", "digest_settings_set", args{"enabled": true, "time": "07:00", "channel": "phone", "sections": []string{"events"}})
	if got := part(get(w, "adam", "family"), "events"); len(got) != 0 && !strings.Contains(strings.Join(got, " "), "Obsazeno") {
		t.Fatal("before:", got)
	}
	famtest.Do[any](w, "adam", "todo_update", args{"id": secret.ID, "version": secret.Version, "due": "2026-12-31 15:00", "move_event": true})
	w.SetClock("2026-12-31 07:00")
	tick(w)
	sent := p.take()
	if len(sent) != 1 || strings.Contains(sent[0].Body, "15:00") || strings.Contains(sent[0].Body, "Obsazeno") {
		t.Errorf("messages: %+v", sent)
	}
	if got := part(get(w, "adam", "family"), "events"); got != nil {
		t.Error("the family digest:", got)
	}
	if got := strings.Join(part(get(w, "adam", ""), "events"), " "); !strings.Contains(got, "Obsazeno") {
		t.Error("own digest:", got)
	}
}
