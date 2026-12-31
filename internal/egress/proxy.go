package egress

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"familyhub/internal/netguard"
)

const (
	maxTunnelsPerApp = 64
	maxTunnels       = 256
	dialTimeout      = 10 * time.Second
	idleTimeout      = 10 * time.Minute
)

// Config sets up the proxy.
type Config struct {
	Rules func() []App
	// Resolver and Dial replace the network in tests.
	Resolver netguard.Resolver
	Dial     func(ctx context.Context, network, address string) (net.Conn, error)
	Sweep    time.Duration // how often open tunnels are checked again, 2 s
	// Local lists the networks the proxy itself is on: containers, never the
	// home network. nil reads them from its interfaces.
	Local func() []netip.Prefix
}

// Proxy is an http.Handler. Run must be running for withdrawn permissions to
// close open tunnels.
type Proxy struct {
	cfg Config

	mu      sync.Mutex
	tunnels map[*tunnel]bool
	perApp  map[string]int
	open    int
	known   map[netip.Addr]bool // of this computer, ever seen
}

type tunnel struct {
	app, key, target string
	address          netip.Addr // the one really connected
	close            func()
}

// New returns a proxy.
func New(cfg Config) *Proxy {
	if cfg.Sweep == 0 {
		cfg.Sweep = 2 * time.Second
	}
	if cfg.Local == nil {
		cfg.Local = interfaceNetworks
	}
	return &Proxy{cfg: cfg, tunnels: map[*tunnel]bool{}, perApp: map[string]int{}, known: map[netip.Addr]bool{}}
}

func interfaceNetworks() []netip.Prefix {
	list, err := net.InterfaceAddrs()
	if err != nil {
		slog.Error("own networks unreadable, the home network is closed", "err", err)
		return []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0"), netip.MustParsePrefix("::/0")}
	}
	var out []netip.Prefix
	for _, a := range list {
		if p, err := netip.ParsePrefix(a.String()); err == nil && !p.Addr().IsLoopback() {
			out = append(out, p.Masked())
		}
	}
	return out
}

// Names by which a container reaches the computer: their addresses are refused
// under any other name too.
var computerNames = []string{"host.docker.internal", "gateway.docker.internal"}

// hubSide reports an address in a network of containers.
func (p *Proxy) hubSide(a App, address netip.Addr) bool {
	address = address.Unmap().WithZone("")
	if slices.ContainsFunc(p.cfg.Local(), func(n netip.Prefix) bool { return n.Contains(address) }) {
		return true
	}
	return slices.ContainsFunc(a.Deny, func(entry string) bool {
		n, err := netip.ParsePrefix(entry)
		// A network that cannot be read may be any.
		return err != nil || n.Contains(address)
	})
}

// computer lists every address computerNames had so far. false means that a
// name could not be looked up, so the list may be short of one: only "no such
// name" counts as an answer.
func (p *Proxy) computer(ctx context.Context) (map[netip.Addr]bool, bool) {
	var r netguard.Resolver = net.DefaultResolver
	if p.cfg.Resolver != nil {
		r = p.cfg.Resolver
	}
	var found []netip.Addr
	complete := true
	for _, name := range computerNames {
		list, err := r.LookupNetIP(ctx, "ip", name)
		var dns *net.DNSError
		if err != nil && !(errors.As(err, &dns) && dns.IsNotFound) {
			slog.Warn("address of this computer unknown, the home network is closed", "name", name, "err", err)
			complete = false
		}
		found = append(found, list...)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range found {
		p.known[a.Unmap()] = true
	}
	return maps.Clone(p.known), complete
}

// permitted is the one rule for a connected address, applied when the tunnel
// starts and again while it is open. Only a public IPv4 address is the
// internet; an IPv6 or local address needs the entry of the local network.
func (p *Proxy) permitted(ctx context.Context, a App, target string, address netip.Addr) bool {
	public := isPublic(address)
	if len(a.Only) > 0 {
		return public && slices.Contains(a.Only, target)
	}
	if public {
		return a.Internet
	}
	host, _, _ := net.SplitHostPort(target)
	if !a.lan(target) || netguard.DockerName(host) || p.hubSide(a, address) {
		return false
	}
	computer, complete := p.computer(ctx)
	return complete && !computer[address.Unmap().WithZone("")]
}

func isPublic(address netip.Addr) bool {
	return address.Unmap().Is4() && netguard.Classify(address) == netguard.Public
}

func (p *Proxy) app(name, keyHash string) (App, bool) {
	var found App
	ok := false
	for _, a := range p.cfg.Rules() {
		if a.Name == name && subtle.ConstantTimeCompare([]byte(a.KeySHA256), []byte(keyHash)) == 1 {
			found, ok = a, true
		}
	}
	return found, ok
}

func (p *Proxy) authenticate(r *http.Request) (App, bool) {
	encoded, ok := strings.CutPrefix(r.Header.Get("Proxy-Authorization"), "Basic ")
	raw, err := base64.StdEncoding.DecodeString(encoded)
	name, key, found := strings.Cut(string(raw), ":")
	if !ok || err != nil || !found || name == "" || key == "" {
		return App{}, false
	}
	return p.app(name, HashKey(key))
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && !r.URL.IsAbs() && r.URL.Path == "/healthz" {
		_, _ = io.WriteString(w, "ok\n")
		return
	}
	if r.Method != http.MethodConnect {
		http.Error(w, "only CONNECT is supported", http.StatusMethodNotAllowed)
		return
	}
	app, ok := p.authenticate(r)
	if !ok {
		w.Header().Set("Proxy-Authenticate", `Basic realm="hub"`)
		http.Error(w, "proxy authentication required", http.StatusProxyAuthRequired)
		return
	}
	// One spelling from here on: rules, resolution and the dial see the same
	// host and port.
	host, port, err := net.SplitHostPort(r.Host)
	port, numeric := netguard.CanonicalPort(port)
	host = netguard.CanonicalHost(host)
	if err != nil || host == "" || !numeric {
		http.Error(w, "bad target", http.StatusBadRequest)
		return
	}
	target := netguard.JoinHostPort(host, port)
	policy := &netguard.Policy{Resolver: p.cfg.Resolver, Dial: p.cfg.Dial, NoLoopback: true,
		Allow: func(hostport string) bool { return app.lan(hostport) }}
	ctx, cancel := context.WithTimeout(r.Context(), dialTimeout)
	defer cancel()
	refuse := func(status int, reason string) {
		slog.Info("egress refused", "app", app.Name, "target", target, "reason", reason)
		http.Error(w, reason, status)
	}
	if port == "25" || !app.Internet && !app.lan(target) && !slices.Contains(app.Only, target) {
		refuse(http.StatusForbidden, "not permitted")
		return
	}
	// The slot is taken before the name is looked up, so a slow resolver
	// cannot collect requests without bound.
	t := &tunnel{app: app.Name, key: app.KeySHA256, target: target}
	if !p.reserve(t.app) {
		refuse(http.StatusServiceUnavailable, "too many connections")
		return
	}
	defer p.release(t)
	list, err := policy.Resolve(ctx, host, port)
	if err != nil {
		refuse(http.StatusForbidden, "address not permitted")
		return
	}
	// Only addresses this app may use are dialed.
	list = slices.DeleteFunc(list, func(a netip.Addr) bool { return !p.permitted(ctx, app, target, a) })
	if len(list) == 0 {
		refuse(http.StatusForbidden, "not permitted")
		return
	}
	upstream, address, err := policy.DialFirst(ctx, "tcp", port, list)
	if err != nil {
		refuse(http.StatusBadGateway, "connection failed")
		return
	}
	defer upstream.Close()
	client, buffered, err := http.NewResponseController(w).Hijack()
	if err != nil {
		refuse(http.StatusInternalServerError, "tunnel unavailable")
		return
	}
	defer client.Close()
	// The server's request timeouts do not apply to a tunnel.
	_ = client.SetDeadline(time.Time{})
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		return
	}
	// What the sweep checks again is the address really connected.
	t.address = address
	p.register(t, func() { client.Close(); upstream.Close() })
	slog.Info("egress connected", "app", app.Name, "target", target)
	pipe(client, buffered, upstream)
}

// pipe copies both ways until either side closes or nothing moves for a while.
func pipe(client net.Conn, buffered io.Reader, upstream net.Conn) {
	touch := func() {
		deadline := time.Now().Add(idleTimeout)
		_ = client.SetDeadline(deadline)
		_ = upstream.SetDeadline(deadline)
	}
	touch()
	done := make(chan struct{}, 2)
	forward := func(to net.Conn, from io.Reader) {
		defer func() { done <- struct{}{} }()
		buf := make([]byte, 32<<10)
		for {
			n, err := from.Read(buf)
			if n > 0 {
				touch()
				if _, werr := to.Write(buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}
	go forward(upstream, buffered)
	go forward(client, upstream)
	<-done
	client.Close()
	upstream.Close()
	<-done
}

// reserve takes a slot. No app can hold more than its share of all of them.
func (p *Proxy) reserve(app string) bool {
	share := min(maxTunnelsPerApp, max(1, maxTunnels/max(1, len(p.cfg.Rules()))))
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.open >= maxTunnels || p.perApp[app] >= share {
		return false
	}
	p.open++
	p.perApp[app]++
	return true
}

func (p *Proxy) register(t *tunnel, close func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	t.close = close
	p.tunnels[t] = true
}

func (p *Proxy) release(t *tunnel) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.tunnels, t)
	p.open--
	p.perApp[t.app]--
}

// Run closes tunnels whose permission was withdrawn, and all of them when ctx ends.
func (p *Proxy) Run(ctx context.Context) {
	ticker := time.NewTicker(p.cfg.Sweep)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			p.closeWhere(func(*tunnel) bool { return true })
			return
		case <-ticker.C:
			p.closeWhere(func(t *tunnel) bool {
				app, ok := p.app(t.app, t.key)
				lookup, done := context.WithTimeout(ctx, 2*time.Second)
				defer done()
				return !ok || !p.permitted(lookup, app, t.target, t.address)
			})
		}
	}
}

func (p *Proxy) closeWhere(match func(*tunnel) bool) {
	p.mu.Lock()
	all := make([]*tunnel, 0, len(p.tunnels))
	for t := range p.tunnels {
		all = append(all, t)
	}
	p.mu.Unlock()
	for _, t := range all {
		if match(t) {
			t.close()
		}
	}
}
