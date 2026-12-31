package web

import (
	"archive/zip"
	"bytes"
	"image"
	"image/jpeg"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
)

func init() {
	for _, p := range []string{"/album/moments", "/album/moments/{id}", "/album/moments/{id}/remind", "/album/moments/{id}/add",
		"/album/moments/{id}/delete", "/album/albums", "/album/albums/{id}", "/album/albums/{id}/add", "/album/albums/{id}/remove"} {
		unconfirmed[p] = "content"
	}
}

func TestAlbumPages(t *testing.T) {
	a, w := moduleApp(t)
	var pic bytes.Buffer
	if err := jpeg.Encode(&pic, image.NewRGBA(image.Rect(0, 0, 30, 20)), nil); err != nil {
		t.Fatal(err)
	}
	a.status(a.get("adam", "/album"), http.StatusOK)
	// Two photographs from a phone with the moment itself.
	page := a.upload("adam", "/album/moments", "file", map[string][]byte{"a.jpg": pic.Bytes(), "b.jpg": pic.Bytes()},
		"request_id", "k1", "title", "Vymyšlený výlet", "date", "2016-12-30", "space", "family", "people", "Eva, Ota")
	page = strings.Split(page, "?")[0]
	body := a.status(a.get("adam", page), http.StatusOK)
	if strings.Count(body, "/preview") != 2 || !strings.Contains(body, "Eva") {
		t.Errorf("moment page: %d previews", strings.Count(body, "/preview"))
	}
	if !strings.Contains(a.status(a.get("adam", "/today"), http.StatusOK), "Vymyšlený výlet") {
		t.Error("no card of this day")
	}
	if !strings.Contains(a.status(a.get("bara", "/album"), http.StatusOK), "Vymyšlený výlet") {
		t.Error("the family does not see it")
	}
	a.status(a.get("cizi", page), http.StatusNotFound)

	res := a.post("adam", "/album/albums", "request_id", "k2", "title", "Zima", "description", "", "space", "family")
	a.status(res, http.StatusSeeOther)
	albumURL := strings.Split(res.Header().Get("Location"), "?")[0]
	var momentID string
	w.Must(w.Pool.QueryRow(t.Context(), `SELECT id::text FROM objects WHERE kind='moment'`).Scan(&momentID))
	a.status(a.post("adam", albumURL+"/add", "moment_id", momentID), http.StatusSeeOther)
	a.status(a.post("adam", page+"/add", "album", strings.TrimPrefix(albumURL, "/album/albums/")), http.StatusSeeOther)
	if body := a.status(a.get("bara", albumURL), http.StatusOK); !strings.Contains(body, "Vymyšlený výlet") {
		t.Error("album page")
	}
	a.status(a.post("dite", albumURL+"/remove", "moment_id", momentID), http.StatusForbidden)
	a.status(a.post("adam", albumURL+"/remove", "moment_id", momentID), http.StatusSeeOther)
	a.status(a.post("adam", albumURL, "version", "0", "title", "Zima 2026", "description", "x", "space", "family", "was_space", "family"), http.StatusSeeOther)
	a.status(a.post("adam", page+"/remind", "remind", "1"), http.StatusSeeOther)
	a.status(a.post("adam", page, "version", "0", "title", "Vymyšlený výlet", "date", "2016-12-30", "place", "Chata", "people", "Eva",
		"tags", "", "note", "", "space", "family", "was_space", "family"), http.StatusSeeOther)

	export := a.get("bara", "/album/export")
	a.status(export, http.StatusOK)
	if export.Header().Get("Content-Type") != "application/zip" {
		t.Error(export.Header())
	}
	z, err := zip.NewReader(bytes.NewReader(export.Body.Bytes()), int64(export.Body.Len()))
	w.Must(err)
	if len(z.File) != 3 {
		t.Errorf("%d files", len(z.File))
	}
	a.status(a.get("cizi", "/album/export?album="+strings.TrimPrefix(albumURL, "/album/albums/")), http.StatusNotFound)

	a.status(a.post("adam", page+"/delete", "version", "0"), http.StatusBadRequest)
	a.status(a.post("adam", page+"/delete", "version", "0", "sure", "1"), http.StatusSeeOther)
	a.status(a.get("adam", page), http.StatusNotFound)
}

// A form sent twice adds its photographs once; a server that fell between the
// moment and the photographs adds them when the form comes again.
func TestPhotographsAreAddedOnce(t *testing.T) {
	a, w := moduleApp(t)
	var pic bytes.Buffer
	if err := jpeg.Encode(&pic, image.NewRGBA(image.Rect(0, 0, 30, 20)), nil); err != nil {
		t.Fatal(err)
	}
	pics := map[string][]byte{"a.jpg": pic.Bytes(), "b.jpg": pic.Bytes()}
	form := func(key string) []string {
		return []string{"request_id", key, "title", "Vymyšlený výlet", "date", "2016-12-30", "space", "family"}
	}
	count := func(table string) (n int) {
		w.Must(w.Pool.QueryRow(t.Context(), `SELECT count(*) FROM `+table).Scan(&n))
		return n
	}
	first := a.upload("adam", "/album/moments", "file", pics, form("k1")...)
	if again := a.upload("adam", "/album/moments", "file", pics, form("k1")...); again != first {
		t.Errorf("another answer: %s, %s", first, again)
	}
	if count("files") != 2 {
		t.Fatalf("sent twice: %d photographs", count("files"))
	}

	// The photographs cannot be stored: the moment alone is left behind.
	key := w.Runner.Env.FilesKey
	w.Runner.Env.FilesKey = nil
	var b bytes.Buffer
	m := multipart.NewWriter(&b)
	for kv := form("k2"); len(kv) > 0; kv = kv[2:] {
		_ = m.WriteField(kv[0], kv[1])
	}
	p, err := m.CreateFormFile("file", "a.jpg")
	w.Must(err)
	_, _ = p.Write(pic.Bytes())
	w.Must(m.Close())
	broken := a.do("adam", http.MethodPost, "/album/moments", bytes.NewReader(b.Bytes()), "Content-Type", m.FormDataContentType())
	if broken.Code < 400 {
		t.Fatalf("status %d", broken.Code)
	}
	w.Runner.Env.FilesKey = key
	a.status(a.do("adam", http.MethodPost, "/album/moments", bytes.NewReader(b.Bytes()), "Content-Type", m.FormDataContentType()), http.StatusSeeOther)
	if count("files") != 3 {
		t.Errorf("after the fall: %d photographs", count("files"))
	}

	// The same for a file added to a record.
	record := "/records/" + strings.Split(strings.TrimPrefix(first, "/album/moments/"), "?")[0] + "/files"
	one := map[string][]byte{"c.jpg": pic.Bytes()}
	a.upload("adam", record, "file", one, "role", "photo", "request_id", "f1")
	a.upload("adam", record, "file", one, "role", "photo", "request_id", "f1")
	if count("files") != 4 {
		t.Errorf("a file sent twice: %d", count("files"))
	}
	a.upload("adam", record, "file", one, "role", "photo", "request_id", "f2")
	if count("files") != 5 {
		t.Errorf("another form: %d", count("files"))
	}
}
