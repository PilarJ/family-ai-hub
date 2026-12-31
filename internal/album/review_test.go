package album_test

import (
	"archive/zip"
	"bytes"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"familyhub/internal/album"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/memory"
)

func TestAnniversaryKeepsLocalTimeAndOccurrence(t *testing.T) {
	w := famtest.New(t, catalog)
	m := moment(w, "adam", args{"title": "Výlet", "date": "2020-03-28", "remind": true})
	stored := func() (out []string) {
		rows, err := w.Pool.Query(ctx, `SELECT occurrence, at FROM notices WHERE object_id=$1 ORDER BY at`, m.ID)
		w.Must(err)
		defer rows.Close()
		for rows.Next() {
			var occurrence string
			var at time.Time
			w.Must(rows.Scan(&occurrence, &at))
			out = append(out, occurrence+" "+at.In(famtest.Prague).Format("2006-01-02 15:04"))
		}
		w.Must(rows.Err())
		return out
	}
	first := "2027 2027-03-28 09:00"
	if got := stored(); !slices.Equal(got, []string{first}) {
		t.Fatalf("%q", got)
	}
	// The Hub was off: the next year is planned beside the due one, not over it.
	tick(w)
	w.SetClock("2027-03-30 10:00")
	tick(w)
	if got := stored(); !slices.Equal(got, []string{first, "2028 2028-03-28 09:00"}) {
		t.Errorf("%q", got)
	}
}

// onFirstWrite runs a change once the first bytes have reached the client.
type onFirstWrite struct {
	bytes.Buffer
	then func()
}

func (o *onFirstWrite) Write(p []byte) (int, error) {
	n, err := o.Buffer.Write(p)
	if f := o.then; f != nil {
		o.then = nil
		f()
	}
	return n, err
}

func TestExportFailsWhenRightsChangeMeanwhile(t *testing.T) {
	w := famtest.New(t, catalog)
	kept := moment(w, "adam", args{"title": "Zůstává", "date": "2020-01-01", "space": "family"})
	gone := moment(w, "adam", args{"title": "Schovaná", "date": "2021-01-01", "place": "Tajné místo", "space": "family"})
	addPhoto(w, "adam", kept.ID, gps(t))
	addPhoto(w, "adam", gone.ID, gps(t))
	a := famtest.Do[album.Album](w, "adam", "album_create", args{"title": "Léto", "space": "family"})
	for _, id := range []string{kept.ID, gone.ID} {
		famtest.Do[album.Album](w, "adam", "album_add", args{"id": a.ID, "moment_id": id})
	}
	// Newest first: gone is written first, kept after it.
	for _, c := range []struct {
		name, hide    string
		beforeAnyFile bool
	}{{"before its file", gone.ID, true}, {"after its file was sent", gone.ID, false}, {"before the next file", kept.ID, false}} {
		for _, albumID := range []string{"", a.ID} {
			out := &onFirstWrite{}
			hide := func() {
				famtest.Do[album.Moment](w, "adam", "moment_update", args{"id": c.hide, "space": "private"})
			}
			err := album.Export(ctx, w.Runner, w.IDs["bara"], albumID, func() io.Writer {
				if c.beforeAnyFile {
					hide()
				} else {
					out.then = hide
				}
				return out
			})
			if err == nil || bytes.Contains(out.Bytes(), []byte("metadata.json")) {
				t.Errorf("%s %q: %v", c.name, albumID, err)
			}
			if _, err := zip.NewReader(bytes.NewReader(out.Bytes()), int64(out.Len())); err == nil {
				t.Errorf("%s %q: the archive looks complete", c.name, albumID)
			}
			if c.hide == kept.ID && bytes.Contains(out.Bytes(), []byte("photos/"+kept.ID)) {
				t.Errorf("%q: a hidden original was sent", albumID)
			}
			famtest.Do[album.Moment](w, "adam", "moment_update", args{"id": c.hide, "space": "family"})
		}
	}
}

func TestAlbumAndMomentRightsAreSeparate(t *testing.T) {
	w := famtest.New(t, catalog)
	m := moment(w, "adam", args{"title": "Výlet na hrad", "date": "2020-07-14", "space": "family"})
	note, err := memory.New(w.Pool).Save(ctx, w.IDs["adam"], domain.MemoryInput{Text: "Poznámka k výletu", Space: "family"})
	w.Must(err)
	a := famtest.Do[album.Album](w, "adam", "album_create", args{"title": "Léto", "description": "Popis alba", "space": "family"})
	famtest.Do[album.Album](w, "adam", "album_add", args{"id": a.ID, "moment_id": m.ID})
	famtest.Do[album.Album](w, "adam", "album_add", args{"id": a.ID, "memory_id": note.ID})
	allow := func(tools ...string) {
		t.Helper()
		_, err := w.Pool.Exec(ctx, `UPDATE principals SET allowed_tools=$2 WHERE id=$1`, w.IDs["bara"].Principal.ID, tools)
		w.Must(err)
		w.IDs["bara"].Principal.AllowedTools = tools
	}

	allow("whoami", "album_get", "album_list")
	got := famtest.Do[album.Album](w, "bara", "album_get", args{"id": a.ID})
	out := raw(t, got, famtest.Do[album.Albums](w, "bara", "album_list", nil))
	if got.Count != 0 || strings.Contains(out, "hrad") || strings.Contains(out, "Poznámka k") {
		t.Errorf("without moment_get: %s", out)
	}

	allow("whoami", "moment_get")
	for _, albumID := range []string{""} {
		var b bytes.Buffer
		w.Must(album.Export(ctx, w.Runner, w.IDs["bara"], albumID, func() io.Writer { return &b }))
		z, err := zip.NewReader(bytes.NewReader(b.Bytes()), int64(b.Len()))
		w.Must(err)
		r, err := z.Open("metadata.json")
		w.Must(err)
		meta, err := io.ReadAll(r)
		w.Must(err)
		if s := string(meta); strings.Contains(s, "Popis alba") || strings.Contains(s, "Léto") || !strings.Contains(s, "hrad") {
			t.Errorf("without album_get: %s", s)
		}
	}
	if err := album.Export(ctx, w.Runner, w.IDs["bara"], a.ID, func() io.Writer { t.Error("started"); return io.Discard }); err == nil {
		t.Error("exported an album without album_get")
	}
}
