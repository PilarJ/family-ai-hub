package energy

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"
	"familyhub/internal/recur"
	"familyhub/internal/todo"

	"github.com/jackc/pgx/v5"
)

const (
	horizon = 48 * time.Hour
)

var advice = i18n.T("Hub jen radí a nic nezapíná. Změna automatizace v domácnosti jde přes schvalování.")

// Status is what is known about the house now.
type Status struct {
	Configured  bool      `json:"configured"`
	Values      []Reading `json:"values"`
	BuyNow      *float64  `json:"buy_now_czk_kwh,omitempty"`
	SellNow     *float64  `json:"sell_now_czk_kwh,omitempty"`
	ForecastKWh *float64  `json:"forecast_rest_of_day_kwh,omitempty"`
	Missing     []string  `json:"missing"`
	Outlook     string    `json:"outlook"`
	Incomplete  bool      `json:"incomplete"`
	ComputedAt  time.Time `json:"computed_at"`

	aliases []string // whose values, or their lack, the outlook tells of
}

func (s Status) Text() string {
	out := s.Outlook
	if len(s.Missing) > 0 {
		out += i18n.T(" Chybí: ") + strings.Join(s.Missing, "; ") + "."
	}
	return out
}

func czk(v float64) string {
	return i18n.Decimal(fmt.Sprintf("%.2f", v))
}

type statusIn struct{}

func status(ctx context.Context, c *ops.Call, _ statusIn) (Status, error) {
	cfg, version, err := load(ctx, c.Tx)
	if err != nil {
		return Status{}, err
	}
	s := Status{Configured: version > 0, Values: []Reading{}, Missing: []string{}, ComputedAt: c.Now}
	if !s.Configured {
		s.Outlook, s.Incomplete = i18n.T("Energie: zatím není nastavená."), true
		s.Missing = append(s.Missing, i18n.T("nastavení (vyplní vlastník)"))
		return s, nil
	}
	in := gather(ctx, c, cfg)
	s.Values = append(s.Values, in.readings...)
	s.Missing = append(s.Missing, in.missing...)
	s.aliases = append(s.aliases, in.failed...)
	if v, ok := at(in.buy, c.Now); ok {
		s.BuyNow = &v
	}
	if v, ok := at(in.sell, c.Now); ok {
		s.SellNow = &v
	}
	// The local day has 23, 24 or 25 hours.
	end := c.Today().AddDate(0, 0, 1)
	var parts []string
	var cheapest *Point
	for i, p := range in.buy {
		if p.To.After(c.Now) && p.From.Before(end) && (cheapest == nil || p.V < cheapest.V) {
			cheapest = &in.buy[i]
		}
	}
	if _, spot := cfg.Roles[RoleBuy]; spot && cheapest != nil {
		from := cheapest.From
		if from.Before(c.Now) {
			from = c.Now
		}
		best := fmt.Sprintf(i18n.T("od %s (%s Kč/kWh)"), from.In(c.Location).Format("15:04"), czk(cheapest.V))
		if part, whole := covered(c, in.buy, c.Now, end); whole {
			parts = append(parts, i18n.T("nejlevnější dnes ")+best)
		} else {
			parts = append(parts, i18n.T("nejlevnější z cen v úsecích ")+part+" "+best)
		}
		s.aliases = append(s.aliases, cfg.Roles[RoleBuy].Alias)
	}
	var sum float64
	var known bool
	for _, p := range in.pv {
		from, to := p.From, p.To
		if from.Before(c.Now) {
			from = c.Now
		}
		if to.After(end) {
			to = end
		}
		if to.After(from) {
			sum, known = sum+p.V*to.Sub(from).Hours(), true
		}
	}
	if known {
		sum = math.Round(sum*10) / 10
		kwh := i18n.Decimal(fmt.Sprintf("%.1f", sum))
		// A sum of a part of the day is never given as that of the rest of it.
		if part, whole := covered(c, in.pv, c.Now, end); whole {
			s.ForecastKWh = &sum
			parts = append(parts, i18n.T("z FVE dnes ještě asi ")+kwh+" kWh")
		} else {
			parts = append(parts, i18n.T("z FVE v úsecích ")+part+i18n.T(" asi ")+kwh+" kWh")
		}
		s.aliases = append(s.aliases, cfg.Roles[RoleForecast].Alias)
	}
	// Each list that was read has to speak of the whole rest of the day; one
	// that begins only tomorrow covers nothing of it. A list that could not be
	// read is named above already.
	for _, list := range []struct {
		role                string
		points              []Point
		missing, incomplete string
	}{
		{RoleBuy, in.buy, i18n.T("nákupní ceny na zbytek dne chybí"), i18n.T("nákupní ceny na zbytek dne pokrývají jen ")},
		{RoleSell, in.sell, i18n.T("výkupní ceny na zbytek dne chybí"), i18n.T("výkupní ceny na zbytek dne pokrývají jen ")},
		{RoleForecast, in.pv, i18n.T("předpověď FVE na zbytek dne chybí"), i18n.T("předpověď FVE na zbytek dne pokrývá jen ")},
	} {
		part, whole := covered(c, list.points, c.Now, end)
		if m, mapped := cfg.Roles[list.role]; mapped && len(list.points) > 0 && !whole {
			s.aliases = append(s.aliases, m.Alias) // that there is a gap tells of it
		}
		switch {
		case len(list.points) == 0 || whole:
		case part == "":
			s.Missing = append(s.Missing, list.missing)
		default:
			s.Missing = append(s.Missing, list.incomplete+part)
		}
	}
	s.Incomplete = len(s.Missing) > 0
	if len(parts) == 0 {
		parts = []string{i18n.T("na výhled chybí ceny i předpověď")}
	}
	s.Outlook = i18n.T("Energie: ") + strings.Join(parts, ", ") + "."
	return s, nil
}

// covered says which parts of the time from start to end the points speak of,
// and whether that is all of it. Points are sorted by their beginning.
func covered(c *ops.Call, points []Point, start, end time.Time) (parts string, whole bool) {
	var spans []Point
	for _, p := range points {
		if p.From.Before(start) {
			p.From = start
		}
		if p.To.After(end) {
			p.To = end
		}
		switch n := len(spans); {
		case !p.To.After(p.From):
		case n > 0 && !p.From.After(spans[n-1].To):
			if p.To.After(spans[n-1].To) {
				spans[n-1].To = p.To
			}
		default:
			spans = append(spans, p)
		}
	}
	clock := func(t time.Time) string {
		if t.Equal(end) {
			return "24:00"
		}
		return t.In(c.Location).Format("15:04")
	}
	var out []string
	for _, p := range spans {
		out = append(out, clock(p.From)+"–"+clock(p.To))
	}
	whole = len(spans) == 1 && !spans[0].From.After(start) && !spans[0].To.Before(end)
	return strings.Join(out, ", "), whole
}

// Outlook is one line for the morning digest; incomplete = some data are missing.
// Empty where nobody has set the energy up. aliases are the values of Home
// Assistant the line or its incompleteness tells something of.
func Outlook(ctx context.Context, c *ops.Call) (line string, aliases []string, incomplete bool, err error) {
	s, err := status(ctx, c, statusIn{})
	if !s.Configured {
		return "", nil, false, err
	}
	return s.Outlook, s.aliases, s.Incomplete, err
}

// SharedOutlook is the line for a shared device: only what it may ask for with
// energy_recommendation, the recommended start of each appliance it sees.
func SharedOutlook(ctx context.Context, c *ops.Call) (line string, incomplete bool, err error) {
	_, version, err := load(ctx, c.Tx)
	if err != nil || version == 0 {
		return "", false, err
	}
	appliances, err := list(ctx, c, listIn{})
	if err != nil {
		return "", false, err
	}
	var parts []string
	for _, a := range appliances.Items {
		r, err := recommendation(ctx, c, planIn{Appliances: []string{a.ID}})
		if err != nil {
			return "", false, err
		}
		incomplete = incomplete || r.Data != "complete"
		if !r.Available {
			continue
		}
		start := r.Start.In(c.Location)
		when := start.Format("15:04")
		if recur.DateOf(start, c.Location) != recur.DateOf(c.Now, c.Location) {
			when = i18n.T("zítra ") + when
		}
		parts = append(parts, a.Title+i18n.T(" nejlépe od ")+when)
	}
	return strings.Join(parts, ", "), incomplete, nil
}

type planIn struct {
	Appliances []string `json:"appliances" desc:"Názvy spotřebičů v pořadí, v jakém mají běžet: [\"pračka\",\"sušička\"]." max:"6"`
	Deadline   string   `json:"deadline,omitempty" desc:"Do kdy musí být vše hotové, místním časem: HH:MM znamená dnes, jinak RRRR-MM-DDTHH:MM. Bez uvedení do 24 hodin." max:"20"`
	GapMinutes int      `json:"gap_minutes,omitempty" desc:"Nejmenší pauza mezi spotřebiči v minutách." min:"1" max:"720"`
}

// Advice is the answer to "when should I run it".
type Advice struct {
	Possible    bool      `json:"possible"`
	Best        *Window   `json:"best,omitempty"`
	Alternative *Window   `json:"alternative,omitempty"`
	Nearest     *Window   `json:"nearest,omitempty"`
	SavingCZK   *float64  `json:"saving_vs_nearest_czk,omitempty"`
	CostBasis   string    `json:"cost_basis,omitempty"`
	Deadline    time.Time `json:"deadline"`
	Assumptions []string  `json:"assumptions"`
	Missing     []string  `json:"missing"`
	Why         string    `json:"why,omitempty"` // why nothing is possible
	ComputedAt  time.Time `json:"computed_at"`

	loc *time.Location
}

func (a Advice) clock(t time.Time) string {
	if a.loc == nil {
		return t.Format(time.RFC3339)
	}
	return t.In(a.loc).Format(i18n.T("2. 1. 15:04"))
}

// Line describes a window for people.
func (a Advice) Line(w *Window) string {
	var parts []string
	for _, r := range w.Runs {
		parts = append(parts, fmt.Sprintf("%s %s–%s", r.Appliance, a.clock(r.Start), a.clock(r.End)))
	}
	out := strings.Join(parts, ", ")
	if w.CostCZK != nil {
		out += i18n.T(" (asi ") + czk(*w.CostCZK) + i18n.T(" Kč)")
	}
	return out
}

func (a Advice) Text() string {
	var b strings.Builder
	if !a.Possible {
		b.WriteString(i18n.T("Vhodný čas jsem nenašel: ") + a.Why)
	} else {
		b.WriteString(i18n.T("Nejlépe: ") + a.Line(a.Best) + ".")
		if a.Alternative != nil {
			b.WriteString(i18n.T(" Jinak: ") + a.Line(a.Alternative) + ".")
		}
		if a.SavingCZK != nil && *a.SavingCZK > 0 {
			b.WriteString(i18n.T(" Proti startu co nejdřív ušetříte asi ") + czk(*a.SavingCZK) + i18n.T(" Kč."))
		}
	}
	b.WriteString(a.gaps())
	b.WriteString(" " + advice)
	return b.String()
}

func (a Advice) gaps() string {
	if len(a.Missing) == 0 {
		return ""
	}
	return i18n.T(" Chybí: ") + strings.Join(a.Missing, "; ") + "."
}

func deadline(c *ops.Call, s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return c.Now.Add(24 * time.Hour), nil
	}
	var t time.Time
	var err error
	if len(s) <= 5 {
		var hm time.Time
		if hm, err = time.Parse("15:04", s); err == nil {
			y, m, d := c.Today().Date()
			t = time.Date(y, m, d, hm.Hour(), hm.Minute(), 0, 0, c.Location)
		}
	} else {
		t, err = time.ParseInLocation("2006-01-02T15:04", s, c.Location)
	}
	switch {
	case err != nil:
		return t, domain.ErrInvalid.WithMessage(i18n.T("Termín napište jako HH:MM (dnes) nebo RRRR-MM-DDTHH:MM."))
	case !t.After(c.Now):
		return t, domain.ErrInvalid.WithMessage(i18n.T("Tento čas už uplynul. Na který den to má být?"))
	case t.Sub(c.Now) > horizon:
		return t, domain.ErrInvalid.WithMessage(i18n.T("Plánuji nejvýš 48 hodin dopředu."))
	}
	return t.UTC(), nil
}

// busy are the runs somebody still intends to do. An appliance is taken whoever
// reserved it, and people are told only that. A shared device counts just the
// reminders it may read itself, so that its answer says nothing about the
// others: the tasks must be on and offered to it, and each one visible.
func busy(ctx context.Context, c *ops.Call) ([]Busy, error) {
	shared := c.ID.Principal.SharedDevice()
	if shared && !c.May(ctx, "todo_get") && !c.May(ctx, "todo_list") {
		return nil, nil
	}
	// The load and the times are those confirmed, whatever became of the
	// appliance since.
	rows, err := c.Tx.Query(ctx, `SELECT r.appliance_id::text, r.phase, r.profile, r.min_run, r.starts_at FROM energy_runs r
		JOIN todos t ON t.object_id=r.todo_id JOIN objects o ON o.id=t.object_id
		WHERE r.released='' AND t.status='open' AND o.deleted_at IS NULL AND r.ends_at>@now AND (NOT @shared OR `+core.Visible("o")+`)`,
		core.Args(c, pgx.NamedArgs{"now": c.Now, "shared": shared}))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (b Busy, err error) {
		a := &b.Appliance
		return b, r.Scan(&a.ID, &a.Phase, &a.Profile, &a.MinRun, &b.Start)
	})
}

var blockedWords = map[string]string{
	"phase":   i18n.T("přetížila by se fáze"),
	"total":   i18n.T("překročil by se povolený odběr ze sítě"),
	"balance": i18n.T("bez spotřeby domu neověřím, že na to stačí baterie"),
	"overlap": i18n.T("spotřebič v tu dobu není volný"),
	"time":    i18n.T("do termínu se běhy nevejdou"),
}

// lockAppliances serialises confirmations. All appliances, not only those
// asked for, because they share the limits of the house; in the order of their
// ids, so that two confirmations cannot wait for each other.
func lockAppliances(ctx context.Context, c *ops.Call) error {
	all, err := list(ctx, c, listIn{})
	if err != nil {
		return err
	}
	slices.SortFunc(all.Items, func(a, b Record) int { return strings.Compare(a.ID, b.ID) })
	for _, r := range all.Items {
		if _, err := core.Lock(ctx, c, Kind, r.ID, 0); err != nil {
			return err
		}
	}
	return nil
}

// advise answers for the chain from now on; starts fixes its first runs.
// version is that of the settings the answer was computed with.
func advise(ctx context.Context, c *ops.Call, in planIn, starts []time.Time) (_ Advice, _ []Record, version int, _ error) {
	a := Advice{Assumptions: []string{}, Missing: []string{}, ComputedAt: c.Now, loc: c.Location}
	records, err := find(ctx, c, in.Appliances)
	if err != nil {
		return a, nil, 0, err
	}
	if a.Deadline, err = deadline(c, in.Deadline); err != nil {
		return a, nil, 0, err
	}
	cfg, version, err := load(ctx, c.Tx)
	if err != nil {
		return a, nil, 0, err
	}
	data := gather(ctx, c, cfg)
	a.Missing = append(a.Missing, data.missing...)
	from := c.Now
	p := Inputs{From: from, Starts: starts, Deadline: a.Deadline, Gap: time.Duration(in.GapMinutes) * time.Minute,
		Buy: data.buy, Sell: data.sell, PV: data.pv, BaseKW: data.load, PhaseKW: data.phase}
	if p.Busy, err = busy(ctx, c); err != nil {
		return a, nil, 0, err
	}
	if cfg.Phases == 1 {
		for i := range p.Busy {
			p.Busy[i].Appliance.Phase = "L1"
		}
	}
	for _, r := range records {
		ap := r.appliance()
		if cfg.Phases == 1 {
			ap.Phase = "L1"
		}
		p.Chain = append(p.Chain, ap)
	}
	if cfg.BreakerA != nil && cfg.Phases == 3 {
		v := *cfg.BreakerA * cfg.volts() / 1000
		total := 3 * v
		p.PhaseLimitKW, p.TotalKW = &v, &total
		if data.phase[0] == nil || data.phase[1] == nil || data.phase[2] == nil {
			a.Assumptions = append(a.Assumptions, i18n.T("Zatížení fází domem neznám celé; na fázích bez údaje kontroluji jen plánované spotřebiče."))
		}
		for _, ap := range p.Chain {
			if ap.Phase == "" {
				a.Assumptions = append(a.Assumptions, i18n.T("U spotřebiče ")+ap.Name+i18n.T(" není fáze, počítám, že může být na kterékoli."))
			}
		}
	} else if cfg.BreakerA != nil && cfg.Phases == 1 {
		total := *cfg.BreakerA * cfg.volts() / 1000
		p.TotalKW = &total
	} else {
		a.Missing = append(a.Missing, i18n.T("jistič a počet fází: přetížení nekontroluji"))
	}
	if cfg.MaxGridKW != nil && (p.TotalKW == nil || *cfg.MaxGridKW < *p.TotalKW) {
		p.TotalKW = cfg.MaxGridKW
	}
	if p.TotalKW != nil && data.load == nil {
		a.Missing = append(a.Missing, i18n.T("spotřeba domu: bez ní neověřím, že se běhy vejdou do limitu odběru"))
	}
	if data.load != nil {
		a.Assumptions = append(a.Assumptions, fmt.Sprintf(i18n.T("Spotřeba domu a fází zůstane jako teď (dům %s kW)."), czk(*data.load)))
	}
	if data.soc != nil && cfg.BatteryKWh != nil && cfg.ReservePct != nil && cfg.BatteryMaxK != nil {
		p.BatteryKWh = max(0, *data.soc-*cfg.ReservePct) / 100 * *cfg.BatteryKWh
		p.BatteryKW = *cfg.BatteryMaxK
		a.Assumptions = append(a.Assumptions, fmt.Sprintf(i18n.T("Baterie pomáhá jen udržet limit odběru, a to energií nad rezervou %.0f %%; do ceny ji nezapočítávám. Její energii berou i už potvrzené běhy, počítám ji opatrně podle nejvyššího příkonu v každé čtvrthodině a s dobíjením nepočítám."), *cfg.ReservePct))
	} else {
		a.Assumptions = append(a.Assumptions, i18n.T("S baterií nepočítám (chybí nabití, kapacita, rezerva nebo vybíjecí výkon)."))
	}
	p.Surplus = data.load != nil && len(data.pv) > 0 && len(data.sell) > 0
	// Starts outside of a list are not compared by cost.
	for _, part := range []struct {
		points []Point
		name   string
		used   bool
	}{{data.buy, i18n.T("nákupní ceny"), true}, {data.pv, i18n.T("hodnoty předpovědi FVE"), p.Surplus}, {data.sell, i18n.T("výkupní ceny"), p.Surplus}} {
		n := len(part.points)
		if !part.used || n == 0 {
			continue
		}
		if part.points[0].From.After(from) {
			a.Missing = append(a.Missing, part.name+i18n.T(" začínají až ")+a.clock(part.points[0].From)+i18n.T(", dřívější časy podle ceny neporovnávám"))
		}
		if part.points[n-1].To.Before(a.Deadline) {
			a.Missing = append(a.Missing, part.name+i18n.T(" končí ")+a.clock(part.points[n-1].To)+i18n.T(", pozdější časy podle ceny neporovnávám"))
		}
		// Between its beginning and its end a list may have holes too.
		first, last := from, a.Deadline
		if part.points[0].From.After(first) {
			first = part.points[0].From
		}
		if part.points[n-1].To.Before(last) {
			last = part.points[n-1].To
		}
		if _, whole := covered(c, part.points, first, last); !whole && first.Before(last) {
			a.Missing = append(a.Missing, part.name+i18n.T(" mají mezery, časy v mezerách podle ceny neporovnávám"))
		}
	}
	out := Plan(p)
	if p.Surplus && out.Best != nil && out.Best.CostCZK == nil {
		p.Surplus = false
		out = Plan(p)
	}
	a.Best, a.Alternative, a.Nearest = out.Best, out.Alternative, out.Nearest
	a.Possible = out.Best != nil
	if !a.Possible {
		var why []string
		for _, b := range out.Blocked {
			why = append(why, blockedWords[b])
		}
		if len(why) == 0 {
			why = []string{blockedWords["time"]}
		}
		a.Why = strings.Join(why, ", ") + "."
		return a, records, version, nil
	}
	if out.Best.CostCZK == nil {
		a.Missing = append(a.Missing, i18n.T("ceny na celé okno: cenu neodhaduji, vybírám podle vlastní výroby, jinak nejbližší start"))
	} else {
		if p.Surplus {
			a.CostBasis = i18n.T("přebytek z FVE oceněný ušlým výkupem, zbytek ze sítě")
		} else {
			a.CostBasis = i18n.T("vše ze sítě; vlastní výrobu nezapočítávám, protože neznám předpověď, spotřebu domu nebo výkup")
		}
		if out.Nearest.CostCZK != nil {
			v := math.Round((*out.Nearest.CostCZK-*out.Best.CostCZK)*100) / 100
			a.SavingCZK = &v
		}
		if len(data.priceNotes) > 0 {
			a.Assumptions = append(a.Assumptions, i18n.T("V ceně nejsou zadané a nezapočtené: ")+strings.Join(data.priceNotes, ", ")+".")
		}
	}
	return a, records, version, nil
}

func plan(ctx context.Context, c *ops.Call, in planIn) (Advice, error) {
	a, _, _, err := advise(ctx, c, in, nil)
	return a, err
}

// Recommendation is the little a panel or an automation may show.
type Recommendation struct {
	Available  bool       `json:"available"`
	Start      *time.Time `json:"start,omitempty"`
	Data       string     `json:"data"` // complete, partial, none
	ComputedAt time.Time  `json:"computed_at"`
}

func recommendation(ctx context.Context, c *ops.Call, in planIn) (Recommendation, error) {
	a, _, _, err := advise(ctx, c, in, nil)
	if err != nil {
		return Recommendation{}, err
	}
	out := Recommendation{Data: "none", ComputedAt: c.Now}
	// Without a price or own production the soonest start recommends nothing.
	if a.Possible && (a.Best.CostCZK != nil || a.Best.SurplusKWh != nil) {
		out.Available, out.Start, out.Data = true, &a.Best.Start, "complete"
		if len(a.Missing) > 0 {
			out.Data = "partial"
		}
	}
	return out, nil
}

type remindIn struct {
	Appliances []string `json:"appliances" desc:"Stejné jako u energy_plan." max:"6"`
	Deadline   string   `json:"deadline,omitempty" desc:"Stejné jako u energy_plan." max:"20"`
	GapMinutes int      `json:"gap_minutes,omitempty" desc:"Stejné jako u energy_plan." min:"1" max:"720"`
	Starts     []string `json:"starts,omitempty" desc:"Začátky všech běhů vybraného okna z energy_plan (runs[].start, RFC 3339), v pořadí spotřebičů. Uloží se přesně tak, nebo se odmítnou." max:"6"`
	Start      string   `json:"start,omitempty" desc:"Jen začátek prvního běhu; ostatní se doberou co nejlevněji. Bez starts i start platí doporučené okno." max:"40"`
	Space      string   `json:"space,omitempty" desc:"Kdo připomínku uvidí; bez uvedení jen vy."`
}

// Reminder is the confirmation of a planned run.
type Reminder struct {
	TodoID     string `json:"todo_id"`
	Version    int    `json:"version"`
	Visibility string `json:"visibility"`
	Window     Window `json:"window"`
	Message    string `json:"message"`
}

func (r Reminder) Text() string { return r.Message }

// chosen are the starts the person confirmed, none when they take the
// recommendation.
func chosen(c *ops.Call, in remindIn) ([]time.Time, error) {
	text := in.Starts
	if len(text) == 0 && in.Start != "" {
		text = []string{in.Start}
	} else if len(text) > 0 && len(text) != len(in.Appliances) {
		return nil, domain.ErrInvalid.WithMessage(i18n.T("Začátků musí být tolik jako spotřebičů."))
	}
	var out []time.Time
	for _, s := range text {
		t, err := time.Parse(time.RFC3339, s)
		if err != nil || t.Before(c.Now) || !t.Truncate(step).Equal(t) {
			return nil, domain.ErrInvalid.WithMessage(i18n.T("Začátek musí být budoucí čtvrthodina z doporučení."))
		}
		out = append(out, t.UTC())
	}
	if len(out) > 0 && in.Start != "" {
		if t, err := time.Parse(time.RFC3339, in.Start); err != nil || !t.Equal(out[0]) {
			return nil, domain.ErrInvalid.WithMessage(i18n.T("start a starts si odporují."))
		}
	}
	return out, nil
}

func remind(ctx context.Context, c *ops.Call, in remindIn) (Reminder, error) {
	if !c.May(ctx, "todo_create") {
		return Reminder{}, domain.ErrForbidden.WithMessage(i18n.T("Připomínka potřebuje zapnutý modul úkolů."))
	}
	starts, err := chosen(c, in)
	if err != nil {
		return Reminder{}, err
	}
	// What is taken is read after the locks, so it includes what was confirmed
	// while this request waited.
	// The settings stay as they are read until the run is stored.
	if _, err := c.Tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, configLock); err != nil {
		return Reminder{}, err
	}
	if err := lockAppliances(ctx, c); err != nil {
		return Reminder{}, err
	}
	a, records, version, err := advise(ctx, c, planIn{in.Appliances, in.Deadline, in.GapMinutes}, starts)
	if err != nil {
		return Reminder{}, err
	}
	w := a.Best
	if w == nil {
		return Reminder{}, domain.ErrStateConflict.WithMessage(i18n.T("V tu dobu to už nejde. Nechte si plán spočítat znovu."))
	}
	var names []string
	for _, r := range records {
		names = append(names, r.Title)
	}
	t, err := todo.Create(ctx, c, todo.CreateIn{Title: i18n.T("Spustit: ") + strings.Join(names, ", "), Space: in.Space,
		Due: w.Start.In(c.Location).Format(time.RFC3339), About: records[0].ID})
	if err != nil {
		return Reminder{}, err
	}
	for i, r := range records {
		if _, err := c.Tx.Exec(ctx, `INSERT INTO energy_runs(todo_id,seq,appliance_id,starts_at,ends_at,phase,profile,min_run,cost_czk,config_version)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
			t.ID, i, r.ID, w.Runs[i].Start, w.Runs[i].End, r.Phase, r.Profile, r.MinRun, w.CostCZK, version); err != nil {
			return Reminder{}, err
		}
	}
	// The last word on the stored times, under the lock of the appliances.
	if taken, err := overlaps(ctx, c, t.ID); err != nil {
		return Reminder{}, err
	} else if taken {
		return Reminder{}, domain.ErrStateConflict.WithMessage(i18n.T("Spotřebič je v tu dobu už rezervovaný. Nechte si plán spočítat znovu."))
	}
	return Reminder{t.ID, t.Version, t.Visibility, *w,
		i18n.T("Připomenu ") + a.clock(w.Start) + ": " + t.Title + i18n.T(". Vidí: ") + t.Visibility + "." + a.gaps()}, nil
}

// Ops of the module.
func Ops() []ops.Op {
	m := func(name, title, route string, kind ops.Kind, who []domain.Profile, desc string) ops.Meta {
		return ops.Meta{Name: name, Title: title, Route: route, Module: domain.ModEnergy, Kind: kind, Profiles: who, Description: desc}
	}
	set := m("energy_config_set", i18n.T("Uložit nastavení energie"), "PUT /v1/energy/config", ops.Change, ops.Adults,
		i18n.T("Vlastník potvrzuje entity, limity a tarify. Jen ve webové správě."))
	set.SelfOnly = true
	return []ops.Op{
		ops.Define(m("energy_status", i18n.T("Stav energie"), "GET /v1/energy/status", ops.Read, ops.Adults,
			i18n.T("Výroba, spotřeba, baterie, ceny a předpověď teď, s tím, co chybí. Na „kolik teď vyrábíme“. Jednu libovolnou hodnotu domácnosti čte home_read.")), status),
		ops.Define(m("energy_plan", i18n.T("Kdy spustit spotřebiče"), "GET /v1/energy/plan", ops.Read, ops.Adults,
			i18n.T("Na „kdy dnes vyprat a potom sušit do 20 hodin?“: spotřebiče v pořadí a termín. Nic nezapisuje a nic nezapíná; připomínku založí až energy_remind, když o ni člověk požádá.")), plan),
		ops.Define(m("energy_recommendation", i18n.T("Doporučený začátek"), "GET /v1/energy/recommendation", ops.Read, ops.AllUse,
			i18n.T("Jen doporučený začátek, dostupnost dat a čas výpočtu, pro Home Assistant a panel. Na vysvětlení a ceny použij energy_plan.")), recommendation),
		ops.Define(m("energy_remind", i18n.T("Připomenout spuštění"), "POST /v1/energy/reminders", ops.Create, ops.Adults,
			i18n.T("Založí připomínku na doporučený začátek. Použij jen, když o ni člověk po doporučení výslovně požádá.")), remind),
		ops.Define(m("energy_config_get", i18n.T("Nastavení energie"), "GET /v1/energy/config", ops.Read, ops.Adults,
			i18n.T("Potvrzené entity, limity a tarify. Jen pro vlastníka Hubu.")), configGet),
		ops.Define(set, configSet),
		ops.Define(m("energy_appliance_list", i18n.T("Spotřebiče"), "GET /v1/energy/appliances", ops.Read, ops.AllUse,
			i18n.T("Spotřebiče, které umí energy_plan, s průběhem příkonu.")), list),
		ops.Define(m("energy_appliance_create", i18n.T("Přidat spotřebič"), "POST /v1/energy/appliances", ops.Create, ops.Adults,
			i18n.T("Vlastník zakládá spotřebič. Příkon a délku si nevymýšlej, zeptej se.")), create),
		ops.Define(m("energy_appliance_update", i18n.T("Upravit spotřebič"), "PATCH /v1/energy/appliances/{id}", ops.Change, ops.Adults,
			i18n.T("Vlastník mění nebo vyřazuje spotřebič. Posílá se celý popis.")), update),
	}
}
