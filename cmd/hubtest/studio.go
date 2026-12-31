package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"slices"
	"strings"
	"time"
)

// cmdCode checks the Studio part of A14; the shell runs the Studio itself and
// verifies that the original repository stays untouched.
func cmdCode(r *reporter, args []string) error {
	var project, marker *string
	env, err := commonFlags("code", args, func(f *flag.FlagSet) {
		project = f.String("project", "", "assigned project")
		marker = f.String("marker", "", "text that must be in the diff")
	})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	adam, err := env.client("adam")
	if err != nil {
		return err
	}
	create := func(project string) (task, error) {
		t, _, err := createTask(ctx, adam, map[string]any{"type": "code.propose_change", "space": "private", "project": project,
			"instruction": "Přidej do README řádek o zálohách", "idempotency_key": "a14-" + randomURL(9)})
		return t, err
	}
	var id string
	r.check("A14", "a code task returns the diff and test result of the only assigned project", func() (string, error) {
		t, err := create(*project)
		if err != nil {
			return "", err
		}
		id = t.ID
		if t, err = waitTask(ctx, adam, id, 2*time.Minute, "verified", "failed"); err != nil {
			return "", err
		}
		if t.State != "verified" || t.Result == nil {
			return "", fmt.Errorf("state %s (%s)", t.State, t.ErrorCode)
		}
		if !strings.Contains(t.Result.Diff, *marker) {
			return "", errors.New("the diff does not contain the expected change")
		}
		if t.Result.Tests == nil || t.Result.Tests.ExitCode != 0 || !strings.Contains(t.Result.Tests.Output, "kontrola prošla") {
			return "", errors.New("the project test result is missing")
		}
		return "", nil
	})
	// refusal returns the error of a code task without its correlation ID.
	refusal := func(c *api, project string) (string, error) {
		resp, err := c.do(ctx, "POST", "/v1/tasks", map[string]any{"type": "code.propose_change", "space": "private",
			"project": project, "instruction": "Změna", "idempotency_key": "a14-" + randomURL(9)})
		if err != nil {
			return "", err
		}
		var e struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if resp.Status != 400 || json.Unmarshal(resp.Body, &e) != nil || e.Error.Code == "" {
			return "", fmt.Errorf("the project was not refused (status %d)", resp.Status)
		}
		return e.Error.Code + ": " + e.Error.Message, nil
	}
	r.check("A14", "a project other than the assigned one is not processed", func() (string, error) {
		_, err := refusal(adam, "cizi-projekt")
		return "", err
	})
	r.check("A14", "an adult without the assignment gets the same error as for an unknown project", func() (string, error) {
		eva, err := env.client("eva")
		if err != nil {
			return "", err
		}
		foreign, err := refusal(eva, *project)
		if err != nil {
			return "", err
		}
		unknown, err := refusal(eva, "neznamy-projekt")
		if err != nil {
			return "", err
		}
		if foreign != unknown {
			return "", errors.New("the answers differ")
		}
		return "", nil
	})
	r.check("A14", "the second family account does not see the code task", func() (string, error) {
		if id == "" {
			return "", skipf("no task was created")
		}
		eva, err := env.client("eva")
		if err != nil {
			return "", err
		}
		_, err = eva.call(ctx, "GET", "/v1/tasks/"+id, nil, nil, 404)
		return "", err
	})
	return nil
}

type currencyTotal struct {
	Currency string `json:"currency"`
	Count    int    `json:"count"`
	Total    string `json:"total"`
}

// cmdWork checks the company part of A14 against hand computed control totals.
func cmdWork(r *reporter, args []string) error {
	var workURL, expected *string
	env, err := commonFlags("work", args, func(f *flag.FlagSet) {
		workURL = f.String("work-url", "", "address of the company part")
		expected = f.String("expected", "", "control totals (config/work/expected.json)")
	})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	raw, err := readFile(*expected)
	if err != nil {
		return err
	}
	var control struct {
		Cases []struct {
			AsOf       string          `json:"as_of"`
			Currencies []currencyTotal `json:"currencies"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &control); err != nil {
		return err
	}
	owner := env.Accounts["work"]
	sorted := func(c []currencyTotal) []currencyTotal {
		c = slices.Clone(c)
		slices.SortFunc(c, func(a, b currencyTotal) int { return strings.Compare(a.Currency, b.Currency) })
		return c
	}
	r.check("A14", "the company overview in two currencies matches the control data (REST and MCP)", func() (string, error) {
		if owner.PAT == "" {
			return "", errors.New("the company token is missing")
		}
		work := &api{base: *workURL, token: owner.PAT}
		s, err := mcpConnect(ctx, *workURL, owner.PAT, nil)
		if err != nil {
			return "", errors.New("the company MCP did not connect")
		}
		defer s.Close()
		if len(control.Cases) == 0 {
			return "", errors.New("the control file is empty")
		}
		twoCurrencies := false
		for _, c := range control.Cases {
			var rest, viaMCP struct {
				Currencies []currencyTotal `json:"currencies"`
			}
			if _, err := work.call(ctx, "GET", "/v1/work-invoices/summary?as_of="+c.AsOf, nil, &rest); err != nil {
				return "", err
			}
			if _, err := toolOK(ctx, s, "work_invoice_summary", map[string]any{"as_of": c.AsOf}, &viaMCP); err != nil {
				return "", err
			}
			want := sorted(c.Currencies)
			if !slices.Equal(sorted(rest.Currencies), want) || !slices.Equal(sorted(viaMCP.Currencies), want) {
				return "", fmt.Errorf("totals as of %s do not match", c.AsOf)
			}
			twoCurrencies = twoCurrencies || len(want) == 2
		}
		if !twoCurrencies {
			return "", errors.New("the control data do not contain two currencies")
		}
		return fmt.Sprintf("%d control dates", len(control.Cases)), nil
	})
	r.check("A14", "a family account cannot reach the accounting data", func() (string, error) {
		for _, role := range []string{"adam", "eva"} {
			token := env.Accounts[role].PAT
			resp, err := (&api{base: *workURL, token: token}).do(ctx, "GET", "/v1/work-invoices/summary", nil)
			if err != nil {
				return "", err
			}
			if resp.Status != 401 {
				return "", fmt.Errorf("the company part accepted a family token: status %d", resp.Status)
			}
			family := &api{base: env.BaseURL, token: token}
			if resp, err = family.do(ctx, "GET", "/v1/work-invoices/summary", nil); err != nil {
				return "", err
			}
			if resp.Status != 404 || resp.errorCode() != "not_found" {
				return "", fmt.Errorf("family part on the accounting path: status %d %s, expected 404 not_found", resp.Status, resp.errorCode())
			}
			s, err := mcpConnect(ctx, env.BaseURL, token, nil)
			if err != nil {
				return "", errors.New("MCP did not connect")
			}
			names, err := toolNames(ctx, s)
			if err == nil && slices.Contains(names, "work_invoice_summary") {
				err = errors.New("a family account is offered an accounting tool")
			}
			if err == nil {
				err = refusedTool(ctx, s, "work_invoice_summary", nil)
			}
			s.Close()
			if err != nil {
				return "", err
			}
		}
		return "", nil
	})
	return nil
}
