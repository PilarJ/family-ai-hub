package settings

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"familyhub/internal/home"
)

func TestHAAndTunnelRoundTrip(t *testing.T) {
	d := Dir(t.TempDir())
	if h, err := d.HA(); err != nil || h.Connected() {
		t.Fatalf("empty dir: %v %v", h.URL, err)
	}
	if err := d.SaveHA("http://192.168.1.10:8123/", " tok-ha \n"); err != nil {
		t.Fatal(err)
	}
	h, err := d.HA()
	if err != nil || h.URL != "http://192.168.1.10:8123" || h.Token != "tok-ha" {
		t.Fatalf("%q %v", h.URL, err)
	}
	for _, name := range []string{HAFile, HATokenFile} {
		info, err := os.Stat(filepath.Join(string(d), name))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v %v", name, info.Mode(), err)
		}
	}
	if err := d.SaveHA("file:///etc/passwd", "x"); err == nil {
		t.Fatal("bad scheme saved")
	}
	if err := d.RemoveHA(); err != nil {
		t.Fatal(err)
	}
	if h, err := d.HA(); err != nil || h.Connected() || h.Token != "" {
		t.Fatalf("not removed: %v", err)
	}

	if err := d.SaveTunnel(Tunnel{PublicURL: "https://hub.example.cz", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveTunnelToken(strings.Repeat("a", 40)); err != nil {
		t.Fatal(err)
	}
	if tn, err := d.Tunnel(); err != nil || !tn.Enabled || tn.PublicURL != "https://hub.example.cz" {
		t.Fatalf("%+v %v", tn, err)
	}
	if err := d.RemoveTunnelToken(); err != nil {
		t.Fatal(err)
	}
	if tok, err := d.TunnelToken(); err != nil || tok != "" {
		t.Fatalf("token left: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(string(d), "*", ".*")); len(left) != 0 {
		t.Errorf("temporary files left: %v", left)
	}
}

func TestEntitiesRoundTrip(t *testing.T) {
	d := Dir(t.TempDir())
	if list, err := d.Entities(); err != nil || len(list) != 0 {
		t.Fatal(list, err)
	}
	want := []home.Entity{{Alias: "baterie", EntityID: "sensor.battery", Label: "Baterie", Unit: "%",
		VoiceAllowed: true, StaleAfter: home.Duration(15 * time.Minute)}}
	if err := d.SaveEntities(want); err != nil {
		t.Fatal(err)
	}
	got, err := d.Entities()
	if err != nil || len(got) != 1 || got[0] != want[0] {
		t.Fatal(got, err)
	}
	if err := d.SaveEntities([]home.Entity{{Alias: "a", EntityID: "sensor.a", Label: "A"}, {Alias: "a", EntityID: "sensor.b", Label: "B"}}); err == nil {
		t.Fatal("duplicate alias saved")
	}
}

func TestParsers(t *testing.T) {
	if u, err := ParsePublicURL(" https://Hub.Example.cz/ "); err != nil || u != "https://hub.example.cz" {
		t.Fatal(u, err)
	}
	for _, bad := range []string{"", "http://hub.example.cz", "https://hub.example.cz/x", "https://hub.example.cz:8443",
		"https://localhost", "https://10.0.0.1", "https://u@hub.example.cz", "https://hub.example.cz?a=1"} {
		if _, err := ParsePublicURL(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	tok := "eyJ" + strings.Repeat("Ab1=", 20)
	for _, in := range []string{tok, "  " + tok + "\n", "sudo cloudflared service install " + tok} {
		if got, err := ParseTunnelToken(in); err != nil || got != tok {
			t.Errorf("token not taken from %d characters: %v", len(in), err)
		}
	}
	for _, bad := range []string{"", "short", "rm -rf / ; " + strings.Repeat("$", 50)} {
		if _, err := ParseTunnelToken(bad); err == nil {
			t.Errorf("%q accepted", bad)
		} else if bad != "" && strings.Contains(err.Error(), bad) {
			t.Error("error repeats the input")
		}
	}
}

// A broken file keeps the last good state.
func TestCachedKeepsLastGoodState(t *testing.T) {
	d := Dir(t.TempDir())
	c := NewCached("tunnel.json", 0, d.Tunnel)
	if c.Get().Enabled {
		t.Fatal("missing file is not off")
	}
	if err := d.SaveTunnel(Tunnel{PublicURL: "https://hub.example.cz", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if !c.Get().Enabled {
		t.Fatal("change not taken without restart")
	}
	for _, broken := range []string{"{", `{"enabled":true,"public_url":"http://plain.example.cz"}`, "", `{"enabled":true}`} {
		if err := os.MkdirAll(filepath.Join(string(d), "shared"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(string(d), TunnelFile), []byte(broken), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Tunnel(); err == nil {
			t.Errorf("%q read as valid", broken)
		}
		if got := c.Get(); !got.Enabled || got.PublicURL != "https://hub.example.cz" {
			t.Errorf("%q: last good state lost: %+v", broken, got)
		}
	}
	if err := os.Remove(filepath.Join(string(d), TunnelFile)); err != nil {
		t.Fatal(err)
	}
	if c.Get().Enabled {
		t.Fatal("removal not taken")
	}

	slow := NewCached("x", time.Hour, d.Tunnel)
	slow.Get()
	_ = d.SaveTunnel(Tunnel{PublicURL: "https://hub.example.cz", Enabled: true})
	if slow.Get().Enabled {
		t.Fatal("reread before the poll interval")
	}
}
