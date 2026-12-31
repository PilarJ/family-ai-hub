package home

// What the settings pages need: trying a connection and listing all entities
// for the picker. Both go through the adapter, which alone talks to HA.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"familyhub/internal/i18n"
)

const (
	testTimeout     = 6 * time.Second
	catalogTimeout  = 15 * time.Second
	maxCatalog      = 5000
	maxTestRequest  = 16 << 10
	maxCatalogBytes = 1 << 22
)

// Results of a connection test.
const (
	TestOK            = "ok"
	TestInvalidURL    = "invalid_url"
	TestNotConfigured = "not_configured"
	TestTokenNeeded   = "token_needed"
	TestUnauthorized  = "unauthorized"
	TestUnreachable   = "unreachable"
	TestNotHA         = "not_ha"
	TestRedirect      = "redirect"
)

type testRequest struct {
	URL   string `json:"url"`
	Token string `json:"token"`
}

type testResult struct {
	Result string `json:"result"`
}

// CatalogEntry is one Home Assistant entity offered for selection.
type CatalogEntry struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Unit  string `json:"unit,omitempty"`
	State string `json:"state"`
}

// ParseHAURL accepts an http(s) API root without credentials, query or fragment.
func ParseHAURL(s string) (string, error) {
	s = strings.TrimRight(strings.TrimSpace(s), "/")
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", errors.New(i18n.T("Adresa Home Assistantu musí začínat http:// nebo https://, například http://192.168.1.10:8123."))
	}
	return s, nil
}

func testHandler(client *http.Client, current func() (string, string)) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		var in testRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxTestRequest)).Decode(&in); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		result, _, _ := tryConnection(r.Context(), client, in, current)
		writeJSON(w, testResult{result})
	}
}

// tryConnection returns the result and the pair that was tried.
func tryConnection(ctx context.Context, client *http.Client, in testRequest, current func() (string, string)) (result, base, token string) {
	storedURL, storedToken := current()
	base, token = storedURL, strings.TrimSpace(in.Token)
	if strings.TrimSpace(in.URL) != "" {
		u, err := ParseHAURL(in.URL)
		if err != nil {
			return TestInvalidURL, base, token
		}
		base = u
	}
	if token == "" {
		// The stored token goes only to the address it was saved for.
		if storedToken != "" && base != storedURL {
			return TestTokenNeeded, base, token
		}
		token = storedToken
	}
	if base == "" || token == "" {
		return TestNotConfigured, base, token
	}
	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/", nil)
	if err != nil {
		return TestInvalidURL, base, token
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := client.Do(req)
	if err != nil {
		slog.Debug("home assistant test failed", "err", err)
		return TestUnreachable, base, token
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden:
		return TestUnauthorized, base, token
	case res.StatusCode >= 300 && res.StatusCode < 400:
		return TestRedirect, base, token
	}
	var body struct {
		Message string `json:"message"`
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, 4<<10))
	if err != nil || res.StatusCode != http.StatusOK || json.Unmarshal(bytes.TrimSpace(raw), &body) != nil || body.Message == "" {
		return TestNotHA, base, token
	}
	return TestOK, base, token
}

func catalogHandler(client *http.Client) func(http.ResponseWriter, *http.Request, string, string, []Entity) {
	// The list of a large installation takes longer than one value.
	slow := *client
	slow.Timeout = catalogTimeout
	return func(w http.ResponseWriter, r *http.Request, base, token string, _ []Entity) {
		list, err := readCatalog(r.Context(), &slow, base, token)
		if err != nil {
			slog.Warn("home assistant list failed", "err", err)
			http.Error(w, "unavailable", http.StatusBadGateway)
			return
		}
		writeJSON(w, list)
	}
}

func readCatalog(ctx context.Context, client *http.Client, base, token string) ([]CatalogEntry, error) {
	out := []CatalogEntry{}
	err := eachState(ctx, client, base, token, func(s haState) {
		if len(out) >= maxCatalog || len(s.EntityID) > 255 || !entityIDPattern.MatchString(s.EntityID) {
			return
		}
		name, _ := s.Attributes["friendly_name"].(string)
		unit, _ := s.Attributes["unit_of_measurement"].(string)
		out = append(out, CatalogEntry{ID: s.EntityID, Name: clip(name, 100), Unit: clip(unit, 32), State: clip(s.State, 64)})
	})
	return out, err
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// Test tries a connection through the adapter; empty values mean the stored
// ones. It returns one of the Test* results.
func (s *Service) Test(ctx context.Context, haURL, token string) (string, error) {
	raw, err := json.Marshal(testRequest{haURL, token})
	if err != nil {
		return "", err
	}
	var out testResult
	err = s.call(ctx, http.MethodPost, "/v1/test", bytes.NewReader(raw), &out)
	return out.Result, err
}

// Catalog lists all entities of the connected Home Assistant.
func (s *Service) Catalog(ctx context.Context) ([]CatalogEntry, error) {
	var out []CatalogEntry
	err := s.call(ctx, http.MethodGet, "/v1/entities", nil, &out)
	return out, err
}

// IsNotConnected reports that Home Assistant is not set up.
func IsNotConnected(err error) bool { return errors.Is(err, errNotConnected) }

func (s *Service) call(ctx context.Context, method, path string, body io.Reader, out any) error {
	client := *s.http
	client.Timeout = catalogTimeout + time.Second
	res, err := s.do(ctx, &client, method, path, body)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	return json.NewDecoder(io.LimitReader(res.Body, maxCatalogBytes)).Decode(out)
}
