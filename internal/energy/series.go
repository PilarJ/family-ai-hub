// Normalisation of what Home Assistant reports: units, signs, currency, zone and
// the real length of intervals. Pure functions.
package energy

import (
	"cmp"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"familyhub/internal/i18n"
)

// Point is a value valid from From to To. Power is kW, a price CZK/kWh.
type Point struct {
	From, To time.Time
	V        float64
}

var (
	errNoList   = errors.New(i18n.T("chybí seznam hodnot v atributu"))
	errFormat   = errors.New(i18n.T("seznam hodnot má neznámý tvar"))
	errNoZone   = errors.New(i18n.T("časy v seznamu nemají časové pásmo"))
	errInterval = errors.New(i18n.T("nejde určit délku intervalů"))
	errUnit     = errors.New(i18n.T("neznámá jednotka"))
	errRate     = errors.New(i18n.T("chybí kurz CZK/EUR"))
	errOverlap  = errors.New(i18n.T("intervaly v seznamu se překrývají a liší, nevím, který platí"))
)

var valueKeys = []string{"value", "price", "pv_estimate", "watts"}

func parseTime(s string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04Z07:00", "2006-01-02 15:04:05Z07:00"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, errNoZone
}

func number(v any) (float64, bool) {
	f, ok := v.(float64)
	if s, isText := v.(string); isText {
		var err error
		f, err = strconv.ParseFloat(s, 64)
		ok = err == nil
	}
	return f, ok && !math.IsNaN(f) && !math.IsInf(f, 0)
}

// ParseSeries reads {"time": value, ...} or [{"start": time, "end": time,
// "value": value}, ...]. key names the value where it is none of the usual ones.
// An interval without an end lasts to the next one, at most the usual step of
// the list, so that a gap stays a gap. A row whose value is not a number is a
// hole: it is left out, but its time still tells the step and ends the one before.
// The intervals returned share no time: the same one twice counts once, others
// that overlap make the list unusable.
func ParseSeries(raw []byte, key string) ([]Point, error) {
	if len(raw) == 0 {
		return nil, errNoList
	}
	var points []Point
	var marks []time.Time // the beginning of every row, with a value or not
	var byTime map[string]any
	if err := json.Unmarshal(raw, &byTime); err == nil {
		for k, v := range byTime {
			t, err := parseTime(k)
			if err != nil {
				return nil, err
			}
			marks = append(marks, t)
			if f, ok := number(v); ok {
				points = append(points, Point{From: t, V: f})
			}
		}
	} else {
		var list []map[string]any
		if err := json.Unmarshal(raw, &list); err != nil {
			return nil, errFormat
		}
		keys := valueKeys
		if key != "" {
			keys = []string{key}
		}
		for _, item := range list {
			var p Point
			var ok bool
			for _, k := range []string{"start", "from", "period_start", "datetime", "time"} {
				if s, is := item[k].(string); is {
					t, err := parseTime(s)
					if err != nil {
						return nil, err
					}
					p.From = t
					break
				}
			}
			for _, k := range []string{"end", "to"} {
				if s, is := item[k].(string); is {
					t, err := parseTime(s)
					if err != nil {
						return nil, err
					}
					p.To = t
					break
				}
			}
			for _, k := range keys {
				if p.V, ok = number(item[k]); ok {
					break
				}
			}
			if !p.From.IsZero() {
				marks = append(marks, p.From)
			}
			if !p.From.IsZero() && ok {
				points = append(points, p)
			}
		}
	}
	if len(points) == 0 {
		return nil, errFormat
	}
	slices.SortFunc(points, func(a, b Point) int { return cmp.Or(a.From.Compare(b.From), a.To.Compare(b.To), cmp.Compare(a.V, b.V)) })
	points = slices.CompactFunc(points, func(a, b Point) bool { return a.From.Equal(b.From) && a.To.Equal(b.To) && a.V == b.V })
	slices.SortFunc(marks, time.Time.Compare)
	usual := time.Duration(0)
	for i := 1; i < len(marks); i++ {
		if d := marks[i].Sub(marks[i-1]); d > 0 && (usual == 0 || d < usual) {
			usual = d
		}
	}
	for i := range points {
		// Checked before the ends are filled in, which would hide one of the two.
		if i > 0 && (points[i].From.Equal(points[i-1].From) || points[i].From.Before(points[i-1].To)) {
			return nil, errOverlap
		}
		if points[i].To.After(points[i].From) {
			continue
		}
		if usual == 0 || usual > time.Hour {
			return nil, errInterval
		}
		points[i].To = points[i].From.Add(usual)
		next, found := slices.BinarySearchFunc(marks, points[i].From, time.Time.Compare)
		for found && next < len(marks) && !marks[next].After(points[i].From) {
			next++
		}
		if next < len(marks) && marks[next].Before(points[i].To) {
			points[i].To = marks[next]
		}
	}
	return points, nil
}

func unitKey(u string) string {
	return strings.ReplaceAll(strings.ReplaceAll(strings.ToLower(u), " ", ""), "kč", "czk")
}

// Power converts to kW. hours is the length of the interval, needed for energy;
// volts for a current.
func Power(v float64, unit string, hours, volts float64) (float64, error) {
	switch unitKey(unit) {
	case "w":
		return v / 1000, nil
	case "kw":
		return v, nil
	case "wh":
		if hours > 0 {
			return v / 1000 / hours, nil
		}
	case "kwh":
		if hours > 0 {
			return v / hours, nil
		}
	case "a":
		if volts > 0 {
			return v * volts / 1000, nil
		}
	}
	return 0, errUnit
}

// Price converts to CZK/kWh. rate is CZK for one EUR; 0 = not given.
func Price(v float64, unit string, rate float64) (float64, error) {
	u := unitKey(unit)
	currency, per, _ := strings.Cut(u, "/")
	switch per {
	case "kwh":
	case "mwh":
		v /= 1000
	default:
		return 0, errUnit
	}
	switch currency {
	case "czk":
		return v, nil
	case "eur", "€":
		if rate <= 0 {
			return 0, errRate
		}
		return v * rate, nil
	}
	return 0, errUnit
}
