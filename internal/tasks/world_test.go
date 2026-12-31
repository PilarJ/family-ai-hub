package tasks

import (
	"context"
	"errors"
	"testing"

	"familyhub/internal/db/dbtest"
	"familyhub/internal/domain"

	"github.com/jackc/pgx/v5/pgxpool"
)

var ctx = context.Background()

// world is a small family: anna administers the home, petr only reads it, eva
// has no home role.
type world struct {
	t      *testing.T
	pool   *pgxpool.Pool
	s      *Service
	spaces map[string]domain.Space
	people map[string]domain.Principal
	roles  map[string]map[string]domain.Role
}

func newWorld(t *testing.T) *world {
	t.Helper()
	pool := dbtest.New(t)
	w := &world{t: t, pool: pool, s: New(Config{Pool: pool, SecretKey: []byte("0123456789abcdef0123456789abcdef")}),
		spaces: map[string]domain.Space{}, people: map[string]domain.Principal{},
		roles: map[string]map[string]domain.Role{
			"anna":  {"private:anna": domain.RoleOwner, "parents": domain.RoleParent, "family": domain.RoleParent, "home": domain.RoleHomeAdmin},
			"petr":  {"private:petr": domain.RoleOwner, "parents": domain.RoleParent, "family": domain.RoleParent, "home": domain.RoleHomeReader},
			"eva":   {"private:eva": domain.RoleOwner, "family": domain.RoleParent},
			"kid":   {"private:kid": domain.RoleOwner, "family": domain.RoleMember},
			"voice": {"family": domain.RoleVoice},
		}}
	for _, sp := range []struct{ slug, kind string }{
		{"private:anna", "private"}, {"private:petr", "private"}, {"private:eva", "private"}, {"private:kid", "private"},
		{"parents", "parents"}, {"family", "family"}, {"home", "home"},
	} {
		s := domain.Space{Slug: sp.slug, Kind: domain.SpaceKind(sp.kind)}
		w.must(pool.QueryRow(ctx, `INSERT INTO spaces(kind,slug,name) VALUES($1,$2,$2) RETURNING id`, sp.kind, sp.slug).Scan(&s.ID))
		w.spaces[sp.slug] = s
	}
	for name, roles := range w.roles {
		p := domain.Principal{Name: name, DisplayName: name, Kind: "human", Profile: domain.ProfileAdult, Status: "active"}
		if name == "kid" {
			p.Profile = domain.ProfileChild
		}
		if name == "voice" {
			p.Profile = domain.ProfileVoice
		}
		w.must(pool.QueryRow(ctx, `INSERT INTO principals(kind,profile,name,display_name) VALUES('human',$1,$2,$2) RETURNING id`,
			p.Profile, name).Scan(&p.ID))
		w.people[name] = p
		for slug, role := range roles {
			w.exec(`INSERT INTO memberships(space_id,principal_id,role) VALUES($1,$2,$3)`, w.spaces[slug].ID, p.ID, role)
		}
	}
	return w
}

func (w *world) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) exec(sql string, args ...any) {
	w.t.Helper()
	_, err := w.pool.Exec(ctx, sql, args...)
	w.must(err)
}

func (w *world) count(sql string, args ...any) (n int) {
	w.t.Helper()
	w.must(w.pool.QueryRow(ctx, sql, args...).Scan(&n))
	return n
}

func (w *world) as(name string, kind domain.ConnectionKind) *domain.Identity {
	id := &domain.Identity{Principal: w.people[name], ConnectionKind: kind}
	for slug, role := range w.roles[name] {
		id.Access = append(id.Access, domain.Access{Space: w.spaces[slug], Role: role})
	}
	return id
}

func (w *world) pat(name string) *domain.Identity     { return w.as(name, domain.ConnPAT) }
func (w *world) session(name string) *domain.Identity { return w.as(name, domain.ConnSession) }

func (w *world) node(name, kind, queue string, opts ...func(*domain.Node)) *domain.Node {
	w.t.Helper()
	n := domain.Node{Name: name, Kind: kind, Engine: domain.EngineLocal, Queues: []string{queue},
		Operations: []domain.Operation{domain.OpPropose}}
	if kind == "applier" {
		n.Operations = []domain.Operation{domain.OpApply}
	}
	for _, o := range opts {
		o(&n)
	}
	if requiresCloud(n.Kind, n.Queues) { // code work only runs with the owner's cloud consent
		n.Engine = domain.EngineCloud
		w.exec(`UPDATE spaces SET cloud_consent=true WHERE kind='private'`)
	}
	_, token, err := w.s.CreateNode(ctx, n)
	w.must(err)
	out, err := w.s.AuthenticateNode(ctx, token)
	w.must(err)
	return out
}

func input(typ, space, key string) domain.TaskInput {
	return domain.TaskInput{Type: typ, Space: space, Instruction: "Uprav ohřev vody " + key, IdempotencyKey: key}
}

func (w *world) create(who string, in domain.TaskInput) domain.Task {
	w.t.Helper()
	t, _, err := w.s.Create(ctx, w.pat(who), in)
	w.must(err)
	return t
}

func (w *world) haTask(key string) domain.Task {
	return w.create("anna", input(domain.TaskHAPropose, "home", key))
}

func (w *world) claim(n *domain.Node) *domain.Assignment {
	w.t.Helper()
	a, err := w.s.Claim(ctx, n, domain.ClaimRequest{Version: "test", Engine: n.Engine})
	w.must(err)
	return a
}

func (w *world) mustClaim(n *domain.Node) *domain.Assignment {
	w.t.Helper()
	a := w.claim(n)
	if a == nil {
		w.t.Fatal("expected an assignment")
	}
	return a
}

func (w *world) get(who, id string) domain.Task {
	w.t.Helper()
	t, err := w.s.Get(ctx, w.session(who), id)
	w.must(err)
	return t
}

func (w *world) state(id string, want domain.TaskState) {
	w.t.Helper()
	var got domain.TaskState
	w.must(w.pool.QueryRow(ctx, `SELECT state FROM tasks WHERE id=$1`, id).Scan(&got))
	if got != want {
		w.t.Fatalf("state = %s, want %s", got, want)
	}
}

func (w *world) expireLease(id string) {
	w.exec(`UPDATE tasks SET lease_until=clock_timestamp()-interval '1 second' WHERE id=$1`, id)
}

func ptr(s string) *string { return &s }

func goodFiles() []domain.FileChange {
	return []domain.FileChange{{Path: "automations.yaml", Before: ptr("delay: 10\n"), After: ptr("delay: 20\n")}}
}

func proposal(lease string, files []domain.FileChange) domain.WorkResult {
	return domain.WorkResult{LeaseID: lease, Outcome: domain.OutcomeProposal, Summary: "delší prodleva",
		Validation: &domain.Validation{OK: true, Checks: []domain.Check{{Name: "yaml", OK: true}}}, Files: files}
}

// proposed brings a new HA task to awaiting_approval.
func (w *world) proposed(worker *domain.Node, key string) domain.Task {
	w.t.Helper()
	task := w.haTask(key)
	a := w.mustClaim(worker)
	if a.TaskID != task.ID {
		w.t.Fatal("claimed another task")
	}
	w.must(w.s.Complete(ctx, worker, a.TaskID, proposal(a.LeaseID, goodFiles())))
	return w.get("anna", task.ID)
}

func (w *world) approve(task domain.Task) {
	w.t.Helper()
	_, err := w.s.Decide(ctx, w.session("anna"), task.Proposal.ID, task.Proposal.Fingerprint, true)
	w.must(err)
}

func wantErr(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("error = %v, want %v", got, want)
	}
}
