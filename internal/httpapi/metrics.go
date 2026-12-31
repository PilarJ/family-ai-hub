package httpapi

import (
	"context"
	"fmt"
	"io"
	"maps"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"time"

	"familyhub/internal/procstat"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var buckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.15, 0.25, 0.5, 1, 2.5, 5, 10}

type routeStats struct {
	codes   map[int]uint64
	buckets []uint64 // cumulative, one per bound
	count   uint64
	sum     float64
}

type metrics struct {
	mu     sync.Mutex
	routes map[string]*routeStats // keyed by route pattern, so the set is bounded
}

func newMetrics() *metrics { return &metrics{routes: map[string]*routeStats{}} }

func (m *metrics) observe(route string, code int, took time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.routes[route]
	if st == nil {
		st = &routeStats{codes: map[int]uint64{}, buckets: make([]uint64, len(buckets))}
		m.routes[route] = st
	}
	seconds := took.Seconds()
	st.codes[code]++
	st.count++
	st.sum += seconds
	for i, bound := range buckets {
		if seconds <= bound {
			st.buckets[i]++
		}
	}
}

func (m *metrics) write(w io.Writer) {
	if rss, peak, ok := procstat.Memory(); ok {
		fmt.Fprintf(w, "# TYPE process_resident_memory_bytes gauge\nprocess_resident_memory_bytes %d\n", rss)
		fmt.Fprintf(w, "# TYPE process_resident_memory_peak_bytes gauge\nprocess_resident_memory_peak_bytes %d\n", peak)
	}
	fmt.Fprintf(w, "# TYPE go_goroutines gauge\ngo_goroutines %d\n", runtime.NumGoroutine())

	m.mu.Lock()
	defer m.mu.Unlock()
	routes := slices.Sorted(maps.Keys(m.routes))
	fmt.Fprint(w, "# TYPE hubd_http_requests_total counter\n")
	for _, r := range routes {
		for _, code := range slices.Sorted(maps.Keys(m.routes[r].codes)) {
			fmt.Fprintf(w, "hubd_http_requests_total{route=%q,code=\"%d\"} %d\n", r, code, m.routes[r].codes[code])
		}
	}
	fmt.Fprint(w, "# TYPE hubd_http_request_duration_seconds histogram\n")
	for _, r := range routes {
		st := m.routes[r]
		for i, bound := range buckets {
			fmt.Fprintf(w, "hubd_http_request_duration_seconds_bucket{route=%q,le=%q} %d\n", r, strconv.FormatFloat(bound, 'g', -1, 64), st.buckets[i])
		}
		fmt.Fprintf(w, "hubd_http_request_duration_seconds_bucket{route=%q,le=\"+Inf\"} %d\n", r, st.count)
		fmt.Fprintf(w, "hubd_http_request_duration_seconds_sum{route=%q} %g\n", r, st.sum)
		fmt.Fprintf(w, "hubd_http_request_duration_seconds_count{route=%q} %d\n", r, st.count)
	}
}

// DBMetrics reports task states, queue waiting time and the connection pool.
func DBMetrics(pool *pgxpool.Pool) func(context.Context, io.Writer) error {
	return func(ctx context.Context, w io.Writer) error {
		p := pool.Stat()
		fmt.Fprint(w, "# TYPE hubd_db_pool_connections gauge\n")
		for _, c := range []struct {
			state string
			n     int32
		}{{"acquired", p.AcquiredConns()}, {"idle", p.IdleConns()}, {"total", p.TotalConns()}, {"max", p.MaxConns()}} {
			fmt.Fprintf(w, "hubd_db_pool_connections{state=%q} %d\n", c.state, c.n)
		}
		fmt.Fprintf(w, "# TYPE hubd_db_pool_acquires_total counter\nhubd_db_pool_acquires_total %d\n", p.AcquireCount())
		fmt.Fprintf(w, "# TYPE hubd_db_pool_empty_acquires_total counter\nhubd_db_pool_empty_acquires_total %d\n", p.EmptyAcquireCount())
		fmt.Fprintf(w, "# TYPE hubd_db_pool_acquire_seconds_total counter\nhubd_db_pool_acquire_seconds_total %g\n", p.AcquireDuration().Seconds())

		rows, err := pool.Query(ctx, "SELECT state, count(*) FROM tasks GROUP BY state ORDER BY state")
		if err != nil {
			return err
		}
		fmt.Fprint(w, "# TYPE hubd_tasks gauge\n")
		var state string
		var n int64
		if _, err := pgx.ForEachRow(rows, []any{&state, &n}, func() error {
			fmt.Fprintf(w, "hubd_tasks{state=%q} %d\n", state, n)
			return nil
		}); err != nil {
			return err
		}

		var waited, oldest float64
		var started int64
		if err := pool.QueryRow(ctx, `SELECT
			coalesce(sum(extract(epoch FROM started_at - created_at)) FILTER (WHERE started_at IS NOT NULL), 0)::float8,
			count(started_at),
			coalesce(max(extract(epoch FROM now() - created_at)) FILTER (WHERE state = 'queued'), 0)::float8
			FROM tasks`).Scan(&waited, &started, &oldest); err != nil {
			return err
		}
		fmt.Fprintf(w, "# TYPE hubd_task_queue_wait_seconds summary\nhubd_task_queue_wait_seconds_sum %g\nhubd_task_queue_wait_seconds_count %d\n", waited, started)
		fmt.Fprintf(w, "# TYPE hubd_task_queue_oldest_seconds gauge\nhubd_task_queue_oldest_seconds %g\n", oldest)
		return nil
	}
}
