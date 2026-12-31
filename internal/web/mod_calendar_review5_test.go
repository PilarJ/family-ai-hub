package web

// Findings of the fifth review of M6–M15: G3 and G8.

import (
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"familyhub/internal/famtest"
	"familyhub/internal/todo"
)

// G3: the term the form showed is checked where it is taken over from the task,
// not a moment before; a form sent again is answered as before.
func TestBlockedTimeTakesTheTermThatWasShown(t *testing.T) {
	a, w := moduleApp(t)
	tk := famtest.Do[todo.Saved](w, "adam", "todo_create", famtest.Args{"title": "Daně", "due": "2027-01-02T10:00"})
	send := func(key string) *httptest.ResponseRecorder {
		return a.post("adam", "/events", "todo_id", tk.ID, "title", "Daně", "target", "space:private:adam",
			"date", "2027-01-02", "time", "10:00", "shown", "2027-01-02T10:00", "key", key)
	}
	count := func() (n int) {
		w.Must(w.Pool.QueryRow(t.Context(), `SELECT count(*) FROM events`).Scan(&n))
		return n
	}
	move := func(due string) {
		tk = famtest.Do[todo.Saved](w, "adam", "todo_update", famtest.Args{"id": tk.ID, "version": tk.Version, "due": due})
	}

	// The writing waits for the same key held here, the task moves meanwhile.
	held, err := w.Pool.Begin(t.Context())
	w.Must(err)
	defer func() { _ = held.Rollback(t.Context()) }()
	var pid int
	w.Must(held.QueryRow(t.Context(), `SELECT pg_backend_pid()`).Scan(&pid))
	_, err = held.Exec(t.Context(), `INSERT INTO op_requests(principal_id,op,request_key,request_hash,created_at)
		VALUES($1,'event_create','g3','x',now())`, w.IDs["adam"].Principal.ID)
	w.Must(err)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- send("g3") }()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		var blocked bool
		w.Must(w.Pool.QueryRow(t.Context(), `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&blocked))
		if blocked {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the request does not wait")
		}
	}
	move("2027-01-02T11:00")
	w.Must(held.Rollback(t.Context()))
	a.status(<-done, http.StatusConflict)
	if count() != 0 {
		t.Fatal("made with a term the form did not show")
	}

	move("2027-01-02T10:00")
	a.status(send("g3-again"), http.StatusSeeOther)
	move("2027-01-02T12:00")
	a.status(send("g3-again"), http.StatusSeeOther)
	if n := count(); n != 1 {
		t.Fatalf("%d events", n)
	}
}

// G8: long events of many series make hundreds of thousands of occurrences in a
// month; the page must not hold them all.
func TestMonthOfLongSeriesStaysSmall(t *testing.T) {
	a, w := moduleApp(t)
	a.status(a.post("adam", "/events", "title", "Turnus", "target", "space:family", "date", "2025-12-01", "end_date", "2026-12-01",
		"repeat", "daily", "key", "one"), http.StatusSeeOther)
	_, err := w.Pool.Exec(t.Context(), `WITH one AS (SELECT e.*,o.kind,o.module,o.space_id,o.author_id,o.container_id,o.title
			FROM events e JOIN objects o ON o.id=e.object_id LIMIT 1),
		new AS (INSERT INTO objects(kind,module,space_id,author_id,container_id,title)
			SELECT kind,module,space_id,author_id,container_id,title FROM one, generate_series(1,299) RETURNING id)
		INSERT INTO events SELECT (jsonb_populate_record(NULL::events, to_jsonb(e)||jsonb_build_object('object_id',new.id,'uid',new.id))).*
			FROM new, (SELECT * FROM events LIMIT 1) e`)
	w.Must(err)

	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	before, peak := m.HeapAlloc, m.HeapAlloc
	stop, sampled := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(sampled)
		for {
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			peak = max(peak, m.HeapAlloc)
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Millisecond):
			}
		}
	}()
	body := a.status(a.get("adam", "/calendar?view=month&from=2026-12-01"), http.StatusOK)
	close(stop)
	<-sampled
	grown := (peak - before) >> 20
	t.Logf("heap grew by %d MiB at most", grown)
	// The api service has 256 MiB for everything.
	if grown > 100 {
		t.Errorf("heap grew by %d MiB", grown)
	}
	has(t, body, "Výpis není úplný", "čtvrtek 31. 12.")
	if n := strings.Count(body, ">Turnus</a>"); n != 31*maxDayEvents {
		t.Errorf("%d rows", n)
	}
}
