package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"familyhub/internal/domain"
	"familyhub/internal/home"
)

const (
	heater = "- id: h\n  alias: Voda\n  triggers:\n    - trigger: time\n      at: \"22:00:00\"\n  actions:\n    - action: switch.turn_on\n      target:\n        entity_id: switch.demo_bojler\n"
)

func reviewPolicy() Policy { return NewPolicy(nil, nil).WithAutoApply(DemoAutoEntities) }

// haFixture deploys into a directory that a fake Home Assistant really loads.
func haFixture(t *testing.T, before, after string) (*fixture, *home.Sim, *Applier) {
	t.Helper()
	f := &fixture{t: t, target: t.TempDir(), backup: t.TempDir()}
	f.write("automations.yaml", before)
	f.files = []domain.FileChange{{Path: "automations.yaml", Before: ptr(before), After: ptr(after)}}
	sim := home.NewSim("tok")
	sim.SetConfigDir(f.target)
	srv := httptest.NewServer(sim)
	t.Cleanup(srv.Close)
	v, err := NewHAVerifier(srv.URL, "tok")
	if err != nil {
		t.Fatal(err)
	}
	a, err := NewApplier(f.target, f.backup, reviewPolicy(), v)
	if err != nil {
		t.Fatal(err)
	}
	return f, sim, a
}

// N2: only entities the owner listed may be changed automatically.
func TestReviewN2UnlistedTarget(t *testing.T) {
	after := strings.ReplaceAll(heater, "switch.demo_bojler", "switch.rele_3")
	f := newFixture(t)
	f.write("automations.yaml", heater)
	f.files = []domain.FileChange{{Path: "automations.yaml", Before: ptr(heater), After: ptr(after)}}
	a, err := NewApplier(f.target, f.backup, reviewPolicy(), f.v)
	if err != nil {
		t.Fatal(err)
	}
	want(t, f.run(a, false), domain.OutcomeFailed)
	if f.read("automations.yaml") != heater {
		t.Fatal("written")
	}
}

// N3: a reload that answers 200 and loads nothing is not a verified change.
func TestReviewN3ReloadWithoutEffect(t *testing.T) {
	after := strings.Replace(heater, "22:00:00", "23:00:00", 1)
	t.Run("loaded", func(t *testing.T) {
		f, _, a := haFixture(t, heater, after)
		want(t, f.run(a, false), domain.OutcomeApplied)
	})
	t.Run("not loaded", func(t *testing.T) {
		f, sim, a := haFixture(t, heater, after)
		sim.SetIgnoreReload(true)
		got := f.run(a, false)
		// The old configuration is still loaded, so the restore is confirmed.
		want(t, got, domain.OutcomeRolledBack)
		if f.read("automations.yaml") != heater {
			t.Fatal("not restored")
		}
	})
}

// N4: without a valid approval nothing is written for the first time.
func TestReviewN4MayStart(t *testing.T) {
	run := func(f *fixture, mayStart bool) domain.WorkResult {
		a := f.assignment(true)
		a.Plan.MayStart = mayStart
		return f.applier().Handle(context.Background(), a, &phases{})
	}
	for _, point := range []string{"backup-done", "before-write"} {
		f := newFixture(t)
		crash(t, f, point)
		want(t, run(f, false), domain.OutcomeNotStarted)
		f.expect(autoBefore, "<absent>")
	}
	f := newFixture(t)
	want(t, run(f, false), domain.OutcomeNotStarted)
	f.expect(autoBefore, "<absent>")
	// What was begun is finished or undone even so.
	f = newFixture(t)
	crash(t, f, "written:packages/new.yaml")
	want(t, run(f, false), domain.OutcomeApplied)
	f = newFixture(t)
	crash(t, f, "written:automations.yaml")
	want(t, run(f, false), domain.OutcomeRolledBack)
	f.expect(autoBefore, "<absent>")
}

// N5: a restore never overwrites what it could not read or does not recognise.
func TestReviewN5RestoreKeepsForeignContent(t *testing.T) {
	big := strings.Repeat("#", domain.MaxProposalBytes+1)
	cases := map[string]func(f *fixture){
		"too large": func(f *fixture) { f.write("packages/new.yaml", big) },
		"edited":    func(f *fixture) { f.write("packages/new.yaml", "# moje úprava\n") },
		"unreadable": func(f *fixture) {
			p := filepath.Join(f.target, "packages/new.yaml")
			if err := errors.Join(os.Remove(p), os.MkdirAll(p, 0o755)); err != nil {
				f.t.Fatal(err)
			}
		},
	}
	for name, spoil := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			crash(t, f, "written:packages/new.yaml")
			spoil(f)
			f.v.check = func() error { return failIf(f.read("automations.yaml") == autoAfter) }
			other := f.read("packages/new.yaml")
			got := f.run(f.applier(), true)
			want(t, got, domain.OutcomeRollbackRequired)
			if !strings.Contains(got.ErrorMessage, "packages/new.yaml") {
				t.Fatal(got.ErrorMessage)
			}
			if f.read("automations.yaml") != autoAfter || f.read("packages/new.yaml") != other {
				t.Fatal("something was overwritten")
			}
		})
	}
}

// N2: what the allowlist accepts and what it leaves to a person.
func TestAutoCheck(t *testing.T) {
	p := NewPolicy(nil, nil).WithAutoApply([]string{"switch.demo_bojler", "light.demo_chodba", "script.vecer", "climate.x"})
	auto := func(actions string) []domain.FileChange {
		return change("automations.yaml", "", "- id: a\n  triggers: []\n  actions:\n"+actions)
	}
	call := func(action, entity string) string {
		return "    - action: " + action + "\n      target:\n        entity_id: " + entity + "\n"
	}
	ok := map[string][]domain.FileChange{
		"listed":          auto(call("switch.turn_on", "switch.demo_bojler")),
		"generic service": auto(call("homeassistant.turn_off", "switch.demo_bojler")),
		"listed script":   auto("    - action: script.vecer\n"),
		"nested":          auto("    - choose:\n        - conditions: []\n          sequence:\n            - delay: 5\n            - if: []\n              then:\n                - action: light.turn_on\n                  data:\n                    entity_id: light.demo_chodba\n                    brightness: \"{{ 1 }}\"\n"),
		"arguments":       auto(call("light.turn_on", "light.demo_chodba") + "      data:\n        brightness_pct: 40\n        rgb_color: [255, 0, 0]\n        transition: 2\n"),
		"script file":     change("scripts.yaml", "", "x:\n  sequence:\n    - action: switch.turn_on\n      entity_id: switch.demo_bojler\n"),
	}
	for name, files := range ok {
		if c := p.AutoCheck(files); !c.OK {
			t.Errorf("%s: %s", name, c.Detail)
		}
	}
	refused := map[string][]domain.FileChange{
		"unlisted":         auto(call("switch.turn_on", "switch.rele_3")),
		"one of two":       auto(call("switch.turn_on", "[switch.demo_bojler, switch.rele_3]")),
		"unlisted nested":  auto("    - repeat:\n        count: 2\n        sequence:\n          - " + strings.TrimPrefix(call("switch.turn_on", "switch.rele_3"), "    - ")),
		"scene step":       auto("    - scene: scene.vecer\n"),
		"unlisted script":  auto("    - action: script.neznamy\n"),
		"script argument":  auto("    - action: script.vecer\n      data:\n        value: switch.rele_3\n"),
		"script template":  auto("    - action: script.vecer\n      data_template:\n        message: \"{{ states('sensor.x') }}\"\n"),
		"script variables": auto(call("script.turn_on", "script.vecer") + "      data:\n        variables: {value: switch.rele_3}\n"),
		"script target":    auto("    - action: script.vecer\n      target: {}\n      data: {brightness: 1}\n"),
		"no target":        auto("    - action: notify.mobile\n      data:\n        message: x\n"),
		"other domain":     auto("    - action: mqtt.publish\n      data:\n        entity_id: switch.demo_bojler\n        topic: x/y\n"),
		"data entity":      auto("    - action: light.turn_on\n      target:\n        entity_id: light.demo_chodba\n      data:\n        other: switch.rele_3\n"),
		"group members":    auto("    - action: light.turn_on\n      data:\n        entity_id: light.demo_chodba\n        group_members: [light.demo_chodba]\n"),
		"event":            auto("    - event: go\n"),
		"unknown step":     auto("    - something_new: 1\n"),
		"old target stays": change("automations.yaml", "- id: a\n  actions:\n"+call("switch.turn_on", "switch.rele_3"), "- id: a\n  actions:\n"+call("switch.turn_on", "switch.demo_bojler")),
		"removed unlisted": change("automations.yaml", "- id: a\n  actions:\n"+call("switch.turn_on", "switch.rele_3"), ""),
		"without id":       change("automations.yaml", "", "- alias: x\n  actions: []\n"),
		"scene definition": change("scenes.yaml", "", "- id: s\n  name: x\n  entities:\n    switch.demo_bojler: on\n"),
		"template":         change("packages/t.yaml", "", "template:\n  - sensor:\n      - name: x\n        state: \"1\"\n"),
	}
	for _, block := range []string{"data", "data_template"} {
		for _, body := range []string{
			"area_id: garaz", "device_id: x", "floor_id: x", "label_id: x", "extra: [{area_id: garaz}]",
			"other: Switch.Rele_3", "other: ' switch.rele_3 '", "other: 'light.demo_chodba, switch.rele_3'",
			"slave: switch.rele_3", "switch.rele_3: 1", "topic: x/y", "option_x: 1",
		} {
			refused[block+" "+body] = auto(call("light.turn_on", "light.demo_chodba") + "      " + block + ":\n        " + body + "\n")
		}
	}
	for name, files := range refused {
		if c := p.AutoCheck(files); c.OK {
			t.Error(name)
		}
	}
	// An empty list means nothing, and the denylist still binds listed entities.
	if c := NewPolicy(nil, nil).AutoCheck(ok["listed"]); c.OK {
		t.Error("empty list accepted")
	}
	if v := p.Validate(auto(call("climate.turn_on", "climate.x"))); v.OK {
		t.Error("denylist skipped a listed entity")
	}
}

// N2: a change outside the allowlist is finished work for a person, with the
// whole diff and nothing that could be approved. Only an invalid one fails.
func TestManualProposal(t *testing.T) {
	long := strings.Repeat("# komentář\n", 500)
	cases := []struct {
		name, after string
		warn        bool
		reason      string
	}{
		{"unlisted", strings.ReplaceAll(heater, "switch.demo_bojler", "switch.rele_3") + long, false, `switch.rele_3" není na seznamu`},
		{"protected area", strings.ReplaceAll(heater, "switch.demo_bojler", "lock.vchod") + long, true, "zámky a zabezpečení"},
	}
	for _, c := range cases {
		files := change("automations.yaml", heater, c.after)
		v := reviewPolicy().Validate(files)
		if invalid(v) {
			t.Fatalf("%s: %+v", c.name, v)
		}
		res := proposal(reviewPolicy(), files, v, "x")
		want(t, res, domain.OutcomeCompleted)
		if len(res.Files) != 0 || res.Validation.OK || res.ErrorCode != "" || res.Summary != "x" ||
			!strings.Contains(res.ManualDeploy, c.reason) || strings.HasPrefix(res.ManualDeploy, "POZOR") != c.warn ||
			strings.Count(res.Diff, "+# komentář\n") != 500 {
			t.Fatalf("%s: %+v", c.name, res)
		}
	}
	for name, files := range map[string][]domain.FileChange{
		"broken YAML":  change("automations.yaml", heater, heater+"  alias: \"x\n"),
		"secrets file": change("secrets.yaml", "a: 1\n", "a: 2\n"),
	} {
		if !invalid(reviewPolicy().Validate(files)) {
			t.Errorf("%s: not reported as invalid", name)
		}
	}
}

// N3: what HA reports back must match, also for renamed keys and YAML 1.1.
func TestReviewN3Confirm(t *testing.T) {
	dir := t.TempDir()
	sim := home.NewSim("tok")
	srv := httptest.NewServer(sim)
	defer srv.Close()
	v, err := NewHAVerifier(srv.URL, "tok")
	if err != nil {
		t.Fatal(err)
	}
	load := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		sim.SetConfigDir(dir)
	}
	const script = "x:\n  sequence:\n    - action: switch.turn_on\n      entity_id: switch.demo_bojler\n    - delay: 5\n"
	load("automations.yaml", heater)
	load("scripts.yaml", script)
	ctx := context.Background()
	both := append(change("automations.yaml", "", heater), change("scripts.yaml", "", script)...)
	if err := v.Confirm(ctx, both); err != nil {
		t.Fatal(err)
	}
	// Removal is confirmed only once the entity is really gone.
	gone := change("automations.yaml", heater, "[]\n")
	if err := v.Confirm(ctx, gone); err == nil {
		t.Fatal("removal of a loaded automation confirmed")
	}
	// A deleted automation stays behind as a restored, unavailable state.
	if err := v.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	load("automations.yaml", "[]\n")
	if err := v.Confirm(ctx, gone); err != nil {
		t.Fatal(err)
	}
	for name, files := range map[string][]domain.FileChange{
		"not loaded":   change("automations.yaml", "", heater),
		"other script": change("scripts.yaml", "", strings.Replace(script, "delay: 5", "delay: 6", 1)),
		"scene":        change("scenes.yaml", "", "- id: s\n  name: x\n  entities: {}\n"),
	} {
		if err := v.Confirm(ctx, files); err == nil {
			t.Error(name)
		}
	}
	wrong, _ := NewHAVerifier(srv.URL, "other")
	if _, err := dialHA(ctx, wrong.url, "other"); err == nil {
		t.Error("websocket accepted a wrong token")
	}
}

func TestPlainConfigYAML11(t *testing.T) {
	root, err := parseYAML("trigger:\n  - platform: state\n    to: on\n    at: 22:00:00\n    s: \"on\"\naction:\n  - service: light.turn_on\n")
	if err != nil {
		t.Fatal(err)
	}
	got, err := plainConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(got)
	const want = `{"actions":[{"action":"light.turn_on"}],"triggers":[{"at":79200,"s":"on","to":true,"trigger":"state"}]}`
	if string(raw) != want {
		t.Fatal(string(raw))
	}
}

// Home Assistant reports the new configuration of an automation it could not set
// up, too: availability decides.
func TestReviewN3Unavailable(t *testing.T) {
	after := strings.Replace(heater, "22:00:00", "23:00:00", 1)
	f, sim, a := haFixture(t, heater, after)
	sim.SetBroken("automation.sim_h")
	want(t, f.run(a, false), domain.OutcomeRollbackRequired)
}

// Fragments are joined and pings answered.
func TestWebSocketFrames(t *testing.T) {
	ours, theirs := net.Pipe()
	defer ours.Close()
	go func() {
		defer theirs.Close()
		_, _ = theirs.Write([]byte{0x01, 4, '{', '"', 't', 'y'})
		_, _ = theirs.Write([]byte{0x89, 1, 'p'})
		pong := make([]byte, 7)
		_, _ = io.ReadFull(theirs, pong)
		_, _ = theirs.Write(append([]byte{0x80, 9}, `pe":"ok"}`...))
		_, _ = theirs.Write([]byte{0x81, 127, 0xff, 0, 0, 0, 0, 0, 0, 0})
	}()
	s := &haSocket{conn: ours}
	var m haMessage
	if err := s.receive(&m); err != nil || m.Type != "ok" {
		t.Fatal(m, err)
	}
	if err := s.receive(&m); err == nil {
		t.Fatal("oversized frame accepted")
	}
}
