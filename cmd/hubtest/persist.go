package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
)

type persistState struct {
	TaskID string         `json:"task_id"`
	Body   map[string]any `json:"body"`
	MemID  string         `json:"memory_id"`
}

// cmdPersist implements A06: persist -step create|after-restart|done.
func cmdPersist(r *reporter, args []string) error {
	var step, stateFile *string
	env, err := commonFlags("persist", args, func(f *flag.FlagSet) {
		step = f.String("step", "", "create, after-restart or done")
		stateFile = f.String("state", "", "scenario state file")
	})
	if err != nil {
		return err
	}
	adam, err := env.client("adam")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	var st persistState
	if *step != "create" {
		if err := readState(*stateFile, &st); err != nil {
			return err
		}
	}
	switch *step {
	case "create":
		r.check("A06", "ten concurrent identical requests create one task", func() (string, error) {
			st.Body = map[string]any{"type": "text.summarize", "space": "private", "instruction": "Shrň plán oprav na jaro",
				"idempotency_key": "a06-" + randomURL(9)}
			var mu sync.Mutex
			ids, codes := map[string]int{}, map[int]int{}
			err := parallel(ctx, 10, 10, func(ctx context.Context, _ int) error {
				t, resp, err := createTask(ctx, adam, st.Body)
				if err != nil {
					return err
				}
				mu.Lock()
				defer mu.Unlock()
				ids[t.ID]++
				codes[resp.Status]++
				st.TaskID = t.ID
				return nil
			})
			if err != nil {
				return "", err
			}
			if len(ids) != 1 || codes[202] != 1 || codes[200] != 9 {
				return "", fmt.Errorf("%d different IDs, statuses %v (expected one ID and one 202)", len(ids), codes)
			}
			s, err := mcpConnect(ctx, env.BaseURL, env.Accounts["adam"].PAT, nil)
			if err != nil {
				return "", errors.New("MCP did not connect")
			}
			defer s.Close()
			var viaMCP struct {
				ID      string `json:"id"`
				Created bool   `json:"created"`
			}
			if _, err := toolOK(ctx, s, "task_create", st.Body, &viaMCP); err != nil {
				return "", err
			}
			if viaMCP.ID != st.TaskID || viaMCP.Created {
				return "", errors.New("MCP with the same key created another task")
			}
			other := map[string]any{}
			for k, v := range st.Body {
				other[k] = v
			}
			other["instruction"] = "Jiný obsah pod stejným klíčem"
			resp, err := adam.do(ctx, "POST", "/v1/tasks", other)
			if err != nil {
				return "", err
			}
			if resp.Status != 409 || resp.errorCode() != "idempotency_conflict" {
				return "", fmt.Errorf("other content under the same key: status %d %s", resp.Status, resp.errorCode())
			}
			var page struct {
				Items []task `json:"items"`
			}
			if _, err := adam.call(ctx, "GET", "/v1/tasks?"+url.Values{"q": {"oprav jaro"}, "limit": {"50"}}.Encode(), nil, &page); err != nil {
				return "", err
			}
			if len(page.Items) != 1 {
				return "", fmt.Errorf("the list holds %d such tasks", len(page.Items))
			}
			m, err := saveMemory(ctx, adam, map[string]any{"space": "private", "text": "Stav před restartem " + randomURL(6)})
			st.MemID = m.ID
			if err != nil {
				return "", err
			}
			t, err := getTask(ctx, adam, st.TaskID)
			if err != nil || t.State != "queued" {
				return "", fmt.Errorf("without a worker the task must stay queued, it is %q", t.State)
			}
			return "", nil
		})
		return writeJSONFile(*stateFile, st)
	case "after-restart":
		r.check("A06", "after a restart of the services without a worker the task and the note remain and a repeat returns the same ID", func() (string, error) {
			t, err := getTask(ctx, adam, st.TaskID)
			if err != nil {
				return "", err
			}
			if t.State != "queued" {
				return "", fmt.Errorf("state %s, expected queued", t.State)
			}
			again, resp, err := createTask(ctx, adam, st.Body)
			if err != nil {
				return "", err
			}
			if again.ID != st.TaskID || resp.Status != 200 {
				return "", errors.New("the repeated request after the restart created another task")
			}
			_, err = adam.call(ctx, "GET", "/v1/memories/"+st.MemID, nil, nil)
			return "", err
		})
	case "done":
		r.check("A06", "the waiting task finishes after the worker returns", func() (string, error) {
			t, err := waitTask(ctx, adam, st.TaskID, 90*time.Second, "verified")
			if err == nil && !t.Demo {
				err = errors.New("the simulated result is not marked as demo")
			}
			return "", err
		})
	default:
		return fmt.Errorf("unknown step %q", *step)
	}
	return nil
}

type accountSnapshot struct {
	Me          map[string]any    `json:"me"`
	Memories    map[string]string `json:"memories"` // id -> version, text hash, voice, space
	Attachments map[string]string `json:"attachments"`
	Tasks       map[string]string `json:"tasks"`
}

type snapshot map[string]accountSnapshot

func hash(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:8])
}

func takeSnapshot(ctx context.Context, env *Env, roles []string) (snapshot, error) {
	out := snapshot{}
	for _, role := range roles {
		c, err := env.client(role)
		if err != nil {
			return nil, err
		}
		a := accountSnapshot{Memories: map[string]string{}, Attachments: map[string]string{}, Tasks: map[string]string{}}
		if _, err := c.call(ctx, "GET", "/v1/me", nil, &a.Me); err != nil {
			return nil, err
		}
		delete(a.Me, "connection_id")
		delete(a.Me, "version")
		if spaces, ok := a.Me["spaces"].([]any); ok {
			slices.SortFunc(spaces, func(x, y any) int { return strings.Compare(fmt.Sprint(x), fmt.Sprint(y)) })
		}
		list, err := allMemories(ctx, c, "")
		if err != nil {
			return nil, err
		}
		for _, m := range list {
			a.Memories[m.ID] = fmt.Sprintf("v%d %s %t %s %s", m.Version, m.Space, m.VoiceAllowed, m.Status, hash([]byte(m.Text)))
			var atts struct {
				Items []struct {
					ID     string `json:"id"`
					SHA256 string `json:"sha256"`
				} `json:"items"`
			}
			if _, err := c.call(ctx, "GET", "/v1/memories/"+m.ID+"/attachments", nil, &atts); err != nil {
				return nil, err
			}
			for _, at := range atts.Items {
				resp, err := c.call(ctx, "GET", "/v1/attachments/"+at.ID, nil, nil)
				if err != nil {
					return nil, err
				}
				sum := sha256.Sum256(resp.Body)
				if hex.EncodeToString(sum[:]) != at.SHA256 {
					return nil, fmt.Errorf("attachment %s: the content does not match the checksum", at.ID)
				}
				a.Attachments[at.ID] = m.ID + " " + at.SHA256
			}
		}
		if role == "adam" || role == "eva" {
			var page struct {
				Items []task `json:"items"`
			}
			if _, err := c.call(ctx, "GET", "/v1/tasks?limit=50", nil, &page); err != nil {
				return nil, err
			}
			for _, t := range page.Items {
				a.Tasks[t.ID] = t.State
			}
		}
		out[role] = a
	}
	return out, nil
}

func diffSnapshots(before, after snapshot) []string {
	var out []string
	for role, a := range before {
		b := after[role]
		if !reflect.DeepEqual(a.Me, b.Me) {
			out = append(out, role+": different identity or permissions")
		}
		for name, pair := range map[string][2]map[string]string{
			"notes": {a.Memories, b.Memories}, "attachments": {a.Attachments, b.Attachments}, "tasks": {a.Tasks, b.Tasks}} {
			x, y := pair[0], pair[1]
			changed := 0
			for k, v := range x {
				if y[k] != v {
					changed++
				}
			}
			if changed > 0 || len(x) != len(y) {
				out = append(out, fmt.Sprintf("%s: %s %d -> %d, changed %d", role, name, len(x), len(y), changed))
			}
		}
	}
	slices.Sort(out)
	return out
}

func cmdSnapshot(r *reporter, args []string) error {
	var outFile, compare, id, name *string
	env, err := commonFlags("snapshot", args, func(f *flag.FlagSet) {
		outFile = f.String("out", "", "where to save the snapshot")
		compare = f.String("compare", "", "snapshot to compare with")
		id = f.String("id", "A10", "ID testu")
		name = f.String("name", "data match", "popis")
	})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	roles := []string{"adam", "eva", "kid", "voice"}
	r.check(*id, *name, func() (string, error) {
		now, err := takeSnapshot(ctx, env, roles)
		if err != nil {
			return "", err
		}
		count := func() string {
			a := now["adam"]
			return fmt.Sprintf("adam: %d notes, %d attachments, %d tasks", len(a.Memories), len(a.Attachments), len(a.Tasks))
		}
		if *outFile != "" {
			return count(), writeJSONFile(*outFile, now)
		}
		var before snapshot
		if err := readState(*compare, &before); err != nil {
			return "", err
		}
		if len(before["adam"].Memories) == 0 || len(before["adam"].Attachments) == 0 {
			return "", errors.New("the reference snapshot is empty, comparing would prove nothing")
		}
		if d := diffSnapshots(before, now); len(d) > 0 {
			return "", errors.New(strings.Join(d, "; "))
		}
		return count(), nil
	})
	return nil
}

// cmdFixtures creates the data whose survival A01, A10 and A15 check.
func cmdFixtures(r *reporter, args []string) error {
	env, err := commonFlags("fixtures", args, nil)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	r.check("fixtures", "test notes, attachment and task", func() (string, error) {
		adam, err := env.client("adam")
		if err != nil {
			return "", err
		}
		eva, err := env.client("eva")
		if err != nil {
			return "", err
		}
		voiceNote, err := saveMemory(ctx, adam, map[string]any{"space": "family", "text": "Kontrolní hlasová poznámka o večeři"})
		if err != nil {
			return "", err
		}
		web, err := webSession(ctx, env.BaseURL, env.Accounts["adam"])
		if err != nil {
			return "", err
		}
		if err := allowVoice(ctx, web, voiceNote.ID); err != nil {
			return "", err
		}
		private, err := saveMemory(ctx, adam, map[string]any{"space": "private", "text": "Kontrolní soukromá poznámka se smlouvou"})
		if err != nil {
			return "", err
		}
		for _, m := range []map[string]any{
			{"space": "family", "text": "Kontrolní rodinná poznámka o výletu"},
			{"space": "parents", "text": "Kontrolní rodičovská poznámka"},
		} {
			if _, err := saveMemory(ctx, adam, m); err != nil {
				return "", err
			}
		}
		if _, err := saveMemory(ctx, eva, map[string]any{"space": "private", "text": "Kontrolní soukromá poznámka Evy"}); err != nil {
			return "", err
		}
		if err := attach(ctx, adam, private.ID, "smlouva.txt", []byte("Kontrolní příloha číslo 1\n")); err != nil {
			return "", err
		}
		t, _, err := createTask(ctx, adam, map[string]any{"type": "text.summarize", "space": "family",
			"instruction": "Kontrolní úkol: shrň víkend", "idempotency_key": "fixtures-" + randomURL(9)})
		if err != nil {
			return "", err
		}
		// Snapshots compare task states, so the worker has to be done with it.
		_, err = waitTask(ctx, adam, t.ID, 90*time.Second, "verified")
		return "", err
	})
	return nil
}
