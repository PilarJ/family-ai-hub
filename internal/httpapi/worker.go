package httpapi

import (
	"net/http"

	"familyhub/internal/domain"
)

func (s *server) claim(w http.ResponseWriter, r *http.Request, n *domain.Node) error {
	var req domain.ClaimRequest
	if err := readJSON(w, r, maxJSONBytes, &req); err != nil {
		return err
	}
	a, err := s.Work.Claim(r.Context(), n, req)
	if err != nil {
		return err
	}
	if a == nil {
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	writeJSON(w, http.StatusOK, a)
	return nil
}

func (s *server) heartbeat(w http.ResponseWriter, r *http.Request, n *domain.Node) error {
	var req domain.HeartbeatRequest
	if err := readJSON(w, r, maxJSONBytes, &req); err != nil {
		return err
	}
	res, err := s.Work.Heartbeat(r.Context(), n, r.PathValue("id"), req)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, res)
	return nil
}

func (s *server) start(w http.ResponseWriter, r *http.Request, n *domain.Node) error {
	var req domain.StartRequest
	if err := readJSON(w, r, maxJSONBytes, &req); err != nil {
		return err
	}
	if err := s.Work.Start(r.Context(), n, r.PathValue("id"), req); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *server) result(w http.ResponseWriter, r *http.Request, n *domain.Node) error {
	var res domain.WorkResult
	if err := readJSON(w, r, maxResultBytes, &res); err != nil {
		return err
	}
	if err := s.Work.Complete(r.Context(), n, r.PathValue("id"), res); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	return nil
}
