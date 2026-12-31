package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHealthURL(t *testing.T) {
	for name, c := range map[string]struct {
		env  map[string]string
		want string
	}{
		"private":      {map[string]string{"HUB_LISTEN": ":8080", "HUB_BASE_URL": "http://x", "HUB_TLS_CERT_FILE": ""}, "http://127.0.0.1:8080/healthz"},
		"private tls":  {map[string]string{"HUB_LISTEN": ":8443", "HUB_BASE_URL": "https://x", "HUB_TLS_CERT_FILE": "/c"}, "https://127.0.0.1:8443/healthz"},
		"public":       {map[string]string{"HUB_LISTEN": ":8081", "HUB_DATABASE_URL": "postgres://x"}, "http://127.0.0.1:8091/healthz"},
		"tunnel":       {map[string]string{"HUB_LISTEN": ":9101", "HUB_SETTINGS_DIR": "/settings"}, "http://127.0.0.1:9101/healthz"},
		"work":         {map[string]string{"HUB_LISTEN": ":8082", "HUB_BASE_URL": "http://x"}, "http://127.0.0.1:8082/healthz"},
		"ha-adapter":   {map[string]string{"HUB_LISTEN": ":8090"}, "http://127.0.0.1:8090/healthz"},
		"no variables": {map[string]string{}, "http://127.0.0.1:8080/healthz"},
	} {
		got := healthURL(func(k string) (string, bool) { v, ok := c.env[k]; return v, ok })
		if got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
}

func TestCheckHealth(t *testing.T) {
	status := http.StatusOK
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
	plain, secure := httptest.NewServer(h), httptest.NewTLSServer(h)
	defer plain.Close()
	defer secure.Close()
	for _, url := range []string{plain.URL, secure.URL} {
		if err := checkHealth(context.Background(), url); err != nil {
			t.Errorf("%s: %v", url, err)
		}
	}
	status = http.StatusServiceUnavailable
	if checkHealth(context.Background(), plain.URL) == nil {
		t.Error("503 reported healthy")
	}
	plain.Close()
	if checkHealth(context.Background(), plain.URL) == nil {
		t.Error("closed server reported healthy")
	}
}
