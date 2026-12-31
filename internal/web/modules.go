package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"html/template"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"
	"familyhub/internal/ui"
)

// webModule is the web part of one family module. Each lives in its own
// mod_<module>.go and registers itself in init, so that modules do not meet in
// one file.
type webModule struct {
	Key   string // domain.Mod...
	Href  string
	Label string // in the menu
	Main  bool   // directly in the menu, not only under "Vše"
	Tool  string // the operation a person needs to see it
	Pages []string
	Funcs template.FuncMap
	// Routes registers pages; they answer "not found" while the module is off.
	Routes func(u *UI, on func(pattern string, h handler))
	// Today returns the card for the first page, nil for none.
	Today func(u *UI, r *http.Request, id *domain.Identity) (*todayCard, error)
	Order int // on the first page and in the menu
	// Badge is the number shown with the menu item, nil or zero for none.
	Badge func(u *UI, r *http.Request, id *domain.Identity) int
}

type todayCard struct {
	Key, Title, Href string
	Items            []todayItem
	Empty            string // shown when there are no items
	Note             string // under the items: what is not there
	Quick            *quickAdd
}

type todayItem struct {
	Heading          string // starts a group of items
	Text, Meta, Href string
	Tone             string // "", good, warn, bad
	// Done posts here with one click.
	Action, ActionLabel string
	Fields              []field
}

var webModules []webModule

func registerModule(m webModule) {
	webModules = append(webModules, m)
	slices.SortStableFunc(webModules, func(a, b webModule) int { return a.Order - b.Order })
}

// modulesOn lists the modules this person sees now.
func (u *UI) modulesOn(ctx context.Context, id *domain.Identity) []webModule {
	if u.cfg.Modules == nil || id == nil {
		return nil
	}
	var out []webModule
	for _, m := range webModules {
		if u.cfg.Modules.May(ctx, id, m.Tool) {
			out = append(out, m)
		}
	}
	return out
}

func (u *UI) parseModules(pages map[string]*template.Template, src fs.FS) {
	for _, m := range webModules {
		for _, name := range m.Pages {
			t := ui.Parse(src, "templates/"+name+".html", funcs, m.Funcs)
			ui.Add(t, src, "templates/partials.html")
			pages[name] = t
		}
	}
}

func (u *UI) moduleRoutes(auth func(string, handler)) {
	auth("GET /today", u.todayPage)
	auth("GET /all", u.allPage)
	auth("GET /files/{id}", u.fileGet(false))
	auth("GET /files/{id}/preview", u.fileGet(true))
	auth("POST /files/{id}/delete", u.fileDelete)
	auth("POST /records/{id}/files", u.fileAdd)
	owner := func(pattern string, h handler) {
		auth(pattern, func(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
			if u.need(w, r, id, isOwner(id)) {
				h(w, r, id)
			}
		})
	}
	owner("GET /settings/modules", u.modulesPage)
	owner("POST /settings/modules", u.modulesSave)
	owner("POST /admin/principals/{name}/publish", u.publishModule)
	u.panelRoutes(owner)
	for _, m := range webModules {
		if m.Routes == nil {
			continue
		}
		m.Routes(u, func(pattern string, h handler) {
			auth(pattern, func(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
				if !u.cfg.Modules.May(r.Context(), id, m.Tool) {
					u.fail(w, r, id, domain.ErrNotFound.WithMessage(i18n.T("Tato část Hubu je vypnutá nebo k ní nemáte přístup.")))
					return
				}
				h(w, r, id)
			})
		})
	}
}

type todayView struct {
	Cards []*todayCard
	Owner bool
	Any   bool // some module is on
}

func (u *UI) todayPage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	v := todayView{Owner: isOwner(id)}
	for _, m := range u.modulesOn(r.Context(), id) {
		// Reminders are not a module the owner switches on.
		v.Any = v.Any || domain.KnownModule(m.Key)
		if m.Today == nil {
			continue
		}
		card, err := m.Today(u, r, id)
		if err != nil {
			u.fail(w, r, id, err)
			return
		}
		if card != nil {
			card.Key = m.Key
			v.Cards = append(v.Cards, card)
		}
	}
	u.render(w, r, id, http.StatusOK, "today", i18n.T("Dnes"), "today", v)
}

type linkGroup struct {
	Title string
	Links []menuItem
}

// allPage is the way to everything that is not directly in the menu.
func (u *UI) allPage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	family := linkGroup{Title: i18n.T("Rodina a domácnost")}
	for _, m := range u.modulesOn(r.Context(), id) {
		family.Links = append(family.Links, menuItem{m.Key, m.Href, m.Label})
	}
	knowledge := linkGroup{Title: i18n.T("Paměť a pomocníci")}
	own := linkGroup{Title: i18n.T("Můj účet")}
	manage := linkGroup{Title: i18n.T("Správa")}
	for _, m := range u.baseMenu(r, id) {
		switch m.Key {
		case "memories", "tasks":
			knowledge.Links = append(knowledge.Links, m)
		case "home":
			family.Links = append(family.Links, m)
		case "admin", "settings":
			manage.Links = append(manage.Links, m)
		default:
			own.Links = append(own.Links, m)
		}
	}
	if isOwner(id) {
		manage.Links = append(manage.Links, menuItem{"modules", "/settings/modules", i18n.T("Moduly")},
			menuItem{"panel", panelPath, i18n.T("Nástěnka v Home Assistantu")})
	}
	var v []linkGroup
	for _, g := range []linkGroup{family, knowledge, own, manage} {
		if len(g.Links) > 0 {
			v = append(v, g)
		}
	}
	u.render(w, r, id, http.StatusOK, "all", i18n.T("Vše"), "all", v)
}

type moduleRow struct {
	domain.ModuleInfo
	On bool
}

func (u *UI) modulesPage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	on := u.cfg.Modules.ModulesOn(r.Context())
	var v []moduleRow
	for _, m := range domain.Modules {
		if u.cfg.Modules.Catalog.Has(m.Key) {
			v = append(v, moduleRow{m, on[m.Key]})
		}
	}
	u.render(w, r, id, http.StatusOK, "settings_modules", i18n.T("Moduly"), "settings", v)
}

func (u *UI) modulesSave(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	on := u.cfg.Modules.ModulesOn(r.Context())
	for _, m := range domain.Modules {
		want := slices.Contains(r.PostForm["module"], m.Key)
		if !u.cfg.Modules.Catalog.Has(m.Key) || want == on[m.Key] {
			continue
		}
		if err := u.cfg.Modules.SetModule(r.Context(), id, m.Key, want); err != nil {
			u.fail(w, r, id, err)
			return
		}
	}
	redirect(w, r, "/settings/modules?msg=saved")
}

// publishRow is a module of the family space a shared device may show.
type publishRow struct {
	Key, Name string
	On        bool
}

func (u *UI) publishRows(ctx context.Context, id *domain.Identity, p domain.Principal) ([]publishRow, error) {
	if u.cfg.Modules == nil || !p.SharedDevice() {
		return nil, nil
	}
	var on []string
	if err := u.cfg.Modules.Within(ctx, id, "record_find", "", ops.Read, func(c *ops.Call) (err error) {
		on, err = core.PublishedModules(ctx, c, p.ID)
		return err
	}); err != nil {
		return nil, err
	}
	var out []publishRow
	for _, m := range domain.Modules {
		if u.cfg.Modules.Catalog.Shows(m.Key, p.Profile) {
			out = append(out, publishRow{m.Key, m.Name, slices.Contains(on, m.Key)})
		}
	}
	return out, nil
}

func (u *UI) publishModule(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	p, ok := u.principal(w, r, id)
	if !ok || !u.stepUp(w, r, id, principalPath(p.Name)) {
		return
	}
	rows, err := u.publishRows(r.Context(), id, p)
	if err == nil {
		err = u.cfg.Modules.Within(r.Context(), id, "record_find", "device.publish", ops.Withdraw, func(c *ops.Call) error {
			for _, row := range rows {
				var err error
				switch want := slices.Contains(r.PostForm["module"], row.Key); {
				case want && !row.On:
					err = core.Publish(r.Context(), c, p.ID, row.Key, "")
				case !want && row.On:
					err = core.Unpublish(r.Context(), c, p.ID, row.Key, "")
				}
				if err != nil {
					return err
				}
			}
			return nil
		})
	}
	u.done(w, r, id, principalPath(p.Name), err)
}

func (u *UI) fileGet(preview bool) handler {
	return func(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
		var f core.File
		var data []byte
		err := u.cfg.Modules.Within(r.Context(), id, "record_files", "file.open", ops.Change, func(c *ops.Call) (err error) {
			f, data, err = core.OpenFile(r.Context(), c, r.PathValue("id"), preview)
			return err
		})
		if err != nil {
			u.fail(w, r, id, err)
			return
		}
		core.ServeFile(w, f, data, preview)
	}
}

// fileAdd and fileDelete return to the record's own page.
func (u *UI) fileAdd(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	files, err := formFiles(r, "file")
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	var back string
	err = u.cfg.Modules.Within(r.Context(), id, "record_files", "file.add", ops.Change, func(c *ops.Call) error {
		o, err := core.LockWritable(r.Context(), c, "", r.PathValue("id"), 0)
		if err != nil {
			return err
		}
		back = recordPath(o.Kind, o.ID)
		return addFiles(r.Context(), c, o, r.PostFormValue("role"), r.PostFormValue("request_id"), files)
	})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, back+"?msg=saved")
}

func (u *UI) fileDelete(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	var back string
	err := u.cfg.Modules.Within(r.Context(), id, "record_files", "file.delete", ops.Change, func(c *ops.Call) error {
		o, err := core.DeleteFile(r.Context(), c, r.PathValue("id"))
		back = recordPath(o.Kind, o.ID)
		return err
	})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, back+"?msg=saved")
}

func recordPath(kind, id string) string {
	if k := core.KindOf(kind); k.URL != "" {
		return k.URL + url.PathEscape(id)
	}
	return "/today"
}

// upload is a file of a form. It is copied out of the form only when it is
// stored, one at a time.
type upload struct{ *multipart.FileHeader }

// Read returns the first n bytes.
func (u upload) Read(n int64) ([]byte, error) {
	f, err := u.Open()
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data := make([]byte, min(n, u.Size))
	_, err = io.ReadFull(f, data)
	return data, err
}

func formFiles(r *http.Request, name string) ([]upload, error) {
	var out []upload
	if r.MultipartForm != nil {
		for _, h := range r.MultipartForm.File[name] {
			if h.Size == 0 && h.Filename == "" {
				continue
			}
			if h.Size > core.MaxFileBytes {
				return nil, domain.ErrTooLarge.WithMessage(i18n.T("Soubor může mít nejvýš 20 MB."))
			}
			out = append(out, upload{h})
		}
	}
	if len(out) == 0 {
		return nil, domain.ErrInvalid.WithMessage(i18n.T("Vyberte soubor."))
	}
	return out, nil
}

// addFiles stores the files of a form with a record the caller locked, once for
// one sending of the form: a repeated form adds nothing, one whose files were
// not stored the first time adds them now.
func addFiles(ctx context.Context, c *ops.Call, o core.Object, role, key string, files []upload) error {
	if key != "" {
		what, err := sending(o.ID, role, key, files)
		if err != nil {
			return err
		}
		if first, err := c.Once(ctx, "file_add", what, o.ID); err != nil || !first {
			return err
		}
	}
	for _, f := range files {
		data, err := f.Read(f.Size)
		if err != nil {
			return err
		}
		if _, err := core.AddFile(ctx, c, o, role, f.Filename, data); err != nil {
			return err
		}
	}
	return nil
}

// sending tells one sending of files from another: a page gone back to may send
// other files with the same key.
func sending(objectID, role, key string, files []upload) ([]byte, error) {
	var each []string
	for _, u := range files {
		f, err := u.Open()
		if err != nil {
			return nil, err
		}
		sum := sha256.New()
		_, err = io.Copy(sum, f)
		f.Close()
		if err != nil {
			return nil, err
		}
		each = append(each, hex.EncodeToString(sum.Sum(nil))+u.Filename)
	}
	slices.Sort(each)
	return json.Marshal(append([]string{objectID, role, key}, each...))
}

// uploadPath tells which forms may carry files of the modules.
func uploadPath(path string) bool {
	if path == "/album/moments" { // a moment with its photographs at once
		return true
	}
	return strings.HasPrefix(path, "/records/") && strings.HasSuffix(path, "/files")
}
