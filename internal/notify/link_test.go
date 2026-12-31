package notify_test

import (
	"strings"
	"testing"

	"familyhub/internal/famtest"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/todo"
)

// Z93: an address that opens on the Hub's own computer is no link for a phone.
// The message says where to look instead, and the Hub says so beforehand.
func TestPhoneGetsNoLinkThatOpensOnlyOnTheComputer(t *testing.T) {
	for _, c := range []struct {
		base    string
		private bool
		local   bool
	}{
		{"http://127.0.0.1:8470", true, true},
		{"http://127.0.0.1:8470", false, true},
		{"https://localhost:8470", true, true},
		{"http://[::1]:8470", false, true},
		{"https://hub.home.arpa:8470", true, false},
		{"http://192.168.1.20:8470", false, false},
	} {
		w := famtest.New(t, ops.NewCatalog(notify.Ops(), todo.Ops()))
		p := &phone{}
		w.Runner.Env.Push, w.Runner.Env.BaseURL = p, c.base
		var id string
		w.Must(w.Pool.QueryRow(t.Context(), `INSERT INTO objects(space_id,author_id,kind,module,title,quiet,created_at,updated_at)
			VALUES($1,$2,'probe','todo','Sonda',$3,now(),now()) RETURNING id`, w.Spaces["family"], w.IDs["adam"].Principal.ID, c.private).Scan(&id))
		_, err := w.Pool.Exec(t.Context(), `WITH v AS (INSERT INTO notify_devices(principal_id,service,name,created_at,verified_at,instance) VALUES($2,'mobile_app_x','x',$3,$3,'') RETURNING id),
			n AS (INSERT INTO notices(object_id,principal_id,kind,occurrence,key,at,exact,state,sent_at,created_at) VALUES($1,$2,'probe','','0',$3,true,'sent',$3,$3) RETURNING id),
			later AS (INSERT INTO notices(object_id,principal_id,kind,occurrence,key,at,exact,state,created_at) VALUES($1,$2,'probe','','1',$3::timestamptz+interval '1 day 7 seconds',true,'planned',$3))
			INSERT INTO deliveries(notice_id,at,channel,next_try,created_at) SELECT n.id,$3,v.id::text,$3,$3 FROM n, v`, id, w.IDs["adam"].Principal.ID, w.Clock())
		w.Must(err)
		w.Must((&notify.Worker{Runner: w.Runner}).Tick(t.Context()))
		if len(p.sent) != 1 {
			t.Fatalf("%s: sent %+v", c.base, p.sent)
		}
		m := p.sent[0]
		link := c.base + "/notices"
		if c.local {
			link = ""
		}
		if m.URL != link {
			t.Errorf("%s private=%v: link %q, want %q", c.base, c.private, m.URL, link)
		}
		if c.private {
			if strings.Contains(m.Body, "na počítači") != c.local || !strings.Contains(m.Body, "v Hubu") || strings.Contains(m.Body+m.Title, "Sonda") {
				t.Errorf("%s: private message %q %q", c.base, m.Title, m.Body)
			}
		} else if m.Title != "Sonda" {
			t.Errorf("%s: public message %q", c.base, m.Title)
		}

		setup := famtest.Do[notify.Setup](w, "adam", "notify_setup", famtest.Args{})
		var status notify.Planned
		w.Must(w.Runner.System(t.Context(), func(call *ops.Call) (err error) {
			call.ID = w.IDs["adam"]
			status, err = notify.Status(t.Context(), call, id)
			return err
		}))
		if (setup.LinkNotice != "") != c.local || strings.Contains(status.Warning, "nepovede") != c.local {
			t.Errorf("%s: told beforehand: setup %q, plan %q", c.base, setup.LinkNotice, status.Warning)
		}
	}
}
