package assets

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"
	"familyhub/internal/recur"
	"familyhub/internal/todo"

	"github.com/jackc/pgx/v5"
)

// Log is one performed work.
type Log struct {
	core.Object
	AssetID  string     `json:"asset_id"`
	Asset    string     `json:"asset"`
	DoneOn   recur.Date `json:"done_on"`
	Work     string     `json:"work"`
	DoneBy   string     `json:"done_by,omitempty"`
	Part     string     `json:"part,omitempty"`
	Odometer *float64   `json:"odometer,omitempty"`
	Hours    *float64   `json:"hours,omitempty"`
	Amount   *float64   `json:"amount,omitempty"`
	Currency string     `json:"currency,omitempty"`
	Note     string     `json:"note,omitempty"`
	TodoID   string     `json:"todo_id,omitempty"`
	PlanID   string     `json:"plan_id,omitempty"`
}

func (l Log) line() string {
	s := fmt.Sprintf("%s: %s – %s", czDate(l.DoneOn), l.Asset, l.Work)
	if l.Odometer != nil {
		s += ", " + number(*l.Odometer) + " km"
	}
	if l.Amount != nil {
		s += ", " + number(*l.Amount) + " " + l.Currency
	}
	return s
}

// linkID is a column with the ID of a linked record. It stays empty unless the
// caller may read that record: see is the right to the operation.
func linkID(column, see string) string {
	return `coalesce((SELECT tgt.id::text FROM objects tgt WHERE tgt.id=` + column + ` AND @` + see + ` AND ` + core.Visible("tgt") + `),'')`
}

// seesTasks: the module is on and the caller has a tool that reads tasks.
func seesTasks(ctx context.Context, c *ops.Call) bool {
	return c.May(ctx, "todo_get") || c.May(ctx, "todo_list")
}

// queryLogs is the only reader of records, newest work first.
func queryLogs(ctx context.Context, c *ops.Call, where string, args pgx.NamedArgs) ([]Log, error) {
	columns := core.Columns + `, l.asset_id::text, ao.title, l.done_on::text, l.work, l.done_by, l.part, l.odometer, l.hours,
		l.amount::float8/100, l.currency, l.note, ` + linkID("l.todo_id", "see_tasks") + `, ` + linkID("l.plan_id", "see_plans")
	all := pgx.NamedArgs{"see_tasks": seesTasks(ctx, c), "see_plans": c.May(ctx, "maintenance_plan_list")}
	maps.Copy(all, args)
	rows, err := c.Tx.Query(ctx, `SELECT `+columns+core.From+` JOIN service_logs l ON l.object_id=o.id JOIN objects ao ON ao.id=l.asset_id
		WHERE `+core.Visible("o")+` AND (`+where+`) ORDER BY l.done_on DESC, o.created_at DESC`, core.Args(c, all))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (l Log, err error) {
		err = r.Scan(append(l.Dest(), &l.AssetID, &l.Asset, scanDate{&l.DoneOn}, &l.Work, &l.DoneBy, &l.Part, &l.Odometer, &l.Hours,
			&l.Amount, &l.Currency, &l.Note, &l.TodoID, &l.PlanID)...)
		l.Object.Done(c.ID)
		return l, err
	})
}

func getLog(ctx context.Context, c *ops.Call, id string) (Log, error) {
	if !core.ValidID(id) {
		return Log{}, domain.ErrNotFound
	}
	list, err := queryLogs(ctx, c, `o.id=@id`, pgx.NamedArgs{"id": id})
	if err != nil {
		return Log{}, err
	}
	if len(list) == 0 {
		return Log{}, domain.ErrNotFound
	}
	return list[0], nil
}

func (l Log) body() string { return strings.Join([]string{l.Work, l.Part, l.DoneBy, l.Note}, "\n") }

func cents(v *float64) *int64 {
	if v == nil {
		return nil
	}
	n := int64(math.Round(*v * 100))
	return &n
}

// insertLog writes the record. by is set when the Hub writes it itself.
func insertLog(ctx context.Context, c *ops.Call, l Log, by *core.Owner, todoID string, auto bool) (string, error) {
	// A shared device writes into a family asset published for it.
	allow := c.ID != nil && c.ID.Principal.SharedDevice()
	o, err := core.Insert(ctx, c, core.New{Kind: KindLog, Container: l.AssetID, Title: l.Work, Body: l.body(), By: by, Allow: allow})
	if err != nil {
		return "", err
	}
	if _, err := c.Tx.Exec(ctx, `INSERT INTO service_logs(object_id,asset_id,done_on,work,done_by,part,odometer,hours,amount,currency,note,todo_id,auto)
		VALUES($1,$2,$3::text::date,$4,$5,$6,$7,$8,$9,$10,$11,nullif($12,'')::uuid,$13)`,
		o.ID, l.AssetID, l.DoneOn.String(), o.Title, l.DoneBy, l.Part, l.Odometer, l.Hours, cents(l.Amount), l.Currency, l.Note, todoID, auto); err != nil {
		return "", err
	}
	if todoID != "" {
		if _, err := c.Tx.Exec(ctx, `INSERT INTO object_links(from_id,to_id,relation,created_at) VALUES($1,$2,'about',$3) ON CONFLICT DO NOTHING`,
			o.ID, todoID, c.Now); err != nil {
			return "", err
		}
	}
	l.ID = o.ID
	return o.ID, logReadings(ctx, c, l)
}

// logReadings keeps the counters said with a record, at the day of the work, so
// an old record never lowers a newer state. A counter keeps the moment it was
// measured through corrections that leave its day alone.
func logReadings(ctx context.Context, c *ops.Call, l Log) error {
	var written time.Time
	if err := c.Tx.QueryRow(ctx, `SELECT created_at FROM objects WHERE id=$1`, l.ID).Scan(&written); err != nil {
		return err
	}
	at := written.UTC()
	if recur.DateOf(written, c.Location) != l.DoneOn {
		var err error
		if at, err = measured(c, l.DoneOn); err != nil {
			return err
		}
	}
	for _, m := range []struct {
		metric string
		value  *float64
	}{{metricKm, l.Odometer}, {metricHours, l.Hours}} {
		var id int64
		var when time.Time
		err := c.Tx.QueryRow(ctx, `SELECT id, measured_at FROM asset_readings WHERE log_id=$1 AND metric=$2`, l.ID, m.metric).Scan(&id, &when)
		had := err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		switch {
		case had && m.value != nil && recur.DateOf(when, c.Location) == l.DoneOn:
			if _, err := c.Tx.Exec(ctx, `UPDATE asset_readings SET value=$2 WHERE id=$1`, id, *m.value); err != nil {
				return err
			}
			continue
		case had:
			if _, err := c.Tx.Exec(ctx, `DELETE FROM asset_readings WHERE id=$1`, id); err != nil {
				return err
			}
		}
		if m.value != nil {
			if err := addReading(ctx, c, l.AssetID, m.metric, *m.value, at, "service", l.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// Values are what can be said about a performed work.
type Values struct {
	DoneOn   string   `json:"done_on,omitempty" desc:"Den práce RRRR-MM-DD, výchozí dnes („včera“ převeď na datum)." max:"10"`
	DoneBy   string   `json:"done_by,omitempty" desc:"Kdo to udělal: člověk nebo servis. Jen když to uživatel řekl." max:"200"`
	Part     string   `json:"part,omitempty" desc:"Díl." max:"200"`
	Odometer *float64 `json:"odometer,omitempty" desc:"Stav tachometru v km, jen když zazněl." min:"0" max:"100000000"`
	Hours    *float64 `json:"hours,omitempty" desc:"Motohodiny, jen když zazněly." min:"0" max:"100000000"`
	Amount   *float64 `json:"amount,omitempty" desc:"Cena, jen když zazněla." min:"0" max:"1000000000"`
	Currency string   `json:"currency,omitempty" desc:"Měna ceny (CZK, EUR...). Povinná s amount." max:"3"`
	Note     string   `json:"note,omitempty" desc:"Poznámka." max:"4000"`
}

func currency(amount *float64, cur string) (string, error) {
	cur = strings.ToUpper(strings.TrimSpace(cur))
	if amount == nil {
		return "", nil
	}
	if len(cur) != 3 || strings.ContainsFunc(cur, func(r rune) bool { return r < 'A' || r > 'Z' }) {
		return "", domain.ErrInvalid.WithMessage(i18n.T("U ceny uveďte měnu třemi písmeny, například CZK."))
	}
	return cur, nil
}

// LogIn records a performed work.
type LogIn struct {
	Asset string `json:"asset,omitempty" desc:"Jak uživatel věc nazval (modré auto, Octavia, kotel, auto) nebo ID. Když neřekl které, nevybírej za něj: nech prázdné nebo pošli jen „auto“, Hub se zeptá." max:"200"`
	Work  string `json:"work" desc:"Co se udělalo, slovy uživatele: výměna předních stěračů." max:"200"`
	Values
	TodoID string `json:"todo_id,omitempty" desc:"ID otevřeného úkolu, který tím byl splněn (z open_tasks, po souhlasu uživatele). Úkol se splní a záznam se propojí."`
}

// TaskRef is an open task that the work may have fulfilled.
type TaskRef struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Due   string `json:"due"`
}

// LogSaved is the answer of writing a record.
type LogSaved struct {
	Ask
	Record *Log `json:"record,omitempty"`
	// OpenTasks may be fulfilled by this record; link only if the user says so.
	OpenTasks []TaskRef `json:"open_tasks,omitempty"`
}

func (s LogSaved) Text() string {
	if t := s.text(); t != "" {
		return t
	}
	out := i18n.T("Zapsáno. ") + s.Record.line() + "."
	if len(s.OpenTasks) > 0 {
		out += fmt.Sprintf(i18n.T(" Je otevřený úkol „%s“. Mám ho tímto záznamem splnit? (service_log_update s todo_id)"), s.OpenTasks[0].Title)
	}
	return out
}

// lockTask holds a task, its series first, before the asset: completing and
// reopening it elsewhere take the locks in the same order.
func lockTask(ctx context.Context, c *ops.Call, todoID string) (todo.Todo, error) {
	if !c.May(ctx, "todo_complete") {
		return todo.Todo{}, domain.ErrForbidden
	}
	t, err := todo.Lock(ctx, c, todoID)
	if errors.Is(err, domain.ErrNotFound) {
		err = domain.ErrNotFound.WithMessage(i18n.T("Takový úkol neexistuje nebo ho nevidíte."))
	}
	return t, err
}

// linkTask finishes the task a record fulfils and links them; the plan of the
// task moves by this record.
func linkTask(ctx context.Context, c *ops.Call, t todo.Todo, l Log) error {
	linked, err := core.Linked(ctx, c, t.ID, "about")
	if err != nil {
		return err
	}
	about := slices.ContainsFunc(linked, func(o core.Object) bool { return o.ID == l.AssetID })
	if !about && slices.ContainsFunc(linked, func(o core.Object) bool { return o.Kind == Kind }) {
		return domain.ErrInvalid.WithMessage(i18n.T("Tento úkol se týká jiné věci."))
	}
	var other bool
	if err := c.Tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM service_logs WHERE todo_id=$1 AND object_id<>$2)`, t.ID, l.ID).Scan(&other); err != nil {
		return err
	}
	if other {
		return domain.ErrStateConflict.WithMessage(i18n.T("Tento úkol už servisní záznam má. Upravte ten (service_log_update), ať nevznikne dvakrát."))
	}
	// One performance is behind one task, and a plan counts it once.
	var elsewhere, counted bool
	if err := c.Tx.QueryRow(ctx, `SELECT s.todo_id IS NOT NULL AND s.todo_id<>$2
			AND EXISTS(SELECT 1 FROM objects o WHERE o.id=s.todo_id AND o.deleted_at IS NULL),
		s.plan_id IS NOT NULL AND s.todo_id IS DISTINCT FROM $2 AND EXISTS(SELECT 1 FROM maintenance_tasks m WHERE m.todo_id=$2)
		FROM service_logs s WHERE s.object_id=$1`, l.ID, t.ID).Scan(&elsewhere, &counted); err != nil {
		return err
	}
	switch {
	case elsewhere:
		return domain.ErrStateConflict.WithMessage(i18n.T("Tento záznam už patří k jinému úkolu. Novou práci zapište novým záznamem."))
	case counted:
		return domain.ErrStateConflict.WithMessage(i18n.T("Tento záznam už plán údržby započítal. Další termín jím splnit nejde, zapište novou práci."))
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE service_logs SET todo_id=$2 WHERE object_id=$1`, l.ID, t.ID); err != nil {
		return err
	}
	if _, err := c.Tx.Exec(ctx, `INSERT INTO object_links(from_id,to_id,relation,created_at) VALUES($1,$2,'about',$3) ON CONFLICT DO NOTHING`,
		l.ID, t.ID, c.Now); err != nil {
		return err
	}
	if t.Status == todo.Done {
		return nil
	}
	_, err = todo.Complete(ctx, c, todo.CompleteIn{ID: t.ID, DoneOn: l.DoneOn.String()})
	return err
}

// moveByLog lets a record that no task stands behind move the plans of its work.
// A plan with a waiting task is left to that task, so nothing is counted twice.
func moveByLog(ctx context.Context, c *ops.Call, l Log) error {
	ids, err := planIDs(ctx, c, `p.asset_id=$1`, l.AssetID)
	if err != nil {
		return err
	}
	for _, id := range ids {
		p, _, err := lockPlan(ctx, c, id)
		if err != nil {
			return err
		}
		switch {
		case p.todoStatus == todo.Open || !sameWork(p.Work, l.Work+" "+l.Part):
		case p.State.BaseOn != nil && l.DoneOn.Before(*p.State.BaseOn):
		// A yearly term is not fulfilled months ahead of it.
		case len(p.Rule.FixedDates) > 0 && p.State.DueOn != nil && l.DoneOn.Before(p.State.DueOn.AddDays(-sameOccasion)):
		default:
			if err := apply(ctx, c, p.ID, done{ID: l.ID, On: l.DoneOn, Km: l.Odometer, Hours: l.Hours}); err != nil {
				return err
			}
			return nil // one record remembers one plan
		}
	}
	return nil
}

func openTasks(ctx context.Context, c *ops.Call, l Log) ([]TaskRef, error) {
	if l.TodoID != "" || !c.May(ctx, "todo_complete") || !seesTasks(ctx, c) {
		return nil, nil
	}
	list, err := todo.Find(ctx, c, todo.ListIn{About: l.AssetID, Limit: 50})
	if err != nil {
		return nil, err
	}
	var out []TaskRef
	for _, t := range list.Items {
		var planned string
		err := c.Tx.QueryRow(ctx, `SELECT work FROM maintenance_plans WHERE todo_id=$1`, t.ID).Scan(&planned)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		// A record a plan has counted does not fulfil the next term.
		if planned != "" && l.PlanID == "" && sameWork(planned, l.Work+" "+l.Part) || planned == "" && sameWork(l.Work, t.Title) {
			out = append(out, TaskRef{ID: t.ID, Title: t.Title, Due: t.Due})
		}
	}
	return out, nil
}

// CreateLog writes a performed work. Without one unambiguous asset it asks and
// writes nothing.
func CreateLog(ctx context.Context, c *ops.Call, in LogIn) (LogSaved, error) {
	a, q, err := Resolve(ctx, c, in.Asset)
	if err != nil || q != nil {
		return LogSaved{Ask: asking(q)}, err
	}
	on, err := pastDay(c, in.DoneOn)
	if err != nil {
		return LogSaved{}, err
	}
	cur, err := currency(in.Amount, in.Currency)
	if err != nil {
		return LogSaved{}, err
	}
	var task todo.Todo
	if in.TodoID != "" {
		if task, err = lockTask(ctx, c, in.TodoID); err != nil {
			return LogSaved{}, err
		}
		if task.Status != todo.Open && task.Status != todo.Done {
			return LogSaved{}, domain.ErrStateConflict.WithMessage(i18n.T("Úkol je zrušený nebo přeskočený."))
		}
	}
	if _, err := core.Lock(ctx, c, Kind, a.ID, 0); err != nil {
		return LogSaved{}, err
	}
	l := Log{AssetID: a.ID, DoneOn: on, Work: in.Work, DoneBy: in.DoneBy, Part: in.Part, Odometer: in.Odometer, Hours: in.Hours,
		Amount: in.Amount, Currency: cur, Note: in.Note}
	if l.ID, err = insertLog(ctx, c, l, nil, "", false); err != nil {
		return LogSaved{}, err
	}
	if in.TodoID != "" {
		if err := linkTask(ctx, c, task, l); err != nil {
			return LogSaved{}, err
		}
		// An ordinary task has no plan of its own; the work may still fulfil one.
		if planID, err := planByLog(ctx, c, l.ID); err != nil {
			return LogSaved{}, err
		} else if planID == "" {
			if err := moveByLog(ctx, c, l); err != nil {
				return LogSaved{}, err
			}
		}
	} else if err := moveByLog(ctx, c, l); err != nil {
		return LogSaved{}, err
	}
	if err := checkAsset(ctx, c, a.ID); err != nil {
		return LogSaved{}, err
	}
	saved, err := getLog(ctx, c, l.ID)
	if err != nil {
		return LogSaved{}, err
	}
	open, err := openTasks(ctx, c, saved)
	return LogSaved{Ask: answered, Record: &saved, OpenTasks: open}, err
}

func planByLog(ctx context.Context, c *ops.Call, logID string) (id string, err error) {
	err = c.Tx.QueryRow(ctx, `SELECT coalesce(plan_id::text,'') FROM service_logs WHERE object_id=$1`, logID).Scan(&id)
	return id, err
}

// plansFrom are the plans that count from a record: those it moved and those
// that found it when they were made.
func plansFrom(ctx context.Context, c *ops.Call, logID string) ([]string, error) {
	rows, err := c.Tx.Query(ctx, `SELECT p.object_id::text FROM maintenance_plans p JOIN objects o ON o.id=p.object_id
		WHERE o.deleted_at IS NULL AND p.state->>'base_log'=$1 ORDER BY 1`, logID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func recountFrom(ctx context.Context, c *ops.Call, planID string, was, l Log) error {
	p, _, err := lockPlan(ctx, c, planID)
	if err != nil || p.State.BaseLog != l.ID {
		return err
	}
	var before *State
	err = c.Tx.QueryRow(ctx, `SELECT plan_before FROM service_logs WHERE object_id=$1 AND plan_id=$2`, l.ID, p.ID).Scan(&before)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	old := p
	p.State = p.Rule.corrected(p.State, before, was, l, recur.DateOf(c.Now, c.Location))
	if err := savePlan(ctx, c, p); err != nil {
		return err
	}
	return follow(ctx, c, old, p)
}

// rebase chooses anew the work a plan counts from, after a record became
// another work or moved to another day. A term or a last performance that
// somebody named stays.
func rebase(ctx context.Context, c *ops.Call, was, l Log) error {
	ids, err := planIDs(ctx, c, `p.asset_id=$1`, l.AssetID)
	if err != nil {
		return err
	}
	ids2, err := plansFrom(ctx, c, l.ID) // also those switched off
	if err != nil {
		return err
	}
	ids = append(ids, ids2...)
	slices.Sort(ids)
	for _, id := range slices.Compact(ids) {
		p, _, err := lockPlan(ctx, c, id)
		if err != nil {
			return err
		}
		s := p.State
		newest, err := newestOf(ctx, c, l.AssetID, p.Work)
		if err != nil {
			return err
		}
		switch {
		// The plan counts from a record somebody bound to it, whatever its name.
		case s.BaseLog == l.ID && !sameWork(p.Work, was.Work+" "+was.Part):
			continue
		case s.BaseLog == l.ID && (newest == nil || newest.ID != l.ID):
		case newest == nil || newest.ID != l.ID || s.BaseLog == l.ID:
			continue
		// A record that says nothing new about this plan, or a plan whose task waits.
		case p.todoStatus == todo.Open, sameWork(p.Work, was.Work+" "+was.Part) && was.DoneOn == l.DoneOn:
			continue
		case s.BaseLog == "" && s.BaseOn != nil && !l.DoneOn.After(*s.BaseOn):
			continue
		}
		var own, lost *State
		if newest != nil {
			if own, err = stateBefore(ctx, c, newest.ID, p.ID); err != nil {
				return err
			}
		}
		if s.BaseLog == l.ID {
			if lost, err = stateBefore(ctx, c, l.ID, p.ID); err != nil {
				return err
			}
		}
		today := recur.DateOf(c.Now, c.Location)
		switch {
		case own != nil:
			p.State = p.Rule.advance(*own, done{ID: newest.ID, On: newest.DoneOn, Km: newest.Odometer, Hours: newest.Hours})
		case lost != nil && (newest == nil && lost.BaseLog == "" || newest != nil && lost.BaseLog == newest.ID):
			p.State, p.State.Off = *lost, false
		case newest != nil:
			p.State = p.Rule.start(State{BaseOn: &newest.DoneOn, BaseKm: newest.Odometer, BaseHours: newest.Hours, BaseLog: newest.ID,
				SpentDate: s.SpentDate, SpentKm: s.SpentKm, SpentHours: s.SpentHours}, today)
		default:
			p.State = p.Rule.start(State{}, today)
		}
		if p.State, err = restored(ctx, c, p, p.State); err != nil {
			return err
		}
		// The record no longer stands behind this plan.
		if s.BaseLog == l.ID && !sameWork(p.Work, l.Work+" "+l.Part) {
			if _, err := c.Tx.Exec(ctx, `UPDATE service_logs SET plan_id=NULL, plan_before=NULL WHERE object_id=$1 AND plan_id=$2`, l.ID, p.ID); err != nil {
				return err
			}
		}
		old := p
		old.State = s
		if err := savePlan(ctx, c, p); err != nil {
			return err
		}
		if err := follow(ctx, c, old, p); err != nil {
			return err
		}
	}
	return nil
}

// restored brings a state kept from earlier up to what its record says by now:
// it may have been corrected, or become another work.
func restored(ctx context.Context, c *ops.Call, p Plan, s State) (State, error) {
	if s.BaseLog == "" || s.BaseOn == nil {
		return s, nil
	}
	var l Log
	var bound bool
	err := c.Tx.QueryRow(ctx, `SELECT s.done_on::text, s.work, s.part, s.odometer, s.hours, s.todo_id IS NOT NULL
		FROM service_logs s JOIN objects o ON o.id=s.object_id WHERE s.object_id=$1 AND o.deleted_at IS NULL`, s.BaseLog).
		Scan(scanDate{&l.DoneOn}, &l.Work, &l.Part, &l.Odometer, &l.Hours, &bound)
	if errors.Is(err, pgx.ErrNoRows) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	l.ID = s.BaseLog
	today := recur.DateOf(c.Now, c.Location)
	if !bound && !sameWork(p.Work, l.Work+" "+l.Part) {
		newest, err := newestOf(ctx, c, p.AssetID, p.Work)
		if err != nil {
			return s, err
		}
		from := State{SpentDate: s.SpentDate, SpentKm: s.SpentKm, SpentHours: s.SpentHours}
		if newest != nil {
			from.BaseOn, from.BaseKm, from.BaseHours, from.BaseLog = &newest.DoneOn, newest.Odometer, newest.Hours, newest.ID
		}
		return p.Rule.start(from, today), nil
	}
	before, err := stateBefore(ctx, c, l.ID, p.ID)
	if err != nil {
		return s, err
	}
	return p.Rule.corrected(s, before, Log{DoneOn: *s.BaseOn, Odometer: s.BaseKm, Hours: s.BaseHours}, l, today), nil
}

// newestOf is the last performance of a work on a thing.
func newestOf(ctx context.Context, c *ops.Call, assetID, work string) (*Log, error) {
	rows, err := c.Tx.Query(ctx, `SELECT s.object_id::text, s.done_on::text, s.work, s.part, s.odometer, s.hours
		FROM service_logs s JOIN objects o ON o.id=s.object_id WHERE s.asset_id=$1 AND o.deleted_at IS NULL
		ORDER BY s.done_on DESC, o.created_at DESC`, assetID)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (l Log, err error) {
		err = r.Scan(&l.ID, scanDate{&l.DoneOn}, &l.Work, &l.Part, &l.Odometer, &l.Hours)
		return l, err
	})
	if err != nil {
		return nil, err
	}
	if i := slices.IndexFunc(list, func(l Log) bool { return sameWork(work, l.Work+" "+l.Part) }); i >= 0 {
		return &list[i], nil
	}
	return nil, nil
}

// stateBefore is where the plan stood when this record moved it, nil when it
// did not.
func stateBefore(ctx context.Context, c *ops.Call, logID, planID string) (before *State, err error) {
	err = c.Tx.QueryRow(ctx, `SELECT plan_before FROM service_logs WHERE object_id=$1 AND plan_id=$2`, logID, planID).Scan(&before)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return before, err
}

// LogUpdateIn corrects a record.
type LogUpdateIn struct {
	ID      string   `json:"id" desc:"ID záznamu."`
	Version int      `json:"version,omitempty" desc:"Verze, kterou jsi viděl. Nepovinné."`
	Work    string   `json:"work,omitempty" desc:"Opravený popis práce." max:"200"`
	Clear   []string `json:"clear,omitempty" desc:"Smazat hodnoty, které byly zapsané omylem." enum:"odometer,hours,amount,done_by,part,note" max:"6"`
	Values
	TodoID string `json:"todo_id,omitempty" desc:"Propojit s otevřeným úkolem a splnit ho, po souhlasu uživatele."`
}

// UpdateLog corrects a record; the old values stay in its history.
func UpdateLog(ctx context.Context, c *ops.Call, in LogUpdateIn) (LogSaved, error) {
	var task todo.Todo
	var err error
	if in.TodoID != "" {
		if task, err = lockTask(ctx, c, in.TodoID); err != nil {
			return LogSaved{}, err
		}
		if task.Status != todo.Open && task.Status != todo.Done {
			return LogSaved{}, domain.ErrStateConflict.WithMessage(i18n.T("Úkol je zrušený nebo přeskočený."))
		}
	}
	// The asset is locked before its record, as everywhere.
	old, err := getLog(ctx, c, in.ID)
	if err != nil {
		return LogSaved{}, err
	}
	counting, err := plansFrom(ctx, c, old.ID)
	if err != nil {
		return LogSaved{}, err
	}
	for _, id := range counting {
		if err := holdTasks(ctx, c, "object_id", id); err != nil {
			return LogSaved{}, err
		}
	}
	// What the work was and when may move any plan of the thing.
	if in.Work != "" || in.Part != "" || in.DoneOn != "" || slices.Contains(in.Clear, "part") {
		if err := holdTasks(ctx, c, "asset_id", old.AssetID); err != nil {
			return LogSaved{}, err
		}
	}
	if _, err := core.Lock(ctx, c, Kind, old.AssetID, 0); err != nil {
		return LogSaved{}, err
	}
	o, err := core.LockWritable(ctx, c, KindLog, in.ID, in.Version)
	if err != nil {
		return LogSaved{}, err
	}
	if old, err = getLog(ctx, c, o.ID); err != nil {
		return LogSaved{}, err
	}
	l := old
	v := in.Values
	if v.DoneOn != "" {
		if l.DoneOn, err = pastDay(c, v.DoneOn); err != nil {
			return LogSaved{}, err
		}
	}
	for dst, src := range map[*string]string{&l.Work: in.Work, &l.DoneBy: v.DoneBy, &l.Part: v.Part, &l.Note: v.Note} {
		if strings.TrimSpace(src) != "" {
			*dst = src
		}
	}
	if v.Odometer != nil {
		l.Odometer = v.Odometer
	}
	if v.Hours != nil {
		l.Hours = v.Hours
	}
	if v.Amount != nil {
		l.Amount = v.Amount
		if v.Currency == "" {
			v.Currency = old.Currency
		}
		if l.Currency, err = currency(v.Amount, v.Currency); err != nil {
			return LogSaved{}, err
		}
	} else if v.Currency != "" && l.Amount != nil {
		if l.Currency, err = currency(l.Amount, v.Currency); err != nil {
			return LogSaved{}, err
		}
	}
	for _, field := range in.Clear {
		switch field {
		case "odometer":
			l.Odometer = nil
		case "hours":
			l.Hours = nil
		case "amount":
			l.Amount, l.Currency = nil, ""
		case "done_by":
			l.DoneBy = ""
		case "part":
			l.Part = ""
		case "note":
			l.Note = ""
		}
	}
	l.Work = strings.Join(strings.Fields(l.Work), " ")
	// What it said before, without the parts every record has.
	previous := map[string]any{"done_on": old.DoneOn, "work": old.Work, "done_by": old.DoneBy, "part": old.Part, "odometer": old.Odometer,
		"hours": old.Hours, "amount": old.Amount, "currency": old.Currency, "note": old.Note}
	if _, err := c.Tx.Exec(ctx, `INSERT INTO service_log_revisions(log_id,at,principal_id,old) VALUES($1,$2,$3,$4)`,
		o.ID, c.Now, c.ID.Principal.ID, previous); err != nil {
		return LogSaved{}, err
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE service_logs SET done_on=$2::text::date, work=$3, done_by=$4, part=$5, odometer=$6, hours=$7,
		amount=$8, currency=$9, note=$10, auto=false WHERE object_id=$1`,
		o.ID, l.DoneOn.String(), l.Work, l.DoneBy, l.Part, l.Odometer, l.Hours, cents(l.Amount), l.Currency, l.Note); err != nil {
		return LogSaved{}, err
	}
	body := l.body()
	if err := core.Update(ctx, c, &o, core.Change{Title: &l.Work, Body: &body}, "corrected", nil); err != nil {
		return LogSaved{}, err
	}
	if err := logReadings(ctx, c, l); err != nil {
		return LogSaved{}, err
	}
	if in.TodoID != "" {
		if err := linkTask(ctx, c, task, l); err != nil {
			return LogSaved{}, err
		}
	}
	if old.Work != l.Work || old.Part != l.Part || old.DoneOn != l.DoneOn {
		if err := rebase(ctx, c, old, l); err != nil {
			return LogSaved{}, err
		}
	}
	// A plan that counts from this record counts again from the corrected one.
	for _, id := range counting {
		if err := recountFrom(ctx, c, id, old, l); err != nil {
			return LogSaved{}, err
		}
	}
	if in.TodoID != "" {
		planID, err := planByLog(ctx, c, l.ID)
		if err != nil {
			return LogSaved{}, err
		}
		if planID == "" {
			if err := moveByLog(ctx, c, l); err != nil {
				return LogSaved{}, err
			}
		}
	}
	if err := checkAsset(ctx, c, l.AssetID); err != nil {
		return LogSaved{}, err
	}
	saved, err := getLog(ctx, c, l.ID)
	return LogSaved{Ask: answered, Record: &saved}, err
}

// Revision is what a record said before a correction.
type Revision struct {
	At    string         `json:"at"`
	Who   string         `json:"who"`
	Value map[string]any `json:"value"`
}

// LogListIn narrows the records.
type LogListIn struct {
	Asset string `json:"asset,omitempty" desc:"Jen pro tento majetek (ID, název, přezdívka)." max:"200"`
	ID    string `json:"id,omitempty" desc:"Jeden záznam i s dřívějšími hodnotami před opravami."`
	Query string `json:"query,omitempty" desc:"Druh práce (stěrače, olej)." max:"200"`
	Limit int    `json:"limit,omitempty" desc:"Kolik nejvýš, výchozí 50." min:"1" max:"200"`
}

// Logs is a list of records.
type Logs struct {
	Ask
	Items     []Log      `json:"items"`
	Revisions []Revision `json:"revisions,omitempty"`
}

func (l Logs) Text() string {
	if t := l.text(); t != "" {
		return t
	}
	if len(l.Items) == 0 {
		return i18n.T("Žádné servisní záznamy.")
	}
	var b strings.Builder
	for _, r := range l.Items {
		b.WriteString(r.line() + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// ListLogs is the service book.
func ListLogs(ctx context.Context, c *ops.Call, in LogListIn) (Logs, error) {
	out := Logs{Ask: answered, Items: []Log{}}
	assetID := ""
	if in.Asset != "" {
		a, q, err := Resolve(ctx, c, in.Asset)
		if err != nil || q != nil {
			out.Ask = asking(q)
			return out, err
		}
		assetID = a.ID
	}
	if in.ID != "" && !core.ValidID(in.ID) {
		return out, domain.ErrNotFound
	}
	items, err := queryLogs(ctx, c, `(@asset='' OR l.asset_id::text=@asset) AND (@id='' OR o.id::text=@id)`,
		pgx.NamedArgs{"asset": assetID, "id": in.ID})
	if err != nil {
		return out, err
	}
	if strings.TrimSpace(in.Query) != "" {
		items = filter(items, func(l Log) bool { return sameWork(in.Query, l.Work+" "+l.Part) })
	}
	limit := in.Limit
	if limit == 0 {
		limit = 50
	}
	out.Items = append(out.Items, items[:min(len(items), limit)]...)
	if in.ID != "" && len(out.Items) == 1 {
		rows, err := c.Tx.Query(ctx, `SELECT to_char(r.at AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS"Z"'), coalesce(p.display_name,'Hub'), r.old
			FROM service_log_revisions r LEFT JOIN principals p ON p.id=r.principal_id WHERE r.log_id=$1 ORDER BY r.id`, in.ID)
		if err != nil {
			return out, err
		}
		out.Revisions, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Revision])
		return out, err
	}
	return out, nil
}

// LastIn asks when a work was done last.
type LastIn struct {
	Asset string `json:"asset,omitempty" desc:"Majetek (ID, název, přezdívka). Když uživatel neřekl který, nech prázdné." max:"200"`
	Work  string `json:"work" desc:"Druh práce: stěrače, olej, přezutí." max:"200"`
}

// Last is the answer with the source record.
type Last struct {
	Ask
	Record *Log `json:"record,omitempty"`
}

func (l Last) Text() string {
	if t := l.text(); t != "" {
		return l.Question.Question
	}
	if l.Record == nil {
		return i18n.T("O takové práci žádný záznam nemám.")
	}
	return i18n.T("Naposledy ") + l.Record.line() + "."
}

// LastService finds the newest record of a work.
func LastService(ctx context.Context, c *ops.Call, in LastIn) (Last, error) {
	a, q, err := Resolve(ctx, c, in.Asset)
	if err != nil || q != nil {
		return Last{Ask: asking(q)}, err
	}
	items, err := queryLogs(ctx, c, `l.asset_id=@asset`, pgx.NamedArgs{"asset": a.ID})
	if err != nil {
		return Last{}, err
	}
	out := Last{Ask: answered}
	if i := slices.IndexFunc(items, func(l Log) bool { return sameWork(in.Work, l.Work+" "+l.Part) }); i >= 0 {
		out.Record = &items[i]
	}
	return out, nil
}
