package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// approvalHub is a stand-in Hub with one task. Its fields say what goes wrong.
type approvalHub struct {
	answer    int  // status of the decision form
	onOpen    bool // opening the approval page records an approval
	noRecord  bool // an accepted decision leaves no record
	onSubmit  bool // the refused decision records an approval all the same
	newChange bool // ... changes the new proposal
	oldChange bool // ... changes the original proposal

	mu               sync.Mutex
	approvals        int
	revision         int
	fingerprint      string
	oldNote          string
	approvedResponse bool
}

func (h *approvalHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	form := func(action string) {
		fmt.Fprintf(w, `<form method="post" action="%s"><input type="hidden" name="fingerprint" value="%s">
<input type="checkbox" name="reviewed" value="1"><button name="decision" value="approve">ano</button></form>`, action, h.fingerprint)
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /login":
		io.WriteString(w, `<form method="post" action="/login"><input type="text" name="u"><input type="password" name="p"><button>ok</button></form>`)
	case "POST /login":
	case "GET /tasks/T":
		io.WriteString(w, `<a href="/approve/old">x</a>`)
	case "GET /approve/old":
		if h.onOpen {
			h.approvals++
		}
		if h.revision > 1 {
			w.WriteHeader(http.StatusConflict)
			fmt.Fprintf(w, `<p class="error" role="alert">%s</p>`, h.oldNote)
		}
		form("/approve/old")
	case "POST /approve/old":
		if h.onSubmit {
			h.approvals++
		}
		if h.newChange {
			h.fingerprint = "changed"
		}
		if h.oldChange {
			h.oldNote = "O tomto návrhu už bylo rozhodnuto."
		}
		if h.answer < 300 && !h.noRecord {
			h.approvals++
		}
		w.WriteHeader(h.answer)
	case "GET /v1/tasks/T":
		fmt.Fprintf(w, `{"id":"T","state":"awaiting_approval","proposal":{"id":"p%d","revision":%d,"status":"open",
"fingerprint":"%s","files":[{"path":"a.yaml","before":"x","after":"y%d"}]}}`, h.revision, h.revision, h.fingerprint, h.revision)
	case "GET /v1/tasks/T/events":
		items := []string{`{"note":"návrh čeká na schválení"}`}
		for range h.approvals {
			items = append(items, `{"note":"schváleno, čeká na nasazení"}`)
		}
		fmt.Fprintf(w, `{"items":[%s]}`, strings.Join(items, ","))
	default:
		http.NotFound(w, r)
	}
}

// approvalRun runs one step of the scenario against h and returns its line.
func approvalRun(t *testing.T, h *approvalHub, step string) string {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	envFile, state := filepath.Join(dir, "env.json"), filepath.Join(dir, "state.json")
	for path, raw := range map[string]string{
		envFile: fmt.Sprintf(`{"base_url":%q,"accounts":{"adam":{"name":"adam","password":"heslo-adam-123","pat":"pat-adam"}}}`, srv.URL),
		state: `{"task_id":"T","action":"/approve/old","values":{"fingerprint":["f1"],"reviewed":["1"]},"revision":1,
"diff":"a.yaml +1 z"}`,
	} {
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if err := cmdApproval(&reporter{out: &out}, []string{"-env", envFile, "-state", state, "-step", step, "-name", "n"}); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func wantStatus(t *testing.T, line, status string) {
	t.Helper()
	if !strings.Contains(line, `"status":"`+status+`"`) {
		t.Errorf("want %s: %s", status, line)
	}
}

// Only the conflict answer with nothing changed counts as refusing a stale form.
func TestStaleApprovalNeedsAConflictAndNoRecord(t *testing.T) {
	for name, c := range map[string]struct {
		h    *approvalHub
		want string
	}{
		"conflict":                 {&approvalHub{answer: 409}, "pass"},
		"server error":             {&approvalHub{answer: 500}, "fail"},
		"bad request":              {&approvalHub{answer: 400}, "fail"},
		"accepted":                 {&approvalHub{answer: 200, noRecord: true}, "fail"},
		"conflict but an approval": {&approvalHub{answer: 409, onSubmit: true}, "fail"},
		"new proposal changed":     {&approvalHub{answer: 409, newChange: true}, "fail"},
		"old proposal changed":     {&approvalHub{answer: 409, oldChange: true}, "fail"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := c.h
			h.approvals, h.revision, h.fingerprint, h.oldNote = 1, 2, "f2", "Tento návrh nahradil novější."
			wantStatus(t, approvalRun(t, h, "stale"), c.want)
		})
	}
}

// Opening the link must leave no approval, and approving must leave one.
func TestDecideLooksAtTheApprovalRecord(t *testing.T) {
	for name, c := range map[string]struct {
		h    *approvalHub
		want string
	}{
		"one approval":              {&approvalHub{answer: 200}, "pass"},
		"opening approves":          {&approvalHub{answer: 200, onOpen: true}, "fail"},
		"approving leaves nothing":  {&approvalHub{answer: 200, noRecord: true}, "fail"},
		"approving fails on server": {&approvalHub{answer: 500}, "fail"},
	} {
		t.Run(name, func(t *testing.T) {
			h := c.h
			h.revision, h.fingerprint = 1, "f1"
			wantStatus(t, approvalRun(t, h, "decide"), c.want)
		})
	}
}
