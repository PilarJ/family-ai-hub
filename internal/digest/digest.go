// Package digest tells a person, or the whole family, what waits today. It is
// put together with the rights of who will hear it before anything is counted,
// names every source that failed, and needs no language model.
package digest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"familyhub/internal/agenda"
	"familyhub/internal/assets"
	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/energy"
	"familyhub/internal/home"
	"familyhub/internal/i18n"
	"familyhub/internal/kids"
	"familyhub/internal/ops"
	"familyhub/internal/recur"
	"familyhub/internal/subs"

	"github.com/jackc/pgx/v5"
)

// Kind of the record that holds one person's choice.
const Kind = "digest"

// Audiences.
const (
	Me     = "me"
	Family = "family"
)

// Sections a person may choose.
var Sections = []struct{ Key, Name string }{
	{"events", i18n.T("Události a kdo je má na starost")},
	{"kids", i18n.T("Dětské povinnosti")},
	{"tasks", i18n.T("Úkoly")},
	{"overdue", i18n.T("Resty")},
	{"service", i18n.T("Servis a platnosti")},
	{"payments", i18n.T("Předplatná")},
	{"energy", i18n.T("Energie")},
	{"weather", i18n.T("Počasí")},
}

// serviceDays is how far ahead service and expirations are told.
const serviceDays = 14

func allSections() []string {
	out := make([]string, len(Sections))
	for i, s := range Sections {
		out[i] = s.Key
	}
	return out
}

// Part is one section of the answer.
type Part struct {
	Key   string   `json:"key"`
	Name  string   `json:"name"`
	Items []string `json:"items"`
}

// Digest is what waits.
type Digest struct {
	Audience string     `json:"audience"`
	Date     recur.Date `json:"date"`
	Parts    []Part     `json:"sections"`
	// Incomplete: the sources named in Failed could not be read in full. Their
	// silence does not mean that nothing waits there.
	Incomplete bool     `json:"incomplete"`
	Failed     []string `json:"failed_sources,omitempty"`

	public bool // everything in it may travel to a phone
}

// Text is the digest as it is read or spoken.
func (d Digest) Text() string {
	var b strings.Builder
	for _, p := range d.Parts {
		fmt.Fprintf(&b, "%s: %s.\n", p.Name, strings.Join(p.Items, "; "))
	}
	if b.Len() == 0 {
		if d.Incomplete {
			b.WriteString(i18n.T("Z toho, co šlo načíst, dnes nic nečeká.\n"))
		} else {
			b.WriteString(i18n.T("Dnes nic nečeká.\n"))
		}
	}
	if d.Incomplete {
		b.WriteString(i18n.T("Přehled není úplný, chybí: ") + strings.Join(d.Failed, ", ") + ".\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

var sourceNames = map[string]string{"todo_list": i18n.T("úkoly"), "asset_list": i18n.T("majetek"), "sub_list": i18n.T("předplatná"), "event_list": i18n.T("kalendář"),
	"doc_list": i18n.T("doklady"), "warranty_list": i18n.T("záruky"), "pet_list": i18n.T("zvířata"), "inventory_find": i18n.T("půjčené věci")}

// agendaSources are the parts of the agenda each section is made of.
var agendaSources = map[string][]string{
	"events": {"event_list"}, "tasks": {"todo_list"}, "overdue": {"todo_list"}, "payments": {"sub_list"},
	"service": {"asset_list", "doc_list", "warranty_list", "pet_list", "inventory_find"},
}

// familyOnly is the caller reduced to what the family shares.
func familyOnly(id *domain.Identity) *domain.Identity {
	out := *id
	out.Access, out.Aloud = nil, true
	for _, a := range id.Access {
		if a.Space.Kind == domain.SpaceFamily {
			out.Access = append(out.Access, a)
		}
	}
	return &out
}

// quietOnes are the records among ids that are never said aloud: marked so, or
// an event with the time of a task that is not the family's or is marked so.
func quietOnes(ctx context.Context, c *ops.Call, ids []string) (map[string]bool, error) {
	ids = slices.DeleteFunc(ids, func(s string) bool { return !core.ValidID(s) })
	rows, err := c.Tx.Query(ctx, `SELECT o.id::text FROM objects o LEFT JOIN objects k ON k.id=o.container_id
		LEFT JOIN events e ON e.object_id=o.id
		WHERE o.id=ANY($1::uuid[]) AND (o.quiet OR coalesce(k.quiet,false) OR e.copied_from IS NOT NULL AND NOT EXISTS(
			SELECT 1 FROM objects src JOIN spaces s ON s.id=src.space_id LEFT JOIN objects sk ON sk.id=src.container_id
			WHERE src.id=e.copied_from AND src.deleted_at IS NULL AND s.kind='family' AND NOT src.quiet AND NOT coalesce(sk.quiet,false)))`, ids)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[string])
	out := map[string]bool{}
	for _, id := range list {
		out[id] = true
	}
	return out, err
}

// request says what to put together.
type request struct {
	audience string
	sections []string
	weather  string // approved alias, empty = none
}

// build puts the digest together for the caller of c. For the family audience
// the caller is first reduced to the family's records, so nothing private is
// read, let alone counted.
func build(ctx context.Context, c *ops.Call, r request) (Digest, error) {
	d := Digest{Audience: r.audience, Date: recur.DateOf(c.Now, c.Location), Parts: []Part{}, public: true}
	shared := c.ID.Principal.SharedDevice()
	if shared {
		d.Audience = Family
	}
	family := d.Audience == Family
	if family {
		c = c.As(familyOnly(c.ID))
	}
	familySlug := ""
	for _, a := range c.ID.Access {
		if a.Space.Kind == domain.SpaceFamily {
			familySlug = a.Space.Slug
		}
	}
	wants := func(key string) bool { return slices.Contains(r.sections, key) }
	fail := func(name string) {
		if !slices.Contains(d.Failed, name) {
			d.Failed, d.Incomplete = append(d.Failed, name), true
		}
	}

	period := agenda.NewPeriod(c, d.Date, 1)
	period.Everyone = family
	period.Only = []string{}
	for _, key := range r.sections {
		period.Only = append(period.Only, agendaSources[key]...)
	}
	day, failed, err := agenda.Collect(ctx, c, period)
	if err != nil {
		return d, err
	}
	for _, tool := range failed {
		name := sourceNames[tool]
		if name == "" {
			name = tool
		}
		fail(name)
	}

	var due assets.Due
	if wants("service") && c.May(ctx, "asset_due") {
		err := c.Nested(ctx, func(c *ops.Call) (err error) {
			due, err = assets.Upcoming(ctx, c, assets.DueIn{Days: serviceDays})
			return err
		})
		if err != nil {
			if ctx.Err() != nil {
				return d, err
			}
			fail(i18n.T("servis a platnosti"))
			due = assets.Due{}
		}
	}

	var board kids.Board
	if wants("kids") && c.May(ctx, "kids_board") {
		err := c.Nested(ctx, func(c *ops.Call) (err error) {
			board, err = kids.Today(ctx, c)
			return err
		})
		if err != nil {
			if ctx.Err() != nil {
				return d, err
			}
			fail(i18n.T("dětské povinnosti"))
			board = kids.Board{}
		}
	}

	var ids []string
	for _, ch := range board.Children {
		for _, k := range ch.Chores {
			ids = append(ids, k.TaskID, k.ChoreID)
		}
	}
	for _, k := range board.Waiting {
		ids = append(ids, k.TaskID, k.ChoreID)
	}
	for _, list := range [][]agenda.Item{day.Mine, day.Unassigned, day.Overdue, day.Others, day.Events, day.Notices} {
		for _, i := range list {
			ids = append(ids, i.ID)
		}
	}
	for _, p := range due.Services {
		ids = append(ids, p.AssetID, p.ID)
	}
	for _, e := range due.Expiries {
		ids = append(ids, e.AssetID)
	}
	quiet, err := quietOnes(ctx, c, ids)
	if err != nil {
		return d, err
	}
	// told says whether a record is in this digest at all, and notes whether
	// the digest may still leave the Hub: only the family's, never a quiet one.
	told := func(space string, silent bool, ids ...string) bool {
		for _, id := range ids {
			silent = silent || quiet[id]
		}
		if silent && family {
			return false
		}
		if silent || space != familySlug {
			d.public = false
		}
		return true
	}
	add := func(key string, items []string) {
		if !wants(key) || len(items) == 0 {
			return
		}
		for _, s := range Sections {
			if s.Key == key {
				d.Parts = append(d.Parts, Part{Key: key, Name: s.Name, Items: items})
			}
		}
	}
	// Chores are of the family space. Their tasks are not told a second time.
	chores := map[string]bool{}
	var duties []string
	duty := func(who string, k kids.Card) {
		if chores[k.TaskID] || k.State == kids.Finished || !told(familySlug, false, k.TaskID, k.ChoreID) {
			return
		}
		chores[k.TaskID] = true
		line := who + ": " + k.Title
		if k.State == kids.Waiting {
			line += i18n.T(" – čeká na schválení")
		}
		duties = append(duties, line)
	}
	for _, ch := range board.Children {
		for _, k := range ch.Chores {
			duty(ch.Display, k)
		}
	}
	// The parents' queue, with older ones they have not seen, is for a parent
	// alone: never in what the family hears, and a phone gets none of its words.
	if !family {
		for _, k := range board.Waiting {
			duty(strings.Join(k.Children, ", "), k)
			d.public = false
		}
	}
	lines := func(key string, items []agenda.Item) (out []string) {
		if !wants(key) {
			return nil
		}
		for _, i := range items {
			if chores[i.ID] || !told(i.Space, false, i.ID) {
				continue
			}
			line := i.Title
			if i.At != nil {
				line = i.At.In(c.Location).Format("15:04") + " " + line
			}
			if len(i.People) > 0 {
				line += " (" + strings.Join(i.People, ", ") + ")"
			}
			// Of an event: where it is and who picks up.
			if i.Section == agenda.Events && i.Note != "" {
				line += " – " + i.Note
			}
			out = append(out, line)
		}
		return out
	}
	add("events", lines("events", day.Events))
	add("kids", duties)
	add("tasks", lines("tasks", slices.Concat(day.Mine, day.Unassigned, day.Others)))
	add("overdue", lines("overdue", day.Overdue))

	var payments, other []agenda.Item
	for _, i := range day.Notices {
		switch i.Kind {
		case subs.Kind:
			payments = append(payments, i)
		case assets.KindPlan, "expiry": // told by the section of service
		default:
			other = append(other, i)
		}
	}
	if wants("service") {
		var service []string
		for _, p := range due.Services {
			if told(p.Space, p.Quiet, p.AssetID, p.ID) {
				service = append(service, p.Asset+" – "+p.Work+": "+p.Info)
			}
		}
		for _, e := range due.Expiries {
			if told(e.Space, false, e.AssetID) {
				service = append(service, fmt.Sprintf(i18n.T("%s – %s do %s"), e.Asset, e.Name(), e.ValidTo.In(time.UTC).Format(i18n.T("2. 1. 2006"))))
			}
		}
		add("service", append(service, lines("service", other)...))
	}
	add("payments", lines("payments", payments))

	// The house, only with the rights to read it: a person by the overview and
	// home_read, a shared device by the start times it may ask for anyway. A
	// person asking for the whole family has it only in their own digest.
	if wants("energy") && (!family || shared) {
		var line string
		var aliases []string
		var partial bool
		err := c.Nested(ctx, func(c *ops.Call) (err error) {
			switch {
			case shared && c.May(ctx, "energy_recommendation") && c.May(ctx, "energy_appliance_list"):
				line, partial, err = energy.SharedOutlook(ctx, c)
			case !shared && c.May(ctx, "energy_status") && c.ID.CanUseTool(domain.ToolHomeRead):
				line, aliases, partial, err = energy.Outlook(ctx, c)
			}
			return err
		})
		switch {
		case err != nil && ctx.Err() != nil:
			return d, err
		case err != nil:
			fail(i18n.T("energie"))
		default:
			if line != "" {
				add("energy", []string{strings.TrimSuffix(strings.TrimPrefix(line, i18n.T("Energie: ")), ".")})
				d.public = d.public && sayable(ctx, c, aliases...)
			}
			if partial {
				fail(i18n.T("energie"))
			}
		}
	}
	if wants("weather") && r.weather != "" && !family && c.ID.CanUseTool(domain.ToolHomeRead) {
		line, err := weather(ctx, c, r.weather)
		if err != nil {
			fail(i18n.T("počasí"))
		} else {
			add("weather", []string{line})
			d.public = d.public && sayable(ctx, c, r.weather)
		}
	}
	return d, nil
}

// sayable tells whether the shared microphone may read these values too. Only
// then may they leave for a phone: the message travels through a Home Assistant
// other people use.
func sayable(ctx context.Context, c *ops.Call, aliases ...string) bool {
	if len(aliases) == 0 {
		return true
	}
	if c.Home == nil {
		return false
	}
	list, err := c.Home.Aliases(ctx, &domain.Identity{Principal: domain.Principal{Profile: domain.ProfileVoice},
		Access: []domain.Access{{Space: domain.Space{Kind: domain.SpaceFamily}, Role: domain.RoleVoice}}})
	if err != nil {
		return false
	}
	return !slices.ContainsFunc(aliases, func(alias string) bool {
		return !slices.ContainsFunc(list, func(s domain.HomeState) bool { return s.Alias == alias })
	})
}

func weather(ctx context.Context, c *ops.Call, alias string) (string, error) {
	if c.Home == nil {
		return "", errors.New("no home assistant")
	}
	// Uncached: nothing is stored and no second connection is taken.
	s, err := c.Home.Read(home.Uncached(ctx, c.Tx), c.ID, alias)
	if err != nil {
		return "", err
	}
	if s.Stale {
		return "", errors.New("stale value")
	}
	return strings.TrimSpace(s.Label + " " + s.Value + " " + s.Unit), nil
}
