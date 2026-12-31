package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// A13 with two real appliers over one target. The shell starts and kills them;
// these steps prepare the proposal, watch the fake Home Assistant and judge the
// effects of the whole task. Each scenario stops the first applier at a
// different point:
//
//	before     held at the pre-check, nothing written yet
//	partial    held after writing; one file is then put back, which is what a
//	           crash between the two writes leaves behind
//	written    held at the check after writing, before the reload
//	between    held at the reload of scripts, automations already loaded
//	reloaded   held at the first call of the confirmation, after the reload
//	confirmed  held delivering the result, after a successful confirmation
//	revoked    like before, and the approver loses the role while it is dead
//	lapsed     the approver loses the role while the first applier prepares;
//	           it is not killed and must write nothing
type a13Scenario struct {
	hold    string
	state   string // final task state
	files   string // "after" or "before"
	writes  [2]int // of each file, by the first and the second applier
	reloads int    // of each domain over the whole task
}

var (
	a13Paths   = []string{"automations.yaml", "scripts.yaml"}
	a13Domains = []string{"automation", "script"}
)

func a13Count(keys []string, n int) map[string]int {
	out := map[string]int{}
	if n > 0 {
		for _, k := range keys {
			out[k] = n
		}
	}
	return out
}

var a13Scenarios = map[string]a13Scenario{
	"before":    {hold: "check:1", state: "verified", files: "after", writes: [2]int{0, 1}, reloads: 1},
	"partial":   {hold: "check:2", state: "failed", files: "before", writes: [2]int{1, 1}, reloads: 1},
	"written":   {hold: "check:2", state: "verified", files: "after", writes: [2]int{1, 0}, reloads: 1},
	"between":   {hold: "reload:2", state: "verified", files: "after", writes: [2]int{1, 0}, reloads: 1},
	"reloaded":  {hold: "config:1", state: "verified", files: "after", writes: [2]int{1, 0}, reloads: 1},
	"confirmed": {hold: "result:1", state: "verified", files: "after", writes: [2]int{1, 0}, reloads: 1},
	"revoked":   {hold: "check:1", state: "awaiting_approval", files: "before"},
	"lapsed":    {hold: "check:1", state: "awaiting_approval", files: "before"},
}

type a13State struct {
	TaskID string            `json:"task_id"`
	Before map[string]string `json:"before"`
	After  map[string]string `json:"after"`
}

type fakeClient struct{ base string }

func (f fakeClient) do(ctx context.Context, method, path, body string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, f.base+path, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, errors.New("the fake Home Assistant does not answer")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err == nil && resp.StatusCode != 200 {
		err = fmt.Errorf("fake Home Assistant %s: status %d", pathOnly(path), resp.StatusCode)
	}
	return raw, err
}

func (f fakeClient) state(ctx context.Context) (st fakeState, err error) {
	raw, err := f.do(ctx, "GET", "/control/state", "")
	if err != nil {
		return st, err
	}
	return st, json.Unmarshal(raw, &st)
}

func (f fakeClient) files(ctx context.Context) (map[string]string, error) {
	out := map[string]string{}
	for _, p := range a13Paths {
		raw, err := f.do(ctx, "GET", "/control/file?path="+url.QueryEscape(p), "")
		if err != nil {
			return nil, err
		}
		out[p] = string(raw)
	}
	return out, nil
}

// a13Change renames one automation and one script: a harmless change of two
// files that passes the policy.
func a13Change(files map[string]string, stamp string) (map[string]string, error) {
	out := map[string]string{}
	for p, content := range files {
		at := strings.Index(content, "alias: ")
		if at < 0 {
			return nil, fmt.Errorf("there is no alias in %s", p)
		}
		end := at + strings.IndexByte(content[at:]+"\n", '\n')
		out[p] = content[:at] + "alias: Zkouska " + stamp + content[end:]
	}
	return out, nil
}

// a13Position checks that the held applier really is where the scenario claims.
func a13Position(sc a13Scenario, st fakeState, files, before, after map[string]string) error {
	want, writes := after, 1
	reloads := map[string]int{}
	kind, _, _ := strings.Cut(sc.hold, ":")
	switch {
	case sc.hold == "check:1":
		want, writes = before, 0
	case kind == "reload":
		reloads = a13Count(a13Domains[:1], 1) // the automations only
	case kind == "config" || kind == "result":
		reloads = a13Count(a13Domains, 1)
	}
	got := st.Procs[0]
	if !maps.Equal(files, want) || !maps.Equal(got.Writes, a13Count(a13Paths, writes)) || !maps.Equal(got.Reloads, reloads) {
		return fmt.Errorf("the first applier is not where the scenario expects it (writes %v, reloads %v)", got.Writes, got.Reloads)
	}
	if kind == "result" && (st.Outcome != "applied" || st.Configs == 0) {
		return fmt.Errorf("the held result %q does not follow a successful confirmation", st.Outcome)
	}
	return nil
}

// a13Effects says what both appliers did, for the result line.
func a13Effects(st fakeState, taskState string) string {
	total := map[string]int{}
	for _, p := range st.Procs {
		for d, n := range p.Reloads {
			total[d] += n
		}
	}
	return fmt.Sprintf("state %s; writes by applier 1 %v, by applier 2 %v; reloads 1 %v, 2 %v, total %v",
		taskState, st.Procs[0].Writes, st.Procs[1].Writes, st.Procs[0].Reloads, st.Procs[1].Reloads, total)
}

// judgeA13 compares what both appliers did over the whole task with what the
// scenario allows.
func judgeA13(sc a13Scenario, st fakeState, files, before, after map[string]string, taskState string) error {
	var problems []string
	want := after
	if sc.files == "before" {
		want = before
	}
	if taskState != sc.state {
		problems = append(problems, "expected state "+sc.state)
	}
	if !maps.Equal(files, want) {
		problems = append(problems, "the target files do not hold the "+map[string]string{"after": "approved content", "before": "original content"}[sc.files])
	}
	total := map[string]int{}
	for i, p := range st.Procs {
		if w := a13Count(a13Paths, sc.writes[i]); !maps.Equal(p.Writes, w) {
			problems = append(problems, fmt.Sprintf("applier %d should have written %v", i+1, w))
		}
		for d, n := range p.Reloads {
			total[d] += n
		}
	}
	if w := a13Count(a13Domains, sc.reloads); !maps.Equal(total, w) {
		problems = append(problems, fmt.Sprintf("expected reloads for the whole task: %v", w))
	}
	if len(st.Unknown) > 0 {
		problems = append(problems, "unknown Home Assistant calls: "+strings.Join(st.Unknown, ", "))
	}
	if len(problems) > 0 {
		return errors.New(a13Effects(st, taskState) + " — " + strings.Join(problems, "; "))
	}
	return nil
}

var a13Names = map[string]string{
	"before":    "killed before writing: over the whole task every file is written once and every domain reloaded once",
	"partial":   "killed while writing (one file written, the other restored by the test): the second applier restores the original content and reloads it once",
	"written":   "killed after writing, before reloading: the second applier writes nothing and every domain is reloaded once over the whole task",
	"between":   "killed between reloading automations and scripts: every domain is reloaded exactly once over the whole task",
	"reloaded":  "killed after reloading, before confirming: the second applier neither writes nor reloads again",
	"confirmed": "killed after confirming, before returning the result: the second applier neither writes nor reloads again",
	"revoked":   "killed before writing and the approver's role removed: the second applier writes nothing",
	"lapsed":    "the approval lapses while the apply is being prepared: no write and no reload",
}

func cmdA13(r *reporter, args []string) error {
	var fakeURL, stateFile, scenario, step, approver *string
	env, err := commonFlags("a13", args, func(f *flag.FlagSet) {
		fakeURL = f.String("fake", "", "control address of the fake Home Assistant")
		stateFile = f.String("state", "", "state file")
		scenario = f.String("scenario", "", "before, partial, written, between, reloaded, confirmed, revoked or lapsed")
		step = f.String("step", "", "arm, held, release, killed or verify")
		approver = f.String("approver", "adam", "account that approves")
	})
	if err != nil {
		return err
	}
	sc, ok := a13Scenarios[*scenario]
	if !ok {
		return fmt.Errorf("unknown scenario %q", *scenario)
	}
	fake := fakeClient{strings.TrimRight(*fakeURL, "/")}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	adam, err := env.client("adam")
	if err != nil {
		return err
	}
	var st a13State
	if *step != "arm" {
		if err := readState(*stateFile, &st); err != nil {
			return fmt.Errorf("the scenario state is missing: %w", err)
		}
	}
	name := a13Names[*scenario]
	run := func(fn func() (string, error)) {
		if *step == "verify" {
			r.check("A13", name, fn)
			return
		}
		// Preparation steps report only when they fail.
		if _, err := fn(); err != nil {
			r.emit(Result{ID: "A13", Name: name, Status: "fail", Detail: *step + ": " + err.Error()})
		}
	}
	run(func() (string, error) {
		switch *step {
		case "arm":
			return "", a13Arm(ctx, env, adam, fake, sc, *stateFile, *approver)
		case "held":
			for end := time.Now().Add(90 * time.Second); ; time.Sleep(time.Second) {
				seen, err := fake.state(ctx)
				if err != nil {
					return "", err
				}
				if seen.Held {
					break
				}
				if time.Now().After(end) {
					return "", errors.New("the applier did not stop at the expected point")
				}
			}
			// The first applier must really be where the scenario claims.
			seen, err := fake.state(ctx)
			if err != nil {
				return "", err
			}
			files, err := fake.files(ctx)
			if err != nil {
				return "", err
			}
			return "", a13Position(sc, seen, files, st.Before, st.After)
		case "release": // the held applier goes on
			_, err := fake.do(ctx, "POST", "/control/release", "")
			return "", err
		case "killed": // the first applier is dead
			if _, err := fake.do(ctx, "POST", "/control/release", ""); err != nil {
				return "", err
			}
			if *scenario == "partial" {
				if _, err := fake.do(ctx, "PUT", "/control/file?path=scripts.yaml", st.Before["scripts.yaml"]); err != nil {
					return "", err
				}
			}
			_, err := fake.do(ctx, "POST", "/control/next", "")
			return "", err
		case "verify":
			want := []string{sc.state}
			for _, s := range []string{"verified", "failed", "rollback_required", "cancelled", "expired"} {
				if s != sc.state {
					want = append(want, s)
				}
			}
			t, err := waitTask(ctx, adam, st.TaskID, 3*time.Minute, want...)
			if err != nil {
				return "", err
			}
			time.Sleep(3 * time.Second) // a stray extra write would show up now
			seen, err := fake.state(ctx)
			if err != nil {
				return "", err
			}
			files, err := fake.files(ctx)
			if err != nil {
				return "", err
			}
			if *scenario == "partial" && (t.Result == nil || !t.Result.RolledBack) {
				return "", errors.New("the result does not report that the original state was restored")
			}
			if err := judgeA13(sc, seen, files, st.Before, st.After, t.State); err != nil {
				return "", err
			}
			return a13Effects(seen, t.State), nil
		}
		return "", fmt.Errorf("unknown step %q", *step)
	})
	return nil
}

// a13Arm creates the task, delivers a two file proposal as a worker and has it
// approved, with the fake armed to hold the first applier.
func a13Arm(ctx context.Context, env *Env, adam *api, fake fakeClient, sc a13Scenario, stateFile, approver string) error {
	if _, err := fake.do(ctx, "POST", "/control/reset?hold="+url.QueryEscape(sc.hold), ""); err != nil {
		return err
	}
	before, err := fake.files(ctx)
	if err != nil {
		return err
	}
	after, err := a13Change(before, strings.ToLower(randomURL(6)))
	if err != nil {
		return err
	}
	worker, err := env.node("w1")
	if err != nil {
		return err
	}
	t, _, err := createTask(ctx, adam, map[string]any{"type": "ha.propose_change", "space": "home",
		"instruction": "Zkouška dvou applierů", "idempotency_key": "a13-" + randomURL(9)})
	if err != nil {
		return err
	}
	var files []any
	for _, p := range a13Paths {
		files = append(files, map[string]any{"path": p, "before": before[p], "after": after[p]})
	}
	for {
		a, _, err := waitClaim(ctx, worker, 30*time.Second)
		if err != nil {
			return err
		}
		body := map[string]any{"outcome": "failed", "error_code": "hubtest_drain"}
		if a.TaskID == t.ID {
			body = map[string]any{"outcome": "proposal", "summary": "Testovací návrh",
				"validation": map[string]any{"ok": true, "checks": []any{}}, "files": files}
		}
		resp, err := deliver(ctx, worker, a, body)
		if err != nil || resp.Status >= 300 {
			return fmt.Errorf("submitting the proposal: status %d %s", resp.Status, resp.errorCode())
		}
		if a.TaskID == t.ID {
			break
		}
	}
	if _, err := waitTask(ctx, adam, t.ID, 10*time.Second, "awaiting_approval"); err != nil {
		return err
	}
	web, err := webSession(ctx, env.BaseURL, env.Accounts[approver])
	if err != nil {
		return err
	}
	p, form, err := web.approvalForm(ctx, t.ID)
	if err != nil {
		return err
	}
	if res, err := web.decide(ctx, p, form, "approve"); err != nil || res.Status != 200 {
		return errors.New("approval failed")
	}
	return writeJSONFile(stateFile, a13State{TaskID: t.ID, Before: before, After: after})
}
