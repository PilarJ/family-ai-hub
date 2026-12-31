package db

import (
	"context"

	"familyhub/internal/czech"

	"github.com/jackc/pgx/v5"
)

// wordsVersion is the migration that added the words columns.
const wordsVersion = 8

const wordsBatch = 500

// fillWords computes the search words of rows that lack them: those from before
// the column and those an older binary wrote after a rollback. It runs with
// every migration, is safe to interrupt and overwrites nothing.
func fillWords(ctx context.Context, conn *pgx.Conn) error {
	for _, t := range []struct{ name, column, filter string }{
		{"memories", "text", " AND deleted_at IS NULL"},
		{"tasks", "instruction", ""},
	} {
		for {
			rows, err := conn.Query(ctx, `SELECT id::text, `+t.column+` FROM `+t.name+
				` WHERE words IS NULL`+t.filter+` LIMIT $1`, wordsBatch)
			if err != nil {
				return err
			}
			var batch pgx.Batch
			var id, text string
			if _, err := pgx.ForEachRow(rows, []any{&id, &text}, func() error {
				// Not if the text changed meanwhile: its writer set the words.
				batch.Queue(`UPDATE `+t.name+` SET words=$2 WHERE id=$1 AND words IS NULL AND `+t.column+`=$3`,
					id, czech.Index(text), text)
				return nil
			}); err != nil {
				return err
			}
			if batch.Len() == 0 {
				break
			}
			if err := conn.SendBatch(ctx, &batch).Close(); err != nil {
				return err
			}
		}
	}
	return nil
}
