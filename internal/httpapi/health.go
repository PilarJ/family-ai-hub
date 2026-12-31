package httpapi

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
)

// healthz only says the process serves requests.
func (s *server) healthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "version": s.Version})
}

// readyz checks the database and schema.
func (s *server) readyz(w http.ResponseWriter, r *http.Request) {
	if s.Ping != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		if err := s.Ping(ctx); err != nil {
			writeError(w, r, domain.ErrUnavailable.WithMessage(i18n.T("Databáze nebo schéma nejsou připravené.")))
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready", "version": s.Version})
}

func (s *server) metricsPage(w http.ResponseWriter, r *http.Request) {
	got, want := sha256.Sum256([]byte(bearer(r))), sha256.Sum256([]byte(s.MetricsToken))
	if s.MetricsToken == "" || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
		writeError(w, r, domain.ErrUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	s.metrics.write(w)
	if s.ExtraMetrics != nil {
		if err := s.ExtraMetrics(r.Context(), w); err != nil {
			_, _ = w.Write([]byte("# database metrics unavailable\n"))
		}
	}
}
