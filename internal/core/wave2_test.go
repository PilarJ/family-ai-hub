package core_test

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	"familyhub/internal/audit"
	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/ops"
)

func init() {
	core.Register(core.Kind{Name: "guarded", Module: domain.ModTodo, Label: "Hlídaný", Table: "todos", URL: "/samples/", Tool: "sample_get",
		See: func(_ context.Context, c *ops.Call, _ string) (bool, error) {
			return c.ID.Principal.Name == "adam", nil
		},
		Export: func(_ context.Context, _ *ops.Call, row map[string]any) {
			row["note"] = "upraveno"
		}})
}

type revoking struct {
	bytes.Buffer
	revoke func()
}

func (r *revoking) Write(p []byte) (int, error) {
	if r.revoke != nil {
		r.revoke()
		r.revoke = nil
	}
	return r.Buffer.Write(p)
}

// Rights taken away during a long export stop the rest of it.
func TestExportStopsWithTheRight(t *testing.T) {
	w := famtest.New(t, catalog)
	_, err := w.Pool.Exec(ctx, `INSERT INTO objects(space_id,author_id,kind,module,title,created_at,updated_at)
		SELECT $1,$2,'sample','todo','Vzorek '||i,now(),now() FROM generate_series(1,250) i`, w.Spaces["family"], w.IDs["adam"].Principal.ID)
	w.Must(err)
	var all bytes.Buffer
	w.Must(core.Export(ctx, w.Runner, w.IDs["bara"], &all))
	seen := map[string]bool{}
	for _, l := range strings.Split(strings.TrimSpace(all.String()), "\n") {
		seen[l] = true
	}
	if len(seen) != 250 {
		t.Fatalf("%d records", len(seen))
	}
	out := &revoking{revoke: func() {
		_, err := w.Pool.Exec(ctx, `UPDATE memberships SET revoked_at=now() WHERE principal_id=$1`, w.IDs["bara"].Principal.ID)
		w.Must(err)
	}}
	w.Must(core.Export(ctx, w.Runner, w.IDs["bara"], out))
	if n := strings.Count(out.String(), "\n"); n == 0 || n > 100 {
		t.Errorf("%d records after the right was taken away", n)
	}
}

// A kind may narrow who sees a record and what of it is exported.
func TestKindRules(t *testing.T) {
	w := famtest.New(t, catalog)
	var id string
	w.Must(w.Pool.QueryRow(ctx, `INSERT INTO objects(space_id,author_id,kind,module,title,words,created_at,updated_at)
		VALUES($1,$2,'guarded','todo','Odměna','odměna',now(),now()) RETURNING id`, w.Spaces["family"], w.IDs["adam"].Principal.ID).Scan(&id))
	_, err := w.Pool.Exec(ctx, `INSERT INTO todos(object_id,note,tz) VALUES($1,'tajné','Europe/Prague')`, id)
	w.Must(err)
	for who, want := range map[string]bool{"adam": true, "bara": false} {
		var out bytes.Buffer
		w.Must(core.Export(ctx, w.Runner, w.IDs[who], &out))
		if strings.Contains(out.String(), id) != want || strings.Contains(out.String(), "tajné") || strings.Contains(out.String(), "upraveno") != want {
			t.Errorf("%s exports %s", who, out.String())
		}
		if n := len(famtest.Do[found](w, who, "record_find", famtest.Args{"query": "odměna"}).Items); (n == 1) != want {
			t.Errorf("%s finds %d", who, n)
		}
		if _, err := famtest.Try[any](w, who, "record_history", famtest.Args{"id": id}); (err == nil) != want {
			t.Errorf("%s reads the history: %v", who, err)
		}
	}
}

// Who opened a file that is gone now, with a record they no longer see, does
// not see even their own event.
func TestAuditOfADeletedFile(t *testing.T) {
	w := famtest.New(t, catalog)
	o := famtest.Do[core.Object](w, "adam", "sample_create", famtest.Args{"title": "Doklad", "space": "family"})
	within := func(who string, fn func(c *ops.Call) error) {
		w.Must(w.Runner.Within(ctx, w.IDs[who], "record_files", "file.use", ops.Change, fn))
	}
	var file string
	within("adam", func(c *ops.Call) error {
		o, err := core.LockWritable(ctx, c, "", o.ID, 0)
		if err != nil {
			return err
		}
		f, err := core.AddFile(ctx, c, o, "photo", "foto.jpg", photo(t))
		file = f.ID
		return err
	})
	within("bara", func(c *ops.Call) error { _, _, err := core.OpenFile(ctx, c, file, false); return err })
	within("adam", func(c *ops.Call) error { _, err := core.DeleteFile(ctx, c, file); return err })
	events := func() string {
		list, err := audit.List(ctx, w.Pool, w.IDs["bara"], func(string) bool { return true }, false, 100)
		w.Must(err)
		return fmt.Sprint(list)
	}
	if !strings.Contains(events(), file) {
		t.Fatal("bara does not see the event of a record that is still visible")
	}
	_, err := w.Pool.Exec(ctx, `UPDATE objects SET space_id=$2 WHERE id=$1`, o.ID, w.Spaces["private:adam"])
	w.Must(err)
	if strings.Contains(events(), file) {
		t.Error("the event of a deleted file of a hidden record")
	}
}
