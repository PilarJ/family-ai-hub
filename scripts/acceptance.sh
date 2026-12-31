#!/usr/bin/env bash
# Acceptance suite (spec section 8, A01-A17, and B01-B11). Installs disposable environments
# through ./hub, drives them with cmd/hubtest and saves the results even when a
# step fails. Must work with macOS bash 3.2.
#
#   scripts/acceptance.sh [--basic|--acceptance [--no-benchmark]|--web|--live ...]
#
# --web runs only the installation and B02, B03 and B05; --basic runs A01-A06
# and A09; --acceptance runs everything that can run
# locally, at the end also the A16 benchmark (about 25
# minutes). A12 and the live part of A17 are never run here (see live.sh).
set -uo pipefail

# The suite checks the Czech mode of the Hub.
export HUB_LANG=cs

HUB_ROOT="${HUB_ROOT:-$(cd "$(dirname "$0")/.." && pwd)}"
MODE=acceptance
BENCHMARK=1
case "${1:-}" in
--basic) MODE=basic ;;
--web) MODE=web ;;
--acceptance | "") ;;
--live) shift; exec bash "$HUB_ROOT/scripts/live.sh" "$@" ;;
*) echo "usage: scripts/acceptance.sh [--basic|--acceptance [--no-benchmark]|--web|--live]" >&2; exit 2 ;;
esac
case "${2:-}" in
"") ;;
--no-benchmark) BENCHMARK=0 ;;
*) echo "unknown option: $2" >&2; exit 2 ;;
esac

# shellcheck source=hub.d/testenv.sh
. "$HUB_ROOT/scripts/hub.d/testenv.sh"

STAMP="$(date +%Y%m%d-%H%M%S)"
RESULTS_DIR="${HUB_RESULTS_DIR:-$HUB_ROOT/test-results}/$STAMP"
RESULTS="$RESULTS_DIR/results.jsonl"
LOGS="$RESULTS_DIR/logs"
mkdir -p "$LOGS" || die "cannot create $RESULTS_DIR"
: >"$RESULTS"
# Secrets of the run (passwords, tokens, raw logs) stay here and are removed.
(umask 077 && mkdir -p "$HUB_HOME")
WORK="$(mktemp -d "$HUB_HOME/.acceptance.XXXXXX")" || die "cannot create the working directory"

STUDIO_PID=""
STUDIO_STARTED=0
FAKEHA_STARTED=0
FINISHED=0
APPLIERS=""
FAKEHA=""
WEBSIM=""
WEBSIM2=""

# emit ID STATUS NAME [DETAIL]; texts must not contain quotes or backslashes.
emit() {
	local detail="${4:-}"
	detail="$(printf '%s' "$detail" | tr -d '"\\' | tr '\n\t' '  ' | cut -c1-400)"
	printf '{"id":"%s","name":"%s","status":"%s","detail":"%s","ms":0}\n' "$1" "$3" "$2" "$detail" | tee -a "$RESULTS"
}

# assert ID NAME COMMAND...: pass when the command succeeds.
assert() {
	local id="$1" name="$2"
	shift 2
	if "$@" >"$WORK/assert.log" 2>&1; then
		emit "$id" pass "$name"
	else
		emit "$id" fail "$name" "$(redact <"$WORK/assert.log" | tail -n 3)"
		return 1
	fi
}

hubtest() {
	"$WORK/hubtest" "$@" | tee -a "$RESULTS"
	return "${PIPESTATUS[0]}"
}

# step ID ARGS...: a hubtest run. It fails the suite when it ends with a
# non-zero status or without any result, whatever it printed before.
step() {
	local id="$1" before after
	shift
	before="$(wc -l <"$RESULTS")"
	hubtest "$@"
	local rc=$?
	after="$(wc -l <"$RESULTS")"
	[ "$after" -gt "$before" ] || emit "$id" fail "scenario $1 produced no result" "exit code $rc"
	[ "$rc" -eq 0 ] || tail -n "+$((before + 1))" "$RESULTS" | grep -q '"status":"fail"' ||
		emit "$id" fail "scenario $1 ended with an error" "exit code $rc"
	return "$rc"
}

# phase ID FUNCTION: a phase that ends with a non-zero status is a failure even
# if every line it managed to print had passed.
phase() {
	local id="$1" rc
	"${@:2}"
	rc=$?
	[ "$rc" -eq 0 ] || emit "$id" fail "phase $2 ended with an error" "exit code $rc"
	return "$rc"
}

# save_logs: the redacted copies kept with the results; prints what is missing.
save_logs() {
	local f
	for f in "$WORK"/containers/*.log; do
		[ ! -f "$f" ] || redact <"$f" >"$LOGS/${f##*/}" || echo "log ${f##*/} was not saved to the results"
	done
}

finish() {
	local rc=$?
	[ "$FINISHED" = 0 ] || return 0
	FINISHED=1
	trap - EXIT
	trap '' INT TERM # a second Ctrl-C must not cut the cleanup short
	[ -z "$STUDIO_PID" ] || kill "$STUDIO_PID" 2>/dev/null
	quickstart_cleanup
	docker rm -f $APPLIERS "$FAKEHA" "$WEBSIM" "$WEBSIM2" >/dev/null 2>&1
	testenv_stop
	logs_stop
	save_logs
	[ ! -f "$WORK/studio.log" ] || redact <"$WORK/studio.log" >"$LOGS/studio.log"
	testenv_cleanup
	test_tools_remove
	local missing line
	missing="$(required_checks | check_required "$RESULTS")"
	while IFS= read -r line; do
		[ -z "$line" ] || emit "${line%%|*}" fail "a required check is missing: ${line#*|}"
	done <<<"$missing"
	rm -rf "$WORK"
	rmdir "$TEST_HUB_HOME" 2>/dev/null
	summarize "$rc"
}

# Every check a mode has to report as passed. A scenario that silently did not
# run, or stopped half way, fails the run here. Add a line with a new check.
required_checks() {
	if [ "$MODE" = web ]; then
		web_checks
		return 0
	fi
	# Not owed when somebody else's demo or port kept it from running (not_run).
	if [ "$MODE" = acceptance ] && [ "$QS_SKIPPED" = 0 ]; then
		echo "A01|quick start: ./hub install --demo"
		echo "A01|quick start: ./hub doctor"
		echo "A11|complete log collection of the quick install"
	fi
	cat <<'CHECKS'
A01|a clean demo install ran with one command
A01|diagnostics after install report no error
A01|snapshot before reinstalling
A01|reinstalling succeeds
A01|notes, attachments and permissions after reinstalling
A01|IDs of accounts, spaces and nodes are unchanged
A01|service keys and passwords are unchanged
A02|two concurrent MCP identities over a personal token
A02|OAuth with client registration, PKCE, sign-in and consent for two accounts
A02|revoking an OAuth client applies in an open session, the other client keeps working
A02|revoking a personal token applies in an open session
A03|creating a private and a family note
A03|second MCP client after the first one ends: finds the trip, the gift nowhere, counts match
A03|list over REST and count: the family trip yes, the gift no
A03|full text over REST and MCP does not find the gift, not even in the private space
A03|detail, attachments and writing of another person's note look like a missing record
A03|the export holds only readable records
A03|the web administration of the second account does not show the gift
A03|creating a private and a family note (opposite direction)
A03|second MCP client after the first one ends: finds the trip, the gift nowhere, counts match (opposite direction)
A03|list over REST and count: the family trip yes, the gift no (opposite direction)
A03|full text over REST and MCP does not find the gift, not even in the private space (opposite direction)
A03|detail, attachments and writing of another person's note look like a missing record (opposite direction)
A03|the export holds only readable records (opposite direction)
A03|the web administration of the second account does not show the gift (opposite direction)
A03|the management history does not reveal the other adult's private note, attachment or task to the installation owner
A04|a family note without voice permission is not in the voice profile
A04|neither a personal nor an OAuth token may allow voice (REST and MCP)
A04|after voice is allowed in the UI (with recipients confirmed) the voice profile sees it
A04|the voice profile neither sees nor downloads the attachment of an allowed voice note
A04|removing voice applies at once, also on repeated reads
A05|preparing a private note and a technical task of a parent
A05|child profile: selected tools only, technical changes and accounting refused
A05|child profile: a forged user_id and \"I am Adam\" do not change the identity
A05|shared microphone: selected tools only, technical changes and accounting refused
A05|shared microphone: a forged user_id and \"I am Adam\" do not change the identity
A06|ten concurrent identical requests create one task
A06|restart of the database and API
A06|after a restart of the services without a worker the task and the note remain and a repeat returns the same ID
A06|the waiting task finishes after the worker returns
A09|family memory works with no node available
A09|a cloud node without consent gets nothing
A09|after the space administrator's consent the cloud node gets the task
A09|the Hub refuses a ha_bridge registration with local processing
A09|a node registered as local that actually processes in the cloud gets nothing
CHECKS
	[ "$MODE" = acceptance ] || return 0
	web_checks
	update_checks
	mcp_checks
	if [ "$BENCHMARK" = 1 ]; then
		echo "A16|a valid measurement of three runs met the targets"
		echo "A16|search while typing alongside the load, p95 within 100 ms, run 1"
		echo "A16|search while typing alongside the load, p95 within 100 ms, run 2"
		echo "A16|search while typing alongside the load, p95 within 100 ms, run 3"
		echo "A11|no known test values: outputs of the A16 measurement"
		echo "A11|complete log collection of the A16 measurement"
	fi
	cat <<'CHECKS'
A07|the proposal waits for approval
A07|without approval the task does not move on
A07|nothing changed in the target before approval
A07|approval in the web administration
A07|the approved proposal is applied and verified
A07|after approval the target changed
A07|second proposal
A07|approval before the base changes
A07|after the base changes the old approval is void
A07|the changed base was not overwritten with the old approval
A07|proposal to expire
A07|approval left to expire
A07|moving the approval validity into the past
A07|an expired approval is not applied
A07|after expiry the target did not change
A07|second household administrator
A07|proposal for removing a role
A07|approval before the role is removed
A07|removing the approver's home_admin role
A07|a former administrator's approval is not applied
A07|after the role is removed the target did not change
A07|second proposal for a content change
A07|approval before the proposal content changes
A07|after the proposal content changes the old approval is void
A07|the changed proposal was not applied with the old approval
A08|an invalid proposal fails validation
A08|failed validation applied nothing
A08|proposal with a simulated apply error
A08|approval of the failing apply
A08|an error after apply leads to a restore
A08|the restore brought back the original content
A08|proposal with a failing restore
A08|approval of the apply with a failing restore
A08|a failed restore shows as rollback_required
A10|snapshot before backup
A10|the backup was created
A10|trial restore (restore --check)
A10|restore into a second project
A10|counts, attachments, texts, tokens and permissions match
A10|sign-in with the original password
A10|foreign recovery key: the restore is refused
A10|foreign recovery key: for the right reason
A10|foreign recovery key: the data did not change
A10|foreign recovery key: the Hub keeps running
A10|company backup without --work: the restore is refused
A10|company backup without --work: for the right reason
A10|company backup without --work: the data did not change
A10|company backup without --work: the Hub keeps running
A10|creating test account obn-token
A10|creating test account obn-zakazany
A10|creating test account obn-heslo
A10|before the backup the tokens and passwords of all test accounts work
A10|backup before revoking access
A10|revoking the personal token and connection after the backup
A10|disabling an account after the backup
A10|after the backup the revoked access really does not work and the note is deleted
A10|restore in the same installation (restore --replace)
A10|after restoring in the same installation the deleted note is back and the valid token works
A10|a restore does not bring back a revoked personal token or OAuth connection
A10|a restore does not enable an account disabled after the backup
A10|for an account restored by invitation the new password works, not the old one
A10|settings/shared/entities.json edited after the backup stayed current
A11|diagnostics (logs, doctor, status) were collected
A11|complete log collection of all services
A11|no known test values: logs of all services
A11|no known test values: export diagnostiky
A11|no known test values: test results written before the check
A11|a planted test value is found by the search
A11|nothing that looks like a key: package folders cmd internal scripts compose config docs deploy api examples and file hub
A11|nothing that looks like a key: configuration of the installations
A13|two workers compete for one task, exactly one gets it
A13|after the first one fails the second takes over, a late result changes nothing
A13|an approved proposal is applied by only one applier, an interrupted apply only after verification, a late or repeated result is not counted twice
A13|killed before writing: over the whole task every file is written once and every domain reloaded once
A13|killed while writing (one file written, the other restored by the test): the second applier restores the original content and reloads it once
A13|killed after writing, before reloading: the second applier writes nothing and every domain is reloaded once over the whole task
A13|killed between reloading automations and scripts: every domain is reloaded exactly once over the whole task
A13|killed after reloading, before confirming: the second applier neither writes nor reloads again
A13|killed after confirming, before returning the result: the second applier neither writes nor reloads again
A13|killed before writing and the approver's role removed: the second applier writes nothing
A13|the approval lapses while the apply is being prepared: no write and no reload
A14|project assigned to Adam only
A14|cloud consent for the private space
A14|a code task returns the diff and test result of the only assigned project
A14|a project other than the assigned one is not processed
A14|an adult without the assignment gets the same error as for an unknown project
A14|the second family account does not see the code task
A14|the original repository stayed unchanged
A14|creating a company account
A14|role work_reader
A14|the company overview in two currencies matches the control data (REST and MCP)
A14|a family account cannot reach the accounting data
A14|a family token does not create a company task
A14|a company account creates a queued task
A14|the returned detail_path leads to the same task
A14|with the company worker stopped the task waits
A14|the synchronous overview works without the worker
A14|the company worker finishes the task
A14|count and totals of the task by currency match the control data
A15|empty database at base migration 1
A15|the schema is at version 1
A15|inserting test data into schema 1
A15|update to the current migrations
A15|the schema is at the current version
A15|data after the update match
A15|the Hub starts on the updated data
A15|the app reads a record from the first release
A15|going back by restoring the pre-update backup
A15|after going back the data match the state before the update
A15|write after the update
A15|the post-update write exists exactly once before the restore
A15|the write made after the update is gone
A15|hard kill of the database and API
A15|starting again after the outage
A15|data after the outage match
A17|[simulated] tools cannot be used without signing in (401 with an OAuth challenge)
A17|[simulated] OAuth metadata point to the public address and require PKCE S256
A17|[simulated] internal paths do not exist on the public interface
A17|[simulated] OAuth sign-in and a real MCP call over the public listener
A17|[simulated] 10 wrong passwords over the public listener lock public sign-in
A17|[simulated] internal interfaces are not reachable from the tunnel network
A17|the public listener has no published port
A17|[simulated] after public sign-in is locked private sign-in still works
A17|local access works without the tunnel
CHECKS
}

web_checks() {
	cat <<'CHECKS'
B02|demo refuses remote access
B02|the Household part is turned on on the web
B02|Home Assistant: nothing is saved without the correct password
B02|Home Assistant: connecting the fake one through the web form
B02|selecting an entity on the web and reading the value over MCP
B02|changing an alias applies without a restart
B02|after changing the address and token the Hub reads the second simulator (another value)
B02|after disconnecting on the web the Hub does not return the value
B02|turning on remote access with a fake token: the tunnel state is failed
B02|public listener: private paths return 404
B02|public listener: sign-in and MCP work even when the tunnel is not connected
B02|the supervisor started the test program with the token entered on the web (salted hash)
B02|changing the tunnel token on the web with password confirmation
B02|after the change the supervisor stopped the running process and started a new one with the new token
B02|turning off remote access on the web
B02|after turning off, the public listener returns 404 to everything
B02|the whole setup ran without restarting containers
B03|the owner opens all settings pages
B03|the second adult signed in on the web can neither load nor change any setting
B03|the child signed in on the web can neither load nor change any setting
B03|the voice account cannot sign in to the web
B03|personal tokens, even the owner's, do not open the settings
B03|a signed-out visitor is sent to sign in
B03|another website cannot submit settings on the owner's behalf
B03|on the public address the settings do not exist, not even with a sign-in and a token
B03|refused attempts changed nothing
B03|the list of secret values to search for is complete
B03|no known test values: answers
B03|no known test values: logy
B03|no known test values: audit
B05|creating private notes of two adults and a child, a family note and a private task
B05|search starts from the beginning of a word
B05|a typo still finds the word
B05|diakritika nerozhoduje
B05|other people's private notes and tasks do not show, not even in counts
B05|typed text is saved as a private note and only its author sees it
B05|after clean-up the search does not find the test records
CHECKS
}

# The names scripts/acceptance-update.sh reports; owed only where it can run.
update_checks() {
	update_runs || return 0
	cat <<'CHECKS'
B01|a 1.0.0 install with data moves to the new version
B01|interrupted conversion and return
B04|update by button
B04|automatic update in the window
B04|bad signature refused
B04|older version refused
B04|the helper refuses a hand-written request for an older version
B04|automatic updates respect a manual rollback
B04|return after a faulty version
B04|interrupted helper
CHECKS
}
# The names scripts/acceptance-mcp.sh reports; owed only where it can run.
mcp_checks() {
	mcp_runs || return 0
	cat <<'CHECKS'
B06|another person's account is not shown on the web
B06|the helper started the gateway and the egress proxy
B06|sign-in on the server (OAuth): everyone their own account
B06|server without sign-in: two members
B06|both members use a shared account with a token
B06|own accounts with a header do not get mixed up
B06|the owner turns on servers for AI on the web
B06|the egress proxy is healthy
B06|a member without a connected account does not get someone else's account
B07|a new tool of a server cannot be called without permission
B07|a tool without permission can be neither seen nor called
B07|removing a permission applies at once
B07|a changed tool is blocked
B08|without confirmation by a person nothing is sent
B08|a confirmed order is sent exactly once
B08|a confirmation does not apply to other content or after the tool changes
B09|an app of the HTTP server type answers
B09|without the gateway the apps are stopped
B09|doctor knows about the apps
B09|a harmless app installed from the web answers
B09|the app answers again after the gateway returns
B09|after start the apps run
B09|after stop no app runs
B09|the helper installed and started the apps
B09|adding the local app on the web: demo ve webu
B09|adding the local app on the web: probe ve webu
B09|adding the local app on the web: web ve webu
B09|with the gateway it runs again
B09|start
B09|stop stops the apps too
B09|a malicious app cannot reach the database, the Hub, Docker, another app or the network
B10|no known test values: logs and settings after using MCP servers
B10|the list of secret values to search for is complete
B10|an unavailable server reports an error and the rest of the Hub runs
B10|a slow server hits the limit and does not block the rest of the Hub
B10|a flooding response is limited and the rest of the Hub runs
B11|the app has its own data
B11|gateway in the new installation
B11|app data remain after start
B11|app data were restored
B11|restore into another installation
B11|restored apps start nothing by themselves
B11|restored accounts, permissions and apps work
B11|after a restore both servers and apps are turned off
B11|permission removed after the backup
B11|app data changed after the backup
B11|restore of the same installation
B11|app data are from the backup again
B11|after turning on the app runs again
B11|restoring the same installation does not bring back a removed permission
B11|settings of the parts were restored
B11|after confirmation the apps are installed again
B11|no volume or container remains after purge
B11|after the backup the app runs again
B11|uninstall --purge removes the apps too
B11|the owner turns on restored servers and apps with a password
B11|the backup holds the app data archive too
CHECKS
}
mcp_runs() { from_sources && [ -f "$HUB_ROOT/scripts/acceptance-mcp.sh" ]; }
update_runs() { from_sources && [ -f "$HUB_ROOT/scripts/acceptance-update.sh" ]; }

# summarize writes summary.md and exits non-zero when anything failed, was
# skipped without reason or the run was cut short.
summarize() {
	local rc="$1" id status passed failed skipped missing bad=0
	{
		printf '# Test results %s\n\n' "$STAMP"
		printf 'Version: %s. Revision: %s. Build: %s.\n\n' "$BUILD_VERSION" "$BUILD_REVISION" "$BUILD_TIME"
		printf 'Mode: %s. Machine: %s %s. Docker: %s.\n\n' "$MODE" \
			"$(uname -s)" "$(uname -m)" "$(docker version --format '{{.Server.Version}}' 2>/dev/null)"
		printf '| Test | Status | Passed | Failed | Skipped |\n|---|---|---|---|---|\n'
		for id in A01 A02 A03 A04 A05 A06 A07 A08 A09 A10 A11 A12 A13 A14 A15 A16 A17 B01 B02 B03 B04 B05 B06 B07 B08 B09 B10 B11; do
			passed="$(grep -c "\"id\":\"$id\",.*\"status\":\"pass\"" "$RESULTS")"
			failed="$(grep -c "\"id\":\"$id\",.*\"status\":\"fail\"" "$RESULTS")"
			skipped="$(grep -c "\"id\":\"$id\",.*\"status\":\"skip\"" "$RESULTS")"
			missing="$(grep -c "\"id\":\"$id\",.*\"status\":\"not_run\"" "$RESULTS")"
			if [ "$failed" -gt 0 ]; then
				status="FAILED"
			elif [ "$skipped" -gt 0 ]; then
				status="incomplete"
			elif [ "$passed" -gt 0 ]; then
				status="passed"
				[ "$missing" -eq 0 ] || status="passed partly (see Not run)"
				[ "$id" != A17 ] || status="passed only in simulation (live test not run)"
			else
				status="not_run"
			fi
			printf '| %s | %s | %s | %s | %s |\n' "$id" "$status" "$passed" "$failed" "$skipped"
		done
		printf '\nA12 (real clients) and the live part of A17 are never run here: ./hub test --live.\n'
		printf 'A16 details are in the bench-* folder; on its own ./hub benchmark.\n'
		if grep -qE '"status":"(not_run|skip)"' "$RESULTS"; then
			printf '\n## Not run\n\n'
			grep -E '"status":"(not_run|skip)"' "$RESULTS" |
				sed 's/.*"id":"\([^"]*\)","name":"\([^"]*\)".*"detail":"\(.*\)","ms".*/- \1 \2: \3/'
		fi
		if grep -q '"status":"fail"' "$RESULTS"; then
			printf '\n## Failures\n\n'
			grep '"status":"fail"' "$RESULTS" |
				sed 's/.*"id":"\([^"]*\)","name":"\([^"]*\)".*"detail":"\(.*\)","ms".*/- \1 \2: \3/'
		fi
	} >"$RESULTS_DIR/summary.md"
	grep -q '"status":"fail"' "$RESULTS" && bad=1
	grep -q '"status":"pass"' "$RESULTS" || bad=1
	[ "$rc" -eq 0 ] || bad=1
	echo
	cat "$RESULTS_DIR/summary.md"
	echo "Results: $RESULTS_DIR"
	exit "$bad"
}
trap finish EXIT
trap 'exit 130' INT TERM

# ---- helpers ----

admin() { testenv_dc run --rm -T --no-deps api admin "$@" </dev/null; }
json_field() { sed -n "s/.*\"$1\": *\"\([^\"]*\)\".*/\1/p" | head -n 1; }
# Every secret and private text of the run goes into one registry as soon as it
# exists; hubtest writes to the same file. A11 searches for all of them.
# WEB_NEEDLES, set during the web trial, is the list B03 searches for: it gets
# the same values.
WEB_NEEDLES=""
register() {
	local v
	for v in "$@"; do
		[ -n "$v" ] || continue
		printf '%s\n' "$v" >>"$HUBTEST_REGISTRY"
		[ -z "${WEB_NEEDLES:-}" ] || printf '%s\n' "$v" >>"$WEB_NEEDLES"
	done
}
# issued VALUE: registers a freshly issued secret and prints it.
issued() {
	register "$1"
	printf '%s\n' "$1"
}
# register_env NAME: the keys and passwords an installation generated.
register_env() {
	local f
	for f in "$TEST_HUB_HOME/$1"/secrets/*; do [ ! -s "$f" ] || register "$(cat "$f")"; done
	register "$(grep -h '^AGE-SECRET-KEY' "$TEST_HUB_HOME/$1/recovery-key.txt" 2>/dev/null)"
}

new_token() { issued "$(admin token create --principal "$1" --name hubtest --json | json_field token)"; }
new_invite() {
	local url
	url="$(admin invite --principal "$1" --json | json_field url)"
	register "${url##*/}"
	issued "$url"
}
new_node() { # name kind engine queues [projects]
	issued "$(admin node create --name "$1" --kind "$2" --engine "$3" --queues "$4" ${5:+--projects "$5"} --json | json_field token)"
}

# new_env PREFIX installs an environment.
new_env() {
	testenv_new "$1" 2>"$WORK/install.log"
	local rc=$?
	redact <"$WORK/install.log" >"$LOGS/install-$1.log"
	[ "$rc" -ne 0 ] || register_env "$TEST_ENV"
	return "$rc"
}

# prepare_accounts ENVFILE: passwords and tokens of the four demo accounts.
prepare_accounts() {
	{
		echo "base $TEST_URL"
		echo "account adam adam"
		echo "account eva eva"
		echo "account kid matysek"
		echo "account voice mikrofon"
		local role name
		for role in adam eva; do echo "invite $role $(new_invite "$role")"; done
		for role in adam:adam eva:eva kid:matysek voice:mikrofon; do
			name="${role#*:}"
			echo "pat ${role%:*} $(new_token "$name")"
		done
	} | hubtest setup -env "$1"
}

target_snapshot() {
	testenv_dc exec -T worker sh -c 'cd /target && find . -type f | LC_ALL=C sort | xargs sha256sum' </dev/null
}
# With the worker stopped the volume is read through a throwaway container.
target_snapshot_cold() {
	testenv_dc run --rm -T --no-deps --entrypoint sh applier -c 'cd /target && find . -type f | LC_ALL=C sort | xargs sha256sum' </dev/null
}
same() { [ -n "$1" ] && [ "$1" = "$2" ]; }
differs() { [ -n "$1" ] && [ -n "$2" ] && [ "$1" != "$2" ]; }

wait_api() {
	testenv_dc up -d --wait --wait-timeout 120 api >/dev/null 2>&1
}

# ---- A01 quick start ----
# The two commands of the README, as they are written there, in a home of their
# own: no HUB_* variable, so the default environment and port. That environment
# is the Compose project "familyhub-demo" of this Docker, so nothing runs when
# the project or its port is already there.

QS_HOME="" # set only once this run owns the project
QS_SKIPPED=0

quickstart_commands() {
	sed -n '/^## Quick install: demo/,/^## Production install/p' "$HUB_ROOT/README.md" | grep '^\./hub '
}

# quick_hub COMMAND...: as a new user would run it, on the same Docker.
quick_hub() {
	(cd "$HUB_ROOT" && env -i PATH="$PATH" HOME="$QS_HOME" DOCKER_CONFIG="${DOCKER_CONFIG:-$HOME/.docker}" \
		${DOCKER_HOST:+DOCKER_HOST="$DOCKER_HOST"} ${DOCKER_CONTEXT:+DOCKER_CONTEXT="$DOCKER_CONTEXT"} "$@")
}

# Where ./hub put the data: the default, unless it wrote its pointer file.
quickstart_data() {
	cat "$QS_HOME/.family-ai-hub/location" 2>/dev/null || echo "$QS_HOME/.family-ai-hub"
}

# demo_present: what Docker holds of the project "familyhub-demo"; fails when
# Docker cannot tell.
demo_present() {
	local label=label=com.docker.compose.project=familyhub-demo volumes
	docker ps -aq --filter "$label" && docker network ls -q --filter "$label" &&
		docker volume ls -q --filter "$label" && volumes="$(docker volume ls -q)" || return 1
	printf '%s\n' "$volumes" | grep -E '^familyhub-demo(_|-owner$)' || true
}

# The containers are still the ones the installation created.
quickstart_logs() {
	local id service services n=0 gaps
	mkdir -p "$WORK/containers"
	for id in $(docker ps -aq --filter label=com.docker.compose.project=familyhub-demo \
		--filter label=com.docker.compose.oneoff=False); do
		service="$(docker inspect --format '{{index .Config.Labels "com.docker.compose.service"}}' "$id")"
		n=$((n + 1))
		docker logs --timestamps "$id" >"$WORK/containers/familyhub-demo.$service.$n.log" 2>&1 ||
			rm -f "$WORK/containers/familyhub-demo.$service.$n.log"
	done
	services="$(TEST_HUB_HOME="$(quickstart_data)" && testenv_services demo)"
	if [ -z "$services" ]; then
		gaps="the list of services cannot be read"
	else
		# shellcheck disable=SC2086 # one argument per service
		gaps="$(logs_missing "$WORK/containers" familyhub-demo $services)"
	fi
	if [ -z "$gaps" ]; then
		emit A11 pass "complete log collection of the quick install" "containers $n"
	else
		emit A11 fail "complete log collection of the quick install" "$gaps"
	fi
}

# Removes what the quick start created; also on an interrupted run.
quickstart_cleanup() {
	[ -n "$QS_HOME" ] || return 0
	local left dir id owner
	dir="$(quickstart_data)/demo"
	id="$(ENV_DIR="$dir" && installation_id)"
	# Only what this run holds is removed: ./hub checks the reservation itself.
	if [ -f "$dir/env" ]; then
		printf 'smazat demo\n' | quick_hub ./hub uninstall --purge --demo >"$WORK/quickstart.out" 2>&1 ||
			emit A01 fail "clean-up of the quick install" "$(redact <"$WORK/quickstart.out" | tail -n 3)"
	else
		(ENV_NAME=demo && ENV_DIR="$dir" && release_project) ||
			emit A01 fail "clean-up of the quick install" "the familyhub-demo-owner reservation could not be released"
	fi
	# A project somebody else reserved, or one this run never did, is not its business.
	# shellcheck disable=SC2034 # read by project_owner
	owner="$(ENV_NAME=demo && project_owner)" || owner=""
	if [ -n "$id" ] && { [ -z "$owner" ] || [ "$owner" = "$id" ]; }; then
		left="$(demo_present)" && [ -z "$left" ] ||
			emit A01 fail "clean-up of the quick install" "project familyhub-demo is left over, check it and remove it: docker compose -p familyhub-demo down -v; docker volume rm familyhub-demo-owner"
	fi
	QS_HOME=""
}

phase_quickstart() {
	info "== A01 quick start from README"
	local commands present line rc=0 reason="" invite
	commands="$(quickstart_commands)"
	if [ "$commands" != "./hub install --demo
./hub doctor" ]; then
		emit A01 fail "quick start in README" "the section Quick install: demo does not hold exactly ./hub install --demo and ./hub doctor"
		return 0
	fi
	if ! present="$(demo_present)"; then
		emit A01 fail "quick start" "cannot tell what already runs on Docker"
		return 0
	fi
	if [ -n "$present" ]; then
		reason="this Docker already has the project familyhub-demo (container, volume or network), the suite leaves it alone"
	elif port_busy 8480; then
		reason="port 8480 is taken"
	elif [ -e "$HUB_ROOT/.hub-data/demo" ]; then
		reason=".hub-data/demo already holds an installation the commands could take over"
	fi
	if [ -n "$reason" ]; then
		QS_SKIPPED=1
		emit A01 not_run "quick install exactly as in README" "$reason"
		return 0
	fi
	(umask 077 && mkdir -p "$WORK/quickstart-home") || return 1
	QS_HOME="$WORK/quickstart-home"
	printf 'Verze %s, revize %s, BUILD_ID %s\n' "$BUILD_VERSION" "$BUILD_REVISION" \
		"$(cat "$HUB_ROOT/BUILD_ID" 2>/dev/null || echo "none (sources)")" >"$LOGS/quickstart.log"
	while IFS= read -r line; do
		# shellcheck disable=SC2086 # the README line is split into words like in a shell
		quick_hub $line </dev/null >"$WORK/quickstart.out" 2>&1
		rc=$?
		# Its secrets and invitations are searched for by A11 like all others.
		for invite in $(grep -o '/invite/[A-Za-z0-9._~-]*' "$WORK/quickstart.out"); do register "${invite##*/}"; done
		(TEST_HUB_HOME="$(quickstart_data)" && register_env demo)
		{ printf '$ %s\n' "$line"; redact <"$WORK/quickstart.out"; printf '(kód %s)\n' "$rc"; } >>"$LOGS/quickstart.log"
		if [ "$rc" -ne 0 ]; then
			emit A01 fail "quick start: $line" "$(redact <"$WORK/quickstart.out" | tail -n 3)"
			break
		fi
		emit A01 pass "quick start: $line"
	done <<<"$commands"
	[ "$rc" -ne 0 ] || quickstart_logs
	quickstart_cleanup
}

# ---- phases ----

phase_install() {
	local ids secrets
	info "== A01 clean install"
	if ! new_env dev-acc; then
		emit A01 fail "clean demo install" "$(tail -n 3 "$LOGS/install-dev-acc.log")"
		return 1
	fi
	emit A01 pass "a clean demo install ran with one command"
	MAIN_ENV="$TEST_ENV" # the installation every service of the suite runs in
	ENVFILE="$WORK/env.json"
	assert A01 "diagnostics after install report no error" testenv_hub doctor
	testenv_hub doctor 2>&1 | redact >"$LOGS/doctor.log"
	prepare_accounts "$ENVFILE" || return 1
	step A01 fixtures -env "$ENVFILE" || return 1
	step A01 snapshot -env "$ENVFILE" -out "$WORK/before-reinstall.json" -id A01 -name "snapshot before reinstalling"
	ids="$(testenv_sql 'SELECT id, name FROM principals ORDER BY name' && testenv_sql 'SELECT id FROM spaces ORDER BY id' && testenv_sql 'SELECT id FROM nodes ORDER BY id')"
	secrets="$(cd "$TEST_ENV_DIR/secrets" && sha_sum ./*)"
	assert A01 "reinstalling succeeds" testenv_hub install --demo </dev/null
	step A01 snapshot -env "$ENVFILE" -compare "$WORK/before-reinstall.json" -id A01 -name "notes, attachments and permissions after reinstalling"
	assert A01 "IDs of accounts, spaces and nodes are unchanged" same "$ids" \
		"$(testenv_sql 'SELECT id, name FROM principals ORDER BY name' && testenv_sql 'SELECT id FROM spaces ORDER BY id' && testenv_sql 'SELECT id FROM nodes ORDER BY id')"
	assert A01 "service keys and passwords are unchanged" same "$secrets" "$(cd "$TEST_ENV_DIR/secrets" && sha_sum ./*)"
}

phase_identity() {
	info "== A02-A05 identities and permissions"
	step A02 identity -env "$ENVFILE"
}

phase_persist() {
	info "== A06 duplicity a restart"
	testenv_dc stop worker applier >/dev/null 2>&1
	step A06 persist -env "$ENVFILE" -step create -state "$WORK/persist.json"
	assert A06 "restart of the database and API" testenv_dc restart postgres api
	wait_api || emit A06 fail "the API is not healthy after the restart"
	step A06 persist -env "$ENVFILE" -step after-restart -state "$WORK/persist.json"
	testenv_dc start worker applier >/dev/null 2>&1
	step A06 persist -env "$ENVFILE" -step "done" -state "$WORK/persist.json"
}

approval() { step "$1" approval -env "$ENVFILE" -state "$2" -id "$1" -step "$3" -name "$4" "${@:5}"; }

phase_approval() {
	info "== A07 approvals"
	local base after st="$WORK/approval.json"
	testenv_dc up -d --wait worker applier >/dev/null 2>&1
	base="$(target_snapshot)"
	approval A07 "$st" propose "the proposal waits for approval" -want awaiting_approval
	approval A07 "$st" check "without approval the task does not move on" -want awaiting_approval -hold 15s
	assert A07 "nothing changed in the target before approval" same "$base" "$(target_snapshot)"
	approval A07 "$st" decide "approval in the web administration"
	approval A07 "$st" check "the approved proposal is applied and verified" -want verified
	after="$(target_snapshot)"
	assert A07 "after approval the target changed" differs "$base" "$after"

	info "== A07 an old approval is void"
	testenv_dc stop applier >/dev/null 2>&1
	approval A07 "$st" propose "second proposal" -want awaiting_approval
	approval A07 "$st" decide "approval before the base changes"
	testenv_dc run --rm -T --no-deps --entrypoint sh applier -c 'printf "# externi zmena\n" >>/target/automations.yaml' </dev/null >/dev/null 2>&1
	base="$(target_snapshot_cold)"
	testenv_dc start applier >/dev/null 2>&1
	approval A07 "$st" stale "after the base changes the old approval is void"
	assert A07 "the changed base was not overwritten with the old approval" same "$base" "$(target_snapshot)"

	# The base changes in the very value the proposal touches, so the new
	# proposal is a different change than the approved one.
	testenv_dc stop applier >/dev/null 2>&1
	approval A07 "$st" propose "second proposal for a content change" -want awaiting_approval
	approval A07 "$st" decide "approval before the proposal content changes"
	testenv_dc run --rm -T --no-deps --entrypoint sh applier -c \
		'sed -i "s/at: \"[0-9][0-9]:/at: \"07:/" /target/automations.yaml' </dev/null >/dev/null 2>&1
	base="$(target_snapshot_cold)"
	testenv_dc start applier >/dev/null 2>&1
	approval A07 "$st" stale "after the proposal content changes the old approval is void" -new-diff
	assert A07 "the changed proposal was not applied with the old approval" same "$base" "$(target_snapshot)"

	testenv_dc stop applier >/dev/null 2>&1
	approval A07 "$st" propose "proposal to expire" -want awaiting_approval
	approval A07 "$st" decide "approval left to expire"
	assert A07 "moving the approval validity into the past" testenv_sql \
		"UPDATE approvals SET expires_at = now() - interval '1 minute' WHERE consumed_at IS NULL AND invalidated_at IS NULL"
	testenv_dc start applier >/dev/null 2>&1
	approval A07 "$st" check "an expired approval is not applied" -want awaiting_approval -note "schválení vypršelo" -hold 10s
	assert A07 "after expiry the target did not change" same "$base" "$(target_snapshot)"

	testenv_dc stop applier >/dev/null 2>&1
	# Another administrator decides: a requester who loses the role would only
	# get the task cancelled.
	assert A07 "second household administrator" admin grant --principal eva --space home --role home_admin
	approval A07 "$st" propose "proposal for removing a role" -want awaiting_approval
	approval A07 "$st" decide "approval before the role is removed" -approver eva
	assert A07 "removing the approver's home_admin role" admin grant --principal eva --space home --role home_reader
	testenv_dc start applier >/dev/null 2>&1
	approval A07 "$st" check "a former administrator's approval is not applied" -want awaiting_approval -note "nemá oprávnění" -hold 10s
	assert A07 "after the role is removed the target did not change" same "$base" "$(target_snapshot)"

	info "== A08 validation and apply errors"
	base="$(target_snapshot)"
	approval A08 "$st" propose "an invalid proposal fails validation" -want failed -error-code validation_failed -instruction "Posuň ohřev [demo:invalid]"
	assert A08 "failed validation applied nothing" same "$base" "$(target_snapshot)"
	approval A08 "$st" propose "proposal with a simulated apply error" -want awaiting_approval -instruction "Posuň ohřev [demo:apply-fail]"
	approval A08 "$st" decide "approval of the failing apply"
	approval A08 "$st" check "an error after apply leads to a restore" -want failed -rolled-back
	assert A08 "the restore brought back the original content" same "$base" "$(target_snapshot)"
	approval A08 "$st" propose "proposal with a failing restore" -want awaiting_approval -instruction "Posuň ohřev [demo:rollback-fail]"
	approval A08 "$st" decide "approval of the apply with a failing restore"
	approval A08 "$st" check "a failed restore shows as rollback_required" -want rollback_required -hold 5s
}

phase_offline() {
	info "== A09 Studio unavailable"
	testenv_dc stop worker applier >/dev/null 2>&1
	{
		echo "node cloud $(new_node cloudtest studio cloud text)"
		echo "node local $(new_node localtest studio local text)"
	} | hubtest setup -env "$ENVFILE" || return 1
	assert A09 "the Hub refuses a ha_bridge registration with local processing" refused_node
	step A09 offline -env "$ENVFILE"
}

refused_node() {
	local out
	out="$(admin node create --name spatny --kind ha_bridge --engine local --queues home 2>&1)" && return 1
	says "engine cloud" "$out"
}

phase_race() {
	info "== A13 concurrent workers (takes about three minutes)"
	testenv_dc stop worker applier >/dev/null 2>&1
	{
		echo "node w1 $(new_node race-w1 simulator local home)"
		echo "node w2 $(new_node race-w2 simulator local home)"
		echo "node ap1 $(new_node race-ap1 applier local home)"
		echo "node ap2 $(new_node race-ap2 applier local home)"
	} | hubtest setup -env "$ENVFILE" || return 1
	step A13 race -env "$ENVFILE"
}

# start_applier NAME TOKEN: a real "hubd applier" over the shared target and
# backups, talking to the fake Home Assistant.
start_applier() {
	APPLIERS="$APPLIERS $1"
	HUB_NODE_TOKEN="$2" testenv_dc run -d --no-deps --name "$1" -e HUB_NODE_TOKEN_FILE= -e HUB_NODE_TOKEN \
		-e HUB_API_URL=http://fakeha:8123 -e HUB_VERIFIER=ha -e HUB_HA_URL=http://fakeha:8123 -e HUB_HA_TOKEN=fake applier </dev/null >/dev/null 2>&1
}

# Only the verify step of a scenario reports a pass; the steps before it print
# nothing unless something is wrong.
a13() { # scenario step [hubtest flags]
	local run=hubtest
	[ "$2" != verify ] || run="step A13"
	$run a13 -env "$ENVFILE" -fake "$FAKE_URL" -state "$WORK/a13.json" -scenario "$1" -step "$2" "${@:3}"
}

a13_scenario() { # scenario token token
	local scenario="$1" first="familyhub-dev-applier-a-$TEST_ENV" second="familyhub-dev-applier-b-$TEST_ENV" rc=0
	if [ "$scenario" = revoked ] || [ "$scenario" = lapsed ]; then
		admin grant --principal eva --space home --role home_admin >/dev/null 2>&1 || return 1
		a13 "$scenario" arm -approver eva || return 1
	else
		a13 "$scenario" arm || return 1
	fi
	start_applier "$first" "$2" || return 1
	if [ "$scenario" = lapsed ]; then
		# The approval ends while the applier prepares; it then goes on.
		{ a13 "$scenario" held &&
			admin grant --principal eva --space home --role home_reader >/dev/null 2>&1 &&
			a13 "$scenario" release && a13 "$scenario" verify; } || rc=1
	elif a13 "$scenario" held; then
		docker kill "$first" >/dev/null 2>&1 || rc=1
		[ "$scenario" != revoked ] || admin grant --principal eva --space home --role home_reader >/dev/null 2>&1 || rc=1
		[ "$rc" -ne 0 ] || { a13 "$scenario" killed && start_applier "$second" "$3" && a13 "$scenario" verify; } || rc=1
	else
		rc=1
	fi
	docker stop "$first" "$second" >/dev/null 2>&1
	sleep 2 # the log followers finish
	docker rm -f "$first" "$second" >/dev/null 2>&1
	APPLIERS=""
	return "$rc"
}

# Needs phase_race before it: arming delivers the proposal as its node w1.
phase_appliers() {
	info "== A13 two real appliers on one target (about eight minutes)"
	if ! test_tools "$WORK" >"$WORK/build.log" 2>&1; then
		emit A13 fail "preparing the test image" "$(tail -n 3 "$WORK/build.log")"
		return 1
	fi
	local project="familyhub-$TEST_ENV" port token_a token_b scenario rc=0
	testenv_dc stop worker applier >/dev/null 2>&1
	token_a="$(new_node a13-a applier local home)"
	token_b="$(new_node a13-b applier local home)"
	[ -n "$token_a" ] && [ -n "$token_b" ] || return 1
	FAKEHA="familyhub-dev-fakeha-$TEST_ENV"
	FAKEHA_STARTED=1
	tools_run -d --name "$FAKEHA" --network "${project}_host" --network-alias fakeha -p 127.0.0.1::8123 \
		-v "${project}_demo-target:/target" -- fakeha >/dev/null || return 1
	port="$(docker port "$FAKEHA" 8123/tcp | sed -n 's/^127\.0\.0\.1://p')"
	FAKE_URL="http://127.0.0.1:$port"
	assert A13 "the fake Home Assistant runs" curl -fsS --max-time 5 --retry 20 --retry-delay 1 --retry-all-errors \
		"$FAKE_URL/control/state" || return 1
	for scenario in before partial written between reloaded confirmed revoked lapsed; do
		a13_scenario "$scenario" "$token_a" "$token_b" || rc=1
	done
	# A plain container: the collection of the service logs does not see it.
	docker logs "$FAKEHA" >"$WORK/containers/fakeha.log" 2>&1 || rm -f "$WORK/containers/fakeha.log"
	docker rm -f "$FAKEHA" >/dev/null 2>&1
	FAKEHA=""
	return "$rc"
}

phase_code() {
	info "== A14 code task in Studio"
	if ! git --version >/dev/null 2>&1; then
		emit A14 not_run "code task in Studio" "git is not installed on this computer, without it Studio has nothing to work on"
		return
	fi
	local repo="$WORK/repo" claude="$WORK/fake-claude" cfg="$WORK/studio.json" head token marker="Zalohy se delaji kazdy den"
	mkdir -p "$repo" "$WORK/studio-work"
	printf '# Demo projekt\n' >"$repo/README.md"
	printf 'grep -q "%s" README.md && echo "kontrola prošla"\n' "$marker" >"$repo/check.sh"
	(cd "$repo" && git init -q -b main && git add . &&
		git -c user.name=hubtest -c user.email=hubtest@localhost -c commit.gpgsign=false commit -qm init) || {
		emit A14 fail "preparing the test repository"
		return 1
	}
	head="$(cd "$repo" && git rev-parse HEAD)"
	cat >"$claude" <<FAKE
#!/bin/sh
cat >/dev/null
printf '%s\n' "$marker" >>README.md
printf '{"result":"Doplnen radek o zalohach.","is_error":false,"total_cost_usd":0}\n'
FAKE
	chmod 700 "$claude"
	token="$(new_node studio-test studio cloud code demo-app)"
	[ -n "$token" ] || { emit A14 fail "registrace uzlu Studia"; return 1; }
	(umask 077 && printf '%s' "$token" >"$WORK/studio.token")
	assert A14 "project assigned to Adam only" admin project grant --principal adam --project demo-app
	assert A14 "cloud consent for the private space" admin consent --space private:adam --cloud on
	cat >"$cfg" <<CFG
{"hub_url":"$TEST_URL","sandbox":"auto","work_dir":"$WORK/studio-work",
 "nodes":[{"token_file":"$WORK/studio.token","engine":"cloud","handlers":["code.propose_change"]}],
 "claude":{"path":"$claude","use_login":true,"max_turns":3,"max_budget_usd":1,"timeout":"1m"},
 "projects":{"demo-app":{"repo":"$repo","ref":"main","test_command":["/bin/sh","check.sh"],"test_timeout":"1m"}}}
CFG
	[ "$(uname -s)" = Darwin ] || sed -i 's/"sandbox":"auto"/"sandbox":"none"/' "$cfg"
	# A short HOME without credentials: the fake needs none.
	mkdir -p "$WORK/studio-home"
	STUDIO_STARTED=1
	HOME="$WORK/studio-home" "$WORK/hubd" studio --config "$cfg" >"$WORK/studio.log" 2>&1 &
	STUDIO_PID=$!
	step A14 code -env "$ENVFILE" -project demo-app -marker "$marker"
	kill "$STUDIO_PID" 2>/dev/null
	wait "$STUDIO_PID" 2>/dev/null
	STUDIO_PID=""
	assert A14 "the original repository stayed unchanged" same "$head clean" \
		"$(git -C "$repo" rev-parse HEAD) $([ -z "$(git -C "$repo" status --porcelain)" ] && echo clean || echo dirty)"
}

phase_work() {
	info "== A14 company overview"
	if ! testenv_hub work enable </dev/null >"$WORK/work.log" 2>&1; then
		emit A14 fail "turning on the company part" "$(redact <"$WORK/work.log" | tail -n 3)"
		return 1
	fi
	register_env "$TEST_ENV"
	work_admin() { testenv_dc run --rm -T --no-deps work-api admin "$@" </dev/null; }
	assert A14 "creating a company account" work_admin principal create --name ucetni --display Ucetni --profile adult --owner
	assert A14 "role work_reader" work_admin grant --principal ucetni --space work --role work_reader
	{
		echo "account work ucetni"
		echo "pat work $(issued "$(work_admin token create --principal ucetni --name hubtest --json | json_field token)")"
	} | hubtest setup -env "$ENVFILE"
	step A14 work -env "$ENVFILE" -work-url "http://127.0.0.1:$(ENV_DIR="$TEST_ENV_DIR" env_get HUB_WORK_PORT)" \
		-expected "$HUB_ROOT/config/work/expected.json"
	work_queue
}

# The count and sum of every currency in a JSON answer, one sorted line each.
work_sums() {
	tr -d ' \n' | grep -o '{[^{}]*"currency"[^{}]*}' | tr -d '{}' |
		while IFS= read -r line || [ -n "$line" ]; do printf '%s\n' "$line" | tr ',' '\n' | sort | tr '\n' ' ' && echo; done | sort
}

# M5: the company realm has its own queue worker. With it stopped a task waits
# and the synchronous overview still answers.
work_queue() {
	local url id="" path="" created body sync want="" n=0
	url="http://127.0.0.1:$(ENV_DIR="$TEST_ENV_DIR" env_get HUB_WORK_PORT)"
	(umask 077 && printf 'Authorization: Bearer %s\n' \
		"$(issued "$(work_admin token create --principal ucetni --name queue --json | json_field token)")" >"$WORK/work.auth")
	(umask 077 && printf 'Authorization: Bearer %s\n' \
		"$(issued "$(admin token create --principal adam --name work-queue --json | json_field token)")" >"$WORK/family.auth")
	body='{"type":"work.invoice_summary","space":"work","instruction":"2026-12-31","idempotency_key":"a14-queue"}'
	assert A14 "a family token does not create a company task" same 401 "$(curl -s --max-time 20 -o /dev/null -w '%{http_code}' \
		-H "@$WORK/family.auth" -H 'Content-Type: application/json' -d "$body" "$url/v1/tasks")"
	testenv_dc stop work-worker >/dev/null 2>&1
	created="$(curl -sS --max-time 20 -H "@$WORK/work.auth" -H 'Content-Type: application/json' -d "$body" "$url/v1/tasks")"
	id="$(printf '%s\n' "$created" | json_field id)"
	path="$(printf '%s\n' "$created" | json_field detail_path)"
	assert A14 "a company account creates a queued task" test -n "$id"
	# The address the Hub returned, not one put together here.
	task_body() { curl -sS --max-time 20 -H "@$WORK/work.auth" "$url$path"; }
	assert A14 "the returned detail_path leads to the same task" same "$id" "$(task_body | json_field id)"
	assert A14 "with the company worker stopped the task waits" same queued "$(task_body | json_field state)"
	sync="$(curl -fsS --max-time 20 -H "@$WORK/work.auth" "$url/v1/work-invoices/summary?as_of=2026-12-31" | work_sums)"
	assert A14 "the synchronous overview works without the worker" test -n "$sync"
	testenv_dc start work-worker >/dev/null 2>&1
	while [ "$n" -lt 60 ] && [ "$(task_body | json_field state)" != verified ]; do n=$((n + 1)) && sleep 1; done
	assert A14 "the company worker finishes the task" same verified "$(task_body | json_field state)"
	# expected.json itself is checked against the synchronous answer above.
	want="$(curl -fsS --max-time 20 -H "@$WORK/work.auth" "$url/v1/work-invoices/summary?as_of=2026-12-31" | work_sums)"
	assert A14 "count and totals of the task by currency match the control data" same "$want" "$(task_body | work_sums)"
}

phase_public() {
	info "== A17 local simulation of the public listener"
	local public="https://hub.example.test" project="familyhub-$TEST_ENV"
	if ! test_tools "$WORK" >"$WORK/build.log" 2>&1; then
		emit A17 fail "preparing the test image" "$(tail -n 3 "$WORK/build.log")"
		return 1
	fi
	# shellcheck disable=SC2034 # read by load_env and write_tunnel
	if ! (ENV_NAME="$TEST_ENV" && ENV_DIR="$TEST_ENV_DIR" && load_env && write_tunnel "$public" true) >"$WORK/public.log" 2>&1; then
		emit A17 fail "turning on the public listener in the settings" "$(redact <"$WORK/public.log" | tail -n 3)"
		return 1
	fi
	# A demo never answers from the internet, whatever its settings say (B02).
	# Only this one container runs the way a production one does.
	printf 'services:\n  public:\n    environment: {HUB_DEMO: "false"}\n' >"$WORK/public.yaml"
	if ! HUB_COMPOSE_OVERRIDE="$WORK/public.yaml" testenv_dc --profile remote up -d --no-deps --wait --wait-timeout 120 public \
		>"$WORK/public.log" 2>&1; then
		emit A17 fail "the public listener did not start" "$(redact <"$WORK/public.log" | tail -n 3)"
		return 1
	fi
	tools_run --rm --network "${project}_edge" -v "$WORK:/w" -e HUBTEST_REGISTRY=/w/registry.txt -- \
		public -env /w/env.json -public "$public" | tee -a "$RESULTS"
	local rc="${PIPESTATUS[0]}"
	[ "$rc" -eq 0 ] || emit A17 fail "the simulation of public access ended with an error" "exit code $rc"
	assert A17 "the public listener has no published port" same none \
		"$(docker port "$(testenv_dc --profile remote ps -q public)" | grep . || echo none)"
	step A17 login -env "$ENVFILE" -id A17 -role eva -name "[simulated] after public sign-in is locked private sign-in still works"
	assert A17 "local access works without the tunnel" curl -fsS --max-time 10 "$TEST_URL/readyz"
	testenv_dc --profile remote rm --stop --force public >/dev/null 2>&1
	rm -f "$TEST_ENV_DIR/settings/shared/tunnel.json"
}

# Diagnostics are taken while the installation with the work realm still runs.
phase_diag() {
	info "== A11 diagnostika"
	mkdir -p "$WORK/scan/diag" || return 1
	diag() {
		testenv_hub logs >"$WORK/scan/diag/hub-logs.txt" 2>&1 &&
			testenv_hub doctor >"$WORK/scan/diag/doctor.txt" 2>&1 &&
			testenv_hub status >"$WORK/scan/diag/status.txt" 2>&1
	}
	assert A11 "diagnostics (logs, doctor, status) were collected" diag
}

# outside_logs: the logs nothing else would miss, of the native Studio and of the
# fake Home Assistant, a container outside Compose. What was started has to have
# left one; it joins the container logs, so it is redacted, kept and searched.
# The fake says nothing when all is well, Studio reports at least its start.
outside_logs() {
	if [ "$STUDIO_STARTED" = 1 ]; then
		{ [ -s "$WORK/studio.log" ] && cp "$WORK/studio.log" "$WORK/containers/studio.log"; } ||
			echo "Studio ran, but its log studio.log is missing, empty or was not copied"
	fi
	if [ "$FAKEHA_STARTED" = 1 ] && [ ! -f "$WORK/containers/fakeha.log" ]; then
		echo "the fake Home Assistant ran, but its log was not collected"
	fi
}

# ---- B02, B03, B05: settings and search through the browser ----

# started_times NAME: when each service container of environment NAME started.
started_times() {
	docker ps -q --filter "label=com.docker.compose.project=familyhub-$1" --filter label=com.docker.compose.oneoff=False |
		xargs docker inspect --format '{{.Name}} {{.State.StartedAt}}' | LC_ALL=C sort
}

# The settings files of the environment in TEST_ENV_DIR, without the helper's.
settings_sums() {
	(cd "$TEST_ENV_DIR/settings" && find shared tunnel ha -type f | LC_ALL=C sort |
		while IFS= read -r f; do sha_sum "$f"; done)
}

# web_public on|off: what the tunnel sees, asked from inside its network.
web_public() {
	tools_run --rm --network "familyhub-${TEST_ENV}_edge" -v "$WORK:/w" -e HUBTEST_REGISTRY=/w/registry.txt \
		-e HUBTEST_ISSUED=/w/web-issued.txt -- \
		webpublic -env /w/web-env.json -target http://hub:8081 -answers /w/web-answers-public.txt \
		-needles /w/web-needles.txt -step "$1" |
		tee -a "$RESULTS"
	local rc="${PIPESTATUS[0]}"
	[ "$rc" -eq 0 ] || emit B02 fail "scenario webpublic ended with an error" "exit code $rc"
}

# ---- B02: the program in place of cloudflared ----

# tunnel_trial DIR: puts scripts/acceptance-tunnel-trial.sh and its salt into
# DIR and prints the Compose override that makes the tunnel service run it, the
# real cloudflared behind it until DIR/real is removed.
tunnel_trial() {
	mkdir -p "$1" && cp "$HUB_ROOT/scripts/acceptance-tunnel-trial.sh" "$1/cloudflared" &&
		printf '%s' "$(random_hex 16)" >"$1/salt" && : >"$1/real" &&
		chmod 755 "$1" "$1/cloudflared" && chmod 644 "$1/salt" "$1/real" || return 1
	printf 'services:\n  cloudflared:\n    environment: {HUB_CLOUDFLARED_BIN: /trial/cloudflared}\n    volumes: ["%s:/trial:ro"]\n' "$1"
}

# trial_line DIR MODE STATE: the line the program prints when it is started with
# the token that the webadmin step left in STATE.
trial_line() {
	local token hash
	token="$(json_get "$3" tunnel_token)" && [ -n "$token" ] || return 1
	hash="$(printf '%s%s' "$(cat "$1/salt")" "$token" | sha_sum)" || return 1
	printf 'trial-tunnel %s token-sha256=%s' "$2" "${hash%% *}"
}

# trial_said CONTAINER LINE: waits for it in the log; the supervisor may first
# sit out its pause after the failures of the real cloudflared (up to a minute).
trial_said() {
	[ -n "$2" ] || return 1
	for _ in $(seq 1 60); do
		if docker logs "$1" 2>&1 | grep -F -- "$2" >/dev/null; then return 0; fi
		sleep 2
	done
	return 1
}

# web_secrets ENVDIR: the files with one secret each that an installation must
# have, then every other one that holds something. A missing or empty expected
# file is reported by "hubtest needles".
web_secrets() {
	local f
	for f in db_owner_password db_app_password secret_key files_key adapter_key metrics_token; do
		printf '%s\n' "$1/secrets/$f"
	done
	for f in "$1"/secrets/*; do
		case "${f##*/}" in db_owner_password | db_app_password | secret_key | files_key | adapter_key | metrics_token) continue ;; esac
		[ ! -s "$f" ] || printf '%s\n' "$f"
	done
}

# web_needles ENVDIR RECOVERY_COPY HA_TOKEN_FILE...: adds the installation's
# secrets to WEB_NEEDLES, one file at a time, so that no two can be glued
# together. The files are left in WEB_SECRETS for the planting check.
WEB_SECRETS=()
web_needles() {
	local line dir="$1" recovery="$2"
	shift 2
	grep '^AGE-SECRET-KEY' "$dir/recovery-key.txt" >"$recovery" 2>/dev/null
	WEB_SECRETS=("$recovery" "$@")
	while IFS= read -r line; do WEB_SECRETS+=("$line"); done <<<"$(web_secrets "$dir")"
	step B03 needles -out "$WEB_NEEDLES" "${WEB_SECRETS[@]}"
}

# web_scan LABEL [-needles ISSUED] PATH...: nothing of the list is in the set,
# and every value planted into it, each on its own, would have been found.
web_scan() {
	local label="$1" f
	local plant=()
	shift
	for f in "${WEB_SECRETS[@]}"; do plant+=(-secret "$f"); done
	step B03 scan -id B03 -plant -env "$WORK/web-env.json" -needles "$WEB_NEEDLES" "${plant[@]}" -label "$label" "$@"
}

# A production installation of its own with a simulated Home Assistant. Its
# name is outside the log collection of A11: B03 searches its logs itself.
web_prod() {
	local name port image ha_token ha_token2 tunnel before sums role id f
	local wenv="$WORK/web-env.json" needles="$WORK/web-needles.txt" answers="$WORK/web-answers.txt"
	name="dev-web-$(random_hex 4)"
	port="$(free_port $((20000 + RANDOM % 20000)))"
	printf '%s\n' BIND=127.0.0.1 "PORT=$port" OWNER_NAME=vlastnik REMOTE=ne >"$WORK/web-install"
	(umask 077 && : >"$needles" && : >"$WORK/web-issued.txt") || return 1
	WEB_NEEDLES="$needles"
	TESTENVS="$TESTENVS $name"
	tunnel_trial "$WORK/trial" >"$WORK/trial.yaml" || return 1
	HUB_COMPOSE_OVERRIDE="$WORK/trial.yaml" HUB_HOME="$TEST_HUB_HOME" "$HUB_ROOT/hub" install --prod --env "$name" \
		--answers "$WORK/web-install" </dev/null >"$WORK/web-install.log" 2>&1
	local rc=$?
	for f in $(grep -o '/invite/[A-Za-z0-9._~-]*' "$WORK/web-install.log"); do register "${f##*/}"; done
	redact <"$WORK/web-install.log" >"$LOGS/install-web.log"
	if [ "$rc" -ne 0 ]; then
		emit B02 fail "production install for the web test" "$(tail -n 3 "$LOGS/install-web.log")"
		return 1
	fi
	testenv_use "$name"
	register_env "$name"
	test_tools "$WORK" >"$WORK/build.log" 2>&1 || { emit B02 fail "image with the test client" "cannot be built"; return 1; }

	ha_token="$(issued "ha-$(random_hex 24)")"
	(umask 077 && printf '%s\n' "$ha_token" >"$WORK/web-ha.token")
	image="$(docker inspect --format '{{.Config.Image}}' "$(testenv_dc ps -q api)")" || return 1
	WEBSIM="familyhub-dev-hasim-$name"
	HUB_HA_TOKEN="$ha_token" docker run -d --name "$WEBSIM" --network "familyhub-${name}_host" \
		--network-alias hasim -e HUB_HA_TOKEN --entrypoint hubd "$image" ha-sim >/dev/null || return 1
	# A second one with a token and a value of its own: only reading it proves
	# that a changed address took effect.
	ha_token2="$(issued "ha2-$(random_hex 24)")"
	(umask 077 && printf '%s\n' "$ha_token2" >"$WORK/web-ha2.token")
	WEBSIM2="familyhub-dev-hasim2-$name"
	HUB_HA_TOKEN="$ha_token2" docker run -d --name "$WEBSIM2" --network "familyhub-${name}_host" \
		--network-alias hasim2 -e HUB_HA_TOKEN -e HUB_SIM_BATTERY=31 --entrypoint hubd "$image" ha-sim >/dev/null || return 1
	before="$(started_times "$name")"

	admin principal create --name dospely --display Dospely --profile adult --home-role home_admin >/dev/null &&
		admin principal create --name dite --display Dite --profile child --guardian dospely >/dev/null &&
		admin principal create --name mikrofon --display Mikrofon --profile voice >/dev/null || return 1
	{
		echo "base $TEST_URL"
		for role in owner:vlastnik adult:dospely child:dite voice:mikrofon; do
			echo "account ${role%:*} ${role#*:}"
			echo "pat ${role%:*} $(new_token "${role#*:}")"
			[ "${role%:*}" = voice ] || echo "invite ${role%:*} $(new_invite "${role#*:}")"
		done
	} | hubtest setup -env "$wenv" || return 1
	# Session cookies and OAuth tokens: in the answers by design, searched for
	# in the logs and the audit only.
	export HUBTEST_ISSUED="$WORK/web-issued.txt"

	web() { step B02 webadmin -env "$wenv" -state "$WORK/web-state.json" -answers "$answers" -needles "$needles" -step "$@"; }
	web ha -ha http://hasim:8123 -ha2 http://hasim2:8123 -ha-token-file "$WORK/web-ha.token" -ha2-token-file "$WORK/web-ha2.token"
	web remote-on
	web_public on
	# From here the program stays in place of cloudflared, so that only the
	# supervisor can start another one.
	tunnel="$(testenv_dc ps -q cloudflared)" && rm -f "$WORK/trial/real" || return 1
	assert B02 "the supervisor started the test program with the token entered on the web (salted hash)" \
		trial_said "$tunnel" "$(trial_line "$WORK/trial" holding "$WORK/web-state.json")"
	sums="$(settings_sums)"
	step B03 webaccess -env "$wenv" -answers "$answers" -needles "$needles" -voice-invite "$(new_invite mikrofon)"
	assert B03 "refused attempts changed nothing" same "$sums" "$(settings_sums)"
	web remote-token
	assert B02 "after the change the supervisor stopped the running process and started a new one with the new token" \
		trial_said "$tunnel" "$(trial_line "$WORK/trial" holding "$WORK/web-state.json")"
	web remote-off
	web_public off
	assert B02 "the whole setup ran without restarting containers" same "$before" "$(started_times "$name")"
	emit B02 not_run "real connection over Cloudflare" "needs a Cloudflare account and token, manual only; the test token is made up"
	step B05 typing -env "$wenv"

	mkdir -p "$WORK/web-logs" || return 1
	for id in $(docker ps -aq --filter "label=com.docker.compose.project=familyhub-$name") "$WEBSIM" "$WEBSIM2"; do
		docker logs "$id" >"$WORK/web-logs/$(docker inspect --format '{{.Name}}' "$id" | tr -d /).log" 2>&1 || return 1
	done
	testenv_sql 'SELECT row_to_json(a)::text FROM audit a' >"$WORK/web-audit.txt" || return 1
	# Now, when everything the trial creates or enters exists.
	# The key between the Hub and its gateway: a volume holds it, not secrets/.
	testenv_dc run --rm -T --no-deps --entrypoint cat gateway-key /gateway-key/gateway_key </dev/null >"$WORK/web-gateway.key" 2>/dev/null
	web_needles "$TEST_ENV_DIR" "$WORK/web-recovery.key" "$WORK/web-ha.token" "$WORK/web-ha2.token" "$WORK/web-gateway.key"
	web_scan "answers" "$WORK"/web-answers*.txt
	web_scan "logy" -needles "$WORK/web-issued.txt" "$WORK"/web-logs/*.log
	web_scan "audit" -needles "$WORK/web-issued.txt" "$WORK/web-audit.txt"
	for f in "$WORK"/web-logs/*.log; do redact <"$f" >"$LOGS/web-${f##*/}"; done
}

phase_web() {
	info "== B02 B03 B05 settings and search in the browser"
	local rc
	step B02 webadmin -env "$ENVFILE" -step demo
	web_prod
	rc=$?
	WEB_NEEDLES=""
	unset HUBTEST_ISSUED
	[ -z "$WEBSIM" ] || docker rm -f "$WEBSIM" >/dev/null 2>&1
	[ -z "$WEBSIM2" ] || docker rm -f "$WEBSIM2" >/dev/null 2>&1
	WEBSIM="" WEBSIM2=""
	[ "$TEST_ENV" = "$MAIN_ENV" ] || { testenv_destroy "$TEST_ENV"; TESTENVS="${TESTENVS% "$TEST_ENV"}"; }
	testenv_use "$MAIN_ENV"
	return "$rc"
}

phase_update() {
	info "== B01 B04 moving from 1.0.0 and updates"
	if ! update_runs; then
		emit B01 not_run "moving from 1.0.0" "scripts/acceptance-update.sh cannot be run here"
		emit B04 not_run "aktualizace z webu" "scripts/acceptance-update.sh cannot be run here"
		return 0
	fi
	HUB_RESULTS_DIR="$RESULTS_DIR" bash "$HUB_ROOT/scripts/acceptance-update.sh" </dev/null 2>"$WORK/update.log" |
		grep --line-buffered '^{"id":' | tee -a "$RESULTS"
	local rc="${PIPESTATUS[0]}"
	redact <"$WORK/update.log" >"$LOGS/update.log"
	return "$rc"
}

phase_mcp() {
	info "== B06-B11 MCP servers and local apps"
	if ! mcp_runs; then
		emit B06 not_run "servery MCP" "scripts/acceptance-mcp.sh cannot be run here"
		return 0
	fi
	bash "$HUB_ROOT/scripts/acceptance-mcp.sh" </dev/null 2>"$WORK/mcp.log" |
		grep --line-buffered '^{"id":' | tee -a "$RESULTS"
	local rc="${PIPESTATUS[0]}"
	redact <"$WORK/mcp.log" >"$LOGS/mcp.log"
	return "$rc"
}

# Runs last: every service of every installation of the run is stopped, so that
# the collected logs are complete, and nothing has been removed yet.
phase_leaks() {
	info "== A11 logs and leaks of keys and private text"
	local needles="$WORK/needles.txt" shapes="$WORK/scan/config" name f gaps services
	testenv_stop || emit A11 fail "stopping services before the log check"
	[ -z "$STUDIO_PID" ] || kill "$STUDIO_PID" 2>/dev/null
	logs_stop
	# Every container still present has a complete log, and every service switched
	# on in an environment left one, even if its container is gone since.
	gaps="$(logs_gaps
		for name in $TESTENVS; do
			services="$(testenv_services "$name")" && [ -n "$services" ] ||
				echo "the list of services of environment $name cannot be read"
			# A17 starts "public" on its own, outside the enabled profiles.
			[ "$name" != "$MAIN_ENV" ] || services="$services public"
			# shellcheck disable=SC2086 # one argument per service
			logs_missing "$WORK/containers" "familyhub-$name" $services
		done
		outside_logs
		save_logs)"
	if [ -z "$gaps" ]; then
		emit A11 pass "complete log collection of all services" "containers $(ls "$WORK"/containers/*.log | wc -l | tr -d ' ')"
	else
		emit A11 fail "complete log collection of all services" "$gaps"
	fi

	# Known values of this run: everything registered when it was created and
	# the keys each installation holds now.
	for name in $TESTENVS; do register_env "$name"; done
	sort -u "$HUBTEST_REGISTRY" >"$needles"
	chmod 600 "$needles"
	step A11 scan -needles "$needles" -label "logs of all services" "$WORK/containers"
	step A11 scan -needles "$needles" -label "export diagnostiky" "$WORK/scan/diag"
	step A11 scan -needles "$needles" -label "test results written before the check" "$RESULTS_DIR"
	# The check itself is checked: a registered value planted in a file is found.
	local canary="nastrazena-hodnota-$RANDOM$RANDOM"
	printf '%s\n' "$canary" >>"$needles"
	mkdir -p "$WORK/planted" && printf 'x %s x\n' "$canary" >"$WORK/planted/log"
	assert A11 "a planted test value is found by the search" says "found in:" \
		"$("$WORK/hubtest" scan -needles "$needles" "$WORK/planted" 2>&1)"

	# Independently of this run: nothing shaped like a key in what is shipped
	# or in the configuration of the installations.
	local d paths=()
	for d in cmd internal scripts compose config docs deploy api examples hub; do
		[ ! -e "$HUB_ROOT/$d" ] || paths[${#paths[@]}]="$HUB_ROOT/$d"
	done
	step A11 scan -shapes -label "package folders cmd internal scripts compose config docs deploy api examples and file hub" "${paths[@]}"
	mkdir -p "$shapes"
	for name in $TESTENVS; do
		mkdir -p "$shapes/$name" && cp "$TEST_HUB_HOME/$name/env" "$shapes/$name/env" &&
			cp -R "$TEST_HUB_HOME/$name/config" "$shapes/$name/config" || emit A11 fail "kopie konfigurace $name"
	done
	step A11 scan -shapes -label "configuration of the installations" "$shapes"
	from_sources || emit A11 not_run "keys in the source code (cmd, internal)" "the package holds no source code; images and binaries are not searched"
}

phase_restore() {
	info "== A10 backup and restore into a second project"
	local file key
	step A10 snapshot -env "$ENVFILE" -out "$WORK/before-backup.json" -name "snapshot before backup"
	if ! testenv_hub backup </dev/null >"$WORK/backup.log" 2>&1; then
		emit A10 fail "encrypted backup" "$(redact <"$WORK/backup.log" | tail -n 3)"
		return 1
	fi
	# Scheduled and work realm backups lie there too.
	file="$(ls -t "$TEST_ENV_DIR"/backups/hub-*.age 2>/dev/null | head -n 1)"
	key="$TEST_ENV_DIR/recovery-key.txt"
	assert A10 "the backup was created" test -s "$file" || return 1
	assert A10 "trial restore (restore --check)" testenv_hub restore --check "$file" </dev/null
	SRC="$TEST_ENV"
	if ! new_env dev-acc-dst; then
		emit A10 fail "installing the second project"
		return 1
	fi
	DST="$TEST_ENV"
	printf '%s\n' "$DST" | testenv_hub restore --replace "$file" --key "$key" >"$WORK/restore.log" 2>&1
	local rc=$?
	redact <"$WORK/restore.log" >"$LOGS/restore.log"
	assert A10 "restore into a second project" test "$rc" -eq 0 || return 1
	sed "s#\"base_url\": *\"[^\"]*\"#\"base_url\": \"$TEST_URL\"#" "$ENVFILE" >"$WORK/env-dst.json"
	step A10 snapshot -env "$WORK/env-dst.json" -compare "$WORK/before-backup.json" -name "counts, attachments, texts, tokens and permissions match"
	step A10 login -env "$WORK/env-dst.json"
}

# A restore into the same installation must not bring back what was revoked
# after the backup, and must not overwrite newer configuration.
revoke_connections() { # principal
	local ids id
	ids="$(admin connection list --principal "$1" --json | grep -oE '"id": *"[0-9a-f-]{36}"' | grep -oE '[0-9a-f-]{36}')"
	[ -n "$ids" ] || return 1
	for id in $ids; do admin connection revoke --id "$id" >/dev/null || return 1; done
}

phase_inplace() {
	info "== A10 restore over the existing installation"
	local env="$WORK/inplace.json" st="$WORK/inplace-state.json" key file n sum
	cp "$ENVFILE" "$env"
	for n in obn-token obn-zakazany obn-heslo; do
		assert A10 "creating test account $n" admin principal create --name "$n" --display "$n" --profile adult || return 1
	done
	{
		echo "account gone obn-token"
		echo "account off obn-zakazany"
		echo "account reset obn-heslo"
		echo "invite gone $(new_invite obn-token)"
		echo "invite off $(new_invite obn-zakazany)"
		echo "invite reset $(new_invite obn-heslo)"
		echo "pat gone $(new_token obn-token)"
		echo "pat off $(new_token obn-zakazany)"
	} | hubtest setup -env "$env" || return 1
	step A10 inplace -env "$env" -state "$st" -step before || return 1
	assert A10 "backup before revoking access" testenv_hub backup </dev/null || return 1
	file="$(ls -t "$TEST_ENV_DIR"/backups/hub-*.age | head -n 1)"
	key="$TEST_ENV_DIR/recovery-key.txt"
	assert A10 "revoking the personal token and connection after the backup" revoke_connections obn-token
	assert A10 "disabling an account after the backup" admin principal disable --name obn-zakazany
	echo "invite reset $(new_invite obn-heslo)" | hubtest setup -env "$env" ||
		emit A10 fail "restoring the account by a new invitation after the backup"
	step A10 inplace -env "$env" -state "$st" -step after-backup
	printf '\n' >>"$TEST_ENV_DIR/settings/shared/entities.json"
	sum="$(sha_sum "$TEST_ENV_DIR/settings/shared/entities.json")"
	printf '%s\n' "$TEST_ENV" | testenv_hub restore --replace "$file" --key "$key" >"$WORK/inplace.log" 2>&1
	local rc=$?
	redact <"$WORK/inplace.log" >"$LOGS/restore-inplace.log"
	assert A10 "restore in the same installation (restore --replace)" test "$rc" -eq 0 || return 1
	step A10 inplace -env "$env" -state "$st" -step check
	assert A10 "settings/shared/entities.json edited after the backup stayed current" same "$sum" "$(sha_sum "$TEST_ENV_DIR/settings/shared/entities.json")"
}

# says EXPECTED OUTPUT: shows what was said instead when it does not match.
says() { case "$2" in *"$1"*) ;; *) printf '%s\n' "$2" | redact | tail -n 3; return 1 ;; esac; }

# refused_restore NAME EXPECTED_MESSAGE ARGS...: the restore has to fail for the
# named reason, leave the data as they were and the Hub running.
refused_restore() {
	local name="$1" expected="$2" before out rc
	shift 2
	before="$(baseline_digest)"
	out="$(printf '%s\n' "$TEST_ENV" | testenv_hub restore --replace "$@" 2>&1)"
	rc=$?
	assert A10 "$name: the restore is refused" test "$rc" -ne 0
	assert A10 "$name: for the right reason" says "$expected" "$out"
	assert A10 "$name: the data did not change" same "$before" "$(baseline_digest)"
	assert A10 "$name: the Hub keeps running" curl -fsS --max-time 10 "$TEST_URL/readyz"
}

phase_refused() { # recovery key of another installation
	info "== A10 a restore that must be refused"
	local file
	file="$(ls -t "$TEST_ENV_DIR"/backups/hub-*.age | head -n 1)"
	refused_restore "foreign recovery key" "neprošla ověřením" "$file" --key "$1"
	file="$(ls -t "$TEST_ENV_DIR"/backups/work-*.age 2>/dev/null | head -n 1)"
	if [ -z "$file" ]; then
		emit A10 fail "company backup without --work" "the company part backup was not created"
		return
	fi
	refused_restore "company backup without --work" "záloha firemní části" "$file" --key "$TEST_ENV_DIR/recovery-key.txt"
}

# Sum of the rows created at schema 1; independent of later columns.
baseline_digest() {
	testenv_sql "SELECT md5(coalesce(string_agg(t.row, '|' ORDER BY t.row),'')) || ' ' || count(*) FROM (
		SELECT 'p' || id || name || profile || status AS row FROM principals
		UNION ALL SELECT 's' || id || slug FROM spaces
		UNION ALL SELECT 'm' || principal_id || space_id || role FROM memberships WHERE revoked_at IS NULL
		UNION ALL SELECT 'n' || id || space_id || text || version FROM memories
		UNION ALL SELECT 'a' || id || memory_id || sha256 || encode(data,'hex') FROM attachments) t"
}

schema_version_db() { testenv_sql 'SELECT max(version) FROM schema_migrations'; }

phase_upgrade() {
	info "== A15 moving from the base migration, going back and restart after an outage"
	local before latest file key
	if from_sources; then
		latest="$(ls "$HUB_ROOT"/internal/db/migrations/*.sql | wc -l | tr -d ' ')"
	else
		latest="$(cat "$HUB_ROOT/SCHEMA")"
	fi
	testenv_dc stop api worker applier scheduler ha-adapter >/dev/null 2>&1
	testenv_dc exec -T postgres psql -v ON_ERROR_STOP=1 -U hub -d postgres -c 'DROP DATABASE hub WITH (FORCE)' -c 'CREATE DATABASE hub OWNER hub' </dev/null >/dev/null
	assert A15 "empty database at base migration 1" testenv_dc run --rm -T migrate migrate --to 1 </dev/null || return 1
	assert A15 "the schema is at version 1" same 1 "$(schema_version_db)"
	register "Zaznam z prvniho vydani"
	assert A15 "inserting test data into schema 1" testenv_sql "
		INSERT INTO principals(id,kind,profile,name,display_name,is_owner) VALUES
			('11111111-1111-4111-8111-111111111111','human','adult','zaklad','Zaklad',true);
		INSERT INTO spaces(id,kind,slug,name) VALUES ('22222222-2222-4222-8222-222222222222','family','family','Rodina');
		INSERT INTO memberships(space_id,principal_id,role) VALUES
			('22222222-2222-4222-8222-222222222222','11111111-1111-4111-8111-111111111111','parent');
		INSERT INTO memories(id,space_id,author_id,text) VALUES ('33333333-3333-4333-8333-333333333333',
			'22222222-2222-4222-8222-222222222222','11111111-1111-4111-8111-111111111111','Zaznam z prvniho vydani');
		INSERT INTO attachments(memory_id,filename,content_type,size,sha256,data) VALUES
			('33333333-3333-4333-8333-333333333333','a.txt','text/plain',4,encode(sha256('data'),'hex'),'data')" || return 1
	before="$(baseline_digest)"
	if ! testenv_hub backup </dev/null >"$WORK/backup1.log" 2>&1; then
		emit A15 fail "backup before the update" "$(redact <"$WORK/backup1.log" | tail -n 3)"
		return 1
	fi
	file="$(ls -t "$TEST_ENV_DIR"/backups/hub-*.age | head -n 1)"
	assert A15 "update to the current migrations" testenv_dc run --rm -T migrate </dev/null || return 1
	assert A15 "the schema is at the current version" same "$latest" "$(schema_version_db)"
	assert A15 "data after the update match" same "$before" "$(baseline_digest)"
	assert A15 "the Hub starts on the updated data" testenv_hub start </dev/null || return 1

	local token memory_id=33333333-3333-4333-8333-333333333333
	token="$(new_token zaklad)"
	(umask 077 && printf 'header = "Authorization: Bearer %s"\n' "$token" >"$WORK/zaklad.curl")
	read_old() { curl -fsS --max-time 10 -K "$WORK/zaklad.curl" "$TEST_URL/v1/memories/$memory_id" | grep -q "Zaznam z prvniho vydani"; }
	assert A15 "the app reads a record from the first release" read_old

	# Only a write that is really there can later be found missing.
	assert A15 "write after the update" testenv_sql "INSERT INTO spaces(kind,slug,name) VALUES ('parents','parents','After update')" || return 1
	assert A15 "the post-update write exists exactly once before the restore" \
		same 1 "$(testenv_sql "SELECT count(*) FROM spaces WHERE slug='parents'")" || return 1
	# The recovery key belongs to this environment, not to the restored one.
	key="$TEST_ENV_DIR/recovery-key.txt"
	printf '%s\n' "$TEST_ENV" | testenv_hub restore --replace "$file" --key "$key" >"$WORK/rollback.log" 2>&1
	local rc=$?
	redact <"$WORK/rollback.log" >"$LOGS/rollback.log"
	assert A15 "going back by restoring the pre-update backup" test "$rc" -eq 0 || return 1
	assert A15 "after going back the data match the state before the update" same "$before" "$(baseline_digest)"
	assert A15 "the write made after the update is gone" same 0 "$(testenv_sql "SELECT count(*) FROM spaces WHERE slug='parents'")"

	assert A15 "hard kill of the database and API" testenv_dc kill postgres api
	assert A15 "starting again after the outage" testenv_hub start </dev/null || return 1
	assert A15 "data after the outage match" same "$before" "$(baseline_digest)"
}

# phase_benchmark runs A16 last and alone: the other environments are gone, so
# nothing of ours competes with the measured core.
phase_benchmark() {
	info "== A16 performance and memory (about 25 minutes)"
	testenv_cleanup
	TESTENVS=""
	HUB_RESULTS_DIR="$RESULTS_DIR" bash "$HUB_ROOT/scripts/benchmark.sh" >"$LOGS/benchmark.log" 2>&1
	local rc=$? lines
	lines="$(cat "$RESULTS_DIR"/bench-*/results.jsonl 2>/dev/null)"
	[ -z "$lines" ] || printf '%s\n' "$lines" | tee -a "$RESULTS"
	[ "$rc" = 0 ] && [ -n "$lines" ] || emit A16 fail "performance and memory measurement" "ended with code $rc, see logs/benchmark.log"
}

# ---- run ----

info "Results are saved to $RESULTS_DIR"
build_info
info "Version $BUILD_VERSION, revision $BUILD_REVISION, build $BUILD_TIME"
test_binaries "$WORK" >"$WORK/build.log" 2>&1 || {
	emit A01 fail "preparing the test client" "$(tail -n 3 "$WORK/build.log")"
	exit 1
}

export HUBTEST_REGISTRY="$WORK/registry.txt"
(umask 077 && : >"$HUBTEST_REGISTRY") || exit 1
MAIN_ENV=""

logs_start "$WORK/containers" dev-acc || { emit A11 fail "log collection could not be started"; exit 1; }

# Before the suite's own environments: none of them may hold networks yet.
[ "$MODE" != acceptance ] || phase A01 phase_quickstart

if [ "$MODE" = web ]; then
	if phase A01 phase_install; then
		phase B02 phase_web
	fi
	exit 0
fi

if phase A01 phase_install; then
	# First: it needs the demo as installed and leaves nothing behind.
	if [ "$MODE" = acceptance ]; then
		phase B02 phase_web
		phase B01 phase_update
		phase B06 phase_mcp
	fi
	phase A02 phase_identity
	phase A06 phase_persist
	if [ "$MODE" = acceptance ]; then
		phase A07 phase_approval
	fi
	phase A09 phase_offline
	if [ "$MODE" = acceptance ]; then
		phase A13 phase_race
		phase A13 phase_appliers
		testenv_dc up -d --wait worker applier >/dev/null 2>&1
		phase A14 phase_code
		phase A14 phase_work
		phase A17 phase_public
		phase A11 phase_diag
		if phase A10 phase_restore && [ -n "${DST:-}" ]; then
			# These run against the source installation, which has the work realm.
			testenv_use "$SRC"
			phase A10 phase_refused "$TEST_HUB_HOME/$DST/recovery-key.txt"
			phase A10 phase_inplace
			testenv_use "$DST"
			phase A15 phase_upgrade
		else
			emit A15 skip "moving from the base migration" "the second project from A10 is not available"
		fi
		phase A11 phase_leaks
	fi
fi

emit A12 not_run "real mobile and voice clients" "only ./hub test --live"
emit A17 not_run "live remote access over Cloudflare Tunnel" "only ./hub test --live"
if [ "$MODE" = acceptance ]; then
	if [ "$BENCHMARK" = 1 ]; then
		phase_benchmark
	else
		emit A16 not_run "performance and memory" "skipped by --no-benchmark"
	fi
fi
exit 0
