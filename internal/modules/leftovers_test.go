package modules_test

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"familyhub/internal/core"
	"familyhub/internal/digest"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/modules"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/panel"
	"familyhub/internal/todo"
)

// An installation that had a module which was since removed (the energy
// assistant) still holds its switch, grants, publications, records, reminders
// and digest choices. Nothing of it fails and nothing of it is shown.
func TestLeftoversOfARemovedModule(t *testing.T) {
	ctx := context.Background()
	w := famtest.New(t, modules.Catalog)
	famtest.Do[any](w, "adam", "digest_settings_set", args{"enabled": true, "time": "07:00", "sections": []string{"tasks"}})
	famtest.Do[any](w, "bara", "digest_settings_set", args{"enabled": true, "time": "07:00", "sections": []string{"tasks"}})
	task := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Spustit pračku", "space": "family"})

	exec := func(sql string, a ...any) {
		t.Helper()
		_, err := w.Pool.Exec(ctx, sql, a...)
		w.Must(err)
	}
	var old string
	w.Must(w.Pool.QueryRow(ctx, `INSERT INTO objects SELECT (jsonb_populate_record(o, jsonb_build_object(
		'id', gen_random_uuid(), 'kind', 'appliance', 'module', 'energy', 'title', 'Stará myčka', 'words', o.words))).*
		FROM objects o WHERE o.id=$1 RETURNING id::text`, task.ID).Scan(&old))
	exec(`INSERT INTO energy_appliances(object_id,profile) VALUES($1,'[{"minutes":60,"kw":1}]')`, old)
	exec(`INSERT INTO object_links(from_id,to_id,relation,created_at) VALUES($1,$2,'about',now())`, task.ID, old)
	exec(`UPDATE settings SET value=value||'{"energy":true}' WHERE key='modules'`)
	exec(`UPDATE principals SET allowed_tools=ARRAY['energy_status','record_find','digest_get','digest_settings_set','notice_list','todo_list'] WHERE id=$1`, w.IDs["bara"].Principal.ID)
	w.IDs["bara"].Principal.AllowedTools = []string{"energy_status", "record_find", "digest_get", "digest_settings_set", "notice_list", "todo_list"}
	w.Publish("panel", "energy")
	exec(`UPDATE digest_settings SET sections=ARRAY['energy','tasks'] WHERE principal_id=$1`, w.IDs["adam"].Principal.ID)
	exec(`UPDATE digest_settings SET sections=ARRAY['energy'] WHERE principal_id=$1`, w.IDs["bara"].Principal.ID)
	exec(`INSERT INTO notices(object_id,principal_id,kind,occurrence,key,at,exact,state,created_at) VALUES($1,$2,'appliance','','0',$3,true,'planned',$3)`,
		old, w.IDs["adam"].Principal.ID, w.Clock())
	exec(`INSERT INTO jobs(name,next_run) VALUES('energy.follow',$1)`, w.Clock())

	w.SetClock("2026-12-31 07:00")
	w.Must((&notify.Worker{Runner: w.Runner}).Tick(ctx))

	shows := func(what string, v any) {
		t.Helper()
		raw, err := json.Marshal(v)
		w.Must(err)
		for _, s := range []string{"Stará myčka", old, "energy", "appliance", "Energie"} {
			if strings.Contains(string(raw), s) {
				t.Errorf("%s shows %q: %s", what, s, raw)
			}
		}
	}
	shows("search", famtest.Do[any](w, "adam", "record_find", args{"query": "Stará myčka"}))
	w.Refused("adam", "record_history", args{"id": old}, domain.ErrNotFound)
	w.Refused("adam", "record_files", args{"id": old}, domain.ErrNotFound)
	shows("digest", famtest.Do[digest.Digest](w, "adam", "digest_get", args{}))
	saved := famtest.Do[digest.Saved](w, "adam", "digest_settings_get", nil)
	if !slices.Equal(saved.Sections, []string{"tasks"}) {
		t.Error("sections:", saved.Sections)
	}
	shows("digest settings", saved)
	famtest.Do[any](w, "bara", "digest_get", args{})
	shows("saving the digest", famtest.Do[any](w, "bara", "digest_settings_set", args{"time": "08:00"}))
	shows("inbox", famtest.Do[notify.Inbox](w, "adam", "notice_list", nil))
	if got := famtest.Do[notify.Inbox](w, "bara", "notice_list", nil); len(got.Items) != 0 {
		t.Errorf("a digest of no section was sent: %+v", got.Items)
	}
	shows("panel", famtest.Do[panel.Summary](w, "panel", "panel_summary", nil))
	shows("task", famtest.Do[any](w, "adam", "todo_get", args{"id": task.ID}))
	shows("tasks about it", famtest.Do[any](w, "adam", "todo_list", args{"about": old}))
	for _, o := range w.Runner.Offered(ctx, w.IDs["bara"]) {
		if o.Module != "" && !domain.KnownModule(o.Module) || strings.HasPrefix(o.Name, "energy") {
			t.Error("offered:", o.Name)
		}
	}
	w.Must(w.Runner.Reading(ctx, w.IDs["adam"], func(c *ops.Call) error {
		linked, err := core.Linked(ctx, c, task.ID, "")
		shows("linked", linked)
		return err
	}))
	var export bytes.Buffer
	w.Must(core.Export(ctx, w.Runner, w.IDs["adam"], &export))
	for _, s := range []string{"Stará myčka", old, "appliance"} {
		if strings.Contains(export.String(), s) {
			t.Errorf("export shows %q", s)
		}
	}
	switched(w, "todo", false)
	switched(w, "todo", true)
	if w.Runner.ModulesOn(ctx)["energy"] {
		t.Error("the removed module is on")
	}
}
