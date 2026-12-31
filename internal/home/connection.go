package home

// The connection to Home Assistant is kept by the adapter alone. The Hub hands
// it an address and a token once; nothing here ever gives a token out.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"familyhub/internal/i18n"
)

// ConnectionStore keeps the address and the token as a pair.
type ConnectionStore interface {
	// Stored is all empty when nothing is set up and fails for a broken state.
	Stored() (haURL, token string, err error)
	Save(haURL, token string) error
	Remove() error
}

// ErrNotSynced means that the change is in force and only a secondary copy does
// not follow it yet.
var ErrNotSynced = errors.New(i18n.T("uloženo, pomocná kopie tokenu zatím nesouhlasí"))

// Connection is what may be known about the stored connection.
type Connection struct {
	URL       string `json:"url"`
	Connected bool   `json:"connected"`
	Broken    bool   `json:"broken"`
}

// SaveResult is one of the Test* results; only TestOK changed anything.
type SaveResult struct {
	Result   string `json:"result"`
	Unsynced bool   `json:"unsynced,omitempty"`
}

// connectionRoutes adds GET, PUT and DELETE /v1/connection.
func connectionRoutes(mux *http.ServeMux, guard func(func(http.ResponseWriter, *http.Request)) http.HandlerFunc,
	client *http.Client, store ConnectionStore) {
	// What is checked against the stored pair must still hold when it is saved.
	var changing sync.Mutex
	mux.HandleFunc("GET /v1/connection", guard(func(w http.ResponseWriter, _ *http.Request) {
		u, token, err := store.Stored()
		if err != nil {
			slog.Error("home assistant connection", "err", err)
			writeJSON(w, Connection{Broken: true})
			return
		}
		writeJSON(w, Connection{URL: u, Connected: u != "" && token != ""})
	}))
	mux.HandleFunc("PUT /v1/connection", guard(func(w http.ResponseWriter, r *http.Request) {
		var in testRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxTestRequest)).Decode(&in); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		changing.Lock()
		defer changing.Unlock()
		result, base, token := tryConnection(r.Context(), client, in, stored(store))
		out := SaveResult{Result: result}
		if result == TestOK {
			err := store.Save(base, token)
			switch {
			case errors.Is(err, ErrNotSynced):
				slog.Warn("home assistant connection saved", "err", err)
				out.Unsynced = true
			case err != nil:
				slog.Error("home assistant connection not saved", "err", err)
				http.Error(w, "not saved", http.StatusInternalServerError)
				return
			}
		}
		writeJSON(w, out)
	}))
	mux.HandleFunc("DELETE /v1/connection", guard(func(w http.ResponseWriter, _ *http.Request) {
		changing.Lock()
		defer changing.Unlock()
		out := SaveResult{Result: TestOK}
		err := store.Remove()
		switch {
		case errors.Is(err, ErrNotSynced):
			slog.Warn("home assistant connection removed", "err", err)
			out.Unsynced = true
		case err != nil:
			slog.Error("home assistant connection not removed", "err", err)
			http.Error(w, "not removed", http.StatusInternalServerError)
			return
		}
		writeJSON(w, out)
	}))
}

// stored is the pair as it is now; a broken state counts as none, so that a new
// address and token replace it.
func stored(store ConnectionStore) func() (string, string) {
	return func() (string, string) {
		u, token, err := store.Stored()
		if err != nil {
			return "", ""
		}
		return strings.TrimSpace(u), token
	}
}

// Connection asks the adapter what is stored.
func (s *Service) Connection(ctx context.Context) (Connection, error) {
	var out Connection
	err := s.call(ctx, http.MethodGet, "/v1/connection", nil, &out)
	return out, err
}

// Connect hands the adapter a new pair; an empty token means the stored one,
// which only goes to the address it was saved for. The adapter tests and saves.
func (s *Service) Connect(ctx context.Context, haURL, token string) (SaveResult, error) {
	var out SaveResult
	raw, err := json.Marshal(testRequest{haURL, token})
	if err != nil {
		return out, err
	}
	err = s.call(ctx, http.MethodPut, "/v1/connection", bytes.NewReader(raw), &out)
	return out, err
}

// Disconnect makes the adapter forget the address and the token.
func (s *Service) Disconnect(ctx context.Context) (SaveResult, error) {
	var out SaveResult
	err := s.call(ctx, http.MethodDelete, "/v1/connection", nil, &out)
	return out, err
}
