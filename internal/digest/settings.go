package digest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"familyhub/internal/agenda"
	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/recur"

	"github.com/jackc/pgx/v5"
)

// Channels of delivery.
const (
	Hub   = "hub"   // the inbox of the Hub only
	Phone = "phone" // also the person's confirmed phones
)

// planDays is how far ahead reminders are written; the job moves them on.
const planDays = 7

func init() {
	core.Register(core.Kind{Name: Kind, Module: domain.ModDigest, Label: i18n.T("Ranní přehled"), Table: "digest_settings", URL: "/digest/", Tool: "digest_get"})
	notify.Register(Kind, notify.Source{Text: noticeText})
	notify.RegisterJob(notify.Job{Name: "digest.plan", Next: notify.Every(3 * time.Hour), Run: replan})
}

// Settings of one person.
type Settings struct {
	Enabled  bool     `json:"enabled"`
	Days     []int    `json:"days"` // 1 = Monday … 7 = Sunday
	Time     string   `json:"time"` // HH:MM
	Sections []string `json:"sections"`
	Channel  string   `json:"channel"`
	Weather  string   `json:"weather_alias,omitempty"`

	objectID  string
	principal string
}

func defaults() Settings {
	return Settings{Days: []int{1, 2, 3, 4, 5, 6, 7}, Time: "07:00", Sections: allSections(), Channel: Hub}
}

const columns = `x.object_id::text, x.principal_id::text, x.enabled, x.days, x.at, x.sections, x.channel, x.weather_alias`

func scan(row pgx.Row, s *Settings) error {
	err := row.Scan(&s.objectID, &s.principal, &s.Enabled, &s.Days, &s.Time, &s.Sections, &s.Channel, &s.Weather)
	// A stored choice may name a section that no longer exists.
	s.Sections = slices.DeleteFunc(s.Sections, func(key string) bool { return !slices.Contains(allSections(), key) })
	return err
}

// load reads the settings of the caller, the defaults when never chosen.
func load(ctx context.Context, c *ops.Call) (Settings, error) {
	var s Settings
	err := scan(c.Tx.QueryRow(ctx, `SELECT `+columns+` FROM digest_settings x WHERE x.principal_id=$1`, c.ID.Principal.ID), &s)
	if errors.Is(err, pgx.ErrNoRows) {
		return defaults(), nil
	}
	return s, err
}

// plan makes the reminders of one person exactly those of the chosen days.
// Yesterday and today stay in it, so that a restart does not lose a message
// that is due. changed is when the settings were last saved: today's message is
// made up after an outage only if it was already wanted before its time.
func plan(ctx context.Context, c *ops.Call, s Settings, changed time.Time) error {
	var plans []notify.Plan
	today := recur.DateOf(c.Now, c.Location)
	for n := -1; s.Enabled && n <= planDays; n++ {
		d := today.AddDays(n)
		if !slices.Contains(s.Days, (int(d.Weekday())+6)%7+1) {
			continue
		}
		at, err := recur.LocalTime(d, s.Time, c.Location)
		if err != nil {
			return err
		}
		plans = append(plans, notify.Plan{Recipient: s.principal, Occurrence: d.String(), Key: "0", At: at.UTC(), Exact: true, CatchUp: n == 0 && at.After(changed)})
	}
	return notify.Replace(ctx, c, s.objectID, Kind, plans)
}

// replan moves the reminders on. It is the Hub's own work; who may read what
// is decided when a message is put together.
func replan(ctx context.Context, c *ops.Call) error {
	rows, err := c.Tx.Query(ctx, `SELECT x.object_id::text FROM digest_settings x JOIN objects o ON o.id=x.object_id
		WHERE x.enabled AND o.deleted_at IS NULL ORDER BY x.object_id`)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, id := range ids {
		// The record first, the settings in a statement of its own: what a save
		// that was waited for has written is read.
		o, err := core.LockSystem(ctx, c, id)
		if errors.Is(err, domain.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		var s Settings
		err = scan(c.Tx.QueryRow(ctx, `SELECT `+columns+` FROM digest_settings x WHERE x.object_id=$1 AND x.enabled`, id), &s)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if err := plan(ctx, c, s, o.UpdatedAt); err != nil {
			return err
		}
	}
	return nil
}

// noticeText runs as the recipient at the moment of sending. Only today's is
// still worth saying, so a long outage ends with one message.
func noticeText(ctx context.Context, c *ops.Call, n notify.Notice) (notify.Message, bool, error) {
	s, err := load(ctx, c)
	if err != nil {
		return notify.Message{}, false, err
	}
	today := recur.DateOf(c.Now, c.Location).String()
	// No section left means that all that was chosen no longer exists.
	if !s.Enabled || len(s.Sections) == 0 || s.objectID != n.ObjectID || n.Occurrence > today {
		return notify.Message{}, false, nil
	}
	if n.Occurrence < today {
		return outdated(ctx, c, n)
	}
	d, err := build(ctx, c, request{audience: Me, sections: s.Sections, weather: s.Weather})
	if err != nil {
		return notify.Message{}, false, err
	}
	return notify.Message{Title: i18n.T("Ranní přehled"), Body: d.Text(), URL: agenda.URLOf(Kind, n.ObjectID),
		Public: d.public, HubOnly: s.Channel != Phone}, true, nil
}

// outdated is what stays of an earlier day: one that was never delivered is
// kept in the inbox as missed, without its old content; a delivered one is over.
func outdated(ctx context.Context, c *ops.Call, n notify.Notice) (notify.Message, bool, error) {
	var state string
	if err := c.Tx.QueryRow(ctx, `SELECT state FROM notices WHERE id=$1`, n.ID).Scan(&state); err != nil {
		return notify.Message{}, false, err
	}
	d, err := recur.ParseDate(n.Occurrence)
	if err != nil || (state != "planned" && state != "missed") {
		return notify.Message{}, false, err
	}
	return notify.Message{Title: i18n.T("Ranní přehled"), Body: fmt.Sprintf(i18n.T("Přehled za %s nebyl doručen včas a už neplatí."), d.In(time.UTC).Format(i18n.T("2. 1."))),
		URL: agenda.URLOf(Kind, n.ObjectID), HubOnly: true, Missed: true}, true, nil
}

// SetIn changes the settings; what is left out stays.
type SetIn struct {
	Enabled  *bool    `json:"enabled,omitempty" desc:"Posílat přehled."`
	Days     []int    `json:"days,omitempty" desc:"Dny v týdnu, 1 = pondělí až 7 = neděle." max:"7"`
	Time     string   `json:"time,omitempty" desc:"Čas HH:MM v čase domácnosti." max:"5"`
	Sections []string `json:"sections,omitempty" desc:"Které části posílat." enum:"events,kids,tasks,overdue,service,payments,weather" max:"8"`
	Channel  string   `json:"channel,omitempty" desc:"hub = jen schránka Hubu, phone = i potvrzený telefon." enum:"hub,phone"`
	Weather  *string  `json:"weather_alias,omitempty" desc:"Schválený alias počasí z Home Assistantu, prázdné = bez počasí." max:"100"`
}

// Saved are the settings and how the delivery stands.
type Saved struct {
	// The stored record; empty while the settings were never saved.
	ID         string `json:"id,omitempty"`
	Version    int    `json:"version,omitempty"`
	Visibility string `json:"visibility,omitempty"`
	Settings
	Delivery notify.Planned `json:"delivery"`
}

func (s Saved) Text() string {
	if !s.Enabled {
		return i18n.T("Ranní přehled se neposílá. Zeptat se na něj můžete kdykoli.")
	}
	out := i18n.T("Ranní přehled se posílá v ") + s.Time + "."
	if s.Channel == Phone && s.Delivery.Warning != "" {
		out += " " + s.Delivery.Warning
	}
	return out
}

func saved(ctx context.Context, c *ops.Call, s Settings) (Saved, error) {
	out := Saved{Settings: s, Delivery: notify.Planned{State: "none", Channels: []string{"hub"}}}
	if s.objectID == "" {
		return out, nil
	}
	o, err := core.Load(ctx, c, Kind, s.objectID)
	if err != nil {
		return out, err
	}
	out.ID, out.Version, out.Visibility = o.ID, o.Version, o.Visibility
	out.Delivery, err = notify.Status(ctx, c, s.objectID)
	return out, err
}

func current(ctx context.Context, c *ops.Call) (Saved, error) {
	s, err := load(ctx, c)
	if err != nil {
		return Saved{}, err
	}
	return saved(ctx, c, s)
}

// Set stores the settings of the caller and plans the delivery.
func Set(ctx context.Context, c *ops.Call, in SetIn) (Saved, error) {
	if _, err := c.Tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('digest.' || $1))`, c.ID.Principal.ID); err != nil {
		return Saved{}, err
	}
	s, err := load(ctx, c)
	if err != nil {
		return Saved{}, err
	}
	if in.Enabled != nil {
		s.Enabled = *in.Enabled
	}
	if len(in.Days) > 0 {
		for _, d := range in.Days {
			if d < 1 || d > 7 {
				return Saved{}, domain.ErrInvalid.WithMessage(i18n.T("Dny jsou 1 (pondělí) až 7 (neděle)."))
			}
		}
		s.Days = slices.Compact(slices.Sorted(slices.Values(in.Days)))
	}
	if in.Time != "" {
		t, err := time.Parse("15:04", in.Time)
		if err != nil {
			return Saved{}, domain.ErrInvalid.WithMessage(i18n.T("Čas napište jako HH:MM."))
		}
		s.Time = t.Format("15:04")
	}
	if len(in.Sections) > 0 {
		s.Sections = in.Sections
	}
	if in.Channel != "" {
		s.Channel = in.Channel
	}
	if in.Weather != nil {
		if *in.Weather != "" && *in.Weather != s.Weather {
			if err := approved(ctx, c, *in.Weather); err != nil {
				return Saved{}, err
			}
		}
		s.Weather = *in.Weather
	}
	if s.objectID == "" {
		if s.objectID, s.principal, err = create(ctx, c); err != nil {
			return Saved{}, err
		}
	} else {
		o, err := core.Lock(ctx, c, Kind, s.objectID, 0)
		if err != nil {
			return Saved{}, err
		}
		if err := core.Update(ctx, c, &o, core.Change{}, "settings", nil); err != nil {
			return Saved{}, err
		}
	}
	if _, err := c.Tx.Exec(ctx, `INSERT INTO digest_settings(object_id,principal_id,enabled,days,at,sections,channel,weather_alias)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT (object_id) DO UPDATE SET enabled=excluded.enabled, days=excluded.days,
		at=excluded.at, sections=excluded.sections, channel=excluded.channel, weather_alias=excluded.weather_alias`,
		s.objectID, s.principal, s.Enabled, s.Days, s.Time, s.Sections, s.Channel, s.Weather); err != nil {
		return Saved{}, err
	}
	if err := plan(ctx, c, s, c.Now); err != nil {
		return Saved{}, err
	}
	return saved(ctx, c, s)
}

// create makes the private record the reminders hang on. It is the person's own
// setting, so it does not depend on being allowed to write into the space.
func create(ctx context.Context, c *ops.Call) (objectID, principal string, err error) {
	principal = c.ID.Principal.ID
	for _, a := range c.ID.Access {
		if a.Space.Kind == domain.SpacePrivate && a.Space.Slug == "private:"+c.ID.Principal.Name {
			o, err := core.Insert(ctx, c, core.New{Kind: Kind, Title: i18n.T("Ranní přehled"), By: &core.Owner{SpaceID: a.Space.ID, AuthorID: principal}})
			return o.ID, principal, err
		}
	}
	return "", "", domain.ErrForbidden.WithMessage(i18n.T("Bez vlastního soukromého prostoru přehled nastavit nejde."))
}

// approved: the alias is one Home Assistant offers to this person.
func approved(ctx context.Context, c *ops.Call, alias string) error {
	if c.Home != nil && c.ID.CanUseTool(domain.ToolHomeRead) {
		list, err := c.Home.Aliases(ctx, c.ID)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(list, func(s domain.HomeState) bool { return s.Alias == alias }) {
			return nil
		}
	}
	return domain.ErrInvalid.WithMessage(i18n.T("Takovou schválenou hodnotu z Home Assistantu neznám, nebo k ní nemáte přístup."))
}

type getIn struct {
	Audience string `json:"audience,omitempty" desc:"me = můj přehled (výchozí), family = jen to, co smí slyšet celá rodina (použij, když to bude číst nahlas nebo na společné obrazovce)." enum:"me,family"`
}

type noIn struct{}

// Get answers "what waits for us today" for the caller, without any delivery.
// Asked for, so everything is told; the chosen sections shape the delivery.
func Get(ctx context.Context, c *ops.Call, audience string) (Digest, error) {
	s := defaults()
	var err error
	if c.ID.Principal.SharedDevice() {
		audience = Family
	} else if s, err = load(ctx, c); err != nil {
		return Digest{}, err
	}
	if audience != Family {
		audience = Me
	}
	return build(ctx, c, request{audience: audience, sections: allSections(), weather: s.Weather})
}

// Ops of the module.
func Ops() []ops.Op {
	m := func(name, title, route string, kind ops.Kind, who []domain.Profile, desc string) ops.Meta {
		return ops.Meta{Name: name, Title: title, Route: route, Module: domain.ModDigest, Kind: kind, Profiles: who, Description: desc}
	}
	return []ops.Op{
		ops.Define(m("digest_get", i18n.T("Co nás dnes čeká"), "GET /v1/digest", ops.Read, ops.AllUse,
			i18n.T("Stručný přehled dneška: „co nás dnes čeká“. Události, úkoly, resty, servis, platby, počasí. Když je incomplete, řekni, co selhalo, a netvrď, že tam nic není.")),
			func(ctx context.Context, c *ops.Call, in getIn) (Digest, error) { return Get(ctx, c, in.Audience) }),
		ops.Define(m("digest_settings_get", i18n.T("Nastavení ranního přehledu"), "GET /v1/digest/settings", ops.Read, ops.People,
			i18n.T("Kdy a kam se mi posílá ranní přehled.")),
			func(ctx context.Context, c *ops.Call, _ noIn) (Saved, error) { return current(ctx, c) }),
		ops.Define(m("digest_settings_set", i18n.T("Nastavit ranní přehled"), "PUT /v1/digest/settings", ops.Change, ops.People,
			i18n.T("Zapne, vypne nebo upraví vlastní ranní přehled: dny, čas, části, kanál a počasí.")), Set),
	}
}
