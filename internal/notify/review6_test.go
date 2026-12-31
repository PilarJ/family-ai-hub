package notify_test

// Faults found by the sixth review.

import (
	"context"
	"testing"
	"time"

	"familyhub/internal/db"
	"familyhub/internal/famtest"
	"familyhub/internal/identity"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/todo"

	"github.com/jackc/pgx/v5"
)

// slowPhone holds every message until it is let go.
type slowPhone struct {
	phone
	entered, gate chan struct{}
}

func (p *slowPhone) Push(ctx context.Context, m ops.PushMessage) error {
	p.entered <- struct{}{}
	<-p.gate
	return p.phone.Push(ctx, m)
}

// planned has one reminder of a family record waiting for Bára's phone.
func planned(t *testing.T) (w *famtest.World, device string) {
	t.Helper()
	w = famtest.New(t, ops.NewCatalog(notify.Ops(), todo.Ops()))
	var id string
	w.Must(w.Pool.QueryRow(t.Context(), `INSERT INTO objects(space_id,author_id,kind,module,title,created_at,updated_at)
		VALUES($1,$2,'probe','todo','Zubař',now(),now()) RETURNING id`, w.Spaces["family"], w.IDs["adam"].Principal.ID).Scan(&id))
	w.Must(w.Pool.QueryRow(t.Context(), `INSERT INTO notify_devices(principal_id,service,name,created_at,verified_at,instance)
		VALUES($1,'mobile_app_x','x',$2,$2,'') RETURNING id`, w.IDs["bara"].Principal.ID, w.Clock()).Scan(&device))
	_, err := w.Pool.Exec(t.Context(), `WITH n AS (INSERT INTO notices(object_id,principal_id,kind,occurrence,key,at,exact,state,sent_at,created_at)
			VALUES($1,$2,'probe','','0',$3,true,'sent',$3,$3) RETURNING id)
		INSERT INTO deliveries(notice_id,at,channel,next_try,created_at) SELECT id,$3,$4,$3,$3 FROM n`,
		id, w.IDs["bara"].Principal.ID, w.Clock(), device)
	w.Must(err)
	return w, device
}

func leave(w *famtest.World) error {
	ctx := context.Background()
	return pgx.BeginFunc(ctx, w.Pool, func(tx pgx.Tx) error {
		if err := db.LockWithdrawals(ctx, tx); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE memberships SET revoked_at=now() WHERE space_id=$1 AND principal_id=$2`,
			w.Spaces["family"], w.IDs["bara"].Principal.ID)
		return err
	})
}

// H10: what was taken away between the preparation and the request is seen.
func TestWithdrawnBeforeTheRequest(t *testing.T) {
	for name, withdraw := range map[string]func(w *famtest.World, device string) error{
		"membership": func(w *famtest.World, _ string) error { return leave(w) },
		"phone": func(w *famtest.World, device string) error {
			_, err := notifyOp(w, "notify_device_remove", device)
			return err
		},
		"account": func(w *famtest.World, _ string) error {
			return identity.New(w.Pool).SetPrincipalStatus(context.Background(), nil, "bara", "disabled")
		},
	} {
		t.Run(name, func(t *testing.T) {
			w, device := planned(t)
			p := &phone{}
			w.Runner.Env.Push = p
			// Runs while the message is put together, before the request.
			during = func() { w.Must(withdraw(w, device)) }
			w.Must((&notify.Worker{Runner: w.Runner}).Tick(t.Context()))
			if len(p.sent) != 0 {
				t.Errorf("sent %+v", p.sent)
			}
		})
	}
}

func notifyOp(w *famtest.World, op, device string) (any, error) {
	return famtest.Try[any](w, "bara", op, famtest.Args{"id": device})
}

// H10: a withdrawal is confirmed only once the request under way is over.
func TestWithdrawalWaitsForThePhone(t *testing.T) {
	for name, withdraw := range map[string]func(w *famtest.World, device string) error{
		"membership": func(w *famtest.World, _ string) error { return leave(w) },
		"phone": func(w *famtest.World, device string) error {
			_, err := notifyOp(w, "notify_device_remove", device)
			return err
		},
		"account": func(w *famtest.World, _ string) error {
			return identity.New(w.Pool).SetPrincipalStatus(context.Background(), nil, "bara", "disabled")
		},
	} {
		t.Run(name, func(t *testing.T) {
			w, device := planned(t)
			p := &slowPhone{entered: make(chan struct{}, 1), gate: make(chan struct{})}
			w.Runner.Env.Push = p
			var tick, taken error
			sent, withdrawn := make(chan struct{}), make(chan struct{})
			go func() { tick = (&notify.Worker{Runner: w.Runner}).Tick(context.Background()); close(sent) }()
			<-p.entered
			go func() { taken = withdraw(w, device); close(withdrawn) }()
			for waiting := 0; waiting == 0; time.Sleep(10 * time.Millisecond) {
				select {
				case <-withdrawn:
					close(p.gate)
					t.Fatal("confirmed while a message was on its way")
				default:
				}
				w.Must(w.Pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`).Scan(&waiting))
			}
			close(p.gate)
			<-sent
			<-withdrawn
			w.Must(tick)
			w.Must(taken)
		})
	}
}

// H10: while a withdrawal is under way a message is put off and costs no attempt.
func TestMessageIsPutOffForAWithdrawal(t *testing.T) {
	w, _ := planned(t)
	p := &phone{}
	w.Runner.Env.Push = p
	tx, err := w.Pool.Begin(t.Context())
	w.Must(err)
	defer tx.Rollback(context.Background()) //nolint:errcheck
	w.Must(db.LockWithdrawals(t.Context(), tx))
	worker := &notify.Worker{Runner: w.Runner}
	for range 7 { // more than the attempts allowed
		w.Must(worker.Tick(t.Context()))
		w.Advance(2 * time.Minute)
	}
	if len(p.sent) != 0 {
		t.Fatalf("sent %+v", p.sent)
	}
	w.Must(tx.Commit(t.Context()))
	w.Must(worker.Tick(t.Context()))
	if len(p.sent) != 1 {
		t.Errorf("sent %+v", p.sent)
	}
}
