package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"familyhub/internal/tlsgen"
)

func TestTLSCheckPair(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	for _, dir := range []string{a, b} {
		if err := tlsgen.Generate(dir, []string{"hub.lan"}, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	broken := filepath.Join(a, "broken.crt")
	if err := os.WriteFile(broken, []byte("-----BEGIN CERTIFICATE-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, cert, key string
		ok              bool
	}{
		{"matching", filepath.Join(a, "tls.crt"), filepath.Join(a, "tls.key"), true},
		{"key of another certificate", filepath.Join(a, "tls.crt"), filepath.Join(b, "tls.key"), false},
		{"truncated certificate", broken, filepath.Join(a, "tls.key"), false},
		{"missing key", filepath.Join(a, "tls.crt"), filepath.Join(a, "none.key"), false},
		{"no key named", filepath.Join(a, "tls.crt"), "", false},
	}
	for _, c := range cases {
		err := runTLS(context.Background(), []string{"--check", "--cert", c.cert, "--key", c.key})
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok = %v", c.name, err, c.ok)
		}
	}
}

// The installer asks for the state of a certificate on stdout.
func TestTLSState(t *testing.T) {
	dir := t.TempDir()
	if err := tlsgen.Generate(dir, []string{"hub.lan"}, time.Now().Add(-900*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{"tls.crt": "expired\n", "ca.crt": "ok\n"} {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		old := os.Stdout
		os.Stdout = w
		err = runTLS(context.Background(), []string{"--state", filepath.Join(dir, file)})
		os.Stdout = old
		w.Close()
		got, _ := io.ReadAll(r)
		if err != nil || string(got) != want {
			t.Errorf("%s: %q, %v, want %q", file, got, err, want)
		}
	}
}
