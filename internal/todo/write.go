package todo

import (
	"context"
	"slices"
	"time"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/recur"
)

// CreateIn are the parameters of a new task.
type CreateIn struct {
	Title        string   `json:"title" desc:"Co se má udělat, krátce, ve tvaru úkolu: Převzít nákup z Rohlíku." max:"300"`
	Due          string   `json:"due,omitempty" desc:"Termín místním časem domácnosti: RRRR-MM-DD je celý den, RRRR-MM-DDTHH:MM přesný čas, samotné HH:MM znamená dnes. Uplynulý čas Hub odmítne, zeptej se na den." max:"40"`
	Space        string   `json:"space,omitempty" desc:"Kdo úkol uvidí: slug z whoami. Bez něj je soukromý, jen pro přihlášeného. „Přidej mi“ je vždy soukromé."`
	Assignees    []string `json:"assignees,omitempty" desc:"Kdo ho má udělat (jména lidí s přístupem do prostoru, me = já). Jen u sdíleného prostoru." max:"20"`
	Everyone     bool     `json:"everyone,omitempty" desc:"true = každý z assignees ho musí splnit zvlášť. Jinak stačí jeden."`
	Note         string   `json:"note,omitempty" desc:"Podrobnosti." max:"4000"`
	Priority     string   `json:"priority,omitempty" desc:"Důležitost, výchozí normal." enum:"low,normal,high"`
	RemindBefore *[]int   `json:"remind_before,omitempty" desc:"Upozornit tolik minut předem, například [60,0]. Bez uvedení se u přesného času upozorní v daný čas, u celého dne ne. [] = bez upozornění." max:"10"`
	RemindAt     []string `json:"remind_at,omitempty" desc:"Upozornit v přesných časech RRRR-MM-DDTHH:MM, hodí se u úkolu na celý den." max:"10"`
	TimeZone     string   `json:"time_zone,omitempty" desc:"IANA zóna, jen když se liší od domácnosti." max:"60"`
	Repeat       *Repeat  `json:"repeat,omitempty" desc:"Opakování. Termín due je pak začátek série."`
	Rotate       bool     `json:"rotate,omitempty" desc:"S opakováním: assignees se po jednom střídají."`
	About        string   `json:"about,omitempty" desc:"ID záznamu, kterého se úkol týká (auto, doklad, zvíře)."`
	Quiet        bool     `json:"quiet,omitempty" desc:"Citlivé: nikdy na sdíleném panelu ani hlasem."`
	// CatchUp is the Hub's own: RemindAt are the moments it meant, also those
	// that passed while it was off. No client can set it.
	CatchUp bool `json:"-"`
}

// Template is what every occurrence of a series starts with.
type Template struct {
	Title        string   `json:"title"`
	Note         string   `json:"note,omitempty"`
	Priority     string   `json:"priority"`
	People       []string `json:"people,omitempty"` // principal IDs
	Everyone     bool     `json:"everyone,omitempty"`
	Rotate       bool     `json:"rotate,omitempty"`
	RemindBefore []int    `json:"remind_before"`
	Time         string   `json:"time,omitempty"` // of an interval; a fixed series has its own
	TZ           string   `json:"tz"`
	About        string   `json:"about,omitempty"`
	Quiet        bool     `json:"quiet,omitempty"`
}

// Create makes a task, or a series and its first occurrences; it returns the
// first one. Other modules use it for the tasks they plan.
func Create(ctx context.Context, c *ops.Call, in CreateIn) (Todo, error) {
	loc, err := zone(c, in.TimeZone)
	if err != nil {
		return Todo{}, err
	}
	d, err := parseDue(in.Due, c.Now, loc)
	if err != nil {
		return Todo{}, err
	}
	tpl := Template{Title: in.Title, Note: in.Note, Priority: in.Priority, Everyone: in.Everyone, Rotate: in.Rotate,
		TZ: loc.String(), About: in.About, Quiet: in.Quiet, RemindBefore: []int{}}
	if tpl.Priority == "" {
		tpl.Priority = "normal"
	}
	if d != nil && d.at != nil {
		tpl.Time, tpl.RemindBefore = d.time, []int{0}
	}
	if in.RemindBefore != nil {
		if tpl.RemindBefore, err = minutes(*in.RemindBefore); err != nil {
			return Todo{}, err
		}
		if len(tpl.RemindBefore) > 0 && tpl.Time == "" {
			return Todo{}, domain.ErrInvalid.WithMessage(i18n.T("Předstih v minutách potřebuje termín s přesným časem. U celého dne použijte remind_at."))
		}
	}
	at, err := reminders(in.RemindAt, loc)
	if err != nil {
		return Todo{}, err
	}
	if in.Repeat == nil {
		if in.Rotate {
			return Todo{}, domain.ErrInvalid.WithMessage(i18n.T("Střídání lidí má smysl jen u opakovaného úkolu."))
		}
		if err := d.future(c); err != nil {
			return Todo{}, err
		}
		for _, t := range at {
			if t.Before(c.Now) && !in.CatchUp {
				return Todo{}, domain.ErrInvalid.WithMessage(i18n.T("Čas upozornění už uplynul."))
			}
		}
	} else if len(at) > 0 {
		return Todo{}, domain.ErrInvalid.WithMessage(i18n.T("U opakovaného úkolu zadejte upozornění předstihem remind_before."))
	}
	o, err := core.Insert(ctx, c, core.New{Kind: kindFor(in), Space: in.Space, Title: in.Title, Body: in.Note, Quiet: in.Quiet, Allow: true})
	if err != nil {
		return Todo{}, err
	}
	tpl.Title = o.Title
	who, err := people(ctx, c, o.SpaceID, in.Assignees)
	if err != nil {
		return Todo{}, err
	}
	tpl.People = ids(who)
	if err := tpl.check(); err != nil {
		return Todo{}, err
	}
	if in.About != "" {
		if err := core.Link(ctx, c, o.ID, in.About, "about"); err != nil {
			return Todo{}, domain.ErrNotFound.WithMessage(i18n.T("Záznam, kterého se má úkol týkat, neexistuje nebo ho nevidíte."))
		}
	}
	if in.Repeat != nil {
		return startSeries(ctx, c, o, tpl, *in.Repeat, d)
	}
	t, err := insert(ctx, c, o, tpl, d, at, "", "")
	if err != nil || !in.CatchUp {
		return t, err
	}
	return t, planned(ctx, c, t, true)
}

func kindFor(in CreateIn) string {
	if in.Repeat != nil {
		return KindSeries
	}
	return Kind
}

func (t Template) check() error {
	if t.Everyone && len(t.People) == 0 {
		return domain.ErrInvalid.WithMessage(i18n.T("Když má úkol splnit každý zvlášť, vyjmenujte lidi v assignees."))
	}
	if t.Rotate && len(t.People) < 2 {
		return domain.ErrInvalid.WithMessage(i18n.T("Střídat se mohou aspoň dva lidé."))
	}
	if t.Rotate && t.Everyone {
		return domain.ErrInvalid.WithMessage(i18n.T("Buď se lidé střídají, nebo úkol plní každý zvlášť."))
	}
	return nil
}

// insert writes the module's row of an object that was just made.
func insert(ctx context.Context, c *ops.Call, o core.Object, tpl Template, d *due, remindAt []time.Time, seriesID, occurrence string) (Todo, error) {
	var day *string
	var at *time.Time
	if d != nil {
		s := d.day.String()
		day, at = &s, d.at
	}
	if remindAt == nil {
		remindAt = []time.Time{}
	}
	if _, err := c.Tx.Exec(ctx, `INSERT INTO todos(object_id,note,priority,due_date,due_at,tz,everyone,remind_before,remind_at,series_id,occurrence)
		VALUES($1,$2,$3,$4::text::date,$5,$6,$7,$8,$9,nullif($10,'')::uuid,nullif($11,''))`,
		o.ID, tpl.Note, tpl.Priority, day, at, tpl.TZ, tpl.Everyone, tpl.RemindBefore, remindAt, seriesID, occurrence); err != nil {
		return Todo{}, err
	}
	if err := setPeople(ctx, c, o.ID, tpl.People); err != nil {
		return Todo{}, err
	}
	t, err := reload(ctx, c, o.ID)
	if err != nil {
		return t, err
	}
	return t, plan(ctx, c, t)
}

// reload reads a task again within the change, also for the Hub's own work.
func reload(ctx context.Context, c *ops.Call, id string) (Todo, error) {
	if c.ID != nil {
		return Get(ctx, c, id)
	}
	rows, err := c.Tx.Query(ctx, `SELECT `+todoColumns+todoFrom+` WHERE o.id=$1`, id)
	if err != nil {
		return Todo{}, err
	}
	return one(c, rows)
}

// setPeople keeps what those who stay have already done.
func setPeople(ctx context.Context, c *ops.Call, id string, who []string) error {
	if who == nil {
		who = []string{}
	}
	if _, err := c.Tx.Exec(ctx, `DELETE FROM todo_people WHERE todo_id=$1 AND NOT principal_id=ANY($2::uuid[])`, id, who); err != nil {
		return err
	}
	_, err := c.Tx.Exec(ctx, `INSERT INTO todo_people(todo_id,principal_id,position)
		SELECT $1, p.id, p.n FROM unnest($2::uuid[]) WITH ORDINALITY AS p(id,n)
		ON CONFLICT (todo_id,principal_id) DO UPDATE SET position=excluded.position`, id, who)
	return err
}

// CompleteIn finishes a task.
type CompleteIn struct {
	ID      string `json:"id" desc:"ID úkolu."`
	Version int    `json:"version,omitempty" desc:"Verze, kterou jsi viděl. Nepovinné."`
	Person  string `json:"person,omitempty" desc:"Kdo úkol udělal, když to potvrzuješ za někoho jiného (jen kde plní každý zvlášť)."`
	DoneOn  string `json:"done_on,omitempty" desc:"Den, kdy se to skutečně stalo (RRRR-MM-DD), když ne dnes. Od něj se počítá opakování od dokončení."`
}

// Complete finishes a task. A task somebody has finished meanwhile stays as it
// is: there is one completion and one next occurrence.
func Complete(ctx context.Context, c *ops.Call, in CompleteIn) (Todo, error) {
	t, err := lock(ctx, c, in.ID, 0)
	if err != nil {
		return t, err
	}
	if err := t.mayWork(c); err != nil {
		return t, err
	}
	on, err := t.today(c)
	if err != nil {
		return t, err
	}
	if in.DoneOn != "" {
		latest := recur.DateOf(c.Now, c.Location)
		if on.After(latest) {
			latest = on
		}
		if on, err = recur.ParseDate(in.DoneOn); err != nil || on.After(latest) {
			return t, domain.ErrInvalid.WithMessage(i18n.T("Den dokončení napište jako RRRR-MM-DD, nejpozději dnešek."))
		}
	}
	switch t.Status {
	case Done:
		return t, nil
	case Skipped, Cancelled:
		return t, domain.ErrStateConflict.WithMessage(i18n.T("Úkol je zrušený nebo přeskočený. Nejdřív ho znovu otevřete."))
	}
	if in.Version != 0 && in.Version != t.Version {
		return t, domain.ErrVersionConflict
	}
	if t.Everyone {
		who, err := t.doer(ctx, c, in.Person)
		if err != nil {
			return t, err
		}
		tag, err := c.Tx.Exec(ctx, `UPDATE todo_people SET done_at=$3, done_by=$4, done_on=$5::text::date
			WHERE todo_id=$1 AND principal_id=$2 AND done_at IS NULL`, t.ID, who, c.Now, c.ID.Principal.ID, on.String())
		if err != nil || tag.RowsAffected() == 0 {
			return t, err // this person had done it already
		}
		if err := notify.CancelFor(ctx, c, t.ID, t.Occurrence, who); err != nil {
			return t, err
		}
		var left int
		if err := c.Tx.QueryRow(ctx, `SELECT count(*) FROM todo_people WHERE todo_id=$1 AND done_at IS NULL`, t.ID).Scan(&left); err != nil {
			return t, err
		}
		if left > 0 {
			if err := core.Update(ctx, c, &t.Object, core.Change{}, "done.part", map[string]any{"person": who}); err != nil {
				return t, err
			}
			return Get(ctx, c, t.ID)
		}
	} else if in.Person != "" {
		return t, domain.ErrInvalid.WithMessage(i18n.T("Kdo úkol udělal, se zadává jen tam, kde ho plní každý zvlášť."))
	}
	return closeAs(ctx, c, t, Done, on)
}

// doer is whose part gets done.
func (t Todo) doer(ctx context.Context, c *ops.Call, name string) (string, error) {
	who := c.ID.Principal.ID
	if name != "" {
		p, err := core.FindReader(ctx, c, t.SpaceID, name)
		if err != nil {
			return "", err
		}
		if p.ID != who && !t.Writable {
			return "", domain.ErrForbidden.WithMessage(i18n.T("Za jiné to potvrdit nemůžete."))
		}
		who = p.ID
	}
	if !slices.ContainsFunc(t.People, func(p Person) bool { return p.id == who }) {
		return "", domain.ErrInvalid.WithMessage(i18n.T("Tento úkol plní každý zvlášť. Uveďte v person, kdo z nich ho udělal."))
	}
	return who, nil
}

// closeAs ends an open task and lets its series and other modules go on. One
// that each does alone was done on the latest day any part really was, whatever
// closes it and whatever was written down last; on is for the others.
func closeAs(ctx context.Context, c *ops.Call, t Todo, status string, on recur.Date) (Todo, error) {
	if status == Done && t.Everyone {
		var latest *string
		if err := c.Tx.QueryRow(ctx, `SELECT max(done_on)::text FROM todo_people WHERE todo_id=$1`, t.ID).Scan(&latest); err != nil {
			return t, err
		}
		if d, err := date(latest); err != nil {
			return t, err
		} else if d != nil {
			on = *d
		}
	}
	var doneOn *string
	if status == Done {
		s := on.String()
		doneOn = &s
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE todos SET status=$2, done_on=$3::text::date, closed_at=$4, closed_by=$5 WHERE object_id=$1`,
		t.ID, status, doneOn, c.Now, c.ID.Principal.ID); err != nil {
		return t, err
	}
	if err := core.Update(ctx, c, &t.Object, core.Change{}, status, map[string]any{"on": on.String()}); err != nil {
		return t, err
	}
	if err := notify.Cancel(ctx, c, t.ID, ""); err != nil {
		return t, err
	}
	t, err := Get(ctx, c, t.ID)
	if err != nil {
		return t, err
	}
	if t.SeriesID != "" && status != Cancelled {
		if err := nextAfter(ctx, c, t, on); err != nil {
			return t, err
		}
	}
	for _, h := range hooks {
		after := map[string]func(context.Context, *ops.Call, Todo) error{Done: h.Done, Skipped: h.Skipped}[status]
		if after != nil {
			if err := after(ctx, c, t); err != nil {
				return t, err
			}
		}
	}
	return t, nil
}

// today: an interval counts in the zone of its series.
func (t Todo) today(c *ops.Call) (recur.Date, error) {
	loc, err := zone(c, t.TimeZone)
	return recur.DateOf(c.Now, loc), err
}

// SkipIn leaves out one occurrence.
type SkipIn struct {
	ID      string `json:"id" desc:"ID úkolu (výskytu)."`
	Version int    `json:"version,omitempty" desc:"Verze, kterou jsi viděl. Nepovinné."`
}

// Skip closes an occurrence without anything having been done.
func Skip(ctx context.Context, c *ops.Call, in SkipIn) (Todo, error) {
	t, err := lock(ctx, c, in.ID, 0)
	if err != nil {
		return t, err
	}
	if err := t.mayWork(c); err != nil {
		return t, err
	}
	if t.Status == Skipped {
		return t, nil
	}
	if t.Status != Open {
		return t, domain.ErrStateConflict.WithMessage(i18n.T("Přeskočit jde jen otevřený úkol."))
	}
	if t.Everyone && !t.Writable {
		return t, domain.ErrForbidden.WithMessage(i18n.T("Tento úkol plní každý zvlášť, za všechny ho přeskočit nemůžete."))
	}
	if in.Version != 0 && in.Version != t.Version {
		return t, domain.ErrVersionConflict
	}
	on, err := t.today(c)
	if err != nil {
		return t, err
	}
	return closeAs(ctx, c, t, Skipped, on)
}

// Reopen returns a finished, skipped or cancelled task among the open ones. The
// history keeps what was done; an unstarted follow-up of an interval goes away.
func Reopen(ctx context.Context, c *ops.Call, in SkipIn) (Todo, error) {
	t, err := lock(ctx, c, in.ID, in.Version)
	if err != nil {
		return t, err
	}
	if err := t.mayWork(c); err != nil {
		return t, err
	}
	if t.Status == Open {
		return t, nil
	}
	was := t.Status
	// Who only works on the task takes back their own part, not a decision of a
	// parent nor what others did.
	if was != Done && !t.Writable {
		var own bool
		if err := c.Tx.QueryRow(ctx, `SELECT status='skipped' AND closed_by=$2 FROM todos WHERE object_id=$1`, t.ID, c.ID.Principal.ID).Scan(&own); err != nil {
			return t, err
		}
		if !own {
			return t, domain.ErrForbidden.WithMessage(i18n.T("Tohle zrušil nebo vynechal někdo jiný. Znovu to může otevřít jen ten, kdo to udělal, nebo kdo smí úkoly měnit."))
		}
	}
	only := ""
	if t.Everyone && !t.Writable {
		only = c.ID.Principal.ID
	}
	if err := withdrawNext(ctx, c, t); err != nil {
		return t, err
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE todos SET status='open', done_on=NULL, closed_at=NULL, closed_by=NULL WHERE object_id=$1`, t.ID); err != nil {
		return t, err
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE todo_people SET done_at=NULL, done_by=NULL, done_on=NULL WHERE todo_id=$1 AND ($2='' OR principal_id::text=$2)`, t.ID, only); err != nil {
		return t, err
	}
	if err := core.Update(ctx, c, &t.Object, core.Change{}, "reopened", map[string]any{"was": was}); err != nil {
		return t, err
	}
	if t, err = Get(ctx, c, t.ID); err != nil {
		return t, err
	}
	for _, h := range hooks {
		if was == Done && h.Reopened != nil {
			if err := h.Reopened(ctx, c, t); err != nil {
				return t, err
			}
		}
		if h.Open != nil {
			if err := h.Open(ctx, c, t); err != nil {
				return t, err
			}
		}
	}
	if err := t.describe(ctx, c); err != nil { // the hooks may have changed it
		return t, err
	}
	return t, plan(ctx, c, t)
}

// SnoozeIn postpones only the reminder.
type SnoozeIn struct {
	ID      string `json:"id" desc:"ID úkolu."`
	Version int    `json:"version,omitempty" desc:"Verze, kterou jsi viděl. Nepovinné."`
	Minutes int    `json:"minutes,omitempty" desc:"O kolik minut od teď, výchozí 15." min:"1" max:"43200"`
	Until   string `json:"until,omitempty" desc:"Nebo do kdy: HH:MM dnes, nebo RRRR-MM-DDTHH:MM."`
}

// Snooze postpones the caller's own reminder. The term stays.
func Snooze(ctx context.Context, c *ops.Call, in SnoozeIn) (Todo, error) {
	t, err := lock(ctx, c, in.ID, 0)
	if err != nil {
		return t, err
	}
	if err := t.mayWork(c); err != nil {
		return t, err
	}
	if c.ID.Principal.SharedDevice() {
		return t, domain.ErrForbidden.WithMessage(i18n.T("Upozornění si odkládá každý sám."))
	}
	if t.Status != Open {
		return t, domain.ErrStateConflict.WithMessage(i18n.T("Úkol už není otevřený, upozornění nepřijde."))
	}
	if in.Version != 0 && in.Version != t.Version {
		return t, domain.ErrVersionConflict
	}
	until := c.Now.Add(time.Duration(max(in.Minutes, 1)) * time.Minute)
	switch {
	case in.Until != "" && in.Minutes != 0:
		return t, domain.ErrInvalid.WithMessage(i18n.T("Zadejte minutes, nebo until."))
	case in.Until != "":
		loc, err := zone(c, t.TimeZone)
		if err != nil {
			return t, err
		}
		d, err := parseDue(in.Until, c.Now, loc)
		if err != nil {
			return t, err
		}
		if d == nil || d.at == nil {
			return t, domain.ErrInvalid.WithMessage(i18n.T("Odložit jde jen na přesný čas."))
		}
		if err := d.future(c); err != nil {
			return t, err
		}
		until = *d.at
	case in.Minutes == 0:
		until = c.Now.Add(15 * time.Minute)
	}
	if err := notify.Snooze(ctx, c, t.ID, Kind, t.Occurrence, c.ID.Principal.ID, until); err != nil {
		return t, err
	}
	c.Touch(Kind, t.ID, t.SpaceID)
	if err := core.Event(ctx, c, t.ID, "snoozed", map[string]any{"until": until.UTC().Format(time.RFC3339)}); err != nil {
		return t, err
	}
	return t, nil
}
