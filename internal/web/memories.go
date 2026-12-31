package web

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
)

type spaceOption struct {
	Slug, Label string
}

// privateLabel names the caller's private space on every form.
var privateLabel = i18n.T("Soukromé (jen já)")

// spaceLabel names a space from the caller's point of view.
func spaceLabel(a domain.Access) string {
	switch {
	case a.Space.Kind == domain.SpacePrivate && a.Role == domain.RoleOwner:
		return privateLabel
	case a.Space.Name != "":
		return a.Space.Name
	}
	return a.Space.Slug
}

// spaces lists the caller's spaces accepted by keep, private first.
func spaces(id *domain.Identity, keep func(domain.Access) bool) []spaceOption {
	var out []spaceOption
	for _, a := range id.Access {
		if !keep(a) {
			continue
		}
		o := spaceOption{a.Space.Slug, spaceLabel(a)}
		if a.Space.Kind == domain.SpacePrivate {
			out = append([]spaceOption{o}, out...)
		} else {
			out = append(out, o)
		}
	}
	return out
}

func readable(a domain.Access) bool { return !a.VoiceOnly() }

func addable(a domain.Access) bool { return a.CanWrite() || a.CanPropose() }

func newSpaces(id *domain.Identity) []spaceOption {
	out := spaces(id, addable)
	for i := range out {
		if a, err := id.ResolveSpace(out[i].Slug); err == nil && a.CanPropose() {
			out[i].Label += i18n.T(" (návrh pro rodiče)")
		}
	}
	return out
}

func spaceNames(id *domain.Identity) map[string]string {
	m := map[string]string{}
	for _, a := range id.Access {
		m[a.Space.Slug] = spaceLabel(a)
	}
	return m
}

func (u *UI) need(w http.ResponseWriter, r *http.Request, id *domain.Identity, ok bool) bool {
	if !ok {
		u.fail(w, r, id, domain.ErrForbidden)
	}
	return ok
}

type listView struct {
	Query, Space, State string
	Spaces              []spaceOption
	Names               map[string]string
	Memories            []domain.Memory
	Tasks               []domain.Task
	States              []option
	Types               []option
	Next                string
	CanAdd              bool
}

type option struct{ Value, Label string }

func nextPage(path string, params url.Values, cursor string) string {
	if cursor == "" {
		return ""
	}
	params.Set("cursor", cursor)
	return path + "?" + params.Encode()
}

func (u *UI) memoryList(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	if !u.need(w, r, id, id.CanUseTool(domain.ToolMemorySearch)) {
		return
	}
	q := r.URL.Query()
	query := domain.MemoryQuery{Space: q.Get("space"), Cursor: q.Get("cursor"), Limit: domain.DefaultSearchLimit}
	page, err := u.cfg.Memories.Search(r.Context(), id, query)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.render(w, r, id, http.StatusOK, "memories", i18n.T("Paměť"), "memories", listView{
		Space: query.Space, Spaces: spaces(id, readable), Names: spaceNames(id),
		Memories: page.Items,
		Next:     nextPage("/memories", url.Values{"space": {query.Space}}, page.NextCursor),
		CanAdd:   id.CanUseTool(domain.ToolMemorySave) && len(spaces(id, addable)) > 0,
	})
}

type newView struct {
	Spaces      []spaceOption
	Space, Text string
	Voice       bool
	CanVoice    bool
}

func canVoice(id *domain.Identity) bool {
	for _, a := range id.Access {
		if a.Space.Kind == domain.SpaceFamily && a.Role == domain.RoleParent {
			return true
		}
	}
	return false
}

func (u *UI) memoryNew(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	if !u.need(w, r, id, id.CanUseTool(domain.ToolMemorySave)) {
		return
	}
	u.render(w, r, id, http.StatusOK, "memory_new", i18n.T("Nová poznámka"), "memories",
		newView{Spaces: newSpaces(id), CanVoice: canVoice(id)})
}

type field struct{ Name, Value string }

// confirmView is the step shown before anything becomes visible to others.
type confirmView struct {
	Action, Back, Where, Text, Button, Note string
	Recipients                              []string
	Voice                                   bool
	Fields                                  []field
}

func (u *UI) confirmStep(w http.ResponseWriter, r *http.Request, id *domain.Identity, nav string, v confirmView) {
	u.render(w, r, id, http.StatusOK, "confirm", i18n.T("Kdo to uvidí"), nav, v)
}

func (u *UI) memoryCreate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	if !u.need(w, r, id, id.CanUseTool(domain.ToolMemorySave)) {
		return
	}
	access, err := id.ResolveSpace(r.PostFormValue("space"))
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	if !u.need(w, r, id, addable(access)) {
		return
	}
	text := formText(r, "text")
	if err := checkText(text); err != nil {
		u.fail(w, r, id, err)
		return
	}
	voice := r.PostFormValue("voice") == "1" && access.Space.Kind == domain.SpaceFamily && access.Role == domain.RoleParent
	slug := access.Space.Slug
	if access.Space.Kind != domain.SpacePrivate {
		who, err := u.cfg.Memories.Recipients(r.Context(), id, slug, voice)
		if err != nil {
			u.fail(w, r, id, err)
			return
		}
		parts := append([]string{"save", slug, strconv.FormatBool(voice), text}, who...)
		if !u.sealed(r, id, parts...) {
			fields := []field{{"space", slug}, {"text", text}, {"confirm", u.seal(id, parts...)}}
			if voice {
				fields = append(fields, field{"voice", "1"})
			}
			u.confirmStep(w, r, id, "memories", confirmView{Action: "/memories", Back: "/memories/new",
				Where: spaceLabel(access), Text: text, Voice: voice, Recipients: who, Fields: fields, Button: i18n.T("Uložit a sdílet")})
			return
		}
	}
	m, err := u.cfg.Memories.Save(r.Context(), id, domain.MemoryInput{Space: slug, Text: text, Source: "web", VoiceAllowed: voice})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	msg := "saved"
	if m.Status == "proposed" {
		msg = "proposed"
	}
	redirect(w, r, "/memories/"+url.PathEscape(m.ID)+"?msg="+msg)
}

type memoryView struct {
	M           domain.Memory
	Where       string
	Path        string
	Attachments []domain.Attachment
	CanWrite    bool
	CanShare    bool
	CanDecide   bool
	CanVoice    bool
	After       []string // who reads the record once the proposal is accepted
	Error       string
}

// memory loads a record together with the caller's grant in its space.
func (u *UI) memory(w http.ResponseWriter, r *http.Request, id *domain.Identity) (domain.Memory, domain.Access, bool) {
	if !u.need(w, r, id, id.CanUseTool(domain.ToolMemorySearch)) {
		return domain.Memory{}, domain.Access{}, false
	}
	m, err := u.cfg.Memories.Get(r.Context(), id, r.PathValue("id"))
	if err != nil {
		u.fail(w, r, id, err)
		return m, domain.Access{}, false
	}
	access, _ := id.RoleIn(m.SpaceID)
	return m, access, true
}

func memoryPath(m domain.Memory) string { return "/memories/" + url.PathEscape(m.ID) }

func shareTargets(id *domain.Identity, sourceID string) []spaceOption {
	return spaces(id, func(a domain.Access) bool { return addable(a) && a.Space.ID != sourceID })
}

func (u *UI) memoryDetail(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	if m, access, ok := u.memory(w, r, id); ok {
		u.showMemory(w, r, id, m, access, http.StatusOK, "")
	}
}

func (u *UI) showMemory(w http.ResponseWriter, r *http.Request, id *domain.Identity, m domain.Memory, access domain.Access, status int, problem string) {
	files, err := u.cfg.Memories.ListAttachments(r.Context(), id, m.ID)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	proposed := m.Status == "proposed"
	var after []string
	if proposed && access.Role == domain.RoleParent {
		if after, err = u.cfg.Memories.Recipients(r.Context(), id, access.Space.Slug, m.VoiceAllowed); err != nil {
			u.fail(w, r, id, err)
			return
		}
	}
	u.render(w, r, id, status, "memory", i18n.T("Poznámka"), "memories", memoryView{
		After: after, Error: problem,
		M: m, Where: spaceNames(id)[m.Space], Path: memoryPath(m), Attachments: files,
		CanWrite:  access.CanWrite(),
		CanShare:  access.CanWrite() && !proposed && id.CanUseTool(domain.ToolMemorySave) && len(shareTargets(id, m.SpaceID)) > 0,
		CanDecide: proposed && access.Role == domain.RoleParent,
		CanVoice:  !proposed && access.Space.Kind == domain.SpaceFamily && access.Role == domain.RoleParent,
	})
}

type conflictView struct {
	Current domain.Memory
	Mine    string
	Path    string
}

func formVersion(r *http.Request) int {
	n, _ := strconv.Atoi(r.PostFormValue("version"))
	return n
}

func (u *UI) memoryUpdate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	m, access, ok := u.memory(w, r, id)
	if !ok || !u.need(w, r, id, access.CanWrite()) {
		return
	}
	text := formText(r, "text")
	if err := checkText(text); err != nil {
		u.fail(w, r, id, err)
		return
	}
	_, err := u.cfg.Memories.Update(r.Context(), id, m.ID, domain.MemoryPatch{Version: formVersion(r), Text: &text})
	if errors.Is(err, domain.ErrVersionConflict) {
		current, getErr := u.cfg.Memories.Get(r.Context(), id, m.ID)
		if getErr != nil {
			u.fail(w, r, id, getErr)
			return
		}
		u.render(w, r, id, http.StatusConflict, "conflict", i18n.T("Mezitím se to změnilo"), "memories",
			conflictView{Current: current, Mine: text, Path: memoryPath(current)})
		return
	}
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, memoryPath(m)+"?msg=saved")
}

func (u *UI) memoryDeletePage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	m, access, ok := u.memory(w, r, id)
	if !ok || !u.need(w, r, id, access.CanWrite()) {
		return
	}
	u.render(w, r, id, http.StatusOK, "delete", i18n.T("Smazat poznámku?"), "memories", memoryView{M: m, Path: memoryPath(m)})
}

func (u *UI) memoryDelete(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	m, access, ok := u.memory(w, r, id)
	if !ok || !u.need(w, r, id, access.CanWrite()) {
		return
	}
	if err := u.cfg.Memories.Delete(r.Context(), id, m.ID, formVersion(r)); err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, "/memories?msg=deleted")
}

type shareView struct {
	Path     string
	Text     string
	Targets  []spaceOption
	CanVoice bool
}

func (u *UI) shareSource(w http.ResponseWriter, r *http.Request, id *domain.Identity) (domain.Memory, bool) {
	m, access, ok := u.memory(w, r, id)
	if !ok || !u.need(w, r, id, access.CanWrite() && id.CanUseTool(domain.ToolMemorySave)) {
		return m, false
	}
	return m, true
}

func (u *UI) sharePage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	m, ok := u.shareSource(w, r, id)
	if !ok {
		return
	}
	u.render(w, r, id, http.StatusOK, "share", i18n.T("Sdílet výňatek"), "memories",
		shareView{Path: memoryPath(m), Text: m.Text, Targets: shareTargets(id, m.SpaceID), CanVoice: canVoice(id)})
}

func (u *UI) share(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	m, ok := u.shareSource(w, r, id)
	if !ok {
		return
	}
	target, err := id.ResolveSpace(r.PostFormValue("space"))
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	if !u.need(w, r, id, addable(target) && target.Space.ID != m.SpaceID) {
		return
	}
	text := formText(r, "text")
	if err := checkText(text); err != nil {
		u.fail(w, r, id, err)
		return
	}
	voice := r.PostFormValue("voice") == "1" && target.Space.Kind == domain.SpaceFamily && target.Role == domain.RoleParent
	slug := target.Space.Slug
	who, err := u.cfg.Memories.Recipients(r.Context(), id, slug, voice)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	parts := append([]string{"share", m.ID, slug, strconv.FormatBool(voice), text}, who...)
	if !u.sealed(r, id, parts...) {
		fields := []field{{"space", slug}, {"text", text}, {"confirm", u.seal(id, parts...)}}
		if voice {
			fields = append(fields, field{"voice", "1"})
		}
		u.confirmStep(w, r, id, "memories", confirmView{Action: memoryPath(m) + "/share", Back: memoryPath(m) + "/share",
			Where: spaceLabel(target), Text: text, Voice: voice, Recipients: who, Fields: fields, Button: i18n.T("Sdílet")})
		return
	}
	created, err := u.cfg.Memories.Share(r.Context(), id, m.ID,
		domain.ShareInput{TargetSpace: slug, Text: text, VoiceAllowed: voice, Confirmed: true})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, memoryPath(created)+"?msg=shared")
}

func (u *UI) memoryVoice(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	m, access, ok := u.memory(w, r, id)
	if !ok || !u.need(w, r, id, access.Space.Kind == domain.SpaceFamily && access.Role == domain.RoleParent) {
		return
	}
	allow := r.PostFormValue("voice") == "1"
	version := formVersion(r)
	if allow {
		who, err := u.cfg.Memories.Recipients(r.Context(), id, access.Space.Slug, true)
		if err != nil {
			u.fail(w, r, id, err)
			return
		}
		parts := append([]string{"voice", m.ID, strconv.Itoa(version), m.Text}, who...)
		if !u.sealed(r, id, parts...) {
			u.confirmStep(w, r, id, "memories", confirmView{Action: memoryPath(m) + "/voice", Back: memoryPath(m),
				Where: spaceLabel(access), Text: m.Text, Voice: true, Recipients: who, Button: i18n.T("Povolit čtení hlasem"),
				Fields: []field{{"voice", "1"}, {"version", strconv.Itoa(version)}, {"confirm", u.seal(id, parts...)}}})
			return
		}
	}
	if _, err := u.cfg.Memories.Update(r.Context(), id, m.ID, domain.MemoryPatch{Version: version, VoiceAllowed: &allow}); err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, memoryPath(m)+"?msg=changed")
}

func (u *UI) memoryDecide(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	m, access, ok := u.memory(w, r, id)
	if !ok || !u.need(w, r, id, access.Role == domain.RoleParent) {
		return
	}
	decision := r.PostFormValue("decision")
	if decision != "accept" && decision != "discard" {
		u.fail(w, r, id, domain.ErrInvalid)
		return
	}
	err := u.cfg.Memories.DecideProposed(r.Context(), id, m.ID, formVersion(r), decision == "accept")
	if errors.Is(err, domain.ErrVersionConflict) {
		// Show what it says now; the parent decides again about that.
		current, access, ok := u.memory(w, r, id)
		if ok {
			u.showMemory(w, r, id, current, access, http.StatusConflict,
				i18n.T("Návrh se mezitím změnil. Nic jsme nerozhodli. Projděte aktuální text a rozhodněte znovu."))
		}
		return
	}
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	if decision == "accept" {
		redirect(w, r, memoryPath(m)+"?msg=accepted")
		return
	}
	redirect(w, r, "/memories?msg=discarded")
}

func (u *UI) attachmentAdd(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	m, access, ok := u.memory(w, r, id)
	if !ok || !u.need(w, r, id, access.CanWrite()) {
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		u.fail(w, r, id, domain.ErrInvalid.WithMessage(i18n.T("Vyberte soubor k nahrání.")))
		return
	}
	defer file.Close()
	if header.Size > domain.MaxAttachmentBytes {
		u.fail(w, r, id, domain.ErrTooLarge.WithMessage(i18n.T("Příloha může mít nejvýš 5 MB.")))
		return
	}
	if _, err := u.cfg.Memories.AddAttachment(r.Context(), id, m.ID, header.Filename,
		header.Header.Get("Content-Type"), io.Reader(file)); err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, memoryPath(m)+"?msg=attached")
}

// attachmentGet always downloads: uploaded content is never rendered on the
// hub's own origin.
func (u *UI) attachmentGet(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	if !u.need(w, r, id, id.CanUseTool(domain.ToolMemorySearch)) {
		return
	}
	a, data, err := u.cfg.Memories.GetAttachment(r.Context(), id, r.PathValue("id"))
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": a.Filename})
	if disposition == "" {
		disposition = "attachment"
	}
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Disposition", disposition)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.Itoa(len(data)))
	_, _ = w.Write(data)
}
