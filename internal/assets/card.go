package assets

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"familyhub/internal/agenda"
	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"
	"familyhub/internal/recur"
	"familyhub/internal/todo"

	"github.com/jackc/pgx/v5"
)

func init() {
	agenda.Register(agenda.Provider{Tool: "asset_list", Items: agendaItems})
}

var expiryNames = map[string]string{"stk": i18n.T("STK"), "insurance": i18n.T("Pojištění"), "vignette": i18n.T("Dálniční známka"), "warranty": i18n.T("Záruka"), "other": i18n.T("Platnost")}

// Expiry is a date until which something holds.
type Expiry struct {
	AssetID string     `json:"asset_id"`
	Asset   string     `json:"asset"`
	Space   string     `json:"space"`
	Kind    string     `json:"kind"`
	Label   string     `json:"label,omitempty"`
	ValidTo recur.Date `json:"valid_to"`
	Note    string     `json:"note,omitempty"`
	Days    int        `json:"days_left"` // negative: already over
}

// Name is the expiry as people say it.
func (e Expiry) Name() string {
	if e.Label != "" {
		return expiryNames[e.Kind] + " (" + e.Label + ")"
	}
	return expiryNames[e.Kind]
}

func (e Expiry) line() string {
	return fmt.Sprintf(i18n.T("%s – %s do %s"), e.Asset, e.Name(), czDate(e.ValidTo))
}

func days(from, to recur.Date) int {
	return int(to.In(timeUTC).Sub(from.In(timeUTC)).Hours() / 24)
}

func queryExpiries(ctx context.Context, c *ops.Call, assetID string, archived bool) ([]Expiry, error) {
	rows, err := c.Tx.Query(ctx, `SELECT o.id::text, o.title, sp.slug, e.kind, e.label, e.valid_to::text, e.note`+core.From+
		` JOIN asset_expiries e ON e.asset_id=o.id WHERE `+core.Visible("o")+` AND (@asset='' OR o.id::text=@asset)
		AND (@archived OR o.archived_at IS NULL) ORDER BY e.valid_to, o.title`,
		core.Args(c, pgx.NamedArgs{"asset": assetID, "archived": archived}))
	if err != nil {
		return nil, err
	}
	today := recur.DateOf(c.Now, c.Location)
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (e Expiry, err error) {
		err = r.Scan(&e.AssetID, &e.Asset, &e.Space, &e.Kind, &e.Label, scanDate{&e.ValidTo}, &e.Note)
		e.Days = days(today, e.ValidTo)
		return e, err
	})
}

// ExpirySetIn stores one date.
type ExpirySetIn struct {
	Asset   string `json:"asset" desc:"ID, název nebo přezdívka majetku." max:"200"`
	Kind    string `json:"kind" desc:"stk, insurance (pojištění), vignette (dálniční známka), warranty (záruka), other." enum:"stk,insurance,vignette,warranty,other"`
	Label   string `json:"label,omitempty" desc:"Upřesnění, když je toho víc: povinné ručení, záruka na kompresor." max:"100"`
	ValidTo string `json:"valid_to,omitempty" desc:"Platí do (RRRR-MM-DD). Jen skutečný údaj od uživatele, délku záruky nepředpokládej." max:"10"`
	Note    string `json:"note,omitempty" desc:"Poznámka." max:"1000"`
	Remove  bool   `json:"remove,omitempty" desc:"Údaj smazat. S valid_to jen tehdy, když platí do tohoto dne."`
}

// Written says which asset was changed.
type Written struct {
	ID         string `json:"id"`
	Version    int    `json:"version"`
	Visibility string `json:"visibility"`
}

func written(o core.Object) *Written { return &Written{o.ID, o.Version, o.Visibility} }

// ExpirySaved is the answer.
type ExpirySaved struct {
	Ask
	Asset *Written `json:"asset,omitempty"`
	Items []Expiry `json:"items"`
}

func (s ExpirySaved) Text() string {
	if t := s.text(); t != "" {
		return t
	}
	if len(s.Items) == 0 {
		return i18n.T("Žádné expirace.")
	}
	lines := make([]string, len(s.Items))
	for i, e := range s.Items {
		lines[i] = e.line()
	}
	return strings.Join(lines, "\n")
}

// SetExpiry stores, corrects or removes a date.
func SetExpiry(ctx context.Context, c *ops.Call, in ExpirySetIn) (ExpirySaved, error) {
	a, q, err := Resolve(ctx, c, in.Asset)
	if err != nil || q != nil {
		return ExpirySaved{Ask: asking(q), Items: []Expiry{}}, err
	}
	o, err := core.LockWritable(ctx, c, Kind, a.ID, 0)
	if err != nil {
		return ExpirySaved{}, err
	}
	label := strings.Join(strings.Fields(in.Label), " ")
	var old *string
	if err := c.Tx.QueryRow(ctx, `SELECT (SELECT valid_to::text FROM asset_expiries WHERE asset_id=$1 AND kind=$2 AND label=$3)`,
		a.ID, in.Kind, label).Scan(&old); err != nil {
		return ExpirySaved{}, err
	}
	detail := map[string]any{"kind": in.Kind, "from": old}
	if in.Remove {
		if old == nil {
			return ExpirySaved{}, domain.ErrNotFound.WithMessage(i18n.T("Takový údaj tu není."))
		}
		if in.ValidTo != "" && in.ValidTo != *old {
			return ExpirySaved{}, domain.ErrVersionConflict.WithMessage(i18n.T("Údaj mezitím někdo změnil, teď platí do ") + *old + i18n.T(". Načtěte ho znovu."))
		}
		_, err = c.Tx.Exec(ctx, `DELETE FROM asset_expiries WHERE asset_id=$1 AND kind=$2 AND label=$3`, a.ID, in.Kind, label)
	} else {
		d, perr := recur.ParseDate(in.ValidTo)
		if perr != nil {
			return ExpirySaved{}, domain.ErrInvalid.WithMessage(i18n.T("valid_to napište jako RRRR-MM-DD."))
		}
		detail["to"] = d
		_, err = c.Tx.Exec(ctx, `INSERT INTO asset_expiries(asset_id,kind,label,valid_to,note) VALUES($1,$2,$3,$4::text::date,$5)
			ON CONFLICT (asset_id,kind,label) DO UPDATE SET valid_to=excluded.valid_to,
			note=CASE WHEN excluded.note='' THEN asset_expiries.note ELSE excluded.note END`, a.ID, in.Kind, label, d.String(), in.Note)
	}
	if err != nil {
		return ExpirySaved{}, err
	}
	if err := core.Update(ctx, c, &o, core.Change{}, "expiry", detail); err != nil {
		return ExpirySaved{}, err
	}
	items, err := queryExpiries(ctx, c, a.ID, true)
	if items == nil {
		items = []Expiry{}
	}
	return ExpirySaved{Ask: answered, Asset: written(o), Items: items}, err
}

// ExpiryListIn narrows the dates.
type ExpiryListIn struct {
	Asset string `json:"asset,omitempty" desc:"Jen pro tento majetek." max:"200"`
	Days  int    `json:"days,omitempty" desc:"Jen co končí do tolika dní (i už prošlé)." min:"1" max:"3660"`
}

// ListExpiries lists stored dates, the nearest first.
func ListExpiries(ctx context.Context, c *ops.Call, in ExpiryListIn) (ExpirySaved, error) {
	assetID := ""
	if in.Asset != "" {
		a, q, err := Resolve(ctx, c, in.Asset)
		if err != nil || q != nil {
			return ExpirySaved{Ask: asking(q), Items: []Expiry{}}, err
		}
		assetID = a.ID
	}
	items, err := queryExpiries(ctx, c, assetID, assetID != "")
	if in.Days > 0 {
		items = filter(items, func(e Expiry) bool { return e.Days <= in.Days })
	}
	if items == nil {
		items = []Expiry{}
	}
	return ExpirySaved{Ask: answered, Items: items}, err
}

// DueIn asks what is close.
type DueIn struct {
	Days int `json:"days,omitempty" desc:"Kolik dní dopředu, výchozí 30." min:"1" max:"366"`
}

// Due is what waits: the counts are for the home dashboard and are never added
// together.
type Due struct {
	Days          int      `json:"days"`
	ServicesCount int      `json:"services_count"` // plans due within the days, or already
	Services      []Plan   `json:"services"`
	ExpiriesCount int      `json:"expiries_count"`
	Expiries      []Expiry `json:"expiries"`
	Unknown       []Plan   `json:"unknown"` // cannot be judged: something is missing
}

func (d Due) Text() string {
	var lines []string
	for i := range d.Services {
		lines = append(lines, d.Services[i].line())
	}
	for _, e := range d.Expiries {
		lines = append(lines, e.line()+".")
	}
	for i := range d.Unknown {
		lines = append(lines, d.Unknown[i].line())
	}
	if len(lines) == 0 {
		return i18n.T("Nic se neblíží.")
	}
	return strings.Join(lines, "\n")
}

// meetTask finds out how the open task of a plan stands to the term, as far as
// this caller sees it. The two are one line only when they name the same day; a
// task left on the day the Hub gave it says the same while both are waiting.
func (p *Plan) meetTask(ctx context.Context, c *ops.Call) error {
	if p.TodoID == "" || p.todoStatus != todo.Open {
		return nil
	}
	if _, err := core.Load(ctx, c, todo.Kind, p.TodoID); err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil
		}
		return err
	}
	var due, hubs string
	err := c.Tx.QueryRow(ctx, `SELECT coalesce(t.due_date::text,''), coalesce(m.day::text,'') FROM todos t
		LEFT JOIN maintenance_tasks m ON m.todo_id=t.object_id WHERE t.object_id=$1`, p.TodoID).Scan(&due, &hubs)
	if err != nil || due == "" {
		return err
	}
	today := recur.DateOf(c.Now, c.Location).String()
	p.TaskTells = due == p.Due || due == hubs && due <= today && p.Due <= today
	p.taskApart = !p.TaskTells
	return nil
}

// TermTitle names the term of the plan; beside a task of another day it says
// which of the two this is.
func (p Plan) TermTitle() string {
	title := p.Work + " – " + p.Asset
	if p.taskApart {
		title += i18n.T(" (termín údržby)")
	}
	return title
}

// Upcoming is what is due within days.
func Upcoming(ctx context.Context, c *ops.Call, in DueIn) (Due, error) {
	n := cmp.Or(in.Days, 30)
	out := Due{Days: n, Services: []Plan{}, Expiries: []Expiry{}, Unknown: []Plan{}}
	plans, err := ListPlans(ctx, c, PlanListIn{})
	if err != nil {
		return out, err
	}
	until := recur.DateOf(c.Now, c.Location).AddDays(n)
	for _, p := range plans.Items {
		switch {
		case p.Due != "" && p.Due <= until.String():
			if err := p.meetTask(ctx, c); err != nil {
				return out, err
			}
			out.Services = append(out.Services, p)
		case p.Condition == "unknown":
			out.Unknown = append(out.Unknown, p)
		}
	}
	expiries, err := queryExpiries(ctx, c, "", false)
	if err != nil {
		return out, err
	}
	out.Expiries = append(out.Expiries, filter(expiries, func(e Expiry) bool { return e.Days <= n })...)
	out.ServicesCount, out.ExpiriesCount = len(out.Services), len(out.Expiries)
	return out, nil
}

func agendaItems(ctx context.Context, c *ops.Call, p agenda.Period) ([]agenda.Item, error) {
	today := recur.DateOf(c.Now, c.Location)
	current := !today.Before(p.From) && today.Before(p.To)
	var out []agenda.Item
	add := func(id, space, title, kind string, d recur.Date, version int, note string) {
		out = append(out, agenda.Item{ID: id, Kind: kind, Space: space, Title: title, Date: d, Note: note, Version: version,
			URL: agenda.URLOf(Kind, id), Section: agenda.Notices})
	}
	within := func(d recur.Date) bool { return !d.Before(p.From) && d.Before(p.To) || current && d.Before(today) }
	plans, err := queryPlans(ctx, c, `p.active AND ao.archived_at IS NULL`, nil)
	if err != nil {
		return nil, err
	}
	tasks := c.May(ctx, "todo_list")
	// A work that cannot be judged, such as one by kilometres with no reading,
	// may be waiting on any day still to come: silence about it is not "nothing".
	unjudged := false
	for _, pl := range plans {
		day, err := recur.ParseDate(pl.Due)
		if err != nil || !within(day) {
			unjudged = unjudged || pl.Condition == "unknown" && p.To.After(today)
			continue
		}
		if tasks {
			if err := pl.meetTask(ctx, c); err != nil {
				return nil, err
			}
		}
		if pl.TaskTells {
			continue
		}
		add(pl.AssetID, pl.Space, pl.TermTitle(), KindPlan, day, pl.Version, pl.Info)
	}
	expiries, err := queryExpiries(ctx, c, "", false)
	if err != nil {
		return nil, err
	}
	for _, e := range expiries {
		// Long expired ones stay on the card, not in every morning.
		if within(e.ValidTo) && e.Days >= -30 {
			add(e.AssetID, e.Space, e.Name()+" – "+e.Asset, "expiry", e.ValidTo, 0, "")
		}
	}
	if unjudged {
		return out, agenda.ErrPartial
	}
	return out, nil
}

// SectionItem is a line another module puts on the card of an asset.
type SectionItem struct {
	Title string `json:"title"`
	Meta  string `json:"meta,omitempty"`
	URL   string `json:"url,omitempty"`
}

// Section of the card filled by another module, such as documents. Items must
// check the caller's rights to what it lists. Tool is the operation needed.
type Section struct {
	Key, Title, Tool string
	Items            func(ctx context.Context, c *ops.Call, assetID string) ([]SectionItem, error)
}

var sections []Section

// RegisterSection is called while the program starts.
func RegisterSection(s Section) { sections = append(sections, s) }

// CardSection is a filled section.
type CardSection struct {
	Key   string        `json:"key"`
	Title string        `json:"title"`
	Items []SectionItem `json:"items"`
}

// Cost of one currency in one year. Currencies are never added together.
type Cost struct {
	Year     int     `json:"year"`
	Currency string  `json:"currency"`
	Total    float64 `json:"total"`
	Records  int     `json:"records"`
}

// CostsIn narrows the costs.
type CostsIn struct {
	Asset string `json:"asset,omitempty" desc:"Jen pro tento majetek; bez něj za všechny." max:"200"`
	From  string `json:"from,omitempty" desc:"Od (RRRR-MM-DD)." max:"10"`
	To    string `json:"to,omitempty" desc:"Do (RRRR-MM-DD) včetně." max:"10"`
}

// Costs by year and currency.
type Costs struct {
	Ask
	Items []Cost `json:"items"`
}

func (co Costs) Text() string {
	if t := co.text(); t != "" {
		return t
	}
	if len(co.Items) == 0 {
		return i18n.T("Žádné zapsané náklady.")
	}
	lines := make([]string, len(co.Items))
	for i, c := range co.Items {
		lines[i] = fmt.Sprintf(i18n.T("%d: %s %s (%d záznamů)"), c.Year, number(c.Total), c.Currency, c.Records)
	}
	return strings.Join(lines, "\n")
}

func sum(logs []Log) []Cost {
	totals := map[Cost]int64{}
	count := map[Cost]int{}
	for _, l := range logs {
		if l.Amount == nil {
			continue
		}
		k := Cost{Year: l.DoneOn.Year, Currency: l.Currency}
		totals[k] += *cents(l.Amount)
		count[k]++
	}
	out := []Cost{}
	for k, v := range totals {
		k.Total, k.Records = float64(v)/100, count[k]
		out = append(out, k)
	}
	slices.SortFunc(out, func(a, b Cost) int { return cmp.Or(cmp.Compare(b.Year, a.Year), cmp.Compare(a.Currency, b.Currency)) })
	return out
}

// TotalCosts adds what was written down.
func TotalCosts(ctx context.Context, c *ops.Call, in CostsIn) (Costs, error) {
	out := Costs{Ask: answered, Items: []Cost{}}
	for _, d := range []string{in.From, in.To} {
		if _, err := recur.ParseDate(d); d != "" && err != nil {
			return out, domain.ErrInvalid.WithMessage(i18n.T("Datum napište jako RRRR-MM-DD."))
		}
	}
	assetID := ""
	if in.Asset != "" {
		a, q, err := Resolve(ctx, c, in.Asset)
		if err != nil || q != nil {
			out.Ask = asking(q)
			return out, err
		}
		assetID = a.ID
	}
	logs, err := queryLogs(ctx, c, `(@asset='' OR l.asset_id::text=@asset) AND (@from='' OR l.done_on>=nullif(@from,'')::date)
		AND (@to='' OR l.done_on<=nullif(@to,'')::date)`, pgx.NamedArgs{"asset": assetID, "from": in.From, "to": in.To})
	out.Items = sum(logs)
	return out, err
}

// Card is everything about one asset.
type Card struct {
	Asset
	Readings []Reading     `json:"current"` // known counters only
	Logs     []Log         `json:"service_logs"`
	Plans    []Plan        `json:"plans"`
	Expiries []Expiry      `json:"expiries"`
	Costs    []Cost        `json:"costs"`
	Sections []CardSection `json:"sections,omitempty"`
	Seen     []string      `json:"seen_by,omitempty"`
}

// GetCard reads the whole card.
func GetCard(ctx context.Context, c *ops.Call, id string) (Card, error) {
	a, err := Get(ctx, c, id)
	if err != nil {
		return Card{}, err
	}
	card := Card{Asset: a}
	if card.Readings, err = states(ctx, c, a.ID); err != nil {
		return card, err
	}
	// Every part of the card needs the right to its own operation.
	card.Logs, card.Plans, card.Expiries, card.Costs = []Log{}, []Plan{}, []Expiry{}, []Cost{}
	history, costs := c.May(ctx, "service_log_list"), c.May(ctx, "asset_costs")
	if history || costs {
		logs, err := queryLogs(ctx, c, `l.asset_id=@asset`, pgx.NamedArgs{"asset": a.ID})
		if err != nil {
			return card, err
		}
		if costs {
			card.Costs = sum(logs)
		}
		if history {
			card.Logs = append(card.Logs, logs[:min(len(logs), 100)]...)
		}
	}
	if c.May(ctx, "maintenance_plan_list") {
		plans, err := queryPlans(ctx, c, `p.asset_id=@asset`, pgx.NamedArgs{"asset": a.ID})
		if err != nil {
			return card, err
		}
		card.Plans = append(card.Plans, plans...)
	}
	if c.May(ctx, "asset_expiry_list") {
		expiries, err := queryExpiries(ctx, c, a.ID, true)
		if err != nil {
			return card, err
		}
		card.Expiries = append(card.Expiries, expiries...)
	}
	for _, s := range sections {
		if !c.May(ctx, s.Tool) {
			continue
		}
		items, err := s.Items(ctx, c, a.ID)
		if err != nil {
			return card, err
		}
		card.Sections = append(card.Sections, CardSection{s.Key, s.Title, items})
	}
	if !c.ID.Principal.SharedDevice() {
		people, err := core.Readers(ctx, c, a.SpaceID)
		if err != nil {
			return card, err
		}
		for _, p := range people {
			card.Seen = append(card.Seen, p.Display)
		}
	}
	return card, nil
}

// The forms of numbers the web pages show: never in exponent notation.
func optional(v *float64) string {
	if v == nil {
		return ""
	}
	return number(*v)
}

func (a Asset) TypeName() string    { return TypeNames[a.Type] }
func (l Log) OdometerText() string  { return optional(l.Odometer) }
func (l Log) HoursText() string     { return optional(l.Hours) }
func (l Log) AmountText() string    { return optional(l.Amount) }
func (r Reading) ValueText() string { return number(r.Value) }
func (c Cost) TotalText() string    { return number(c.Total) }
