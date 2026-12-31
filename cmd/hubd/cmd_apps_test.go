package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"familyhub/internal/apps"
)

func TestAppsHelperSteps(t *testing.T) {
	const id = "11111111-1111-1111-1111-111111111111"
	host, shared, out := t.TempDir(), t.TempDir(), t.TempDir()
	dir := apps.Dir(host)
	d := apps.Definition{Slug: "notes", Name: "n", Kind: apps.KindNPM, Reference: "notes@1.0.0", Memory: "256M", CPUs: "1"}
	wanted := apps.Wanted{ID: id, Definition: d, Revision: 3, State: apps.StateRunning}
	write := func(path, content string) {
		t.Helper()
		if err := writePrivate(path, []byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	seen := filepath.Join(out, "seen.json")
	write(seen, `{"containers":[],"hub":[],"networks":[],"volumes":[],"allNetworks":[],"sizes":[]}`)
	if err := dir.SaveRequest(apps.Request{Apps: []apps.Wanted{wanted}}); err != nil {
		t.Fatal(err)
	}
	if err := dir.SaveSecrets(id, apps.Secrets{BridgeKey: "bk", ProxyKey: "pk", InstallKey: "ik"}); err != nil {
		t.Fatal(err)
	}
	run := func(action string, more ...string) string {
		t.Helper()
		var b strings.Builder
		args := append([]string{action, "--host", host, "--shared", shared, "--out", out, "--env", "apptest", "--id", id, "--observed", seen}, more...)
		if err := runApps(&b, args); err != nil {
			t.Fatal(args, err)
		}
		return b.String()
	}
	// Without the part nothing happens.
	if got := run("plan"); got != "" {
		t.Fatal("installed although the part is off", got)
	}
	write(filepath.Join(shared, "parts.json"), `{"mcp":true}`)
	install := "install " + id + " notes npm notes@1.0.0\n"
	if got := run("plan"); got != install {
		t.Fatal(got)
	}
	got := run("render", "--hub-image", "hub:1")
	if got != "project=familyhub-apptest-app-notes\nuser=65532:65532\ninstall=yes\ndata=familyhub-apptest-app-notes-11111111-data\ncode=familyhub-apptest-app-notes-11111111-code\n" {
		t.Fatal(got)
	}
	rules := func() string {
		raw, err := os.ReadFile(filepath.Join(out, rulesFile))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	if r := rules(); !strings.Contains(r, "notes-install") || !strings.Contains(r, "registry.npmjs.org:443") {
		t.Fatal(r)
	}
	info, err := os.Stat(filepath.Join(out, id, "compose.json"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal(info, err)
	}
	run("done")
	if r := rules(); r != `{"apps":[]}` {
		t.Fatal(r)
	}
	lock := filepath.Join(out, "lock")
	write(lock, "lock")
	run("ready", "--lock", lock)
	// A status the web forged changes nothing: the helper does not read it.
	if err := dir.SaveStatuses([]apps.Status{{ID: id, Revision: 3, State: apps.StateFailed}}); err != nil {
		t.Fatal(err)
	}
	// The containers are gone (the observation is empty): installed again, with
	// the secrets the helper kept.
	if err := dir.RemoveSecrets(id); err != nil {
		t.Fatal(err)
	}
	if got := run("plan"); got != install {
		t.Fatal(got)
	}
	// A broken request starts nothing.
	write(filepath.Join(host, apps.RequestFile), "{")
	if got := run("plan"); got != "" {
		t.Fatal(got)
	}
	if err := dir.SaveRequest(apps.Request{Apps: []apps.Wanted{wanted}}); err != nil {
		t.Fatal(err)
	}
	errFile := filepath.Join(out, "err")
	write(errFile, "boom\x1b\n")
	run("failed", "--error-file", errFile)
	if got := run("plan"); got != "" {
		t.Fatal("a failure is repeated", got)
	}
	run("report")
	s, err := dir.Statuses()
	if err != nil || s[id].State != apps.StateFailed || s[id].Error != "boom  " || s[id].Revision != 3 {
		t.Fatal(s, err)
	}
	// What the last backup left out is passed on to the status.
	write(filepath.Join(out, missingFile), id+" notes error\nrubbish\n")
	in, err := load(appsFlags{host: host, shared: shared, out: out, env: "apptest", observed: os.DevNull})
	if err == nil && in.Missing[id] != "error" {
		t.Fatal(in.Missing)
	}
	if got := backupMissing(out); got[id] != "error" || len(got) != 1 {
		t.Fatal(got)
	}
	// Gone from the request: the helper's directory goes too.
	if err := dir.SaveRequest(apps.Request{}); err != nil {
		t.Fatal(err)
	}
	run("report")
	if _, err := os.Stat(filepath.Join(out, id)); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, bad := range [][]string{{"done", "--out", out, "--id", "../x"}, {"sh"}} {
		if runApps(&strings.Builder{}, bad) == nil {
			t.Error(bad)
		}
	}
}

// The proxy learns every network of containers there is.
func TestRulesCarryTheNetworksOfDocker(t *testing.T) {
	const id = "11111111-1111-1111-1111-111111111111"
	host, shared, out := t.TempDir(), t.TempDir(), t.TempDir()
	d := apps.Definition{Slug: "notes", Name: "n", Kind: apps.KindNPM, Reference: "notes@1.0.0", Memory: "256M", CPUs: "1",
		LAN: []string{"nas.local:80"}}
	wanted := apps.Wanted{ID: id, Definition: d, Revision: 1, State: apps.StateRunning}
	if err := apps.Dir(host).SaveRequest(apps.Request{Apps: []apps.Wanted{wanted}}); err != nil {
		t.Fatal(err)
	}
	// Installed and running.
	have := installed{Ready: true, Revision: 1, Prepared: apps.Prepared{Spec: apps.Spec(wanted), Definition: d,
		Secrets: apps.Secrets{ProxyKey: "pk"}}}
	if err := writePrivateJSON(filepath.Join(out, id, "app.json"), have); err != nil {
		t.Fatal(err)
	}
	project := apps.Project("apptest", "notes")
	seen := filepath.Join(out, "seen.json")
	observed := `{"containers":[{"Id":"c1","Config":{"Labels":{"cz.familyhub.app":"` + id + `","cz.familyhub.spec":"` + apps.Spec(wanted) +
		`","com.docker.compose.service":"app"}},"State":{"Running":true},"NetworkSettings":{"Networks":{"` + project + `":{}}}}],
		"networks":[{"Name":"` + project + `","Internal":true,"Labels":{"cz.familyhub.app":"` + id + `"},
			"Options":{"com.docker.network.bridge.gateway_mode_ipv4":"isolated"}}],
		"hub":[{"Id":"g","Config":{"Labels":{"com.docker.compose.service":"gateway"}},"State":{"Running":true,"Health":{"Status":"healthy"}},
			"NetworkSettings":{"Networks":{}}}],"volumes":[],"sizes":[],
		"allNetworks":[{"Name":"bridge","IPAM":{"Config":[{"Subnet":"172.17.0.0/16"}]}},{"Name":"host","IPAM":{"Config":null}}]}`
	for path, content := range map[string]string{filepath.Join(shared, "parts.json"): `{"mcp":true}`, seen: observed} {
		if err := writePrivate(path, []byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	var b strings.Builder
	if err := runApps(&b, []string{"plan", "--host", host, "--shared", shared, "--out", out, "--env", "apptest", "--observed", seen}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(out, rulesFile))
	if err != nil || !strings.Contains(string(raw), `"deny":["172.17.0.0/16"]`) {
		t.Fatal(b.String(), string(raw), err)
	}
}

func TestSizeOfAnInstall(t *testing.T) {
	for doc, want := range map[string]string{
		`[{"Name":"c","KB":1024}]`: "ok", `[{"Name":"c","KB":1025}]`: "over",
		`[]`: "unknown", `[{"Name":"c","KB":-1}]`: "unknown", `[{"Name":"c"}]`: "unknown", `[{"Name":"c","KB":null}]`: "unknown",
	} {
		path := filepath.Join(t.TempDir(), "sizes.json")
		if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		if err := runApps(&b, []string{"over", "--data-limit-mb", "1", "--observed", path}); err != nil || strings.TrimSpace(b.String()) != want {
			t.Error(doc, b.String(), err)
		}
	}
	if runApps(&strings.Builder{}, []string{"over", "--observed", "/nonexistent"}) == nil {
		t.Error("no measurement, no verdict")
	}
}
