package main

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// Which service sees which part of settings/ is a security boundary: the api
// container and the internet facing one are assumed to be compromisable, so the
// Home Assistant token is mounted in the adapter (and the simulator) only.
func TestComposeSettingsMounts(t *testing.T) {
	raw, err := os.ReadFile("../../compose/compose.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Services map[string]struct {
			Volumes []string `yaml:"volumes"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	const host = "${HUB_ENV_DIR}/settings"
	got := map[string][]string{}
	for name, s := range file.Services {
		for _, v := range s.Volumes {
			mode := "rw"
			if rest, ok := strings.CutSuffix(v, ":ro"); ok {
				v, mode = rest, "ro"
			}
			switch {
			case strings.HasPrefix(v, host):
				source, target, _ := strings.Cut(strings.TrimPrefix(v, host), ":")
				if target != "/settings"+source && target != "/envsrc/settings"+source {
					t.Errorf("%s: %s is mounted at %s", name, source, target)
				}
				got[name] = append(got[name], strings.TrimPrefix(source+" "+mode, "/"))
			case strings.HasPrefix(v, "tunnel-status:"), strings.HasPrefix(v, "public-status:"),
				strings.HasPrefix(v, "panel-tls:"), strings.HasPrefix(v, "panel-cert:"):
				volume, _, _ := strings.Cut(v, ":")
				got[name] = append(got[name], volume+" "+mode)
			}
		}
		slices.Sort(got[name])
	}
	want := map[string][]string{
		"api": {"host rw", "panel-cert ro", "public-status ro", "shared rw", "tunnel rw", "tunnel-status ro"},
		// The gate sees nothing of the Hub: only its own key and certificate.
		"panel-gate":  {"panel-cert rw", "panel-tls rw"},
		"public":      {"public-status rw", "shared ro"},
		"cloudflared": {"shared ro", "tunnel ro", "tunnel-status rw"},
		"ha-adapter":  {"ha rw", "shared ro"},
		"ha-sim":      {"ha ro"},
		// Backups take everything and write nothing.
		"ops":       {" ro"},
		"scheduler": {" ro"},
	}
	for name := range file.Services {
		if !slices.Equal(got[name], want[name]) {
			t.Errorf("%s mounts %q, want %q", name, got[name], want[name])
		}
	}
}

// The reminders of a restored backup must not leave before the restore is
// confirmed: compose hands the setting over and the verification turns it off.
func TestComposeHoldsSendersBackWhileVerifying(t *testing.T) {
	for file, want := range map[string]string{"compose.yaml": "${HUB_SENDERS:-}", "verify.yaml": "false"} {
		raw, err := os.ReadFile("../../compose/" + file)
		if err != nil {
			t.Fatal(err)
		}
		// verify.yaml carries tags of Compose, which this parser passes over.
		var parsed struct {
			Services map[string]struct {
				Environment map[string]any `yaml:"environment"`
			} `yaml:"services"`
		}
		if err := yaml.Unmarshal(raw, &parsed); err != nil {
			t.Fatal(err)
		}
		if got := parsed.Services["api"].Environment["HUB_SENDERS"]; got != want {
			t.Errorf("%s: api has HUB_SENDERS %v, want %q", file, got, want)
		}
	}
}

// "./hub update" of release 1.2.0 runs the new compose file without having made
// secrets/files_key, so no container may mount that file, and the key has to be
// made by a step which that update runs: the one-shot "gateway-key". Its command
// is run here as written.
func TestComposeMakesTheFilesKey(t *testing.T) {
	raw, err := os.ReadFile("../../compose/compose.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Services map[string]struct {
			Command any            `yaml:"command"`
			Volumes []string       `yaml:"volumes"`
			Env     map[string]any `yaml:"environment"`
			Depends map[string]any `yaml:"depends_on"`
		} `yaml:"services"`
		Secrets map[string]any `yaml:"secrets"`
	}
	if err := yaml.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	api := file.Services["api"]
	if _, mounted := file.Secrets["files_key"]; mounted || api.Env["HUB_FILES_KEY_FILE"] != "/files-key/files_key" ||
		!slices.Contains(api.Volumes, "files-key:/files-key:ro") || api.Depends["gateway-key"] == nil {
		t.Fatal("api must read the key from its own volume, filled before it is created")
	}
	for _, v := range api.Volumes {
		if strings.Contains(v, "/secrets") {
			t.Errorf("api mounts %s", v)
		}
	}

	root := t.TempDir()
	command, ok := file.Services["gateway-key"].Command.([]any)
	if !ok || len(command) != 1 {
		t.Fatalf("command %v", file.Services["gateway-key"].Command)
	}
	script := strings.NewReplacer("$$", "$", "${HUB_UID}:${HUB_GID}", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		"/gateway-key", root+"/gateway", "/secrets", root+"/secrets", "/files-key", root+"/files", "/config", root+"/config").Replace(command[0].(string))
	for _, dir := range []string{"gateway", "secrets", "files", "config"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	host, copied := filepath.Join(root, "secrets/files_key"), filepath.Join(root, "files/files_key")
	run := func() (string, string) {
		t.Helper()
		out, err := exec.Command("sh", "-c", script).CombinedOutput()
		if err != nil || len(out) != 0 {
			t.Fatalf("the step: %v, output of %d bytes", err, len(out))
		}
		read := func(path string) string {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
				t.Errorf("%s: mode %v %v", path, st.Mode().Perm(), err)
			}
			return string(raw)
		}
		return read(host), read(copied)
	}
	key, got := run()
	if decoded, err := base64.StdEncoding.DecodeString(key); err != nil || len(decoded) != 32 || got != key {
		t.Fatalf("a new key: %d bytes, %v", len(decoded), err)
	}
	if again, _ := run(); again != key {
		t.Fatal("the key was replaced")
	}
	// A lost file comes back as it was, never as another key.
	if err := os.Remove(host); err != nil {
		t.Fatal(err)
	}
	if again, _ := run(); again != key {
		t.Fatal("a lost key was replaced")
	}
	// A restore by ./hub 1.2.0 leaves the key of its backup in config/ only.
	restored := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{2}, 32))
	if err := errors.Join(os.Remove(host), os.WriteFile(filepath.Join(root, "config/files_key"), []byte(restored), 0o600)); err != nil {
		t.Fatal(err)
	}
	if again, got := run(); again != restored || got != restored {
		t.Fatal("the key of the backup was not taken")
	}
	// What a restore puts into secrets/ reaches the api.
	other := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	if err := os.WriteFile(host, []byte(other), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, got := run(); got != other {
		t.Fatal("the copy did not follow")
	}
}

// The panel gate is the one thing in the home network: off unless chosen,
// without secrets or settings, alone with api on its network, one port.
func TestComposePanelGate(t *testing.T) {
	raw, err := os.ReadFile("../../compose/compose.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Services map[string]struct {
			Profiles []string       `yaml:"profiles"`
			Command  []string       `yaml:"command"`
			Networks any            `yaml:"networks"`
			Ports    []string       `yaml:"ports"`
			Secrets  []string       `yaml:"secrets"`
			Volumes  []string       `yaml:"volumes"`
			Env      map[string]any `yaml:"environment"`
		} `yaml:"services"`
		Networks map[string]map[string]any `yaml:"networks"`
	}
	if err := yaml.Unmarshal(raw, &file); err != nil {
		// Services with command as one string do not matter here.
		var typeErr *yaml.TypeError
		if !errors.As(err, &typeErr) {
			t.Fatal(err)
		}
	}
	g := file.Services["panel-gate"]
	if !slices.Equal(g.Profiles, []string{"panel"}) || len(g.Secrets) != 0 || len(g.Volumes) != 2 ||
		!slices.Equal(g.Ports, []string{"${HUB_PANEL_BIND:-127.0.0.1}:${HUB_PANEL_PORT:-8474}:8474"}) {
		t.Errorf("panel-gate: %+v", g)
	}
	for name := range g.Env {
		if strings.Contains(name, "DATABASE") || strings.Contains(name, "KEY") || strings.Contains(name, "SETTINGS") || strings.Contains(name, "TOKEN") {
			t.Errorf("panel-gate gets %s", name)
		}
	}
	for name, s := range file.Services {
		on := false
		switch n := s.Networks.(type) {
		case []any:
			on = slices.Contains(n, any("panel"))
		case map[string]any:
			_, on = n["panel"]
		}
		if on != (name == "api" || name == "panel-gate") {
			t.Errorf("%s on the network panel: %v", name, on)
		}
	}
	if _, ok := file.Networks["panel"]; !ok {
		t.Error("no network panel")
	}
}

// The public listener has HUB_BASE_URL only for links, so its health address
// cannot be derived from the environment and has to be given.
func TestComposePublicHealthAddress(t *testing.T) {
	raw, err := os.ReadFile("../../compose/compose.yaml")
	if err != nil {
		t.Fatal(err)
	}
	_, public, _ := strings.Cut(string(raw), "\n  public:\n")
	public, _, _ = strings.Cut(public, "\n  cloudflared:\n")
	want := `test: ["CMD", "hubd", "healthcheck", "--url", "http://` + publicHealthAddr + `/healthz"]`
	if !strings.Contains(public, want) {
		t.Errorf("the health check of public is not %s", want)
	}
}
