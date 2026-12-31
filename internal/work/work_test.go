package work

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"familyhub/internal/domain"
)

const token = "test-token-0123456789"

func reference(t *testing.T) *httptest.Server {
	t.Helper()
	d, err := LoadData("../../config/work/invoices.json")
	if err != nil {
		t.Fatal(err)
	}
	h, err := NewAdapter(d, token)
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s
}

func day(t *testing.T, s string) time.Time {
	t.Helper()
	d, err := time.Parse(dateLayout, s)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestControlTotals(t *testing.T) {
	raw, err := os.ReadFile("../../config/work/expected.json")
	if err != nil {
		t.Fatal(err)
	}
	var expected struct {
		Cases []struct {
			AsOf       string          `json:"as_of"`
			Currencies []CurrencyTotal `json:"currencies"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &expected); err != nil || len(expected.Cases) < 3 {
		t.Fatal(err)
	}
	c, err := NewHTTPClient(reference(t).URL, token)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range expected.Cases {
		got, err := c.Summary(context.Background(), day(t, tc.AsOf))
		if err != nil {
			t.Fatal(tc.AsOf, err)
		}
		if !reflect.DeepEqual(got.Currencies, tc.Currencies) || got.AsOf != tc.AsOf || !got.Demo {
			t.Errorf("%s: got %+v, want %+v", tc.AsOf, got, tc.Currencies)
		}
	}
}

func TestAmounts(t *testing.T) {
	for in, want := range map[string]string{"0": "0.00", "0.1": "0.10", "-0.05": "-0.05", "12100": "12100.00", "999999999999999.99": "999999999999999.99"} {
		minor, err := parseAmount(in)
		if err != nil || formatAmount(minor) != want {
			t.Errorf("%q: %q %v", in, formatAmount(minor), err)
		}
	}
	for _, bad := range []string{"", "1.234", "1,5", "01", "1e3", "+1", ".5", "1.", "1000000000000000", "NaN"} {
		if _, err := parseAmount(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// The machine readable contract and the client must agree on the money format.
func TestContractTotalPattern(t *testing.T) {
	raw, err := os.ReadFile("../../config/work/adapter-contract.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Components struct {
			Schemas struct {
				Summary struct {
					Properties struct {
						Currencies struct {
							Items struct {
								Properties struct {
									Total struct {
										Pattern string `json:"pattern"`
									} `json:"total"`
								} `json:"properties"`
							} `json:"items"`
						} `json:"currencies"`
					} `json:"properties"`
				} `json:"Summary"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(doc.Components.Schemas.Summary.Properties.Currencies.Items.Properties.Total.Pattern)
	for _, minor := range []int64{0, 5, -5, 100, -123456} {
		if !re.MatchString(formatAmount(minor)) {
			t.Errorf("contract rejects %s", formatAmount(minor))
		}
	}
}

func TestAdapterRejects(t *testing.T) {
	s := reference(t)
	for _, tc := range []struct {
		method, path, auth string
		status             int
	}{
		{"GET", "/invoices/summary?as_of=2026-01-01", "", 401},
		{"GET", "/invoices/summary?as_of=2026-01-01", "Bearer wrong-token-000000000", 401},
		{"GET", "/invoices/summary?as_of=2026-01-01", token, 401},
		{"GET", "/invoices/summary", "Bearer " + token, 400},
		{"GET", "/invoices/summary?as_of=2026-13-01", "Bearer " + token, 400},
		{"POST", "/invoices/summary?as_of=2026-01-01", "Bearer " + token, 405},
		{"DELETE", "/invoices/summary", "Bearer " + token, 405},
	} {
		req, _ := http.NewRequest(tc.method, s.URL+tc.path, nil)
		req.Header.Set("Authorization", tc.auth)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != tc.status || strings.Contains(string(body), "CZK") {
			t.Errorf("%s %s: %d", tc.method, tc.path, res.StatusCode)
		}
	}
	if _, err := NewAdapter(Data{}, "short"); err == nil {
		t.Error("short key accepted")
	}
}

func TestClientStrictValidation(t *testing.T) {
	ok := `{"as_of":"2026-01-01","currencies":[{"currency":"CZK","count":1,"total":"1.00"}],"source":"x","demo":false}`
	bad := []string{
		`{"as_of":"2026-01-02","currencies":[],"source":"x","demo":false}`,
		`{"as_of":"2026-01-01","currencies":null,"source":"x","demo":false}`,
		`{"as_of":"2026-01-01","currencies":[],"source":"","demo":false}`,
		strings.Replace(ok, `"1.00"`, `1.00`, 1),
		strings.Replace(ok, `"1.00"`, `"1"`, 1),
		strings.Replace(ok, `"CZK"`, `"czk"`, 1),
		strings.Replace(ok, `"count":1`, `"count":0`, 1),
		strings.Replace(ok, `"demo":false`, `"demo":false,"extra":1`, 1),
		strings.Replace(ok, `}],`, `},{"currency":"CZK","count":1,"total":"1.00"}],`, 1),
		ok + `{}`,
		ok + strings.Repeat(" ", maxResponseBytes),
		`<html>secret-body</html>`,
	}
	var body string
	status := http.StatusOK
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Location", "http://127.0.0.1:1/")
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	defer s.Close()
	c, err := NewHTTPClient(s.URL, token)
	if err != nil {
		t.Fatal(err)
	}
	body = ok
	if _, err := c.Summary(context.Background(), day(t, "2026-01-01")); err != nil {
		t.Fatal(err)
	}
	check := func(label string) {
		t.Helper()
		_, err := c.Summary(context.Background(), day(t, "2026-01-01"))
		if !errors.Is(err, domain.ErrUnavailable) {
			t.Errorf("%s accepted: %v", label, err)
		} else if regexp.MustCompile(`secret|127\.0\.0\.1|` + token).MatchString(err.Error()) {
			t.Errorf("error leaks: %v", err)
		}
	}
	for _, b := range bad {
		body = b
		check(b[:min(len(b), 120)])
	}
	body = ok
	for _, st := range []int{302, 401, 500} {
		status = st
		check("status")
	}
	s.Close()
	check("closed server")
	for _, u := range []string{"", "ftp://x", "http://u:p@host", "http://h?a=1", "host:80"} {
		if _, err := NewHTTPClient(u, token); err == nil {
			t.Errorf("%q accepted", u)
		}
	}
}

func TestLoadDataRejectsBadRecords(t *testing.T) {
	for _, rec := range []string{
		`{"number":"1","issued_on":"2026-01-01","currency":"CZK","amount":1,"status":"issued"}`,
		`{"number":"1","issued_on":"2026-01-01","currency":"CZK","amount":"1","status":"unknown"}`,
		`{"number":"1","issued_on":"1.1.2026","currency":"CZK","amount":"1","status":"issued"}`,
		`{"number":"","issued_on":"2026-01-01","currency":"CZK","amount":"1","status":"issued"}`,
	} {
		p := filepath.Join(t.TempDir(), "d.json")
		os.WriteFile(p, []byte(`{"source":"x","invoices":[`+rec+`]}`), 0o600)
		if _, err := LoadData(p); err == nil {
			t.Errorf("accepted %s", rec)
		}
	}
}

func TestBuiltinDataMatchesConfig(t *testing.T) {
	raw, err := os.ReadFile("../../config/work/invoices.json")
	if err != nil || string(raw) != string(builtin) {
		t.Fatal("internal/work/invoices.json differs from config/work/invoices.json", err)
	}
	if _, err := LoadData(""); err != nil {
		t.Fatal(err)
	}
}
