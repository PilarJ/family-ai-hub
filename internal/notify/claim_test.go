package notify_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/todo"

	"github.com/jackc/pgx/v5"
)

type phone struct{ sent []ops.PushMessage }

func (*phone) PushServices(context.Context) (ops.Phones, error) { return ops.Phones{}, nil }
func (p *phone) Push(_ context.Context, m ops.PushMessage) error {
	p.sent = append(p.sent, m)
	return nil
}

// during runs once in the middle of putting a message together.
var during func()

func init() {
	core.Register(core.Kind{Name: "probe", Module: domain.ModTodo, Label: "Sonda", URL: "/", Tool: "todo_get"})
	notify.Register("probe", notify.Source{Text: func(ctx context.Context, c *ops.Call, n notify.Notice) (m notify.Message, ok bool, err error) {
		if during != nil {
			during()
			during = nil
		}
		err = c.Tx.QueryRow(ctx, `SELECT o.title FROM objects o WHERE o.id=@id AND `+core.Visible("o"),
			core.Args(c, pgx.NamedArgs{"id": n.ObjectID})).Scan(&m.Title)
		if errors.Is(err, pgx.ErrNoRows) {
			return m, false, nil
		}
		m.Public = true
		return m, err == nil, err
	}})
}

// A message and the version its button belongs to are of one moment.
func TestMessageAndItsVersionAgree(t *testing.T) {
	w := famtest.New(t, ops.NewCatalog(notify.Ops(), todo.Ops()))
	p := &phone{}
	w.Runner.Env.Push = p
	var id string
	w.Must(w.Pool.QueryRow(t.Context(), `INSERT INTO objects(space_id,author_id,kind,module,title,created_at,updated_at)
		VALUES($1,$2,'probe','todo','Před',now(),now()) RETURNING id`, w.Spaces["family"], w.IDs["adam"].Principal.ID).Scan(&id))
	_, err := w.Pool.Exec(t.Context(), `WITH v AS (INSERT INTO notify_devices(principal_id,service,name,created_at,verified_at,instance) VALUES($2,'mobile_app_x','x',$3,$3,'') RETURNING id),
		n AS (INSERT INTO notices(object_id,principal_id,kind,occurrence,key,at,exact,state,sent_at,created_at) VALUES($1,$2,'probe','','0',$3,true,'sent',$3,$3) RETURNING id)
		INSERT INTO deliveries(notice_id,at,channel,next_try,created_at) SELECT n.id,$3,v.id::text,$3,$3 FROM n, v`, id, w.IDs["adam"].Principal.ID, w.Clock())
	w.Must(err)
	during = func() {
		_, err := w.Pool.Exec(t.Context(), `UPDATE objects SET title='Po', version=version+1 WHERE id=$1`, id)
		w.Must(err)
	}
	w.Must((&notify.Worker{Runner: w.Runner}).Tick(t.Context()))
	var same bool
	w.Must(w.Pool.QueryRow(t.Context(), `SELECT d.record_version=o.version FROM deliveries d, objects o WHERE o.id=$1`, id).Scan(&same))
	if len(p.sent) != 1 || p.sent[0].Title != "Po" || !same {
		t.Errorf("sent %+v, the version agrees: %v", p.sent, same)
	}
}

// C9: the calendar of an event marked sensitive while the message is put
// together: the phone gets the general sentence only.
func TestContainerMarkedSensitiveMeanwhile(t *testing.T) {
	w := famtest.New(t, ops.NewCatalog(notify.Ops(), todo.Ops()))
	p := &phone{}
	w.Runner.Env.Push = p
	var box, id string
	insert := `INSERT INTO objects(space_id,author_id,kind,module,title,container_id,created_at,updated_at)
		VALUES($1,$2,'probe','todo',$3,$4,now(),now()) RETURNING id`
	w.Must(w.Pool.QueryRow(t.Context(), insert, w.Spaces["family"], w.IDs["adam"].Principal.ID, "Obal", nil).Scan(&box))
	w.Must(w.Pool.QueryRow(t.Context(), insert, w.Spaces["family"], w.IDs["adam"].Principal.ID, "Lékař", box).Scan(&id))
	_, err := w.Pool.Exec(t.Context(), `WITH v AS (INSERT INTO notify_devices(principal_id,service,name,created_at,verified_at,instance) VALUES($2,'mobile_app_x','x',$3,$3,'') RETURNING id),
		n AS (INSERT INTO notices(object_id,principal_id,kind,occurrence,key,at,exact,state,sent_at,created_at) VALUES($1,$2,'probe','','0',$3,true,'sent',$3,$3) RETURNING id)
		INSERT INTO deliveries(notice_id,at,channel,next_try,created_at) SELECT n.id,$3,v.id::text,$3,$3 FROM n, v`, id, w.IDs["adam"].Principal.ID, w.Clock())
	w.Must(err)
	during = func() {
		_, err := w.Pool.Exec(t.Context(), `UPDATE objects SET quiet=true, version=version+1 WHERE id=$1`, box)
		w.Must(err)
	}
	w.Must((&notify.Worker{Runner: w.Runner}).Tick(t.Context()))
	if len(p.sent) != 1 || strings.Contains(p.sent[0].Title+p.sent[0].Body, "Lékař") {
		t.Errorf("sent %+v", p.sent)
	}
}
