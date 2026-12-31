package apps

import (
	"fmt"
	"strings"
	"testing"
)

const (
	testID  = "11111111-1111-1111-1111-111111111111"
	otherID = "22222222-2222-2222-2222-222222222222"
)

const project1 = "familyhub-apptest-app-demo"

func wanted(state string) Wanted {
	return Wanted{ID: testID, Definition: good(), Revision: 1, State: state}
}

// world is a machine on which the app of w is prepared and runs as wanted.
func machine(w Wanted) PlanInput {
	spec := Spec(w)
	return PlanInput{
		Env: "apptest", On: true, May: true, Wanted: []Wanted{w},
		Prepared: map[string]Prepared{testID: {Spec: spec}},
		Failed:   map[string]Failure{}, HasSecrets: map[string]bool{testID: true},
		Seen: Observed{
			Containers: []Container{box("c1", testID, spec, true, project1)},
			Hub:        []Container{hubBox("g1", "gateway", "hubnet", project1), hubBox("e1", "egress", "out")},
			Networks:   []Network{net1(testID)},
			Volumes:    []Volume{vol(testID, "-data"), vol(testID, "-code")},
		},
	}
}

func box(id, app, spec string, running bool, networks ...string) Container {
	c := Container{ID: id, Labels: map[string]string{LabelEnv: "apptest", LabelApp: app, LabelSpec: spec, "com.docker.compose.service": "app"},
		Running: running, Networks: networks}
	return c
}

func hubBox(id, service string, networks ...string) Container {
	return Container{ID: id, Labels: map[string]string{"com.docker.compose.service": service}, Running: true, Health: "healthy", Networks: networks}
}

func net1(app string) Network {
	return Network{Name: project1, Internal: true, Isolated: true, Labels: map[string]string{LabelEnv: "apptest", LabelApp: app}}
}

func vol(app, suffix string) Volume {
	return Volume{Name: project1 + "-" + app[:8] + suffix, Labels: map[string]string{LabelEnv: "apptest", LabelApp: app}}
}

func lines(actions []Action) string {
	out := make([]string, len(actions))
	for i, a := range actions {
		out[i] = a.String()
	}
	return strings.Join(out, "; ")
}

func TestReconcile(t *testing.T) {
	run, stop := wanted(StateRunning), wanted(StateStopped)
	install := fmt.Sprintf("install %s demo image ghcr.io/x/demo:1.2", testID)
	start := fmt.Sprintf("start %s demo c1", testID)
	down := "disconnect " + project1 + " g1"
	for name, c := range map[string]struct {
		in     PlanInput
		change func(*PlanInput)
		want   string
	}{
		"as wanted":                 {machine(run), nil, ""},
		"not running":               {machine(run), func(p *PlanInput) { p.Seen.Containers[0].Running = false }, start},
		"restarting is not running": {machine(run), func(p *PlanInput) { p.Seen.Containers[0].Restarting = true }, "rm c1; " + down + "; rmnet " + project1},
		"failed start": {machine(run), func(p *PlanInput) {
			p.Failed[testID] = Failure{Spec: Spec(run)}
		}, "rm c1; " + down + "; rmnet " + project1},
		"stop":                                  {machine(stop), func(p *PlanInput) {}, "stop c1; " + down},
		"stopped stays":                         {machine(stop), func(p *PlanInput) { p.Seen.Containers[0].Running = false; p.Seen.Hub[0].Networks = []string{"hubnet"} }, ""},
		"part off":                              {machine(run), func(p *PlanInput) { p.On = false }, "stop c1; " + down},
		"nothing when off":                      {machine(run), func(p *PlanInput) { p.On = false; p.Seen = Observed{} }, ""},
		"bad request":                           {machine(run), func(p *PlanInput) { p.May = false }, "stop c1; " + down},
		"bad request, stopped app":              {machine(run), func(p *PlanInput) { p.May = false; p.Seen.Containers[0].Running = false }, down},
		"bad request, nothing":                  {machine(run), func(p *PlanInput) { p.May = false; p.Seen = Observed{} }, ""},
		"new machine":                           {machine(run), func(p *PlanInput) { p.Seen = Observed{}; p.Prepared = nil }, install},
		"prepared while stopped, never started": {machine(stop), func(p *PlanInput) { p.Seen = Observed{}; p.Prepared = nil }, install},
		"no secrets yet":                        {machine(run), func(p *PlanInput) { p.Seen = Observed{}; p.Prepared = nil; p.HasSecrets = nil }, ""},
		"helper forgot it":                      {machine(run), func(p *PlanInput) { p.Prepared = nil }, "rm c1; " + down + "; rmnet " + project1 + "; " + install},
		"new revision":                          {machine(stop), func(p *PlanInput) { p.Wanted[0].Revision = 2 }, "rm c1; " + down + "; rmnet " + project1 + "; " + install},
		"absent from the request": {machine(run), func(p *PlanInput) { p.Wanted = nil },
			"rm c1; " + down + "; rmnet " + project1 + "; rmvol " + project1 + "-11111111-code"},
		"same name, another app": {machine(run), func(p *PlanInput) { p.Wanted[0].ID = otherID; p.HasSecrets = map[string]bool{otherID: true} },
			"rm c1; " + down + "; rmnet " + project1 + "; rmvol " + project1 + "-11111111-code; install " + otherID + " demo image ghcr.io/x/demo:1.2"},
		"removed with data": {machine(wanted(StateRemoved)), func(p *PlanInput) { p.Wanted[0].RemoveData = true },
			"rm c1; " + down + "; rmnet " + project1 + "; rmvol " + project1 + "-11111111-data; rmvol " + project1 + "-11111111-code"},
		"egress not permitted": {machine(run), func(p *PlanInput) { p.Seen.Hub[1].Networks = []string{"out", project1} },
			"disconnect " + project1 + " e1"},
		"gateway gone from the network": {machine(run), func(p *PlanInput) { p.Seen.Hub[0].Networks = []string{"hubnet"} },
			"attach c1 g1 " + project1 + " gateway"},
		"a second network": {machine(run), func(p *PlanInput) { p.Seen.Containers[0].Networks = []string{project1, "bridge"} },
			"rm c1; " + down + "; rmnet " + project1 + "; " + install},
		"network not isolated": {machine(run), func(p *PlanInput) { p.Seen.Networks[0].Isolated = false },
			"rm c1; " + down + "; rmnet " + project1 + "; " + install},
		"something else with our label": {machine(run), func(p *PlanInput) {
			other := box("c2", testID, Spec(run), true, project1)
			other.Labels["com.docker.compose.service"] = "install"
			p.Seen.Containers = append(p.Seen.Containers, other)
		}, "rm c2"},
		"gateway unhealthy":       {machine(run), func(p *PlanInput) { p.Seen.Hub[0].Health = "unhealthy" }, "stop c1; " + down},
		"gateway still starting":  {machine(run), func(p *PlanInput) { p.Seen.Hub[0].Health = "starting" }, "stop c1; " + down},
		"gateway stopped":         {machine(run), func(p *PlanInput) { p.Seen.Hub[0].Running = false }, "stop c1; " + down},
		"gateway missing":         {machine(run), func(p *PlanInput) { p.Seen.Hub = p.Seen.Hub[1:] }, "stop c1"},
		"within the data limit":   {machine(run), func(p *PlanInput) { p.LimitKB = 100; p.Seen.Volumes[0].KB = 60; p.Seen.Volumes[1].KB = 40 }, ""},
		"over the data limit":     {machine(run), func(p *PlanInput) { p.LimitKB = 100; p.Seen.Volumes[0].KB = 101 }, "stop c1; " + down},
		"size unknown":            {machine(run), func(p *PlanInput) { p.LimitKB = 100; p.Seen.Volumes[0].KB = -1 }, "stop c1; " + down},
		"over the limit, stopped": {machine(run), func(p *PlanInput) { p.LimitKB = 100; p.Seen.Volumes[0].KB = 101; p.Seen.Containers[0].Running = false }, down},
	} {
		if c.change != nil {
			c.change(&c.in)
		}
		if got := lines(Plan(c.in).Actions); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", name, got, c.want)
		}
	}
	p := machine(run)
	p.Seen.Containers[0].Restarting = true
	if f := Plan(p).Failed; len(f) != 1 || f[testID].Spec != Spec(run) {
		t.Error("a crash loop is not remembered", f)
	}
}

func TestPermissionIsWithdrawnAtOnce(t *testing.T) {
	open := wanted(StateRunning)
	open.Definition.Internet = true
	p := machine(open)
	p.Prepared[testID] = Prepared{Spec: Spec(open), Secrets: Secrets{ProxyKey: "k"}, Definition: open.Definition}
	p.Seen.Hub[1].Networks = []string{project1}
	got := Plan(p)
	if len(got.Rules) != 1 || lines(got.Actions) != "" {
		t.Fatal(got.Rules, lines(got.Actions))
	}
	// The owner takes the permission back: a new revision.
	closed := wanted(StateRunning)
	closed.Revision = 2
	p.Wanted = []Wanted{closed}
	got = Plan(p)
	if len(got.Rules) != 0 || !strings.HasPrefix(lines(got.Actions), "rm c1; disconnect "+project1+" g1; disconnect "+project1+" e1") {
		t.Fatal(got.Rules, lines(got.Actions))
	}
	p.Wanted, p.On = []Wanted{open}, false
	if got = Plan(p); len(got.Rules) != 0 {
		t.Fatal(got.Rules)
	}
}

func TestReportComesFromWhatRuns(t *testing.T) {
	run := wanted(StateRunning)
	state := func(in PlanInput) string {
		s := Report(in)
		if len(s) == 0 {
			return ""
		}
		return s[0].State
	}
	if got := state(machine(run)); got != StateRunning {
		t.Fatal(got)
	}
	in := machine(run)
	in.Seen.Containers[0].Running = false
	if got := state(in); got != StateStopped {
		t.Fatal(got)
	}
	in = machine(run)
	in.Seen.Hub[0].Networks = nil
	if got := state(in); got != StateStopped {
		t.Fatal("running without the gateway", got)
	}
	in = machine(run)
	in.Prepared = nil
	if got := state(in); got != "" {
		t.Fatal(got)
	}
	in = machine(run)
	in.Failed[testID] = Failure{Spec: Spec(run), Error: "boom"}
	if s := Report(in); s[0].State != StateFailed || s[0].Error != "boom" {
		t.Fatal(s)
	}
	in = machine(wanted(StateRemoved))
	if got := state(in); got != "" {
		t.Fatal("removed although it is there", got)
	}
	in.Seen = Observed{Volumes: []Volume{vol(testID, "-data")}}
	if got := state(in); got != StateRemoved {
		t.Fatal("data were to be kept", got)
	}
	in.Wanted[0].RemoveData = true
	if got := state(in); got != "" {
		t.Fatal("data still there", got)
	}
}

func TestReportSaysWhyAnAppStands(t *testing.T) {
	in := machine(wanted(StateRunning))
	in.LimitKB, in.Seen.Volumes[0].KB = 1024, 2048
	in.Seen.Containers[0].Running = false
	if s := Report(in); s[0].State != StateFailed || s[0].Reason != ReasonLimit || !strings.Contains(s[0].Error, "limit") {
		t.Fatal(s)
	}
	in = machine(wanted(StateRunning))
	in.Seen.Hub[0].Health = "unhealthy"
	if s := Report(in); s[0].State != StateStopped || !strings.Contains(s[0].Error, "Brána") {
		t.Fatal("running although the gateway is not", s)
	}
}

// One volume nobody could measure must not blind the planner to the rest.
func TestParseObservedUnknownSize(t *testing.T) {
	got, err := ParseObserved([]byte(`{"containers":[],"hub":[],"networks":[],
		"volumes":[{"Name":"v"},{"Name":"w"},{"Name":"x"}],"allNetworks":[],"sizes":[{"Name":"v","KB":7},{"Name":"w","KB":-1}]}`))
	if err != nil || got.Volumes[0].KB != 7 || got.Volumes[1].KB >= 0 || got.Volumes[2].KB >= 0 {
		t.Fatal(got.Volumes, err)
	}
}

func TestReportUnknownSizeAndMissingBackup(t *testing.T) {
	in := machine(wanted(StateRunning))
	in.LimitKB, in.Seen.Volumes[0].KB = 1024, -1
	in.Seen.Containers[0].Running = false
	if s := Report(in); s[0].State != StateFailed || s[0].Reason != ReasonUnmeasured || s[0].Revision != in.Wanted[0].Revision ||
		!strings.Contains(s[0].Error, "Velikost") {
		t.Fatal(s)
	}
	in = machine(wanted(StateRunning))
	in.Missing = map[string]string{testID: "error"}
	if s := Report(in); s[0].State != StateRunning || !strings.Contains(s[0].Error, "CHYBÍ") {
		t.Fatal(s)
	}
}

// The shell passes what "docker inspect" printed, as one document.
func TestParseObserved(t *testing.T) {
	got, err := ParseObserved([]byte(`{"containers":[{"Id":"c1","Config":{"Labels":{"a":"b"}},"State":{"Running":true},
		"NetworkSettings":{"Networks":{"n":{}}}}],"hub":[{"Id":"g","State":{"Running":true,"Health":{"Status":"healthy"}}}],
		"networks":[{"Name":"n","Internal":true,"Options":{"com.docker.network.bridge.gateway_mode_ipv4":"isolated"}}],
		"volumes":[{"Name":"v"}],"allNetworks":[],"sizes":[{"Name":"v","KB":7}]}`))
	if err != nil || len(got.Containers) != 1 || !got.Containers[0].Running || got.Containers[0].Networks[0] != "n" ||
		!got.Networks[0].Isolated || got.Volumes[0].Name != "v" || got.Volumes[0].KB != 7 || got.Hub[0].Health != "healthy" {
		t.Fatal(got, err)
	}
	for _, broken := range []string{"", "{}", `{"containers":[]}`, "[",
		// A volume nobody measured.
		`{"containers":[],"hub":[],"networks":[],"volumes":[]}`} {
		if _, err := ParseObserved([]byte(broken)); err == nil {
			t.Error("an incomplete observation accepted", broken)
		}
	}
}

// One app the helper must not run leaves the others alone and can still be
// stopped and removed.
func TestOneBadAppNeverAffectsTheOthers(t *testing.T) {
	bad := Wanted{ID: otherID, Definition: good(), Revision: 1, State: StateRunning}
	bad.Definition.Slug, bad.Definition.LAN = "old", []string{"host.docker.internal:5432"}
	project := Project("apptest", "old")
	both := func(change func(*Wanted)) PlanInput {
		w := bad
		change(&w)
		in := machine(wanted(StateRunning))
		in.Wanted = append(in.Wanted, w)
		in.Prepared[otherID] = Prepared{Spec: Spec(w)}
		in.HasSecrets[otherID] = true
		in.Seen.Containers = append(in.Seen.Containers, box("c2", otherID, Spec(w), true, project))
		in.Seen.Networks = append(in.Seen.Networks, Network{Name: project, Internal: true, Isolated: true,
			Labels: map[string]string{LabelEnv: "apptest", LabelApp: otherID}})
		in.Seen.Hub[0].Networks = append(in.Seen.Hub[0].Networks, project)
		return in
	}
	in := both(func(*Wanted) {})
	if err := (Request{Apps: in.Wanted}).Check(); err != nil {
		t.Fatal("the whole request refused:", err)
	}
	d := Plan(in)
	if got := lines(d.Actions); got != "stop c2; disconnect "+project+" g1" {
		t.Error(got)
	}
	if len(d.Rules) != 0 && d.Rules[0].Definition.Slug != "demo" || len(d.Rules) > 1 {
		t.Errorf("%+v", d.Rules)
	}
	report := Report(in)
	if len(report) != 2 || report[0].State != StateRunning || report[1].State != StateStopped || !strings.Contains(report[1].Error, "host.docker.internal") {
		t.Errorf("%+v", report)
	}
	removed := both(func(w *Wanted) { w.State, w.RemoveData = StateRemoved, true })
	if got := lines(Plan(removed).Actions); !strings.Contains(got, "rm c2") || strings.Contains(got, "c1") {
		t.Error(got)
	}
	// Never installed, whatever is wrong with it.
	for _, change := range []func(*Wanted){
		func(*Wanted) {},
		func(w *Wanted) { w.State = StateStopped },
		func(w *Wanted) { w.Definition.LAN, w.Definition.Slug = nil, "demo" }, // the name of another
		func(w *Wanted) { w.Definition.LAN, w.Definition.Slug = nil, "../x" },
	} {
		in := both(change)
		in.Seen.Containers, in.Prepared[otherID] = in.Seen.Containers[:1], Prepared{}
		if got := lines(Plan(in).Actions); strings.Contains(got, "install") || strings.Contains(got, "c1") {
			t.Error(got)
		}
	}
}

// A request that cannot be read leaves nothing running on the old one.
func TestAnUnreadableRequestStopsEverything(t *testing.T) {
	in := machine(wanted(StateRunning))
	in.May = false
	d := Plan(in)
	if len(d.Rules) != 0 || lines(d.Actions) != "stop c1; disconnect "+project1+" g1" {
		t.Errorf("%+v %s", d.Rules, lines(d.Actions))
	}
	if r := Report(in); len(r) != 1 || r[0].State != StateStopped || r[0].Error == "" {
		t.Errorf("%+v", r)
	}
}
