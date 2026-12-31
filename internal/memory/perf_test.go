package memory

import (
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"familyhub/internal/czech"
	"familyhub/internal/domain"

	"github.com/jackc/pgx/v5"
)

// The limits are judged only with HUB_TEST_PERF=1, when nothing else runs:
// "go test ./..." has the other packages load the same database meanwhile.
func TestSearchPerformance10k(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode")
	}
	w := newWorld(t)
	words := strings.Fields(`sobota neděle výlet dárek nákup škola lékař termín oběd večeře zahrada auto kolo pes kočka
		babička děda narozeniny svátek dovolená vlak autobus hrad les rybník chata plavání kroužek úkol faktura pojištění
		bojler topení voda elektřina baterie klíče pošta balík kino divadlo koncert trénink běh`)
	rng := rand.New(rand.NewPCG(1, 2))
	var spaces, authors []string
	for _, who := range []string{"adam", "eva"} {
		id := w.id(who)
		for _, name := range []string{"private", "family", "parents"} {
			a, err := id.ResolveSpace(name)
			if err != nil {
				t.Fatal(err)
			}
			spaces, authors = append(spaces, a.Space.ID), append(authors, id.Principal.ID)
		}
	}
	const notes = 10000
	i := 0
	_, err := w.pool.CopyFrom(w.ctx, pgx.Identifier{"memories"}, []string{"space_id", "author_id", "text", "updated_at"},
		pgx.CopyFromFunc(func() ([]any, error) {
			if i == notes {
				return nil, nil
			}
			i++
			text := make([]string, 8+rng.IntN(25))
			for k := range text {
				text[k] = words[rng.IntN(len(words))]
			}
			n := rng.IntN(len(spaces))
			return []any{spaces[n], authors[n], strings.Join(text, " "), time.Now().Add(-time.Duration(i) * time.Minute)}, nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	// Vectors computed by the application, as Save does.
	rows, err := w.pool.Query(w.ctx, `SELECT id, text FROM memories`)
	if err != nil {
		t.Fatal(err)
	}
	var batch pgx.Batch
	var mid, text string
	if _, err := pgx.ForEachRow(rows, []any{&mid, &text}, func() error {
		batch.Queue(`UPDATE memories SET search=array_to_tsvector($2::text[]), words=$3 WHERE id=$1`,
			mid, czech.Vector(text), czech.Index(text))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.pool.SendBatch(w.ctx, &batch).Close(); err != nil {
		t.Fatal(err)
	}
	w.exec(`VACUUM ANALYZE memories`)

	id := w.id("adam")
	queries := []string{"", "výlet v sobotu", "dárek narozeniny babička", "bojler", "boj", "bojlre", "lékař termín úkol faktura voda", "neexistující"}
	for _, q := range queries {
		var took []time.Duration
		var cursor string
		for n := range 40 {
			start := time.Now()
			p, err := w.s.Search(w.ctx, id, domain.MemoryQuery{Text: q, Cursor: cursor})
			took = append(took, time.Since(start))
			if err != nil {
				t.Fatal(err)
			}
			if cursor = p.NextCursor; n%3 == 2 {
				cursor = ""
			}
		}
		slices.Sort(took)
		p50, p95 := took[len(took)/2], took[len(took)*95/100]
		t.Logf("query %q: p50 %v p95 %v max %v", q, p50, p95, took[len(took)-1])
		if os.Getenv("HUB_TEST_PERF") == "1" && p95 > 150*time.Millisecond {
			t.Errorf("query %q: p95 %v exceeds 150 ms", q, p95)
		}
	}

	// The queries behind a search: the words of the visible rows (the whole
	// visible set, here most of the table), then the rows of one page. A caller
	// who sees little is served by the index on the space.
	sql, args := candidateSQL(newScope(w.id("cizi")), "")
	explain(w, sql, args)
	sql, args = candidateSQL(newScope(id), "")
	explain(w, sql, args)
	page, err := w.s.Search(w.ctx, id, domain.MemoryQuery{Text: "bojler"})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range page.Items {
		ids = append(ids, m.ID)
	}
	sql, args = pageSQL(newScope(id), ids)
	explain(w, sql, args)
}

func explain(w *world, sql string, args []any) {
	w.t.Helper()
	plan, err := w.pool.Query(w.ctx, "EXPLAIN (ANALYZE, BUFFERS) "+sql, args...)
	if err != nil {
		w.t.Fatal(err)
	}
	lines, err := pgx.CollectRows(plan, pgx.RowTo[string])
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Log("\n" + strings.Join(lines, "\n"))
}
