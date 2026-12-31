package pets

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/identity"
	"familyhub/internal/ops"
	"familyhub/internal/recur"
	"familyhub/internal/todo"

	"github.com/jackc/pgx/v5"
)

type createIn struct {
	Name    string `json:"name" desc:"Jméno zvířete." max:"100"`
	Species string `json:"species,omitempty" desc:"Druh: pes, kočka…" max:"100"`
	Note    string `json:"note,omitempty" desc:"Poznámka ke zvířeti." max:"4000"`
	Space   string `json:"space,omitempty" desc:"Prostor; bez něj rodinný."`
	Quiet   bool   `json:"quiet,omitempty" desc:"Citlivé: nikdy na panelu ani hlasem."`
}

func familySpace(c *ops.Call) string {
	for _, a := range c.ID.Access {
		if a.Space.Kind == domain.SpaceFamily {
			return a.Space.Slug
		}
	}
	return ""
}

func create(ctx context.Context, c *ops.Call, in createIn) (Card, error) {
	space := in.Space
	if space == "" {
		space = familySpace(c)
	}
	o, err := core.Insert(ctx, c, core.New{Kind: Kind, Space: space, Title: in.Name, Body: in.Species + "\n" + in.Note, Quiet: in.Quiet})
	if err != nil {
		return Card{}, err
	}
	if _, err := c.Tx.Exec(ctx, `INSERT INTO pets(object_id,species,note) VALUES($1,$2,$3)`, o.ID, strings.TrimSpace(in.Species), in.Note); err != nil {
		return Card{}, err
	}
	return get(ctx, c, getIn{ID: o.ID})
}

type updateIn struct {
	ID       string  `json:"id" desc:"ID zvířete."`
	Version  int     `json:"version" desc:"Verze, kterou jsi viděl." min:"1"`
	Name     *string `json:"name,omitempty" desc:"Nové jméno." max:"100"`
	Species  *string `json:"species,omitempty" desc:"Druh zvířete." max:"100"`
	Note     *string `json:"note,omitempty" desc:"Poznámka ke zvířeti." max:"4000"`
	Quiet    *bool   `json:"quiet,omitempty" desc:"Citlivé: nikdy na panelu ani hlasem."`
	Archived *bool   `json:"archived,omitempty" desc:"Vyřadit (historie zůstane)."`
}

func update(ctx context.Context, c *ops.Call, in updateIn) (Card, error) {
	// Tasks first, the animal after them: the order of completing one.
	var made []madeTask
	if (in.Name != nil || in.Quiet != nil) && core.ValidID(in.ID) {
		var err error
		if made, err = madeTasks(ctx, c, in.ID); err != nil {
			return Card{}, err
		}
	}
	o, err := core.LockWritable(ctx, c, Kind, in.ID, in.Version)
	if err != nil {
		return Card{}, err
	}
	p, err := find(ctx, c, o.ID)
	if err != nil {
		return Card{}, err
	}
	if in.Species != nil {
		p.Species = strings.TrimSpace(*in.Species)
	}
	if in.Note != nil {
		p.Note = *in.Note
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE pets SET species=$2, note=$3 WHERE object_id=$1`, o.ID, p.Species, p.Note); err != nil {
		return Card{}, err
	}
	body, name, quiet := p.Species+"\n"+p.Note, o.Title, o.Quiet
	if err := core.Update(ctx, c, &o, core.Change{Title: in.Name, Quiet: in.Quiet, Archived: in.Archived, Body: &body}, "updated", nil); err != nil {
		return Card{}, err
	}
	if o.Title != name || o.Quiet != quiet {
		if err := follow(ctx, c, o, made); err != nil {
			return Card{}, err
		}
	}
	return get(ctx, c, getIn{ID: o.ID})
}

// madeTask is an open task a plan or a term of an animal made; what is its
// title without the animal's name.
type madeTask struct{ id, series, what string }

// madeTasks holds the open tasks the caller sees of the plans and terms.
func madeTasks(ctx context.Context, c *ops.Call, petID string) ([]madeTask, error) {
	rows, err := c.Tx.Query(ctx, `SELECT t.object_id::text, coalesce(t.series_id::text,''), pl.type, pl.slot, '' FROM pet_plans pl
			JOIN object_links l ON l.to_id=pl.object_id AND l.relation='about'
			JOIN todos t ON t.object_id=l.from_id AND t.status='open' WHERE pl.pet_id=$1 AND pl.active
		UNION ALL SELECT t.object_id::text, '', '', '', p.label FROM pet_terms p JOIN todos t ON t.object_id=p.todo_id AND t.status='open'
			WHERE p.pet_id=$1 ORDER BY 1`, petID)
	if err != nil {
		return nil, err
	}
	all, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (m madeTask, err error) {
		var typ, part, label string
		if err = r.Scan(&m.id, &m.series, &typ, &part, &label); err == nil && label == "" {
			label = What(typ, part)
		}
		m.what = label
		return m, err
	})
	if err != nil {
		return nil, err
	}
	var out []madeTask
	for _, m := range all {
		_, err := todo.Lock(ctx, c, m.id)
		if errors.Is(err, domain.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// follow gives the plans and the open tasks the animal's name and sensitivity as
// they are now. Nothing else of them changes.
func follow(ctx context.Context, c *ops.Call, pet core.Object, made []madeTask) error {
	title := func(what string) string {
		r := []rune(what + " – " + pet.Title)
		return string(r[:min(len(r), 300)])
	}
	rows, err := c.Tx.Query(ctx, `SELECT object_id::text, type, slot FROM pet_plans WHERE pet_id=$1 ORDER BY object_id`, pet.ID)
	if err != nil {
		return err
	}
	type plan struct{ ID, Type, Part string }
	plans, err := pgx.CollectRows(rows, pgx.RowToStructByPos[plan])
	if err != nil {
		return err
	}
	for _, p := range plans {
		o, err := core.LockSystem(ctx, c, p.ID)
		if errors.Is(err, domain.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		name := title(What(p.Type, p.Part))
		if err := core.Update(ctx, c, &o, core.Change{Title: &name, Quiet: &pet.Quiet}, "updated", nil); err != nil {
			return err
		}
	}
	done := map[string]bool{} // series handled
	for _, m := range made {
		scope := ""
		if m.series != "" {
			if done[m.series] {
				continue
			}
			done[m.series], scope = true, "all"
		}
		name := title(m.what)
		if _, err := todo.Update(ctx, c, todo.UpdateIn{ID: m.id, Scope: scope, Title: &name, Quiet: &pet.Quiet}); err != nil {
			return err
		}
	}
	// A day somebody changed on its own is not reached through the series.
	for _, m := range made {
		t, err := todo.Get(ctx, c, m.id)
		if errors.Is(err, domain.ErrNotFound) {
			continue // the series made it anew
		}
		if err != nil {
			return err
		}
		if name := title(m.what); t.Status == todo.Open && (t.Title != name || t.Quiet != pet.Quiet) {
			if _, err := todo.Update(ctx, c, todo.UpdateIn{ID: m.id, Title: &name, Quiet: &pet.Quiet}); err != nil {
				return err
			}
		}
	}
	return nil
}

type logIn struct {
	Pet   string `json:"pet,omitempty" desc:"Jméno nebo ID zvířete; když je jen jedno, vynech." max:"100"`
	Type  string `json:"type" desc:"feeding (krmení), walk (venčení), care (péče), vet (návštěva veterináře)." enum:"feeding,walk,care,vet"`
	Part  string `json:"part,omitempty" desc:"morning = ráno/snídaně, noon = poledne/oběd, evening = večer/večeře. U krmení povinné, kromě porce navíc." enum:"morning,noon,evening"`
	State string `json:"state,omitempty" desc:"done = stalo se (výchozí), skipped = potvrzeně vynecháno." enum:"done,skipped"`
	At    string `json:"at,omitempty" desc:"Kdy: HH:MM dnes, RRRR-MM-DD, nebo RRRR-MM-DDTHH:MM. Bez něj teď." max:"20"`
	Note  string `json:"note,omitempty" desc:"Poznámka, u veterináře co se dělalo." max:"2000"`
	Extra bool   `json:"extra,omitempty" desc:"Další samostatná porce nebo venčení; jen když to uživatel výslovně řekne po upozornění na existující záznam."`
}

// Logged is the answer: the record, and whether somebody had written it already.
type Logged struct {
	ID         string `json:"id"` // of the record
	Version    int    `json:"version"`
	Visibility string `json:"visibility"`

	Record   Log    `json:"record"`
	Existing bool   `json:"existing"` // nothing was written
	Pet      string `json:"pet"`
}

func (l Logged) Text() string {
	r := l.Record
	what := l.Pet + " – " + r.What
	state := i18n.T("zapsáno")
	if r.State == Skipped {
		state = i18n.T("zapsáno jako vynechané")
	}
	if l.Existing {
		done := i18n.T("hotové")
		if r.State == Skipped {
			done = i18n.T("vynechané")
		}
		return what + i18n.T(": už je zapsané jako ") + done + " (" + r.Who + ", " + r.When + i18n.T("). Nic dalšího se nezapsalo. Pokud šlo o další samostatnou porci, pošlete znovu s extra=true.")
	}
	return what + ": " + state + " (" + r.Who + ", " + r.When + ")."
}

// moment reads when something happened; it cannot be later than now.
func moment(c *ops.Call, s string) (recur.Date, time.Time, error) {
	bad := domain.ErrInvalid.WithMessage(i18n.T("Čas napište jako HH:MM, RRRR-MM-DD nebo RRRR-MM-DDTHH:MM, nejpozději teď."))
	today := recur.DateOf(c.Now, c.Location)
	if s = strings.TrimSpace(s); s == "" {
		return today, c.Now, nil
	}
	day, clock, timed := strings.Cut(strings.Replace(s, " ", "T", 1), "T")
	d := today
	var err error
	if !timed && strings.Contains(s, ":") {
		clock, timed = s, true
	} else if d, err = recur.ParseDate(day); err != nil {
		return d, c.Now, bad
	}
	at := c.Now
	switch {
	case timed:
		if at, err = recur.LocalTime(d, clock, c.Location); err != nil {
			return d, at, bad
		}
	case d != today:
		if at, err = noon(c, d); err != nil {
			return d, at, err
		}
	}
	if d.After(today) || at.After(c.Now.Add(time.Minute)) {
		return d, at, bad
	}
	return d, at, nil
}

// noon stands for a day without a time; local, also when the clocks change.
func noon(c *ops.Call, d recur.Date) (time.Time, error) {
	return recur.LocalTime(d, "12:00", c.Location)
}

// pending carries what the caller said through the completion of a plan's task,
// so that the task and the record stay one fact.
type pending struct {
	actor, note string
	at          time.Time
	created     string // id of the record the completion wrote
}

type pendingKey struct{}

// planTask is the task of the plan for this care and day with the given status.
func planTask(ctx context.Context, c *ops.Call, petID, typ, part string, day recur.Date, status string) (taskID, authorID string, err error) {
	err = c.Tx.QueryRow(ctx, `SELECT t.object_id::text, o.author_id::text FROM pet_plans pl JOIN objects o ON o.id=pl.object_id
		JOIN object_links l ON l.to_id=o.id AND l.relation='about'
		JOIN todos t ON t.object_id=l.from_id AND t.status=$5 AND t.due_date=$4::text::date
		JOIN objects tto ON tto.id=t.object_id AND tto.space_id=o.space_id AND tto.author_id=o.author_id AND tto.deleted_at IS NULL
		WHERE pl.pet_id=$1 AND pl.type=$2 AND pl.slot=$3 AND pl.active AND o.deleted_at IS NULL ORDER BY t.due_at, t.object_id LIMIT 1`,
		petID, typ, part, day.String(), status).Scan(&taskID, &authorID)
	if noRows(err) {
		return "", "", nil
	}
	return taskID, authorID, err
}

// closeTask finishes or skips the plan's task and says whether it did. Who logs
// the care need not be allowed to touch the task itself: the fact holds.
func closeTask(ctx context.Context, c *ops.Call, taskID, authorID, state string, day recur.Date) (bool, error) {
	err := asAuthor(ctx, c, authorID, func(c *ops.Call) error {
		var err error
		if state == Skipped {
			_, err = todo.Skip(ctx, c, todo.SkipIn{ID: taskID})
		} else {
			_, err = todo.Complete(ctx, c, todo.CompleteIn{ID: taskID, DoneOn: day.String()})
		}
		return err
	})
	if errors.Is(err, domain.ErrForbidden) || errors.Is(err, domain.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// skippedTask opens the task left out, because the care happened after all.
// Where its series has moved on it stays closed.
func skippedTask(ctx context.Context, c *ops.Call, petID, typ, part string, day recur.Date) (taskID, authorID string, err error) {
	have, err := slotLog(ctx, c, petID, typ, part, day)
	if err != nil {
		return "", "", err
	}
	if have != "" {
		// The record of the care left out is let go of first, so that opening
		// the task does not take it back and completing it changes it, with its
		// history.
		tag, err := c.Tx.Exec(ctx, `UPDATE pet_logs SET auto=false, todo_id=NULL WHERE object_id=$1 AND state='skipped'`, have)
		if err != nil || tag.RowsAffected() == 0 {
			return "", "", err
		}
	}
	taskID, authorID, err = planTask(ctx, c, petID, typ, part, day, todo.Skipped)
	if err != nil || taskID == "" {
		return "", "", err
	}
	if _, err := c.Tx.Exec(ctx, `SAVEPOINT reopen`); err != nil {
		return "", "", err
	}
	err = asAuthor(ctx, c, authorID, func(c *ops.Call) error {
		_, err := todo.Reopen(ctx, c, todo.SkipIn{ID: taskID})
		return err
	})
	if errors.Is(err, domain.ErrStateConflict) || errors.Is(err, domain.ErrForbidden) || errors.Is(err, domain.ErrNotFound) {
		_, err = c.Tx.Exec(ctx, `ROLLBACK TO SAVEPOINT reopen`)
		return "", "", err
	}
	return taskID, authorID, err
}

// asAuthor changes a plan's task as the caller, or as the author of the plan
// where the caller may not touch the task.
func asAuthor(ctx context.Context, c *ops.Call, authorID string, act func(*ops.Call) error) error {
	err := act(c)
	if !errors.Is(err, domain.ErrForbidden) && !errors.Is(err, domain.ErrNotFound) {
		return err
	}
	id, loadErr := identity.Load(ctx, c.Tx, authorID)
	if errors.Is(loadErr, domain.ErrNotFound) {
		return err
	}
	if loadErr != nil {
		return loadErr
	}
	id.ConnectionKind = domain.ConnSession
	return act(c.As(id))
}

// slotLog is the record of this care of this day, if there is one.
func slotLog(ctx context.Context, c *ops.Call, petID, typ, part string, day recur.Date) (id string, err error) {
	if part == "" {
		return "", nil
	}
	err = c.Tx.QueryRow(ctx, `SELECT object_id::text FROM pet_logs WHERE pet_id=$1 AND type=$2 AND slot=$3 AND on_day=$4::text::date
		AND NOT extra AND state<>'void'`, petID, typ, part, day.String()).Scan(&id)
	if noRows(err) {
		return "", nil
	}
	return id, err
}

type record struct {
	petID, typ, part, state, actor, note string
	day                                  recur.Date
	at                                   time.Time
	extra, auto                          bool
	todoID                               string
}

// insertLog writes a record into the animal's space. The caller holds the animal.
func insertLog(ctx context.Context, c *ops.Call, pet core.Object, r record) (string, error) {
	o, err := core.Insert(ctx, c, core.New{Kind: KindLog, Container: pet.ID, Title: What(r.typ, r.part) + " – " + pet.Title, Body: r.note,
		Quiet: pet.Quiet, By: &core.Owner{SpaceID: pet.SpaceID, AuthorID: r.actor}})
	if err != nil {
		return "", err
	}
	_, err = c.Tx.Exec(ctx, `INSERT INTO pet_logs(object_id,pet_id,type,slot,on_day,at,state,actor_id,note,extra,auto,todo_id)
		VALUES($1,$2,$3,$4,$5::text::date,$6,$7,$8,$9,$10,$11,nullif($12,'')::uuid)`,
		o.ID, r.petID, r.typ, r.part, r.day.String(), r.at, r.state, r.actor, r.note, r.extra, r.auto, r.todoID)
	return o.ID, err
}

func log(ctx context.Context, c *ops.Call, in logIn) (Logged, error) {
	p, err := find(ctx, c, in.Pet)
	if err != nil {
		return Logged{}, err
	}
	if p.ArchivedAt != nil {
		return Logged{}, domain.ErrStateConflict.WithMessage(i18n.T("Toto zvíře je vyřazené."))
	}
	if in.State == "" {
		in.State = Done
	}
	if in.Type == Feeding && in.Part == "" && !in.Extra {
		return Logged{}, domain.ErrInvalid.WithMessage(i18n.T("Které jídlo to bylo? Uveďte part (morning, noon, evening), nebo extra pro porci navíc."))
	}
	day, at, err := moment(c, in.At)
	if err != nil {
		return Logged{}, err
	}
	out := Logged{Pet: p.Title}
	said := &pending{actor: c.ID.Principal.ID, note: in.Note, at: at}
	ctx = context.WithValue(ctx, pendingKey{}, said)
	// The task first and the animal after it: the same order as completing it.
	skipped := "" // the task this report left out; the record is one fact with it
	if !in.Extra {
		taskID, author, err := planTask(ctx, c, p.ID, in.Type, in.Part, day, todo.Open)
		if err != nil {
			return out, err
		}
		if taskID == "" && in.State == Done {
			if taskID, author, err = skippedTask(ctx, c, p.ID, in.Type, in.Part, day); err != nil {
				return out, err
			}
		}
		// "Left out" about a care recorded as done writes nothing, so it must
		// not leave the task out either.
		if taskID != "" && in.State == Skipped {
			have, err := slotLog(ctx, c, p.ID, in.Type, in.Part, day)
			if err != nil {
				return out, err
			}
			var given bool
			if have != "" {
				if err := c.Tx.QueryRow(ctx, `SELECT state='done' FROM pet_logs WHERE object_id=$1`, have).Scan(&given); err != nil {
					return out, err
				}
			}
			if given {
				taskID = ""
			}
		}
		if taskID != "" {
			closed, err := closeTask(ctx, c, taskID, author, in.State, day)
			if err != nil {
				return out, err
			}
			if closed && in.State == Skipped {
				skipped = taskID
			}
		}
	}
	// Holding the animal, two confirmations of one meal are one after another.
	// A shared device reaches only what was published for it, and everyone else
	// who sees the animal may say what they did.
	pet, err := core.Lock(ctx, c, Kind, p.ID, 0)
	if err != nil {
		return out, err
	}
	newID := said.created
	if newID == "" && !in.Extra {
		have, err := slotLog(ctx, c, pet.ID, in.Type, in.Part, day)
		if err != nil {
			return out, err
		}
		if have != "" {
			// Care given after it was left out is given, whichever way it is
			// reported. It is then the person's word, not the task's.
			given := false
			if in.State == Done {
				if given, err = giveAfterAll(ctx, c, have, said); err != nil {
					return out, err
				}
				// No task was completed by this, so it stands on its own.
				if given && skipped == "" {
					if _, err := c.Tx.Exec(ctx, `UPDATE pet_logs SET auto=false, todo_id=NULL WHERE object_id=$1`, have); err != nil {
						return out, err
					}
				}
			}
			if _, err := c.Tx.Exec(ctx, `UPDATE pet_logs SET todo_id=coalesce(todo_id,nullif($2,'')::uuid) WHERE object_id=$1`, have, skipped); err != nil {
				return out, err
			}
			out.Existing = !given
			return out, out.read(ctx, c, have)
		}
	}
	if newID == "" {
		newID, err = insertLog(ctx, c, pet, record{petID: pet.ID, typ: in.Type, part: in.Part, state: in.State, actor: c.ID.Principal.ID,
			note: in.Note, day: day, at: at, extra: in.Extra, auto: skipped != "", todoID: skipped})
		if err != nil {
			return out, err
		}
	}
	return out, out.read(ctx, c, newID)
}

// read fills in the record of the answer.
func (l *Logged) read(ctx context.Context, c *ops.Call, id string) error {
	var err error
	if l.Record, err = logByID(ctx, c, id); err != nil {
		return err
	}
	o, err := core.Load(ctx, c, KindLog, id)
	l.ID, l.Version, l.Visibility = o.ID, o.Version, o.Visibility
	return err
}

type removeIn struct {
	ID string `json:"id" desc:"ID záznamu o péči."`
}

// Removed is the answer of taking a record back.
type Removed struct {
	ID         string `json:"id"`
	Version    int    `json:"version"`
	Visibility string `json:"visibility"` // who saw it
	Removed    bool   `json:"removed"`
}

func remove(ctx context.Context, c *ops.Call, in removeIn) (Removed, error) {
	l, err := logByID(ctx, c, in.ID)
	if err != nil {
		return Removed{}, err
	}
	o, err := core.Load(ctx, c, KindLog, l.ID)
	if err != nil {
		return Removed{}, err
	}
	if !o.Writable && l.actorID != c.ID.Principal.ID {
		return Removed{}, domain.ErrForbidden.WithMessage(i18n.T("Cizí záznam může opravit jen rodič."))
	}
	// A closed task and its record are one fact: taking back one takes the other.
	if l.TodoID != "" {
		if err := reopenTask(ctx, c, l.TodoID, l.State); err != nil {
			return Removed{}, err
		}
	}
	if _, err := core.Lock(ctx, c, Kind, l.PetID, 0); err != nil {
		return Removed{}, err
	}
	if err := void(ctx, c, l.ID); err != nil {
		return Removed{}, err
	}
	// Another task of the plan done that day still says the care happened.
	if err := stillConfirmed(ctx, c, l.ID); err != nil {
		return Removed{}, err
	}
	return Removed{ID: l.ID, Version: o.Version + 1, Visibility: o.Visibility, Removed: true}, nil
}

// reopenTask opens the task of a removed record, when it stands as the record
// says.
func reopenTask(ctx context.Context, c *ops.Call, taskID, state string) error {
	var status, authorID string
	err := c.Tx.QueryRow(ctx, `SELECT t.status, o.author_id::text FROM todos t JOIN objects o ON o.id=t.object_id
		WHERE t.object_id=$1 AND o.deleted_at IS NULL`, taskID).Scan(&status, &authorID)
	if noRows(err) || err == nil && (state == Done && status != todo.Done || state == Skipped && status != todo.Skipped) {
		return nil
	}
	if err != nil {
		return err
	}
	return asAuthor(ctx, c, authorID, func(c *ops.Call) error {
		_, err := todo.Reopen(ctx, c, todo.SkipIn{ID: taskID})
		return err
	})
}

// void takes a record out of every answer; its history stays.
func void(ctx context.Context, c *ops.Call, id string) error {
	tag, err := c.Tx.Exec(ctx, `UPDATE pet_logs SET state='void', todo_id=NULL WHERE object_id=$1 AND state<>'void'`, id)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	o, err := core.LockSystem(ctx, c, id)
	if err != nil {
		return err
	}
	return core.Delete(ctx, c, &o)
}

type taskPlan struct {
	petID, typ, part string
}

// planOfTask: a task follows a plan when it is about it and was made by it, in
// the same space by the same author. A link somebody else added is not enough.
func planOfTask(ctx context.Context, c *ops.Call, taskID string) (p taskPlan, ok bool, err error) {
	err = c.Tx.QueryRow(ctx, `SELECT pl.pet_id::text, pl.type, pl.slot FROM object_links l JOIN pet_plans pl ON pl.object_id=l.to_id
		JOIN objects o ON o.id=pl.object_id JOIN objects t ON t.id=l.from_id AND t.space_id=o.space_id AND t.author_id=o.author_id
		WHERE l.from_id=$1 AND l.relation='about' AND o.deleted_at IS NULL LIMIT 1`, taskID).Scan(&p.petID, &p.typ, &p.part)
	if noRows(err) {
		return p, false, nil
	}
	return p, err == nil, err
}

// taskDone runs in the transaction that completed the task, whoever did it and
// however: the record is written here.
func taskDone(ctx context.Context, c *ops.Call, t todo.Todo) error {
	p, ok, err := planOfTask(ctx, c, t.ID)
	if err != nil || !ok {
		return err
	}
	today := recur.DateOf(c.Now, c.Location)
	if t.DueDate != nil && t.DueDate.After(today) {
		return domain.ErrInvalid.WithMessage(i18n.T("Tahle péče je naplánovaná až na ") + c.When(*t.DueDate, t.DueAt) + i18n.T(", zatím ji potvrdit nejde."))
	}
	day := today
	if t.DoneOn != nil {
		day = *t.DoneOn
	}
	said, _ := ctx.Value(pendingKey{}).(*pending)
	if said == nil {
		said = &pending{actor: c.ID.Principal.ID, at: c.Now}
		if day != today {
			if said.at, err = noon(c, day); err != nil {
				return err
			}
		}
	}
	// A report by somebody who may not change the task finishes it in the name of
	// the plan's author. The task still says who did it: a record written again
	// from the task names that person.
	if said.actor != c.ID.Principal.ID {
		if _, err := c.Tx.Exec(ctx, `UPDATE todos SET closed_by=$2 WHERE object_id=$1`, t.ID, said.actor); err != nil {
			return err
		}
	}
	pet, err := core.LockSystem(ctx, c, p.petID)
	if err != nil {
		return err
	}
	have, err := slotLog(ctx, c, p.petID, p.typ, p.part, day)
	if err != nil {
		return err
	}
	if have != "" {
		given, err := giveAfterAll(ctx, c, have, said)
		if err != nil {
			return err
		}
		if given {
			said.created = have // the report changed it, so it is what it wrote
		}
		// What was given after all now stands on this completion, not on the
		// task left out before.
		_, err = c.Tx.Exec(ctx, `UPDATE pet_logs SET todo_id=CASE WHEN $3 THEN $2 ELSE coalesce(todo_id,$2) END WHERE object_id=$1`,
			have, t.ID, given)
		return err
	}
	said.created, err = insertLog(ctx, c, pet, record{petID: p.petID, typ: p.typ, part: p.part, state: Done, actor: said.actor,
		note: said.note, day: day, at: said.at, auto: true, todoID: t.ID})
	return err
}

// giveAfterAll turns a record of a care left out into one of the care done: it
// says who did it, when and with what note. The earlier claim stays in the
// history of the record. A record of a care done is left as it is.
func giveAfterAll(ctx context.Context, c *ops.Call, id string, said *pending) (bool, error) {
	var state, actor, note string
	var at time.Time
	if err := c.Tx.QueryRow(ctx, `SELECT state, actor_id::text, note, at FROM pet_logs WHERE object_id=$1`, id).
		Scan(&state, &actor, &note, &at); err != nil || state != Skipped {
		return false, err
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE pet_logs SET state='done', actor_id=$2, at=$3, note=$4, auto=true WHERE object_id=$1`,
		id, said.actor, said.at, said.note); err != nil {
		return false, err
	}
	o, err := core.LockSystem(ctx, c, id)
	if err != nil {
		return false, err
	}
	return true, core.Update(ctx, c, &o, core.Change{Body: &said.note}, "given",
		map[string]any{"was": state, "by": actor, "at": at.UTC().Format(time.RFC3339Nano), "note": note})
}

// taskReopened takes back what completing wrote. A record somebody wrote by hand
// is their word and stays.
func taskReopened(ctx context.Context, c *ops.Call, t todo.Todo) error {
	var id, petID string
	var auto bool
	err := c.Tx.QueryRow(ctx, `SELECT object_id::text, pet_id::text, auto FROM pet_logs WHERE todo_id=$1`, t.ID).Scan(&id, &petID, &auto)
	if noRows(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := core.LockSystem(ctx, c, petID); err != nil {
		return err
	}
	if auto {
		if err := void(ctx, c, id); err != nil {
			return err
		}
		return stillConfirmed(ctx, c, id)
	}
	_, err = c.Tx.Exec(ctx, `UPDATE pet_logs SET todo_id=NULL WHERE object_id=$1`, id)
	return err
}

// taskSkipped: care that is written down as given was not left out.
func taskSkipped(ctx context.Context, c *ops.Call, t todo.Todo) error {
	p, ok, err := planOfTask(ctx, c, t.ID)
	if err != nil || !ok || t.DueDate == nil {
		return err
	}
	have, err := slotLog(ctx, c, p.petID, p.typ, p.part, *t.DueDate)
	if err != nil || have == "" {
		return err
	}
	var given bool
	if err := c.Tx.QueryRow(ctx, `SELECT state='done' FROM pet_logs WHERE object_id=$1`, have).Scan(&given); err != nil {
		return err
	}
	if given {
		return domain.ErrStateConflict.WithMessage(i18n.T("Tahle péče už je zapsaná jako hotová. Úkol splňte, nebo nejdřív smažte záznam."))
	}
	return nil
}

// stillConfirmed writes the care again where another task of the plan, done the
// same day, confirms it too: it keeps who finished that one and when.
func stillConfirmed(ctx context.Context, c *ops.Call, voided string) error {
	var r record
	var day string
	var closed time.Time
	err := c.Tx.QueryRow(ctx, `SELECT v.pet_id::text, v.type, v.slot, v.on_day::text, t.object_id::text, t.closed_by::text, t.closed_at
		FROM pet_logs v JOIN pet_plans pl ON pl.pet_id=v.pet_id AND pl.type=v.type AND pl.slot=v.slot
		JOIN objects o ON o.id=pl.object_id
		JOIN object_links l ON l.to_id=o.id AND l.relation='about'
		JOIN todos t ON t.object_id=l.from_id AND t.status='done' AND t.done_on=v.on_day
		JOIN objects tto ON tto.id=t.object_id AND tto.space_id=o.space_id AND tto.author_id=o.author_id AND tto.deleted_at IS NULL
		WHERE v.object_id=$1 AND v.slot<>'' AND NOT v.extra
			AND NOT EXISTS (SELECT 1 FROM pet_logs x WHERE x.todo_id=t.object_id OR x.pet_id=v.pet_id AND x.type=v.type
				AND x.slot=v.slot AND x.on_day=v.on_day AND NOT x.extra AND x.state<>'void')
		ORDER BY t.closed_at, t.object_id LIMIT 1`, voided).Scan(&r.petID, &r.typ, &r.part, &day, &r.todoID, &r.actor, &closed)
	if noRows(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if r.day, err = recur.ParseDate(day); err != nil {
		return err
	}
	r.state, r.at, r.auto = Done, closed, true
	if recur.DateOf(closed, c.Location) != r.day {
		if r.at, err = noon(c, r.day); err != nil {
			return err
		}
	}
	pet, err := core.LockSystem(ctx, c, r.petID)
	if err != nil {
		return err
	}
	_, err = insertLog(ctx, c, pet, r)
	return err
}

// taskOpen follows a task open again: what said it was left out no longer
// holds. Finished tasks are taskReopened's, which runs before.
func taskOpen(ctx context.Context, c *ops.Call, t todo.Todo) error {
	var skipped bool
	err := c.Tx.QueryRow(ctx, `SELECT state='skipped' FROM pet_logs WHERE todo_id=$1`, t.ID).Scan(&skipped)
	if noRows(err) || err == nil && !skipped {
		return nil
	}
	if err != nil {
		return err
	}
	return taskReopened(ctx, c, t)
}

// plansOf takes the repetition only from the series the plan itself made, or
// what an edit split off it, and only for who may read it now: a link somebody
// added later may point to anything. Of the series an edit split off, the one
// taking over at the latest occurrence is in effect; when they were written says
// nothing, and an older part may be split again later.
func plansOf(ctx context.Context, c *ops.Call, petID string) ([]Plan, error) {
	rows, err := c.Tx.Query(ctx, `SELECT o.id::text, o.title, pl.type, pl.slot, coalesce(ts.id,''), ts.rule, ts.after_done FROM pet_plans pl
		JOIN objects o ON o.id=pl.object_id
		LEFT JOIN LATERAL (SELECT so.id::text AS id, s.rule, s.after_done, s.ended_at FROM todo_series s JOIN objects so ON so.id=s.object_id
			WHERE @tasks AND (s.object_id=pl.series_id OR s.origin_id=pl.series_id) AND `+core.Visible("so")+`
			ORDER BY (SELECT max(e.detail->>'at') FROM todo_series p JOIN object_events e ON e.object_id=p.object_id
				WHERE (p.object_id=pl.series_id OR p.origin_id=pl.series_id) AND e.action='split' AND e.detail->>'next'=so.id::text) DESC NULLS LAST
			LIMIT 1) ts ON ts.ended_at IS NULL
		WHERE pl.pet_id=@pet AND pl.active AND `+core.Visible("o")+` ORDER BY pl.type, pl.slot, o.title`,
		core.Args(c, map[string]any{"pet": petID, "tasks": c.May(ctx, "todo_get")}))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Plan
	for rows.Next() {
		var p Plan
		var series string
		var rule *recur.Series
		var after *recur.Interval
		if err := rows.Scan(&p.ID, &p.Title, &p.Type, &p.Part, &series, &rule, &after); err != nil {
			return nil, err
		}
		if series != "" {
			c.Source(series) // the answer tells its schedule without naming it
		}
		switch {
		case rule != nil && rule.Rule != nil:
			p.Repeats = rule.Rule.Describe()
		case after != nil:
			p.Repeats = after.Describe()
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

type planIn struct {
	Pet       string      `json:"pet,omitempty" desc:"Jméno nebo ID zvířete." max:"100"`
	Type      string      `json:"type" enum:"feeding,walk,care,vet" desc:"Druh péče."`
	Part      string      `json:"part,omitempty" enum:"morning,noon,evening" desc:"Které jídlo nebo venčení."`
	Time      string      `json:"time,omitempty" desc:"Kdy v HH:MM; s časem přijde v tu dobu upozornění." max:"5"`
	Repeat    todo.Repeat `json:"repeat" desc:"Jak často, jen podle toho, co řekl uživatel. Nevymýšlej intervaly."`
	Assignees []string    `json:"assignees,omitempty" desc:"Komu úkol patří." max:"10"`
}

// PlanSaved is the answer with the card.
type PlanSaved struct {
	ID         string `json:"id"` // of the plan
	Version    int    `json:"version"`
	Visibility string `json:"visibility"`

	Plan Plan `json:"plan"`
}

func planCreate(ctx context.Context, c *ops.Call, in planIn) (PlanSaved, error) {
	p, err := find(ctx, c, in.Pet)
	if err != nil {
		return PlanSaved{}, err
	}
	pet, err := core.LockWritable(ctx, c, Kind, p.ID, 0)
	if err != nil {
		return PlanSaved{}, err
	}
	// A meal or a walk of a day is confirmed once, so it has one plan. Holding
	// the animal, two requests cannot both find none.
	if in.Part != "" {
		var planned bool
		if err := c.Tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pet_plans pl JOIN objects o ON o.id=pl.object_id AND o.deleted_at IS NULL
			WHERE pl.pet_id=$1 AND pl.type=$2 AND pl.slot=$3 AND pl.active)`, pet.ID, in.Type, in.Part).Scan(&planned); err != nil {
			return PlanSaved{}, err
		}
		if planned {
			return PlanSaved{}, domain.ErrStateConflict.WithMessage(i18n.T("Na tuhle péči už plán je. Upravte jeho úkol, nebo plán nejdřív ukončete."))
		}
	}
	title := []rune(What(in.Type, in.Part) + " – " + pet.Title)
	o, err := core.Insert(ctx, c, core.New{Kind: KindPlan, Container: pet.ID, Title: string(title), Quiet: pet.Quiet})
	if err != nil {
		return PlanSaved{}, err
	}
	if _, err := c.Tx.Exec(ctx, `INSERT INTO pet_plans(object_id,pet_id,type,slot) VALUES($1,$2,$3,$4)`, o.ID, pet.ID, in.Type, in.Part); err != nil {
		return PlanSaved{}, err
	}
	due := recur.DateOf(c.Now, c.Location).String()
	if in.Time != "" {
		if _, err := time.Parse("15:04", in.Time); err != nil {
			return PlanSaved{}, domain.ErrInvalid.WithMessage(i18n.T("Čas napište jako HH:MM."))
		}
		due += "T" + in.Time
	}
	first, err := todo.Create(ctx, c, todo.CreateIn{Title: o.Title, Space: pet.Space, Due: due, Repeat: &in.Repeat, Assignees: in.Assignees,
		About: o.ID, Quiet: pet.Quiet})
	if err != nil {
		return PlanSaved{}, err
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE pet_plans SET series_id=nullif($2,'')::uuid WHERE object_id=$1`, o.ID, first.SeriesID); err != nil {
		return PlanSaved{}, err
	}
	if err := closeIfGiven(ctx, c, pet.ID, in.Type, in.Part); err != nil {
		return PlanSaved{}, err
	}
	plans, err := plansOf(ctx, c, pet.ID)
	if err != nil {
		return PlanSaved{}, err
	}
	i := slices.IndexFunc(plans, func(x Plan) bool { return x.ID == o.ID })
	if i < 0 {
		return PlanSaved{}, domain.ErrInternal
	}
	saved, err := core.Load(ctx, c, KindPlan, o.ID)
	return PlanSaved{ID: saved.ID, Version: saved.Version, Visibility: saved.Visibility, Plan: plans[i]}, err
}

// closeIfGiven finishes today's task of a new plan when the care is recorded
// already, so that nobody is reminded of it or leaves it out.
func closeIfGiven(ctx context.Context, c *ops.Call, petID, typ, part string) error {
	today := recur.DateOf(c.Now, c.Location)
	have, err := slotLog(ctx, c, petID, typ, part, today)
	if err != nil || have == "" {
		return err
	}
	var given bool
	if err := c.Tx.QueryRow(ctx, `SELECT state='done' FROM pet_logs WHERE object_id=$1`, have).Scan(&given); err != nil || !given {
		return err
	}
	taskID, author, err := planTask(ctx, c, petID, typ, part, today, todo.Open)
	if err != nil || taskID == "" {
		return err
	}
	_, err = closeTask(ctx, c, taskID, author, Done, today)
	return err
}

type planRemoveIn struct {
	ID string `json:"id" desc:"ID plánu."`
}

func planRemove(ctx context.Context, c *ops.Call, in planRemoveIn) (Removed, error) {
	o, err := core.Load(ctx, c, KindPlan, in.ID)
	if err != nil {
		return Removed{}, err
	}
	if !o.Writable {
		return Removed{}, domain.ErrForbidden
	}
	rows, err := c.Tx.Query(ctx, `SELECT t.object_id::text FROM object_links l JOIN todos t ON t.object_id=l.from_id AND t.status='open'
		WHERE l.to_id=$1 AND l.relation='about' ORDER BY t.occurrence`, o.ID)
	if err != nil {
		return Removed{}, err
	}
	var tasks []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return Removed{}, err
		}
		tasks = append(tasks, id)
	}
	rows.Close()
	for _, id := range tasks {
		t, err := todo.Get(ctx, c, id)
		if errors.Is(err, domain.ErrNotFound) || err == nil && t.Status != todo.Open {
			continue
		}
		if err != nil {
			return Removed{}, err
		}
		scope := ""
		if t.SeriesID != "" {
			scope = "all"
		}
		if _, err := todo.Cancel(ctx, c, todo.CancelIn{ID: id, Scope: scope}); err != nil {
			return Removed{}, err
		}
	}
	lo, err := core.LockWritable(ctx, c, KindPlan, o.ID, 0)
	if err != nil {
		return Removed{}, err
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE pet_plans SET active=false WHERE object_id=$1`, o.ID); err != nil {
		return Removed{}, err
	}
	if err := core.Update(ctx, c, &lo, core.Change{}, "ended", nil); err != nil {
		return Removed{}, err
	}
	return Removed{ID: o.ID, Version: lo.Version, Visibility: lo.Visibility, Removed: true}, nil
}

type termIn struct {
	Pet        string `json:"pet,omitempty" desc:"Jméno nebo ID zvířete." max:"100"`
	Label      string `json:"label" desc:"Co: očkování proti vzteklině, odčervení…" max:"100"`
	Date       string `json:"date,omitempty" desc:"RRRR-MM-DD, jen termín potvrzený uživatelem nebo veterinářem. Nikdy ho nepočítej sám."`
	RemindDays int    `json:"remind_days,omitempty" desc:"Založit úkol s upozorněním tolik dní předem." min:"1" max:"365"`
	Remove     bool   `json:"remove,omitempty" desc:"Smazat tento termín. S date jen tehdy, když je pořád na tento den."`
}

func termSet(ctx context.Context, c *ops.Call, in termIn) (Card, error) {
	p, err := find(ctx, c, in.Pet)
	if err != nil {
		return Card{}, err
	}
	label := strings.Join(strings.Fields(in.Label), " ")
	// Changes of one term wait for each other before reading its reminder; no
	// other code takes this lock, so it comes before the task and the animal.
	if _, err := c.Tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('pet_term:'||$1||':'||$2, 0))`, p.ID, label); err != nil {
		return Card{}, err
	}
	var old, stored string
	err = c.Tx.QueryRow(ctx, `SELECT coalesce(todo_id::text,''), due_on::text FROM pet_terms WHERE pet_id=$1 AND label=$2`, p.ID, label).Scan(&old, &stored)
	if err != nil && !noRows(err) {
		return Card{}, err
	}
	if in.Remove && in.Date != "" && stored != "" && in.Date != stored {
		return Card{}, domain.ErrVersionConflict.WithMessage(i18n.T("Termín mezitím někdo změnil na ") + stored + i18n.T(". Načtěte ho znovu."))
	}
	var day recur.Date
	if !in.Remove {
		if day, err = recur.ParseDate(in.Date); err != nil {
			return Card{}, domain.ErrInvalid.WithMessage(i18n.T("Zadejte potvrzený termín jako RRRR-MM-DD."))
		}
	}
	// The reminder of the old date goes away with it (task first, animal after).
	if old != "" {
		t, err := todo.Get(ctx, c, old)
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			return Card{}, err
		}
		if err == nil && t.Status == todo.Open {
			if _, err := todo.Cancel(ctx, c, todo.CancelIn{ID: old}); err != nil {
				return Card{}, err
			}
		}
	}
	pet, err := core.LockWritable(ctx, c, Kind, p.ID, 0)
	if err != nil {
		return Card{}, err
	}
	if in.Remove {
		if _, err := c.Tx.Exec(ctx, `DELETE FROM pet_terms WHERE pet_id=$1 AND label=$2`, pet.ID, label); err != nil {
			return Card{}, err
		}
	} else {
		var taskID string
		if in.RemindDays > 0 {
			at, err := recur.LocalTime(day.AddDays(-in.RemindDays), "09:00", c.Location)
			if err != nil {
				return Card{}, err
			}
			var remind []string
			if at.After(c.Now) {
				remind = []string{at.In(c.Location).Format("2006-01-02T15:04")}
			}
			t, err := todo.Create(ctx, c, todo.CreateIn{Title: label + " – " + pet.Title, Space: pet.Space, Due: day.String(), RemindAt: remind,
				About: pet.ID, Quiet: pet.Quiet})
			if err != nil {
				return Card{}, err
			}
			taskID = t.ID
		}
		if _, err := c.Tx.Exec(ctx, `INSERT INTO pet_terms(pet_id,label,due_on,confirmed_by,confirmed_at,todo_id)
			VALUES($1,$2,$3::text::date,$4,$5,nullif($6,'')::uuid)
			ON CONFLICT (pet_id,label) DO UPDATE SET due_on=excluded.due_on, confirmed_by=excluded.confirmed_by,
				confirmed_at=excluded.confirmed_at, todo_id=excluded.todo_id`,
			pet.ID, label, day.String(), c.ID.Principal.ID, c.Now, taskID); err != nil {
			return Card{}, err
		}
	}
	if err := core.Update(ctx, c, &pet, core.Change{}, "term", nil); err != nil {
		return Card{}, err
	}
	return get(ctx, c, getIn{ID: pet.ID})
}

type stockIn struct {
	Pet      string   `json:"pet,omitempty" desc:"Jméno nebo ID zvířete." max:"100"`
	Name     string   `json:"name" desc:"Co: granule, konzervy, lék…" max:"100"`
	Quantity *float64 `json:"quantity,omitempty" desc:"Kolik zbývá teď." min:"0" max:"100000"`
	Unit     string   `json:"unit,omitempty" desc:"Jednotka: kg, ks…" max:"20"`
	LowAt    *float64 `json:"low_at,omitempty" desc:"Od kolika upozornit, že dochází." min:"0" max:"100000"`
	Remove   bool     `json:"remove,omitempty" desc:"Smazat tuto zásobu."`
}

func stockSet(ctx context.Context, c *ops.Call, in stockIn) (Card, error) {
	p, err := find(ctx, c, in.Pet)
	if err != nil {
		return Card{}, err
	}
	pet, err := core.LockWritable(ctx, c, Kind, p.ID, 0)
	if err != nil {
		return Card{}, err
	}
	name := strings.Join(strings.Fields(in.Name), " ")
	switch {
	case in.Remove:
		_, err = c.Tx.Exec(ctx, `DELETE FROM pet_stock WHERE pet_id=$1 AND name=$2`, pet.ID, name)
	case in.Quantity == nil:
		return Card{}, domain.ErrInvalid.WithMessage(i18n.T("Kolik zbývá?"))
	default:
		// The unit and threshold said before hold until others are said.
		_, err = c.Tx.Exec(ctx, `INSERT INTO pet_stock(pet_id,name,quantity,unit,low_at,updated_by,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7)
			ON CONFLICT (pet_id,name) DO UPDATE SET quantity=excluded.quantity, unit=CASE WHEN excluded.unit='' THEN pet_stock.unit ELSE excluded.unit END,
				low_at=coalesce(excluded.low_at, pet_stock.low_at), updated_by=excluded.updated_by, updated_at=excluded.updated_at`,
			pet.ID, name, *in.Quantity, strings.TrimSpace(in.Unit), in.LowAt, c.ID.Principal.ID, c.Now)
	}
	if err != nil {
		return Card{}, err
	}
	if err := remindStock(ctx, c, pet.ID, name); err != nil {
		return Card{}, err
	}
	if err := core.Update(ctx, c, &pet, core.Change{}, "stock", nil); err != nil {
		return Card{}, err
	}
	return get(ctx, c, getIn{ID: pet.ID})
}

// Ops of the module.
func Ops() []ops.Op {
	m := func(name, title, route string, kind ops.Kind, who []domain.Profile, desc string) ops.Meta {
		return ops.Meta{Name: name, Title: title, Route: route, Module: domain.ModPets, Kind: kind, Profiles: who, Description: desc}
	}
	return []ops.Op{
		ops.Define(m("pet_status", i18n.T("Dostal už najíst?"), "GET /v1/pets/status", ops.Read, ops.AllUse,
			i18n.T("Odpověď na „dostala už dnes Roxy večeři?“, „byl pes venčit?“. Rozlišuje potvrzené (done), potvrzeně vynechané (skipped) a žádný záznam (unknown). Na unknown NIKDY neodpovídej „ne“, řekni, že žádný záznam není.")), status),
		ops.Define(m("pet_log", i18n.T("Zapsat péči o zvíře"), "POST /v1/pets/log", ops.Create, ops.AllUse,
			i18n.T("„Nakrmila jsem Roxy“, „byl jsem venčit“, „byli jsme u veterináře“, „dnes večeři vynecháme“ (state=skipped). Když už záznam je, nic se nezapíše a vrátí existing=true; extra=true pošli jen, když uživatel potvrdí další samostatnou porci. Připomínku do budoucna zakládej přes pet_plan_create.")), log),
		ops.Define(ops.Removing(m("pet_log_remove", i18n.T("Opravit záznam o péči"), "DELETE /v1/pets/log/{id}", ops.Change, ops.People,
			i18n.T("Odstraní chybný záznam; úkol z plánu, který ho vytvořil, se znovu otevře."))), remove),
		ops.Define(m("pet_list", i18n.T("Zvířata"), "GET /v1/pets", ops.Read, ops.AllUse,
			i18n.T("Zvířata domácnosti s dnešním stavem péče.")), list),
		ops.Define(m("pet_get", i18n.T("Karta zvířete"), "GET /v1/pets/{id}", ops.Read, ops.AllUse,
			i18n.T("Dnešní stav, historie, plány, potvrzené termíny očkování a zásoby.")), get),
		ops.Define(m("pet_create", i18n.T("Přidat zvíře"), "POST /v1/pets", ops.Create, ops.Adults,
			i18n.T("Založí kartu zvířete, například „máme nového psa“.")), create),
		ops.Define(m("pet_update", i18n.T("Upravit zvíře"), "PATCH /v1/pets/{id}", ops.Change, ops.Adults,
			i18n.T("Upraví kartu zvířete nebo ho vyřadí z přehledu.")), update),
		ops.Define(m("pet_plan_create", i18n.T("Naplánovat péči"), "POST /v1/pets/plans", ops.Create, ops.Adults,
			i18n.T("Pravidelná péče jako úkoly: splnění úkolu je zároveň záznam o péči. Interval zadej jen podle toho, co uživatel řekl.")), planCreate),
		ops.Define(m("pet_plan_remove", i18n.T("Zrušit plán péče"), "DELETE /v1/pets/plans/{id}", ops.Change, ops.Adults,
			i18n.T("Ukončí pravidelnou péči; historie zůstane.")), planRemove),
		ops.Define(m("pet_term_set", i18n.T("Termín očkování a podobně"), "POST /v1/pets/terms", ops.Change, ops.Adults,
			i18n.T("Zapíše termín, který uživatel potvrdil (očkování, odčervení). Sám žádný termín nevypočítávej.")), termSet),
		ops.Define(m("pet_stock_set", i18n.T("Zásoby krmiva"), "POST /v1/pets/stock", ops.Change, ops.Adults,
			i18n.T("Kolik krmiva nebo léku zbývá; volitelně od kolika upozornit.")), stockSet),
	}
}

func noRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }
