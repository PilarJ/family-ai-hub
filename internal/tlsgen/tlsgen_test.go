package tlsgen

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func load(t *testing.T, dir string) (*x509.Certificate, *x509.CertPool) {
	t.Helper()
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, CertFile), filepath.Join(dir, KeyFile))
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	ca, err := os.ReadFile(filepath.Join(dir, CACertFile))
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		t.Fatal("CA certificate not readable")
	}
	return leaf, pool
}

func TestGenerateVerifiesForNamedHostsOnly(t *testing.T) {
	dir := t.TempDir()
	if err := Generate(dir, []string{"hub.lan", "192.168.1.10"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	leaf, pool := load(t, dir)
	for _, host := range []string{"hub.lan", "192.168.1.10"} {
		if _, err := leaf.Verify(x509.VerifyOptions{DNSName: host, Roots: pool}); err != nil {
			t.Errorf("%s: %v", host, err)
		}
	}
	for _, host := range []string{"other.lan", "192.168.1.11"} {
		if _, err := leaf.Verify(x509.VerifyOptions{DNSName: host, Roots: pool}); err == nil {
			t.Errorf("%s must not verify", host)
		}
	}
	for _, f := range []string{CAKeyFile, KeyFile} {
		st, err := os.Stat(filepath.Join(dir, f))
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Errorf("%s has mode %v", f, st.Mode().Perm())
		}
	}
}

func TestRenewalKeepsCA(t *testing.T) {
	dir := t.TempDir()
	if err := Generate(dir, []string{"hub.lan"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	ca1, _ := os.ReadFile(filepath.Join(dir, CACertFile))
	leaf1, _ := load(t, dir)
	if err := Generate(dir, []string{"new.lan"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	ca2, _ := os.ReadFile(filepath.Join(dir, CACertFile))
	leaf2, pool := load(t, dir)
	if string(ca1) != string(ca2) {
		t.Error("CA changed, clients would lose trust")
	}
	if leaf1.SerialNumber.Cmp(leaf2.SerialNumber) == 0 {
		t.Error("leaf not renewed")
	}
	if _, err := leaf2.Verify(x509.VerifyOptions{DNSName: "new.lan", Roots: pool}); err != nil {
		t.Error(err)
	}
}

func TestGenerateRejects(t *testing.T) {
	for name, hosts := range map[string][]string{"none": nil, "empty": {""}, "url": {"https://hub.lan"}, "port": {"hub.lan:443"}} {
		if err := Generate(t.TempDir(), hosts, time.Now()); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	// A broken CA must not be silently replaced.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, CACertFile), []byte("junk"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Generate(dir, []string{"hub.lan"}, time.Now()); err == nil {
		t.Error("broken CA accepted")
	}
}

// The same host again gets a new certificate under the same CA, and State tells
// when that is due.
func TestStateAndRenewalForTheSameName(t *testing.T) {
	now := time.Now()
	day := 24 * time.Hour
	for name, tc := range map[string]struct {
		age  time.Duration
		want string
	}{
		"fresh":    {0, "ok"},
		"31 days":  {788 * day, "ok"},
		"29 days":  {792 * day, "expiring"},
		"past end": {900 * day, "expired"},
	} {
		dir := t.TempDir()
		if err := Generate(dir, []string{"hub.lan"}, now.Add(-tc.age)); err != nil {
			t.Fatal(err)
		}
		if got, err := State(filepath.Join(dir, CertFile), now); err != nil || got != tc.want {
			t.Errorf("%s: state %q, %v, want %q", name, got, err, tc.want)
		}
		ca, _ := os.ReadFile(filepath.Join(dir, CACertFile))
		if err := Generate(dir, []string{"hub.lan"}, now); err != nil {
			t.Fatal(err)
		}
		leaf, pool := load(t, dir)
		if _, err := leaf.Verify(x509.VerifyOptions{DNSName: "hub.lan", Roots: pool, CurrentTime: now}); err != nil {
			t.Errorf("%s: renewed: %v", name, err)
		}
		if got, _ := os.ReadFile(filepath.Join(dir, CACertFile)); string(got) != string(ca) {
			t.Errorf("%s: CA changed", name)
		}
	}
	if _, err := State(filepath.Join(t.TempDir(), "none.crt"), now); err == nil {
		t.Error("missing certificate has a state")
	}
}

// A certificate never outlives its CA, so its own end tells the truth.
func TestLeafEndsWithItsCA(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	if err := Generate(dir, []string{"hub.lan"}, now.Add(-caLifetime+100*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := Generate(dir, []string{"hub.lan"}, now); err != nil {
		t.Fatal(err)
	}
	leaf, _ := load(t, dir)
	raw, _ := os.ReadFile(filepath.Join(dir, CACertFile))
	block, _ := pem.Decode(raw)
	ca, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if leaf.NotAfter.After(ca.NotAfter) {
		t.Errorf("leaf ends %v, after its CA %v", leaf.NotAfter, ca.NotAfter)
	}
}
