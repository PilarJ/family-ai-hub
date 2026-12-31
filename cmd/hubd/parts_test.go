package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"familyhub/internal/db/dbtest"
	"familyhub/internal/domain"
	"familyhub/internal/home"
	"familyhub/internal/settings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Until the owner chooses, what is in use is on; a new installation shows none
// of the optional parts.
func TestPartsDefault(t *testing.T) {
	pool := dbtest.New(t)
	dir := settings.Dir(t.TempDir())
	on := partsSource(dir, pool, false, 0, nil)
	ctx := context.Background()
	if p := on(ctx); p != (domain.Parts{}) {
		t.Fatalf("new installation: %+v", p)
	}
	if err := dir.SaveEntities([]home.Entity{{Alias: "a", EntityID: "sensor.a", Label: "A"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO nodes(name,kind,engine,queues,operations,token_hash)
		VALUES('studio','studio','local','{code}','{}','\x01')`); err != nil {
		t.Fatal(err)
	}
	if err := dir.SaveHostCompany(true); err != nil {
		t.Fatal(err)
	}
	// Servers of others are only ever switched on by the owner.
	inUse := domain.AllParts
	inUse.MCP = false
	// What the database says arrives a moment later: nobody waits for it.
	for deadline := time.Now().Add(5 * time.Second); on(ctx) != inUse; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("in use: %+v", on(ctx))
		}
	}
	if p := partsSource(settings.Dir(t.TempDir()), pool, true, 0, nil)(ctx); !p.Home || !p.Studio || p.Company || p.MCP {
		t.Fatalf("demo: %+v", p)
	}
	// The choice wins, and a broken file keeps the last good one.
	if err := dir.SaveParts(domain.Parts{Studio: true, MCP: true}); err != nil {
		t.Fatal(err)
	}
	want := domain.Parts{Studio: true, Company: true, MCP: true} // the host still runs the company part
	if p := on(ctx); p != want {
		t.Fatalf("chosen: %+v", p)
	}
	if err := os.WriteFile(filepath.Join(string(dir), settings.PartsFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	want.MCP = false // never kept: the containers go off with it
	if p := on(ctx); p != want {
		t.Fatalf("broken: %+v", p)
	}
}

type recordingTasks struct {
	domain.Tasks
	created []string
}

func (r *recordingTasks) Create(_ context.Context, _ *domain.Identity, in domain.TaskInput) (domain.Task, bool, error) {
	r.created = append(r.created, in.Type)
	return domain.Task{}, true, nil
}

// Every interface creates tasks and reads the home through these.
func TestHiddenPartsAreNotServed(t *testing.T) {
	ctx := context.Background()
	inner := &recordingTasks{}
	off := func(context.Context) domain.Parts { return domain.Parts{} }
	tasks := partTasks{Tasks: inner, parts: off}
	for _, typ := range []string{domain.TaskHAPropose, domain.TaskCodePropose} {
		if _, _, err := tasks.Create(ctx, nil, domain.TaskInput{Type: typ}); !errors.Is(err, domain.ErrForbidden) {
			t.Error(typ, err)
		}
	}
	if _, _, err := tasks.Create(ctx, nil, domain.TaskInput{Type: domain.TaskTextSummarize}); err != nil || len(inner.created) != 1 {
		t.Error(err, inner.created)
	}
	house := partHome{parts: off}
	if _, err := house.Read(ctx, nil, "a"); !errors.Is(err, domain.ErrNotFound) {
		t.Error(err)
	}
	if _, err := house.Aliases(ctx, nil); !errors.Is(err, domain.ErrNotFound) {
		t.Error(err)
	}
}

// Parts are asked about inside transactions, when the pool may have nothing
// left: the answer must not wait for a connection.
func TestPartsDoNotWaitForAConnection(t *testing.T) {
	cfg := dbtest.New(t).Config().Copy()
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	on := partsSource(settings.Dir(t.TempDir()), pool, false, 0, nil)
	held, err := pool.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	start := time.Now()
	for range 3 {
		on(context.Background())
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("waited %v for a connection", d)
	}
}

// The company part is what the host runs, however it was switched on there.
func TestPartsCompanyFollowsTheHost(t *testing.T) {
	pool := dbtest.New(t)
	dir := settings.Dir(t.TempDir())
	on := partsSource(dir, pool, false, 0, nil)
	if err := dir.SaveParts(domain.Parts{}); err != nil {
		t.Fatal(err)
	}
	company := func(want bool, when string) {
		t.Helper()
		if got := on(context.Background()).Company; got != want {
			t.Errorf("%s: %v", when, got)
		}
	}
	company(false, "nothing on the host")
	if err := dir.SaveHostCompany(true); err != nil { // ./hub work enable
		t.Fatal(err)
	}
	company(true, "enabled in the terminal")
	status := func(seen time.Time, company string) {
		t.Helper()
		raw := `{"helper_seen":"` + seen.UTC().Format(time.RFC3339) + `","state":"idle","company":` + company + `}`
		if err := os.WriteFile(filepath.Join(string(dir), settings.StatusFile), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	status(time.Now(), "false")
	company(false, "the helper says it does not run")
	status(time.Now().Add(-time.Hour), "false")
	company(true, "an old report does not count")
}

// The command ./hub asks with, on standard input.
func TestAppsPart(t *testing.T) {
	ask := func(in string, args ...string) string {
		t.Helper()
		f := filepath.Join(t.TempDir(), "in")
		if err := os.WriteFile(f, []byte(in), 0o600); err != nil {
			t.Fatal(err)
		}
		stdin, err := os.Open(f)
		if err != nil {
			t.Fatal(err)
		}
		defer stdin.Close()
		defer func(old *os.File) { os.Stdin = old }(os.Stdin)
		os.Stdin = stdin
		var out bytes.Buffer
		if err := runApps(&out, append([]string{"part"}, args...)); err != nil {
			t.Fatal(err)
		}
		// The time of switching on is checked where it is made.
		var record map[string]any
		if json.Unmarshal(out.Bytes(), &record) == nil {
			delete(record, "mcp_since")
			raw, _ := json.Marshal(record)
			return string(raw)
		}
		return strings.TrimSpace(out.String())
	}
	for in, want := range map[string]string{`{"mcp":true}`: "on", `{"mcp":false}`: "off", `{`: "off", "": "off"} {
		if got := ask(in); got != want {
			t.Errorf("%q: %s", in, got)
		}
	}
	if got := ask(`{"home":true}`, "off"); got != `{"home":true,"mcp":false}` {
		t.Error(got)
	}
}
