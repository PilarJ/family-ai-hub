// Package famtest is a made-up household for the tests of the family modules:
// real PostgreSQL, a clock the test moves, and every kind of account.
package famtest

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"familyhub/internal/db/dbtest"
	"familyhub/internal/domain"
	"familyhub/internal/ops"

	"github.com/jackc/pgx/v5/pgxpool"
)

// World has adam (parent, owner of the installation), bara (parent), dite (a
// child), cizi (an adult without the family), hlas (shared microphone) and
// panel (wall panel). Spaces: family, rodice (parents) and private:NAME.
type World struct {
	T      testing.TB
	Pool   *pgxpool.Pool
	Runner *ops.Runner
	IDs    map[string]*domain.Identity
	Spaces map[string]string // slug -> id

	mu  sync.Mutex
	now time.Time
}

var Prague = func() *time.Location {
	l, err := time.LoadLocation("Europe/Prague")
	if err != nil {
		panic(err)
	}
	return l
}()

// New starts at Wednesday 30 December 2026, 19:00 in Prague, with every module
// of the catalog on.
func New(t testing.TB, catalog *ops.Catalog) *World {
	t.Helper()
	w := &World{T: t, Pool: dbtest.New(t), IDs: map[string]*domain.Identity{}, Spaces: map[string]string{}}
	w.SetClock("2026-12-30 19:00")
	w.Runner = ops.NewRunner(&ops.Env{Pool: w.Pool, Location: Prague, FilesKey: []byte("0123456789abcdef0123456789abcdef"),
		BaseURL: "http://127.0.0.1:8470", Clock: w.Clock}, catalog)
	ctx := context.Background()
	kinds := map[string]domain.SpaceKind{"family": domain.SpaceFamily, "rodice": domain.SpaceParents}
	person := func(name, display string, kind string, profile domain.Profile, owner bool, roles map[string]domain.Role) {
		id := &domain.Identity{ConnectionKind: domain.ConnSession,
			Principal: domain.Principal{Name: name, DisplayName: display, Kind: kind, Profile: profile, IsOwner: owner, Status: "active"}}
		w.Must(w.Pool.QueryRow(ctx, `INSERT INTO principals(kind,profile,name,display_name,is_owner) VALUES($1,$2,$3,$4,$5) RETURNING id`,
			kind, profile, name, display, owner).Scan(&id.Principal.ID))
		for slug, role := range roles {
			k, shared := kinds[slug]
			if !shared {
				k = domain.SpacePrivate
			}
			if w.Spaces[slug] == "" {
				var sid string
				w.Must(w.Pool.QueryRow(ctx, `INSERT INTO spaces(kind,slug,name) VALUES($1,$2,$2) RETURNING id`, k, slug).Scan(&sid))
				w.Spaces[slug] = sid
			}
			_, err := w.Pool.Exec(ctx, `INSERT INTO memberships(space_id,principal_id,role) VALUES($1,$2,$3)`, w.Spaces[slug], id.Principal.ID, role)
			w.Must(err)
			id.Access = append(id.Access, domain.Access{Space: domain.Space{ID: w.Spaces[slug], Kind: k, Slug: slug, Name: slug}, Role: role})
		}
		w.IDs[name] = id
	}
	adult, child := domain.ProfileAdult, domain.ProfileChild
	person("adam", "Adam", "human", adult, true, map[string]domain.Role{"private:adam": domain.RoleOwner, "family": domain.RoleParent, "rodice": domain.RoleParent})
	person("bara", "Bára", "human", adult, false, map[string]domain.Role{"private:bara": domain.RoleOwner, "family": domain.RoleParent, "rodice": domain.RoleParent})
	person("dite", "Dítě", "human", child, false, map[string]domain.Role{"private:dite": domain.RoleOwner, "family": domain.RoleMember})
	person("cizi", "Cizí", "human", adult, false, map[string]domain.Role{"private:cizi": domain.RoleOwner})
	person("hlas", "Kuchyň", "service", domain.ProfileVoice, false, map[string]domain.Role{"family": domain.RoleVoice})
	person("panel", "Panel", "service", domain.ProfilePanel, false, map[string]domain.Role{"family": domain.RolePanel})
	all := map[string]bool{}
	for _, m := range domain.Modules {
		all[m.Key] = true
	}
	_, err := w.Pool.Exec(ctx, `INSERT INTO settings(key,value) VALUES('modules',$1)`, all)
	w.Must(err)
	// A regular job that fails is only logged, so every test looks for it.
	pool := w.Pool // a test may put another one in
	t.Cleanup(func() {
		var failed string
		if err := pool.QueryRow(ctx, `SELECT coalesce(string_agg(name||': '||last_error,', '),'') FROM jobs WHERE last_error<>''`).Scan(&failed); err != nil {
			t.Error("jobs:", err)
		} else if failed != "" {
			t.Error("regular jobs failed: ", failed)
		}
	})
	return w
}

func (w *World) Must(err error) {
	w.T.Helper()
	if err != nil {
		w.T.Fatal(err)
	}
}

// Clock is the time of the household.
func (w *World) Clock() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.now
}

// SetClock takes a local time in Prague, "2026-12-30 21:59".
func (w *World) SetClock(local string) {
	w.T.Helper()
	t := Local(w.T, local)
	w.mu.Lock()
	w.now = t
	w.mu.Unlock()
}

func (w *World) Advance(d time.Duration) {
	w.mu.Lock()
	w.now = w.now.Add(d)
	w.mu.Unlock()
}

func Local(t testing.TB, local string) time.Time {
	t.Helper()
	v, err := time.ParseInLocation("2006-01-02 15:04", local, Prague)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// Args are parameters as a client sends them.
type Args = map[string]any

// Try runs an operation the way MCP and REST do, through JSON.
func Try[Out any](w *World, who, op string, args Args) (Out, error) {
	w.T.Helper()
	var out Out
	raw, err := json.Marshal(args)
	w.Must(err)
	res, err := w.Runner.Do(context.Background(), w.IDs[who], op, raw)
	if err != nil {
		return out, err
	}
	raw, err = json.Marshal(res.Data)
	w.Must(err)
	w.Must(json.Unmarshal(raw, &out))
	return out, nil
}

// Do is Try that must succeed.
func Do[Out any](w *World, who, op string, args Args) Out {
	w.T.Helper()
	out, err := Try[Out](w, who, op, args)
	if err != nil {
		w.T.Fatalf("%s as %s: %v", op, who, err)
	}
	return out
}

// Refused checks that an operation fails with the given public error.
func (w *World) Refused(who, op string, args Args, want *domain.Error) {
	w.T.Helper()
	_, err := Try[any](w, who, op, args)
	var got *domain.Error
	if !errors.As(err, &got) || got.Code != want.Code {
		w.T.Fatalf("%s as %s: got %v, want %s", op, who, err, want.Code)
	}
}

// Publish lets a shared device show a module of the family.
func (w *World) Publish(device, module string) {
	w.T.Helper()
	_, err := w.Pool.Exec(context.Background(), `INSERT INTO publications(principal_id,module,created_by) VALUES($1,$2,$3) ON CONFLICT DO NOTHING`,
		w.IDs[device].Principal.ID, module, w.IDs["adam"].Principal.ID)
	w.Must(err)
}

// AddChild gives the household another child, for tests of what siblings see.
func (w *World) AddChild(name, display string) {
	w.T.Helper()
	ctx := context.Background()
	id := &domain.Identity{ConnectionKind: domain.ConnSession,
		Principal: domain.Principal{Name: name, DisplayName: display, Kind: "human", Profile: domain.ProfileChild, Status: "active"}}
	w.Must(w.Pool.QueryRow(ctx, `INSERT INTO principals(kind,profile,name,display_name) VALUES('human','child',$1,$2) RETURNING id`,
		name, display).Scan(&id.Principal.ID))
	var private string
	w.Must(w.Pool.QueryRow(ctx, `INSERT INTO spaces(kind,slug,name) VALUES('private',$1,$1) RETURNING id`, "private:"+name).Scan(&private))
	w.Spaces["private:"+name] = private
	for _, a := range []domain.Access{
		{Space: domain.Space{ID: private, Kind: domain.SpacePrivate, Slug: "private:" + name, Name: "private:" + name}, Role: domain.RoleOwner},
		{Space: domain.Space{ID: w.Spaces["family"], Kind: domain.SpaceFamily, Slug: "family", Name: "family"}, Role: domain.RoleMember},
	} {
		_, err := w.Pool.Exec(ctx, `INSERT INTO memberships(space_id,principal_id,role) VALUES($1,$2,$3)`, a.Space.ID, id.Principal.ID, a.Role)
		w.Must(err)
		id.Access = append(id.Access, a)
	}
	w.IDs[name] = id
}
