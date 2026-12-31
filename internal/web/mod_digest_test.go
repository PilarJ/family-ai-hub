package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"familyhub/internal/domain"
	"familyhub/internal/famtest"
)

func init() { unconfirmed["/digest/settings"] = "one's own digest" }

func TestDigestWeb(t *testing.T) {
	a, w := moduleApp(t)
	famtest.Do[any](w, "adam", "todo_create", famtest.Args{"title": "Zavolat <b>", "due": "2026-12-30"})
	if body := a.status(a.get("adam", "/digest"), http.StatusOK); !strings.Contains(body, "Zavolat &lt;b&gt;") {
		t.Error("own digest")
	}
	if body := a.status(a.get("adam", "/digest?audience=family"), http.StatusOK); strings.Contains(body, "Zavolat") {
		t.Error("private task in the family digest")
	}
	a.status(a.post("adam", "/digest/settings", "enabled", "1", "time", "06:30", "day", "1", "day", "4", "section", "tasks", "channel", "hub"), http.StatusSeeOther)
	body := a.status(a.get("adam", "/digest/settings"), http.StatusOK)
	if !strings.Contains(body, `value="06:30"`) {
		t.Error("saved time")
	}
	if today := a.status(a.get("adam", "/today"), http.StatusOK); !strings.Contains(today, "posílá se v 06:30") {
		t.Error("today card")
	}
	a.status(a.post("adam", "/digest/settings", "time", "06:30", "channel", "hub"), http.StatusBadRequest)
	a.status(a.get("dite", "/digest"), http.StatusOK)
}

// houseOff is Home Assistant with that part of the Hub switched off.
type houseOff struct{}

func (houseOff) Read(context.Context, *domain.Identity, string) (domain.HomeState, error) {
	return domain.HomeState{}, domain.ErrUnavailable
}

func (houseOff) Aliases(context.Context, *domain.Identity) ([]domain.HomeState, error) {
	return nil, domain.ErrUnavailable
}

// D12: neither Home Assistant nor a right to the settings is needed for the
// pages to work.
func TestDigestWithoutHomeAndWithoutSettings(t *testing.T) {
	a, w := moduleApp(t)
	w.Runner.Env.Home = houseOff{}
	body := a.status(a.get("adam", "/digest/settings"), http.StatusOK)
	if strings.Contains(body, `name="weather"`) {
		t.Error("a choice of weather without Home Assistant")
	}
	a.status(a.post("adam", "/digest/settings", "enabled", "1", "time", "06:30", "day", "1", "section", "tasks", "channel", "hub"), http.StatusSeeOther)

	w.IDs["adam"].Principal.AllowedTools = []string{"digest_get"}
	today := a.status(a.get("adam", "/today"), http.StatusOK)
	if !strings.Contains(today, "Co nás dnes čeká?") || strings.Contains(today, "posílá se") {
		t.Error("card for an account without the settings:", today)
	}
}

// D12: a right taken away between the check and the operation leaves the plain
// card, it does not fail the page.
func TestDigestCardWhenTheRightGoesMeanwhile(t *testing.T) {
	_, w := moduleApp(t)
	// The request still carries the old rights, the database no longer does.
	_, err := w.Pool.Exec(t.Context(), `UPDATE principals SET allowed_tools='{digest_get}' WHERE id=$1`, w.IDs["adam"].Principal.ID)
	w.Must(err)
	u := &UI{cfg: Config{Modules: w.Runner}}
	card, err := digestToday(u, httptest.NewRequest(http.MethodGet, "/today", nil), w.IDs["adam"])
	if err != nil || len(card.Items) != 1 || card.Items[0].Meta != "" {
		t.Fatal(card, err)
	}
}
