package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Targets of A16.
var p95Targets = map[string]float64{opGet: 50, opSearch: 150, opCreate: 100}

const rssLimit = 256 << 20

// Search while typing is measured beside the mix; it does not decide A16.
const typingTarget = 100.0 // ms, p95

func typingMeets(o opReport) bool {
	return o.N > 0 && o.Errors+o.Timeouts == 0 && o.P95 <= typingTarget
}

type cpuStats struct {
	AvgPercent float64 `json:"avg_cpu_percent"` // 100 = one CPU
	MaxPercent float64 `json:"max_cpu_percent"`
	Samples    int     `json:"samples"`
	MaxGap     float64 `json:"max_gap_s"` // longest time between two samples
	Span       float64 `json:"span_s"`    // from the first sample to the last
}

type check struct {
	Name     string `json:"name"`
	Measured string `json:"measured"`
	Limit    string `json:"limit"`
	Pass     bool   `json:"pass"`
}

// Coverage a run needs to count as a measurement at all.
const (
	a16Duration   = 300.0 // seconds of measurement
	a16Rate       = 20.0  // requests per second
	a16Warmup     = 60.0  // seconds
	a16SampleMS   = 1000  // memory sample period
	a16Runs       = 3
	a16Verdict    = "a valid measurement of three runs met the targets"
	minThroughput = 0.95 // share of the target rate
	maxMissing    = 0.05 // share of memory samples
	maxStretch    = 1.10 // measured interval against the planned one

	// `docker stats` takes about 2 s and the sampler sleeps 1 s: RC9 has a
	// sample every 3.1 s (117 to 119 in a 360 s run). A sample every 5 s on
	// average, no hole over 15 s and both ends of the run leave room for a
	// loaded machine and still show a sampler that stalled or died.
	cpuSampleEvery = 5.0  // seconds
	cpuMaxGap      = 15.0 // seconds
	maxBadCPULines = 0.01 // share of lines
)

// cpuRequired are the groups A16 reports; the load generator, which may run
// outside Docker, measures itself.
var cpuRequired = []string{"api", "worker", "postgres", "stack", "memory_sampler"}

// opShare is the mix of the load generator.
var opShare = map[string]float64{opGet: 0.5, opSearch: 0.3, opCreate: 0.2}

// invalidity lists why a run proves nothing, whatever its latencies say. A
// quick development run is held to its own shorter plan, but never counts.
func invalidity(run runReport, quick bool) []string {
	l, m := run.Load, run.Memory
	var out []string
	add := func(format string, args ...any) { out = append(out, fmt.Sprintf(format, args...)) }
	if l.Planned <= 0 || l.Rate <= 0 {
		return []string{"the run does not state the planned length and rate"}
	}
	if !quick {
		if l.Planned < a16Duration || l.Rate != a16Rate {
			add("plan %.0f s and %.0f rps instead of %.0f s and %.0f rps", l.Planned, l.Rate, a16Duration, a16Rate)
		}
		// The last warm up request leaves one interval before its planned end.
		if l.Warmup < a16Warmup-1/l.Rate-0.5 {
			add("warm-up %.1f s instead of %.0f s", l.Warmup, a16Warmup)
		}
		if m.IntervalMS != a16SampleMS {
			add("memory sample spacing %d ms instead of %d ms", m.IntervalMS, a16SampleMS)
		}
	}
	// The last request is sent one interval before the planned end.
	if l.Duration < l.Planned-1/l.Rate-0.5 || l.Duration > l.Planned*maxStretch {
		add("measured interval %.1f s instead of %.0f s", l.Duration, l.Planned)
	}
	planned := int(l.Rate * l.Planned)
	total := 0
	for _, op := range []string{opGet, opSearch, opCreate} {
		n := l.Ops[op].N
		total += n
		if want := opShare[op] * float64(planned); math.Abs(float64(n)-want) > 0.01*float64(planned) {
			add("%s: %d operations instead of %.0f", op, n, want)
		}
	}
	if l.Sent != planned || total != planned {
		add("%d operations sent and %d evaluated instead of %d", l.Sent, total, planned)
	}
	if l.Throughput < minThroughput*l.Rate {
		add("throughput %.2f rps is below %.0f %% of the target", l.Throughput, 100*minThroughput)
	}
	// Lost and duplicate tasks are judged on the confirmed IDs, so these have to
	// be all of them.
	created, failed := l.creates()
	created, failed = created+l.WarmupCreated, failed+l.WarmupFailedCreates
	if rec := run.Reconcile; rec.Confirmed != created {
		add("%d confirmed IDs do not match %d successful inserts including warm-up", rec.Confirmed, created)
	} else if rec.Unconfirmed > failed {
		add("the database holds %d unconfirmed tasks, but only %d inserts failed", rec.Unconfirmed, failed)
	}
	if g := l.GeneratorCPU; g == nil || g.Seconds <= 0 {
		add("load generator CPU is missing")
	}
	if run.CPULines == 0 {
		add("the CPU record is empty")
	} else if float64(run.CPUBadLines) > maxBadCPULines*float64(run.CPULines) {
		add("damaged CPU lines: %d of %d", run.CPUBadLines, run.CPULines)
	}
	whole := l.Warmup + l.Planned
	for _, g := range cpuRequired {
		switch c := run.CPU[g]; {
		case c.Samples == 0:
			add("CPU samples of group %s are missing", g)
		case float64(c.Samples) < whole/cpuSampleEvery:
			add("only %[2]d CPU samples of group %[1]s, at least %.0[3]f needed", g, c.Samples, math.Ceil(whole/cpuSampleEvery))
		case c.MaxGap > cpuMaxGap || c.Span < whole-cpuMaxGap:
			add("CPU of group %s does not cover the whole run (%.0f of %.0f s, longest gap %.0f s)", g, c.Span, whole, c.MaxGap)
		}
	}
	if m.IntervalMS <= 0 {
		return append(out, "the memory measurement does not state the sample spacing")
	}
	expected := (l.Warmup + l.Planned) * 1000 / float64(m.IntervalMS)
	if float64(m.Samples) < (1-maxMissing)*expected {
		add("%d memory samples of %.0f expected (%d failed)", m.Samples, expected, m.Failed)
	}
	return out
}

type runReport struct {
	Run       int                 `json:"run"`
	Load      loadReport          `json:"load"`
	Reconcile reconciliation      `json:"reconcile"`
	Memory    rssStats            `json:"memory"`
	CPU       map[string]cpuStats `json:"cpu"`
	// Lines of the CPU record and those of them that could not be read.
	CPULines    int      `json:"cpu_lines"`
	CPUBadLines int      `json:"cpu_bad_lines"`
	Checks      []check  `json:"checks"`
	Invalid     []string `json:"invalid_reasons,omitempty"`
	Pass        bool     `json:"pass"`
}

type benchReport struct {
	Generated     string         `json:"generated_at"`
	Quick         bool           `json:"quick"`
	ValidForA16   bool           `json:"valid_for_a16"`
	Comparability string         `json:"comparability"` // comparable | limited | invalid
	Reasons       []string       `json:"comparability_reasons"`
	Environment   map[string]any `json:"environment"`
	Runs          []runReport    `json:"runs"`
	Pass          bool           `json:"pass"`
}

// cpuGroups sums `docker stats` lines "sample,container,cpu%,memory,unix time"
// per group and sample. Containers of other projects are reported as external
// load. It also counts the lines and those that could not be read.
func cpuGroups(r io.Reader, project string) (out map[string]cpuStats, lines, bad int) {
	samples := map[string]map[string]float64{}
	at := map[string]float64{} // when a sample was taken
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		lines++
		f := strings.Split(sc.Text(), ",")
		if len(f) != 5 {
			bad++
			continue
		}
		v, err := strconv.ParseFloat(strings.TrimSuffix(f[2], "%"), 64)
		t, terr := strconv.ParseInt(f[4], 10, 64)
		if err != nil || terr != nil {
			bad++
			continue
		}
		at[f[0]] = float64(t)
		s := samples[f[0]]
		if s == nil {
			s = map[string]float64{}
			samples[f[0]] = s
		}
		name, ours := strings.CutPrefix(f[1], project+"-")
		switch {
		case !ours:
			s["external"] += v
		case strings.HasPrefix(name, "load"):
			s["load_generator"] += v
		case strings.HasPrefix(name, "rss"):
			s["memory_sampler"] += v
		default:
			service := name[:max(strings.LastIndex(name, "-"), 0)]
			if service == "api" || service == "worker" || service == "postgres" {
				s[service] += v
			}
			s["stack"] += v
		}
	}
	out = map[string]cpuStats{}
	sums := map[string]float64{}
	times := map[string][]float64{}
	for id, s := range samples {
		for g, v := range s {
			sums[g] += v
			c := out[g]
			c.MaxPercent = max(c.MaxPercent, v)
			out[g] = c
			times[g] = append(times[g], at[id])
		}
	}
	for g, sum := range sums {
		c := out[g]
		c.AvgPercent = sum / float64(len(samples))
		t := times[g]
		slices.Sort(t)
		c.Samples, c.Span = len(t), t[len(t)-1]-t[0]
		for i := 1; i < len(t); i++ {
			c.MaxGap = max(c.MaxGap, t[i]-t[i-1])
		}
		out[g] = c
	}
	return out, lines, bad
}

// evaluate applies the A16 targets to one run.
func evaluate(run runReport, quick bool) runReport {
	add := func(name, measured, limit string, pass bool) {
		run.Checks = append(run.Checks, check{name, measured, limit, pass})
	}
	errs, timeouts := 0, 0
	for _, op := range []string{opGet, opSearch, opCreate} {
		o := run.Load.Ops[op]
		add("p95 "+op, fmt.Sprintf("%.1f ms (n=%d)", o.P95, o.N), fmt.Sprintf("<= %.0f ms", p95Targets[op]), o.N > 0 && o.P95 <= p95Targets[op])
		errs, timeouts = errs+o.Errors, timeouts+o.Timeouts
	}
	add("unexpected errors", strconv.Itoa(errs), "0", errs == 0)
	add("timeouty", strconv.Itoa(timeouts), "0", timeouts == 0)
	rec := run.Reconcile
	add("lost tasks", strconv.Itoa(rec.Lost), "0", rec.Confirmed > 0 && rec.Lost == 0)
	add("duplicate tasks", strconv.Itoa(rec.Duplicates), "0", rec.Duplicates == 0)
	add("peak of summed RSS api+worker", fmt.Sprintf("%.1f MiB (%d samples)", float64(run.Memory.PeakSum)/(1<<20), run.Memory.Samples),
		"<= 256 MiB", run.Memory.Samples > 0 && run.Memory.PeakSum <= rssLimit)
	run.Invalid = invalidity(run, quick)
	valid := "complete"
	if len(run.Invalid) > 0 {
		valid = strings.Join(run.Invalid, "; ")
	}
	add("measurement coverage", valid, "interval, counts, ratio, throughput, memory and CPU samples, generator CPU", len(run.Invalid) == 0)
	run.Pass = !slices.ContainsFunc(run.Checks, func(c check) bool { return !c.Pass })
	return run
}

func readJSON(path string, v any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	return nil
}

func markdown(rep benchReport) string {
	var b strings.Builder
	verdict := map[bool]string{true: "met", false: "NOT MET"}
	fmt.Fprintf(&b, "# Benchmark %s\n\n", rep.Generated)
	if rep.Quick {
		b.WriteString("**Shortened development run (--quick): does not count as evidence for A16.**\n\n")
	}
	fmt.Fprintf(&b, "Comparability: %s. %s\n\nValid for A16: %t. Targets: %s.\n\n", rep.Comparability, strings.Join(rep.Reasons, "; "),
		rep.ValidForA16, verdict[rep.Pass])
	b.WriteString("## Environment\n\n")
	keys := make([]string, 0, len(rep.Environment))
	for k := range rep.Environment {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		v, _ := json.Marshal(rep.Environment[k])
		fmt.Fprintf(&b, "- %s: %s\n", k, v)
	}
	for _, run := range rep.Runs {
		fmt.Fprintf(&b, "\n## Run %d: %s\n\n| Operation | n | p50 ms | p95 ms | p99 ms | max ms | errors | timeouts |\n|---|---|---|---|---|---|---|---|\n",
			run.Run, verdict[run.Pass])
		for _, op := range []string{opGet, opSearch, opCreate} {
			o := run.Load.Ops[op]
			fmt.Fprintf(&b, "| %s | %d | %.1f | %.1f | %.1f | %.1f | %d | %d |\n", op, o.N, o.P50, o.P95, o.P99, o.Max, o.Errors, o.Timeouts)
		}
		if o := run.Load.Typing; o != nil {
			fmt.Fprintf(&b, "\nSearch while typing (extra, outside the A16 targets): n %d, p50 %.1f ms, p95 %.1f ms, max %.1f ms, errors %d; limit p95 <= %.0f ms: %s.\n",
				o.N, o.P50, o.P95, o.Max, o.Errors+o.Timeouts, typingTarget, verdict[typingMeets(*o)])
		}
		fmt.Fprintf(&b, "\nThroughput %.2f rps (load target %.0f rps), sent %d, successful %d.\n\n| Check | Measured | Limit | Result |\n|---|---|---|---|\n",
			run.Load.Throughput, run.Load.Rate, run.Load.Sent, run.Load.Succeeded)
		for _, c := range run.Checks {
			fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", c.Name, c.Measured, c.Limit, verdict[c.Pass])
		}
		if g := run.Load.GeneratorCPU; g != nil {
			fmt.Fprintf(&b, "\nLoad generator: CPU %.1f s during the measurement, average %.1f %% (getrusage of its process).\n", g.Seconds, g.AvgPercent)
		} else {
			b.WriteString("\nLoad generator: CPU not measured.\n")
		}
		b.WriteString("\n| Group | CPU average % | CPU max % | samples |\n|---|---|---|---|\n")
		groups := make([]string, 0, len(run.CPU))
		for g := range run.CPU {
			groups = append(groups, g)
		}
		slices.Sort(groups)
		for _, g := range groups {
			fmt.Fprintf(&b, "| %s | %.1f | %.1f | %d |\n", g, run.CPU[g].AvgPercent, run.CPU[g].MaxPercent, run.CPU[g].Samples)
		}
		fmt.Fprintf(&b, "\nRSS peak: api %.1f MiB, worker %.1f MiB; VmHWM: api %.1f MiB, worker %.1f MiB.\n",
			float64(run.Memory.Peak["api"])/(1<<20), float64(run.Memory.Peak["worker"])/(1<<20),
			float64(run.Memory.VmHWM["api"])/(1<<20), float64(run.Memory.VmHWM["worker"])/(1<<20))
	}
	return b.String()
}

// cmdReport joins the files of the runs (DIR/run-N) with the description of the
// environment into report.json and report.md.
func cmdReport(r *reporter, args []string) error {
	fl := flag.NewFlagSet("report", flag.ContinueOnError)
	dir := fl.String("dir", "", "directory with the results")
	meta := fl.String("meta", "", "description of the environment (JSON)")
	project := fl.String("project", "", "Compose project name")
	runs := fl.Int("runs", a16Runs, "number of runs")
	quick := fl.Bool("quick", false, "shortened run")
	var failures []string // what went wrong around the measurement
	fl.Func("failed", "failure found outside the measurement (can be repeated)", func(v string) error {
		failures = append(failures, v)
		return nil
	})
	if err := fl.Parse(args); err != nil {
		return err
	}
	rep := benchReport{Generated: time.Now().Format(time.RFC3339), Quick: *quick, Comparability: "comparable", Pass: true}
	var m struct {
		Environment map[string]any `json:"environment"`
		Limited     []string       `json:"limited"`
	}
	if err := readJSON(*meta, &m); err != nil {
		return err
	}
	rep.Environment, rep.Reasons = m.Environment, m.Limited
	if len(rep.Reasons) > 0 {
		rep.Comparability = "limited"
	}
	var missing []error
	invalid := false
	for n := 1; n <= *runs; n++ {
		d := filepath.Join(*dir, fmt.Sprintf("run-%d", n))
		run := runReport{Run: n}
		err := errors.Join(readJSON(filepath.Join(d, "load.json"), &run.Load), readJSON(filepath.Join(d, "reconcile.json"), &run.Reconcile),
			readJSON(filepath.Join(d, "rss.json"), &run.Memory))
		if f, ferr := os.Open(filepath.Join(d, "stats.csv")); ferr == nil {
			run.CPU, run.CPULines, run.CPUBadLines = cpuGroups(f, *project)
			f.Close()
		} else {
			err = errors.Join(err, ferr)
		}
		if err != nil {
			missing = append(missing, fmt.Errorf("run %d: %w", n, err))
			continue
		}
		run = evaluate(run, *quick)
		if len(run.Invalid) > 0 {
			invalid = true
			rep.Reasons = append(rep.Reasons, fmt.Sprintf("run %d is invalid: %s", n, strings.Join(run.Invalid, "; ")))
		}
		rep.Pass = rep.Pass && run.Pass
		rep.Runs = append(rep.Runs, run)
	}
	if len(missing) > 0 {
		rep.Pass, rep.Comparability = false, "invalid"
		rep.Reasons = append(rep.Reasons, "some runs did not finish")
	}
	if *quick {
		rep.Comparability = "invalid"
		rep.Reasons = append(rep.Reasons, "shortened run --quick")
	}
	if !*quick && *runs != a16Runs {
		failures = append(failures, fmt.Sprintf("%d runs instead of %d", *runs, a16Runs))
	}
	if len(failures) > 0 {
		rep.Pass = false
		rep.Reasons = append(rep.Reasons, failures...)
	}
	if invalid || len(failures) > 0 {
		rep.Comparability = "invalid"
	}
	rep.ValidForA16 = !*quick && !invalid && len(rep.Runs) == a16Runs && len(missing) == 0 && len(failures) == 0
	raw, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(*dir, "report.json"), raw, 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(*dir, "report.md"), []byte(markdown(rep)), 0o644); err != nil {
		return err
	}
	emitResults(r, rep, *runs)
	return errors.Join(missing...)
}

// emitResults writes the result lines; like the files, they say nothing the
// report does not.
func emitResults(r *reporter, rep benchReport, runs int) {
	done := map[int]runReport{}
	for _, run := range rep.Runs {
		done[run.Run] = run
	}
	for n := 1; n <= runs; n++ {
		r.check("A16", fmt.Sprintf("performance and memory targets, run %d", n), func() (string, error) {
			run, ok := done[n]
			if !ok {
				return "", errors.New("the run did not finish")
			}
			var failed []string
			for _, c := range run.Checks {
				if !c.Pass {
					failed = append(failed, c.Name+" "+c.Measured)
				}
			}
			if len(failed) > 0 {
				return "", errors.New(strings.Join(failed, "; "))
			}
			return "", nil
		})
	}
	for _, run := range rep.Runs {
		if o := run.Load.Typing; o != nil {
			r.check("A16", fmt.Sprintf("search while typing alongside the load, p95 within 100 ms, run %d", run.Run), func() (string, error) {
				detail := fmt.Sprintf("p95 %.1f ms (n=%d, chyby %d)", o.P95, o.N, o.Errors+o.Timeouts)
				if !typingMeets(*o) {
					return "", errors.New(detail)
				}
				return detail, nil
			})
		}
	}
	switch {
	case rep.Quick && rep.Pass:
		r.emit(Result{ID: "A16", Name: a16Verdict, Status: "not_run", Detail: "a shortened --quick run does not count as evidence"})
	case rep.Pass && rep.ValidForA16:
		r.emit(Result{ID: "A16", Name: a16Verdict, Status: "pass"})
	default:
		r.emit(Result{ID: "A16", Name: a16Verdict, Status: "fail", Detail: strings.Join(rep.Reasons, "; ")})
	}
}
