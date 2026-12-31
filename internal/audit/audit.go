// Package audit records who did what to which object. It never stores note
// text, task instructions or credentials.
package audit

import (
	"context"
	"log/slog"

	"familyhub/internal/domain"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Execer is satisfied by *pgxpool.Pool and pgx.Tx. Use the transaction of the
// audited change whenever there is one.
type Execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// Write stores an event for the given caller (nil = host administrator).
func Write(ctx context.Context, db Execer, id *domain.Identity, op, objType, objID, outcome string) error {
	return WritePart(ctx, db, id, op, objType, objID, "", outcome)
}

// WritePart is Write for a part of a record, such as its file. recordID, which
// may be empty, decides who sees the event even when the part is deleted.
func WritePart(ctx context.Context, db Execer, id *domain.Identity, op, objType, objID, recordID, outcome string) error {
	var principal, conn *string
	if id != nil {
		principal = &id.Principal.ID
		if id.ConnectionID != "" {
			conn = &id.ConnectionID
		}
	}
	_, err := db.Exec(ctx, `INSERT INTO audit(principal_id,connection_id,operation,object_type,object_id,record_id,outcome,correlation_id)
		VALUES($1,$2,$3,$4,$5,nullif($6,'')::uuid,$7,$8)`, principal, conn, op, objType, objID, recordID, outcome, domain.CorrelationFrom(ctx))
	return err
}

// WriteNode stores an action of a worker node.
func WriteNode(ctx context.Context, db Execer, nodeID, op, objType, objID, outcome string) error {
	_, err := db.Exec(ctx, `INSERT INTO audit(node_id,operation,object_type,object_id,outcome,correlation_id)
		VALUES($1,$2,$3,$4,$5,$6)`, nodeID, op, objType, objID, outcome, domain.CorrelationFrom(ctx))
	return err
}

// Denied records a refused operation outside of any transaction; best effort.
func Denied(ctx context.Context, db Execer, id *domain.Identity, op, objType, objID string, cause error) {
	if err := Write(ctx, db, id, op, objType, objID, domain.AsError(cause).Code); err != nil {
		slog.ErrorContext(ctx, "audit write failed", "operation", op, "err", err)
	}
}

// Account, connection, node and backup administration. The installation owner
// runs these, so he may see them whoever acted.
// Of the servers of others only their setup is administration. Which account a
// member connected, which of his AI clients gets a server and which foreign
// tool he called are his own: see foreignUse.
const administration = `^(session|oauth|connection|token|principal|grant|invite|space|node|project|connector_check|backup|settings|mcp\.(server|tool|grant))\.`

// foreignUse of a child is visible to the owner, who also confirms the child's
// orders. An adult's is visible only to him, like his private records.
const foreignUse = `(a.operation ~ '^mcp\.(call|order|account|connection)(\.|$)'
	AND EXISTS(SELECT 1 FROM principals p WHERE p.id = a.principal_id AND p.profile = 'child'))`

// An event about user content is shown only if the viewer could read that
// content today. Deleted and unknown objects match nothing. The conditions
// mirror the visibility rules of packages memory and tasks.
// $4 = readable spaces, $5 = parent, $6 = writable, $7 = private, $9 = spaces of
// the family modules.
const readableObject = `(
	EXISTS(SELECT 1 FROM objects o WHERE o.id = ` + objectID + ` AND o.kind = a.object_type AND o.deleted_at IS NULL AND ` + readableRecord + `)
	OR (a.object_type = 'file' AND EXISTS(SELECT 1 FROM files f JOIN objects o ON o.id = f.object_id
		WHERE f.id = ` + objectID + ` AND o.deleted_at IS NULL AND ` + readableRecord + `))
	OR
	(a.object_type IN ('memory','attachment') AND EXISTS(SELECT 1 FROM memories m
		WHERE m.id = CASE a.object_type
			WHEN 'memory' THEN ` + objectID + `
			ELSE (SELECT f.memory_id FROM attachments f WHERE f.id = ` + objectID + `) END
		AND m.deleted_at IS NULL AND m.space_id = ANY($4::uuid[])
		AND (m.status = 'active' OR m.author_id = $2::uuid OR m.space_id = ANY($5::uuid[]))
		AND (m.valid_until IS NULL OR m.valid_until > now() OR m.space_id = ANY($6::uuid[]))))
	OR (a.object_type IN ('task','proposal') AND EXISTS(SELECT 1 FROM tasks t
		WHERE t.id = CASE a.object_type
			WHEN 'task' THEN ` + objectID + `
			ELSE (SELECT p.task_id FROM proposals p WHERE p.id = ` + objectID + `) END
		AND t.space_id = ANY($4::uuid[])
		AND (t.requester_id = $2::uuid OR NOT t.space_id = ANY($7::uuid[])))))`

// readableRecord: $9 = spaces of the family modules, $10 = kinds of records the
// viewer has the tool for.
const readableRecord = `(o.space_id = ANY($9::uuid[]) AND o.kind = ANY($10::text[]))`

// hiddenRecord is a record the viewer may no longer read. Even his own
// old events about it are left out.
const hiddenRecord = `(
	EXISTS(SELECT 1 FROM objects o WHERE o.id = ` + objectID + ` AND o.kind = a.object_type AND NOT ` + readableRecord + `)
	OR (a.object_type = 'file' AND EXISTS(SELECT 1 FROM objects o WHERE o.id = a.record_id AND NOT ` + readableRecord + `)))`

// RecordTools gives the reading tool of every kind of record; package core
// fills it while the program starts.
var RecordTools = map[string]string{}

// objectID is the event's object as a uuid, NULL when it is not one.
const objectID = `CASE WHEN a.object_id ~ '^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$' THEN a.object_id::uuid END`

// List returns the caller's own events. With all, the installation owner also
// gets other people's administration events and events about objects he can
// read himself. The filter runs before ordering and the limit, so hidden events
// do not show even as a gap.
// can tells whether the viewer may use an operation now, its module being on.
func List(ctx context.Context, db Execer, id *domain.Identity, can func(tool string) bool, all bool, limit int) ([]domain.AuditEvent, error) {
	if all && !id.Principal.IsOwner {
		return nil, domain.ErrForbidden
	}
	readable, parent, writable, private, family := []string{}, []string{}, []string{}, []string{}, []string{}
	for _, a := range id.Access {
		if a.PublishedOnly() {
			continue
		}
		readable = append(readable, a.Space.ID)
		if a.Space.Kind != domain.SpaceWork {
			family = append(family, a.Space.ID)
		}
		if a.Role == domain.RoleParent {
			parent = append(parent, a.Space.ID)
		}
		if a.CanWrite() {
			writable = append(writable, a.Space.ID)
		}
		if a.Space.Kind == domain.SpacePrivate {
			private = append(private, a.Space.ID)
		}
	}
	kinds := []string{}
	for kind, tool := range RecordTools {
		if can(tool) {
			kinds = append(kinds, kind)
		}
	}
	rows, err := db.Query(ctx, `SELECT coalesce(principal_id::text,''), coalesce(connection_id::text,''), coalesce(node_id::text,''),
		operation, object_type, object_id, outcome, at, correlation_id
		FROM audit a WHERE (a.principal_id = $2::uuid AND NOT `+hiddenRecord+`) OR ($1::boolean AND (
			(a.operation ~ $8 AND a.object_type NOT IN ('memory','attachment','task','proposal','file'))
			OR `+foreignUse+` OR `+readableObject+`))
		ORDER BY a.id DESC LIMIT $3`, all, id.Principal.ID, limit, readable, parent, writable, private, administration, family, kinds)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (e domain.AuditEvent, err error) {
		err = r.Scan(&e.PrincipalID, &e.ConnectionID, &e.NodeID, &e.Operation, &e.ObjectType, &e.ObjectID, &e.Outcome, &e.At, &e.CorrelationID)
		return
	})
}
