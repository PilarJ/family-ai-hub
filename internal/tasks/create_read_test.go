package tasks

import (
	"strings"
	"sync"
	"testing"
	"time"

	"familyhub/internal/domain"
)

func TestConcurrentIdenticalCreate(t *testing.T) {
	w := newWorld(t)
	in := input(domain.TaskHAPropose, "home", "demo-boiler-001")
	ids := make([]string, 20)
	var created int
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			task, isNew, err := w.s.Create(ctx, w.pat("anna"), in)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			ids[i] = task.ID
			if isNew {
				created++
			}
		}()
	}
	wg.Wait()
	for _, id := range ids {
		if id != ids[0] {
			t.Fatalf("different IDs: %v", ids)
		}
	}
	if created != 1 || w.count(`SELECT count(*) FROM tasks`) != 1 || w.count(`SELECT count(*) FROM task_events`) != 1 {
		t.Fatalf("created=%d, rows or events duplicated", created)
	}

	// A restarted service sees the same task.
	again, isNew, err := New(Config{Pool: w.pool}).Create(ctx, w.pat("anna"), in)
	w.must(err)
	if isNew || again.ID != ids[0] {
		t.Fatal("repeat after restart created a new task")
	}
	other := in
	other.Instruction = "něco jiného"
	_, _, err = w.s.Create(ctx, w.pat("anna"), other)
	wantErr(t, err, domain.ErrIdempotencyConflict)

	mine := w.create("petr", input(domain.TaskTextSummarize, "family", "demo-boiler-001"))
	if mine.ID == ids[0] {
		t.Fatal("keys must be per requester")
	}
}

func TestCreateRules(t *testing.T) {
	w := newWorld(t)
	ok := input(domain.TaskTextSummarize, "private", "k")
	past := time.Now().Add(-time.Hour)
	cases := []struct {
		name string
		who  string
		edit func(*domain.TaskInput)
		want error
	}{
		{"unknown type", "anna", func(in *domain.TaskInput) { in.Type = "shell.run" }, domain.ErrInvalid},
		{"empty instruction", "anna", func(in *domain.TaskInput) { in.Instruction = "  " }, domain.ErrInvalid},
		{"long instruction", "anna", func(in *domain.TaskInput) { in.Instruction = strings.Repeat("ž", 4001) }, domain.ErrInvalid},
		{"NUL", "anna", func(in *domain.TaskInput) { in.Instruction = "a\x00b" }, domain.ErrInvalid},
		{"no key", "anna", func(in *domain.TaskInput) { in.IdempotencyKey = "" }, domain.ErrInvalid},
		{"long key", "anna", func(in *domain.TaskInput) { in.IdempotencyKey = strings.Repeat("k", 201) }, domain.ErrInvalid},
		{"past deadline", "anna", func(in *domain.TaskInput) { in.Deadline = &past }, domain.ErrInvalid},
		{"child", "kid", func(*domain.TaskInput) {}, domain.ErrForbidden},
		{"voice", "voice", func(in *domain.TaskInput) { in.Space = "family" }, domain.ErrForbidden},
		{"foreign private", "anna", func(in *domain.TaskInput) { in.Space = "private:petr" }, domain.ErrNotFound},
		{"home reader", "petr", func(in *domain.TaskInput) { in.Type, in.Space = domain.TaskHAPropose, "home" }, domain.ErrForbidden},
		{"wrong space kind", "anna", func(in *domain.TaskInput) { in.Type = domain.TaskHAPropose }, domain.ErrInvalid},
		{"unknown project", "anna", func(in *domain.TaskInput) { in.Type, in.Project = domain.TaskCodePropose, "eshop" }, domain.ErrInvalid},
		{"stray project", "anna", func(in *domain.TaskInput) { in.Project = "eshop" }, domain.ErrInvalid},
	}
	for _, c := range cases {
		in := ok
		c.edit(&in)
		_, _, err := w.s.Create(ctx, w.pat(c.who), in)
		if domain.AsError(err).Code != domain.AsError(c.want).Code {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}
	if n := w.count(`SELECT count(*) FROM tasks`); n != 0 {
		t.Fatalf("%d rows left by refused requests", n)
	}

	w.node("studio", "studio", "code", func(n *domain.Node) { n.Projects = []string{"eshop"} })
	w.grantProject("anna", "eshop")
	code := input(domain.TaskCodePropose, "private", "c")
	code.Project = "eshop"
	task := w.create("anna", code)
	if task.Target != "eshop" || task.Space != "private:anna" {
		t.Fatalf("server must set target: %+v", task)
	}
	w.must(w.s.RevokeNode(ctx, "studio"))
	again := w.create("anna", code)
	if again.ID != task.ID {
		t.Fatal("repeat must survive node revocation")
	}

	// An original the caller may no longer see is not leaked.
	shared := input(domain.TaskTextSummarize, "family", "f")
	w.create("eva", shared)
	delete(w.roles["eva"], "family")
	got, _, err := w.s.Create(ctx, w.pat("eva"), shared)
	wantErr(t, err, domain.ErrNotFound)
	if got.ID != "" {
		t.Fatal("leaked")
	}

	restricted := w.pat("anna")
	restricted.Principal.AllowedTools = []string{domain.ToolTaskGet}
	_, _, err = w.s.Create(ctx, restricted, input(domain.TaskTextSummarize, "private", "r"))
	wantErr(t, err, domain.ErrForbidden)
}

func TestVisibilityMatrix(t *testing.T) {
	w := newWorld(t)
	ids := map[string]string{
		"private": w.create("anna", input(domain.TaskTextSummarize, "private", "1")).ID,
		"parents": w.create("anna", input(domain.TaskTextSummarize, "parents", "2")).ID,
		"family":  w.create("anna", input(domain.TaskTextSummarize, "family", "3")).ID,
		"home":    w.haTask("4").ID,
	}
	sees := map[string][]string{
		"anna":  {"private", "parents", "family", "home"},
		"petr":  {"parents", "family", "home"},
		"eva":   {"family"},
		"kid":   nil,
		"voice": nil,
	}
	for who, spaces := range sees {
		allowed := map[string]bool{}
		for _, s := range spaces {
			allowed[s] = true
		}
		for space, id := range ids {
			_, getErr := w.s.Get(ctx, w.pat(who), id)
			_, evErr := w.s.Events(ctx, w.pat(who), id)
			if allowed[space] && (getErr != nil || evErr != nil) {
				t.Errorf("%s must see %s: %v %v", who, space, getErr, evErr)
			}
			if !allowed[space] {
				wantErr(t, getErr, domain.ErrNotFound)
				wantErr(t, evErr, domain.ErrNotFound)
				_, err := w.s.Cancel(ctx, w.pat(who), id)
				if err == nil {
					t.Errorf("%s cancelled invisible %s", who, space)
				}
			}
		}
		page, err := w.s.List(ctx, w.pat(who), domain.TaskQuery{})
		if who == "kid" || who == "voice" {
			wantErr(t, err, domain.ErrForbidden)
			continue
		}
		w.must(err)
		if len(page.Items) != len(spaces) {
			t.Errorf("%s lists %d, want %d", who, len(page.Items), len(spaces))
		}
	}
	// home_reader may read but not cancel.
	_, err := w.s.Cancel(ctx, w.pat("petr"), ids["home"])
	wantErr(t, err, domain.ErrForbidden)
	_, err = w.s.Get(ctx, w.pat("anna"), "not-a-uuid")
	wantErr(t, err, domain.ErrNotFound)
}

func TestListFiltersAndCursor(t *testing.T) {
	w := newWorld(t)
	for _, k := range []string{"a", "b", "c"} {
		w.create("anna", input(domain.TaskTextSummarize, "private", k))
	}
	in := input(domain.TaskTextSummarize, "family", "d")
	in.Instruction = `shrň zahradu a 'bazén' \ test`
	special := w.create("anna", in)

	var seen []string
	q := domain.TaskQuery{Limit: 3}
	for {
		page, err := w.s.List(ctx, w.pat("anna"), q)
		w.must(err)
		for _, it := range page.Items {
			seen = append(seen, it.ID)
		}
		if q.Cursor = page.NextCursor; q.Cursor == "" {
			break
		}
	}
	if len(seen) != 4 || seen[0] != special.ID {
		t.Fatalf("pagination: %v", seen)
	}
	for _, q := range []domain.TaskQuery{{Text: "zahradu"}, {Text: `'bazén' \`}, {Space: "family"}} {
		page, err := w.s.List(ctx, w.pat("anna"), q)
		w.must(err)
		if len(page.Items) != 1 || page.Items[0].ID != special.ID {
			t.Fatalf("query %+v: %d items", q, len(page.Items))
		}
	}
	for _, q := range []domain.TaskQuery{{Cursor: "%%"}, {State: "nope"}} {
		_, err := w.s.List(ctx, w.pat("anna"), q)
		wantErr(t, err, domain.ErrInvalid)
	}
}

func TestStateNoteAndCloudConsent(t *testing.T) {
	w := newWorld(t)
	task := w.haTask("1")
	if note := w.get("anna", task.ID).StateNote; note != noteOffline {
		t.Fatalf("no node: %q", note)
	}
	cloud := w.node("bridge", "ha_bridge", "home", func(n *domain.Node) { n.Engine = domain.EngineCloud })
	if note := w.get("anna", task.ID).StateNote; note != noteConsent {
		t.Fatalf("cloud only: %q", note)
	}
	if w.claim(cloud) != nil {
		t.Fatal("cloud node got content without consent")
	}
	local := w.node("sim", "simulator", "home")
	w.exec(`UPDATE nodes SET last_seen_at=now()-interval '5 minutes' WHERE id=$1`, local.ID)
	if note := w.get("anna", task.ID).StateNote; note != noteOffline {
		t.Fatalf("local offline must not fall back to cloud: %q", note)
	}
	if w.claim(cloud) != nil {
		t.Fatal("offline local node must not redirect to cloud")
	}
	w.exec(`UPDATE spaces SET cloud_consent=true WHERE slug='home'`)
	if note := w.get("anna", task.ID).StateNote; note != "" {
		t.Fatalf("consented: %q", note)
	}
	if w.claim(cloud) == nil {
		t.Fatal("consented cloud node must get the task")
	}
}
