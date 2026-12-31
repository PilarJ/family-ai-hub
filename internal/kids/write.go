package kids

import (
	"context"
	"errors"
	"strings"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/identity"
	"familyhub/internal/ops"
	"familyhub/internal/todo"

	"github.com/jackc/pgx/v5"
)

var errNotFound = domain.ErrNotFound

// parentSpace is the family space the caller manages.
func parentSpace(c *ops.Call) (domain.Access, error) {
	f, ok := familyOf(c)
	if !ok {
		return f, domain.ErrNotFound
	}
	if !isParent(c.ID, f.Space.ID) {
		return f, domain.ErrForbidden.WithMessage(i18n.T("Povinnosti, odměny a body spravuje jen rodič."))
	}
	return f, nil
}

type choreIn struct {
	Title    string       `json:"title" desc:"Krátký název, například Uklidit hračky." max:"100"`
	Icon     string       `json:"icon" enum:"room,toys,bed,teeth,bath,clothes,shoes,bag,homework,table,dishes,trash,pet,plants,star" desc:"Obrázek."`
	Children []string     `json:"children" desc:"Jména dětí." max:"8"`
	Together bool         `json:"together,omitempty" desc:"Společná práce: jedno splnění pro všechny. Jinak dostane každé dítě svou povinnost."`
	Points   int          `json:"points,omitempty" desc:"Body za splnění, 0 = bez bodů." min:"1" max:"1000"`
	Approval bool         `json:"approval,omitempty" desc:"Body až po schválení rodičem."`
	Repeat   *todo.Repeat `json:"repeat,omitempty" desc:"Opakování, jako u todo_create."`
	Due      string       `json:"due,omitempty" desc:"Termín RRRR-MM-DD nebo RRRR-MM-DDTHH:MM." max:"40"`
}

// Chores made by one request.
type Chores struct {
	Items []Chore `json:"items"`
}

func (l Chores) Text() string {
	out := make([]string, len(l.Items))
	for i, k := range l.Items {
		out[i] = i18n.T("Povinnost „") + k.Title + i18n.T("“ pro: ") + join(k.Children) + "."
	}
	return strings.Join(out, "\n")
}

func choreCreate(ctx context.Context, c *ops.Call, in choreIn) (Chores, error) {
	f, err := parentSpace(c)
	if err != nil {
		return Chores{}, err
	}
	var kids []child
	for _, name := range in.Children {
		ch, err := findChild(ctx, c, name)
		if err != nil {
			return Chores{}, err
		}
		if !containsChild(kids, ch.ID) {
			kids = append(kids, ch)
		}
	}
	groups := [][]child{kids}
	if !in.Together {
		groups = nil
		for _, k := range kids {
			groups = append(groups, []child{k})
		}
	}
	out := Chores{Items: []Chore{}}
	for _, g := range groups {
		ids := make([]string, len(g))
		for i, x := range g {
			ids[i] = x.ID
		}
		o, err := core.Insert(ctx, c, core.New{Kind: KindChore, Space: f.Space.Slug, Title: in.Title})
		if err != nil {
			return out, err
		}
		if _, err := c.Tx.Exec(ctx, `INSERT INTO kids_chores(object_id,icon,points,approval,children) VALUES($1,$2,$3,$4,$5::uuid[])`,
			o.ID, in.Icon, in.Points, in.Approval, ids); err != nil {
			return out, err
		}
		if _, err := todo.Create(ctx, c, todo.CreateIn{Title: o.Title, Space: f.Space.Slug, Due: in.Due, Repeat: in.Repeat, Assignees: names(g),
			About: o.ID}); err != nil {
			return out, err
		}
		k, err := choreByID(ctx, c, o.ID)
		if err != nil {
			return out, err
		}
		out.Items = append(out.Items, k)
	}
	return out, nil
}

func containsChild(list []child, id string) bool {
	for _, x := range list {
		if x.ID == id {
			return true
		}
	}
	return false
}

type choreUpdateIn struct {
	ID       string  `json:"id" desc:"ID povinnosti."`
	Version  int     `json:"version" desc:"Verze, kterou jsi viděl." min:"1"`
	Title    *string `json:"title,omitempty" desc:"Nový název." max:"100"`
	Icon     *string `json:"icon,omitempty" desc:"Nový obrázek." enum:"room,toys,bed,teeth,bath,clothes,shoes,bag,homework,table,dishes,trash,pet,plants,star"`
	Points   *int    `json:"points,omitempty" desc:"Body za splnění." min:"0" max:"1000"`
	Approval *bool   `json:"approval,omitempty" desc:"Body až po schválení rodičem."`
	Active   *bool   `json:"active,omitempty" desc:"false = povinnost končí, otevřené úkoly se zruší. Jiný termín nebo opakování: ukončit a založit novou."`
}

// openTasks of a chore, oldest first.
func openTasks(ctx context.Context, c *ops.Call, choreID string) ([]string, error) {
	rows, err := c.Tx.Query(ctx, `SELECT t.object_id::text FROM `+choreLink+` WHERE l.relation='about' AND k.object_id=$1 AND t.status='open'
		ORDER BY t.occurrence, t.due_date`, choreID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func choreUpdate(ctx context.Context, c *ops.Call, in choreUpdateIn) (Chore, error) {
	if _, err := parentSpace(c); err != nil {
		return Chore{}, err
	}
	// Series and waiting tasks first, the chore after them: a completion holds
	// them in this order and then needs the chore's key for its new rows.
	if core.ValidID(in.ID) && (in.Title != nil || in.Active != nil && !*in.Active) {
		held, err := openTasks(ctx, c, in.ID)
		if err != nil {
			return Chore{}, err
		}
		for _, id := range held {
			if _, err := todo.Lock(ctx, c, id); err != nil && !errors.Is(err, domain.ErrNotFound) {
				return Chore{}, err
			}
		}
	}
	o, err := core.LockWritable(ctx, c, KindChore, in.ID, in.Version)
	if err != nil {
		return Chore{}, err
	}
	k, err := choreByID(ctx, c, o.ID)
	if err != nil {
		return k, err
	}
	if in.Active != nil && *in.Active && !k.Active {
		return k, domain.ErrStateConflict.WithMessage(i18n.T("Ukončenou povinnost založte znovu."))
	}
	ending := in.Active != nil && !*in.Active && k.Active
	if in.Icon != nil && *in.Icon != "" {
		k.Icon = *in.Icon
	}
	if in.Points != nil {
		k.Points = *in.Points
	}
	if in.Approval != nil {
		k.Approval = *in.Approval
	}
	if ending {
		k.Active = false
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE kids_chores SET icon=$2, points=$3, approval=$4, active=$5 WHERE object_id=$1`,
		k.ID, k.Icon, k.Points, k.Approval, k.Active); err != nil {
		return k, err
	}
	renamed := in.Title != nil && strings.TrimSpace(*in.Title) != o.Title
	if err := core.Update(ctx, c, &o, core.Change{Title: in.Title}, "updated", map[string]any{"points": k.Points, "active": k.Active}); err != nil {
		return k, err
	}
	if ending || renamed {
		tasks, err := openTasks(ctx, c, k.ID)
		if err != nil {
			return k, err
		}
		done := map[string]bool{} // series handled
		for _, id := range tasks {
			t, err := todo.Get(ctx, c, id)
			if errors.Is(err, domain.ErrNotFound) || err == nil && t.Status != todo.Open {
				continue
			}
			if err != nil {
				return k, err
			}
			scope := ""
			if t.SeriesID != "" {
				if done[t.SeriesID] {
					continue
				}
				done[t.SeriesID], scope = true, "all"
			}
			if ending {
				_, err = todo.Cancel(ctx, c, todo.CancelIn{ID: id, Scope: scope})
			} else {
				_, err = todo.Update(ctx, c, todo.UpdateIn{ID: id, Scope: scope, Title: &o.Title})
			}
			if err != nil {
				return k, err
			}
		}
	}
	return choreByID(ctx, c, k.ID)
}

// Ticked is the answer of ticking a chore off or back.
type Ticked struct {
	ID         string `json:"id"`      // of the chore
	Version    int    `json:"version"` // of the chore
	Visibility string `json:"visibility"`
	TaskID     string `json:"task_id"`
	Title      string `json:"title"`
	State      string `json:"state"` // todo, waiting, done, rejected (refused and not opened again)
	Points     int    `json:"points"`
}

func (t Ticked) Text() string {
	switch t.State {
	case Waiting:
		return i18n.T("„") + t.Title + i18n.T("“: hotovo, teď to zkontroluje rodič.")
	case Finished:
		if t.Points > 0 {
			return i18n.T("„") + t.Title + i18n.T("“: hotovo, +") + points(t.Points) + "."
		}
		return i18n.T("„") + t.Title + i18n.T("“: hotovo.")
	case Rejected:
		return i18n.T("„") + t.Title + i18n.T("“: zamítnuto, body se nepřipsaly. Další splnění už proběhlo nebo povinnost skončila, proto se tohle znovu neotevírá.")
	}
	return i18n.T("„") + t.Title + i18n.T("“: zase čeká na splnění.")
}

type taskIn struct {
	ID string `json:"id" desc:"task_id z kids_board."`
}

// choreTask checks that the task is a chore the caller sees; a child only its own.
func choreTask(ctx context.Context, c *ops.Call, taskID string) (Chore, error) {
	id, ok, err := choreOfTask(ctx, c, taskID)
	if err != nil || !ok {
		return Chore{}, errors.Join(err, notFoundUnless(ok || err != nil))
	}
	k, err := choreByID(ctx, c, id)
	if err != nil {
		return k, err
	}
	if c.ID.Principal.Profile == domain.ProfileChild && !contains(k.childIDs, c.ID.Principal.ID) {
		return k, domain.ErrForbidden.WithMessage(i18n.T("Tohle je povinnost někoho jiného."))
	}
	return k, nil
}

func notFoundUnless(ok bool) error {
	if ok {
		return nil
	}
	return domain.ErrNotFound
}

// toldOnDevices holds the task, its series first, and refuses one the board
// would not put on a shared device: a device may have kept its ID from before it
// was made sensitive, and the author's rights must not reach it.
func toldOnDevices(ctx context.Context, c *ops.Call, taskID string) error {
	var series string
	if err := c.Tx.QueryRow(ctx, `SELECT coalesce(series_id::text,'') FROM todos WHERE object_id=$1`, taskID).Scan(&series); err != nil {
		return err
	}
	if series != "" {
		if _, err := core.LockSystem(ctx, c, series); err != nil && !errors.Is(err, domain.ErrNotFound) {
			return err
		}
	}
	if _, err := core.LockSystem(ctx, c, taskID); err != nil {
		return err
	}
	var told bool
	err := c.Tx.QueryRow(ctx, `SELECT NOT o.quiet AND NOT EXISTS(SELECT 1 FROM objects q WHERE q.id=o.container_id
		AND (q.quiet OR q.deleted_at IS NOT NULL)) FROM objects o WHERE o.id=$1`, taskID).Scan(&told)
	if err == nil && !told {
		err = domain.ErrNotFound
	}
	return err
}

// onTask runs a change of the task. A shared device that shows the chores but
// not the tasks acts through the chore's author; who pressed stays itself.
func onTask(ctx context.Context, c *ops.Call, k Chore, taskID string, act func(context.Context, *ops.Call) error) error {
	err := act(ctx, c)
	if !c.ID.Principal.SharedDevice() || !errors.Is(err, domain.ErrNotFound) {
		return err
	}
	if err := toldOnDevices(ctx, c, taskID); err != nil {
		return err
	}
	owner, err := identity.Load(ctx, c.Tx, k.AuthorID)
	if err != nil {
		return err
	}
	owner.ConnectionKind = domain.ConnSession
	return act(context.WithValue(ctx, actorKey{}, c.ID), c.As(owner))
}

func ticked(ctx context.Context, c *ops.Call, k Chore, taskID string) (Ticked, error) {
	out := Ticked{ID: k.ID, Version: k.Version, Visibility: k.Visibility, TaskID: taskID, Title: k.Title, State: Todo}
	x, ok, err := completionOf(ctx, c, taskID)
	if err != nil || !ok {
		return out, err
	}
	switch x.State {
	case pending:
		out.State = Waiting
	case approved:
		out.State, out.Points = Finished, x.Points
	case rejected:
		var closed bool
		if err := c.Tx.QueryRow(ctx, `SELECT status<>'open' FROM todos WHERE object_id=$1`, taskID).Scan(&closed); err != nil {
			return out, err
		}
		if closed {
			out.State = Rejected
		}
	}
	return out, nil
}

func done(ctx context.Context, c *ops.Call, in taskIn) (Ticked, error) {
	k, err := choreTask(ctx, c, in.ID)
	if err != nil {
		return Ticked{}, err
	}
	if err := onTask(ctx, c, k, in.ID, func(ctx context.Context, c *ops.Call) error {
		_, err := todo.Complete(ctx, c, todo.CompleteIn{ID: in.ID})
		return err
	}); err != nil {
		return Ticked{}, err
	}
	c.Touch(KindChore, k.ID, k.SpaceID)
	return ticked(ctx, c, k, in.ID)
}

func undo(ctx context.Context, c *ops.Call, in taskIn) (Ticked, error) {
	k, err := choreTask(ctx, c, in.ID)
	if err != nil {
		return Ticked{}, err
	}
	if _, err := todo.Reopen(ctx, c, todo.SkipIn{ID: in.ID}); err != nil {
		return Ticked{}, err
	}
	c.Touch(KindChore, k.ID, k.SpaceID)
	return ticked(ctx, c, k, in.ID)
}

type approveIn struct {
	ID      string `json:"id" desc:"task_id čekající povinnosti."`
	Approve bool   `json:"approve" desc:"true = schválit a připsat body, false = vrátit k dodělání."`
	Round   int    `json:"round" desc:"round téhož splnění z kids_board (waiting): rozhoduje se jen o tom, které rodič viděl." min:"1"`
}

func approve(ctx context.Context, c *ops.Call, in approveIn) (Ticked, error) {
	f, err := parentSpace(c)
	if err != nil {
		return Ticked{}, err
	}
	k, err := choreTask(ctx, c, in.ID)
	if err != nil {
		return Ticked{}, err
	}
	// Two parents deciding at once wait here for each other, series first.
	var series string
	if err := c.Tx.QueryRow(ctx, `SELECT coalesce(series_id::text,'') FROM todos WHERE object_id=$1`, in.ID).Scan(&series); err != nil {
		return Ticked{}, err
	}
	if series != "" {
		if _, err := core.LockSystem(ctx, c, series); err != nil && !errors.Is(err, domain.ErrNotFound) {
			return Ticked{}, err
		}
	}
	task, err := core.LockWritable(ctx, c, todo.Kind, in.ID, 0)
	if err != nil {
		return Ticked{}, err
	}
	if task.SpaceID != f.Space.ID {
		return Ticked{}, domain.ErrNotFound
	}
	x, ok, err := completionOf(ctx, c, in.ID)
	if err != nil {
		return Ticked{}, err
	}
	switch {
	case ok && x.Round != in.Round:
		return Ticked{}, domain.ErrStateConflict.WithMessage(i18n.T("Povinnost mezitím někdo vrátil a splnil znovu. Načtěte si ji a rozhodněte znovu."))
	case !ok || x.State == withdrawn:
		return Ticked{}, domain.ErrStateConflict.WithMessage(i18n.T("Tahle povinnost na schválení nečeká."))
	case x.State == approved && in.Approve || x.State == rejected && !in.Approve:
		return ticked(ctx, c, k, in.ID) // the other parent did the same
	case x.State != pending:
		return Ticked{}, domain.ErrStateConflict.WithMessage(i18n.T("O této povinnosti už rozhodl druhý rodič."))
	}
	if in.Approve {
		if _, err := c.Tx.Exec(ctx, `UPDATE kids_completions SET state='approved', decided_by=$2, decided_at=$3 WHERE todo_id=$1`,
			in.ID, c.ID.Principal.ID, c.Now); err != nil {
			return Ticked{}, err
		}
		if err := credit(ctx, c, in.ID, x.Round, x.Points, x.Children, x.Title, c.ID.Principal.ID); err != nil {
			return Ticked{}, err
		}
	} else {
		if k.Active {
			if err := reopenIfPossible(ctx, c, in.ID); err != nil {
				return Ticked{}, err
			}
		}
		if _, err := c.Tx.Exec(ctx, `UPDATE kids_completions SET state='rejected', decided_by=$2, decided_at=$3 WHERE todo_id=$1`,
			in.ID, c.ID.Principal.ID, c.Now); err != nil {
			return Ticked{}, err
		}
	}
	c.Touch(KindChore, k.ID, k.SpaceID)
	return ticked(ctx, c, k, in.ID)
}

// reopenIfPossible opens a refused completion again for the child to redo. Where
// its series has moved on (a later one is done or started, an older one waits)
// it stays closed, and only the decision is recorded.
func reopenIfPossible(ctx context.Context, c *ops.Call, taskID string) error {
	if _, err := c.Tx.Exec(ctx, `SAVEPOINT reopen`); err != nil {
		return err
	}
	_, err := todo.Reopen(ctx, c, todo.SkipIn{ID: taskID})
	if errors.Is(err, domain.ErrStateConflict) {
		_, err = c.Tx.Exec(ctx, `ROLLBACK TO SAVEPOINT reopen`)
	}
	return err
}

type rewardIn struct {
	ID      string `json:"id,omitempty" desc:"ID odměny při úpravě; bez něj nová."`
	Version int    `json:"version,omitempty" desc:"Verze při úpravě." min:"1"`
	Title   string `json:"title" desc:"Název, například Zmrzlina." max:"100"`
	Icon    string `json:"icon" desc:"Obrázek odměny." enum:"gift,icecream,game,movie,book,bike,star"`
	Price   int    `json:"price" desc:"Cena v bodech." min:"1" max:"100000"`
	Retired bool   `json:"retired,omitempty" desc:"true = odměnu už nenabízet."`
}

const rewardColumns = core.Columns + `, w.icon, w.price`

func queryRewards(ctx context.Context, c *ops.Call, where string, args pgx.NamedArgs) ([]Reward, error) {
	if c.ID.Principal.SharedDevice() {
		return nil, nil
	}
	rows, err := c.Tx.Query(ctx, `SELECT `+rewardColumns+core.From+` JOIN kids_rewards w ON w.object_id=o.id WHERE `+core.Visible("o")+
		` AND (`+where+`) ORDER BY w.price, o.title`, core.Args(c, args))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (w Reward, err error) {
		var o core.Object
		err = r.Scan(append(o.Dest(), &w.Icon, &w.Price)...)
		o.Done(c.ID)
		w.ID, w.Title, w.Version, w.Visibility, w.Emoji = o.ID, o.Title, o.Version, o.Visibility, Emoji(w.Icon)
		return w, err
	})
}

func rewardByID(ctx context.Context, c *ops.Call, id string) (Reward, error) {
	if !core.ValidID(id) {
		return Reward{}, domain.ErrNotFound
	}
	list, err := queryRewards(ctx, c, `o.id=@id`, pgx.NamedArgs{"id": id})
	if err != nil || len(list) == 0 {
		return Reward{}, errors.Join(err, notFoundUnless(err != nil))
	}
	return list[0], nil
}

func rewardSave(ctx context.Context, c *ops.Call, in rewardIn) (Reward, error) {
	f, err := parentSpace(c)
	if err != nil {
		return Reward{}, err
	}
	var o core.Object
	if in.ID == "" {
		if o, err = core.Insert(ctx, c, core.New{Kind: KindReward, Space: f.Space.Slug, Title: in.Title}); err != nil {
			return Reward{}, err
		}
		if _, err := c.Tx.Exec(ctx, `INSERT INTO kids_rewards(object_id,icon,price,active) VALUES($1,$2,$3,$4)`, o.ID, in.Icon, in.Price, !in.Retired); err != nil {
			return Reward{}, err
		}
	} else {
		if o, err = core.LockWritable(ctx, c, KindReward, in.ID, in.Version); err != nil {
			return Reward{}, err
		}
		if _, err := c.Tx.Exec(ctx, `UPDATE kids_rewards SET icon=$2, price=$3, active=$4 WHERE object_id=$1`, o.ID, in.Icon, in.Price, !in.Retired); err != nil {
			return Reward{}, err
		}
		if err := core.Update(ctx, c, &o, core.Change{Title: &in.Title}, "updated", map[string]any{"price": in.Price}); err != nil {
			return Reward{}, err
		}
	}
	return rewardByID(ctx, c, o.ID)
}

type requestIn struct {
	ID    string `json:"id" desc:"ID odměny."`
	Child string `json:"child,omitempty" desc:"Jméno dítěte; dítě žádá jen za sebe." max:"100"`
}

// Asked is a request for a reward.
type Asked struct {
	Request
	State string `json:"state"` // pending, given, refused
	// The reward asked for; a request has no version of its own.
	RewardID   string `json:"reward_id"`
	Version    int    `json:"version"`
	Visibility string `json:"visibility"`
}

func (a Asked) Text() string {
	switch a.State {
	case "given":
		return a.Child + i18n.T(" dostává odměnu „") + a.Reward + i18n.T("“.")
	case "refused":
		return i18n.T("Odměna „") + a.Reward + i18n.T("“ teď nebude.")
	}
	return i18n.T("Žádost o „") + a.Reward + i18n.T("“ čeká na rodiče.")
}

func ask(ctx context.Context, c *ops.Call, in requestIn) (Asked, error) {
	ch, err := findChild(ctx, c, in.Child)
	if err != nil {
		return Asked{}, err
	}
	if c.ID.Principal.Profile != domain.ProfileChild {
		if _, err := parentSpace(c); err != nil {
			return Asked{}, err
		}
	}
	w, err := rewardByID(ctx, c, in.ID)
	if err != nil {
		return Asked{}, err
	}
	var active bool
	if err := c.Tx.QueryRow(ctx, `SELECT active FROM kids_rewards WHERE object_id=$1`, w.ID).Scan(&active); err != nil {
		return Asked{}, err
	}
	have, err := balance(ctx, c, ch.ID)
	if err != nil {
		return Asked{}, err
	}
	if !active {
		return Asked{}, domain.ErrStateConflict.WithMessage(i18n.T("Tato odměna se už nenabízí."))
	}
	if have < w.Price {
		return Asked{}, domain.ErrStateConflict.WithMessage(i18n.T("Na tuhle odměnu ještě není dost bodů (") + points(have) + i18n.T(" z ") + points(w.Price) + ").")
	}
	out := Asked{State: pending, Request: Request{Child: ch.Display, Reward: w.Title, Price: w.Price},
		RewardID: w.ID, Version: w.Version, Visibility: w.Visibility}
	if _, err := c.Tx.Exec(ctx, `INSERT INTO kids_requests(reward_id,child_id,price,state,asked_at) VALUES($1,$2,$3,'pending',$4)
		ON CONFLICT (reward_id,child_id) WHERE state='pending' DO NOTHING`, w.ID, ch.ID, w.Price, c.Now); err != nil {
		return out, err
	}
	err = c.Tx.QueryRow(ctx, `SELECT id::text, price FROM kids_requests WHERE reward_id=$1 AND child_id=$2 AND state='pending'`, w.ID, ch.ID).
		Scan(&out.ID, &out.Price)
	c.Touch(KindReward, w.ID, "")
	return out, err
}

type decideIn struct {
	ID      string `json:"id" desc:"ID žádosti z kids_board."`
	Approve bool   `json:"approve" desc:"true = dát odměnu a odečíst body."`
}

func decide(ctx context.Context, c *ops.Call, in decideIn) (Asked, error) {
	if _, err := parentSpace(c); err != nil {
		return Asked{}, err
	}
	if !core.ValidID(in.ID) {
		return Asked{}, domain.ErrNotFound
	}
	var rewardID, childID string
	err := c.Tx.QueryRow(ctx, `SELECT reward_id::text, child_id::text FROM kids_requests WHERE id=$1`, in.ID).Scan(&rewardID, &childID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Asked{}, domain.ErrNotFound
	}
	if err != nil {
		return Asked{}, err
	}
	// Every decision about this reward waits here.
	o, err := core.LockWritable(ctx, c, KindReward, rewardID, 0)
	if err != nil {
		return Asked{}, err
	}
	out := Asked{Request: Request{ID: in.ID, Reward: o.Title}, RewardID: o.ID, Version: o.Version, Visibility: o.Visibility}
	if err := c.Tx.QueryRow(ctx, `SELECT r.state, r.price, p.display_name FROM kids_requests r JOIN principals p ON p.id=r.child_id
		WHERE r.id=$1`, in.ID).Scan(&out.State, &out.Price, &out.Child); err != nil {
		return out, err
	}
	want := "refused"
	if in.Approve {
		want = "given"
	}
	if out.State == want {
		return out, nil
	}
	if out.State != pending {
		return out, domain.ErrStateConflict.WithMessage(i18n.T("O této žádosti už rozhodl druhý rodič."))
	}
	if in.Approve {
		if err := lockPoints(ctx, c, []string{childID}); err != nil {
			return out, err
		}
		have, err := balance(ctx, c, childID)
		if err != nil {
			return out, err
		}
		if have < out.Price {
			return out, domain.ErrStateConflict.WithMessage(i18n.T("Na tuhle odměnu už není dost bodů (") + points(have) + ").")
		}
		if err := book(ctx, c, entry{child: childID, kind: "spend", delta: -out.Price, requestID: in.ID, label: o.Title}, c.ID.Principal.ID); err != nil {
			return out, err
		}
	}
	out.State = want
	_, err = c.Tx.Exec(ctx, `UPDATE kids_requests SET state=$2, decided_by=$3, decided_at=$4 WHERE id=$1`, in.ID, want, c.ID.Principal.ID, c.Now)
	c.Touch(KindReward, o.ID, o.SpaceID)
	return out, err
}

func waitingFor(ctx context.Context, c *ops.Call, childID string) ([]string, error) {
	rows, err := c.Tx.Query(ctx, `SELECT reward_id::text FROM kids_requests WHERE child_id=$1 AND state='pending'`, childID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func requests(ctx context.Context, c *ops.Call) ([]Request, error) {
	rows, err := c.Tx.Query(ctx, `SELECT r.id::text, p.display_name, o.title, r.price FROM kids_requests r
		JOIN principals p ON p.id=r.child_id JOIN objects o ON o.id=r.reward_id
		WHERE r.state='pending' AND `+core.Visible("o")+` ORDER BY r.asked_at, r.id`, core.Args(c, nil))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Request])
}

type adjustIn struct {
	Child  string `json:"child" desc:"Jméno dítěte." max:"100"`
	Delta  int    `json:"delta" desc:"Kolik bodů přidat (kladné) nebo ubrat (záporné)." min:"-1000" max:"1000"`
	Reason string `json:"reason" desc:"Proč; bude v historii." max:"200"`
}

// Adjusted is the line a parent booked, with how the points stand after it.
type Adjusted struct {
	ID         string `json:"id"` // of the booked line
	Version    int    `json:"version"`
	Visibility string `json:"visibility"`

	History
}

func adjust(ctx context.Context, c *ops.Call, in adjustIn) (Adjusted, error) {
	if _, err := parentSpace(c); err != nil {
		return Adjusted{}, err
	}
	ch, err := findChild(ctx, c, in.Child)
	if err != nil {
		return Adjusted{}, err
	}
	if in.Delta == 0 {
		return Adjusted{}, domain.ErrInvalid.WithMessage(i18n.T("Zadejte, kolik bodů přidat nebo ubrat."))
	}
	if err := lockPoints(ctx, c, []string{ch.ID}); err != nil {
		return Adjusted{}, err
	}
	have, err := balance(ctx, c, ch.ID)
	if err != nil {
		return Adjusted{}, err
	}
	if in.Delta < 0 && have+in.Delta < 0 {
		return Adjusted{}, domain.ErrStateConflict.WithMessage(i18n.T("Body nemohou jít pod nulu (") + points(have) + ").")
	}
	line, err := bookLine(ctx, c, entry{child: ch.ID, kind: "adjust", delta: in.Delta, label: strings.TrimSpace(in.Reason)}, c.ID.Principal.ID)
	if err != nil {
		return Adjusted{}, err
	}
	h, err := history(ctx, c, historyIn{Child: ch.Name})
	// A booked line is never changed, so it has one version.
	return Adjusted{ID: line, Version: 1, Visibility: i18n.T("rodiče a dítě"), History: h}, err
}

// Ops of the module.
func Ops() []ops.Op {
	m := func(name, title, route string, kind ops.Kind, who []domain.Profile, desc string) ops.Meta {
		return ops.Meta{Name: name, Title: title, Route: route, Module: domain.ModKids, Kind: kind, Profiles: who, Description: desc}
	}
	return []ops.Op{
		ops.Define(m("kids_board", i18n.T("Dětské povinnosti"), "GET /v1/kids", ops.Read, ops.AllUse,
			i18n.T("Co mají děti dnes udělat, co čeká na schválení, body a odměny. Dítě vidí jen své.")), board),
		ops.Define(m("kids_points", i18n.T("Body dítěte"), "GET /v1/kids/points", ops.Read, ops.People,
			i18n.T("Zůstatek bodů dítěte a jejich historie: za co přibyly a za co ubyly.")), history),
		ops.Define(m("kids_done", i18n.T("Splnit povinnost"), "POST /v1/kids/tasks/{id}/done", ops.Change, ops.AllUse,
			i18n.T("„Uklidil jsem pokojíček.“ Když povinnost vyžaduje schválení, body přijdou až po něm. Stejně funguje i todo_complete.")), done),
		ops.Define(m("kids_undo", i18n.T("Vrátit splnění"), "POST /v1/kids/tasks/{id}/undo", ops.Change, ops.People,
			i18n.T("Omylem odškrtnutá povinnost se vrátí; historie zůstane.")), undo),
		ops.Define(m("kids_approve", i18n.T("Schválit povinnost"), "POST /v1/kids/tasks/{id}/approve", ops.Change, ops.Adults,
			i18n.T("Jen rodič: potvrdí splnění a připíše body, nebo vrátí k dodělání.")), approve),
		ops.Define(m("kids_chore_create", i18n.T("Nová povinnost"), "POST /v1/kids/chores", ops.Create, ops.Adults,
			i18n.T("Jen rodič: obrázková povinnost dítěte, jednorázová nebo opakovaná. Ne pro úkoly dospělých (todo_create).")), choreCreate),
		ops.Define(m("kids_chore_update", i18n.T("Upravit povinnost"), "PATCH /v1/kids/chores/{id}", ops.Change, ops.Adults,
			i18n.T("Jen rodič: název, obrázek, body, schvalování, ukončení.")), choreUpdate),
		ops.Define(m("kids_reward_save", i18n.T("Odměna"), "POST /v1/kids/rewards", ops.Change, ops.Adults,
			i18n.T("Jen rodič: založí nebo upraví odměnu.")), rewardSave),
		ops.Define(m("kids_reward_request", i18n.T("Požádat o odměnu"), "POST /v1/kids/rewards/{id}/request", ops.Change, ops.People,
			i18n.T("Dítě požádá o odměnu; body se odečtou, až ji potvrdí rodič.")), ask),
		ops.Define(m("kids_reward_decide", i18n.T("Potvrdit odměnu"), "POST /v1/kids/requests/{id}", ops.Change, ops.Adults,
			i18n.T("Jen rodič: potvrdí (odečte body) nebo odmítne žádost o odměnu.")), decide),
		ops.Define(m("kids_points_adjust", i18n.T("Opravit body"), "POST /v1/kids/points", ops.Change, ops.Adults,
			i18n.T("Jen rodič: ruční přidání nebo ubrání bodů se zdůvodněním.")), adjust),
	}
}
