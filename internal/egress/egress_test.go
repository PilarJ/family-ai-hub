package egress

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type resolverFunc func(host string) ([]netip.Addr, error)

func (f resolverFunc) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	return f(host)
}

func echoServer(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	return l.Addr().String()
}

type world struct {
	mu     sync.Mutex
	rules  []App
	dialed []string
	proxy  *Proxy
	url    string
}

func newWorld(t *testing.T) *world {
	t.Helper()
	echo := echoServer(t)
	w := &world{rules: []App{
		{Name: "web", KeySHA256: HashKey("web-key"), Internet: true},
		{Name: "lan", KeySHA256: HashKey("lan-key"), LAN: []string{"nas.test:5000", "meta.test:80", "self.test:8080", "public.test:443"}},
		{Name: "none", KeySHA256: HashKey("none-key")},
	}}
	names := map[string]string{
		"public.test": "93.184.216.34", "nas.test": "192.168.1.9", "api.test": "172.18.0.2", "meta.test": "169.254.169.254",
		"self.test": "127.0.0.1", "mixed.test": "10.1.1.1",
	}
	w.proxy = New(Config{
		Rules: func() []App { w.mu.Lock(); defer w.mu.Unlock(); return w.rules },
		Resolver: resolverFunc(func(h string) ([]netip.Addr, error) {
			a, err := netip.ParseAddr(names[strings.ToLower(h)])
			if err != nil {
				return nil, &net.DNSError{IsNotFound: true}
			}
			return []netip.Addr{a}, nil
		}),
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			w.mu.Lock()
			w.dialed = append(w.dialed, address)
			w.mu.Unlock()
			return (&net.Dialer{}).DialContext(ctx, "tcp", echo)
		},
		Sweep: 20 * time.Millisecond,
		Local: func() []netip.Prefix { return nil }, // not this computer's networks
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.proxy.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	srv := httptest.NewServer(w.proxy)
	t.Cleanup(srv.Close)
	w.url = srv.Listener.Addr().String()
	return w
}

func (w *world) connect(t *testing.T, app, key, target string) (int, net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.Dial("tcp", w.url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	auth := ""
	if app != "" {
		auth = "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(app+":"+key)) + "\r\n"
	}
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n%s\r\n", target, target, auth)
	r := bufio.NewReader(c)
	res, err := http.ReadResponse(r, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, c, r
}

func TestRules(t *testing.T) {
	w := newWorld(t)
	for _, tc := range []struct {
		app, key, target string
		want             int
	}{
		{"", "", "public.test:443", 407},
		{"web", "lan-key", "public.test:443", 407},
		{"ghost", "web-key", "public.test:443", 407},
		{"web", "web-key", "public.test:443", 200},
		{"web", "web-key", "public.test:25", 403},
		{"web", "web-key", "nas.test:5000", 403}, // internet does not open the home network
		{"web", "web-key", "api.test:8080", 403}, // nor the Docker networks
		{"web", "web-key", "169.254.169.254:80", 403},
		{"web", "web-key", "127.0.0.1:8080", 403},
		{"web", "web-key", "[::1]:8080", 403},
		{"web", "web-key", "[::ffff:10.0.0.1]:80", 403},
		{"web", "web-key", "broken", 400},
		{"lan", "lan-key", "nas.test:5000", 200},
		{"lan", "lan-key", "NAS.test.:5000", 200},
		{"lan", "lan-key", "nas.test:5001", 403},
		{"lan", "lan-key", "meta.test:80", 403},    // never, even when listed
		{"lan", "lan-key", "self.test:8080", 403},  // the proxy itself
		{"lan", "lan-key", "public.test:443", 403}, // local permission is not internet
		{"lan", "lan-key", "other.test:443", 403},
		{"none", "none-key", "public.test:443", 403},
	} {
		if got, _, _ := w.connect(t, tc.app, tc.key, tc.target); got != tc.want {
			t.Errorf("%s %s: %d, want %d", tc.app, tc.target, got, tc.want)
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, a := range w.dialed {
		if a != "93.184.216.34:443" && a != "192.168.1.9:5000" {
			t.Errorf("dialed %s", a)
		}
	}
}

func TestTunnelAndRevocation(t *testing.T) {
	w := newWorld(t)
	code, c, r := w.connect(t, "web", "web-key", "public.test:443")
	if code != 200 {
		t.Fatal(code)
	}
	fmt.Fprint(c, "hello\n")
	if line, err := r.ReadString('\n'); err != nil || line != "hello\n" {
		t.Fatalf("%q %v", line, err)
	}
	w.mu.Lock()
	w.rules = []App{{Name: "web", KeySHA256: HashKey("web-key")}} // internet withdrawn
	w.mu.Unlock()
	if _, err := r.ReadString('\n'); err == nil || strings.Contains(err.Error(), "timeout") {
		t.Fatalf("tunnel stayed open: %v", err)
	}
}

func TestHealthAndPlainRequests(t *testing.T) {
	w := newWorld(t)
	res, err := http.Get("http://" + w.url + "/healthz")
	if err != nil || res.StatusCode != 200 {
		t.Fatal(err, res)
	}
	res.Body.Close()
	req, _ := http.NewRequest(http.MethodPost, "http://"+w.url+"/anything", nil)
	res, err = http.DefaultClient.Do(req)
	if err != nil || res.StatusCode != 405 {
		t.Fatal(err, res)
	}
	res.Body.Close()
}

func TestRulesFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "egress.json")
	load := FileRules(path)
	if len(load()) != 0 {
		t.Fatal("rules without a file")
	}
	write := func(s string) {
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"apps":[{"name":"a","key_sha256":"` + HashKey("k") + `","internet":true}]}`)
	if got := load(); len(got) != 1 || !got[0].Internet {
		t.Fatalf("%+v", got)
	}
	write(`{"apps":[{"name":"a",`)
	if len(load()) != 0 {
		t.Fatal("broken file must deny")
	}
}

// Every spelling of a port and of a host is one target.
func TestPortAndHostSpellings(t *testing.T) {
	w := newWorld(t)
	w.mu.Lock()
	w.rules = append(w.rules, App{Name: "six", KeySHA256: HashKey("six-key"), LAN: []string{"[FD00:0:0:0:0:0:0:9]:05000"}})
	w.mu.Unlock()
	for _, tc := range []struct {
		app, key, target string
		want             int
	}{
		{"web", "web-key", "public.test:025", 403},
		{"web", "web-key", "public.test:00025", 403},
		{"web", "web-key", "public.test:+25", 400},
		{"web", "web-key", "public.test:smtp", 400},
		{"web", "web-key", "public.test:0", 400},
		{"web", "web-key", "public.test:65536", 400},
		{"web", "web-key", "public.test:-1", 400},
		{"web", "web-key", "public.test:0443", 200},
		{"lan", "lan-key", "NAS.TEST.:05000", 200},
		{"six", "six-key", "[fd00::9]:5000", 200},
		{"web", "web-key", "[2a00:1:2:3::9]:443", 403},
	} {
		if got, _, _ := w.connect(t, tc.app, tc.key, tc.target); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.target, got, tc.want)
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, a := range w.dialed {
		if a != "93.184.216.34:443" && a != "192.168.1.9:5000" && a != "[fd00::9]:5000" {
			t.Errorf("dialed %s", a)
		}
	}
}

// The permission is that of the address really connected, so withdrawing it
// closes the right tunnels, and a dual stack home device works.
func TestPermissionFollowsTheConnectedAddress(t *testing.T) {
	echo := echoServer(t)
	var mu sync.Mutex
	rules := []App{{Name: "a", KeySHA256: HashKey("k"), Internet: true, LAN: []string{"nas.test:80", "split.test:80"}}}
	var dialed []string
	answers := map[string][]netip.Addr{
		"nas.test":   {netip.MustParseAddr("2a00:1:2:3::9"), netip.MustParseAddr("192.168.1.9")},
		"split.test": {netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("192.168.1.9")},
	}
	p := New(Config{Sweep: 20 * time.Millisecond, Local: func() []netip.Prefix { return nil },
		Rules:    func() []App { mu.Lock(); defer mu.Unlock(); return rules },
		Resolver: resolverFunc(func(h string) ([]netip.Addr, error) { return answers[h], nil }),
		Dial: func(ctx context.Context, network, a string) (net.Conn, error) {
			mu.Lock()
			dialed = append(dialed, a)
			mu.Unlock()
			if a == "93.184.216.34:80" {
				return nil, fmt.Errorf("down") // the private address answers instead
			}
			return (&net.Dialer{}).DialContext(ctx, "tcp", echo)
		}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.Run(ctx)
	s := httptest.NewServer(p)
	defer s.Close()
	w := &world{url: strings.TrimPrefix(s.URL, "http://")}
	var readers []*bufio.Reader
	for _, target := range []string{"nas.test:80", "split.test:80"} {
		code, c, r := w.connect(t, "a", "k", target)
		if code != 200 {
			t.Fatal(target, code)
		}
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		readers = append(readers, r)
	}
	mu.Lock()
	rules = []App{{Name: "a", KeySHA256: HashKey("k"), Internet: true}}
	mu.Unlock()
	for _, r := range readers {
		if _, err := r.ReadString('\n'); err == nil || strings.Contains(err.Error(), "timeout") {
			t.Fatalf("tunnel to the home network stayed open: %v", err)
		}
	}
}

// A slot is taken before the name is looked up, and one app cannot take them all.
func TestSlotsBeforeResolving(t *testing.T) {
	var lookups atomic.Int32
	release := make(chan struct{})
	apps := []App{}
	for i := range 8 {
		apps = append(apps, App{Name: fmt.Sprint("a", i), KeySHA256: HashKey("k"), Internet: true})
	}
	p := New(Config{Rules: func() []App { return apps },
		Resolver: resolverFunc(func(string) ([]netip.Addr, error) {
			lookups.Add(1)
			<-release
			return nil, fmt.Errorf("no")
		})})
	s := httptest.NewServer(p)
	defer s.Close()
	defer close(release)
	w := &world{url: strings.TrimPrefix(s.URL, "http://")}
	share := maxTunnels / len(apps)
	for range share {
		c, err := net.Dial("tcp", w.url)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		fmt.Fprintf(c, "CONNECT slow.test:443 HTTP/1.1\r\nHost: slow.test:443\r\nProxy-Authorization: Basic %s\r\n\r\n",
			base64.StdEncoding.EncodeToString([]byte("a0:k")))
	}
	for deadline := time.Now().Add(5 * time.Second); lookups.Load() < int32(share); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal(lookups.Load())
		}
	}
	if code, _, _ := w.connect(t, "a0", "k", "slow.test:443"); code != 503 || lookups.Load() != int32(share) {
		t.Fatal(code, lookups.Load())
	}
}

// Admission and the sweep apply one rule: a global IPv6 address let in by the
// local network exception goes when the exception goes.
func TestWithdrawnExceptionClosesGlobalIPv6(t *testing.T) {
	w := newWorld(t)
	w.mu.Lock()
	w.rules = []App{{Name: "six", KeySHA256: HashKey("k"), Internet: true, LAN: []string{"[2a00:1:2:3::9]:443"}}}
	w.mu.Unlock()
	code, c, r := w.connect(t, "six", "k", "[2a00:1:2:3::9]:443")
	if code != 200 {
		t.Fatal(code)
	}
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprint(c, "hello\n")
	if line, err := r.ReadString('\n'); err != nil || line != "hello\n" {
		t.Fatalf("%q %v", line, err)
	}
	time.Sleep(100 * time.Millisecond) // several sweeps with the exception
	fmt.Fprint(c, "again\n")
	if _, err := r.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	w.rules = []App{{Name: "six", KeySHA256: HashKey("k"), Internet: true}}
	w.mu.Unlock()
	if _, err := r.ReadString('\n'); err == nil || strings.Contains(err.Error(), "timeout") {
		t.Fatalf("tunnel stayed open: %v", err)
	}
}

// An install step reaches its package registry and nothing else.
func TestOnlyNamedHosts(t *testing.T) {
	w := newWorld(t)
	w.mu.Lock()
	w.rules = []App{{Name: "install", KeySHA256: HashKey("k"), Only: []string{"public.test:443", "nas.test:5000"}}}
	w.mu.Unlock()
	for target, want := range map[string]int{
		"public.test:443": 200, "PUBLIC.test.:443": 200, "public.test:80": 403, "93.184.216.34:443": 403,
		"nas.test:5000": 403, // only public addresses, whatever the name says
	} {
		if got, _, _ := w.connect(t, "install", "k", target); got != want {
			t.Error(target, got)
		}
	}
}

// A permission for a device at home never leads to Docker: not by its names,
// not to the networks of containers and not to the computer itself.
func TestTheHubSideIsNotTheHomeNetwork(t *testing.T) {
	echo := echoServer(t)
	names := map[string]string{
		"nas.test": "192.168.1.9", "own.test": "172.18.0.2", "other.test": "10.77.0.3", "desk.test": "192.168.65.254",
		"host.docker.internal": "192.168.65.254", "gateway.docker.internal": "192.168.65.1",
		"db.familyhub-demo_default": "192.168.1.10", "host.containers.internal": "192.168.1.11",
	}
	var mu sync.Mutex
	app := App{Name: "a", KeySHA256: HashKey("k"), Deny: []string{"10.77.0.0/24"}}
	for name := range names {
		app.LAN = append(app.LAN, name+":80")
	}
	app.LAN = append(app.LAN, "172.18.0.1:80")
	p := New(Config{Sweep: 20 * time.Millisecond,
		Rules: func() []App { mu.Lock(); defer mu.Unlock(); return []App{app} },
		Local: func() []netip.Prefix { return []netip.Prefix{netip.MustParsePrefix("172.18.0.0/16")} },
		Resolver: resolverFunc(func(h string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr(names[h])}, nil
		}),
		Dial: func(ctx context.Context, network, a string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", echo)
		}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.Run(ctx)
	s := httptest.NewServer(p)
	defer s.Close()
	w := &world{url: strings.TrimPrefix(s.URL, "http://")}
	for _, target := range []string{"own.test:80", "172.18.0.1:80", "other.test:80", "desk.test:80", "host.docker.internal:80",
		"gateway.docker.internal:80", "db.familyhub-demo_default:80", "host.containers.internal:80"} {
		if code, _, _ := w.connect(t, "a", "k", target); code != http.StatusForbidden {
			t.Error(target, code)
		}
	}
	code, c, r := w.connect(t, "a", "k", "nas.test:80")
	if code != http.StatusOK {
		t.Fatal(code)
	}
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	// A network made of that range later closes what is open.
	mu.Lock()
	app.Deny = []string{"192.168.1.0/24"}
	mu.Unlock()
	if _, err := r.ReadString('\n'); err == nil || strings.Contains(err.Error(), "timeout") {
		t.Error("tunnel stayed open:", err)
	}
	// A network of Docker that cannot be read closes the home network.
	mu.Lock()
	app.Deny = []string{"not a network"}
	mu.Unlock()
	if code, _, _ := w.connect(t, "a", "k", "nas.test:80"); code != http.StatusForbidden {
		t.Error("unreadable network", code)
	}
}

// Not knowing the addresses of this computer closes the home network, also to
// what is open. Only "there is no such name" counts as knowing.
func TestUnknownComputerAddressesCloseTheHomeNetwork(t *testing.T) {
	echo := echoServer(t)
	var mu sync.Mutex
	var broken error = &net.DNSError{IsNotFound: true}
	host := []netip.Addr{}
	names := map[string]string{"nas.test": "192.168.1.9", "desk.test": "192.168.65.254", "public.test": "93.184.216.34"}
	rules := []App{{Name: "a", KeySHA256: HashKey("k"), Internet: true, LAN: []string{"nas.test:80", "desk.test:80"}}}
	p := New(Config{Sweep: 20 * time.Millisecond, Local: func() []netip.Prefix { return nil },
		Rules: func() []App { return rules },
		Resolver: resolverFunc(func(h string) ([]netip.Addr, error) {
			mu.Lock()
			defer mu.Unlock()
			if a, ok := names[h]; ok {
				return []netip.Addr{netip.MustParseAddr(a)}, nil
			}
			if len(host) > 0 && broken == nil {
				return host, nil
			}
			return nil, broken
		}),
		Dial: func(ctx context.Context, network, a string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", echo)
		}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.Run(ctx)
	s := httptest.NewServer(p)
	defer s.Close()
	w := &world{url: strings.TrimPrefix(s.URL, "http://")}
	set := func(err error, addresses ...netip.Addr) {
		mu.Lock()
		defer mu.Unlock()
		broken, host = err, addresses
	}
	want := func(target string, code int) (net.Conn, *bufio.Reader) {
		t.Helper()
		got, c, r := w.connect(t, "a", "k", target)
		if got != code {
			t.Error(target, got, "want", code)
		}
		return c, r
	}
	closed := func(c net.Conn, r *bufio.Reader) {
		t.Helper()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := r.ReadString('\n'); err == nil || strings.Contains(err.Error(), "timeout") {
			t.Error("tunnel stayed open:", err)
		}
	}
	c, r := want("nas.test:80", http.StatusOK)
	set(&net.DNSError{IsTimeout: true})
	closed(c, r)
	want("nas.test:80", http.StatusForbidden)
	want("public.test:80", http.StatusOK)
	set(fmt.Errorf("resolver down"))
	want("nas.test:80", http.StatusForbidden)
	// Found: refused, and remembered when the name is gone again.
	want("desk.test:80", http.StatusForbidden)
	set(nil, netip.MustParseAddr("192.168.65.254"))
	want("desk.test:80", http.StatusForbidden)
	set(&net.DNSError{IsNotFound: true})
	want("desk.test:80", http.StatusForbidden)
	c, r = want("nas.test:80", http.StatusOK)
	set(nil, netip.MustParseAddr("192.168.1.9"))
	closed(c, r)
}
