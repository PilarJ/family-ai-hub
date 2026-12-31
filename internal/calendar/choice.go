package calendar

// Which calendar a new event goes to, and what waits to be sent from it.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"
	"familyhub/internal/recur"

	"github.com/jackc/pgx/v5"
)

// feed is a connection nobody can write to, so it says nothing about where the
// events of a space belong.
const feed = "ics"

// preferred is the default one of the calendars, else the oldest.
func preferred(list []Calendar) Calendar {
	if i := slices.IndexFunc(list, func(x Calendar) bool { return x.Default }); i >= 0 {
		return list[i]
	}
	return list[0]
}

func lockDefault(ctx context.Context, c *ops.Call, spaceID string) error {
	_, err := c.Tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('calendar.default.'||$1::text,0))`, spaceID)
	return err
}

// chosenCalendar is where an event goes that names no calendar by its ID.
func chosenCalendar(ctx context.Context, c *ops.Call, in CreateIn) (Calendar, error) {
	if in.CalendarOf != "" {
		cal, err := calendarOf(ctx, c, in.CalendarOf, in.Space, true)
		if err == nil && cal.ID == "" {
			err = invalid(i18n.T("Tento člověk nemá kalendář, do kterého jde zapisovat, nebo jich má víc a žádný není výchozí. Vyberte kalendář z calendar_list."))
		}
		return cal, err
	}
	if len(in.People) == 1 {
		if cal, err := calendarOf(ctx, c, in.People[0], in.Space, false); err != nil || cal.ID != "" {
			return cal, err
		}
	}
	return defaultCalendar(ctx, c, in.Space)
}

// calendarOf is the calendar of one person the caller may write to: the only
// one, or the only default one; empty when there is no such. Calendars only in
// the Hub count when local allows it and the person has no connected one.
func calendarOf(ctx context.Context, c *ops.Call, name, space string, local bool) (Calendar, error) {
	where, args := `cl.person_id IS NOT NULL AND NOT cl.read_only AND o.archived_at IS NULL`, pgx.NamedArgs{}
	if space != "" {
		a, err := core.SpaceFor(c, space)
		if err != nil {
			return Calendar{}, err
		}
		where, args["space"] = where+` AND o.space_id=@space`, a.Space.ID
	}
	list, err := calendars(ctx, c, where, args)
	if err != nil {
		return Calendar{}, err
	}
	who := map[string]string{} // space -> the person of that name there
	var connected, inHub []Calendar
	for _, x := range list {
		if !x.Writable {
			continue
		}
		if _, known := who[x.SpaceID]; !known {
			p, err := core.FindReader(ctx, c, x.SpaceID, name)
			if err != nil && domain.AsError(err).Code != domain.ErrInvalid.Code {
				return Calendar{}, err
			}
			who[x.SpaceID] = p.ID
		}
		switch {
		case who[x.SpaceID] != x.PersonID:
		case x.Connected != "":
			connected = append(connected, x)
		case local:
			inHub = append(inHub, x)
		}
	}
	if len(connected) == 0 {
		connected = inHub
	}
	if len(connected) > 1 {
		connected = slices.DeleteFunc(connected, func(x Calendar) bool { return !x.Default })
	}
	if len(connected) != 1 {
		return Calendar{}, nil
	}
	return connected[0], nil
}

// defaultCalendar is where the events of a space go: a connected calendar the
// Hub may write to, before one only in the Hub. The latter is made when there
// is no calendar yet, but never beside a connected one that is only read.
func defaultCalendar(ctx context.Context, c *ops.Call, space string) (Calendar, error) {
	a, err := core.SpaceFor(c, space)
	if err != nil {
		return Calendar{}, err
	}
	// Two first events at once must not make two calendars.
	if err := lockDefault(ctx, c, a.Space.ID); err != nil {
		return Calendar{}, err
	}
	list, err := calendars(ctx, c, `o.space_id=@space AND o.archived_at IS NULL`, pgx.NamedArgs{"space": a.Space.ID})
	if err != nil {
		return Calendar{}, err
	}
	var connected, local []Calendar
	var closed []string
	for _, x := range list {
		switch {
		case x.Connected == "" && !x.ReadOnly:
			local = append(local, x)
		case x.Connected != "" && !x.ReadOnly:
			connected = append(connected, x)
		case x.Connected != "" && x.Connected != feed:
			closed = append(closed, x.Title)
		}
	}
	switch {
	case len(connected) > 0:
		return preferred(connected), nil
	case len(closed) > 0:
		return Calendar{}, domain.ErrForbidden.WithMessage(fmt.Sprintf(
			i18n.T("Do připojeného kalendáře „%s“ Hub zatím nesmí zapisovat, událost proto nevznikla. Povolte zápis v části Kalendář > Připojení, nebo vyberte jiný kalendář."),
			strings.Join(closed, "“, „")))
	case len(local) > 0:
		return preferred(local), nil
	}
	name := map[domain.SpaceKind]string{domain.SpacePrivate: i18n.T("Můj kalendář"), domain.SpaceFamily: i18n.T("Rodinný kalendář"),
		domain.SpaceParents: i18n.T("Kalendář rodičů"), domain.SpaceHome: i18n.T("Kalendář domácnosti")}[a.Space.Kind]
	return NewCalendar(ctx, c, name, a.Space.Slug, "", false)
}

// SetPerson says whose the calendar is; an empty name makes it common.
func SetPerson(ctx context.Context, c *ops.Call, cal Calendar, name string) error {
	person := ""
	if strings.TrimSpace(name) != "" {
		p, err := core.FindReader(ctx, c, cal.SpaceID, name)
		if err != nil {
			return err
		}
		person = p.ID
	}
	_, err := c.Tx.Exec(ctx, `UPDATE calendars SET person_id=nullif($2,'')::uuid WHERE object_id=$1`, cal.ID, person)
	return err
}

// SetDefault makes the calendar the one new events of its space go to, instead
// of the one that was, or takes that from it.
func SetDefault(ctx context.Context, c *ops.Call, cal Calendar, on bool) error {
	if on && cal.ReadOnly {
		return invalid(i18n.T("Výchozí může být jen kalendář, do kterého Hub smí zapisovat."))
	}
	if err := lockDefault(ctx, c, cal.SpaceID); err != nil {
		return err
	}
	if on {
		if _, err := c.Tx.Exec(ctx, `UPDATE calendars SET default_for=NULL WHERE default_for=$1`, cal.SpaceID); err != nil {
			return err
		}
	}
	_, err := c.Tx.Exec(ctx, `UPDATE calendars SET default_for=CASE WHEN $2 THEN $3::uuid END WHERE object_id=$1`, cal.ID, on, cal.SpaceID)
	return err
}

// DefaultIfNone is SetDefault for a newly connected calendar: a connected one
// that is the default already stays so.
func DefaultIfNone(ctx context.Context, c *ops.Call, cal Calendar) error {
	if err := lockDefault(ctx, c, cal.SpaceID); err != nil {
		return err
	}
	var have bool
	if err := c.Tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM calendars k JOIN cal_bindings b ON b.calendar_id=k.object_id
		WHERE k.default_for=$1 AND NOT k.read_only)`, cal.SpaceID).Scan(&have); err != nil || have {
		return err
	}
	return SetDefault(ctx, c, cal, true)
}

// sendSoon says that a connected calendar has a change to be sent: the loop of
// package calsync looks for these every few seconds, also for changes made in
// another process.
func sendSoon(ctx context.Context, c *ops.Call, calendarID string) error {
	_, err := c.Tx.Exec(ctx, `INSERT INTO cal_changes(calendar_id) SELECT calendar_id FROM cal_bindings WHERE calendar_id=$1 AND may_write`, calendarID)
	return err
}

// States of Outgoing.
const (
	OutWaiting  = "waiting"
	OutFailed   = "failed"
	OutConflict = "conflict"
)

// Outgoing says that an event is not yet in the connected calendar as it is in
// the Hub.
type Outgoing struct {
	State string `json:"state"` // waiting, failed or conflict
	Note  string `json:"note"`
}

// outgoing compares the event with what was last agreed on with the other side;
// nil when there is nothing to send.
func outgoing(ctx context.Context, c *ops.Call, ev Event) (*Outgoing, error) {
	// A shared device does not see all of a series, so it cannot compare.
	if c.ID == nil || c.ID.Aloud || c.ID.Principal.SharedDevice() {
		return nil, nil
	}
	id := ev.ID
	if ev.SeriesID != "" {
		id = ev.SeriesID
	}
	var failed, synced string
	var linked, disputed, reaches bool
	err := c.Tx.QueryRow(ctx, `SELECT b.last_error, l.href IS NOT NULL, coalesce(l.synced_hash,''),
		EXISTS(SELECT 1 FROM cal_conflicts x WHERE x.binding_id=b.id AND x.object_id=e.object_id),
		e.span_to IS NULL OR e.span_to>=$2::text::date-b.past_days
		FROM events e JOIN cal_bindings b ON b.calendar_id=e.calendar_id AND b.may_write
		LEFT JOIN cal_links l ON l.binding_id=b.id AND l.object_id=e.object_id WHERE e.object_id=$1 LIMIT 1`,
		id, recur.DateOf(c.Now, c.Location).String()).Scan(&failed, &linked, &synced, &disputed, &reaches)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if disputed {
		return &Outgoing{OutConflict, i18n.T("V připojeném kalendáři je jiná verze události. Která platí, rozhodněte v části Kalendář > Připojení.")}, nil
	}
	local, err := ReadResource(ctx, c, id)
	if err != nil {
		return nil, err
	}
	switch {
	case local.Locked,
		linked && !local.Gone && local.Hash() == synced,
		!linked && (local.Gone || !reaches):
		return nil, nil
	case failed != "":
		return &Outgoing{OutFailed, i18n.T("V připojeném kalendáři změna ještě není, poslední pokus se nezdařil: ") + failed}, nil
	}
	return &Outgoing{OutWaiting, i18n.T("Do připojeného kalendáře se změna odešle během chvilky.")}, nil
}
