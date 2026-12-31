package memory

import (
	"slices"
	"testing"
	"time"

	"familyhub/internal/domain"
)

func TestSearchPrefixAndTypo(t *testing.T) {
	w := newWorld(t)
	w.save("adam", "family", trip)
	for _, q := range []string{"karl", "Karlš", "karlstein", "vyelt", "jedme"} {
		same(t, w.search("eva", domain.MemoryQuery{Text: q}), trip)
	}
	for _, q := range []string{"zzzz", "kxrlx", "k"} {
		same(t, w.search("eva", domain.MemoryQuery{Text: q}))
	}
}

func TestSearchRankingAndPaging(t *testing.T) {
	w := newWorld(t)
	// Saved from the weakest match on, so recency alone would reverse the order.
	typo := w.save("adam", "family", "Balon na zahradě.").Text
	exactOnly := w.save("adam", "family", "Balkon zamést.").Text
	prefix := w.save("adam", "family", "Balkonek na jih.").Text
	both := w.save("adam", "family", "Opravit balkon před zimou.").Text
	want := []string{both, exactOnly, prefix, typo}

	q := domain.MemoryQuery{Text: "opravit balkon", Limit: 1}
	got := []string{}
	for range 10 {
		p, err := w.s.Search(w.ctx, w.id("eva"), q)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range p.Items {
			got = append(got, m.Text)
		}
		if q.Cursor = p.NextCursor; q.Cursor == "" {
			break
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("two words: %q", got)
	}
	if got := w.search("eva", domain.MemoryQuery{Text: "balkon"}); !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// Another person's private words must not change anything the caller can
// observe: results, order, cursor or errors.
func TestFuzzySearchDoesNotLeak(t *testing.T) {
	w := newWorld(t)
	w.save("adam", "family", trip)
	w.save("adam", "family", "Nákup na víkend.")
	queries := []string{"", "na", "náuš", "nausnice", "nausince", "balon", "balonem", "tajn", "heslo", "evu",
		"'); DROP TABLE memories;--", "náuš:*", "a|b&!c", "%_\\", "vyl <-> sob", "výlet", "nákup"}
	observe := func(who string) []domain.MemoryPage {
		out := []domain.MemoryPage{}
		for _, q := range queries {
			p, err := w.s.Search(w.ctx, w.id(who), domain.MemoryQuery{Text: q, Limit: 1})
			if err != nil {
				t.Fatalf("%s %q: %v", who, q, err)
			}
			out = append(out, p)
		}
		return out
	}
	others := []string{"eva", "baruska", "cizi", "mic"}
	before := map[string][]domain.MemoryPage{}
	for _, who := range others {
		before[who] = observe(who)
	}
	unchanged := func(who []string, after string) {
		for _, name := range who {
			now := observe(name)
			for i, q := range queries {
				if !equalPage(before[name][i], now[i]) {
					t.Errorf("%s: %s sees a difference for %q: %+v != %+v", after, name, q, before[name][i], now[i])
				}
			}
		}
	}
	w.save("adam", "", gift)
	w.save("adam", "", "Tajné heslo: náušnice balón výlet nákup.")
	unchanged(others, "private notes")
	// The other parent does read the parents space; a child and a stranger do not.
	w.save("adam", "parents", "Náušnice pro Evu schované, nákup tajný.")
	unchanged(others[1:], "parents note")
	for _, q := range []string{"náuš", "nausince", "balonem", "tajn", "heslo"} {
		for _, text := range w.search("eva", domain.MemoryQuery{Text: q}) {
			if text == gift || text == "Tajné heslo: náušnice balón výlet nákup." {
				t.Errorf("eva reads a private note with %q", q)
			}
		}
	}
	// The voice identity reads only what was published for it.
	same(t, w.search("mic", domain.MemoryQuery{Text: "vyl"}))
}

func equalPage(a, b domain.MemoryPage) bool {
	ids := func(p domain.MemoryPage) (out []string) {
		for _, m := range p.Items {
			out = append(out, m.ID)
		}
		return out
	}
	// The cursor is bound to the query and holds the key of the last record.
	return slices.Equal(ids(a), ids(b)) && a.NextCursor == b.NextCursor
}

// Release 1.0.0 runs on the new schema after a rollback: it writes no words and
// its updates must not leave the words of the old text behind.
func TestRowsWrittenByOldBinaries(t *testing.T) {
	w := newWorld(t)
	id := w.id("adam")
	m := w.save("adam", "family", "Koupit rohlíky.")
	var newID string
	if err := w.pool.QueryRow(w.ctx, `INSERT INTO memories(space_id,author_id,text,search)
		VALUES($1,$2,'Zalít muškáty.', array_to_tsvector('{muskat,zalit}'::text[])) RETURNING id`,
		m.SpaceID, id.Principal.ID).Scan(&newID); err != nil {
		t.Fatal(err)
	}
	same(t, w.search("adam", domain.MemoryQuery{Text: "muskty"}), "Zalít muškáty.")
	same(t, w.search("adam", domain.MemoryQuery{Text: "rohl"}), "Koupit rohlíky.")

	w.exec(`UPDATE memories SET text='Koupit chleba.', search=array_to_tsvector('{chleb,koupit}'::text[]),
		version=version+1, updated_at=now() WHERE id=$1`, m.ID)
	same(t, w.search("adam", domain.MemoryQuery{Text: "rohl"}))
	same(t, w.search("adam", domain.MemoryQuery{Text: "chle"}), "Koupit chleba.")

	// Deleting by an old binary empties the text; no words may stay on disk.
	text := "Nový text."
	if _, err := w.s.Update(w.ctx, id, m.ID, domain.MemoryPatch{Version: 2, Text: &text}); err != nil {
		t.Fatal(err)
	}
	w.exec(`UPDATE memories SET text='', source='', search=''::tsvector, deleted_at=now() WHERE id=$1`, m.ID)
	var words *string
	if err := w.pool.QueryRow(w.ctx, `SELECT words FROM memories WHERE id=$1`, m.ID).Scan(&words); err != nil {
		t.Fatal(err)
	}
	if words != nil {
		t.Fatalf("words of a deleted record: %q", *words)
	}
}

func TestWordsFollowTheRecord(t *testing.T) {
	w := newWorld(t)
	id := w.id("adam")
	m := w.save("adam", "", "Koupit rohlíky.")
	words := func() (s *string) {
		if err := w.pool.QueryRow(w.ctx, `SELECT words FROM memories WHERE id=$1`, m.ID).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if got := words(); got == nil || *got != "koupit rohliky" {
		t.Fatalf("after save: %v", got)
	}
	text := "Koupit chleba."
	if _, err := w.s.Update(w.ctx, id, m.ID, domain.MemoryPatch{Version: 1, Text: &text}); err != nil {
		t.Fatal(err)
	}
	if got := words(); got == nil || *got != "chleba koupit" {
		t.Fatalf("after update: %v", got)
	}
	until := time.Now().Add(time.Hour)
	if _, err := w.s.Update(w.ctx, id, m.ID, domain.MemoryPatch{Version: 2, ValidUntil: &until}); err != nil {
		t.Fatal(err)
	}
	if got := words(); got == nil || *got != "chleba koupit" {
		t.Fatalf("after an update without text: %v", got)
	}
	if err := w.s.Delete(w.ctx, id, m.ID, 3); err != nil {
		t.Fatal(err)
	}
	if got := words(); got != nil {
		t.Fatalf("after delete: %q", *got)
	}
}
