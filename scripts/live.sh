#!/usr/bin/env bash
# ./hub test --live: A17 against the configured public address and a guided
# walk through the real clients of A12. Nothing is reported as verified unless
# it was checked in this run. Must work with macOS bash 3.2.
#
#   scripts/live.sh [--env NAME]        (or HUB_ENV=NAME)
#
# Without a terminal every manual step is recorded as not_run. This computer
# controls the test; the remote access from another network is done by a person
# with an external client and stays not_run without it. The public
# address is called with OAuth only (account in HUBTEST_ACCOUNT, password in
# HUBTEST_PASSWORD); a personal token in HUBTEST_TOKEN is used solely for the
# local checks. Secrets are never passed as arguments.
#
# Every check of a part that was started is required: one that is missing or was
# skipped fails the run. An interrupted run keeps a non-zero exit status and
# lists every step it did not get to as not_run.
set -uo pipefail

ROOT="${HUB_ROOT:-$(cd "$(dirname "$0")/.." && pwd)}"
HUB_ROOT="$ROOT"
# shellcheck source=hub.d/testenv.sh
. "$ROOT/scripts/hub.d/testenv.sh"

ENV_NAME="${HUB_ENV:-}"
while [ $# -gt 0 ]; do
	case "$1" in
	--env) ENV_NAME="${2:?--env needs a name}" && shift ;;
	--demo) ENV_NAME=demo ;;
	--prod) ENV_NAME=prod ;;
	*) die "usage: scripts/live.sh [--env NAME]" ;;
	esac
	shift
done
select_env

INTERACTIVE=0
[ -t 0 ] && [ -t 1 ] && INTERACTIVE=1

RESULTS_DIR="${HUB_RESULTS_DIR:-$ROOT/test-results}/live-$(date +%Y%m%d-%H%M%S)"
RESULTS="$RESULTS_DIR/results.jsonl"
mkdir -p "$RESULTS_DIR" || die "cannot create $RESULTS_DIR"
: >"$RESULTS"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/familyhub-live.XXXXXX")" || die "cannot create the working directory"
TUNNEL_STOPPED=0
REQUIRED=""
PLAN=""
COMPLETE=0

# require ID NAME...: these checks must pass, because their part was started.
require() {
	local id="$1" name
	shift
	for name in "$@"; do REQUIRED="$REQUIRED$id|$name
"; done
}

json_text() { printf '%s' "$1" | tr -d '"\\' | tr '\n\t' '  ' | cut -c1-400; }
emit() { # id status name detail
	printf '{"id":"%s","name":"%s","status":"%s","detail":"%s","ms":0}\n' \
		"$1" "$(json_text "$3")" "$2" "$(json_text "${4:-}")" | tee -a "$RESULTS"
}

# plan ID NAME...: steps the guide is going to report. part_done ID: that part
# ran to its end, so whatever it left out was left out for a reason of its own.
plan() {
	local id="$1" name
	shift
	for name in "$@"; do PLAN="$PLAN$id|$name
"; done
}
part_done() {
	PLAN="$(printf '%s' "$PLAN" | grep -v "^$1|")
"
}

running() { [ -n "$(dc ps -q --status running "$1" 2>/dev/null)" ]; }

finish() {
	local rc=$?
	trap - EXIT
	trap '' INT TERM HUP # a second Ctrl-C must not cut the report short
	# The tunnel must never stay down because the test was interrupted.
	if [ "$TUNNEL_STOPPED" = 1 ]; then dc start cloudflared >/dev/null 2>&1 || warn "start the tunnel by hand: ./hub start --env $ENV_NAME"; fi
	unset HUBTEST_TOKEN HUBTEST_PASSWORD
	local line
	while IFS= read -r line; do
		[ -z "$line" ] || emit "${line%%|*}" fail "a required check is missing: ${line#*|}"
	done <<<"$(printf '%s' "$REQUIRED" | check_required "$RESULTS")"
	# Nobody answered these, so they are not recorded in the Hub.
	if [ "$COMPLETE" != 1 ]; then
		while IFS= read -r line; do
			[ -z "$line" ] || grep -qF "\"id\":\"${line%%|*}\",\"name\":\"$(json_text "${line#*|}")\"" "$RESULTS" ||
				emit "${line%%|*}" not_run "${line#*|}" "the guide was interrupted"
		done <<<"$PLAN"
	fi
	rm -rf "$WORK"
	{
		build_info
		printf '# Live tests\n\nSuite: version %s, revision %s, build %s.\n\n' "$BUILD_VERSION" "$BUILD_REVISION" "$BUILD_TIME"
		printf 'Environment: %s. Version: %s. Address: %s\n\n' "$ENV_NAME" "$(cat "$ENV_DIR/current" 2>/dev/null)" "${PUBLIC_URL:-not set}"
		printf '| Test | Check | Status | Note |\n|---|---|---|---|\n'
		sed 's/|/ /g; s/.*"id":"\([^"]*\)","name":"\([^"]*\)","status":"\([^"]*\)","detail":"\(.*\)","ms".*/| \1 | \2 | \3 | \4 |/' "$RESULTS"
	} >"$RESULTS_DIR/summary.md"
	echo "Results: $RESULTS_DIR/summary.md"
	[ "$rc" -eq 0 ] || exit "$rc"
	if [ "$COMPLETE" != 1 ] || grep -qE '"status":"(fail|failed)"' "$RESULTS"; then exit 1; fi
	exit 0
}
trap finish EXIT
trap 'exit 130' INT TERM HUP

PUBLIC_URL="$(public_url)"

info "== What is set up (environment $ENV_NAME)"
info "Local address:   $HUB_BASE_URL"
if tunnel_on; then info "Remote access:   on, $PUBLIC_URL"; else info "Remote access:   off"; fi
if [ -n "$(ha_url)" ]; then info "Home Assistant:  $(ha_url)"; else info "Home Assistant:  not connected"; fi
if [ -n "$(env_get HUB_OIDC_ISSUER)" ]; then info "Sign-in:         OIDC $(env_get HUB_OIDC_ISSUER)"; else info "Sign-in:         local passwords"; fi
[ "$(env_get HUB_DEMO)" != true ] || info "Note: the demo environment is not exposed to the internet."

# ---- A17 external client ----

# external_sql NONCE ACCOUNT: the client that stored a memory holding the one
# time value over an OAuth connection of the account through the public address.
# The guide's own clients are called hubtest-*.
external_sql() {
	cat <<SQL
SELECT c.client_name FROM memories m
JOIN audit a ON a.object_type = 'memory' AND a.object_id = m.id::text AND a.operation = 'memory.save' AND a.outcome = 'ok'
JOIN connections c ON c.id = a.connection_id
JOIN principals p ON p.id = c.principal_id
WHERE strpos(m.text, '$1') > 0 AND p.name = '$2' AND c.kind = 'oauth' AND c.audience = 'public'
	AND c.client_name NOT LIKE 'hubtest-%'
LIMIT 1
SQL
}

# external WHEN: a call from another network. The Hub can prove that the value
# arrived through the public address on an OAuth connection of the account; from
# which network only the person knows. Neither alone is enough.
external() {
	local title="call of an external client from another network $1" nonce answer="" client=""
	if [ "$INTERACTIVE" != 1 ]; then
		emit A17 not_run "$title" "non-interactive run"
		return
	fi
	if ! printf '%s\n' "${LOGIN_NAME:-}" | grep -qxE '[a-z][a-z0-9_-]{0,31}'; then
		emit A17 not_run "$title" "no Hub account for the external client to sign in with"
		return
	fi
	nonce="external-$(random_hex 6)"
	printf '\n-- %s\nOn another device outside the home network (for example a phone with Wi-Fi off), in a client connected to %s/mcp with account %s, enter:\n  Save the note “%s” to my private memory in the family Hub.\nYou can delete the note afterwards in the web administration.\n' \
		"$title" "$PUBLIC_URL" "$LOGIN_NAME" "$nonce"
	printf 'Did the client save the note, and did the call come from another network, not from this computer? (yes/no) [no]: ' >&2
	IFS= read -r answer || answer=""
	if [ "$answer" != yes ]; then
		emit A17 not_run "$title" "the person did not confirm a call from another network"
		return
	fi
	client="$(sql "$(external_sql "$nonce" "$LOGIN_NAME")" 2>/dev/null)"
	if [ -z "$client" ]; then
		emit A17 not_run "$title" "the Hub did not get the value $nonce over an OAuth connection of account $LOGIN_NAME on the public address"
		return
	fi
	emit A17 pass "$title" "the value $nonce came over the OAuth connection of client $client; a person confirmed the other network"
}

# ---- A17 ----

A17_REMOTE=("the public address answers over HTTPS with a valid certificate"
	"tools cannot be used without signing in (401 with an OAuth challenge)"
	"OAuth metadata point to the public address and require PKCE S256"
	"internal paths do not exist on the public interface"
	"a real MCP call over the public address")
A17_OUTAGE=("after the tunnel stops remote access is unavailable"
	"local sign-in with the tunnel stopped"
	"local write and lookup in the memory with the tunnel stopped"
	"local creation and lookup of a task with the tunnel stopped"
	"after the tunnel is restored remote access works again")
A17_OUTAGE_HA="local read of Home Assistant with the tunnel stopped"

plan_a17() {
	if ! tunnel_on || [ -z "$PUBLIC_URL" ]; then
		plan A17 "live remote access"
		return
	fi
	plan A17 "${A17_REMOTE[@]}" "call of an external client from another network before the outage" \
		"${A17_OUTAGE[@]}" "call of an external client from another network after restoring"
	[ -z "$(ha_url)" ] || plan A17 "$A17_OUTAGE_HA"
}

live() { # step, address
	"$WORK/hubtest" live -url "${2:-$PUBLIC_URL}" -step "$1" -account "${LOGIN_NAME:-}" \
		"-ha=$([ -n "$(ha_url)" ] && echo true || echo false)" -ha-alias "${HUBTEST_HA_ALIAS:-}" | tee -a "$RESULTS"
	[ "${PIPESTATUS[0]}" -eq 0 ] || emit A17 fail "step $1 of the live test ended with an error"
}

a17() {
	info ""
	info "== A17 remote access"
	if ! tunnel_on || [ -z "$PUBLIC_URL" ]; then
		emit A17 not_run "live remote access" "the tunnel is not on (./hub tunnel enable), the live test was not run"
		return
	fi
	if ! test_binaries "$WORK" >"$WORK/build.log" 2>&1; then
		emit A17 fail "live remote access" "the test client cannot be prepared: $(tail -n 2 "$WORK/build.log")"
		return
	fi
	LOGIN_NAME="${HUBTEST_ACCOUNT:-}"
	if [ -z "$LOGIN_NAME" ] && [ "$INTERACTIVE" = 1 ]; then
		info "The public address accepts OAuth only: enter a Hub account. It is not stored anywhere."
		printf 'Sign-in name (Enter = skip, the test then fails): ' >&2
		IFS= read -r LOGIN_NAME || LOGIN_NAME=""
		if [ -n "$LOGIN_NAME" ]; then
			read_hidden "Password (input is hidden): " HUBTEST_PASSWORD
		fi
	fi
	export HUBTEST_PASSWORD="${HUBTEST_PASSWORD:-}" HUBTEST_TOKEN="${HUBTEST_TOKEN:-}"
	require A17 "${A17_REMOTE[@]}"
	live all
	external "before the outage"

	if [ "$INTERACTIVE" != 1 ]; then
		emit A17 not_run "stopping and restoring the tunnel" "a non-interactive run does not stop the tunnel"
		external "after restoring"
		return
	fi
	local answer=""
	printf 'Stop the tunnel for a moment and check that local access keeps working? (yes/no) [no]: ' >&2
	IFS= read -r answer || answer=""
	if [ "$answer" != yes ]; then
		emit A17 not_run "stopping and restoring the tunnel" "the user skipped the test"
		emit A17 not_run "call of an external client from another network after restoring" "the tunnel was not stopped"
		return
	fi
	# Without an OAuth account (for example with an external identity provider)
	# the local checks can use a personal token.
	if [ -z "$HUBTEST_PASSWORD" ] && [ -z "$HUBTEST_TOKEN" ]; then
		read_hidden "Personal token for the local test (input is hidden): " HUBTEST_TOKEN
		export HUBTEST_TOKEN
	fi
	require A17 "${A17_OUTAGE[@]}"
	[ -z "$(ha_url)" ] || require A17 "$A17_OUTAGE_HA"
	TUNNEL_STOPPED=1
	if ! dc stop cloudflared >/dev/null 2>&1; then
		emit A17 fail "stopping the tunnel" "the cloudflared container could not be stopped"
		return
	fi
	live down
	live local "$HUB_BASE_URL"
	if dc start cloudflared >/dev/null 2>&1; then
		TUNNEL_STOPPED=0
		live recovered
		external "after restoring"
	else
		emit A17 fail "restoring the tunnel" "the cloudflared container did not start"
	fi
}

# ---- A12 ----

record() { # client version mode capability status note
	if ! running api; then
		warn "the Hub is not running, the result was saved to the file only"
		return
	fi
	dc run --rm -T --no-deps api admin connector-check record --client "$1" --client-version "$2" \
		--mode "$3" --capability "$4" --status "$5" --note "$6" </dev/null >/dev/null 2>&1 ||
		warn "the result could not be saved to the Hub, it is only in the file"
}

manual() { # client mode capability title instructions [result id]
	local client="$1" mode="$2" capability="$3" title="$4" id="${6:-A12}" status="" version="" note="" answer=""
	if [ "$INTERACTIVE" != 1 ]; then
		emit "$id" not_run "$title" "non-interactive run"
		return
	fi
	printf '\n-- %s\n%s\n' "$title" "$5"
	while [ -z "$status" ]; do
		printf 'Result: [v]erified, [f]ailed, [u]nsupported, [s]kip (or Enter): ' >&2
		IFS= read -r answer || answer=s
		case "$answer" in
		v) status=verified ;;
		f) status=failed ;;
		u) status=unsupported ;;
		s | "") status=not_run ;;
		esac
	done
	if [ "$status" != not_run ]; then
		while [ -z "$version" ]; do
			printf 'Version of the app (and the system): ' >&2
			IFS= read -r version || version="not given"
		done
		printf 'Note (no personal data or keys, Enter = none): ' >&2
		IFS= read -r note || note=""
		note="$(printf '%s' "$note" | cut -c1-400)"
		emit "$id" "$status" "$title" "$version $note"
		record "$client" "$version" "$mode" "$capability" "$status" "$note"
	else
		note="step skipped, not tried"
		emit "$id" "$status" "$title" " $note"
		record "$client" "not given" "$mode" "$capability" "$status" "$note"
	fi
}

TASK_ID=""
ask_task_id() {
	local answer=""
	[ "$INTERACTIVE" = 1 ] || return 0
	while [ -z "$TASK_ID" ]; do
		printf 'Task ID that the dot printed (Enter = I have none): ' >&2
		IFS= read -r answer || answer=""
		[ -n "$answer" ] || return 0
		answer="$(printf '%s' "$answer" | tr 'A-F' 'a-f')"
		if printf '%s\n' "$answer" | grep -qxE '[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}'; then
			TASK_ID="$answer"
		else
			warn "that is not a task ID"
		fi
	done
}

# phase_sql TASK_ID: "segment|seconds" from the task history. Waiting is told
# apart by what each interval between two events was waiting for, so a human,
# the applier and a worker are never added together. The worker's run is split
# by the notes the Hub writes when Claude Code starts and ends; without them the
# parts are left out rather than guessed. The note texts are those of
# internal/tasks.
phase_sql() {
	cat <<SQL
WITH e AS (SELECT id, at, from_state, to_state, note, lead(at) OVER (ORDER BY id) AS until
	FROM task_events WHERE task_id = '$1'),
c AS (SELECT max(at) AS claimed FROM e WHERE from_state = 'queued' AND to_state = 'running'),
s AS (SELECT max(at) AS started FROM e, c WHERE note = 'Claude Code spuštěn' AND at >= claimed),
f AS (SELECT max(at) AS finished FROM e, s WHERE note = 'Claude Code skončil' AND at >= started),
r AS (SELECT max(at) AS received FROM e, c WHERE note IN ('pracovní uzel odevzdal výsledek', 'the worker node submitted the result') AND at >= claimed),
waits AS (
	SELECT CASE
		WHEN note IN ('schváleno, čeká na nasazení', 'approved, waiting for deployment') THEN '8 waiting for the applier'
		WHEN note IN ('pracovní uzel odevzdal výsledek', 'the worker node submitted the result') THEN '6 making the result available in the Hub'
		WHEN to_state = 'queued' THEN '1 waiting in the queue'
		WHEN to_state = 'awaiting_approval' THEN '7 waiting for a person'
		WHEN to_state = 'applying' THEN '9 apply and verification'
	END AS segment, extract(epoch FROM until - at) AS secs FROM e WHERE until IS NOT NULL),
run(segment, secs) AS (
	SELECT '2 preparing the copy', extract(epoch FROM started - claimed) FROM c, s
	UNION ALL SELECT '3 Claude Code run', extract(epoch FROM finished - started) FROM s, f
	UNION ALL SELECT '4 checking the proposal', extract(epoch FROM received - finished) FROM f, r
	UNION ALL SELECT '5 worker run in total', extract(epoch FROM received - claimed) FROM c, r)
SELECT segment || '|' || round(sum(secs)::numeric, 3)
FROM (SELECT segment, secs FROM waits UNION ALL SELECT segment, secs FROM run) x
WHERE segment IS NOT NULL AND secs IS NOT NULL
GROUP BY segment ORDER BY segment
SQL
}

# phases records every time separately; a segment the task never went through
# (or has not finished) is not_run, never zero.
phases() {
	local spent segment accepted
	if [ -z "$TASK_ID" ]; then
		emit A12 not_run "times of the task phases" "no task ID"
		return
	fi
	accepted="$(sql "SELECT to_char(created_at, 'YYYY-MM-DD HH24:MI:SS.MS TZ') FROM tasks WHERE id = '$TASK_ID'" 2>/dev/null)"
	if [ -z "$accepted" ]; then
		emit A12 not_run "times of the task phases" "task $TASK_ID is not in the Hub"
		return
	fi
	emit A12 recorded "time: task accepted" "$accepted, task $TASK_ID"
	spent="$(sql "$(phase_sql "$TASK_ID")" 2>/dev/null)"
	for segment in "1 waiting in the queue" "2 preparing the copy" "3 Claude Code run" "4 checking the proposal" \
		"5 worker run in total" "6 making the result available in the Hub" "7 waiting for a person" \
		"8 waiting for the applier" "9 apply and verification"; do
		if printf '%s\n' "$spent" | grep -qF "$segment|"; then
			emit A12 recorded "time: ${segment#? }" "$(printf '%s\n' "$spent" | grep -F "$segment|" | cut -d'|' -f2) s"
		else
			emit A12 not_run "time: ${segment#? }" "this finished phase is not in the task history"
		fi
	done
}

# The HA steps change the test target of docs/home-assistant.md. Starting them
# without it would end in a proposal for something else.
ha_prepared() {
	local title="test switch input_boolean.hub_test and its automation" answer=""
	if [ "$INTERACTIVE" != 1 ]; then
		emit A12 not_run "$title" "non-interactive run"
		return 1
	fi
	if ! entities_content 2>/dev/null | grep -q '"input_boolean\.hub_test"'; then
		emit A12 not_run "$title" "input_boolean.hub_test is not among the allowed entities (docs/home-assistant.md, First live test)"
		return 1
	fi
	printf '\n-- %s\nDoes automations.yaml hold an automation that switches input_boolean.hub_test on at a certain time, and is input_boolean.hub_test in auto_apply_entities of both apps? (yes/no) [no]: ' "$title" >&2
	IFS= read -r answer || answer=""
	if [ "$answer" != yes ]; then
		emit A12 not_run "$title" "readiness in Home Assistant not confirmed"
		return 1
	fi
	emit A12 verified "$title" "the alias is in entities.json, a person confirmed the automation"
}

# Whether the Hub offered the proposal for approval, from the task itself.
approvable() {
	local title="2a. the proposal can be approved" state=""
	if [ -z "$TASK_ID" ]; then
		emit A12 not_run "$title" "no task ID"
		return
	fi
	state="$(sql "SELECT state FROM tasks WHERE id = '$TASK_ID'" 2>/dev/null)"
	if [ "$state" = manual_deploy_required ]; then
		emit A12 failed "$title" "manual_deploy_required: the proposal is ready, NOT APPLIED, the Hub does not offer it for approval; check auto_apply_entities and the diff in the task detail"
	elif [ -n "$(sql "SELECT 1 FROM task_events WHERE task_id = '$TASK_ID' AND to_state = 'awaiting_approval' LIMIT 1" 2>/dev/null)" ]; then
		emit A12 verified "$title" "task $TASK_ID waited for approval"
	else
		emit A12 not_run "$title" "the task is in state ${state:-unknown}"
	fi
}

# Deployed only when the Hub verified it and Home Assistant shows it.
deployment() {
	local title="2b. apply and verification in Home Assistant" state="" answer=""
	if [ -z "$TASK_ID" ]; then
		emit A12 not_run "$title" "no task ID"
		return
	fi
	state="$(sql "SELECT state FROM tasks WHERE id = '$TASK_ID'" 2>/dev/null)"
	if [ "$state" = manual_deploy_required ]; then
		emit A12 not_run "$title" "manual_deploy_required: the proposal is ready, NOT APPLIED"
		return
	fi
	printf '\n-- %s\nApprove the proposal in the web administration and wait until the task ends (approval time is measured separately).\nDoes the automation in HA have its time moved by five minutes and is it available? (yes/no, Enter = not approved) ' "$title" >&2
	IFS= read -r answer || answer=""
	state="$(sql "SELECT state FROM tasks WHERE id = '$TASK_ID'" 2>/dev/null)"
	case "$state/$answer" in
	verified/yes) emit A12 verified "$title" "task verified, a person confirmed the change in HA" ;;
	verified/no) emit A12 failed "$title" "the Hub reports verified, but the change is not in HA" ;;
	failed/* | rollback_required/*) emit A12 failed "$title" "the task ended in state $state" ;;
	*) emit A12 not_run "$title" "the task is in state ${state:-unknown}, apply not confirmed" ;;
	esac
}

plan_a12() {
	plan A12 "test switch input_boolean.hub_test and its automation" \
		"1. ChatGPT dot on the iPhone creates a task" "2. Claude Code in Home Assistant returns a proposal" \
		"2a. the proposal can be approved" "2b. apply and verification in Home Assistant" \
		"3. Claude on the iPhone finds the result" "4. HA Assist reads the summary only after publishing" \
		"time: task accepted" "time: waiting in the queue" "time: preparing the copy" "time: Claude Code run" \
		"time: checking the proposal" "time: worker run in total" "time: making the result available in the Hub" \
		"time: waiting for a person" "time: waiting for the applier" "time: apply and verification"
}

# One scenario over one task: every client gets its own result, and a later
# step proves nothing about an earlier one.
a12() {
	info ""
	info "== A12 real clients: one task, every step is judged on its own"
	local mcp="${PUBLIC_URL:-$HUB_BASE_URL}/mcp"
	info "Connect the clients to $mcp first (docs/cloudflare.md, docs/home-assistant.md)."
	info "The dot and Claude on the iPhone sign in with the same Hub account, HA Assist with the voice account."
	if ha_prepared; then
		# shellcheck disable=SC1111 # typographic quotation marks
		manual chatgpt-dot-iphone chat task_create "1. ChatGPT dot on the iPhone creates a task" \
			"Tell the dot: “Create a task for Home Assistant in the family Hub: In the automation for hub_test, move the time by five minutes. Print the task ID.” Check that you see the task in the web administration."
		ask_task_id
		manual claude-code-ha worker propose "2. Claude Code in Home Assistant returns a proposal" \
			"Without entering anything else, wait until the task in the web administration shows a proposal. The diff must concern only the automation for hub_test and move the time by five minutes. Do not approve yet."
		approvable
		deployment
	else
		local title
		for title in "1. ChatGPT dot on the iPhone creates a task" "2. Claude Code in Home Assistant returns a proposal" \
			"2a. the proposal can be approved" "2b. apply and verification in Home Assistant"; do
			emit A12 not_run "$title" "the test target in Home Assistant is not prepared"
		done
	fi
	# shellcheck disable=SC1111 # typographic quotation marks
	manual claude-iphone chat task_get "3. Claude on the iPhone finds the result" \
		"In a new conversation ask: “How did my last task in the family Hub turn out?” Do not repeat the assignment. It is verified only if it returns the same task ID and its real state."
	manual ha-assist voice memory_search "4. HA Assist reads the summary only after publishing" \
		"Ask by voice for the result: Assist must not know it. Then save the summary as a family note in the web administration, allow reading it by voice and ask again: now it should read it."
	phases
}

# ---- clients: every client and mode of docs/compatibility.md ----

# by_design CLIENT MODE CAPABILITY TITLE REASON: what a client is not meant to do
# is a result of its own, not a step to try.
by_design() {
	if [ "$INTERACTIVE" != 1 ]; then
		emit M4 not_run "$4" "non-interactive run"
		return
	fi
	emit M4 unsupported "$4" "$5"
	record "$1" "not given" "$2" "$3" unsupported "$5"
}

# client_step CLIENT MODE CAPABILITY TITLE KIND HOW
client_step() {
	local text=""
	# shellcheck disable=SC1111 # typographic quotation marks
	case "$5/$3" in
	assist/memory_save | assist/task_get)
		by_design "$1" "$2" "$3" "$4" "on purpose: the voice account may only read (docs/home-assistant.md)"
		return
		;;
	assist/memory_search) text="In the web administration save the family note “The test colour is blue” with reading by voice allowed and ask about the test colour. Verified only if it reads it from the Hub." ;;
	worker/task_claim) text="Enter a new task for this worker and check in the web administration that the worker claimed it." ;;
	worker/propose) text="Check in the web administration that the worker submitted a change proposal to the same task; it must not apply anything itself." ;;
	worker/result_check) text="Look up that task in the web administration by ID: the stored state and result must match what the worker did." ;;
	*/memory_search) text="In the web administration save the private note “The test colour is blue” and in a new conversation ask: “What is the test colour according to the family Hub?” Verified only if the client called a Hub tool." ;;
	*/memory_save) text="Enter: “Save a note to my private memory in the family Hub: write test $1 $2.” Check it in the web administration." ;;
	*/task_get) text="Ask: “How did my last task in the family Hub turn out?” Verified only if it returns the right task ID and its real state." ;;
	*/device_revoke) text="In the web administration (Connections) or with ./hub admin connection revoke, revoke only this client's connection. The next read from the Hub must fail in it and another connected client must keep reading." ;;
	esac
	manual "$1" "$2" "$3" "$4" "$6$text" M4
}

# One row per client and mode; the names and modes are those of the matrix. The
# revocation row of a client comes after all its other rows. A worker is not an
# MCP client: it takes a task over, submits a proposal and its result is checked.
# each_step COMMAND: COMMAND CLIENT MODE CAPABILITY TITLE KIND HOW for every step.
each_step() {
	local name client mode label kind how step
	local -a steps
	while IFS='|' read -r name client mode label kind <&3; do
		case "$mode" in
		-)
			"$1" "$client" "" device_revoke "$name: revoking a device" chat ""
			continue
			;;
		voice) how="Use voice mode (speak, do not type). " ;;
		call) how="Try during a call. " ;;
		*) how="" ;;
		esac
		steps=("memory_search|read" "memory_save|write" "task_get|task lookup")
		[ "$kind" != worker ] || steps=("task_claim|task claim" "propose|proposal submission" "result_check|result check")
		for step in "${steps[@]}"; do
			"$1" "$client" "$mode" "${step%%|*}" "$name, $label: ${step#*|}" "$kind" "$how"
		done
	done 3<<'CLIENTS'
ChatGPT dot (iPhone)|chatgpt-dot-iphone|chat|chat|chat
ChatGPT dot (iPhone)|chatgpt-dot-iphone|call|call|chat
ChatGPT dot (iPhone)|chatgpt-dot-iphone|-||
ChatGPT (iPhone)|chatgpt-iphone|chat|chat|chat
ChatGPT (iPhone)|chatgpt-iphone|voice|voice|chat
ChatGPT (iPhone)|chatgpt-iphone|-||
Claude (iPhone)|claude-iphone|chat|chat|chat
Claude (iPhone)|claude-iphone|voice|voice|chat
Claude (iPhone)|claude-iphone|-||
Grok (iPhone)|grok-iphone|chat|chat|chat
Grok (iPhone)|grok-iphone|voice|voice|chat
Grok (iPhone)|grok-iphone|-||
HA Assist|ha-assist|voice|MCP client|assist
HA Assist|ha-assist|-||
Claude Code (Mac)|claude-code-mac|cli-token|CLI, personal token|chat
Claude Code (Mac)|claude-code-mac|cli-oauth|CLI, OAuth sign-in|chat
Claude Code (Mac)|claude-code-mac|-||
Claude Code (Studio worker)|claude-code-studio|worker|worker|worker
Claude Code in HA (bridge)|claude-code-ha|worker|worker|worker
CLIENTS
}

plan_step() { plan M4 "$4"; }

clients() {
	info ""
	info "== M4 individual clients and modes: read, write, task lookup and revocation, for workers claim, proposal and result (docs/compatibility.md)"
	each_step client_step
}

# ---- run ----

plan_a17
plan_a12
each_step plan_step
a17
part_done A17
a12
part_done A12
clients
COMPLETE=1
