package pets

import (
	"context"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/notify"
	"familyhub/internal/ops"

	"github.com/jackc/pgx/v5"
)

// remindStock plans one reminder per fall of a stock: its time is when it fell,
// so saying the quantity again changes nothing until it was refilled.
func remindStock(ctx context.Context, c *ops.Call, petID, name string) error {
	if _, err := c.Tx.Exec(ctx, `UPDATE pet_stock SET low_since=CASE WHEN quantity<=low_at THEN coalesce(low_since,$3) END
		WHERE pet_id=$1 AND name=$2`, petID, name, c.Now); err != nil {
		return err
	}
	rows, err := c.Tx.Query(ctx, `SELECT m.principal_id::text, s.name, 'low', s.low_since FROM pet_stock s
		JOIN objects o ON o.id=s.pet_id JOIN memberships m ON m.space_id=o.space_id AND m.revoked_at IS NULL
		JOIN principals p ON p.id=m.principal_id AND p.status='active' AND p.profile='adult'
		WHERE s.pet_id=$1 AND s.low_since IS NOT NULL AND m.role IN ('owner','parent','guardian')`, petID)
	if err != nil {
		return err
	}
	plans, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (p notify.Plan, err error) {
		err = r.Scan(&p.Recipient, &p.Occurrence, &p.Key, &p.At)
		return p, err
	})
	if err != nil {
		return err
	}
	return notify.Replace(ctx, c, petID, Kind, plans)
}

func stockNotice(ctx context.Context, c *ops.Call, n notify.Notice) (notify.Message, bool, error) {
	found, err := queryPets(ctx, c, `o.id=@id AND o.archived_at IS NULL`, pgx.NamedArgs{"id": n.ObjectID})
	if err != nil || len(found) == 0 {
		return notify.Message{}, false, err
	}
	all, err := stock(ctx, c, n.ObjectID)
	if err != nil {
		return notify.Message{}, false, err
	}
	for _, s := range all {
		if s.Name == n.Occurrence && s.Low {
			p := found[0]
			return notify.Message{Title: i18n.T("Dochází: ") + s.Name, Body: p.Title + i18n.T(": zbývá ") + s.Amount() + ".", URL: "/pets/" + p.ID,
				Public: p.SpaceKind == domain.SpaceFamily && !p.Quiet}, true, nil
		}
	}
	return notify.Message{}, false, nil
}
