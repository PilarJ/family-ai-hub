package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// secretEnv writes an environment the way ./hub does: every secret in a file of
// its own, without a final newline.
func secretEnv(t *testing.T) (dir string, values map[string]string) {
	t.Helper()
	dir = t.TempDir()
	values = map[string]string{"db_owner_password": "vlastnik-0123456789", "db_app_password": "aplikace-0123456789",
		"secret_key": "klic-0123456789abcdef=", "files_key": "soubory-0123456789abcdef=", "adapter_key": "adapter-0123456789", "metrics_token": "metriky-0123456789",
		"node_token_applier": "uzel-0123456789"}
	if err := os.Mkdir(filepath.Join(dir, "secrets"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, v := range map[string]string{"tunnel_token": "", "ha_token": ""} {
		writeFile(t, filepath.Join(dir, "secrets", name), v)
	}
	for name, v := range values {
		writeFile(t, filepath.Join(dir, "secrets", name), v)
	}
	values["recovery"] = "AGE-SECRET-KEY-1SYNTHETICKEY0123456789"
	writeFile(t, filepath.Join(dir, "recovery-key.txt"), "# created: today\n"+values["recovery"]+"\n")
	values["ha"] = "ha-0123456789abcdef"
	writeFile(t, filepath.Join(dir, "ha.token"), values["ha"]+"\n")
	return dir, values
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// buildNeedles runs web_needles of scripts/acceptance.sh as it is.
func buildNeedles(t *testing.T, env string) (list, output string) {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "hubtest")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %s", out)
	}
	list = filepath.Join(t.TempDir(), "needles.txt")
	script := `set -u
eval "$(sed -n '/^web_secrets() {/,/^}/p;/^web_needles() {/,/^}/p' ../../scripts/acceptance.sh)"
step() { shift; "$BIN" "$@"; }
web_needles "$1" "$1/recovery.copy" "$1/ha.token"`
	cmd := exec.Command("bash", "-c", script, "bash", env)
	cmd.Env = append(os.Environ(), "BIN="+bin, "WEB_NEEDLES="+list)
	out, _ := cmd.CombinedOutput()
	return list, string(out)
}

// B03 searches for every secret on its own. A list glued together from files
// without final newlines finds none of the values in it.
func TestB03NeedleListHoldsEverySecretOnItsOwn(t *testing.T) {
	env, values := secretEnv(t)
	list, out := buildNeedles(t, env)
	if !strings.Contains(out, `"status":"pass"`) {
		t.Fatalf("the list was not built: %s", out)
	}
	needles, err := loadNeedles(list)
	if err != nil {
		t.Fatal(err)
	}
	for name, v := range values {
		if found, _, err := scanStream(strings.NewReader("log: "+v+" end"), needles); err != nil || !found {
			t.Errorf("%s alone is not found", name)
		}
	}
}

func TestB03NeedleListFailsOnAMissingEmptyOrShortSecret(t *testing.T) {
	for name, spoil := range map[string]func(path string){
		"missing": func(p string) { _ = os.Remove(p) },
		"empty":   func(p string) { writeFile(t, p, "") },
		"short":   func(p string) { writeFile(t, p, "kratke") },
	} {
		env, _ := secretEnv(t)
		spoil(filepath.Join(env, "secrets", "metrics_token"))
		if _, out := buildNeedles(t, env); !strings.Contains(out, `"status":"fail"`) || !strings.Contains(out, "metrics_token") {
			t.Errorf("%s: %s", name, out)
		}
	}
}

func TestSecretFileOfSeveralLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key")
	writeFile(t, path, "-----BEGIN KEY-----\nQUJDREVGR0hJSktM\nQQ==")
	lines, err := secretFile(path)
	if err != nil || len(lines) != 2 || lines[1] != "QUJDREVGR0hJSktM" {
		t.Fatal(lines, err)
	}
	writeFile(t, path, "ab\ncd\n")
	if _, err := secretFile(path); err == nil {
		t.Error("a secret with no searchable line passes")
	}
}

func TestShortNeedleIsAnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "needles")
	writeFile(t, path, "dlouha-hodnota-0123\n\nkratka\n")
	if _, err := loadNeedles(path); err == nil || strings.Contains(err.Error(), "kratka") {
		t.Fatal("a value too short to be searched was skipped or printed:", err)
	}
}

// The check in the acceptance itself: every value planted into the set has to
// be found, and the values come from the secrets, not from the list.
func TestPlantedScan(t *testing.T) {
	dir := t.TempDir()
	const one, two = "prvni-tajna-hodnota", "druha-tajna-hodnota"
	env := filepath.Join(dir, "env.json")
	if err := writeJSONFile(env, Env{Accounts: map[string]Account{"adam": {Password: "heslo-adama-0123", PAT: "token-adama-0123"}}}); err != nil {
		t.Fatal(err)
	}
	set, a, b := filepath.Join(dir, "log"), filepath.Join(dir, "a"), filepath.Join(dir, "b")
	writeFile(t, set, "nothing here\n")
	writeFile(t, a, one)
	writeFile(t, b, two)
	all := one + "\n" + two + "\nheslo-adama-0123\ntoken-adama-0123\n"
	scan := func(list string, more ...string) string {
		t.Helper()
		needles := filepath.Join(dir, "needles")
		writeFile(t, needles, list)
		var out bytes.Buffer
		args := append([]string{"-plant", "-env", env, "-needles", needles, "-secret", a, "-secret", b}, more...)
		if err := cmdScan(&reporter{out: &out}, append(args, set)); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if out := scan(all); !strings.Contains(out, `"status":"pass"`) || !strings.Contains(out, "4 values planted and found") {
		t.Error(out)
	}
	for name, list := range map[string]string{
		"glued":            one + two + "\nheslo-adama-0123\ntoken-adama-0123\n",
		"lost":             one + "\nheslo-adama-0123\ntoken-adama-0123\n",
		"password missing": one + "\n" + two + "\ntoken-adama-0123\n",
	} {
		if out := scan(list); !strings.Contains(out, `"status":"fail"`) {
			t.Error(name, out)
		}
	}
	// A second list, as for the session cookies in logs.
	issued := filepath.Join(dir, "issued")
	writeFile(t, issued, "relace-0123456789\n")
	writeFile(t, set, "cookie relace-0123456789\n")
	if out := scan(all, "-needles", issued); !strings.Contains(out, `"status":"fail"`) {
		t.Error("the second list is not searched", out)
	}
}

func TestInvitationsStayOutOfTheAnswers(t *testing.T) {
	srvBody := recorderLine(t, "/invite/pozvanka-0123456789")
	if strings.Contains(srvBody, "pozvanka") {
		t.Error(srvBody)
	}
}

func recorderLine(t *testing.T, path string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)
	var out bytes.Buffer
	hc := &http.Client{Transport: &recorder{next: http.DefaultTransport, out: &out}}
	resp, err := hc.Get(srv.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return out.String()
}
