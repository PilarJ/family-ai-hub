package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// benchFault is what goes wrong in one stand-in measurement.
type benchFault struct {
	service string // has no container ...
	dump    int    // ... at this collection of logs (1-3 before a run, 4 at the end)
	logs    string // "docker logs" of the container with this name suffix fails
}

// The runs and the end of scripts/benchmark.sh execute as they are, with the
// real hubtest and load generator and a stand-in for Docker: what was really
// sent is looked for in the logs as the services wrote them, and every log the
// measured environment owes has to arrive at every collection.
func TestBenchmarkLogs(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "hubtest")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("%s %v", out, err)
	}
	var sent []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if raw, _ := io.ReadAll(r.Body); r.Method == http.MethodPost && sent == nil {
			sent = raw
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":"t1"}`)
	}))
	defer srv.Close()
	const token = "benchtoken-0123456789abcdef"
	// The services a demo installation switches on.
	const services = "postgres migrate api scheduler ha-adapter ha-sim demo-init worker applier"
	wrapper := filepath.Join(t.TempDir(), "hubtest")
	// Reconciliation and the verdict on the numbers are not what is tried here.
	if err := os.WriteFile(wrapper, []byte(`#!/bin/sh
case "$1" in
reconcile) exit 0 ;;
report) for a in "$@"; do [ "$a" != -failed ] || exit 1; done; exit 0 ;;
esac
exec '`+bin+`' "$@"
`), 0o700); err != nil {
		t.Fatal(err)
	}
	// run returns the output and the exit status; leak is what api logs.
	run := func(t *testing.T, leak func(instruction string) string, fault benchFault) (string, int, string) {
		b := t.TempDir()
		for _, d := range []string{"work", "results/logs", "env/secrets"} {
			if err := os.MkdirAll(filepath.Join(b, d), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(wrapper, filepath.Join(b, "work", "hubtest")); err != nil {
			t.Fatal(err)
		}
		script := `set -uo pipefail
src=../../scripts/benchmark.sh
RESULTS_DIR="$B/results" TEST_ENV_DIR="$B/env" WORK="$B/work" PROJECT=p QUICK=true LOGS_FAILED=0 LOGS_DUMPED=0
RUNS=3 RATE=10 WARMUP=0 DURATION=1 LOADGEN=host TEST_URL="$URL" CORE_CPUS=0,1 GEN_CPUS=2 STATS_PID=""
. ../../scripts/hub.d/common.sh
eval "$(grep '^export HUBTEST_REGISTRY=' "$src")"
printf '%s\n' "$TOKEN" >>"$WORK/registry.txt"
printf '{"base_url":"%s","accounts":{"bench1":{"pat":"%s"},"bench2":{"pat":"%s"},"bench3":{"pat":"%s"},"bench4":{"pat":"%s"}}}' \
	"$URL" "$TOKEN" "$TOKEN" "$TOKEN" "$TOKEN" >"$WORK/env.json"
printf '{"task_ids":{"bench1":["a"],"bench2":["a"],"bench3":["a"],"bench4":["a"]}}' >"$WORK/seed.json"
: >"$B/dumps"
testenv_dc() {
	case "$1" in
	config) printf '%s\n' $SERVICES ;;
	esac
}
bench_dc() {
	case "$1" in
	ps) echo "$3" ;;
	up) case "$*" in *--force-recreate*) echo up >>"$B/dumps" ;; esac ;;
	esac
}
psql_admin() { :; }
sample_stats() { :; }
tool() { :; }
testenv_stop() { :; }
docker() {
	case "$1" in
	ps)
		echo dump >>"$B/dumps"
		local s n
		n="$(grep -c dump "$B/dumps")"
		for s in $SERVICES; do
			[ "$s" = "$GONE" ] && [ "$n" = "$GONE_AT" ] || echo "$s"
		done
		;;
	inspect) case "$3" in *HostConfig*) echo "0,1 1" ;; *) echo "$4" ;; esac ;;
	logs)
		local last
		for last in "$@"; do :; done
		case "$last" in *"${NO_LOGS:-nothing-fails}") return 1 ;; esac
		[ "$last" != api ] || cat "$B/leak"
		;;
	esac
}
eval "$(sed -n '/^# dump_logs/,/^finish() {/p' "$src" | sed '/^finish() {/d')"
eval "$(sed -n '/^run_one() {/,/^}/p' "$src")"
describe() { echo '{}' >"$WORK/meta.json"; }
eval "$(sed -n '/^failed=0$/,$p' "$src")"
`
		if err := os.WriteFile(filepath.Join(b, "leak"), []byte(leak("Shrň plán na víkend")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("/bin/bash", "-c", script)
		cmd.Env = append(os.Environ(), "B="+b, "URL="+srv.URL, "TOKEN="+token, "HUBTEST_REGISTRY=", "SERVICES="+services,
			"GONE="+fault.service, "GONE_AT="+strconv.Itoa(fault.dump), "NO_LOGS="+fault.logs)
		out, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		status := 0
		if errors.As(err, &exit) {
			status = exit.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		dumps, err := os.ReadFile(filepath.Join(b, "dumps"))
		if err != nil {
			t.Fatal(err)
		}
		if kept, err := os.ReadFile(filepath.Join(b, "results", "logs", "end-api.log")); err == nil && strings.Contains(string(kept), token) {
			t.Fatalf("the kept log must be redacted: %q", kept)
		}
		return string(out), status, strings.Join(strings.Fields(string(dumps)), " ")
	}
	line := func(t *testing.T, out, name string) string {
		for _, l := range strings.Split(out, "\n") {
			if strings.Contains(l, `"name":"`+name) {
				return l
			}
		}
		t.Fatalf("no line %q:\n%s", name, out)
		return ""
	}
	clean := func(string) string { return "level=INFO msg=ok" }
	const scan, complete = "no known", "complete log collection of the A16 measurement"
	t.Run("clean", func(t *testing.T) {
		out, status, dumps := run(t, clean, benchFault{})
		if status != 0 || dumps != "dump up dump up dump up dump" {
			t.Fatalf("status %d, %q:\n%s", status, dumps, out)
		}
		wantStatus(t, line(t, out, scan), "pass")
		wantStatus(t, line(t, out, complete), "pass")
		if !strings.Contains(string(sent), "Shrň plán na víkend") {
			t.Fatalf("the load generator sends something else now: %s", sent)
		}
	})
	t.Run("the instruction that was sent", func(t *testing.T) {
		out, status, _ := run(t, func(instruction string) string { return `msg="task" instruction="` + instruction + `"` }, benchFault{})
		if status == 0 {
			t.Error("the measurement passed")
		}
		wantStatus(t, line(t, out, scan), "fail")
	})
	// Redaction would hide this one in the kept log.
	t.Run("a token in the raw log", func(t *testing.T) {
		out, _, _ := run(t, func(string) string { return "Authorization: Bearer " + token }, benchFault{})
		wantStatus(t, line(t, out, scan), "fail")
	})
	for name, c := range map[string]struct {
		fault benchFault
		dumps string // the containers are not recreated over an uncollected log
	}{
		"a service gone at the second collection": {benchFault{service: "worker", dump: 2}, "dump up dump dump up dump"},
		"a one-off service gone at the end":       {benchFault{service: "migrate", dump: 4}, "dump up dump up dump up dump"},
		"a log that cannot be read":               {benchFault{logs: "scheduler"}, "dump dump dump dump"},
		"the log of a memory sampler":             {benchFault{logs: "rss-2"}, "dump up dump up dump up dump"},
	} {
		t.Run(name, func(t *testing.T) {
			out, status, dumps := run(t, clean, c.fault)
			if status == 0 {
				t.Errorf("the measurement passed:\n%s", out)
			}
			wantStatus(t, line(t, out, complete), "fail")
			if dumps != c.dumps {
				t.Errorf("order %q, want %q", dumps, c.dumps)
			}
		})
	}
}
