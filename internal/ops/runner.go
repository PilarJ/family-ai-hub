package ops

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"sync"
	"time"

	"familyhub/internal/audit"
	"familyhub/internal/db"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

func asPublic(err error, dst **domain.Error) bool { return errors.As(err, dst) }

// Runner executes operations for verified callers.
type Runner struct {
	*Env
	Catalog *Catalog

	mu      sync.Mutex
	modules map[string]bool
	read    time.Time
}

func NewRunner(env *Env, c *Catalog) *Runner { return &Runner{Env: env, Catalog: c} }

// Result is what a caller gets back.
type Result struct {
	Data any    // the answer, json.RawMessage for a repeated request
	Text string // for people and for clients that read only text
	Kind Kind
}

const modulesKey = "modules"

// ModulesOn returns the switched on modules. The value is at most two seconds
// old, so the public process follows without being told.
func (r *Runner) ModulesOn(ctx context.Context) map[string]bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.modules != nil && time.Since(r.read) < 2*time.Second {
		return r.modules
	}
	on, err := loadModules(ctx, r.Pool)
	if err != nil {
		if r.modules != nil {
			return r.modules // the last known choice; the operation itself will report the outage
		}
		return map[string]bool{}
	}
	r.modules, r.read = on, time.Now()
	return on
}

func (r *Runner) forgetModules() {
	r.mu.Lock()
	r.modules = nil
	r.mu.Unlock()
}

func loadModules(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) (map[string]bool, error) {
	on := map[string]bool{}
	for _, m := range domain.Modules {
		on[m.Key] = m.Default
	}
	var chosen map[string]bool
	err := q.QueryRow(ctx, `SELECT value FROM settings WHERE key=$1`, modulesKey).Scan(&chosen)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	for k, v := range chosen {
		if domain.KnownModule(k) {
			on[k] = v
		}
	}
	return on, nil
}

// SetModule switches a module; for the owner of the installation only.
func (r *Runner) SetModule(ctx context.Context, id *domain.Identity, key string, on bool) error {
	if id == nil || !id.Principal.IsOwner || id.ConnectionKind != domain.ConnSession {
		return domain.ErrForbidden
	}
	if !domain.KnownModule(key) {
		return domain.ErrInvalid
	}
	defer r.forgetModules()
	return pgx.BeginFunc(ctx, r.Pool, func(tx pgx.Tx) error {
		if err := db.LockWithdrawals(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO settings(key,value) VALUES($1, jsonb_build_object($2::text,$3::boolean))
			ON CONFLICT (key) DO UPDATE SET value = settings.value || excluded.value`, modulesKey, key, on); err != nil {
			return err
		}
		return audit.Write(ctx, tx, id, "settings.module", "module", key, "ok")
	})
}

// Offered lists the operations this caller may use now, in catalog order.
func (r *Runner) Offered(ctx context.Context, id *domain.Identity) []Op {
	if r == nil || id == nil {
		return nil
	}
	on := r.ModulesOn(ctx)
	var out []Op
	for _, o := range r.Catalog.All() {
		if id.CanUseTool(o.Name) && (o.Module == "" || on[o.Module]) {
			out = append(out, o)
		}
	}
	return out
}

// May tells whether the caller can use an operation now.
func (r *Runner) May(ctx context.Context, id *domain.Identity, name string) bool {
	if r == nil || id == nil {
		return false
	}
	o, ok := r.Catalog.Find(name)
	return ok && id.CanUseTool(name) && (o.Module == "" || r.ModulesOn(ctx)[o.Module])
}

// Do runs an operation: rights, one transaction, repeated requests, audit.
func (r *Runner) Do(ctx context.Context, id *domain.Identity, name string, args json.RawMessage) (Result, error) {
	if id == nil {
		return Result{}, domain.ErrUnauthorized
	}
	o, ok := r.Catalog.Find(name)
	if !ok {
		return Result{}, domain.ErrNotFound
	}
	if !r.May(ctx, id, name) {
		if o.Kind != Read {
			audit.Denied(ctx, r.Pool, id, opName(name), o.Module, "", domain.ErrForbidden)
		}
		return Result{}, domain.ErrForbidden
	}
	if o.SelfOnly && id.ConnectionKind != domain.ConnSession {
		return Result{}, domain.ErrForbidden.WithMessage(i18n.T("Tohle potvrďte ve webové správě Hubu."))
	}
	var res Result
	call := &Call{Env: r.Env, ID: id, Now: r.Env.Now(), runner: r}
	kind := o.Kind
	if _, rest, err := takeKey(args); err == nil && o.narrows(rest) {
		kind = Narrow
	}
	err := r.tx(ctx, kind, call, name, func() error {
		var err error
		if o.Kind == Read {
			res.Data, err = o.run(ctx, call, args)
			return err
		}
		res.Data, err = r.once(ctx, call, o, args)
		if err != nil {
			return err
		}
		return writeAudit(ctx, call, opName(name))
	})
	if err != nil {
		if o.Kind != Read {
			audit.Denied(ctx, r.Pool, id, opName(name), o.Module, "", err)
		}
		return Result{}, err
	}
	res.Kind = o.Kind
	res.Text, err = render(res.Data)
	return res, err
}

// opName turns todo_create into todo.create, as other audit records are named.
func opName(tool string) string {
	b := []byte(tool)
	if i := bytes.IndexByte(b, '_'); i > 0 {
		b[i] = '.'
	}
	return string(b)
}

func writeAudit(ctx context.Context, c *Call, op string) error {
	if len(c.touched) == 0 {
		return audit.Write(ctx, c.Tx, c.ID, op, "", "", "ok")
	}
	for _, t := range c.touched {
		if err := audit.WritePart(ctx, c.Tx, c.ID, op, t.kind, t.id, t.record, "ok"); err != nil {
			return err
		}
	}
	return nil
}

// tx runs fn with the rights that hold inside the transaction, not those of the
// moment the request was authenticated.
func (r *Runner) tx(ctx context.Context, kind Kind, c *Call, tool string, fn func() error) error {
	opts := pgx.TxOptions{}
	if kind == Read {
		// One snapshot: a list and its counts agree, and nothing can be written.
		opts = pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	}
	return pgx.BeginTxFunc(ctx, r.Pool, opts, func(tx pgx.Tx) (err error) {
		c.Tx = tx
		if c.ID, err = current(ctx, tx, c.ID, kind); err != nil {
			return err
		}
		if c.modules, err = loadModules(ctx, tx); err != nil {
			return err
		}
		if tool != "" && !c.May(ctx, tool) {
			return domain.ErrForbidden
		}
		return fn()
	})
}

// HoldSends is the first statement of a transaction that may take a record from
// somebody who could learn of it, when it is not a withdrawal. It waits for the
// requests elsewhere that are under way (db.TryHoldSending) and lets none start
// before it ends; other changes do not wait for it, nor it for them.
func HoldSends(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('rights.sending',0))`)
	return err
}

// TryHoldSends is HoldSends for background work, which must not keep the
// messages of its own run waiting: false means something is on its way, and the
// work is put off.
func TryHoldSends(ctx context.Context, tx pgx.Tx) (held bool, err error) {
	err = tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended('rights.sending',0))`).Scan(&held)
	return held, err
}

// current reads the caller's account again: what was taken away since the
// request came is gone. A change also keeps rights from being taken away until
// it ends (every withdrawal takes the same lock exclusively and first).
func current(ctx context.Context, tx pgx.Tx, id *domain.Identity, kind Kind) (*domain.Identity, error) {
	hold := db.HoldRights
	if kind == Withdraw {
		hold = db.LockWithdrawals
	}
	// Before any row, and before the rights: the order of LockWithdrawals.
	if kind == Narrow {
		if err := HoldSends(ctx, tx); err != nil {
			return nil, err
		}
	}
	if kind != Read {
		if err := hold(ctx, tx); err != nil {
			return nil, err
		}
	}
	now := *id
	p := &now.Principal
	var allowed []string
	err := tx.QueryRow(ctx, `SELECT p.profile, p.is_owner, p.allowed_tools FROM principals p
		WHERE p.id=$1 AND p.status='active' AND p.revoked_at IS NULL
		AND ($2='' OR EXISTS(SELECT 1 FROM connections c WHERE c.id::text=$2 AND c.principal_id=p.id AND c.revoked_at IS NULL))`,
		p.ID, id.ConnectionID).Scan(&p.Profile, &p.IsOwner, &allowed)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrUnauthorized
	}
	if err != nil {
		return nil, err
	}
	switch {
	case p.AllowedTools == nil:
		p.AllowedTools = allowed
	case allowed != nil:
		p.AllowedTools = slices.DeleteFunc(slices.Clone(p.AllowedTools), func(t string) bool { return !slices.Contains(allowed, t) })
	}
	rows, err := tx.Query(ctx, `SELECT space_id::text, role FROM memberships WHERE principal_id=$1 AND revoked_at IS NULL`, p.ID)
	if err != nil {
		return nil, err
	}
	roles := map[string]domain.Role{}
	var space string
	var role domain.Role
	if _, err := pgx.ForEachRow(rows, []any{&space, &role}, func() error { roles[space] = role; return nil }); err != nil {
		return nil, err
	}
	now.Access = nil
	for _, a := range id.Access { // never more spaces than the connection came with
		if role, ok := roles[a.Space.ID]; ok {
			a.Role = role
			now.Access = append(now.Access, a)
		}
	}
	return &now, nil
}

// StillReadable is set by package core: it tells whether the caller may read
// all these records now, or might have read those removed meanwhile.
var StillReadable func(ctx context.Context, c *Call, objectIDs []string) (bool, error)

// once runs a writing operation at most once per request_id of the caller.
func (r *Runner) once(ctx context.Context, c *Call, o Op, args json.RawMessage) (any, error) {
	key, rest, err := takeKey(args)
	if err != nil {
		return nil, err
	}
	if key == "" {
		return o.run(ctx, c, rest)
	}
	sum := sha256.Sum256(rest)
	// A concurrent request with the same key waits here for the first one.
	tag, err := c.Tx.Exec(ctx, `INSERT INTO op_requests(principal_id,op,request_key,request_hash,created_at)
		VALUES($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`, c.ID.Principal.ID, o.Name, key, sum[:], c.Now)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		var hash []byte
		var objects []string
		var response json.RawMessage
		if err := c.Tx.QueryRow(ctx, `SELECT request_hash, objects::text[], response FROM op_requests
			WHERE principal_id=$1 AND op=$2 AND request_key=$3`, c.ID.Principal.ID, o.Name, key).Scan(&hash, &objects, &response); err != nil {
			return nil, err
		}
		if !bytes.Equal(hash, sum[:]) {
			return nil, domain.ErrIdempotencyConflict
		}
		// The stored answer has the content of the records in it.
		if len(objects) > 0 {
			ok, err := StillReadable(ctx, c, objects)
			if err == nil && !ok {
				err = domain.ErrNotFound
			}
			if err != nil {
				return nil, err
			}
		}
		return response, nil
	}
	out, err := o.run(ctx, c, rest)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	// Also the records and notes the answer only mentions.
	ids := []string{}
	for _, id := range uuids.FindAll(raw, -1) {
		ids = append(ids, string(id))
	}
	ids = append(ids, c.sources...)
	touched := []string{}
	for _, t := range c.touched {
		var id pgtype.UUID // some records of the audit are named otherwise
		if id.Scan(t.id) == nil {
			touched = append(touched, t.id)
		}
	}
	ids = append(ids, touched...)
	if c.ID.Principal.SharedDevice() {
		// A shared device may do what it cannot read (a child's chore). It has the
		// answer already, so only what it could read then can be taken from it.
		if ids, err = readable(ctx, c, ids); err != nil {
			return nil, err
		}
		if touched, err = readable(ctx, c, touched); err != nil {
			return nil, err
		}
	}
	_, err = c.Tx.Exec(ctx, `UPDATE op_requests SET response=$4, objects=ARRAY(
			SELECT id FROM objects WHERE id=ANY($5::uuid[]) AND deleted_at IS NULL
			UNION SELECT id FROM memories WHERE id=ANY($5::uuid[]) AND deleted_at IS NULL
			UNION SELECT id FROM objects WHERE id=ANY($6::uuid[]) AND deleted_at IS NOT NULL)
		WHERE principal_id=$1 AND op=$2 AND request_key=$3`, c.ID.Principal.ID, o.Name, key, raw, ids, touched)
	return out, err
}

// readable keeps the records the caller may read now.
func readable(ctx context.Context, c *Call, ids []string) ([]string, error) {
	out := []string{}
	for _, id := range ids {
		ok, err := StillReadable(ctx, c, []string{id})
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, id)
		}
	}
	return out, nil
}

var uuids = regexp.MustCompile(`[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}`)

// Once claims work of a web form that is no operation with a JSON form, such as
// storing its files: false when the same was done already. The claim ends with
// the transaction, so work that fell is done when the request comes again.
func (c *Call) Once(ctx context.Context, name string, what []byte, objectID string) (bool, error) {
	sum := sha256.Sum256(what)
	tag, err := c.Tx.Exec(ctx, `INSERT INTO op_requests(principal_id,op,request_key,request_hash,objects,created_at)
		VALUES($1,$2,encode($3,'hex'),$3,ARRAY[$4::uuid],$5) ON CONFLICT DO NOTHING`, c.ID.Principal.ID, name, sum[:], objectID, c.Now)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// plain gives equal numbers one form: 1.0 from one client is 1 from another,
// and there is one zero.
func plain(v any) any {
	switch v := v.(type) {
	case map[string]any:
		for k, x := range v {
			v[k] = plain(x)
		}
	case []any:
		for i, x := range v {
			v[i] = plain(x)
		}
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return n
		}
		if f, err := v.Float64(); err == nil {
			return f + 0 // -0 + 0 is 0
		}
	}
	return v
}

// takeKey separates request_id and puts the other parameters into one canonical
// form, so the same request with another order of fields, also inside them, is the same.
func takeKey(args json.RawMessage) (key string, rest json.RawMessage, err error) {
	if len(args) == 0 || string(args) == "null" {
		return "", nil, nil
	}
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return "", nil, domain.ErrInvalid.WithMessage(i18n.T("Parametry nejsou platný JSON objekt."))
	}
	if raw, ok := m["request_id"]; ok {
		if key, ok = raw.(string); !ok || len(key) > maxKey {
			return "", nil, domain.ErrInvalid.WithMessage(i18n.T("Neplatné request_id."))
		}
		delete(m, "request_id")
	}
	rest, err = json.Marshal(plain(m))
	return key, rest, err
}

func render(data any) (string, error) {
	raw, ok := data.(json.RawMessage)
	if !ok {
		var err error
		if raw, err = json.Marshal(data); err != nil {
			return "", err
		}
	}
	if t, ok := data.(Texter); ok {
		return t.Text() + "\n" + string(raw), nil
	}
	return string(raw), nil
}

// Run calls an operation from Go, as the web pages do, with a typed answer.
func Run[Out any](ctx context.Context, r *Runner, id *domain.Identity, name string, in any) (Out, error) {
	var out Out
	args, err := json.Marshal(in)
	if err != nil {
		return out, err
	}
	res, err := r.Do(ctx, id, name, args)
	if err != nil {
		return out, err
	}
	if v, ok := res.Data.(Out); ok {
		return v, nil
	}
	raw, ok := res.Data.(json.RawMessage)
	if !ok {
		if raw, err = json.Marshal(res.Data); err != nil {
			return out, err
		}
	}
	return out, json.Unmarshal(raw, &out)
}

// Within runs fn like an operation that has no JSON form, such as a file
// transfer. tool is the operation whose right it needs.
func (r *Runner) Within(ctx context.Context, id *domain.Identity, tool, auditAs string, kind Kind, fn func(c *Call) error) error {
	if id == nil {
		return domain.ErrUnauthorized
	}
	if !r.May(ctx, id, tool) {
		return domain.ErrForbidden
	}
	c := &Call{Env: r.Env, ID: id, Now: r.Env.Now(), runner: r}
	err := r.tx(ctx, kind, c, tool, func() error {
		if err := fn(c); err != nil {
			return err
		}
		if kind == Read {
			return nil
		}
		return writeAudit(ctx, c, auditAs)
	})
	if err != nil && kind != Read {
		audit.Denied(ctx, r.Pool, id, auditAs, "", "", err)
	}
	return err
}

// Reading runs fn in a read-only transaction with the rights the caller has in
// it. What they may read is asked there, with Call.May.
func (r *Runner) Reading(ctx context.Context, id *domain.Identity, fn func(c *Call) error) error {
	if id == nil {
		return domain.ErrUnauthorized
	}
	c := &Call{Env: r.Env, ID: id, Now: r.Env.Now(), runner: r}
	return r.tx(ctx, Read, c, "", func() error { return fn(c) })
}

// As returns a call for somebody within a running system call: what they may
// see is asked with their rights, in the same transaction.
func (c *Call) As(id *domain.Identity) *Call {
	return &Call{Env: c.Env, ID: id, Tx: c.Tx, Now: c.Now, runner: c.runner, modules: c.modules}
}

// Nested runs fn in a savepoint: its failure undoes only its own work.
func (c *Call) Nested(ctx context.Context, fn func(c *Call) error) error {
	return pgx.BeginFunc(ctx, c.Tx, func(tx pgx.Tx) error {
		inner := *c
		inner.Tx = tx
		err := fn(&inner)
		c.touched, c.sources = inner.touched, inner.sources
		return err
	})
}

// System runs the Hub's own background work in a transaction.
func (r *Runner) System(ctx context.Context, fn func(c *Call) error) error {
	c := &Call{Env: r.Env, Now: r.Env.Now(), runner: r}
	return pgx.BeginFunc(ctx, r.Pool, func(tx pgx.Tx) (err error) {
		c.Tx = tx
		if c.modules, err = loadModules(ctx, tx); err != nil {
			return err
		}
		return fn(c)
	})
}

// AtBoundary runs fn with the modules and rights as they are once no switch off
// or withdrawal is under way: everything confirmed so far is seen. The boundary
// is let go when fn returns, and nothing fn wrote stays; it is for a last look
// before something that cannot be taken back, such as a request elsewhere.
func (c *Call) AtBoundary(ctx context.Context, fn func(c *Call) error) error {
	tx, err := c.Tx.Begin(ctx) // a savepoint: its end releases the lock
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
	if err := db.HoldRights(ctx, tx); err != nil {
		return err
	}
	inner := *c
	inner.Tx = tx
	if inner.modules, err = loadModules(ctx, tx); err != nil {
		return err
	}
	return fn(&inner)
}

// Taken tells that a value that has to be unique is there already.
func Taken(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505"
}
