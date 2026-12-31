// Package pets is the care of the household's animals: who fed, walked and took
// to the vet, what is planned, which terms somebody confirmed and what food is
// left. It never guesses: without a record the answer is "I do not know".
package pets

import (
	"context"
	"fmt"
	"strings"
	"time"

	"familyhub/internal/agenda"
	"familyhub/internal/core"
	"familyhub/internal/czech"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/lists"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/recur"
	"familyhub/internal/todo"

	"github.com/jackc/pgx/v5"
)

const (
	Kind     = "pet"
	KindLog  = "pet_log"
	KindPlan = "pet_plan"

	Feeding = "feeding"
	Walk    = "walk"
	Care    = "care"
	Vet     = "vet"

	Done    = "done"
	Skipped = "skipped"
	Unknown = "unknown"
)

// Types and Parts in the order people read them.
var (
	Types     = []string{Feeding, Walk, Care, Vet}
	TypeNames = map[string]string{Feeding: i18n.T("krmení"), Walk: i18n.T("venčení"), Care: i18n.T("péče"), Vet: i18n.T("veterinář")}
	Parts     = []string{"morning", "noon", "evening"}
	PartNames = map[string]string{"morning": i18n.T("ráno"), "noon": i18n.T("v poledne"), "evening": i18n.T("večer"), "": ""}
	mealNames = map[string]string{"morning": i18n.T("snídaně"), "noon": i18n.T("oběd"), "evening": i18n.T("večeře")}
)

// What names a care the way people ask about it: "večeře", "venčení ráno".
func What(typ, part string) string {
	if typ == Feeding && mealNames[part] != "" {
		return mealNames[part]
	}
	return strings.TrimSpace(TypeNames[typ] + " " + PartNames[part])
}

func init() {
	core.Register(
		core.Kind{Name: Kind, Module: domain.ModPets, Label: i18n.T("Zvíře"), Table: "pets", URL: "/pets/", Tool: "pet_get"},
		core.Kind{Name: KindLog, Module: domain.ModPets, Label: i18n.T("Péče o zvíře"), Table: "pet_logs", URL: "/pets/record/", Tool: "pet_get"},
		core.Kind{Name: KindPlan, Module: domain.ModPets, Label: i18n.T("Plán péče"), Table: "pet_plans", URL: "/pets/record/", Tool: "pet_get"},
	)
	notify.Register(Kind, notify.Source{Text: stockNotice})
	todo.OnChange(todo.Hook{Done: taskDone, Reopened: taskReopened, Skipped: taskSkipped, Open: taskOpen})
	agenda.Register(agenda.Provider{Tool: "pet_list", Items: agendaItems})
}

// Pet is the card of one animal.
type Pet struct {
	core.Object
	Species string `json:"species,omitempty"`
	Note    string `json:"note,omitempty"`
}

const petColumns = core.Columns + `, p.species, p.note`
const petFrom = core.From + ` JOIN pets p ON p.object_id=o.id `

// pets is the only reader of animals.
func queryPets(ctx context.Context, c *ops.Call, where string, args pgx.NamedArgs) ([]Pet, error) {
	rows, err := c.Tx.Query(ctx, `SELECT `+petColumns+petFrom+` WHERE `+core.Visible("o")+` AND (`+where+`) ORDER BY o.title, o.id`, core.Args(c, args))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (p Pet, err error) {
		err = r.Scan(append(p.Dest(), &p.Species, &p.Note)...)
		p.Object.Done(c.ID)
		if c.ID != nil && c.ID.Principal.SharedDevice() {
			p.Note = ""
		}
		return p, err
	})
}

// find resolves what a person calls an animal: its id or name. With one animal
// only, nothing needs to be said.
func find(ctx context.Context, c *ops.Call, ref string) (Pet, error) {
	ref = strings.TrimSpace(ref)
	if core.ValidID(ref) {
		list, err := queryPets(ctx, c, `o.id=@id`, pgx.NamedArgs{"id": ref})
		if err != nil || len(list) == 0 {
			return Pet{}, cmpErr(err, domain.ErrNotFound)
		}
		return list[0], nil
	}
	list, err := queryPets(ctx, c, `o.archived_at IS NULL`, nil)
	if err != nil {
		return Pet{}, err
	}
	if len(list) == 0 {
		return Pet{}, domain.ErrNotFound.WithMessage(i18n.T("Žádné zvíře tu nevidím."))
	}
	var found []Pet
	names := make([]string, len(list))
	want := czech.Normalize(ref)
	for i, p := range list {
		names[i] = p.Title
		if want == "" || czech.Normalize(p.Title) == want {
			found = append(found, p)
		}
	}
	if len(found) == 1 {
		return found[0], nil
	}
	return Pet{}, domain.ErrInvalid.WithMessage(i18n.T("Které zvíře myslíte? Možnosti: ") + strings.Join(names, ", ") + ".")
}

func cmpErr(err, other error) error {
	if err != nil {
		return err
	}
	return other
}

// Log is one thing that was done, or confirmed as left out.
type Log struct {
	ID     string     `json:"id"`
	PetID  string     `json:"pet_id"`
	Type   string     `json:"type"`
	Part   string     `json:"part,omitempty"`
	What   string     `json:"what"`
	Day    recur.Date `json:"day"`
	At     time.Time  `json:"at"`
	State  string     `json:"state"` // done, skipped
	Who    string     `json:"who"`
	Note   string     `json:"note,omitempty"`
	Extra  bool       `json:"extra,omitempty"`
	When   string     `json:"when"`
	TodoID string     `json:"todo_id,omitempty"`

	actorID string
}

const logColumns = `o.id::text, l.pet_id::text, l.type, l.slot, l.on_day::text, l.at, l.state, a.display_name, l.note, l.extra, coalesce(l.todo_id::text,''), l.actor_id::text`
const logFrom = ` FROM pet_logs l JOIN objects o ON o.id=l.object_id JOIN principals a ON a.id=l.actor_id `

// queryLogs is the only reader of records; one taken back is gone from it.
func queryLogs(ctx context.Context, c *ops.Call, where, tail string, args pgx.NamedArgs) ([]Log, error) {
	rows, err := c.Tx.Query(ctx, `SELECT `+logColumns+logFrom+` WHERE `+core.Visible("o")+` AND l.state<>'void' AND (`+where+`) `+tail, core.Args(c, args))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (l Log, err error) {
		var day string
		if err = r.Scan(&l.ID, &l.PetID, &l.Type, &l.Part, &day, &l.At, &l.State, &l.Who, &l.Note, &l.Extra, &l.TodoID, &l.actorID); err != nil {
			return l, err
		}
		if l.Day, err = recur.ParseDate(day); err != nil {
			return l, err
		}
		l.At = l.At.UTC()
		l.What = What(l.Type, l.Part)
		l.When = c.When(l.Day, &l.At)
		// A shared screen shows who and when, not what was written about it.
		if c.ID != nil && c.ID.Principal.SharedDevice() {
			l.Note = ""
		}
		return l, err
	})
}

func logByID(ctx context.Context, c *ops.Call, id string) (Log, error) {
	if !core.ValidID(id) {
		return Log{}, domain.ErrNotFound
	}
	list, err := queryLogs(ctx, c, `o.id=@id`, ``, pgx.NamedArgs{"id": id})
	if err != nil || len(list) == 0 {
		return Log{}, cmpErr(err, domain.ErrNotFound)
	}
	return list[0], nil
}

// PartStatus is how one care of one day stands.
type PartStatus struct {
	Type    string `json:"type"`
	Part    string `json:"part,omitempty"`
	What    string `json:"what"`
	State   string `json:"state"` // done, skipped, unknown
	Who     string `json:"who,omitempty"`
	When    string `json:"when,omitempty"`
	Planned bool   `json:"planned,omitempty"`
	Records []Log  `json:"records"`
}

func (s PartStatus) sentence() string {
	switch s.State {
	case Done:
		return fmt.Sprintf(i18n.T("%s: ano, potvrzeno: %s, %s."), s.What, s.Who, s.When)
	case Skipped:
		return fmt.Sprintf(i18n.T("%s: vynecháno, potvrzeno: %s."), s.What, cmpString(s.Who, i18n.T("někdo z domácnosti")))
	}
	return s.What + i18n.T(": nevím, žádný záznam.")
}

func cmpString(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

type planned struct {
	Type, Part string
	Skipped    bool
	Who        string
}

// plannedFor are the cares the entered plan has for a day, and whether its task
// was skipped, which is a confirmation that it was left out.
func plannedFor(ctx context.Context, c *ops.Call, petID string, day recur.Date) ([]planned, error) {
	rows, err := c.Tx.Query(ctx, `SELECT pl.type, pl.slot, coalesce(bool_or(t.status='skipped'),false),
			coalesce(max(cb.display_name) FILTER (WHERE t.status='skipped'),'')
		FROM pet_plans pl JOIN objects o ON o.id=pl.object_id
		JOIN object_links l ON l.to_id=o.id AND l.relation='about'
		JOIN todos t ON t.object_id=l.from_id AND t.due_date=@day::text::date AND t.status<>'cancelled'
		JOIN objects tto ON tto.id=t.object_id AND tto.space_id=o.space_id AND tto.author_id=o.author_id AND tto.deleted_at IS NULL
		LEFT JOIN principals cb ON cb.id=t.closed_by
		WHERE pl.pet_id=@pet AND `+core.Visible("o")+` GROUP BY pl.type, pl.slot`, core.Args(c, pgx.NamedArgs{"pet": petID, "day": day.String()}))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[planned])
}

// dayStatus says how every planned or recorded care of a day stands.
func dayStatus(ctx context.Context, c *ops.Call, petID string, day recur.Date) ([]PartStatus, error) {
	logs, err := queryLogs(ctx, c, `l.pet_id=@pet AND l.on_day=@day::text::date`, `ORDER BY l.at DESC, o.id`,
		pgx.NamedArgs{"pet": petID, "day": day.String()})
	if err != nil {
		return nil, err
	}
	plans, err := plannedFor(ctx, c, petID, day)
	if err != nil {
		return nil, err
	}
	var out []PartStatus
	for _, typ := range Types {
		for _, part := range append(Parts, "") {
			s := PartStatus{Type: typ, Part: part, What: What(typ, part), State: Unknown, Records: []Log{}}
			for _, p := range plans {
				if p.Type == typ && p.Part == part {
					s.Planned = true
					if p.Skipped {
						s.State, s.Who = Skipped, p.Who
					}
				}
			}
			for _, l := range logs {
				if l.Type != typ || l.Part != part {
					continue
				}
				s.Records = append(s.Records, l)
				// Done beats left out: a later portion was really given.
				if s.State != Done {
					s.State, s.Who, s.When = l.State, l.Who, l.When
				}
			}
			if s.Planned || len(s.Records) > 0 {
				out = append(out, s)
			}
		}
	}
	return out, nil
}

// Status answers "did Rex get dinner today?".
type Status struct {
	Pet   string       `json:"pet"`
	PetID string       `json:"pet_id"`
	Day   recur.Date   `json:"day"`
	Items []PartStatus `json:"items"`
}

func (s Status) Text() string {
	lines := make([]string, len(s.Items))
	for i, it := range s.Items {
		lines[i] = s.Pet + " – " + it.sentence()
	}
	if len(lines) == 0 {
		return s.Pet + i18n.T(": nevím, k tomuto dni není žádný záznam.")
	}
	return strings.Join(lines, "\n")
}

type statusIn struct {
	Pet  string `json:"pet,omitempty" desc:"Jméno nebo ID zvířete; když je jen jedno, vynech." max:"100"`
	Type string `json:"type,omitempty" desc:"feeding (krmení), walk (venčení), care (péče), vet." enum:"feeding,walk,care,vet"`
	Part string `json:"part,omitempty" desc:"morning = ráno/snídaně, noon = poledne/oběd, evening = večer/večeře." enum:"morning,noon,evening"`
	Date string `json:"date,omitempty" desc:"RRRR-MM-DD, bez něj dnešek."`
}

func parseDay(c *ops.Call, s string) (recur.Date, error) {
	if s == "" {
		return recur.DateOf(c.Now, c.Location), nil
	}
	d, err := recur.ParseDate(s)
	if err != nil {
		return d, domain.ErrInvalid.WithMessage(i18n.T("Datum napište jako RRRR-MM-DD."))
	}
	return d, nil
}

func status(ctx context.Context, c *ops.Call, in statusIn) (Status, error) {
	p, err := find(ctx, c, in.Pet)
	if err != nil {
		return Status{}, err
	}
	day, err := parseDay(c, in.Date)
	if err != nil {
		return Status{}, err
	}
	all, err := dayStatus(ctx, c, p.ID, day)
	if err != nil {
		return Status{}, err
	}
	s := Status{Pet: p.Title, PetID: p.ID, Day: day, Items: []PartStatus{}}
	for _, it := range all {
		if (in.Type == "" || it.Type == in.Type) && (in.Part == "" || it.Part == in.Part) {
			s.Items = append(s.Items, it)
		}
	}
	// A question about something that has neither plan nor record still gets an
	// honest answer of its own.
	if len(s.Items) == 0 && (in.Type != "" || in.Part != "") {
		typ := cmpString(in.Type, Feeding)
		s.Items = append(s.Items, PartStatus{Type: typ, Part: in.Part, What: What(typ, in.Part), State: Unknown, Records: []Log{}})
	}
	return s, nil
}

// ListItem is an animal with its day.
type ListItem struct {
	Pet
	Today []PartStatus `json:"today"`
}

// List of the animals.
type List struct {
	Items []ListItem `json:"items"`
}

func (l List) Text() string {
	if len(l.Items) == 0 {
		return i18n.T("Žádné zvíře.")
	}
	var b strings.Builder
	for _, p := range l.Items {
		b.WriteString(p.Title)
		for _, s := range p.Today {
			b.WriteString("; " + s.sentence())
		}
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

type listIn struct {
	Archived bool `json:"archived,omitempty" desc:"Zahrnout i vyřazené."`
}

func list(ctx context.Context, c *ops.Call, in listIn) (List, error) {
	where := `o.archived_at IS NULL`
	if in.Archived {
		where = `true`
	}
	pets, err := queryPets(ctx, c, where, nil)
	if err != nil {
		return List{}, err
	}
	out := List{Items: []ListItem{}}
	for _, p := range pets {
		today, err := dayStatus(ctx, c, p.ID, recur.DateOf(c.Now, c.Location))
		if err != nil {
			return out, err
		}
		if today == nil {
			today = []PartStatus{}
		}
		out.Items = append(out.Items, ListItem{Pet: p, Today: today})
	}
	return out, nil
}

// Term is a date somebody confirmed, such as the next vaccination.
type Term struct {
	Label       string     `json:"label"`
	Date        recur.Date `json:"date"`
	Days        int        `json:"days"` // until then, negative when past
	ConfirmedBy string     `json:"confirmed_by"`
}

// Stock of food or medicine.
type Stock struct {
	Name     string   `json:"name"`
	Quantity float64  `json:"quantity"`
	Unit     string   `json:"unit,omitempty"`
	LowAt    *float64 `json:"low_at,omitempty"`
	Low      bool     `json:"low"`
}

// Amount as people write it.
func (s Stock) Amount() string {
	return strings.TrimSpace(number(s.Quantity) + " " + lists.UnitName(s.Unit, s.Quantity))
}

func number(v float64) string {
	return i18n.Decimal(strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%.2f", v), "0"), "."))
}

// Plan is a repeated care somebody entered.
type Plan struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Type    string `json:"type"`
	Part    string `json:"part,omitempty"`
	Repeats string `json:"repeats,omitempty"`
}

// Card is everything about one animal.
type Card struct {
	Pet
	Today []PartStatus `json:"today"`
	Logs  []Log        `json:"logs"`
	Plans []Plan       `json:"plans"`
	Terms []Term       `json:"terms"`
	Stock []Stock      `json:"stock"`
}

func (k Card) Text() string {
	s := Status{Pet: k.Title, Items: k.Today}.Text()
	for _, t := range k.Terms {
		s += fmt.Sprintf(i18n.T("\n%s: %s (potvrzeno: %s)."), t.Label, t.Date, t.ConfirmedBy)
	}
	for _, st := range k.Stock {
		if st.Low {
			s += i18n.T("\nDochází ") + st.Name + ": " + st.Amount() + "."
		}
	}
	return s
}

func terms(ctx context.Context, c *ops.Call, petID string) ([]Term, error) {
	rows, err := c.Tx.Query(ctx, `SELECT t.label, t.due_on::text, p.display_name FROM pet_terms t JOIN principals p ON p.id=t.confirmed_by
		WHERE t.pet_id=$1 ORDER BY t.due_on, t.label`, petID)
	if err != nil {
		return nil, err
	}
	today := recur.DateOf(c.Now, c.Location)
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (t Term, err error) {
		var day string
		if err = r.Scan(&t.Label, &day, &t.ConfirmedBy); err != nil {
			return t, err
		}
		t.Date, err = recur.ParseDate(day)
		t.Days = int(t.Date.In(time.UTC).Sub(today.In(time.UTC)).Hours() / 24)
		return t, err
	})
}

func stock(ctx context.Context, c *ops.Call, petID string) ([]Stock, error) {
	rows, err := c.Tx.Query(ctx, `SELECT name, quantity::float8, unit, low_at::float8 FROM pet_stock WHERE pet_id=$1 ORDER BY name`, petID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (s Stock, err error) {
		err = r.Scan(&s.Name, &s.Quantity, &s.Unit, &s.LowAt)
		s.Low = s.LowAt != nil && s.Quantity <= *s.LowAt
		return s, err
	})
}

type getIn struct {
	ID string `json:"id" desc:"ID nebo jméno zvířete."`
}

func get(ctx context.Context, c *ops.Call, in getIn) (Card, error) {
	p, err := find(ctx, c, in.ID)
	if err != nil {
		return Card{}, err
	}
	return card(ctx, c, p)
}

func card(ctx context.Context, c *ops.Call, p Pet) (Card, error) {
	k := Card{Pet: p, Logs: []Log{}, Plans: []Plan{}, Terms: []Term{}, Stock: []Stock{}, Today: []PartStatus{}}
	today, err := dayStatus(ctx, c, p.ID, recur.DateOf(c.Now, c.Location))
	if err != nil {
		return k, err
	}
	k.Today = append(k.Today, today...)
	logs, err := queryLogs(ctx, c, `l.pet_id=@pet`, `ORDER BY l.at DESC, o.id LIMIT 30`, pgx.NamedArgs{"pet": p.ID})
	if err != nil {
		return k, err
	}
	k.Logs = append(k.Logs, logs...)
	plans, err := plansOf(ctx, c, p.ID)
	if err != nil {
		return k, err
	}
	k.Plans = append(k.Plans, plans...)
	// Terms and stock belong to the household's people, not to a shared screen.
	if c.ID.Principal.SharedDevice() {
		return k, nil
	}
	t, err := terms(ctx, c, p.ID)
	if err != nil {
		return k, err
	}
	s, err := stock(ctx, c, p.ID)
	k.Terms, k.Stock = append(k.Terms, t...), append(k.Stock, s...)
	return k, err
}

func agendaItems(ctx context.Context, c *ops.Call, p agenda.Period) ([]agenda.Item, error) {
	if c.ID.Principal.SharedDevice() {
		return nil, nil
	}
	today := recur.DateOf(c.Now, c.Location)
	if today.Before(p.From) || !today.Before(p.To) {
		return nil, nil
	}
	list, err := queryPets(ctx, c, `o.archived_at IS NULL`, nil)
	if err != nil {
		return nil, err
	}
	var out []agenda.Item
	for _, pet := range list {
		ts, err := terms(ctx, c, pet.ID)
		if err != nil {
			return nil, err
		}
		for _, t := range ts {
			if t.Days <= 30 {
				out = append(out, agenda.Item{ID: pet.ID, Kind: Kind, Space: pet.Space, Title: t.Label + " – " + pet.Title, Date: t.Date,
					Version: pet.Version, URL: agenda.URLOf(Kind, pet.ID), Section: agenda.Notices})
			}
		}
		ss, err := stock(ctx, c, pet.ID)
		if err != nil {
			return nil, err
		}
		for _, s := range ss {
			if s.Low {
				out = append(out, agenda.Item{ID: pet.ID, Kind: Kind, Space: pet.Space, Title: i18n.T("Dochází ") + s.Name + " – " + pet.Title, Date: today,
					Local: i18n.T("zbývá ") + s.Amount(), Version: pet.Version, URL: agenda.URLOf(Kind, pet.ID), Section: agenda.Notices})
			}
		}
	}
	return out, nil
}
