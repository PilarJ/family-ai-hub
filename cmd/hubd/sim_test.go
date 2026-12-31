package main

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// B02 tells two simulators apart by what they answer.
func TestSimulatorBatteryValue(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	addr := freeAddr(t)
	t.Setenv("HUB_LISTEN", addr)
	t.Setenv("HUB_HA_TOKEN", "sim-token")
	t.Setenv("HUB_SIM_BATTERY", "31")
	done := make(chan error, 1)
	go func() { done <- runHASim(ctx, nil) }()
	defer func() { stop(); <-done }()
	for began := time.Now(); checkHealth(ctx, "http://"+addr+"/healthz") != nil; time.Sleep(20 * time.Millisecond) {
		if time.Since(began) > 10*time.Second {
			t.Fatal("not ready")
		}
	}
	req, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/api/states/sensor.demo_battery_soc", nil)
	req.Header.Set("Authorization", "Bearer sim-token")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if !strings.Contains(string(body), `"state":"31"`) {
		t.Fatal(string(body))
	}
}
