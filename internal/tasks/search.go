package tasks

import (
	"cmp"
	"context"
	"slices"
	"time"

	"familyhub/internal/czech"
	"familyhub/internal/domain"

	"github.com/jackc/pgx/v5"
)

var _ domain.SearchSource = (*Service)(nil)

// Matches is the task part of the search while typing: the instructions of the
// tasks the caller may see. Visibility selects the rows before any matching.
func (s *Service) Matches(ctx context.Context, id *domain.Identity, q domain.SearchQuery) ([]domain.SearchHit, error) {
	if id == nil {
		return nil, domain.ErrUnauthorized
	}
	q, err := q.Check()
	if err != nil {
		return nil, err
	}
	query := czech.NewQuery(q.Text, 32)
	if !may(id, domain.ToolTaskList) || len(query.Terms()) == 0 {
		return nil, nil
	}
	shared, private := scopes(id)
	if q.Space != "" {
		a, err := id.ResolveSpace(q.Space)
		if err != nil {
			return nil, err
		}
		other := func(spaceID string) bool { return spaceID != a.Space.ID }
		shared, private = slices.DeleteFunc(shared, other), slices.DeleteFunc(private, other)
	}
	rows, err := s.pool.Query(ctx, `SELECT t.id::text, t.created_at, t.words, CASE WHEN t.words IS NULL THEN t.instruction END
		FROM tasks t WHERE `+visibleSQL, shared, private, id.Principal.ID)
	if err != nil {
		return nil, err
	}
	var found []domain.SearchHit
	var taskID string
	var created time.Time
	var words, instruction *string
	if _, err := pgx.ForEachRow(rows, []any{&taskID, &created, &words, &instruction}, func() error {
		if words == nil && instruction != nil {
			index := czech.Index(*instruction) // written by an older binary
			words = &index
		}
		if words != nil {
			if score := query.Score(*words); score > 0 {
				found = append(found, domain.SearchHit{Kind: domain.HitTask, ID: taskID, At: created.UTC(), Score: score})
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	slices.SortFunc(found, func(a, b domain.SearchHit) int {
		return cmp.Or(cmp.Compare(b.Score, a.Score), b.At.Compare(a.At), cmp.Compare(b.ID, a.ID))
	})
	found = found[:min(len(found), q.Limit)]
	if len(found) == 0 {
		return nil, nil
	}
	ids := make([]string, len(found))
	for i, h := range found {
		ids[i] = h.ID
	}
	list, err := s.query(ctx, id, " AND t.id = ANY($4::uuid[])", ids)
	if err != nil {
		return nil, err
	}
	out := make([]domain.SearchHit, 0, len(found))
	for _, h := range found {
		i := slices.IndexFunc(list, func(t scanned) bool { return t.ID == h.ID })
		if i < 0 {
			continue // no longer visible
		}
		h.Space, h.Text, h.State = list[i].Space, domain.Snippet(list[i].Instruction), string(list[i].State)
		out = append(out, h)
	}
	return out, nil
}
