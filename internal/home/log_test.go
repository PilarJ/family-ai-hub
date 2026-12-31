package home

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The other side chooses what an error of the HTTP library repeats, so the log
// names only the sort of the failure.
func TestLogRepeatsNothingOfTheAnswer(t *testing.T) {
	ha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "http://[tajny-token")
		w.WriteHeader(http.StatusFound)
	}))
	defer ha.Close()
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(old)
	c, s, _ := liveAdapter(t)
	c.set(ha.URL, "ha-token", []Entity{{Alias: "baterie", EntityID: "sensor.demo_battery_soc", Label: "Baterie"}})
	if _, err := s.PushServices(t.Context()); err == nil {
		t.Error("services read")
	}
	if _, err := s.fetch(t.Context(), Entity{Alias: "baterie"}); err == nil {
		t.Error("entity read")
	}
	if log.Len() == 0 || strings.Contains(log.String(), "tajny") {
		t.Errorf("log: %s", log.String())
	}
}
