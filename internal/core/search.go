package core

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"

	"familyhub/internal/czech"
	"familyhub/internal/domain"
	"familyhub/internal/ops"

	"github.com/jackc/pgx/v5"
)

// Search finds records of the modules for the search while typing. It
// implements domain.SearchSource.
type Search struct{ Runner *ops.Runner }

var _ domain.SearchSource = Search{}

// Readable are the kinds of records the caller may read in this call, for a
// condition next to Visible.
func Readable(ctx context.Context, c *ops.Call) []string {
	out := []string{}
	for name, k := range kinds {
		if k.Tool != "" && c.May(ctx, k.Tool) {
			out = append(out, name)
		}
	}
	return out
}

// exportable are the readable kinds and those reached only through another one,
// such as a series: an export without it would lose the rule of repeating.
func exportable(ctx context.Context, c *ops.Call) []string {
	out := Readable(ctx, c)
	for name, k := range kinds {
		if k.Tool == "" && k.Needs != "" && c.May(ctx, k.Needs) {
			out = append(out, name)
		}
	}
	return out
}

func (s Search) Matches(ctx context.Context, id *domain.Identity, q domain.SearchQuery) ([]domain.SearchHit, error) {
	if id == nil {
		return nil, domain.ErrUnauthorized
	}
	q, err := q.Check()
	if err != nil {
		return nil, err
	}
	var out []domain.SearchHit
	err = s.Runner.Reading(ctx, id, func(c *ops.Call) (err error) {
		out, err = find(ctx, c, q)
		return err
	})
	return out, err
}

func find(ctx context.Context, c *ops.Call, q domain.SearchQuery) ([]domain.SearchHit, error) {
	query, allowed := czech.NewQuery(q.Text, 32), Readable(ctx, c)
	if len(query.Terms()) == 0 || len(allowed) == 0 {
		return nil, nil
	}
	spaceID := ""
	if q.Space != "" {
		a, err := c.ID.ResolveSpace(q.Space)
		if err != nil {
			return nil, err
		}
		spaceID = a.Space.ID
	}
	rows, err := c.Tx.Query(ctx, `SELECT o.id::text, o.kind, sp.slug, o.title, o.updated_at, o.words, o.archived_at IS NOT NULL
		FROM objects o JOIN spaces sp ON sp.id=o.space_id
		WHERE o.kind = ANY(@kinds) AND (@space = '' OR o.space_id::text = @space) AND `+Visible("o"),
		Args(c, pgx.NamedArgs{"kinds": allowed, "space": spaceID}))
	if err != nil {
		return nil, err
	}
	var found []domain.SearchHit
	var h domain.SearchHit
	var words string
	var archived bool
	if _, err := pgx.ForEachRow(rows, []any{&h.ID, &h.Kind, &h.Space, &h.Text, &h.At, &words, &archived}, func() error {
		if h.Score = query.Score(words); h.Score > 0 {
			hit := h
			hit.At = h.At.UTC()
			if archived {
				hit.State = "archived"
			}
			found = append(found, hit)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	slices.SortFunc(found, func(a, b domain.SearchHit) int {
		return cmp.Or(cmp.Compare(b.Score, a.Score), b.At.Compare(a.At), cmp.Compare(b.ID, a.ID))
	})
	var out []domain.SearchHit
	for _, h := range found {
		if len(out) == q.Limit {
			break
		}
		switch err := see(ctx, c, h.Kind, h.ID); {
		case err == nil:
			out = append(out, h)
		case !errors.Is(err, domain.ErrNotFound):
			return nil, err
		}
	}
	return out, nil
}

// exportBatch is how many records are written with the rights of one moment.
const exportBatch = 100

// Export writes every record of the modules the caller can read as JSON lines:
// the common part and the module's own row. File contents are not included.
// Rights are asked before every batch, so what is taken away stops the rest.
func Export(ctx context.Context, r *ops.Runner, id *domain.Identity, w io.Writer) error {
	enc := json.NewEncoder(w)
	for _, name := range slices.Sorted(maps.Keys(kinds)) {
		var after Object
		for more := true; more; {
			var lines []exported
			if err := r.Reading(ctx, id, func(c *ops.Call) (err error) {
				more = false
				if readable := exportable(ctx, c); slices.Contains(readable, name) {
					lines, more, err = exportKind(ctx, c, kinds[name], readable, &after)
				}
				return err
			}); err != nil {
				return err
			}
			for _, l := range lines {
				if err := enc.Encode(l); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

type exported struct {
	Object
	Data map[string]any `json:"data,omitempty"`
}

// exportKind reads the batch after the given record and moves it on.
func exportKind(ctx context.Context, c *ops.Call, k Kind, readable []string, after *Object) (out []exported, more bool, err error) {
	own, join := `NULL::jsonb`, ``
	// A shared device gets the common part only: a module's own row may hold
	// what it never shows on one, such as a licence plate.
	if k.Table != "" && !c.ID.Principal.SharedDevice() {
		t := pgx.Identifier{k.Table}.Sanitize()
		own, join = `to_jsonb(t)`, ` LEFT JOIN `+t+` t ON t.object_id=o.id`
	}
	rows, err := c.Tx.Query(ctx, `SELECT `+Columns+`, `+own+From+join+` WHERE o.kind=@kind AND `+Visible("o")+`
		AND (@after='' OR (o.created_at, o.id) > (@at::timestamptz, nullif(@after,'')::uuid)) ORDER BY o.created_at, o.id LIMIT @batch`,
		Args(c, pgx.NamedArgs{"kind": k.Name, "after": after.ID, "at": after.CreatedAt, "batch": exportBatch}))
	if err != nil {
		return nil, false, err
	}
	batch, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (l exported, err error) {
		if err := r.Scan(append(l.Object.Dest(), &l.Data)...); err != nil {
			return l, err
		}
		l.Object.Done(c.ID)
		return l, nil
	})
	if err != nil || len(batch) == 0 {
		return nil, false, err
	}
	*after = batch[len(batch)-1].Object
	cols, err := references(ctx, c, k.Table)
	if err != nil {
		return nil, false, err
	}
	links := map[string]bool{} // records the rows point to
	for _, l := range batch {
		if err := see(ctx, c, l.Kind, l.ID); errors.Is(err, domain.ErrNotFound) {
			continue
		} else if err != nil {
			return nil, false, err
		}
		if k.Export != nil && l.Data != nil {
			k.Export(ctx, c, l.Data)
		}
		// An ID in JSON is stored as it was written, in either case.
		eachRef(l.Data, cols, k.Refs, func(id string) bool { links[strings.ToLower(id)] = true; return true })
		out = append(out, l)
	}
	hidden, err := hiddenOf(ctx, c, slices.Collect(maps.Keys(links)), readable)
	if err != nil {
		return nil, false, err
	}
	for _, l := range out {
		eachRef(l.Data, cols, k.Refs, func(id string) bool { return !hidden[strings.ToLower(id)] })
	}
	return out, len(batch) == exportBatch, nil
}

// references are the columns of a kind's table that point to other records by
// their type. In structured ones only Kind.Refs are looked at: what people write
// is never looked into, else an export would tell a hidden record from one that
// does not exist.
func references(ctx context.Context, c *ops.Call, table string) ([]string, error) {
	rows, err := c.Tx.Query(ctx, `SELECT attname::text FROM pg_attribute WHERE attrelid=to_regclass($1) AND attnum>0 AND NOT attisdropped
		AND atttypid = ANY(ARRAY['uuid','uuid[]']::regtype[])`, table)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// hiddenOf picks the records the caller may not see: not even their ID gets out.
func hiddenOf(ctx context.Context, c *ops.Call, ids, readable []string) (map[string]bool, error) {
	rows, err := c.Tx.Query(ctx, `SELECT o.id::text, o.kind, (o.kind=ANY(@kinds) AND `+Visible("o")+`) FROM objects o WHERE o.id=ANY(@ids::uuid[])`,
		Args(c, pgx.NamedArgs{"ids": ids, "kinds": readable}))
	if err != nil {
		return nil, err
	}
	kindOf, hidden := map[string]string{}, map[string]bool{}
	var id, kind string
	var visible bool
	if _, err := pgx.ForEachRow(rows, []any{&id, &kind, &visible}, func() error {
		kindOf[id], hidden[id] = kind, !visible
		return nil
	}); err != nil {
		return nil, err
	}
	for id, kind := range kindOf {
		if hidden[id] {
			continue
		}
		if err := see(ctx, c, kind, id); errors.Is(err, domain.ErrNotFound) {
			hidden[id] = true
		} else if err != nil {
			return nil, err
		}
	}
	return hidden, nil
}

// eachRef visits the IDs a row of a kind's table points to.
func eachRef(row map[string]any, cols, paths []string, keep func(id string) bool) {
	for _, col := range cols {
		if v, ok := row[col]; ok {
			row[col] = eachID(v, keep)
		}
	}
	for _, path := range paths {
		col, key, _ := strings.Cut(path, ".")
		if m, ok := row[col].(map[string]any); ok {
			if v, ok := m[key]; ok {
				m[key] = eachID(v, keep)
			}
		}
	}
}

// eachID visits every ID inside a decoded JSON value and empties those that
// keep refuses.
func eachID(v any, keep func(id string) bool) any {
	switch v := v.(type) {
	case string:
		if ValidID(v) && !keep(v) {
			return nil
		}
	case map[string]any:
		for k, x := range v {
			v[k] = eachID(x, keep)
		}
	case []any:
		for i, x := range v {
			v[i] = eachID(x, keep)
		}
	}
	return v
}
