package core_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"slices"
	"strings"
	"sync"
	"testing"

	"familyhub/internal/audit"
	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/ops"
)

var ctx = context.Background()

type newIn struct {
	Title string `json:"title" desc:"Název."`
	Space string `json:"space,omitempty" desc:"Prostor."`
	In    string `json:"in,omitempty" desc:"Kontejner."`
	Quiet bool   `json:"quiet,omitempty" desc:"Citlivé."`
}
type editIn struct {
	ID      string `json:"id" desc:"ID."`
	Version int    `json:"version,omitempty" desc:"Verze."`
	Title   string `json:"title" desc:"Název."`
}
type getIn struct {
	ID string `json:"id" desc:"ID."`
}

var catalog = ops.NewCatalog(core.Ops(), []ops.Op{
	ops.Define(ops.Meta{Name: "sample_create", Route: "POST /v1/samples", Module: domain.ModTodo, Kind: ops.Create, Profiles: ops.People},
		func(ctx context.Context, c *ops.Call, in newIn) (core.Object, error) {
			return core.Insert(ctx, c, core.New{Kind: "sample", Space: in.Space, Container: in.In, Title: in.Title, Quiet: in.Quiet})
		}),
	ops.Define(ops.Meta{Name: "sample_update", Route: "PATCH /v1/samples/{id}", Module: domain.ModTodo, Kind: ops.Change, Profiles: ops.People},
		func(ctx context.Context, c *ops.Call, in editIn) (core.Object, error) {
			o, err := core.LockWritable(ctx, c, "sample", in.ID, in.Version)
			if err != nil {
				return o, err
			}
			return o, core.Update(ctx, c, &o, core.Change{Title: &in.Title}, "updated", nil)
		}),
	ops.Define(ops.Meta{Name: "sample_delete", Route: "DELETE /v1/samples/{id}", Module: domain.ModTodo, Kind: ops.Change, Profiles: ops.People},
		func(ctx context.Context, c *ops.Call, in getIn) (core.Object, error) {
			o, err := core.LockWritable(ctx, c, "sample", in.ID, 0)
			if err != nil {
				return o, err
			}
			return o, core.Delete(ctx, c, &o)
		}),
	ops.Define(ops.Meta{Name: "sample_get", Route: "GET /v1/samples/{id}", Module: domain.ModTodo, Kind: ops.Read, Profiles: ops.AllUse},
		func(ctx context.Context, c *ops.Call, in getIn) (core.Object, error) {
			return core.Load(ctx, c, "sample", in.ID)
		}),
})

func init() {
	core.Register(core.Kind{Name: "sample", Module: domain.ModTodo, Label: "Vzorek", URL: "/samples/", Tool: "sample_get"})
}

type found struct{ Items []domain.SearchHit }

func TestWhoSeesWhat(t *testing.T) {
	w := famtest.New(t, catalog)
	add := func(title, space string, quiet bool) string {
		return famtest.Do[core.Object](w, "adam", "sample_create", famtest.Args{"title": title, "space": space, "quiet": quiet}).ID
	}
	records := map[string]string{
		"private": add("Dárek soukromý", "", false), "parents": add("Dárek rodičů", "rodice", false),
		"family": add("Dárek rodinný", "family", false), "quiet": add("Dárek citlivý", "family", true),
	}
	see := func(who string, want ...string) {
		t.Helper()
		allowed := map[string]bool{}
		for _, k := range want {
			allowed[k] = true
		}
		for k, id := range records {
			_, err := famtest.Try[core.Object](w, who, "sample_get", famtest.Args{"id": id})
			if (err == nil) != allowed[k] {
				t.Errorf("%s reads %s: %v", who, k, err)
			}
		}
		if n := len(famtest.Do[found](w, who, "record_find", famtest.Args{"query": "dárek"}).Items); n != len(want) {
			t.Errorf("%s finds %d records, want %d", who, n, len(want))
		}
		hits, err := (core.Search{Runner: w.Runner}).Matches(ctx, w.IDs[who], domain.SearchQuery{Text: "darek"})
		if err != nil || len(hits) != len(want) {
			t.Errorf("%s quick search: %d hits, want %d (%v)", who, len(hits), len(want), err)
		}
		var out bytes.Buffer
		w.Must(core.Export(ctx, w.Runner, w.IDs[who], &out))
		if n := strings.Count(out.String(), "\n"); n != len(want) {
			t.Errorf("%s exports %d records, want %d", who, n, len(want))
		}
	}
	see("adam", "private", "parents", "family", "quiet")
	see("bara", "parents", "family", "quiet")
	see("dite", "family", "quiet")
	see("cizi")
	see("hlas") // nothing until published
	see("panel")
	w.Publish("panel", domain.ModTodo)
	see("panel", "family")
	see("hlas")

	// The parent space is refused to a child, and nobody writes where they only read.
	w.Refused("dite", "sample_create", famtest.Args{"title": "x", "space": "rodice"}, domain.ErrNotFound)
	w.Refused("dite", "sample_create", famtest.Args{"title": "x", "space": "family"}, domain.ErrForbidden)
	w.Refused("dite", "sample_update", famtest.Args{"id": records["family"], "title": "x"}, domain.ErrForbidden)
	w.Refused("bara", "sample_update", famtest.Args{"id": records["private"], "title": "x"}, domain.ErrNotFound)
	w.Refused("panel", "sample_create", famtest.Args{"title": "x"}, domain.ErrForbidden)

	// A deleted record is gone everywhere, its words too.
	famtest.Do[core.Object](w, "adam", "sample_delete", famtest.Args{"id": records["family"]})
	delete(records, "family")
	see("bara", "parents", "quiet")
	var words string
	w.Must(w.Pool.QueryRow(ctx, `SELECT title||words||search::text FROM objects WHERE deleted_at IS NOT NULL`).Scan(&words))
	if words != "" {
		t.Errorf("deleted record keeps %q", words)
	}
	// A quiet container hides what is in it.
	box := add("Krabice", "family", true)
	in := famtest.Do[core.Object](w, "adam", "sample_create", famtest.Args{"title": "Uvnitř", "in": box}).ID
	w.Refused("panel", "sample_get", famtest.Args{"id": in}, domain.ErrNotFound)

	// The owner's audit shows only what he could read himself.
	famtest.Do[core.Object](w, "bara", "sample_create", famtest.Args{"title": "Tajné Báry"})
	events, err := audit.List(ctx, w.Pool, w.IDs["adam"], w.IDs["adam"].CanUseTool, true, 500)
	w.Must(err)
	for _, e := range events {
		if e.PrincipalID == w.IDs["bara"].Principal.ID {
			t.Errorf("adam sees a private event of bara: %+v", e)
		}
	}
}

func TestRevokedGrantStopsAWaitingChange(t *testing.T) {
	w := famtest.New(t, catalog)
	o := famtest.Do[core.Object](w, "adam", "sample_create", famtest.Args{"title": "Plot", "space": "family"})
	_, err := w.Pool.Exec(ctx, `UPDATE memberships SET revoked_at=now() WHERE principal_id=$1 AND space_id=$2`, w.IDs["bara"].Principal.ID, w.Spaces["family"])
	w.Must(err)
	// bara's identity was read before the revocation.
	w.Refused("bara", "sample_update", famtest.Args{"id": o.ID, "title": "x"}, domain.ErrNotFound)
	w.Refused("bara", "sample_create", famtest.Args{"title": "x", "space": "family"}, domain.ErrNotFound)
}

func TestTwoEditorsAndRepeatedRequests(t *testing.T) {
	w := famtest.New(t, catalog)
	args := famtest.Args{"title": "Hřiště", "space": "family", "request_id": "r1"}
	var ids sync.Map
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			o, err := famtest.Try[core.Object](w, "adam", "sample_create", args)
			if err != nil {
				t.Error(err)
			}
			ids.Store(o.ID, true)
		})
	}
	wg.Wait()
	n, id := 0, ""
	ids.Range(func(k, _ any) bool { n++; id = k.(string); return true })
	if n != 1 {
		t.Fatalf("one request made %d records", n)
	}
	w.Refused("adam", "sample_create", famtest.Args{"title": "Jiné", "space": "family", "request_id": "r1"}, domain.ErrIdempotencyConflict)
	// The key belongs to its caller.
	if o := famtest.Do[core.Object](w, "bara", "sample_create", args); o.ID == id {
		t.Error("another person got the first one's record")
	}
	o := famtest.Do[core.Object](w, "bara", "sample_update", famtest.Args{"id": id, "version": 1, "title": "Pískoviště"})
	if o.Version != 2 {
		t.Errorf("version %d", o.Version)
	}
	w.Refused("adam", "sample_update", famtest.Args{"id": id, "version": 1, "title": "Houpačky"}, domain.ErrVersionConflict)
	h := famtest.Do[struct{ Items []core.HistoryItem }](w, "adam", "record_history", famtest.Args{"id": id})
	if len(h.Items) != 2 || h.Items[0].Who != "Bára" || h.Items[0].Action != "updated" {
		t.Errorf("history %+v", h.Items)
	}
}

func TestParametersAreChecked(t *testing.T) {
	w := famtest.New(t, catalog)
	for _, args := range []famtest.Args{
		{}, {"title": " "}, {"title": strings.Repeat("x", 501)}, {"title": "x", "user_id": "adam"}, {"title": 5}, {"title": "a\x00b"},
	} {
		w.Refused("adam", "sample_create", args, domain.ErrInvalid)
	}
	w.Refused("adam", "sample_get", famtest.Args{"id": "nic"}, domain.ErrNotFound)
	w.Must(w.Runner.SetModule(ctx, w.IDs["adam"], domain.ModTodo, false))
	w.Refused("adam", "sample_get", famtest.Args{"id": "nic"}, domain.ErrForbidden)
	if err := w.Runner.SetModule(ctx, w.IDs["bara"], domain.ModTodo, true); err == nil {
		t.Error("only the owner switches modules")
	}
}

// photo is a JPEG 40x20, left half red, marked as turned by 90 degrees and
// with a GPS-like text in its EXIF.
func photo(t *testing.T) []byte {
	img := image.NewRGBA(image.Rect(0, 0, 40, 20))
	for x := range 40 {
		for y := range 20 {
			img.Set(x, y, color.RGBA{B: 255, A: 255})
			if x < 20 {
				img.Set(x, y, color.RGBA{R: 255, A: 255})
			}
		}
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, nil); err != nil {
		t.Fatal(err)
	}
	exif := append([]byte("Exif\x00\x00MM\x00\x2a\x00\x00\x00\x08\x00\x01\x01\x12\x00\x03\x00\x00\x00\x01\x00\x06\x00\x00"), []byte("GPS 50.0755N 14.4378E")...)
	app1 := binary.BigEndian.AppendUint16([]byte{0xff, 0xe1}, uint16(len(exif)+2))
	return slices.Concat(b.Bytes()[:2], app1, exif, b.Bytes()[2:])
}

func TestFiles(t *testing.T) {
	w := famtest.New(t, catalog)
	o := famtest.Do[core.Object](w, "adam", "sample_create", famtest.Args{"title": "Auto", "space": "family"})
	pic := photo(t)
	var f core.File
	add := func(who string) error {
		return w.Runner.Within(ctx, w.IDs[who], "record_files", "file.add", ops.Change, func(c *ops.Call) error {
			o, err := core.LockWritable(ctx, c, "", o.ID, 0)
			if err == nil {
				f, err = core.AddFile(ctx, c, o, "photo", `C:\foto\..\technicky prukaz.jpg`, pic)
			}
			return err
		})
	}
	w.Must(add("adam"))
	if add("dite") == nil || add("cizi") == nil {
		t.Error("only who may write adds files")
	}
	if f.Filename != "technicky prukaz.jpg" || f.ContentType != "image/jpeg" || !f.Preview {
		t.Errorf("%+v", f)
	}
	open := func(who string, preview bool) (data []byte, err error) {
		err = w.Runner.Within(ctx, w.IDs[who], "record_files", "file.open", ops.Change, func(c *ops.Call) (err error) {
			_, data, err = core.OpenFile(ctx, c, f.ID, preview)
			return err
		})
		return data, err
	}
	if got, err := open("bara", false); err != nil || !bytes.Equal(got, pic) {
		t.Error("the original changed", err)
	}
	small, err := open("bara", true)
	w.Must(err)
	img, _, err := image.Decode(bytes.NewReader(small))
	w.Must(err)
	if b := img.Bounds(); b.Dx() != 20 || b.Dy() != 40 || bytes.Contains(small, []byte("GPS")) {
		t.Errorf("preview %v, metadata %v", b, bytes.Contains(small, []byte("GPS")))
	}
	if r, _, b, _ := img.At(10, 5).RGBA(); r < b { // the left side is up after the turn
		t.Error("the preview is turned the wrong way")
	}
	if _, err := open("cizi", false); err == nil {
		t.Error("a stranger opened the file")
	}
	// Nothing readable is in the database, and a changed row is noticed.
	var raw []byte
	w.Must(w.Pool.QueryRow(ctx, `SELECT meta||data||preview FROM files`).Scan(&raw))
	if bytes.Contains(raw, []byte("prukaz")) || bytes.Contains(raw, []byte("GPS")) {
		t.Error("the file is readable in the database")
	}
	_, err = w.Pool.Exec(ctx, `UPDATE files SET data = set_byte(data, 40, 255 - get_byte(data, 40))`)
	w.Must(err)
	if _, err := open("adam", false); err == nil {
		t.Error("a damaged file was given out")
	}
	famtest.Do[core.Object](w, "adam", "sample_delete", famtest.Args{"id": o.ID})
	var n int
	w.Must(w.Pool.QueryRow(ctx, `SELECT count(*) FROM files`).Scan(&n))
	if n != 0 {
		t.Error("files stay after their record")
	}
}

// A file follows the right to read its record, whichever way it is asked for.
func TestFileNeedsTheToolOfItsRecord(t *testing.T) {
	w := famtest.New(t, catalog)
	o := famtest.Do[core.Object](w, "adam", "sample_create", famtest.Args{"title": "Doklad", "space": "family"})
	var file core.File
	in := func(kind ops.Kind, fn func(c *ops.Call) error) error {
		return w.Runner.Within(ctx, w.IDs["bara"], "record_files", "test", kind, fn)
	}
	add := func(c *ops.Call) (err error) {
		locked, err := core.LockWritable(ctx, c, "", o.ID, 0)
		if err == nil {
			file, err = core.AddFile(ctx, c, locked, "", "a.txt", []byte("obsah"))
		}
		return err
	}
	w.Must(in(ops.Change, add))
	w.IDs["bara"].Principal.AllowedTools = []string{"record_files"}
	for name, fn := range map[string]func(c *ops.Call) error{
		"add":    add,
		"open":   func(c *ops.Call) error { _, _, err := core.OpenFile(ctx, c, file.ID, false); return err },
		"delete": func(c *ops.Call) error { _, err := core.DeleteFile(ctx, c, file.ID); return err },
	} {
		if err := in(ops.Change, fn); domain.AsError(err).Code != domain.ErrNotFound.Code {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A restore asks whether the key it is about to leave in place opens the files
// of the backup.
func TestCheckFiles(t *testing.T) {
	w := famtest.New(t, catalog)
	key := w.Runner.Env.FilesKey
	check := func(key []byte) (int, error) { return core.CheckFiles(ctx, w.Pool, key) }
	if n, err := check(nil); n != 0 || err != nil {
		t.Fatalf("no files, no key: %d %v", n, err)
	}
	o := famtest.Do[core.Object](w, "adam", "sample_create", famtest.Args{"title": "Doklad", "space": "family"})
	w.Must(w.Runner.Within(ctx, w.IDs["adam"], "record_files", "file.add", ops.Change, func(c *ops.Call) error {
		locked, err := core.LockWritable(ctx, c, "", o.ID, 0)
		for _, name := range []string{"tajna-smlouva.txt", "b.txt"} {
			if err == nil {
				_, err = core.AddFile(ctx, c, locked, "", name, []byte("obsah smlouvy"))
			}
		}
		return err
	}))
	if n, err := check(key); n != 2 || err != nil {
		t.Fatalf("the right key: %d %v", n, err)
	}
	for name, other := range map[string][]byte{"another key": bytes.Repeat([]byte{7}, 32), "no key": nil, "short key": key[:8]} {
		_, err := check(other)
		if err == nil || strings.Contains(err.Error(), "smlouv") {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A readable name does not vouch for the content.
	_, err := w.Pool.Exec(ctx, `UPDATE files SET data = set_byte(data, 20, 255 - get_byte(data, 20))`)
	w.Must(err)
	if _, err := check(key); err == nil {
		t.Error("damaged content passed")
	}
}
