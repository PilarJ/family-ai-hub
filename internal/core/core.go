// Package core keeps what every record of every family module shares: who sees
// it, its version, history, links, files and search. Modules never write their
// own condition on a space; they use Visible and Args.
package core

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"familyhub/internal/audit"
	"familyhub/internal/i18n"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"familyhub/internal/czech"
	"familyhub/internal/domain"
	"familyhub/internal/memory"
	"familyhub/internal/ops"

	"github.com/jackc/pgx/v5"
)

// Object is the common part of a record. Modules embed it in their answers, so
// every write returns the id, the version and who can see the record.
type Object struct {
	ID         string     `json:"id"`
	Kind       string     `json:"kind"`
	Space      string     `json:"space"`      // slug
	Visibility string     `json:"visibility"` // in words
	Title      string     `json:"title"`
	Quiet      bool       `json:"quiet,omitempty"` // never on a panel nor by voice
	Version    int        `json:"version"`
	Author     string     `json:"author"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
	ArchivedAt *time.Time `json:"archived_at,omitempty"`

	SpaceID     string           `json:"-"`
	SpaceKind   domain.SpaceKind `json:"-"`
	AuthorID    string           `json:"-"`
	ContainerID string           `json:"-"`
	Module      string           `json:"-"`
	// Writable: the caller's role may change records of this space.
	Writable bool `json:"-"`
}

// Kind describes a sort of records.
type Kind struct {
	Name   string // as in objects.kind
	Module string
	Label  string // Czech, singular: "úkol"
	Table  string // its own table keyed by object_id, for exports; may be empty
	URL    string // web page, the id is appended
	Tool   string // the read operation a caller needs to be shown it in a search
	// Needs is the right to read a kind that has no Tool because it is never
	// listed on its own, such as a series: an answer that tells something about
	// one is repeated only to who still has it.
	Needs string
	// See narrows who is shown a record beyond Visible and Tool: in a search, the
	// history, files, an export and by its ID. It must not call Load. May be nil.
	See func(ctx context.Context, c *ops.Call, objectID string) (bool, error)
	// Export changes the row of Table before it is written out for the caller,
	// for example leaves out what only its author may read. May be nil.
	Export func(ctx context.Context, c *ops.Call, row map[string]any)
	// Refs are the places in the structured columns of Table that hold the ID of
	// a record, as column.key. An export looks nowhere else inside them.
	Refs []string
}

var kinds = map[string]Kind{}

// Register introduces a kind; called while the program starts.
func Register(list ...Kind) {
	for _, k := range list {
		if _, dup := kinds[k.Name]; dup {
			panic("kind " + k.Name + " registered twice")
		}
		kinds[k.Name] = k
		audit.RecordTools[k.Name] = k.Tool
	}
}

// Kinds are all registered kinds.
func Kinds() []Kind { return slices.Collect(maps.Values(kinds)) }

func init() {
	ops.StillReadable = func(ctx context.Context, c *ops.Call, ids []string) (bool, error) {
		for _, id := range ids {
			o, err := Load(ctx, c, "", id)
			if errors.Is(err, domain.ErrNotFound) {
				// A removed record is asked by what is left of it.
				var was bool
				if o, was, err = removed(ctx, c, id); err != nil {
					return false, err
				} else if was {
					if _, ok := c.ID.RoleIn(o.SpaceID); !ok || !mayReadSort(ctx, c, o) {
						return false, nil
					}
					continue
				}
				// Or a note of the family memory, by the rule it is read with.
				if !c.ID.CanUseTool(domain.ToolMemorySearch) || c.ID.Principal.SharedDevice() {
					return false, nil
				}
				if notes, err := memory.Linked(ctx, c.Tx, c.ID, []string{id}); err != nil || len(notes) == 0 {
					return false, err
				}
				continue
			} else if err != nil {
				return false, err
			}
			if !mayReadSort(ctx, c, o) {
				return false, nil
			}
		}
		return true, nil
	}
}

func KindOf(name string) Kind { return kinds[name] }

// mayReadSort: the caller has the right to read records of this sort now.
func mayReadSort(ctx context.Context, c *ops.Call, o Object) bool {
	k := kinds[o.Kind]
	// A kind without a tool of its own, such as a series, may still need one.
	tool := cmp.Or(k.Tool, k.Needs)
	return (tool == "" || c.May(ctx, tool)) && (o.Module == "" || c.ModuleOn(ctx, o.Module))
}

// removed tells what is left of a removed record: its kind and space.
func removed(ctx context.Context, c *ops.Call, objectID string) (o Object, was bool, err error) {
	err = c.Tx.QueryRow(ctx, `SELECT kind, module, space_id::text FROM objects WHERE id=$1 AND deleted_at IS NOT NULL`, objectID).
		Scan(&o.Kind, &o.Module, &o.SpaceID)
	if errors.Is(err, pgx.ErrNoRows) {
		return o, false, nil
	}
	return o, err == nil, err
}

// Visible is the only visibility rule, for the objects row under alias. It
// belongs in WHERE next to Args, before any counting, ranking or limit.
//
// People read everything in their spaces. A shared device reads the family
// space only, there only what was published for it and is not quiet. A call of
// an identity that is Aloud leaves quiet records out too.
func Visible(alias string) string {
	o := alias
	return `(` + o + `.deleted_at IS NULL AND ((` + o + `.space_id = ANY(@scope_full::uuid[])
			AND NOT (@scope_aloud::boolean AND (` + o + `.quiet
				OR EXISTS (SELECT 1 FROM objects oq WHERE oq.id = ` + o + `.container_id AND oq.quiet))))
		OR (` + o + `.space_id = ANY(@scope_shared::uuid[]) AND NOT ` + o + `.quiet
			AND NOT EXISTS (SELECT 1 FROM objects oc WHERE oc.id = ` + o + `.container_id AND (oc.quiet OR oc.deleted_at IS NOT NULL))
			AND EXISTS (SELECT 1 FROM publications op WHERE op.principal_id = @scope_me::uuid AND op.module = ` + o + `.module
				AND (op.object_id IS NULL OR op.object_id = ` + o + `.id OR op.object_id = ` + o + `.container_id)))))`
}

// Args are the parameters of Visible together with the query's own. A
// background call without an identity sees nothing.
func Args(c *ops.Call, more pgx.NamedArgs) pgx.NamedArgs { return ArgsFor(c.ID, more) }

func ArgsFor(id *domain.Identity, more pgx.NamedArgs) pgx.NamedArgs {
	full, shared, me := []string{}, []string{}, "00000000-0000-0000-0000-000000000000"
	if id != nil {
		me = id.Principal.ID
		for _, a := range id.Access {
			switch {
			case a.PublishedOnly() || id.Principal.SharedDevice():
				if a.Space.Kind == domain.SpaceFamily {
					shared = append(shared, a.Space.ID)
				}
			case a.Space.Kind == domain.SpaceWork:
				// the company is a realm of its own
			default:
				full = append(full, a.Space.ID)
			}
		}
	}
	args := pgx.NamedArgs{"scope_full": full, "scope_shared": shared, "scope_me": me, "scope_aloud": id != nil && id.Aloud}
	for k, v := range more {
		args[k] = v
	}
	return args
}

// Columns selects an Object; From joins what they need. Use Scan with them.
const (
	Columns = `o.id::text, o.kind, sp.slug, o.title, o.quiet, o.version, au.display_name, o.created_at, o.updated_at, o.archived_at,
		o.space_id::text, sp.kind, sp.name, o.author_id::text, coalesce(o.container_id::text,''), o.module`
	From = ` FROM objects o JOIN spaces sp ON sp.id = o.space_id JOIN principals au ON au.id = o.author_id `
)

// Dest is the scan target of Columns. Call Done after scanning.
func (o *Object) Dest() []any {
	return []any{&o.ID, &o.Kind, &o.Space, &o.Title, &o.Quiet, &o.Version, &o.Author, &o.CreatedAt, &o.UpdatedAt, &o.ArchivedAt,
		&o.SpaceID, &o.SpaceKind, &o.Visibility, &o.AuthorID, &o.ContainerID, &o.Module}
}

// Done finishes a scanned object for the caller.
func (o *Object) Done(id *domain.Identity) {
	o.CreatedAt, o.UpdatedAt = o.CreatedAt.UTC(), o.UpdatedAt.UTC()
	switch o.SpaceKind {
	case domain.SpacePrivate:
		o.Visibility = i18n.T("jen vy")
	case domain.SpaceParents:
		o.Visibility = i18n.T("rodiče")
	case domain.SpaceFamily:
		o.Visibility = i18n.T("celá rodina")
	case domain.SpaceHome:
		o.Visibility = i18n.T("kdo má přístup k domácnosti")
	}
	if id != nil {
		a, ok := id.RoleIn(o.SpaceID)
		o.Writable = ok && a.CanWrite() && !id.Principal.SharedDevice()
	}
}

// Load reads one visible object of a kind (empty = any).
func Load(ctx context.Context, c *ops.Call, kind, objectID string) (Object, error) {
	return load(ctx, c, kind, objectID, "")
}

func load(ctx context.Context, c *ops.Call, kind, objectID, lock string) (o Object, err error) {
	if !ValidID(objectID) {
		return o, domain.ErrNotFound
	}
	err = c.Tx.QueryRow(ctx, `SELECT `+Columns+From+` WHERE o.id = @id AND (@kind = '' OR o.kind = @kind) AND `+Visible("o")+lock,
		Args(c, pgx.NamedArgs{"id": objectID, "kind": kind})).Scan(o.Dest()...)
	if errors.Is(err, pgx.ErrNoRows) {
		return o, domain.ErrNotFound
	}
	if err == nil {
		err = see(ctx, c, o.Kind, o.ID)
	}
	if err != nil {
		return Object{}, err
	}
	o.Done(c.ID)
	return o, nil
}

// see asks the rule of the kind itself, after Visible. A record of a kind the
// program no longer has, left over by a removed module, is shown to nobody.
func see(ctx context.Context, c *ops.Call, kind, objectID string) error {
	k, known := kinds[kind]
	if !known {
		return domain.ErrNotFound
	}
	if k.See == nil {
		return nil
	}
	ok, err := k.See(ctx, c, objectID)
	if err == nil && !ok {
		err = domain.ErrNotFound
	}
	return err
}

// Lock reads an object for a change and holds its row and the caller's grant to
// the end of the transaction, so access taken away meanwhile stops the change.
// version 0 means the caller does not insist on the one it saw. Whether the
// caller may change it is up to the module: Writable, or a rule of its own.
func Lock(ctx context.Context, c *ops.Call, kind, objectID string, version int) (Object, error) {
	o, err := load(ctx, c, kind, objectID, ` FOR UPDATE OF o`)
	if err != nil {
		return o, err
	}
	if err := holdGrant(ctx, c, o.SpaceID); err != nil {
		return o, err
	}
	if version != 0 && version != o.Version {
		return o, domain.ErrVersionConflict
	}
	return o, nil
}

// LockWritable is Lock for callers whose role may write in the space.
func LockWritable(ctx context.Context, c *ops.Call, kind, objectID string, version int) (Object, error) {
	o, err := Lock(ctx, c, kind, objectID, version)
	if err == nil && !o.Writable {
		err = domain.ErrForbidden
	}
	return o, err
}

// holdGrant verifies the membership again inside the transaction. The identity
// was read before it began.
func holdGrant(ctx context.Context, c *ops.Call, spaceID string) error {
	if c.ID == nil {
		return nil
	}
	a, ok := c.ID.RoleIn(spaceID)
	if !ok {
		return domain.ErrNotFound
	}
	var one int
	err := c.Tx.QueryRow(ctx, `SELECT 1 FROM memberships m JOIN principals p ON p.id = m.principal_id
		WHERE m.space_id=$1 AND m.principal_id=$2 AND m.role=$3 AND m.revoked_at IS NULL AND p.status='active' FOR SHARE OF m`,
		spaceID, c.ID.Principal.ID, string(a.Role)).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrNotFound
	}
	return err
}

// New describes a record to be created.
type New struct {
	Kind      string
	Space     string // as the caller named it; empty = private
	Container string // object id: its space is used and Space ignored
	Title     string
	Body      string // other searchable text; not stored
	Quiet     bool
	// Allow permits a caller without the right to write in the space, after the
	// module checked a rule of its own (voice adds to a published list). Without a
	// container it is only for shared devices: into the family space, when the
	// whole module is published for them.
	Allow bool
	// By is set for records the Hub itself makes, such as the next occurrence of
	// a series: whose they are, with no caller to check. Container, if given,
	// must be a record of that space.
	By *Owner
}

// Owner of a record made by the Hub.
type Owner struct{ SpaceID, AuthorID string }

// SpaceFor resolves a space the caller may write to.
func SpaceFor(c *ops.Call, name string) (domain.Access, error) {
	a, err := c.ID.ResolveSpace(name)
	if err != nil {
		return a, domain.ErrNotFound.WithMessage(i18n.T("Takový prostor neexistuje nebo k němu nemáte přístup."))
	}
	if !a.CanWrite() || a.Space.Kind == domain.SpaceWork || c.ID.Principal.SharedDevice() {
		return a, domain.ErrForbidden.WithMessage(i18n.T("Do tohoto prostoru nemůžete zapisovat."))
	}
	return a, nil
}

// Insert creates the common row and its first event.
func Insert(ctx context.Context, c *ops.Call, n New) (Object, error) {
	k, ok := kinds[n.Kind]
	if !ok {
		return Object{}, errors.New("core: unknown kind " + n.Kind)
	}
	title, err := cleanTitle(n.Title)
	if err != nil {
		return Object{}, err
	}
	var spaceID, authorID string
	var container *string
	if n.By == nil {
		authorID = c.ID.Principal.ID
	}
	switch {
	case n.By != nil:
		spaceID, authorID = n.By.SpaceID, n.By.AuthorID
		if n.Container != "" {
			container = &n.Container
		}
	case n.Container == "" && n.Allow && c.ID.Principal.SharedDevice():
		// What a device saves is seen by the whole family, so it has to be said.
		if a, err := c.ID.ResolveSpace(n.Space); n.Space == "" || err != nil || a.Space.Kind != domain.SpaceFamily {
			return Object{}, domain.ErrForbidden.WithMessage(i18n.T("Společné zařízení ukládá jen do rodinného prostoru, kde to uvidí všichni. Potvrďte to volbou space rodinného prostoru; soukromé věci zadejte ze svého účtu."))
		}
		if spaceID, err = publishedSpace(ctx, c, k.Module); err != nil {
			return Object{}, err
		}
	case n.Container != "":
		parent, err := Lock(ctx, c, "", n.Container, 0)
		if err != nil {
			return Object{}, err
		}
		if !parent.Writable && !n.Allow {
			return Object{}, domain.ErrForbidden
		}
		spaceID, container = parent.SpaceID, &parent.ID
	default:
		a, err := SpaceFor(c, n.Space)
		if err != nil {
			return Object{}, err
		}
		if err := holdGrant(ctx, c, a.Space.ID); err != nil {
			return Object{}, err
		}
		spaceID = a.Space.ID
	}
	var newID string
	text := title + "\n" + n.Body
	if err := c.Tx.QueryRow(ctx, `INSERT INTO objects(kind,module,space_id,author_id,container_id,title,quiet,search,words,created_at,updated_at)
		VALUES($1,$2,$3,$4,$5,$6,$7,array_to_tsvector($8::text[]),$9,$10,$10) RETURNING id::text`,
		n.Kind, k.Module, spaceID, authorID, container, title, n.Quiet, vector(text), czech.Index(text), c.Now).Scan(&newID); err != nil {
		return Object{}, err
	}
	c.Touch(n.Kind, newID, spaceID)
	if err := Event(ctx, c, newID, "created", nil); err != nil {
		return Object{}, err
	}
	if n.By != nil {
		return byID(ctx, c, newID)
	}
	return load(ctx, c, n.Kind, newID, "")
}

// byID reads an object for the Hub's own work, with nobody's rights.
func byID(ctx context.Context, c *ops.Call, objectID string) (o Object, err error) {
	err = c.Tx.QueryRow(ctx, `SELECT `+Columns+From+` WHERE o.id=$1 AND o.deleted_at IS NULL FOR UPDATE OF o`, objectID).Scan(o.Dest()...)
	if errors.Is(err, pgx.ErrNoRows) {
		return o, domain.ErrNotFound
	}
	o.Done(c.ID)
	return o, err
}

// LockSystem locks an object for the Hub's own work, such as preparing the next
// occurrence. Never use it to answer a caller.
func LockSystem(ctx context.Context, c *ops.Call, objectID string) (Object, error) {
	return byID(ctx, c, objectID)
}

// publishedSpace is the family space when the module is published as a whole
// for the calling shared device.
func publishedSpace(ctx context.Context, c *ops.Call, module string) (string, error) {
	for _, a := range c.ID.Access {
		if a.Space.Kind != domain.SpaceFamily {
			continue
		}
		if err := holdGrant(ctx, c, a.Space.ID); err != nil {
			return "", err
		}
		var ok bool
		if err := c.Tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM publications WHERE principal_id=$1 AND module=$2 AND object_id IS NULL)`,
			c.ID.Principal.ID, module).Scan(&ok); err != nil {
			return "", err
		}
		if ok {
			return a.Space.ID, nil
		}
	}
	return "", domain.ErrForbidden.WithMessage(i18n.T("Toto zařízení sem nesmí zapisovat. Povolí to vlastník ve správě účtu zařízení."))
}

func vector(text string) []string {
	v := czech.Vector(text)
	if v == nil {
		return []string{}
	}
	return v
}

func cleanTitle(s string) (string, error) {
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return "", domain.ErrInvalid.WithMessage(i18n.T("Chybí název."))
	}
	if utf8.RuneCountInString(s) > 300 {
		return "", domain.ErrInvalid.WithMessage(i18n.T("Název může mít nejvýš 300 znaků."))
	}
	return s, nil
}

// Change is what Update may alter in the common row. nil = leave.
type Change struct {
	Title    *string
	Quiet    *bool
	Archived *bool
	// Body is the full other searchable text; needed whenever it or the title changes.
	Body *string
}

// Update raises the version and records the event. Call it for every change of
// a record, also when only the module's own table changed. detail is shown in
// the history: ids, dates and states, no texts.
func Update(ctx context.Context, c *ops.Call, o *Object, ch Change, action string, detail map[string]any) error {
	if ch.Title != nil {
		t, err := cleanTitle(*ch.Title)
		if err != nil {
			return err
		}
		o.Title = t
	}
	if ch.Quiet != nil {
		o.Quiet = *ch.Quiet
	}
	if ch.Archived != nil {
		o.ArchivedAt = nil
		if *ch.Archived {
			o.ArchivedAt = &c.Now
		}
	}
	var search []string
	var words *string
	if ch.Title != nil || ch.Body != nil {
		text := o.Title
		if ch.Body != nil {
			text += "\n" + *ch.Body
		}
		w := czech.Index(text)
		search, words = vector(text), &w
	}
	err := c.Tx.QueryRow(ctx, `UPDATE objects SET title=$2, quiet=$3, archived_at=$4, version=version+1, updated_at=$5,
		search=CASE WHEN $7::text IS NULL THEN search ELSE array_to_tsvector($6::text[]) END, words=coalesce($7,words)
		WHERE id=$1 AND deleted_at IS NULL RETURNING version`, o.ID, o.Title, o.Quiet, o.ArchivedAt, c.Now, search, words).Scan(&o.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrNotFound
	}
	if err != nil {
		return err
	}
	o.UpdatedAt = c.Now
	c.Touch(o.Kind, o.ID, o.SpaceID)
	return Event(ctx, c, o.ID, action, detail)
}

// Delete takes the record out of every list and search at once. Files go with
// it; history stays without texts.
func Delete(ctx context.Context, c *ops.Call, o *Object) error {
	if _, err := c.Tx.Exec(ctx, `DELETE FROM files WHERE object_id=$1`, o.ID); err != nil {
		return err
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE objects SET deleted_at=$2, updated_at=$2, title='', words='', search=''::tsvector, version=version+1
		WHERE id=$1`, o.ID, c.Now); err != nil {
		return err
	}
	c.Touch(o.Kind, o.ID, o.SpaceID)
	return Event(ctx, c, o.ID, "deleted", nil)
}

// Event adds to the history of a record.
func Event(ctx context.Context, c *ops.Call, objectID, action string, detail map[string]any) error {
	var who *string
	if c.ID != nil {
		who = &c.ID.Principal.ID
	}
	if detail == nil {
		detail = map[string]any{}
	}
	_, err := c.Tx.Exec(ctx, `INSERT INTO object_events(object_id,at,principal_id,action,detail) VALUES($1,$2,$3,$4,$5)`,
		objectID, c.Now, who, action, detail)
	return err
}

// HistoryItem is one line of a record's history.
type HistoryItem struct {
	At     time.Time       `json:"at"`
	Who    string          `json:"who"`
	Action string          `json:"action"`
	Detail json.RawMessage `json:"detail"`
}

// History of an object the caller already loaded, newest first.
func History(ctx context.Context, c *ops.Call, objectID string, limit int) ([]HistoryItem, error) {
	rows, err := c.Tx.Query(ctx, `SELECT e.at, coalesce(p.display_name,'Hub'), e.action, e.detail FROM object_events e
		LEFT JOIN principals p ON p.id=e.principal_id WHERE e.object_id=$1 ORDER BY e.id DESC LIMIT $2`, objectID, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (h HistoryItem, err error) {
		err = r.Scan(&h.At, &h.Who, &h.Action, &h.Detail)
		h.At = h.At.UTC()
		return h, err
	})
}

// Link connects two records. The caller must be able to see the target; use
// Lock on the source first. Linking twice is no error.
func Link(ctx context.Context, c *ops.Call, from, to, relation string) error {
	if _, err := Load(ctx, c, "", to); err != nil {
		return err
	}
	_, err := c.Tx.Exec(ctx, `INSERT INTO object_links(from_id,to_id,relation,created_at) VALUES($1,$2,$3,$4) ON CONFLICT DO NOTHING`,
		from, to, relation, c.Now)
	return err
}

func Unlink(ctx context.Context, c *ops.Call, from, to, relation string) error {
	_, err := c.Tx.Exec(ctx, `DELETE FROM object_links WHERE from_id=$1 AND to_id=$2 AND relation=$3`, from, to, relation)
	return err
}

// Linked returns the visible records linked with an object in either direction.
// A linked record the caller cannot see is left out without a trace, also by the
// rule of its kind.
func Linked(ctx context.Context, c *ops.Call, objectID, relation string) ([]Object, error) {
	rows, err := c.Tx.Query(ctx, `SELECT `+Columns+From+` WHERE o.id IN (
			SELECT to_id FROM object_links WHERE from_id=@id AND (@relation='' OR relation=@relation)
			UNION SELECT from_id FROM object_links WHERE to_id=@id AND (@relation='' OR relation=@relation))
		AND `+Visible("o")+` ORDER BY o.updated_at DESC`, Args(c, pgx.NamedArgs{"id": objectID, "relation": relation}))
	if err != nil {
		return nil, err
	}
	found, err := Collect(rows, c.ID)
	if err != nil {
		return nil, err
	}
	// The limit counts only what is shown.
	out := found[:0]
	for _, o := range found {
		if len(out) == 200 {
			break
		}
		switch err := see(ctx, c, o.Kind, o.ID); {
		case err == nil:
			out = append(out, o)
		case !errors.Is(err, domain.ErrNotFound):
			return nil, err
		}
	}
	return out, nil
}

// Collect reads rows of Columns alone.
func Collect(rows pgx.Rows, id *domain.Identity) ([]Object, error) {
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (o Object, err error) {
		err = r.Scan(o.Dest()...)
		o.Done(id)
		return o, err
	})
}

// ValidID accepts the textual form of a uuid only, so that a malformed one is
// "not found" and never a database error.
func ValidID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, r := range s {
		dash := i == 8 || i == 13 || i == 18 || i == 23
		if dash != (r == '-') || (!dash && !strings.ContainsRune("0123456789abcdefABCDEF", r)) {
			return false
		}
	}
	return true
}

// Person is a member of the household as others see them.
type Person struct {
	ID      string         `json:"-"`
	Name    string         `json:"name"`
	Display string         `json:"display_name"`
	Profile domain.Profile `json:"profile"`
}

// Readers are the people who can read records of a space. The caller must be
// one of them.
func Readers(ctx context.Context, c *ops.Call, spaceID string) ([]Person, error) {
	if c.ID != nil {
		if _, ok := c.ID.RoleIn(spaceID); !ok {
			return nil, domain.ErrNotFound
		}
	}
	rows, err := c.Tx.Query(ctx, `SELECT p.id::text, p.name, p.display_name, p.profile FROM memberships m JOIN principals p ON p.id=m.principal_id
		WHERE m.space_id=$1 AND m.revoked_at IS NULL AND p.status='active' AND p.profile IN ('adult','child') ORDER BY p.display_name`, spaceID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (p Person, err error) {
		err = r.Scan(&p.ID, &p.Name, &p.Display, &p.Profile)
		return p, err
	})
}

// FindReader picks a person by login or display name among those who can read
// the space. "me" is the caller.
func FindReader(ctx context.Context, c *ops.Call, spaceID, name string) (Person, error) {
	people, err := Readers(ctx, c, spaceID)
	if err != nil {
		return Person{}, err
	}
	want := czech.Normalize(strings.TrimSpace(name))
	var found []Person
	for _, p := range people {
		if (want == "me" || want == "ja") && c.ID != nil && p.ID == c.ID.Principal.ID {
			return p, nil
		}
		if p.Name == want {
			return p, nil
		}
		if czech.Normalize(p.Display) == want {
			found = append(found, p)
		}
	}
	if len(found) == 1 {
		return found[0], nil
	}
	names := make([]string, len(people))
	for i, p := range people {
		names[i] = p.Name
	}
	return Person{}, domain.ErrInvalid.WithMessage(i18n.T("Tuto osobu v daném prostoru neznám. Možnosti: ") + strings.Join(slices.Compact(names), ", ") + ".")
}

// Preference reads a personal setting into dst; false when it was never set.
func Preference(ctx context.Context, tx pgx.Tx, principalID, key string, dst any) (bool, error) {
	err := tx.QueryRow(ctx, `SELECT value FROM preferences WHERE principal_id=$1 AND key=$2`, principalID, key).Scan(dst)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func SetPreference(ctx context.Context, c *ops.Call, key string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = c.Tx.Exec(ctx, `INSERT INTO preferences(principal_id,key,value,updated_at) VALUES($1,$2,$3,$4)
		ON CONFLICT (principal_id,key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`, c.ID.Principal.ID, key, raw, c.Now)
	return err
}
