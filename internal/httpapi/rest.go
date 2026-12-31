package httpapi

import (
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/mcpapi"
	"familyhub/internal/search"
)

func (s *server) me(workRealm bool) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request, id *domain.Identity) error {
		if _, err := queryParams(r); err != nil {
			return err
		}
		me := mcpapi.Whoami(id, workRealm, s.Version, s.Demo)
		if s.Parts != nil {
			me.Tools = mcpapi.Offered(me.Tools, s.Parts())
		}
		for _, o := range s.Modules.Offered(r.Context(), id) {
			me.Tools = append(me.Tools, o.Name)
		}
		writeJSON(w, http.StatusOK, me)
		return nil
	}
}

func (s *server) memorySearch(w http.ResponseWriter, r *http.Request, id *domain.Identity) error {
	q, err := queryParams(r, "q", "space", "limit", "cursor")
	if err != nil {
		return err
	}
	limit, err := limitParam(q)
	if err != nil {
		return err
	}
	page, err := s.Memories.Search(r.Context(), id, domain.MemoryQuery{
		Text: q.Get("q"), Space: q.Get("space"), Limit: limit, Cursor: q.Get("cursor")})
	if err != nil {
		return err
	}
	if page.Items == nil {
		page.Items = []domain.Memory{}
	}
	writeJSON(w, http.StatusOK, page)
	return nil
}

// quickSearch is the search while typing over memories and tasks. Each source
// checks the caller's tool and visibility itself.
func (s *server) quickSearch(w http.ResponseWriter, r *http.Request, id *domain.Identity) error {
	q, err := queryParams(r, "q", "limit")
	if err != nil {
		return err
	}
	if !id.CanUseTool(domain.ToolMemorySearch) && !id.CanUseTool(domain.ToolTaskList) && s.Modules == nil {
		return domain.ErrForbidden
	}
	limit := domain.DefaultQuickLimit
	if q.Has("limit") {
		limit, err = strconv.Atoi(q.Get("limit"))
		if err != nil || limit < 1 || limit > domain.MaxQuickLimit {
			return domain.ErrInvalid.WithMessage(i18n.T("limit musí být 1 až ") + strconv.Itoa(domain.MaxQuickLimit) + ".")
		}
	}
	items, err := search.Find(r.Context(), id, domain.SearchQuery{Text: q.Get("q"), Limit: limit}, s.Memories, s.Tasks, s.moduleSearch()...)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
	return nil
}

func (s *server) memorySave(w http.ResponseWriter, r *http.Request, id *domain.Identity) error {
	var in domain.MemoryInput
	if err := readJSON(w, r, maxJSONBytes, &in); err != nil {
		return err
	}
	m, err := s.Memories.Save(r.Context(), id, in)
	if err != nil {
		return err
	}
	w.Header().Set("Location", "/v1/memories/"+m.ID)
	writeJSON(w, http.StatusCreated, m)
	return nil
}

func (s *server) memoryGet(w http.ResponseWriter, r *http.Request, id *domain.Identity) error {
	m, err := s.Memories.Get(r.Context(), id, r.PathValue("id"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, m)
	return nil
}

func (s *server) memoryUpdate(w http.ResponseWriter, r *http.Request, id *domain.Identity) error {
	var p domain.MemoryPatch
	if err := readJSON(w, r, maxJSONBytes, &p); err != nil {
		return err
	}
	// Widening who hears a record is confirmed by a person in the web UI.
	if p.VoiceAllowed != nil && *p.VoiceAllowed && id.ConnectionKind != domain.ConnSession {
		return domain.ErrForbidden.WithMessage(i18n.T("Zpřístupnění pro hlas potvrďte ve webové správě Hubu."))
	}
	m, err := s.Memories.Update(r.Context(), id, r.PathValue("id"), p)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, m)
	return nil
}

// memoryDelete is refused to API clients: deleting is confirmed in the web UI.
func (s *server) memoryDelete(w http.ResponseWriter, r *http.Request, id *domain.Identity) error {
	if id.ConnectionKind != domain.ConnSession {
		return domain.ErrForbidden.WithMessage(i18n.T("Mazání potvrďte ve webové správě Hubu."))
	}
	q, err := queryParams(r, "version")
	if err != nil {
		return err
	}
	version, err := strconv.Atoi(q.Get("version"))
	if err != nil || version < 1 {
		return domain.ErrInvalid.WithMessage(i18n.T("Uveďte parametr version."))
	}
	if err := s.Memories.Delete(r.Context(), id, r.PathValue("id"), version); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *server) attachmentList(w http.ResponseWriter, r *http.Request, id *domain.Identity) error {
	items, err := s.Memories.ListAttachments(r.Context(), id, r.PathValue("id"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, list(items))
	return nil
}

// attachmentAdd takes the raw file as the body: ?filename= and Content-Type.
func (s *server) attachmentAdd(w http.ResponseWriter, r *http.Request, id *domain.Identity) error {
	q, err := queryParams(r, "filename")
	if err != nil {
		return err
	}
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || strings.HasPrefix(contentType, "multipart/") || q.Get("filename") == "" {
		return domain.ErrInvalid.WithMessage(i18n.T("Pošlete soubor jako tělo požadavku s Content-Type a parametrem filename."))
	}
	if r.ContentLength > domain.MaxAttachmentBytes {
		return domain.ErrTooLarge
	}
	a, err := s.Memories.AddAttachment(r.Context(), id, r.PathValue("id"), q.Get("filename"), contentType,
		// One byte over the limit, so the service can tell "too large" from a read error.
		http.MaxBytesReader(w, r.Body, domain.MaxAttachmentBytes+1))
	if err != nil {
		return err
	}
	w.Header().Set("Location", "/v1/attachments/"+a.ID)
	writeJSON(w, http.StatusCreated, a)
	return nil
}

func (s *server) attachmentGet(w http.ResponseWriter, r *http.Request, id *domain.Identity) error {
	a, data, err := s.Memories.GetAttachment(r.Context(), id, r.PathValue("id"))
	if err != nil {
		return err
	}
	// Uploaded content is only ever downloaded, never rendered on this origin.
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": a.Filename})
	if disposition == "" {
		disposition = "attachment"
	}
	h := w.Header()
	h.Set("Content-Type", a.ContentType)
	h.Set("Content-Disposition", disposition)
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	h.Set("Content-Length", strconv.Itoa(len(data)))
	_, _ = w.Write(data)
	return nil
}

// lazyWriter sends the export headers with the first record, so an earlier
// failure can still be reported as an ordinary error.
type lazyWriter struct {
	w       http.ResponseWriter
	started bool
}

func (l *lazyWriter) start() {
	if l.started {
		return
	}
	l.started = true
	l.w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	l.w.Header().Set("Content-Disposition", `attachment; filename="export.jsonl"`)
}

func (l *lazyWriter) Write(b []byte) (int, error) {
	l.start()
	return l.w.Write(b)
}

func (s *server) export(w http.ResponseWriter, r *http.Request, id *domain.Identity) error {
	if _, err := queryParams(r); err != nil {
		return err
	}
	out := &lazyWriter{w: w}
	if err := s.Memories.Export(r.Context(), id, out); err != nil {
		if !out.started {
			return err
		}
		slog.ErrorContext(r.Context(), "export interrupted", "correlation_id", domain.CorrelationFrom(r.Context()))
		panic(http.ErrAbortHandler) // a truncated file must not look complete
	}
	if s.Modules != nil {
		if err := core.Export(r.Context(), s.Modules, id, out); err != nil {
			slog.ErrorContext(r.Context(), "export interrupted", "correlation_id", domain.CorrelationFrom(r.Context()))
			panic(http.ErrAbortHandler)
		}
	}
	out.start()
	return nil
}

// TaskResponse is the reply to POST /v1/tasks. DetailPath is relative to the
// listener that answered and differs between the family and the company one.
type TaskResponse struct {
	domain.Task
	DetailPath string `json:"detail_path"`
	Created    bool   `json:"created"`
}

// taskCreate answers 202 for a new task and 200 with the same ID for a repeat
// of the same request under the same idempotency key.
func (s *server) taskCreate(w http.ResponseWriter, r *http.Request, id *domain.Identity) error {
	var in domain.TaskInput
	if err := readJSON(w, r, maxJSONBytes, &in); err != nil {
		return err
	}
	t, created, err := s.Tasks.Create(r.Context(), id, in)
	if err != nil {
		return err
	}
	status := http.StatusAccepted
	if !created {
		status = http.StatusOK
	}
	w.Header().Set("Location", "/v1/tasks/"+t.ID)
	writeJSON(w, status, TaskResponse{Task: t, DetailPath: s.taskPath + t.ID, Created: created})
	return nil
}

func (s *server) taskList(w http.ResponseWriter, r *http.Request, id *domain.Identity) error {
	q, err := queryParams(r, "q", "space", "state", "limit", "cursor")
	if err != nil {
		return err
	}
	limit, err := limitParam(q)
	if err != nil {
		return err
	}
	if state := q.Get("state"); state != "" && !mcpapi.ValidTaskState(state) {
		return domain.ErrInvalid.WithMessage(i18n.T("Neznámý stav úkolu."))
	}
	page, err := s.Tasks.List(r.Context(), id, domain.TaskQuery{
		Text: q.Get("q"), Space: q.Get("space"), State: q.Get("state"), Limit: limit, Cursor: q.Get("cursor")})
	if err != nil {
		return err
	}
	if page.Items == nil {
		page.Items = []domain.Task{}
	}
	writeJSON(w, http.StatusOK, page)
	return nil
}

func (s *server) taskGet(w http.ResponseWriter, r *http.Request, id *domain.Identity) error {
	t, err := s.Tasks.Get(r.Context(), id, r.PathValue("id"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, t)
	return nil
}

func (s *server) taskEvents(w http.ResponseWriter, r *http.Request, id *domain.Identity) error {
	events, err := s.Tasks.Events(r.Context(), id, r.PathValue("id"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, list(events))
	return nil
}

func (s *server) taskCancel(w http.ResponseWriter, r *http.Request, id *domain.Identity) error {
	t, err := s.Tasks.Cancel(r.Context(), id, r.PathValue("id"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, t)
	return nil
}

func (s *server) homeList(w http.ResponseWriter, r *http.Request, id *domain.Identity) error {
	states, err := s.Home.Aliases(r.Context(), id)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, list(states))
	return nil
}

func (s *server) homeRead(w http.ResponseWriter, r *http.Request, id *domain.Identity) error {
	state, err := s.Home.Read(r.Context(), id, r.PathValue("alias"))
	if err != nil {
		return err
	}
	state.Demo = state.Demo || s.Demo
	state.MeasuredAt = state.MeasuredAt.UTC()
	writeJSON(w, http.StatusOK, mcpapi.HomeReading{
		HomeState:       state,
		MeasuredAtUTC:   state.MeasuredAt.Format(time.RFC3339),
		MeasuredAtLocal: state.MeasuredAt.In(s.Location).Format(time.RFC3339),
	})
	return nil
}

func (s *server) invoiceSummary(w http.ResponseWriter, r *http.Request, id *domain.Identity) error {
	q, err := queryParams(r, "as_of")
	if err != nil {
		return err
	}
	if !mcpapi.HasWorkAccess(id) {
		return domain.ErrForbidden
	}
	asOf, err := mcpapi.ParseAsOf(q.Get("as_of"), s.Location)
	if err != nil {
		return err
	}
	if s.WorkInvoices == nil {
		return domain.ErrUnavailable
	}
	summary, err := s.WorkInvoices.Summary(r.Context(), asOf)
	if err != nil {
		return err
	}
	summary.Demo = summary.Demo || s.Demo
	writeJSON(w, http.StatusOK, summary)
	return nil
}

// Items wraps plain lists so fields can be added later.
type Items[T any] struct {
	Items []T `json:"items"`
}

func list[T any](items []T) Items[T] {
	if items == nil {
		items = []T{}
	}
	return Items[T]{items}
}
