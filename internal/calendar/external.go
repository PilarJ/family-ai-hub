package calendar

// What package calsync needs: an event and its changed occurrences as one
// resource, the way other calendars keep them. Every function acts with the
// caller's rights.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"

	"github.com/jackc/pgx/v5"
)

// Resource is a whole event or series.
type Resource struct {
	UID       string          `json:"uid"`
	Master    Spec            `json:"master"`
	Overrides map[string]Spec `json:"overrides,omitempty"` // by the original key of the occurrence
	Locked    bool            `json:"locked,omitempty"`    // has something the Hub cannot express
}

// Hash is equal for two resources that say the same. UID is left out: it is an
// identity, not content.
func (r Resource) Hash() string {
	norm := func(s Spec) Spec {
		s.StartCounts = false
		s.Days, s.Minutes = max(s.Days, 1), max(s.Minutes, 0)
		if s.AllDay {
			s.Time, s.TZ, s.Minutes = "", "", 0
		} else {
			s.Days = 1
		}
		s.Later = s.Later && !s.AllDay && s.Rule == nil
		s.Title, s.Place, s.Note = strings.TrimSpace(s.Title), strings.TrimSpace(s.Place), strings.TrimSpace(s.Note)
		s.ExDates, s.RDates = slices.Clone(s.ExDates), slices.Clone(s.RDates)
		slices.Sort(s.ExDates)
		slices.Sort(s.RDates)
		return s
	}
	overrides := map[string]Spec{}
	for k, v := range r.Overrides {
		overrides[k] = norm(v)
	}
	raw, _ := json.Marshal([]any{norm(r.Master), overrides}) // plain values cannot fail
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// Local is a resource as the Hub has it.
type Local struct {
	Resource
	ID         string
	CalendarID string
	Gone       bool // cancelled or deleted
}

// ReadResource reads a series (not one of its changed occurrences).
func ReadResource(ctx context.Context, c *ops.Call, id string) (Local, error) {
	ev, err := Get(ctx, c, id)
	if err != nil {
		if domain.AsError(err).Code == domain.ErrNotFound.Code {
			return Local{ID: id, Gone: true}, nil
		}
		return Local{}, err
	}
	out := Local{ID: id, CalendarID: ev.CalendarID, Gone: ev.Status == Cancelled,
		Resource: Resource{UID: ev.row.uid, Master: ev.row.Spec, Locked: ev.row.locked}}
	children, err := query(ctx, c, `e.master_id=@master`, `ORDER BY e.occurrence`, pgx.NamedArgs{"master": id})
	if err != nil {
		return out, err
	}
	for _, child := range children {
		if out.Overrides == nil {
			out.Overrides = map[string]Spec{}
		}
		out.Overrides[child.row.key] = child.row.Spec
	}
	return out, nil
}

// LockResource is ReadResource for a decision about writing: the series and its
// changed occurrences are locked first, in that order, so that what is read
// cannot change before the transaction ends.
func LockResource(ctx context.Context, c *ops.Call, id string) (Local, error) {
	lock := func(id string) error {
		_, err := core.Lock(ctx, c, KindEvent, id, 0)
		if err != nil && domain.AsError(err).Code == domain.ErrNotFound.Code {
			return nil
		}
		return err
	}
	if err := lock(id); err != nil {
		return Local{}, err
	}
	children, err := query(ctx, c, `e.master_id=@master`, `ORDER BY e.occurrence`, pgx.NamedArgs{"master": id})
	if err != nil {
		return Local{}, err
	}
	for _, child := range children {
		if err := lock(child.ID); err != nil {
			return Local{}, err
		}
	}
	return ReadResource(ctx, c, id)
}

// Repeats tells whether the resource is a series.
func (r Resource) Repeats() bool { return r.Master.Rule != nil || len(r.Master.RDates) > 0 }

// Blocks tells whether the event is time blocked for a task. Such time does not
// repeat, wherever the change comes from.
func Blocks(ctx context.Context, c *ops.Call, id string) (yes bool, err error) {
	err = c.Tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE object_id=$1 AND todo_id IS NOT NULL AND status='active')`, id).Scan(&yes)
	return yes, err
}

// StoreResource writes what came from outside into the calendar; id "" makes a
// new event. It returns the id of the series.
func StoreResource(ctx context.Context, c *ops.Call, calendarID, id string, r Resource) (string, error) {
	cal, err := GetCalendar(ctx, c, calendarID)
	if err != nil {
		return "", err
	}
	clean := func(s Spec) Spec {
		s.Title = clip(strings.TrimSpace(s.Title), 300)
		if s.Title == "" {
			s.Title = i18n.T("(bez názvu)")
		}
		s.Place, s.Note = clip(strings.TrimSpace(s.Place), 300), clip(s.Note, 4000)
		return s
	}
	x := row{Spec: clean(r.Master), calendarID: calendarID, uid: r.UID, locked: r.Locked}
	if id == "" {
		if id, err = insert(ctx, c, x, false); err != nil {
			return "", err
		}
	} else {
		o, err := core.LockWritable(ctx, c, KindEvent, id, 0)
		if err != nil {
			return "", err
		}
		old, err := Get(ctx, c, id)
		if err != nil {
			return "", err
		}
		// People, reminders and the link to a task are the Hub's own and stay.
		x = old.row
		x.Spec, x.uid, x.locked = clean(r.Master), r.UID, r.Locked
		// A cancelled event that comes back has no claim on the task for which
		// other time has been blocked since.
		if old.Status == Cancelled && x.todoID != "" {
			var taken bool
			if err := c.Tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE todo_id=$1 AND status='active' AND master_id IS NULL)`,
				x.todoID).Scan(&taken); err != nil {
				return "", err
			}
			if taken {
				if err := unblock(ctx, c, id, &x); err != nil {
					return "", err
				}
			}
		}
		// A series holds no task: who takes it over gives up the blocked time.
		if r.Repeats() && x.todoID != "" {
			if err := unblock(ctx, c, id, &x); err != nil {
				return "", err
			}
		}
		if err := change(ctx, c, &o, x, nil, "synced", nil); err != nil {
			return "", err
		}
	}
	series, err := Get(ctx, c, id)
	if err != nil {
		return "", err
	}
	have, err := overrides(ctx, c, id)
	if err != nil {
		return "", err
	}
	overrides := maps.Clone(r.Overrides)
	if overrides == nil {
		overrides = map[string]Spec{}
	}
	revived, err := restore(ctx, c, series, r.Master.ExDates, clean, have, overrides)
	if err != nil {
		return "", err
	}
	for key, spec := range overrides {
		child := row{Spec: clean(spec), calendarID: cal.ID, uid: r.UID, masterID: id, key: key, locked: r.Locked}
		if other := have[key]; other != "" {
			delete(have, key)
			o, err := core.LockWritable(ctx, c, KindEvent, other, 0)
			if err != nil {
				return "", err
			}
			old, err := Get(ctx, c, other)
			if err != nil {
				return "", err
			}
			child.people, child.remind, child.pickupID, child.prepare = old.row.people, old.row.remind, old.row.pickupID, old.row.prepare
			child.ownQuiet, child.source, child.defaultID = old.row.ownQuiet, old.row.source, old.row.defaultID
			if err := change(ctx, c, &o, child, nil, "synced", nil); err != nil {
				return "", err
			}
			if revived[other] {
				if err := passOn(ctx, c, id, key, other, child.Spec.Key()); err != nil {
					return "", err
				}
			}
			if err := refresh(ctx, c, other); err != nil {
				return "", err
			}
			continue
		}
		// A new exception starts with what the Hub keeps for the series; its
		// sensitivity is the series' and no mark of its own.
		child.people, child.remind, child.pickupID, child.prepare = series.row.people, series.row.remind, series.row.pickupID, series.row.prepare
		child.source, child.defaultID = series.row.source, series.byDefault()
		other, err := insert(ctx, c, child, series.Quiet)
		if err != nil {
			return "", err
		}
		if err := passOn(ctx, c, id, key, other, child.Spec.Key()); err != nil {
			return "", err
		}
		if err := refresh(ctx, c, other); err != nil {
			return "", err
		}
	}
	// Back to what the series says, or cancelled.
	for _, other := range have {
		if err := drop(ctx, c, other); err != nil {
			return "", err
		}
	}
	return id, refresh(ctx, c, id)
}

// unblock ends the tie of an event to the task it blocked time for. A change
// of the event does not write the task, so it is done here.
func unblock(ctx context.Context, c *ops.Call, id string, x *row) error {
	if _, err := c.Tx.Exec(ctx, `UPDATE events SET todo_id=NULL WHERE object_id=$1`, id); err != nil {
		return err
	}
	err := core.Unlink(ctx, c, id, x.todoID, "blocks")
	x.todoID = ""
	return err
}

// RemoveResource cancels an event that is gone where it came from. The record
// stays as history, a linked task stays as it is.
func RemoveResource(ctx context.Context, c *ops.Call, id string) error {
	o, err := core.LockWritable(ctx, c, KindEvent, id, 0)
	if err != nil {
		if domain.AsError(err).Code == domain.ErrNotFound.Code {
			return nil
		}
		return err
	}
	ev, err := Get(ctx, c, id)
	if err != nil {
		return err
	}
	if ev.Status == Cancelled {
		return nil
	}
	x := ev.row
	x.Cancelled = true
	if err := dropAll(ctx, c, id, ""); err != nil {
		return err
	}
	if err := change(ctx, c, &o, x, nil, "cancelled", map[string]any{"by": "sync"}); err != nil {
		return err
	}
	return refresh(ctx, c, id)
}

// Candidate is an event of a calendar that may be sent out.
type Candidate struct{ ID, UID string }

// CandidateLimit bounds what one run offers; the next one goes on, as what was
// sent is left out of the choice.
var CandidateLimit = 2000

// Candidates are the active series of a calendar that reach into days from
// "from" on, without those in skip.
func Candidates(ctx context.Context, c *ops.Call, calendarID, from string, skip []string) ([]Candidate, error) {
	list, err := query(ctx, c, `e.calendar_id=@calendar AND e.master_id IS NULL AND e.status='active' AND NOT e.locked
		AND (e.span_to IS NULL OR e.span_to>=@from::text::date) AND NOT e.object_id::text=ANY(@skip)`, `ORDER BY o.created_at, o.id LIMIT @limit`,
		pgx.NamedArgs{"calendar": calendarID, "from": from, "skip": append([]string{}, skip...), "limit": CandidateLimit})
	if err != nil {
		return nil, err
	}
	out := make([]Candidate, len(list))
	for i, ev := range list {
		out[i] = Candidate{ev.ID, ev.row.uid}
	}
	return out, nil
}

// ByUID finds an active series with this identity in the space of the calendar,
// wherever it came from.
func ByUID(ctx context.Context, c *ops.Call, calendarID, uid string) (id, inCalendar string, err error) {
	err = c.Tx.QueryRow(ctx, `SELECT e.object_id::text, e.calendar_id::text FROM events e JOIN objects o ON o.id=e.object_id
		JOIN objects cal ON cal.id=$1 WHERE e.uid=$2 AND e.master_id IS NULL AND e.status='active' AND o.deleted_at IS NULL
		AND o.space_id=cal.space_id ORDER BY (e.calendar_id=$1) DESC, o.created_at LIMIT 1`, calendarID, uid).Scan(&id, &inCalendar)
	if err == pgx.ErrNoRows {
		err = nil
	}
	return id, inCalendar, err
}

// SetReadOnly closes a calendar for changes in the Hub, or opens it again.
func SetReadOnly(ctx context.Context, c *ops.Call, calendarID string, readOnly bool) error {
	_, err := c.Tx.Exec(ctx, `UPDATE calendars SET read_only=$2 WHERE object_id=$1`, calendarID, readOnly)
	return err
}

// restore prepares the occurrences that are to have a record although the other
// side may not say so: a record taken out of the series is the same one when
// its occurrence comes back, and one for which the Hub keeps settings of its own
// keeps them also when the other side has it as the series says. It adds those
// to overrides, puts the revived records into have and names them.
func restore(ctx context.Context, c *ops.Call, series Event, exdates []string, clean func(Spec) Spec, have map[string]string, overrides map[string]Spec) (map[string]bool, error) {
	rows, err := c.Tx.Query(ctx, `SELECT e.was_occurrence, e.object_id::text FROM events e JOIN objects o ON o.id=e.object_id
		WHERE e.was_master=$1 AND e.master_id IS NULL AND o.deleted_at IS NULL ORDER BY o.updated_at DESC, o.id`, series.ID)
	if err != nil {
		return nil, err
	}
	gone := map[string]string{}
	var key, id string
	if _, err := pgx.ForEachRow(rows, []any{&key, &id}, func() error {
		if gone[key] == "" {
			gone[key] = id
		}
		return nil
	}); err != nil {
		return nil, err
	}
	known := maps.Clone(gone)
	maps.Copy(known, have)
	revived := map[string]bool{}
	for _, key := range slices.Sorted(maps.Keys(known)) {
		if _, ok := series.row.At(key, c.Location); !ok || slices.Contains(exdates, key) {
			continue
		}
		if _, ok := overrides[key]; !ok {
			ev, err := Get(ctx, c, known[key])
			if err != nil {
				return nil, err
			}
			if !ownSettings(ev.row, series.row) {
				continue
			}
			spec, err := single(c, series.row.Spec, key)
			if err != nil {
				return nil, err
			}
			overrides[key] = clean(spec)
		}
		if have[key] == "" && gone[key] != "" {
			if _, err := c.Tx.Exec(ctx, `UPDATE events SET master_id=was_master, occurrence=was_occurrence, was_master=NULL, was_occurrence=''
				WHERE object_id=$1`, gone[key]); err != nil {
				return nil, err
			}
			have[key], revived[gone[key]] = gone[key], true
		}
	}
	return revived, nil
}

// ownSettings tells whether somebody set for this occurrence something else
// than the series has, of what the Hub alone keeps.
func ownSettings(x, series row) bool {
	return x.ownQuiet || x.prepare != series.prepare || x.pickupID != series.pickupID ||
		!slices.Equal(x.remind, series.remind) || !slices.Equal(x.people, series.people)
}
