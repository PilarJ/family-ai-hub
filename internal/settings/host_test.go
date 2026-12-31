package settings

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"familyhub/internal/domain"
)

func put(t *testing.T, d Dir, name, content string) {
	t.Helper()
	path := filepath.Join(string(d), name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateChoiceAndRequest(t *testing.T) {
	d := Dir(t.TempDir())
	if u, err := d.Update(); err != nil || u != (Update{Mode: "manual", WindowStart: "03:00", WindowEnd: "05:00"}) {
		t.Fatal(u, err)
	}
	night := Update{Mode: "auto", WindowStart: "23:30", WindowEnd: "01:00"}
	if err := d.SaveUpdate(night); err != nil {
		t.Fatal(err)
	}
	if u, err := d.Update(); err != nil || u != night {
		t.Fatal(u, err)
	}
	for _, bad := range []Update{{"yearly", "03:00", "05:00"}, {"auto", "3:00", "05:00"}, {"auto", "24:00", "05:00"}, {"auto", "03:00", "03:00"}} {
		if d.SaveUpdate(bad) == nil {
			t.Errorf("%+v saved", bad)
		}
	}
	at := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	r, err := d.SaveRequest("update", "1.2.0", at)
	if err != nil {
		t.Fatal(err)
	}
	got, err := d.Request()
	if err != nil || got != r || len(r.ID) != 36 || !r.At.Equal(at) || r.Version != "1.2.0" {
		t.Fatal(got, err)
	}
	for _, bad := range [][2]string{{"rm", ""}, {"update", "latest"}, {"update", ""}, {"check", "1.0.0"}} {
		if _, err := d.SaveRequest(bad[0], bad[1], at); err == nil {
			t.Errorf("request %q saved", bad)
		}
	}
}

// status.json comes from another process: nothing in it is trusted.
func TestHostStatusIsUntrusted(t *testing.T) {
	d := Dir(t.TempDir())
	if s, ok, err := d.HostStatus(); err != nil || ok || !s.HelperSeen.IsZero() {
		t.Fatal(s, ok, err)
	}
	for _, broken := range []string{"{", "[]", `{"helper_seen":1}`, `{"state":{}}`, `{"failed_versions":"x"}`,
		`{"check_error":"` + strings.Repeat("a", 70<<10) + `"}`} {
		put(t, d, StatusFile, broken)
		if _, ok, err := d.HostStatus(); err == nil || ok {
			t.Errorf("accepted %.40s", broken)
		}
	}
	put(t, d, StatusFile, `{"helper_seen":"yesterday","installed":"nonsense","state":"exploding",
		"request_id":"../../x","check_error":"<b>\u202e`+strings.Repeat("x", 2000)+`",
		"available":{"version":"1.2.0","notes_url":"javascript:alert(1)","published":"soon"},
		"last":{"action":"update","version":"1.2.0","result":"weird","message":"m","at":"2026-12-29T10:00:00Z"},
		"failed_versions":["1.2.1","<script>"],"extra":true}`)
	s, ok, err := d.HostStatus()
	if err != nil || !ok {
		t.Fatal(err)
	}
	if !s.HelperSeen.IsZero() || s.Installed != "" || s.State != StateUnknown || s.RequestID != "" || s.Last != nil {
		t.Fatalf("%+v", s)
	}
	if len([]rune(s.CheckError)) > 500 || strings.ContainsRune(s.CheckError, '\u202e') {
		t.Error("text not bounded")
	}
	if s.Available == nil || s.Available.NotesURL != "" || s.Available.Version != "1.2.0" {
		t.Fatalf("%+v", s.Available)
	}
	if len(s.FailedVersions) != 1 {
		t.Error(s.FailedVersions)
	}
	put(t, d, StatusFile, `{"state":"idle","available":{"version":"x"}}`)
	if s, _, err = d.HostStatus(); err != nil || s.Available != nil || s.State != StateIdle {
		t.Fatal(s, err)
	}
}

func TestParts(t *testing.T) {
	d := Dir(t.TempDir())
	if p, ok, err := d.Parts(); err != nil || ok || p != (domain.Parts{}) {
		t.Fatal(p, ok, err)
	}
	if err := d.SaveParts(domain.Parts{Home: true, Company: true}); err != nil {
		t.Fatal(err)
	}
	if p, ok, err := d.Parts(); err != nil || !ok || p != (domain.Parts{Home: true, Company: true}) {
		t.Fatal(p, ok, err)
	}
	if on, ok, err := d.HostCompany(); err != nil || ok || on {
		t.Fatal(on, ok, err)
	}
	if err := d.SaveHostCompany(true); err != nil {
		t.Fatal(err)
	}
	if on, ok, err := d.HostCompany(); err != nil || !ok || !on {
		t.Fatal(on, ok, err)
	}
	put(t, d, PartsFile, "{")
	if _, ok, err := d.Parts(); err == nil || ok {
		t.Fatal("broken accepted")
	}
}

// One reading of the part "mcp" for the api, the planner and the shell.
func TestMCPOn(t *testing.T) {
	d := Dir(t.TempDir())
	if d.MCPOn() {
		t.Error("on without a record")
	}
	for body, want := range map[string]bool{`{"mcp":true}`: true, `{"mcp":false}`: false, `{}`: false, `{`: false,
		`{"mcp":"yes"}`: false, `{"mcp":true,"home":"x"}`: false, `{"mcp":true}` + strings.Repeat(" ", maxHostBytes): false} {
		put(t, d, PartsFile, body)
		if d.MCPOn() != want {
			t.Errorf("%.30s: on=%v", body, !want)
		}
	}
	other := filepath.Join(string(d), "other")
	if err := os.WriteFile(other, []byte(`{"mcp":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, link := range []func(string, string) error{os.Symlink, os.Link} {
		_ = os.Remove(filepath.Join(string(d), PartsFile))
		if err := link(other, filepath.Join(string(d), PartsFile)); err != nil {
			t.Fatal(err)
		}
		if d.MCPOn() {
			t.Error("a link taken for the record")
		}
	}
}

// ./hub may record the part "mcp" alone: the others are then still not chosen.
func TestPartsOnlyMCPRecorded(t *testing.T) {
	d := Dir(t.TempDir())
	put(t, d, PartsFile, `{"mcp":true}`)
	if p, chosen, err := d.Parts(); err != nil || chosen || !p.MCP {
		t.Error(p, chosen, err)
	}
	put(t, d, PartsFile, `{"mcp":true,"home":false}`)
	if _, chosen, err := d.Parts(); err != nil || !chosen {
		t.Error(chosen, err)
	}
}

func TestPartsMCPRecord(t *testing.T) {
	for in, want := range map[string]string{"": `{"mcp":true}`, "{": `{"mcp":true}`, "null": `{"mcp":true}`,
		`{"home":true,"mcp":false,"later":1}`: `{"home":true,"later":1,"mcp":true}`} {
		var record map[string]any
		if err := json.Unmarshal(WithMCP([]byte(in), true), &record); err != nil || record["mcp_since"] == nil {
			t.Errorf("%q: %v %v", in, record, err)
		}
		delete(record, "mcp_since")
		if got, _ := json.Marshal(record); string(got) != want {
			t.Errorf("%q: %s", in, got)
		}
	}
}
