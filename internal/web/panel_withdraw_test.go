package web

import (
	"net/http"
	"testing"
	"time"

	"familyhub/internal/db"
	"familyhub/internal/domain"
)

// Taking a publication back waits for what the panel is just doing with it.
func TestPanelWithdrawalWaitsForAChange(t *testing.T) {
	a, w := moduleApp(t)
	path := "/settings/panel/" + w.IDs["panel"].Principal.Name + "/publish"
	a.status(a.post("adam", path, "module", domain.ModTodo, "password", ownerPass), http.StatusSeeOther)
	tx, err := w.Pool.Begin(t.Context())
	w.Must(err)
	defer tx.Rollback(t.Context()) //nolint:errcheck
	w.Must(db.HoldRights(t.Context(), tx))
	done := make(chan int, 1)
	go func() { done <- a.post("adam", path, "password", ownerPass).Code }()
	select {
	case code := <-done:
		t.Fatal("did not wait: ", code)
	case <-time.After(300 * time.Millisecond):
	}
	w.Must(tx.Commit(t.Context()))
	if code := <-done; code != http.StatusSeeOther {
		t.Fatal(code)
	}
}
