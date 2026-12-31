package httpapi

import (
	"net/http"
	"strings"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
)

type route struct {
	pattern string
	handler http.HandlerFunc
}

// handlerFunc is an authenticated handler; a returned error becomes the reply.
type handlerFunc func(w http.ResponseWriter, r *http.Request, id *domain.Identity) error

// user guards a route with the same tool permission MCP applies.
func (s *server) user(tool string, h handlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r, id, err := s.authenticate(r)
		if err == nil && !id.CanUseTool(tool) {
			err = domain.ErrForbidden
		}
		if err == nil {
			err = h(w, r, id)
		}
		if err != nil {
			writeError(w, r, err)
		}
	}
}

// workUser is user for the company tasks: they also need the right to the
// overview they produce.
func (s *server) workUser(tool string, h handlerFunc) http.HandlerFunc {
	return s.user(tool, func(w http.ResponseWriter, r *http.Request, id *domain.Identity) error {
		if !id.CanReadWork() {
			return domain.ErrForbidden
		}
		return h(w, r, id)
	})
}

type nodeFunc func(w http.ResponseWriter, r *http.Request, n *domain.Node) error

// node accepts worker node tokens only; user tokens are unknown to this check.
func (s *server) node(h nodeFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := bearer(r)
		if token == "" {
			writeError(w, r, domain.ErrUnauthorized)
			return
		}
		n, err := s.Work.AuthenticateNode(r.Context(), token)
		if err == nil {
			info(r.Context()).principal = n.ID
			err = h(w, r, n)
		}
		if err != nil {
			writeError(w, r, err)
		}
	}
}

func (s *server) userRoutes() []route {
	return []route{
		{"GET /v1/me", s.user(domain.ToolWhoami, s.me(false))},
		{"GET /v1/search", s.user(domain.ToolWhoami, s.quickSearch)},
		{"GET /v1/memories", s.user(domain.ToolMemorySearch, s.memorySearch)},
		{"POST /v1/memories", s.user(domain.ToolMemorySave, s.memorySave)},
		{"GET /v1/memories/{id}", s.user(domain.ToolMemorySearch, s.memoryGet)},
		{"PATCH /v1/memories/{id}", s.user(domain.ToolMemoryUpdate, s.memoryUpdate)},
		{"DELETE /v1/memories/{id}", s.user(domain.ToolMemoryUpdate, s.memoryDelete)},
		{"GET /v1/memories/{id}/attachments", s.user(domain.ToolMemorySearch, s.attachmentList)},
		{"POST /v1/memories/{id}/attachments", s.user(domain.ToolMemorySave, s.attachmentAdd)},
		{"GET /v1/attachments/{id}", s.user(domain.ToolMemorySearch, s.attachmentGet)},
		{"GET /v1/export", s.user(domain.ToolMemorySearch, s.export)},
		{"POST /v1/tasks", s.user(domain.ToolTaskCreate, s.taskCreate)},
		{"GET /v1/tasks", s.user(domain.ToolTaskList, s.taskList)},
		{"GET /v1/tasks/{id}", s.user(domain.ToolTaskGet, s.taskGet)},
		{"GET /v1/tasks/{id}/events", s.user(domain.ToolTaskGet, s.taskEvents)},
		{"POST /v1/tasks/{id}/cancel", s.user(domain.ToolTaskCreate, s.taskCancel)},
		{"GET /v1/home/entities", s.user(domain.ToolHomeRead, s.homeList)},
		{"GET /v1/home/entities/{alias}", s.user(domain.ToolHomeRead, s.homeRead)},
	}
}

func (s *server) nodeRoutes() []route {
	return []route{
		{"POST /v1/work/claim", s.node(s.claim)},
		{"POST /v1/work/{id}/heartbeat", s.node(s.heartbeat)},
		{"POST /v1/work/{id}/start", s.node(s.start)},
		{"POST /v1/work/{id}/result", s.node(s.result)},
	}
}

func (s *server) workRoutes() []route {
	return []route{
		{"GET /v1/me", s.user(domain.ToolWhoami, s.me(true))},
		{"GET /v1/work-invoices/summary", s.user(domain.ToolWorkInvoices, s.invoiceSummary)},
		{"POST /v1/tasks", s.workUser(domain.ToolTaskCreate, s.taskCreate)},
		{"GET /v1/tasks", s.workUser(domain.ToolTaskList, s.taskList)},
		{"GET /v1/tasks/{id}", s.workUser(domain.ToolTaskGet, s.taskGet)},
	}
}

func (s *server) healthRoutes() []route {
	return []route{{"GET /healthz", s.healthz}, {"GET /readyz", s.readyz}}
}

func (s *server) opsRoutes() []route {
	return append(s.healthRoutes(), route{"GET /metrics", s.metricsPage})
}

func (s *server) mux(sets ...[]route) *http.ServeMux {
	mux := http.NewServeMux()
	for _, set := range sets {
		for _, r := range set {
			mux.HandleFunc(r.pattern, r.handler)
		}
	}
	return mux
}

// apiMux answers unknown paths and methods in the JSON error shape as well.
func (s *server) apiMux(sets ...[]route) *http.ServeMux {
	mux := s.mux(sets...)
	mux.HandleFunc("/v1/", func(w http.ResponseWriter, r *http.Request) {
		var allow []string
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPatch, http.MethodDelete} {
			probe := r.Clone(r.Context())
			probe.Method = method
			if _, pattern := mux.Handler(probe); pattern != "/v1/" && pattern != "" {
				allow = append(allow, method)
			}
		}
		if len(allow) > 0 {
			w.Header().Set("Allow", strings.Join(allow, ", "))
			writeError(w, r, &domain.Error{Code: domain.ErrInvalid.Code, Status: http.StatusMethodNotAllowed, Message: i18n.T("Metoda není povolena.")})
			return
		}
		writeError(w, r, domain.ErrNotFound)
	})
	return mux
}
