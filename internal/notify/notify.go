// Package notify is the only planner of reminders. Modules say what should be
// told to whom and when, in the transaction of their change; the worker asks
// them for the text at the moment of sending, with the rights the recipient has
// then. Nothing here needs a chat or a language model.
package notify

import (
	"context"
	"time"

	"familyhub/internal/connect"
	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"

	"github.com/jackc/pgx/v5"
)

// Plan is one reminder for one person.
type Plan struct {
	Recipient  string // principal ID
	Occurrence string // of a series, empty otherwise
	Key        string // tells reminders of one occurrence apart, e.g. "0", "-60"
	At         time.Time
	Exact      bool      // a person chose this time: quiet hours do not move it
	CatchUp    bool      // the Hub was off when it was due: it is told late or shown as missed
	Latest     time.Time // quiet hours move it at most here, e.g. to the term itself; zero = anywhere
}

// Notice is a planned or delivered reminder.
type Notice struct {
	ID, ObjectID, Recipient, Kind, Occurrence, Key string
	ObjectKind                                     string
	At                                             time.Time
	Exact                                          bool
	Latest                                         *time.Time
	// Version of the record a pressed button belongs to; Act passes it on, so
	// that an old button does not serve a changed record. 0 = not checked.
	Version int
}

// Message is what a reminder says. Body may be private: it goes only to the
// Hub's own pages. A mobile notification carries Title and Body only when
// Public; otherwise a general sentence and the link.
type Message struct {
	Title, Body string
	URL         string   // path of the web page
	Public      bool     // content of the family space that is not quiet
	HubOnly     bool     // the recipient does not want this kind on a phone
	Actions     []Action // offered in the inbox, and on a phone when Public
	// Missed: what was to be said no longer holds. A reminder that was not
	// delivered yet is kept as missed, however short it has waited.
	Missed bool
}

type Action struct {
	Name  string // done, snooze15
	Label string
}

// Source belongs to a kind of notices. Text runs with the recipient's identity
// (c.ID) right before sending and for the inbox; ok=false means that there is
// nothing to say any more (done, cancelled, not visible to the recipient).
// Act performs an action of the notification, also as the recipient; it may be
// nil. Text runs only for who may read that kind of records, and an action only
// for who has the operation ActTools names for it; one not named is refused.
type Source struct {
	Text     func(ctx context.Context, c *ops.Call, n Notice) (m Message, ok bool, err error)
	Act      func(ctx context.Context, c *ops.Call, n Notice, action string) error
	ActTools map[string]string // action -> operation, e.g. done -> todo_complete
	// Periods: one record has occurrence after occurrence, such as a yearly day.
	// A message about one that is over and no longer planned still waits for a
	// phone that was out of reach; Text then has to say whether that occurrence
	// is still as it was.
	Periods bool
	// Lock holds the record for an action, with what the module locks before it;
	// nil means the record alone.
	Lock func(ctx context.Context, c *ops.Call, objectID string) error
}

var sources = map[string]Source{}

// Register is called while the program starts.
func Register(kind string, s Source) {
	if _, dup := sources[kind]; dup {
		panic("notify: source " + kind + " registered twice")
	}
	sources[kind] = s
}

// late: a reminder due earlier than this before its planning is not planned at
// all; nobody is told now about a moment that had passed when it was entered.
// Plan.CatchUp is the exception.
const late = time.Minute

// snoozeKey marks the one postponed reminder of an occurrence.
const snoozeKey = "snooze"

// Holding plans nothing: it says that this person still has this occurrence,
// so that a reminder they put off stays.
func Holding(recipient, occurrence string) Plan {
	return Plan{Recipient: recipient, Occurrence: occurrence, Key: snoozeKey}
}

// Replace makes the plans of an object and kind exactly these. Reminders that
// were delivered for the same time stay delivered; one moved to another time
// will be delivered again; missing ones are cancelled. A snooze stays unless
// its occurrence and recipient are no longer among the plans, Holding too.
func Replace(ctx context.Context, c *ops.Call, objectID, kind string, plans []Plan) error {
	src, ok := sources[kind]
	if !ok {
		panic("notify: no source " + kind)
	}
	who, occ, keys, at := []string{}, []string{}, []string{}, []time.Time{}
	for _, p := range plans {
		who, occ, keys, at = append(who, p.Recipient), append(occ, p.Occurrence), append(keys, p.Key), append(at, p.At)
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE notices n SET state='cancelled', lease_until=NULL
		WHERE object_id=$1 AND kind=$2 AND state IN ('planned','failed')
		AND NOT EXISTS (SELECT 1 FROM unnest($3::uuid[],$4::text[],$5::text[]) AS p(who,occ,key)
			WHERE p.who=n.principal_id AND p.occ=n.occurrence AND (p.key=n.key OR n.key=$6))`,
		objectID, kind, who, occ, keys, snoozeKey); err != nil {
		return err
	}
	// Nor may a phone get later what was meant for somebody else or another time.
	if _, err := c.Tx.Exec(ctx, `UPDATE deliveries d SET token_hash=NULL, state=CASE WHEN d.state IN ('planned','sending') THEN 'failed' ELSE d.state END,
		error=CASE WHEN d.state IN ('planned','sending') THEN 'not_needed' ELSE d.error END
		FROM notices n WHERE n.id=d.notice_id AND n.object_id=$1 AND n.kind=$2 AND n.state<>'planned' AND d.channel<>$6
		AND NOT EXISTS (SELECT 1 FROM unnest($3::uuid[],$4::text[],$5::text[],$8::timestamptz[]) AS p(who,occ,key,at)
			WHERE p.who=n.principal_id AND p.occ=n.occurrence AND (p.key=n.key AND p.at=d.at OR n.key=$7))
		AND NOT ($9 AND d.at<=$10 AND n.occurrence<>ALL($4::text[]))`,
		objectID, kind, who, occ, keys, hubChannel, snoozeKey, at, src.Periods, c.Now); err != nil {
		return err
	}
	for _, p := range plans {
		if p.Key == snoozeKey && p.At.IsZero() {
			continue // Holding
		}
		if err := put(ctx, c, objectID, kind, p); err != nil {
			return err
		}
	}
	return nil
}

func put(ctx context.Context, c *ops.Call, objectID, kind string, p Plan) error {
	past := p.At.Before(c.Now.Add(-late))
	var latest *time.Time
	if !p.Latest.IsZero() {
		latest = &p.Latest
	}
	if past {
		// Moved into the past: the old time must not ring.
		_, err := c.Tx.Exec(ctx, `UPDATE notices SET state='cancelled', lease_until=NULL
			WHERE object_id=$1 AND principal_id=$2 AND kind=$3 AND occurrence=$4 AND key=$5 AND state IN ('planned','failed') AND at<>$6`,
			objectID, p.Recipient, kind, p.Occurrence, p.Key, p.At)
		if err != nil || !p.CatchUp {
			return err
		}
		// Only what was never planned; the worker says whether it is late or missed.
		_, err = c.Tx.Exec(ctx, `INSERT INTO notices(object_id,principal_id,kind,occurrence,key,at,exact,created_at,latest)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT DO NOTHING`, objectID, p.Recipient, kind, p.Occurrence, p.Key, p.At, p.Exact, c.Now, latest)
		return err
	}
	// A reminder its recipient postponed does not come back at the old time.
	_, err := c.Tx.Exec(ctx, `INSERT INTO notices(object_id,principal_id,kind,occurrence,key,at,exact,created_at,latest)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)
		ON CONFLICT (object_id,principal_id,kind,occurrence,key) DO UPDATE SET
			at=excluded.at, exact=excluded.exact, latest=excluded.latest, state='planned', not_before=NULL, lease_until=NULL, attempts=0, sent_at=NULL, confirmed_at=NULL
		WHERE notices.at<>excluded.at OR (notices.state='cancelled' AND NOT EXISTS (SELECT 1 FROM notices z
			WHERE z.object_id=notices.object_id AND z.principal_id=notices.principal_id AND z.kind=notices.kind AND z.occurrence=notices.occurrence
			AND z.key=$10 AND notices.key<>$10 AND z.state='planned' AND z.at>=notices.at))`,
		objectID, p.Recipient, kind, p.Occurrence, p.Key, p.At, p.Exact, c.Now, latest, snoozeKey)
	return err
}

// Renumbered carries the reminders of an occurrence over to its new key: it is
// the same one, only named differently, so that what was put off or delivered
// stays so.
func Renumbered(ctx context.Context, c *ops.Call, objectID, from, to string) error {
	if from == to {
		return nil
	}
	_, err := c.Tx.Exec(ctx, `UPDATE notices n SET occurrence=$3 WHERE object_id=$1 AND occurrence=$2
		AND NOT EXISTS (SELECT 1 FROM notices x WHERE x.object_id=n.object_id AND x.principal_id=n.principal_id
		AND x.kind=n.kind AND x.key=n.key AND x.occurrence=$3)`, objectID, from, to)
	return err
}

// HandOver gives the reminders of an occurrence to the record that now stands
// for it, named as given: it is the same occurrence, so what was delivered or
// put off stays so. A record that has its own reminder of the kind keeps that.
func HandOver(ctx context.Context, c *ops.Call, from, occurrence, to, as string) error {
	_, err := c.Tx.Exec(ctx, `UPDATE notices n SET object_id=$3, occurrence=$4 WHERE object_id=$1 AND occurrence=$2
		AND NOT EXISTS (SELECT 1 FROM notices x WHERE x.object_id=$3 AND x.principal_id=n.principal_id
		AND x.kind=n.kind AND x.key=n.key AND x.occurrence=$4)`, from, occurrence, to, as)
	return err
}

// HandOverFrom does so for all occurrences from the one given on, which keep
// their names: a series is split there.
func HandOverFrom(ctx context.Context, c *ops.Call, from, to, occurrence string) error {
	_, err := c.Tx.Exec(ctx, `UPDATE notices SET object_id=$2 WHERE object_id=$1 AND occurrence>=$3`, from, to, occurrence)
	return err
}

// Cancel ends every waiting reminder of an object: it is done, cancelled or
// deleted. An empty occurrence means all of them.
func Cancel(ctx context.Context, c *ops.Call, objectID, occurrence string) error {
	if _, err := c.Tx.Exec(ctx, `UPDATE notices SET state='cancelled', lease_until=NULL
		WHERE object_id=$1 AND ($2='' OR occurrence=$2) AND state IN ('planned','failed')`, objectID, occurrence); err != nil {
		return err
	}
	return silence(ctx, c, objectID, occurrence, "")
}

// CancelFor ends the waiting reminders of one person, who did a part of a task
// that each does alone.
func CancelFor(ctx context.Context, c *ops.Call, objectID, occurrence, recipient string) error {
	if _, err := c.Tx.Exec(ctx, `UPDATE notices SET state='cancelled', lease_until=NULL
		WHERE object_id=$1 AND occurrence=$2 AND principal_id=$3 AND state IN ('planned','failed')`, objectID, occurrence, recipient); err != nil {
		return err
	}
	return silence(ctx, c, objectID, occurrence, recipient)
}

// silence stops messages still on their way to phones and their buttons.
func silence(ctx context.Context, c *ops.Call, objectID, occurrence, recipient string) error {
	_, err := c.Tx.Exec(ctx, `UPDATE deliveries d SET token_hash=NULL, state=CASE WHEN d.state IN ('planned','sending') THEN 'failed' ELSE d.state END,
		error=CASE WHEN d.state IN ('planned','sending') THEN 'not_needed' ELSE d.error END
		FROM notices n WHERE n.id=d.notice_id AND n.object_id=$1 AND ($2='' OR n.occurrence=$2) AND ($3='' OR n.principal_id::text=$3) AND d.channel<>$4`,
		objectID, occurrence, recipient, hubChannel)
	return err
}

// Snooze postpones only the reminding of one person; the term of the task does
// not move. Reminders due before the new time are dropped.
func Snooze(ctx context.Context, c *ops.Call, objectID, kind, occurrence, recipient string, until time.Time) error {
	if !until.After(c.Now) {
		return domain.ErrInvalid.WithMessage(i18n.T("Odložit jde jen na pozdější čas."))
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE notices SET state='cancelled', lease_until=NULL
		WHERE object_id=$1 AND occurrence=$2 AND principal_id=$3 AND state IN ('planned','failed') AND at<=$4 AND key<>$5`,
		objectID, occurrence, recipient, until, snoozeKey); err != nil {
		return err
	}
	// A message that still waits for the phone must not ring now and then again.
	if err := silence(ctx, c, objectID, occurrence, recipient); err != nil {
		return err
	}
	return put(ctx, c, objectID, kind, Plan{Recipient: recipient, Occurrence: occurrence, Key: snoozeKey, At: until, Exact: true})
}

// doubled tells that another reminder of the same occurrence says at the same
// moment what this one would: a postponed one, which the recipient chose, says
// it for any other, and a reminder of a lead also gives way to another one. The moment is where quiet hours put the
// planned time, so it is the same after an outage, and the choice between two
// waiting ones does not depend on who comes first: two workers agree.
func doubled(ctx context.Context, c *ops.Call, n Notice, pref Settings) (bool, error) {
	if n.Key == snoozeKey {
		return false, nil
	}
	rows, err := c.Tx.Query(ctx, `SELECT id::text, key, at, exact, latest, state FROM notices WHERE object_id=$1 AND principal_id=$2 AND kind=$3
		AND occurrence=$4 AND id<>$5 AND (key=$6 OR $7) AND state IN ('planned','sent','confirmed','missed')`,
		n.ObjectID, n.Recipient, n.Kind, n.Occurrence, n.ID, snoozeKey, n.Latest != nil)
	if err != nil {
		return false, err
	}
	moment, yes := pref.moment(n, c.Location), false
	var o Notice
	var key, state string
	_, err = pgx.ForEachRow(rows, []any{&o.ID, &key, &o.At, &o.Exact, &o.Latest, &state}, func() error {
		if pref.moment(o, c.Location).Equal(moment) {
			if key == snoozeKey {
				yes = true
				return nil
			}
			// Told already, or the one to tell: a chosen time, then the later plan.
			yes = yes || state != "planned" || o.Exact && !n.Exact ||
				o.Exact == n.Exact && (o.At.After(n.At) || o.At.Equal(n.At) && o.ID < n.ID)
		}
		return nil
	})
	return yes, err
}

// moment is when a planned reminder is to be said: its time, or the end of the
// quiet hours that time falls into.
func (s Settings) moment(n Notice, loc *time.Location) time.Time {
	if until, held := s.holds(n, n.At, loc); held {
		return until
	}
	return n.At
}

// OnTime tells whether a reminder of the record says at the moment of n what n
// would say: one delivered or about to be delivered. That is one planned for the
// same time, or one whose moment is the same, taken as doubled takes it: where
// quiet hours put the planned time, so that two leads they bring together are
// one. The moment of saying is when n was delivered, or now. With deliveredOnly
// what is merely planned does not count: it is not going to be said.
func OnTime(ctx context.Context, c *ops.Call, objectID string, n Notice, deliveredOnly bool) (bool, error) {
	when := c.Now
	if err := c.Tx.QueryRow(ctx, `SELECT coalesce((SELECT sent_at FROM notices WHERE id=$1),$2)`, n.ID, c.Now).Scan(&when); err != nil {
		return false, err
	}
	pref, err := settingsOf(ctx, c, n.Recipient)
	if err != nil {
		return false, err
	}
	moment := pref.moment(n, c.Location)
	rows, err := c.Tx.Query(ctx, `SELECT at, state, exact, latest, coalesce(not_before,at), sent_at FROM notices
		WHERE object_id=$1 AND principal_id=$2 AND (state IN ('sent','confirmed') OR state='planned' AND NOT $3)`, objectID, n.Recipient, deliveredOnly)
	if err != nil {
		return false, err
	}
	var other Notice
	var state string
	var due time.Time
	var sent *time.Time
	found := false
	_, err = pgx.ForEachRow(rows, []any{&other.At, &state, &other.Exact, &other.Latest, &due, &sent}, func() error {
		ref := n.At
		if !other.At.Equal(n.At) {
			if !pref.moment(other, c.Location).Equal(moment) {
				return nil
			}
			ref = moment
		}
		if state != "planned" {
			// Delivered at that moment, or put off and yet before this one.
			found = found || !due.After(ref) || sent != nil && !sent.After(when)
			return nil
		}
		if due.After(when) {
			return nil
		}
		_, held := pref.holds(other, when, c.Location)
		found = found || !held
		return nil
	})
	return found, err
}

// Planned tells the author how the reminding stands, right in the answer.
type Planned struct {
	State    string     `json:"state"`             // planned, none
	At       *time.Time `json:"at,omitempty"`      // the next reminder of the caller, UTC
	Count    int        `json:"count"`             // waiting reminders of everyone the caller may plan for
	Channels []string   `json:"channels"`          // hub, mobile: where the caller is reached
	Warning  string     `json:"warning,omitempty"` // what will not work, in Czech
}

// Status of an object the caller loaded.
func Status(ctx context.Context, c *ops.Call, objectID string) (Planned, error) {
	p := Planned{State: "none", Channels: []string{"hub"}}
	var mobile bool
	err := c.Tx.QueryRow(ctx, `SELECT count(DISTINCT (principal_id,occurrence,coalesce(not_before,at))), min(coalesce(not_before,at)) FILTER (WHERE principal_id=$2),
			EXISTS(SELECT 1 FROM notify_devices WHERE principal_id=$2 AND verified_at IS NOT NULL)
		FROM notices WHERE object_id=$1 AND state='planned'`, objectID, c.ID.Principal.ID).Scan(&p.Count, &p.At, &mobile)
	if err != nil {
		return p, err
	}
	if p.At != nil {
		at := p.At.UTC()
		p.At = &at
	}
	if p.Count > 0 {
		p.State = "planned"
	}
	if mobile {
		p.Channels = append(p.Channels, "mobile")
		if p.At != nil && connect.LocalOnly(c.Env.BaseURL) {
			p.Warning = localLink
		}
	} else if p.At != nil {
		p.Warning = i18n.T("Upozornění uvidíte jen ve schránce Hubu: telefon zatím není připojený (Upozornění → Telefony a tiché hodiny).")
	}
	return p, nil
}

// Job is regular work of the Hub itself, such as preparing occurrences.
type Job struct {
	Name string
	// Next says when to run again after a run that began at the given time.
	Next func(e *ops.Env, after time.Time) time.Time
	Run  func(ctx context.Context, c *ops.Call) error // without an identity, in one transaction
	// Steps, instead of Run, is for work that must not be one transaction. It
	// lists what there is to do in a transaction of its own; each step then has
	// one of its own, with no other one held. A step that fails is only logged.
	Steps func(ctx context.Context, c *ops.Call) ([]func(context.Context, *ops.Call) error, error)
	// Narrows: the work may hide or delete a record, so it is put off while a
	// message is on its way (ops.TryHoldSends).
	Narrows bool
}

var jobs []Job

// RegisterJob is called while the program starts.
func RegisterJob(j Job) { jobs = append(jobs, j) }

// Every is Next for work repeated after a fixed time.
func Every(d time.Duration) func(*ops.Env, time.Time) time.Time {
	return func(_ *ops.Env, after time.Time) time.Time { return after.Add(d) }
}

// text asks the source on behalf of c.ID, if that person may read such records.
func text(ctx context.Context, c *ops.Call, n Notice) (Message, bool, error) {
	src, known := sources[n.Kind]
	if !known || !c.May(ctx, core.KindOf(n.ObjectKind).Tool) {
		return Message{}, false, nil
	}
	return src.Text(ctx, c, n)
}

func scanNotice(r pgx.CollectableRow) (n Notice, err error) {
	err = r.Scan(&n.ID, &n.ObjectID, &n.Recipient, &n.Kind, &n.Occurrence, &n.Key, &n.At, &n.Exact, &n.Latest, &n.ObjectKind)
	return n, err
}

const noticeColumns = `n.id::text, n.object_id::text, n.principal_id::text, n.kind, n.occurrence, n.key, n.at, n.exact, n.latest,
	(SELECT nk.kind FROM objects nk WHERE nk.id=n.object_id)`
