package core_test

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"familyhub/internal/core"
	"familyhub/internal/famtest"
	"familyhub/internal/modules"
	"familyhub/internal/todo"
)

// What a person writes is exported as written: an ID in it says nothing about
// whether such a record exists.
func TestExportLeavesTextAlone(t *testing.T) {
	w := famtest.New(t, modules.Catalog)
	hidden := famtest.Do[todo.Todo](w, "bara", "todo_create", famtest.Args{"title": "Tajný dárek"}).ID
	const unknown = "11111111-2222-3333-4444-555555555555"
	famtest.Do[todo.Todo](w, "adam", "todo_create", famtest.Args{"title": "Poznámka", "note": hidden})
	famtest.Do[todo.Todo](w, "adam", "todo_create", famtest.Args{"title": "Jiná", "note": unknown})
	var out bytes.Buffer
	w.Must(core.Export(ctx, w.Runner, w.IDs["adam"], &out))
	for _, id := range []string{hidden, unknown} {
		if !strings.Contains(out.String(), `"note":"`+id+`"`) {
			t.Errorf("note %s is gone: %s", id, out.String())
		}
	}
}

// F7: a JSON column is cleaned where it really points to a record; what people
// wrote elsewhere in it stays.
func TestExportCleansOnlyReferencesInJSON(t *testing.T) {
	w := famtest.New(t, modules.Catalog)
	hidden := famtest.Do[todo.Todo](w, "bara", "todo_create", famtest.Args{"title": "Tajný dárek"}).ID
	const unknown = "11111111-2222-3333-4444-555555555555"
	famtest.Do[core.Object](w, "adam", "recipe_create", famtest.Args{"name": "Recept", "portions": 1, "space": "family",
		"ingredients": []famtest.Args{{"name": "a", "contains": []string{hidden, unknown}}}})
	car := famtest.Do[core.Object](w, "adam", "asset_create", famtest.Args{"type": "car", "name": "Auto", "space": "family"}).ID
	famtest.Do[any](w, "adam", "maintenance_plan_create", famtest.Args{"asset": car, "work": "Olej", "every_months": 12})
	_, err := w.Pool.Exec(ctx, `UPDATE maintenance_plans SET state=state||jsonb_build_object('base_log',$1::text)`, hidden)
	w.Must(err)
	var out bytes.Buffer
	w.Must(core.Export(ctx, w.Runner, w.IDs["adam"], &out))
	if !strings.Contains(out.String(), `"contains":["`+hidden+`","`+unknown+`"]`) {
		t.Errorf("what was written is gone: %s", out.String())
	}
	if !strings.Contains(out.String(), `"base_log":null`) || strings.Contains(out.String(), `"base_log":"`+hidden) {
		t.Errorf("a hidden reference is exported: %s", out.String())
	}
}

// The export looks for references in the columns of type uuid and jsonb only.
// A new kind, or a new column of one, must not keep them anywhere else.
func TestEveryReferenceOfTheCatalogIsCleaned(t *testing.T) {
	w := famtest.New(t, modules.Catalog)
	// The structured columns somebody has looked at. Add one here only after
	// checking that no text of people in it could be taken for a reference.
	looked := []string{"energy_appliances.profile", "events.rule", "maintenance_plans.rule", "maintenance_plans.state",
		"recipes.ingredients", "service_logs.plan_before", "subs.history", "subs.pauses", "subs.period", "subs.prices",
		"todo_series.after_done", "todo_series.rule", "todo_series.template"}
	written := []string{"service_logs.done_by"} // a name as people say it
	for _, k := range core.Kinds() {
		if k.Table == "" {
			continue
		}
		rows, err := w.Pool.Query(ctx, `SELECT attname::text, format_type(atttypid, atttypmod) FROM pg_attribute
			WHERE attrelid=to_regclass($1) AND attnum>0 AND NOT attisdropped`, k.Table)
		w.Must(err)
		var column, kind string
		for rows.Next() {
			w.Must(rows.Scan(&column, &kind))
			name := k.Table + "." + column
			if kind == "jsonb" && !slices.Contains(looked, name) {
				t.Errorf("%s: a structured column nobody has looked at", name)
			}
			reference := strings.HasSuffix(column, "_id") || strings.HasSuffix(column, "_ids") || strings.HasSuffix(column, "_by")
			if reference && strings.HasPrefix(kind, "text") && !slices.Contains(written, name) {
				t.Errorf("%s: a reference of type %s would be exported even when hidden", name, kind)
			}
		}
		w.Must(rows.Err())
	}
}

// H4: the template of a series names the record it is about; a member of the
// family does not learn the ID of a private one, however it was written.
func TestExportOfASeriesHidesWhatItIsAbout(t *testing.T) {
	w := famtest.New(t, modules.Catalog)
	private := famtest.Do[core.Object](w, "adam", "doc_create", famtest.Args{"type": "id", "title": "Pas"}).ID
	for _, about := range []string{private, strings.ToUpper(private)} {
		famtest.Do[todo.Todo](w, "adam", "todo_create", famtest.Args{"title": "Zkontrolovat", "space": "family",
			"due": "2027-01-02", "about": about, "repeat": famtest.Args{"freq": "monthly"}})
	}
	for who, sees := range map[string]bool{"bara": false, "adam": true} {
		var out bytes.Buffer
		w.Must(core.Export(ctx, w.Runner, w.IDs[who], &out))
		if !strings.Contains(out.String(), `"todo_series"`) {
			t.Fatalf("no series in the export of %s", who)
		}
		if got := strings.Contains(strings.ToLower(out.String()), private); got != sees {
			t.Errorf("%s gets the ID of the document: %v, %s", who, got, out.String())
		}
	}
}
