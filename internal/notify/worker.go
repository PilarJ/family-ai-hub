package notify

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"log/slog"
	"time"

	"familyhub/internal/connect"
	"familyhub/internal/core"
	"familyhub/internal/db"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/identity"
	"familyhub/internal/ops"
	"familyhub/internal/recur"

	"github.com/jackc/pgx/v5"
)

const (
	leaseFor = 2 * time.Minute // longer than any send
	// Whoever takes a permission back waits for a request to a phone, so it gives
	// up before the database gives up on that wait (15 s).
	sendTimeout = 10 * time.Second
	jobLease    = 10 * time.Minute
	maxAttempts = 5
	batch       = 50
	actionsFor  = 24 * time.Hour
	hubChannel  = "hub"
)

// generalTitle is all that a phone shows of what is not for the whole family:
// the message goes through Home Assistant, which others can read.
const (
	generalTitle = "Family AI Hub"

	// For a Hub whose address opens only on its own computer, where a link
	// would lead the phone to itself.

)

var localLink = i18n.T("Upozornění v telefonu nepovede do Hubu: jeho adresa funguje jen na počítači, kde běží. Podrobnosti najdete v Hubu na něm.")

var localBody = i18n.T("Máte nové upozornění. Podrobnosti najdete v Hubu na počítači, kde běží.")

var generalBody = i18n.T("Máte nové upozornění. Podrobnosti po přihlášení v Hubu.")

// Worker delivers due notices and runs the regular jobs. Any number of them may
// run at once.
type Worker struct{ Runner *ops.Runner }

// Loop works until ctx ends. All state is in the database, so a restart only
// means a delay.
func (w *Worker) Loop(ctx context.Context, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		if err := w.Tick(ctx); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "notifications", "code", domain.AsError(err).Code, "type", errorType(err))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// errorType never contains values of rows.
func errorType(err error) string {
	var pg interface{ SQLState() string }
	if errors.As(err, &pg) {
		return "sql " + pg.SQLState()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	return "other"
}

// Tick does everything that is due now. What waited while the Hub was off is
// settled before a job may plan it anew.
func (w *Worker) Tick(ctx context.Context) error {
	return errors.Join(w.dueNotices(ctx), w.runJobs(ctx), w.dueNotices(ctx), w.dueDeliveries(ctx))
}

func (w *Worker) runJobs(ctx context.Context) error {
	var errs []error
	for _, j := range jobs {
		now := w.Runner.Env.Now()
		// Only a missing row is inserted: an insert would wait for a step that
		// holds the row, and so would every job after this one.
		if _, err := w.Runner.Pool.Exec(ctx, `INSERT INTO jobs(name,next_run) SELECT $1,$2
			WHERE NOT EXISTS(SELECT 1 FROM jobs WHERE name=$1) ON CONFLICT DO NOTHING`, j.Name, now); err != nil {
			return err
		}
		var attempts int
		var claim string // of this run alone
		err := w.Runner.Pool.QueryRow(ctx, `UPDATE jobs SET lease_until=$2, attempts=attempts+1, claim=gen_random_uuid()
			WHERE name=(SELECT name FROM jobs WHERE name=$1 AND next_run<=$3 AND (lease_until IS NULL OR lease_until<=$3)
				FOR UPDATE SKIP LOCKED) RETURNING attempts, claim::text`,
			j.Name, now.Add(jobLease), now).Scan(&attempts, &claim)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if err := w.runJob(ctx, j, claim, now); err != nil {
			if errors.Is(err, errTakenOver) {
				continue
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, errSending) {
				// Not a failure: something is on its way, come back soon.
				_, err = w.Runner.Pool.Exec(ctx, `UPDATE jobs SET next_run=$2, lease_until=NULL, attempts=0 WHERE name=$1 AND claim=$3`,
					j.Name, now.Add(time.Minute), claim)
				errs = append(errs, err)
				continue
			}
			code := domain.AsError(err).Code
			slog.ErrorContext(ctx, "job failed", "job", j.Name, "code", code, "type", errorType(err))
			_, err = w.Runner.Pool.Exec(ctx, `UPDATE jobs SET next_run=$2, lease_until=NULL, last_error=$3 WHERE name=$1 AND claim=$4`,
				j.Name, now.Add(backoff(attempts)), code, claim)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// errSending puts off a job that may not run while a message is on its way.
var errSending = errors.New("notify: a message is on its way")

// ErrRetry is returned by Job.Run when a part of its work failed and was left
// out: the rest is kept and the job comes back soon.
var ErrRetry = errors.New("notify: a part of the job failed")

const retrySoon = 5 * time.Minute

// errTakenOver ends a run whose lease ran out and was taken by another one: it
// writes nothing more.
var errTakenOver = errors.New("notify: the job was taken over")

// runJob does the work and stores the next time: together with the work of Run,
// after the last of the Steps. A crash on the way leaves the job to be run
// again once its lease is over.
func (w *Worker) runJob(ctx context.Context, j Job, claim string, now time.Time) error {
	soon := false // a part of the work failed
	done := func(ctx context.Context, c *ops.Call) error {
		next := j.Next(c.Env, now)
		if soon && now.Add(retrySoon).Before(next) {
			next = now.Add(retrySoon)
		}
		tag, err := c.Tx.Exec(ctx, `UPDATE jobs SET next_run=$2, last_run=$3, lease_until=NULL, attempts=0, last_error='' WHERE name=$1 AND claim=$4`,
			j.Name, next, now, claim)
		if err == nil && tag.RowsAffected() == 0 {
			err = errTakenOver // rolls the work of Run back
		}
		return err
	}
	// hold comes before the job takes any row.
	hold := func(c *ops.Call) error {
		if !j.Narrows {
			return nil
		}
		held, err := ops.TryHoldSends(ctx, c.Tx)
		if err == nil && !held {
			err = errSending
		}
		return err
	}
	if j.Steps == nil {
		return w.Runner.System(ctx, func(c *ops.Call) error {
			if err := hold(c); err != nil {
				return err
			}
			if err := j.Run(ctx, c); errors.Is(err, ErrRetry) {
				soon = true // what was done is kept
			} else if err != nil {
				return err
			}
			return done(ctx, c)
		})
	}
	var steps []func(context.Context, *ops.Call) error
	if err := w.Runner.System(ctx, func(c *ops.Call) (err error) {
		steps, err = j.Steps(ctx, c)
		return err
	}); err != nil {
		return err
	}
	for _, step := range steps {
		// The claim is looked at, and the lease renewed, in the transaction of the
		// step: the row stays locked, so nobody takes the job over while the step
		// runs, and a step of a job taken over before does not run.
		var failed error
		err := w.Runner.System(ctx, func(c *ops.Call) error {
			if err := hold(c); err != nil {
				return err
			}
			tag, err := c.Tx.Exec(ctx, `UPDATE jobs SET lease_until=$2 WHERE name=$1 AND claim=$3`, j.Name, c.Now.Add(jobLease), claim)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return errTakenOver
			}
			// A failed step undoes its own work; the lease stays renewed.
			failed = c.Nested(ctx, func(c *ops.Call) error { return step(ctx, c) })
			return nil
		})
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Without its transaction the step was not done: the job has failed.
		if err != nil {
			return err
		}
		if failed != nil {
			soon = true
			slog.ErrorContext(ctx, "job step failed", "job", j.Name, "code", domain.AsError(failed).Code, "type", errorType(failed))
		}
	}
	return w.Runner.System(ctx, func(c *ops.Call) error { return done(ctx, c) })
}

// backoff: half a minute, doubling up to an hour.
func backoff(attempts int) time.Duration {
	return min(30*time.Second<<min(attempts-1, 7), time.Hour)
}

func (w *Worker) dueNotices(ctx context.Context) error {
	for {
		on := []string{}
		for key, yes := range w.Runner.ModulesOn(ctx) {
			if yes {
				on = append(on, key)
			}
		}
		done := 0
		var failed error
		for range batch {
			more, err := w.oneNotice(ctx, on)
			if err != nil {
				failed = err
				break
			}
			if !more {
				break
			}
			done++
		}
		if failed != nil || done < batch {
			return failed
		}
	}
}

// oneNotice puts one due reminder into the inbox of its recipient and plans it
// for their phones, all in one transaction: a crash leaves it either untouched
// or done. The row lock is the lease.
func (w *Worker) oneNotice(ctx context.Context, on []string) (more bool, err error) {
	var broken string
	err = w.Runner.System(ctx, func(c *ops.Call) error {
		rows, err := c.Tx.Query(ctx, `SELECT `+noticeColumns+` FROM notices n JOIN objects o ON o.id=n.object_id
			WHERE n.state='planned' AND coalesce(n.not_before,n.at)<=$1 AND (o.module=ANY($2) OR o.module='')
			AND (n.lease_until IS NULL OR n.lease_until<=$1)
			ORDER BY coalesce(n.not_before,n.at) LIMIT 1 FOR UPDATE OF n SKIP LOCKED`, c.Now, on)
		if err != nil {
			return err
		}
		n, err := pgx.CollectExactlyOneRow(rows, scanNotice)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		more = true
		err = c.Nested(ctx, func(c *ops.Call) error { return w.settle(ctx, c, n) })
		if err == nil || ctx.Err() != nil {
			return err
		}
		// A reminder that cannot be prepared must not hold up the others.
		broken = domain.AsError(err).Code
		var attempts int
		return c.Tx.QueryRow(ctx, `UPDATE notices SET attempts=attempts+1, lease_until=$2,
			state=CASE WHEN attempts+1>=$3 THEN 'failed' ELSE state END WHERE id=$1 RETURNING attempts`, n.ID, c.Now.Add(leaseFor), maxAttempts).Scan(&attempts)
	})
	if broken != "" {
		slog.ErrorContext(ctx, "reminder not prepared", "code", broken)
	}
	return more, err
}

func (w *Worker) settle(ctx context.Context, c *ops.Call, n Notice) error {
	state := func(s string) error {
		_, err := c.Tx.Exec(ctx, `UPDATE notices SET state=$2, lease_until=NULL WHERE id=$1`, n.ID, s)
		return err
	}
	msg, ok, me, err := w.message(ctx, c, n)
	if err != nil {
		return err
	}
	if !ok {
		return state("cancelled")
	}
	pref, err := settingsOf(ctx, c, n.Recipient)
	if err != nil {
		return err
	}
	var since time.Time // when it could have been delivered first
	if err := c.Tx.QueryRow(ctx, `SELECT coalesce(not_before,at) FROM notices WHERE id=$1`, n.ID).Scan(&since); err != nil {
		return err
	}
	limit, err := lateLimit(ctx, c.Tx)
	if err != nil {
		return err
	}
	// Quiet hours would have kept it until their end also when the Hub was off.
	if m := pref.moment(n, c.Location); m.After(since) {
		since = m
	}
	until, held := pref.holds(n, c.Now, c.Location)
	// Decided only when it is about to be told or given up, so that a reminder
	// taken away meanwhile leaves this one.
	if !held {
		if two, err := doubled(ctx, c, n, pref); err != nil || two {
			if err != nil {
				return err
			}
			return state("cancelled")
		}
	}
	if msg.Missed || c.Now.Sub(since) > limit {
		return state("missed") // stays visible in the inbox
	}
	if held {
		_, err := c.Tx.Exec(ctx, `UPDATE notices SET not_before=$2, lease_until=NULL WHERE id=$1`, n.ID, until)
		return err
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE notices SET state='sent', sent_at=$2, lease_until=NULL WHERE id=$1`, n.ID, c.Now); err != nil {
		return err
	}
	if _, err := c.Tx.Exec(ctx, `INSERT INTO deliveries(notice_id,at,channel,state,sent_at,created_at) VALUES($1,$2,$3,'sent',$4,$4) ON CONFLICT DO NOTHING`,
		n.ID, n.At, hubChannel, c.Now); err != nil {
		return err
	}
	if c.Env.Push == nil || msg.HubOnly {
		return nil
	}
	_, err = c.Tx.Exec(ctx, `INSERT INTO deliveries(notice_id,at,channel,next_try,created_at)
		SELECT $1, $2, id::text, $3, $3 FROM notify_devices WHERE principal_id=$4 AND verified_at IS NOT NULL ON CONFLICT DO NOTHING`,
		n.ID, n.At, c.Now, me.Principal.ID)
	return err
}

// message asks the module, with the rights the recipient has at this moment.
func (w *Worker) message(ctx context.Context, c *ops.Call, n Notice) (Message, bool, *domain.Identity, error) {
	me, err := identity.Load(ctx, c.Tx, n.Recipient)
	if errors.Is(err, domain.ErrNotFound) {
		return Message{}, false, nil, nil
	}
	if err != nil {
		return Message{}, false, nil, err
	}
	m, ok, err := text(ctx, c.As(me), n)
	return m, ok, me, err
}

type delivery struct {
	id, service, token string
	instance           string
	// hash of the token, new with every claim: it tells the attempts apart, and
	// an attempt taken over changes nothing.
	hash              []byte
	attempts, version int // version of the record the button belongs to
	notice            Notice
	message           Message
}

func (w *Worker) dueDeliveries(ctx context.Context) error {
	if w.Runner.Env.Push == nil {
		return nil
	}
	var busy []string // on their way elsewhere
	for range batch {
		d, more, taken, err := w.claim(ctx, busy)
		if taken != "" {
			busy = append(busy, taken)
		}
		if err != nil || !more {
			return err
		}
		if d == nil {
			continue
		}
		if err := w.send(ctx, d); err != nil {
			return err
		}
	}
	return nil
}

// lockKey of one delivery: a claim tries it, and a send holds it until the
// outcome is stored, so a delivery on its way is nobody else's.
const lockKey = `hashtextextended('notify.delivery.'||$1::uuid::text,0)`

// send looks once more at what holds and keeps the sending lock until the
// request is over, so that no withdrawal is confirmed while the message is on its
// way, and none starts after one. It holds no rows during the request. After a crash
// between the request and the note it is sent again; the tag makes the phone
// replace the first one.
func (w *Worker) send(ctx context.Context, d *delivery) error {
	// What the request did is stored even when the caller is leaving.
	keep := context.WithoutCancel(ctx)
	return w.Runner.System(keep, func(c *ops.Call) error {
		// later costs no attempt: nothing was tried.
		later := func() error {
			_, err := c.Tx.Exec(ctx, `UPDATE deliveries SET state='planned', attempts=attempts-1, next_try=$2, token_hash=NULL
				WHERE id=$1 AND state='sending' AND token_hash=$3`, d.id, c.Now.Add(backoff(1)), d.hash)
			return err
		}
		if _, err := c.Tx.Exec(ctx, `SELECT pg_advisory_xact_lock(`+lockKey+`)`, d.id); err != nil {
			return err
		}
		held, err := db.TryHoldSending(ctx, c.Tx)
		if err != nil {
			return err
		}
		if !held {
			return later()
		}
		// The look and the request together: the lock is held for both.
		limited, cancel := context.WithTimeout(ctx, sendTimeout)
		defer cancel()
		now := *d
		var v verdict
		if err := c.AtBoundary(limited, func(c *ops.Call) (err error) {
			v, err = w.holds(limited, c, &now)
			return err
		}); err != nil {
			return err
		}
		switch {
		// The token is for the record as it was when the delivery was claimed.
		case v.later || v.state == "" && now.version != d.version:
			return later()
		case v.state != "":
			_, err := c.Tx.Exec(ctx, `UPDATE deliveries SET state=$2, error=$3, token_hash=NULL WHERE id=$1 AND state='sending' AND token_hash=$4`,
				d.id, v.state, v.why, d.hash)
			return err
		}
		*d = now
		// The outcome goes into this transaction: one connection serves all.
		return w.note(keep, c, d, w.Runner.Env.Push.Push(limited, d.push(w.Runner.Env.BaseURL)))
	})
}

// verdict tells whether a delivery still makes sense: with an empty state it
// does, unless it has to wait for the record to settle.
type verdict struct {
	state, why string
	later      bool
}

// holds fills in the phone, the text and the version as they are now.
func (w *Worker) holds(ctx context.Context, c *ops.Call, x *delivery) (verdict, error) {
	n := x.notice
	drop := func(why string) (verdict, error) { return verdict{state: "failed", why: why}, nil }
	var state string
	var at, planned time.Time
	err := c.Tx.QueryRow(ctx, `SELECT n.state, d.at, n.at, o.version, coalesce(v.service,''), coalesce(v.instance,'')
		FROM deliveries d JOIN notices n ON n.id=d.notice_id JOIN objects o ON o.id=n.object_id
		LEFT JOIN notify_devices v ON v.id::text=d.channel AND v.principal_id=n.principal_id AND v.verified_at IS NOT NULL
		WHERE d.id=$1 AND d.state IN ('planned','sending') AND ($2::bytea IS NULL OR d.token_hash=$2)`, x.id, x.hash).Scan(&state, &at, &planned, &x.version, &x.service, &x.instance)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return drop("not_needed")
	case err != nil:
		return verdict{}, err
	case x.service == "":
		return drop("device_removed")
	// The reminder may have been moved, done or read in the Hub meanwhile.
	case state != "sent" || !at.Equal(planned) || !at.Equal(n.At):
		return drop("not_needed")
	}
	// The button belongs to what the message says: when the record changes while
	// it is put together, it is put together again.
	var ok, quiet bool
	for try := 0; ; try++ {
		if x.message, ok, _, err = w.message(ctx, c, n); err != nil {
			return verdict{}, err
		}
		before := x.version
		// Its container may have been marked sensitive meanwhile too, which
		// changes no version of the record.
		if err := c.Tx.QueryRow(ctx, `SELECT o.version, o.quiet OR coalesce(k.quiet,false) FROM objects o
			LEFT JOIN objects k ON k.id=o.container_id WHERE o.id=$1`, n.ObjectID).Scan(&x.version, &quiet); err != nil {
			return verdict{}, err
		}
		if x.version == before {
			break
		}
		if try == 3 { // still being edited: later
			return verdict{later: true}, nil
		}
	}
	x.message.Public = x.message.Public && !quiet
	if !ok || x.message.HubOnly {
		return drop("not_needed")
	}
	return verdict{}, nil
}

// claim takes one delivery and checks again that it still makes sense.
// taken is the ID of one that is on its way elsewhere, to be passed over.
func (w *Worker) claim(ctx context.Context, busy []string) (d *delivery, more bool, taken string, err error) {
	err = w.Runner.System(ctx, func(c *ops.Call) error {
		var x delivery
		var planned time.Time
		n := &x.notice
		err := c.Tx.QueryRow(ctx, `SELECT d.id::text, d.attempts, d.created_at, coalesce(v.service,''), coalesce(v.instance,''), `+noticeColumns+`
			FROM deliveries d JOIN notices n ON n.id=d.notice_id
			LEFT JOIN notify_devices v ON v.id::text=d.channel AND v.principal_id=n.principal_id AND v.verified_at IS NOT NULL
			WHERE d.channel<>$2 AND d.state IN ('planned','sending') AND d.next_try<=$1 AND NOT d.id::text=ANY($3)
			ORDER BY d.next_try LIMIT 1 FOR UPDATE OF d SKIP LOCKED`, c.Now, hubChannel, append([]string{}, busy...)).
			Scan(&x.id, &x.attempts, &planned, &x.service, &x.instance, &n.ID, &n.ObjectID, &n.Recipient, &n.Kind, &n.Occurrence, &n.Key, &n.At, &n.Exact, &n.Latest, &n.ObjectKind)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		more = true
		var free bool
		if err := c.Tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(`+lockKey+`)`, x.id).Scan(&free); err != nil {
			return err
		}
		if !free {
			taken = x.id
			return nil
		}
		end := func(state, why string) error {
			_, err := c.Tx.Exec(ctx, `UPDATE deliveries SET state=$2, error=$3 WHERE id=$1`, x.id, state, why)
			return err
		}
		limit, err := lateLimit(ctx, c.Tx)
		if err != nil {
			return err
		}
		switch {
		case x.service == "":
			return end("failed", "device_removed")
		case x.attempts >= maxAttempts:
			return end("failed", "too_many_attempts")
		case c.Now.Sub(planned) > limit:
			return end("missed", "late")
		}
		v, err := w.holds(ctx, c, &x)
		switch {
		case err != nil:
			return err
		case v.later:
			_, err := c.Tx.Exec(ctx, `UPDATE deliveries SET next_try=$2 WHERE id=$1`, x.id, c.Now.Add(backoff(1)))
			return err
		case v.state != "":
			return end(v.state, v.why)
		}
		raw := make([]byte, 24)
		if _, err := rand.Read(raw); err != nil {
			return err
		}
		x.token = base64.RawURLEncoding.EncodeToString(raw)
		hash := sha256.Sum256([]byte(x.token))
		x.hash = hash[:]
		if _, err := c.Tx.Exec(ctx, `UPDATE deliveries SET state='sending', attempts=attempts+1, next_try=$2, token_hash=$3, token_expires=$4,
			record_version=$5 WHERE id=$1`,
			x.id, c.Now.Add(leaseFor), x.hash, c.Now.Add(actionsFor), x.version); err != nil {
			return err
		}
		x.attempts++
		d = &x
		return nil
	})
	return d, more, taken, err
}

func (d *delivery) push(base string) ops.PushMessage {
	m := ops.PushMessage{Instance: d.instance, Service: d.service, Title: generalTitle, Body: generalBody, URL: base + "/notices", Tag: "familyhub-" + d.notice.ID}
	if d.message.Public {
		m.Title, m.Body = d.message.Title, d.message.Body
		if d.message.URL != "" {
			m.URL = base + d.message.URL
		}
	}
	if connect.LocalOnly(base) {
		m.URL = ""
		if !d.message.Public {
			m.Body = localBody
		}
	}
	// What is private is decided after a login: Home Assistant, which others
	// use too, cannot prove who pressed the button.
	if d.message.Public {
		for _, a := range d.message.Actions {
			m.Actions = append(m.Actions, ops.PushAction{ID: ActionPrefix + a.Name + "_" + d.token, Label: a.Label})
		}
	}
	return m
}

// ActionPrefix starts the action IDs in mobile notifications; the integration
// for Home Assistant hands those events over to the Hub.
const ActionPrefix = "FAMILYHUB_"

func (w *Worker) note(ctx context.Context, c *ops.Call, d *delivery, sendErr error) error {
	now := w.Runner.Env.Now()
	if sendErr == nil {
		_, err := c.Tx.Exec(ctx, `UPDATE deliveries SET state='sent', sent_at=$2, error='' WHERE id=$1 AND state='sending' AND token_hash=$3`,
			d.id, now, d.hash)
		return err
	}
	if errors.Is(sendErr, ops.ErrOtherHome) {
		// Its owner confirms the phone again, on the one connected now.
		tag, err := c.Tx.Exec(ctx, `UPDATE deliveries SET state='failed', error='other_home', token_hash=NULL WHERE id=$1 AND state='sending' AND token_hash=$2`,
			d.id, d.hash)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		_, err = c.Tx.Exec(ctx, `UPDATE notify_devices v SET verified_at=NULL FROM deliveries d WHERE d.id=$1 AND v.id::text=d.channel AND v.instance=$2`, d.id, d.instance)
		return err
	}
	state := "planned"
	if d.attempts >= maxAttempts {
		state = "failed"
	}
	_, err := c.Tx.Exec(ctx, `UPDATE deliveries SET state=$2, next_try=$3, error='unreachable', token_hash=NULL
		WHERE id=$1 AND state='sending' AND token_hash=$4`, d.id, state, now.Add(backoff(d.attempts)), d.hash)
	return err
}

// defaultLate: how long after its time a reminder is still worth delivering.
const defaultLate = 120

const lateKey = "notify_late_minutes"

func lateLimit(ctx context.Context, tx pgx.Tx) (time.Duration, error) {
	minutes := defaultLate
	err := tx.QueryRow(ctx, `SELECT (value #>> '{}')::int FROM settings WHERE key=$1`, lateKey).Scan(&minutes)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}
	return time.Duration(minutes) * time.Minute, nil
}

// Settings of one person.
type Settings struct {
	QuietFrom string `json:"quiet_from" desc:"Začátek tichých hodin HH:MM." max:"5"`
	QuietTo   string `json:"quiet_to" desc:"Konec tichých hodin HH:MM. Stejný čas jako začátek je vypne." max:"5"`
}

func settingsOf(ctx context.Context, c *ops.Call, principalID string) (Settings, error) {
	s := Settings{QuietFrom: "21:00", QuietTo: "07:00"}
	_, err := core.Preference(ctx, c.Tx, principalID, "notify", &s)
	return s, err
}

// holds tells whether quiet hours put the reminder off at that moment, and
// until when: never an exact one, nor past the latest time it is of use.
func (s Settings) holds(n Notice, now time.Time, loc *time.Location) (time.Time, bool) {
	until, quiet := s.quiet(now, loc)
	return until, quiet && !n.Exact && (n.Latest == nil || !until.After(*n.Latest))
}

// quiet tells whether now is within the quiet hours and when they end.
func (s Settings) quiet(now time.Time, loc *time.Location) (time.Time, bool) {
	if s.QuietFrom == s.QuietTo {
		return time.Time{}, false
	}
	today := recur.DateOf(now, loc)
	start, err1 := recur.LocalTime(today, s.QuietFrom, loc)
	end, err2 := recur.LocalTime(today, s.QuietTo, loc)
	next, err3 := recur.LocalTime(today.AddDays(1), s.QuietTo, loc)
	if err1 != nil || err2 != nil || err3 != nil {
		return time.Time{}, false
	}
	if s.QuietFrom < s.QuietTo { // both HH:MM
		return end.UTC(), !now.Before(start) && now.Before(end)
	}
	if now.Before(end) {
		return end.UTC(), true
	}
	return next.UTC(), !now.Before(start)
}
