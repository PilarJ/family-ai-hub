package web

// The pages over the real service of other MCP servers and a test database, so
// that what one member sees of another is what production would show.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"familyhub/internal/apps"
	"familyhub/internal/connect"
	"familyhub/internal/db/dbtest"
	"familyhub/internal/domain"
	"familyhub/internal/gateway"
	"familyhub/internal/gateway/gwapi"
	"familyhub/internal/settings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type mcpHub struct {
	settings string
	*app
	pool *pgxpool.Pool
	s    *connect.Service
	ids  map[string]*domain.Identity // session token -> who
	dir  apps.Dir
	shop *mcp.Server
	url  string
	on   bool
	// cfg is what the pages were built with, to build them again otherwise.
	cfg    Config
	orders atomic.Int32 // calls that reached the shop
}

type realSessions struct {
	*fake
	ids map[string]*domain.Identity
}

func (s realSessions) Authenticate(_ context.Context, token string, _ domain.Audience) (*domain.Identity, error) {
	if id := s.ids[token]; id != nil {
		return id, nil
	}
	return nil, domain.ErrUnauthorized
}

type realAccounts struct {
	fakeAccounts
	ids map[string]*domain.Identity
}

func (a realAccounts) ListPrincipals(context.Context, *domain.Identity) (out []domain.Principal, _ error) {
	for _, name := range []string{"baruska", "eva", "adam", "mic"} {
		out = append(out, a.ids[name].Principal)
	}
	return out, nil
}

func (a realAccounts) ListConnections(_ context.Context, _ *domain.Identity, name string) (out []domain.Connection, _ error) {
	for _, id := range a.ids {
		if id.Principal.Name == name {
			out = append(out, domain.Connection{ID: id.ConnectionID, Kind: id.ConnectionKind, ClientName: "klient " + name, Audience: domain.AudiencePrivate})
		}
	}
	return out, nil
}

const hostile = "Přidá do košíku\u202e <script>alert(1)</script>"

func (h *mcpHub) tool(name, description string) {
	h.shop.AddTool(&mcp.Tool{Name: name, Description: description, InputSchema: map[string]any{"type": "object"}},
		func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			h.orders.Add(1)
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "objednáno"}}}, nil
		})
}

func newMCPHub(t *testing.T) *mcpHub {
	t.Helper()
	ctx := context.Background()
	h := &mcpHub{pool: dbtest.New(t), ids: map[string]*domain.Identity{}, dir: apps.Dir(t.TempDir()), on: true,
		shop: mcp.NewServer(&mcp.Implementation{Name: "shop", Version: "1"}, nil)}
	h.tool("cart", hostile)
	h.tool("order", "Odešle objednávku")
	shop := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return h.shop },
		&mcp.StreamableHTTPOptions{Stateless: true}))
	t.Cleanup(shop.Close)
	h.url = shop.URL
	handler, err := gateway.NewHandler(gateway.Config{Key: "k", BreakerFailures: 1000})
	if err != nil {
		t.Fatal(err)
	}
	gw := httptest.NewServer(handler)
	t.Cleanup(gw.Close)
	h.s, err = connect.New(connect.Config{Pool: h.pool, SecretKey: []byte("0123456789abcdef0123456789abcdef"),
		Gateway: gwapi.New(gw.URL, "k"), BaseURL: "http://hub.test", AppDir: h.dir,
		On: func(context.Context) bool { return h.on }})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []struct {
		name    string
		profile domain.Profile
		owner   bool
	}{{"adam", domain.ProfileAdult, true}, {"eva", domain.ProfileAdult, false}, {"baruska", domain.ProfileChild, false}, {"mic", domain.ProfileVoice, false}} {
		who := domain.Principal{Name: p.name, DisplayName: "Člen " + p.name, Kind: "human", Profile: p.profile, IsOwner: p.owner, Status: "active"}
		if err := h.pool.QueryRow(ctx, `INSERT INTO principals(kind,profile,name,display_name,is_owner)
			VALUES('human',$1,$2,$3,$4) RETURNING id::text`, p.profile, p.name, who.DisplayName, p.owner).Scan(&who.ID); err != nil {
			t.Fatal(err)
		}
		for token, kind := range map[string]domain.ConnectionKind{p.name: domain.ConnSession, p.name + "-ai": domain.ConnPAT} {
			id := &domain.Identity{Principal: who, ConnectionKind: kind}
			if err := h.pool.QueryRow(ctx, `INSERT INTO connections(principal_id,kind,client_name,audience)
				VALUES($1,$2,'test','private') RETURNING id::text`, who.ID, kind).Scan(&id.ConnectionID); err != nil {
				t.Fatal(err)
			}
			h.ids[token] = id
		}
	}
	f := newFake()
	cfg := f.config()
	cfg.Sessions = realSessions{f, h.ids}
	cfg.Accounts = realAccounts{fakeAccounts{f}, h.ids}
	cfg.MCP = h.s
	h.settings = t.TempDir()
	cfg.Settings = settings.Dir(h.settings)
	cfg.Parts = func(context.Context) domain.Parts { return domain.Parts{MCP: h.on} }
	h.app, h.cfg = serveApp(t, f, cfg), cfg
	return h
}

// sure posts with the password.
func (h *mcpHub) sure(user, path string, kv ...string) *httptest.ResponseRecorder {
	return h.post(user, path, append([]string{"password", ownerPass}, kv...)...)
}

// to is where a change led.
func (h *mcpHub) to(w *httptest.ResponseRecorder) string {
	h.t.Helper()
	h.status(w, http.StatusSeeOther)
	return w.Header().Get("Location")
}

func (h *mcpHub) page(user, path string) string {
	h.t.Helper()
	return h.status(h.get(user, path), http.StatusOK)
}

func (h *mcpHub) count(sql string, args ...any) (n int) {
	h.t.Helper()
	if err := h.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func (h *mcpHub) exec(sql string, args ...any) {
	h.t.Helper()
	if _, err := h.pool.Exec(context.Background(), sql, args...); err != nil {
		h.t.Fatal(err)
	}
}

// server adds a shop and returns its page.
func (h *mcpHub) server(mode, auth string, more ...string) (path, serverID string) {
	h.t.Helper()
	form := append([]string{"name", "Obchod", "slug", "shop", "url", h.url, "allow_private", "1", "auth", auth, "account_mode", mode}, more...)
	path, _, _ = strings.Cut(h.to(h.sure("adam", "/settings/mcp/add", form...)), "?")
	return path, strings.TrimPrefix(path, "/settings/mcp/")
}

func (h *mcpHub) toolOf(serverID, name string) connect.Tool {
	h.t.Helper()
	tools, err := h.s.Tools(context.Background(), h.ids["adam"], serverID)
	if err != nil {
		h.t.Fatal(err)
	}
	for _, x := range tools {
		if x.Name == name {
			return x
		}
	}
	h.t.Fatal("no tool", name)
	return connect.Tool{}
}

// approve allows a tool in the browser and returns its id.
func (h *mcpHub) approve(path, serverID, name, class string) string {
	h.t.Helper()
	x := h.toolOf(serverID, name)
	h.to(h.sure("adam", path+"/tools/"+x.ID+"/approve", "class", class, "fingerprint", x.Fingerprint, "ack", "1"))
	return x.ID
}

func has(t *testing.T, body string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(body, w) {
			t.Errorf("page lacks %q:\n%s", w, body)
		}
	}
}

func lacks(t *testing.T, body string, unwanted ...string) {
	t.Helper()
	for _, w := range unwanted {
		if strings.Contains(body, w) {
			t.Errorf("page shows %q:\n%s", w, body)
		}
	}
}

func TestMCPOwnerAddsAServerAndDecidesAboutItsTools(t *testing.T) {
	h := newMCPHub(t)
	for _, path := range []string{"/settings/mcp", "/settings/mcp/add", "/settings/mcp/app"} {
		h.status(h.get("eva", path), http.StatusForbidden)
		h.status(h.get("baruska", path), http.StatusForbidden)
	}
	h.status(h.sure("eva", "/settings/mcp/add", "name", "x", "slug", "x", "url", h.url, "auth", "none"), http.StatusForbidden)

	has(t, h.page("adam", "/settings/mcp/add?template=rohlik"),
		`value="https://mcp.rohlik.cz/mcp"`, "https://www.rohlik.cz/mcp-docs", "neověř", "v e-shopu")
	lacks(t, h.page("adam", "/settings/mcp/add"), `value="https://mcp.rohlik.cz/mcp"`)

	// No password or a wrong one: nothing is stored, the key is not shown back.
	form := []string{"name", "Obchod", "slug", "shop", "url", h.url, "allow_private", "1", "auth", "bearer",
		"account_mode", "household", "secret", "tajny-klic"}
	for _, password := range [][]string{nil, {"password", "spatne"}} {
		lacks(t, h.status(h.post("adam", "/settings/mcp/add", append(password, form...)...), http.StatusBadRequest), "tajny-klic")
	}
	if h.count(`SELECT count(*) FROM mcp_servers`) != 0 {
		t.Fatal("added without the password")
	}
	h.to(h.sure("adam", "/settings/mcp/add", "name", "Obchod", "slug", "shop", "url", h.url, "auth", "none"))
	list := h.page("adam", "/settings/mcp")
	has(t, list, "Obchod")
	path := regexp.MustCompile(`href="(/settings/mcp/[0-9a-f-]{36})"`).FindStringSubmatch(list)
	if path == nil {
		t.Fatal("no link to the server", list)
	}
	// A local address needs the tick.
	has(t, h.status(h.post("adam", path[1]+"/test"), http.StatusBadGateway), `class="error"`)
	h.to(h.sure("adam", path[1]+"/remove", "sure", "1"))

	p, id := h.server("household", "bearer", "secret", "tajny-klic")
	lacks(t, h.page("adam", p), "tajny-klic")
	h.to(h.post("adam", p+"/test"))
	body := h.page("adam", p)
	has(t, body, "[Cizí server Obchod]", "&lt;script&gt;", "text cizího serveru", `name="class"`)
	lacks(t, body, "<script>alert", "\u202e")
	for _, radio := range regexp.MustCompile(`<input[^>]*name="class"[^>]*>`).FindAllString(body, -1) {
		if strings.Contains(radio, "checked") {
			t.Fatal("a class is preselected:", radio)
		}
	}

	cart := h.toolOf(id, "cart")
	approve := p + "/tools/" + cart.ID + "/approve"
	// The server does not say it only reads: the owner is told before it counts.
	has(t, h.status(h.sure("adam", approve, "class", "read", "fingerprint", cart.Fingerprint), http.StatusBadRequest),
		"Server nezaručuje, že nástroj jen čte", `name="ack"`)
	has(t, h.status(h.post("adam", approve, "class", "read", "fingerprint", cart.Fingerprint, "ack", "1"), http.StatusOK),
		`type="password"`)
	if h.toolOf(id, "cart").State != "pending" {
		t.Fatal("approved without the password")
	}
	h.to(h.sure("adam", approve, "class", "read", "fingerprint", cart.Fingerprint, "ack", "1"))
	has(t, h.page("adam", p), "Server nezaručuje, že nástroj jen čte")

	// Permissions: member x tool; the microphone only for reading tools.
	order := h.approve(p, id, "order", "order")
	body = h.page("adam", p)
	has(t, body, `value="`+cart.ID+`/mic"`, `value="`+order+`/eva"`)
	lacks(t, body, `value="`+order+`/mic"`)
	grants := []string{"tool", cart.ID, "tool", order, "g", cart.ID + "/eva", "g", order + "/baruska"}
	h.status(h.post("adam", p+"/grants", grants...), http.StatusOK)
	if h.count(`SELECT count(*) FROM mcp_grants`) != 0 {
		t.Fatal("granted without the password")
	}
	h.to(h.sure("adam", p+"/grants", grants...))
	if got := h.toolOf(id, "cart").Grants; len(got) != 1 || got[0] != "eva" {
		t.Fatal(got)
	}
	h.to(h.sure("adam", p+"/grants", "tool", cart.ID, "tool", order, "g", order+"/baruska"))
	if len(h.toolOf(id, "cart").Grants) != 0 || len(h.toolOf(id, "order").Grants) != 1 {
		t.Fatal("grants not replaced")
	}

	// A changed tool shows what it was and what it is.
	h.tool("cart", "Nově také odesílá objednávky")
	h.to(h.post("adam", p+"/test"))
	has(t, h.page("adam", p), "Změnil se", "Dříve schválené", "Přidá do košíku", "Nově také odesílá objednávky")

	// Switching off is free, switching on is not.
	h.to(h.post("adam", p+"/enabled", "enabled", "0"))
	has(t, h.status(h.post("adam", p+"/enabled", "enabled", "1"), http.StatusOK), `type="password"`)
	h.to(h.post("adam", p+"/tools/"+order+"/block"))
	// Removing needs the tick and the password.
	h.status(h.sure("adam", p+"/remove"), http.StatusBadRequest)
	h.status(h.post("adam", p+"/remove", "sure", "1"), http.StatusOK)
	h.to(h.sure("adam", p+"/remove", "sure", "1"))
	if h.count(`SELECT count(*) FROM mcp_servers`) != 0 {
		t.Fatal("not removed")
	}
}

func TestMCPMembersSeeOnlyTheirOwn(t *testing.T) {
	h := newMCPHub(t)
	p, id := h.server("member", "bearer")
	secret := "/connections/mcp/accounts/" + id + "/secret"
	h.to(h.sure("adam", secret, "secret", "klic-vlastnika"))
	h.to(h.post("adam", p+"/test"))
	cart, order := h.approve(p, id, "cart", "read"), h.approve(p, id, "order", "order")
	h.to(h.sure("adam", p+"/grants", "tool", cart, "tool", order, "g", order+"/eva", "g", order+"/baruska"))

	has(t, h.page("eva", "/connections/mcp"), "Obchod", "nepřipojeno")
	h.status(h.post("eva", secret, "secret", "klic-evy"), http.StatusBadRequest)
	h.to(h.sure("eva", secret, "secret", "klic-evy"))
	body := h.page("eva", "/connections/mcp")
	has(t, body, "připojeno", "klient eva")
	lacks(t, body, "nepřipojeno", "klic-", "klient baruska", "klient adam")
	// Her connection is not the child's.
	has(t, h.page("baruska", "/connections/mcp"), "nepřipojeno")
	h.to(h.sure("baruska", secret, "secret", "klic-barusky"))
	h.to(h.sure("baruska", "/connections/mcp/accounts/"+id+"/disconnect"))
	if h.count(`SELECT count(*) FROM mcp_accounts`) != 2 {
		t.Fatal("disconnected somebody else")
	}
	h.to(h.sure("baruska", secret, "secret", "klic-barusky"))

	// Which servers an AI connection offers: only one's own.
	mine, theirs := h.ids["eva-ai"].ConnectionID, h.ids["baruska-ai"].ConnectionID
	h.status(h.sure("eva", "/connections/mcp/offered/"+theirs, "server", id), http.StatusNotFound)
	h.status(h.post("eva", "/connections/mcp/offered/"+mine, "server", id), http.StatusOK)
	h.to(h.sure("eva", "/connections/mcp/offered/"+mine, "server", id))
	if h.count(`SELECT count(*) FROM mcp_connection_servers WHERE connection_id=$1`, mine) != 1 {
		t.Fatal("not hidden")
	}
	h.to(h.sure("eva", "/connections/mcp/offered/"+mine, "server", id, "offered", id))
	if h.count(`SELECT count(*) FROM mcp_connection_servers`) != 0 {
		t.Fatal("not offered again")
	}

	ask := func(who, item string) string {
		t.Helper()
		answer, err := h.s.Call(context.Background(), h.ids[who+"-ai"], "shop__order", json.RawMessage(`{"item":"`+item+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimPrefix(answer.Confirmation.URL, "http://hub.test")
	}
	hers, childs := ask("eva", "mléko\u202e"), ask("baruska", "bonbóny")

	all := "/connections/mcp/confirmations"
	has(t, h.page("eva", all), "Obchod", "shop__order", "čeká", "Potvrzení (1)")
	lacks(t, h.page("eva", all), "baruska")
	lacks(t, h.page("adam", all), "Člen eva")
	for _, who := range []string{"baruska", "adam"} {
		h.status(h.get(who, hers), http.StatusNotFound)
		h.status(h.post(who, hers+"/confirm", "hash", "x"), http.StatusNotFound)
		h.status(h.post(who, hers+"/reject"), http.StatusNotFound)
	}
	// The child sees it, the owner decides.
	body = h.page("baruska", childs)
	has(t, body, "bonbóny", "vlastník")
	lacks(t, body, `/confirm"`, `/reject"`)
	h.status(h.post("baruska", childs+"/confirm", "hash", "x"), http.StatusForbidden)
	has(t, h.page("adam", childs), "bonbóny", `/confirm"`)
	h.to(h.post("adam", childs+"/reject"))
	has(t, h.page("baruska", childs), "Zamítnuto")

	body = h.page("eva", hers)
	has(t, body, `&#34;item&#34;: &#34;mléko[U&#43;202E]&#34;`, "Člen eva", "Obchod", "shop__order", "Platí do", "Zamítnout")
	hash := regexp.MustCompile(`name="hash" value="([0-9a-f]+)"`).FindStringSubmatch(body)
	if hash == nil {
		t.Fatal("no hash", body)
	}
	// An old sign-in cannot confirm.
	h.exec(`UPDATE connections SET created_at=now()-interval '1 hour' WHERE id=$1`, h.ids["eva"].ConnectionID)
	has(t, h.status(h.post("eva", hers+"/confirm", "hash", hash[1]), http.StatusForbidden),
		`href="/oauth/login?return_to=`+url.QueryEscape(hers)+`"`)
	h.exec(`UPDATE connections SET created_at=now() WHERE id=$1`, h.ids["eva"].ConnectionID)
	h.to(h.post("eva", hers+"/confirm", "hash", hash[1]))
	has(t, h.page("eva", hers), "Odesláno", "objednáno", "text cizího serveru")
	has(t, h.status(h.post("eva", hers+"/confirm", "hash", hash[1]), http.StatusConflict), "neplatí")

	h.exec(`UPDATE mcp_confirmations SET state='unknown' WHERE state='done'`)
	has(t, h.page("eva", hers), "Nevíme", "neopakuje")
}

func TestMCPSwitchedOff(t *testing.T) {
	h := newMCPHub(t)
	has(t, h.page("adam", "/connections"), `href="/connections/mcp"`)
	h.on = false
	lacks(t, h.page("adam", "/connections"), "/connections/mcp")
	for _, path := range []string{"/settings/mcp", "/connections/mcp", "/connections/mcp/confirmations"} {
		h.status(h.get("adam", path), http.StatusNotFound)
	}
	h.status(h.sure("adam", "/settings/mcp/add", "name", "x", "slug", "x", "url", h.url, "auth", "none"), http.StatusNotFound)
}

func TestMCPLinkingAsks(t *testing.T) {
	h := newMCPHub(t)
	_, id := h.server("member", "oauth")
	link := "/connections/mcp/accounts/" + id + "/link"
	has(t, h.status(h.post("adam", link), http.StatusOK), `type="password"`, `action="`+link+`"`)
	lacks(t, h.page("adam", "/connections/mcp"), "./hub admin")
	// The shop has no sign-in to offer: the reason stays on the page.
	has(t, h.status(h.sure("adam", link), http.StatusBadGateway), `class="error"`)
}

func TestMCPCallbackOfAnUnknownSignIn(t *testing.T) {
	h := newMCPHub(t)
	has(t, h.status(h.get("adam", "/connections/mcp/callback?state=nic&code=abc"), http.StatusNotFound), "Začněte znovu")
	h.status(h.get("", "/connections/mcp/callback?state=nic&code=abc"), http.StatusSeeOther)
}

func TestMCPLocalApps(t *testing.T) {
	h := newMCPHub(t)
	has(t, h.page("adam", "/settings/mcp/app"), "cizí program", `name="understand"`, `name="secret_name"`)
	form := []string{"name", "Poznámky", "slug", "notes", "kind", "npm", "reference", "notes@1.0.0", "args", "--port\r\n8080\r\n",
		"memory", "256M", "cpus", "0.5", "secret_name", "TOKEN", "secret_value", "velmi-tajne", "secret_name", "", "secret_value", "",
		"lan", "nas.local:443", "internet", "1"}
	has(t, h.status(h.sure("adam", "/settings/mcp/app", form...), http.StatusBadRequest), "cizí program")
	form = append(form, "understand", "1")
	body := h.status(h.post("adam", "/settings/mcp/app", form...), http.StatusBadRequest)
	has(t, body, `value="notes@1.0.0"`)
	lacks(t, body, "velmi-tajne")
	path, _, _ := strings.Cut(h.to(h.sure("adam", "/settings/mcp/app", form...)), "?")
	req, err := h.dir.Request()
	if err != nil || len(req.Apps) != 1 {
		t.Fatal(req, err)
	}
	d := req.Apps[0].Definition
	if len(d.Args) != 2 || d.Args[1] != "8080" || !d.Internet || len(d.LAN) != 1 || len(d.Secrets) != 1 {
		t.Fatalf("%+v", d)
	}
	has(t, h.page("adam", path), "instaluje se", "notes@1.0.0")
	has(t, h.page("adam", "/settings/mcp"), "Poznámky", "instaluje se")
	// An app has no account of its own to show or change.
	lacks(t, h.page("adam", "/connections/mcp"), "Poznámky")

	if err := h.dir.SaveStatuses([]apps.Status{{ID: req.Apps[0].ID, Slug: "notes", Revision: 1, State: apps.StateFailed, Error: "npm ERR <b>404</b>"}}); err != nil {
		t.Fatal(err)
	}
	has(t, h.page("adam", path), "Instalace se nepovedla", "npm ERR &lt;b&gt;404")
	edit := h.page("adam", path+"/app")
	has(t, edit, `value="notes@1.0.0"`, `value="TOKEN"`, "--port")
	lacks(t, edit, "velmi-tajne")
	next := []string{"name", "Poznámky", "slug", "notes", "kind", "npm", "reference", "notes@2.0.0",
		"memory", "256M", "cpus", "0.5", "secret_name", "TOKEN", "secret_value", "", "understand", "1"}
	h.status(h.post("adam", path+"/app", next...), http.StatusBadRequest)
	h.to(h.sure("adam", path+"/app", next...))

	// Stopping is free, starting is not.
	h.to(h.post("adam", path+"/enabled", "enabled", "0"))
	if req, _ = h.dir.Request(); req.Apps[0].State != apps.StateStopped {
		t.Fatal("still running", req)
	}
	has(t, h.status(h.post("adam", path+"/enabled", "enabled", "1"), http.StatusOK), `type="password"`)
	h.to(h.sure("adam", path+"/enabled", "enabled", "1"))
	h.status(h.post("adam", path+"/remove", "sure", "1", "data", "1"), http.StatusOK)
	h.to(h.sure("adam", path+"/remove", "sure", "1", "data", "1"))
	req, err = h.dir.Request()
	if err != nil || req.Apps[0].State != apps.StateRemoved || !req.Apps[0].RemoveData {
		t.Fatal(req, err)
	}
	has(t, h.page("adam", "/settings/mcp"), "odstraňuje se")
}

func TestMCPOwnerDecidesAboutManyToolsAtOnce(t *testing.T) {
	h := newMCPHub(t)
	p, id := h.server("household", "bearer", "secret", "tajny-klic")
	h.to(h.post("adam", p+"/test"))
	cart, order := h.toolOf(id, "cart"), h.toolOf(id, "order")
	form := []string{"f-" + cart.ID, cart.Fingerprint, "c-" + cart.ID, "read",
		"f-" + order.ID, order.Fingerprint, "c-" + order.ID, "order", "p", "eva", "p", "mic"}
	decide := p + "/decide"
	h.status(h.sure("eva", decide, form...), http.StatusForbidden)
	has(t, h.status(h.sure("adam", decide, form...), http.StatusBadRequest), "tvrdí něco jiného", `value="read" selected`)
	form = append(form, "ack", "1")
	has(t, h.status(h.post("adam", decide, form...), http.StatusOK), `type="password"`)
	if h.count(`SELECT count(*) FROM mcp_tools WHERE state<>'pending'`) != 0 || h.count(`SELECT count(*) FROM mcp_grants`) != 0 {
		t.Fatal("decided without the password")
	}
	h.to(h.sure("adam", decide, form...))
	if got := h.toolOf(id, "cart"); got.Class != "read" || len(got.Grants) != 2 {
		t.Fatal(got)
	}
	// An order is never for the microphone.
	if got := h.toolOf(id, "order"); got.Class != "order" || len(got.Grants) != 1 || got.Grants[0] != "eva" {
		t.Fatal(got)
	}
}
