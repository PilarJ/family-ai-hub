package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// rssStats is the resident memory of the api and worker processes.
type rssStats struct {
	Samples    int              `json:"samples"`
	Failed     int              `json:"failed_samples"`
	PeakSum    int64            `json:"peak_summed_rss_bytes"`
	Peak       map[string]int64 `json:"peak_rss_bytes"`
	VmHWM      map[string]int64 `json:"vmhwm_bytes"`
	IntervalMS int64            `json:"interval_ms"`
}

// parseRSS reads the current and peak resident memory from a metrics page.
func parseRSS(body string) (rss, peak int64) {
	for line := range strings.Lines(body) {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		v, err := strconv.ParseFloat(f[1], 64)
		if err != nil {
			continue
		}
		switch f[0] {
		case "process_resident_memory_bytes", "hub_process_resident_memory_bytes":
			rss = int64(v)
		case "process_resident_memory_peak_bytes", "hub_process_peak_resident_memory_bytes":
			peak = int64(v)
		}
	}
	return rss, peak
}

// cmdRSS samples /metrics of the given targets every second. A sample counts
// only when every target answered, so the sum is never understated.
func cmdRSS(_ *reporter, args []string) error {
	fl := flag.NewFlagSet("rss", flag.ContinueOnError)
	tokenFile := fl.String("token-file", "", "file with the metrics token")
	out := fl.String("out", "", "where to write the result")
	duration := fl.Duration("duration", 5*time.Minute, "jak dlouho vzorkovat")
	interval := fl.Duration("interval", time.Second, "sample spacing")
	targets := map[string]string{}
	fl.Func("target", "name=metrics URL (repeatable)", func(s string) error {
		name, u, ok := strings.Cut(s, "=")
		if !ok {
			return errors.New("expected name=URL")
		}
		targets[name] = u
		return nil
	})
	if err := fl.Parse(args); err != nil {
		return err
	}
	if len(targets) == 0 {
		return errors.New("-target is missing")
	}
	token, err := os.ReadFile(*tokenFile)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), *duration)
	defer cancel()
	st := rssStats{Peak: map[string]int64{}, VmHWM: map[string]int64{}, IntervalMS: interval.Milliseconds()}
	tick := time.NewTicker(*interval)
	defer tick.Stop()
	hc := &http.Client{Timeout: 2 * time.Second}
	for ctx.Err() == nil {
		var sum int64
		ok := true
		for name, u := range targets {
			req, err := http.NewRequest(http.MethodGet, u, nil)
			if err != nil {
				return err
			}
			req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
			resp, err := hc.Do(req)
			if err != nil {
				ok = false
				continue
			}
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			resp.Body.Close()
			rss, peak := parseRSS(string(body))
			if rss == 0 {
				ok = false
				continue
			}
			sum += rss
			st.Peak[name] = max(st.Peak[name], rss)
			st.VmHWM[name] = max(st.VmHWM[name], peak)
		}
		if ok {
			st.Samples++
			st.PeakSum = max(st.PeakSum, sum)
		} else {
			st.Failed++
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
	}
	if st.Samples == 0 {
		return fmt.Errorf("no complete memory sample (%d failed)", st.Failed)
	}
	return writeJSONFile(*out, st)
}
