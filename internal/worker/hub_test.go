package worker_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"familyhub/internal/db/dbtest"
	"familyhub/internal/domain"
	"familyhub/internal/httpapi"
	"familyhub/internal/tasks"
	"familyhub/internal/worker"
)

// lapsing runs once while the applier prepares, before its first write.
type lapsing struct {
	worker.Verifier
	once atomic.Pointer[func()]
}

func (l *lapsing) Check(ctx context.Context) error {
	if f := l.once.Swap(nil); f != nil {
		(*f)()
	}
	return l.Verifier.Check(ctx)
}

// The workers against the real queue and worker API: propose, approve, apply.
func TestAgainstHub(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool := dbtest.New(t)
	queue := tasks.New(tasks.Config{Pool: pool, SecretKey: []byte("0123456789abcdef0123456789abcdef"), Demo: true})

	var space, person string
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(pool.QueryRow(ctx, `INSERT INTO spaces(kind,slug,name) VALUES('home','home','home') RETURNING id`).Scan(&space))
	must(pool.QueryRow(ctx, `INSERT INTO principals(kind,profile,name,display_name) VALUES('human','adult','anna','Anna') RETURNING id`).Scan(&person))
	_, err := pool.Exec(ctx, `INSERT INTO memberships(space_id,principal_id,role) VALUES($1,$2,'home_admin')`, space, person)
	must(err)
	who := func(kind domain.ConnectionKind) *domain.Identity {
		return &domain.Identity{
			Principal:      domain.Principal{ID: person, Name: "anna", Profile: domain.ProfileAdult, Status: "active"},
			ConnectionKind: kind,
			Access:         []domain.Access{{Space: domain.Space{ID: space, Kind: domain.SpaceHome, Slug: "home"}, Role: domain.RoleHomeAdmin}},
		}
	}

	srv := httptest.NewServer(httpapi.NewPrivate(httpapi.Deps{Work: queue, BaseURL: "http://127.0.0.1", Demo: true}))
	defer srv.Close()

	dir := t.TempDir()
	must(os.CopyFS(dir, os.DirFS("../../config/demo")))
	policy := worker.NewPolicy(nil, nil).WithAutoApply(worker.DemoAutoEntities)
	preparing := &lapsing{Verifier: &worker.DemoVerifier{Dir: dir}}
	applier, err := worker.NewApplier(dir, t.TempDir(), policy, preparing)
	must(err)
	start := func(name, kind string, op domain.Operation, h worker.Handler) {
		_, token, err := queue.CreateNode(ctx, domain.Node{Name: name, Kind: kind, Engine: domain.EngineLocal,
			Queues: []string{"home"}, Operations: []domain.Operation{op}})
		must(err)
		client, err := worker.NewClient(srv.URL, token)
		must(err)
		loop := &worker.Loop{Client: client, Handler: h, Version: "test", Engine: domain.EngineLocal, Idle: 20 * time.Millisecond, Heartbeat: 50 * time.Millisecond}
		done := make(chan struct{})
		go func() { defer close(done); _ = loop.Run(ctx) }()
		t.Cleanup(func() { cancel(); <-done })
	}
	start("sim", "simulator", domain.OpPropose, (&worker.Simulator{Dir: dir, Policy: policy, SlowDelay: 200 * time.Millisecond}).Handle)
	start("applier", "applier", domain.OpApply, applier.Handle)

	wait := func(id string, want domain.TaskState) domain.Task {
		t.Helper()
		var task domain.Task
		for range 500 {
			task, err = queue.Get(ctx, who(domain.ConnPAT), id)
			must(err)
			if task.State == want {
				return task
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("task is %s (%s), want %s", task.State, task.ErrorMessage, want)
		return task
	}
	create := func(key, instruction string) domain.Task {
		task, _, err := queue.Create(ctx, who(domain.ConnPAT), domain.TaskInput{Type: domain.TaskHAPropose, Space: "home",
			Instruction: instruction, IdempotencyKey: key})
		must(err)
		return task
	}
	heater := func() string {
		raw, err := os.ReadFile(filepath.Join(dir, "automations.yaml"))
		must(err)
		return string(raw)
	}

	wait(create("k-invalid", "uprav [demo:invalid]").ID, domain.StateFailed)

	for _, c := range []struct {
		key, instruction string
		end              domain.TaskState
		changes          bool
	}{
		{"k-rollback", "uprav [demo:apply-fail]", domain.StateFailed, false},
		{"k-broken", "uprav [demo:rollback-fail]", domain.StateRollbackRequired, false},
		{"k-good", "uprav ohřev [demo:slow]", domain.StateVerified, true},
	} {
		before := heater()
		task := wait(create(c.key, c.instruction).ID, domain.StateAwaitingApproval)
		if heater() != before {
			t.Fatal("changed without approval")
		}
		_, err := queue.Decide(ctx, who(domain.ConnSession), task.Proposal.ID, task.Proposal.Fingerprint, true)
		must(err)
		wait(task.ID, c.end)
		if (heater() != before) != c.changes {
			t.Fatalf("%s: unexpected configuration", c.key)
		}
	}

	// N4: the decision lapses while the backup is being prepared.
	before := heater()
	for i, lapse := range []string{
		`UPDATE approvals SET expires_at=now()-interval '1 second'`,
		`UPDATE memberships SET role='home_reader' WHERE role='home_admin'`,
	} {
		task := wait(create(fmt.Sprintf("k-lapse-%d", i), "uprav ohřev").ID, domain.StateAwaitingApproval)
		change := func() {
			if _, err := pool.Exec(ctx, lapse); err != nil {
				t.Error(err)
			}
		}
		preparing.once.Store(&change)
		_, err := queue.Decide(ctx, who(domain.ConnSession), task.Proposal.ID, task.Proposal.Fingerprint, true)
		must(err)
		ended := 0
		for range 500 {
			must(pool.QueryRow(ctx, `SELECT count(*) FROM task_events WHERE task_id=$1
				AND from_state='applying' AND to_state='awaiting_approval'`, task.ID).Scan(&ended))
			if ended > 0 {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if ended != 1 || heater() != before {
			t.Fatalf("%s: returned %d times, written: %v", lapse, ended, heater() != before)
		}
	}
}
