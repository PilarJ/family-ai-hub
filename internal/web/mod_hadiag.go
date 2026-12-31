package web

// What the bridge to Home Assistant can really read right now. Only the names
// the owner chose are looked at; nothing is guessed from similar names.

import (
	"context"
	"log/slog"
	"time"

	"familyhub/internal/i18n"
)

type haAlias struct {
	Alias, Label, EntityID string
	Status                 string // what the live catalogue says
	Bad                    bool
	Value                  string // live
	Measured, Fetched      *time.Time
}

type haDiag struct {
	Aliases []haAlias
	Silent  bool       // Home Assistant did not answer the catalogue
	Last    *time.Time // newest reading the Hub has stored
}

func (u *UI) haDiagnostics(ctx context.Context) *haDiag {
	chosen, err := u.cfg.Settings.Entities()
	if err != nil {
		slog.ErrorContext(ctx, "settings", "err", err)
		return nil
	}
	d := &haDiag{}
	live := map[string]struct{ state, unit string }{}
	catalog, err := u.cfg.HomeAdmin.Catalog(ctx)
	if err != nil {
		d.Silent = true
	}
	for _, e := range catalog {
		live[e.ID] = struct{ state, unit string }{e.State, e.Unit}
	}
	measured, fetched := u.storedReadings(ctx)
	for _, e := range chosen {
		a := haAlias{Alias: e.Alias, Label: e.Label, EntityID: e.EntityID}
		if t, ok := measured[e.Alias+" "+e.EntityID]; ok {
			a.Measured = &t
		}
		if t, ok := fetched[e.Alias+" "+e.EntityID]; ok {
			a.Fetched = &t
			if d.Last == nil || t.After(*d.Last) {
				d.Last = &t
			}
		}
		now, found := live[e.EntityID]
		switch {
		case d.Silent:
			a.Status, a.Bad = i18n.T("neznámý stav"), true
		case !found:
			a.Status, a.Bad = i18n.T("v Home Assistantu není"), true
		case now.state == "unavailable" || now.state == "unknown" || now.state == "":
			a.Status, a.Bad = i18n.T("teď nedostupná"), true
		default:
			unit := e.Unit
			if unit == "" {
				unit = now.unit
			}
			a.Status, a.Value = i18n.T("dostupná"), now.state+" "+unit
		}
		d.Aliases = append(d.Aliases, a)
	}
	return d
}

// storedReadings are the last measurements the Hub kept, by alias and entity.
func (u *UI) storedReadings(ctx context.Context) (measured, fetched map[string]time.Time) {
	measured, fetched = map[string]time.Time{}, map[string]time.Time{}
	if u.cfg.Pool == nil {
		return measured, fetched
	}
	rows, err := u.cfg.Pool.Query(ctx, `SELECT alias||' '||entity_id, measured_at, fetched_at FROM home_states`)
	if err != nil {
		slog.WarnContext(ctx, "home readings", "err", err)
		return measured, fetched
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var m, f time.Time
		if err := rows.Scan(&key, &m, &f); err != nil {
			slog.WarnContext(ctx, "home readings", "err", err)
			break
		}
		measured[key], fetched[key] = m, f
	}
	return measured, fetched
}
