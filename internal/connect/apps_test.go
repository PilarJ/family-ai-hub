package connect

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"familyhub/internal/apps"
)

func TestLocalAppsAreWantedStateForTheHelper(t *testing.T) {
	w := newWorld(t)
	dir := apps.Dir(t.TempDir())
	w.s.cfg.AppDir = dir
	owner := w.web("adam")
	in := AppInput{Definition: apps.Definition{Slug: "notes", Name: "Poznámky", Kind: "npm", Reference: "notes@1.0.0",
		Memory: "256M", CPUs: "0.5", Secrets: []string{"TOKEN"}}, Secrets: map[string]string{"TOKEN": "very-secret"}}

	for _, actor := range []string{"eva", "baruska"} {
		_, err := w.s.AddApp(ctx, w.web(actor), in)
		wantCode(t, err, "forbidden")
	}
	_, err := w.s.AddApp(ctx, w.ai("adam"), in)
	wantCode(t, err, "forbidden")
	missing := in
	missing.Secrets = map[string]string{"OTHER": "x"}
	_, err = w.s.AddApp(ctx, owner, missing)
	wantCode(t, err, "invalid_request")
	// An app server cannot be typed in by hand: it may use local addresses.
	_, err = w.s.AddServer(ctx, owner, ServerInput{Slug: "sneaky", Name: "x", Kind: "app", URL: "http://10.0.0.1/mcp", Auth: "none"})
	wantCode(t, err, "invalid_request")

	id, err := w.s.AddApp(ctx, owner, in)
	w.must(err)
	req, err := dir.Request()
	w.must(err)
	if len(req.Apps) != 1 || req.Apps[0].State != apps.StateRunning || req.Apps[0].Revision != 1 {
		t.Fatalf("%+v", req)
	}
	first, err := dir.Secrets(id)
	w.must(err)
	if first.Env["TOKEN"] != "very-secret" || first.BridgeKey == "" || first.ProxyKey == "" || first.InstallKey == "" {
		t.Fatalf("%+v", first)
	}
	var stored string
	w.must(w.pool.QueryRow(ctx, `SELECT definition::text || encode(sealed,'escape') FROM mcp_apps`).Scan(&stored))
	if strings.Contains(stored, "very-secret") || strings.Contains(stored, first.BridgeKey) {
		t.Fatal("secret in the clear")
	}
	list, err := w.s.Apps(ctx, owner)
	w.must(err)
	if len(list) != 1 || list[0].ServerID != id || list[0].Status.State != "" || list[0].Definition.Reference != "notes@1.0.0" {
		t.Fatalf("%+v", list)
	}
	// The gateway presents the bridge key of this app.
	server, err := w.s.server(ctx, id)
	w.must(err)
	auth, _, err := w.s.credential(ctx, server, owner.Principal.ID)
	w.must(err)
	if server.Kind != "app" || server.URL != "http://app-notes:8080/mcp" || auth.Token != first.BridgeKey {
		t.Fatalf("%+v %+v", server, auth)
	}

	// Once the helper has taken the secrets they are not written again.
	w.must(dir.RemoveSecrets(id))
	w.must(dir.SaveStatuses([]apps.Status{{ID: id, Slug: "notes", Revision: 1, State: apps.StateRunning, Pinned: "notes@1.0.0", LockHash: "abc"}}))
	w.must(w.s.Sweep(ctx))
	if _, err := dir.Secrets(id); err == nil {
		t.Fatal("secrets written again")
	}
	w.must(w.s.SetAppRunning(ctx, owner, id, false))
	req, _ = dir.Request()
	if req.Apps[0].State != apps.StateStopped || req.Apps[0].Revision != 1 || req.Apps[0].ID != id {
		t.Fatalf("%+v", req)
	}
	// Blocking the server stops its container, whatever the app was set to.
	w.must(w.s.SetAppRunning(ctx, owner, id, true))
	w.must(w.s.SetServerEnabled(ctx, owner, id, false))
	if req, _ = dir.Request(); req.Apps[0].State != apps.StateStopped {
		t.Fatalf("blocked but %+v", req)
	}
	w.must(w.s.SetServerEnabled(ctx, owner, id, true))
	if req, _ = dir.Request(); req.Apps[0].State != apps.StateRunning {
		t.Fatalf("unblocked but %+v", req)
	}
	w.must(w.s.SetAppRunning(ctx, owner, id, false))

	// An update is a new install; a secret not entered again is kept.
	next := in
	next.Definition.Reference, next.Secrets = "notes@2.0.0", nil
	w.must(w.s.UpdateApp(ctx, owner, id, next))
	req, _ = dir.Request()
	again, err := dir.Secrets(id)
	w.must(err)
	if req.Apps[0].Revision != 2 || again.Env["TOKEN"] != "very-secret" || again.BridgeKey != first.BridgeKey {
		t.Fatalf("%+v %+v", req, again)
	}
	other := next
	other.Definition.Slug = "renamed"
	wantCode(t, w.s.UpdateApp(ctx, owner, id, other), "invalid_request")

	// Removal waits for the helper.
	wantCode(t, w.s.RemoveServer(ctx, owner, id), "state_conflict")
	w.must(w.s.RemoveApp(ctx, owner, id, true))
	req, _ = dir.Request()
	if req.Apps[0].State != apps.StateRemoved || !req.Apps[0].RemoveData {
		t.Fatalf("%+v", req)
	}
	w.must(w.s.Sweep(ctx))
	if list, _ := w.s.Apps(ctx, owner); len(list) != 1 {
		t.Fatal("gone before the helper did it", list)
	}
	w.must(dir.SaveStatuses([]apps.Status{{ID: id, Slug: "notes", Revision: 2, State: apps.StateRemoved}}))
	w.must(w.s.Sweep(ctx))
	servers, err := w.s.Servers(ctx, owner)
	w.must(err)
	req, _ = dir.Request()
	if slices.ContainsFunc(servers, func(s Server) bool { return s.ID == id }) || len(req.Apps) != 0 {
		t.Fatal(servers, req)
	}
	// The same name again is another app with its own identity.
	next2, err := w.s.AddApp(ctx, owner, in)
	w.must(err)
	if next2 == id {
		t.Fatal("same identity")
	}
	if _, err := dir.Secrets(next2); err != nil {
		t.Fatal("no secrets for the new install", err)
	}
}

func TestAddingTooManyAppsIsRefused(t *testing.T) {
	w := newWorld(t)
	w.s.cfg.AppDir = apps.Dir(t.TempDir())
	owner := w.web("adam")
	add := func(i int) (string, error) {
		return w.s.AddApp(ctx, owner, AppInput{Definition: apps.Definition{Slug: fmt.Sprintf("a%d", i), Name: "a", Kind: apps.KindNPM,
			Reference: "notes@1.0.0", Memory: "256M", CPUs: "0.5"}})
	}
	var first string
	for i := range apps.MaxApps {
		id, err := add(i)
		w.must(err)
		if i == 0 {
			first = id
		}
	}
	_, err := add(apps.MaxApps)
	wantCode(t, err, "state_conflict")
	w.must(w.s.RemoveApp(ctx, owner, first, false))
	_, err = add(apps.MaxApps)
	w.must(err)
}

// What a restore after a compromise leaves of an app (scripts/hub.d/mcp.sh:
// invalidate_mcp): no stored values and no permissions. It runs again only when
// the owner enters them, and with new keys.
func TestAnAppWithoutStoredValuesNeedsTheOwner(t *testing.T) {
	w := newWorld(t)
	dir := apps.Dir(t.TempDir())
	w.s.cfg.AppDir = dir
	owner := w.web("adam")
	in := AppInput{Definition: apps.Definition{Slug: "notes", Name: "Notes", Kind: apps.KindNPM,
		Reference: "notes@1.0.0", Memory: "256M", CPUs: "0.5"}}
	id, err := w.s.AddApp(ctx, owner, in)
	w.must(err)
	keys := func() apps.Secrets {
		t.Helper()
		var sealed []byte
		w.must(w.pool.QueryRow(ctx, `SELECT sealed FROM mcp_apps WHERE server_id=$1`, id).Scan(&sealed))
		v, err := w.s.openSecrets(sealed, id)
		w.must(err)
		return v
	}
	before := keys()
	for _, q := range []string{`DELETE FROM mcp_accounts`, `UPDATE mcp_apps SET sealed=''::bytea, state='stopped'`,
		`UPDATE mcp_servers SET enabled=false`} {
		_, err = w.pool.Exec(ctx, q)
		w.must(err)
	}
	if err := w.s.SetAppRunning(ctx, owner, id, true); err == nil {
		t.Error("started without anything entered")
	}
	if _, err := dir.Secrets(id); err == nil {
		t.Error("handed over to the helper")
	}
	w.must(w.s.UpdateApp(ctx, owner, id, in))
	if after := keys(); after.BridgeKey == "" || after.BridgeKey == before.BridgeKey || after.ProxyKey == before.ProxyKey {
		t.Error("keys kept")
	}
}
