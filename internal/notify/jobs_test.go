package notify

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"familyhub/internal/db"
	"familyhub/internal/famtest"
	"familyhub/internal/ops"
)

// H5: a worker that lost its claim of a job writes nothing more, neither when
// it goes on, nor when it finishes, nor when it fails.
func TestJobTakenOver(t *testing.T) {
	for _, kind := range []string{"steps", "done", "failed"} {
		t.Run(kind, func(t *testing.T) {
			w := famtest.New(t, ops.NewCatalog(Ops()))
			var mu sync.Mutex
			runs, second := 0, 0
			entered := make(chan chan struct{}, 2)
			// block stops the first two runs until each is let go.
			block := func() (n int) {
				mu.Lock()
				runs++
				n = runs
				mu.Unlock()
				if n <= 2 {
					gate := make(chan struct{})
					entered <- gate
					<-gate
				}
				return n
			}
			job := Job{Name: "probe", Next: Every(time.Hour)}
			if kind == "steps" {
				job.Steps = func(context.Context, *ops.Call) ([]func(context.Context, *ops.Call) error, error) {
					n := block()
					return []func(context.Context, *ops.Call) error{
						func(context.Context, *ops.Call) error {
							if n == 1 {
								t.Error("the old run did a step")
							}
							return nil
						},
						func(context.Context, *ops.Call) error { mu.Lock(); second++; mu.Unlock(); return nil },
					}, nil
				}
			} else {
				job.Run = func(ctx context.Context, c *ops.Call) error {
					n := block()
					if n != 1 {
						return nil
					}
					if _, err := c.Tx.Exec(ctx, `INSERT INTO settings(key,value) VALUES('probe','1')`); err != nil {
						return err
					}
					if kind == "failed" {
						return errors.New("probe")
					}
					return nil
				}
			}
			saved := jobs
			jobs = []Job{job}
			t.Cleanup(func() { jobs = saved })
			worker := &Worker{Runner: w.Runner}
			start := func() (chan struct{}, chan struct{}) {
				done := make(chan struct{})
				go func() {
					defer close(done)
					if err := worker.runJobs(context.Background()); err != nil {
						t.Error(err)
					}
				}()
				return <-entered, done
			}
			state := func() (held bool, lastError string, wrote bool) {
				w.Must(w.Pool.QueryRow(t.Context(), `SELECT lease_until IS NOT NULL, last_error,
					EXISTS(SELECT 1 FROM settings WHERE key='probe') FROM jobs WHERE name='probe'`).Scan(&held, &lastError, &wrote))
				return
			}
			old, oldDone := start()
			w.Advance(jobLease + time.Minute)
			newer, newerDone := start()
			close(old)
			<-oldDone
			if held, lastError, wrote := state(); !held || lastError != "" || wrote || second != 0 {
				t.Errorf("after the old run: the new claim held %v, error %q, wrote %v, later steps %d", held, lastError, wrote, second)
			}
			close(newer)
			<-newerDone
			if held, lastError, _ := state(); held || lastError != "" || (kind == "steps" && second != 1) {
				t.Errorf("after the new run: held %v, error %q, later steps %d", held, lastError, second)
			}
		})
	}
}

// H5: a step under way keeps its job, however long the lease has been over, and
// does not hold up the other jobs.
func TestRunningStepKeepsTheJob(t *testing.T) {
	w := famtest.New(t, ops.NewCatalog(Ops()))
	entered, gate := make(chan struct{}), make(chan struct{})
	var steps, others atomic.Int32
	long := Job{Name: "probe", Next: Every(time.Hour), Steps: func(context.Context, *ops.Call) ([]func(context.Context, *ops.Call) error, error) {
		return []func(context.Context, *ops.Call) error{func(context.Context, *ops.Call) error {
			if steps.Add(1) == 1 {
				close(entered)
				<-gate
			}
			return nil
		}}, nil
	}}
	other := Job{Name: "other", Next: Every(time.Minute), Run: func(context.Context, *ops.Call) error {
		others.Add(1)
		return nil
	}}
	saved := jobs
	jobs = []Job{long, other}
	t.Cleanup(func() { jobs = saved })
	worker := &Worker{Runner: w.Runner}
	first := make(chan error, 1)
	go func() { first <- worker.runJobs(context.Background()) }()
	<-entered
	w.Advance(jobLease + time.Minute)
	second := make(chan error, 1)
	go func() { second <- worker.runJobs(context.Background()) }()
	select {
	case err := <-second:
		w.Must(err)
	case <-time.After(5 * time.Second):
		t.Error("the second run waits")
	}
	if steps.Load() != 1 || others.Load() != 1 {
		t.Errorf("%d steps, %d runs of the other job", steps.Load(), others.Load())
	}
	close(gate)
	w.Must(<-first)
}

// J4: a step whose transaction cannot be made fails the job, which is tried
// again soon; it is not noted as done.
func TestStepWithoutItsLeaseFailsTheJob(t *testing.T) {
	w := famtest.New(t, ops.NewCatalog(Ops()))
	var steps atomic.Int32
	saved := jobs
	jobs = []Job{{Name: "probe", Next: Every(time.Hour), Steps: func(context.Context, *ops.Call) ([]func(context.Context, *ops.Call) error, error) {
		return []func(context.Context, *ops.Call) error{func(context.Context, *ops.Call) error { steps.Add(1); return nil }}, nil
	}}}
	t.Cleanup(func() { jobs = saved })
	// The first renewal of the lease fails.
	_, err := w.Pool.Exec(t.Context(), `CREATE SEQUENCE renewals;
		CREATE FUNCTION fail_first() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN IF nextval('renewals')=1 THEN RAISE 'probe'; END IF; RETURN NEW; END $$;
		CREATE TRIGGER fail_first BEFORE UPDATE ON jobs FOR EACH ROW
			WHEN (OLD.claim=NEW.claim AND OLD.lease_until IS NOT NULL AND NEW.lease_until IS NOT NULL) EXECUTE FUNCTION fail_first()`)
	w.Must(err)
	worker := &Worker{Runner: w.Runner}
	w.Must(worker.runJobs(t.Context()))
	var lastError string
	var soon bool
	w.Must(w.Pool.QueryRow(t.Context(), `SELECT last_error, next_run<=$1 FROM jobs`, w.Clock().Add(time.Minute)).Scan(&lastError, &soon))
	if steps.Load() != 0 || lastError == "" || !soon {
		t.Errorf("%d steps, error %q, soon %v", steps.Load(), lastError, soon)
	}
	w.Advance(time.Minute)
	w.Must(worker.runJobs(t.Context()))
	if steps.Load() != 1 {
		t.Errorf("%d steps after the next try", steps.Load())
	}
}

// K7: a job that may hide or delete records is put off while a message is on its
// way; another one runs. Neither waits.
func TestNarrowingJobIsPutOffForAMessage(t *testing.T) {
	var ran atomic.Int32
	step := func(context.Context, *ops.Call) error { ran.Add(1); return nil }
	for name, job := range map[string]Job{
		"run": {Run: step},
		"steps": {Steps: func(context.Context, *ops.Call) ([]func(context.Context, *ops.Call) error, error) {
			return []func(context.Context, *ops.Call) error{step}, nil
		}},
	} {
		for _, narrows := range []bool{true, false} {
			t.Run(fmt.Sprint(name, narrows), func(t *testing.T) {
				ran.Store(0)
				w := famtest.New(t, ops.NewCatalog(Ops()))
				job.Name, job.Next, job.Narrows = "probe", Every(time.Hour), narrows
				saved := jobs
				jobs = []Job{job}
				t.Cleanup(func() { jobs = saved })
				sending, err := w.Pool.Begin(t.Context())
				w.Must(err)
				defer func() { _ = sending.Rollback(context.Background()) }()
				if held, err := db.TryHoldSending(t.Context(), sending); err != nil || !held {
					t.Fatal(held, err)
				}
				worker := &Worker{Runner: w.Runner}
				w.Must(worker.runJobs(t.Context()))
				if want := map[bool]int32{true: 0, false: 1}[narrows]; ran.Load() != want {
					t.Fatalf("ran %d times", ran.Load())
				}
				w.Must(sending.Rollback(t.Context()))
				w.Advance(time.Minute)
				w.Must(worker.runJobs(t.Context()))
				if ran.Load() != 1 {
					t.Errorf("ran %d times in the end", ran.Load())
				}
			})
		}
	}
}

// Z34: a job of which a part failed keeps the rest and comes back soon, not only
// at its next turn.
func TestJobWithAFailedPartComesBackSoon(t *testing.T) {
	boom := errors.New("boom")
	for name, job := range map[string]Job{
		"run": {Run: func(context.Context, *ops.Call) error { return ErrRetry }},
		"steps": {Steps: func(context.Context, *ops.Call) ([]func(context.Context, *ops.Call) error, error) {
			return []func(context.Context, *ops.Call) error{func(context.Context, *ops.Call) error { return boom }}, nil
		}},
	} {
		t.Run(name, func(t *testing.T) {
			w := famtest.New(t, ops.NewCatalog(Ops()))
			job.Name, job.Next = "probe", Every(time.Hour)
			saved := jobs
			jobs = []Job{job}
			t.Cleanup(func() { jobs = saved })
			w.Must((&Worker{Runner: w.Runner}).runJobs(t.Context()))
			var next time.Time
			w.Must(w.Pool.QueryRow(t.Context(), `SELECT next_run FROM jobs WHERE name='probe'`).Scan(&next))
			if wait := next.Sub(w.Clock()); wait != retrySoon {
				t.Errorf("comes back in %s", wait)
			}
		})
	}
}
