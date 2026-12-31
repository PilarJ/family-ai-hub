package todo_test

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"familyhub/internal/core"
	"familyhub/internal/famtest"
	"familyhub/internal/modules"
	"familyhub/internal/todo"
)

// The rule of a repeating task is data of the household: without its series an
// export says when a chore is due but not that it repeats.
func TestExportHasTheSeries(t *testing.T) {
	w := famtest.New(t, modules.Catalog)
	made := famtest.Do[todo.Todo](w, "adam", "todo_create", famtest.Args{"title": "Zalít kytky", "space": "private:adam",
		"due": "2026-12-31", "repeat": famtest.Args{"freq": "daily"}})
	export := func(who string) string {
		var out bytes.Buffer
		w.Must(core.Export(context.Background(), w.Runner, w.IDs[who], &out))
		return out.String()
	}
	mine := export("adam")
	if !strings.Contains(mine, `"kind":"todo_series"`) || !strings.Contains(mine, `"series_id":"`+made.SeriesID+`"`) {
		t.Errorf("the series or the link to it is missing: %.600s", mine)
	}
	for _, who := range []string{"bara", "dite", "hlas"} {
		if strings.Contains(export(who), made.SeriesID) {
			t.Errorf("%s exports a foreign series", who)
		}
	}
}
