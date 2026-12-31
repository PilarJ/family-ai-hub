package connect

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"familyhub/internal/db/dbtest"
	"familyhub/internal/domain"
	"familyhub/internal/gateway"
	"familyhub/internal/gateway/gwapi"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var ctx = context.Background()

const baseURL = "http://hub.test"

var secretKey = []byte("0123456789abcdef0123456789abcdef")

// shop is a fake foreign server. It records what reached it and with which
// credential.
type shop struct {
	*httptest.Server
	mcp *mcp.Server

	mu     sync.Mutex
	calls  []string // "<credential> <tool> <arguments>"
	header string
	hang   chan struct{}
}

func newShop(t *testing.T) *shop {
	t.Helper()
	s := &shop{header: "Authorization", mcp: mcp.NewServer(&mcp.Implementation{Name: "shop", Version: "1"}, nil)}
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s.mcp }, &mcp.StreamableHTTPOptions{Stateless: true})
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		hang := s.hang
		s.mu.Unlock()
		if hang != nil {
			select {
			case <-hang:
			case <-r.Context().Done():
			}
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(s.Close)
	s.tool("cart", "Show the cart")
	s.tool("add", "Add to the cart")
	s.tool("order", "Send the order")
	return s
}

func (s *shop) tool(name, description string) {
	s.mcp.AddTool(&mcp.Tool{Name: name, Description: description, InputSchema: map[string]any{"type": "object"}},
		func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			s.mu.Lock()
			defer s.mu.Unlock()
			credential := req.Extra.Header.Get(s.header)
			s.calls = append(s.calls, credential+" "+req.Params.Name+" "+string(req.Params.Arguments))
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "data of " + credential}}}, nil
		})
}

func (s *shop) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.calls...)
}

type world struct {
	t       *testing.T
	pool    *pgxpool.Pool
	s       *Service
	gw      Gateway
	people  map[string]domain.Principal
	gateway *httptest.Server
}

func newWorld(t *testing.T) *world {
	t.Helper()
	pool := dbtest.New(t)
	h, err := gateway.NewHandler(gateway.Config{Key: "k", BreakerFailures: 1000})
	if err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, pool: pool, people: map[string]domain.Principal{}, gateway: httptest.NewServer(h)}
	t.Cleanup(w.gateway.Close)
	w.gw = gwapi.New(w.gateway.URL, "k")
	w.use(w.gw)
	for _, p := range []struct {
		name    string
		profile domain.Profile
		owner   bool
	}{{"adam", domain.ProfileAdult, true}, {"eva", domain.ProfileAdult, false}, {"baruska", domain.ProfileChild, false}, {"mic", domain.ProfileVoice, false}} {
		person := domain.Principal{Name: p.name, DisplayName: p.name, Kind: "human", Profile: p.profile, IsOwner: p.owner, Status: "active"}
		w.must(pool.QueryRow(ctx, `INSERT INTO principals(kind,profile,name,display_name,is_owner)
			VALUES('human',$1,$2,$2,$3) RETURNING id::text`, p.profile, p.name, p.owner).Scan(&person.ID))
		w.people[p.name] = person
	}
	return w
}

func (w *world) use(g Gateway) {
	s, err := New(Config{Pool: w.pool, SecretKey: secretKey, Gateway: g, BaseURL: baseURL})
	w.must(err)
	w.s = s
}

func (w *world) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

// connection makes a fresh connection of a member, as a sign-in would.
func (w *world) connection(name string, kind domain.ConnectionKind) *domain.Identity {
	w.t.Helper()
	id := &domain.Identity{Principal: w.people[name], ConnectionKind: kind}
	w.must(w.pool.QueryRow(ctx, `INSERT INTO connections(principal_id,kind,client_name,audience)
		VALUES($1,$2,'test','private') RETURNING id::text`, id.Principal.ID, kind).Scan(&id.ConnectionID))
	return id
}

func (w *world) web(name string) *domain.Identity { return w.connection(name, domain.ConnSession) }
func (w *world) ai(name string) *domain.Identity  { return w.connection(name, domain.ConnPAT) }

// server adds a shop. The mode is household or member.
func (w *world) server(slug, url, auth, mode string) string {
	w.t.Helper()
	in := ServerInput{Slug: slug, Name: "Obchod " + slug, Kind: "remote", URL: url, AllowPrivate: true, Auth: auth, AccountMode: mode}
	if auth == "header" {
		in.Header = "X-Api-Key"
	}
	id, err := w.s.AddServer(ctx, w.web("adam"), in)
	w.must(err)
	return id
}

// approve syncs the server and allows its tools with the given classes.
func (w *world) approve(serverID string, classes map[string]string) map[string]string {
	w.t.Helper()
	owner := w.web("adam")
	_, err := w.s.TestServer(ctx, owner, serverID)
	w.must(err)
	tools, err := w.s.Tools(ctx, owner, serverID)
	w.must(err)
	ids := map[string]string{}
	for _, tool := range tools {
		ids[tool.Name] = tool.ID
		if class := classes[tool.Name]; class != "" {
			w.must(w.s.Approve(ctx, owner, tool.ID, class, tool.Fingerprint))
		}
	}
	return ids
}

func (w *world) fingerprint(server, tool string) string {
	w.t.Helper()
	tools, err := w.s.Tools(ctx, w.web("adam"), server)
	w.must(err)
	for _, x := range tools {
		if x.Name == tool {
			return x.Fingerprint
		}
	}
	w.t.Fatal("no tool")
	return ""
}

func (w *world) grant(toolID, member string) {
	w.t.Helper()
	w.must(w.s.SetGrant(ctx, w.web("adam"), toolID, member, true))
}

func (w *world) offered(id *domain.Identity) string {
	w.t.Helper()
	list, err := w.s.Offered(ctx, id)
	w.must(err)
	names := []string{}
	for _, tool := range list {
		names = append(names, tool.Name)
	}
	return strings.Join(names, " ")
}

func (w *world) call(id *domain.Identity, tool, args string) (*Answer, error) {
	return w.s.Call(ctx, id, tool, json.RawMessage(args))
}

func text(a *Answer) string {
	if a == nil || len(a.Content) == 0 {
		return ""
	}
	return a.Content[0].Text
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	var e *domain.Error
	if !errors.As(err, &e) || e.Code != code {
		t.Fatalf("got %v, want %s", err, code)
	}
}
