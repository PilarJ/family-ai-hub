package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"familyhub/internal/domain"
	"familyhub/internal/worker"
)

func TestPercentileNearestRank(t *testing.T) {
	s := make([]float64, 100)
	for i := range s {
		s[i] = float64(100 - i)
	}
	l := summarize(s)
	if l.P50 != 50 || l.P95 != 95 || l.P99 != 99 || l.Max != 100 || l.N != 100 {
		t.Fatalf("%+v", l)
	}
	if summarize(nil).P95 != 0 {
		t.Fatal("empty input")
	}
}

func TestMixIsExact(t *testing.T) {
	n := map[string]int{}
	for i := range 1000 {
		n[opFor(42, i)]++
	}
	if n[opGet] != 500 || n[opSearch] != 300 || n[opCreate] != 200 {
		t.Fatal(n)
	}
}

// A slow server must show up in latency even though arrivals keep their rate.
func TestOpenLoopCountsFromIntendedTime(t *testing.T) {
	var gate = make(chan struct{}, 1) // a server handling one request at a time
	samples, elapsed := openLoop(10, 100, func(int) sample {
		gate <- struct{}{}
		time.Sleep(50 * time.Millisecond)
		<-gate
		return sample{op: opGet}
	})
	worst := 0.0
	for _, s := range samples {
		worst = max(worst, s.ms)
	}
	if worst < 300 || elapsed < 450*time.Millisecond {
		t.Fatalf("queueing hidden: worst %.0f ms, elapsed %s", worst, elapsed)
	}
}

func TestReconcile(t *testing.T) {
	got, err := reconcile(strings.NewReader("a\tk1\nb\tk2\n"), strings.NewReader("a\tk1\nc\tk3\nd\tk3\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got.Lost != 1 || got.Duplicates != 1 || got.Unconfirmed != 1 {
		t.Fatalf("%+v", got)
	}
}

func TestScanFindsAcrossChunksAndEncodings(t *testing.T) {
	needle := "tajny-canary-0123456789"
	needles := [][]byte{[]byte(needle), []byte(base64.StdEncoding.EncodeToString([]byte(needle)))}
	for _, at := range []int{0, 64<<10 - 5, 64 << 10, 200000} {
		hay := append(bytes.Repeat([]byte("x"), at), needle...)
		if found, _, err := scanStream(bytes.NewReader(hay), needles); err != nil || !found {
			t.Fatalf("offset %d: found=%v err=%v", at, found, err)
		}
	}
	if found, _, _ := scanStream(strings.NewReader("nic tajného"), needles); found {
		t.Fatal("false positive")
	}
}

func TestParseForms(t *testing.T) {
	forms := parseForms(`<form method="post" action="/oauth/authorize?a=1&amp;b=2"><input type="hidden" name="csrf" value="x&amp;y">
	<input name="name"><input type="password" name="password"><button name="decision" value="deny">Zamítnout</button>
	<button name="decision" value="allow">Povolit</button></form>`)
	if len(forms) != 1 || forms[0].Action != "/oauth/authorize?a=1&b=2" || forms[0].Values.Get("csrf") != "x&y" {
		t.Fatalf("%+v", forms)
	}
	if b := affirmative(forms[0].Buttons); b == nil || b.Value != "allow" {
		t.Fatalf("button %+v", b)
	}
}

func TestParseRSS(t *testing.T) {
	api := "# HELP x\nprocess_resident_memory_bytes 1.048576e+07\nprocess_resident_memory_peak_bytes 20971520\n"
	worker := "hub_process_resident_memory_bytes 4096\nhub_process_peak_resident_memory_bytes 8192\n"
	for body, want := range map[string][2]int64{api: {10485760, 20971520}, worker: {4096, 8192}, "go_goroutines 5\n": {0, 0}} {
		if rss, peak := parseRSS(body); rss != want[0] || peak != want[1] {
			t.Errorf("parseRSS = %d, %d, want %v", rss, peak, want)
		}
	}
}

func TestDiffSnapshots(t *testing.T) {
	a := snapshot{"adam": {Me: map[string]any{"id": "1"}, Memories: map[string]string{"m": "v1"}}}
	if d := diffSnapshots(a, a); len(d) != 0 {
		t.Fatalf("same snapshots differ: %v", d)
	}
	b := snapshot{"adam": {Me: map[string]any{"id": "1"}, Memories: map[string]string{"m": "v2"}}}
	if d := diffSnapshots(a, b); len(d) != 1 {
		t.Fatalf("changed text not reported: %v", d)
	}
	if d := diffSnapshots(a, snapshot{}); len(d) == 0 {
		t.Fatal("missing account not reported")
	}
}

func TestCPUGroups(t *testing.T) {
	in := "1,p-api-1,10%,1MiB / 2MiB,100\n1,p-postgres-1,20%,1MiB / 2MiB,100\n1,p-ha-sim-1,1%,1MiB / 2MiB,100\n" +
		"1,p-load-1,5%,1MiB / 2MiB,100\n1,external,50%,1MiB / 2MiB,100\n2,p-api-1,30%,1MiB / 2MiB,104\n" +
		"3,p-api-1,--,-- / --,108\n3,p-api-1,30%\ngarbage\n"
	got, lines, bad := cpuGroups(strings.NewReader(in), "p")
	for group, want := range map[string]cpuStats{"api": {20, 30, 2, 4, 4}, "stack": {30.5, 31, 2, 4, 4},
		"external": {25, 50, 1, 0, 0}, "load_generator": {2.5, 5, 1, 0, 0}} {
		if got[group] != want {
			t.Errorf("%s = %+v, want %+v", group, got[group], want)
		}
	}
	if lines != 9 || bad != 3 {
		t.Errorf("lines %d bad %d", lines, bad)
	}
}

// goodStats is what benchmark.sh records over n samples taken every 3 s.
func goodStats(n int) string {
	var b strings.Builder
	for i := range n {
		for _, c := range []string{"api", "worker", "postgres", "rss"} {
			fmt.Fprintf(&b, "%d,p-%s-1,1.50%%,1MiB / 2MiB,%d\n", i+1, c, 1000+3*i)
		}
	}
	return b.String()
}

// without drops the lines of one container.
func without(stats, container string) string {
	return strings.Join(slices.DeleteFunc(strings.SplitAfter(stats, "\n"), func(l string) bool { return strings.Contains(l, container) }), "")
}

// What the sampler of benchmark.sh writes has to be what the report reads.
func TestSampleStatsFormat(t *testing.T) {
	file := filepath.Join(t.TempDir(), "stats.csv")
	out, err := exec.Command("/bin/bash", "-c", `set -uo pipefail
eval "$(sed -n '/^sample_stats() {/,/^}/p' ../../scripts/benchmark.sh)"
PROJECT=p
docker() { local f="$4"; printf '%s\n%s\n' "${f/'{{.Name}},{{.CPUPerc}},{{.MemUsage}}'/p-api-1,2.00%,1MiB / 2MiB}" "${f/'{{.Name}},{{.CPUPerc}},{{.MemUsage}}'/someones,9%,1MiB / 2MiB}"; }
sleep() { n=$((${n:-0} + 1)); [ "$n" -lt 3 ] || exit 0; command sleep 1; }
sample_stats "$1"`, "bash", file).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v", out, err)
	}
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got, lines, bad := cpuGroups(f, "p")
	if lines != 6 || bad != 0 || got["api"].Samples != 3 || got["api"].Span < 1 || got["external"].Samples != 3 {
		t.Errorf("lines %d bad %d %+v", lines, bad, got)
	}
}

// The load generator reports its own CPU time: it runs outside `docker stats`
// when it is a native process.
func TestLoadMeasuresItsCPU(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"x"}`))
	}))
	defer srv.Close()
	dir := t.TempDir()
	env := &Env{BaseURL: srv.URL, Accounts: map[string]Account{}}
	seeded := seedOutput{IDs: map[string][]string{}}
	for _, role := range benchRoles {
		env.Accounts[role] = Account{Name: role, PAT: "t"}
		seeded.IDs[role] = []string{"x"}
	}
	path := func(n string) string { return filepath.Join(dir, n) }
	if err := errors.Join(writeJSONFile(path("env.json"), env), writeJSONFile(path("seed.json"), seeded)); err != nil {
		t.Fatal(err)
	}
	if err := cmdLoad(nil, []string{"-env", path("env.json"), "-seed-file", path("seed.json"), "-warmup", "0s", "-duration", "500ms",
		"-rate", "100", "-ids", path("ids.txt"), "-out", path("load.json")}); err != nil {
		t.Fatal(err)
	}
	var rep loadReport
	if err := readJSON(path("load.json"), &rep); err != nil {
		t.Fatal(err)
	}
	if c := rep.GeneratorCPU; c == nil || c.Seconds <= 0 || c.AvgPercent <= 0 {
		t.Errorf("generator CPU: %+v", c)
	}
}

func TestSecretShapes(t *testing.T) {
	long := strings.Repeat("Ab3_", 12)
	for body, want := range map[string]bool{
		"token: hubp_" + long: true,
		"node hubn_" + long:   true,
		"AGE-SECRET-KEY-1" + strings.Repeat("QPZRY9X8", 8):                  true,
		"-----BEGIN PRIVATE" + " KEY-----\n" + strings.Repeat("MIIEvQ", 10): true,
		"prefix hubp_ and hubn_ tokens, AGE-SECRET-KEY-1...":                false,
		`grep "^AGE-SECRET-KEY" file`:                                       false,
	} {
		if got, _, err := shapeIn(strings.NewReader(body)); err != nil || got != want {
			t.Errorf("%.30q: %t, want %t", body, got, want)
		}
	}
}

func goodRun() runReport {
	op := func(n int, p95 float64) opReport { return opReport{latency: latency{N: n, P95: p95}} }
	cpu := cpuStats{AvgPercent: 1, MaxPercent: 2, Samples: 120, MaxGap: 4, Span: 360}
	return runReport{
		Load: loadReport{Rate: 20, Planned: 300, Warmup: 60, Duration: 299.97, Sent: 6000, Succeeded: 6000, Throughput: 20, WarmupCreated: 240,
			GeneratorCPU: &generatorCPU{Seconds: 9, AvgPercent: 3},
			Ops:          map[string]opReport{opGet: op(3000, 50), opSearch: op(1800, 150), opCreate: op(1200, 100)}},
		CPU: map[string]cpuStats{"api": cpu, "worker": cpu, "postgres": cpu, "stack": cpu, "memory_sampler": cpu}, CPULines: 500,
		Reconcile: reconciliation{Confirmed: 1440, InDB: 1440},
		Memory:    rssStats{Samples: 360, IntervalMS: 1000, PeakSum: rssLimit},
	}
}

func TestEvaluateTargets(t *testing.T) {
	if got := evaluate(goodRun(), false); !got.Pass {
		t.Fatalf("run at the limits must pass: %+v", got.Checks)
	}
	op := func(r *runReport, name string, f func(*opReport)) {
		o := r.Load.Ops[name]
		f(&o)
		r.Load.Ops[name] = o
	}
	for name, breakIt := range map[string]func(*runReport){
		"slow":   func(r *runReport) { op(r, opGet, func(o *opReport) { o.P95 = 50.1 }) },
		"error":  func(r *runReport) { op(r, opCreate, func(o *opReport) { o.Errors = 1 }) },
		"lost":   func(r *runReport) { r.Reconcile.Lost = 1 },
		"memory": func(r *runReport) { r.Memory.PeakSum++ },
		"nodata": func(r *runReport) { r.Memory = rssStats{} },
		"noops":  func(r *runReport) { delete(r.Load.Ops, opSearch) },
		// Coverage: each of these makes the run invalid.
		"short interval":     func(r *runReport) { r.Load.Duration = 200 },
		"generator too slow": func(r *runReport) { r.Load.Duration = 400 },
		"fewer requests":     func(r *runReport) { r.Load.Sent = 5000 },
		"wrong mix": func(r *runReport) {
			op(r, opGet, func(o *opReport) { o.N = 3600 })
			op(r, opCreate, func(o *opReport) { o.N = 600 })
		},
		"throughput":       func(r *runReport) { r.Load.Throughput = 18 },
		"one sample":       func(r *runReport) { r.Memory.Samples = 1 },
		"missing tenth":    func(r *runReport) { r.Memory.Samples, r.Memory.Failed = 324, 36 },
		"unknown plan":     func(r *runReport) { r.Load.Planned = 0 },
		"unknown period":   func(r *runReport) { r.Memory.IntervalMS = 0 },
		"no CPU samples":   func(r *runReport) { r.CPU, r.CPULines = nil, 0 },
		"no database CPU":  func(r *runReport) { delete(r.CPU, "postgres") },
		"no worker CPU":    func(r *runReport) { delete(r.CPU, "worker") },
		"no sampler CPU":   func(r *runReport) { delete(r.CPU, "memory_sampler") },
		"few CPU samples":  func(r *runReport) { c := r.CPU["api"]; c.Samples = 71; r.CPU["api"] = c },
		"CPU hole":         func(r *runReport) { c := r.CPU["stack"]; c.MaxGap = 16; r.CPU["stack"] = c },
		"CPU ends early":   func(r *runReport) { c := r.CPU["api"]; c.Span = 300; r.CPU["api"] = c },
		"damaged lines":    func(r *runReport) { r.CPUBadLines = 6 },
		"no generator CPU": func(r *runReport) { r.Load.GeneratorCPU = nil },
	} {
		run := goodRun()
		breakIt(&run)
		if evaluate(run, false).Pass {
			t.Errorf("%s: must fail", name)
		}
	}
}

// The confirmed IDs have to be all successful inserts, the warm up included: a
// truncated file of IDs says nothing about the rest.
func TestIncompleteReconciliationIsInvalid(t *testing.T) {
	for name, breakIt := range map[string]func(*runReport){
		"one ID of 1440":         func(r *runReport) { r.Reconcile = reconciliation{Confirmed: 1, InDB: 1440, Unconfirmed: 1439} },
		"warm up IDs missing":    func(r *runReport) { r.Reconcile = reconciliation{Confirmed: 1200, InDB: 1440, Unconfirmed: 240} },
		"warm up count missing":  func(r *runReport) { r.Load.WarmupCreated = 0 },
		"more IDs than inserts":  func(r *runReport) { r.Reconcile = reconciliation{Confirmed: 1441, InDB: 1441} },
		"unexplained extra rows": func(r *runReport) { r.Reconcile.InDB, r.Reconcile.Unconfirmed = 1441, 1 },
	} {
		run := goodRun()
		breakIt(&run)
		if got := evaluate(run, false); got.Pass || len(got.Invalid) == 0 {
			t.Errorf("%s: must be an invalid measurement: %v", name, got.Invalid)
		}
	}
	// A request that failed without an answer may still have been stored.
	run := goodRun()
	run.Load.WarmupFailedCreates, run.Load.WarmupCreated = 1, 239
	run.Reconcile = reconciliation{Confirmed: 1439, InDB: 1440, Unconfirmed: 1}
	if got := evaluate(run, false); len(got.Invalid) != 0 {
		t.Errorf("an explained row must not invalidate the run: %v", got.Invalid)
	}
}

// What cmdLoad writes is what the check above reads.
func TestAggregateCountsWarmupCreates(t *testing.T) {
	rep := loadReport{}
	rep.addWarmup(aggregate([]sample{{op: opCreate}, {op: opCreate, err: "500"}, {op: opCreate, err: "transport", timeout: true}, {op: opGet}}, 20, time.Second))
	if rep.WarmupCreated != 1 || rep.WarmupFailedCreates != 2 || rep.Warmup != 1 {
		t.Errorf("%+v", rep)
	}
}

// a13Seen is what the fake reports after a run with the given totals.
func a13Seen(w1, w2, r1, r2 int) fakeState {
	var st fakeState
	st.Procs[0] = procState{Writes: a13Count(a13Paths, w1), Reloads: a13Count(a13Domains, r1)}
	st.Procs[1] = procState{Writes: a13Count(a13Paths, w2), Reloads: a13Count(a13Domains, r2)}
	return st
}

func TestJudgeA13(t *testing.T) {
	sc := a13Scenarios["reloaded"]
	before, after := map[string]string{"a": "1"}, map[string]string{"a": "2"}
	good := a13Seen(1, 0, 1, 0)
	if err := judgeA13(sc, good, after, before, after, "verified"); err != nil {
		t.Fatal(err)
	}
	judge := func(st fakeState, files map[string]string, state string) error {
		return judgeA13(sc, st, files, before, after, state)
	}
	unknown := good
	unknown.Unknown = []string{"GET /api/x"}
	for name, got := range map[string]error{
		// The finding: the second applier activates the configuration again.
		"loaded twice": judge(a13Seen(1, 0, 1, 1), after, "verified"),
		"second write": judge(a13Seen(1, 1, 1, 0), after, "verified"),
		"no reload":    judge(a13Seen(1, 0, 0, 0), after, "verified"),
		"content":      judge(good, before, "verified"),
		"state":        judge(good, after, "failed"),
		"unknown call": judge(unknown, after, "verified"),
	} {
		if got == nil {
			t.Errorf("%s: must fail", name)
		}
	}
	lapsed := a13Scenarios["lapsed"]
	if err := judgeA13(lapsed, a13Seen(0, 0, 0, 0), before, before, after, "awaiting_approval"); err != nil {
		t.Fatal(err)
	}
	if err := judgeA13(lapsed, a13Seen(1, 0, 1, 0), after, before, after, "verified"); err == nil {
		t.Error("a write after the approval lapsed must fail")
	}
}

func TestA13Position(t *testing.T) {
	before, after := map[string]string{"a": "1"}, map[string]string{"a": "2"}
	sc := a13Scenarios["confirmed"]
	st := a13Seen(1, 0, 1, 0)
	st.Outcome, st.Configs = "applied", 1
	if err := a13Position(sc, st, after, before, after); err != nil {
		t.Fatal(err)
	}
	st.Outcome = "rolled_back"
	if err := a13Position(sc, st, after, before, after); err == nil {
		t.Error("a held failure is not a point after a successful confirmation")
	}
}

// Killed between the two reloads: the automations are loaded by the first
// applier, only the scripts are left for the second.
func TestA13Between(t *testing.T) {
	before, after := map[string]string{"a": "1"}, map[string]string{"a": "2"}
	sc := a13Scenarios["between"]
	st := a13Seen(1, 0, 0, 0)
	st.Procs[0].Reloads = map[string]int{"automation": 1}
	if err := a13Position(sc, st, after, before, after); err != nil {
		t.Fatal(err)
	}
	st.Procs[1].Reloads = map[string]int{"script": 1}
	if err := judgeA13(sc, st, after, before, after, "verified"); err != nil {
		t.Fatal(err)
	}
	st.Procs[1].Reloads["automation"] = 1
	if judgeA13(sc, st, after, before, after, "verified") == nil {
		t.Error("loading the automations again must fail")
	}
}

// A held reload is neither counted nor carried out.
func TestFakeHAHoldsReload(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("inotify")
	}
	f, err := newFakeHA(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(f.routes())
	defer srv.Close()
	fake := fakeClient{srv.URL}
	if _, err := fake.do(t.Context(), "POST", "/control/reset?hold=reload:2", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := fake.do(t.Context(), "POST", "/api/services/automation/reload", ""); err != nil {
		t.Fatal(err)
	}
	done := make(chan error)
	go func() {
		_, err := fake.do(t.Context(), "POST", "/api/services/script/reload", "")
		done <- err
	}()
	var st fakeState
	for end := time.Now().Add(5 * time.Second); !st.Held && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if st, err = fake.state(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if !st.Held {
		t.Fatalf("the reload was not held: %+v", st)
	}
	if _, err := fake.do(t.Context(), "POST", "/control/release", ""); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Fatal("a held reload must not succeed")
	}
	if st, err = fake.state(t.Context()); err != nil || !maps.Equal(st.Procs[0].Reloads, map[string]int{"automation": 1}) {
		t.Fatalf("%+v %v", st.Procs[0].Reloads, err)
	}
}

// A held result never reaches the Hub, everything else does.
func TestFakeHAHoldsResult(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("inotify")
	}
	var delivered []string
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		delivered = append(delivered, r.URL.Path+" "+string(raw))
	}))
	defer hub.Close()
	f, err := newFakeHA(t.TempDir(), hub.URL)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(f.routes())
	defer srv.Close()
	fake := fakeClient{srv.URL}
	if _, err := fake.do(t.Context(), "POST", "/control/reset?hold=result:2", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := fake.do(t.Context(), "POST", "/v1/work/a/result", `{"outcome":"proposal"}`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error)
	go func() {
		_, err := fake.do(t.Context(), "POST", "/v1/work/a/result", `{"outcome":"applied"}`)
		done <- err
	}()
	var st fakeState
	for end := time.Now().Add(5 * time.Second); !st.Held && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if st, err = fake.state(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if !st.Held || st.Outcome != "applied" {
		t.Fatalf("%+v", st)
	}
	if _, err := fake.do(t.Context(), "POST", "/control/release", ""); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil || len(delivered) != 1 {
		t.Fatalf("err %v, delivered %v", err, delivered)
	}
}

// The applier's own Home Assistant verifier has to accept the double after a
// reload and refuse it before one, otherwise A13 would prove nothing about it.
func TestFakeHAAgainstVerifier(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("inotify")
	}
	dir := t.TempDir()
	before := map[string]string{
		"automations.yaml": "- id: a1\n  alias: Stare\n  triggers: []\n  actions:\n    - action: light.turn_on\n      target:\n        entity_id: light.demo_chodba\n",
		"scripts.yaml":     "s1:\n  alias: Stary\n  sequence:\n    - action: light.turn_off\n      target:\n        entity_id: light.demo_obyvak\n",
	}
	for name, content := range before {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f, err := newFakeHA(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(f.routes())
	defer srv.Close()
	v, err := worker.NewHAVerifier(srv.URL, "fake")
	if err != nil {
		t.Fatal(err)
	}
	after, err := a13Change(before, "nove")
	if err != nil {
		t.Fatal(err)
	}
	var changes []domain.FileChange
	for _, p := range a13Paths {
		b, a := before[p], after[p]
		changes = append(changes, domain.FileChange{Path: p, Before: &b, After: &a})
		if err := os.WriteFile(filepath.Join(dir, p), []byte(a), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := v.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := v.Confirm(t.Context(), changes); err != nil {
		t.Fatalf("after a reload: %v", err)
	}
	if _, err := (fakeClient{srv.URL}).do(t.Context(), "PUT", "/control/file?path=scripts.yaml", before["scripts.yaml"]); err != nil {
		t.Fatal(err)
	}
	if err := v.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := v.Confirm(t.Context(), changes); err == nil {
		t.Fatal("a configuration that is not loaded must not be confirmed")
	}
	if st, err := (fakeClient{srv.URL}).state(t.Context()); err != nil || len(st.Unknown) > 0 {
		t.Fatalf("unknown calls %v, %v", st.Unknown, err)
	}
}

// The applier asks for the running state in its pre-checks as well. The point
// "after the reload, before the confirmation" is the first such question once
// something was loaded, never one of the pre-checks.
func TestFakeHAHoldsConfirmation(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("inotify")
	}
	f, err := newFakeHA(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(f.routes())
	defer srv.Close()
	fake := fakeClient{srv.URL}
	if _, err := fake.do(t.Context(), "POST", "/control/reset?hold=config:1", ""); err != nil {
		t.Fatal(err)
	}
	v, err := worker.NewHAVerifier(srv.URL, "fake")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for range 2 {
		if err := v.Check(ctx); err != nil {
			t.Fatalf("a pre-check was held: %v", err)
		}
	}
	if st, err := fake.state(ctx); err != nil || st.Configs != 0 {
		t.Fatalf("pre-checks counted as a confirmation: %+v, %v", st, err)
	}
	if err := v.ReloadDomains(ctx, a13Domains); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- v.Confirm(ctx, nil) }()
	var st fakeState
	for !st.Held && ctx.Err() == nil {
		if st, err = fake.state(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !st.Held || st.Configs != 1 || st.Checks != 2 {
		t.Fatalf("%+v", st)
	}
	if _, err := fake.do(t.Context(), "POST", "/control/release", ""); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// The double has to count every write, also one of identical content, and hold
// exactly the chosen request.
func TestFakeHA(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("inotify")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.yaml"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := newFakeHA(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(f.routes())
	defer srv.Close()
	fake := fakeClient{srv.URL}
	for range 2 {
		tmp := filepath.Join(dir, ".hubtmp-1")
		if err := errors.Join(os.WriteFile(tmp, []byte("x"), 0o644), os.Rename(tmp, filepath.Join(dir, "a.yaml"))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := fake.do(t.Context(), "POST", "/control/reset?hold=check:2", ""); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.yaml"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 2 {
			_, _ = fake.do(t.Context(), "POST", "/api/config/core/check_config", "")
		}
	}()
	var st fakeState
	for end := time.Now().Add(5 * time.Second); !st.Held && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if st, err = fake.state(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if !st.Held || st.Checks != 2 || st.Procs[0].Writes["a.yaml"] != 1 {
		t.Fatalf("%+v", st)
	}
	select {
	case <-done:
		t.Fatal("the second check was not held")
	case <-time.After(100 * time.Millisecond):
	}
	if _, err := fake.do(t.Context(), "POST", "/control/release", ""); err != nil {
		t.Fatal(err)
	}
	<-done
}

// A form submitted on a rewritten origin must keep the public origin, or the
// second step of a login would bypass the rewrite.
func TestRewriteKeepsPublicOrigin(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.Host) }))
	defer srv.Close()
	from, _ := url.Parse("https://public.example.test")
	to, _ := url.Parse(srv.URL)
	b, err := newBrowser(from.String(), rewrite{from: from, to: to, next: http.DefaultTransport})
	if err != nil {
		t.Fatal(err)
	}
	p, err := b.get(t.Context(), "/x")
	if err != nil {
		t.Fatal(err)
	}
	if p.Body != from.Host || p.URL.String() != "https://public.example.test/x" {
		t.Fatalf("host %q, page URL %s", p.Body, p.URL)
	}
}

// live.sh tells the human and the applier wait apart by the notes the Hub
// writes; if their wording changes, the times would silently merge.
func TestLiveTimingNotes(t *testing.T) {
	hub, err1 := os.ReadFile("../../internal/tasks/service.go")
	live, err2 := os.ReadFile("../../scripts/live.sh")
	if err := errors.Join(err1, err2); err != nil {
		t.Fatal(err)
	}
	for _, note := range []string{"pracovní uzel odevzdal výsledek", "schváleno, čeká na nasazení", "Claude Code spuštěn", "Claude Code skončil"} {
		if !bytes.Contains(hub, []byte(`"`+note+`"`)) || !bytes.Contains(live, []byte("'"+note+"'")) {
			t.Errorf("note %q differs between internal/tasks and scripts/live.sh", note)
		}
	}
}

func TestRefusedWantsTheExactCode(t *testing.T) {
	if err := refused(`{"error":{"code":"not_found"}}`, true, nil, "not_found"); err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"accepted":   refused(`{}`, false, nil, "not_found"),
		"other code": refused(`{"error":{"code":"internal"}}`, true, nil, "not_found"),
		"transport":  refused("", false, errors.New("reset"), "not_found"),
	} {
		if err == nil {
			t.Errorf("%s must not count as a refusal", name)
		}
	}
}

func TestChangedLines(t *testing.T) {
	of := func(after string) string {
		var tk task
		raw := `{"proposal":{"files":[{"path":"a.yaml","before":"x\ny","after":` + strconv.Quote(after) + `}]}}`
		if err := json.Unmarshal([]byte(raw), &tk); err != nil {
			t.Fatal(err)
		}
		return changedLines(tk)
	}
	if of("x\nz") == of("x\nw") || of("x\nz") != of("x\nz") {
		t.Fatal("a different change must give a different summary")
	}
}

func TestExpectNoWork(t *testing.T) {
	for status, body := range map[int]string{204: "", 200: `{}`, 403: `{"error":{"code":"unauthorized"}}`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
		if err := expectNoWork(t.Context(), &api{base: srv.URL}, "local"); err == nil {
			t.Errorf("status %d %s must fail", status, body)
		}
		srv.Close()
	}
}

// Only the two real refusals count: the tool is not offered to this caller, or
// it answers with the named code. A generic or transport error proves nothing.
func TestRefusedTool(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "t", Version: "1"}, nil)
	answer := func(code string) mcp.ToolHandler {
		return func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if code == "" {
				return &mcp.CallToolResult{}, nil
			}
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: `{"code":"` + code + `"}`}}}, nil
		}
	}
	for name, code := range map[string]string{"open": "", "denied": "forbidden", "broken": "internal"} {
		server.AddTool(&mcp.Tool{Name: name, InputSchema: map[string]any{"type": "object"}}, answer(code))
	}
	st, ct := mcp.NewInMemoryTransports()
	if _, err := server.Connect(t.Context(), st, nil); err != nil {
		t.Fatal(err)
	}
	s, err := mcp.NewClient(&mcp.Implementation{Name: "c", Version: "1"}, nil).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"denied", "not_registered"} {
		if err := refusedTool(t.Context(), s, name, nil); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, name := range []string{"open", "broken"} {
		if err := refusedTool(t.Context(), s, name, nil); err == nil {
			t.Errorf("%s must fail", name)
		}
	}
	s.Close()
	if err := refusedTool(t.Context(), s, "not_registered", nil); err == nil {
		t.Error("a closed connection is not a refusal")
	}
}

// Every private value the client creates has to reach the registry the A11 scan
// reads, whichever way it is sent.
func TestRegistry(t *testing.T) {
	file := filepath.Join(t.TempDir(), "registry.txt")
	t.Setenv("HUBTEST_REGISTRY", file)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := &api{base: srv.URL, token: "t"}
	if _, err := saveMemory(t.Context(), c, map[string]any{"space": "private", "text": "Soukromé: kontrolni-hodnota"}); err != nil {
		t.Fatal(err)
	}
	if err := attach(t.Context(), c, "m", "a.txt", []byte("Obsah soukromé přílohy\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.do(t.Context(), "POST", "/v1/tasks", map[string]any{"instruction": "Soukromé zadání úkolu", "type": "text.summarize"}); err != nil {
		t.Fatal(err)
	}
	registerPrivate(map[string]any{"text": "Zpráva poslaná přes MCP"})
	secretValue("tajne-heslo-123")
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Soukromé: kontrolni-hodnota", "Obsah soukromé přílohy", "Soukromé zadání úkolu",
		"Zpráva poslaná přes MCP", "tajne-heslo-123"} {
		if !bytes.Contains(raw, []byte(want+"\n")) {
			t.Errorf("%q is not registered", want)
		}
	}
	if bytes.Contains(raw, []byte("text.summarize")) {
		t.Error("only private values belong in the registry")
	}
	// A planted value from the registry is found.
	planted := filepath.Join(t.TempDir(), "log")
	if err := os.WriteFile(planted, []byte("x Obsah soukromé přílohy x"), 0o600); err != nil {
		t.Fatal(err)
	}
	needles, err := loadNeedles(file)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(planted)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if found, _, err := scanStream(f, needles); err != nil || !found {
		t.Fatal("the planted value was not found", err)
	}
}

// A service whose log never arrived is a failure, even if it is long gone.
func TestLogsMissing(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"familyhub-x.api.1.log", "familyhub-x.worker.2.log"} {
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	run := func(services ...string) string {
		cmd := exec.Command("/bin/bash", append([]string{"-c", `set -uo pipefail
eval "$(sed -n '/^logs_missing() {/,/^}/p' ../../scripts/hub.d/testenv.sh)"
logs_missing "$@"`, "bash", dir, "familyhub-x"}, services...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v", out, err)
		}
		return string(out)
	}
	if out := run("api", "worker"); out != "" {
		t.Errorf("complete set reported: %s", out)
	}
	if out := run("api", "public", "worker"); !strings.Contains(out, "public") {
		t.Errorf("missing service not reported: %q", out)
	}
}

// The JSON, the Markdown, the result lines and the exit status of a report all
// follow from one verdict: a broken parameter must show in every one of them.
func TestReportHasOneVerdict(t *testing.T) {
	stats := goodStats(120)
	render := func(runs int, break_ func(n int, r *runReport), flags ...string) (benchReport, string, string, int) {
		dir := t.TempDir()
		for n := 1; n <= runs; n++ {
			run := goodRun()
			break_(n, &run)
			d := filepath.Join(dir, "run-"+strconv.Itoa(n))
			if err := errors.Join(os.Mkdir(d, 0o700), writeJSONFile(filepath.Join(d, "load.json"), run.Load),
				writeJSONFile(filepath.Join(d, "reconcile.json"), run.Reconcile), writeJSONFile(filepath.Join(d, "rss.json"), run.Memory),
				os.WriteFile(filepath.Join(d, "stats.csv"), []byte(stats), 0o600)); err != nil {
				t.Fatal(err)
			}
		}
		meta := filepath.Join(dir, "meta.json")
		if err := os.WriteFile(meta, []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
		var lines bytes.Buffer
		r := &reporter{out: &lines}
		if err := cmdReport(r, append([]string{"-dir", dir, "-meta", meta, "-project", "p"}, flags...)); err != nil {
			r.failed++ // main reports it and exits non-zero
		}
		var rep benchReport
		if err := readJSON(filepath.Join(dir, "report.json"), &rep); err != nil {
			t.Fatal(err)
		}
		md, err := os.ReadFile(filepath.Join(dir, "report.md"))
		if err != nil {
			t.Fatal(err)
		}
		return rep, string(md), lines.String(), r.failed
	}
	rep, md, lines, failed := render(3, func(int, *runReport) {})
	if !rep.Pass || !rep.ValidForA16 || failed != 0 || strings.Contains(md, "NOT MET") || strings.Contains(lines, `"fail"`) ||
		!strings.Contains(lines, `"name":"a valid measurement of three runs met the targets","status":"pass"`) {
		t.Fatalf("good runs: pass %v valid %v failed %d\n%s", rep.Pass, rep.ValidForA16, failed, lines)
	}
	if !strings.Contains(md, "Load generator: CPU 9.0 s") || rep.Runs[0].Load.GeneratorCPU == nil {
		t.Error("the generator CPU is not reported")
	}
	one := func(change func(*runReport)) func(int, *runReport) {
		return func(n int, r *runReport) {
			if n == 2 {
				change(r)
			}
		}
	}
	for name, c := range map[string]struct {
		runs   int
		break_ func(int, *runReport)
		flags  []string
	}{
		"short warmup":  {3, one(func(r *runReport) { r.Load.Warmup = 10 }), nil},
		"short plan":    {3, one(func(r *runReport) { r.Load.Planned, r.Load.Duration = 30, 29.97 }), nil},
		"other rate":    {3, one(func(r *runReport) { r.Load.Rate = 10 }), nil},
		"sparse memory": {3, one(func(r *runReport) { r.Memory.IntervalMS, r.Memory.Samples = 360000, 1 }), nil},
		"five seconds":  {3, one(func(r *runReport) { r.Memory.IntervalMS, r.Memory.Samples = 5000, 72 }), nil},
		"two runs":      {2, func(int, *runReport) {}, []string{"-runs", "2"}},
		"missing run":   {2, func(int, *runReport) {}, nil},
		"shell failure": {3, func(int, *runReport) {}, []string{"-failed", "logy se nesebraly"}},
	} {
		rep, md, lines, failed := render(c.runs, c.break_, c.flags...)
		if rep.Pass || rep.ValidForA16 || rep.Comparability != "invalid" {
			t.Errorf("%s: JSON pass %v valid %v %s", name, rep.Pass, rep.ValidForA16, rep.Comparability)
		}
		if !strings.Contains(md, "Targets: NOT MET") {
			t.Errorf("%s: Markdown does not say so", name)
		}
		if !strings.Contains(lines, `"name":"a valid measurement of three runs met the targets","status":"fail"`) || failed == 0 {
			t.Errorf("%s: result lines or exit status pass: %s", name, lines)
		}
	}
	for name, broken := range map[string]string{
		"empty stats":      "",
		"damaged lines":    stats + strings.Repeat("7,p-api-1,--,-- / --,1001\n", 20),
		"missing database": without(stats, "postgres"),
		"missing worker":   without(stats, "worker"),
		"missing sampler":  without(stats, "rss"),
		"few samples":      goodStats(20),
	} {
		good := stats
		stats = broken
		rep, md, lines, failed := render(3, func(int, *runReport) {})
		stats = good
		if rep.Pass || rep.ValidForA16 || rep.Comparability != "invalid" || !strings.Contains(md, "Targets: NOT MET") ||
			failed == 0 || !strings.Contains(lines, `"name":"a valid measurement of three runs met the targets","status":"fail"`) {
			t.Errorf("%s: pass %v valid %v %s %s", name, rep.Pass, rep.ValidForA16, rep.Comparability, lines)
		}
	}
	// A shortened development run is not evidence, but is not a failure either.
	short := func(_ int, r *runReport) {
		r.Load.Warmup, r.Load.Planned, r.Load.Duration, r.Load.Sent, r.Load.Succeeded = 10, 30, 29.97, 600, 600
		r.Load.Ops = map[string]opReport{opGet: {latency: latency{N: 300}}, opSearch: {latency: latency{N: 180}}, opCreate: {latency: latency{N: 120}}}
		r.Memory.Samples = 40
		r.Load.WarmupCreated, r.Reconcile = 40, reconciliation{Confirmed: 160, InDB: 160}
	}
	rep, _, lines, failed = render(3, short, "-quick")
	if rep.ValidForA16 || failed != 0 || !strings.Contains(lines, `"status":"not_run"`) {
		t.Errorf("quick: valid %v failed %d %s", rep.ValidForA16, failed, lines)
	}
}

// The SQL of scripts/live.sh is run as it is against a made up task history.
func TestLivePhaseTimes(t *testing.T) {
	url := os.Getenv("HUB_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("HUB_TEST_DATABASE_URL")
	}
	query, err := exec.Command("/bin/bash", "-c",
		`eval "$(sed -n '/^phase_sql() {/,/^}/p' ../../scripts/live.sh)"; phase_sql t1`).Output()
	if err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	times := func(history string) map[string]string {
		tx, err := conn.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		if _, err := tx.Exec(t.Context(), `CREATE TEMP TABLE task_events(id bigserial, task_id text, from_state text, to_state text,
			note text, at timestamptz) ON COMMIT DROP`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(t.Context(), `INSERT INTO task_events(task_id,from_state,to_state,note,at)
			SELECT 't1', f, s, n, '2026-01-01'::timestamptz + make_interval(secs=>a) FROM (VALUES `+history+`) v(f,s,n,a)`); err != nil {
			t.Fatal(err)
		}
		rows, err := tx.Query(t.Context(), string(query))
		if err != nil {
			t.Fatal(err)
		}
		lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, l := range lines {
			name, secs, _ := strings.Cut(l, "|")
			out[name[2:]] = secs
		}
		return out
	}
	start := `('','queued','založeno',0),('queued','running','převzato pracovním uzlem',2),`
	cli := `('running','running','Claude Code spuštěn',12),('running','running','Claude Code skončil',52),`
	rest := `('running','validating','probíhá kontrola',53),('validating','validating','pracovní uzel odevzdal výsledek',55),
		('validating','awaiting_approval','návrh čeká na schválení',55.5),
		('awaiting_approval','awaiting_approval','schváleno, čeká na nasazení',655.5),
		('awaiting_approval','applying','nasazování zahájeno',660.5),('applying','applying','první zápis povolen',661),
		('applying','verified','nasazeno a ověřeno',667.5)`
	got := times(start + cli + rest)
	want := map[string]string{
		"waiting in the queue": "2.000", "preparing the copy": "10.000", "Claude Code run": "40.000", "checking the proposal": "3.000",
		"worker run in total": "53.000", "making the result available in the Hub": "0.500", "waiting for a person": "600.000",
		"waiting for the applier": "5.000", "apply and verification": "7.000",
	}
	if !maps.Equal(got, want) {
		t.Errorf("got %v", got)
	}
	// Without the two notes the run cannot be split, and nothing is guessed.
	got = times(start + rest)
	for _, name := range []string{"preparing the copy", "Claude Code run", "checking the proposal"} {
		if v, ok := got[name]; ok {
			t.Errorf("%s = %s without the notes", name, v)
		}
	}
	if got["worker run in total"] != "53.000" {
		t.Errorf("got %v", got)
	}
}

func TestHomeReadingProves(t *testing.T) {
	now := time.Now()
	good := homeReading{Alias: "baterie", Value: "54", MeasuredAt: now.Add(-time.Minute), FetchedAt: now}
	if err := good.check(now); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*homeReading){
		"stale":             func(r *homeReading) { r.Stale = true },
		"made up data":      func(r *homeReading) { r.Demo = true },
		"no value":          func(r *homeReading) { r.Value = "" },
		"unavailable":       func(r *homeReading) { r.Value = "unavailable" },
		"no time":           func(r *homeReading) { r.MeasuredAt = time.Time{} },
		"future":            func(r *homeReading) { r.MeasuredAt = now.Add(time.Hour) },
		"not read just now": func(r *homeReading) { r.FetchedAt = now.Add(-10 * time.Minute) },
		"a list only":       func(r *homeReading) { *r = homeReading{} },
	} {
		r := good
		change(&r)
		if r.check(now) == nil {
			t.Errorf("%s: must fail", name)
		}
	}
}

// The logs Compose does not list (A11): whatever was started has to have left
// one that can be processed.
func TestOutsideLogs(t *testing.T) {
	run := func(studio, fakeha string, files map[string]string) (string, string) {
		work := t.TempDir()
		if err := os.Mkdir(filepath.Join(work, "containers"), 0o700); err != nil {
			t.Fatal(err)
		}
		for name, body := range files {
			if err := os.WriteFile(filepath.Join(work, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command("/bin/bash", "-c", `set -uo pipefail
eval "$(sed -n '/^outside_logs() {/,/^}/p' ../../scripts/acceptance.sh)"
outside_logs`)
		cmd.Env = append(os.Environ(), "WORK="+work, "STUDIO_STARTED="+studio, "FAKEHA_STARTED="+fakeha)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v", out, err)
		}
		copied, _ := os.ReadFile(filepath.Join(work, "containers", "studio.log"))
		return string(out), string(copied)
	}
	if out, copied := run("1", "1", map[string]string{"studio.log": "started\n", "containers/fakeha.log": ""}); out != "" || copied != "started\n" {
		t.Errorf("complete: %q %q", out, copied)
	}
	if out, _ := run("0", "0", nil); out != "" {
		t.Errorf("nothing was started: %q", out)
	}
	for name, files := range map[string]map[string]string{"missing": nil, "empty": {"studio.log": ""}} {
		if out, _ := run("1", "0", files); !strings.Contains(out, "studio") {
			t.Errorf("%s Studio log is not reported: %q", name, out)
		}
	}
	// The fake says nothing when all is well, but its log has to be collected.
	if out, _ := run("0", "1", nil); !strings.Contains(out, "Home Assistant") {
		t.Errorf("missing fake log is not reported: %q", out)
	}
}
