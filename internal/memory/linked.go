package memory

import (
	"context"

	"familyhub/internal/domain"

	"github.com/jackc/pgx/v5"
)

// Linked and Recent read notes for a module that shows them beside its own
// records, inside its transaction. The rule is the same as everywhere; a note
// the caller cannot read is left out without a trace.

// Linked returns those of the notes the caller can read, newest change first.
func Linked(ctx context.Context, tx pgx.Tx, id *domain.Identity, ids []string) ([]domain.Memory, error) {
	if id == nil || len(ids) == 0 {
		return nil, nil
	}
	sql, args := pageSQL(newScope(id), ids)
	return collect(ctx, tx, sql+` ORDER BY m.updated_at DESC, m.id DESC`, args)
}

// Recent returns the newest notes the caller can read, to choose from.
func Recent(ctx context.Context, tx pgx.Tx, id *domain.Identity, limit int) ([]domain.Memory, error) {
	if id == nil {
		return nil, nil
	}
	sql, args := recentSQL(newScope(id), "", nil, limit)
	return collect(ctx, tx, sql, args)
}

func collect(ctx context.Context, tx pgx.Tx, sql string, args []any) ([]domain.Memory, error) {
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.Memory, error) { return scanMemory(r) })
}
