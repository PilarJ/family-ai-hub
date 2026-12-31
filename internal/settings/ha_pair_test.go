package settings

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// A reader sees the old or the new pair, never none and never a mixed one.
func TestHAPairUnderConcurrentSaves(t *testing.T) {
	d := Dir(t.TempDir())
	pairs := [][2]string{{"http://one.lan:8123", "token-one"}, {"http://two.lan:8123", "token-two"}}
	if err := d.SaveHA(pairs[0][0], pairs[0][1]); err != nil {
		t.Fatal(err)
	}
	var writers, readers sync.WaitGroup
	stop := make(chan struct{})
	for _, p := range pairs {
		writers.Go(func() {
			for range 60 {
				if err := d.SaveHA(p[0], p[1]); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	for range 4 {
		readers.Go(func() {
			for {
				h, err := d.HA()
				if err != nil || !h.Connected() || (h.URL == pairs[0][0]) != (h.Token == pairs[0][1]) {
					t.Errorf("read %v %v", h.URL, err)
					return
				}
				select {
				case <-stop:
					return
				default:
				}
			}
		})
	}
	writers.Wait()
	close(stop)
	readers.Wait()
}

// The layout of before, with the token in its own file only, is still read, and
// the file is still written for whoever mounts it.
func TestHAOldLayout(t *testing.T) {
	d := Dir(t.TempDir())
	if err := os.Mkdir(filepath.Join(string(d), "ha"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{HAFile: `{"url":"http://ha.lan:8123"}`, HATokenFile: "old-token\n"} {
		if err := os.WriteFile(filepath.Join(string(d), name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if h, err := d.HA(); err != nil || h.Token != "old-token" {
		t.Fatal(err)
	}
	if err := d.SaveHA("http://ha.lan:8123", "new-token"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(string(d), HATokenFile))
	if err != nil || strings.TrimSpace(string(raw)) != "new-token" {
		t.Fatal(string(raw), err)
	}
}
