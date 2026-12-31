package memory

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"familyhub/internal/czech"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"

	"github.com/jackc/pgx/v5"
)

const (
	maxQueryRunes = 1000
	maxQueryTerms = 32
)

var errCursor = domain.ErrInvalid.WithMessage(i18n.T("Neplatný kurzor. Spusťte hledání znovu."))

// cursor is the sort key of the last returned record, bound to the query. It is
// not signed: the visibility rule applies regardless of its content.
type cursor struct {
	Binding string    `json:"b"`
	Score   int       `json:"s,omitempty"`
	Updated time.Time `json:"t"`
	ID      string    `json:"i"`
}

func (c cursor) String() string {
	raw, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func parseCursor(s, binding string) (*cursor, error) {
	if s == "" {
		return nil, nil
	}
	if len(s) > 512 {
		return nil, errCursor
	}
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, errCursor
	}
	var c cursor
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&c) != nil || c.Binding != binding || !uuidRE.MatchString(c.ID) ||
		c.Updated.Year() < 1 || c.Updated.Year() > 9999 {
		return nil, errCursor
	}
	return &c, nil
}

// match is a record that fits the query, with its sort key.
type match struct {
	id      string
	updated time.Time
	score   int
}

// compare orders matches: best score, then most recently changed.
func (a match) compare(b match) int {
	return cmp.Or(cmp.Compare(b.score, a.score), b.updated.Compare(a.updated), cmp.Compare(b.id, a.id))
}

// candidateSQL reads the words of every record the caller may see. Matching
// happens in the application over exactly these rows, never over an index or a
// dictionary that also covers records of other people: the results do not depend
// on what the caller cannot read. How long a query takes was not measured for it. The text is sent only
// for a row an older binary wrote (no words yet).
func candidateSQL(sc scope, spaceID string) (string, []any) {
	where, args := sc.visible(false)
	if spaceID != "" {
		args = append(args, spaceID)
		where += fmt.Sprintf(" AND m.space_id = $%d::uuid", len(args))
	}
	return `SELECT m.id::text, m.updated_at, m.words, CASE WHEN m.words IS NULL THEN m.text END
		FROM memories m WHERE ` + where, args
}

// matches returns every visible record that fits the query, best first.
func (s *Service) matches(ctx context.Context, sc scope, spaceID string, query *czech.Query) ([]match, error) {
	sql, args := candidateSQL(sc, spaceID)
	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	var out []match
	var id string
	var updated time.Time
	var words, text *string
	_, err = pgx.ForEachRow(rows, []any{&id, &updated, &words, &text}, func() error {
		if words == nil && text != nil {
			index := czech.Index(*text)
			words = &index
		}
		if words != nil {
			if score := query.Score(*words); score > 0 {
				out = append(out, match{id, updated, score})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(out, match.compare)
	return out, nil
}

// fetch loads the records of one page in the given order. Visibility is applied
// again: a record may have been revoked or deleted meanwhile.
func (s *Service) fetch(ctx context.Context, sc scope, page []match) ([]domain.Memory, error) {
	if len(page) == 0 {
		return nil, nil
	}
	ids := make([]string, len(page))
	for i, m := range page {
		ids[i] = m.id
	}
	sql, args := pageSQL(sc, ids)
	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	found, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.Memory, error) { return scanMemory(r) })
	if err != nil {
		return nil, err
	}
	out := make([]domain.Memory, 0, len(found))
	for _, id := range ids {
		if i := slices.IndexFunc(found, func(m domain.Memory) bool { return m.ID == id }); i >= 0 {
			out = append(out, found[i])
		}
	}
	return out, nil
}

// pageSQL loads the named records as far as the caller may see them.
func pageSQL(sc scope, ids []string) (string, []any) {
	where, args := sc.visible(false)
	args = append(args, ids)
	return `SELECT ` + columns + ` FROM memories m` + joins + `WHERE ` + where +
		fmt.Sprintf(" AND m.id = ANY($%d::uuid[])", len(args)), args
}

// recentSQL lists the newest records, for a query without text.
func recentSQL(sc scope, spaceID string, after *cursor, limit int) (string, []any) {
	where, args := sc.visible(false)
	arg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	if spaceID != "" {
		where += " AND m.space_id = " + arg(spaceID) + "::uuid"
	}
	if after != nil {
		where += fmt.Sprintf(" AND (m.updated_at, m.id) < (%s::timestamptz, %s::uuid)", arg(after.Updated), arg(after.ID))
	}
	// Page first, join names afterwards: the join touches only the page.
	sql := `SELECT ` + columns + ` FROM (
		SELECT m.id FROM memories m WHERE ` + where + `
		ORDER BY m.updated_at DESC, m.id DESC LIMIT ` + arg(limit) + `
	) k JOIN memories m ON m.id = k.id` + joins + `ORDER BY m.updated_at DESC, m.id DESC`
	return sql, args
}

func (s *Service) Search(ctx context.Context, id *domain.Identity, q domain.MemoryQuery) (page domain.MemoryPage, err error) {
	defer s.finish(ctx, id, "memory.search", "space", "", &err)
	page.Items = []domain.Memory{}
	if id == nil {
		return page, domain.ErrUnauthorized
	}
	if !utf8.ValidString(q.Text) || strings.ContainsRune(q.Text, 0) || utf8.RuneCountInString(q.Text) > maxQueryRunes {
		return page, domain.ErrInvalid.WithMessage(i18n.T("Neplatný nebo příliš dlouhý dotaz."))
	}
	sc := newScope(id)
	spaceID := ""
	if q.Space != "" {
		a, err := id.ResolveSpace(q.Space)
		if err != nil {
			return page, err
		}
		spaceID = a.Space.ID
		if a.VoiceOnly() {
			// Asking for the voice view narrows even a parent to published records.
			sc = scope{me: sc.me, full: []string{}, parent: []string{}, writable: []string{}, voice: []string{spaceID}}
		}
	}
	limit := q.Limit
	if limit <= 0 {
		limit = domain.DefaultSearchLimit
	}
	limit = min(limit, domain.MaxSearchLimit)

	var query *czech.Query
	var terms []string
	if strings.TrimSpace(q.Text) != "" {
		query = czech.NewQuery(q.Text, maxQueryTerms)
		if terms = query.Terms(); len(terms) == 0 {
			return page, nil // only stop words or punctuation
		}
	}
	sum := sha256.Sum256([]byte(strings.Join(append([]string{sc.me, strings.ToLower(q.Space)}, terms...), "\x00")))
	binding := base64.RawURLEncoding.EncodeToString(sum[:12])
	after, err := parseCursor(q.Cursor, binding)
	if err != nil {
		return page, err
	}

	var items []domain.Memory
	var next *cursor
	if query == nil {
		sql, args := recentSQL(sc, spaceID, after, limit+1)
		rows, err := s.pool.Query(ctx, sql, args...)
		if err != nil {
			return page, err
		}
		items, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.Memory, error) { return scanMemory(r) })
		if err != nil {
			return page, err
		}
		if len(items) > limit {
			items = items[:limit]
			next = &cursor{Binding: binding, Updated: items[limit-1].UpdatedAt, ID: items[limit-1].ID}
		}
	} else {
		found, err := s.matches(ctx, sc, spaceID, query)
		if err != nil {
			return page, err
		}
		if after != nil {
			last := match{after.ID, after.Updated, after.Score}
			start, exact := slices.BinarySearchFunc(found, last, match.compare)
			if exact {
				start++
			}
			found = found[start:]
		}
		if len(found) > limit {
			found = found[:limit]
			next = &cursor{Binding: binding, Score: found[limit-1].score, Updated: found[limit-1].updated, ID: found[limit-1].id}
		}
		if items, err = s.fetch(ctx, sc, found); err != nil {
			return page, err
		}
	}
	if next != nil {
		page.NextCursor = next.String()
	}
	page.Items = append(page.Items, items...)
	return page, nil
}

var _ domain.SearchSource = (*Service)(nil)

// Matches is the memory part of the search while typing.
func (s *Service) Matches(ctx context.Context, id *domain.Identity, q domain.SearchQuery) (hits []domain.SearchHit, err error) {
	defer s.finish(ctx, id, "memory.search", "space", "", &err)
	if id == nil {
		return nil, domain.ErrUnauthorized
	}
	if q, err = q.Check(); err != nil {
		return nil, err
	}
	query := czech.NewQuery(q.Text, maxQueryTerms)
	if !id.CanUseTool(domain.ToolMemorySearch) || len(query.Terms()) == 0 {
		return nil, nil
	}
	sc := newScope(id)
	spaceID := ""
	if q.Space != "" {
		a, err := id.ResolveSpace(q.Space)
		if err != nil {
			return nil, err
		}
		spaceID = a.Space.ID
	}
	found, err := s.matches(ctx, sc, spaceID, query)
	if err != nil {
		return nil, err
	}
	found = found[:min(len(found), q.Limit)]
	items, err := s.fetch(ctx, sc, found)
	if err != nil {
		return nil, err
	}
	for _, m := range items {
		i := slices.IndexFunc(found, func(f match) bool { return f.id == m.ID })
		h := domain.SearchHit{Kind: domain.HitMemory, ID: m.ID, Space: m.Space, Text: domain.Snippet(m.Text),
			At: m.UpdatedAt, Score: found[i].score}
		if m.Status == statusProposed {
			h.State = statusProposed
		}
		hits = append(hits, h)
	}
	return hits, nil
}
