package calsync

import (
	"context"

	"familyhub/internal/core"

	"github.com/jackc/pgx/v5"
)

// CheckSecrets says whether the key opens the sign-in of every connected
// account. For a restore, before it is confirmed; a database of a release
// without calendars has none. The error names no account.
func CheckSecrets(ctx context.Context, db interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}, key []byte) error {
	var exists bool
	if err := db.QueryRow(ctx, `SELECT to_regclass('public.cal_accounts') IS NOT NULL`).Scan(&exists); err != nil || !exists {
		return err
	}
	rows, err := db.Query(ctx, `SELECT id::text, secret FROM cal_accounts`)
	if err != nil {
		return err
	}
	var id string
	var sealed []byte
	bad := false
	if _, err := pgx.ForEachRow(rows, []any{&id, &sealed}, func() error {
		_, err := core.Unseal(key, sealed, "cal_account/"+id)
		bad = bad || err != nil
		return nil
	}); err != nil {
		return err
	}
	if bad {
		return core.ErrFilesKey
	}
	return nil
}
