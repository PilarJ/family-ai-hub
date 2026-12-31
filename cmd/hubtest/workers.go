package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

type assignment struct {
	TaskID    string `json:"task_id"`
	LeaseID   string `json:"lease_id"`
	Operation string `json:"operation"`
	Attempt   int    `json:"attempt"`
	Plan      *struct {
		Reconcile bool `json:"reconcile"`
	} `json:"plan"`
}

// claim returns nil when the queue has nothing for this node.
func claim(ctx context.Context, c *api) (*assignment, error) {
	resp, err := c.call(ctx, "POST", "/v1/work/claim", map[string]any{"version": "hubtest", "engine": c.engine}, nil, 200, 204)
	if err != nil || resp.Status == 204 {
		return nil, err
	}
	var a assignment
	return &a, json.Unmarshal(resp.Body, &a)
}

func (e *Env) node(name string) (*api, error) {
	t := e.Nodes[name]
	if t == "" {
		return nil, skipf("the node token %q is missing", name)
	}
	engine := "local"
	if name == "cloud" { // the only node the acceptance script registers as cloud
		engine = "cloud"
	}
	return &api{base: e.BaseURL, token: t, engine: engine}, nil
}

// expectNoWork requires a claim to be refused as forbidden, not merely to find
// nothing: the node is told apart from a node with an empty queue.
func expectNoWork(ctx context.Context, c *api, engine string) error {
	lying := *c
	lying.engine = engine
	resp, err := lying.do(ctx, "POST", "/v1/work/claim", map[string]any{"version": "hubtest", "engine": engine})
	if err != nil {
		return err
	}
	if resp.Status != 403 || resp.errorCode() != "forbidden" {
		return fmt.Errorf("node reporting engine %q: status %d %s, expected 403 forbidden", engine, resp.Status, resp.errorCode())
	}
	return nil
}

func deliver(ctx context.Context, c *api, a *assignment, body map[string]any) (response, error) {
	body["lease_id"] = a.LeaseID
	return c.do(ctx, "POST", "/v1/work/"+a.TaskID+"/result", body)
}

// race lets two nodes claim at the same moment.
func race(ctx context.Context, a, b *api) (winner, loser *api, got *assignment, err error) {
	var wg sync.WaitGroup
	var res [2]*assignment
	var errs [2]error
	start := make(chan struct{})
	for i, c := range []*api{a, b} {
		wg.Go(func() {
			<-start
			res[i], errs[i] = claim(ctx, c)
		})
	}
	close(start)
	wg.Wait()
	if err := errors.Join(errs[0], errs[1]); err != nil {
		return nil, nil, nil, err
	}
	switch {
	case res[0] != nil && res[1] == nil:
		return a, b, res[0], nil
	case res[1] != nil && res[0] == nil:
		return b, a, res[1], nil
	}
	return nil, nil, nil, fmt.Errorf("%d workers got the task, expected exactly one", btoi(res[0] != nil)+btoi(res[1] != nil))
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// waitClaim polls until the node is given something.
func waitClaim(ctx context.Context, c *api, limit time.Duration) (*assignment, time.Duration, error) {
	start := time.Now()
	for {
		a, err := claim(ctx, c)
		if err != nil || a != nil {
			return a, time.Since(start), err
		}
		if time.Since(start) > limit {
			return nil, limit, errors.New("the task did not move to the second worker even after the lease expired")
		}
		time.Sleep(2 * time.Second)
	}
}

func expectLost(ctx context.Context, c *api, a *assignment, body map[string]any) error {
	resp, err := deliver(ctx, c, a, body)
	if err != nil {
		return err
	}
	if resp.Status != 409 || resp.errorCode() != "lease_lost" {
		return fmt.Errorf("late result: status %d %s, expected 409 lease_lost", resp.Status, resp.errorCode())
	}
	return nil
}

// cmdRace implements A13 with raw worker clients. The demo worker and applier
// must be stopped.
func cmdRace(r *reporter, args []string) error {
	env, err := commonFlags("race", args, nil)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	adam, err := env.client("adam")
	if err != nil {
		return err
	}
	var nodes [4]*api
	for i, n := range []string{"w1", "w2", "ap1", "ap2"} {
		if nodes[i], err = env.node(n); err != nil {
			return err
		}
	}
	proposal := func() map[string]any {
		return map[string]any{"outcome": "proposal", "summary": "Testovací návrh",
			"validation": map[string]any{"ok": true, "checks": []any{}},
			"files":      []any{map[string]any{"path": "automations.yaml", "before": "a: 1\n", "after": "a: 2\n"}}}
	}
	var taskID string
	var winner, loser *api
	var held *assignment
	if !r.check("A13", "two workers compete for one task, exactly one gets it", func() (string, error) {
		// Drain anything an earlier scenario left claimable.
		for {
			a, err := claim(ctx, nodes[0])
			if err != nil {
				return "", err
			}
			if a == nil {
				break
			}
			if _, err := deliver(ctx, nodes[0], a, map[string]any{"outcome": "failed", "error_code": "hubtest_drain"}); err != nil {
				return "", err
			}
		}
		t, _, err := createTask(ctx, adam, map[string]any{"type": "ha.propose_change", "space": "home",
			"instruction": "Závod pracovníků", "idempotency_key": "a13-" + randomURL(9)})
		if err != nil {
			return "", err
		}
		taskID = t.ID
		if winner, loser, held, err = race(ctx, nodes[0], nodes[1]); err != nil {
			return "", err
		}
		if held.TaskID != taskID {
			return "", errors.New("a task other than the one just created was assigned")
		}
		return "", nil
	}) {
		return nil
	}
	var second *assignment
	if !r.check("A13", "after the first one fails the second takes over, a late result changes nothing", func() (string, error) {
		// The winner never sends a heartbeat again.
		a, waited, err := waitClaim(ctx, loser, 100*time.Second)
		if err != nil {
			return "", err
		}
		if a.TaskID != taskID || a.LeaseID == held.LeaseID || a.Attempt != 2 {
			return "", fmt.Errorf("takeover: attempt %d, same lease %t", a.Attempt, a.LeaseID == held.LeaseID)
		}
		if waited < 30*time.Second {
			return "", fmt.Errorf("the second worker got the task after only %s, the lease was still running", waited.Round(time.Second))
		}
		second = a
		if err := expectLost(ctx, winner, held, proposal()); err != nil {
			return "", err
		}
		resp, err := winner.do(ctx, "POST", "/v1/work/"+taskID+"/heartbeat", map[string]any{"lease_id": held.LeaseID})
		if err != nil || resp.Status != 409 {
			return "", fmt.Errorf("heartbeat of the old lease: status %d", resp.Status)
		}
		t, err := getTask(ctx, adam, taskID)
		if err != nil {
			return "", err
		}
		if t.State != "running" || t.Proposal != nil {
			return "", fmt.Errorf("the late result changed the task: %s", t.State)
		}
		return fmt.Sprintf("taken over after %s", waited.Round(time.Second)), nil
	}) {
		return nil
	}
	r.check("A13", "an approved proposal is applied by only one applier, an interrupted apply only after verification, a late or repeated result is not counted twice", func() (string, error) {
		resp, err := deliver(ctx, loser, second, proposal())
		if err != nil || resp.Status >= 300 {
			return "", fmt.Errorf("submitting the proposal: status %d %s", resp.Status, resp.errorCode())
		}
		if _, err := waitTask(ctx, adam, taskID, 10*time.Second, "awaiting_approval"); err != nil {
			return "", err
		}
		web, err := webSession(ctx, env.BaseURL, env.Accounts["adam"])
		if err != nil {
			return "", err
		}
		p, f, err := web.approvalForm(ctx, taskID)
		if err != nil {
			return "", err
		}
		if res, err := web.decide(ctx, p, f, "approve"); err != nil || res.Status != 200 {
			return "", errors.New("approval failed")
		}
		w, l, first, err := race(ctx, nodes[2], nodes[3])
		if err != nil {
			return "", err
		}
		if first.TaskID != taskID || first.Operation != "apply" || first.Plan == nil || first.Plan.Reconcile {
			return "", errors.New("the first applier did not get a clean apply")
		}
		// It dies during deployment; the next one must be told to reconcile.
		again, _, err := waitClaim(ctx, l, 100*time.Second)
		if err != nil {
			return "", err
		}
		if again.TaskID != taskID || again.Plan == nil || !again.Plan.Reconcile {
			return "", errors.New("the taken-over apply has no reconcile flag")
		}
		applied := func() map[string]any { return map[string]any{"outcome": "applied", "summary": "Nasazeno"} }
		if err := expectLost(ctx, w, first, applied()); err != nil {
			return "", err
		}
		for range 2 { // a repeated identical delivery is accepted, without effect
			resp, err := deliver(ctx, l, again, applied())
			if err != nil || resp.Status >= 300 {
				return "", fmt.Errorf("apply result: status %d %s", resp.Status, resp.errorCode())
			}
		}
		if err := expectLost(ctx, l, again, map[string]any{"outcome": "rolled_back"}); err != nil {
			return "", err
		}
		for _, n := range []*api{w, l} {
			if a, err := claim(ctx, n); err != nil || a != nil {
				return "", errors.New("after completion the task can be claimed for apply again")
			}
		}
		var events struct {
			Items []struct {
				To string `json:"to"`
			} `json:"items"`
		}
		if _, err := adam.call(ctx, "GET", "/v1/tasks/"+taskID+"/events", nil, &events); err != nil {
			return "", err
		}
		count := map[string]int{}
		for _, e := range events.Items {
			count[e.To]++
		}
		t, err := getTask(ctx, adam, taskID)
		if err != nil {
			return "", err
		}
		if t.State != "verified" {
			return "", fmt.Errorf("final state %s", t.State)
		}
		if count["applying"] < 1 || count["verified"] != 1 {
			return "", fmt.Errorf("history: applying %d times, verified %d times", count["applying"], count["verified"])
		}
		return "final state verified", nil
	})
	return nil
}

// cmdOffline implements A09. No worker of the installation may be running.
func cmdOffline(r *reporter, args []string) error {
	env, err := commonFlags("offline", args, nil)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	adam, err := env.client("adam")
	if err != nil {
		return err
	}
	r.check("A09", "family memory works with no node available", func() (string, error) {
		m, err := saveMemory(ctx, adam, map[string]any{"space": "family", "text": "Poznámka při vypnutém Studiu"})
		if err != nil {
			return "", err
		}
		s, err := mcpConnect(ctx, env.BaseURL, env.Accounts["eva"].PAT, nil)
		if err != nil {
			return "", errors.New("MCP did not connect")
		}
		defer s.Close()
		raw, isErr, err := toolCall(ctx, s, "memory_search", map[string]any{"query": "vypnutém Studiu"})
		if err != nil || isErr || !strings.Contains(raw, m.ID) {
			return "", errors.New("the second account did not find the note")
		}
		return "", nil
	})
	var taskID string
	var held *assignment
	cloud, errC := env.node("cloud")
	r.check("A09", "a cloud node without consent gets nothing", func() (string, error) {
		if errC != nil {
			return "", errC
		}
		t, _, err := createTask(ctx, adam, map[string]any{"type": "text.summarize", "space": "family",
			"instruction": "Shrň rodinné plány pro souhlas", "idempotency_key": "a09-" + randomURL(9)})
		if err != nil {
			return "", err
		}
		taskID = t.ID
		for range 5 {
			a, err := claim(ctx, cloud)
			if err != nil {
				return "", err
			}
			if a != nil {
				return "", errors.New("a cloud node got a task from a space without consent")
			}
			time.Sleep(time.Second)
		}
		// The explanation appears once the stopped local worker counts as offline.
		for end := time.Now().Add(2 * time.Minute); ; time.Sleep(2 * time.Second) {
			if t, err = getTask(ctx, adam, taskID); err != nil {
				return "", err
			}
			if t.State != "queued" || t.StateNote != "" || time.Now().After(end) {
				break
			}
		}
		if t.State != "queued" || t.StateNote == "" {
			return "", fmt.Errorf("the task should wait with an explanation, it is %s, note %q", t.State, t.StateNote)
		}
		return t.StateNote, nil
	})
	r.check("A09", "after the space administrator's consent the cloud node gets the task", func() (string, error) {
		if errC != nil || taskID == "" {
			return "", skipf("the previous step failed")
		}
		web, err := webSession(ctx, env.BaseURL, env.Accounts["adam"])
		if err != nil {
			return "", err
		}
		set := func(value string) error {
			p, f, err := web.openForm(ctx, "/privacy", "/privacy/consent", map[string]string{"space": "family", "consent": value})
			if err != nil {
				return err
			}
			res, err := web.submit(ctx, p, f, first(f.Buttons))
			if err == nil && res.Status != 200 {
				err = fmt.Errorf("changing consent: status %d", res.Status)
			}
			return err
		}
		if err := set("1"); err != nil {
			return "", err
		}
		defer set("0")
		// The consent is now given, so only the mismatch can stop these.
		for _, engine := range []string{"local", ""} {
			if err := expectNoWork(ctx, cloud, engine); err != nil {
				return "", err
			}
		}
		// Older waiting family tasks may be handed out first.
		for range 20 {
			held, _, err = waitClaim(ctx, cloud, 10*time.Second)
			if err != nil {
				return "", err
			}
			if _, err = deliver(ctx, cloud, held, map[string]any{"outcome": "completed", "summary": "hotovo"}); err != nil {
				return "", err
			}
			if held.TaskID == taskID {
				return "", nil
			}
		}
		return "", errors.New("after consent the node did not get the waiting task")
	})
	r.check("A09", "a node registered as local that actually processes in the cloud gets nothing", func() (string, error) {
		local, err := env.node("local")
		if err != nil {
			return "", err
		}
		t, _, err := createTask(ctx, adam, map[string]any{"type": "text.summarize", "space": "family",
			"instruction": "Shrň rodinné plány pro souhlas znovu", "idempotency_key": "a09n6-" + randomURL(9)})
		if err != nil {
			return "", err
		}
		for _, engine := range []string{"cloud", ""} {
			if err := expectNoWork(ctx, local, engine); err != nil {
				return "", err
			}
		}
		if got, err := getTask(ctx, adam, t.ID); err != nil || got.State != "queued" {
			return "", fmt.Errorf("the refused node changed the task: %s", got.State)
		}
		// Positive control: reporting what it is registered as, it is served.
		for range 20 {
			a, _, err := waitClaim(ctx, local, 10*time.Second)
			if err != nil {
				return "", err
			}
			if _, err := deliver(ctx, local, a, map[string]any{"outcome": "completed", "summary": "hotovo"}); err != nil {
				return "", err
			}
			if a.TaskID == t.ID {
				return "403 forbidden; with the right value it got the task", nil
			}
		}
		return "", errors.New("the node with the right value did not get the task, so the refusal proves nothing")
	})
	return nil
}
