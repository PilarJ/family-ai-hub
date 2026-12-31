package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

type approvalState struct {
	TaskID   string     `json:"task_id"`
	Action   string     `json:"action,omitempty"` // saved approval form, for stale submissions
	Values   url.Values `json:"values,omitempty"`
	Revision int        `json:"revision,omitempty"`
	Diff     string     `json:"diff,omitempty"` // changed lines of the approved proposal
}

// changedLines lists what a proposal removes and adds, independent of the
// untouched rest of the files.
func changedLines(t task) string {
	if t.Proposal == nil {
		return ""
	}
	var out []string
	for _, f := range t.Proposal.Files {
		count := map[string]int{}
		if f.Before != nil {
			for _, l := range strings.Split(*f.Before, "\n") {
				count[l]--
			}
		}
		if f.After != nil {
			for _, l := range strings.Split(*f.After, "\n") {
				count[l]++
			}
		}
		for l, n := range count {
			if n != 0 {
				out = append(out, fmt.Sprintf("%s %+d %s", f.Path, n, l))
			}
		}
	}
	slices.Sort(out)
	return strings.Join(out, "\n")
}

// approvalNote is what the task history records for every approval, in the same
// transaction as the approval record.
const approvalNote = "schváleno, čeká na nasazení"

// approvalsRecorded counts the approvals the task has had.
func approvalsRecorded(ctx context.Context, c *api, taskID string) (int, error) {
	var events struct {
		Items []struct {
			Note string `json:"note"`
		} `json:"items"`
	}
	if _, err := c.call(ctx, "GET", "/v1/tasks/"+taskID+"/events", nil, &events); err != nil {
		return 0, err
	}
	n := 0
	for _, e := range events.Items {
		if e.Note == approvalNote {
			n++
		}
	}
	return n, nil
}

var reAlert = regexp.MustCompile(`(?s)role="alert">(.*?)</`)

// staleSnapshot is everything a refused decision must leave as it was: the
// approvals recorded, the new proposal and what the page of the original one
// says about it.
func staleSnapshot(ctx context.Context, c *api, web *browser, st approvalState) (string, error) {
	t, err := getTask(ctx, c, st.TaskID)
	if err != nil {
		return "", err
	}
	if t.State != "awaiting_approval" || t.Proposal == nil || t.Proposal.Status != "open" {
		return "", fmt.Errorf("the task %s has no new open proposal", t.State)
	}
	n, err := approvalsRecorded(ctx, c, st.TaskID)
	if err != nil {
		return "", err
	}
	if n == 0 {
		return "", errors.New("the earlier approval is missing from the history too, so the record would prove nothing")
	}
	old, err := web.get(ctx, st.Action)
	if err != nil {
		return "", err
	}
	m := reAlert.FindStringSubmatch(old.Body)
	if old.Status != http.StatusConflict || m == nil {
		return "", fmt.Errorf("page of the original proposal: status %d, expected 409 with a reason", old.Status)
	}
	p := t.Proposal
	return fmt.Sprintf("approval %d; new proposal %s revision %d %s %s; original: %s",
		n, p.ID, p.Revision, p.Status, p.Fingerprint, text(m[1])), nil
}

// cmdApproval drives the steps of A07 and A08. The shell changes files, the
// database or roles between the steps and compares the target directory.
func cmdApproval(r *reporter, args []string) error {
	var step, stateFile, id, name, want, instruction, errorCode, note, approver *string
	var rolledBack, newDiff *bool
	var hold *time.Duration
	env, err := commonFlags("approval", args, func(f *flag.FlagSet) {
		step = f.String("step", "", "propose, decide, check or stale")
		stateFile = f.String("state", "", "state file")
		id = f.String("id", "A07", "ID testu")
		name = f.String("name", "", "popis")
		want = f.String("want", "", "expected state")
		errorCode = f.String("error-code", "", "expected error code")
		instruction = f.String("instruction", "Posuň začátek ohřevu vody", "assignment")
		note = f.String("note", "", "text that the state note must contain")
		rolledBack = f.Bool("rolled-back", false, "the result must report that the original state was restored")
		approver = f.String("approver", "adam", "account that decides")
		newDiff = f.Bool("new-diff", false, "the new proposal must change something other than the approved one")
		hold = f.Duration("hold", 0, "how long the state must hold")
	})
	if err != nil {
		return err
	}
	adam, err := env.client("adam")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	var st approvalState
	if *step != "propose" {
		if err := readState(*stateFile, &st); err != nil {
			return fmt.Errorf("the scenario state is missing (did the previous step fail?): %w", err)
		}
	}
	r.check(*id, *name, func() (string, error) {
		switch *step {
		case "propose":
			t, _, err := createTask(ctx, adam, map[string]any{"type": "ha.propose_change", "space": "home",
				"instruction": *instruction, "idempotency_key": "appr-" + randomURL(9)})
			if err != nil {
				return "", err
			}
			st.TaskID = t.ID
			if t, err = waitTask(ctx, adam, t.ID, 90*time.Second, *want, "failed"); err != nil {
				return "", err
			}
			if t.State != *want {
				return "", fmt.Errorf("state %s (%s), expected %s", t.State, t.ErrorCode, *want)
			}
			if *errorCode != "" && t.ErrorCode != *errorCode {
				return "", fmt.Errorf("error code %q, expected %q", t.ErrorCode, *errorCode)
			}
			if t.Proposal != nil {
				st.Revision = t.Proposal.Revision
			}
			return "task " + t.ID, writeJSONFile(*stateFile, st)
		case "decide":
			web, err := webSession(ctx, env.BaseURL, env.Accounts[*approver])
			if err != nil {
				return "", err
			}
			recorded, err := approvalsRecorded(ctx, adam, st.TaskID)
			if err != nil {
				return "", err
			}
			p, f, err := web.approvalForm(ctx, st.TaskID)
			if err != nil {
				return "", err
			}
			// Opening the page must not approve anything.
			if n, err := approvalsRecorded(ctx, adam, st.TaskID); err != nil || n != recorded {
				return "", errors.Join(err, fmt.Errorf("after opening the link there are %d approvals instead of %d", n, recorded))
			}
			t, err := getTask(ctx, adam, st.TaskID)
			if err != nil || t.State != "awaiting_approval" {
				return "", errors.New("merely opening the link changed the task state")
			}
			if st.Diff = changedLines(t); st.Diff == "" {
				return "", errors.New("the proposal does not say what it changes")
			}
			st.Action, st.Values = p.URL.Path, f.Values
			if err := writeJSONFile(*stateFile, st); err != nil {
				return "", err
			}
			res, err := web.decide(ctx, p, f, "approve")
			if err != nil {
				return "", err
			}
			if res.Status != 200 {
				return "", fmt.Errorf("approval ended with status %d", res.Status)
			}
			if n, err := approvalsRecorded(ctx, adam, st.TaskID); err != nil || n != recorded+1 {
				return "", errors.Join(err, fmt.Errorf("after approval there are %d records instead of %d", n, recorded+1))
			}
			return "", nil
		case "stale":
			// Submit the form the person saw earlier, with its old fingerprint.
			web, err := webSession(ctx, env.BaseURL, env.Accounts["adam"])
			if err != nil {
				return "", err
			}
			from, err := web.get(ctx, "/tasks/"+st.TaskID)
			if err != nil {
				return "", err
			}
			// The applier finds the changed base, then the worker proposes again.
			for end := time.Now().Add(90 * time.Second); ; time.Sleep(time.Second) {
				before, err := getTask(ctx, adam, st.TaskID)
				if err != nil {
					return "", err
				}
				if before.State == "awaiting_approval" && before.Proposal != nil && before.Proposal.Revision > st.Revision {
					if *newDiff && changedLines(before) == st.Diff {
						return "", errors.New("the new proposal changes the same as the approved one, so the new-diff test proves nothing")
					}
					break
				}
				if time.Now().After(end) {
					return "", fmt.Errorf("no new proposal after the base changed, state %s", before.State)
				}
			}
			recorded, err := staleSnapshot(ctx, adam, web, st)
			if err != nil {
				return "", err
			}
			old := form{Action: st.Action, Method: "POST", Values: st.Values, Buttons: []button{{"decision", "approve", ""}}}
			res, err := web.decide(ctx, from, old, "approve")
			if err != nil {
				return "", err
			}
			if res.Status != http.StatusConflict {
				return "", fmt.Errorf("old form: status %d, expected 409", res.Status)
			}
			time.Sleep(5 * time.Second)
			after, err := staleSnapshot(ctx, adam, web, st)
			if err != nil {
				return "", err
			}
			if after != recorded {
				return "", fmt.Errorf("the old approval changed something: before [%s], after [%s]", recorded, after)
			}
			return fmt.Sprintf("refused with status %d, nothing changed: %s", res.Status, after), nil
		case "check":
			t, err := waitTask(ctx, adam, st.TaskID, 2*time.Minute, *want)
			if err != nil {
				return "", err
			}
			// Why an approval lapsed is recorded in the task history.
			for end := time.Now().Add(90 * time.Second); *note != ""; time.Sleep(time.Second) {
				var events struct {
					Items []struct {
						Note string `json:"note"`
					} `json:"items"`
				}
				if _, err := adam.call(ctx, "GET", "/v1/tasks/"+st.TaskID+"/events", nil, &events); err != nil {
					return "", err
				}
				if slices.ContainsFunc(events.Items, func(e struct {
					Note string `json:"note"`
				}) bool {
					return strings.Contains(e.Note, *note)
				}) {
					break
				}
				if time.Now().After(end) {
					return "", fmt.Errorf("the task history does not mention %q", *note)
				}
			}
			for end := time.Now().Add(*hold); time.Now().Before(end); time.Sleep(time.Second) {
				if t, err = getTask(ctx, adam, st.TaskID); err != nil {
					return "", err
				}
				if t.State != *want {
					return "", fmt.Errorf("the state changed to %s", t.State)
				}
			}
			if *errorCode != "" && t.ErrorCode != *errorCode {
				return "", fmt.Errorf("error code %q, expected %q", t.ErrorCode, *errorCode)
			}
			if *rolledBack && (t.Result == nil || !t.Result.RolledBack) {
				return "", errors.New("the result does not report that the original state was restored")
			}
			if *want == "rollback_required" {
				// The state needing intervention must be visible everywhere.
				s, err := mcpConnect(ctx, env.BaseURL, env.Accounts["adam"].PAT, nil)
				if err != nil {
					return "", errors.New("MCP did not connect")
				}
				defer s.Close()
				raw, _, err := toolCall(ctx, s, "task_get", map[string]any{"id": st.TaskID})
				if err != nil || !contains(raw, "rollback_required") {
					return "", errors.New("MCP does not show the state rollback_required")
				}
				web, err := webSession(ctx, env.BaseURL, env.Accounts["adam"])
				if err != nil {
					return "", err
				}
				p, err := web.get(ctx, "/tasks/"+st.TaskID)
				if err != nil {
					return "", err
				}
				if _, ok := findForm(p, "/resolve", nil); !ok {
					return "", errors.New("the web administration does not offer to confirm a manual restore")
				}
			}
			return fmt.Sprintf("state %s %s", t.State, t.StateNote), nil
		}
		return "", fmt.Errorf("unknown step %q", *step)
	})
	return nil
}
