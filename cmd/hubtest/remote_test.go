package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// With the tunnel stopped Cloudflare answers for the address; an error of the
// Hub itself means requests still reach it.
func TestTunnelDownIsNotAServerError(t *testing.T) {
	old := httpClient.Transport
	defer func() { httpClient.Transport = old }()
	for status, want := range map[int]string{530: "pass", 502: "pass", 500: "fail", 200: "fail"} {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		httpClient.Transport = srv.Client().Transport
		var out bytes.Buffer
		if err := cmdLive(&reporter{out: &out}, []string{"-step", "down", "-url", srv.URL}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), `"status":"`+want+`"`) {
			t.Errorf("status %d, want %s: %s", status, want, out.String())
		}
		srv.Close()
	}
}
