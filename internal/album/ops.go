package album

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/recur"

	"github.com/jackc/pgx/v5"
)

// noticeKind is the source of anniversary reminders.
const noticeKind = "anniversary"

func init() {
	notify.Register(noticeKind, notify.Source{Text: noticeText, Periods: true})
	notify.RegisterJob(notify.Job{Name: "album.anniversaries", Next: notify.Every(12 * time.Hour), Run: replan})
}

// plan writes the reminder of the next anniversary for everyone who asked.
func plan(ctx context.Context, c *ops.Call, momentID string, when When, leapDay string) error {
	rows, err := c.Tx.Query(ctx, `SELECT principal_id::text FROM album_reminders WHERE moment_id=$1`, momentID)
	if err != nil {
		return err
	}
	who, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	today := recur.DateOf(c.Now, c.Location)
	var next recur.Date
	ok := false
	// The first anniversary may be years ahead of a moment entered in advance.
	for year := max(today.Year, when.Year+1); year <= max(today.Year, when.Year+1)+1 && !ok; year++ {
		if next, ok = anniversary(when, leapDay, year); ok && next.Before(today) {
			ok = false
		}
	}
	var at time.Time
	if ok {
		var err error
		if at, err = recur.LocalTime(next, "09:00", c.Location); err != nil {
			return err
		}
	}
	var plans []notify.Plan
	for _, p := range who {
		if ok {
			// The year is the occurrence: the next one does not rewrite a due reminder.
			plans = append(plans, notify.Plan{Recipient: p, Occurrence: strconv.Itoa(next.Year), Key: "day", At: at})
		}
	}
	return notify.Replace(ctx, c, momentID, noticeKind, plans)
}

// replan is the daily work: it moves reminders on to the following year.
func replan(ctx context.Context, c *ops.Call) error {
	// Moving on while off would cancel what waits to be told after.
	if !c.ModuleOn(ctx, domain.ModAlbum) {
		return nil
	}
	rows, err := c.Tx.Query(ctx, `SELECT o.id::text, m.year, m.month, m.day, m.leap_day FROM objects o JOIN moments m ON m.object_id=o.id
		WHERE o.deleted_at IS NULL AND EXISTS(SELECT 1 FROM album_reminders r WHERE r.moment_id=o.id) FOR UPDATE OF o`)
	if err != nil {
		return err
	}
	type row struct {
		id, leap string
		when     When
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (x row, err error) {
		err = r.Scan(&x.id, &x.when.Year, &x.when.Month, &x.when.Day, &x.leap)
		return x, err
	})
	if err != nil {
		return err
	}
	for _, x := range list {
		if err := plan(ctx, c, x.id, x.when, x.leap); err != nil {
			return err
		}
	}
	return nil
}

// noticeText runs as the recipient, so a sharing taken back silences it.
func noticeText(ctx context.Context, c *ops.Call, n notify.Notice) (notify.Message, bool, error) {
	list, err := moments(ctx, c, `o.id=@id`, ``, pgx.NamedArgs{"id": n.ObjectID})
	if err != nil || len(list) == 0 || !list[0].Reminding {
		return notify.Message{}, false, err
	}
	m := list[0]
	// The day may have been corrected since.
	if d, ok := anniversary(m.when, m.leap, n.At.In(c.Location).Year()); !ok || d != recur.DateOf(n.At, c.Location) {
		return notify.Message{}, false, nil
	}
	years := n.At.In(c.Location).Year() - m.when.Year
	return notify.Message{Title: m.Title, Body: fmt.Sprintf(i18n.T("Výročí: %s (%s)."), ago(years), m.DateText),
		URL: core.KindOf(KindMoment).URL + m.ID, Public: m.SpaceKind == domain.SpaceFamily && !m.Quiet}, true, nil
}

func ago(years int) string {
	if years == 1 {
		return i18n.T("před rokem")
	}
	return fmt.Sprintf(i18n.T("před %d lety"), years)
}

// ListIn narrows the time line.
type ListIn struct {
	Year   int    `json:"year,omitempty" desc:"Jen tento rok." min:"1800" max:"2200"`
	Person string `json:"person,omitempty" desc:"Jen s tímto člověkem." max:"100"`
	Tag    string `json:"tag,omitempty" desc:"Jen s tímto štítkem." max:"100"`
	Place  string `json:"place,omitempty" desc:"Část názvu místa." max:"200"`
	Query  string `json:"query,omitempty" desc:"Slova v popisku nebo vyprávění." max:"200"`
	Space  string `json:"space,omitempty" desc:"Jen tento prostor."`
	Limit  int    `json:"limit,omitempty" desc:"Kolik nejvýš, výchozí 50." min:"1" max:"200"`
	Offset int    `json:"offset,omitempty" desc:"Kolik přeskočit." min:"0" max:"100000"`
}

// List is a part of the time line, newest first.
type List struct {
	Items []Moment `json:"items"`
	More  bool     `json:"more"`
}

func (l List) Text() string {
	if len(l.Items) == 0 {
		return i18n.T("Žádné vzpomínky.")
	}
	var b strings.Builder
	for _, m := range l.Items {
		fmt.Fprintf(&b, "%s: %s\n", m.DateText, m.Title)
	}
	return strings.TrimRight(b.String(), "\n")
}

// Find lists moments on the time line.
func Find(ctx context.Context, c *ops.Call, in ListIn) (List, error) {
	where, args := []string{"true"}, pgx.NamedArgs{}
	add := func(cond, name string, v any) { where, args[name] = append(where, cond), v }
	if in.Year != 0 {
		add(`m.year=@year`, "year", in.Year)
	}
	if in.Person != "" {
		add(`EXISTS(SELECT 1 FROM unnest(m.people) x WHERE lower(x)=lower(@person))`, "person", in.Person)
	}
	if in.Tag != "" {
		add(`EXISTS(SELECT 1 FROM unnest(m.tags) x WHERE lower(x)=lower(@tag))`, "tag", in.Tag)
	}
	if in.Place != "" {
		add(`position(lower(@place) in lower(m.place))>0`, "place", in.Place)
	}
	if q := strings.TrimSpace(in.Query); q != "" {
		add(`position(lower(@q) in lower(o.title||' '||m.note))>0`, "q", q)
	}
	if in.Space != "" {
		a, err := c.ID.ResolveSpace(in.Space)
		if err != nil || a.Space.Kind == domain.SpaceWork {
			return List{}, domain.ErrNotFound.WithMessage(i18n.T("Takový prostor neexistuje nebo k němu nemáte přístup."))
		}
		add(`o.space_id=@space`, "space", a.Space.ID)
	}
	limit := in.Limit
	if limit == 0 {
		limit = 50
	}
	args["limit"], args["offset"] = limit+1, in.Offset
	items, err := moments(ctx, c, strings.Join(where, " AND "), newestFirst+` LIMIT @limit OFFSET @offset`, args)
	if err != nil {
		return List{}, err
	}
	if len(items) > limit {
		return List{Items: items[:limit], More: true}, nil
	}
	return List{Items: items}, nil
}

// OnThisDayIn chooses the day looked back from.
type OnThisDayIn struct {
	Date string `json:"date,omitempty" desc:"Den RRRR-MM-DD, výchozí dnes." max:"10"`
}

// Past is a moment with how long ago it was.
type Past struct {
	Moment
	YearsAgo int `json:"years_ago"`
}

// Day is „this day in the past“.
type Day struct {
	Date  recur.Date `json:"date"`
	Items []Past     `json:"items"`
	More  bool       `json:"more,omitempty"` // there are older ones than these
}

// maxOnDay bounds one answer.
const maxOnDay = 500

func (d Day) Text() string {
	if len(d.Items) == 0 {
		return i18n.T("Na tento den žádnou vzpomínku nemáme.")
	}
	var b strings.Builder
	for _, p := range d.Items {
		fmt.Fprintf(&b, "%s: %s\n", ago(p.YearsAgo), p.Title)
	}
	if d.More {
		b.WriteString(i18n.T("A další, starší."))
	}
	return strings.TrimRight(b.String(), "\n")
}

// OnThisDay lists what happened on the day of the year in earlier years.
func OnThisDay(ctx context.Context, c *ops.Call, in OnThisDayIn) (Day, error) {
	d := Day{Date: recur.DateOf(c.Now, c.Location), Items: []Past{}}
	if in.Date != "" {
		var err error
		if d.Date, err = recur.ParseDate(in.Date); err != nil {
			return d, domain.ErrInvalid.WithMessage(i18n.T("Datum napište jako RRRR-MM-DD."))
		}
	}
	// In a year without 29 February, its memories have their day on one of the
	// neighbours. All of this is decided before the limit, so that memories of
	// other days cannot take the places.
	moved := ""
	if _, err := recur.ParseDate(fmt.Sprintf("%04d-02-29", d.Date.Year)); err != nil {
		switch {
		case d.Date.Month == 2 && d.Date.Day == 28:
			moved = "feb28"
		case d.Date.Month == 3 && d.Date.Day == 1:
			moved = "mar1"
		}
	}
	list, err := moments(ctx, c, `m.day>0 AND m.year<@year AND (m.month=@month AND m.day=@day
		OR @moved<>'' AND m.month=2 AND m.day=29 AND (m.leap_day='mar1')=(@moved='mar1'))`,
		newestFirst+` LIMIT `+strconv.Itoa(maxOnDay+1), pgx.NamedArgs{"year": d.Date.Year, "month": int(d.Date.Month), "day": d.Date.Day,
			"moved": moved})
	if err != nil {
		return d, err
	}
	if len(list) > maxOnDay {
		list, d.More = list[:maxOnDay], true
	}
	for _, m := range list {
		if on, ok := anniversary(m.when, m.leap, d.Date.Year); ok && on == d.Date {
			d.Items = append(d.Items, Past{m, d.Date.Year - m.when.Year})
		}
	}
	return d, nil
}

// AlbumListIn narrows the albums.
type AlbumListIn struct {
	Query string `json:"query,omitempty" desc:"Slova v názvu." max:"200"`
}

// Albums is the list of albums.
type Albums struct {
	Items []Album `json:"items"`
}

func (a Albums) Text() string {
	if len(a.Items) == 0 {
		return i18n.T("Žádná alba.")
	}
	lines := make([]string, len(a.Items))
	for i, x := range a.Items {
		lines[i] = fmt.Sprintf("%s (%d)", x.Title, x.Count)
	}
	return strings.Join(lines, "\n")
}

// FindAlbums lists the albums the caller can see.
func FindAlbums(ctx context.Context, c *ops.Call, in AlbumListIn) (Albums, error) {
	list, err := albums(ctx, c, `@q='' OR position(lower(@q) in lower(o.title))>0`, pgx.NamedArgs{"q": strings.TrimSpace(in.Query)}, false)
	if list == nil {
		list = []Album{}
	}
	return Albums{Items: list}, err
}

// Ops of the module.
func Ops() []ops.Op {
	m := func(name, title, route string, kind ops.Kind, who []domain.Profile, desc string) ops.Meta {
		return ops.Meta{Name: name, Title: title, Route: route, Module: domain.ModAlbum, Kind: kind, Profiles: who, Description: desc}
	}
	del := m("moment_delete", i18n.T("Smazat vzpomínku"), "DELETE /v1/moments/{id}", ops.Change, ops.People,
		i18n.T("Smaže vzpomínku i s fotografiemi, ze všech alb. Jen na výslovné přání; k vyjmutí z alba je album_remove."))
	del.Destructive = true
	return []ops.Op{
		ops.Define(m("moment_create", i18n.T("Přidat vzpomínku"), "POST /v1/moments", ops.Create, ops.People,
			i18n.T("Rodinná vzpomínka: popisek, datum (i přibližné), místo, lidé a štítky. Fotografie se přidávají na webu Hubu nebo přes soubory záznamu. Bez space je soukromá. NEPOUŽÍVEJ pro dohodu nebo údaj k zapamatování (memory_save) ani pro budoucí událost (event_create).")), Create),
		ops.Define(m("moment_get", i18n.T("Detail vzpomínky"), "GET /v1/moments/{id}", ops.Read, ops.AllUse,
			i18n.T("Jedna vzpomínka podle ID, s verzí pro změnu a počtem fotografií.")), func(ctx context.Context, c *ops.Call, in idIn) (Moment, error) { return Get(ctx, c, in.ID) }),
		ops.Define(m("moment_list", i18n.T("Časová osa"), "GET /v1/moments", ops.Read, ops.AllUse,
			i18n.T("Vzpomínky od nejnovějších, podle roku, člověka, štítku, místa nebo slov.")), Find),
		ops.Define(m("moments_on_this_day", i18n.T("Tento den v minulosti"), "GET /v1/moments-on-this-day", ops.Read, ops.AllUse,
			i18n.T("Co se stalo v tento den v minulých letech. Vzpomínky bez přesného dne sem nepatří.")), OnThisDay),
		ops.Define(ops.Moving(m("moment_update", i18n.T("Upravit vzpomínku"), "PATCH /v1/moments/{id}", ops.Change, ops.People,
			i18n.T("Změní popisek, datum, místo, lidi, štítky, sdílení nebo upozornění na výročí."))), Update),
		ops.Define(del, Delete),
		ops.Define(m("album_create", i18n.T("Založit album"), "POST /v1/albums", ops.Create, ops.People,
			i18n.T("Nové album. Vzpomínky se do něj přidávají přes album_add.")), CreateAlbum),
		ops.Define(m("album_list", i18n.T("Alba"), "GET /v1/albums", ops.Read, ops.AllUse, i18n.T("Alba, která vidím, s počtem položek, které vidím.")), FindAlbums),
		ops.Define(m("album_get", i18n.T("Obsah alba"), "GET /v1/albums/{id}", ops.Read, ops.AllUse,
			i18n.T("Album s položkami, které volající smí vidět.")), func(ctx context.Context, c *ops.Call, in idIn) (Album, error) { return GetAlbum(ctx, c, in.ID) }),
		ops.Define(ops.Moving(m("album_update", i18n.T("Upravit album"), "PATCH /v1/albums/{id}", ops.Change, ops.People, i18n.T("Změní název, popis nebo sdílení alba. Sdílení neukáže nikomu položky, které neviděl."))), UpdateAlbum),
		ops.Define(m("album_add", i18n.T("Přidat do alba"), "POST /v1/albums/{id}/items", ops.Change, ops.People,
			i18n.T("Přidá do alba vzpomínku nebo výslovně vybranou poznámku z paměti. Nikomu tím neukáže nic, co neviděl.")), Add),
		ops.Define(m("album_remove", i18n.T("Vyjmout z alba"), "POST /v1/albums/{id}/items/remove", ops.Change, ops.People,
			i18n.T("Vyjme vzpomínku nebo poznámku z alba. Položka sama zůstane, nic se nemaže.")), Remove),
	}
}
