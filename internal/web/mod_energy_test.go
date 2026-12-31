package web

import (
	"html"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

func init() {
	unconfirmed["/energy/remind"] = "content"
	unconfirmed["/energy/config"] = "advice settings of the owner, not who may sign in"
	unconfirmed["/energy/appliances"] = "content"
	unconfirmed["/energy/appliances/{id}"] = "content"
}

func TestEnergyPages(t *testing.T) {
	a, w := moduleApp(t)
	body := a.status(a.get("adam", "/energy/config"), http.StatusOK)
	if !strings.Contains(body, `placeholder="např. 25"`) || strings.Contains(body, `value="25"`) {
		t.Error("an example must be only a placeholder")
	}
	a.status(a.post("adam", "/energy/config", "version", "0", "phases", "3", "breaker_a", "25", "fixed_buy_czk_kwh", "3,5"), http.StatusSeeOther)
	body = a.status(a.get("adam", "/energy/config"), http.StatusOK)
	if !strings.Contains(body, `value="3,5"`) {
		t.Error("not stored")
	}
	a.status(a.post("adam", "/energy/config", "version", "0"), http.StatusConflict)
	a.status(a.post("adam", "/energy/config", "version", "1", "breaker_a", "x"), http.StatusBadRequest)

	a.status(a.post("adam", "/energy/appliances", "name", "pračka", "profile", "15x2 45x0,3"), http.StatusSeeOther)
	a.status(a.post("adam", "/energy/appliances", "name", "x", "profile", "hodně"), http.StatusBadRequest)
	list := a.status(a.get("adam", "/energy/appliances"), http.StatusOK)
	path := regexp.MustCompile(`/energy/appliances/[0-9a-f-]{36}`).FindString(list)
	if path == "" {
		t.Fatal(list)
	}
	if body = a.status(a.get("adam", path), http.StatusOK); !strings.Contains(body, "15x2 45x0,3") {
		t.Error("profile")
	}
	a.status(a.post("adam", path, "version", "1", "name", "pračka", "profile", "60x1", "phase", "L1"), http.StatusSeeOther)

	ask := "/energy?appliance=pra%C4%8Dka&deadline=23%3A00"
	body = a.status(a.get("adam", ask), http.StatusOK)
	// 1 kWh × 3,5 Kč, nothing else was entered and the page says so.
	for _, want := range []string{"Doporučení", "asi 3,50 Kč", "nezapočtené", "Připomenout"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	a.status(a.get("adam", "/energy?appliance=pra%C4%8Dka&deadline=10%3A00"), http.StatusBadRequest)
	a.status(a.post("adam", "/energy/remind", "appliance", "pračka", "appliance", "", "deadline", "23:00", "request_id", "a"), http.StatusSeeOther)
	var todos int
	w.Must(w.Pool.QueryRow(t.Context(), `SELECT count(*) FROM todos`).Scan(&todos))
	if todos != 1 {
		t.Fatal("reminders", todos)
	}
	if body = a.status(a.get("adam", "/today"), http.StatusOK); !strings.Contains(body, "Energie") {
		t.Error("no card")
	}

	// Z6: the form of a window sends the start of every run, and exactly those
	// are stored.
	a.status(a.post("adam", "/energy/appliances", "name", "sušička", "profile", "60x1"), http.StatusSeeOther)
	body = a.status(a.get("adam", "/energy?appliance=pra%C4%8Dka&appliance=su%C5%A1i%C4%8Dka&deadline=23%3A45"), http.StatusOK)
	form := regexp.MustCompile(`(?s)action="/energy/remind">(.*?)</form>`).FindStringSubmatch(body)
	if form == nil {
		t.Fatal(body)
	}
	var fields, starts []string
	for _, m := range regexp.MustCompile(`name="([a-z_]+)" value="([^"]*)"`).FindAllStringSubmatch(form[1], -1) {
		fields = append(fields, m[1], html.UnescapeString(m[2]))
		if m[1] == "starts" {
			starts = append(starts, html.UnescapeString(m[2]))
		}
	}
	if len(starts) != 2 {
		t.Fatal("starts", starts)
	}
	a.status(a.post("adam", "/energy/remind", fields...), http.StatusSeeOther)
	var stored int
	w.Must(w.Pool.QueryRow(t.Context(), `SELECT count(*) FROM energy_runs WHERE starts_at IN ($1::text::timestamptz, $2::text::timestamptz)
		AND todo_id=(SELECT object_id FROM todos t JOIN objects o ON o.id=t.object_id WHERE o.title LIKE '%sušička%')`,
		starts[0], starts[1]).Scan(&stored))
	if stored != 2 {
		t.Fatal("stored as shown", stored)
	}

	// Z22: the page of the task tells the runs, not a text written once.
	var reminder string
	w.Must(w.Pool.QueryRow(t.Context(), `SELECT todo_id::text FROM energy_runs ORDER BY starts_at DESC LIMIT 1`).Scan(&reminder))
	if body = a.status(a.get("adam", "/todos/"+reminder), http.StatusOK); !strings.Contains(body, "Rezervované běhy: ") || !strings.Contains(body, "sušička ") {
		t.Error("the task does not tell its runs", body)
	}

	// Another adult of the family asks, but does not configure.
	a.status(a.get("bara", "/energy"), http.StatusOK)
	a.status(a.get("bara", "/energy/config"), http.StatusForbidden)
	a.status(a.post("bara", "/energy/config", "version", "1"), http.StatusForbidden)
	a.status(a.post("bara", "/energy/appliances", "name", "y", "profile", "1x1"), http.StatusForbidden)
	a.status(a.post("bara", path, "version", "2", "name", "z", "profile", "1x1"), http.StatusForbidden)
	a.status(a.get("dite", "/energy"), http.StatusNotFound)
	if body = a.status(a.get("cizi", "/energy"), http.StatusOK); strings.Contains(body, "pračka") {
		t.Error("an outsider sees the appliances")
	}
	a.status(a.get("cizi", path), http.StatusNotFound)
	a.status(a.get("panel", "/energy"), http.StatusForbidden)
}
