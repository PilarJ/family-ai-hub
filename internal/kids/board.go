package kids

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"familyhub/internal/i18n"
	"familyhub/internal/ops"
	"familyhub/internal/recur"

	"github.com/jackc/pgx/v5"
)

// Card is one chore on a child's page.
type Card struct {
	TaskID   string   `json:"task_id"`
	ChoreID  string   `json:"chore_id"`
	Title    string   `json:"title"`
	Icon     string   `json:"icon"`
	Emoji    string   `json:"emoji"`
	Points   int      `json:"points"`
	State    string   `json:"state"` // todo, waiting (for a parent), done
	Overdue  bool     `json:"overdue,omitempty"`
	Together []string `json:"together,omitempty"` // done once for all of them
	Children []string `json:"children"`
	Round    int      `json:"round,omitempty"` // waiting: which completion, for kids_approve
}

// Reward a child can ask for.
type Reward struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Icon    string `json:"icon"`
	Emoji   string `json:"emoji"`
	Price   int    `json:"price"`
	CanBuy  bool   `json:"can_ask,omitempty"`
	Asked   bool   `json:"asked,omitempty"`
	Version int    `json:"version"`

	Visibility string `json:"visibility"`
}

// Request for a reward waiting for a parent.
type Request struct {
	ID     string `json:"id"`
	Child  string `json:"child"`
	Reward string `json:"reward"`
	Price  int    `json:"price"`
}

// ChildBoard is one child's day.
type ChildBoard struct {
	Name    string   `json:"name"`
	Display string   `json:"display_name"`
	Balance *int     `json:"balance,omitempty"` // not on a shared device
	Chores  []Card   `json:"chores"`
	Rewards []Reward `json:"rewards,omitempty"`
}

// Board is what the caller may see of the chores.
type Board struct {
	Children []ChildBoard `json:"children"`
	Waiting  []Card       `json:"waiting,omitempty"`  // parents: to approve
	Requests []Request    `json:"requests,omitempty"` // parents: rewards asked for
	Chores   []Chore      `json:"chores,omitempty"`   // parents: the setup
	Rewards  []Reward     `json:"rewards,omitempty"`  // parents: the setup
}

func (b Board) Text() string {
	var out []string
	for _, ch := range b.Children {
		var left, waiting []string
		for _, k := range ch.Chores {
			switch k.State {
			case Todo:
				left = append(left, k.Title)
			case Waiting:
				waiting = append(waiting, k.Title)
			}
		}
		s := ch.Display + ": "
		if len(left) == 0 {
			s += i18n.T("nic nezbývá")
		} else {
			s += i18n.T("zbývá ") + join(left)
		}
		if len(waiting) > 0 {
			s += i18n.T("; čeká na schválení ") + join(waiting)
		}
		if ch.Balance != nil {
			s += "; " + points(*ch.Balance)
		}
		out = append(out, s+".")
	}
	if len(b.Requests) > 0 {
		out = append(out, fmt.Sprintf(i18n.T("Žádostí o odměnu: %d."), len(b.Requests)))
	}
	if len(out) == 0 {
		return i18n.T("Žádné dětské povinnosti.")
	}
	return strings.Join(out, "\n")
}

type taskRow struct {
	chore, task, state string
	due                *string
	dueAt              *time.Time
	doneOn             *string
	completion         string
}

// current picks of each chore the one task of now: the latest that is due.
// Older ones that were missed do not pile up on a child. What is read aloud or
// on a shared device picks among what may be told there, so that a quiet task
// does not take the place of an older one.
func current(ctx context.Context, c *ops.Call, chores []string, today recur.Date) (map[string]taskRow, error) {
	rows, err := c.Tx.Query(ctx, `SELECT DISTINCT ON (k.object_id) k.object_id::text, t.object_id::text, t.status, t.due_date::text, t.due_at,
			t.done_on::text, coalesce(x.state,'')
		FROM `+choreLink+` LEFT JOIN kids_completions x ON x.todo_id=t.object_id
		WHERE l.relation='about' AND k.object_id=ANY($1::uuid[]) AND t.status IN ('open','done') AND (t.due_date IS NULL OR t.due_date<=$2::text::date)
			AND NOT ($3::boolean AND (tto.quiet OR EXISTS(SELECT 1 FROM objects q WHERE q.id=tto.container_id AND q.quiet)))
		ORDER BY k.object_id, t.due_date DESC NULLS LAST, tto.created_at DESC`, chores, today.String(), c.ID.Aloud || c.ID.Principal.SharedDevice())
	if err != nil {
		return nil, err
	}
	out := map[string]taskRow{}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (x taskRow, err error) {
		err = r.Scan(&x.chore, &x.task, &x.state, &x.due, &x.dueAt, &x.doneOn, &x.completion)
		return x, err
	})
	for _, x := range list {
		out[x.chore] = x
	}
	return out, err
}

func card(k Chore, task, state string) Card {
	x := Card{TaskID: task, ChoreID: k.ID, Title: k.Title, Icon: k.Icon, Emoji: Emoji(k.Icon), Points: k.Points, State: state, Children: k.Children}
	if len(k.Children) > 1 {
		x.Together = k.Children
	}
	return x
}

// Today is the board for a summary of the day, with the rights of the caller.
// The caller checks that kids_board may be used.
func Today(ctx context.Context, c *ops.Call) (Board, error) { return board(ctx, c, struct{}{}) }

func board(ctx context.Context, c *ops.Call, _ struct{}) (Board, error) {
	out := Board{Children: []ChildBoard{}}
	children, err := childrenSeen(ctx, c)
	if err != nil {
		return out, err
	}
	chores, err := queryChores(ctx, c, `k.active`, nil)
	if err != nil {
		return out, err
	}
	rewards, err := queryRewards(ctx, c, `w.active`, nil)
	if err != nil {
		return out, err
	}
	ids := make([]string, len(chores))
	for i, k := range chores {
		ids[i] = k.ID
	}
	today := recur.DateOf(c.Now, c.Location)
	tasks, err := current(ctx, c, ids, today)
	if err != nil {
		return out, err
	}
	shared := c.ID.Principal.SharedDevice()
	for _, ch := range children {
		b := ChildBoard{Name: ch.Name, Display: ch.Display, Chores: []Card{}}
		for _, k := range chores {
			x, ok := tasks[k.ID]
			if !ok || !contains(k.childIDs, ch.ID) {
				continue
			}
			state := Todo
			switch {
			case x.completion == pending:
				state = Waiting
			case x.state == "done":
				if x.doneOn == nil || *x.doneOn != today.String() {
					continue
				}
				state = Finished
			}
			cd := card(k, x.task, state)
			cd.Overdue = state == Todo && x.due != nil && *x.due < today.String()
			b.Chores = append(b.Chores, cd)
		}
		if !shared {
			have, err := balance(ctx, c, ch.ID)
			if err != nil {
				return out, err
			}
			b.Balance = &have
			asked, err := waitingFor(ctx, c, ch.ID)
			if err != nil {
				return out, err
			}
			for _, w := range rewards {
				w.CanBuy, w.Asked = have >= w.Price, contains(asked, w.ID)
				b.Rewards = append(b.Rewards, w)
			}
		}
		// A shared device names a child only with something published for it.
		if shared && len(b.Chores) == 0 {
			continue
		}
		out.Children = append(out.Children, b)
	}
	f, ok := familyOf(c)
	if !ok || !isParent(c.ID, f.Space.ID) {
		return out, nil
	}
	if out.Chores, err = queryChores(ctx, c, `true`, nil); err != nil {
		return out, err
	}
	out.Rewards = rewards
	if out.Waiting, err = waiting(ctx, c); err != nil {
		return out, err
	}
	out.Requests, err = requests(ctx, c)
	return out, err
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// waiting are the completions a parent has to look at, also old ones and those
// of chores that ended meanwhile.
func waiting(ctx context.Context, c *ops.Call) ([]Card, error) {
	rows, err := c.Tx.Query(ctx, `SELECT x.todo_id::text, x.chore_id::text, x.points, x.round,
			ARRAY(SELECT p.display_name FROM unnest(x.children) u(id) JOIN principals p ON p.id=u.id ORDER BY p.display_name)
		FROM kids_completions x WHERE x.state='pending' ORDER BY x.done_at, x.todo_id`)
	if err != nil {
		return nil, err
	}
	type row struct {
		Task, Chore string
		Points      int
		Round       int
		Who         []string
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
	if err != nil {
		return nil, err
	}
	var out []Card
	for _, r := range list {
		k, err := choreByID(ctx, c, r.Chore)
		if errors.Is(err, errNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		x := card(k, r.Task, Waiting)
		x.Points, x.Round, x.Children = r.Points, r.Round, r.Who
		out = append(out, x)
	}
	return out, nil
}

// Entry is one line of the points.
type Entry struct {
	At    time.Time `json:"at"`
	Delta int       `json:"delta"`
	Kind  string    `json:"kind"` // earn, reversal, spend, adjust
	Label string    `json:"label"`
	By    string    `json:"by"`
}

// History of a child's points, newest first.
type History struct {
	Child   string  `json:"child"`
	Balance int     `json:"balance"`
	Items   []Entry `json:"items"`
}

func (h History) Text() string { return h.Child + i18n.T(" má ") + points(h.Balance) + "." }

type historyIn struct {
	Child string `json:"child,omitempty" desc:"Jméno dítěte; dítě vidí jen své body." max:"100"`
}

func history(ctx context.Context, c *ops.Call, in historyIn) (History, error) {
	ch, err := findChild(ctx, c, in.Child)
	if err != nil {
		return History{}, err
	}
	out := History{Child: ch.Display, Items: []Entry{}}
	if out.Balance, err = balance(ctx, c, ch.ID); err != nil {
		return out, err
	}
	rows, err := c.Tx.Query(ctx, `SELECT e.at, e.delta, e.kind, e.label, coalesce(p.display_name,'Hub') FROM kids_points e
		LEFT JOIN principals p ON p.id=e.by_id WHERE e.child_id=$1 ORDER BY e.id DESC LIMIT 100`, ch.ID)
	if err != nil {
		return out, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Entry])
	for i := range list {
		list[i].At = list[i].At.UTC()
	}
	out.Items = append(out.Items, list...)
	return out, err
}
