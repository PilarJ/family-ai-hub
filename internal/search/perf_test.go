package search_test

import (
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"familyhub/internal/czech"
	"familyhub/internal/domain"
	"familyhub/internal/search"

	"github.com/jackc/pgx/v5"
)

// 10 000 notes and 1 000 tasks, four adults searching at once. Run with
// GOMAXPROCS=2 and a two-CPU database to repeat the target machine.
// The limits are judged only with HUB_TEST_PERF=1, when nothing else runs:
// "go test ./..." has the other packages load the same database meanwhile.
func TestPerformance(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode")
	}
	w := newWorld(t)
	rng := rand.New(rand.NewPCG(1, 2))
	common := strings.Fields(`sobota neděle výlet dárek nákup škola lékař termín oběd večeře zahrada auto kolo pes kočka
		babička děda narozeniny svátek dovolená vlak autobus hrad les rybník chata plavání kroužek úkol faktura pojištění
		bojler topení voda elektřina baterie klíče pošta balík kino divadlo koncert trénink běh`)
	// Thousands of rarer words (names, places, typos in notes) so that the
	// matcher cannot live on a handful of repeated ones.
	syllables := strings.Fields(`ka lo mi nu ra se ti vo za pe du ho je ky ma no pi ru ša če`)
	rare := make([]string, 8000)
	for i := range rare {
		for range 2 + rng.IntN(3) {
			rare[i] += syllables[rng.IntN(len(syllables))]
		}
	}
	text := func() string {
		words := make([]string, 8+rng.IntN(25))
		for i := range words {
			if rng.IntN(5) == 0 {
				words[i] = rare[rng.IntN(len(rare))]
			} else {
				words[i] = common[rng.IntN(len(common))]
			}
		}
		return strings.Join(words, " ")
	}

	names := []string{"adam", "bara", "cyril", "dana"}
	for _, name := range names[2:] {
		// Two more adults of the same family.
		adam := w.ids["adam"]
		id := &domain.Identity{ConnectionKind: domain.ConnSession,
			Principal: domain.Principal{Name: name, DisplayName: name, Profile: domain.ProfileAdult}}
		w.must(w.pool.QueryRow(ctx, `INSERT INTO principals(kind,profile,name,display_name) VALUES('human','adult',$1,$1) RETURNING id`,
			name).Scan(&id.Principal.ID))
		own := domain.Space{Kind: domain.SpacePrivate, Slug: "private:" + name}
		w.must(w.pool.QueryRow(ctx, `INSERT INTO spaces(kind,slug,name) VALUES('private',$1,$1) RETURNING id`, own.Slug).Scan(&own.ID))
		id.Access = []domain.Access{{Space: own, Role: domain.RoleOwner}}
		for _, a := range adam.Access {
			if a.Space.Slug == "family" {
				id.Access = append(id.Access, a)
			}
		}
		for _, a := range id.Access {
			_, err := w.pool.Exec(ctx, `INSERT INTO memberships(space_id,principal_id,role) VALUES($1,$2,$3)`,
				a.Space.ID, id.Principal.ID, a.Role)
			w.must(err)
		}
		w.ids[name] = id
	}

	// Half of everything is shared, the rest is split among the private spaces.
	owner := func() (string, string) {
		id := w.ids[names[rng.IntN(len(names))]]
		shared := rng.IntN(2) == 0
		for _, a := range id.Access {
			if (a.Space.Slug == "family") == shared {
				return a.Space.ID, id.Principal.ID
			}
		}
		panic("no space")
	}
	const notes, jobs = 10000, 1000
	var rows [][]any
	for i := range notes {
		space, author := owner()
		s := text()
		rows = append(rows, []any{space, author, s, czech.Vector(s), czech.Index(s), time.Now().Add(-time.Duration(i) * time.Minute)})
	}
	_, err := w.pool.CopyFrom(ctx, pgx.Identifier{"memories"}, []string{"space_id", "author_id", "text", "search", "words", "updated_at"},
		pgx.CopyFromSlice(len(rows), func(i int) ([]any, error) {
			r := slices.Clone(rows[i])
			r[3] = "'" + strings.Join(r[3].([]string), "' '") + "'"
			return r, nil
		}))
	w.must(err)
	for i := range jobs {
		space, author := owner()
		s := text()
		_, err := w.pool.Exec(ctx, `INSERT INTO tasks(space_id,requester_id,type,queue,target,instruction,words,idempotency_key,request_hash,deadline)
			VALUES($1,$2,'text.summarize','text','text',$3,$4,$5,''::bytea,now()+interval '1 day')`,
			space, author, s, czech.Index(s), fmt.Sprint("k", i))
		w.must(err)
	}
	_, err = w.pool.Exec(ctx, `VACUUM ANALYZE`)
	w.must(err)

	// What is typed: growing beginnings, typos, several words, nothing found.
	queries := []string{"vý", "výl", "výlet", "vylte", "dovolenna", "narozeniyn babička", "lékař termín úkol faktura voda",
		"neexistující slovo", "kalomi", "dárek na", "pojištěni aut", "xq"}
	measure := func(label string, limit time.Duration, run func(id *domain.Identity, q string) error) {
		var mu sync.Mutex
		var took []time.Duration
		var wg sync.WaitGroup
		for _, name := range names {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for n := range 10 * len(queries) {
					start := time.Now()
					err := run(w.ids[name], queries[n%len(queries)])
					d := time.Since(start)
					mu.Lock()
					took = append(took, d)
					mu.Unlock()
					if err != nil {
						t.Error(err)
						return
					}
				}
			}()
		}
		wg.Wait()
		slices.Sort(took)
		p50, p95 := took[len(took)/2], took[len(took)*95/100]
		t.Logf("%s, %d calls, 4 at once: p50 %v p95 %v max %v", label, len(took), p50, p95, took[len(took)-1])
		if os.Getenv("HUB_TEST_PERF") == "1" && p95 > limit {
			t.Errorf("%s: p95 %v exceeds %v", label, p95, limit)
		}
	}
	measure("memory_search", 150*time.Millisecond, func(id *domain.Identity, q string) error {
		_, err := w.notes.Search(ctx, id, domain.MemoryQuery{Text: q})
		return err
	})
	measure("search while typing", 100*time.Millisecond, func(id *domain.Identity, q string) error {
		_, err := search.Find(ctx, id, domain.SearchQuery{Text: q}, w.notes, w.queue)
		return err
	})
}
