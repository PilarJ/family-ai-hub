package httpapi

import (
	"context"
	"strings"
	"testing"

	"familyhub/internal/domain"
)

type searchableMemories struct {
	*fakeMemories
	got []domain.SearchQuery
}

func (s *searchableMemories) Matches(_ context.Context, _ *domain.Identity, q domain.SearchQuery) ([]domain.SearchHit, error) {
	s.got = append(s.got, q)
	return []domain.SearchHit{{Kind: domain.HitMemory, ID: "m1", Space: "family", Text: "Výlet", Score: 1}}, nil
}

func TestQuickSearchRoute(t *testing.T) {
	h := newHub()
	memories := &searchableMemories{fakeMemories: h.memories}
	h.deps.Memories = memories
	api := NewPrivate(h.deps)

	rec := do(api, "GET", "/v1/search?q=vyl&limit=5", "adam", "")
	if rec.Code != 200 || rec.Body.String() != `{"items":[{"kind":"memory","id":"m1","space":"family","text":"Výlet","at":"0001-01-01T00:00:00Z"}]}`+"\n" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if len(memories.got) != 1 || memories.got[0] != (domain.SearchQuery{Text: "vyl", Limit: 5}) {
		t.Fatalf("query: %+v", memories.got)
	}
	for _, bad := range []string{"limit=0", "limit=21", "limit=x", "space=family", "q=a&q=b", "q=%00", "q=" + strings.Repeat("a", 201)} {
		if rec := do(api, "GET", "/v1/search?"+bad, "adam", ""); rec.Code != 400 {
			t.Errorf("%s: %d", bad, rec.Code)
		}
	}
	if rec := do(api, "GET", "/v1/search?q=vyl", "", ""); rec.Code != 401 {
		t.Errorf("without token: %d", rec.Code)
	}
}
