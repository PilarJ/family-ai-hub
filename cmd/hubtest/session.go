package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// webSession logs an account into the management UI. The login form is rate
// limited per address, so a refused attempt is repeated after a pause.
func webSession(ctx context.Context, base string, a Account) (*browser, error) {
	for attempt := 0; ; attempt++ {
		b, err := newBrowser(base, nil)
		if err != nil {
			return nil, err
		}
		_, err = b.login(ctx, a)
		if err == nil {
			return b, nil
		}
		if attempt >= 4 || !strings.Contains(err.Error(), "429") {
			return nil, err
		}
		time.Sleep(8 * time.Second)
	}
}

// openForm loads a page and returns the form whose action ends with suffix and
// which holds all the given hidden values.
func (b *browser) openForm(ctx context.Context, path, suffix string, has map[string]string) (*page, form, error) {
	p, err := b.get(ctx, path)
	if err != nil {
		return nil, form{}, err
	}
	f, ok := findForm(p, suffix, has)
	if !ok {
		return p, form{}, fmt.Errorf("form %[2]s is missing on page %[1]s (status %[3]d)", p.URL.Path, suffix, p.Status)
	}
	return p, f, nil
}

func findForm(p *page, suffix string, has map[string]string) (form, bool) {
outer:
	for _, f := range parseForms(p.Body) {
		if f.Method != http.MethodPost || !strings.HasSuffix(f.Action, suffix) {
			continue
		}
		for k, v := range has {
			if f.Values.Get(k) != v {
				continue outer
			}
		}
		return f, true
	}
	return form{}, false
}

func pressed(f form, name, value string) *button {
	for i, b := range f.Buttons {
		if b.Name == name && b.Value == value {
			return &f.Buttons[i]
		}
	}
	return nil
}

var reApprovalLink = regexp.MustCompile(`href="(/approve/[^"]+)"`)

// approvalForm opens the approval page linked from the task detail.
func (b *browser) approvalForm(ctx context.Context, taskID string) (*page, form, error) {
	p, err := b.get(ctx, "/tasks/"+url.PathEscape(taskID))
	if err != nil {
		return nil, form{}, err
	}
	m := reApprovalLink.FindStringSubmatch(p.Body)
	if m == nil {
		return nil, form{}, fmt.Errorf("the task detail has no approval link (status %d)", p.Status)
	}
	return b.openForm(ctx, m[1], m[1], nil)
}

// decide submits the approval form as a person would.
func (b *browser) decide(ctx context.Context, from *page, f form, decision string) (*page, error) {
	btn := pressed(f, "decision", decision)
	if btn == nil {
		return nil, fmt.Errorf("button %q is missing on the approval page", decision)
	}
	f.Values.Set("reviewed", "1")
	p, err := b.submit(ctx, from, f, btn)
	if err != nil {
		return nil, err
	}
	return p, nil
}

type task struct {
	ID        string `json:"id"`
	State     string `json:"state"`
	StateNote string `json:"state_note"`
	ErrorCode string `json:"error_code"`
	Demo      bool   `json:"demo"`
	Result    *struct {
		Summary    string `json:"summary"`
		Diff       string `json:"diff"`
		RolledBack bool   `json:"rolled_back"`
		Tests      *struct {
			ExitCode int    `json:"exit_code"`
			Output   string `json:"output"`
		} `json:"tests"`
		Output json.RawMessage `json:"output"`
	} `json:"result"`
	Proposal *struct {
		ID          string `json:"id"`
		Revision    int    `json:"revision"`
		Status      string `json:"status"`
		Fingerprint string `json:"fingerprint"`
		Files       []struct {
			Path   string  `json:"path"`
			Before *string `json:"before"`
			After  *string `json:"after"`
		} `json:"files"`
	} `json:"proposal"`
}

func getTask(ctx context.Context, c *api, id string) (task, error) {
	var t task
	_, err := c.call(ctx, "GET", "/v1/tasks/"+url.PathEscape(id), nil, &t)
	return t, err
}

// waitTask polls until the task reaches one of the states.
func waitTask(ctx context.Context, c *api, id string, limit time.Duration, states ...string) (task, error) {
	deadline := time.Now().Add(limit)
	for {
		t, err := getTask(ctx, c, id)
		if err != nil {
			return t, err
		}
		for _, s := range states {
			if t.State == s {
				return t, nil
			}
		}
		if time.Now().After(deadline) {
			return t, fmt.Errorf("after %[2]s task %[1]s is in state %[3]s (%[4]s), expected %[5]s", id, limit, t.State, t.ErrorCode, strings.Join(states, "/"))
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func createTask(ctx context.Context, c *api, body map[string]any) (task, response, error) {
	var t task
	r, err := c.call(ctx, "POST", "/v1/tasks", body, &t, 200, 202)
	if err == nil && t.ID == "" {
		err = errors.New("answer without a task ID")
	}
	return t, r, err
}

type memoryItem struct {
	ID           string   `json:"id"`
	Space        string   `json:"space"`
	Text         string   `json:"text"`
	Version      int      `json:"version"`
	Status       string   `json:"status"`
	VoiceAllowed bool     `json:"voice_allowed"`
	Recipients   []string `json:"recipients"`
}

// allMemories walks every page of the caller's records.
func allMemories(ctx context.Context, c *api, query string) ([]memoryItem, error) {
	var out []memoryItem
	cursor := ""
	for range 1000 {
		q := url.Values{"limit": {"50"}}
		if query != "" {
			q.Set("q", query)
		}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var pg struct {
			Items []memoryItem `json:"items"`
			Next  string       `json:"next_cursor"`
		}
		if _, err := c.call(ctx, "GET", "/v1/memories?"+q.Encode(), nil, &pg); err != nil {
			return nil, err
		}
		out = append(out, pg.Items...)
		if pg.Next == "" {
			return out, nil
		}
		cursor = pg.Next
	}
	return nil, errors.New("memory paging does not end")
}

func saveMemory(ctx context.Context, c *api, body map[string]any) (memoryItem, error) {
	var m memoryItem
	_, err := c.call(ctx, "POST", "/v1/memories", body, &m, 201)
	return m, err
}

// mcpSave writes through memory_save and requires an ID, an active record and
// the space it was meant for.
func mcpSave(ctx context.Context, s *mcp.ClientSession, space, text, wantSpace string) (memoryItem, error) {
	var m memoryItem
	if _, err := toolOK(ctx, s, "memory_save", map[string]any{"space": space, "text": text}, &m); err != nil {
		return m, err
	}
	if m.ID == "" || m.Status != "active" {
		return m, errors.New("memory_save returned no ID of the saved record")
	}
	if m.Space != wantSpace {
		return m, fmt.Errorf("memory_save stored the record in space %s instead of %s", m.Space, wantSpace)
	}
	return m, nil
}

// state files carry IDs between the phases of one scenario.
func readState(path string, v any) error {
	raw, err := readFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}

// attach uploads a text attachment as the raw request body.
func attach(ctx context.Context, c *api, memoryID, filename string, data []byte) error {
	privateText(string(data))
	u := c.base + "/v1/memories/" + memoryID + "/attachments?" + url.Values{"filename": {filename}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(string(data)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "text/plain")
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := httpClient.Do(req)
	if err != nil {
		return errors.New("uploading the attachment failed")
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("uploading the attachment: status %d", resp.StatusCode)
	}
	return nil
}
