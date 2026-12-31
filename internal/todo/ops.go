package todo

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"familyhub/internal/agenda"
	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/recur"

	"github.com/jackc/pgx/v5"
)

func init() {
	notify.Register(Kind, notify.Source{Text: noticeText, Act: noticeAct,
		ActTools: map[string]string{"done": "todo_complete", "snooze15": "todo_snooze"},
		Lock:     func(ctx context.Context, c *ops.Call, id string) error { _, err := lock(ctx, c, id, 0); return err }})
	agenda.Register(agenda.Provider{Tool: "todo_list", Items: agendaItems})
}

// Saved is the answer of a change: the task and how its reminding stands.
type Saved struct {
	Todo
	Reminder notify.Planned `json:"reminder"`
}

func (s Saved) Text() string {
	out := s.Todo.Text()
	if s.Reminder.At != nil {
		out += i18n.T(" Upozornění je naplánované.")
	}
	if s.Reminder.Warning != "" {
		out += " " + s.Reminder.Warning
	}
	return out
}

// List is a page of tasks.
type List struct {
	Items []Todo `json:"items"`
	More  bool   `json:"more"` // there are others, narrow the question
}

func (l List) Text() string {
	if len(l.Items) == 0 {
		return i18n.T("Žádné úkoly.")
	}
	var b strings.Builder
	for _, t := range l.Items {
		fmt.Fprintf(&b, "%s: %s", t.Due, t.Title)
		if len(t.People) > 0 {
			b.WriteString(" [" + strings.Join(t.shown(), ", ") + "]")
		}
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// ListIn narrows the list.
type ListIn struct {
	View     string `json:"view,omitempty" desc:"open = otevřené (výchozí; z opakování zmeškané, dnešní a nejbližší další, všechny dá series), today = dnešní, week = příštích 7 dní, overdue = po termínu, done = hotové, all = vše." enum:"open,today,week,overdue,done,all"`
	Space    string `json:"space,omitempty" desc:"Jen tento prostor (slug z whoami)."`
	Assignee string `json:"assignee,omitempty" desc:"Jen úkoly tohoto člověka, me = moje."`
	About    string `json:"about,omitempty" desc:"Jen úkoly k záznamu s tímto ID."`
	Series   string `json:"series,omitempty" desc:"Jen výskyty opakování s tímto ID (series_id úkolu)."`
	Query    string `json:"query,omitempty" desc:"Slova v názvu nebo popisu." max:"200"`
	Limit    int    `json:"limit,omitempty" desc:"Kolik nejvýš, výchozí 50." min:"1" max:"200"`
}

// Find lists the tasks the caller can see.
func Find(ctx context.Context, c *ops.Call, in ListIn) (List, error) {
	today := recur.DateOf(c.Now, c.Location)
	args := pgx.NamedArgs{"now": c.Now, "home": c.Location.String(), "today": today.String(), "week": today.AddDays(7).String()}
	where, order := []string{}, `ORDER BY `+day+` NULLS LAST, t.due_at NULLS FIRST, o.created_at`
	switch in.View {
	case "", "open":
		where = append(where, `t.status='open'`)
	case "today":
		where = append(where, `t.status='open' AND `+day+`=@today::text::date`)
	case "week":
		where = append(where, `t.status='open' AND `+day+`>=@today::text::date AND `+day+`<@week::text::date`)
	case "overdue":
		where = append(where, overdue)
	case "done":
		where, order = append(where, `t.status='done'`), `ORDER BY t.closed_at DESC`
	case "all":
		order = `ORDER BY o.created_at DESC`
	}
	if in.Space != "" {
		// Narrowing a list is reading: no right to write is needed.
		a, err := c.ID.ResolveSpace(in.Space)
		if err != nil {
			return List{}, domain.ErrNotFound.WithMessage(i18n.T("Takový prostor neexistuje nebo k němu nemáte přístup."))
		}
		where, args["space"] = append(where, `o.space_id=@space`), a.Space.ID
	}
	switch in.Assignee {
	case "":
	case "me", "ja", "já":
		where, args["who"] = append(where, mine), c.ID.Principal.ID
	default:
		where = append(where, `EXISTS(SELECT 1 FROM todo_people tp JOIN principals p ON p.id=tp.principal_id WHERE tp.todo_id=o.id AND p.name=@name)`)
		args["name"] = strings.ToLower(in.Assignee)
	}
	if in.About != "" {
		if !core.ValidID(in.About) {
			return List{}, domain.ErrNotFound
		}
		// The rule of a kind cannot be part of the query; the one target is asked
		// first, so that nothing is counted for a record kept from the caller.
		if _, err := core.Load(ctx, c, "", in.About); errors.Is(err, domain.ErrNotFound) {
			where = append(where, "false")
		} else if err != nil {
			return List{}, err
		}
		where, args["about"] = append(where, `EXISTS(SELECT 1 FROM object_links l JOIN objects lo ON lo.id=l.to_id
			WHERE l.from_id=o.id AND l.to_id=@about AND l.relation='about' AND lo.kind=ANY(@kinds) AND `+core.Visible("lo")+`)`), in.About
		args["kinds"] = core.Readable(ctx, c)
	}
	if in.Series != "" {
		if !core.ValidID(in.Series) {
			return List{}, domain.ErrNotFound
		}
		where, args["series"] = append(where, `t.series_id=@series`), in.Series
	}
	if q := strings.TrimSpace(in.Query); q != "" {
		where, args["q"] = append(where, `position(lower(@q) in lower(o.title||' '||t.note))>0`), q
	}
	if (in.View == "" || in.View == "open") && in.Series == "" {
		// Occurrences are prepared far ahead. Of the later ones only the next
		// is worth a row, chosen among those this very list may show.
		// One without a term is later than none, so it is always shown.
		where = append(where, `(t.series_id IS NULL OR `+day+` IS NULL OR `+day+`<=@today::text::date OR o.id IN (SELECT DISTINCT ON (t.series_id) o.id`+todoFrom+`
			WHERE `+core.Visible("o")+` AND t.series_id IS NOT NULL AND `+day+`>@today::text::date AND `+strings.Join(where, " AND ")+`
			ORDER BY t.series_id, `+day+`, t.due_at, o.id))`)
	}
	if len(where) == 0 {
		where = append(where, "true")
	}
	limit := in.Limit
	if limit == 0 {
		limit = 50
	}
	args["limit"] = limit + 1
	items, err := query(ctx, c, strings.Join(where, " AND "), order+` LIMIT @limit`, args)
	if err != nil {
		return List{}, err
	}
	if len(items) > limit {
		return List{Items: items[:limit], More: true}, nil
	}
	return List{Items: items}, nil
}

const (
	// day of the household; a task may keep its time in another zone.
	day     = `coalesce((t.due_at AT TIME ZONE @home)::date, t.due_date)`
	overdue = `t.status='open' AND (t.due_at<@now OR (t.due_at IS NULL AND t.due_date<@today::text::date))`
	// mine: named in it and not done with my part, or my own private task.
	mine = `(EXISTS(SELECT 1 FROM todo_people tp WHERE tp.todo_id=o.id AND tp.principal_id=@who AND (tp.done_at IS NULL OR NOT t.everyone))
		OR (sp.kind='private' AND o.author_id=@who AND NOT EXISTS(SELECT 1 FROM todo_people tp WHERE tp.todo_id=o.id)))`
)

func agendaItems(ctx context.Context, c *ops.Call, p agenda.Period) ([]agenda.Item, error) {
	today := recur.DateOf(c.Now, c.Location)
	// Old debts belong to the agenda of today, not to a view of another week.
	current := !today.Before(p.From) && today.Before(p.To)
	list, err := query(ctx, c, `t.status='open' AND ((`+day+`>=@from::text::date AND `+day+`<@to::text::date)
		OR (@current AND (`+overdue+`)))`, `ORDER BY `+day+`, t.due_at NULLS FIRST`,
		pgx.NamedArgs{"home": c.Location.String(), "from": p.From.String(), "to": p.To.String(), "current": current, "now": c.Now, "today": today.String()})
	if err != nil {
		return nil, err
	}
	out := make([]agenda.Item, 0, len(list))
	for _, t := range list {
		section := agenda.Others
		switch {
		case t.mine(c.ID.Principal.ID):
			section = agenda.Mine
		case len(t.People) == 0:
			section = agenda.Unassigned
		}
		if t.Overdue && (section != agenda.Others || p.Everyone) {
			section = agenda.Overdue
		}
		date := *t.DueDate
		if t.DueAt != nil {
			date = recur.DateOf(*t.DueAt, c.Location)
		}
		out = append(out, agenda.Item{ID: t.ID, Kind: Kind, Space: t.Space, Title: t.Title, Date: date, At: t.DueAt, Local: t.Due,
			People: t.shown(), Version: t.Version, URL: agenda.URLOf(Kind, t.ID), Section: section})
	}
	return out, nil
}

// noticeText runs as the recipient, so a right taken away silences the reminder.
func noticeText(ctx context.Context, c *ops.Call, n notify.Notice) (notify.Message, bool, error) {
	t, err := Get(ctx, c, n.ObjectID)
	if domain.AsError(err).Code == domain.ErrNotFound.Code && err != nil {
		return notify.Message{}, false, nil
	}
	if err != nil {
		return notify.Message{}, false, err
	}
	if t.Status != Open {
		return notify.Message{}, false, nil
	}
	for _, h := range hooks {
		if h.Stale == nil {
			continue
		}
		if gone, err := h.Stale(ctx, c, t); err != nil || gone {
			return notify.Message{}, false, err
		}
	}
	for _, p := range t.People {
		if p.id == n.Recipient && p.DoneAt != nil {
			return notify.Message{}, false, nil
		}
	}
	return notify.Message{Title: t.Title, Body: i18n.T("Termín: ") + t.Due, URL: agenda.URLOf(Kind, t.ID),
		Public:  t.SpaceKind == domain.SpaceFamily && !t.Quiet,
		Actions: []notify.Action{{Name: "done", Label: i18n.T("Hotovo")}, {Name: "snooze15", Label: i18n.T("Odložit 15 minut")}}}, true, nil
}

func noticeAct(ctx context.Context, c *ops.Call, n notify.Notice, action string) error {
	var err error
	switch action {
	case "done":
		_, err = Complete(ctx, c, CompleteIn{ID: n.ObjectID, Version: n.Version})
	case "snooze15":
		_, err = Snooze(ctx, c, SnoozeIn{ID: n.ObjectID, Version: n.Version, Minutes: 15})
	default:
		err = domain.ErrInvalid.WithMessage(i18n.T("Neznámá akce upozornění."))
	}
	return err
}

func one(c *ops.Call, rows pgx.Rows) (Todo, error) {
	return pgx.CollectExactlyOneRow(rows, func(r pgx.CollectableRow) (Todo, error) { return scan(c, r) })
}

// saved adds the state of the reminding to the result of a change.
func saved[In any](fn func(context.Context, *ops.Call, In) (Todo, error)) func(context.Context, *ops.Call, In) (Saved, error) {
	return func(ctx context.Context, c *ops.Call, in In) (Saved, error) {
		t, err := fn(ctx, c, in)
		if err != nil {
			return Saved{}, err
		}
		r, err := notify.Status(ctx, c, t.ID)
		return Saved{Todo: t, Reminder: r}, err
	}
}

type idIn struct {
	ID string `json:"id" desc:"ID úkolu."`
}

// Ops of the module.
func Ops() []ops.Op {
	m := func(name, title, route string, kind ops.Kind, who []domain.Profile, desc string) ops.Meta {
		return ops.Meta{Name: name, Title: title, Route: route, Module: domain.ModTodo, Kind: kind, Profiles: who, Description: desc}
	}
	return []ops.Op{
		ops.Define(m("todo_create", i18n.T("Přidat úkol"), "POST /v1/todos", ops.Create, ops.AllUse,
			i18n.T("Úkol nebo připomínka pro člověka: „přidej mi to na 22:00“, „připomeň mi“, „každé druhé úterý vynést popelnice“. Přesný čas znamená i upozornění v tu dobu. Bez space je soukromý. NEPOUŽÍVEJ pro dohodu k zapamatování (memory_save), hotový servis či opravu (service_log_create), schůzku se začátkem a koncem (event_create) ani práci pro AI agenta (task_create). Odpověď říká, kdo úkol vidí a jak je upozornění naplánované; obojí uživateli potvrď.")), saved(Create)),
		ops.Define(m("todo_get", i18n.T("Detail úkolu"), "GET /v1/todos/{id}", ops.Read, ops.AllUse,
			i18n.T("Jeden úkol člověka podle ID, s verzí pro změnu.")),
			saved(func(ctx context.Context, c *ops.Call, in idIn) (Todo, error) { return Get(ctx, c, in.ID) })),
		ops.Define(m("todo_list", i18n.T("Seznam úkolů"), "GET /v1/todos", ops.Read, ops.AllUse,
			i18n.T("Úkoly lidí podle pohledu, prostoru, člověka nebo slov. Na „co mě dnes čeká“ použij agenda_get, na práci agentů task_list.")), Find),
		ops.Define(m("todo_update", i18n.T("Upravit úkol"), "PATCH /v1/todos/{id}", ops.Change, ops.People,
			i18n.T("Změna názvu, termínu, řešitelů či opakování. U série zvol scope. Jen odložit upozornění umí todo_snooze.")), saved(Update)),
		ops.Define(m("todo_complete", i18n.T("Splnit úkol"), "POST /v1/todos/{id}/complete", ops.Change, ops.AllUse,
			i18n.T("Označí úkol jako hotový. Když ho mezitím splnil někdo jiný, vrátí jeho splnění a nic nezdvojí.")), saved(Complete)),
		ops.Define(m("todo_snooze", i18n.T("Odložit upozornění"), "POST /v1/todos/{id}/snooze", ops.Change, ops.People,
			i18n.T("Odloží jen moje upozornění, termín úkolu zůstane. Na přesun termínu je todo_update.")), saved(Snooze)),
		ops.Define(m("todo_skip", i18n.T("Přeskočit"), "POST /v1/todos/{id}/skip", ops.Change, ops.People,
			i18n.T("Tentokrát se to dělat nebude. Série pokračuje, nic se nezapíše jako vykonané.")), saved(Skip)),
		ops.Define(ops.Removing(m("todo_reopen", i18n.T("Znovu otevřít"), "POST /v1/todos/{id}/reopen", ops.Change, ops.People,
			i18n.T("Vrátí hotový, přeskočený nebo zrušený úkol mezi otevřené. Historie zůstane."))), saved(Reopen)),
		ops.Define(m("todo_cancel", i18n.T("Zrušit úkol"), "POST /v1/todos/{id}/cancel", ops.Change, ops.People,
			i18n.T("Úkol už není potřeba. U série scope this vynechá jen tento výskyt, future a all sérii ukončí.")), saved(Cancel)),
	}
}
