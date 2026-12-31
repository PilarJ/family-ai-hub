package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// shellFunctions takes the named functions out of scripts as they are.
const shellFunctions = `set -uo pipefail
# bash 3.2 would brace-expand the sed program if it were written in place.
take() { local p="/^$2() {/,/^}/p" body; body="$(sed -n "$p" "$SCRIPTS/$1")"; eval "$body"; }
`

func scriptsDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs("../../scripts")
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
		t.Fatal(err)
	}
}

func read(path string) string {
	raw, _ := os.ReadFile(path)
	return string(raw)
}

// The final check of scripts/acceptance.sh owes a log of every service Compose
// has switched on in every environment, whether or not a container is left.
func TestAcceptanceOwesEveryEnabledService(t *testing.T) {
	const main = "postgres migrate api scheduler worker work-token work-worker"
	const dst = "postgres migrate api"
	run := func(t *testing.T, drop, extra string) string {
		b := t.TempDir()
		for env, services := range map[string]string{"main": main + " public", "dst": dst} {
			write(t, filepath.Join(b, "envs", env, "env"), "")
			write(t, filepath.Join(b, "envs", env, "config", "x"), "")
			for _, s := range strings.Fields(services) {
				if env+"."+s != drop {
					write(t, filepath.Join(b, "work", "containers", "familyhub-"+env+"."+s+".1.log"), "x\n")
				}
			}
		}
		write(t, filepath.Join(b, "logs", ".keep"), "")
		script := shellFunctions + `
take acceptance.sh phase_leaks
take acceptance.sh save_logs
take hub.d/testenv.sh logs_missing
take hub.d/testenv.sh testenv_services
emit() { echo "$1|$2|$3|${4:-}"; }
info() { :; }; step() { :; }; assert() { :; }; says() { :; }; register_env() { :; }; from_sources() { :; }
testenv_stop() { :; }; logs_stop() { :; }; logs_gaps() { :; }
redact() { cat; }
testenv_use() { TEST_ENV="$1"; }
testenv_dc() { if [ "$TEST_ENV" = main ]; then printf '%s\n' $MAIN; else printf '%s\n' $DST; fi; }
TESTENVS="main dst" MAIN_ENV=main STUDIO_PID="" HUB_ROOT="$B" TEST_HUB_HOME="$B/envs"
WORK="$B/work" LOGS="$B/logs" RESULTS_DIR="$B" HUBTEST_REGISTRY="$B/registry"
: >"$HUBTEST_REGISTRY"
` + extra + `
phase_leaks
`
		cmd := exec.Command("/bin/bash", "-c", script)
		cmd.Env = append(os.Environ(), "B="+b, "SCRIPTS="+scriptsDir(t), "MAIN="+main, "DST="+dst)
		out, _ := cmd.CombinedOutput()
		for _, l := range strings.Split(string(out), "\n") {
			if strings.Contains(l, "complete log collection of all services") {
				return l
			}
		}
		t.Fatalf("no completeness line:\n%s", out)
		return ""
	}
	if line := run(t, "", ""); !strings.HasPrefix(line, "A11|pass|") {
		t.Errorf("complete set: %s", line)
	}
	for _, drop := range []string{"main.work-token", "main.work-worker", "main.public", "dst.migrate"} {
		if line := run(t, drop, ""); !strings.HasPrefix(line, "A11|fail|") {
			t.Errorf("without %s: %s", drop, line)
		}
	}
	for name, extra := range map[string]string{
		"unknown services":    `testenv_dc() { return 1; }`,
		"a log not published": `redact() { return 1; }`,
	} {
		if line := run(t, "", extra); !strings.HasPrefix(line, "A11|fail|") {
			t.Errorf("%s: %s", name, line)
		}
	}
}

type quick struct {
	calls, results, log, registry, containers, owner string
}

// quickstart runs phase_quickstart of scripts/acceptance.sh over the real
// README, with a stand-in for ./hub and Docker.
func quickstart(t *testing.T, setup string) quick {
	t.Helper()
	b := t.TempDir()
	root := filepath.Join(b, "root")
	readme, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, "README.md"), string(readme))
	write(t, filepath.Join(root, "BUILD_ID"), "build-123\n")
	// It sees only what a new user's shell would pass on, so it records into
	// files next to itself.
	write(t, filepath.Join(root, "hub"), `#!/bin/sh
d="$(cd "$(dirname "$0")/.." && pwd)"
echo "$* HOME=$HOME$(env | grep -c '^HUB_' | sed 's/^/ hubvars=/')" >>"$d/calls"
data="$HOME/.family-ai-hub/demo"
case "$1" in
install)
	mkdir -p "$data"
	echo mine >"$data/installation-id"
	# Another installation got the reservation first.
	if [ -f "$d/owner" ] && [ "$(cat "$d/owner")" != mine ]; then exit 1; fi
	echo mine >"$d/owner"
	# Cut off between the reservation and the first file of the installation.
	if [ -f "$d/early" ]; then
		kill -TERM "$(cat "$d/main")"
		exit 1
	fi
	mkdir -p "$data/secrets"
	echo s3cret-of-the-quickstart >"$data/secrets/db"
	: >"$data/env"
	: >"$d/installed"
	echo "http://127.0.0.1:8480/invite/invitationtoken123456"
	[ ! -f "$d/interrupt" ] || kill -TERM "$(cat "$d/main")"
	[ ! -f "$d/broken" ] || exit 1
	;;
uninstall)
	read -r answer
	[ "$answer" = "smazat demo" ] || exit 1
	rm -rf "$data" "$d/installed" "$d/owner"
	;;
esac
`)
	write(t, filepath.Join(b, "work", "containers", ".keep"), "")
	write(t, filepath.Join(b, "logs", ".keep"), "")
	// common.sh comes first: it would replace the stubs with the real functions,
	// and the result would depend on what listens on the port of the demo.
	script := shellFunctions + `
. "$SCRIPTS/hub.d/common.sh"
for f in quickstart_commands quick_hub quickstart_data demo_present quickstart_logs quickstart_cleanup phase_quickstart register_env register; do
	take acceptance.sh $f
done
take hub.d/testenv.sh logs_missing
take hub.d/testenv.sh testenv_services
emit() { echo "$1|$2|$3|${4:-}" >>"$B/results"; }
info() { :; }; redact() { sed 's#/invite/[A-Za-z0-9]*#/invite/[SKRYTO]#'; }
port_busy() { return 1; }
testenv_use() { :; }
testenv_dc() { echo api; echo postgres; }
docker() {
	case "$1 $2" in
	"ps -aq") [ ! -f "$B/installed" ] || { echo api; echo postgres; } ;;
	"volume ls")
		[ ! -f "$B/installed" ] || echo familyhub-demo_x
		[ ! -f "$B/owner" ] || echo familyhub-demo-owner
		;;
	"volume inspect") cat "$B/owner" 2>/dev/null ;;
	"volume rm") rm "$B/owner" ;;
	"network ls") [ ! -f "$B/installed" ] || echo familyhub-demo_x ;;
	"inspect --format") echo "$4" ;;
	"logs --timestamps") echo "log of $3" ;;
	esac
}
HUB_ROOT="$B/root" WORK="$B/work" LOGS="$B/logs" HUBTEST_REGISTRY="$B/registry" QS_HOME="" QS_SKIPPED=0
BUILD_VERSION=1.2.3 BUILD_REVISION=abc
: >"$HUBTEST_REGISTRY"
export HUB_HOME=/somewhere HUB_PORT=1
` + setup + `
trap quickstart_cleanup EXIT
trap 'exit 130' INT TERM
phase_quickstart
echo "skipped=$QS_SKIPPED" >>"$B/results"
`
	cmd := exec.Command("/bin/bash", "-c", script)
	cmd.Env = append(os.Environ(), "B="+b, "SCRIPTS="+scriptsDir(t))
	out, _ := cmd.CombinedOutput()
	t.Log(string(out))
	var containers []string
	logs, _ := filepath.Glob(filepath.Join(b, "work", "containers", "*.log"))
	for _, l := range logs {
		containers = append(containers, filepath.Base(l))
	}
	return quick{read(filepath.Join(b, "calls")), read(filepath.Join(b, "results")), read(filepath.Join(b, "logs", "quickstart.log")),
		read(filepath.Join(b, "registry")), strings.Join(containers, " "), read(filepath.Join(b, "owner"))}
}

func (q quick) commands() string {
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(q.calls), "\n") {
		command, rest, _ := strings.Cut(l, " HOME=")
		if !strings.Contains(rest, "quickstart-home hubvars=0") {
			command += " (not a clean home: " + rest + ")"
		}
		out = append(out, command)
	}
	return strings.Join(out, "; ")
}

// A01: the two commands of the README, as written, in a home of their own.
func TestQuickstartFollowsTheReadme(t *testing.T) {
	section, _, _ := strings.Cut(read("../../README.md")[strings.Index(read("../../README.md"), "## Quick install: demo"):], "## Production install")
	for _, line := range []string{"\n./hub install --demo\n", "\n./hub doctor\n"} {
		if !strings.Contains(section, line) {
			t.Fatalf("the quick start of the README misses %q", strings.TrimSpace(line))
		}
	}
	q := quickstart(t, "")
	if want := "install --demo; doctor; uninstall --purge --demo"; q.commands() != want {
		t.Errorf("ran %q, want %q", q.commands(), want)
	}
	for _, want := range []string{
		"A01|pass|quick start: ./hub install --demo|", "A01|pass|quick start: ./hub doctor|",
		"A11|pass|complete log collection of the quick install|", "skipped=0",
	} {
		if !strings.Contains(q.results, want) {
			t.Errorf("results miss %q:\n%s", want, q.results)
		}
	}
	if strings.Contains(q.results, "|fail|") {
		t.Error(q.results)
	}
	for _, want := range []string{"1.2.3", "abc", "build-123", "$ ./hub install --demo", "$ ./hub doctor"} {
		if !strings.Contains(q.log, want) {
			t.Errorf("quickstart.log misses %q:\n%s", want, q.log)
		}
	}
	if strings.Contains(q.log, "invitationtoken123456") {
		t.Error("the log keeps the invitation")
	}
	for _, want := range []string{"s3cret-of-the-quickstart", "invitationtoken123456"} {
		if !strings.Contains(q.registry, want) {
			t.Errorf("not registered for A11: %s", want)
		}
	}
	for _, want := range []string{"familyhub-demo.api.", "familyhub-demo.postgres."} {
		if !strings.Contains(q.containers, want) {
			t.Errorf("log not collected: %s (%s)", want, q.containers)
		}
	}
}

// Somebody else's demo or port: nothing is run and nothing is touched.
func TestQuickstartLeavesAForeignDemoAlone(t *testing.T) {
	for name, setup := range map[string]string{
		"container":  `docker() { [ "$1 $2" != "ps -aq" ] || echo c1; }`,
		"volume":     `docker() { [ "$1 $2" != "volume ls" ] || echo familyhub-demo_pgdata; }`,
		"network":    `docker() { [ "$1 $2" != "network ls" ] || echo n1; }`,
		"reserved":   `docker() { [ "$1 $2" != "volume ls" ] || echo familyhub-demo-owner; }`,
		"port":       `port_busy() { [ "$1" = 8480 ]; }`,
		"directory":  `mkdir -p "$HUB_ROOT/.hub-data/demo"`,
		"no answer":  `docker() { return 1; }`,
		"bad readme": `echo "## Quick install: demo" >"$HUB_ROOT/README.md"`,
	} {
		t.Run(name, func(t *testing.T) {
			q := quickstart(t, setup)
			if q.calls != "" {
				t.Errorf("./hub ran: %s", q.calls)
			}
			want := "A01|not_run|"
			if name == "no answer" || name == "bad readme" {
				want = "A01|fail|"
			}
			if !strings.Contains(q.results, want) {
				t.Errorf("want %s:\n%s", want, q.results)
			}
		})
	}
}

// Somebody else's installation appears between the check and the install: the
// cleanup neither removes it nor tells the user to.
func TestQuickstartLeavesAConcurrentDemoAlone(t *testing.T) {
	q := quickstart(t, `port_busy() { echo theirs >"$B/owner"; : >"$B/installed"; return 1; }`)
	if want := "install --demo"; q.commands() != want {
		t.Errorf("ran %q, want %q\n%s", q.commands(), want, q.results)
	}
	if q.owner != "theirs\n" {
		t.Errorf("reservation: %q", q.owner)
	}
	if strings.Contains(q.results, "down -v") || strings.Contains(q.results, "clean-up") {
		t.Errorf("the cleanup concerns itself with a foreign project:\n%s", q.results)
	}
}

// Cut off after the reservation: the run releases it, nothing else would.
func TestQuickstartReleasesItsReservation(t *testing.T) {
	q := quickstart(t, `: >"$B/early"; echo $$ >"$B/main"`)
	if q.owner != "" || strings.Contains(q.results, "|fail|clean-up") {
		t.Errorf("reservation %q left behind:\n%s", q.owner, q.results)
	}
}

// What was created is removed after a failure and after an interruption.
func TestQuickstartCleansUp(t *testing.T) {
	for name, setup := range map[string]string{"failed": `: >"$B/broken"`, "interrupted": `: >"$B/interrupt"; echo $$ >"$B/main"`} {
		t.Run(name, func(t *testing.T) {
			q := quickstart(t, setup)
			if want := "install --demo; uninstall --purge --demo"; q.commands() != want {
				t.Errorf("ran %q, want %q\n%s", q.commands(), want, q.results)
			}
			if name == "interrupted" && strings.Contains(q.results, "skipped=") {
				t.Error("the run went on after the interruption")
			}
		})
	}
	// The suite's own exit handler has to do it.
	finish := read("../../scripts/acceptance.sh")
	finish = finish[strings.Index(finish, "\nfinish() {"):]
	finish = finish[:strings.Index(finish, "\n}\n")]
	if !strings.Contains(finish, "quickstart_cleanup") {
		t.Error("finish does not remove the quick start environment")
	}
}
