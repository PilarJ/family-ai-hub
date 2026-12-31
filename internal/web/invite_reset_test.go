package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type recovering struct{ *fake }

func (recovering) InviteResetsAccess(context.Context, string) (bool, error) { return true, nil }

func TestInvitePageAnnouncesRecovery(t *testing.T) {
	page := func(cfg Config) string {
		mux := http.NewServeMux()
		New(cfg).Routes(mux)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/invite/good", nil))
		return w.Body.String()
	}
	f := newFake()
	if strings.Contains(page(f.config()), "odvolají všechna") {
		t.Error("warning on first enrolment")
	}
	cfg := f.config()
	cfg.Sessions = recovering{f}
	if !strings.Contains(page(cfg), "odvolají všechna") {
		t.Error("no warning on recovery")
	}
}
