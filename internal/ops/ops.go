// Package ops defines what the family modules can do. One definition of an
// operation is its MCP tool, its REST route, its OpenAPI entry and what the web
// pages call, so a rule cannot hold in one of them and miss in another.
package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Kind says what an operation does to the data.
type Kind int

const (
	Read   Kind = iota // runs in a read-only transaction
	Create             // repeating it without request_id makes another record
	Change
	Withdraw // a Change that takes a right away: it waits for the running ones
	// Narrow is a Change that may take a record from somebody who could learn of
	// it: it waits for the requests elsewhere that are under way, not for other
	// changes. No operation is defined with it; Do sees it from the input.
	Narrow
)

// Everyone who may be offered an operation. What they see is decided by core.
var (
	Adults  = []domain.Profile{domain.ProfileAdult}
	People  = []domain.Profile{domain.ProfileAdult, domain.ProfileChild}
	AllUse  = []domain.Profile{domain.ProfileAdult, domain.ProfileChild, domain.ProfileVoice, domain.ProfilePanel}
	Speak   = []domain.Profile{domain.ProfileAdult, domain.ProfileChild, domain.ProfileVoice}
	Display = []domain.Profile{domain.ProfileAdult, domain.ProfileChild, domain.ProfilePanel}
)

// Env is what operations may use besides the database.
type Env struct {
	Pool     *pgxpool.Pool
	Clock    func() time.Time // nil = time.Now; tests set it
	Location *time.Location
	Home     domain.Home // nil where Home Assistant is not reachable
	Push     Pusher      // nil where phones cannot be reached
	FilesKey []byte      // 32 bytes; empty = files cannot be stored or read here
	BaseURL  string      // of the private web pages, for links
	Demo     bool
}

// Pusher delivers notifications to phones with the Home Assistant app.
type Pusher interface {
	PushServices(ctx context.Context) (Phones, error)
	Push(ctx context.Context, m PushMessage) error
}

// Phones are the mobile_app_... services of one connection of Home Assistant.
type Phones struct {
	Instance string   `json:"instance"` // changes with the address or the token
	Services []string `json:"services"`
}

// ErrOtherHome: the phone was confirmed on another Home Assistant than the one
// connected now. The same name may belong to somebody else there.
var ErrOtherHome = errors.New("another home assistant is connected")

// PushMessage travels through a Home Assistant other people share.
type PushMessage struct {
	Instance string       `json:"instance"` // sent only if this one is connected
	Service  string       `json:"service"`
	Title    string       `json:"title"`
	Body     string       `json:"body"`
	URL      string       `json:"url,omitempty"`
	Tag      string       `json:"tag,omitempty"` // a later message with the same tag replaces this one
	Actions  []PushAction `json:"actions,omitempty"`
}

type PushAction struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

func (e *Env) Now() time.Time {
	if e.Clock != nil {
		return e.Clock().UTC()
	}
	return time.Now().UTC()
}

// Call is one running operation. ID is nil for the Hub's own background work.
type Call struct {
	*Env
	ID  *domain.Identity
	Tx  pgx.Tx
	Now time.Time // one moment for the whole operation

	touched []touch
	sources []string
	runner  *Runner
	modules map[string]bool // as they are in this transaction
}

// May tells whether the caller can use another operation, for answers that put
// several modules together.
func (c *Call) May(_ context.Context, tool string) bool {
	if c.ID == nil {
		return false
	}
	o, ok := c.runner.Catalog.Find(tool)
	return ok && c.ID.CanUseTool(tool) && (o.Module == "" || c.modules[o.Module])
}

// ModuleOn tells whether a module is switched on, for background work.
func (c *Call) ModuleOn(_ context.Context, key string) bool { return c.modules[key] }

type touch struct{ kind, id, space, record string }

// Touch names a record the operation created or changed; it goes to the audit.
// A repeated request gets the stored answer only while all of them are readable.
func (c *Call) Touch(kind, objectID, spaceID string) {
	c.TouchPart(kind, objectID, spaceID, "")
}

// TouchPart is Touch for what belongs to a record, such as its file: the audit
// remembers the record, so that it is asked for also after the part is gone.
func (c *Call) TouchPart(kind, objectID, spaceID, recordID string) {
	t := touch{kind, objectID, spaceID, recordID}
	if !slices.Contains(c.touched, t) {
		c.touched = append(c.touched, t)
	}
}

// Source names a record the answer tells something about without giving its ID,
// for example only its name. A repeated request needs it readable too.
func (c *Call) Source(objectIDs ...string) { c.sources = append(c.sources, objectIDs...) }

// Today is the local date of the operation.
func (c *Call) Today() time.Time {
	y, m, d := c.Now.In(c.Location).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, c.Location)
}

// Meta is the description of an operation.
type Meta struct {
	Name        string // MCP tool, e.g. todo_create
	Title       string
	Description string // Czech, tells an AI client when to use it and when not
	Route       string // e.g. "POST /v1/todos/{id}/complete"
	Module      string // empty = part of the core, always on
	Kind        Kind
	Destructive bool
	Profiles    []domain.Profile
	Schema      map[string]any // only where the one derived from the input is not enough
	// SelfOnly keeps the tool out of MCP: it is confirmed by a person in the browser.
	SelfOnly bool
	// Removes: the operation may delete a record, whatever its input says.
	Removes bool
	// Moves: its space parameter moves the record to another space.
	Moves bool
}

// Op is a defined operation.
type Op struct {
	Meta
	Input map[string]any
	// Output is the type of the answer.
	Output reflect.Type
	run    func(ctx context.Context, c *Call, raw json.RawMessage) (any, error)
}

// Texter gives an answer a sentence for people in front of the data.
type Texter interface{ Text() string }

// Define makes an operation of a function. In is a struct whose json tags are
// the parameters; the tags desc, enum, min, max and format make the schema and
// are enforced.
func Define[In, Out any](m Meta, fn func(ctx context.Context, c *Call, in In) (Out, error)) Op {
	schema := m.Schema
	if schema == nil {
		schema = schemaOf(reflect.TypeFor[In]())
	}
	if m.Kind != Read {
		schema["properties"].(map[string]any)["request_id"] = map[string]any{"type": "string", "maxLength": maxKey,
			"description": i18n.T("Jedinečný klíč požadavku. Při opakování pošli stejný, záznam nevznikne dvakrát.")}
	}
	domain.RegisterTool(m.Name, m.Profiles...)
	return Op{Meta: m, Input: schema, Output: reflect.TypeFor[Out](), run: func(ctx context.Context, c *Call, raw json.RawMessage) (any, error) {
		var in In
		if err := decode(raw, &in); err != nil {
			return nil, err
		}
		if err := check(reflect.ValueOf(&in).Elem(), ""); err != nil {
			return nil, err
		}
		return fn(ctx, c, in)
	}}
}

// narrows tells from the input, before any row is locked, that a change may
// hide, move away or delete a record: then nothing of it may still be on its way
// once the change is confirmed. A new record is on no way yet.
func (o Op) narrows(args json.RawMessage) bool {
	if o.Kind != Change {
		return false
	}
	// Read as the operation reads it; what cannot be read is refused there.
	var in struct {
		Quiet  bool    `json:"quiet"`
		Remove bool    `json:"remove"`
		Space  *string `json:"space"`
	}
	_ = json.Unmarshal(args, &in)
	return o.Destructive || o.Removes || in.Quiet || in.Remove || o.Moves && in.Space != nil
}

// Removing marks an operation that may delete a record.
func Removing(m Meta) Meta { m.Removes = true; return m }

// Moving marks an operation whose space parameter moves the record.
func Moving(m Meta) Meta { m.Moves = true; return m }

// Method and path of the REST route.
func (o Op) Method() string { m, _, _ := strings.Cut(o.Route, " "); return m }
func (o Op) Path() string   { _, p, _ := strings.Cut(o.Route, " "); return p }

// Catalog is the set of all operations of this program.
type Catalog struct {
	list   []Op
	byName map[string]int
}

// NewCatalog refuses two operations with one name or route.
func NewCatalog(sets ...[]Op) *Catalog {
	c := &Catalog{byName: map[string]int{}}
	routes := map[string]bool{}
	for _, set := range sets {
		for _, o := range set {
			if _, dup := c.byName[o.Name]; dup || routes[o.Route] || o.Method() == "" || o.Path() == "" {
				panic(fmt.Sprintf("operation %s (%s) is defined twice or incomplete", o.Name, o.Route))
			}
			if o.Module != "" && !domain.KnownModule(o.Module) {
				panic("operation " + o.Name + " belongs to an unknown module")
			}
			c.byName[o.Name], routes[o.Route] = len(c.list), true
			c.list = append(c.list, o)
		}
	}
	return c
}

func (c *Catalog) All() []Op {
	if c == nil {
		return nil
	}
	return c.list
}

func (c *Catalog) Find(name string) (Op, bool) {
	if c == nil {
		return Op{}, false
	}
	i, ok := c.byName[name]
	if !ok {
		return Op{}, false
	}
	return c.list[i], true
}

// Has tells whether this program has the module at all.
func (c *Catalog) Has(module string) bool {
	return slices.ContainsFunc(c.All(), func(o Op) bool { return o.Module == module })
}

// Shows tells whether the module has something for a kind of accounts.
func (c *Catalog) Shows(module string, p domain.Profile) bool {
	return slices.ContainsFunc(c.All(), func(o Op) bool { return o.Module == module && slices.Contains(o.Profiles, p) })
}
