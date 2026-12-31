package album_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"slices"
	"strings"
	"testing"

	"familyhub/internal/agenda"
	"familyhub/internal/album"
	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/memory"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
)

var (
	ctx     = context.Background()
	catalog = ops.NewCatalog(core.Ops(), agenda.Ops(), notify.Ops(), album.Ops())
)

type args = famtest.Args

func tick(w *famtest.World) {
	w.T.Helper()
	w.Must((&notify.Worker{Runner: w.Runner}).Tick(ctx))
}

func sent(w *famtest.World, who string) []string {
	w.T.Helper()
	var out []string
	for _, n := range famtest.Do[notify.Inbox](w, who, "notice_list", nil).Items {
		if n.State == "sent" {
			out = append(out, n.Title+" | "+n.Body)
		}
	}
	return out
}

// gps is a photograph that says where it was taken.
func gps(t *testing.T) []byte {
	img := image.NewRGBA(image.Rect(0, 0, 40, 20))
	for x := range 40 {
		img.Set(x, 3, color.RGBA{200, 10, 10, 255})
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, nil); err != nil {
		t.Fatal(err)
	}
	exif := append([]byte("Exif\x00\x00MM\x00\x2a\x00\x00\x00\x08\x00\x00"), []byte("GPS 50.0000N 14.0000E")...)
	app1 := binary.BigEndian.AppendUint16([]byte{0xff, 0xe1}, uint16(len(exif)+2))
	return slices.Concat(b.Bytes()[:2], app1, exif, b.Bytes()[2:])
}

func addPhoto(w *famtest.World, who, momentID string, data []byte) string {
	w.T.Helper()
	var f core.File
	w.Must(w.Runner.Within(ctx, w.IDs[who], "record_files", "file.add", ops.Change, func(c *ops.Call) error {
		o, err := core.LockWritable(ctx, c, "", momentID, 0)
		if err == nil {
			f, err = core.AddFile(ctx, c, o, "photo", "vylet.jpg", data)
		}
		return err
	}))
	return f.ID
}

func open(w *famtest.World, who, fileID string, preview bool) (data []byte, err error) {
	err = w.Runner.Within(ctx, w.IDs[who], "moment_get", "file.open", ops.Change, func(c *ops.Call) (err error) {
		_, data, err = core.OpenFile(ctx, c, fileID, preview)
		return err
	})
	return data, err
}

func moment(w *famtest.World, who string, a args) album.Moment {
	w.T.Helper()
	return famtest.Do[album.Moment](w, who, "moment_create", a)
}

func raw(t *testing.T, v ...any) string {
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSharingAnAlbumSharesNothingElse(t *testing.T) {
	w := famtest.New(t, catalog)
	shared := moment(w, "adam", args{"title": "Výlet na hrad", "date": "2020-07-14", "space": "family"})
	secret := moment(w, "adam", args{"title": "Tajná oslava", "date": "2019-01-02", "people": []string{"Skrytá"}})
	cover := addPhoto(w, "adam", secret.ID, gps(t))
	addPhoto(w, "adam", shared.ID, gps(t))
	note, err := memory.New(w.Pool).Save(ctx, w.IDs["adam"], domain.MemoryInput{Text: "Soukromá poznámka o dárku"})
	w.Must(err)

	a := famtest.Do[album.Album](w, "adam", "album_create", args{"title": "Léto", "space": "family"})
	for _, item := range []args{{"moment_id": shared.ID}, {"moment_id": secret.ID}, {"memory_id": note.ID}} {
		item["id"] = a.ID
		famtest.Do[album.Album](w, "adam", "album_add", item)
	}
	if got := famtest.Do[album.Album](w, "adam", "album_get", args{"id": a.ID}); got.Count != 3 || got.Cover != cover || len(got.Notes) != 1 {
		t.Fatalf("author: %+v", got)
	}
	// Nor does the history or the version tell that hidden things were put in.
	history := raw(t, famtest.Do[any](w, "bara", "record_history", args{"id": a.ID}))
	if strings.Contains(history, "item.") || strings.Contains(history, secret.ID) || strings.Contains(history, note.ID) {
		t.Errorf("history: %s", history)
	}
	if got := famtest.Do[album.Album](w, "bara", "album_get", args{"id": a.ID}); got.Version != a.Version {
		t.Errorf("version %d", got.Version)
	}
	for _, who := range []string{"bara", "dite"} {
		got := famtest.Do[album.Album](w, who, "album_get", args{"id": a.ID})
		list := famtest.Do[album.Albums](w, who, "album_list", nil)
		out := raw(t, got, list, famtest.Do[album.List](w, who, "moment_list", nil))
		if got.Count != 1 || list.Items[0].Count != 1 || got.Cover == cover || got.Cover == "" || len(got.Notes) != 0 ||
			strings.Contains(out, "Tajná") || strings.Contains(out, "Soukromá") || strings.Contains(out, "Skrytá") || strings.Contains(out, cover) {
			t.Errorf("%s: %s", who, out)
		}
		w.Refused(who, "moment_get", args{"id": secret.ID}, domain.ErrNotFound)
		if _, err := open(w, who, cover, true); err == nil {
			t.Errorf("%s opened a hidden thumbnail", who)
		}
	}
	// A stranger sees neither the album nor anything of it; a child changes nothing.
	w.Refused("cizi", "album_get", args{"id": a.ID}, domain.ErrNotFound)
	if l := famtest.Do[album.Albums](w, "cizi", "album_list", nil); len(l.Items) != 0 {
		t.Errorf("stranger: %+v", l)
	}
	w.Refused("dite", "album_add", args{"id": a.ID, "moment_id": shared.ID}, domain.ErrForbidden)
	w.Refused("dite", "moment_delete", args{"id": shared.ID}, domain.ErrForbidden)
	// Another adult of the family cannot pull in or take out what they do not see.
	w.Refused("bara", "album_add", args{"id": a.ID, "moment_id": secret.ID}, domain.ErrNotFound)
	w.Refused("bara", "album_add", args{"id": a.ID, "memory_id": note.ID}, domain.ErrNotFound)
	w.Refused("bara", "album_remove", args{"id": a.ID, "moment_id": secret.ID}, domain.ErrNotFound)
	// Only the author takes the sharing back.
	w.Refused("bara", "album_update", args{"id": a.ID, "space": "private"}, domain.ErrForbidden)
	famtest.Do[album.Album](w, "adam", "album_update", args{"id": a.ID, "space": "private"})
	w.Refused("bara", "album_get", args{"id": a.ID}, domain.ErrNotFound)
	// The shared moment itself stays shared until its own sharing is taken back.
	famtest.Do[album.Moment](w, "bara", "moment_get", args{"id": shared.ID})
	famtest.Do[album.Moment](w, "adam", "moment_update", args{"id": shared.ID, "space": "private"})
	w.Refused("bara", "moment_get", args{"id": shared.ID}, domain.ErrNotFound)
}

func TestPanelAndVoice(t *testing.T) {
	w := famtest.New(t, catalog)
	m := moment(w, "adam", args{"title": "Moře", "date": "2016-12-30", "space": "family"})
	quiet := moment(w, "adam", args{"title": "Nemocnice", "date": "2016-12-30", "space": "family", "quiet": true})
	moment(w, "adam", args{"title": "Jen moje", "date": "2016-12-30"})
	photo := addPhoto(w, "adam", m.ID, gps(t))
	a := famtest.Do[album.Album](w, "adam", "album_create", args{"title": "Vše", "space": "family"})
	note, err := memory.New(w.Pool).Save(ctx, w.IDs["adam"], domain.MemoryInput{Text: "Poznámka pro rodinu", Space: "family", VoiceAllowed: true})
	w.Must(err)
	for _, item := range []args{{"moment_id": m.ID}, {"moment_id": quiet.ID}, {"memory_id": note.ID}} {
		item["id"] = a.ID
		famtest.Do[album.Album](w, "adam", "album_add", item)
	}
	for _, who := range []string{"panel", "hlas"} {
		if l := famtest.Do[album.List](w, who, "moment_list", nil); len(l.Items) != 0 {
			t.Errorf("%s before publishing: %+v", who, l)
		}
		w.Publish(who, domain.ModAlbum)
		got := famtest.Do[album.Album](w, who, "album_get", args{"id": a.ID})
		out := raw(t, got, famtest.Do[album.Day](w, who, "moments_on_this_day", nil), famtest.Do[album.Moment](w, who, "moment_get", args{"id": m.ID}))
		if got.Count != 1 || strings.Contains(out, "Nemocnice") || strings.Contains(out, "Jen moje") || strings.Contains(out, "Poznámka") ||
			strings.Contains(out, "vylet.jpg") || !strings.Contains(out, "Moře") {
			t.Errorf("%s: %s", who, out)
		}
		w.Refused(who, "moment_update", args{"id": m.ID, "remind": true}, domain.ErrForbidden)
	}
	// The preview has no place of the picture; a panel never gets the original.
	small, err := open(w, "panel", photo, true)
	w.Must(err)
	if bytes.Contains(small, []byte("GPS")) || bytes.Contains(small, []byte("Exif")) {
		t.Error("the preview says where it was taken")
	}
	if _, err := open(w, "panel", photo, false); err == nil {
		t.Error("the panel got the original")
	}
}

func TestDatesAndAnniversaries(t *testing.T) {
	w := famtest.New(t, catalog)
	for in, want := range map[string]string{"1998": "1998", "asi 1998-07": "asi červenec 1998", "1998-07-14": "14. 7. 1998", "": "bez data"} {
		when, err := album.ParseWhen(in)
		if err != nil || when.Words() != want {
			t.Errorf("%q: %q %v", in, when.Words(), err)
		}
	}
	for _, bad := range []string{"1998-13", "1998-02-30", "98", "asi", "1998-7"} {
		if _, err := album.ParseWhen(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	a := moment(w, "adam", args{"title": "Narození", "date": "2024-02-29", "space": "family", "remind": true})
	b := moment(w, "adam", args{"title": "Zásnuby", "date": "2020-02-29", "leap_day": "mar1", "space": "family"})
	w.Refused("adam", "moment_create", args{"title": "Kdysi", "date": "1998-07", "remind": true}, domain.ErrInvalid)
	famtest.Do[album.Moment](w, "bara", "moment_update", args{"id": b.ID, "remind": true})

	on := func(date string) (titles []string) {
		for _, p := range famtest.Do[album.Day](w, "adam", "moments_on_this_day", args{"date": date}).Items {
			titles = append(titles, p.Title)
		}
		return titles
	}
	if got := on("2027-02-28"); !slices.Equal(got, []string{"Narození"}) {
		t.Errorf("28 February: %v", got)
	}
	if got := on("2027-03-01"); !slices.Equal(got, []string{"Zásnuby"}) {
		t.Errorf("1 March: %v", got)
	}
	if got := on("2028-02-29"); len(got) != 2 {
		t.Errorf("leap year: %v", got)
	}
	if got := on("2028-02-28"); len(got) != 0 {
		t.Errorf("the substitute in a leap year: %v", got)
	}

	w.SetClock("2027-02-28 09:01")
	tick(w)
	if got := sent(w, "adam"); len(got) != 1 || !strings.Contains(got[0], "před 3 lety") {
		t.Fatalf("adam: %v", got)
	}
	if got := sent(w, "bara"); len(got) != 0 {
		t.Fatalf("bara early: %v", got)
	}
	w.SetClock("2027-03-01 09:01")
	tick(w)
	tick(w)
	if got := sent(w, "bara"); len(got) != 1 || !strings.Contains(got[0], "Zásnuby") {
		t.Fatalf("bara: %v", got)
	}
	// The daily work plans the next year, on the real day of a leap year.
	w.SetClock("2028-02-29 09:01")
	tick(w)
	if got := sent(w, "adam"); len(got) != 1 || !strings.Contains(got[0], "před 4 lety") {
		// The notice of a moment is one row that moves on with the years.
		t.Fatalf("leap year: %v", got)
	}
	// A moved date moves the reminder; a sharing taken back ends it.
	famtest.Do[album.Moment](w, "adam", "moment_update", args{"id": a.ID, "date": "2024-05-05"})
	famtest.Do[album.Moment](w, "adam", "moment_update", args{"id": b.ID, "space": "private"})
	w.SetClock("2028-05-05 09:01")
	tick(w)
	if got := sent(w, "adam"); len(got) != 1 || !strings.Contains(got[0], "5. 5. 2024") {
		t.Errorf("moved: %v", got)
	}
	w.SetClock("2029-03-01 09:01")
	tick(w)
	for _, got := range sent(w, "bara") {
		if strings.Contains(got, "Zásnuby") {
			t.Error("reminded of what is no longer shared:", got)
		}
	}
}

func export(w *famtest.World, who, albumID string) map[string][]byte {
	w.T.Helper()
	var b bytes.Buffer
	w.Must(album.Export(ctx, w.Runner, w.IDs[who], albumID, func() io.Writer { return &b }))
	z, err := zip.NewReader(bytes.NewReader(b.Bytes()), int64(b.Len()))
	w.Must(err)
	out := map[string][]byte{}
	for _, f := range z.File {
		r, err := f.Open()
		w.Must(err)
		data, err := io.ReadAll(r)
		w.Must(err)
		out[f.Name] = data
	}
	return out
}

func TestExportAndRemoval(t *testing.T) {
	w := famtest.New(t, catalog)
	pic := gps(t)
	shared := moment(w, "adam", args{"title": "Výlet", "date": "2020-07-14", "place": "Hrad", "people": []string{"Eva"}, "tags": []string{"léto"}, "space": "family"})
	secret := moment(w, "adam", args{"title": "Tajné", "date": "2020"})
	fileID := addPhoto(w, "adam", shared.ID, pic)
	addPhoto(w, "adam", secret.ID, pic)
	a := famtest.Do[album.Album](w, "adam", "album_create", args{"title": "Léto", "space": "family"})
	for _, id := range []string{shared.ID, secret.ID} {
		famtest.Do[album.Album](w, "adam", "album_add", args{"id": a.ID, "moment_id": id})
	}
	for who, photos := range map[string]int{"adam": 2, "bara": 1, "dite": 1} {
		for _, albumID := range []string{"", a.ID} {
			files := export(w, who, albumID)
			meta := string(files["metadata.json"])
			if len(files) != photos+1 || strings.Contains(meta, "Tajné") != (who == "adam") || !strings.Contains(meta, `"Hrad"`) {
				t.Errorf("%s %q: %d files %s", who, albumID, len(files), meta)
			}
			for name, data := range files {
				if name != "metadata.json" && !bytes.Equal(data, pic) {
					t.Errorf("%s is not the original", name)
				}
			}
		}
	}
	if files := export(w, "cizi", ""); len(files) != 1 || strings.Contains(string(files["metadata.json"]), "Výlet") {
		t.Errorf("stranger: %s", files["metadata.json"])
	}
	for who, id := range map[string]string{"cizi": a.ID, "panel": "", "hlas": ""} {
		if err := album.Export(ctx, w.Runner, w.IDs[who], id, func() io.Writer { t.Error("started"); return io.Discard }); err == nil {
			t.Errorf("%s exported", who)
		}
	}
	// Removing from an album keeps the moment; deleting removes its photographs.
	got := famtest.Do[album.Album](w, "bara", "album_remove", args{"id": a.ID, "moment_id": shared.ID})
	if got.Count != 0 {
		t.Errorf("%+v", got)
	}
	famtest.Do[album.Moment](w, "bara", "moment_get", args{"id": shared.ID})
	famtest.Do[any](w, "bara", "moment_delete", args{"id": shared.ID})
	if _, err := open(w, "adam", fileID, false); err == nil {
		t.Error("the photograph stayed")
	}
	w.Refused("bara", "moment_delete", args{"id": secret.ID}, domain.ErrNotFound)
}

func TestTimeLineAndRepeatedRequests(t *testing.T) {
	w := famtest.New(t, catalog)
	in := args{"title": "Jedna", "date": "asi 1998", "people": []string{" Eva ", "Eva"}, "tags": []string{"dávno"}, "place": "Chata", "request_id": "k"}
	a, b := moment(w, "adam", in), moment(w, "adam", in)
	if a.ID != b.ID || a.Date != "1998" || !a.Approximate || len(a.People) != 1 {
		t.Fatalf("%+v %+v", a, b)
	}
	moment(w, "adam", args{"title": "Dvě", "date": "2001-05"})
	l := famtest.Do[album.List](w, "adam", "moment_list", args{"limit": 1})
	if len(l.Items) != 1 || !l.More || l.Items[0].Title != "Dvě" {
		t.Errorf("%+v", l)
	}
	for _, q := range []args{{"year": 1998}, {"person": "eva"}, {"tag": "DÁVNO"}, {"place": "chat"}, {"query": "jedn"}} {
		if l := famtest.Do[album.List](w, "adam", "moment_list", q); len(l.Items) != 1 || l.Items[0].ID != a.ID {
			t.Errorf("%v: %+v", q, l)
		}
	}
	m := famtest.Do[album.Moment](w, "adam", "moment_update", args{"id": a.ID, "date": "1998"})
	if m.Approximate {
		t.Error("asi was not taken off")
	}
	w.Refused("adam", "moment_update", args{"id": a.ID, "version": a.Version, "title": "x"}, domain.ErrVersionConflict)
}
