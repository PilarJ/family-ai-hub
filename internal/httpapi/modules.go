package httpapi

import (
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"
)

// moduleRoutes serves every operation of the family modules. The operation
// itself checks the rights, exactly as for MCP and the web.
func (s *server) moduleRoutes() []route {
	if s.Modules == nil {
		return nil
	}
	var out []route
	for _, o := range s.Modules.Catalog.All() {
		out = append(out, route{o.Route, s.module(o)})
	}
	return append(out,
		route{"POST /v1/records/{id}/files", s.plain(s.fileAdd)},
		route{"GET /v1/files/{id}", s.plain(s.fileGet(false))},
		route{"GET /v1/files/{id}/preview", s.plain(s.fileGet(true))},
	)
}

func (s *server) moduleSearch() []domain.SearchSource {
	if s.Modules == nil {
		return nil
	}
	return []domain.SearchSource{core.Search{Runner: s.Modules}}
}

// plain authenticates only; the tool is checked by the runner.
func (s *server) plain(h handlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r, id, err := s.authenticate(r)
		if err == nil {
			err = h(w, r, id)
		}
		if err != nil {
			writeError(w, r, err)
		}
	}
}

func (s *server) module(o ops.Op) http.HandlerFunc {
	return s.plain(func(w http.ResponseWriter, r *http.Request, id *domain.Identity) error {
		args, err := moduleArgs(w, r, o)
		if err != nil {
			return err
		}
		res, err := s.Modules.Do(r.Context(), id, o.Name, args)
		if err != nil {
			return err
		}
		status := http.StatusOK
		if _, repeated := res.Data.(json.RawMessage); o.Kind == ops.Create && !repeated {
			status = http.StatusCreated
		}
		writeJSON(w, status, res.Data)
		return nil
	})
}

// moduleArgs puts the path, the query (GET, DELETE) or the body together into
// the same parameters an MCP client sends.
func moduleArgs(w http.ResponseWriter, r *http.Request, o ops.Op) (json.RawMessage, error) {
	args := map[string]any{}
	props := o.Input["properties"].(map[string]any)
	if r.Method == http.MethodGet || r.Method == http.MethodDelete {
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			return nil, domain.ErrInvalid.WithMessage(i18n.T("Neplatné parametry adresy."))
		}
		for name, values := range q {
			prop, ok := props[name].(map[string]any)
			if !ok || len(values) != 1 {
				return nil, domain.ErrInvalid.WithMessage(i18n.T("Neznámý nebo opakovaný parametr adresy."))
			}
			if args[name], ok = queryValue(prop, values[0]); !ok {
				return nil, domain.ErrInvalid.WithMessage(i18n.T("Parametr ") + name + i18n.T(" nemá platnou hodnotu."))
			}
		}
	} else if r.ContentLength != 0 || r.Header.Get("Content-Type") != "" {
		if err := readJSON(w, r, 256<<10, &args); err != nil {
			return nil, err
		}
	}
	for name := range props {
		if v := r.PathValue(name); v != "" {
			if _, twice := args[name]; twice {
				return nil, domain.ErrInvalid.WithMessage(i18n.T("Parametr ") + name + i18n.T(" patří jen do adresy."))
			}
			args[name] = v
		}
	}
	return json.Marshal(args)
}

func queryValue(prop map[string]any, s string) (any, bool) {
	switch prop["type"] {
	case "integer":
		n, err := strconv.ParseInt(s, 10, 64)
		return n, err == nil
	case "number":
		n, err := strconv.ParseFloat(s, 64)
		return n, err == nil && n == n && n < 1e15 && n > -1e15
	case "boolean":
		b, err := strconv.ParseBool(s)
		return b, err == nil
	case "array":
		return strings.Split(s, ","), true
	case "string":
		return s, true
	}
	return nil, false
}

// fileAdd takes the raw file as the body.
func (s *server) fileAdd(w http.ResponseWriter, r *http.Request, id *domain.Identity) error {
	q, err := queryParams(r, "filename", "role")
	if err != nil {
		return err
	}
	kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || strings.HasPrefix(kind, "multipart/") || q.Get("filename") == "" || len(q.Get("role")) > 32 {
		return domain.ErrInvalid.WithMessage(i18n.T("Pošlete soubor jako tělo požadavku s Content-Type a parametrem filename."))
	}
	release, err := core.HoldUpload(r.Context())
	if err != nil {
		return err
	}
	defer release()
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(time.Minute)) // it may have waited
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, core.MaxFileBytes+1))
	if err != nil {
		return err
	}
	var f core.File
	err = s.Modules.Within(r.Context(), id, "record_files", "file.add", ops.Change, func(c *ops.Call) error {
		o, err := core.LockWritable(r.Context(), c, "", r.PathValue("id"), 0)
		if err == nil {
			f, err = core.AddFile(r.Context(), c, o, q.Get("role"), q.Get("filename"), data)
		}
		return err
	})
	if err != nil {
		return err
	}
	w.Header().Set("Location", "/v1/files/"+f.ID)
	writeJSON(w, http.StatusCreated, f)
	return nil
}

func (s *server) fileGet(preview bool) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request, id *domain.Identity) error {
		var f core.File
		var data []byte
		// Not a Read: opening a file is recorded in the audit.
		if err := s.Modules.Within(r.Context(), id, "record_files", "file.open", ops.Change, func(c *ops.Call) (err error) {
			f, data, err = core.OpenFile(r.Context(), c, r.PathValue("id"), preview)
			return err
		}); err != nil {
			return err
		}
		core.ServeFile(w, f, data, preview)
		return nil
	}
}
