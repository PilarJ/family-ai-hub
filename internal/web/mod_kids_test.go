package web

import (
	"net/http"
	"strings"
	"testing"

	"familyhub/internal/famtest"
	"familyhub/internal/kids"
)

func init() {
	for _, p := range []string{"/kids/points", "/kids/tasks/{id}/done", "/kids/tasks/{id}/undo", "/kids/tasks/{id}/approve",
		"/kids/chores", "/kids/chores/{id}", "/kids/rewards", "/kids/rewards/{id}/request", "/kids/requests/{id}"} {
		unconfirmed[p] = "content"
	}
}

func TestKidsWeb(t *testing.T) {
	a, w := moduleApp(t)
	a.status(a.post("adam", "/kids/chores", "title", "Uklidit pokojíček", "icon", "room", "child", "dite", "points", "5", "approval", "1",
		"due", "2026-12-30", "freq", "daily", "request_id", "c1"), http.StatusSeeOther)
	a.status(a.post("adam", "/kids/rewards", "title", "Zmrzlina", "icon", "icecream", "price", "5", "request_id", "r1"), http.StatusSeeOther)
	get := func(who string) kids.Board { return famtest.Do[kids.Board](w, who, "kids_board", nil) }
	task := get("dite").Children[0].Chores[0].TaskID

	body := a.status(a.get("dite", "/kids"), http.StatusOK)
	for _, want := range []string{"Uklidit pokojíček", "🧹", "/kids/tasks/" + task + "/done", "Zmrzlina"} {
		if !strings.Contains(body, want) {
			t.Errorf("child view lacks %q", want)
		}
	}
	for _, not := range []string{"Nová povinnost", "Ke schválení", "Opravit body"} {
		if strings.Contains(body, not) {
			t.Errorf("child sees %q", not)
		}
	}
	if today := a.status(a.get("dite", "/today"), http.StatusOK); !strings.Contains(today, "/kids/tasks/"+task+"/done") {
		t.Error("child's today card")
	}
	to := a.post("dite", "/kids/tasks/"+task+"/done")
	a.status(to, http.StatusSeeOther)
	if !strings.Contains(to.Header().Get("Location"), "kids_waiting") {
		t.Error("waiting message")
	}
	a.status(a.post("dite", "/kids/tasks/"+task+"/approve", "approve", "1"), http.StatusForbidden)
	a.status(a.post("dite", "/kids/chores", "title", "x", "icon", "bed", "child", "dite"), http.StatusForbidden)
	a.status(a.post("dite", "/kids/points", "child", "dite", "delta", "100", "reason", "x"), http.StatusForbidden)
	if today := a.status(a.get("bara", "/today"), http.StatusOK); !strings.Contains(today, "Schválit") {
		t.Error("parent's today card")
	}
	a.status(a.post("bara", "/kids/tasks/"+task+"/approve", "approve", "1", "round", "1"), http.StatusSeeOther)
	body = a.status(a.get("adam", "/kids"), http.StatusOK)
	for _, want := range []string{"Nová povinnost", "Opravit body", "Nic nečeká."} {
		if !strings.Contains(body, want) {
			t.Errorf("parent view lacks %q", want)
		}
	}
	a.status(a.post("dite", "/kids/rewards/"+get("adam").Rewards[0].ID+"/request"), http.StatusSeeOther)
	a.status(a.post("adam", "/kids/requests/"+get("adam").Requests[0].ID, "approve", "1"), http.StatusSeeOther)
	a.status(a.post("adam", "/kids/points", "child", "dite", "delta", "3", "reason", "pomoc", "request_id", "a1"), http.StatusSeeOther)
	if body = a.status(a.get("dite", "/kids/points"), http.StatusOK); !strings.Contains(body, "odměna") || !strings.Contains(body, "pomoc") {
		t.Error("history")
	}
	k := get("adam").Chores[0]
	a.status(a.post("adam", "/kids/chores/"+k.ID, "version", "1", "title", "Pokojíček", "points", "7", "end", "1"), http.StatusSeeOther)
	if got := get("adam").Chores[0]; got.Active || got.Points != 7 {
		t.Errorf("chore: %+v", got)
	}
	if body = a.status(a.get("cizi", "/kids"), http.StatusOK); strings.Contains(body, "Pokojíček") {
		t.Error("stranger sees chores")
	}
}
