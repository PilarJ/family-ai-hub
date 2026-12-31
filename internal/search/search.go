// Package search joins the sources of the search-while-typing box. It holds no
// data and no rights of its own: each source applies visibility before it
// matches anything.
package search

import (
	"cmp"
	"context"
	"slices"

	"familyhub/internal/domain"
)

// Find returns the best hits of memories, tasks and more sources, at most q.Limit, in a stable
// order: match quality, then newest. A service that is nil or cannot search is
// skipped.
func Find(ctx context.Context, id *domain.Identity, q domain.SearchQuery, memories domain.Memories, tasks domain.Tasks, more ...domain.SearchSource) ([]domain.SearchHit, error) {
	if id == nil {
		return nil, domain.ErrUnauthorized
	}
	q, err := q.Check()
	if err != nil {
		return nil, err
	}
	out := []domain.SearchHit{}
	services := []any{memories, tasks}
	for _, m := range more {
		services = append(services, m)
	}
	for _, service := range services {
		source, ok := service.(domain.SearchSource)
		if !ok {
			continue
		}
		hits, err := source.Matches(ctx, id, q)
		if err != nil {
			return nil, err
		}
		out = append(out, hits...)
	}
	slices.SortStableFunc(out, func(a, b domain.SearchHit) int {
		return cmp.Or(cmp.Compare(b.Score, a.Score), b.At.Compare(a.At), cmp.Compare(a.Kind, b.Kind), cmp.Compare(b.ID, a.ID))
	})
	return out[:min(len(out), q.Limit)], nil
}
