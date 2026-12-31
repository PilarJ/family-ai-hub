package apps

import "testing"

// What could not be measured is not measured again until the owner acts.
func TestUnmeasurableVolumesWaitForTheOwner(t *testing.T) {
	w := wanted(StateRunning)
	in := machine(w)
	in.LimitKB = 100
	in.Seen.Volumes[0].KB, in.Seen.Volumes[0].Failed = -1, true
	mark := Unmeasured(in, nil)
	if mark[testID] != Spec(w) {
		t.Fatal(mark)
	}
	// Left out of the measurement it stays marked.
	in.Seen.Volumes[0].Failed = false
	if got := Unmeasured(in, mark); got[testID] != Spec(w) {
		t.Fatal(got)
	}
	if got := VolumesOf(in, mark); len(got) != 2 {
		t.Fatal(got)
	}
	// Stopped or saved anew, it is measured again.
	in.Wanted = []Wanted{wanted(StateStopped)}
	if got := Unmeasured(in, mark); len(got) != 0 {
		t.Fatal(got)
	}
	w.Revision = 2
	in.Wanted = []Wanted{w}
	if got := Unmeasured(in, mark); len(got) != 0 {
		t.Fatal(got)
	}
	// Without a limit nothing is judged, so nothing is marked.
	in = machine(wanted(StateRunning))
	in.Seen.Volumes[0].KB, in.Seen.Volumes[0].Failed = -1, true
	if got := Unmeasured(in, nil); len(got) != 0 {
		t.Fatal(got)
	}
}

func TestAClosedHomeNetworkEntryIsExplained(t *testing.T) {
	w := wanted(StateRunning)
	w.Definition.LAN = []string{"172.18.0.9:80", "192.168.1.5:80", "nas.example:80"}
	in := machine(w)
	in.Prepared[testID] = Prepared{Spec: Spec(w)}
	in.Seen.Subnets = []string{"172.18.0.0/16", "rubbish"}
	in.Seen.Hub[1].Networks = []string{"out", project1}
	s := Report(in)
	if len(s) != 1 || s[0].State != StateRunning || !contains([]byte(s[0].Error), "172.18.0.9:80") ||
		contains([]byte(s[0].Error), "192.168.1.5") {
		t.Fatal(s)
	}
}

// The measuring as a whole running out of time says nothing about an app: what
// runs goes on, nothing stopped is started, the next pass measures again.
func TestALateMeasurementStopsNothing(t *testing.T) {
	w := wanted(StateRunning)
	in := machine(w)
	in.LimitKB = 100
	for i := range in.Seen.Volumes {
		in.Seen.Volumes[i].KB, in.Seen.Volumes[i].Late = -1, true
	}
	if got := Unmeasured(in, nil); len(got) != 0 {
		t.Fatal(got)
	}
	if !in.running(w) {
		t.Fatal("the running app is stopped")
	}
	s := Report(in)
	if len(s) != 1 || s[0].State != StateRunning || !contains([]byte(s[0].Error), "změřit včas") {
		t.Fatal(s)
	}
	in.Seen.Containers[0].Running = false
	if in.running(w) {
		t.Fatal("a stopped app is started unmeasured")
	}
	if s = Report(in); s[0].State != StateStopped || !contains([]byte(s[0].Error), "změřit včas") {
		t.Fatal(s)
	}
	// A volume that could not be measured itself still counts.
	in.Seen.Containers[0].Running = true
	in.Seen.Volumes[1].Late, in.Seen.Volumes[1].Failed = false, true
	if in.running(w) {
		t.Fatal("unknown size runs")
	}
}
