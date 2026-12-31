package energy

import (
	"context"
	"errors"
	"slices"
	"strings"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"

	"github.com/jackc/pgx/v5"
)

// Roles a Home Assistant alias can have.
const (
	RolePV       = "pv_power"
	RoleLoad     = "load_power"
	RoleSoC      = "battery_soc"
	RoleGrid     = "grid_power"
	RoleL1       = "load_l1"
	RoleL2       = "load_l2"
	RoleL3       = "load_l3"
	RoleForecast = "pv_forecast"
	RoleBuy      = "price_buy"
	RoleSell     = "price_sell"
)

// RoleInfo describes a role for people.
type RoleInfo struct {
	Key, Label, Hint string
	Series           bool // needs the attribute with a list
}

// Roles in the order they are offered.
var Roles = []RoleInfo{
	{RolePV, i18n.T("Výroba FVE teď"), i18n.T("W nebo kW, výroba kladná"), false},
	{RoleLoad, i18n.T("Spotřeba domu teď"), i18n.T("W nebo kW, spotřeba kladná"), false},
	{RoleSoC, i18n.T("Nabití baterie"), "%", false},
	{RoleGrid, i18n.T("Výkon ze sítě teď"), i18n.T("W nebo kW, odběr kladný, přetok záporný"), false},
	{RoleL1, i18n.T("Odběr na fázi L1"), i18n.T("W, kW nebo A, odběr kladný"), false},
	{RoleL2, i18n.T("Odběr na fázi L2"), i18n.T("W, kW nebo A, odběr kladný"), false},
	{RoleL3, i18n.T("Odběr na fázi L3"), i18n.T("W, kW nebo A, odběr kladný"), false},
	{RoleForecast, i18n.T("Předpověď výroby FVE"), i18n.T("seznam v atributu: W, kW (průměr) nebo Wh, kWh (za interval)"), true},
	{RoleBuy, i18n.T("Nákupní cena silové elektřiny"), i18n.T("seznam v atributu: CZK/kWh, CZK/MWh, EUR/MWh"), true},
	{RoleSell, i18n.T("Výkupní cena"), i18n.T("seznam v atributu: CZK/kWh, CZK/MWh, EUR/MWh"), true},
}

// RoleMap assigns an approved alias to a role.
type RoleMap struct {
	Alias  string `json:"alias" desc:"Zkratka schválené entity Home Assistantu." max:"64"`
	Unit   string `json:"unit,omitempty" desc:"Jednotka hodnot, jen když ji entita neuvádí nebo se v seznamu liší." max:"16"`
	Invert bool   `json:"invert,omitempty" desc:"Obrátit znaménko."`
	Key    string `json:"key,omitempty" desc:"Název hodnoty v položkách seznamu, jen když není value, price, pv_estimate ani watts." max:"64"`
}

// Config is what the owner confirmed. A nil value is not known; nothing is assumed.
type Config struct {
	Roles map[string]RoleMap `json:"roles,omitempty" desc:"Přiřazení: pv_power, load_power, battery_soc, grid_power, load_l1, load_l2, load_l3, pv_forecast, price_buy, price_sell."`

	PVPeakKW *float64 `json:"pv_peak_kw,omitempty" desc:"Instalovaný výkon FVE v kWp." min:"0" max:"1000"`

	BatteryKWh  *float64 `json:"battery_usable_kwh,omitempty" desc:"Využitelná kapacita baterie v kWh." min:"0" max:"1000"`
	ReservePct  *float64 `json:"battery_reserve_pct,omitempty" desc:"Rezerva baterie v %, pod kterou se nepočítá." min:"0" max:"100"`
	BatteryMaxK *float64 `json:"battery_discharge_kw,omitempty" desc:"Největší vybíjecí výkon baterie v kW." min:"0" max:"200"`

	Phases    int      `json:"phases,omitempty" desc:"Počet fází přípojky, 1 nebo 3." min:"1" max:"3"`
	BreakerA  *float64 `json:"breaker_a,omitempty" desc:"Jistič na fázi v A." min:"1" max:"200"`
	Voltage   *float64 `json:"voltage_v,omitempty" desc:"Napětí fáze ve V, bez uvedení 230." min:"100" max:"260"`
	MaxGridKW *float64 `json:"max_import_kw,omitempty" desc:"Nejvyšší odběr ze sítě celkem v kW." min:"0" max:"500"`

	EurCzk       *float64 `json:"eur_czk,omitempty" desc:"Kurz: kolik Kč za 1 EUR, pro ceny v EUR." min:"1" max:"200"`
	Distribution *float64 `json:"distribution_czk_kwh,omitempty" desc:"Variabilní distribuce v Kč/kWh bez DPH." min:"0" max:"100"`
	Fees         *float64 `json:"fees_czk_kwh,omitempty" desc:"Ostatní poplatky za kWh bez DPH." min:"0" max:"100"`
	VAT          *float64 `json:"vat_pct,omitempty" desc:"DPH v %." min:"0" max:"50"`
	SellFee      *float64 `json:"sell_fee_czk_kwh,omitempty" desc:"Srážka z výkupní ceny v Kč/kWh." min:"0" max:"100"`
	FixedBuy     *float64 `json:"fixed_buy_czk_kwh,omitempty" desc:"Pevná cena silové elektřiny v Kč/kWh bez DPH, když se neberou spotové ceny." min:"0" max:"1000"`
	FixedSell    *float64 `json:"fixed_sell_czk_kwh,omitempty" desc:"Pevná výkupní cena v Kč/kWh, když se neberou spotové ceny." max:"1000"`
}

func (c Config) check() error {
	for role, m := range c.Roles {
		if !slices.ContainsFunc(Roles, func(r RoleInfo) bool { return r.Key == role }) {
			return domain.ErrInvalid.WithMessage(i18n.T("Neznámá role ") + role + ".")
		}
		if strings.TrimSpace(m.Alias) == "" {
			return domain.ErrInvalid.WithMessage(i18n.T("U role ") + role + i18n.T(" chybí zkratka entity."))
		}
	}
	if c.Phases == 2 {
		return domain.ErrInvalid.WithMessage(i18n.T("Přípojka má 1 nebo 3 fáze."))
	}
	return nil
}

// configLock is held exclusively by a change of the settings and shared by a
// confirmation, so that nothing is stored as checked against settings that were
// not the ones computed with.
const configLock = "energy.config"

func load(ctx context.Context, tx pgx.Tx) (cfg Config, version int, err error) {
	err = tx.QueryRow(ctx, `SELECT value, version FROM energy_config`).Scan(&cfg, &version)
	if errors.Is(err, pgx.ErrNoRows) {
		return Config{}, 0, nil
	}
	return cfg, version, err
}

// Stored is the configuration with its version.
type Stored struct {
	Version int    `json:"version"`
	Config  Config `json:"config"`
}

func owner(c *ops.Call) error {
	if c.ID == nil || !c.ID.Principal.IsOwner || c.ID.Principal.Profile != domain.ProfileAdult {
		return domain.ErrForbidden.WithMessage(i18n.T("Nastavení energie mění a vidí jen vlastník Hubu."))
	}
	return nil
}

type getIn struct{}

func configGet(ctx context.Context, c *ops.Call, _ getIn) (Stored, error) {
	if err := owner(c); err != nil {
		return Stored{}, err
	}
	cfg, version, err := load(ctx, c.Tx)
	return Stored{version, cfg}, err
}

type setIn struct {
	Version int    `json:"version,omitempty" desc:"Verze, kterou jste viděli; 0 = dosud nenastaveno." min:"0"`
	Config  Config `json:"config" desc:"Celé nastavení; co v něm není, přestane platit."`
}

func configSet(ctx context.Context, c *ops.Call, in setIn) (Stored, error) {
	if err := owner(c); err != nil {
		return Stored{}, err
	}
	if err := in.Config.check(); err != nil {
		return Stored{}, err
	}
	if _, err := c.Tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, configLock); err != nil {
		return Stored{}, err
	}
	var version int
	err := c.Tx.QueryRow(ctx, `INSERT INTO energy_config(value,version,updated_by,updated_at) VALUES($1,1,$2,$3)
		ON CONFLICT (one) DO UPDATE SET value=excluded.value, version=energy_config.version+1,
			updated_by=excluded.updated_by, updated_at=excluded.updated_at
		WHERE energy_config.version=$4 RETURNING version`, in.Config, c.ID.Principal.ID, c.Now, in.Version).Scan(&version)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && version == 1 && in.Version != 0) {
		return Stored{}, domain.ErrVersionConflict
	}
	if err != nil {
		return Stored{}, err
	}
	c.Touch("energy_config", "", "")
	return Stored{version, in.Config}, nil
}
