package notify_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"familyhub/internal/famtest"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/todo"
)

type gatedPhone struct {
	sent  int
	first func() error // what the first request does
}

func (*gatedPhone) PushServices(context.Context) (ops.Phones, error) { return ops.Phones{}, nil }
func (p *gatedPhone) Push(context.Context, ops.PushMessage) error {
	p.sent++
	if p.first != nil {
		f := p.first
		p.first = nil
		return f()
	}
	return nil
}

// attempt has one delivery due for Adam's phone.
func attempt(t *testing.T, catalog *ops.Catalog) (w *famtest.World, p *gatedPhone, worker *notify.Worker, id string) {
	t.Helper()
	w = famtest.New(t, catalog)
	p = &gatedPhone{}
	w.Runner.Env.Push = p
	w.Must(w.Pool.QueryRow(t.Context(), `INSERT INTO objects(space_id,author_id,kind,module,title,created_at,updated_at)
		VALUES($1,$2,'probe','todo','Zubař',now(),now()) RETURNING id`, w.Spaces["family"], w.IDs["adam"].Principal.ID).Scan(&id))
	_, err := w.Pool.Exec(t.Context(), `WITH v AS (INSERT INTO notify_devices(principal_id,service,name,created_at,verified_at,instance)
			VALUES($2,'mobile_app_x','x',$3,$3,'') RETURNING id),
		n AS (INSERT INTO notices(object_id,principal_id,kind,occurrence,key,at,exact,state,sent_at,created_at)
			VALUES($1,$2,'probe','','0',$3,true,'sent',$3,$3) RETURNING id)
		INSERT INTO deliveries(notice_id,at,channel,next_try,created_at) SELECT n.id,$3,v.id::text,$3,$3 FROM n, v`,
		id, w.IDs["adam"].Principal.ID, w.Clock())
	w.Must(err)
	return w, p, &notify.Worker{Runner: w.Runner}, id
}

func claim(w *famtest.World, worker *notify.Worker) *notify.Delivery {
	d, _, err := worker.Claim(context.Background())
	w.Must(err)
	return d
}

func delivered(w *famtest.World) (state, token string, attempts int) {
	w.Must(w.Pool.QueryRow(context.Background(), `SELECT state, coalesce(encode(token_hash,'hex'),''), attempts FROM deliveries`).Scan(&state, &token, &attempts))
	return
}

// I2: a worker whose attempt was taken over changes nothing of the new one.
func TestOldAttemptLeavesTheNewOne(t *testing.T) {
	w, p, worker, id := attempt(t, ops.NewCatalog(notify.Ops(), todo.Ops()))
	old := claim(w, worker)
	_, err := w.Pool.Exec(t.Context(), `UPDATE objects SET title='Jinak', version=version+1 WHERE id=$1`, id)
	w.Must(err)
	w.Advance(3 * time.Minute)
	newer := claim(w, worker)
	_, token, _ := delivered(w)
	w.Must(worker.Send(t.Context(), old))
	if s, now, n := delivered(w); s != "sending" || now != token || n != 2 || p.sent != 0 {
		t.Errorf("after the old run: %s, same token %v, %d attempts, %d requests", s, now == token, n, p.sent)
	}
	w.Must(worker.Send(t.Context(), newer))
	if s, now, _ := delivered(w); s != "sent" || now != token || p.sent != 1 {
		t.Errorf("after the new run: %s, same token %v, %d requests", s, now == token, p.sent)
	}
}

// J3: a delivery on its way is not claimed again, however long its lease has
// been over, and its outcome is stored before anybody else may claim it.
func TestDeliveryOnItsWayIsNotClaimed(t *testing.T) {
	for name, outcome := range map[string]error{"delivered": nil, "failed": errors.New("lost")} {
		t.Run(name, func(t *testing.T) {
			w, p, worker, _ := attempt(t, ops.NewCatalog(notify.Ops(), todo.Ops()))
			old := claim(w, worker)
			_, token, _ := delivered(w)
			p.first = func() error {
				w.Advance(3 * time.Minute)
				if claim(w, worker) != nil {
					t.Error("claimed while on its way")
				}
				w.Must(worker.Tick(context.Background()))
				return outcome
			}
			w.Must(worker.Send(t.Context(), old))
			state, now, _ := delivered(w)
			if p.sent != 1 || outcome == nil && (state != "sent" || now != token) || outcome != nil && state != "planned" {
				t.Errorf("%s, same token %v, %d requests", state, now == token, p.sent)
			}
		})
	}
}
