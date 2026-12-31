package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/mcpapi"
)

const (
	maxJSONBytes   = 64 << 10
	maxResultBytes = 4 << 20
)

// ErrorBody is the only error shape of the REST API.
type ErrorBody struct {
	Error struct {
		Code          string `json:"code"`
		Message       string `json:"message"`
		CorrelationID string `json:"correlation_id"`
	} `json:"error"`
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		err = domain.ErrTooLarge
	}
	e := mcpapi.PublicError(r.Context(), r.Method+" "+r.Pattern, err)
	var body ErrorBody
	body.Error.Code, body.Error.Message, body.Error.CorrelationID = e.Code, e.Message, domain.CorrelationFrom(r.Context())
	if e.Status == http.StatusUnauthorized && w.Header().Get("WWW-Authenticate") == "" {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	if e.Status == http.StatusTooManyRequests {
		w.Header().Set("Retry-After", "60")
	}
	writeJSON(w, e.Status, body)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v) // the client went away; nothing to do
}

// readJSON accepts exactly one JSON object with known fields.
func readJSON(w http.ResponseWriter, r *http.Request, limit int64, dst any) error {
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return &domain.Error{Code: domain.ErrInvalid.Code, Status: http.StatusUnsupportedMediaType,
			Message: i18n.T("Očekáván Content-Type application/json.")}
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil {
		return jsonError(err)
	}
	if _, err := d.Token(); err != io.EOF {
		return jsonError(err)
	}
	return nil
}

func jsonError(err error) error {
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		return domain.ErrTooLarge
	}
	// The decoder message can quote the input, so it is not passed on.
	return domain.ErrInvalid.WithMessage(i18n.T("Tělo požadavku není platný JSON se známými poli."))
}

// queryParams rejects unknown and repeated parameters.
func queryParams(r *http.Request, allowed ...string) (url.Values, error) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, domain.ErrInvalid.WithMessage(i18n.T("Neplatné parametry adresy."))
	}
	for name, values := range q {
		if !slices.Contains(allowed, name) || len(values) != 1 {
			return nil, domain.ErrInvalid.WithMessage(i18n.T("Neznámý nebo opakovaný parametr adresy."))
		}
	}
	return q, nil
}

func limitParam(q url.Values) (int, error) {
	if !q.Has("limit") {
		return domain.DefaultSearchLimit, nil
	}
	n, err := strconv.Atoi(q.Get("limit"))
	if err != nil || n < 1 || n > domain.MaxSearchLimit {
		return 0, domain.ErrInvalid.WithMessage(i18n.T("limit musí být 1 až ") + strconv.Itoa(domain.MaxSearchLimit) + ".")
	}
	return n, nil
}
