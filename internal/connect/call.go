package connect

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/gateway/gwapi"
	"familyhub/internal/i18n"

	"github.com/jackc/pgx/v5"
)

// Offered is a foreign tool one caller may use right now. Name, Description and
// InputSchema come from the server and are untrusted.
type Offered struct {
	Name, Description, Class, Server string
	InputSchema                      json.RawMessage
}

type usable struct {
	serverRow
	toolID, name, exposed, description, schema, class, fingerprint string
}

// usableTools is the one rule of who may use what. toolID and exposed narrow it.
func (s *Service) usableTools(ctx context.Context, principalID, connectionID, toolID, exposed string) ([]usable, error) {
	if !s.on(ctx) {
		return nil, nil
	}
	return toolsOf(ctx, s.pool, principalID, connectionID, toolID, exposed)
}

// querier is the pool, or a transaction that holds permissions still.
type querier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

// holdPermissions waits for withdrawals under way and lets none finish before
// the transaction ends: every trigger that cancels waiting confirmations takes
// this lock for itself. What is read under it still holds at commit.
func holdPermissions(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended('mcp-withdraw',0))`)
	return err
}

// permitted reads one tool again for a caller whose connection is still open;
// nil when the right is gone. It asks the database only, so that it can run in
// a transaction without taking a second connection.
func permitted(ctx context.Context, db querier, principalID, connectionID, toolID string) (*usable, error) {
	var open bool
	if err := db.QueryRow(ctx, `SELECT $1='' OR EXISTS(SELECT 1 FROM connections WHERE id=nullif($1,'')::uuid AND revoked_at IS NULL)`,
		connectionID).Scan(&open); err != nil || !open {
		return nil, err
	}
	list, err := toolsOf(ctx, db, principalID, connectionID, toolID, "")
	if err != nil || len(list) != 1 {
		return nil, err
	}
	return &list[0], nil
}

func toolsOf(ctx context.Context, db querier, principalID, connectionID, toolID, exposed string) ([]usable, error) {
	rows, err := db.Query(ctx, `SELECT `+serverColumns+`, t.id::text, t.name, t.exposed, t.description,
		t.input_schema, t.class, t.approved_fingerprint
		FROM mcp_grants g JOIN principals p ON p.id=g.principal_id JOIN mcp_tools t ON t.id=g.tool_id
		JOIN mcp_servers s ON s.id=t.server_id
		WHERE g.principal_id=$1 AND p.status='active' AND p.profile<>'service' AND (p.profile<>'voice' OR t.class='read')
			AND s.enabled AND t.present AND t.state='allowed' AND t.fingerprint=t.approved_fingerprint
			AND NOT EXISTS(SELECT 1 FROM mcp_connection_servers c WHERE c.connection_id=nullif($2,'')::uuid AND c.server_id=s.id)
			AND ($3='' OR t.id=nullif($3,'')::uuid) AND ($4='' OR t.exposed=$4)
		ORDER BY t.exposed`, principalID, connectionID, toolID, exposed)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (u usable, err error) {
		err = r.Scan(append(u.fields(), &u.toolID, &u.name, &u.exposed, &u.description, &u.schema, &u.class, &u.fingerprint)...)
		return u, err
	})
}

// Offered lists the foreign tools for the tool list of this caller. It reads the
// database only: a broken gateway does not slow it.
func (s *Service) Offered(ctx context.Context, id *domain.Identity) ([]Offered, error) {
	if id == nil {
		return nil, domain.ErrUnauthorized
	}
	list, err := s.usableTools(ctx, id.Principal.ID, id.ConnectionID, "", "")
	if err != nil {
		return nil, err
	}
	out := make([]Offered, len(list))
	for i, u := range list {
		out[i] = Offered{Name: u.exposed, Description: u.description, Class: u.class, Server: u.Name,
			InputSchema: json.RawMessage(u.schema)}
	}
	return out, nil
}

// Answer is the result of a call: data of the foreign server, or a waiting
// confirmation of an order.
type Answer struct {
	Server             string
	Content            []gwapi.Content
	Structured         json.RawMessage
	IsError, Truncated bool
	Confirmation       *Waiting
}

// Waiting is an order nothing has been sent for yet.
type Waiting struct {
	ID, URL string
	Expires time.Time
}

func arguments(raw json.RawMessage) ([]byte, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return []byte("{}"), nil
	}
	var b bytes.Buffer
	if len(raw) > gwapi.MaxArguments || json.Compact(&b, raw) != nil || b.Bytes()[0] != '{' {
		return nil, domain.ErrInvalid.WithMessage(i18n.T("Parametry nástroje musí být objekt JSON do 256 KiB."))
	}
	return b.Bytes(), nil
}

var errNoTool = domain.ErrNotFound.WithMessage(i18n.T("Tento nástroj nemáte k dispozici."))

// Call runs a foreign tool for an AI client. The right to it is checked now,
// whatever the tool list said earlier. A tool of the order class only creates a
// waiting confirmation.
func (s *Service) Call(ctx context.Context, id *domain.Identity, exposed string, raw json.RawMessage) (*Answer, error) {
	if id == nil {
		return nil, domain.ErrUnauthorized
	}
	list, err := s.usableTools(ctx, id.Principal.ID, id.ConnectionID, "", exposed)
	if err != nil {
		return nil, err
	}
	if len(list) != 1 || exposed == "" {
		// The name came from the caller: record it only as refused.
		s.audit(ctx, id, "mcp.call", "mcp_tool", "", domain.ErrNotFound)
		return nil, errNoTool
	}
	tool := list[0]
	args, err := arguments(raw)
	if err != nil {
		return nil, err
	}
	// The slot covers the order too: it may have to renew a token.
	release, err := s.enter(ctx, tool.ID)
	if err != nil {
		s.count(codeOf(err))
		return nil, err
	}
	defer release()
	if tool.class == ClassOrder {
		waiting, err := s.request(ctx, id, &tool, args)
		s.audit(ctx, id, "mcp.order.request", "mcp_tool", tool.exposed, err)
		if err != nil {
			return nil, err
		}
		return &Answer{Server: tool.Name, Confirmation: waiting}, nil
	}
	auth, account, err := s.credential(ctx, &tool.serverRow, id.Principal.ID)
	if err != nil {
		s.count(codeOf(err))
		s.audit(ctx, id, "mcp.call", "mcp_tool", tool.exposed, err)
		return nil, err
	}
	// Renewing a token takes time, in which the right may have been withdrawn.
	now, err := permitted(ctx, s.pool, id.Principal.ID, id.ConnectionID, tool.toolID)
	if err != nil {
		return nil, err
	}
	if now == nil || !s.on(ctx) || now.class != tool.class || now.fingerprint != tool.fingerprint {
		s.audit(ctx, id, "mcp.call", "mcp_tool", tool.exposed, errNoTool)
		return nil, errNoTool
	}
	res, err := s.send(ctx, now, id.Principal.ID, auth, account, args)
	s.audit(ctx, id, "mcp.call", "mcp_tool", tool.exposed, resultError(res, err))
	if err != nil {
		if errors.Is(err, ErrToolDiffers) {
			return nil, ErrToolDiffers
		}
		if codeOf(err) == gwapi.CodeToolChanged {
			return nil, ErrToolChanged
		}
		return nil, gatewayError(err)
	}
	return &Answer{Server: tool.Name, Content: res.Content, Structured: res.Structured, IsError: res.IsError,
		Truncated: res.Truncated}, nil
}

var errToolFailed = &domain.Error{Code: "tool_error", Message: i18n.T("Nástroj ohlásil chybu.")}

func resultError(res *gwapi.CallResponse, err error) error {
	if err == nil && res.IsError {
		return errToolFailed
	}
	return err
}

// send makes the one attempt and notes what it tells about the tool and the
// account.
func (s *Service) send(ctx context.Context, tool *usable, principalID string, auth gwapi.Auth, account *string, args []byte) (*gwapi.CallResponse, error) {
	res, err := s.gw.Call(ctx, gwapi.CallRequest{Target: s.target(ctx, &tool.serverRow), Auth: auth, Tool: tool.name,
		Arguments: args, Fingerprint: tool.fingerprint})
	s.count(codeOf(resultError(res, err)))
	after := context.WithoutCancel(ctx)
	var noted error
	switch codeOf(err) {
	case gwapi.CodeToolChanged:
		// The gateway sent nothing. The tool is disabled for everybody only when
		// the listing the owner approves from differs: the one without an
		// account, the household's, or his own. Another member's account may
		// simply be shown another definition.
		var approval bool
		noted = s.pool.QueryRow(after, `SELECT $1 OR EXISTS(SELECT 1 FROM principals WHERE id=$2 AND is_owner)`,
			tool.Auth == gwapi.AuthNone || tool.AccountMode != "member", principalID).Scan(&approval)
		switch {
		case noted != nil:
		case approval:
			_, noted = s.pool.Exec(after, `UPDATE mcp_tools SET state='pending' WHERE id=$1 AND state='allowed'`, tool.toolID)
		default:
			noted = ErrToolDiffers
		}
	case gwapi.CodeAuthRequired:
		// A token refused before its time is renewed with the next call.
		_, noted = s.pool.Exec(after, `UPDATE mcp_accounts SET expires_at=now() WHERE id=$1 AND auth_kind='oauth'`, account)
	}
	return res, errors.Join(err, noted)
}

func hashArguments(args []byte) string {
	sum := sha256.Sum256(args)
	return hex.EncodeToString(sum[:])
}

// sameHash is the hash of what the arguments say, whatever the order of their
// keys and the spelling of their strings; numbers stay as written. It only
// recognises a repeated order: what is shown, confirmed and sent are the bytes.
func sameHash(args []byte) string {
	d := json.NewDecoder(bytes.NewReader(args))
	d.UseNumber()
	var v any
	if d.Decode(&v) == nil {
		if sorted, err := json.Marshal(v); err == nil {
			return hashArguments(sorted)
		}
	}
	return hashArguments(args)
}

func (s *Service) count(result string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls[result]++
}

// Metrics writes counters without names of servers, tools or members.
func (s *Service) Metrics(ctx context.Context, w io.Writer) error {
	s.mu.Lock()
	calls := maps.Clone(s.calls)
	s.mu.Unlock()
	fmt.Fprint(w, "# TYPE hubd_mcp_calls_total counter\n")
	for _, result := range slices.Sorted(maps.Keys(calls)) {
		fmt.Fprintf(w, "hubd_mcp_calls_total{result=%q} %d\n", result, calls[result])
	}
	s.slots.mu.Lock()
	total := s.slots.total
	s.slots.mu.Unlock()
	fmt.Fprintf(w, "# TYPE hubd_mcp_calls_in_flight gauge\nhubd_mcp_calls_in_flight %d\n", total)
	rows, err := s.pool.Query(ctx, `SELECT state, count(*) FROM mcp_confirmations GROUP BY state ORDER BY state`)
	if err != nil {
		return err
	}
	fmt.Fprint(w, "# TYPE hubd_mcp_confirmations gauge\n")
	var state string
	var n int64
	_, err = pgx.ForEachRow(rows, []any{&state, &n}, func() error {
		fmt.Fprintf(w, "hubd_mcp_confirmations{state=%q} %d\n", state, n)
		return nil
	})
	return err
}
