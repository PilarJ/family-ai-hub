package httpapi

import (
	"context"
	"strings"
	"testing"

	"familyhub/internal/db/dbtest"
)

func TestDBMetrics(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `WITH p AS (INSERT INTO principals(kind,profile,name,display_name) VALUES('human','adult','a','A') RETURNING id),
		s AS (INSERT INTO spaces(kind,slug,name) VALUES('private','private:a','x') RETURNING id)
		INSERT INTO tasks(space_id,requester_id,type,queue,target,instruction,state,idempotency_key,request_hash,deadline,created_at,started_at)
		SELECT s.id, p.id, 'text.summarize','text','t','i',v.state,v.key,'\x00',now(),now() - interval '10 seconds',v.started
		FROM p, s, (VALUES ('queued','k1',NULL::timestamptz), ('running','k2',now() - interval '8 seconds')) v(state,key,started)`); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := DBMetrics(pool)(ctx, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`hubd_tasks{state="queued"} 1`, `hubd_tasks{state="running"} 1`,
		"hubd_task_queue_wait_seconds_count 1\n", "hubd_task_queue_wait_seconds_sum 2", "hubd_task_queue_oldest_seconds 1",
		`hubd_db_pool_connections{state="max"} 10`} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q:\n%s", want, out.String())
		}
	}
}
