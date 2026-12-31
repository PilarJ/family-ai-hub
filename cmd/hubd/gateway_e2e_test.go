package main

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"familyhub/internal/connect"
	"familyhub/internal/db/dbtest"
	"familyhub/internal/domain"
	"familyhub/internal/gateway/gwapi"
	"familyhub/internal/identity"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// localAddress is an address of this machine that is not loopback: the gateway
// never dials loopback. The traffic does not leave the machine.
func localAddress(t *testing.T) string {
	t.Helper()
	list, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range list {
		if p, err := netip.ParsePrefix(a.String()); err == nil && p.Addr().Is4() && p.Addr().IsPrivate() {
			return p.Addr().String()
		}
	}
	t.Skip("this machine has no private address besides loopback")
	return ""
}

func waitHealthy(t *testing.T, url string) {
	t.Helper()
	for start := time.Now(); checkHealth(context.Background(), url) != nil; time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > 10*time.Second {
			t.Fatal("not ready", url)
		}
	}
}

// An MCP client calls a tool of a foreign server through /mcp of the running
// api and a gateway in its own process.
func TestForeignToolThroughGatewayProcess(t *testing.T) {
	ip := localAddress(t)
	pool := dbtest.New(t)
	ctx := context.Background()

	var mu sync.Mutex
	var seen []string
	shop := mcp.NewServer(&mcp.Implementation{Name: "shop", Version: "1"}, nil)
	for _, name := range []string{"cart", "order"} {
		shop.AddTool(&mcp.Tool{Name: name, Description: name, InputSchema: map[string]any{"type": "object"}},
			func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				mu.Lock()
				defer mu.Unlock()
				seen = append(seen, req.Extra.Header.Get("Authorization")+" "+req.Params.Name)
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "milk in the " + req.Params.Name}}}, nil
			})
	}
	listener, err := net.Listen("tcp", ip+":0")
	if err != nil {
		t.Skip("cannot listen on the local address:", err)
	}
	fake := &http.Server{ReadHeaderTimeout: time.Second, Handler: mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return shop }, &mcp.StreamableHTTPOptions{Stateless: true})}
	go func() { _ = fake.Serve(listener) }()
	defer fake.Close()

	binary := filepath.Join(t.TempDir(), "hubd")
	if out, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	gatewayAddr, key := freeAddr(t), "e2e-gateway-key"
	process := exec.Command(binary, "gateway")
	process.Env = []string{"HUB_LISTEN=" + gatewayAddr, "HUB_GATEWAY_KEY=" + key}
	var log strings.Builder
	process.Stderr = &log
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	stopGateway := func() {
		if !stopped {
			stopped = true
			_ = process.Process.Signal(os.Interrupt)
			_ = process.Wait()
		}
	}
	defer stopGateway()
	waitHealthy(t, "http://"+gatewayAddr+"/healthz")

	accounts := identity.New(pool)
	if _, err := accounts.CreatePrincipal(ctx, nil, domain.NewPrincipal{Name: "adam", DisplayName: "Adam", Profile: domain.ProfileAdult}); err != nil {
		t.Fatal(err)
	}
	owner := &domain.Identity{ConnectionKind: domain.ConnSession, Principal: domain.Principal{Profile: domain.ProfileAdult, IsOwner: true}}
	if err := pool.QueryRow(ctx, `UPDATE principals SET is_owner=true WHERE name='adam' RETURNING id::text`).Scan(&owner.Principal.ID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO connections(principal_id,kind,client_name,audience)
		VALUES($1,'session','test','private') RETURNING id::text`, owner.Principal.ID).Scan(&owner.ConnectionID); err != nil {
		t.Fatal(err)
	}
	token, _, err := accounts.CreatePAT(ctx, nil, "adam", "test")
	if err != nil {
		t.Fatal(err)
	}

	addr := freeAddr(t)
	base := "http://" + addr
	for name, value := range map[string]string{
		"HUB_LISTEN": addr, "HUB_BASE_URL": base, "HUB_DATABASE_URL": pool.Config().ConnString(), "HUB_APP_DB_PASSWORD": "",
		"HUB_SECRET_KEY": "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=", "HUB_METRICS_TOKEN": "m-token",
		"HUB_TLS_CERT_FILE": "", "HUB_TLS_KEY_FILE": "", "HUB_SETTINGS_DIR": "", "HUB_ADAPTER_URL": "",
		"HUB_OIDC_ISSUER": "", "HUB_DEMO": "true", "HUB_DB_MAX_CONNS": "",
		"HUB_GATEWAY_URL": "http://" + gatewayAddr, "HUB_GATEWAY_KEY": key,
	} {
		t.Setenv(name, value)
	}
	serveCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- runServe(serveCtx, []string{"--listener", "private"}) }()
	defer func() { stop(); <-done }()
	waitHealthy(t, base+"/readyz")

	// The owner sets the server up, as the settings pages will.
	admin, err := connect.New(connect.Config{Pool: pool, SecretKey: []byte("0123456789abcdef0123456789abcdef"),
		Gateway: gwapi.New("http://"+gatewayAddr, key), BaseURL: base})
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err, "\ngateway: ", log.String())
		}
	}
	must(err)
	server, err := admin.AddServer(ctx, owner, connect.ServerInput{Slug: "shop", Name: "Obchod", Kind: "remote",
		URL: "http://" + listener.Addr().String() + "/mcp", AllowPrivate: true, Auth: "bearer", AccountMode: "member"})
	must(err)
	must(admin.SetSecret(ctx, owner, server, "token-adam"))
	_, err = admin.TestServer(ctx, owner, server)
	must(err)
	tools, err := admin.Tools(ctx, owner, server)
	must(err)
	for _, tool := range tools {
		class := map[string]string{"cart": "read", "order": "order"}[tool.Name]
		must(admin.Approve(ctx, owner, tool.ID, class, tool.Fingerprint))
		must(admin.SetGrant(ctx, owner, tool.ID, "adam", true))
	}

	session, err := mcp.NewClient(&mcp.Implementation{Name: "e2e", Version: "1"}, nil).Connect(ctx,
		&mcp.StreamableClientTransport{Endpoint: base + "/mcp", HTTPClient: &http.Client{Transport: patTransport(token)}, DisableStandaloneSSE: true}, nil)
	must(err)
	defer session.Close()
	call := func(name string) string {
		t.Helper()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: map[string]any{}})
		must(err)
		text := ""
		for _, c := range res.Content {
			if part, ok := c.(*mcp.TextContent); ok {
				text += part.Text
			}
		}
		if res.IsError {
			return "error: " + text
		}
		return text
	}
	if got := call("shop__cart"); !strings.Contains(got, "milk in the cart") {
		t.Fatal(got, log.String())
	}
	// An order waits for a person and is not sent.
	got := call("shop__order")
	mu.Lock()
	sent := strings.Join(seen, ",")
	mu.Unlock()
	if sent != "Bearer token-adam cart" || !strings.Contains(got, "/connections/mcp/confirmations/") {
		t.Fatal(sent, got)
	}
	waiting, err := admin.Confirmations(ctx, owner)
	must(err)
	if len(waiting) != 1 {
		t.Fatal(waiting)
	}
	shown, err := admin.Confirmation(ctx, owner, waiting[0].ID)
	must(err)
	_, err = admin.Confirm(ctx, owner, shown.ID, shown.Hash, false)
	must(err)
	mu.Lock()
	sent = strings.Join(seen, ",")
	mu.Unlock()
	if sent != "Bearer token-adam cart,Bearer token-adam order" {
		t.Fatal(sent)
	}

	// Without the gateway nothing is called and the Hub says so.
	stopGateway()
	if got := call("shop__cart"); !strings.HasPrefix(got, "error: ") {
		t.Fatal(got)
	}
	if !strings.Contains(log.String(), `"gateway request"`) {
		t.Fatal("the gateway process saw no request", log.String())
	}
}
