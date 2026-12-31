package studio

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"familyhub/internal/domain"
)

func textConfig(t *testing.T, hub, base, engine string) (*Config, error) {
	t.Helper()
	dir := t.TempDir()
	write(t, filepath.Join(dir, "t.token"), "text-node-token-123", 0o600)
	raw, _ := json.Marshal(map[string]any{
		"hub_url":   hub,
		"nodes":     []any{map[string]any{"token_file": "t.token", "engine": engine, "handlers": []string{domain.TaskTextSummarize}}},
		"inference": map[string]any{"base_url": base, "model": "local-model", "timeout": "5s"},
	})
	write(t, filepath.Join(dir, "config.json"), string(raw), 0o600)
	return LoadConfig(filepath.Join(dir, "config.json"))
}

func summarize(t *testing.T, base string) domain.WorkResult {
	t.Helper()
	cfg, err := textConfig(t, "http://127.0.0.1:1", base, "local")
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s.Handler([]string{domain.TaskTextSummarize})(context.Background(), &domain.Assignment{
		Operation: domain.OpPropose, Type: domain.TaskTextSummarize, Instruction: "private text to shorten",
	}, &noReporter{})
}

func llm(t *testing.T) *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			io.WriteString(w, `{"data":[]}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/v1/chat/completions" || !strings.Contains(string(body), "private text to shorten") || !strings.Contains(string(body), "local-model") {
			t.Errorf("request %s %s", r.URL.Path, body)
		}
		io.WriteString(w, `{"choices":[{"message":{"content":" Shrnutí. "}}]}`)
	}))
	t.Cleanup(s.Close)
	return s
}

func TestSummarizeLocal(t *testing.T) {
	res := summarize(t, llm(t).URL+"/v1")
	if res.Outcome != domain.OutcomeCompleted || res.Summary != "Shrnutí." || !strings.Contains(string(res.Output), `"engine":"local"`) {
		t.Fatalf("%+v", res)
	}
}

func TestSummarizeNeverFallsBack(t *testing.T) {
	down := httptest.NewServer(nil)
	down.Close()
	redirected := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected = true }))
	defer other.Close()
	redirect := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer redirect.Close()
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "{}") }))
	defer broken.Close()

	for base, code := range map[string]string{
		down.URL + "/v1": "inference_unavailable", redirect.URL + "/v1": "inference_unavailable", broken.URL + "/v1": "inference_failed",
	} {
		res := summarize(t, base)
		if res.Outcome != domain.OutcomeFailed || res.ErrorCode != code || strings.Contains(res.ErrorMessage, "private text") || strings.Contains(res.ErrorMessage, "127.0.0.1") {
			t.Errorf("%s: %+v", base, res)
		}
	}
	if redirected {
		t.Error("redirect followed")
	}
}

func TestLocalEngineRejectsPublicAddresses(t *testing.T) {
	for _, base := range []string{"https://203.0.113.5/v1", "http://8.8.8.8/v1", "http://169.254.169.254/v1", "http://0.0.0.0:1/v1"} {
		cfg, err := textConfig(t, "http://127.0.0.1:1", base, "local")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := New(context.Background(), cfg); err == nil {
			t.Errorf("%s accepted", base)
		}
	}
	cfg, err := textConfig(t, "http://127.0.0.1:1", "https://203.0.113.5/v1", "cloud")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(context.Background(), cfg); err != nil {
		t.Error("cloud node refused:", err)
	}
	// The dialer itself refuses, whatever was true at start.
	in, err := newInference(context.Background(), InferenceConfig{BaseURL: "http://127.0.0.1:1/v1"}, domain.EngineLocal)
	if err != nil {
		t.Fatal(err)
	}
	tr := in.http.Transport.(*http.Transport)
	if _, err := tr.DialContext(context.Background(), "tcp", "8.8.8.8:80"); err != errPublicAddress {
		t.Error("public address dialed:", err)
	}
	if tr.Proxy != nil {
		t.Error("environment proxy in use")
	}
	for _, addr := range []string{"10.0.0.1", "192.168.1.10", "::1", "fd00::1"} {
		if _, err := privateIPs(context.Background(), net.ParseIP(addr).String()); err != nil {
			t.Error(addr, err)
		}
	}
}

func TestRunDeliversResult(t *testing.T) {
	results := make(chan domain.WorkResult, 1)
	claimed := false
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer text-node-token-123" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.URL.Path == "/v1/work/claim" && !claimed:
			claimed = true
			json.NewEncoder(w).Encode(domain.Assignment{TaskID: "t1", LeaseID: "l1", Operation: domain.OpPropose,
				Type: domain.TaskTextSummarize, Instruction: "private text to shorten", Deadline: time.Now().Add(time.Minute)})
		case r.URL.Path == "/v1/work/t1/result":
			var res domain.WorkResult
			json.NewDecoder(r.Body).Decode(&res)
			results <- res
			io.WriteString(w, `{}`)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer hub.Close()
	cfg, err := textConfig(t, hub.URL, llm(t).URL+"/v1", "local")
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- s.Run(ctx, "test") }()
	select {
	case res := <-results:
		if res.Outcome != domain.OutcomeCompleted || res.LeaseID != "l1" {
			t.Errorf("%+v", res)
		}
	case <-time.After(10 * time.Second):
		t.Error("no result")
	}
	cancel()
	if err := <-done; err != nil {
		t.Error(err)
	}
}

func TestCheckPrintsNoSecrets(t *testing.T) {
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer hub.Close()
	e := setup(t, "true")
	e.cfg.HubURL = hub.URL
	for _, f := range Check(context.Background(), e.cfg) {
		if !f.OK {
			t.Errorf("%+v", f)
		}
		if strings.Contains(f.Detail+f.Name, claudeToken) || strings.Contains(f.Detail+f.Name, "node-token-abc") {
			t.Errorf("secret in %+v", f)
		}
	}

	os.Chmod(e.cfg.Nodes[0].TokenFile, 0o644)
	p := e.cfg.Projects["demo"]
	p.Ref = "missing"
	e.cfg.Projects["demo"] = p
	e.cfg.HubURL = "http://127.0.0.1:1"
	e.cfg.Claude.Path = "/nonexistent/claude"
	failed := 0
	for _, f := range Check(context.Background(), e.cfg) {
		if !f.OK {
			failed++
		}
	}
	if failed != 4 {
		t.Errorf("failed findings: %d", failed)
	}
}

func TestLoadConfigRejects(t *testing.T) {
	base := func() map[string]any {
		return map[string]any{
			"hub_url":  "http://127.0.0.1:1",
			"nodes":    []any{map[string]any{"token_file": "t", "engine": "cloud", "handlers": []string{"code.propose_change"}}},
			"claude":   map[string]any{"path": "/bin/claude", "use_login": true},
			"projects": map[string]any{"demo": map[string]any{"repo": "/r", "ref": "main", "test_command": []string{"make", "test"}}},
			"sandbox":  "none",
		}
	}
	load := func(m map[string]any) error {
		raw, _ := json.Marshal(m)
		p := filepath.Join(t.TempDir(), "c.json")
		write(t, p, string(raw), 0o600)
		_, err := LoadConfig(p)
		return err
	}
	if err := load(base()); err != nil {
		t.Fatal(err)
	}
	node := func(m map[string]any) map[string]any { return m["nodes"].([]any)[0].(map[string]any) }
	project := func(m map[string]any) map[string]any { return m["projects"].(map[string]any)["demo"].(map[string]any) }
	for name, change := range map[string]func(map[string]any){
		"unknown field":   func(m map[string]any) { m["shell"] = "x" },
		"local claude":    func(m map[string]any) { node(m)["engine"] = "local" },
		"unknown handler": func(m map[string]any) { node(m)["handlers"] = []string{"ha.propose_change"} },
		"relative repo":   func(m map[string]any) { project(m)["repo"] = "repo" },
		"option as ref":   func(m map[string]any) { project(m)["ref"] = "--upload-pack=x" },
		"no test command": func(m map[string]any) { delete(project(m), "test_command") },
		"command string":  func(m map[string]any) { project(m)["test_command"] = "make test" },
		"no sign-in":      func(m map[string]any) { m["claude"] = map[string]any{"path": "/bin/claude"} },
		"two sign-ins":    func(m map[string]any) { m["claude"].(map[string]any)["api_key_file"] = "k" },
		"huge diff limit": func(m map[string]any) { m["max_diff_bytes"] = 10 << 20 },
		"bad sandbox":     func(m map[string]any) { m["sandbox"] = "off" },
	} {
		m := base()
		change(m)
		if load(m) == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
