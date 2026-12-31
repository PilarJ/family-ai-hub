package home

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type ServiceConfig struct {
	Pool       *pgxpool.Pool
	AdapterURL string
	AdapterKey string
	// Live returns the configured entities; it is asked on every use. Nil
	// means none.
	Live func() []Entity
	// Announce, when set, lets the public process ask for refreshed values only
	// while it returns true.
	Announce func() bool
	Demo     bool
	// CacheMaxAge applies to a Service without an adapter; 0 means the default.
	CacheMaxAge time.Duration
}

// Service implements domain.Home.
type Service struct {
	cfg  ServiceConfig
	http *http.Client
}

var _ domain.Home = (*Service)(nil)

func NewService(cfg ServiceConfig) *Service {
	cfg.AdapterURL = strings.TrimRight(cfg.AdapterURL, "/")
	if cfg.CacheMaxAge <= 0 {
		cfg.CacheMaxAge = CacheMaxAge(DefaultRefreshInterval)
	}
	return &Service{cfg: cfg, http: &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (s *Service) entities() []Entity {
	if s.cfg.Live == nil {
		return nil
	}
	return s.cfg.Live()
}

// visible returns the entities the caller may read: any role in the home space.
// The shared microphone has no home role (identity allows it the voice role in
// the family space only) and sees voice_allowed aliases, nothing else.
func (s *Service) visible(id *domain.Identity) []Entity {
	if id == nil {
		return nil
	}
	isVoice := id.Principal.Profile == domain.ProfileVoice
	if !slices.ContainsFunc(id.Access, func(a domain.Access) bool {
		return (a.Space.Kind == domain.SpaceHome && domain.ValidRole(domain.SpaceHome, a.Role)) ||
			(isVoice && a.Space.Kind == domain.SpaceFamily && a.Role == domain.RoleVoice)
	}) {
		return nil
	}
	if !isVoice {
		return s.entities()
	}
	var out []Entity
	for _, e := range s.entities() {
		if e.VoiceAllowed {
			out = append(out, e)
		}
	}
	return out
}

func (s *Service) Aliases(_ context.Context, id *domain.Identity) ([]domain.HomeState, error) {
	var out []domain.HomeState
	for _, e := range s.visible(id) {
		out = append(out, domain.HomeState{Alias: e.Alias, Label: e.Label, Unit: e.Unit, Demo: s.cfg.Demo})
	}
	return out, nil
}

// Querier is a transaction the caller already holds.
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

type uncachedKey struct{}

// Uncached marks reads made within a computation: a live value is not stored,
// and a stored one is read through tx, so no second connection is taken. It
// travels in the context to pass through whatever wraps the Service.
func Uncached(ctx context.Context, tx Querier) context.Context {
	return context.WithValue(ctx, uncachedKey{}, tx)
}

// Read returns the live value, or the last known one marked Stale. Without an
// adapter (public listener) it returns the value the private process stored,
// Stale once that is older than CacheMaxAge. Rights are checked here, at every
// read; refreshing the table grants nothing.
func (s *Service) Read(ctx context.Context, id *domain.Identity, alias string) (domain.HomeState, error) {
	list := s.visible(id)
	i := slices.IndexFunc(list, func(e Entity) bool { return e.Alias == alias })
	if i < 0 {
		return domain.HomeState{}, domain.ErrNotFound
	}
	e := list[i]
	state := domain.HomeState{Alias: e.Alias, Label: e.Label, Demo: s.cfg.Demo}

	tx, uncached := ctx.Value(uncachedKey{}).(Querier)
	if !uncached {
		tx = s.cfg.Pool
	}
	live := s.cfg.AdapterURL != ""
	var r reading
	var err error
	if live {
		r, err = s.fetch(ctx, e)
		if errors.Is(err, errNotConnected) {
			return domain.HomeState{}, domain.ErrUnavailable.WithMessage(i18n.T("Home Assistant není připojen."))
		}
		if err != nil {
			slog.WarnContext(ctx, "home adapter read failed", "alias", e.Alias, "err", err)
			live = false
		}
	}
	if live {
		state.Value, state.Unit, state.MeasuredAt, state.FetchedAt = r.Value, r.Unit, r.MeasuredAt.UTC(), time.Now().UTC()
		state.Series = r.Series
		// Keeping the value is for the next outage; failing to do so must not hide this one.
		if !uncached {
			if err := s.store(ctx, e, r, state.FetchedAt); err != nil {
				slog.WarnContext(ctx, "home state not stored", "alias", e.Alias, "err", err)
			}
		}
	} else {
		var series []byte
		var source string
		err := tx.QueryRow(ctx, `SELECT value, unit, measured_at, fetched_at, series, series_source FROM home_states WHERE alias=$1 AND entity_id=$2`,
			e.Alias, e.EntityID).
			Scan(&state.Value, &state.Unit, &state.MeasuredAt, &state.FetchedAt, &series, &source)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.HomeState{}, domain.ErrUnavailable.WithMessage(i18n.T("Domácnost je nedostupná a žádná dřívější hodnota není k dispozici."))
		}
		if err != nil {
			return domain.HomeState{}, err
		}
		state.MeasuredAt, state.FetchedAt = state.MeasuredAt.UTC(), state.FetchedAt.UTC()
		// The entity may be the same and the attribute mapped on it another.
		if source == e.source() {
			state.Series = series
		}
		state.Stale = s.cfg.AdapterURL != "" || time.Since(state.FetchedAt) > s.cfg.CacheMaxAge
	}
	if e.Unit != "" {
		state.Unit = e.Unit
	}
	if e.StaleAfter > 0 && time.Since(state.MeasuredAt) > time.Duration(e.StaleAfter) {
		state.Stale = true
	}
	return state, nil
}

func (s *Service) fetch(ctx context.Context, e Entity) (reading, error) {
	var r reading
	res, err := s.get(ctx, "/entities/"+url.PathEscape(e.Alias))
	if err != nil {
		return r, err
	}
	defer res.Body.Close()
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<18)).Decode(&r); err != nil {
		return r, err
	}
	if r.Alias != e.Alias || r.MeasuredAt.IsZero() {
		return r, errors.New("adapter returned an incomplete reading")
	}
	if r.Source != e.source() {
		return r, errors.New("adapter maps the alias to another entity")
	}
	return r, nil
}
