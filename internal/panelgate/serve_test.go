package panelgate

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"familyhub/internal/tlsgen"
)

// started serves on a free port and returns its address; stop ends it.
func started(t *testing.T, dir, public string) (addr string, stop func()) {
	t.Helper()
	cert, err := Certificate(dir, public, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, l, cert, newGate(t, "http://127.0.0.1:1")) }()
	return l.Addr().String(), func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
}

func presented(t *testing.T, addr string) []byte {
	t.Helper()
	c, err := tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return c.ConnectionState().PeerCertificates[0].Raw
}

func TestCertificateSurvivesRestartAndItsFingerprintIsPublished(t *testing.T) {
	dir, public := t.TempDir(), filepath.Join(t.TempDir(), "tls.crt")
	addr, stop := started(t, dir, public)
	first, err := tlsgen.Fingerprint(public)
	if err != nil {
		t.Fatal(err)
	}
	if got := tlsgen.FingerprintDER(presented(t, addr)); got != first {
		t.Fatalf("the port presents %s, published is %s", got, first)
	}
	stop()
	addr, stop = started(t, dir, public)
	defer stop()
	if got := tlsgen.FingerprintDER(presented(t, addr)); got != first {
		t.Fatalf("after a restart %s, before %s", got, first)
	}
	// Only the certificate is published, and the key is the owner's alone.
	raw, err := os.ReadFile(public)
	if err != nil || bytes.Contains(raw, []byte("PRIVATE")) {
		t.Fatal("published file", err)
	}
	info, err := os.Stat(filepath.Join(dir, tlsgen.KeyFile))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal("key", info.Mode(), err)
	}
}

func TestOnlyTLS12AndNoPlainHTTP(t *testing.T) {
	addr, stop := started(t, t.TempDir(), filepath.Join(t.TempDir(), "tls.crt"))
	defer stop()
	if c, err := tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS10, MaxVersion: tls.VersionTLS11}); err == nil {
		c.Close()
		t.Fatal("TLS 1.1 accepted")
	}
	res, err := (&http.Client{Timeout: 5 * time.Second}).Get("http://" + addr + "/v1/me")
	if err == nil {
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		if res.StatusCode != http.StatusBadRequest {
			t.Fatal(res.StatusCode, string(body))
		}
	}
}

func TestConnectionsAreBounded(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	limited := limit(l, 2)
	defer limited.Close()
	accepted := make(chan net.Conn, 3)
	go func() {
		for {
			c, err := limited.Accept()
			if err != nil {
				return
			}
			accepted <- c
		}
	}()
	for range 3 {
		c, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
	}
	first := <-accepted
	<-accepted
	select {
	case <-accepted:
		t.Fatal("a third connection at once")
	case <-time.After(200 * time.Millisecond):
	}
	first.Close()
	first.Close() // closing twice frees one place only
	select {
	case <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("the freed place was not taken")
	}
}
