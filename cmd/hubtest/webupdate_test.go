package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The steps of B04 against the real server: the request the helper reads is
// the one the web form wrote, and the outcome is read from the page. The
// helper itself is played by writing its status.
func TestWebUpdateStepsAgainstTheRealHandler(t *testing.T) {
	settings := t.TempDir()
	host := filepath.Join(settings, "host")
	if err := os.MkdirAll(host, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HUB_SETTINGS_DIR", settings)
	env := startHub(t)
	env.Accounts["owner"] = env.Accounts["adam"]
	envFile := filepath.Join(t.TempDir(), "env.json")
	if err := writeJSONFile(envFile, env); err != nil {
		t.Fatal(err)
	}
	helper := func(fields string) {
		t.Helper()
		writeFile(t, filepath.Join(host, "status.json"), fmt.Sprintf(`{"helper_seen":%q,"installed":"1.1.0"%s}`,
			time.Now().UTC().Format(time.RFC3339), fields))
	}
	request := func() (r struct{ ID, Action, Version string }) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(host, "request.json"))
		if os.IsNotExist(err) {
			return r
		}
		if err == nil {
			err = json.Unmarshal(raw, &r)
		}
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	step := func(args ...string) error {
		t.Helper()
		var out bytes.Buffer
		return cmdWebUpdate(&reporter{out: &out}, append([]string{"-env", envFile, "-step"}, args...))
	}
	must := func(args ...string) {
		t.Helper()
		if err := step(args...); err != nil {
			t.Fatal(args, err)
		}
	}
	refuse := func(args ...string) {
		t.Helper()
		if err := step(args...); err == nil {
			t.Error("passes:", args)
		}
	}
	const offered = `,"state":"idle","available":{"version":"1.2.0","published":"2026-12-28T10:00:00Z"}`
	// Done with the request that waits, with this outcome.
	done := func(result, message, installed string) {
		t.Helper()
		writeFile(t, filepath.Join(host, "status.json"), fmt.Sprintf(`{"helper_seen":%q,"installed":%q,"state":"idle","request_id":%q,
			"last":{"action":"update","version":"1.2.0","result":%q,"message":%q,"at":%q}}`,
			time.Now().UTC().Format(time.RFC3339), installed, request().ID, result, message, time.Now().UTC().Format(time.RFC3339)))
	}

	refuse("install", "-version", "1.2.0") // nothing is offered, no helper
	helper(`,"state":"idle"`)
	must("check")
	if r := request(); r.Action != "check" {
		t.Fatalf("%+v", r)
	}
	helper(offered + `,"request_id":"` + request().ID + `"`)
	refuse("not-offered", "-version", "1.2.0")
	must("not-offered", "-version", "1.0.0")
	if r := request(); r.Action != "check" {
		t.Fatalf("a refused form wrote a request: %+v", r)
	}
	must("install", "-version", "1.2.0")
	if r := request(); r.Action != "update" || r.Version != "1.2.0" {
		t.Fatalf("%+v", r)
	}
	refuse("result", "-want", "ok", "-version", "1.2.0", "-installed", "1.1.0") // still waiting

	done("ok", "Aktualizováno na 1.2.0.", "1.2.0")
	must("result", "-want", "ok", "-version", "1.2.0", "-installed", "1.2.0")
	for _, wrong := range [][]string{
		{"-want", "rolled_back", "-version", "1.2.0", "-installed", "1.2.0"},
		{"-want", "ok", "-version", "1.3.0", "-installed", "1.2.0"},
		{"-want", "ok", "-version", "1.2.0", "-installed", "1.1.0"},
		{"-want", "ok", "-version", "1.2.0", "-installed", "1.2.0", "-message", "něco jiného"},
	} {
		refuse(append([]string{"result"}, wrong...)...)
	}
	done("refused", "Podpis vydání nesouhlasí, nic se neinstalovalo.", "1.1.0")
	must("result", "-want", "refused", "-version", "1.2.0", "-installed", "1.1.0", "-message", "Podpis vydání nesouhlasí")
	done("rolled_back", "Vrátili jsme.", "1.1.0")
	must("result", "-want", "rolled_back", "-version", "1.2.0", "-installed", "1.1.0")

	choice := func(want string) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(host, "update.json"))
		if err != nil || !strings.Contains(string(raw), want) {
			t.Fatal(string(raw), err)
		}
	}
	must("mode", "-mode", "auto", "-from", "01:00", "-to", "05:00")
	choice(`"auto"`)
	must("mode", "-mode", "auto", "-from", "02:00", "-to", "05:00") // already on
	must("mode", "-mode", "manual")
	choice(`"manual"`)
}
