package energy

import (
	"context"
	"strings"
	"time"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"
	"familyhub/internal/todo"

	"github.com/jackc/pgx/v5"
)

// A reservation counts while its task is open and not deleted (see busy), so
// only a new term and a reopened task need to be followed. What the task says
// about its runs is read from them every time (info).
func init() { todo.OnChange(todo.Hook{Moved: taskMoved, Open: taskOpen, Info: info}) }

// taskOpen gives the reservation up when another task took the time meanwhile.
// Either way the limits of the house are no longer known to hold.
func taskOpen(ctx context.Context, c *ops.Call, t todo.Todo) error {
	var any bool
	if err := c.Tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM energy_runs WHERE todo_id=$1 AND released='')`, t.ID).Scan(&any); err != nil || !any {
		return err
	}
	if err := lockAppliances(ctx, c); err != nil {
		return err
	}
	taken, err := overlaps(ctx, c, t.ID)
	if err != nil {
		return err
	}
	why := ""
	if taken {
		why = i18n.T("spotřebič mezitím zabrala jiná rezervace")
	}
	_, err = c.Tx.Exec(ctx, `UPDATE energy_runs SET released=$2, cost_czk=NULL, config_version=NULL WHERE todo_id=$1 AND released=''`, t.ID, why)
	return err
}

// info is what the task of a reminder says about its runs, as they are now.
func info(ctx context.Context, c *ops.Call, t todo.Todo) (string, error) {
	rows, err := c.Tx.Query(ctx, `SELECT CASE WHEN `+core.Visible("o")+` THEN o.title ELSE @unseen END,
		r.starts_at, r.ends_at, r.released, r.cost_czk, r.config_version, coalesce((SELECT version FROM energy_config),0)
		FROM energy_runs r JOIN objects o ON o.id=r.appliance_id WHERE r.todo_id=@todo ORDER BY r.seq`,
		core.Args(c, pgx.NamedArgs{"todo": t.ID, "unseen": i18n.T("spotřebič")}))
	if err != nil {
		return "", err
	}
	var parts, names []string
	var released string
	var cost *float64
	var checked *int
	var current int
	clock := func(at time.Time) string { return at.In(c.Location).Format(i18n.T("2. 1. 15:04")) }
	var name string
	var from, to time.Time
	if _, err := pgx.ForEachRow(rows, []any{&name, &from, &to, &released, &cost, &checked, &current}, func() error {
		names = append(names, name)
		parts = append(parts, name+" "+clock(from)+"–"+clock(to))
		return nil
	}); err != nil || len(parts) == 0 {
		return "", err
	}
	if released != "" {
		return i18n.T("Rezervace už neplatí (") + released + "): " + strings.Join(names, ", ") +
			i18n.T(" nemá vyhrazený čas. Nechte si spočítat nový plán."), nil
	}
	out := i18n.T("Rezervované běhy: ")
	if t.Status != todo.Open {
		out = i18n.T("Naplánované běhy (úkol je uzavřený, spotřebič neblokují): ")
	}
	out += strings.Join(parts, ", ") + "."
	switch {
	case checked == nil:
		out += i18n.T(" Plán se od potvrzení měnil: cenu, jistič ani baterii znovu neověřuji.")
	case current != *checked:
		out += i18n.T(" Nastavení energie se od potvrzení změnilo: cenu, jistič ani baterii znovu neověřuji.")
	case cost != nil:
		out += i18n.T(" Odhad ceny při potvrzení: asi ") + czk(*cost) + i18n.T(" Kč.")
	}
	return out + " " + advice, nil
}

// overlaps says whether another open task holds an appliance of this one.
func overlaps(ctx context.Context, c *ops.Call, id string) (taken bool, err error) {
	err = c.Tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM energy_runs mine
		JOIN energy_runs r ON r.appliance_id=mine.appliance_id AND r.todo_id<>mine.todo_id
			AND r.starts_at<mine.ends_at AND r.ends_at>mine.starts_at
		JOIN todos t ON t.object_id=r.todo_id AND t.status='open' JOIN objects o ON o.id=r.todo_id AND o.deleted_at IS NULL
		WHERE mine.todo_id=$1 AND mine.released='' AND r.released='')`, id).Scan(&taken)
	return taken, err
}

// taskMoved shifts all runs of a reminder by as much as its term moved.
func taskMoved(ctx context.Context, c *ops.Call, t todo.Todo, _ bool) (string, error) {
	var first *time.Time
	if err := c.Tx.QueryRow(ctx, `SELECT min(starts_at) FROM energy_runs WHERE todo_id=$1 AND released=''`, t.ID).Scan(&first); err != nil || first == nil {
		return "", err
	}
	if t.DueAt == nil {
		_, err := c.Tx.Exec(ctx, `UPDATE energy_runs SET released=$2 WHERE todo_id=$1 AND released=''`, t.ID, i18n.T("termín nemá čas"))
		return i18n.T("Rezervace spotřebiče se zrušila, protože termín nemá čas. Pro nový čas si nechte spočítat plán."), err
	}
	if t.DueAt.Equal(*first) {
		return "", nil
	}
	if err := lockAppliances(ctx, c); err != nil {
		return "", err
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE energy_runs SET starts_at=starts_at+($2::timestamptz-$3::timestamptz),
		ends_at=ends_at+($2::timestamptz-$3::timestamptz), cost_czk=NULL, config_version=NULL WHERE todo_id=$1 AND released=''`, t.ID, *t.DueAt, *first); err != nil {
		return "", err
	}
	taken, err := overlaps(ctx, c, t.ID)
	if err != nil {
		return "", err
	}
	if taken {
		return "", domain.ErrStateConflict.WithMessage(i18n.T("V novém čase je spotřebič už rezervovaný. Zvolte jiný čas."))
	}
	return "", nil
}
