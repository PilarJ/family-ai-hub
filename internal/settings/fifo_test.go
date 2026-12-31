package settings

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"familyhub/internal/config"
)

// api can plant a pipe at any of these names: no reader may wait on it.
func TestNoReaderWaitsOnAPipe(t *testing.T) {
	d := Dir(t.TempDir())
	for _, name := range []string{HAFile, HATokenFile, EntitiesFile, TunnelFile, TunnelTokenFile,
		UpdateFile, RequestFile, HostPartsFile, StatusFile, PartsFile} {
		if err := os.MkdirAll(filepath.Dir(d.path(name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(d.path(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HUB_PROBE_FILE", d.path(HATokenFile))
	for name, read := range map[string]func() error{
		"ha":           func() error { _, err := d.HA(); return err },
		"tunnel":       func() error { _, err := d.Tunnel(); return err },
		"tunnel token": func() error { _, err := d.TunnelToken(); return err },
		"entities":     func() error { _, err := d.Entities(); return err },
		"update":       func() error { _, err := d.Update(); return err },
		"parts":        func() error { _, _, err := d.Parts(); return err },
		"company":      func() error { _, _, err := d.HostCompany(); return err },
		"status":       func() error { _, _, err := d.HostStatus(); return err },
		"request":      func() error { _, err := d.Request(); return err },
		"_FILE":        func() error { _, err := config.Get("HUB_PROBE", ""); return err },
	} {
		done := make(chan error, 1)
		go func() { done <- read() }()
		select {
		case err := <-done:
			if err == nil {
				t.Errorf("%s: a pipe was read as a file", name)
			}
		case <-time.After(2 * time.Second):
			t.Errorf("%s: hangs on a pipe", name)
		}
	}
}
