package energy

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/home"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"
)

// Reading is one mapped value as it can be used now. Value is nil when it
// cannot; Problem then says why.
type Reading struct {
	Role       string     `json:"role"`
	Label      string     `json:"label"`
	Value      *float64   `json:"value,omitempty"`
	Unit       string     `json:"unit,omitempty"`
	MeasuredAt *time.Time `json:"measured_at,omitempty"`
	Problem    string     `json:"problem,omitempty"`
}

// inputs are the normalised values of the house.
type inputs struct {
	readings      []Reading
	load, soc     *float64
	phase         [3]*float64
	buy, sell, pv []Point // prices are final, per kWh
	missing       []string
	failed        []string // aliases of the values that could not be read
	priceNotes    []string
}

// readerFor is whose rights read Home Assistant. A shared device has none of its
// own; it is given only the start time computed from them.
func readerFor(c *ops.Call) *domain.Identity {
	if !c.ID.Principal.SharedDevice() {
		return c.ID
	}
	return &domain.Identity{Principal: domain.Principal{Profile: domain.ProfileAdult},
		Access: []domain.Access{{Space: domain.Space{Kind: domain.SpaceHome}, Role: domain.RoleHomeReader}}}
}

func value(p *float64, otherwise float64) float64 {
	if p == nil {
		return otherwise
	}
	return *p
}

func (cfg Config) volts() float64 { return value(cfg.Voltage, 230) }

func gather(ctx context.Context, c *ops.Call, cfg Config) inputs {
	var in inputs
	var rawBuy, rawSell []Point
	who := readerFor(c)
	for _, role := range Roles {
		m, mapped := cfg.Roles[role.Key]
		if !mapped {
			switch {
			case role.Key == RoleBuy && cfg.FixedBuy != nil, role.Key == RoleSell && cfg.FixedSell != nil:
			case role.Key == RoleGrid || role.Key == RolePV: // shown only, nothing depends on them
			case cfg.Phases == 1 && slices.Contains([]string{RoleL1, RoleL2, RoleL3}, role.Key):
			default:
				in.missing = append(in.missing, role.Label+i18n.T(": není přiřazeno"))
			}
			continue
		}
		r := Reading{Role: role.Key, Label: role.Label}
		points, err := readRole(ctx, c, who, cfg, role, m, &r)
		if err != "" {
			r.Problem, r.Value = err, nil
			in.missing = append(in.missing, role.Label+": "+err)
			in.failed = append(in.failed, m.Alias)
		}
		in.readings = append(in.readings, r)
		if err != "" {
			continue
		}
		switch role.Key {
		case RoleLoad:
			in.load = r.Value
		case RoleSoC:
			in.soc = r.Value
		case RoleL1, RoleL2, RoleL3:
			in.phase[role.Key[len(role.Key)-1]-'1'] = r.Value
		case RoleForecast:
			in.pv = points
		case RoleBuy:
			rawBuy = points
		case RoleSell:
			rawSell = points
		}
	}
	// A fixed price holds at any time a question may reach.
	fixed := func(v float64) []Point {
		return []Point{{From: c.Now.Add(-24 * time.Hour), To: c.Now.Add(96 * time.Hour), V: v}}
	}
	if _, mapped := cfg.Roles[RoleBuy]; !mapped && cfg.FixedBuy != nil {
		rawBuy = fixed(*cfg.FixedBuy)
	}
	if _, mapped := cfg.Roles[RoleSell]; !mapped && cfg.FixedSell != nil {
		rawSell = fixed(*cfg.FixedSell)
	}
	for _, part := range []struct {
		set  *float64
		name string
	}{{cfg.Distribution, i18n.T("distribuce")}, {cfg.Fees, i18n.T("poplatky")}, {cfg.VAT, i18n.T("DPH")}} {
		if part.set == nil {
			in.priceNotes = append(in.priceNotes, part.name)
		}
	}
	for _, p := range rawBuy {
		p.V = cfg.finalBuy(p.V)
		in.buy = append(in.buy, p)
	}
	for _, p := range rawSell {
		p.V -= value(cfg.SellFee, 0)
		in.sell = append(in.sell, p)
	}
	return in
}

// finalBuy adds the configured variable parts to the price of the energy. A part
// that was not entered is not added and the answer says so.
func (cfg Config) finalBuy(energy float64) float64 {
	return (energy + value(cfg.Distribution, 0) + value(cfg.Fees, 0)) * (1 + value(cfg.VAT, 0)/100)
}

func readRole(ctx context.Context, c *ops.Call, who *domain.Identity, cfg Config, role RoleInfo, m RoleMap, r *Reading) ([]Point, string) {
	if c.Home == nil {
		return nil, i18n.T("Home Assistant není dostupný")
	}
	state, err := c.Home.Read(home.Uncached(ctx, c.Tx), who, m.Alias)
	if err != nil {
		if e := domain.AsError(err); e.Code == domain.ErrNotFound.Code {
			return nil, i18n.T("entita není schválená nebo k domácnosti nemáte přístup")
		}
		return nil, i18n.T("hodnota není k dispozici")
	}
	if !state.MeasuredAt.IsZero() {
		at := state.MeasuredAt.UTC()
		r.MeasuredAt = &at
	}
	if state.Stale {
		return nil, i18n.T("hodnota je zastaralá")
	}
	unit := m.Unit
	if unit == "" {
		unit = state.Unit
	}
	sign := 1.0
	if m.Invert {
		sign = -1
	}
	rate := value(cfg.EurCzk, 0)
	if role.Series {
		points, err := ParseSeries(state.Series, m.Key)
		if err != nil {
			return nil, err.Error()
		}
		for i := range points {
			p := &points[i]
			if role.Key == RoleForecast {
				p.V, err = Power(p.V, unit, p.To.Sub(p.From).Hours(), 0)
				p.V = max(0, sign*p.V)
			} else {
				p.V, err = Price(p.V, unit, rate)
				p.V *= sign
			}
			if err != nil {
				return nil, err.Error()
			}
		}
		if !points[len(points)-1].To.After(c.Now) {
			return nil, i18n.T("seznam hodnot už skončil")
		}
		if role.Key == RoleForecast {
			r.Unit = "kW"
		} else {
			r.Unit = i18n.T("Kč/kWh")
		}
		v, ok := at(points, c.Now)
		if ok {
			r.Value = &v
		}
		return points, ""
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(state.Value), 64)
	if err != nil {
		return nil, i18n.T("hodnota není číslo")
	}
	switch {
	case role.Key == RoleSoC:
		if unit != "%" || v < 0 || v > 100 {
			return nil, i18n.T("nabití čekám v procentech")
		}
		r.Unit = "%"
	default:
		if v, err = Power(v, unit, 0, cfg.volts()); err != nil {
			return nil, err.Error()
		}
		r.Unit = "kW"
	}
	v *= sign
	if slices.Contains([]string{RolePV, RoleLoad}, role.Key) && v < 0 {
		return nil, i18n.T("hodnota je záporná, zkontrolujte znaménko")
	}
	r.Value = &v
	return nil, ""
}
