package netguard

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type resolverFunc func(host string) ([]netip.Addr, error)

func (f resolverFunc) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	return f(host)
}

func addrs(s ...string) []netip.Addr {
	var out []netip.Addr
	for _, a := range s {
		out = append(out, netip.MustParseAddr(a))
	}
	return out
}

func TestClassify(t *testing.T) {
	cases := map[string]Class{
		"8.8.8.8": Public, "2606:4700:4700::1111": Public, "::ffff:8.8.8.8": Public,
		"127.0.0.1": Loopback, "127.9.9.9": Loopback, "::1": Loopback, "::ffff:127.0.0.1": Loopback,
		"10.0.0.1": Private, "172.17.0.1": Private, "192.168.1.1": Private, "100.64.0.1": Private,
		"fd12::1": Private, "::ffff:192.168.1.1": Private,
		"169.254.169.254": Forbidden, "169.254.1.1": Forbidden, "fe80::1": Forbidden,
		"fd00:ec2::254": Forbidden, "100.100.100.200": Forbidden, "168.63.129.16": Forbidden,
		"0.0.0.0": Forbidden, "0.1.2.3": Forbidden, "::": Forbidden, "224.0.0.1": Forbidden, "255.255.255.255": Forbidden,
		"240.0.0.1": Forbidden, "192.0.0.192": Forbidden, "198.18.0.1": Forbidden, "192.0.2.1": Forbidden,
		"64:ff9b::7f00:1": Forbidden, "2002:7f00:1::1": Forbidden, "2001::1": Forbidden, "::127.0.0.1": Forbidden,
		"fec0::1": Forbidden, "ff02::1": Forbidden, "2001:db8::1": Forbidden,
	}
	for in, want := range cases {
		if got := Classify(netip.MustParseAddr(in)); got != want {
			t.Errorf("Classify(%s) = %v, want %v", in, got, want)
		}
	}
}

func TestParseURL(t *testing.T) {
	for _, bad := range []string{
		"", "ftp://a.example/", "https://", "https://user:pw@a.example/", "https://a.example/#x",
		"https://[::ffff:127.0.0.1]/", "https://[fe80::1%25en0]/", "https://a.example:0/", "https://a.example:99999/", "/relative",
	} {
		if _, err := ParseURL(bad); err == nil {
			t.Errorf("ParseURL(%q) accepted", bad)
		}
	}
	u, err := ParseURL("https://Example.COM./mcp?x=1")
	if err != nil || HostPort(u) != "example.com:443" {
		t.Fatalf("got %v %v", u, err)
	}
}

func TestDialBlocksAndPins(t *testing.T) {
	var dialed []string
	dial := func(_ context.Context, _, address string) (net.Conn, error) {
		dialed = append(dialed, address)
		a, _ := net.Pipe()
		return a, nil
	}
	answers := map[string][]netip.Addr{
		"public.test": addrs("93.184.216.34"), "private.test": addrs("192.168.1.5"),
		"mixed.test": addrs("93.184.216.34", "127.0.0.1"), "meta.test": addrs("169.254.169.254"),
		"mapped.test": addrs("::ffff:10.0.0.1"),
	}
	p := &Policy{Resolver: resolverFunc(func(h string) ([]netip.Addr, error) { return answers[h], nil }), Dial: dial}
	ctx := context.Background()
	for _, host := range []string{"private.test", "mixed.test", "meta.test", "mapped.test", "127.0.0.1", "[::1]", "169.254.169.254"} {
		if _, err := p.DialContext(ctx, "tcp", host+":443"); !errors.Is(err, ErrBlocked) {
			t.Errorf("%s: err = %v, want blocked", host, err)
		}
	}
	if len(dialed) != 0 {
		t.Fatalf("dialed %v", dialed)
	}
	if _, err := p.DialContext(ctx, "tcp", "public.test:443"); err != nil || dialed[0] != "93.184.216.34:443" {
		t.Fatalf("dialed %v err %v", dialed, err)
	}

	// The exception covers exactly one host and port.
	p.Allow = func(hp string) bool { return hp == "private.test:8443" || hp == "meta.test:80" }
	if _, err := p.DialContext(ctx, "tcp", "private.test:8443"); err != nil {
		t.Fatal(err)
	}
	for _, hp := range []string{"private.test:443", "meta.test:80"} {
		if _, err := p.DialContext(ctx, "tcp", hp); !errors.Is(err, ErrBlocked) {
			t.Errorf("%s allowed: %v", hp, err)
		}
	}
}

// A rebinding name answers with a public address first and a private one later.
// The connection always goes to the address that was checked.
func TestDialRebinding(t *testing.T) {
	var n atomic.Int32
	var dialed []string
	p := &Policy{
		Resolver: resolverFunc(func(string) ([]netip.Addr, error) {
			if n.Add(1) == 1 {
				return addrs("93.184.216.34"), nil
			}
			return addrs("127.0.0.1"), nil
		}),
		Dial: func(_ context.Context, _, a string) (net.Conn, error) {
			dialed = append(dialed, a)
			c, _ := net.Pipe()
			return c, nil
		},
	}
	if _, err := p.DialContext(context.Background(), "tcp", "rebind.test:443"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.DialContext(context.Background(), "tcp", "rebind.test:443"); !errors.Is(err, ErrBlocked) {
		t.Fatalf("second dial: %v", err)
	}
	if len(dialed) != 1 || dialed[0] != "93.184.216.34:443" || n.Load() != 2 {
		t.Fatalf("dialed %v lookups %d", dialed, n.Load())
	}
}

func get(t *testing.T, c *http.Client, url string) (*http.Response, string, error) {
	t.Helper()
	res, err := c.Get(url)
	if err != nil {
		return nil, "", err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	return res, string(b), err
}

func TestClient(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
		case "/same":
			http.Redirect(w, r, "/big", http.StatusFound)
		case "/big":
			_, _ = io.WriteString(w, strings.Repeat("x", 4096))
		}
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	otherHost := strings.TrimPrefix(other.URL, "http://")
	p := &Policy{Allow: func(hp string) bool { return hp == host || hp == otherHost }}

	c := p.Client(time.Second, 1<<20)
	for _, path := range []string{"/redirect", "/same"} {
		res, _, err := get(t, c, srv.URL+path)
		if err != nil || res.StatusCode < 300 || res.StatusCode > 399 {
			t.Fatalf("%s: %v %v", path, res, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatal("redirect followed")
	}
	if _, _, err := get(t, p.Client(time.Second, 1000), srv.URL+"/big"); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("size: %v", err)
	}
	if _, body, err := get(t, p.Client(time.Second, 4096), srv.URL+"/big"); err != nil || len(body) != 4096 {
		t.Fatalf("exact size: %d %v", len(body), err)
	}
	// Loopback without the exception, and plain HTTP to a public address.
	if _, _, err := get(t, (&Policy{}).Client(time.Second, 100), srv.URL); !errors.Is(err, ErrInsecure) {
		t.Fatalf("plain http: %v", err)
	}
	pub := &Policy{
		Allow:    func(string) bool { return true },
		Resolver: resolverFunc(func(string) ([]netip.Addr, error) { return addrs("93.184.216.34"), nil }),
		Dial:     func(context.Context, string, string) (net.Conn, error) { t.Fatal("dialed"); return nil, nil },
	}
	if _, _, err := get(t, pub.Client(time.Second, 100), "http://public.test/"); !errors.Is(err, ErrBlocked) {
		t.Fatalf("public over http: %v", err)
	}
}

func TestOneSpellingPerTarget(t *testing.T) {
	for in, want := range map[[2]string]string{
		{"Example.COM.", "0443"}:         "example.com:443",
		{"example.com..", "443"}:         "example.com:443",
		{"FD00:0:0:0:0:0:0:1", "80"}:     "[fd00::1]:80",
		{"::ffff:192.168.1.1", "000080"}: "192.168.1.1:80",
		{"0:0:0:0:0:0:0:1", "8080"}:      "[::1]:8080",
	} {
		if got := JoinHostPort(in[0], in[1]); got != want {
			t.Errorf("JoinHostPort(%q,%q) = %q, want %q", in[0], in[1], got, want)
		}
	}
	for _, raw := range []string{"https://a.example:0443/", "https://a.example:00/"} {
		if _, err := ParseURL(raw); err == nil {
			t.Errorf("ParseURL(%q) accepted", raw)
		}
	}
	p := &Policy{Allow: func(string) bool { return true }}
	for _, port := range []string{"smtp", "+80", "0", "65536", ""} {
		if _, err := p.Resolve(context.Background(), "127.0.0.1", port); !errors.Is(err, ErrBlocked) {
			t.Errorf("port %q: %v", port, err)
		}
	}
	// The exception matches whatever spelling the dialer is handed.
	var dialed string
	p = &Policy{Allow: func(hp string) bool { return hp == "[fd00::1]:80" },
		Dial: func(_ context.Context, _, a string) (net.Conn, error) { dialed = a; c, _ := net.Pipe(); return c, nil }}
	if _, err := p.DialContext(context.Background(), "tcp", "[FD00:0::0001]:080"); err != nil || dialed != "[fd00::1]:80" {
		t.Fatal(dialed, err)
	}
}

type fixed []string

func (f fixed) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	out := []netip.Addr{}
	for _, a := range f {
		out = append(out, netip.MustParseAddr(a))
	}
	return out, nil
}

// A home device with a global IPv6 address looks public, so names are dialed
// over IPv4 only and an IPv6 address needs the owner's exception for itself.
func TestIPv4Only(t *testing.T) {
	ctx := context.Background()
	var networks, dialed []string
	dial := func(_ context.Context, n, a string) (net.Conn, error) {
		networks, dialed = append(networks, n), append(dialed, a)
		c, _ := net.Pipe()
		return c, nil
	}
	allow := func(string) bool { return true }
	for name, tc := range map[string]struct {
		policy  *Policy
		address string
		want    string
	}{
		"global literal":         {&Policy{}, "[2a00:1:2:3::9]:443", ""},
		"private literal":        {&Policy{}, "[fd00::9]:443", ""},
		"excepted literal":       {&Policy{Allow: allow}, "[fd00::9]:443", "[fd00::9]:443"},
		"excepted global":        {&Policy{Allow: allow}, "[2a00:1:2:3::9]:443", "[2a00:1:2:3::9]:443"},
		"public dual stack":      {&Policy{Resolver: fixed{"2a00:1:2:3::9", "93.184.216.34"}}, "a.test:443", "93.184.216.34:443"},
		"only v6":                {&Policy{Resolver: fixed{"2a00:1:2:3::9"}}, "a.test:443", ""},
		"only v6 with exception": {&Policy{Allow: allow, Resolver: fixed{"fd00::9"}}, "a.test:443", ""},
		"home dual stack":        {&Policy{Resolver: fixed{"2a00:1:2:3::9", "192.168.1.9"}}, "a.test:443", ""},
		"excepted dual stack":    {&Policy{Allow: allow, Resolver: fixed{"2a00:1:2:3::9", "192.168.1.9"}}, "a.test:443", "192.168.1.9:443"},
	} {
		networks, dialed = nil, nil
		tc.policy.Dial = dial
		_, err := tc.policy.DialContext(ctx, "tcp", tc.address)
		if tc.want == "" {
			if !errors.Is(err, ErrBlocked) || len(dialed) != 0 {
				t.Errorf("%s: %v %v", name, err, dialed)
			}
			continue
		}
		network := "tcp4"
		if tc.want[0] == '[' {
			network = "tcp6"
		}
		if err != nil || len(dialed) != 1 || dialed[0] != tc.want || networks[0] != network {
			t.Errorf("%s: %v %v %v", name, err, dialed, networks)
		}
	}
}
