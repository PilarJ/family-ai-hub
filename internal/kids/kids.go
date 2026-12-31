// Package kids has children's chores: tasks with a picture, approval by a
// parent, points and rewards. A chore is a task of package todo, so completing
// it anywhere (the child's page, a panel, Home Assistant) is the same act.
package kids

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"
	"familyhub/internal/recur"
	"familyhub/internal/todo"

	"github.com/jackc/pgx/v5"
)

const (
	KindChore  = "chore"
	KindReward = "reward"

	Todo     = "todo"
	Waiting  = "waiting"
	Finished = "done"
	Rejected = "rejected"

	pending   = "pending"
	approved  = "approved"
	rejected  = "rejected"
	withdrawn = "withdrawn"
)

// Icon is one of the built-in pictures.
type Icon struct{ Key, Emoji, Label string }

// Icons are the only pictures a chore or reward can have: nothing is loaded
// from anywhere.
var Icons = []Icon{
	{"room", "🧹", i18n.T("úklid pokoje")}, {"toys", "🧸", i18n.T("hračky")}, {"bed", "🛏️", i18n.T("postel")}, {"teeth", "🪥", i18n.T("zuby")}, {"bath", "🛁", i18n.T("koupání")},
	{"clothes", "👕", i18n.T("oblečení")}, {"shoes", "👟", i18n.T("boty")}, {"bag", "🎒", i18n.T("aktovka")}, {"homework", "📚", i18n.T("úkoly do školy")}, {"table", "🍴", i18n.T("prostřít")},
	{"dishes", "🍽️", i18n.T("nádobí")}, {"trash", "🗑️", i18n.T("odpadky")}, {"pet", "🐕", i18n.T("zvíře")}, {"plants", "🪴", i18n.T("kytky")}, {"star", "⭐", i18n.T("jiné")},
	{"gift", "🎁", i18n.T("dárek")}, {"icecream", "🍦", i18n.T("zmrzlina")}, {"game", "🎮", i18n.T("hraní")}, {"movie", "🎬", i18n.T("film")}, {"book", "📖", i18n.T("čtení")}, {"bike", "🚲", i18n.T("výlet na kole")},
}

// Emoji of an icon key.
func Emoji(key string) string {
	for _, i := range Icons {
		if i.Key == key {
			return i.Emoji
		}
	}
	return "⭐"
}

func init() {
	core.Register(
		core.Kind{Name: KindChore, Module: domain.ModKids, Label: i18n.T("Povinnost"), Table: "kids_chores", URL: "/kids/item/", Tool: "kids_board", See: seesChore},
		core.Kind{Name: KindReward, Module: domain.ModKids, Label: i18n.T("Odměna"), Table: "kids_rewards", URL: "/kids/item/", Tool: "kids_board"},
	)
	todo.OnChange(todo.Hook{Done: taskDone, Reopened: taskReopened})
}

// seesChore keeps a sibling's own chore from a child: it sees its own and the
// common ones. Shared devices are limited by what was published for them.
func seesChore(ctx context.Context, c *ops.Call, choreID string) (ok bool, err error) {
	if c.ID.Principal.Profile != domain.ProfileChild {
		return true, nil
	}
	err = c.Tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM kids_chores WHERE object_id=$1 AND $2::uuid=ANY(children))`,
		choreID, c.ID.Principal.ID).Scan(&ok)
	return ok, err
}

// Chore is what a parent set up.
type Chore struct {
	core.Object
	Icon     string   `json:"icon"`
	Points   int      `json:"points"`
	Approval bool     `json:"approval"`
	Active   bool     `json:"active"`
	Children []string `json:"children"` // display names

	childIDs []string
}

const choreColumns = core.Columns + `, k.icon, k.points, k.approval, k.active, k.children::text[],
	ARRAY(SELECT p.display_name FROM unnest(k.children) WITH ORDINALITY u(id,n) JOIN principals p ON p.id=u.id ORDER BY u.n)`
const choreFrom = core.From + ` JOIN kids_chores k ON k.object_id=o.id `

// queryChores is the only reader of chores.
func queryChores(ctx context.Context, c *ops.Call, where string, args pgx.NamedArgs) ([]Chore, error) {
	rows, err := c.Tx.Query(ctx, `SELECT `+choreColumns+choreFrom+` WHERE `+core.Visible("o")+` AND (`+where+`) ORDER BY o.created_at, o.title, o.id`, core.Args(c, args))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (k Chore, err error) {
		err = r.Scan(append(k.Dest(), &k.Icon, &k.Points, &k.Approval, &k.Active, &k.childIDs, &k.Children)...)
		k.Object.Done(c.ID)
		return k, err
	})
}

func choreByID(ctx context.Context, c *ops.Call, id string) (Chore, error) {
	if !core.ValidID(id) {
		return Chore{}, domain.ErrNotFound
	}
	list, err := queryChores(ctx, c, `o.id=@id`, pgx.NamedArgs{"id": id})
	if err != nil {
		return Chore{}, err
	}
	if len(list) == 0 {
		return Chore{}, domain.ErrNotFound
	}
	return list[0], nil
}

// choreOfTask: a task belongs to a chore when it is about it and was made by
// it, in the same space by the same author. A link anybody else adds (a child's
// own task about a chore) earns nothing.
const choreLink = `object_links l JOIN kids_chores k ON k.object_id=l.to_id
	JOIN objects ko ON ko.id=k.object_id AND ko.deleted_at IS NULL
	JOIN todos t ON t.object_id=l.from_id
	JOIN objects tto ON tto.id=t.object_id AND tto.space_id=ko.space_id AND tto.author_id=ko.author_id AND tto.deleted_at IS NULL`

func choreOfTask(ctx context.Context, c *ops.Call, taskID string) (id string, ok bool, err error) {
	if !core.ValidID(taskID) {
		return "", false, nil
	}
	err = c.Tx.QueryRow(ctx, `SELECT k.object_id::text FROM `+choreLink+` WHERE l.from_id=$1 AND l.relation='about' LIMIT 1`, taskID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	return id, err == nil, err
}

// isParent: the caller manages the records of this space.
func isParent(id *domain.Identity, spaceID string) bool {
	a, ok := id.RoleIn(spaceID)
	return ok && a.CanWrite() && !id.Principal.SharedDevice()
}

// actorKey carries who really pressed the button when a shared device's action
// needs another identity to touch the task.
type actorKey struct{}

func actor(ctx context.Context, c *ops.Call) *domain.Identity {
	if id, ok := ctx.Value(actorKey{}).(*domain.Identity); ok {
		return id
	}
	return c.ID
}

// lockPoints serialises everything that changes the balance of the children.
func lockPoints(ctx context.Context, c *ops.Call, children []string) error {
	sorted := slices.Clone(children)
	slices.Sort(sorted)
	for _, id := range sorted {
		if _, err := c.Tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('kids_points:'||$1, 0))`, id); err != nil {
			return err
		}
	}
	return nil
}

func balance(ctx context.Context, c *ops.Call, child string) (n int, err error) {
	err = c.Tx.QueryRow(ctx, `SELECT coalesce(sum(delta),0)::int FROM kids_points WHERE child_id=$1`, child).Scan(&n)
	return n, err
}

type entry struct {
	child, kind, label string
	delta              int
	todoID, requestID  string
	round              int
}

func book(ctx context.Context, c *ops.Call, e entry, by string) error {
	_, err := bookLine(ctx, c, e, by)
	return err
}

// bookLine books and returns the ID of the line.
func bookLine(ctx context.Context, c *ops.Call, e entry, by string) (id string, err error) {
	err = c.Tx.QueryRow(ctx, `INSERT INTO kids_points(child_id,delta,kind,todo_id,round,request_id,label,by_id,at)
		VALUES($1,$2,$3,nullif($4,'')::uuid,nullif($5,0),nullif($6,'')::uuid,$7,$8,$9) RETURNING id::text`,
		e.child, e.delta, e.kind, e.todoID, e.round, e.requestID, e.label, by, c.Now).Scan(&id)
	return id, err
}

// credit books the points of a completion; its round makes it happen once.
func credit(ctx context.Context, c *ops.Call, taskID string, round, points int, children []string, label, by string) error {
	if points == 0 {
		return nil
	}
	if err := lockPoints(ctx, c, children); err != nil {
		return err
	}
	for _, child := range children {
		if err := book(ctx, c, entry{child: child, kind: "earn", delta: points, todoID: taskID, round: round, label: label}, by); err != nil {
			return err
		}
	}
	return nil
}

// taskDone runs in the transaction that completed the task.
func taskDone(ctx context.Context, c *ops.Call, t todo.Todo) error {
	choreID, ok, err := choreOfTask(ctx, c, t.ID)
	if err != nil || !ok {
		return err
	}
	var points int
	var approval bool
	var children []string
	if err := c.Tx.QueryRow(ctx, `SELECT k.points, k.approval, ARRAY(SELECT x::text FROM unnest(k.children) x
			WHERE x IN (SELECT principal_id FROM todo_people WHERE todo_id=$2)) FROM kids_chores k WHERE k.object_id=$1`,
		choreID, t.ID).Scan(&points, &approval, &children); err != nil {
		return err
	}
	if len(children) == 0 {
		if err := c.Tx.QueryRow(ctx, `SELECT children::text[] FROM kids_chores WHERE object_id=$1`, choreID).Scan(&children); err != nil {
			return err
		}
	}
	who := actor(ctx, c)
	parent := isParent(who, t.SpaceID)
	// Otherwise the tasks prepared weeks ahead could all be ticked today.
	if !parent && t.DueDate != nil && t.DueDate.After(recur.DateOf(c.Now, c.Location)) {
		return domain.ErrInvalid.WithMessage(i18n.T("Tohle je až na ") + c.When(*t.DueDate, t.DueAt) + i18n.T(", zatím to odškrtnout nejde."))
	}
	state := approved
	if approval && !parent {
		state = pending
	}
	var round int
	err = c.Tx.QueryRow(ctx, `INSERT INTO kids_completions(todo_id,chore_id,state,children,points,done_by,done_at,decided_by,decided_at)
		VALUES($1,$2,$3,$4::uuid[],$5,$6,$7,$8,$9)
		ON CONFLICT (todo_id) DO UPDATE SET state=excluded.state, children=excluded.children, points=excluded.points,
			round=kids_completions.round+1, done_by=excluded.done_by, done_at=excluded.done_at,
			decided_by=excluded.decided_by, decided_at=excluded.decided_at
		WHERE kids_completions.state IN ('withdrawn','rejected') RETURNING round`,
		t.ID, choreID, state, children, points, who.Principal.ID, c.Now,
		decidedBy(state, who), decidedAt(state, c)).Scan(&round)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // counted already
	}
	if err != nil || state != approved {
		return err
	}
	return credit(ctx, c, t.ID, round, points, children, t.Title, who.Principal.ID)
}

func decidedBy(state string, who *domain.Identity) *string {
	if state != approved {
		return nil
	}
	return &who.Principal.ID
}

func decidedAt(state string, c *ops.Call) any {
	if state != approved {
		return nil
	}
	return c.Now
}

type completion struct {
	State    string
	Round    int
	Points   int
	Children []string
	Approval bool
	Title    string
}

func completionOf(ctx context.Context, c *ops.Call, taskID string) (x completion, ok bool, err error) {
	err = c.Tx.QueryRow(ctx, `SELECT x.state, x.round, x.points, x.children::text[], k.approval, o.title FROM kids_completions x
		JOIN kids_chores k ON k.object_id=x.chore_id JOIN objects o ON o.id=x.todo_id WHERE x.todo_id=$1`, taskID).
		Scan(&x.State, &x.Round, &x.Points, &x.Children, &x.Approval, &x.Title)
	if errors.Is(err, pgx.ErrNoRows) {
		return x, false, nil
	}
	return x, err == nil, err
}

// taskReopened takes the completion back. History stays; the points are taken
// by a row of their own.
func taskReopened(ctx context.Context, c *ops.Call, t todo.Todo) error {
	x, ok, err := completionOf(ctx, c, t.ID)
	if err != nil || !ok || x.State != pending && x.State != approved {
		return err
	}
	who := actor(ctx, c)
	if x.State == approved {
		parent := isParent(who, t.SpaceID)
		if x.Approval && !parent {
			return domain.ErrForbidden.WithMessage(i18n.T("Schválenou povinnost vrátí jen rodič."))
		}
		if err := lockPoints(ctx, c, x.Children); err != nil {
			return err
		}
		for _, child := range x.Children {
			var earned int
			if err := c.Tx.QueryRow(ctx, `SELECT coalesce(sum(delta),0)::int FROM kids_points WHERE todo_id=$1 AND child_id=$2 AND round=$3`,
				t.ID, child, x.Round).Scan(&earned); err != nil {
				return err
			}
			if earned == 0 {
				continue
			}
			have, err := balance(ctx, c, child)
			if err != nil {
				return err
			}
			if !parent && have < earned {
				return domain.ErrStateConflict.WithMessage(i18n.T("Body už jsou utracené. Vrátit to může jen rodič."))
			}
			if err := book(ctx, c, entry{child: child, kind: "reversal", delta: -earned, todoID: t.ID, round: x.Round, label: x.Title},
				who.Principal.ID); err != nil {
				return err
			}
		}
	}
	_, err = c.Tx.Exec(ctx, `UPDATE kids_completions SET state='withdrawn' WHERE todo_id=$1`, t.ID)
	return err
}

// Child is a child of the household.
type child struct {
	ID, Name, Display string
}

func familyOf(c *ops.Call) (domain.Access, bool) {
	for _, a := range c.ID.Access {
		if a.Space.Kind == domain.SpaceFamily {
			return a, true
		}
	}
	return domain.Access{}, false
}

// childrenSeen are the children the caller may look at: a child only itself.
func childrenSeen(ctx context.Context, c *ops.Call) ([]child, error) {
	f, ok := familyOf(c)
	if !ok {
		return nil, nil
	}
	readers, err := core.Readers(ctx, c, f.Space.ID)
	if err != nil {
		return nil, err
	}
	var out []child
	for _, p := range readers {
		if p.Profile == domain.ProfileChild && (c.ID.Principal.Profile != domain.ProfileChild || p.ID == c.ID.Principal.ID) {
			out = append(out, child{p.ID, p.Name, p.Display})
		}
	}
	return out, nil
}

func findChild(ctx context.Context, c *ops.Call, name string) (child, error) {
	all, err := childrenSeen(ctx, c)
	if err != nil {
		return child{}, err
	}
	if name == "" && len(all) == 1 {
		return all[0], nil
	}
	f, ok := familyOf(c)
	if !ok {
		return child{}, domain.ErrNotFound
	}
	p, err := core.FindReader(ctx, c, f.Space.ID, name)
	if err != nil {
		return child{}, err
	}
	i := slices.IndexFunc(all, func(x child) bool { return x.ID == p.ID })
	if i < 0 {
		return child{}, domain.ErrInvalid.WithMessage(i18n.T("Takové dítě tu není."))
	}
	return all[i], nil
}

func names(list []child) []string {
	out := make([]string, len(list))
	for i, x := range list {
		out[i] = x.Name
	}
	return out
}

func points(n int) string {
	word := i18n.T("bodů")
	switch {
	case n == 1 || n == -1:
		word = i18n.T("bod")
	case n >= 2 && n <= 4 || n <= -2 && n >= -4:
		word = i18n.T("body")
	}
	return strconv.Itoa(n) + " " + word
}

func join(s []string) string { return strings.Join(s, ", ") }
