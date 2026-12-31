package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/energy"
	"familyhub/internal/famtest"
	"familyhub/internal/httpapi"
	"familyhub/internal/identity"
	"familyhub/internal/lists"
	"familyhub/internal/mcpapi"
	"familyhub/internal/meals"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/panel"
	"familyhub/internal/todo"

	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// household is the Hub as its clients see it: a chat over MCP, the pages, the
// panel account of Home Assistant over REST and a phone. Tokens are real.
type household struct {
	*famtest.World
	pages *app
	chat  *mcp.ClientSession
	api   http.Handler
	panel string
	phone *homePhone
}

type homePhone struct {
	mu   sync.Mutex
	sent []ops.PushMessage
}

func (p *homePhone) PushServices(context.Context) (ops.Phones, error) {
	return ops.Phones{Instance: "home", Services: []string{"mobile_app_bara"}}, nil
}

func (p *homePhone) Push(_ context.Context, m ops.PushMessage) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sent = append(p.sent, m)
	return nil
}

func newHousehold(t *testing.T) *household {
	t.Helper()
	pages, w := moduleApp(t)
	h := &household{World: w, pages: pages, phone: &homePhone{}}
	w.Runner.Env.Push = h.phone
	for _, m := range []string{domain.ModTodo, domain.ModLists, domain.ModAssets} {
		w.Publish("panel", m)
	}
	_, err := w.Pool.Exec(t.Context(), `INSERT INTO notify_devices(principal_id,service,instance,name,verified_at,created_at)
		VALUES($1,'mobile_app_bara','home','Telefon',$2,$2)`, w.IDs["bara"].Principal.ID, w.Clock())
	w.Must(err)

	accounts := identity.New(w.Pool)
	token := func(who string) string {
		s, _, err := accounts.CreatePAT(t.Context(), nil, w.IDs[who].Principal.Name, "test")
		w.Must(err)
		return s
	}
	h.panel = token("panel")
	h.api = httpapi.NewPrivate(httpapi.Deps{Auth: accounts, Modules: w.Runner, Audience: domain.AudiencePrivate, BaseURL: "https://hub.example.test",
		MCP: mcpapi.New(mcpapi.Config{Version: "test", Modules: w.Runner})})
	srv := httptest.NewServer(h.api)
	t.Cleanup(srv.Close)
	h.chat, err = mcp.NewClient(&mcp.Implementation{Name: "chat", Version: "1"}, nil).Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: srv.URL + "/mcp", HTTPClient: &http.Client{Transport: withToken(token("adam"))}, DisableStandaloneSSE: true}, nil)
	w.Must(err)
	t.Cleanup(func() { _ = h.chat.Close() })
	return h
}

type withToken string

func (tok withToken) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(tok))
	return http.DefaultTransport.RoundTrip(r)
}

// say is Adam's chat calling a tool.
func say[Out any](h *household, tool string, args famtest.Args) (out Out) {
	h.T.Helper()
	res, err := h.chat.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	h.Must(err)
	raw, err := json.Marshal(res.StructuredContent)
	h.Must(err)
	if res.IsError {
		all, _ := json.Marshal(res.Content)
		h.T.Fatalf("%s: %s", tool, all)
	}
	h.Must(json.Unmarshal(raw, &out))
	return out
}

// ha is a request of Home Assistant with the token of the panel.
func ha[Out any](h *household, method, path, body string) (out Out) {
	h.T.Helper()
	r := httptest.NewRequest(method, "https://hub.example.test"+path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+h.panel)
	r.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.api.ServeHTTP(rec, r)
	if rec.Code >= 300 {
		h.T.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body)
	}
	h.Must(json.Unmarshal(rec.Body.Bytes(), &out))
	return out
}

func (h *household) wall() panel.Summary {
	h.T.Helper()
	return ha[panel.Summary](h, "GET", "/v1/panel/summary", "")
}

func (h *household) page(who, path string) string {
	h.T.Helper()
	return h.pages.status(h.pages.get(who, path), http.StatusOK)
}

// The common path: said in a chat, seen on the pages and on the wall, announced
// on a phone, confirmed by its button through Home Assistant, done everywhere.
func TestFromChatOverWallAndPhoneBack(t *testing.T) {
	h := newHousehold(t)
	made := say[todo.Saved](h, "todo_create", famtest.Args{"title": "Vynést koš", "due": "20:00", "space": "family", "assignees": []string{"bara"}})
	secret := say[todo.Saved](h, "todo_create", famtest.Args{"title": "Koupit dárek", "due": "20:00"})

	if body := h.page("bara", "/todos"); !strings.Contains(body, "Vynést koš") || strings.Contains(body, "Koupit dárek") {
		t.Error("the page of the other parent")
	}
	if s := h.wall(); s.Tasks == nil || len(s.Tasks.Items) != 1 || s.Tasks.Items[0].ID != made.ID {
		t.Fatalf("wall: %+v", s.Tasks)
	}
	if body := h.page("bara", "/calendar"); !strings.Contains(body, "úkol 20:00") || strings.Contains(body, "Koupit dárek") {
		t.Error("the calendar does not show the task, or shows a private one")
	}
	h.SetClock("2026-12-30 20:00")
	for range 2 {
		h.Must((&notify.Worker{Runner: h.Runner}).Tick(t.Context()))
	}
	if len(h.phone.sent) != 1 || h.phone.sent[0].Title != "Vynést koš" || len(h.phone.sent[0].Actions) != 2 {
		t.Fatalf("phone: %+v", h.phone.sent)
	}
	ha[any](h, "POST", "/v1/notices/act", `{"action":"`+h.phone.sent[0].Actions[0].ID+`"}`)

	if got := say[todo.Saved](h, "todo_get", famtest.Args{"id": made.ID}); got.Status != todo.Done {
		t.Errorf("after the button: %+v", got)
	}
	if s := h.wall(); len(s.Tasks.Items) != 0 {
		t.Errorf("wall afterwards: %+v", s.Tasks)
	}
	if body := h.page("bara", "/todos"); strings.Contains(body, "Vynést koš") {
		t.Error("still open on the page")
	}
	if got := say[todo.Saved](h, "todo_get", famtest.Args{"id": secret.ID}); got.Status == todo.Done {
		t.Error("the button did another task")
	}
}

// Meal plan → shopping list → Home Assistant and back to the page.
func TestMealsShoppingWall(t *testing.T) {
	h := newHousehold(t)
	r := say[meals.Recipe](h, "recipe_create", famtest.Args{"name": "Rizoto", "portions": 2,
		"ingredients": []famtest.Args{{"text": "150 g rýže", "free": true}, {"text": "1 cibule"}}})
	say[any](h, "meal_plan_set", famtest.Args{"date": "2026-12-31", "meal": "dinner", "recipe": r.ID, "portions": 4})
	preview := say[meals.Shopping](h, "meal_shopping_preview", famtest.Args{"date": "2026-12-31"})
	if s := h.wall(); s.Shopping != nil && s.Shopping.Open != 0 {
		t.Fatal("a preview wrote to the list")
	}
	diff := say[lists.Diff](h, "meal_shopping_export", famtest.Args{"date": "2026-12-31", "token": preview.Token})

	s := h.wall()
	if s.Shopping == nil || s.Shopping.Open != 2 || s.Shopping.Items[0].Summary != "rýže (300 g)" {
		t.Fatalf("wall: %+v", s.Shopping)
	}
	ha[any](h, "POST", "/v1/list-items/check", `{"ids":["`+s.Shopping.Items[0].ID+`"]}`)
	if l := say[lists.List](h, "list_get", famtest.Args{"id": diff.ListID}); l.Open != 1 {
		t.Fatalf("after buying: %s", l.Text())
	}
	open, bought, _ := strings.Cut(h.page("bara", "/lists/"+diff.ListID), "<summary>Koupené (1)</summary>")
	if !strings.Contains(open, "cibule") || strings.Contains(open, "rýže") || !strings.Contains(bought, "<s>rýže (300 g)</s>") {
		t.Error("the page does not show what was bought at the wall")
	}
}

// Service done from the wall → one record → next term → agenda and wall.
func TestServiceNextTermAgenda(t *testing.T) {
	h := newHousehold(t)
	car := say[struct{ ID string }](h, "asset_create", famtest.Args{"type": "car", "name": "Octavia", "space": "family"})
	say[any](h, "maintenance_plan_create", famtest.Args{"asset": car.ID, "work": "výměna oleje", "next_date": "2026-12-30", "every_months": 12})
	s := h.wall()
	if len(s.Tasks.Items) != 1 {
		t.Fatalf("wall: %+v", s.Tasks)
	}
	ha[any](h, "POST", "/v1/todos/"+s.Tasks.Items[0].ID+"/complete", `{}`)
	last := say[struct {
		Items []struct{ Date string } `json:"items"`
	}](h, "service_log_list", famtest.Args{"asset": car.ID})
	if len(last.Items) != 1 {
		t.Fatalf("%d records", len(last.Items))
	}
	if s := h.wall(); len(s.Tasks.Items) != 0 || len(s.Service.Items) != 0 {
		t.Errorf("wall afterwards: %+v %+v", s.Tasks, s.Service)
	}
	h.SetClock("2027-12-20 08:00")
	if s := h.wall(); len(s.Service.Items) != 1 || s.Service.Items[0].Date != "2027-12-30" {
		t.Errorf("next term on the wall: %+v", s.Service)
	}
	if body := h.page("bara", "/calendar?from=2027-12-27"); !strings.Contains(body, "Octavia") {
		t.Error("the next term is not in the agenda")
	}
}

// Both parents finish the same work at once, one on the web, one on the wall.
func TestWebAndWallCompleteOnce(t *testing.T) {
	h := newHousehold(t)
	car := say[struct{ ID string }](h, "asset_create", famtest.Args{"type": "car", "name": "Octavia", "space": "family"})
	say[any](h, "maintenance_plan_create", famtest.Args{"asset": car.ID, "work": "výměna oleje", "next_date": "2026-12-30", "every_months": 12})
	task := h.wall().Tasks.Items[0].ID

	var together sync.WaitGroup
	for _, complete := range []func() int{
		func() int { return h.pages.post("bara", "/todos/"+task+"/complete").Code },
		func() int {
			r := httptest.NewRequest("POST", "https://hub.example.test/v1/todos/"+task+"/complete", strings.NewReader(`{}`))
			r.Header.Set("Authorization", "Bearer "+h.panel)
			r.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.api.ServeHTTP(rec, r)
			return rec.Code
		},
	} {
		together.Go(func() {
			if code := complete(); code >= 400 {
				t.Errorf("status %d", code)
			}
		})
	}
	together.Wait()

	next := func() (ids []string) {
		rows, err := h.Pool.Query(t.Context(), `SELECT object_id::text FROM todos WHERE status='open'`)
		h.Must(err)
		ids, err = pgx.CollectRows(rows, pgx.RowTo[string])
		h.Must(err)
		return ids
	}
	var terms [][]string // the scheduler makes the task of the next term on its day, once
	for _, at := range []string{"2027-12-30 08:00", "2027-12-30 12:00", "2027-12-31 08:00"} {
		h.SetClock(at)
		h.Must((&notify.Worker{Runner: h.Runner}).Tick(t.Context()))
		terms = append(terms, next())
	}
	if first := terms[0]; len(first) != 1 || first[0] == task || !slices.Equal(first, terms[1]) || !slices.Equal(first, terms[2]) {
		t.Errorf("next terms: %v", terms)
	}
	var done, logs int
	h.Must(h.Pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM todos WHERE status='done'),(SELECT count(*) FROM service_logs)`).Scan(&done, &logs))
	if done != 1 || logs != 1 {
		t.Errorf("%d completions, %d records", done, logs)
	}
}

// Two cars and one name of work, asked in a chat and read on the pages.
func TestTwoCarsFromChat(t *testing.T) {
	h := newHousehold(t)
	cars := map[string]string{}
	for _, name := range []string{"modré auto", "červené auto"} {
		cars[name] = say[struct{ ID string }](h, "asset_create", famtest.Args{"type": "car", "name": name, "space": "family"}).ID
	}
	type answer struct {
		Status string
		Record *struct {
			AssetID string `json:"asset_id"`
		}
	}
	work := func(asset string) answer {
		return say[answer](h, "service_log_create", famtest.Args{"asset": asset, "work": "výměna stěračů"})
	}
	if q := work("auto"); q.Status != "question" || q.Record != nil {
		t.Fatalf("which car: %+v", q)
	}
	if got := work("modré auto"); got.Record == nil || got.Record.AssetID != cars["modré auto"] {
		t.Fatalf("recorded: %+v", got)
	}
	for name, want := range map[string]bool{"modré auto": true, "červené auto": false} {
		if got := strings.Contains(h.page("bara", "/assets/"+cars[name]), "výměna stěračů"); got != want {
			t.Errorf("%s shows the work: %v", name, got)
		}
	}
}

// meters is the home as the energy advice reads it.
type meters map[string]domain.HomeState

func (m meters) Read(_ context.Context, _ *domain.Identity, alias string) (domain.HomeState, error) {
	s, ok := m[alias]
	if !ok {
		return s, domain.ErrNotFound
	}
	return s, nil
}

func (m meters) Aliases(context.Context, *domain.Identity) (all []domain.HomeState, err error) {
	for _, s := range m {
		all = append(all, s)
	}
	return all, nil
}

// Advice of the energy part writes nothing; the time the person confirms
// becomes one reminder, read and finished in a chat and on a page.
func TestEnergyAdviceConfirmed(t *testing.T) {
	h := newHousehold(t)
	now := h.Clock()
	var prices []map[string]any
	for i, v := range []float64{5, 4, 1, 2, 3} {
		prices = append(prices, map[string]any{"start": now.Add(time.Duration(i) * time.Hour).Format(time.RFC3339), "value": v})
	}
	series, err := json.Marshal(prices)
	h.Must(err)
	h.Runner.Env.Home = meters{
		"load": {Alias: "load", Label: "Spotřeba", Value: "500", Unit: "W", MeasuredAt: now},
		"buy":  {Alias: "buy", Label: "Cena", Value: "5", Unit: "CZK/kWh", MeasuredAt: now, Series: series},
	}
	famtest.Do[any](h.World, "adam", "energy_config_set", famtest.Args{"config": famtest.Args{"phases": 1, "breaker_a": 25,
		"roles": famtest.Args{"load_power": famtest.Args{"alias": "load"}, "price_buy": famtest.Args{"alias": "buy"}}}})
	famtest.Do[any](h.World, "adam", "energy_appliance_create", famtest.Args{"name": "pračka", "phase": "L1", "profile": []famtest.Args{{"minutes": 60, "kw": 2}}})

	tasks := func() (n int) {
		h.Must(h.Pool.QueryRow(t.Context(), `SELECT count(*) FROM todos`).Scan(&n))
		return n
	}
	ask := famtest.Args{"appliances": []string{"pračka"}, "deadline": "23:30"}
	advice := say[energy.Advice](h, "energy_plan", ask)
	if !advice.Possible || !advice.Best.Start.Equal(now.Add(2*time.Hour)) || tasks() != 0 {
		t.Fatalf("advice %+v, %d tasks", advice, tasks())
	}
	made := say[energy.Reminder](h, "energy_remind", famtest.Args{"appliances": []string{"pračka"}, "start": advice.Best.Start.Format(time.RFC3339)})
	if !made.Window.Start.Equal(advice.Best.Start) || tasks() != 1 {
		t.Fatalf("reminder %+v, %d tasks", made, tasks())
	}

	h.SetClock("2026-12-30 21:00")
	for range 2 {
		h.Must((&notify.Worker{Runner: h.Runner}).Tick(t.Context()))
	}
	if in := say[notify.Inbox](h, "notice_list", nil); len(in.Items) != 1 || in.Items[0].RecordID != made.TodoID {
		t.Fatalf("inbox: %+v", in.Items)
	}
	has(t, h.page("adam", "/notices"), "pračk")
	h.pages.status(h.pages.post("adam", "/todos/"+made.TodoID+"/complete"), http.StatusSeeOther)
	if got := say[todo.Saved](h, "todo_get", famtest.Args{"id": made.TodoID}); got.Status != todo.Done {
		t.Errorf("after the page: %+v", got)
	}
}
