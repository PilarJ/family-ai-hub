package assets

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/home"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"
	"familyhub/internal/recur"

	"github.com/jackc/pgx/v5"
)

const (
	metricKm    = "km"
	metricHours = "hours"

	// An older value no longer says whether a threshold was crossed.
	manualFresh = 90 * 24 * time.Hour
	homeFresh   = 48 * time.Hour
)

var units = map[string]string{metricKm: "km", metricHours: "h"}

// Reading is a state of the odometer or of the engine hours at a moment.
type Reading struct {
	Metric     string    `json:"metric"` // km, hours
	Value      float64   `json:"value"`
	Unit       string    `json:"unit"`
	MeasuredAt time.Time `json:"measured_at"`
	Source     string    `json:"source"` // manual, service, home
	Fresh      bool      `json:"fresh"`
}

// latest is the reading with the newest measurement, not the last one entered.
func latest(ctx context.Context, c *ops.Call, assetID, metric string) (*Reading, error) {
	r := Reading{Metric: metric, Unit: units[metric]}
	err := c.Tx.QueryRow(ctx, `SELECT value, measured_at, source FROM asset_readings WHERE asset_id=$1 AND metric=$2
		ORDER BY measured_at DESC, id DESC LIMIT 1`, assetID, metric).Scan(&r.Value, &r.MeasuredAt, &r.Source)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r.MeasuredAt = r.MeasuredAt.UTC()
	limit := manualFresh
	if r.Source == "home" {
		limit = homeFresh
	}
	r.Fresh = c.Now.Sub(r.MeasuredAt) <= limit
	return &r, nil
}

// states are the current values of an asset, only those that are known.
func states(ctx context.Context, c *ops.Call, assetID string) ([]Reading, error) {
	out := []Reading{}
	for _, m := range []string{metricKm, metricHours} {
		r, err := latest(ctx, c, assetID, m)
		if err != nil {
			return nil, err
		}
		if r != nil {
			out = append(out, *r)
		}
	}
	return out, nil
}

func addReading(ctx context.Context, c *ops.Call, assetID, metric string, value float64, at time.Time, source, logID string) error {
	var who *string
	if c.ID != nil {
		who = &c.ID.Principal.ID
	}
	_, err := c.Tx.Exec(ctx, `INSERT INTO asset_readings(asset_id,metric,value,measured_at,source,log_id,created_by,created_at)
		VALUES($1,$2,$3,$4,$5,nullif($6,'')::uuid,$7,$8) ON CONFLICT DO NOTHING`, assetID, metric, value, at, source, logID, who, c.Now)
	return err
}

// pull stores the value of the approved sensor, with the rights of the caller.
// A missing, stale or unreadable value is no value: it returns false.
func pull(ctx context.Context, c *ops.Call, a Asset, metric string) (bool, error) {
	alias := a.KmAlias
	if metric == metricHours {
		alias = a.HoursAlias
	}
	if alias == "" || c.Env.Home == nil {
		return false, nil
	}
	// Uncached: the caller is in a transaction, so no second connection is taken.
	s, err := c.Env.Home.Read(home.Uncached(ctx, c.Tx), c.ID, alias)
	var public *domain.Error
	if errors.As(err, &public) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(s.Value), 64)
	if err != nil || v < 0 || v > 1e8 || s.Stale || s.MeasuredAt.IsZero() || s.MeasuredAt.After(c.Now.Add(time.Hour)) ||
		(s.Unit != "" && !strings.EqualFold(s.Unit, units[metric])) {
		return false, nil
	}
	return true, addReading(ctx, c, a.ID, metric, v, s.MeasuredAt.UTC(), "home", "")
}

// ReadingIn records a state.
type ReadingIn struct {
	Asset    string   `json:"asset" desc:"ID, název nebo přezdívka (modré auto)." max:"200"`
	Metric   string   `json:"metric,omitempty" desc:"km (tachometr, výchozí) nebo hours (motohodiny)." enum:"km,hours"`
	Value    *float64 `json:"value,omitempty" desc:"Stav. Nevymýšlej ho; bez něj se přečte schválený senzor." min:"0" max:"100000000"`
	Date     string   `json:"date,omitempty" desc:"Den odečtu RRRR-MM-DD, výchozí teď." max:"10"`
	FromHome bool     `json:"from_home,omitempty" desc:"Přečíst ze senzoru Home Assistantu nastaveného u majetku."`
}

// ReadingSaved is the answer.
type ReadingSaved struct {
	Ask
	AssetID string   `json:"asset_id,omitempty"`
	Asset   *Written `json:"asset,omitempty"`
	Current *Reading `json:"current,omitempty"`
	Note    string   `json:"note,omitempty"`
}

func (r ReadingSaved) Text() string {
	if t := r.text(); t != "" {
		return t
	}
	if r.Current == nil {
		return i18n.T("Stav neznámý. ") + r.Note
	}
	return strings.TrimSpace(fmt.Sprintf(i18n.T("Aktuální stav: %s %s. %s"), number(r.Current.Value), r.Current.Unit, r.Note))
}

func number(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

// measured places a day in time: today is now, an older day its noon.
func measured(c *ops.Call, d recur.Date) (time.Time, error) {
	if d == recur.DateOf(c.Now, c.Location) {
		return c.Now, nil
	}
	at, err := recur.LocalTime(d, "12:00", c.Location)
	return at.UTC(), err
}

func pastDay(c *ops.Call, s string) (recur.Date, error) {
	today := recur.DateOf(c.Now, c.Location)
	if s == "" {
		return today, nil
	}
	d, err := recur.ParseDate(s)
	if err != nil || d.After(today) {
		return d, domain.ErrInvalid.WithMessage(i18n.T("Datum napište jako RRRR-MM-DD, nejpozději dnešek."))
	}
	return d, nil
}

// AddReading records the odometer or the hours.
func AddReading(ctx context.Context, c *ops.Call, in ReadingIn) (ReadingSaved, error) {
	a, q, err := Resolve(ctx, c, in.Asset)
	if err != nil || q != nil {
		return ReadingSaved{Ask: asking(q)}, err
	}
	o, err := core.LockWritable(ctx, c, Kind, a.ID, 0)
	if err != nil {
		return ReadingSaved{}, err
	}
	metric := in.Metric
	if metric == "" {
		metric = metricKm
	}
	out := ReadingSaved{Ask: answered, AssetID: a.ID, Asset: written(o)}
	switch {
	case in.Value != nil && !in.FromHome:
		day, err := pastDay(c, in.Date)
		if err != nil {
			return out, err
		}
		before, err := latest(ctx, c, a.ID, metric)
		if err != nil {
			return out, err
		}
		at, err := measured(c, day)
		if err != nil {
			return out, err
		}
		if err := addReading(ctx, c, a.ID, metric, *in.Value, at, "manual", ""); err != nil {
			return out, err
		}
		switch {
		case before != nil && before.MeasuredAt.After(at):
			out.Note = i18n.T("Zapsáno k dřívějšímu dni; novější stav zůstává.")
		case before != nil && *in.Value < before.Value:
			out.Note = i18n.T("Pozor, je to méně než dřív. Když jde o překlep, zapište správný stav znovu.")
		}
	case in.Value == nil:
		ok, err := pull(ctx, c, a, metric)
		if err != nil {
			return out, err
		}
		if !ok {
			out.Note = i18n.T("Senzor teď nedává použitelnou hodnotu. Doplňte stav ručně (value).")
		}
	default:
		return out, domain.ErrInvalid.WithMessage(i18n.T("Zadejte value, nebo from_home."))
	}
	c.Touch(Kind, a.ID, o.SpaceID)
	if err := core.Event(ctx, c, a.ID, "reading", map[string]any{"metric": metric}); err != nil {
		return out, err
	}
	if out.Current, err = latest(ctx, c, a.ID, metric); err != nil {
		return out, err
	}
	return out, checkAsset(ctx, c, a.ID)
}
