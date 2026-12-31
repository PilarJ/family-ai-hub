package settings

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"familyhub/internal/home"
)

// Each service mounts only its own part: what the internet-facing one gets
// (shared/) holds no token.
func TestLayout(t *testing.T) {
	d := Dir(t.TempDir())
	if err := d.SaveHA("http://192.168.1.10:8123", "ha-secret"); err != nil {
		t.Fatal(err)
	}
	list := []home.Entity{{Alias: "baterie", EntityID: "sensor.battery", Label: "Baterie"}}
	if err := d.SaveEntities(list); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveTunnelToken("tunnel-secret"); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveTunnel(Tunnel{PublicURL: "https://hub.example.cz", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	var files []string
	err := filepath.WalkDir(string(d), func(path string, e fs.DirEntry, err error) error {
		if err != nil || path == string(d) {
			return err
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		want := fs.FileMode(0o600)
		if e.IsDir() {
			want = 0o700
		}
		if info.Mode().Perm() != want {
			t.Errorf("%s has mode %v", path, info.Mode().Perm())
		}
		if !e.IsDir() {
			rel, _ := filepath.Rel(string(d), path)
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(files)
	want := "ha/ha.json ha/ha_token shared/entities.json shared/tunnel.json tunnel/tunnel_token"
	if got := strings.Join(files, " "); got != want {
		t.Fatalf("layout %q", got)
	}

	// A sibling directory that is not mounted is no error.
	for _, gone := range []string{"ha", "tunnel"} {
		if err := os.RemoveAll(filepath.Join(string(d), gone)); err != nil {
			t.Fatal(err)
		}
	}
	if tn, err := d.Tunnel(); err != nil || !tn.Enabled {
		t.Fatal(tn, err)
	}
	if got, err := d.Entities(); err != nil || !slices.Equal(got, list) {
		t.Fatal(got, err)
	}
	if h, err := d.HA(); err != nil || h.Connected() {
		t.Fatal("HA from nowhere", err)
	}
	if tok, err := d.TunnelToken(); err != nil || tok != "" {
		t.Fatal(err)
	}
	if err := d.RemoveHA(); err != nil {
		t.Fatal(err)
	}
	if err := d.RemoveTunnelToken(); err != nil {
		t.Fatal(err)
	}
}
