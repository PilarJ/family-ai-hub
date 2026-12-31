package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"familyhub/internal/audit"
	"familyhub/internal/i18n"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func init() {
	adminCommands["connector-check record"] = adminConnectorCheckRecord
	adminCommands["connector-check list"] = adminConnectorCheckList
}

var connectorStatuses = []string{"verified", "failed", "simulated", "unsupported", "not_run"}

const maxConnectorNote = 500

type connectorCheck struct {
	Client        string    `json:"client"`
	ClientVersion string    `json:"client_version"`
	Mode          string    `json:"mode"`
	Capability    string    `json:"capability"`
	Status        string    `json:"status"`
	Note          string    `json:"note"`
	CheckedAt     time.Time `json:"checked_at"`
}

func (c connectorCheck) validate() error {
	if strings.TrimSpace(c.Client) == "" || strings.TrimSpace(c.Capability) == "" {
		return errors.New(i18n.T("chybí povinná volba --client nebo --capability"))
	}
	if !slices.Contains(connectorStatuses, c.Status) {
		return fmt.Errorf(i18n.T("--status je jedno z: %s"), strings.Join(connectorStatuses, ", "))
	}
	for _, v := range []string{c.Client, c.ClientVersion, c.Mode, c.Capability, c.Note} {
		if !utf8.ValidString(v) || utf8.RuneCountInString(v) > maxConnectorNote {
			return fmt.Errorf(i18n.T("údaj je neplatný nebo delší než %d znaků"), maxConnectorNote)
		}
	}
	return nil
}

func adminConnectorCheckRecord(ctx context.Context, args []string) error {
	f := newAdminFlags("connector-check record")
	var c connectorCheck
	f.StringVar(&c.Client, "client", "", i18n.T("aplikace, například claude-iphone"))
	f.StringVar(&c.ClientVersion, "client-version", "", i18n.T("verze aplikace"))
	f.StringVar(&c.Mode, "mode", "", i18n.T("režim, například chat nebo hlas"))
	f.StringVar(&c.Capability, "capability", "", i18n.T("zkoušená funkce"))
	f.StringVar(&c.Status, "status", "", strings.Join(connectorStatuses, " | "))
	f.StringVar(&c.Note, "note", "", i18n.T("poznámka bez osobních údajů a klíčů"))
	if err := f.parse(args, "client", "capability", "status"); err != nil {
		return err
	}
	if err := c.validate(); err != nil {
		return err
	}
	pool, err := openPool(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := recordConnectorCheck(ctx, pool, c); err != nil {
		return err
	}
	return f.done(i18n.T("Výsledek zkoušky uložen."))
}

func recordConnectorCheck(ctx context.Context, pool *pgxpool.Pool, c connectorCheck) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var id string
		if err := tx.QueryRow(ctx, `INSERT INTO connector_checks(client,client_version,mode,capability,status,note)
			VALUES($1,$2,$3,$4,$5,$6) RETURNING id`,
			c.Client, c.ClientVersion, c.Mode, c.Capability, c.Status, c.Note).Scan(&id); err != nil {
			return err
		}
		return audit.Write(ctx, tx, nil, "connector_check.record", "connector_check", id, "ok")
	})
}

func adminConnectorCheckList(ctx context.Context, args []string) error {
	f := newAdminFlags("connector-check list")
	if err := f.parse(args); err != nil {
		return err
	}
	pool, err := openPool(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	list, err := listConnectorChecks(ctx, pool)
	if err != nil {
		return err
	}
	if *f.json {
		return printJSON(list)
	}
	var rows []string
	for _, c := range list {
		rows = append(rows, fmt.Sprintf("%s\t%s\t%s\t%s\t%s", c.Client, c.Capability, c.Mode, c.Status, c.CheckedAt.UTC().Format(time.RFC3339)))
	}
	return table(i18n.T("KLIENT\tFUNKCE\tREŽIM\tSTAV\tZKOUŠENO (UTC)"), rows)
}

func listConnectorChecks(ctx context.Context, pool *pgxpool.Pool) ([]connectorCheck, error) {
	rows, err := pool.Query(ctx, `SELECT client,client_version,mode,capability,status,note,checked_at
		FROM connector_checks ORDER BY checked_at DESC, client, capability LIMIT 200`)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[connectorCheck])
	if out == nil {
		out = []connectorCheck{}
	}
	return out, err
}
