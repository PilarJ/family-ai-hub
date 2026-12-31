package web

import (
	"crypto/rand"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/energy"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"
)

func init() {
	registerModule(webModule{Key: domain.ModEnergy, Href: "/energy", Label: i18n.T("Energie"), Tool: "energy_status", Order: 80,
		Pages: []string{"energy_index", "energy_config", "energy_appliances", "energy_appliance"},
		Routes: func(u *UI, on func(string, handler)) {
			on("GET /energy", u.energyPage)
			on("POST /energy/remind", u.energyRemind)
			on("GET /energy/config", u.energyConfigPage)
			on("POST /energy/config", u.energyConfigSave)
			on("GET /energy/appliances", u.energyAppliances)
			on("POST /energy/appliances", u.energyApplianceCreate)
			on("GET /energy/appliances/{id}", u.energyAppliancePage)
			on("POST /energy/appliances/{id}", u.energyApplianceSave)
		},
		Today: energyCard,
	})
}

func energyCard(u *UI, r *http.Request, id *domain.Identity) (*todayCard, error) {
	s, err := ops.Run[energy.Status](r.Context(), u.cfg.Modules, id, "energy_status", struct{}{})
	if err != nil {
		return nil, err
	}
	card := &todayCard{Title: i18n.T("Energie"), Href: "/energy"}
	item := todayItem{Text: s.Outlook, Href: "/energy"}
	if s.Incomplete {
		item.Meta, item.Tone = i18n.T("některé údaje chybí"), "warn"
	}
	card.Items = []todayItem{item}
	return card, nil
}

type energyWindow struct {
	Name, Line string
	Starts     []string // of every run, what a confirmation stores
}

type energyValue struct {
	Label, Text string
	Problem     bool
	At          *time.Time
}

type energyView struct {
	Status           energy.Status
	Values           []energyValue
	Final            []string // variable prices with everything configured
	Appliances       []energy.Record
	Chosen           []string // by position, "" = none
	Deadline, Gap    string
	Advice           *energy.Advice
	Windows          []energyWindow
	Saving           string
	Owner, CanRemind bool
	RequestID        string
}

func (u *UI) energyRecords(r *http.Request, id *domain.Identity) ([]energy.Record, error) {
	v, err := ops.Run[energy.Records](r.Context(), u.cfg.Modules, id, "energy_appliance_list", struct{}{})
	return v.Items, err
}

func chain(values []string) []string {
	return slices.DeleteFunc(slices.Clone(values), func(s string) bool { return s == "" })
}

// energyPage shows the state and answers a question; asking changes nothing.
func (u *UI) energyPage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	q := r.URL.Query()
	v := energyView{Deadline: q.Get("deadline"), Gap: q.Get("gap"), Owner: isOwner(id), RequestID: rand.Text(),
		CanRemind: u.cfg.Modules.May(r.Context(), id, "energy_remind") && u.cfg.Modules.May(r.Context(), id, "todo_create")}
	v.Chosen = make([]string, 3)
	copy(v.Chosen, q["appliance"])
	var err error
	if v.Status, err = ops.Run[energy.Status](r.Context(), u.cfg.Modules, id, "energy_status", struct{}{}); err == nil {
		v.Appliances, err = u.energyRecords(r, id)
	}
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	for _, x := range v.Status.Values {
		row := energyValue{Label: x.Label, Text: x.Problem, Problem: x.Problem != "", At: x.MeasuredAt}
		if x.Value != nil {
			row.Text = decimal(*x.Value) + " " + x.Unit
		}
		v.Values = append(v.Values, row)
	}
	if p := v.Status.BuyNow; p != nil {
		v.Final = append(v.Final, i18n.T("nákup ")+decimal(*p)+i18n.T(" Kč/kWh"))
	}
	if p := v.Status.SellNow; p != nil {
		v.Final = append(v.Final, i18n.T("výkup ")+decimal(*p)+i18n.T(" Kč/kWh"))
	}
	problem := ""
	if names := chain(v.Chosen); len(names) > 0 {
		gap, _ := strconv.Atoi(v.Gap)
		a, err := ops.Run[energy.Advice](r.Context(), u.cfg.Modules, id, "energy_plan",
			map[string]any{"appliances": names, "deadline": v.Deadline, "gap_minutes": gap})
		if e := domain.AsError(err); err != nil && e.Status >= http.StatusInternalServerError {
			u.fail(w, r, id, err)
			return
		} else if err != nil {
			problem = e.Message
		} else {
			v.Advice = &a
			v.addWindows(u, a)
		}
	}
	u.renderProblem(w, r, id, pageStatus(problem), "energy_index", i18n.T("Energie"), domain.ModEnergy, problem, v)
}

func (v *energyView) addWindows(u *UI, a energy.Advice) {
	for _, x := range []struct {
		name string
		w    *energy.Window
	}{{i18n.T("Nejlepší"), a.Best}, {i18n.T("Jiná možnost"), a.Alternative}, {i18n.T("Co nejdřív"), a.Nearest}} {
		if x.w != nil {
			var parts, starts []string
			for _, run := range x.w.Runs {
				starts = append(starts, run.Start.Format(rfc3339))
				parts = append(parts, run.Appliance+" "+localClock(u, run.Start)+"–"+localClock(u, run.End))
			}
			line := strings.Join(parts, ", ")
			if x.w.CostCZK != nil {
				line += i18n.T(" · asi ") + decimal(*x.w.CostCZK) + i18n.T(" Kč")
			}
			v.Windows = append(v.Windows, energyWindow{x.name, line, starts})
		}
	}
	if a.SavingCZK != nil && *a.SavingCZK > 0 {
		v.Saving = decimal(*a.SavingCZK)
	}
}

func (u *UI) energyRemind(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	gap, _ := strconv.Atoi(r.PostFormValue("gap"))
	_, err := ops.Run[energy.Reminder](r.Context(), u.cfg.Modules, id, "energy_remind", map[string]any{
		"appliances": chain(r.PostForm["appliance"]), "deadline": r.PostFormValue("deadline"), "gap_minutes": gap,
		"starts": r.PostForm["starts"], "request_id": r.PostFormValue("request_id")})
	u.done(w, r, id, "/energy", err)
}

type energyRole struct {
	energy.RoleInfo
	Map     energy.RoleMap
	Aliases []option
}

type energyNumber struct{ Name, Label, Value, Example string }

type energyGroup struct {
	Title  string
	Fields []energyNumber
}

type energyConfigView struct {
	Version int
	Roles   []energyRole
	Groups  []energyGroup
	Phases  int
}

// energyNumbers ties the form to the configuration. The examples are only
// placeholders: a field left empty stays unknown.
func energyNumbers(c *energy.Config) []struct {
	group, name, label, example string
	value                       **float64
} {
	return []struct {
		group, name, label, example string
		value                       **float64
	}{
		{i18n.T("Fotovoltaika a baterie"), "pv_peak_kw", i18n.T("Výkon FVE (kWp)"), "10", &c.PVPeakKW},
		{i18n.T("Fotovoltaika a baterie"), "battery_usable_kwh", i18n.T("Využitelná kapacita baterie (kWh)"), "14", &c.BatteryKWh},
		{i18n.T("Fotovoltaika a baterie"), "battery_reserve_pct", i18n.T("Rezerva baterie (%)"), "20", &c.ReservePct},
		{i18n.T("Fotovoltaika a baterie"), "battery_discharge_kw", i18n.T("Největší vybíjecí výkon (kW)"), "5", &c.BatteryMaxK},
		{i18n.T("Přípojka"), "breaker_a", i18n.T("Jistič na fázi (A)"), "25", &c.BreakerA},
		{i18n.T("Přípojka"), "voltage_v", i18n.T("Napětí (V), prázdné = 230"), "230", &c.Voltage},
		{i18n.T("Přípojka"), "max_import_kw", i18n.T("Nejvyšší odběr ze sítě (kW)"), "", &c.MaxGridKW},
		{i18n.T("Tarif"), "eur_czk", i18n.T("Kurz: Kč za 1 EUR"), "25", &c.EurCzk},
		{i18n.T("Tarif"), "distribution_czk_kwh", i18n.T("Distribuce (Kč/kWh bez DPH)"), "2.0", &c.Distribution},
		{i18n.T("Tarif"), "fees_czk_kwh", i18n.T("Ostatní poplatky (Kč/kWh bez DPH)"), "0.3", &c.Fees},
		{i18n.T("Tarif"), "vat_pct", i18n.T("DPH (%)"), "21", &c.VAT},
		{i18n.T("Tarif"), "sell_fee_czk_kwh", i18n.T("Srážka z výkupu (Kč/kWh)"), "0.3", &c.SellFee},
		{i18n.T("Tarif"), "fixed_buy_czk_kwh", i18n.T("Pevná nákupní cena bez DPH, když nejsou spotové (Kč/kWh)"), "", &c.FixedBuy},
		{i18n.T("Tarif"), "fixed_sell_czk_kwh", i18n.T("Pevná výkupní cena, když není spotová (Kč/kWh)"), "", &c.FixedSell},
	}
}

func (u *UI) energyConfigPage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	s, err := ops.Run[energy.Stored](r.Context(), u.cfg.Modules, id, "energy_config_get", struct{}{})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	choices, err := u.sensorChoices(r, id)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	v := energyConfigView{Version: s.Version, Phases: s.Config.Phases}
	for _, role := range energy.Roles {
		row := energyRole{RoleInfo: role, Map: s.Config.Roles[role.Key]}
		row.Aliases = choices(row.Map.Alias)
		v.Roles = append(v.Roles, row)
	}
	for _, n := range energyNumbers(&s.Config) {
		if len(v.Groups) == 0 || v.Groups[len(v.Groups)-1].Title != n.group {
			v.Groups = append(v.Groups, energyGroup{Title: n.group})
		}
		value := ""
		if *n.value != nil {
			value = i18n.Decimal(strconv.FormatFloat(**n.value, 'f', -1, 64))
		}
		g := &v.Groups[len(v.Groups)-1]
		g.Fields = append(g.Fields, energyNumber{n.name, n.label, value, i18n.Decimal(n.example)})
	}
	u.render(w, r, id, http.StatusOK, "energy_config", i18n.T("Nastavení energie"), domain.ModEnergy, v)
}

func (u *UI) energyConfigSave(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	cfg := energy.Config{Roles: map[string]energy.RoleMap{}}
	for _, role := range energy.Roles {
		field := func(name string) string { return strings.TrimSpace(r.PostFormValue(name + "_" + role.Key)) }
		if alias := field("alias"); alias != "" {
			cfg.Roles[role.Key] = energy.RoleMap{Alias: alias, Unit: field("unit"), Key: field("key"), Invert: field("invert") == "1"}
		}
	}
	for _, n := range energyNumbers(&cfg) {
		text := strings.TrimSpace(r.PostFormValue(n.name))
		if text == "" {
			continue
		}
		f, err := parseDecimal(text)
		if err != nil {
			u.fail(w, r, id, domain.ErrInvalid.WithMessage(n.label+i18n.T(": zadejte číslo.")))
			return
		}
		*n.value = &f
	}
	cfg.Phases, _ = strconv.Atoi(r.PostFormValue("phases"))
	version, _ := strconv.Atoi(r.PostFormValue("version"))
	_, err := ops.Run[energy.Stored](r.Context(), u.cfg.Modules, id, "energy_config_set",
		map[string]any{"version": version, "config": cfg})
	u.done(w, r, id, "/energy/config", err)
}

type energyApplianceView struct {
	Items   []energy.Record
	Item    energy.Record
	Profile string
	Phases  []option
	Owner   bool
}

var energyPhases = []option{{"", i18n.T("nevím")}, {"L1", "L1"}, {"L2", "L2"}, {"L3", "L3"}, {"3f", i18n.T("třífázový")}}

// profileText writes a load profile as "90x2 30x0,5": minutes times kW.
func profileText(p []energy.Segment) string {
	var parts []string
	for _, s := range p {
		parts = append(parts, strconv.Itoa(s.Minutes)+"x"+i18n.Decimal(strconv.FormatFloat(s.KW, 'f', -1, 64)))
	}
	return strings.Join(parts, " ")
}

func parseProfile(text string) ([]energy.Segment, error) {
	bad := domain.ErrInvalid.WithMessage(i18n.T("Průběh napište jako minuty x kW, úseky oddělte mezerou: 15x2 75x0,3."))
	var out []energy.Segment
	for _, part := range strings.Fields(strings.ToLower(text)) {
		m, kw, ok := strings.Cut(part, "x")
		minutes, errM := strconv.Atoi(m)
		f, errK := parseDecimal(kw)
		if !ok || errM != nil || errK != nil {
			return nil, bad
		}
		out = append(out, energy.Segment{Minutes: minutes, KW: f})
	}
	if len(out) == 0 {
		return nil, bad
	}
	return out, nil
}

func (u *UI) energyAppliances(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	items, err := u.energyRecords(r, id)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.render(w, r, id, http.StatusOK, "energy_appliances", i18n.T("Spotřebiče"), domain.ModEnergy,
		energyApplianceView{Items: items, Phases: energyPhases, Owner: isOwner(id)})
}

func (u *UI) energyAppliancePage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	items, err := u.energyRecords(r, id)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	i := slices.IndexFunc(items, func(x energy.Record) bool { return x.ID == r.PathValue("id") })
	if i < 0 {
		u.fail(w, r, id, domain.ErrNotFound)
		return
	}
	u.render(w, r, id, http.StatusOK, "energy_appliance", items[i].Title, domain.ModEnergy,
		energyApplianceView{Item: items[i], Profile: profileText(items[i].Profile), Phases: energyPhases, Owner: isOwner(id)})
}

func applianceForm(r *http.Request) (map[string]any, error) {
	profile, err := parseProfile(r.PostFormValue("profile"))
	if err != nil {
		return nil, err
	}
	in := map[string]any{"name": r.PostFormValue("name"), "phase": r.PostFormValue("phase"), "profile": profile}
	if text := strings.TrimSpace(r.PostFormValue("min_run")); text != "" {
		n, err := strconv.Atoi(text)
		if err != nil {
			return nil, domain.ErrInvalid.WithMessage(i18n.T("Nejkratší doba chodu je počet minut."))
		}
		in["min_run_minutes"] = n
	}
	return in, nil
}

func (u *UI) energyApplianceCreate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	in, err := applianceForm(r)
	if err == nil {
		in["request_id"] = r.PostFormValue("request_id")
		_, err = ops.Run[energy.Record](r.Context(), u.cfg.Modules, id, "energy_appliance_create", in)
	}
	u.done(w, r, id, "/energy/appliances", err)
}

func (u *UI) energyApplianceSave(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	in, err := applianceForm(r)
	if err == nil {
		in["id"] = r.PathValue("id")
		in["version"], _ = strconv.Atoi(r.PostFormValue("version"))
		in["archived"] = r.PostFormValue("archived") == "1"
		var items []energy.Record
		if items, err = u.energyRecords(r, id); err == nil {
			for _, x := range items {
				if x.ID == r.PathValue("id") {
					storedLine(r, in, "name", x.Title)
				}
			}
			_, err = ops.Run[energy.Record](r.Context(), u.cfg.Modules, id, "energy_appliance_update", in)
		}
	}
	u.done(w, r, id, "/energy/appliances", err)
}

const rfc3339 = time.RFC3339

func localClock(u *UI, t time.Time) string {
	return t.In(u.cfg.Modules.Location).Format(i18n.T("2. 1. 15:04"))
}

func decimal(v float64) string {
	return i18n.Decimal(strconv.FormatFloat(v, 'f', 2, 64))
}

func parseDecimal(s string) (float64, error) {
	return strconv.ParseFloat(strings.Replace(strings.TrimSpace(s), ",", ".", 1), 64)
}
