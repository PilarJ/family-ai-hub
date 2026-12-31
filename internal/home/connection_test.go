package home

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type memoryStore struct {
	url, token string
	err        error // of the next Save
}

func (m *memoryStore) Stored() (string, string, error) { return m.url, m.token, nil }
func (m *memoryStore) Save(u, token string) error {
	err := m.err
	m.url, m.token = u, token
	return err
}
func (m *memoryStore) Remove() error { m.url, m.token = "", ""; return nil }

// The api container is assumed compromised: the adapter alone keeps the token,
// never gives it out and never sends it to another address.
func TestAdapterConnection(t *testing.T) {
	const secret = "stored-secret-token"
	sim := httptest.NewServer(NewSim(secret))
	defer sim.Close()
	var received []string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received = append(received, r.Header.Get("Authorization"))
		_, _ = io.WriteString(w, `{"message":"API running."}`)
	}))
	defer other.Close()

	store := &memoryStore{}
	h, err := NewAdapter(AdapterConfig{Key: "key", Store: store,
		Live: func() (string, string, []Entity) { return "", "", nil }})
	if err != nil {
		t.Fatal(err)
	}
	ask := func(method, path, key string, body any) (int, string) {
		raw, _ := json.Marshal(body)
		r := httptest.NewRequest(method, path, strings.NewReader(string(raw)))
		r.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	put := func(address, token, want string) {
		t.Helper()
		code, body := ask(http.MethodPut, "/v1/connection", "key", testRequest{address, token})
		var got SaveResult
		if err := json.Unmarshal([]byte(body), &got); code != 200 || err != nil || got.Result != want {
			t.Fatalf("put %s: %d %s, want %s", address, code, body, want)
		}
	}
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		if code, _ := ask(method, "/v1/connection", "wrong", testRequest{sim.URL, "x"}); code != 401 {
			t.Fatal(method, "without the key", code)
		}
	}
	put(sim.URL, "", TestNotConfigured)
	put(sim.URL, "wrong-token", TestUnauthorized)
	put("file:///etc/passwd", secret, TestInvalidURL)
	if store.url != "" {
		t.Fatal("a failed connection was saved")
	}
	put(sim.URL, secret, TestOK)

	code, body := ask(http.MethodGet, "/v1/connection", "key", nil)
	var c Connection
	if err := json.Unmarshal([]byte(body), &c); code != 200 || err != nil || c != (Connection{URL: sim.URL, Connected: true}) {
		t.Fatal(code, body)
	}
	if strings.Contains(body, secret) {
		t.Fatal("the token is given out")
	}
	put(other.URL, "", TestTokenNeeded)
	for _, address := range []string{other.URL, ""} {
		ask(http.MethodPost, "/v1/test", "key", testRequest{address, ""})
	}
	for _, a := range received {
		if strings.Contains(a, secret) {
			t.Fatal("the stored token went to another address")
		}
	}
	if store.url != sim.URL || store.token != secret {
		t.Fatal("changed", store.url)
	}
	put(sim.URL, "", TestOK) // the stored pair, tested and kept

	store.err = ErrNotSynced
	_, body = ask(http.MethodPut, "/v1/connection", "key", testRequest{sim.URL, secret})
	var got SaveResult
	if err := json.Unmarshal([]byte(body), &got); err != nil || got != (SaveResult{Result: TestOK, Unsynced: true}) {
		t.Fatal("a change in force reported as", body)
	}
	if code, body := ask(http.MethodDelete, "/v1/connection", "key", nil); code != 200 || store.url != "" {
		t.Fatal(code, body)
	}
}
