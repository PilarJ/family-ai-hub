package web

import (
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"familyhub/internal/album"
	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/memory"
	"familyhub/internal/ops"
)

func init() {
	registerModule(webModule{
		Key: domain.ModAlbum, Href: "/album", Label: i18n.T("Vzpomínky"), Tool: "moment_list", Order: 130,
		Pages: []string{"album_list", "album_moment", "album_one"},
		Routes: func(u *UI, on func(string, handler)) {
			on("GET /album", u.albumHome)
			on("GET /album/export", u.albumExport)
			on("POST /album/moments", u.albumMomentCreate)
			on("GET /album/moments/{id}", u.albumMoment)
			on("POST /album/moments/{id}", u.albumMomentUpdate)
			on("POST /album/moments/{id}/remind", u.albumRemind)
			on("POST /album/moments/{id}/add", u.albumMomentAdd)
			on("POST /album/moments/{id}/delete", u.albumMomentDelete)
			on("POST /album/albums", u.albumCreate)
			on("GET /album/albums/{id}", u.albumOne)
			on("POST /album/albums/{id}", u.albumUpdate)
			on("POST /album/albums/{id}/add", u.albumItem("album_add"))
			on("POST /album/albums/{id}/remove", u.albumItem("album_remove"))
		},
		Today: albumToday,
	})
}

type albumHomeView struct {
	List                     album.List
	Day                      album.Day
	Albums                   album.Albums
	Year, Person, Tag, Query string
	Offset, Next             int
	Spaces                   []domain.Space
	CanWrite                 bool
	Key                      string
}

func (u *UI) albumHome(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	q := r.URL.Query()
	v := albumHomeView{Year: q.Get("year"), Person: q.Get("person"), Tag: q.Get("tag"), Query: q.Get("q"), Spaces: familySpaces(id),
		CanWrite: u.cfg.Modules.May(r.Context(), id, "moment_create"), Key: formKey()}
	v.Offset, _ = strconv.Atoi(q.Get("offset"))
	year, _ := strconv.Atoi(v.Year)
	var err error
	v.List, err = ops.Run[album.List](r.Context(), u.cfg.Modules, id, "moment_list",
		album.ListIn{Year: year, Person: v.Person, Tag: v.Tag, Query: v.Query, Offset: v.Offset, Limit: 30})
	if v.List.More {
		v.Next = v.Offset + 30
	}
	if err == nil {
		v.Day, err = ops.Run[album.Day](r.Context(), u.cfg.Modules, id, "moments_on_this_day", album.OnThisDayIn{Date: q.Get("day")})
	}
	if err == nil {
		v.Albums, err = ops.Run[album.Albums](r.Context(), u.cfg.Modules, id, "album_list", album.AlbumListIn{})
	}
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.render(w, r, id, http.StatusOK, "album_list", i18n.T("Vzpomínky"), domain.ModAlbum, v)
}

// photographs are the files of the new moment form; none is fine.
func photographs(r *http.Request) ([]upload, error) {
	if r.MultipartForm == nil || len(r.MultipartForm.File["file"]) == 0 {
		return nil, nil
	}
	if h := r.MultipartForm.File["file"]; len(h) == 1 && h[0].Size == 0 && h[0].Filename == "" {
		return nil, nil
	}
	files, err := formFiles(r, "file")
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		start, err := f.Read(512)
		if err != nil {
			return nil, err
		}
		switch http.DetectContentType(start) {
		case "image/jpeg", "image/png", "image/gif":
		default:
			return nil, domain.ErrInvalid.WithMessage(i18n.T("Nahrajte fotografie ve formátu JPEG, PNG nebo GIF. Formát HEIC v telefonu přepněte na „Nejkompatibilnější“."))
		}
	}
	return files, nil
}

func (u *UI) albumMomentCreate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	files, err := photographs(r)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	f := r.PostFormValue
	m, err := ops.Run[album.Moment](r.Context(), u.cfg.Modules, id, "moment_create", map[string]any{
		"title": f("title"), "date": f("date"), "place": f("place"), "people": commaList(f("people")), "tags": commaList(f("tags")),
		"note": f("note"), "space": f("space"), "request_id": f("request_id")})
	// The moment and its photographs are stored one after the other; each is
	// done once for one form.
	if err == nil && len(files) > 0 {
		err = u.cfg.Modules.Within(r.Context(), id, "record_files", "file.add", ops.Change, func(c *ops.Call) error {
			o, err := core.LockWritable(r.Context(), c, album.KindMoment, m.ID, 0)
			if err != nil {
				return err
			}
			return addFiles(r.Context(), c, o, "photo", f("request_id"), files)
		})
	}
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, "/album/moments/"+url.PathEscape(m.ID)+"?msg=saved")
}

type albumMomentView struct {
	M        album.Moment
	Albums   []album.Album
	Spaces   []domain.Space
	Writable []album.Album
	Author   bool
	Date     string
	People   string
	Tags     string
}

func (u *UI) albumMoment(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	v := albumMomentView{Spaces: familySpaces(id)}
	var err error
	v.M, err = ops.Run[album.Moment](r.Context(), u.cfg.Modules, id, "moment_get", map[string]any{"id": r.PathValue("id")})
	if err == nil {
		var all album.Albums
		all, err = ops.Run[album.Albums](r.Context(), u.cfg.Modules, id, "album_list", album.AlbumListIn{})
		for _, a := range all.Items {
			if a.Writable {
				v.Writable = append(v.Writable, a)
			}
		}
	}
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	// The author is shown by name only, so ask who it is.
	err = u.cfg.Modules.Within(r.Context(), id, "moment_get", "", ops.Read, func(c *ops.Call) error {
		o, err := core.Load(r.Context(), c, album.KindMoment, v.M.ID)
		v.Author = o.AuthorID == id.Principal.ID
		return err
	})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	v.Date, v.People, v.Tags = dateField(v.M), strings.Join(v.M.People, ", "), strings.Join(v.M.Tags, ", ")
	u.render(w, r, id, http.StatusOK, "album_moment", v.M.Title, domain.ModAlbum, v)
}

// dateField is the date of a moment as its form holds it.
func dateField(m album.Moment) string {
	if m.Approximate {
		return i18n.T("asi ") + m.Date
	}
	return m.Date
}

// albumDone runs a change and returns to a page.
func (u *UI) albumDone(w http.ResponseWriter, r *http.Request, id *domain.Identity, op string, in map[string]any, back string) {
	if _, err := ops.Run[any](r.Context(), u.cfg.Modules, id, op, in); err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, back+"?msg=saved")
}

func momentPage(r *http.Request) string { return "/album/moments/" + url.PathEscape(r.PathValue("id")) }
func albumPage(id string) string        { return "/album/albums/" + url.PathEscape(id) }

func (u *UI) albumMomentUpdate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	f := r.PostFormValue
	in := map[string]any{"id": r.PathValue("id"), "version": formVersion(r), "title": f("title"), "date": f("date"), "place": f("place"),
		"people": commaList(f("people")), "tags": commaList(f("tags")), "note": f("note"), "quiet": f("quiet") != ""}
	if v := f("leap_day"); v != "" {
		in["leap_day"] = v
	}
	if v := f("space"); v != "" && v != f("was_space") {
		in["space"] = v
	}
	m, err := ops.Run[album.Moment](r.Context(), u.cfg.Modules, id, "moment_get", map[string]any{"id": r.PathValue("id")})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	onlyChanged(r, in, map[string]string{"title": oneLine(m.Title), "date": oneLine(dateField(m)), "place": oneLine(m.Place),
		"people": oneLine(strings.Join(m.People, ", ")), "tags": oneLine(strings.Join(m.Tags, ", ")), "note": m.Note})
	u.albumDone(w, r, id, "moment_update", in, momentPage(r))
}

func (u *UI) albumRemind(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	u.albumDone(w, r, id, "moment_update", map[string]any{"id": r.PathValue("id"), "remind": r.PostFormValue("remind") == "1", "request_id": r.PostFormValue("request_id")}, momentPage(r))
}

func (u *UI) albumMomentAdd(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	target := r.PostFormValue("album")
	u.albumDone(w, r, id, "album_add", map[string]any{"id": target, "moment_id": r.PathValue("id")}, albumPage(target))
}

func (u *UI) albumMomentDelete(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	if r.PostFormValue("sure") != "1" {
		u.fail(w, r, id, domain.ErrInvalid.WithMessage(i18n.T("Smazání potvrďte zaškrtnutím.")))
		return
	}
	u.albumDone(w, r, id, "moment_delete", map[string]any{"id": r.PathValue("id"), "version": formVersion(r)}, "/album")
}

func (u *UI) albumCreate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	f := r.PostFormValue
	a, err := ops.Run[album.Album](r.Context(), u.cfg.Modules, id, "album_create",
		map[string]any{"title": f("title"), "description": f("description"), "space": f("space"), "request_id": f("request_id")})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, albumPage(a.ID)+"?msg=saved")
}

type albumNote struct{ ID, Text string }

type albumOneView struct {
	A       album.Album
	Moments []album.Moment // to choose from
	Notes   []albumNote
	Spaces  []domain.Space
	Author  bool
}

func short(s string) string {
	if r := []rune(s); len(r) > 80 {
		return string(r[:80]) + "…"
	}
	return s
}

func (u *UI) albumOne(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	v := albumOneView{Spaces: familySpaces(id)}
	err := u.cfg.Modules.Within(r.Context(), id, "album_get", "", ops.Read, func(c *ops.Call) (err error) {
		if v.A, err = album.GetAlbum(r.Context(), c, r.PathValue("id")); err != nil || !v.A.Writable {
			return err
		}
		o, err := core.Load(r.Context(), c, album.KindAlbum, v.A.ID)
		if err != nil {
			return err
		}
		v.Author = o.AuthorID == id.Principal.ID
		in := map[string]bool{}
		for _, m := range v.A.Moments {
			in[m.ID] = true
		}
		for _, n := range v.A.Notes {
			in[n.ID] = true
		}
		list, err := album.Find(r.Context(), c, album.ListIn{Limit: 200})
		if err != nil {
			return err
		}
		for _, m := range list.Items {
			if !in[m.ID] {
				v.Moments = append(v.Moments, m)
			}
		}
		if !id.CanUseTool(domain.ToolMemorySearch) {
			return nil
		}
		notes, err := memory.Recent(r.Context(), c.Tx, id, 50)
		for _, n := range notes {
			if !in[n.ID] {
				v.Notes = append(v.Notes, albumNote{n.ID, short(n.Text)})
			}
		}
		return err
	})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.render(w, r, id, http.StatusOK, "album_one", v.A.Title, domain.ModAlbum, v)
}

func (u *UI) albumUpdate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	f := r.PostFormValue
	in := map[string]any{"id": r.PathValue("id"), "version": formVersion(r), "title": f("title"), "description": f("description")}
	if v := f("space"); v != "" && v != f("was_space") {
		in["space"] = v
	}
	var a album.Album
	err := u.cfg.Modules.Within(r.Context(), id, "album_get", "", ops.Read, func(c *ops.Call) (err error) {
		a, err = album.GetAlbum(r.Context(), c, r.PathValue("id"))
		return err
	})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	onlyChanged(r, in, map[string]string{"title": oneLine(a.Title), "description": a.Description})
	u.albumDone(w, r, id, "album_update", in, albumPage(r.PathValue("id")))
}

func (u *UI) albumItem(op string) handler {
	return func(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
		in := map[string]any{"id": r.PathValue("id")}
		for _, name := range []string{"moment_id", "memory_id"} {
			if v := r.PostFormValue(name); v != "" {
				in[name] = v
			}
		}
		u.albumDone(w, r, id, op, in, albumPage(r.PathValue("id")))
	}
}

// albumExport streams the originals. The headers go out only once nothing can
// be refused any more.
func (u *UI) albumExport(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	started := false
	err := album.Export(r.Context(), u.cfg.Modules, id, r.URL.Query().Get("album"), func() io.Writer {
		started = true
		h := w.Header()
		h.Set("Content-Type", "application/zip")
		h.Set("Content-Disposition", `attachment; filename="vzpominky.zip"`)
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		return w
	})
	switch {
	case err == nil:
	case !started:
		u.fail(w, r, id, err)
	default:
		// A broken download must not look complete.
		panic(http.ErrAbortHandler)
	}
}

func albumToday(u *UI, r *http.Request, id *domain.Identity) (*todayCard, error) {
	d, err := ops.Run[album.Day](r.Context(), u.cfg.Modules, id, "moments_on_this_day", album.OnThisDayIn{})
	if err != nil || len(d.Items) == 0 {
		return nil, err
	}
	card := &todayCard{Title: i18n.T("Tento den v minulosti"), Href: "/album"}
	for _, p := range d.Items[:min(len(d.Items), 5)] {
		card.Items = append(card.Items, todayItem{Text: p.Title, Meta: p.DateText, Href: "/album/moments/" + p.ID})
	}
	return card, nil
}
