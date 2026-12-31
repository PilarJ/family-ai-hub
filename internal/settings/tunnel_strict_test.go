package settings

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// ./hub reads tunnel.json with a pattern. Go accepts only what that pattern
// reads the same way, so the two cannot disagree on whether remote access is on.
func TestTunnelCases(t *testing.T) {
	raw, err := os.ReadFile("testdata/tunnel.cases")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		want, content, ok := strings.Cut(line, "\t")
		if !ok {
			t.Fatalf("bad line %q", line)
		}
		d := Dir(t.TempDir())
		if err := d.write(TunnelFile, []byte(unescape(t, content))); err != nil {
			t.Fatal(err)
		}
		v, err := d.Tunnel()
		got := "off"
		switch {
		case err != nil:
			got = "broken"
		case v.Enabled:
			got = "on"
		}
		if got != want {
			t.Errorf("%s: %s, want %s (%v)", content, got, want, err)
		}
	}
}

// unescape reads the table like printf %b.
func unescape(t *testing.T, s string) string {
	var out []byte
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			out = append(out, s[i])
			continue
		}
		switch i++; s[i] {
		case 'n':
			out = append(out, '\n')
		case '\\':
			out = append(out, '\\')
		default:
			n, err := strconv.ParseUint(s[i:i+3], 8, 8)
			if err != nil {
				t.Fatalf("bad escape in %q", s)
			}
			out, i = append(out, byte(n)), i+2
		}
	}
	return string(out)
}

// A pipe planted at a settings file must not hang the service that reads it.
func TestReadDoesNotBlockOnPipe(t *testing.T) {
	d := Dir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(string(d), "shared"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(d.path(TunnelFile), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := d.Tunnel()
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a pipe was read as a setting")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reading a pipe blocks")
	}
}
