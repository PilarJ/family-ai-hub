package web

import (
	"net/http"
	"os"
	"testing"

	"familyhub/internal/ui"
)

// TestServeDev runs the UI over fakes for visual checks:
//
//	WEB_DEV_ADDR=127.0.0.1:8765 go test -run TestServeDev -timeout 0 ./internal/web/
//
// Log in by opening /dev/login?as=adam (or eva, nina).
func TestServeDev(t *testing.T) {
	addr := os.Getenv("WEB_DEV_ADDR")
	if addr == "" {
		t.Skip("WEB_DEV_ADDR not set")
	}
	f := newFake()
	cfg := f.config()
	mux := http.NewServeMux()
	New(cfg).Routes(mux)
	mux.Handle("/static/", ui.Static())
	mux.HandleFunc("GET /dev/login", func(w http.ResponseWriter, r *http.Request) {
		cfg.SetSession(w, r.URL.Query().Get("as"), false)
		http.Redirect(w, r, "/memories", http.StatusSeeOther)
	})
	t.Log("listening on " + addr)
	if err := http.ListenAndServe(addr, mux); err != nil {
		t.Fatal(err)
	}
}
