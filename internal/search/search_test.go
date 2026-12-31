package search_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"familyhub/internal/db/dbtest"
	"familyhub/internal/domain"
	"familyhub/internal/memory"
	"familyhub/internal/search"
	"familyhub/internal/tasks"

	"github.com/jackc/pgx/v5/pgxpool"
)

type world struct {
	t     *testing.T
	pool  *pgxpool.Pool
	notes *memory.Service
	queue *tasks.Service
	ids   map[string]*domain.Identity
}

var ctx = context.Background()

// newWorld has two adults, a child and the shared microphone.
func newWorld(t *testing.T) *world {
	pool := dbtest.New(t)
	w := &world{t: t, pool: pool, notes: memory.New(pool), queue: tasks.New(tasks.Config{Pool: pool}), ids: map[string]*domain.Identity{}}
	spaces := map[string]domain.Space{}
	space := func(kind, slug string) {
		s := domain.Space{Kind: domain.SpaceKind(kind), Slug: slug}
		w.must(pool.QueryRow(ctx, `INSERT INTO spaces(kind,slug,name) VALUES($1,$2,$2) RETURNING id`, kind, slug).Scan(&s.ID))
		spaces[slug] = s
	}
	space("family", "family")
	person := func(name string, profile domain.Profile, roles map[string]domain.Role) {
		id := &domain.Identity{ConnectionKind: domain.ConnSession,
			Principal: domain.Principal{Name: name, DisplayName: name, Profile: profile}}
		w.must(pool.QueryRow(ctx, `INSERT INTO principals(kind,profile,name,display_name) VALUES('human',$1,$2,$2) RETURNING id`,
			profile, name).Scan(&id.Principal.ID))
		for slug, role := range roles {
			if _, ok := spaces[slug]; !ok {
				space("private", slug)
			}
			_, err := pool.Exec(ctx, `INSERT INTO memberships(space_id,principal_id,role) VALUES($1,$2,$3)`,
				spaces[slug].ID, id.Principal.ID, role)
			w.must(err)
			id.Access = append(id.Access, domain.Access{Space: spaces[slug], Role: role})
		}
		w.ids[name] = id
	}
	person("adam", domain.ProfileAdult, map[string]domain.Role{"private:adam": domain.RoleOwner, "family": domain.RoleParent})
	person("bara", domain.ProfileAdult, map[string]domain.Role{"private:bara": domain.RoleOwner, "family": domain.RoleParent})
	person("dite", domain.ProfileChild, map[string]domain.Role{"private:dite": domain.RoleOwner, "family": domain.RoleMember})
	person("hlas", domain.ProfileVoice, map[string]domain.Role{"family": domain.RoleVoice})
	return w
}

func (w *world) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) note(who, space, text string) {
	w.t.Helper()
	_, err := w.notes.Save(ctx, w.ids[who], domain.MemoryInput{Space: space, Text: text})
	w.must(err)
}

func (w *world) task(who, space, instruction string) {
	w.t.Helper()
	_, _, err := w.queue.Create(ctx, w.ids[who], domain.TaskInput{Type: domain.TaskTextSummarize, Space: space,
		Instruction: instruction, IdempotencyKey: instruction})
	w.must(err)
}

func (w *world) find(who, text string, limit int) []string {
	w.t.Helper()
	hits, err := search.Find(ctx, w.ids[who], domain.SearchQuery{Text: text, Limit: limit}, w.notes, w.queue)
	w.must(err)
	out := []string{}
	for _, h := range hits {
		if h.ID == "" || h.Space == "" || h.At.IsZero() {
			w.t.Fatalf("incomplete hit %+v", h)
		}
		out = append(out, h.Kind+" "+h.Text)
	}
	return out
}

func TestFindMemoriesAndTasks(t *testing.T) {
	w := newWorld(t)
	w.note("adam", "family", "Zalít zahradu.")
	w.task("adam", "family", "Připravit zahradní lampy")
	w.note("adam", "", "Zahrádkářský kalendář.")
	got := w.find("adam", "zahrad", 0)
	// Stem matches first, newest first among them; then the prefix.
	want := []string{"task Připravit zahradní lampy", "memory Zalít zahradu.", "memory Zahrádkářský kalendář."}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	for range 5 {
		if again := w.find("adam", "zahrad", 0); !slices.Equal(again, got) {
			t.Fatalf("unstable order: %q", again)
		}
	}
	if got := w.find("adam", "zahrad", 2); !slices.Equal(got, want[:2]) {
		t.Fatalf("limit 2: %q", got)
	}
	for _, empty := range []string{"", "   ", "na", "%:*'"} {
		if got := w.find("adam", empty, 0); len(got) != 0 {
			t.Fatalf("%q found %q", empty, got)
		}
	}
}

func TestFindDoesNotLeak(t *testing.T) {
	w := newWorld(t)
	w.note("adam", "family", "Rodinný výlet na hrad.")
	w.task("adam", "family", "Najít výletní trasu")
	queries := []string{"výlet", "vyl", "vlyet", "tajemstvi", "tajemsvi", "darek", "dar", "kolo", "'); DROP TABLE tasks;--"}
	observe := func() (out []string) {
		for _, who := range []string{"bara", "dite", "hlas"} {
			for _, q := range queries {
				out = append(out, who+" "+q+": "+strings.Join(w.find(who, q, 1), "|"))
			}
		}
		return out
	}
	before := observe()
	w.note("adam", "", "Tajemství: dárek je kolo na výlet.")
	w.task("adam", "private:adam", "Tajemství: objednat dárek a kolo na výlet")
	if after := observe(); !slices.Equal(before, after) {
		t.Fatalf("private records changed what others see:\n%q\n%q", before, after)
	}
	if got := w.find("adam", "tajemsvi", 0); len(got) != 2 {
		t.Fatalf("the owner: %q", got)
	}
	// Neither a child nor the microphone sees any task; the microphone sees no
	// note that was not published for it.
	for _, got := range w.find("dite", "výlet", 0) {
		if strings.HasPrefix(got, "task ") {
			t.Fatalf("child sees a task: %q", got)
		}
	}
	if got := w.find("hlas", "výlet", 0); len(got) != 0 {
		t.Fatalf("voice: %q", got)
	}
}

func TestFindInput(t *testing.T) {
	w := newWorld(t)
	for _, q := range []domain.SearchQuery{{Text: "a\x00b"}, {Text: "\xff"}, {Text: strings.Repeat("a", domain.MaxQuickRunes+1)}} {
		_, err := search.Find(ctx, w.ids["adam"], q, w.notes, w.queue)
		if !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("%q: %v", q.Text, err)
		}
	}
	if _, err := search.Find(ctx, nil, domain.SearchQuery{Text: "x"}, w.notes, w.queue); !errors.Is(err, domain.ErrUnauthorized) {
		t.Errorf("no identity: %v", err)
	}
	// Words of an older binary's task are read from the instruction.
	w.task("adam", "family", "Sestavit jídelníček")
	_, err := w.pool.Exec(ctx, `UPDATE tasks SET words=NULL`)
	w.must(err)
	if got := w.find("adam", "jidelnic", 0); len(got) != 1 {
		t.Errorf("task without words: %q", got)
	}
}

// A chosen space narrows both kinds inside the sources, before the limit.
func TestFindInOneSpace(t *testing.T) {
	w := newWorld(t)
	w.note("adam", "", "Zahradní nůžky.")
	w.note("adam", "family", "Zahradní lavice.")
	w.task("adam", "private:adam", "Zahradní soukromý úkol")
	w.task("adam", "family", "Zahradní rodinný úkol")
	find := func(who, space string, limit int) []string {
		t.Helper()
		hits, err := search.Find(ctx, w.ids[who], domain.SearchQuery{Text: "zahrad", Space: space, Limit: limit}, w.notes, w.queue)
		w.must(err)
		out := []string{}
		for _, h := range hits {
			out = append(out, h.Text)
		}
		slices.Sort(out)
		return out
	}
	if got := find("adam", "family", 0); !slices.Equal(got, []string{"Zahradní lavice.", "Zahradní rodinný úkol"}) {
		t.Fatal(got)
	}
	// The limit is applied after the filter.
	if got := find("adam", "private:adam", 2); !slices.Equal(got, []string{"Zahradní nůžky.", "Zahradní soukromý úkol"}) {
		t.Fatal(got)
	}
	// Somebody else's space answers nothing about its content.
	if hits, err := search.Find(ctx, w.ids["bara"], domain.SearchQuery{Text: "zahrad", Space: "private:adam"}, w.notes, w.queue); err == nil || len(hits) != 0 {
		t.Fatal(hits, err)
	}
}
