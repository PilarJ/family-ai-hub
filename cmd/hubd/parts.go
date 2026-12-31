package main

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/settings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// partsSource tells which optional parts are on. Until the owner chooses on the
// Části Hubu page, a part is on when it is in use. A broken choice keeps the
// last good one.
// connected asks the adapter about Home Assistant; nil where there is none.
func partsSource(dir settings.Dir, pool *pgxpool.Pool, demo bool, every time.Duration,
	connected func(context.Context) (bool, error)) func(context.Context) domain.Parts {
	// A code node or a task for one means the studio is in use.
	studio := newLastKnown(every, func(ctx context.Context) (used bool, err error) {
		err = pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM nodes WHERE revoked_at IS NULL AND 'code'=ANY(queues))
			OR EXISTS(SELECT 1 FROM tasks WHERE type=$1)`, domain.TaskCodePropose).Scan(&used)
		return used, err
	})
	// While the adapter does not answer, its last answer counts.
	wasConnected := false
	cached := settings.NewCached("parts", every, func() (domain.Parts, error) {
		parts, chosen, err := dir.Parts()
		if err != nil {
			return parts, err
		}
		// The company part is what the host runs, chosen here or not. host/ is
		// mounted in api only; the other services follow the choice.
		company, known, err := dir.Company(time.Now())
		if err != nil {
			return parts, err
		}
		if chosen {
			if known {
				parts.Company = company
			}
			return parts, nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		entities, err := dir.Entities()
		if err != nil {
			return parts, err
		}
		parts.Home = demo || len(entities) > 0
		if !parts.Home && connected != nil {
			if now, err := connected(ctx); err == nil {
				wasConnected = now
			}
			parts.Home = wasConnected
		}
		parts.Studio = studio.get() || demo
		parts.Company = company
		return parts, nil
	})
	// The part "mcp" never keeps the last good value: what cannot be read is off,
	// as it is for the containers.
	mcp := settings.NewCached("parts.mcp", every, func() (bool, error) { return dir.MCPOn(), nil })
	return func(context.Context) domain.Parts {
		parts := cached.Get()
		parts.MCP = mcp.Get()
		return parts
	}
}

// lastKnown is an answer of the database for callers who may hold a connection
// inside a transaction and so must not wait for another one. It is read once at
// the start; later a reader gets the last answer and, when that is older than
// every, one run in the background refreshes it.
type lastKnown struct {
	every time.Duration
	load  func(context.Context) (bool, error)

	mu      sync.Mutex
	value   bool
	at      time.Time
	running bool
}

func newLastKnown(every time.Duration, load func(context.Context) (bool, error)) *lastKnown {
	l := &lastKnown{every: every, load: load, running: true}
	l.refresh()
	return l
}

func (l *lastKnown) refresh() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	value, err := l.load(ctx)
	l.mu.Lock()
	defer l.mu.Unlock()
	if err != nil {
		slog.Warn("whether the studio is in use cannot be read, keeping the last answer", "err", err)
	} else {
		l.value = value
	}
	l.at, l.running = time.Now(), false
}

func (l *lastKnown) get() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.running && time.Since(l.at) >= l.every {
		l.running = true
		go l.refresh()
	}
	return l.value
}

var errPartOff = domain.ErrForbidden.WithMessage(i18n.T("Tato část Hubu je vypnutá. Vlastník ji zapne v Nastavení, Části Hubu."))

// partTasks and partHome refuse what belongs to a part that is off, for the
// web, REST and MCP alike. This is on top of the checks of the services.
type partTasks struct {
	domain.Tasks
	parts func(context.Context) domain.Parts
}

func (p partTasks) Create(ctx context.Context, id *domain.Identity, in domain.TaskInput) (domain.Task, bool, error) {
	if !p.parts(ctx).TaskTypeOn(in.Type) {
		return domain.Task{}, false, errPartOff
	}
	return p.Tasks.Create(ctx, id, in)
}

type partHome struct {
	domain.Home
	parts func(context.Context) domain.Parts
}

var errHomeOff = domain.ErrNotFound.WithMessage(i18n.T("Domácnost je v tomto Hubu vypnutá."))

func (p partHome) Read(ctx context.Context, id *domain.Identity, alias string) (domain.HomeState, error) {
	if !p.parts(ctx).Home {
		return domain.HomeState{}, errHomeOff
	}
	return p.Home.Read(ctx, id, alias)
}

func (p partHome) Aliases(ctx context.Context, id *domain.Identity) ([]domain.HomeState, error) {
	if !p.parts(ctx).Home {
		return nil, errHomeOff
	}
	return p.Home.Aliases(ctx, id)
}

// Matches passes the search on: the wrapper must not hide that tasks can be
// searched.
func (p partTasks) Matches(ctx context.Context, id *domain.Identity, q domain.SearchQuery) ([]domain.SearchHit, error) {
	source, ok := p.Tasks.(domain.SearchSource)
	if !ok {
		return nil, nil
	}
	return source.Matches(ctx, id, q)
}
