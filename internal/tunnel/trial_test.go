package tunnel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"familyhub/internal/settings"
)

// The program B02 puts in place of cloudflared, under the real supervisor: it
// tells which token it was started with without ever printing it.
func TestAcceptanceTrialProgram(t *testing.T) {
	script, err := os.ReadFile("../../scripts/acceptance-tunnel-trial.sh")
	if err != nil {
		t.Fatal(err)
	}
	trial := t.TempDir()
	bin := filepath.Join(trial, "cloudflared")
	// "real" hands over to the cloudflared found on the PATH.
	for path, content := range map[string]string{bin: string(script), filepath.Join(trial, "salt"): "salt"} {
		if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	real := t.TempDir()
	if err := os.WriteFile(filepath.Join(real, "cloudflared"), []byte("#!/bin/sh\necho real-cloudflared \"$1\"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", real+":"+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(trial, "real"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := os.Create(filepath.Join(t.TempDir(), "out"))
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = out
	t.Cleanup(func() { os.Stdout = stdout; out.Close() })

	dir := settings.Dir(t.TempDir())
	const first, second = "first-token-value", "second-token-value"
	if err := dir.SaveTunnelToken(first); err != nil {
		t.Fatal(err)
	}
	if err := dir.SaveTunnel(settings.Tunnel{PublicURL: "https://hub.example.cz", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	s := New(Config{Settings: dir, Bin: bin, Poll: 10 * time.Millisecond, MinBackoff: 50 * time.Millisecond, MaxBackoff: 100 * time.Millisecond})
	go func() { s.Run(ctx); close(done) }()
	defer func() { stop(); <-done }()

	said := func(line string) {
		t.Helper()
		for began := time.Now(); ; time.Sleep(10 * time.Millisecond) {
			raw, _ := os.ReadFile(out.Name())
			if strings.Contains(string(raw), line) {
				return
			}
			if time.Since(began) > 10*time.Second {
				t.Fatalf("no %q in %q", line, raw)
			}
		}
	}
	hash := func(token string) string {
		sum := sha256.Sum256([]byte("salt" + token))
		return hex.EncodeToString(sum[:])
	}
	said("trial-tunnel real token-sha256=" + hash(first))
	said("real-cloudflared tunnel")
	if err := os.Remove(filepath.Join(trial, "real")); err != nil {
		t.Fatal(err)
	}
	said("trial-tunnel holding token-sha256=" + hash(first))
	if err := dir.SaveTunnelToken(second); err != nil {
		t.Fatal(err)
	}
	said("trial-tunnel holding token-sha256=" + hash(second))
	if raw, _ := os.ReadFile(out.Name()); strings.Contains(string(raw), "token-value") {
		t.Fatal("a token was printed")
	}
}
