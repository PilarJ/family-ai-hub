#!/usr/bin/env bash
# Tests of the ./hub helpers that need no Docker. Run: bash scripts/hub-test.sh
set -uo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
failed=0

check() { # name expected actual
	[ "$2" = "$3" ] && return 0
	printf 'FAIL %s: expected "%s", got "%s"\n' "$1" "$2" "$3" >&2
	failed=1
}

# No test reaches the real launchd or systemd, and none writes into the real
# home: stand-ins come first on PATH for every process started here.
mkdir -p "$work/hostbin"
cat >"$work/hostbin/launchctl" <<'STUB'
#!/bin/sh
echo "launchctl $*" >>"${HOST_CALLS:-/dev/null}"
case "$1" in load | list) [ -z "${AGENT_FAIL:-}" ] || exit 1 ;; esac
case "$*" in *"--user enable"*) [ -z "${AGENT_FAIL:-}" ] || exit 1 ;; esac
STUB
cp "$work/hostbin/launchctl" "$work/hostbin/systemctl"
sed -i.bak 's/echo "launchctl /echo "systemctl /' "$work/hostbin/systemctl" && rm "$work/hostbin/systemctl.bak"
chmod +x "$work/hostbin"/*
export PATH="$work/hostbin:$PATH" HOST_CALLS="$work/host-calls"
# The tests decide this themselves; the caller's setting would shift the wizard's answers.
unset HUB_NO_UPDATE_AGENT
# They expect the Czech messages (scripts/i18n-test.sh looks at the English ones).
export HUB_LANG=cs

# run HOME_DIR HUB_HOME_VALUE CODE: a fresh shell with common.sh loaded.
run() {
	HOME="$1" HUB_HOME="$2" "$BASH" -c ". '$ROOT/scripts/hub.d/common.sh'; $3" 2>&1
}

h="$work/home"
mkdir -p "$h/.family-ai-hub" "$work/elsewhere"
check "default home" "$h/.family-ai-hub default" "$(run "$h" "" 'echo "$HUB_HOME $HUB_HOME_FROM"')"
echo "$work/elsewhere" >"$h/.family-ai-hub/location"
check "pointer" "$work/elsewhere pointer" "$(run "$h" "" 'echo "$HUB_HOME $HUB_HOME_FROM"')"
check "environment wins" "/x env" "$(run "$h" /x 'echo "$HUB_HOME $HUB_HOME_FROM"')"
echo "$work/gone" >"$h/.family-ai-hub/location"
out="$(run "$h" "" 'echo reached')"
check "dangling pointer fails" 1 "$?"
case "$out" in *reached*) check "dangling pointer stops" stopped continued ;; esac

# A caller's variable called "value" must receive the hidden input.
check "hidden input reaches caller" "s3cret" \
	"$(printf 's3cret\n' | run "$h" /x 'f() { local value=""; read_hidden "" value; printf %s "$value"; }; f')"

stub='dc() { echo "all predefined address pools have been fully subnetted" >&2; return 1; }'
out="$(run "$h" /x "$stub; dc_up --wait")"
check "dc_up keeps failure" 1 "$?"
case "$out" in *default-address-pools*) ;; *) check "address pool advice" advice "$out" ;; esac
check "dc_up is quiet on success" "" "$(run "$h" /x 'dc() { echo noise; }; dc_up')"
# A container whose port was taken once is started by Docker without any port.
lost_port() { # HEALED CODE: the calls that recreate, and the exit status
	: >"$work/lost.log"
	rm -f "$work/lost.new"
	run "$h" /x "dc() { echo \"\$*\" >>'$work/lost.log'; case \"\$*\" in
		'ps -q --status running api') echo cid ;;
		'port api 8080') [ -e '$work/lost.new' ] && echo 127.0.0.1:8470 || { echo ':0'; } ;;
		*force-recreate*api) [ $1 = no ] || : >'$work/lost.new' ;; esac; }
		$2" >/dev/null
	echo "$? $(grep -c 'force-recreate.* api$' "$work/lost.log")"
}
check "dc_up: a container without its port is made again" "0 1" "$(lost_port yes 'dc_up --wait')"
check "dc_up: a port that cannot be had is a failure" "1 1" "$(lost_port no 'dc_up --wait')"
check "dc_up: a trial without ports stays without them" "0 0" "$(lost_port yes 'HUB_COMPOSE_OVERRIDE=x dc_up --wait api')"
check "dc_up: a database alone looks at no port" "0 0" "$(lost_port yes 'dc_up --wait postgres')"

# A backup may only replace the database of its own realm.
# The member prefix comes from the program, so both sides cannot drift apart.
prefix="$(sed -n 's/^.*[pP]refix *= *"\(files\/\)".*/\1/p' "$ROOT/internal/backup/backup.go")"
realm() { run "$h" /x ". '$ROOT/scripts/hub.d/data.sh'; ops_run() { echo '{\"name\": \"${prefix}secrets/$1\"}'; }; verify_backup '$work' $2 && echo accepted"; }
check "member prefix" files/ "$prefix"
check "family backup accepted" accepted "$(realm secret_key family)"
check "work backup accepted" accepted "$(realm work_secret_key work)"
for pair in "work_secret_key family" "secret_key work" "other family"; do
	# shellcheck disable=SC2086
	case "$(realm $pair)" in *accepted*) check "wrong realm $pair" refused accepted ;; *"nic se nezměnilo"*) ;; *) check "wrong realm $pair" message missing ;; esac
done


# Volumes of a stand-in Docker daemon, a file each holding its label. Like
# Docker, "volume create" of an existing name keeps the first label.
# DOCKER_BROKEN: the daemon answers nothing.
export VOLUMES="$work/volumes.sh"
cat >"$work/volumes.sh" <<'STUBS'
fake_volume() { # docker volume arguments
	local store="${DOCKER_STORE:-$FIXTURE/volumes}" name="${!#}"
	[ -z "${DOCKER_BROKEN:-}" ] || return 1
	mkdir -p "$store"
	case "$2" in
	create)
		# A volume may be created without a label.
		local label="${4-}"
		printf '%s\n' "${label#*=}" >"$store/.$$"
		ln "$store/.$$" "$store/$name" 2>/dev/null || true
		rm -f "$store/.$$"
		;;
	inspect) cat "$store/$name" 2>/dev/null ;;
	# -f: Docker succeeds for a volume that is not there.
	rm) if [ "$3" = -f ]; then command rm -f "$store/$name"; else command rm "$store/$name"; fi ;;
	# Compose labels what it creates; the reservation is not from Compose.
	ls) (cd "$store" && for v in "${name##*=}"_*; do [ ! -f "$v" ] || echo "$v"; done) ;;
	esac
}
STUBS

# ---- restore, rollback and update against a recorded fake Docker ----
# FAIL names the step that fails, HAVE is the schema compatibility floor of the
# "database", WORK=1 enables the company realm. Every command lands in $LOG.
cat >"$work/stubs.sh" <<'STUBS'
ROOT="$SRC"
for f in common install ops data release journal update mcp apps panel; do [ ! -f "$SRC/scripts/hub.d/$f.sh" ] || . "$SRC/scripts/hub.d/$f.sh"; done
ENV_NAME=t
ENV_DIR="$HUB_HOME/t"
log() { printf '%s\n' "$*" >>"$LOG"; }
# sync waits for unrelated disks and can hang for good; no operation may use it.
sync() { die "sync called"; }
# The pauses that wait for a container cost the tests nothing.
sleep() { case "$1" in 2 | 5) ;; *) command sleep "$@" ;; esac; }
# KILL makes the process die like on a power cut: no trap runs.
step() {
	log "$*"
	case "$*" in *"${FAIL:-nothing-fails}"*) return 1 ;; esac
}
sx() { SX_ROOT="$ENV_DIR/settings" /bin/sh -c "$SX_SCRIPT" sx "$@"; }
# The process dies after the command took effect.
die_here() { case "$*" in *"${KILL:-nothing-kills}"*) kill -9 $$ ;; esac; }
dc() {
	# "[verify.yaml]" marks a start without published ports.
	step "dc ${HUB_COMPOSE_OVERRIDE:+[${HUB_COMPOSE_OVERRIDE##*/}] }$*" || return 1
	# The stub remembers per database server whether "hub_prev" exists.
	local server=postgres
	case "$*" in *work-postgres*) server=work-postgres ;; esac
	case "$*" in
	*"hub_prev RENAME TO hub"*) rm -f "$FIXTURE/prev-$server" ;;
	*"RENAME TO hub_prev"* | *"CREATE DATABASE hub_prev"*) : >"$FIXTURE/prev-$server" ;;
	*"DROP DATABASE IF EXISTS hub_prev"*) rm -f "$FIXTURE/prev-$server" ;;
	*"datname='hub_prev'"*) [ ! -f "$FIXTURE/prev-$server" ] || echo 1 ;;
	esac
	die_here "dc ${HUB_COMPOSE_OVERRIDE:+[${HUB_COMPOSE_OVERRIDE##*/}] }$*"
	# Like Compose: a command naming a service its file lacks does nothing at all.
	# A release's services are in compose/services, without it it has all of them.
	case "$*" in
	"config --services") services; return ;;
	"rm --stop --force "*)
		local name
		for name in "${@:4}"; do
			grep -qx "$name" <<<"$(services)" || { echo "no such service: $name" >&2; return 1; }
		done
		for name in "${@:4}"; do forget " $name\$"; done
		;;
	esac
	case "$*" in *"work-migrate backup restore"*)
		local a out=""
		for a in "$@"; do case "$a" in *:/out) out="${a%:/out}" ;; esac; done
		mkdir -p "$out/secrets"
		echo from-backup >"$out/secrets/work_secret_key"
		echo from-backup >"$out/secrets/work_adapter_key"
		;;
	esac
	case "$*" in
	*"ps -a -q "*) echo cid ;;
	*"port api 8080"*) echo "${API_PORT-127.0.0.1:8470}" ;;
	*"ps -q"*postgres*) [ "${PG_DOWN:-}" = 1 ] && ! grep -q '^dc up.*postgres' "$LOG" || echo cid ;;
	*min_compatible*) echo "${HAVE:-1}" ;;
	*"role='work_reader'"*) echo ucetni ;;
	esac
}
services() {
	cat "$REL_DIR/compose/services" 2>/dev/null ||
		printf '%s\n' postgres migrate api public cloudflared scheduler worker applier ha-adapter ha-sim ops \
			work-postgres work-migrate work-token work-api work-adapter work-scheduler work-worker
}
# $FIXTURE/containers: "ID service" of every container of the project.
forget() {
	[ ! -f "$FIXTURE/containers" ] || { grep -v -- "$1" "$FIXTURE/containers" >"$FIXTURE/containers.new" || true; command mv "$FIXTURE/containers.new" "$FIXTURE/containers"; }
}
docker() {
	step "docker $*" || return 1
	case "$1" in
	ps) cat "$FIXTURE/containers" 2>/dev/null || true ;;
	rm) forget "^${!#} " ;;
	volume) fake_volume "$@" ;;
	# The state and restart count of a service, tried or published.
	inspect)
		if [ -n "${HUB_COMPOSE_OVERRIDE:-}" ]; then echo "${SCHED_TRIAL:-running 0}"; else echo "${SCHED_AFTER:-running 0}"; fi
		;;
	esac
}
. "$VOLUMES"
manifest() { # members of the backup, each holding "from-backup"
	local n sum
	sum="$(echo from-backup | sha_sum | cut -d' ' -f1)"
	for n in "$@"; do printf '{"name": "files/%s", "size": 12, "sha256": "%s"}\n' "$n" "$sum"; done
}
# FLUSH_FAIL: the disk refuses to confirm a file with exactly this content.
dd() {
	local f="" a
	for a in "$@"; do case "$a" in of=*) f="${a#of=}" ;; esac; done
	[ -z "${FLUSH_FAIL:-}" ] || [ "$(cat "$f" 2>/dev/null)" != "$FLUSH_FAIL" ]
}
# CP_FAIL: copying onto a matching target fails; CP_LOSE: it silently does nothing.
cp() {
	local to="${!#}"
	case "$to" in ${CP_FAIL:-/nothing}) return 1 ;; ${CP_LOSE:-/nothing}) return 0 ;; esac
	command cp "$@"
}
ops_run() {
	step "ops $*" || return 1
	# A restore writes the files of the backup into the directory mounted as /out.
	local a out=""
	for a in "$@"; do case "$a" in *:/out) out="${a%:/out}" ;; esac; done
	die_here "ops $*"
	case "$*" in *"backup restore"*)
		mkdir -p "$out/secrets" "$out/config"
		echo from-backup >"$out/secrets/secret_key"
		echo from-backup >"$out/secrets/adapter_key"
		echo from-backup >"$out/secrets/ha_token"
		echo from-backup >"$out/config/entities.json"
		echo from-backup >"$out/config/extra.json"
		# Where the key of the stored files lies in the backup: config, secrets or both.
		case "${BACKUP_KEY:-}" in
		config) echo from-config >"$out/config/files_key" ;;
		secrets) echo from-backup >"$out/secrets/files_key" ;;
		both)
			echo from-backup >"$out/secrets/files_key"
			echo from-config >"$out/config/files_key"
			;;
		esac
		if [ -n "${BACKUP_SETTINGS:-}" ]; then
			rm "$out/secrets/ha_token"
			mkdir -p "$out/settings/ha" "$out/settings/shared"
			printf '%s' '{"url":"http://ha.lan:8123","token":"t"}' >"$out/settings/ha/ha.json"
			printf '%s' '{"public_url":"https://hub.example.cz","enabled":true}' >"$out/settings/shared/tunnel.json"
		fi
		;;
	esac
	case "$*" in
	*"backup verify"*)
		case "$*" in
		*restore-work*) manifest secrets/work_secret_key secrets/work_adapter_key ;;
		*)
			if [ -z "${BACKUP_SETTINGS:-}" ]; then
				manifest secrets/secret_key secrets/adapter_key secrets/ha_token config/entities.json config/extra.json
			else
				manifest secrets/secret_key secrets/adapter_key config/entities.json config/extra.json
				printf '{"name": "files/settings/ha/ha.json", "size": 1, "sha256": "%s"}\n' "$(printf '%s' '{"url":"http://ha.lan:8123","token":"t"}' | sha_sum | cut -d' ' -f1)"
				printf '{"name": "files/settings/shared/tunnel.json", "size": 1, "sha256": "%s"}\n' "$(printf '%s' '{"public_url":"https://hub.example.cz","enabled":true}' | sha_sum | cut -d' ' -f1)"
			fi
			;;
		esac
		case "${BACKUP_KEY:-}" in config | both) printf '{"name": "files/config/files_key", "size": 1, "sha256": "%s"}\n' "$(echo from-config | sha_sum | cut -d' ' -f1)" ;; esac
		case "${BACKUP_KEY:-}" in secrets | both) printf '{"name": "files/secrets/files_key", "size": 1, "sha256": "%s"}\n' "$(echo from-backup | sha_sum | cut -d' ' -f1)" ;; esac
		;;
	esac
}
run_backup() {
	step "backup $1" >&2 || return 1
	printf '%s/backups/%s.age' "$ENV_DIR" "$1"
}
confirm_typed() { step "confirm $1" || exit 1; }
ensure_image() { :; }
chown_runtime() { :; }
docker_arch() { echo arm64; }
find_release() { echo bundle; }
unpack_release() { echo "$FIXTURE/root"; }
copy_release() { :; }
STUBS

# fixture NAME: an installed environment "t" on 1.1.0 with previous 1.0.0.
fixture() {
	local d="$work/$1" v e="$work/$1/hub/t"
	mkdir -p "$e/secrets" "$e/config" "$e/ca" "$e/tmp" "$d/root/images"
	for v in 1.0.0 1.1.0 1.2.0; do
		mkdir -p "$e/releases/$v/compose"
		: >"$e/releases/$v/compose/compose.yaml"
		echo 2 >"$e/releases/$v/SCHEMA"
	done
	echo 1.1.0 >"$e/current"
	echo 1.0.0 >"$e/previous"
	echo here >"$e/secrets/secret_key"
	echo here >"$e/secrets/adapter_key"
	echo here >"$e/config/entities.json"
	echo here >"$e/secrets/work_secret_key"
	echo here >"$e/secrets/work_adapter_key"
	echo 1.2.0 >"$d/root/VERSION"
	: >"$d/root/images/familyhub-arm64.tar.gz"
	printf '%s\n' "$e/backups/preupdate.age" >"$e/releases/1.1.0/preupdate-backup"
	printf '%s\n' "$e/backups/work-preupdate.age" >"$e/releases/1.1.0/preupdate-backup-work"
	mkdir -p "$e/backups"
	: >"$e/backups/preupdate.age"
	: >"$e/backups/work-preupdate.age"
	: >"$d/key.txt"
	: >"$d/backup.age"
	printf "HUB_RECOVERY_KEY_PATH='%s'\nHUB_PROFILES='%s'\n" "$d/key.txt" "${WORK:+work}" >"$e/env"
	: >"$d/log"
}

# scenario NAME CODE: runs CODE like ./hub would; sets $E, $log and $status.
scenario() {
	local d="$work/$1"
	fixture "$1"
	E="$d/hub/t"
	HOME="$d" HUB_HOME="$d/hub" SRC="$ROOT" FIXTURE="$d" LOG="$d/log" "$BASH" -c \
		". '$work/stubs.sh'; set -euo pipefail; load_env; $2" >"$d/out" 2>&1
	status=$?
	log="$d/log"
}
# scenario_again NAME CODE: once more over the installation scenario NAME left.
scenario_again() {
	local d="$work/$1"
	E="$d/hub/t"
	HOME="$d" HUB_HOME="$d/hub" SRC="$ROOT" FIXTURE="$d" LOG="$d/log" "$BASH" -c \
		". '$work/stubs.sh'; set -euo pipefail; load_env; $2" >>"$d/out" 2>&1
	status=$?
	log="$d/log"
}
# line PATTERN: number of the first matching log line, empty if none.
line() { grep -n -- "$1" "$log" | head -n 1 | cut -d: -f1; }
has() { check "$1" yes "$([ -n "$(line "$2")" ] && echo yes || echo no)"; }
hasnt() { check "$1" no "$([ -n "$(line "$2")" ] && echo yes || echo no)"; }
before() {
	local a b
	a="$(line "$2")"
	b="$(line "$3")"
	check "$1" yes "$([ -n "$a" ] && [ -n "$b" ] && [ "$a" -lt "$b" ] && echo yes || echo no)"
}
current_is() { check "$1" "$2" "$(cat "$E/current")"; }
replace="cmd_restore --replace '$work'/\$N/backup.age --key '$work'/\$N/key.txt"
# shellcheck disable=SC2034 # N is expanded by the eval
restore() { N="$1" && eval "scenario $1 \"$replace ${2:-}\""; }

HAVE=9 FAIL="backup verify" scenario rb-key 'cmd_rollback --confirm-restore'
check "bad key: rollback fails" 1 "$status"
current_is "bad key: current unchanged" 1.1.0
hasnt "bad key: nothing stopped" ' stop'
hasnt "bad key: no volume removed" 'volume rm'
hasnt "bad key: no database renamed" 'RENAME'

HAVE=9 FAIL="backup restore" scenario rb-fail 'cmd_rollback --confirm-restore'
check "failed restore: rollback fails" 1 "$status"
current_is "failed restore: current unchanged" 1.1.0
check "failed restore: previous kept" 1.0.0 "$(cat "$E/previous")"
hasnt "failed restore: database untouched" 'RENAME'
before "failed restore: services come back" 'backup restore' 'dc up.*--wait-timeout'

HAVE=9 scenario rb-ok 'cmd_rollback --confirm-restore'
check "rollback succeeds" 0 "$status"
current_is "rollback: current" 1.0.0
before "rollback: writers stop before safety backup" 'stop.*api' 'backup pre-rollback'
before "rollback: restore before switch" 'backup restore' 'RENAME'

FAIL="backup restore" restore rp-fail
check "failed replace fails" 1 "$status"
hasnt "failed replace: no volume removed" 'volume rm'
hasnt "failed replace: database untouched" 'RENAME'
before "failed replace: services come back" 'backup restore' 'dc up.*--wait-timeout'

restore rp-ok
check "replace succeeds" 0 "$status"
hasnt "replace: no volume removed" 'volume rm'
before "replace: safety backup before restore" 'backup pre-restore' 'backup restore'
before "replace: revocations carried before switch" 'exec.*carry\|exec -T postgres sh' 'RENAME'

PG_DOWN=1 restore rp-down
before "stopped hub: postgres started for the safety backup" 'dc up.*postgres' 'backup pre-restore'

FAIL="backup pre-restore" restore rp-nobackup
has "no safety backup: extra confirmation" 'confirm bez zálohy t'

WORK=1 restore rp-work --work
before "work replace: safety backup first" 'backup work-pre-restore' 'backup restore'
hasnt "work replace: no volume removed" 'volume rm'

WORK=1 HAVE=9 scenario rb-work 'cmd_rollback --confirm-restore'
check "rollback with work succeeds" 0 "$status"
has "rollback: work database switched" 'work-postgres.*RENAME'
has "rollback: family database switched" ' postgres psql .*RENAME'
has "rollback: work safety backup" 'backup work-pre-rollback'

WORK=1 scenario up-work 'cmd_update 1.2.0'
check "update succeeds" 0 "$status"
before "update: api stopped before backup" 'stop.*api' 'backup preupdate'
has "update: work backed up" 'backup work-preupdate'

FAIL="backup preupdate" scenario up-nobackup 'cmd_update 1.2.0'
check "update without backup fails" 1 "$status"
current_is "update without backup: current unchanged" 1.1.0
before "update without backup: api started again" 'backup preupdate' 'dc up'

# Files of the same installation stay, only missing ones come from the backup.
restore_files() { # SAME_INSTALLATION
	local e="$work/files$1"
	mkdir -p "$e/staged/secrets" "$e/staged/config" "$e/tmp" "$e/secrets" "$e/config"
	for f in secrets/ha_token config/entities.json config/extra.json; do echo old >"$e/staged/$f"; done
	echo new >"$e/secrets/ha_token"
	echo new >"$e/config/entities.json"
	run "$h" /x ". '$ROOT/scripts/hub.d/data.sh'; write_secret() { echo \"\$2\" >\"\$ENV_DIR/secrets/\$1\"; }; ENV_DIR='$e'; SAME_INSTALLATION=$1; s=\$(staging_of family); mkdir \"\$s\"; mv '$e/staged' \"\$s/out\"; apply_restored_files family"
	cat "$e/secrets/ha_token" "$e/config/entities.json" "$e/config/extra.json" | tr '\n' ' '
}
check "same installation keeps its files" "new new old " "$(restore_files 1)"
check "other installation takes the backup's files" "old old old " "$(restore_files 0)"

# A reused staging path can look empty to a container on macOS.
staging_path() { run "$h" /x ". '$ROOT/scripts/hub.d/data.sh'; ENV_DIR=/e; staging_of family"; }
first="$(staging_path)"
check "every restore stages in its own directory" different "$([ -n "$first" ] && [ "$first" != "$(staging_path)" ] && echo different)"

# again CODE: the next ./hub command on the environment of the last scenario.
again() {
	local d="${E%/hub/t}"
	: >"$d/log"
	HOME="$d" HUB_HOME="$d/hub" SRC="$ROOT" FIXTURE="$d" LOG="$d/log" "$BASH" -c \
		". '$work/stubs.sh'; set -euo pipefail; load_env; $1" >"$d/out" 2>&1
	status=$?
}
exists() { [ -e "$1" ] && echo yes || echo no; }
# untouched NAME: the files are exactly those from before the operation.
untouched() {
	check "$1: secret kept" here "$(cat "$E/secrets/secret_key")"
	check "$1: config kept" here "$(cat "$E/config/entities.json")"
	check "$1: added file removed" no "$(exists "$E/config/extra.json")"
	check "$1: added secret removed" no "$(exists "$E/secrets/ha_token")"
	current_is "$1: current" 1.1.0
	check "$1: previous" 1.0.0 "$(cat "$E/previous")"
}

# N8: any failure or interruption returns exactly the previous state.
FAIL="[verify.yaml] up" restore n8-verify
check "failed verification fails the restore" 1 "$status"
untouched "failed verification"
has "failed verification: database switched back" 'hub_prev RENAME TO hub'
check "failed verification: journal gone" no "$(exists "$E/journal")"

KILL="[verify.yaml] up" restore n8-crash
check "crash leaves the journal" yes "$(exists "$E/journal")"
again recover_pending
check "next command recovers" 0 "$status"
untouched "after crash"
has "after crash: database switched back" 'hub_prev RENAME TO hub'
check "after crash: journal gone" no "$(exists "$E/journal")"

KILL="RENAME TO hub_prev" restore n8-midswap
again recover_pending
untouched "crash at the switch"
has "crash at the switch: database switched back" 'hub_prev RENAME TO hub'

KILL="backup restore" restore n8-early
again recover_pending
untouched "crash while preparing"
hasnt "crash while preparing: no database renamed" 'RENAME'
has "crash while preparing: services come back" 'dc up'

KILL="--remove-orphans" restore n8-committed
again recover_pending
check "committed restore stays after a crash" from-backup "$(cat "$E/secrets/secret_key")"
hasnt "committed restore: database not switched back" 'hub_prev RENAME TO hub'

restore n8-busy 
mkdir -p "$E/journal"
"$BASH" -c 'sleep 20; :' hub-other-operation &
busy=$!
echo "$busy" >"$E/journal/pid"
again recover_pending
check "a running operation is not touched" 1 "$status"
check "a running operation keeps its journal" yes "$(exists "$E/journal")"
kill "$busy" 2>/dev/null
wait "$busy" 2>/dev/null

# Kolo 2, N8: no failed or lost copy may reach the switch.
CP_FAIL='*/journal/new/config/entities.json*' restore k2-cpfail
check "failed copy of a file fails the restore" 1 "$status"
hasnt "failed copy: database untouched" 'RENAME'
untouched "failed copy"
CP_LOSE='*/journal/new/config/entities.json*' restore k2-cplost
check "lost copy fails the restore" 1 "$status"
hasnt "lost copy: database untouched" 'RENAME'
CP_FAIL='*/journal/new/secrets/work_secret_key*' WORK=1 restore k2-cpwork --work
check "failed company key copy fails the restore" 1 "$status"
hasnt "failed company copy: database untouched" 'RENAME'

# S28: a restore is confirmed only when the key it leaves in place opens the
# stored files; a release from before the files is not asked.
uses_files='echo HUB_FILES_KEY_FILE >"$REL_DIR/compose/compose.yaml"; echo here >"$ENV_DIR/secrets/files_key"'
scenario s28-ok "$uses_files; cmd_restore --replace '$work/s28-ok/backup.age' --key '$work/s28-ok/key.txt'"
check "files: restore succeeds" 0 "$status"
has "files: asked of the restored database, with the key to be" 'ops -v .*restore-key.*:/key:ro -- files check --key-file /key/files_key --database-url .*/hub_restore'
before "files: asked before the databases change places" 'files check' 'RENAME'
FAIL="files check" scenario s28-bad "$uses_files; cmd_restore --replace '$work/s28-bad/backup.age' --key '$work/s28-bad/key.txt'"
check "files that do not open: restore fails" 1 "$status"
hasnt "files that do not open: database untouched" 'RENAME'
hasnt "files that do not open: nothing published" 'remove-orphans'
check "files that do not open: told what to do" yes "$(grep -q 'secrets/files_key' "$E/../../out" && echo yes || echo no)"
untouched "files that do not open"
restore s28-before
hasnt "a release without files is not asked" 'files check'
WORK=1 scenario s28-work "$uses_files; cmd_restore --replace '$work/s28-work/backup.age' --key '$work/s28-work/key.txt' --work"
hasnt "the company part has no files" 'files check'
# The same for a trial, which also sends nothing (S27).
FAIL="files check" scenario s28-trial "$uses_files; cmd_restore --check '$work/s28-trial/backup.age' --key '$work/s28-trial/key.txt'"
check "files that do not open: the trial fails" 1 "$status"
hasnt "files that do not open: the trial starts no interface" 'dc up.* api$'
scenario s27-trial "check_family() { env_get HUB_SENDERS >\"\$FIXTURE/senders\"; }; cmd_restore --check '$work/s27-trial/backup.age' --key '$work/s27-trial/key.txt'"
check "a trial holds senders back" false "$(cat "$work/s27-trial/senders" 2>/dev/null)"

# S20: after a restore by ./hub 1.2.0 the key of the backup lies in config/.
adopt='. "$SRC/scripts/hub.d/common.sh"; chown_runtime() { :; }; ENV_DIR="$FIXTURE/a"; mkdir -p "$ENV_DIR/secrets" "$ENV_DIR/config"; echo theirs >"$ENV_DIR/config/files_key"'
scenario s20-adopt "$adopt; adopt_files_key; cat \"\$ENV_DIR/secrets/files_key\" >\"\$FIXTURE/got\""
check "the key left in config/ is taken" theirs "$(cat "$work/s20-adopt/got" 2>/dev/null)"
scenario s20-keep "$adopt; echo mine >\"\$ENV_DIR/secrets/files_key\"; adopt_files_key; cat \"\$ENV_DIR/secrets/files_key\" >\"\$FIXTURE/got\""
check "an existing key is never replaced" mine "$(cat "$work/s20-keep/got" 2>/dev/null)"

# carry.sh must not take a failed query for "there are no project grants".
mkdir -p "$work/fakepsql"
cat >"$work/fakepsql/psql" <<'PSQL'
#!/bin/sh
case "$*" in *to_regclass*) exit 2 ;; esac
exit 0
PSQL
chmod +x "$work/fakepsql/psql"
PATH="$work/fakepsql:$PATH" /bin/sh "$ROOT/scripts/hub.d/carry.sh" hub hub_restore >/dev/null 2>&1
check "failed grants query stops the carry over" 3 "$?"

# N25: the own TLS certificate and key are part of backup and restore.
pack() { # runs backup.sh over a fake /envsrc and prints what it includes
	local d="$work/pack" f
	rm -rf "$d"
	mkdir -p "$d/envsrc/secrets" "$d/envsrc/config" "$d/envsrc/ca" "$d/envsrc/tls" "$d/backups" "$d/bin"
	for f in env VERSION secrets/secret_key secrets/files_key config/entities.json tls/tls.crt tls/tls.key; do echo x >"$d/envsrc/$f"; done
	[ -z "${PACK_LEFTOVER:-}" ] || echo old >"$d/envsrc/config/files_key"
	printf '#!/bin/sh\nprintf "%%s\\n" "$@" >%s/args\n' "$d" >"$d/bin/hubd"
	chmod +x "$d/bin/hubd"
	sed -e "s#/envsrc#$d/envsrc#g" -e "s#^DIR=/backups#DIR=$d/backups#" "$ROOT/compose/backup.sh" >"$d/backup.sh"
	[ -z "${1:-}" ] || chmod 000 "$d/envsrc/$1"
	PATH="$d/bin:$PATH" HUB_BACKUP_RECIPIENT=age1x /bin/sh "$d/backup.sh" once hub >/dev/null 2>&1
	local rc=$?
	[ -z "${1:-}" ] || chmod 700 "$d/envsrc/$1"
	return "$rc"
}
pack
check "backup holds the certificate and key" 2 "$(grep -c '^tls/tls\.[a-z]*=' "$work/pack/args")"
# S20: the key of the stored files is where ./hub 1.2.0 restores it, once.
check "backup holds the files key for ./hub 1.2.0" 1 "$(grep -c '^config/files_key=.*/secrets/files_key$' "$work/pack/args")"
PACK_LEFTOVER=1 pack
check "a key left in config/ is not listed twice" 1 "$(grep -c '^config/files_key=' "$work/pack/args")"
[ "$(id -u)" -eq 0 ] || { pack config; check "unreadable directory fails the backup" 1 "$?"; }
check "backup services see the tls directory" 2 "$(grep -c 'HUB_ENV_DIR}/tls:/envsrc/tls:ro' "$ROOT/compose/compose.yaml")"

tls_restore() { # SAME_INSTALLATION current-files... : prints tls.crt tls.key ca.crt afterwards
	local d="$work/tlsr" same="$1" f
	shift
	rm -rf "$d"
	mkdir -p "$d/staged/tls" "$d/staged/ca" "$d/env/tmp" "$d/env/secrets" "$d/env/config" "$d/env/tls" "$d/env/ca"
	printf "HUB_TLS_CERT_FILE='/etc/familyhub-tls/tls.crt'\nHUB_TLS_KEY_FILE='/etc/familyhub-tls/tls.key'\n" >"$d/env/env"
	for f in tls/tls.crt tls/tls.key ca/ca.crt ca/ca.key; do echo backup >"$d/staged/$f"; done
	[ -z "${OLD_BACKUP:-}" ] || rm -rf "$d/staged/tls"
	for f in "$@"; do echo own >"$d/env/$f"; done
	mkdir -p "$d/s"
	mv "$d/staged" "$d/s/out"
	run "$h" /x ". '$ROOT/scripts/hub.d/data.sh'; ENV_DIR='$d/env'; SAME_INSTALLATION=$same; apply_restored_files family '$d/s' || echo FAILED" >/dev/null
	for f in tls/tls.crt tls/tls.key ca/ca.crt; do cat "$d/env/$f" 2>/dev/null || echo none; done | tr '\n' ' '
}
check "new installation gets certificate, key and CA" "backup backup backup " "$(tls_restore 0 tls/tls.crt tls/tls.key ca/ca.crt ca/ca.key)"
check "same installation keeps its certificate" "own own own " "$(tls_restore 1 tls/tls.crt tls/tls.key ca/ca.crt ca/ca.key)"
check "a missing half takes the pair from the backup" "backup backup own " "$(tls_restore 1 tls/tls.crt ca/ca.crt ca/ca.key)"
check "older backup without tls restores" "own own backup " "$(OLD_BACKUP=1 tls_restore 0 tls/tls.crt tls/tls.key)"

# N26: a company backup is unpacked with the room the company scheduler has.
WORK=1 restore k2-workroom --work
check "company restore succeeds" 0 "$status"
has "company restore: larger scratch space" '\[work-restore.yaml\] run .*work-migrate backup restore'
hasnt "company restore: migration keeps its limits" '\[work-restore.yaml\] run .*HUB_OWNER_DATABASE_URL'

# N27: not knowing is not the same as incompatible.
for args in "" "--confirm-restore"; do
	FAIL="min_compatible" scenario "k2-compat$args" "cmd_rollback $args"
	check "unknown compatibility fails $args" 1 "$status"
	hasnt "unknown compatibility $args: nothing stopped" ' rm --stop'
	hasnt "unknown compatibility $args: no database renamed" 'RENAME'
	check "unknown compatibility $args: no restore offered" 0 "$(grep -c 'confirm-restore\|VŠE' "$work/k2-compat$args/out")"
done
WORK=1 HAVE=1 FAIL="work-postgres psql -v ON_ERROR_STOP=1 -U hub" scenario k2-compatwork 'cmd_rollback --confirm-restore'
check "unknown company compatibility fails" 1 "$status"
hasnt "unknown company compatibility: nothing stopped" ' rm --stop'

# N32: a journal record the disk did not confirm stops the operation.
FLUSH_FAIL=switch restore k2-syncswitch
check "unconfirmed switch record fails" 1 "$status"
hasnt "unconfirmed switch record: database untouched" 'RENAME'
untouched "unconfirmed switch record"
FLUSH_FAIL=commit restore k2-synccommit
check "unconfirmed commit record fails" 1 "$status"
has "unconfirmed commit record: database switched back" 'hub_prev RENAME TO hub'
untouched "unconfirmed commit record"
hasnt "unconfirmed commit record: nothing published" 'remove-orphans'

# An incomplete journal is never guessed at.
damaged() { # name, code that damages the journal left by an interrupted restore
	KILL="[verify.yaml] up" restore "$1"
	eval "$2"
	again recover_pending
	check "$1: refused" 1 "$status"
	check "$1: journal kept" yes "$(exists "$E/journal")"
	hasnt "$1: nothing dropped" 'DROP DATABASE'
}
damaged k2-nophase 'rm "$E/journal/phase"'
damaged k2-emptyphase ': >"$E/journal/phase"'
damaged k2-nopointer 'rm "$E/journal/old_current"'
damaged k2-norealms 'rm "$E/journal/realms"'

# N9: nothing can be written until the whole operation is confirmed.
restore n9-ok
check "restore succeeds" 0 "$status"
before "restore: verified without ports before publishing" '\[verify.yaml\] up' '--remove-orphans'
before "restore: published only after verification" '\[verify.yaml\] up.* api' '^dc up.*180 api$'
check "restored files stay" from-backup "$(cat "$E/secrets/secret_key")"
FAIL="--remove-orphans" restore n9-optional
check "optional service failure is not an error" 0 "$status"
hasnt "optional service failure keeps the new database" 'hub_prev RENAME TO hub'
check "optional service failure keeps the new files" from-backup "$(cat "$E/secrets/secret_key")"

FAIL="[verify.yaml] up" scenario n9-update 'cmd_update 1.2.0'
check "failed update fails" 1 "$status"
current_is "failed update: current" 1.1.0
check "failed update: previous" 1.0.0 "$(cat "$E/previous")"
has "failed update: database copy taken" 'CREATE DATABASE hub_prev TEMPLATE hub'
has "failed update: copy switched back" 'hub_prev RENAME TO hub'

KILL="[verify.yaml] up" scenario n9-update-crash 'cmd_update 1.2.0'
current_is "crashed update: current not switched early" 1.1.0
again recover_pending
current_is "crashed update: current" 1.1.0
has "crashed update: copy switched back" 'hub_prev RENAME TO hub'

# N10: the version to return to is kept, and nothing is built under its number.
scenario n10-update 'cmd_update 1.2.0'
check "update keeps the old image" yes "$(exists "$E/releases/1.1.0/image.tar.gz")"
current_is "update: current" 1.2.0
check "update: previous" 1.1.0 "$(cat "$E/previous")"

FAIL="[verify.yaml] up" scenario n10-rollback 'cmd_rollback'
check "failed compatible rollback fails" 1 "$status"
current_is "failed compatible rollback: current" 1.1.0
check "failed compatible rollback: previous" 1.0.0 "$(cat "$E/previous")"

src="$work/srcroot"
mkdir -p "$src"
: >"$src/go.mod"
echo 2.0.0 >"$src/VERSION"
out="$(run "$h" /x ". '$ROOT/scripts/hub.d/install.sh'; ROOT='$src'; ENV_DIR='$work/noarchive'; docker_arch() { echo arm64; }
	docker() { case \"\$*\" in *inspect*) return 1 ;; build*) echo BUILT ;; *build*) echo BUILT >'$work/built' ;; esac; }
	ensure_image 1.0.0")"
check "missing old image fails" 1 "$?"
check "old version is never built from current sources" no "$(exists "$work/built")"

# N11: a lost node token is replaced under a new node name.
node() { # token-file-content, nodes-in-database
	rm -rf "$work/node"
	mkdir -p "$work/node/secrets"
	printf '%s' "$1" >"$work/node/secrets/tok"
	run "$h" /x ". '$ROOT/scripts/hub.d/install.sh'; ENV_DIR='$work/node'
	sql() { case \"\$1\" in *token_hash*) ;; *'name FROM nodes'*'revoked_at IS NULL'*) echo sim ;; *'name FROM nodes'*) echo sim ;; esac; }
	hubd_run() { echo \"CALL \$*\" >>'$work/node/calls'; case \"\$*\" in *create*) echo '{\"token\": \"new-token\"}' ;; esac; }
	dc_all() { :; }
	ensure_node sim simulator tok home"
}
node "" 
check "lost token: install goes on" 0 "$?"
check "lost token: old node revoked" yes "$(grep -q 'node revoke --name sim$' "$work/node/calls" && echo yes || echo no)"
check "lost token: new node name" yes "$(grep -q 'node create --name sim-2 ' "$work/node/calls" && echo yes || echo no)"
check "lost token: stored" new-token "$(cat "$work/node/secrets/tok")"

# N12: the schedule reaches both schedulers.
WORK=1 scenario n12 'cmd_backup_schedule --hours 1'
has "schedule: family scheduler" 'dc up -d scheduler'
has "schedule: company scheduler" 'dc up -d work-scheduler'

# N13: a company backup is checked with the company services.
wcheck="ops_run() { step \"ops \$*\" || return 1; case \"\$*\" in *'backup verify'*) echo '\"files/secrets/work_secret_key\"' ;; esac; }
	free_port() { echo 1; }; ensure_secrets() { :; }; curl() { log \"curl \$*\"; }; sql() { echo counts; }
	dc_more() { :; }"
WORK=1 scenario n13 "$wcheck; hubd_run() { log \"hubd_run \$*\"; echo hub_token; }; cmd_restore --check '$work/n13/backup.age' --key '$work/n13/key.txt'"
has "work check: company database" 'up.*work-postgres'
has "work check: company api" 'up.*work-api'
has "work check: accounting query" 'curl.*work-invoices/summary'
hasnt "work check: family api not used" 'up.*--wait-timeout 120 api'

# N15: a changed entity list changes what Compose sees.
sha() { run "$h" /x ". '$ROOT/scripts/hub.d/common.sh'; ENV_NAME=t; ENV_DIR='$work/sha'; REL_DIR=/r; docker() { echo \"\${HUB_ENTITIES_SHA:-}\"; }; dc ps"; }
mkdir -p "$work/sha/config"
echo one >"$work/sha/config/entities.json"
first="$(sha)"
echo two >"$work/sha/config/entities.json"
check "entity change is visible to Compose" different "$([ -n "$first" ] && [ "$first" != "$(sha)" ] && echo different)"

# N17: the public listener is checked before the tunnel starts.
public() { # base url the listener announces
	run "$h" /x ". '$ROOT/scripts/hub.d/ops.sh'
	public_request() { case \"\$2\" in
		*protected-resource*) printf 'HTTP/1.1 200 OK\r\n\r\n{\"resource\":\"$1/mcp\",\"authorization_servers\":[\"$1\"]}' ;;
		*authorization-server*) printf 'HTTP/1.1 200 OK\r\n\r\n{\"issuer\":\"$1\"}' ;;
		/mcp) printf 'HTTP/1.1 401 Unauthorized\r\nWWW-Authenticate: Bearer resource_metadata=\"$1/.well-known/oauth-protected-resource/mcp\"\r\n\r\n' ;;
		*) printf 'HTTP/1.1 404 Not Found\r\n\r\n' ;;
	esac; }
	check_public https://ai.example.cz && echo passed"
}
check "public listener accepted" passed "$(public https://ai.example.cz)"
case "$(public https://other.example.cz)" in *passed*) check "foreign address refused" refused passed ;; esac

tunnel="require_running() { :; }; local_ready() { :; }; sql() { echo 1; }; pull_image() { :; }
	check_public() { log check_public; return 1; }; read_tunnel_token() { log asked-for-token; }; sleep() { :; }"
scenario n17 "$tunnel; env_set HUB_DEMO false; echo https://ai.example.cz | cmd_tunnel enable"
check "failed public check fails" 1 "$status"
hasnt "failed public check: tunnel not started" 'up.*cloudflared'
hasnt "failed public check: no token asked" 'asked-for-token'
check "failed public check: address restored" "" "$(sed -n "s/^HUB_PUBLIC_URL='\(.*\)'/\1/p" "$E/env")"
check "failed public check: profile restored" "" "$(sed -n "s/^HUB_PROFILES='\(.*\)'/\1/p" "$E/env")"

# ---- N28: a first installation interrupted anywhere finishes on the next run ----
# Every file replaced and every Docker call is one "tick"; KILL_AT ends the
# installer right after that tick, like a power cut. A file being copied is left
# half written.
cat >"$work/inst.sh" <<'STUBS'
ROOT="$SRC"
for f in common install ops journal update mcp apps; do . "$SRC/scripts/hub.d/$f.sh"; done
ROOT="$FIXTURE/bundle"
ENV_NAME="$KIND"
E="$HUB_HOME/$KIND"
due() { # counts a tick, true when it is the fatal one
	local n
	n=$(($(cat "$FIXTURE/ticks") + 1))
	echo "$n" >"$FIXTURE/ticks"
	[ "$n" = "${KILL_AT:-0}" ]
}
tick() { ! due || kill -9 $$; }
mv() { command mv "$@" && tick; }
sx() {
	SX_ROOT="$ENV_DIR/settings" /bin/sh -c "$SX_SCRIPT" sx "$@" || return $?
	case "$1" in put | rm) tick ;; esac
}
cp() {
	case "${!#}" in ${CP_FAIL:-/nothing}) return 1 ;; esac
	command cp "$@" || return 1
	due || return 0
	local last
	for last in "$@"; do :; done
	[ ! -f "$last" ] || : >"$last"
	kill -9 $$
}
preflight() { mkdir -p "$HUB_HOME"; }
chown_runtime() { :; }
port_busy() { return 1; }
ensure_image() { tick; }
# KILL_DC: the process dies on the first Compose command that contains it.
dc() {
	echo "$*" >>"$FIXTURE/dc.log"
	case "$*" in *"${KILL_DC:-nothing-kills}"*) kill -9 $$ ;; esac
	tick
}
. "$VOLUMES"
docker() {
	case "$1" in volume) fake_volume "$@" || return 1 ;; esac
	[ "$1 ${2:-}" != "volume create" ] || tick
}
sql() {
	case "$1" in
	*token_hash*) grep -q " $(printf '%s' "$1" | sed -n "s/.*decode('\([0-9a-f]*\)'.*/\1/p") on\$" "$FIXTURE/nodes" && echo 1 ;;
	*"FROM nodes"*)
		local family only=""
		family="$(printf '%s' "$1" | sed -n "s/.*name='\([a-z]*\)'.*/\1/p")"
		case "$1" in *"revoked_at IS NULL"*) only=" on" ;; esac
		grep -E "^$family(-[0-9]+)? .*$only\$" "$FIXTURE/nodes" | cut -d' ' -f1
		;;
	*"is_owner"*) [ ! -f "$FIXTURE/owner" ] || echo 1 ;;
	esac
	return 0
}
hubd_run() {
	local name token
	name="$(printf '%s' "$*" | sed -n 's/.*--name \([a-z0-9-]*\).*/\1/p')"
	case "$*" in
	*"node create"*)
		! grep -q "^$name " "$FIXTURE/nodes" || return 1
		token="token-$name-$RANDOM$RANDOM"
		echo "$name $(printf '%s' "$token" | sha_sum | cut -d' ' -f1) on" >>"$FIXTURE/nodes"
		echo "{\"token\": \"$token\"}"
		;;
	*"node revoke"*) sed "s/^\($name .*\) on\$/\1 off/" "$FIXTURE/nodes" >"$FIXTURE/nodes.new" && command mv "$FIXTURE/nodes.new" "$FIXTURE/nodes" ;;
	*"principal create"*)
		[ ! -f "$FIXTURE/owner" ] || return 1
		: >"$FIXTURE/owner"
		;;
	esac
	tick
}
ops_run() {
	local a dir="" ca="" pair="" cert="" key="" hosts="" prev="" state=""
	for a in "$@"; do
		case "$a" in *:/keyout) dir="${a%:/keyout}" ;; *:/ca) ca="${a%:/ca}" ;; *:/pair:ro) pair="${a%:/pair:ro}" ;; esac
		case "$prev" in --cert) cert="${a#/pair/}" ;; --key) key="${a#/pair/}" ;; --hosts) hosts="$a" ;; --state) state="${a#/pair/}" ;; esac
		prev="$a"
	done
	case "$*" in
	# Like hubd: a fake pair matches when the key is the certificate with "key" for "cert".
	*"tls --check"*) [ "$(sed s/cert/key/ "$pair/$cert")" = "$(cat "$pair/$key")" ] || return 1 ;;
	*"tls --state"*)
		case "$(cat "$pair/$state")" in *expired*) echo expired ;; *expiring*) echo expiring ;; *) echo ok ;; esac
		;;
	*"backup keygen"*)
		[ ! -e "$dir/key.txt" ] || return 1
		a="age1test$RANDOM$RANDOM"
		printf '# public key: %s\nAGE-SECRET-KEY-TEST\n' "$a" >"$dir/key.txt"
		echo "$a"
		;;
	*"tls --out"*)
		# Like tlsgen: a key without its certificate cannot be loaded.
		if [ -f "$ca/ca.key" ] && [ ! -f "$ca/ca.crt" ]; then return 1; fi
		if [ ! -f "$ca/ca.key" ]; then
			echo "ca-key-$RANDOM$RANDOM" >"$ca/ca.key"
			tick
			echo "ca-crt-$RANDOM$RANDOM" >"$ca/ca.crt"
		fi
		echo "leaf-$hosts" >"$ca/tls.key"
		echo "leaf-$hosts" >"$ca/tls.crt"
		;;
	esac
	tick
}
STUBS

# install_run DIR KIND KILL_AT [args]
install_run() {
	local d="$1" kind="$2" at="$3"
	shift 3
	echo 0 >"$d/ticks"
	HOME="$d" HUB_HOME="$d/hub" SRC="$ROOT" FIXTURE="$d" KIND="$kind" KILL_AT="$at" \
		"$BASH" -c ". '$work/inst.sh'; set -euo pipefail; cmd_install $kind $*" </dev/null >"$d/out" 2>&1
}
install_fixture() { # DIR
	rm -rf "$1"
	mkdir -p "$1/bundle/compose" "$1/bundle/config/demo" "$1/bundle/config/prod" "$1/bundle/internal/db/migrations"
	echo 1.0.0 >"$1/bundle/VERSION"
	echo 1 >"$1/bundle/SCHEMA"
	echo services >"$1/bundle/compose/compose.yaml"
	echo '{"demo":1}' >"$1/bundle/config/demo/entities.json"
	echo '{"prod":1}' >"$1/bundle/config/prod/entities.json"
	# Marks a release that reads settings/.
	echo '# HUB_SETTINGS_DIR' >>"$1/bundle/compose/compose.yaml"
	: >"$1/nodes"
	echo ha-token >"$1/ha.token"
	# What the update helper copies for itself.
	mkdir -p "$1/bundle/scripts" && echo '#!/bin/bash' >"$1/bundle/hub"
	printf '%s\n' BIND=0.0.0.0 HOSTNAME=hub.lan OWNER_NAME=adam HA_URL=http://ha.lan:8123 \
		"HA_TOKEN_FILE=$1/ha.token" >"$1/answers"
}
setting() { sed -n "s/^$2='\(.*\)'\$/\1/p" "$1/env" 2>/dev/null | tail -n 1; }
# used_keys ENV_DIR: every password and key that exists by now. A CA key without
# its certificate was never usable and does not count.
used_keys() {
	local f ca=""
	[ ! -f "$1/ca/ca.crt" ] || ca="$1/ca/ca.key"
	for f in "$1"/secrets/* "$1/settings/ha/ha_token" ${ca:+"$ca"} "$1/ca/ca.crt" "$1/recovery-key.txt"; do
		case "$f" in *.tmp) continue ;; esac
		[ ! -s "$f" ] || printf '%s=%s\n' "${f#"$1"/}" "$(cat "$f")"
	done
	[ -z "$(setting "$1" HUB_BACKUP_RECIPIENT)" ] || echo "recipient=$(setting "$1" HUB_BACKUP_RECIPIENT)"
}
# finished DIR KIND NAME: the installation is complete and consistent.
finished() {
	local e="$1/hub/$2" demo=false profile=""
	[ "$2" != demo ] || { demo=true profile=demo; }
	check "$3: kind" "$demo" "$(setting "$e" HUB_DEMO)"
	check "$3: marked done" 'done' "$(setting "$e" HUB_INSTALL)"
	check "$3: user and group" yes "$([ -n "$(setting "$e" HUB_UID)" ] && [ -n "$(setting "$e" HUB_GID)" ] && echo yes)"
	check "$3: profile" "$profile" "$(setting "$e" HUB_PROFILES)"
	check "$3: entities" "{\"$2\":1}" "$(cat "$e/settings/shared/entities.json" 2>/dev/null)"
	local url=http://ha.lan:8123
	[ "$2" != demo ] || url=http://ha-sim:8123
	check "$3: Home Assistant address and token are a pair" "{\"url\":\"$url\",\"token\":\"$(cat "$e/settings/ha/ha_token" 2>/dev/null)\"}" "$(cat "$e/settings/ha/ha.json" 2>/dev/null)"
	check "$3: Home Assistant token" yes "$([ -s "$e/settings/ha/ha_token" ] && echo yes || echo no)"
	check "$3: address" yes "$([ -n "$(setting "$e" HUB_BASE_URL)" ] && [ -n "$(setting "$e" HUB_PORT)" ] && echo yes)"
	check "$3: recovery key matches" "$(setting "$e" HUB_BACKUP_RECIPIENT)" \
		"$(sed -n 's/^# public key: //p' "$e/recovery-key.txt" 2>/dev/null)"
	check "$3: recovery key path" "$e/recovery-key.txt" "$(setting "$e" HUB_RECOVERY_KEY_PATH)"
	check "$3: no key copy left" no "$([ -e "$e/tmp/keygen" ] && echo yes || echo no)"
	check "$3: holds the project" "$(cat "$e/installation-id" 2>/dev/null)" "$(cat "$1/volumes/familyhub-$2-owner" 2>/dev/null)"
	[ "$2" != prod ] || check "$3: owner" yes "$([ -f "$1/owner" ] && echo yes || echo no)"
}
# point KIND TICK: interrupt there, run again, check. 0 ok, 1 failed, 3 the
# installation has no such tick any more.
point() {
	local kind="$1" k="$2" d="$work/inst-$1-$2" args="" st
	failed=0
	[ "$kind" != prod ] || args="--answers '$d/answers'"
	install_fixture "$d"
	install_run "$d" "$kind" "$k" "$args" 2>/dev/null
	st=$?
	if [ "$st" = 0 ]; then
		finished "$d" "$kind" "$kind, uninterrupted"
		[ "$failed" = 0 ] && return 3
		return 1
	fi
	check "$kind install, tick $k: interrupted" 137 "$st"
	used_keys "$d/hub/$kind" >"$d/keys.before"
	install_run "$d" "$kind" 0 "$args"
	check "$kind install, tick $k: repeated run" "0 " "$? $(grep -m 1 '^Chyba' "$d/out")"
	finished "$d" "$kind" "$kind, tick $k"
	used_keys "$d/hub/$kind" >"$d/keys.after"
	check "$kind install, tick $k: keys kept" "" "$(grep -vxF -f "$d/keys.after" "$d/keys.before" | cut -d= -f1 | tr '\n' ' ')"
	return "$failed"
}
# Points are independent, so they run eight at a time.
for kind in demo prod; do
	k=1
	end=0
	while [ "$end" = 0 ] && [ "$k" -le 200 ]; do
		pids=""
		for i in 0 1 2 3 4 5 6 7; do
			point "$kind" $((k + i)) &
			pids="$pids $!"
		done
		for pid in $pids; do
			wait "$pid"
			case $? in
			0) ;;
			3) end=1 ;;
			*) failed=1 end=1 ;;
			esac
		done
		k=$((k + 8))
	done
	check "$kind install: interruption points tried" yes "$([ "$k" -gt 17 ] && echo yes || echo "only $k")"
done

# A finished installation of an earlier version has no mark and counts as done.
d="$work/inst-old"
install_fixture "$d"
install_run "$d" prod 0 "--answers '$d/answers'"
sed '/^HUB_INSTALL=/d' "$d/hub/prod/env" >"$d/env.old"
cp "$d/env.old" "$d/hub/prod/env"
install_run "$d" prod 0
check "old installation: repeated install" 0 "$?"
check "old installation: settings kept" "$(sort "$d/env.old")" "$(grep -v '^HUB_INSTALL=' "$d/hub/prod/env" | sort)"

# Kolo 2: a full disk during --check must not be blamed on the backup.
check "restore does not call every failure a damaged backup" 0 "$(cat "$ROOT"/scripts/hub.d/{data,trial}.sh | grep -c 'neprošla: záloha je poškozená')"

# ---- N29, N30: doctor and status tell the truth about nodes and backups ----
# diag DIR CODE: the doctor checks with the services and the database faked.
# DOWN names a service that has stopped.
diag() {
	local d="$1"
	HOME="$d" HUB_HOME="$d" SRC="$ROOT" "$BASH" -c ". '$ROOT/scripts/hub.d/common.sh'
		for f in install ops doctor mcp apps; do . '$ROOT/scripts/hub.d/'\$f.sh; done
		ENV_NAME=t; ENV_DIR='$d'; DOCTOR_ERRORS=0; DOCTOR_WARNINGS=0
		dc() { case \"\$*\" in 'config --services') echo \"\${SERVICES:-}\" ;; *'ps -a -q '*) echo \"\${!#}\" ;; *'ps -q'*) echo cid ;; esac; }
		docker() { case \"\$*\" in *'compose version'*) echo 5.6.1 ;; *State*) case \" \$* \" in *\" \${DOWN:-none} \"*) echo exited/ ;; *) echo running/ ;; esac ;; esac; }
		set -euo pipefail
		$2
		echo \"errors=\$DOCTOR_ERRORS warnings=\$DOCTOR_WARNINGS\"" 2>&1
}
d="$work/diag"
mkdir -p "$d/backups" "$d/secrets"
: >"$d/env"
says() { check "$1" yes "$(printf '%s' "$out" | grep -q -- "$2" && echo yes || echo "no: $out")"; }
never() { check "$1" no "$(printf '%s' "$out" | grep -q -- "$2" && echo "yes: $out" || echo no)"; }

# Kolo 2, N27: the doctor does not call a schema incompatible when it cannot tell.
mkdir -p "$d/rel"
echo 2 >"$d/rel/SCHEMA"
echo 1.1.0 >"$d/current"
for case in "0 kompatibilní errors=0" "1 potřebuje errors=1" "2 nelze errors=0"; do
	read -r rc word count <<<"$case"
	out="$(diag "$d" "REL_DIR='$d/rel'; sql() { echo 9; }; db_compatible() { return $rc; }; check_database")"
	says "newer schema, answer $rc: wording" "$word"
	says "newer schema, answer $rc: count" "$count"
done
out="$(diag "$d" "REL_DIR='$d/rel'; sql() { echo 9; }; db_compatible() { return 2; }; check_database")"
never "unknown compatibility is not reported as wrong schema" 'vydání potřebuje'

# N29: a node that keeps calling but is refused work is not available.
nodes="sql() { printf 'studio|studio|f|t|Uzel je registrován s engine cloud, ale worker hlásí local.\nsim|simulator|f|t|\n'; }"
out="$(diag "$d" "$nodes; check_nodes")"
says "refused node: reason shown" 'uzel studio nedostává úkoly: Uzel je registrován s engine cloud'
never "refused node: not reported available" 'uzel studio je dostupný'
says "healthy node stays available" 'uzel sim je dostupný'
says "refused node is a warning" 'errors=0 warnings=1'

# N52: the nodes of the company database are judged too. The stand-ins answer
# for each database; WORK_ROWS is "name|kind|revoked|seen|problem" lines.
company="check_permissions() { :; }; check_tls() { :; }; check_database() { return 0; }; check_http() { :; }
	check_backup() { :; }; check_disk() { :; }; sql() { :; }
	work_sql() { [ \"\${WORK_DB:-up}\" = up ] || { echo 'psql: connection refused' >&2; return 2; }; printf '%b' \"\${WORK_ROWS:-}\"; }
	cmd_doctor"
mkdir -p "$d/rel"
printf "HUB_PROFILES='work'\n" >"$d/env"
echo 1.0.0 >"$d/current"
company_case() { out="$(WORK_ROWS="$1" diag "$d" "$company")"; }
company_case 'work-worker|work|f|t|\n'
says "company worker available" 'OK .*firemní uzel work-worker je dostupný'
says "company worker available: clean" 'errors=0 warnings=0'
company_case ''
says "company worker not registered" 'VAROVÁNÍ.*work-worker není registrovaný'
company_case 'work-worker|work|t|f|\n'
says "company worker revoked" 'VAROVÁNÍ.*work-worker je odvolaný'
never "company worker revoked: not available" 'work-worker je dostupný'
company_case 'work-worker|work|f|t|hlásí jiný engine\n'
says "company worker with a problem" 'VAROVÁNÍ.*work-worker nedostává úkoly: hlásí jiný engine'
company_case 'work-worker|work|f|f|\n'
says "company worker silent" 'VAROVÁNÍ.*work-worker se neozval déle než 90 s'
company_case 'work-worker|work|f|t|\nold|work|t|f|\n'
says "revoked optional node stays quiet" 'errors=0 warnings=0'
out="$(WORK_DB=down diag "$d" "$company")"
says "company database unreachable: error" 'CHYBA.*firemní.*nelze zjistit'
says "company database unreachable: doctor goes on" 'Chyby: 1, varování: 0'
never "company database unreachable: no invented state" 'není registrovaný'
out="$(SERVICES=work-api diag "$d" "$company")"
says "a release without the company worker: no node required" 'errors=0 warnings=0'

# The demo profile cannot work without its simulator and applier; a revoked one
# that was replaced is not an error.
# The same stand-ins, with the family database answering.
family() {
	printf "HUB_PROFILES='demo'\n" >"$d/env"
	out="$(ROWS="$1" diag "$d" "${company%cmd_doctor}sql() { printf '%b' \"\$ROWS\"; }
		cmd_doctor")"
}
family 'simulator|simulator|t|f|\nsimulator-2|simulator|f|t|\napplier|applier|f|t|\n'
says "replaced demo node: clean" 'errors=0 warnings=0'
family 'simulator|simulator|t|f|\napplier|applier|f|t|\n'
says "revoked demo simulator" 'VAROVÁNÍ.*uzel druhu simulator je odvolaný'
family 'simulator|simulator|f|t|\n'
says "missing demo applier" 'VAROVÁNÍ.*applier není registrovaný'

# status shows the company nodes as well.
printf "HUB_PROFILES='work'\n" >"$d/env"
status_stub="sql() { echo 'studio  studio  dostupný'; }; backup_status() { :; }
	work_sql() { [ \"\${WORK_DB:-up}\" = up ] || return 2; printf '%b' \"\${WORK_ROWS:-}\"; }
	HUB_BASE_URL=http://x; COMPOSE_PROFILES=work; cmd_status"
out="$(WORK_ROWS='work-worker  work  odvolaný\n' diag "$d" "$status_stub")"
says "status: company node revoked" 'work-worker  work  odvolaný'
out="$(WORK_ROWS='' diag "$d" "$status_stub")"
says "status: company worker not registered" 'work-worker.*není registrovaný'
out="$(WORK_DB=down diag "$d" "$status_stub")"
says "status: company database unreachable" 'nelze zjistit'
never "status: unreachable is not healthy" 'work-worker  work  dostupný'
out="$(SERVICES=work-api WORK_ROWS='' diag "$d" "$status_stub")"
never "status: release without the company worker" 'není registrovaný'
: >"$d/env"

# N30: the limits follow the configured interval.
# backup_case INTERVAL_SECONDS AGE_SECONDS [prefix]
backup_case() {
	local prefix="${3:-hub}"
	rm -f "$d/backups/"*
	printf "HUB_BACKUP_INTERVAL='%s'\n" "$1" >"$d/env"
	echo data >"$d/backups/$prefix.age"
	echo "$(($(date +%s) - $2)) $prefix.age" >"$d/backups/last-success-$prefix"
	out="$(diag "$d" "check_backup $prefix záloha")"
}
backup_case 3600 36000 work
says "hourly, 10 h old: error" 'errors=1'
backup_case 3600 9000
says "hourly, 2.5 h old: warning" 'errors=0 warnings=1'
backup_case 3600 5400
says "hourly, 1.5 h old: fine" 'errors=0 warnings=0'
backup_case 259200 180000
says "every 72 h, 50 h old: fine" 'errors=0 warnings=0'
backup_case 259200 270000
says "every 72 h, 75 h old: warning" 'errors=0 warnings=1'
backup_case "" 180000
says "daily by default, 50 h old: error" 'errors=1'
backup_case 86400 60
rm "$d/backups/hub.age"
out="$(diag "$d" "check_backup hub záloha")"
says "missing archive: error" 'errors=1'
says "missing archive: named" 'hub.age'
out="$(diag "$d" "backup_part scheduler hub Rodinná")"
says "status: missing archive named" 'CHYBÍ'
: >"$d/backups/last-success-hub"
out="$(diag "$d" "check_backup hub záloha; check_disk() { :; }")"
says "damaged record: error, doctor goes on" 'errors=1'
rm -f "$d/backups/"*
out="$(diag "$d" "check_backup hub záloha")"
says "no backup yet: warning" 'errors=0 warnings=1'
date +%s >"$d/backups/last-failure-hub"
out="$(diag "$d" "check_backup hub záloha")"
says "never succeeded and failed: error" 'errors=1'

# Both schedulers are watched.
printf "HUB_PROFILES='work'\n" >"$d/env"
echo 1.0.0 >"$d/current"
whole="check_permissions() { :; }; check_tls() { :; }; check_database() { return 1; }; check_http() { :; }
	check_backup() { :; }; check_disk() { :; }; cmd_doctor"
out="$(DOWN=work-scheduler diag "$d" "$whole")"
says "stopped company scheduler: error" 'CHYBA.*work-scheduler'
out="$(DOWN=work-worker diag "$d" "$whole")"
says "stopped company worker: error" 'CHYBA.*work-worker'
out="$(SERVICES=work-api DOWN=work-worker diag "$d" "$whole")"
never "a release without the company worker: not reported" work-worker
out="$(DOWN=scheduler diag "$d" "$whole")"
says "stopped family scheduler: error" 'CHYBA.*služba scheduler'
printf "HUB_INSTALL='started'\n" >"$d/env"
out="$(diag "$d" "$whole")"
says "unfinished installation: error" 'CHYBA.*instalace'

# ---- N33: watchdog for another computer, LaunchDaemon for macOS ----
says_in() { check "$1" yes "$(grep -q -- "$3" "$2" 2>/dev/null && echo yes || echo "no: $(cat "$2" 2>/dev/null)")"; }
wd="$ROOT/deploy/watchdog/hub-watchdog.sh"
if ! command -v python3 >/dev/null 2>&1 || ! command -v curl >/dev/null 2>&1; then
	echo "hub-test: watchdog test skipped (needs python3 and curl)"
else
	w="$work/wd"
	mkdir -p "$w/bin"
	# A stand-in Hub and webhook. GET /healthz always answers 200 (the process
	# serves), GET /readyz fails while "down" exists (the database is gone). POST
	# is recorded and fails while "hook-down" exists.
	cat >"$w/server.py" <<'PY'
import http.server, os, sys
d = sys.argv[1]
class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a): pass
    def answer(self, code):
        self.send_response(code); self.send_header("Content-Length", "0"); self.end_headers()
    def do_GET(self):
        if self.path == "/healthz": return self.answer(200)
        if self.path != "/readyz": return self.answer(404)
        self.answer(503 if os.path.exists(d + "/down") else 200)
    def do_POST(self):
        body = self.rfile.read(int(self.headers["Content-Length"])).decode()
        if os.path.exists(d + "/hook-down"): return self.answer(500)
        with open(d + "/hooks", "a") as f: f.write(self.path + " " + body + "\n")
        self.answer(204)
s = http.server.ThreadingHTTPServer(("127.0.0.1", 0), H)
with open(d + "/port.tmp", "w") as f: f.write(str(s.server_port))
os.replace(d + "/port.tmp", d + "/port")
s.serve_forever()
PY
	python3 -I "$w/server.py" "$w" &
	server=$!
	for _ in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20; do
		[ -f "$w/port" ] && break
		sleep 0.2
	done
	port="$(cat "$w/port")"
	health="http://127.0.0.1:$port/readyz"
	(umask 077 && echo "http://127.0.0.1:$port/hook/SECRET-WEBHOOK" >"$w/webhook")
	# The real curl, with its arguments recorded.
	printf '#!/bin/sh\nprintf "%%s\\n" "$*" >>"%s/argv"\nexec %s "$@"\n' "$w" "$(command -v curl)" >"$w/bin/curl"
	chmod +x "$w/bin/curl"
	watch() { PATH="$w/bin:$PATH" sh "$wd" --url "$health" --state "$w/state" --webhook-file "$w/webhook" >>"$w/log" 2>&1; }
	sent() { grep -c . "$w/hooks" 2>/dev/null || true; }
	: >"$w/hooks"
	watch
	check "watchdog: healthy is quiet" "0 0" "$? $(sent)"
	: >"$w/down"
	watch
	watch
	check "watchdog: two failures are not an outage" 0 "$(sent)"
	: >"$w/hook-down"
	watch
	check "watchdog: undelivered message fails" 1 "$?"
	rm "$w/hook-down"
	watch
	check "watchdog: outage reported on the next run" "0 1" "$? $(sent)"
	says_in "watchdog: outage text" "$w/hooks" 'SECRET-WEBHOOK {"text": "Family AI Hub DOWN'
	watch
	check "watchdog: outage reported once" 1 "$(sent)"
	rm "$w/down"
	watch
	watch
	check "watchdog: recovery reported once" 2 "$(sent)"
	says_in "watchdog: recovery text" "$w/hooks" 'RECOVERED'
	check "watchdog: address not in arguments" 0 "$(grep -c SECRET-WEBHOOK "$w/argv")"
	check "watchdog: address not in output" 0 "$(grep -c SECRET-WEBHOOK "$w/log")"
	chmod 644 "$w/webhook"
	watch
	check "watchdog: readable webhook file refused" 2 "$?"
	printf '#!/bin/sh\nprintf "%%s\\n" "$1" >>"%s/cmd"\n' "$w" >"$w/notify"
	chmod +x "$w/notify"
	: >"$w/down"
	sh "$wd" --url "$health" --state "$w/state2" --notify-cmd "$w/notify" --fails 1 >>"$w/log" 2>&1
	check "watchdog: command succeeds" 0 "$?"
	says_in "watchdog: command gets the message" "$w/cmd" 'DOWN'
	rm "$w/down"
	# N49: with the address of each shipped example, a Hub that runs without its
	# database is an outage, and it is not over before the database is back.
	for example in crontab cz.familyhub.watchdog.plist family-hub-watchdog.service; do
		path="$(grep -o 'https://hub\.example\.lan:8470/[A-Za-z0-9/._-]*' "$ROOT/deploy/watchdog/examples/$example" | head -n 1)"
		path="${path#https://hub.example.lan:8470}"
		rm -f "$w/state-ex" "$w/ex"
		printf '#!/bin/sh\nprintf "%%s\\n" "$1" >>"%s/ex"\n' "$w" >"$w/notify-ex"
		chmod +x "$w/notify-ex"
		probe() { sh "$wd" --url "http://127.0.0.1:$port$path" --state "$w/state-ex" --notify-cmd "$w/notify-ex" --fails 1 >>"$w/log" 2>&1; }
		: >"$w/down"
		probe
		probe
		check "watchdog $example: database down is an outage, not recovered" "1 0" \
			"$(grep -c DOWN "$w/ex" 2>/dev/null) $(grep -c RECOVERED "$w/ex" 2>/dev/null)"
		rm "$w/down"
		probe
		check "watchdog $example: recovery once the database is back" 1 "$(grep -c RECOVERED "$w/ex" 2>/dev/null)"
	done
	kill "$server" 2>/dev/null
	wait "$server" 2>/dev/null
	sh "$wd" --url "$health" --state "$w/state3" --notify-cmd "$w/notify" --fails 1 >>"$w/log" 2>&1
	check "watchdog: nothing listening is an outage" 2 "$(grep -c DOWN "$w/cmd")"
fi

cd_sh="$ROOT/deploy/macos/colima-daemon.sh"
m="$work/macd"
mkdir -p "$m/LaunchDaemons" "$m/home"
colima_daemon() { HUB_LAUNCHD_DIR="$m/LaunchDaemons" sh "$cd_sh" "$@" --user "$(id -un)" --home "$m/home" --colima /opt/homebrew/bin/colima; }
colima_daemon print >"$m/plist" 2>"$m/err"
check "colima daemon: print" 0 "$?"
says_in "colima daemon: foreground" "$m/plist" '<string>--foreground</string>'
says_in "colima daemon: user" "$m/plist" "<string>$(id -un)</string>"
check "colima daemon: print installs nothing" "" "$(ls "$m/LaunchDaemons")"
! command -v plutil >/dev/null 2>&1 || check "colima daemon: plist syntax" 0 "$(plutil -lint "$m/plist" >/dev/null 2>&1; echo $?)"
colima_daemon print --profile work >"$m/plist-work" 2>&1
says_in "colima daemon: profile" "$m/plist-work" '<string>work</string>'
says_in "colima daemon: profile label" "$m/plist-work" 'cz.familyhub.colima.work'
colima_daemon print --profile 'a<b' >/dev/null 2>&1
check "colima daemon: unsafe profile refused" 1 "$?"
colima_daemon install >"$m/out" 2>&1
check "colima daemon: install" 0 "$?"
check "colima daemon: installed file" "$(cat "$m/plist")" "$(cat "$m/LaunchDaemons/cz.familyhub.colima.plist" 2>/dev/null)"
colima_daemon status >"$m/out" 2>&1
says_in "colima daemon: status installed" "$m/out" 'LaunchDaemon: installed'
colima_daemon uninstall >"$m/out" 2>&1
check "colima daemon: uninstall" "0 " "$? $(ls "$m/LaunchDaemons")"
if [ "$(id -u)" != 0 ]; then
	sh "$cd_sh" install --user "$(id -un)" --home "$m/home" --colima /bin/echo >"$m/out" 2>&1
	check "colima daemon: system install needs root" 1 "$?"
	says_in "colima daemon: says how" "$m/out" 'sudo'
fi

# ---- Docker Compose older than the files need (!override: 2.24.4) ----
# compose VERSION CODE: the check with a docker that reports VERSION.
compose() {
	run "$work" /x ". '$ROOT/scripts/hub.d/install.sh'; . '$ROOT/scripts/hub.d/doctor.sh'
		DOCTOR_ERRORS=0; DOCTOR_WARNINGS=0
		docker() { case \"\$*\" in *'compose version'*) echo '$1' ;; esac; }
		$2"
}
for v in 2.24.4 v2.24.4 2.25.0 2.24.10-desktop.1 2.30.1+ds1 5.6.1; do
	check "compose $v accepted" yes "$(compose "$v" 'compose_supported && echo yes || echo no')"
done
for v in "" 1.29.2 2.17.0 2.24.3 2.24 unknown; do
	check "compose '$v' refused" no "$(compose "$v" 'compose_supported && echo yes || echo no')"
done
out="$(compose 2.24.3 'preflight; echo went-on')"
check "preflight stops on an old compose" "1 yes" "$? $(printf '%s' "$out" | grep -q '2\.24\.4' && ! printf '%s' "$out" | grep -q went-on && echo yes || echo "no: $out")"
out="$(compose 2.24.3 'check_compose; echo "errors=$DOCTOR_ERRORS"')"
check "doctor reports an old compose" yes "$(printf '%s' "$out" | grep -q 'CHYBA.*2\.24\.3.*2\.24\.4' && printf '%s' "$out" | grep -q 'errors=1' && echo yes || echo "no: $out")"
check "doctor accepts a current compose" "errors=0" "$(compose 5.6.1 'check_compose >/dev/null; echo "errors=$DOCTOR_ERRORS"')"
check "doctor runs the compose check" 1 "$(grep -c '^		check_compose$' "$ROOT/scripts/hub.d/doctor.sh")"
for f in README.md docs/operations.md; do
	check "$f names the minimum compose" yes "$(grep -q '2\.24\.4' "$ROOT/$f" && echo yes || echo no)"
done

# ---- benchmark: what goes wrong around the measurement reaches the verdict ----
# The end of scripts/benchmark.sh runs as it is, with stand-ins for Docker and
# hubtest; the stand-in records what the report was given. Which logs a
# collection owes is tried in cmd/hubtest (TestBenchmarkLogs).
# bench FAILED_RUN MISSING_LOG SCAN_EXIT: prints the -failed values. MISSING_LOG
# is "service" (the last collection fails) or an output of run 2.
bench() {
	local b="$work/bench"
	rm -rf "$work/bench"
	mkdir -p "$b/results/logs" "$b/env/secrets" "$b/work"
	cat >"$b/work/hubtest" <<'FAKE'
#!/bin/sh
[ "$1" = scan ] && exit "$SCAN_EXIT"
shift
while [ $# -gt 0 ]; do
	[ "$1" != -failed ] || { printf '%s;' "$2" >>"$REPORTED"; shift; }
	shift
done
FAKE
	chmod +x "$b/work/hubtest"
	: >"$b/reported"
	{
		cat <<'PRELUDE'
set -uo pipefail
RESULTS_DIR="$B/results" TEST_ENV_DIR="$B/env" WORK="$B/work" PROJECT=p RUNS=3 QUICK=false LOGS_FAILED=0 LOGS_DUMPED=0
run_one() {
	mkdir -p "$RESULTS_DIR/run-$1"
	local f
	for f in load rss; do
		[ "$1-$f" = "2-$MISSING_LOG" ] || : >"$RESULTS_DIR/run-$1/$f.log"
	done
	[ "$1" != "$FAILED_RUN" ]
}
describe() { :; }
testenv_stop() { :; }
warn() { :; }
dump_logs() { [ "$MISSING_LOG" != service ] || LOGS_FAILED=1; }
PRELUDE
		sed -n '/^failed=0$/,$p' "$ROOT/scripts/benchmark.sh"
	} >"$b/tail.sh"
	B="$b" REPORTED="$b/reported" FAILED_RUN="$1" MISSING_LOG="$2" SCAN_EXIT="$3" "$BASH" "$b/tail.sh" >/dev/null 2>&1
	cat "$b/reported"
}
# The suites load the functions of ./hub; one of the same name would replace it
# there too, e.g. in redact, which every collected log goes through.
replaced() { # script [file of hub.d it loads]: names it defines again
	local name
	grep -oE '^[a-z_0-9]+[(][)]' "$1" | tr -d '()' | while IFS= read -r name; do
		HUB_ROOT="$ROOT" "$BASH" -c '. "$HUB_ROOT/scripts/hub.d/$2"; declare -F "$1"' _ "$name" "${2:-testenv.sh}"
	done
}
printf 'own() { :; }\nclean() { :; }\n' >"$work/replaces.sh"
check "suites: a replaced function is found" clean "$(replaced "$work/replaces.sh")"
for f in acceptance acceptance-update acceptance-restore acceptance-mcp benchmark live; do
	check "$f: replaces no function of ./hub" "" "$(replaced "$ROOT/scripts/$f.sh")"
done
# apps-test.sh loads apps.sh alone, without the rest of ./hub.
check "apps-test: replaces no function of apps.sh" "" "$(replaced "$ROOT/scripts/apps-test.sh" apps.sh)"
check "benchmark: a clean run reports no failure" "" "$(bench 0 none 0)"
check "benchmark: unfinished run reaches the report" "run 2 did not finish;" "$(bench 2 none 0)"
check "benchmark: missing log reaches the report" "the logs of all services were not collected;" "$(bench 0 service 0)"
for f in load rss; do
	check "benchmark: missing $f output reaches the report" "the logs of all services were not collected;" "$(bench 0 "$f" 0)"
done
check "benchmark: found value reaches the report" "the measurement outputs contain a test value;" "$(bench 0 none 1)"

# ---- services an older release does not have ----
# older VERSION...: these releases know no work-worker; one is running.
cat >"$work/older.sh" <<'STUBS'
older() {
	local v all
	all="$(services)"
	for v in "$@"; do
		grep -vx work-worker <<<"$all" >"$ENV_DIR/releases/$v/compose/services"
	done
	printf 'c1 api\nc2 work-worker\n' >"$FIXTURE/containers"
}
STUBS
older=". '$work/older.sh'; older"
running() { grep -c " $1\$" "${E%/hub/t}/containers"; }
# no_orphan NAME: the worker of the newer release is gone and nothing failed on it.
no_orphan() {
	check "$1: no work-worker left running" 0 "$(running work-worker)"
	check "$1: Compose refused nothing" 0 "$(grep -c 'no such service\|zastavení služeb selhalo' "${E%/hub/t}/out")"
}

WORK=1 scenario old-update "$older 1.1.0; cmd_update 1.2.0"
check "older compose: update" "0 1.2.0" "$status $(cat "$E/current")"
no_orphan "older compose, update"
WORK=1 FAIL="[verify.yaml] up" scenario old-update-fail "$older 1.1.0; cmd_update 1.2.0"
check "older compose: failed update returns" "1 1.1.0" "$status $(cat "$E/current")"
has "older compose: failed update switches the database back" 'hub_prev RENAME TO hub'
no_orphan "older compose, failed update"
WORK=1 KILL="[verify.yaml] up" scenario old-update-crash "$older 1.1.0; cmd_update 1.2.0"
# The newer release had started its worker before the kill.
echo 'c2 work-worker' >>"${E%/hub/t}/containers"
again recover_pending
check "older compose: recovery of a killed update" "0 no" "$status $(exists "$E/journal")"
no_orphan "older compose, killed update"
has "older compose: the orphan is stopped before it is removed" 'docker stop c2'

for have in 1 9; do
	WORK=1 HAVE=$have scenario old-rb$have "$older 1.0.0; cmd_rollback --confirm-restore"
	check "older compose: rollback $have" "0 1.0.0" "$status $(cat "$E/current")"
	no_orphan "older compose, rollback $have"
	before "older compose: worker stopped before the old release starts $have" 'rm --stop --force.* work-worker' '\[verify.yaml\] up'
	WORK=1 HAVE=$have FAIL="[verify.yaml] up" scenario old-rbfail$have "$older 1.0.0; cmd_rollback --confirm-restore"
	check "older compose: failed rollback $have returns" "1 1.1.0 no" "$status $(cat "$E/current") $(exists "$E/journal")"
	check "older compose: failed rollback $have, nothing refused" 0 "$(grep -c 'no such service\|zastavení služeb selhalo' "$work/old-rbfail$have/out")"
	WORK=1 HAVE=$have KILL="[verify.yaml] up" scenario old-rbcrash$have "$older 1.0.0; cmd_rollback --confirm-restore"
	again recover_pending
	check "older compose: recovery of a killed rollback $have" "0 1.1.0 no" "$status $(cat "$E/current") $(exists "$E/journal")"
done

WORK=1 scenario old-restore "$older 1.1.0; $(N=old-restore eval "echo \"$replace\"")"
check "older compose: restore" 0 "$status"
no_orphan "older compose, restore"
WORK=1 scenario old-disable "$older 1.1.0; cmd_work disable"
check "older compose: work disable" 0 "$status"
no_orphan "older compose, work disable"
WORK=1 FAIL="config --services" scenario old-unknown "$older 1.1.0; cmd_work disable"
check "unknown service list is an error" 1 "$status"
hasnt "unknown service list: nothing removed" ' rm '
check "unknown service list: work stays enabled" work "$(sed -n "s/^HUB_PROFILES='\(.*\)'/\1/p" "$E/env")"

# ---- removing a control character must not make another one ----
check "clean: nested C1 bytes" "a$(printf '\302?\233')b" "$(bash -c '. "$1/scripts/hub.d/common.sh"; printf "a\302\302\233\233b" | clean' _ "$ROOT")"
check "clean: plain Czech text stays" "Příliš žluťoučký kůň" "$(bash -c '. "$1/scripts/hub.d/common.sh"; printf "Příliš žluťoučký kůň" | clean' _ "$ROOT")"

# ---- a finished installation is not overwritten by another build ----
# build DIR ID KILL_AT: install the bundle of build ID into DIR.
build() {
	echo "$2" >"$1/bundle/BUILD_ID"
	install_run "$1" prod "$3" "--answers '$1/answers'"
}
snapshot() { (cd "$1/hub" && find . -type f ! -name '*.tmp' -exec cksum {} + | LC_ALL=C sort); }
d="$work/rebuild"
install_fixture "$d"
build "$d" first 0
check "build: clean installation" 0 "$?"
build "$d" first 0
check "build: the same build repeats" 0 "$?"
before_files="$(snapshot "$d")"
build "$d" second 0
check "build: another build is refused" 1 "$?"
check "build: says what to do" yes "$(grep -q './hub update' "$d/out" && echo yes || echo "no: $(cat "$d/out")")"
check "build: no Docker step ran" 0 "$(cat "$d/ticks")"
check "build: nothing changed" "$before_files" "$(snapshot "$d")"
# Interrupted before it finished, the newer build may complete it.
install_fixture "$d"
build "$d" first 12 2>/dev/null
check "build: interrupted installation" "started 1.0.0" "$(setting "$d/hub/prod" HUB_INSTALL) $(cat "$d/hub/prod/current")"
build "$d" second 0
check "build: another build finishes an unfinished one" "0 second" "$? $(cat "$d/hub/prod/releases/1.0.0/BUILD_ID")"
# From the sources nothing changes.
build "$d" second 0
: >"$d/bundle/go.mod"
build "$d" third 0
check "build: sources reinstall as before" 0 "$?"

# ---- N36: a backup a release can go back to is never pruned ----
# The real compose/backup.sh makes the update's backups, with --keep 1.
cat >"$work/n36.sh" <<'STUBS'
run_backup() { # prefix service
	mkdir -p "$FIXTURE/bin"
	printf '#!/bin/sh\nwhile [ $# -gt 0 ]; do [ "$1" != --out ] || echo x >"$2"; shift; done\n' >"$FIXTURE/bin/hubd"
	chmod +x "$FIXTURE/bin/hubd"
	sed -e "s#/envsrc#$FIXTURE/envsrc#g" -e "s#^DIR=/backups#DIR=$ENV_DIR/backups#" "$SRC/compose/backup.sh" >"$FIXTURE/backup.sh"
	PATH="$FIXTURE/bin:$PATH" HUB_BACKUP_RECIPIENT=age1x /bin/sh "$FIXTURE/backup.sh" once "$1" | tail -n 1
}
# 1.1.0 was reached from 1.0.0 with a backup; older ones nobody refers to.
seed() {
	local p r
	for p in preupdate work-preupdate; do
		: >"$ENV_DIR/backups/$p-20240101T000000Z.age"
		: >"$ENV_DIR/backups/$p-20250101T000000Z.age"
		r=preupdate-backup
		[ "$p" = preupdate ] || r=preupdate-backup-work
		echo "$ENV_DIR/backups/$p-20250101T000000Z.age" >"$ENV_DIR/releases/1.1.0/$r"
	done
	env_set HUB_BACKUP_KEEP 1
	export HUB_BACKUP_KEEP=1
}
STUBS
kept_backup() { exists "$E/backups/$1-$2.age"; }
WORK=1 FAIL="[verify.yaml] up" scenario n36-failed ". '$work/n36.sh'; seed; cmd_update 1.2.0"
check "n36: the last update fails" 1 "$status"
current_is "n36: stays on the second release" 1.1.0
for p in preupdate work-preupdate; do
	check "n36: failed update keeps the $p backup to go back with" yes "$(kept_backup $p 20250101T000000Z)"
done
HAVE=9 again 'cmd_rollback --confirm-restore'
check "n36: rollback to the first release still works" "0 1.0.0" "$status $(cat "$E/current")"

WORK=1 scenario n36-ok ". '$work/n36.sh'; seed; cmd_update 1.2.0"
check "n36: update succeeds" 0 "$status"
for p in preupdate work-preupdate; do
	check "n36: $p of the previous release stays" yes "$(kept_backup $p 20250101T000000Z)"
	check "n36: unreferenced $p is pruned after the update" no "$(kept_backup $p 20240101T000000Z)"
done
# new_backup LINK: the backup the new release refers to is there.
new_backup() { exists "$(cat "$E/releases/1.2.0/$1" 2>/dev/null)"; }
check "n36: the new release keeps its family backup" yes "$(new_backup preupdate-backup)"
check "n54: the new release keeps its company backup" yes "$(new_backup preupdate-backup-work)"
rm "$E/releases/1.2.0/preupdate-backup-work"
check "n54: a lost company link is not covered by the family one" no "$(new_backup preupdate-backup-work)"

# ---- N37: running the wizard again never mixes HTTP and TLS ----
network() { # env dir: address, listening address, TLS paths
	local cert key
	cert="$(setting "$1" HUB_TLS_CERT_FILE)"
	key="$(setting "$1" HUB_TLS_KEY_FILE)"
	echo "$(setting "$1" HUB_BIND) $(setting "$1" HUB_BASE_URL) [${cert:+tls}] [${key:+tls}]"
}
https="0.0.0.0 https://hub.lan:8470 [tls] [tls]"
rerun() { # DIR, answer lines
	local d="$1"
	shift
	printf '%s\n' "$@" >"$d/answers"
	install_run "$d" prod 0 "--answers '$d/answers'"
}
d="$work/n37"
install_fixture "$d"
install_run "$d" prod 0 "--answers '$d/answers'"
check "n37: first installation" "$https" "$(network "$d/hub/prod")"
# active DIR KEY: content of the file the stored setting KEY points to.
active() {
	local f
	f="$(setting "$1" "$2")"
	cat "$1/tls/${f##*/}" 2>/dev/null
}
cert_file="$(setting "$d/hub/prod" HUB_TLS_CERT_FILE)"
for f in ca/tls.crt "tls/${cert_file##*/}"; do echo issued >"$d/hub/prod/$f"; done
sort "$d/hub/prod/env" >"$d/env.before"
for lines in "" "BIND=
HOSTNAME=
TLS_CERT="; do
	rerun "$d" "$lines"
	check "n37: empty answers succeed" 0 "$?"
	check "n37: empty answers change nothing" "$(cat "$d/env.before")" "$(sort "$d/hub/prod/env")"
	check "n37: empty answers keep the certificate" issued "$(active "$d/hub/prod" HUB_TLS_CERT_FILE)"
done
rerun "$d" TLS_CERT="$d/missing" TLS_KEY="$d/missing" HOSTNAME=new.lan
check "n37: missing certificate fails" 1 "$?"
check "n37: failed change keeps the previous set" "$https" "$(network "$d/hub/prod")"
rerun "$d" HOSTNAME=new.lan
check "n37: new name" "${https/hub.lan/new.lan}" "$(network "$d/hub/prod")"
check "n37: new name gets a new certificate" leaf-new.lan "$(active "$d/hub/prod" HUB_TLS_CERT_FILE)"
echo own-cert >"$d/own.crt"
echo own-key >"$d/own.key"
rerun "$d" TLS_CERT="$d/own.crt" TLS_KEY="$d/own.key"
rerun "$d" ""
check "n37: own certificate is kept" "own-cert ${https/hub.lan/new.lan}" "$(active "$d/hub/prod" HUB_TLS_CERT_FILE) $(network "$d/hub/prod")"
rerun "$d" BIND=127.0.0.1
check "n37: loopback is plain HTTP" "127.0.0.1 http://127.0.0.1:8470 [] []" "$(network "$d/hub/prod")"

# ---- N39: the image of another build under the same version is not used ----
# image DIR VERSION: ensure_image over a fake Docker whose one image carries
# the build label in DIR/label; an archive holds the label of its image.
image() {
	run "$h" /x ". '$ROOT/scripts/hub.d/install.sh'; ROOT='$1/bundle'; ENV_DIR='$1/env'; docker_arch() { echo arm64; }
	docker() { case \"\$*\" in 'image inspect'*) [ -f '$1/label' ] || return 1; cat '$1/label' ;; 'load -i'*) cat \"\$3\" >'$1/label'; echo \"\$3\" >>'$1/loads' ;; esac; }
	ensure_image $2" >/dev/null
}
image_case() { # NAME PRESENT: bundle 1.1.0 of build "new", kept archive of 1.0.0 of build "old"
	d="$work/$1"
	mkdir -p "$d/bundle/images" "$d/env/releases/1.0.0" "$d/env/releases/1.1.0"
	echo 1.1.0 >"$d/bundle/VERSION"
	echo new >"$d/bundle/BUILD_ID"
	echo new >"$d/bundle/images/familyhub-arm64.tar.gz"
	echo new >"$d/env/releases/1.1.0/BUILD_ID"
	echo old >"$d/env/releases/1.0.0/BUILD_ID"
	echo old >"$d/env/releases/1.0.0/image.tar.gz"
	run "$h" /x "cd '$d/env/releases/1.0.0' && sha_sum image.tar.gz >image.sha256" >/dev/null
	[ -z "$2" ] || echo "$2" >"$d/label"
}
image_case n39-other stale
image "$d" 1.1.0
check "n39: another build of the same tag is replaced" "0 new" "$? $(cat "$d/label")"
image_case n39-same new
image "$d" 1.1.0
check "n39: the same build is not loaded again" "0 no" "$? $(exists "$d/loads")"
image_case n39-kept stale
image "$d" 1.0.0
check "n39: previous release comes from its kept archive" "0 old" "$? $(cat "$d/label")"
image_case n39-gone stale
rm "$d/env/releases/1.0.0/image.tar.gz"
image "$d" 1.0.0
check "n39: another build without any archive is refused" 1 "$?"
image_case n39-foreign stale
echo other >"$d/env/releases/1.1.0/BUILD_ID"
image "$d" 1.1.0
check "n39: the bundle of another build is not loaded for the installation" "1 no" "$? $(exists "$d/loads")"
image_case n39-unnamed stale
rm "$d/bundle/BUILD_ID" "$d/env/releases/1.1.0/BUILD_ID"
image "$d" 1.1.0
check "n39: a release without build id takes the present image" "0 stale" "$? $(cat "$d/label")"
# A newer candidate of the same version drops the archive of the older one.
image_case n39-copy ""
mkdir -p "$d/bundle/compose" "$d/bundle/config" "$d/bundle/internal/db/migrations"
echo newer >"$d/bundle/BUILD_ID"
echo 1 >"$d/bundle/SCHEMA"
run "$h" /x ". '$ROOT/scripts/hub.d/install.sh'; ENV_DIR='$d/env'; chown_runtime() { :; }; copy_release '$d/bundle' 1.0.0" >/dev/null
check "n39: release records the build" newer "$(cat "$d/env/releases/1.0.0/BUILD_ID")"
check "n39: archive of the other build removed" no "$(exists "$d/env/releases/1.0.0/image.tar.gz")"
check "n39: the builder labels the image with the bundle's id" 2 \
	"$(grep -c 'cz\.familyhub\.build=\$build_id\|"\$build_id" >"\$stage/BUILD_ID"' "$ROOT/scripts/build-release.sh")"

# ---- Round 3, N34/N35/N38: restore, the journal and the local CA ----
# N34: ending what was in progress does not depend on the current database.
test_n34() {
	cat >"$work/carry3.sh" <<'STUB'
eval "$(declare -f dc | sed '1s/^dc/stub_dc/')"
dc() {
	stub_dc "$@" || return 1
	case "$*" in *"sh -s hub hub_restore"*) return "${CARRY_RC:-0}" ;; esac
}
STUB
	local normalize="-d hub_restore -f -" args
	for args in "" --work; do
		WORK=1 CARRY_RC=3 scenario "n34-unreadable$args" ". '$work/carry3.sh'; cmd_restore --replace '$work/n34-unreadable$args/backup.age' --key '$work/n34-unreadable$args/key.txt' $args"
		check "unreadable current database $args: restore goes on" 0 "$status"
		before "unreadable current database $args: restored queue normalized before the switch" "$normalize" 'RENAME TO hub_prev'
	done
	FAIL="$normalize" restore n34-fails
	check "failed normalization fails the restore" 1 "$status"
	hasnt "failed normalization: database not switched" 'RENAME'
	hasnt "failed normalization: nothing published" 'remove-orphans'
	untouched "failed normalization"

	# A failure while applying to the restored database is not "cannot be read".
	mkdir -p "$work/applypsql"
	printf '#!/bin/sh\ncase "$*" in *" -f "*) exit 3 ;; *to_regclass*) echo f ;; esac\n' >"$work/applypsql/psql"
	chmod +x "$work/applypsql/psql"
	PATH="$work/applypsql:$PATH" /bin/sh "$ROOT/scripts/hub.d/carry.sh" hub hub_restore >/dev/null 2>&1
	check "failed carry over into the restored database is an error" 1 "$?"
}

# N34 against a real PostgreSQL: its own two databases, dropped afterwards.
# Needs HUB_TEST_DATABASE_URL (postgres://USER:PASSWORD@HOST:PORT/DB) and psql.
test_n34_postgres() {
	if [ -z "${HUB_TEST_DATABASE_URL:-}" ] || ! command -v psql >/dev/null 2>&1; then
		echo "hub-test: restore against PostgreSQL skipped (no HUB_TEST_DATABASE_URL or psql)"
		return 0
	fi
	(
		local url="${HUB_TEST_DATABASE_URL#*://}" cred hostport real f
		cred="${url%%@*}"
		hostport="${url#*@}"
		hostport="${hostport%%/*}"
		export PGUSER="${cred%%:*}" PGPASSWORD="${cred#*:}" PGHOST="${hostport%%:*}" PGPORT="${hostport##*:}"
		export PGOPTIONS=--client-min-messages=warning
		real="$(command -v psql)"
		# The scripts connect as "hub"; here the test server's user does.
		mkdir -p "$work/pg"
		printf '#!/bin/sh\nexec %s "$@" -U "$PGUSER"\n' "$real" >"$work/pg/psql"
		chmod +x "$work/pg/psql"
		PATH="$work/pg:$PATH"
		src="n34_src_$$" dst="n34_dst_$$"
		q() { psql -X -v ON_ERROR_STOP=1 -q -d "$1" -Atc "$2"; }
		trap 'q postgres "DROP DATABASE IF EXISTS $src"; q postgres "DROP DATABASE IF EXISTS $dst"' EXIT
		q postgres "CREATE DATABASE $src" && q postgres "CREATE DATABASE $dst" || exit 1
		for f in "$ROOT"/internal/db/migrations/*.sql; do
			psql -X -v ON_ERROR_STOP=1 -q -d "$dst" -1 -f "$f" >/dev/null || exit 1
		done
		psql -X -v ON_ERROR_STOP=1 -q -d "$dst" >/dev/null <<'SEED' || exit 1
INSERT INTO spaces (id, kind, slug, name) VALUES ('00000000-0000-0000-0000-000000000001', 'home', 'home', 'home');
INSERT INTO principals (id, kind, profile, name, display_name) VALUES ('00000000-0000-0000-0000-000000000002', 'human', 'adult', 'eva', 'Eva');
INSERT INTO tasks (id, space_id, requester_id, type, queue, target, instruction, state, idempotency_key, request_hash, deadline)
  SELECT ('00000000-0000-0000-0000-0000000000' || n)::uuid, '00000000-0000-0000-0000-000000000001',
    '00000000-0000-0000-0000-000000000002', 'ha_change', 'q', 't', 'i', s, n, '\x00', now() + interval '1 day'
  FROM (VALUES ('11', 'applying'), ('12', 'awaiting_approval')) v(n, s);
INSERT INTO proposals (id, task_id, revision, base_revision, files, diff, fingerprint, validation, status, expires_at)
  SELECT id, id, 1, 'r', '{}', 'd', 'f', '{}', 'approved', now() + interval '1 day' FROM tasks;
INSERT INTO approvals (proposal_id, fingerprint, decision, decided_by, expires_at)
  SELECT id, 'f', 'approve', '00000000-0000-0000-0000-000000000002', now() + interval '1 day' FROM proposals;
SEED
		ROOT="$ROOT" ENV_DIR="$work/pg" SRCDB="$src" DSTDB="$dst" "$BASH" -c '
			. "$ROOT/scripts/hub.d/common.sh"; . "$ROOT/scripts/hub.d/data.sh"
			dc_up() { :; }
			pg_admin() { :; }
			retire_prev() { :; }
			restore_into_current() { :; }
			dc() {
				case "$*" in
				*"sh -s hub hub_restore") sh -s "$SRCDB" "$DSTDB" ;;
				*"-d hub_restore -f -") psql -X -v ON_ERROR_STOP=1 -q -U hub -d "$DSTDB" -f - ;;
				esac
			}
			prepare_database family' >"$work/pg/out" 2>&1
		check "PostgreSQL: unreadable current database does not stop the restore" 0 "$?"
		check "PostgreSQL: the carry over was reported as skipped" 1 "$(grep -c 'NEPŘENESLA' "$work/pg/out")"
		check "PostgreSQL: the change being applied ends as failed" "11 failed restored,12 awaiting_approval " \
			"$(q "$dst" "SELECT string_agg(idempotency_key || ' ' || state || ' ' || coalesce(error_code, ''), ',' ORDER BY idempotency_key) FROM tasks")"
		check "PostgreSQL: approvals are voided" 0 "$(q "$dst" "SELECT count(*) FROM approvals WHERE invalidated_at IS NULL")"
		check "PostgreSQL: proposals follow" "11 expired,12 open" \
			"$(q "$dst" "SELECT string_agg(t.idempotency_key || ' ' || p.status, ',' ORDER BY t.idempotency_key) FROM proposals p JOIN tasks t ON t.id = p.task_id")"
		check "PostgreSQL: the end is on record" 1 "$(q "$dst" "SELECT count(*) FROM task_events WHERE to_state = 'failed'")"
		exit "$failed"
	) || failed=1
}

# N35: a value of the journal that cannot be read decides nothing.
test_n35() {
	# CAT_FAIL: reading this file of the environment fails from read CAT_FROM on.
	cat >"$work/catfail.sh" <<'STUB'
cat() {
	local n
	if [ "${1:-}" = "$ENV_DIR/$CAT_FAIL" ]; then
		n=$(($(command cat "$FIXTURE/reads" 2>/dev/null || echo 0) + 1))
		echo "$n" >"$FIXTURE/reads"
		[ "$n" -lt "${CAT_FROM:-1}" ] || return 1
	fi
	command cat "$@"
}
STUB
	unreadable() { # name, journal key: the next command after an interruption
		rm -f "${E%/hub/t}/reads"
		CAT_FAIL="journal/$2" again ". '$work/catfail.sh'; recover_pending"
		check "$1, unreadable $2: refused" 1 "$status"
		check "$1, unreadable $2: journal kept" yes "$(exists "$E/journal")"
		check "$1, unreadable $2: said why" yes "$(grep -q 'nelze přečíst' "${E%/hub/t}/out" && echo yes || echo no)"
		hasnt "$1, unreadable $2: nothing dropped" 'DROP DATABASE'
		hasnt "$1, unreadable $2: nothing renamed" 'RENAME'
	}
	local k

	# The finding itself: the phase is read, checked, and fails only afterwards.
	KILL="[verify.yaml] up" scenario n35-second 'cmd_update 1.2.0'
	CAT_FAIL=journal/phase CAT_FROM=2 again ". '$work/catfail.sh'; recover_pending"
	has "second read fails: database switched back" 'hub_prev RENAME TO hub'

	KILL="[verify.yaml] up" restore n35-switch
	for k in pid op phase old_current old_previous realms; do unreadable switch "$k"; done
	printf '1\n' >"$E/journal/keep_prev"
	echo 1.1.0 >"$E/journal/new_current"
	echo 1.0.0 >"$E/journal/new_previous"
	echo commit >"$E/journal/phase"
	for k in new_current new_previous realms keep_prev; do unreadable commit "$k"; done

	KILL="CREATE DATABASE hub_prev" scenario n35-prepare 'cmd_update 1.2.0'
	for k in phase copied realms; do unreadable prepare "$k"; done
	again recover_pending
	check "prepare: recovers once readable" 0 "$status"
	has "prepare: the unused copy is dropped" 'DROP DATABASE IF EXISTS hub_prev'

	CAT_FAIL=journal/pid run "$h" /x ". '$ROOT/scripts/hub.d/journal.sh'; . '$work/catfail.sh'; FIXTURE='$work' ENV_DIR='$E'; mkdir -p \"\$ENV_DIR/journal\"; echo 1 >\"\$ENV_DIR/journal/pid\"; journal_busy" >/dev/null
	check "unreadable owner of the journal counts as running" 0 "$?"

	CAT_FAIL=previous restore_previous n35-begin
	check "unreadable previous version: restore fails" 1 "$status"
	hasnt "unreadable previous version: nothing stopped" ' rm --stop'
}
restore_previous() { # name
	scenario "$1" ". '$work/catfail.sh'; cmd_restore --replace '$work/$1/backup.age' --key '$work/$1/key.txt'"
}

# N38: the local CA is a certificate and its key, and they have to work.
test_n38() {
	check "lone CA key: the rest stays" "own own backup " "$(tls_restore 1 tls/tls.crt tls/tls.key ca/ca.key)"
	check "lone CA key: key comes with the certificate" backup "$(cat "$work/tlsr/env/ca/ca.key")"
	check "lone CA certificate: replaced" "own own backup " "$(tls_restore 1 tls/tls.crt tls/tls.key ca/ca.crt)"
	check "lone CA certificate: key comes with it" backup "$(cat "$work/tlsr/env/ca/ca.key")"

	ca_case() { # name, CA files of the installation
		local n="$1"
		shift
		scenario "$n" "for f in $*; do echo own >\"\$ENV_DIR/ca/\$f\"; done; cmd_restore --replace '$work/$n/backup.age' --key '$work/$n/key.txt'"
	}
	ca_case n38-ok ca.crt ca.key
	check "usable CA: restore succeeds" 0 "$status"
	before "usable CA: tried before the switch" '-- tls --out /ca' 'RENAME TO hub_prev'
	FAIL="-- tls " ca_case n38-bad ca.crt ca.key
	check "unusable CA fails the restore" 1 "$status"
	hasnt "unusable CA: database not switched" 'RENAME'
	untouched "unusable CA"
	ca_case n38-half ca.key
	check "half a CA fails the restore" 1 "$status"
	hasnt "half a CA: database not switched" 'RENAME'
	ca_case n38-none
	check "no CA: restore succeeds" 0 "$status"
	hasnt "no CA: nothing to try" '-- tls'
}

test_n34
test_n34_postgres
test_n35
test_n38

# ---- C10: a failed removal of hub_prev keeps the record of the operation ----
# While the database is there the Hub sends nothing, so the cleanup is repeated.
test_c10() {
	local drop="DROP DATABASE IF EXISTS hub_prev" rename="hub_prev RENAME TO hub"
	FAIL="$drop" restore c10
	check "cleanup fails: the confirmed restore succeeds" 0 "$status"
	check "cleanup fails: the record stays" "yes commit" "$(exists "$E/journal") $(cat "$E/journal/phase" 2>/dev/null)"
	has "cleanup fails: the Hub is published" 'remove-orphans'
	check "cleanup fails: the next step is named" yes "$(grep -q 'hub start' "$work/c10/out" && echo yes || echo no)"
	FAIL="$drop" again recover_pending
	check "still failing: nothing stops, the record stays" "0 yes" "$status $(exists "$E/journal")"
	FAIL="$drop" again "cmd_restore --replace '$work/c10/backup.age' --key '$work/c10/key.txt'"
	check "another operation waits for the cleanup" "1 yes" "$status $(grep -q 'ještě není uklizená' "$work/c10/out" && echo yes || echo no)"
	again recover_pending
	check "start finishes the cleanup" "0 no no" "$status $(exists "$E/journal") $(exists "$work/c10/prev-postgres")"
	hasnt "the confirmed restore is never taken back" "$rename"

	# The marker of a compromise goes once: a new one is not removed by a retry.
	FAIL="$drop" scenario c10-marker "cmd_restore --compromised '$work/c10-marker/backup.age' --key '$work/c10-marker/key.txt'"
	check "compromised: the marker goes with the confirmation" "yes no" "$(exists "$E/journal") $(exists "$E/compromised-family")"
	echo 1 >"$E/compromised-family"
	FAIL="$drop" again recover_pending
	check "compromised: a later marker survives the retry" yes "$(exists "$E/compromised-family")"

	# Without a safety backup the old database is renamed, not removed.
	FAIL="RENAME TO hub_kept" scenario c10-kept "run_backup() { return 1; }; cmd_restore --replace '$work/c10-kept/backup.age' --key '$work/c10-kept/key.txt'"
	check "kept database not renamed: the record stays" "0 yes" "$status $(exists "$E/journal")"
	again recover_pending
	check "kept database: renamed by the next command" "no yes" "$(exists "$E/journal") $(grep -q 'RENAME TO hub_kept' "$log" && echo yes || echo no)"

	# The same for the copy of an update that was never switched to.
	KILL="CREATE DATABASE hub_prev" scenario c10-copy 'cmd_update 1.2.0'
	FAIL="$drop" again recover_pending
	check "unused copy not removed: the record stays" "0 yes" "$status $(exists "$E/journal")"
	again recover_pending
	check "unused copy: removed by the next command" "no no" "$(exists "$E/journal") $(exists "$work/c10-copy/prev-postgres")"

	# The update agent does not take a confirmed release for a failed one.
	mkdir -p "$work/c10-agent/journal"
	local phase
	for phase in commit switch; do
		echo "$phase" >"$work/c10-agent/journal/phase"
		check "agent: a record in phase $phase" "$([ "$phase" = switch ] && echo unsettled || echo settled)" \
			"$(run "$h" /x ". '$ROOT/scripts/hub.d/journal.sh'; ENV_DIR='$work/c10-agent'; if journal_unsettled; then echo unsettled; else echo settled; fi")"
	done
}

# ---- C11: a key is taken by what the backup holds ----
test_c11() {
	# A backup made under 1.2.0 after a restore carries the key only in config/.
	local where
	for where in config secrets both; do
		BACKUP_KEY="$where" scenario "c11-$where" "$uses_files
			local_curl() { :; }
			files_readable() { cat \"\$1\" >\"\$FIXTURE/got\"; }
			cmd_restore --check '$work/c11-$where/backup.age' --key '$work/c11-$where/key.txt'"
		check "trial, key in $where: succeeds" 0 "$status"
		check "trial, key in $where: the key of the backup is used" "$([ "$where" = config ] && echo from-config || echo from-backup)" "$(cat "$work/c11-$where/got" 2>/dev/null)"
	done
	# The restore into another installation, which has made a key of its own.
	BACKUP_KEY=config scenario c11-replace "$uses_files; cmd_restore --replace '$work/c11-replace/backup.age' --key '$work/c11-replace/key.txt'"
	check "replace, another installation: succeeds" 0 "$status"
	check "replace, another installation: the key of the backup" from-config "$(cat "$E/secrets/files_key" 2>/dev/null)"
	# The carry over is told whether the key that seals the sign-ins stays.
	scenario c11-stays "$uses_files; cmd_restore --replace '$work/c11-stays/backup.age' --key '$work/c11-stays/key.txt'"
	has "replace, a key in place: the carry over keeps the sign-ins of now" 'sh -s hub hub_restore key-stays$'
	scenario c11-nokey "cmd_restore --replace '$work/c11-nokey/backup.age' --key '$work/c11-nokey/key.txt'"
	has "replace, no key in place: it is told so" 'sh -s hub hub_restore$'
	# Without a key in the backup a trial may not borrow the one of the
	# installation: on a clean computer there is none.
	for where in config secrets; do
		scenario "c11-none-$where" "$uses_files
			local_curl() { :; }
			echo here >\"\$ENV_DIR/$where/files_key\"
			files_readable() { if [ -f \"\$1\" ]; then cat \"\$1\"; else echo none; fi >\"\$FIXTURE/got\"; }
			cmd_restore --check '$work/c11-none-$where/backup.age' --key '$work/c11-none-$where/key.txt'"
		check "trial, no key in the backup, one in $where/ here: none is used" "0 none" \
			"$status $(cat "$work/c11-none-$where/got" 2>/dev/null)"
	done
}

# ---- C12 and the summary of a trial, against a real PostgreSQL ----
# Needs HUB_TEST_DATABASE_URL (postgres://USER:PASSWORD@HOST:PORT/DB) and psql.
test_c12_postgres() {
	if [ -z "${HUB_TEST_DATABASE_URL:-}" ] || ! command -v psql >/dev/null 2>&1; then
		echo "hub-test: sign-ins of calendars and the summary of a trial skipped (no HUB_TEST_DATABASE_URL or psql)"
		return 0
	fi
	(
		local url="${HUB_TEST_DATABASE_URL#*://}" cred hostport real f
		cred="${url%%@*}"
		hostport="${url#*@}"
		hostport="${hostport%%/*}"
		export PGUSER="${cred%%:*}" PGPASSWORD="${cred#*:}" PGHOST="${hostport%%:*}" PGPORT="${hostport##*:}"
		export PGOPTIONS=--client-min-messages=warning
		real="$(command -v psql)"
		mkdir -p "$work/pg12"
		printf '#!/bin/sh\nexec %s "$@" -U "$PGUSER"\n' "$real" >"$work/pg12/psql"
		chmod +x "$work/pg12/psql"
		PATH="$work/pg12:$PATH"
		cur="c12_cur_$$" bak="c12_bak_$$" old="c12_old_$$"
		q() { psql -X -v ON_ERROR_STOP=1 -q -d "$1" -Atc "$2"; }
		load() { psql -X -v ON_ERROR_STOP=1 -q -d "$1" -1 -f "$2" >/dev/null; }
		trap 'for f in "$cur" "$bak" "$old"; do q postgres "DROP DATABASE IF EXISTS $f"; done' EXIT
		q postgres "CREATE DATABASE $cur" && q postgres "CREATE DATABASE $bak" && q postgres "CREATE DATABASE $old" || exit 1
		for f in "$ROOT"/internal/db/migrations/*.sql; do
			load "$cur" "$f" || exit 1
			case "${f##*/}" in 000*) load "$old" "$f" || exit 1 ;; esac
		done
		# Accounts 1 and 2 are connected on both sides; the sign-in of 1 changed
		# since the backup.
		cat >"$work/pg12/seed.sql" <<'SEED'
INSERT INTO spaces (id, kind, slug, name) VALUES ('00000000-0000-0000-0000-000000000001', 'home', 'home', 'home');
INSERT INTO principals (id, kind, profile, name, display_name) VALUES ('00000000-0000-0000-0000-000000000002', 'human', 'adult', 'eva', 'Eva');
INSERT INTO objects (id, kind, module, space_id, author_id, title, deleted_at)
  SELECT ('00000000-0000-0000-0000-0000000000' || n)::uuid, k, m, '00000000-0000-0000-0000-000000000001',
    '00000000-0000-0000-0000-000000000002', CASE WHEN d THEN '' ELSE 't' END, CASE WHEN d THEN now() END
  FROM (VALUES ('31', 'calendar', 'calendar', false), ('32', 'calendar', 'calendar', false), ('33', 'todo', 'todo', false),
    ('34', 'todo', 'todo', true)) v(n, k, m, d);
INSERT INTO calendars (object_id, read_only) VALUES ('00000000-0000-0000-0000-000000000031', true), ('00000000-0000-0000-0000-000000000032', true);
INSERT INTO cal_accounts (id, owner_id, provider, name, secret, created_at)
  SELECT ('00000000-0000-0000-0000-0000000000' || n)::uuid, '00000000-0000-0000-0000-000000000002', 'caldav', n, '\x0b'::bytea, now()
  FROM (VALUES ('41'), ('42')) v(n);
INSERT INTO cal_bindings (id, account_id, calendar_id, remote_ref, remote_name, past_days, future_days, next_run)
  SELECT ('00000000-0000-0000-0000-0000000000' || b)::uuid, ('00000000-0000-0000-0000-0000000000' || a)::uuid,
    ('00000000-0000-0000-0000-0000000000' || c)::uuid, 'r', 'r', 1, 1, now() + interval '1 day'
  FROM (VALUES ('51', '41', '31'), ('52', '42', '32')) v(b, a, c);
SEED
		local state="SELECT coalesce(string_agg(right(a.id::text, 2) || ' ' || encode(a.secret, 'hex') || ' ' || k.read_only || ' ' || (b.next_run IS NULL), ',' ORDER BY a.id), '')
			FROM cal_accounts a JOIN cal_bindings b ON b.account_id = a.id JOIN calendars k ON k.object_id = b.calendar_id"
		carried() { # third argument of carry.sh
			q postgres "DROP DATABASE IF EXISTS $bak" && q postgres "CREATE DATABASE $bak TEMPLATE $cur" || return 1
			q "$bak" "UPDATE cal_accounts SET secret = '\x0a'::bytea WHERE id::text LIKE '%41'" || return 1
			# shellcheck disable=SC2086
			sh "$ROOT/scripts/hub.d/carry.sh" "$cur" "$bak" $1
		}
		load "$cur" "$work/pg12/seed.sql" || exit 1
		carried key-stays
		check "PostgreSQL: carry over runs" 0 "$?"
		check "PostgreSQL: a changed sign-in comes along with the key that stays" \
			"41 0b true true,42 0b true false" "$(q "$bak" "$state")"
		carried ""
		check "PostgreSQL: carry over runs without the key" 0 "$?"
		check "PostgreSQL: a changed sign-in the key cannot follow is disconnected" "42 0b true false" "$(q "$bak" "$state")"
		check "PostgreSQL: its calendar can be edited again" f \
			"$(q "$bak" "SELECT read_only FROM calendars WHERE object_id::text LIKE '%31'")"

		# The summary counts the stored files and the records of the family
		# modules, and works over a database of 1.2.0, which has neither.
		q "$cur" "INSERT INTO memories (space_id, author_id, content) VALUES ('00000000-0000-0000-0000-000000000001', '00000000-0000-0000-0000-000000000002', 'x')" 2>/dev/null
		q "$cur" "INSERT INTO files (object_id, meta, size, sha256, data, created_by) VALUES ('00000000-0000-0000-0000-000000000033', '\x00', 1, '\x00', '\x00', '00000000-0000-0000-0000-000000000002')" || exit 1
		summary() {
			DB="$1" ROOT="$ROOT" "$BASH" -c '. "$ROOT/scripts/hub.d/data.sh"; sql() { psql -X -v ON_ERROR_STOP=1 -d "$DB" -Atc "$1"; }; check_summary'
		}
		check "PostgreSQL: the summary counts files and records" \
			"účty: 1, poznámky: $(q "$cur" 'SELECT count(*) FROM memories'), přílohy: 1, úkoly pro AI: 0, domácí úkoly: 1, ostatní záznamy: 2" "$(summary "$cur")"
		check "PostgreSQL: the summary of a 1.2.0 database" \
			"účty: 0, poznámky: 0, přílohy: 0, úkoly pro AI: 0, domácí úkoly: 0, ostatní záznamy: 0" "$(summary "$old")"
		exit "$failed"
	) || failed=1
}
test_c10
test_c11
test_c12_postgres

# ---- A15 must not report a record gone that was never written ----
# phase_upgrade of scripts/acceptance.sh runs as it is, with stand-ins. MODE says
# what happens to the write made after the update: error, lost or ok.
a15() { # MODE: prints the result lines
	local a="$work/a15"
	rm -rf "$a"
	mkdir -p "$a/env/backups" "$a/logs" "$a/work"
	: >"$a/env/backups/hub-1.age"
	{
		cat <<'PRELUDE'
set -uo pipefail
RESULTS="$A/results" WORK="$A/work" LOGS="$A/logs" TEST_ENV_DIR="$A/env" TEST_ENV=t TEST_URL=http://x
HUB_ROOT="$ROOT"
info() { :; }
redact() { cat; }
register() { :; }
from_sources() { true; }
testenv_dc() { :; }
testenv_hub() { cat >/dev/null 2>&1; }
new_token() { echo t; }
curl() { echo "Zaznam z prvniho vydani"; }
testenv_sql() {
	case "$1" in
	*"INSERT INTO spaces(kind,slug,name) VALUES ('parents'"*)
		[ "$MODE" != error ] || return 1
		[ "$MODE" != ok ] || echo 1 >"$A/parents" ;;
	*"WHERE slug='parents'"*) cat "$A/parents" 2>/dev/null || echo 0 ;;
	*) echo 1 ;;
	esac
}
restore_done() { rm -f "$A/parents"; }
PRELUDE
		sed -n '/^emit() {/,/^}/p;/^assert() {/,/^}/p;/^same() {/p;/^baseline_digest() {/,/^}/p;/^schema_version_db() {/p;/^phase_upgrade() {/,/^}/p' "$ROOT/scripts/acceptance.sh"
		echo 'testenv_hub() { cat >/dev/null 2>&1; [ "$1" != restore ] || restore_done; }'
		echo phase_upgrade
	} >"$a/run.sh"
	A="$a" ROOT="$ROOT" MODE="$1" "$BASH" "$a/run.sh" </dev/null 2>/dev/null
}
a15_has() { printf '%s\n' "$1" | grep -qF "\"name\":\"$2\",\"status\":\"$3\"" && echo yes || echo no; }
written="the post-update write exists exactly once before the restore"
out="$(a15 ok)"
check "a15: the write is confirmed before the restore" yes "$(a15_has "$out" "$written" pass)"
check "a15: and reported gone after it" yes "$(a15_has "$out" "the write made after the update is gone" pass)"
out="$(a15 error)"
check "a15: a failed write fails A15" yes "$(a15_has "$out" "write after the update" fail)"
check "a15: a failed write proves no removal" no "$(a15_has "$out" "the write made after the update is gone" pass)"
out="$(a15 lost)"
check "a15: a write that left nothing fails A15" yes "$(a15_has "$out" "$written" fail)"
check "a15: a write that left nothing proves no removal" no "$(a15_has "$out" "the write made after the update is gone" pass)"
for name in "write after the update" "$written"; do
	check "a15: '$name' is required" 1 "$(grep -cxF "A15|$name" "$ROOT/scripts/acceptance.sh")"
done

# ---- the guided live test: the external client and the A12 test target ----
# The functions of scripts/live.sh run as they are. The answers of the person
# come on stdin; HUB is what the stand-in database says about the external call,
# STATE what it says about the task.
livefn() { # call, answers: prints what the guide says and the result lines
	local l="$work/live"
	rm -rf "$l"
	mkdir -p "$l/env/config"
	printf '[{"alias": "test", "entity_id": "%s"}]\n' "${ENTITY:-input_boolean.hub_test}" >"$l/env/config/entities.json"
	{
		cat <<'PRELUDE'
set -uo pipefail
. "$ROOT/scripts/hub.d/common.sh"
RESULTS="$L/results.jsonl" ENV_DIR="$L/env" INTERACTIVE=1 LOGIN_NAME=jana PUBLIC_URL=https://hub.example.test HUB_BASE_URL=http://127.0.0.1:1
info() { printf '%s\n' "$*"; }
running() { false; }
sql() {
	case "$1" in
	*"FROM memories"*) printf '%s' "${HUB:-}" ;;
	*"SELECT state FROM tasks"*) echo "${STATE:-}" ;;
	*"to_state = 'awaiting_approval'"*) case "${STATE:-}" in awaiting_approval | applying | verified | failed) echo 1 ;; esac ;;
	esac
}
PRELUDE
		sed -n '/^json_text() /p;/^emit() {/,/^}/p;/^# ---- A17 external client ----$/,/^# ---- A17 ----$/p;/^# ---- A12 ----$/,/^# ---- run ----$/p' "$ROOT/scripts/live.sh"
		echo "$1"
	} >"$l/run.sh"
	printf '%b' "$2" | L="$l" ROOT="$ROOT" "$BASH" "$l/run.sh" 2>&1
}
live_has() { printf '%s\n' "$1" | grep -qF "\"name\":\"$2\",\"status\":\"$3\"" && echo yes || echo no; }

ext="call of an external client from another network before the outage"
out="$(HUB=Claude livefn "external 'before the outage'" 'yes\n')"
check "live: external call proven and confirmed" yes "$(live_has "$out" "$ext" pass)"
check "live: the guide shows a one time value" yes "$(printf '%s' "$out" | grep -qE 'external-[0-9a-f]{12}' && echo yes || echo no)"
check "live: without the Hub record nothing is proven" yes "$(live_has "$(HUB="" livefn "external 'before the outage'" 'yes\n')" "$ext" not_run)"
check "live: a call from this computer does not pass by itself" yes "$(live_has "$(HUB=Claude livefn "external 'before the outage'" '\n')" "$ext" not_run)"
check "live: nor without a person" yes "$(live_has "$(HUB=Claude livefn "INTERACTIVE=0; external 'before the outage'" '')" "$ext" not_run)"
check "live: external step before and after the outage" "1 2" \
	"$(grep -c '^	external "before the outage"$' "$ROOT/scripts/live.sh") $(grep -c '^		external "after restoring"$' "$ROOT/scripts/live.sh")"

task=11111111-1111-4111-8111-111111111111
ready="2. Claude Code in Home Assistant returns a proposal"
approve="2a. the proposal can be approved"
deploy="2b. apply and verification in Home Assistant"
# prepared?, step 1 (result, version, note), task ID, proposal, deployment, steps 3 and 4
answers="yes\nv\nv1\n\n$task\nv\nv1\n\nyes\ns\ns\n"
out="$(STATE=verified livefn a12 "$answers")"
for name in "$ready" "$approve" "$deploy"; do
	check "live a12 verified: $name" yes "$(live_has "$out" "$name" verified)"
done
check "live a12: asks for the documented change" yes \
	"$(printf '%s' "$out" | grep -q 'In the automation for hub_test, move the time by five minutes' && ! printf '%s' "$out" | grep -q 'test light' && echo yes || echo no)"
check "live: the guide and the document ask the same" 1 "$(grep -c 'V automatizaci pro hub_test posuň čas o pět minut' "$ROOT/docs/home-assistant.md")"
out="$(STATE=manual_deploy_required livefn a12 "yes\nv\nv1\n\n$task\nv\nv1\n\ns\ns\n")"
check "live a12 manual: proposal judged alone" yes "$(live_has "$out" "$ready" verified)"
check "live a12 manual: cannot be approved" yes "$(live_has "$out" "$approve" failed)"
check "live a12 manual: not deployed" yes "$(live_has "$out" "$deploy" not_run)"
out="$(STATE=failed livefn a12 "$answers")"
check "live a12 failed: approval was offered" yes "$(live_has "$out" "$approve" verified)"
check "live a12 failed: deployment failed" yes "$(live_has "$out" "$deploy" failed)"
out="$(STATE=verified livefn a12 "yes\nv\nv1\n\n$task\nv\nv1\n\nno\ns\ns\n")"
check "live a12: HA does not show the change" yes "$(live_has "$out" "$deploy" failed)"
out="$(ENTITY=light.x STATE=verified livefn a12 's\ns\ns\ns\ns\n')"
check "live a12: test entity missing, HA steps not run" "yes no" \
	"$(live_has "$out" "$ready" not_run) $(printf '%s' "$out" | grep -q 'Create a task for Home Assistant' && echo yes || echo no)"
out="$(STATE=verified livefn a12 'no\ns\ns\n')"
check "live a12: automation not confirmed, HA steps not run" yes "$(live_has "$out" "$ready" not_run)"

# N53: the guide has its own step for every client and mode of the matrix.
out="$(livefn "INTERACTIVE=0; clients" '')"
rows=0
while IFS='|' read -r _ name _ _ modes _; do
	name="$(printf '%s' "$name" | sed 's/^ *//; s/ *$//')"
	modes="$(printf '%s' "$modes" | sed 's/^ *//; s/ *$//; s/, /,/g')"
	rows=$((rows + 1))
	IFS=',' read -r -a list <<<"$modes"
	for mode in "${list[@]}"; do
		for what in read write "task lookup"; do
			check "live matrix: $name, $mode: $what" yes "$(live_has "$out" "$name, $mode: $what" not_run)"
		done
	done
	check "live matrix: $name: revocation of one device" yes "$(live_has "$out" "$name: revoking a device" not_run)"
done <<<"$(grep -E '^\| [^|]*(\(iPhone\)|HA Assist)' "$ROOT/docs/compatibility.md")"
check "live matrix: rows of mobile clients and HA Assist found" yes "$([ "$rows" -ge 7 ] && echo yes || echo "no: $rows")"
for name in "Claude Code (Mac), CLI, personal token: write" "Claude Code (Mac), CLI, OAuth sign-in: read" \
	"Claude Code (Studio worker), worker: task claim" "Claude Code in HA (bridge), worker: result check"; do
	check "live matrix: $name" yes "$(live_has "$out" "$name" not_run)"
done
check "live matrix: without a terminal nothing but not_run, each with a reason" "0 0" \
	"$(printf '%s\n' "$out" | grep '"status"' | grep -cv '"status":"not_run"') $(printf '%s\n' "$out" | grep -c '"detail":""')"
first="ChatGPT dot (iPhone), chat: read"
second="ChatGPT dot (iPhone), chat: write"
out="$(livefn clients '\nv\nv9\nno trouble\nf\nv9\n\nu\nv9\nmissing\n')"
check "live matrix: Enter is not_run" yes "$(live_has "$out" "$first" not_run)"
check "live matrix: and says why" yes "$(printf '%s\n' "$out" | grep -F "\"name\":\"$first\"" | grep -q '"detail":"[^"]*skipped' && echo yes || echo no)"
check "live matrix: verified step keeps version and note" yes "$(printf '%s\n' "$out" | grep -F "\"name\":\"$second\",\"status\":\"verified\"" | grep -q 'v9 no trouble' && echo yes || echo no)"
check "live matrix: failed" yes "$(live_has "$out" "ChatGPT dot (iPhone), chat: task lookup" failed)"
check "live matrix: unsupported" yes "$(live_has "$out" "ChatGPT dot (iPhone), call: read" unsupported)"
check "live matrix: HA Assist does not write by design" yes "$(live_has "$out" "HA Assist, MCP client: write" unsupported)"
check "live matrix: the guide runs it" 1 "$(grep -c '^clients$' "$ROOT/scripts/live.sh")"

# N64: a worker is not an MCP client. What is recorded is what the question asks
# about: the guide is run as it is and every `connector-check record` is paired
# with the question printed before it.
spy='exec 9>&1
running() { true; }
dc() { local a="$*"; a="${a#*connector-check record }"; echo "REC $a" >&9; }'
all_ok="$(printf 'v\\nv1\\n\\n%.0s' {1..90})"
out="$(STATE=verified livefn "$spy
a12
clients" "yes\nv\nv1\n\n$task\nv\nv1\n\nyes\n$all_ok")"
# asked CAPABILITY: what the question of that function has to contain.
asked() {
	case "$1" in
	task_create) echo "Create a task for Home Assistant" ;;
	task_claim) echo "the worker claimed it" ;;
	propose) echo "proposal" ;;
	result_check) echo "Look up that task in the web administration" ;;
	memory_search) echo "test colour|publishing|summary" ;;
	memory_save) echo "Save a note to my private memory" ;;
	task_get) echo "How did my last task" ;;
	device_revoke) echo "revoke only this client's connection" ;;
	*) echo "unknown function" ;;
	esac
}
question="" records=0 wrong="" workers=""
while IFS= read -r line; do
	case "$line" in
	"-- "*) question="" ;;
	"REC "*)
		records=$((records + 1))
		cap="${line#*--capability }"
		cap="${cap%% *}"
		client="${line#REC --client }"
		client="${client%% *}"
		case "$line" in
		*"--status unsupported"*"the voice account may only read"*) ;;
		*) printf '%s' "$question" | grep -qE "$(asked "$cap")" || wrong="$wrong $client:$cap" ;;
		esac
		case "$line" in *"--mode worker "*) workers="$workers$client:$cap
" ;; esac
		;;
	*) question="$question $line" ;;
	esac
done <<<"$out"
check "n64: every step was recorded" 49 "$records"
check "n64: the question asks about the recorded function" "" "$wrong"
check "n64: a worker records only what a worker does" \
	"claude-code-ha:propose claude-code-ha:result_check claude-code-ha:task_claim claude-code-studio:propose claude-code-studio:result_check claude-code-studio:task_claim " \
	"$(printf '%s' "$workers" | LC_ALL=C sort -u | tr '\n' ' ')"

# The workers have their own table in the document.
while IFS='|' read -r _ name _ _ _ _; do
	name="$(printf '%s' "$name" | sed 's/^ *//; s/ *$//')"
	for what in "task claim" "proposal submission" "result check"; do
		check "n64 matrix: $name: $what" yes "$(printf '%s\n' "$out" | grep -qF "$name, worker: $what" && echo yes || echo no)"
	done
done <<<"$(sed -n '/^## Workers$/,/^## ChatGPT dot/p' "$ROOT/docs/compatibility.md" | grep -E '^\| Claude Code')"
check "n64: the document has both workers apart from the clients" "2 0" \
	"$(sed -n '/^## Workers$/,/^## ChatGPT dot/p' "$ROOT/docs/compatibility.md" | grep -cE '^\| Claude Code') $(sed -n '1,/^## Workers$/p' "$ROOT/docs/compatibility.md" | grep -cE '^\|.*\| worker \|')"

# ---- N66: an interrupted guide never ends as a success and misses no step ----
# The whole scripts/live.sh runs, with its own finish and traps; only what needs
# Docker is replaced and a terminal is assumed.
n66="$work/n66"
mkdir -p "$n66/scripts/hub.d" "$n66/env/config"
printf '[{"entity_id": "input_boolean.hub_test"}]\n' >"$n66/env/config/entities.json"
sed 's/^\[ -t 0 \] && \[ -t 1 \] && INTERACTIVE=1$/INTERACTIVE=1/' "$ROOT/scripts/live.sh" >"$n66/scripts/live.sh"
cat >"$n66/scripts/hub.d/testenv.sh" <<'STUBS'
HUB_ROOT="$REAL"
. "$REAL/scripts/hub.d/testenv.sh"
select_env() { ENV_NAME=t ENV_DIR="$N66/env" HUB_BASE_URL=http://127.0.0.1:1; }
env_get() { [ "$1" != HUB_PUBLIC_URL ] || echo "${TUNNEL:+https://hub.example.test}"; }
profile_on() { [ -n "${TUNNEL:-}" ]; }
build_info() { BUILD_VERSION=t BUILD_REVISION=t BUILD_TIME=t; }
dc() { case "$*" in *"ps -q"*) echo cid ;; *"connector-check record"*) echo "$*" >>"$N66/recorded" ;; esac; }
sql() {
	case "$1" in
	*"SELECT state FROM tasks"*) echo verified ;;
	*"to_state = 'awaiting_approval'"*) echo 1 ;;
	*"SELECT to_char"*) echo "2026-01-01 00:00:00" ;;
	esac
}
test_binaries() { printf '#!/bin/sh\n' >"$1/hubtest" && chmod 755 "$1/hubtest"; }
STUBS
# guide NAME SIGNAL MARKER ANSWERS: run the guide; with a SIGNAL, send it once
# MARKER is on the screen. Sets $guide_rc and $guide_dir.
guide() {
	local d="$n66/$1" i=0 pid
	mkdir -p "$d"
	mkfifo "$d/in"
	rm -f "$n66/recorded"
	set -m # a background job would otherwise ignore INT
	{
		N66="$n66" REAL="$ROOT" HUB_ROOT="$n66" HUB_RESULTS_DIR="$d" HUBTEST_ACCOUNT=jana HUBTEST_PASSWORD=x \
			"$BASH" "$n66/scripts/live.sh" <"$d/in" >"$d/out" 2>&1 &
	} 2>/dev/null # job control complains without a terminal
	pid=$!
	set +m
	exec 7>"$d/in"
	printf '%b' "$4" >&7
	if [ -n "$2" ]; then
		while ! grep -qF -- "$3" "$d/out" && [ "$i" -lt 200 ]; do
			sleep 0.1
			i=$((i + 1))
		done
		check "n66 $1: the guide got to the step" yes "$(grep -qF -- "$3" "$d/out" && echo yes || echo no)"
		sleep 0.3
		kill "-$2" "$pid"
		sleep 1
	fi
	exec 7>&-
	wait "$pid"
	guide_rc=$?
	guide_dir="$(echo "$d"/live-*)"
}
# steps: "ID|name" of every result line of the last run.
steps() { sed -n 's/^{"id":"\([^"]*\)","name":"\([^"]*\)".*/\1|\2/p' "$guide_dir/results.jsonl" | LC_ALL=C sort; }
# interrupted NAME SIGNAL MARKER ANSWERS ANSWERED
interrupted() {
	guide "$1" "$2" "$3" "$4"
	check "n66 $1: exit status" 130 "$guide_rc"
	check "n66 $1: no step is listed twice" "" "$(steps | uniq -d)"
	check "n66 $1: no step of the full run is missing" "" "$(LC_ALL=C comm -23 "$n66/full.steps" <(steps))"
	check "n66 $1: the missing ones say why" yes "$(grep -q '"status":"not_run","detail":"the guide was interrupted"' "$guide_dir/results.jsonl" && echo yes || echo no)"
	check "n66 $1: the summary has them all" "$(steps | wc -l | tr -d ' ')" "$(grep -cE '^\| (A12|A17|M4) ' "$guide_dir/summary.md")"
	check "n66 $1: the Hub got only what was answered" "$5" "$(cat "$n66/recorded" 2>/dev/null | wc -l | tr -d ' ')"
}
to_a12="yes\nv\nv1\n\n$task\nv\nv1\n\nyes\n"
guide full "" "" "$to_a12$all_ok"
check "n66: a complete run without a failure" 0 "$guide_rc"
check "n66: and nothing is marked interrupted" 0 "$(grep -c 'interrupted' "$guide_dir/results.jsonl")"
steps >"$n66/full.steps"
guide failure "" "" "${to_a12}f\nv1\n\n$all_ok"
check "n66: a complete run with one failure" 1 "$guide_rc"
check "n66: exactly one failure" 1 "$(grep -c '"status":"failed"' "$guide_dir/results.jsonl")"
interrupted before-a12 INT "1. ChatGPT dot on the iPhone" "yes\n" 0
interrupted in-a12 INT "3. Claude on the iPhone" "yes\nv\nv1\n\n\nv\nv1\n\n" 2
interrupted in-m4 TERM "ChatGPT dot (iPhone), chat: task lookup" "${to_a12}v\nv1\n\nv\nv1\n\nv\nv1\n\nv\nv1\n\n" 6
interrupted hangup HUP "1. ChatGPT dot on the iPhone" "yes\n" 0
# With the tunnel on the interruption comes before A12, inside A17.
TUNNEL=1 guide in-a17 INT "call of an external client from another network before the outage" ""
check "n66 a17: exit status" 130 "$guide_rc"
check "n66 a17: no step is listed twice" "" "$(steps | uniq -d)"
for name in "call of an external client from another network before the outage" "call of an external client from another network after restoring" \
	"after the tunnel stops remote access is unavailable" "after the tunnel is restored remote access works again"; do
	check "n66 a17: $name" 1 "$(grep -cF "\"name\":\"$name\",\"status\":\"not_run\"" "$guide_dir/results.jsonl")"
done
check "n66 a17: the matrix is listed too" 0 "$(LC_ALL=C comm -23 <(grep '^M4|' "$n66/full.steps") <(steps) | wc -l | tr -d ' ')"
# A part that ran to its end is not filled in again: the refused tunnel stop.
TUNNEL=1 guide after-a17 INT "1. ChatGPT dot on the iPhone" "\nno\n\nyes\n"
check "n66 a17 done: a skipped stop is not called interrupted" 0 "$(grep '"id":"A17"' "$guide_dir/results.jsonl" | grep -c 'interrupted')"

# The company queue worker must be down while company data is being replaced
# (it could write into data that may still be thrown away), and it goes away with
# the company part, together with its token.
test_work_worker() {
	WORK=1 restore ww-restore --work
	before "work replace: company worker stopped first" 'rm --stop --force.*work-worker' 'backup restore'
	WORK=1 scenario ww-off 'cmd_work disable'
	has "work disable: worker removed" 'rm --stop --force.*work-worker'
	has "work disable: its token removed" 'docker volume rm --force familyhub-t_work-node'
}
test_work_worker

# ---- Round 4, N47: two builds of one version, each installation runs its own ----
# One Docker for both: $DOCKER/TAG holds the build label of that tag, an archive
# is the line "TAG LABEL".
cat >"$work/tags.sh" <<'STUBS'
ROOT="$SRC"
for f in common install ops journal update mcp apps; do . "$SRC/scripts/hub.d/$f.sh"; done
ROOT="$BUNDLE"
sx() { SX_ROOT="$ENV_DIR/settings" /bin/sh -c "$SX_SCRIPT" sx "$@"; }
docker_arch() { echo arm64; }
chown_runtime() { :; }
docker() {
	case "$1 $2" in
	"image inspect") cat "$DOCKER/${!#}" 2>/dev/null ;;
	"load -i")
		local tag label
		read -r tag label <"$3"
		echo "$label" >"$DOCKER/$tag"
		;;
	esac
}
# A start runs whatever the tag holds; a missing one cannot be pulled anywhere.
dc() {
	case "$1 $*" in
	"up "*) cat "$DOCKER/$HUB_IMAGE" >"$ENV_DIR/ran" 2>/dev/null || { echo "pull access denied for $HUB_IMAGE" >&2; return 1; } ;;
	"ps "*) echo cid ;;
	"port "*) echo 127.0.0.1:8470 ;;
	esac
}
STUBS
n47="$work/n47"
mkdir -p "$n47/docker"
for b in aaa bbb; do
	mkdir -p "$n47/$b/compose" "$n47/$b/config" "$n47/$b/images" "$n47/hub/$b/secrets"
	echo 1.0.0 >"$n47/$b/VERSION"
	echo $b >"$n47/$b/BUILD_ID"
	echo 1 >"$n47/$b/SCHEMA"
	: >"$n47/$b/compose/compose.yaml"
	ref="$(run "$h" /x "image_ref '$n47/$b' 1.0.0")" || ref=familyhub:1.0.0
	echo "$ref $b" >"$n47/$b/images/familyhub-arm64.tar.gz"
	: >"$n47/hub/$b/env"
done
# in_env ENV BUNDLE CODE: ./hub from BUNDLE on the installation ENV.
in_env() {
	out="$(HOME="$n47" HUB_HOME="$n47/hub" SRC="$ROOT" BUNDLE="$n47/$2" DOCKER="$n47/docker" "$BASH" -c \
		". '$work/tags.sh'; set -euo pipefail; ENV_NAME=$1; ENV_DIR='$n47/hub/$1'; $3" 2>&1)"
}
ran() { cat "$n47/hub/$1/ran" 2>/dev/null; rm -f "$n47/hub/$1/ran"; }
for b in aaa bbb; do
	in_env $b $b 'copy_release "$ROOT" 1.0.0; echo 1.0.0 >"$ENV_DIR/current"; ensure_image 1.0.0 build'
	check "n47: installation $b" 0 "$?"
done
in_env aaa aaa 'load_env; cmd_start'
check "n47: start runs the own build" "0 aaa" "$? $(ran aaa)"
in_env bbb bbb 'load_env; cmd_start'
check "n47: the other installation starts its build" "0 bbb" "$? $(ran bbb)"
in_env aaa aaa 'load_env; cmd_work enable'
check "n47: work enable runs the own build after another install" "0 aaa" "$? $(ran aaa)"
in_env bbb bbb 'load_env; cmd_work enable'
check "n47: the other installation runs its build" "0 bbb" "$? $(ran bbb)"
for code in 'cmd_work enable' 'restart_services' 'dc_up --force-recreate public cloudflared'; do
	rm -f "$n47"/docker/*
	in_env aaa aaa "load_env; $code"
	check "n47: $code brings a missing image back" "0 aaa" "$? $(ran aaa)"
done
rm -f "$n47"/docker/*
in_env aaa bbb 'load_env; cmd_work enable'
check "n47: without its bundle the start fails" 1 "$?"
check "n47: and says where the image comes from" yes "$(printf '%s' "$out" | grep -q 'z balíčku verze 1.0.0' && echo yes || echo "no: $out")"
check "n47: nothing of the other build ran" "" "$(ran aaa)"
in_env aaa bbb 'load_env; dc_up --wait postgres'
check "n47: the database starts without the hub image" no "$(printf '%s' "$out" | grep -q 'z balíčku' && echo yes || echo no)"
# Sources of the same version must not build under the tag of a bundle's build.
mkdir -p "$n47/src"
: >"$n47/src/go.mod"
echo 1.0.0 >"$n47/src/VERSION"
rm -f "$n47"/docker/*
in_env aaa src 'docker() { case "$1" in image) return 1 ;; *) echo "BUILT $*" ;; esac; }; load_env; ensure_image 1.0.0'
check "n47: sources never build the image of a bundle" "1 no" "$? $(printf '%s' "$out" | grep -q BUILT && echo yes || echo no)"
check "n47: the builder tags the archive like ./hub looks for it" 1 \
	"$(grep -c 'image_ref "\$stage" "\$version"' "$ROOT/scripts/build-release.sh")"

# ---- Round 4, N46: the previous release is never overwritten by an update ----
snap() { (cd "$1" && find . -type f -exec cksum {} + | LC_ALL=C sort); }
# prepare PREVIOUS_BUILD BUNDLE_BUILD: as after a rollback, 1.2.0 is the previous
# release and the bundle carries that number again.
cat >"$work/n46.sh" <<'STUBS'
prepare() {
	local p="$ENV_DIR/releases/1.2.0"
	echo 1.2.0 >"$ENV_DIR/previous"
	mkdir -p "$p/config" "$FIXTURE/root/compose" "$FIXTURE/root/config"
	echo kept >"$p/compose/compose.yaml"
	echo kept >"$p/archive-source"
	echo kept >"$p/image.tar.gz"
	(cd "$p" && sha_sum image.tar.gz >image.sha256)
	echo "$ENV_DIR/backups/older.age" >"$p/preupdate-backup"
	echo "$ENV_DIR/backups/work-older.age" >"$p/preupdate-backup-work"
	[ -z "$1" ] || echo "$1" >"$p/BUILD_ID"
	echo incoming >"$FIXTURE/root/compose/compose.yaml"
	echo 2 >"$FIXTURE/root/SCHEMA"
	[ -z "$2" ] || echo "$2" >"$FIXTURE/root/BUILD_ID"
	(cd "$p" && find . -type f -exec cksum {} + | LC_ALL=C sort) >"$FIXTURE/before"
}
unset -f copy_release
. "$SRC/scripts/hub.d/install.sh"
ensure_image() { :; }
image_matches() { :; }
STUBS
for builds in "one two" "one " " two" " "; do
	n="n46-other-$(printf '%s' "$builds" | tr ' ' _)"
	scenario "$n" ". '$work/n46.sh'; prepare '${builds% *}' '${builds#* }'; cmd_update 1.2.0"
	check "$n: refused" 1 "$status"
	check "$n: says what to do" yes "$(grep -q './hub rollback' "$work/$n/out" && echo yes || echo "no: $(cat "$work/$n/out")")"
	hasnt "$n: no image loaded" 'docker load'
	hasnt "$n: nothing stopped" ' rm --stop'
	check "$n: previous release untouched" "$(cat "$work/$n/before")" "$(snap "$E/releases/1.2.0")"
	current_is "$n: current" 1.1.0
done
for how in FAIL KILL; do
	n="n46-same-$how"
	if [ $how = FAIL ]; then
		WORK=1 FAIL="[verify.yaml] up" scenario "$n" ". '$work/n46.sh'; prepare one one; cmd_update 1.2.0"
	else
		WORK=1 KILL="[verify.yaml] up" scenario "$n" ". '$work/n46.sh'; prepare one one; cmd_update 1.2.0"
	fi
	has "$n: the update was tried" '\[verify.yaml\] up'
	[ $how = FAIL ] || again recover_pending
	check "$n: previous release is byte for byte the same" "$(cat "$work/$n/before")" "$(snap "$E/releases/1.2.0")"
	check "$n: previous" 1.2.0 "$(cat "$E/previous")"
	current_is "$n: current" 1.1.0
done
WORK=1 scenario n46-same-ok ". '$work/n46.sh'; prepare one one; cmd_update 1.2.0"
check "n46: the same build of the previous release may return" "0 1.2.0" "$status $(cat "$E/current")"
check "n46: its files are not rewritten" kept "$(cat "$E/releases/1.2.0/compose/compose.yaml")"
check "n46: confirmed update records its backups" "$E/backups/preupdate.age $E/backups/work-preupdate.age" \
	"$(cat "$E/releases/1.2.0/preupdate-backup") $(cat "$E/releases/1.2.0/preupdate-backup-work")"
KILL="DROP DATABASE IF EXISTS hub_prev" scenario n46-commit-kill 'cmd_update 1.2.0'
again recover_pending
check "n46: recovery of a confirmed update records the backup" "$E/backups/preupdate.age none" \
	"$(cat "$E/releases/1.2.0/preupdate-backup" 2>/dev/null) $(cat "$E/releases/1.2.0/preupdate-backup-work" 2>/dev/null || echo none)"

# ---- Round 4, N48: the certificate, its key and the address change together ----
# served DIR: what the API would start with.
served() { echo "$(setting "$1" HUB_BASE_URL) $(active "$1" HUB_TLS_CERT_FILE) $(active "$1" HUB_TLS_KEY_FILE)"; }
# pair_start DIR: a production installation with its own pair "a"; "b" is at hand.
pair_start() {
	local p
	install_fixture "$1"
	for p in a b; do
		echo "cert $p" >"$1/$p.crt"
		echo "key $p" >"$1/$p.key"
	done
	rerun "$1" BIND=0.0.0.0 HOSTNAME=hub.lan OWNER_NAME=adam "TLS_CERT=$1/a.crt" "TLS_KEY=$1/a.key"
}
# tls_files DIR: names in tls/.
tls_files() { (cd "$1/hub/prod/tls" && find . -type f | LC_ALL=C sort | tr '\n' ' '); }
d="$work/n48"
pair_start "$d"
old="https://hub.lan:8470 cert a key a"
check "n48: first own certificate" "$old" "$(served "$d/hub/prod")"
files="$(tls_files "$d")"
printf '%s\n' HOSTNAME=new.lan "TLS_CERT=$d/a.crt" "TLS_KEY=$d/b.key" >"$d/answers"
install_run "$d" prod 0 "--answers '$d/answers'"
check "n48: a key of another certificate is refused" 1 "$?"
check "n48: refusal says why" yes "$(grep -q 'nepatří' "$d/out" && echo yes || echo "no: $(cat "$d/out")")"
check "n48: refused pair changes nothing" "$old" "$(served "$d/hub/prod")"
check "n48: refused pair leaves no files" "$files" "$(tls_files "$d")"
printf '%s\n' HOSTNAME=new.lan "TLS_CERT=$d/b.crt" "TLS_KEY=$d/b.key" >"$d/answers"
CP_FAIL='*/tls/*.key' install_run "$d" prod 0 "--answers '$d/answers'"
check "n48: a key that cannot be written fails" 1 "$?"
check "n48: and the old pair stays" "$old" "$(served "$d/hub/prod")"
install_run "$d" prod 0 "--answers '$d/answers'"
check "n48: the repeated command succeeds" "0 https://new.lan:8470 cert b key b" "$? $(served "$d/hub/prod")"
check "n48: only the active pair remains" 2 "$(tls_files "$d" | wc -w | tr -d ' ')"
check "n48: the key is private" "-rw-------" "$(f="$(setting "$d/hub/prod" HUB_TLS_KEY_FILE)"; ls -l "$d/hub/prod/tls/${f##*/}" | cut -c1-10)"

# Killed after every single step of the change.
# n48_loop NAME NEW answers...
n48_loop() {
	local name="$1" new="$2" k=1 st=137 d="$work/n48-$1" seen
	shift 2
	while [ "$st" != 0 ] && [ "$k" -le 60 ]; do
		pair_start "$d"
		[ "$name" != ca-renew ] || rerun "$d" TLS_CERT=ca HOSTNAME=hub.lan
		seen="$(served "$d/hub/prod")"
		printf '%s\n' "$@" >"$d/answers"
		sed "s#@#$d#g" "$d/answers" >"$d/answers.new" && command mv "$d/answers.new" "$d/answers"
		install_run "$d" prod "$k" "--answers '$d/answers'" 2>/dev/null
		st=$?
		case "$(served "$d/hub/prod")" in
		"$seen" | "$new") ;;
		*) check "n48 $name, tick $k: a working set is served" "$seen | $new" "$(served "$d/hub/prod")" ;;
		esac
		install_run "$d" prod 0 "--answers '$d/answers'"
		check "n48 $name, tick $k: repeated run" "0 $new" "$? $(served "$d/hub/prod")"
		k=$((k + 1))
	done
	check "n48 $name: interruption points tried" yes "$([ "$k" -gt 5 ] && [ "$st" = 0 ] && echo yes || echo "$k $st")"
}
# The three changes are independent, so they run side by side.
pids=""
(failed=0; n48_loop own "https://new.lan:8470 cert b key b" HOSTNAME=new.lan TLS_CERT=@/b.crt TLS_KEY=@/b.key; exit "$failed") &
pids="$!"
(failed=0; n48_loop to-ca "https://new.lan:8470 leaf-new.lan leaf-new.lan" HOSTNAME=new.lan TLS_CERT=ca; exit "$failed") &
pids="$pids $!"
# A certificate of the local CA is recognised also after a cut off renewal.
(failed=0; n48_loop ca-renew "https://new.lan:8470 leaf-new.lan leaf-new.lan" HOSTNAME=new.lan; exit "$failed") &
for pid in $pids $!; do wait "$pid" || failed=1; done

# A restore into another installation serves the certificate of the backup.
# restored_pair SAME TARGET_TLS FILES...: the served certificate and key, and
# whether the prepared files pass the check.
restored_pair() {
	local d="$work/pair" same="$1" tls="$2" sum
	shift 2
	rm -rf "$d"
	mkdir -p "$d/old/tls" "$d/old/secrets" "$d/tmp"
	: >"$d/old/env"
	[ -z "$tls" ] || printf "HUB_TLS_CERT_FILE='/etc/familyhub-tls/own-here.crt'\nHUB_TLS_KEY_FILE='/etc/familyhub-tls/own-here.key'\n" >"$d/old/env"
	local f
	for f in "$@"; do echo here >"$d/old/tls/$f"; done
	echo here >"$d/old/secrets/secret_key"
	sum="$(run "$h" /x 'echo back | sha_sum' | cut -d' ' -f1)"
	cat >"$d/code" <<CODE
. '$ROOT/scripts/hub.d/data.sh'
ENV_DIR='$d'
s="\$(staging_of family)"
mkdir -p "\$s/out/tls" "\$s/out/secrets"
echo back >"\$s/out/tls/ca-back.crt"
echo back >"\$s/out/tls/ca-back.key"
echo back >"\$s/out/secrets/secret_key"
printf "HUB_TLS_CERT_FILE='/etc/familyhub-tls/ca-back.crt'\nHUB_TLS_KEY_FILE='/etc/familyhub-tls/ca-back.key'\n" >"\$s/out/env"
for n in tls/ca-back.crt tls/ca-back.key secrets/secret_key; do
	printf '{"name": "files/%s", "size": 5, "sha256": "$sum"}\n' "\$n"
done >"\$s/manifest.json"
command cp -Rp '$d/old' '$d/new'
SAME_INSTALLATION=$same
(ENV_DIR='$d/new' && apply_restored_files family "\$s")
for k in HUB_TLS_CERT_FILE HUB_TLS_KEY_FILE; do
	f="\$(ENV_DIR='$d/new' && env_get \$k)"
	if [ -n "\$f" ]; then printf '%s ' "\$(cat "$d/new/tls/\${f##*/}")"; else printf 'off '; fi
done
check_prepared '$d/new' '$d/old' family && echo ok
CODE
	run "$h" /x ". '$d/code'"
}
check "n48: another installation serves the backup's pair" "back back ok" "$(restored_pair 0 on own-here.crt own-here.key)"
check "n48: the same installation keeps its pair" "here here ok" "$(restored_pair 1 on own-here.crt own-here.key)"
check "n48: a lost key takes the backup's pair" "back back ok" "$(restored_pair 1 on own-here.crt)"
check "n48: plain HTTP stays plain" "off off ok" "$(restored_pair 0 "")"

# The doctor looks at the certificate that is really served.
d="$work/n48-doctor"
mkdir -p "$d/tls"
printf "HUB_TLS_CERT_FILE='/etc/familyhub-tls/own-1.crt'\nHUB_TLS_KEY_FILE='/etc/familyhub-tls/own-1.key'\n" >"$d/env"
: >"$d/tls/own-1.crt"
: >"$d/tls/own-1.key"
doctor_tls() { run "$h" /x ". '$ROOT/scripts/hub.d/doctor.sh'; ENV_DIR='$d'; HUB_BIND=0.0.0.0; DOCTOR_ERRORS=0; DOCTOR_WARNINGS=0; openssl() { :; }; check_tls"; }
check "n48: doctor finds the named certificate" no "$(doctor_tls | grep -q chybí && echo yes || echo no)"
# N62: an ending certificate or CA comes with the way out.
doctor_old() { # certificate name, pattern of the files openssl finds ending
	printf "HUB_TLS_CERT_FILE='/etc/familyhub-tls/$1.crt'\nHUB_TLS_KEY_FILE='/etc/familyhub-tls/$1.key'\n" >"$d/env"
	: >"$d/tls/$1.crt"
	: >"$d/tls/$1.key"
	mkdir -p "$d/ca"
	: >"$d/ca/ca.crt"
	run "$h" /x ". '$ROOT/scripts/hub.d/doctor.sh'; ENV_NAME=prod; ENV_DIR='$d'; HUB_BIND=0.0.0.0; DOCTOR_ERRORS=0; DOCTOR_WARNINGS=0; openssl() { case \"\$3\" in $2) return 1 ;; esac; }; check_tls"
}
out="$(doctor_old ca-1 '*/tls/*')"
says "n62: doctor, local certificate" './hub install --prod --env prod.*ca'
out="$(doctor_old own-2 '*/tls/*')"
says "n62: doctor, own certificate" './hub install --prod --env prod.*nov'
out="$(doctor_old ca-1 '*/ca/*')"
says "n62: doctor, ending CA" 'CHYBA.*CA.*docs/operations.md'
rm -rf "$d/ca" "$d/tls/ca-1.crt" "$d/tls/ca-1.key" "$d/tls/own-2.crt" "$d/tls/own-2.key"
printf "HUB_TLS_CERT_FILE='/etc/familyhub-tls/own-1.crt'\nHUB_TLS_KEY_FILE='/etc/familyhub-tls/own-1.key'\n" >"$d/env"
rm "$d/tls/own-1.key"
check "n48: doctor misses the key" yes "$(doctor_tls | grep -q chybí && echo yes || echo no)"

# ---- N59: a scheduler never keeps serving files that were replaced by name ----
d="$work/n59"
mkdir -p "$d/env/secrets" "$d/env/config" "$d/rel/compose"
for f in env secrets/ha_token secrets/oidc_client_secret secrets/work_secret_key; do echo one >"$d/env/$f"; done
echo 1.0.0 >"$d/rel/VERSION"
: >"$d/rel/compose/backup.sh"
# mounted VAR: the fingerprint Compose sees.
mounted() { run "$h" /x "ENV_NAME=t; ENV_DIR='$d/env'; REL_DIR='$d/rel'; docker() { echo \"\${$1:-}\"; }; dc ps"; }
# changes VAR FILE: replacing FILE the way env_set does changes VAR.
changes() {
	local before
	before="$(mounted "$1")"
	echo two >"$d/env/$2.new" && mv "$d/env/$2.new" "$d/env/$2"
	[ -n "$before" ] && [ "$before" != "$(mounted "$1")" ] && echo yes || echo no
	echo one >"$d/env/$2"
}
check "n59: scheduler sees a changed env" yes "$(changes HUB_BACKUP_SHA env)"
check "n59: company scheduler sees a changed key" yes "$(changes HUB_WORK_BACKUP_SHA secrets/work_secret_key)"
check "n59: adapter sees a changed HA token" yes "$(changes HUB_HA_TOKEN_SHA secrets/ha_token)"
check "n59: interfaces see a changed OIDC secret" yes "$(changes HUB_OIDC_SECRET_SHA secrets/oidc_client_secret)"
check "n59: env does not restart the adapter" no "$(changes HUB_HA_TOKEN_SHA env)"
for v in HUB_BACKUP_SHA:1 HUB_WORK_BACKUP_SHA:1 HUB_OIDC_SECRET_SHA:2; do
	check "n59: compose.yaml labels ${v%:*}" "${v#*:}" "$(grep -c "\${${v%:*}:-}" "$ROOT/compose/compose.yaml")"
done
# A change followed by "up" of other services only still reaches the schedulers.
refresh() { # RUNNING services, dc_up arguments
	: >"$d/log"
	run "$h" /x "RUNNING=' $1 '; dc() { echo \"\$*\" >>'$d/log'; case \"\$*\" in 'ps -q --status running '*) case \"\$RUNNING\" in *\" \${!#} \"*) echo cid ;; esac ;; esac; }; dc_up $2" >/dev/null
	grep '^up -d --no-deps' "$d/log" | tr '\n' ';'
}
check "n59: up of another service refreshes the running scheduler" "up -d --no-deps scheduler;" "$(refresh scheduler public)"
check "n59: a stopped scheduler is not started" "" "$(refresh "" public)"
check "n59: database start leaves the schedulers alone" "" "$(refresh "scheduler work-scheduler" "--wait postgres")"

# A backup without a file its settings name is not confirmed.
referenced() { # files present in tls/ : prints rc, hubd runs, confirmations
	local b="$work/n59-ref" f rc
	rm -rf "$b"
	mkdir -p "$b/envsrc/tls" "$b/envsrc/secrets" "$b/backups" "$b/bin"
	printf "HUB_TLS_CERT_FILE='/etc/familyhub-tls/own-2.crt'\nHUB_TLS_KEY_FILE='/etc/familyhub-tls/own-2.key'\n" >"$b/envsrc/env"
	for f in "$@"; do echo x >"$b/envsrc/tls/$f"; done
	printf '#!/bin/sh\ntouch %s/ran\nwhile [ $# -gt 0 ]; do [ "$1" != --out ] || echo x >"$2"; shift; done\n' "$b" >"$b/bin/hubd"
	chmod +x "$b/bin/hubd"
	sed -e "s#/envsrc#$b/envsrc#g" -e "s#^DIR=/backups#DIR=$b/backups#" "$ROOT/compose/backup.sh" >"$b/backup.sh"
	PATH="$b/bin:$PATH" HUB_BACKUP_RECIPIENT=age1x /bin/sh "$b/backup.sh" once hub >/dev/null 2>&1
	rc=$?
	echo "$rc $(exists "$b/ran") $(exists "$b/backups/last-success-hub")"
}
check "n59: complete pair is confirmed" "0 yes yes" "$(referenced own-2.crt own-2.key)"
check "n59: a replaced pair fails the backup" "1 no no" "$(referenced own-3.crt own-3.key)"
check "n59: a missing key fails the backup" "1 no no" "$(referenced own-2.crt)"

# A restore says which named pair the backup could not bring.
missing_pair() { # SAME_INSTALLATION, files of the backup's tls/
	local b="$work/n59-restore" same="$1" f
	shift
	rm -rf "$b"
	mkdir -p "$b/s/out/tls" "$b/env/tls" "$b/env/tmp"
	printf "HUB_TLS_CERT_FILE='/etc/familyhub-tls/own-1.crt'\nHUB_TLS_KEY_FILE='/etc/familyhub-tls/own-1.key'\n" >"$b/s/out/env"
	cp "$b/s/out/env" "$b/env/env"
	for f in "$@"; do echo x >"$b/s/out/tls/$f"; done
	[ "$same" = 0 ] || for f in own-1.crt own-1.key; do echo x >"$b/env/tls/$f"; done
	run "$h" /x ". '$ROOT/scripts/hub.d/data.sh'; ENV_DIR='$b/env'; SAME_INSTALLATION=$same; apply_restored_files family '$b/s' || echo FAILED"
}
case "$(missing_pair 0 own-1.crt)" in *Varování*own-1.key*) ;; *) check "n59: missing key is reported" warning silent ;; esac
case "$(missing_pair 0)" in *own-1.crt*own-1.key*) ;; *) check "n59: missing pair is reported" warning silent ;; esac
check "n59: complete pair restores quietly" "" "$(missing_pair 0 own-1.crt own-1.key)"
check "n59: a kept own pair needs no warning" "" "$(missing_pair 1)"

# ---- N61: names are unique and ordered; retention keeps what was just made ----
d="$work/n61"
mkdir -p "$d/envsrc" "$d/backups" "$d/bin"
# One second for every backup.
printf '#!/bin/sh\ncase "$*" in *%%Y*) echo 20260101T000000Z ;; *) echo 1767225600 ;; esac\n' >"$d/bin/date"
printf '#!/bin/sh\nwhile [ $# -gt 0 ]; do [ "$1" != --out ] || echo x >"$2"; shift; done\n' >"$d/bin/hubd"
chmod +x "$d/bin/date" "$d/bin/hubd"
sed -e "s#/envsrc#$d/envsrc#g" -e "s#^DIR=/backups#DIR=$d/backups#" "$ROOT/compose/backup.sh" >"$d/backup.sh"
once() { PATH="$d/bin:$PATH" HUB_BACKUP_RECIPIENT=age1x HUB_BACKUP_KEEP=1 /bin/sh "$d/backup.sh" once hub 2>&1; }
for i in 1 2 3; do
	out="$(once)"
	check "n61: backup $i exists after retention" yes "$(exists "$out")"
	read -r _ named <"$d/backups/last-success-hub"
	check "n61: backup $i is the last success" "${out##*/}" "$named"
	check "n61: backup $i sorts after the previous one" yes "$([[ "${out##*/}" > "${prev:-}" ]] && echo yes || echo no)"
	prev="${out##*/}"
	check "n61: retention keeps one after backup $i" 1 "$(find "$d/backups" -name '*.age' | wc -l | tr -d ' ')"
done
check "n61: no reservation is left" "" "$(find "$d/backups" -name '.lock-*')"
# Another run still holds its name: its finished archive is not pruned under it.
mkdir "$d/backups/.lock-hub-20250101T000000Z-000"
echo x >"$d/backups/hub-20250101T000000Z-000.age"
once >/dev/null
check "n61: an archive of a running backup stays" yes "$(exists "$d/backups/hub-20250101T000000Z-000.age")"
# A failed run confirms nothing and leaves no name behind.
printf '#!/bin/sh\nexit 1\n' >"$d/bin/hubd"
cp "$d/backups/last-success-hub" "$d/before"
rmdir "$d/backups/.lock-hub-20250101T000000Z-000"
once >/dev/null
check "n61: failed backup fails" 1 "$?"
check "n61: failed backup keeps the last success" "$(cat "$d/before")" "$(cat "$d/backups/last-success-hub")"
check "n61: failed backup leaves no reservation" "" "$(find "$d/backups" -name '.lock-*')"
# Nor does a run that reports success without producing the file.
printf '#!/bin/sh\nexit 0\n' >"$d/bin/hubd"
once >/dev/null
check "n61: a missing result fails" 1 "$?"
check "n61: a missing result is not confirmed" "$(cat "$d/before")" "$(cat "$d/backups/last-success-hub")"

# ---- Round 5, N57: one installation per project and Docker ----
# uninstall_run DIR KIND [--purge]: ./hub uninstall with the confirmation typed.
uninstall_run() {
	local d="$1" kind="$2"
	shift 2
	HOME="$d" HUB_HOME="$d/hub" SRC="$ROOT" FIXTURE="$d" KIND="$kind" "$BASH" -c \
		". '$work/inst.sh'; set -euo pipefail; ENV_DIR=\"\$E\"; cmd_uninstall $*" <<<"smazat $kind" >"$d/out" 2>&1
}
# holder STORE: the ID the reservation of the demo project carries.
holder() { cat "$1/familyhub-demo-owner" 2>/dev/null || echo none; }
own_id() { cat "$1/hub/demo/installation-id" 2>/dev/null || echo missing; }
docker_calls() { cat "$1/dc.log" 2>/dev/null | wc -l | tr -d ' '; }
test_n57() {
	local a="$work/n57/a" b="$work/n57/b" st st2 i won
	export DOCKER_STORE="$work/n57/docker"
	install_fixture "$a"
	install_fixture "$b"
	# Interrupted right after the database was started: A holds the project.
	KILL_DC=postgres install_run "$a" demo 0 2>/dev/null
	check "n57: interrupted installation" 137 "$?"
	check "n57: it holds the project" "$(own_id "$a")" "$(holder "$DOCKER_STORE")"
	install_run "$b" demo 0
	check "n57: a second installation is refused" 1 "$?"
	says_in "n57: and told why" "$b/out" "familyhub-demo-owner"
	check "n57: without touching Docker" 0 "$(docker_calls "$b")"
	check "n57: and without becoming an installation" no "$(exists "$b/hub/demo/env")"
	install_run "$a" demo 0
	check "n57: the interrupted one completes" 0 "$?"

	# A directory of an installation that does not hold this Docker's project,
	# as after a switch of the Docker context.
	DOCKER_STORE="$work/n57/other-docker" install_run "$b" demo 0
	check "n57: installation on another Docker" 0 "$?"
	for i in --purge ""; do
		: >"$b/dc.log"
		uninstall_run "$b" demo $i
		check "n57: foreign uninstall $i refused" 1 "$?"
		check "n57: foreign uninstall $i runs nothing" 0 "$(docker_calls "$b")"
		check "n57: foreign uninstall $i keeps its directory" yes "$(exists "$b/hub/demo/env")"
	done
	install_run "$b" demo 0
	check "n57: foreign repeated install refused" 1 "$?"
	check "n57: foreign repeated install runs nothing" 0 "$(docker_calls "$b")"
	check "n57: the holder keeps the project" "$(own_id "$a")" "$(holder "$DOCKER_STORE")"

	# After a rollback the older Compose file leaves volumes of the newer release.
	echo x >"$DOCKER_STORE/familyhub-demo_tunnel-status"
	echo x >"$DOCKER_STORE/familyhub-demo2_pgdata"
	rm -rf "$work/n57/purged"
	cp -R "$DOCKER_STORE" "$work/n57/purged"
	cp -R "$a" "$work/n57/gone"
	(DOCKER_STORE="$work/n57/purged" uninstall_run "$work/n57/gone" demo --purge)
	check "purge: volumes the installed release does not know go too" "0 familyhub-demo2_pgdata" "$? $(ls "$work/n57/purged")"
	uninstall_run "$a" demo
	check "uninstall keeps the volumes" yes "$(exists "$DOCKER_STORE/familyhub-demo_tunnel-status")"
	rm "$DOCKER_STORE/familyhub-demo_tunnel-status" "$DOCKER_STORE/familyhub-demo2_pgdata"
	uninstall_run "$a" demo
	check "n57: uninstall keeps the project" "0 $(own_id "$a")" "$? $(holder "$DOCKER_STORE")"

	# The reservation was removed by hand or by "docker volume prune --all".
	rm "$DOCKER_STORE/familyhub-demo-owner"
	install_run "$a" demo 0
	check "n57: a missing reservation is taken again" "0 $(own_id "$a")" "$? $(holder "$DOCKER_STORE")"
	rm "$DOCKER_STORE/familyhub-demo-owner"

	# A moved HUB_HOME keeps its ID.
	mkdir -p "$work/n57/moved"
	st="$(own_id "$a")"
	command mv "$a/hub" "$work/n57/moved/hub"
	: >"$work/n57/moved/dc.log"
	uninstall_run "$work/n57/moved" demo --purge
	check "n57: purge of a moved installation" 0 "$?"
	says_in "n57: purge removes the volumes" "$work/n57/moved/dc.log" "down --volumes"
	check "n57: then the reservation" none "$(holder "$DOCKER_STORE")"
	check "n57: and the directory" no "$(exists "$work/n57/moved/hub/demo")"

	# Docker that cannot tell is not a Docker without a reservation.
	DOCKER_BROKEN=1
	export DOCKER_BROKEN
	: >"$b/dc.log"
	uninstall_run "$b" demo --purge
	check "n57: unknown state, purge refused" 1 "$?"
	install_run "$b" demo 0
	check "n57: unknown state, install refused" 1 "$?"
	check "n57: unknown state, nothing run" "0 yes" "$(docker_calls "$b") $(exists "$b/hub/demo/env")"
	unset DOCKER_BROKEN

	# Started at the same moment: exactly one wins.
	for i in 1 2 3 4 5; do
		rm -rf "$DOCKER_STORE"
		install_fixture "$a"
		install_fixture "$b"
		install_run "$a" demo 0 &
		st=$!
		install_run "$b" demo 0 &
		st2=$!
		won=0
		! wait "$st" || won=$((won + 1))
		! wait "$st2" || won=$((won + 1))
		check "n57: concurrent installations, round $i" 1 "$won"
	done

	# A test environment that got no further than its reservation leaves nothing.
	mkdir -p "$work/n57/tests/hub/.testenvs/dev-x"
	echo abc >"$work/n57/tests/hub/.testenvs/dev-x/installation-id"
	echo abc >"$DOCKER_STORE/familyhub-dev-x-owner"
	HOME="$work/n57/tests" HUB_HOME="$work/n57/tests/hub" FIXTURE="$work/n57/tests" "$BASH" -c \
		"HUB_ROOT='$ROOT'; . '$ROOT/scripts/hub.d/testenv.sh'; . '$work/volumes.sh'; docker() { fake_volume \"\$@\"; }; testenv_destroy dev-x" >"$work/n57/out" 2>&1
	check "n57: test environment cleanup releases the project" "no no" \
		"$(exists "$DOCKER_STORE/familyhub-dev-x-owner") $(exists "$work/n57/tests/hub/.testenvs/dev-x")"
	unset DOCKER_STORE
}
test_n57

# ---- Round 5, N58: the checks of version and build also follow a recovery ----
# An update to build "one" of 1.2.0 was confirmed, the process died before the
# version was written. n58 NAME BUNDLE_BUILD runs "install" from a bundle.
n58() {
	scenario "$1" "
		mkdir -p \"\$ENV_DIR/journal\" \"\$FIXTURE/root\"
		echo 1.2.0 >\"\$FIXTURE/root/VERSION\"
		echo $2 >\"\$FIXTURE/root/BUILD_ID\"
		echo one >\"\$ENV_DIR/releases/1.2.0/BUILD_ID\"
		echo 999999999 >\"\$ENV_DIR/journal/pid\"
		echo update >\"\$ENV_DIR/journal/op\"
		echo commit >\"\$ENV_DIR/journal/phase\"
		echo 1.2.0 >\"\$ENV_DIR/journal/new_current\"
		echo 1.1.0 >\"\$ENV_DIR/journal/new_previous\"
		echo family >\"\$ENV_DIR/journal/realms\"
		env_set HUB_DEMO false
		ROOT=\"\$FIXTURE/root\"
		preflight() { :; }
		copy_release() { log copy_release; exit 0; }
		cmd_install prod"
}
n58 n58-other two
check "n58: another build after a recovery is refused" 1 "$status"
check "n58: and told why" yes "$(grep -q 'jiné sestavení' "$work/n58-other/out" && echo yes || echo "no: $(cat "$work/n58-other/out")")"
hasnt "n58: its files are not copied over the confirmed release" 'copy_release'
current_is "n58: the confirmed update stays" 1.2.0
n58 n58-same one
check "n58: the confirmed build continues" 0 "$status"
has "n58: and gets as far as its files" 'copy_release'

# ---- Round 5, N62: a certificate of the local CA is renewed for the same name ----
# The stand-in certificate says in its text whether it is expiring or expired.
test_n62() {
	local d="$work/n62" p="$work/n62/hub/prod" state ca before
	issue() { # state of the served certificate
		install_fixture "$d"
		install_run "$d" prod 0 "--answers '$d/answers'"
		f="$(setting "$p" HUB_TLS_CERT_FILE)"
		[ -z "$1" ] || echo "leaf-hub.lan $1" >"$p/tls/${f##*/}"
		before="$(setting "$p" HUB_TLS_CERT_FILE)"
		ca="$(cat "$p/ca/ca.crt")"
	}
	local f
	for state in expiring expired; do
		issue "$state"
		rerun "$d" ""
		check "n62 $state: repeated install" 0 "$?"
		check "n62 $state: new certificate, same name" "https://hub.lan:8470 leaf-hub.lan leaf-hub.lan" "$(served "$p")"
		check "n62 $state: under a new file name" yes "$([ "$before" != "$(setting "$p" HUB_TLS_CERT_FILE)" ] && echo yes)"
		check "n62 $state: the CA stays" "$ca" "$(cat "$p/ca/ca.crt")"
	done
	issue ""
	rerun "$d" ""
	check "n62 valid: kept" "0 $before" "$? $(setting "$p" HUB_TLS_CERT_FILE)"

	issue expired
	rerun "$d" TLS_CERT=ponechat
	check "n62 ponechat: kept as asked" "0 $before" "$? $(setting "$p" HUB_TLS_CERT_FILE)"
	says_in "n62 ponechat: but said" "$d/out" "vypršel"

	# The CA itself at its end: a new certificate under it would not help.
	issue expiring
	echo "ca-crt expiring" >"$p/ca/ca.crt"
	rerun "$d" ""
	check "n62 ca expiring: nothing reissued" "0 $before" "$? $(setting "$p" HUB_TLS_CERT_FILE)"
	says_in "n62 ca expiring: says what to do" "$d/out" "docs/operations.md"
	echo "ca-crt expired" >"$p/ca/ca.crt"
	rerun "$d" HOSTNAME=new.lan
	check "n62 ca expired: no certificate under it" "1 $before" "$? $(setting "$p" HUB_TLS_CERT_FILE)"

	# The owner's own certificate is only warned about.
	pair_start "$d"
	f="$(setting "$p" HUB_TLS_CERT_FILE)"
	echo "cert a expired" >"$p/tls/${f##*/}"
	rerun "$d" ""
	check "n62 own: kept" "0 $f" "$? $(setting "$p" HUB_TLS_CERT_FILE)"
	says_in "n62 own: warned" "$d/out" "vypršel"
}
test_n62

# An interruption while a test environment is being installed must still reach
# the exit trap of the caller, which writes the results and cleans up.
test_testenv_trap() {
	local d="$work/testenv-trap" own rc
	mkdir -p "$d/root"
	printf '#!/bin/sh\nkill -TERM "$PPID"\n' >"$d/root/hub"
	chmod +x "$d/root/hub"
	for own in 1 0; do
		HUB_HOME="$d/home" HUB_ROOT="$d/root" OWN="$own" SCRIPTS="$ROOT/scripts" /bin/bash -c '
			. "$SCRIPTS/hub.d/common.sh"; . "$SCRIPTS/hub.d/testenv.sh"
			testenv_cleanup() { echo cleanup; }
			free_port() { echo 20000; }
			if [ "$OWN" = 1 ]; then trap "echo caller" EXIT; trap "exit 130" INT TERM; fi
			testenv_new x' >"$d/out" 2>&1
		rc=$?
		check "testenv trap (own $own)" "130 $([ "$own" = 1 ] && echo caller || echo cleanup)" "$rc $(tail -n 1 "$d/out")"
	done
}
test_testenv_trap

# The wizard asks again right after an answer that would fail later.
test_wizard() {
	local d="$work/wizard" key value
	install_fixture "$d"
	printf '%s\n' 'můj počítač' 127.0.0.1 osm 99999 8470 Praha Europe/Prague google local \
		'Adam Novák' adam 'Adam Novák' homeassistant.local '' mozna ne mozna ne "$d" '' |
		HOME="$d" HUB_HOME="$d/hub" SRC="$ROOT" FIXTURE="$d" KIND=prod KILL_AT=0 \
			"$BASH" -c ". '$work/inst.sh'; set -euo pipefail; cmd_install prod" >"$d/out" 2>&1
	check "wizard: finishes" "0 done" "$? $(setting "$d/hub/prod" HUB_INSTALL)"
	check "wizard: owner created" yes "$([ -f "$d/owner" ] && echo yes || echo no)"
	check "wizard: address" http://127.0.0.1:8470 "$(setting "$d/hub/prod" HUB_BASE_URL)"
	check "wizard: every mistake explained" 10 "$(grep -cE '  (zadejte|neznámé|jen malá písmena|napište|to je složka)' "$d/out")"

	# An answers file is refused before anything runs, naming the line.
	install_fixture "$d"
	echo 'OWNER_NAME=Adam Novák' >>"$d/answers"
	install_run "$d" prod 0 "--answers '$d/answers'"
	check "wizard: bad answers file" "1 no" "$? $([ -f "$d/owner" ] && echo yes || echo no)"
	case "$(cat "$d/out")" in *"soubor s odpověďmi, OWNER_NAME: "*) ;; *) check "wizard: names the key" OWNER_NAME "$(cat "$d/out")" ;; esac
	case "$(cat "$d/out")" in *Spouštím*) check "wizard: stops first" stopped started ;; esac
	problem() { VALUE="$2" run "$h" /x ". '$ROOT/scripts/hub.d/install.sh'; ANSWERS=''; ENV_DIR='$d'; port_busy() { [ \"\$1\" = 9000 ]; }; answer_problem '$1' \"\$VALUE\""; }
	check "wizard: a tab in a name is refused" yes "$([ -n "$(problem OWNER_DISPLAY "$(printf 'a\tb')")" ] && echo yes || echo no)"
	# Docker publishes addresses, not names.
	install_fixture "$d"
	sed -i.bak 's/^BIND=.*/BIND=localhost/' "$d/answers"
	install_run "$d" prod 0 "--answers '$d/answers'"
	check "wizard: localhost is stored as an address" "0 127.0.0.1" "$? $(setting "$d/hub/prod" HUB_BIND)"
	# The address of a local Hub is the one it listens on.
	for value in "127.0.0.2 http://127.0.0.2:8470" "::1 http://[::1]:8470"; do
		install_fixture "$d"
		sed -i.bak "s/^BIND=.*/BIND=${value%% *}/" "$d/answers"
		install_run "$d" prod 0 "--answers '$d/answers'"
		check "wizard: address of ${value%% *}" "0 $value" "$? $(setting "$d/hub/prod" HUB_BIND) $(setting "$d/hub/prod" HUB_BASE_URL)"
	done
	# The own check reaches every listening address under the certificate's name.
	for value in "0.0.0.0 127.0.0.1" ":: [::1]" "fd00::5 [fd00::5]" "10.0.0.2 10.0.0.2"; do
		check "local_curl: ${value%% *}" "hub.lan:8470:${value#* }" \
			"$(run "$h" /x "ENV_DIR='$d'; HUB_BASE_URL=https://hub.lan:8470 HUB_PORT=8470 HUB_BIND=${value%% *}; curl() { while [ \$# -gt 0 ]; do [ \"\$1\" != --resolve ] || echo \"\$2\"; shift; done; }; local_curl /healthz")"
	done
	# A relative path for the recovery key is remembered as where it really is.
	install_fixture "$d"
	echo RECOVERY_KEY=kept/key.txt >>"$d/answers"
	(cd "$d" && install_run "$d" prod 0 "--answers '$d/answers'")
	check "wizard: relative recovery key" "0 yes" "$? $(case "$(setting "$d/hub/prod" HUB_RECOVERY_KEY_PATH)" in (/*/kept/key.txt) echo yes ;; (*) setting "$d/hub/prod" HUB_RECOVERY_KEY_PATH ;; esac)"
	# A time zone is the server's case sensitive name, whatever this disk thinks.
	if [ -f /usr/share/zoneinfo/Europe/Prague ]; then
		check "wizard: time zone in the wrong case" yes "$([ -n "$(problem TIMEZONE europe/prague)" ] && echo yes || echo no)"
		check "wizard: time zone as named" "" "$(problem TIMEZONE Europe/Prague)"
	fi

	while read -r key value; do
		check "wizard: accepts $key $value" "" "$(problem "$key" "$value")"
	done <<'GOOD'
BIND 192.168.1.10
BIND 0.0.0.0
BIND ::1
BIND ::
BIND fd00::1
BIND 2001:db8:0:0:0:0:0:1
BIND ::ffff:192.168.0.1
OWNER_DISPLAY Adam Novák
OIDC_NAME Externí účet
PORT 8470
TIMEZONE UTC
HOSTNAME hub.lan
HOSTNAME 192.168.1.10
TLS_CERT ca
ISSUER https://login.example.com/realms/home
OWNER_NAME a_b-1
OWNER_NAME
HA_URL http://homeassistant.local:8123
RECOVERY_KEY /nowhere/key.txt
GOOD
	while read -r key value; do
		[ -n "$(problem "$key" "$value")" ] || check "wizard: refuses $key $value" refused accepted
	done <<'BAD'
BIND 192.168.0.256
BIND hub.lan
BIND 127.000.000.001
BIND 1:2
BIND :::
BIND ::1::
BIND 1::2::3
BIND 12345::
BIND 1:2:3:4:5:6:7:8:9
BIND fe80::1%en0
BIND ::ffff:1.2.3.456
ISSUER https://id.example.com/o'brien
OIDC_CLIENT_ID o'brien
OIDC_NAME O'Brien
PORT 9000
PORT 08470
PORT
TIMEZONE ../../etc/passwd
HOSTNAME https://hub.lan
HOSTNAME hub.lan:8470
HOSTNAME
TLS_CERT /nowhere.crt
TLS_KEY
OWNER_NAME Adam
OWNER_NAME jiří
OWNER_NAME 1adam
OWNER_NAME a23456789012345678901234567890123
HA_URL homeassistant.local
REMOTE možná
UPDATE_AGENT yes
UPDATE_AGENT
BAD
}
test_wizard

# N78: cut off between the owner's account and the invitation, the repeated
# installation still invites them, whatever name the server accepts.
test_owner_invite() {
	local d="$work/owner-invite" name
	owner_install() { # CUT
		echo 0 >"$d/ticks"
		HOME="$d" HUB_HOME="$d/hub" SRC="$ROOT" FIXTURE="$d" KIND=prod KILL_AT=0 CUT="$1" \
			"$BASH" -c ". '$work/inst.sh'
				eval \"\$(declare -f hubd_run | sed '1s/hubd_run/fake_hubd/')\"
				hubd_run() { case \"\$*\" in *' invite '*) [ -z \"\$CUT\" ] || kill -9 \$\$; echo \"invite \${!#}\" >>'$d/invites' ;; esac; fake_hubd \"\$@\"; }
				set -euo pipefail; cmd_install prod --answers '$d/answers'" >"$d/out" 2>&1
	}
	for name in jana_nova abcdefghijklmnopqrstuvwxyz012345; do
		install_fixture "$d"
		sed -i.bak "s/^OWNER_NAME=.*/OWNER_NAME=$name/" "$d/answers"
		owner_install yes 2>/dev/null
		check "owner $name: cut off before the invitation" "137 yes no" "$? $([ -f "$d/owner" ] && echo yes || echo no) $([ -f "$d/invites" ] && echo yes || echo no)"
		owner_install ""
		check "owner $name: invited by the repeated run" "0 invite $name" "$? $(cat "$d/invites" 2>/dev/null)"
	done
}
test_owner_invite

# The update helper is offered by the wizard; refusing launchd or systemd does
# not fail the installation.
test_wizard_agent() {
	local d="$work/agent" os
	case "$(uname -s)" in Darwin) os=darwin ;; *) os=linux ;; esac
	units() { find "$d/Library/LaunchAgents" "$d/.config/systemd/user" -type f -name '*familyhub*' 2>/dev/null | wc -l | tr -d ' '; }
	local want=1
	[ $os = darwin ] || want=2
	install_fixture "$d"
	install_run "$d" prod 0 "--answers '$d/answers'"
	check "agent: on by default" "0 $want" "$? $(units)"
	check "agent: the question is not repeated in the hint" no "$(grep -q 'zapnete jednou' "$d/out" && echo yes || echo no)"
	# Again: what is there now is the default.
	echo UPDATE_AGENT=ne >>"$d/answers"
	install_run "$d" prod 0 "--answers '$d/answers'"
	check "agent: ne switches it off" "0 0" "$? $(units)"
	sed -i.bak '/^UPDATE_AGENT=/d' "$d/answers"
	install_run "$d" prod 0 "--answers '$d/answers'"
	check "agent: stays off on a repeated run" "0 0" "$? $(units)"

	install_fixture "$d"
	echo UPDATE_AGENT=ne >>"$d/answers"
	install_run "$d" prod 0 "--answers '$d/answers'"
	check "agent: declined" "0 0" "$? $(units)"
	check "agent: declined leaves the hint" yes "$(grep -q 'update-agent enable' "$d/out" && echo yes || echo no)"

	install_fixture "$d"
	echo UPDATE_AGENT=snad >>"$d/answers"
	install_run "$d" prod 0 "--answers '$d/answers'"
	check "agent: bad answer refused" "1 UPDATE_AGENT" "$? $(grep -o 'UPDATE_AGENT' "$d/out" | head -n 1)"

	install_fixture "$d"
	AGENT_FAIL=1 install_run "$d" prod 0 "--answers '$d/answers'"
	check "agent: refused by the system, install succeeds" "0 done 0" "$? $(setting "$d/hub/prod" HUB_INSTALL) $(units)"
	check "agent: and says so" yes "$(grep -q 'nepodařilo zapnout' "$d/out" && echo yes || echo no)"

	install_fixture "$d"
	: >"$HOST_CALLS"
	HUB_NO_UPDATE_AGENT=1 install_run "$d" prod 0 "--answers '$d/answers'"
	check "agent: test environments never register one" "0 0 no" "$? $(units) $(grep -qE '^(launchctl|systemctl)' "$HOST_CALLS" && echo yes || echo no)"
	check "agent: testenv.sh asks for that" yes "$(grep -q '^export HUB_NO_UPDATE_AGENT=1' "$ROOT/scripts/hub.d/testenv.sh" && echo yes || echo no)"

	# Demos are not asked.
	install_fixture "$d"
	install_run "$d" demo 0
	check "agent: demo has the hint only" "0 0" "$? $(units)"
}
test_wizard_agent

# A bundle carries what its documentation points to.
for f in CHANGELOG.md LICENSE; do
	check "bundle carries $f" yes "$([ -f "$ROOT/$f" ] && grep -q "^for item in .* $f " "$ROOT/scripts/build-release.sh" && echo yes || echo no)"
done

# ---- values of settings/ and of the feed are hostile until checked ----
# Every command is a stand-in that records its arguments; EVIL marks what an api
# that was taken over could write.
cat >"$work/hostile-stubs.sh" <<'STUB'
for f in common install ops doctor data release journal update mcp apps; do . "$SRC/scripts/hub.d/$f.sh"; done
rec() { printf '%s\n' "$@" >>"$ARGS"; }
sx() { SX_ROOT="$ENV_DIR/settings" /bin/sh -c "$SX_SCRIPT" sx "$@"; }
docker() { rec docker "$@"; }
dc() { rec dc "$@"; case "$1" in ps) echo container ;; esac; }
curl() { rec curl "$@"; return 1; }
dscacheutil() { rec dscacheutil "$@"; echo ip_address; }
getent() { rec getent "$@"; }
sql() { rec sql "$@"; }
ua_cli() { rec cli "$@"; }
ua_hubd() {
	rec hubd "$@"
	printf '%s\n' newer=yes "version=1.3.0$HOSTILE_VERSION" "notes_url=$EVIL_NOTES" "bundle_url=$EVIL_NOTES" "manifest_url=-K/EVIL" "signature_url=-o/EVIL"
}
ensure_image() { :; }
check_compose() { :; }; check_tls() { :; }; check_database() { return 1; }; check_disk() { :; }
check_backups() { :; }; service_health() { :; }; tunnel_state() { echo connected; }
node_list() { :; }; work_node_status() { :; }; backup_status() { :; }
STUB
# hostile_home DIR PUBLIC_URL HA_URL
hostile_home() {
	local e="$1/hub/t" esc
	esc="$(printf '\033')"
	rm -rf "$1"
	mkdir -p "$e/secrets" "$e/releases/1.2.0/compose" "$e/releases/1.2.0/config" "$e/releases/1.0.0/compose" \
		"$e/releases/1.0.0/config/prod" "$e/settings"/{shared,tunnel,ha,host}
	chmod 700 "$e/secrets" "$e/settings"
	echo '# HUB_SETTINGS_DIR' >"$e/releases/1.2.0/compose/compose.yaml"
	: >"$e/releases/1.0.0/compose/compose.yaml"
	echo '{}' >"$e/releases/1.0.0/config/prod/entities.json"
	echo 1.2.0 >"$e/current"
	printf "HUB_DEMO='false'\nHUB_BASE_URL='http://127.0.0.1:1'\nHUB_UPDATE_FEED='https://api.example.test/latest'\nHUB_UID='1'\nHUB_GID='1'\n" >"$e/env"
	printf '{"public_url":"%s","enabled":true}' "$2" >"$e/settings/shared/tunnel.json"
	printf '{"url":"%s","token":"-EVIL %s[2J"}' "$3" "$esc" >"$e/settings/ha/ha.json"
	printf -- '-EVIL token' >"$e/settings/ha/ha_token"
	printf -- '-EVIL %s]0;token' "$esc" >"$e/settings/tunnel/tunnel_token"
	printf '{"helper_seen":"-d EVIL%s[31m"}' "$esc" >"$e/settings/host/status.json"
	printf '{"id":"12345678-1234-1234-1234-123456789012","action":"update","version":"-EVIL","at":"-EVIL"}' >"$e/settings/host/request.json"
	printf '{"mode":"auto","window_start":"-EVIL","window_end":"%s"}' "$esc" >"$e/settings/host/update.json"
	printf '{"company":"-EVIL"}' >"$e/settings/host/parts.json"
	printf '%s' "-EVIL$esc" >"$e/settings/shared/entities.json"
	: >"$e/settings/host/-EVIL${esc}[2J"
	chmod 644 "$e/settings/host/-EVIL${esc}[2J"
}
# hostile_run DIR CODE: output in DIR/out, every argument in DIR/args.
hostile_run() {
	: >"$1/args"
	HOME="$1" HUB_HOME="$1/hub" SRC="$ROOT" ARGS="$1/args" "$BASH" -c "
		. '$work/hostile-stubs.sh'; set -uo pipefail; ENV_NAME=t; ENV_DIR=\"\$HUB_HOME/t\"; load_env; ROOT=\"\$HUB_HOME\"; $2" >"$1/out" 2>&1 </dev/null
}
controls() { LC_ALL=C tr -d '\11\12\40-\176\200-\377' <"$1" | wc -c | tr -d ' '; }
test_hostile_values() {
	local d="$work/values" esc n url ha i=0
	esc="$(printf '\033')"
	export HOSTILE_VERSION="" EVIL_NOTES="-K/EVIL${esc}[2J"
	while IFS='|' read -r url ha; do
		url="${url//ESC/$esc}" ha="${ha//ESC/$esc}"
		i=$((i + 1))
		for n in cmd_doctor cmd_status "cmd_tunnel status" "cmd_update_agent status" "cmd_update_agent run" "cmd_update_agent run; cmd_update_agent status" \
			"printf '[%s][%s]\n' \"\$(public_url)\" \"\$(ha_url)\""; do
			hostile_home "$d" "$url" "$ha"
			hostile_run "$d" "$n"
			check "hostile $i $n: no value in any argument" "" "$(grep EVIL "$d/args" | head -n 3)"
			check "hostile $i $n: no control character on the terminal" 0 "$(controls "$d/out")"
		done
		check "hostile $i: readers answer nothing" '[][]' "$(cat "$d/out")"
		hostile_home "$d" "$url" "$ha"
		hostile_run "$d" 'use_release 1.0.0; unmigrate_settings'
		check "hostile $i rollback: nothing carried into env or secrets" "" "$(grep -r EVIL "$d/hub/t/env" "$d/hub/t/secrets" | head -n 3)"
		check "hostile $i rollback: no value in any argument" "" "$(grep EVIL "$d/args" | head -n 3)"
		check "hostile $i rollback: no control character" 0 "$(controls "$d/out")"
	done <<'VALUES'
-K/tmp/EVIL|-oEVIL
-o/tmp/EVIL|--upload-file=EVIL
https://EVIL.example.com -o/tmp/x|http://EVIL.lan:8123 -K/x
https://a.example.com/EVIL|http://EVIL.lan:8123/ESC]0;x
https://EVIL.example.comESC[2J|file:///EVIL
https://-EVIL.example.com|http://-EVIL:1
VALUES
	# doctor says so.
	hostile_home "$d" -K/EVIL -oEVIL
	hostile_run "$d" cmd_doctor
	for n in ha/ha.json shared/tunnel.json tunnel/tunnel_token host/status.json host/request.json host/update.json; do
		check "hostile: doctor names $n" yes "$(grep -q "CHYBA.*settings/$n" "$d/out" && echo yes || echo no)"
	done
	# Good values still come through.
	for url in "https://ai.example.cz|http://homeassistant.local:8123" "https://a-b.example.org|https://[fd00::1]:8123/ha"; do
		hostile_home "$d" "${url%|*}" "${url#*|}"
		hostile_run "$d" "printf '[%s][%s]\n' \"\$(public_url)\" \"\$(ha_url)\""
		check "values accepted $url" "[${url%|*}][${url#*|}]" "$(cat "$d/out")"
	done
	hostile_home "$d" https://ai.example.cz http://ha.lan
	printf '{"url":"http://ha.lan","token":"eyJhb.eyJp-c_3.M+/="}' >"$d/hub/t/settings/ha/ha.json"
	hostile_run "$d" 'ha_token_value'
	check "values: a real token passes" eyJhb.eyJp-c_3.M+/= "$(cat "$d/out")"

	# The host's curl reads no configuration file and takes the address as one.
	for n in "$ROOT"/scripts/hub.d/*.sh "$ROOT/deploy/watchdog/hub-watchdog.sh"; do
		check "curl is called safely in ${n##*/}" "" "$(sed -e :a -e '/\\$/N; s/\\\n//; ta' "$n" |
			grep -E '(^|[|;($]|[[:space:]])curl[[:space:]]+("\$@"|-)' | grep -Ev 'curl -q .*(--url|-K -)' || true)"
	done
}
test_hostile_values

# ---- settings/: what is set up in the browser ----
# snap_state DIR: every place a setting can live in, with contents and env lines.
snap_state() {
	(cd "$1" && { find secrets config settings -type f ! -name '*.tmp' 2>/dev/null | LC_ALL=C sort |
		while IFS= read -r f; do printf '%s=%s\n' "$f" "$(cat "$f")"; done; LC_ALL=C sort env; })
}
# legacy DIR: an installation of 1.0.0 with Home Assistant and a tunnel.
legacy() {
	local e="$1/hub/t"
	rm -rf "$1"
	mkdir -p "$e/secrets" "$e/config" "$e/releases/1.0.0/compose" "$e/releases/1.2.0/compose"
	: >"$e/releases/1.0.0/compose/compose.yaml"
	echo '# HUB_SETTINGS_DIR' >"$e/releases/1.2.0/compose/compose.yaml"
	echo ha-secret >"$e/secrets/ha_token"
	echo tunnel-secret >"$e/secrets/tunnel_token"
	echo '[{"alias":"a"}]' >"$e/config/entities.json"
	printf '%s\n' "HUB_DEMO='false'" "HUB_HA_URL='http://ha.lan:8123/a&b=2'" "HUB_ADAPTER_URL='http://ha-adapter:8090'" \
		"HUB_PUBLIC_URL='https://hub.example.cz'" "HUB_PROFILES='work,ha,tunnel'" >"$e/env"
}
# moved DIR RELEASE CODE: CODE with the settings functions, RELEASE in use.
moved() {
	HOME="$1" HUB_HOME="$1/hub" SRC="$ROOT" "$BASH" -c 'ROOT="$SRC"
		for f in common journal; do . "$SRC/scripts/hub.d/$f.sh"; done
		ENV_NAME=t; ENV_DIR="$HUB_HOME/t"; REL_DIR="$ENV_DIR/releases/'"$2"'"; set -euo pipefail
		chown_runtime() { :; }
		due() { local n; n=$(($(cat "$HOME/ticks" 2>/dev/null || echo 0) + 1)); echo "$n" >"$HOME/ticks"; [ "$n" = "${KILL_AT:-0}" ]; }
		mv() { command mv "$@" && { ! due || kill -9 $$; }; }
		# Also a cut right after a file was written or removed in settings/.
		sx() {
			local rc=0
			SX_ROOT="$ENV_DIR/settings" /bin/sh -c "$SX_SCRIPT" sx "$@" || rc=$?
			case "$rc:$1" in 0:put | 0:rm) ! due || kill -9 $$ ;; esac
			return "$rc"
		}
		rm() { command rm "$@" && { ! due || kill -9 $$; }; }
		'"$3" 2>&1
}
test_settings() {
	local d="$work/set" e before after k st
	e="$d/hub/t"
	legacy "$d"
	before="$(snap_state "$e")"
	moved "$d" 1.2.0 migrate_settings >/dev/null
	check "migrate: succeeds" 0 "$?"
	check "migrate: HA address and token" '{"url":"http://ha.lan:8123/a&b=2","token":"ha-secret"}' "$(cat "$e/settings/ha/ha.json")"
	check "migrate: ha.json is private" -rw------- "$(ls -l "$e/settings/ha/ha.json" | cut -c1-10)"
	check "migrate: HA token" ha-secret "$(cat "$e/settings/ha/ha_token")"
	check "migrate: entities" '[{"alias":"a"}]' "$(cat "$e/settings/shared/entities.json")"
	check "migrate: tunnel" '{"public_url":"https://hub.example.cz","enabled":true}' "$(cat "$e/settings/shared/tunnel.json")"
	check "migrate: tunnel token" tunnel-secret "$(cat "$e/settings/tunnel/tunnel_token")"
	check "migrate: old tokens emptied" "" "$(cat "$e/secrets/ha_token" "$e/secrets/tunnel_token")"
	check "migrate: old entity list gone" no "$(exists "$e/config/entities.json")"
	check "migrate: env" "HUB_DEMO='false' HUB_PROFILES='work' " "$(tr '\n' ' ' <"$e/env")"
	check "migrate: private" "" "$(find "$e/settings" \( -type f -o -type d \) -perm -040 -o -perm -004 | head -n 1)"
	after="$(snap_state "$e")"
	moved "$d" 1.2.0 migrate_settings >/dev/null
	check "migrate: repeating changes nothing" "$after" "$(snap_state "$e")"
	moved "$d" 1.2.0 'ha_url; echo " $(public_url)"; tunnel_on && echo on' >"$d/read"
	check "migrate: ./hub reads it back" "http://ha.lan:8123/a&b=2 https://hub.example.cz on " "$(tr '\n' ' ' <"$d/read")"
	moved "$d" 1.0.0 unmigrate_settings >/dev/null
	check "unmigrate: succeeds" 0 "$?"
	check "unmigrate: exactly the state of 1.0.0" "$(printf '%s' "$before" | LC_ALL=C sort)" "$(snap_state "$e" | grep -v '^settings/host/' | LC_ALL=C sort)"

	# Switched off stays off, both ways; the address is kept.
	legacy "$d"
	sed -i.bak "s/work,ha,tunnel/ha/" "$e/env" && rm "$e/env.bak"
	: >"$e/secrets/tunnel_token"
	moved "$d" 1.2.0 migrate_settings >/dev/null
	check "migrate: disabled tunnel" '{"public_url":"https://hub.example.cz","enabled":false}' "$(cat "$e/settings/shared/tunnel.json")"
	moved "$d" 1.0.0 unmigrate_settings >/dev/null
	check "unmigrate: tunnel stays off" "HUB_PROFILES='ha'" "$(grep PROFILES "$e/env")"

	# A kill after any replaced or removed file: the next run finishes the job.
	k=1
	while [ "$k" -le 60 ]; do
		legacy "$d"
		KILL_AT=$k moved "$d" 1.2.0 migrate_settings >/dev/null 2>&1
		st=$?
		[ "$st" != 0 ] || break
		moved "$d" 1.2.0 migrate_settings >/dev/null
		check "migrate killed at $k: finished by the next run" "$after" "$(snap_state "$e")"
		k=$((k + 1))
	done
	check "migrate: interruption points tried" yes "$([ "$k" -gt 8 ] && echo yes || echo "only $k")"

	# A record of a release that did not know settings/ must not empty it.
	legacy "$d"
	moved "$d" 1.2.0 'migrate_settings; mkdir -p "$ENV_DIR/journal/old/secrets"; cp "$ENV_DIR/env" "$ENV_DIR/journal/old/env"
		sync_state "$ENV_DIR/journal/old" "$ENV_DIR"' >/dev/null
	check "old journal leaves settings alone" ha-secret "$(cat "$e/settings/ha/ha_token" 2>/dev/null)"
}
test_settings

# update and rollback move the settings and take them back when they fail.
to_new() { echo '# HUB_SETTINGS_DIR' >"$ENV_DIR/releases/$1/compose/compose.yaml"; }
legacy_values='env_set HUB_HA_URL http://ha.lan:8123; env_set HUB_PUBLIC_URL https://hub.example.cz; env_set HUB_PROFILES ha,tunnel
	echo ha-secret >"$ENV_DIR/secrets/ha_token"; echo tunnel-secret >"$ENV_DIR/secrets/tunnel_token"'
new_values='ensure_settings_dir; write_ha http://ha.lan:8123 ha-secret; write_setting "$HA_TOKEN" ha-secret; write_setting "$ENTITIES_JSON" current
	write_tunnel https://hub.example.cz true; write_setting "$TUNNEL_TOKEN_FILE" tunnel-secret; rm "$ENV_DIR/config/entities.json"'
export -f to_new
for how in none FAIL KILL; do
	n="set-update-$how"
	code="$legacy_values; to_new 1.2.0; cmd_update 1.2.0"
	case "$how" in
	none) scenario "$n" "$code" ;;
	FAIL) FAIL="[verify.yaml] up" scenario "$n" "$code" ;;
	KILL) KILL="[verify.yaml] up" scenario "$n" "$code" && : ; again recover_pending ;;
	esac
	if [ "$how" = none ]; then
		check "$n: succeeds" "0 1.2.0" "$status $(cat "$E/current")"
		check "$n: moved" "ha-secret tunnel-secret here" "$(cat "$E/settings/ha/ha_token") $(cat "$E/settings/tunnel/tunnel_token") $(cat "$E/settings/shared/entities.json")"
	else
		current_is "$n: back" 1.1.0
		check "$n: old values back" "ha-secret tunnel-secret here" "$(cat "$E/secrets/ha_token") $(cat "$E/secrets/tunnel_token") $(cat "$E/config/entities.json")"
		check "$n: env back" 1 "$(grep -c "^HUB_HA_URL='http://ha.lan:8123'$" "$E/env")"
		check "$n: nothing left in settings" "" "$(find "$E/settings" -type f)"
	fi
done

# Previous 1.0.0 reads the old places, also after changes made in the browser.
for how in none FAIL; do
	n="set-rollback-$how"
	code="to_new 1.1.0; $new_values; cmd_rollback"
	if [ "$how" = none ]; then scenario "$n" "$code"; else FAIL="[verify.yaml] up" scenario "$n" "$code"; fi
	if [ "$how" = none ]; then
		check "$n: succeeds" "0 1.0.0" "$status $(cat "$E/current")"
		check "$n: values in the old places" "ha-secret tunnel-secret current" "$(cat "$E/secrets/ha_token") $(cat "$E/secrets/tunnel_token") $(cat "$E/config/entities.json")"
		check "$n: addresses in env" "1 1 1" "$(grep -c "^HUB_HA_URL='http://ha.lan:8123'$" "$E/env") $(grep -c "^HUB_PUBLIC_URL='https://hub.example.cz'$" "$E/env") $(grep -c "^HUB_PROFILES='.*ha,tunnel'$" "$E/env")"
		check "$n: settings emptied" "" "$(find "$E/settings" -type f ! -path '*/host/*')"
	else
		current_is "$n: stays" 1.1.0
		check "$n: settings kept" "ha-secret current" "$(cat "$E/settings/ha/ha_token") $(cat "$E/settings/shared/entities.json")"
		check "$n: old places still empty" no "$(exists "$E/secrets/ha_token")"
	fi
done
HAVE=9 scenario set-rollback-data "to_new 1.1.0; $new_values; echo set | cmd_rollback --confirm-restore"
check "rollback with data: succeeds" "0 1.0.0" "$status $(cat "$E/current")"
check "rollback with data: current settings in the old places" "ha-secret tunnel-secret current" \
	"$(cat "$E/secrets/ha_token") $(cat "$E/secrets/tunnel_token") $(cat "$E/config/entities.json")"

# An archive of 1.0.0 restored into the new layout converts; nothing goes back
# to the old places.
n=set-restore-new
N=$n scenario $n "to_new 1.1.0; rm \"\$ENV_DIR/config/entities.json\"; ensure_settings_dir; $replace"
check "$n: succeeds" 0 "$status"
check "$n: token and entities converted" "from-backup from-backup" "$(cat "$E/settings/ha/ha_token") $(cat "$E/settings/shared/entities.json")"
check "$n: old places untouched" "no no" "$(exists "$E/secrets/ha_token") $(exists "$E/config/entities.json")"
check "$n: no address from the backup" "no no" "$(exists "$E/settings/ha/ha.json") $(exists "$E/settings/shared/tunnel.json")"
n=set-restore-configured
N=$n scenario $n "to_new 1.1.0; $new_values; $replace"
check "$n: succeeds" 0 "$status"
check "$n: the token of the configured address stays" ha-secret "$(cat "$E/settings/ha/ha_token")"
check "$n: another installation takes the entity list" from-backup "$(cat "$E/settings/shared/entities.json")"

# A newer archive restored into a release that reads the old places.
check "restore maps new names back" "secrets/ha_token secrets/tunnel_token config/entities.json secrets/secret_key" \
	"$(run "$h" /x 'REL_DIR=/none; echo $(layout_path settings/ha/ha_token) $(layout_path settings/tunnel/tunnel_token) $(layout_path settings/shared/entities.json) $(layout_path secrets/secret_key)')"

# The backup holds every settings file.
d="$work/pack-set"
mkdir -p "$d/envsrc/secrets" "$d/envsrc/settings/shared" "$d/envsrc/settings/tunnel" "$d/envsrc/settings/ha" "$d/backups" "$d/bin"
for f in env VERSION secrets/secret_key settings/shared/tunnel.json settings/shared/entities.json settings/tunnel/tunnel_token \
	settings/ha/ha.json settings/ha/ha_token settings/ha/.ha_token.tmp; do echo x >"$d/envsrc/$f"; done
printf '#!/bin/sh\nprintf "%%s\\n" "$@" >%s/args\n' "$d" >"$d/bin/hubd"
chmod +x "$d/bin/hubd"
sed -e "s#/envsrc#$d/envsrc#g" -e "s#^DIR=/backups#DIR=$d/backups#" "$ROOT/compose/backup.sh" >"$d/backup.sh"
PATH="$d/bin:$PATH" HUB_BACKUP_RECIPIENT=age1x /bin/sh "$d/backup.sh" once hub >/dev/null 2>&1
check "backup holds the settings" "settings/ha/ha.json settings/ha/ha_token settings/shared/entities.json settings/shared/tunnel.json settings/tunnel/tunnel_token " \
	"$(sed -n 's/^\(settings\/[^=]*\)=.*/\1/p' "$d/args" | LC_ALL=C sort | tr '\n' ' ')"

# ./hub tunnel writes the files the web writes.
tun="to_new 1.1.0; require_running() { :; }; local_ready() { :; }; sql() { echo 1; }; sleep() { :; }; env_set HUB_DEMO false
	public_follows() { :; }; check_public() { :; }; read_tunnel_token() { TUNNEL_TOKEN=new-token; }; tunnel_state() { echo \${STATE:-connected}; }"
ask_url='echo https://ai.example.cz | { confirm_typed() { :; }; cmd_tunnel enable; }'
scenario set-tun-on "$tun; $ask_url"
check "tunnel enable: succeeds" 0 "$status"
check "tunnel enable: files" '{"public_url":"https://ai.example.cz","enabled":true} new-token' "$(cat "$E/settings/shared/tunnel.json") $(cat "$E/settings/tunnel/tunnel_token")"
hasnt "tunnel enable: token not in a command" new-token
before "tunnel enable: old connector stopped before the listener opens" 'dc stop cloudflared' 'no-deps public'
STATE=failed scenario set-tun-fail "$tun; $ask_url"
check "tunnel that cannot connect: fails" 1 "$status"
check "tunnel that cannot connect: nothing stays" "no no" "$(exists "$E/settings/shared/tunnel.json") $(exists "$E/settings/tunnel/tunnel_token")"
STATE=failed scenario set-tun-rotate "$tun; $new_values; cmd_tunnel rotate-token"
check "bad new token: fails" 1 "$status"
check "bad new token: the old one is back" tunnel-secret "$(cat "$E/settings/tunnel/tunnel_token")"
scenario set-tun-off "$tun; $new_values; cmd_tunnel disable"
check "tunnel disable: off, address kept, token gone" '0 {"public_url":"https://hub.example.cz","enabled":false} no' \
	"$status $(cat "$E/settings/shared/tunnel.json") $(exists "$E/settings/tunnel/tunnel_token")"
scenario set-tun-old 'require_running() { :; }; cmd_tunnel disable'
check "tunnel: an older release is left to its own ./hub" 1 "$status"

# A start reports a tunnel that cannot connect, it does not fail on it.
out="$(run "$h" /x 'ENV_DIR=; dc() { case "$*" in "config --services") printf "%s\n" api cloudflared postgres public ;; *"--no-deps cloudflared"*) return 1 ;; *) echo "UP $*" >&2 ;; esac; }
	dc_up() { dc up -d "$@"; }; dc_up_all && echo started')"
check "start survives a tunnel that cannot connect" yes "$(printf '%s' "$out" | grep -q started && echo yes || echo "no: $out")"
check "start waits for all the others" yes "$(printf '%s' "$out" | grep -q 'UP up -d --wait .*postgres api public$' && echo yes || echo "no: $out")"

# ./hub writes the demo simulator's token before the simulator starts.
d="$work/demotoken"
mkdir -p "$d/t/releases/1.0.0/compose"
echo '# HUB_SETTINGS_DIR' >"$d/t/releases/1.0.0/compose/compose.yaml"
echo "HUB_DEMO='true'" >"$d/t/env"
run "$h" /x ". '$ROOT/scripts/hub.d/journal.sh'; ENV_DIR='$d/t'; REL_DIR='$d/t/releases/1.0.0'; sx() { SX_ROOT=\"\$ENV_DIR/settings\" /bin/sh -c \"\$SX_SCRIPT\" sx \"\$@\"; }; ensure_demo_token" >/dev/null
check "demo token is written when missing" yes "$([ -f "$d/t/settings/ha/ha_token" ] && [ -s "$d/t/settings/ha/ha_token" ] && echo yes || echo no)"

# Compose as Docker sees it (needs the CLI only, no daemon).
if docker compose version >/dev/null 2>&1; then
	d="$work/render"
	mkdir -p "$d"
	HUB_ENV_DIR="$d" HUB_RELEASE_DIR="$ROOT" HUB_IMAGE=x HUB_UID=1 HUB_GID=1 HUB_BASE_URL=http://x HUB_BIND=127.0.0.1 HUB_PORT=1 \
		HUB_BACKUP_RECIPIENT=x COMPOSE_PROFILES=demo,remote,work,ops,mcp docker compose -p x -f "$ROOT/compose/compose.yaml" config >"$d/out.yaml" 2>"$d/err"
	check "compose renders" 0 "$?"
	service() { awk -v s="  $1:" '$0 == s { on = 1; next } on && /^(  )?[^ ]/ { on = 0 } on' "$d/out.yaml"; }
	sources() { service "$1" | sed -n "s#^ *source: $d##p" | LC_ALL=C sort | tr '\n' ' '; }
	check "public mounts only the shared settings" "/settings/shared " "$(sources public)"
	check "public has no token among its secrets" "db_app_password oidc_client_secret secret_key " \
		"$(service public | sed -n '/^    secrets:/,/^    [a-ce-z]/s/^ *- source: //p' | LC_ALL=C sort | tr '\n' ' ')"
	check "public reads no token from its environment" "" "$(service public | grep -iE 'ha_token|tunnel_token')"
	check "only api and ha-adapter write the settings" "api ha-adapter" "$(for s in api public cloudflared ha-adapter ha-sim scheduler ops; do
		service "$s" | awk -v d="$d/settings" '/source:/ { src = index($2, d) == 1 } /target:/ && src { n++ } /read_only: true/ && src { ro++; src = 0 } END { if (n > ro) print "'"$s"'" }'
	done | tr '\n' ' ' | sed 's/ $//')"
	check "api does not mount the Home Assistant token" "/settings/host /settings/shared /settings/tunnel /tls " "$(sources api)"
	check "cloudflared mounts" "/settings/shared /settings/tunnel " "$(sources cloudflared)"
	check "ha-adapter mounts" "/settings/ha /settings/shared " "$(sources ha-adapter)"
	check "ha-sim mounts only the Home Assistant settings" "/settings/ha " "$(sources ha-sim)"
	check "the part mcp mounts none of the settings" "/apps/rules " "$(sources gateway)$(sources egress)"
	guard="$(service use-hub-from-new-bundle | grep -c 'HUB_LAYOUT')"
	check "a ./hub that does not know settings/ cannot start api" yes \
		"$([ "$guard" -gt 0 ] && service api | grep -q 'use-hub-from-new-bundle' && echo yes || echo no)"
else
	echo "hub-test: docker compose není, kontrola compose.yaml přeskočena" >&2
fi

# ---- settings/ is written by the api container: nothing in it is trusted ----
test_hostile() {
	local d="$work/hostile" e v
	e="$d/hub/t"
	fresh_env() {
		rm -rf "$d"
		mkdir -p "$e/secrets" "$e/config" "$e/releases/1.2.0/compose" "$d/victim"
		echo '# HUB_SETTINGS_DIR' >"$e/releases/1.2.0/compose/compose.yaml"
		echo host-secret >"$d/victim/file"
		: >"$e/secrets/ha_token"; : >"$e/secrets/tunnel_token"
		echo "HUB_DEMO='false'" >"$e/env"
		mkdir -p "$e/settings/shared" "$e/settings/tunnel" "$e/settings/ha" "$e/settings/host"
	}
	untouched() { check "$1: victim" host-secret "$(cat "$d/victim/file")"; }

	fresh_env
	ln -s "$d/victim/file" "$e/settings/shared/entities.json"
	ln -s "$d/victim/file" "$e/settings/ha/ha_token"
	v="$(moved "$d" 1.2.0 'setting_get "$ENTITIES_JSON"; setting_get "$HA_TOKEN"; entities_content')"
	check "a link is not read" no "$(case "$v" in (*host-secret*) echo yes ;; (*) echo no ;; esac)"
	moved "$d" 1.2.0 unmigrate_settings >/dev/null
	check "a link is not converted back" no "$(grep -rl host-secret "$e/config" "$e/secrets" >/dev/null 2>&1 && echo yes || echo no)"
	untouched "rollback conversion"

	fresh_env
	ln -s "$d/victim/file" "$e/settings/ha/ha_token"
	ln -s "$d/victim/file" "$e/settings/ha/.ha_token.tmp"
	moved "$d" 1.2.0 'write_setting "$HA_TOKEN" new' >/dev/null
	check "write replaces a link" "new no" "$(cat "$e/settings/ha/ha_token") $([ -L "$e/settings/ha/ha_token" ] && echo yes || echo no)"
	untouched "write over a link"

	fresh_env
	ln "$d/victim/file" "$e/settings/ha/ha_token"
	v="$(moved "$d" 1.2.0 'setting_get "$HA_TOKEN"')"
	check "a hard link is not read" no "$(case "$v" in (*host-secret*) echo yes ;; (*) echo no ;; esac)"

	fresh_env
	mkfifo "$e/settings/ha/ha_token"
	v="$(moved "$d" 1.2.0 'setting_get "$HA_TOKEN" || echo refused')"
	check "a pipe is refused" yes "$(case "$v" in (*refused*) echo yes ;; (*) echo "no: $v" ;; esac)"

	fresh_env
	head -c 1100000 /dev/zero >"$e/settings/shared/entities.json"
	v="$(moved "$d" 1.2.0 'setting_get "$ENTITIES_JSON" >/dev/null || echo refused')"
	check "an oversized file is refused" yes "$(case "$v" in (*refused*) echo yes ;; (*) echo no ;; esac)"

	fresh_env
	rmdir "$e/settings/ha" && ln -s "$d/victim" "$e/settings/ha"
	v="$(moved "$d" 1.2.0 'write_setting "$HA_TOKEN" new || echo refused')"
	check "a linked subdirectory is refused" yes "$(case "$v" in (*refused*) echo yes ;; (*) echo no ;; esac)"
	check "nothing written through it" file "$(ls "$d/victim")"
	v="$(moved "$d" 1.2.0 'ensure_settings_dir || echo refused')"
	check "before a start too" yes "$(case "$v" in (*refused*) echo yes ;; (*) echo no ;; esac)"

	fresh_env
	rmdir "$e/settings/ha" && ln -s "$d/victim" "$e/settings/ha"
	v="$(moved "$d" 1.2.0 'warn() { return 1; }; ensure_settings_dir || echo refused')"
	check "refused even when the warning cannot be printed" yes "$(case "$v" in (*refused*) echo yes ;; (*) echo no ;; esac)"

	# A record that could not be made must not look like "there was no value".
	fresh_env
	echo token >"$e/settings/ha/ha_token"
	v="$(moved "$d" 1.2.0 'sx() { return 1; }; mkdir -p "$ENV_DIR/journal/old"; copy_state "$ENV_DIR" "$ENV_DIR/journal/old" || echo failed')"
	check "an unreadable setting stops the operation" yes "$(case "$v" in (*failed*) echo yes ;; (*) echo no ;; esac)"

	fresh_env
	ln -s "$d/victim/file" "$e/settings/shared/tunnel.json"
	v="$(moved "$d" 1.2.0 'sx check </dev/null')"
	check "doctor's list names it" yes "$(case "$v" in (*tunnel.json*) echo yes ;; (*) echo no ;; esac)"

	# The record of an operation holds no link and no helper traffic, and going
	# back leaves request and status alone.
	fresh_env
	ln -s "$d/victim/file" "$e/settings/shared/entities.json"
	echo old-status >"$e/settings/host/status.json"
	echo token >"$e/settings/ha/ha_token"
	moved "$d" 1.2.0 'mkdir -p "$ENV_DIR/journal/old"; copy_state "$ENV_DIR" "$ENV_DIR/journal/old"' >/dev/null
	check "record: no victim content" no "$(grep -r host-secret "$e/journal" >/dev/null 2>&1 && echo yes || echo no)"
	check "record: no helper traffic" no "$(exists "$e/journal/old/settings/host/status.json")"
	echo new-status >"$e/settings/host/status.json"
	echo request >"$e/settings/host/request.json"
	echo changed >"$e/settings/ha/ha_token"
	moved "$d" 1.2.0 'sync_state "$ENV_DIR/journal/old" "$ENV_DIR"' >/dev/null
	check "going back: token" token "$(cat "$e/settings/ha/ha_token")"
	check "going back: helper traffic stays" "new-status request" "$(cat "$e/settings/host/status.json") $(cat "$e/settings/host/request.json")"
	untouched "journal"
}
test_hostile

# The backup container takes plain files only, and the policy of the helper.
d="$work/pack-hostile"
mkdir -p "$d/envsrc/secrets" "$d/envsrc/settings/shared" "$d/envsrc/settings/tunnel" "$d/envsrc/settings/ha" "$d/envsrc/settings/host" "$d/backups" "$d/bin"
for f in env VERSION secrets/secret_key settings/shared/parts.json settings/host/update.json settings/host/parts.json \
	settings/host/request.json settings/host/status.json; do echo x >"$d/envsrc/$f"; done
ln -s "$d/envsrc/secrets/secret_key" "$d/envsrc/settings/shared/entities.json"
printf '#!/bin/sh\nprintf "%%s\\n" "$@" >%s/args\n' "$d" >"$d/bin/hubd"
chmod +x "$d/bin/hubd"
sed -e "s#/envsrc#$d/envsrc#g" -e "s#^DIR=/backups#DIR=$d/backups#" "$ROOT/compose/backup.sh" >"$d/backup.sh"
PATH="$d/bin:$PATH" HUB_BACKUP_RECIPIENT=age1x /bin/sh "$d/backup.sh" once hub >/dev/null 2>&1
check "backup: plain files and the helper's policy only" "settings/host/parts.json settings/host/update.json settings/shared/parts.json " \
	"$(sed -n 's/^\(settings\/[^=]*\)=.*/\1/p' "$d/args" | LC_ALL=C sort | tr '\n' ' ')"

d="$work/pair"
mkdir -p "$d/hub/t/secrets" "$d/hub/t/config" "$d/hub/t/releases/1.2.0/compose" "$d/hub/t/settings/ha" "$d/hub/t/settings/shared" "$d/hub/t/settings/tunnel"
echo '# HUB_SETTINGS_DIR' >"$d/hub/t/releases/1.2.0/compose/compose.yaml"
echo "HUB_DEMO='false'" >"$d/hub/t/env"
echo '{}' >"$d/hub/t/config/entities.json"
printf '{\n  "url": "http://ha.lan:8123",\n  "token": "pair-token"\n}\n' >"$d/hub/t/settings/ha/ha.json"
echo stale-token >"$d/hub/t/settings/ha/ha_token"
v="$(moved "$d" 1.2.0 'ha_url; unmigrate_settings')"
check "rollback takes the token saved with the address" pair-token "$(cat "$d/hub/t/secrets/ha_token" 2>/dev/null)"
check "the token is never printed" no "$(case "$v" in (*-token*) echo yes ;; (*) echo no ;; esac)"

# Restoring: the helper's mode stays in the same installation only.
for same in 1 0; do
	check "restorable update.json, same installation $same" "$([ $same = 1 ] && echo yes || echo no)" \
		"$(run "$work" /x ". '$ROOT/scripts/hub.d/data.sh'; SAME_INSTALLATION=$same; restorable family settings/host/update.json && echo yes || echo no")"
done

# The migration and ./hub work tell the pages about the company realm.
d="$work/company"
mkdir -p "$d/hub/t/secrets" "$d/hub/t/releases/1.2.0/compose"
echo '# HUB_SETTINGS_DIR' >"$d/hub/t/releases/1.2.0/compose/compose.yaml"
echo "HUB_PROFILES='work'" >"$d/hub/t/env"
moved "$d" 1.2.0 migrate_settings >/dev/null
check "migration records a running company part" '{"company":true}' "$(cat "$d/hub/t/settings/host/parts.json" 2>/dev/null)"

# No host command opens a file in settings/: everything goes through sx.
check "scripts never open files under settings/" "" \
	"$(grep -nE '(cat|cp|cmp|mv|rm|sha_sum|cksum|sed|grep|json_get)[^|;&]*"\$(ENV_DIR|s|src)/settings' "$ROOT"/scripts/hub.d/{common,data,doctor,install,ops,release,revoke,settings,trial,update}.sh "$ROOT/scripts/live.sh" | grep -v '"\$src/settings"' || true)"

# ---- ./hub update-agent: the helper behind the pages of updates and parts ----
ua_stubs='to_new() { echo "# HUB_SETTINGS_DIR" >"$ENV_DIR/releases/$1/compose/compose.yaml"; }
	to_new 1.1.0; to_new 1.2.0; ensure_settings_dir; env_set HUB_UPDATE_FEED https://example.test/feed
	mkdir -p "$REL_DIR/config"; echo key >"$REL_DIR/config/release-keys.txt"
	ua_fetch() { case "$1" in *fail*) return 1 ;; *) echo x >"$2" ;; esac; }
	ua_hubd() { case "$*" in
		*"release check"*) cat >/dev/null; case "$*" in *"--installed 1.2.0"*) NEWER=no ;; esac; printf "%s\n" version=1.2.0 newer=${NEWER:-yes} notes_url=https://example.test/notes bundle_url=https://example.test/b manifest_url=https://example.test/m signature_url=https://example.test/s ;;
		*) echo "${VOUT-1.2.0}"; return ${VRC:-0} ;; esac; }
	ua_unpack() { log unpack; echo /new; }
	ua_running() { :; }
	ua_work_ps() { if profile_on work; then echo id; fi; }
	ua_cli() { shift; log "cli $1"; case "$1" in update) local downloaded="$2"; (find_release() { echo "$downloaded"; }; cmd_update "$downloaded") ;; work) (set_profile work "$([ "$2" = enable ] && echo on || echo off)") ;; apps) [ "$2" = sync ] || { log "apps $2"; set_profile mcp "$2"; } ;; esac; }
	wish() { printf "{\"id\":\"%s\",\"action\":\"%s\",\"version\":\"%s\",\"at\":\"%s\"}" "${3:-11111111-1111-4111-8111-111111111111}" "$1" "$2" "${4:-$(ua_now)}" >"$ENV_DIR/settings/host/request.json"; }
	mode() { printf "{\"mode\":\"%s\",\"window_start\":\"00:00\",\"window_end\":\"23:59\"}" "$1" >"$ENV_DIR/settings/host/update.json"; }
	# A window cannot cover the whole day, so the clock stands still.
	date() { case "$*" in +%H:%M) echo "${UA_CLOCK:-12:00}" ;; *) command date "$@" ;; esac; }'
status_has() { # name text
	check "$1" yes "$(grep -qF -- "$2" "$E/settings/host/status.json" 2>/dev/null && echo yes || echo "no: $(cat "$E/settings/host/status.json" 2>/dev/null)")"
}

n=ua-nofeed
scenario $n "$ua_stubs; env_set HUB_UPDATE_FEED ''; wish check ''; cmd_update_agent run"
status_has "$n: says so" '"check_error":"Zdroj aktualizací zatím není nastavený."'
status_has "$n: idle" '"state":"idle"'
status_has "$n: request handled" '"request_id":"11111111-1111-4111-8111-111111111111"'
status_has "$n: sign of life" '"helper_seen":"2'

n=ua-check
scenario $n "$ua_stubs; wish check ''; cmd_update_agent run"
status_has "$n: offered" '"available":{"version":"1.2.0","notes_url":"https://example.test/notes"'
hasnt "$n: nothing installed" 'cli update'

# The answer of the release before says nothing about this one.
n=ua-recheck
scenario $n "$ua_stubs; env_set HUB_UPDATE_FEED ''; wish check ''; cmd_update_agent run
	env_set HUB_UPDATE_FEED https://example.test/feed; cmd_update_agent run; cp \"\$ENV_DIR/settings/host/status.json\" \"\$ENV_DIR/same.json\"
	NEWER=no; echo 1.2.0 >\"\$ENV_DIR/current\"; load_env; cmd_update_agent run"
check "$n: same release waits for its time" 1 "$(grep -c '"check_error":"Zdroj' "$E/same.json")"
status_has "$n: asked again after an update" '"check_error":""'
status_has "$n: the old failure is gone" '"last":null'

n=ua-update
scenario $n "$ua_stubs; wish update 1.2.0; cmd_update_agent run; cmd_update_agent run"
check "$n: installed" 1.2.0 "$(cat "$E/current")"
status_has "$n: ok" '"result":"ok"'
status_has "$n: version" '"installed":"1.2.0"'
status_has "$n: nothing left to offer" '"available":null'
status_has "$n: company part not running" '"company":false'
check "$n: a wish is carried out once" 1 "$(grep -c '^cli update' "$E/../log" 2>/dev/null || grep -c '^cli update' "$work/$n/log")"

# Confirmed, but hub_prev is still there: the Hub sends nothing until it is gone.
n=ua-cleanup
FAIL="DROP DATABASE IF EXISTS hub_prev" scenario $n "$ua_stubs; wish update 1.2.0; cmd_update_agent run"
check "$n: installed" 1.2.0 "$(cat "$E/current")"
status_has "$n: the cleanup is reported as owed" '"cleanup":true'
scenario_again $n "$ua_stubs; recover_pending; cmd_update_agent run"
status_has "$n: gone once it is done" '"cleanup":false'
status_has "$n: and the update stays a success" '"result":"ok"'

n=ua-rolled-back
FAIL="[verify.yaml] up" scenario $n "$ua_stubs; mode manual; wish update 1.2.0; cmd_update_agent run"
current_is "$n: back" 1.1.0
status_has "$n: reported" '"result":"rolled_back"'
status_has "$n: remembered" '"failed_versions":["1.2.0"]'
check "$n: the owner's choices and the wish stay" "yes yes" "$(exists "$E/settings/host/update.json") $(exists "$E/settings/host/request.json")"

n=ua-signature
VRC=4 scenario $n "$ua_stubs; wish update 1.2.0; cmd_update_agent run"
status_has "$n: refused" '"result":"refused"'
status_has "$n: why" 'Podpis vydání nesouhlasí'
hasnt "$n: nothing run" 'cli update'

n=ua-other-version
scenario $n "$ua_stubs; wish update 9.9.9; cmd_update_agent run"
status_has "$n: only the offered one" '"result":"refused"'
hasnt "$n: nothing run" 'cli update'

n=ua-stale
scenario $n "$ua_stubs; mode manual; wish update 1.2.0 '' 2020-01-01T00:00:00Z; cmd_update_agent run"
hasnt "$n: an old wish is ignored" 'cli update'
n=ua-junk
scenario $n "$ua_stubs; printf '{\"id\":\"x\",\"action\":\"rm -rf\"}' >\"\$ENV_DIR/settings/host/request.json\"; cmd_update_agent run"
status_has "$n: ignored" '"request_id":""'

n=ua-auto
scenario $n "$ua_stubs; mode auto; cmd_update_agent run"
check "$n: installed by itself" 1.2.0 "$(cat "$E/current")"
n=ua-outside
scenario $n "$ua_stubs; mode auto; UA_CLOCK=23:59; cmd_update_agent run"
hasnt "$n: nothing outside the window" 'cli update'
n=ua-auto-failed
FAIL="[verify.yaml] up" scenario $n "$ua_stubs; mode auto; cmd_update_agent run; cmd_update_agent run; cmd_update_agent run"
check "$n: a failed version is tried once" 1 "$(grep -c '^cli update' "$work/$n/log")"
n=ua-manual
scenario $n "$ua_stubs; mode manual; cmd_update_agent run"
hasnt "$n: waits for the owner" 'cli update'

n=ua-busy
scenario $n "$ua_stubs; wish check ''; sleep 30 & echo \$! >\"\$HUB_HOME/.t.lock\"; pid_running() { :; }; cmd_update_agent run; kill \$!"
status_has "$n: leaves the wish while another command works" '"request_id":""'

# Cut off in the middle of an update (power, kill -9): the next run says how it ended.
n=ua-cut
scenario $n "$ua_stubs; mode manual; wish update 1.2.0; ua_cli() { kill -9 \$\$; }; cmd_update_agent run"
scenario_again $n "$ua_stubs; cmd_update_agent run"
status_has "$n: reported as returned" '"result":"rolled_back"'
status_has "$n: may be tried again" '"failed_versions":[]'
status_has "$n: idle" '"state":"idle"'

# The owner went back by hand: the automatic mode does not undo that.
n=ua-owner-rollback
scenario $n "$ua_stubs; mode auto; cmd_update_agent run; cmd_rollback --confirm-restore; wish check ''; cmd_update_agent run; cmd_update_agent run"
check "$n: stays on the older version" 1.1.0 "$(cat "$E/current")"
status_has "$n: remembered" '"failed_versions":["1.2.0"]'

# ./hub work tells the pages what was asked for.
n="work-switch"
scenario $n "$ua_stubs; require_running() { :; }; ensure_secret() { :; }; cmd_work enable"
check "$n: enable is recorded" '{"company":true}' "$(cat "$E/settings/host/parts.json" 2>/dev/null)"
scenario_again $n "$ua_stubs; require_running() { :; }; cmd_work disable"
check "$n: disable is recorded" '{"company":false}' "$(cat "$E/settings/host/parts.json" 2>/dev/null)"

# Nothing of a download is unpacked or run unless its verification succeeded,
# whatever else fails on the way, the reports included.
never_runs() { # name
	hasnt "$1: nothing unpacked" '^unpack'
	hasnt "$1: nothing run" '^cli update'
}
no_report='ua_result() { return 1; }'
for c in 1 2 3 4 5 6 7 8 9; do
	n="ua-verify-$c"
	VRC=$c scenario $n "$ua_stubs; wish update 1.2.0; $no_report; cmd_update_agent run"
	never_runs "verify exit $c, report fails"
	n="ua-verify-$c-status"
	VRC=$c scenario $n "$ua_stubs; wish update 1.2.0; write_setting() { return 1; }; cmd_update_agent run"
	never_runs "verify exit $c, status unwritable"
done
for v in "" 9.9.9; do
	n="ua-verify-says-$v"
	VOUT="$v" scenario $n "$ua_stubs; wish update 1.2.0; $no_report; cmd_update_agent run"
	never_runs "verify succeeds but names '$v'"
done
n=ua-guard-stopped
scenario $n "$ua_stubs; wish update 1.2.0; ua_running() { return 1; }; $no_report; cmd_update_agent run"
never_runs "Hub not running, report fails"
n=ua-guard-offer
scenario $n "$ua_stubs; wish update 9.9.9; $no_report; cmd_update_agent run"
never_runs "version not offered, report fails"
n=ua-guard-feed
scenario $n "$ua_stubs; wish update 1.2.0; ua_fetch() { return 1; }; $no_report; cmd_update_agent run"
never_runs "feed unreachable, report fails"
n=ua-guard-key
scenario $n "$ua_stubs; rm \"\$REL_DIR/config/release-keys.txt\"; wish update 1.2.0; $no_report; cmd_update_agent run"
never_runs "no key, report fails"
n=ua-guard-status
scenario $n "$ua_stubs; wish update 1.2.0; write_setting() { return 1; }; cmd_update_agent run"
never_runs "status unwritable"
n=ua-guard-state
scenario $n "$ua_stubs; wish update 1.2.0; ua_save() { return 1; }; cmd_update_agent run"
never_runs "state unwritable"
n=ua-guard-size
scenario $n "$ua_stubs; wish update 1.2.0; ua_fetch() { case \"\$1\" in */s) head -c 70000 /dev/zero >\"\$2\" ;; *) echo x >\"\$2\" ;; esac; }; cmd_update_agent run"
never_runs "download over its limit"
n=ua-verify-file
scenario $n "$ua_stubs; wish update 1.2.0; ua_cli() { log \"cli \$2 \$3\"; }; cmd_update_agent run"
has "$n: the verified file is installed" '^cli update .*/update-agent/download/family-ai-hub-1.2.0.tar.gz$'
check "$n: from a private directory" drwx------ "$(ls -ld "$E/update-agent/download" 2>/dev/null | cut -c1-10)"
n=ua-guard-parts
scenario $n "$ua_stubs; set_profile work on; wish parts ''; $no_report; cmd_update_agent run"
hasnt "no parts.json, report fails: company part untouched" '^cli work'

# After an upgrade from a release that had no helper it is offered once.
ua_bundle='mkdir -p "$FIXTURE/root/scripts"; echo x >"$FIXTURE/root/hub"; echo 1.2.0 >"$FIXTURE/root/VERSION"; ROOT="$FIXTURE/root"
	mkdir -p "$ENV_DIR/releases/1.2.0/compose"; echo "# HUB_SETTINGS_DIR" >"$ENV_DIR/releases/1.2.0/compose/compose.yaml"; use_release 1.2.0 >/dev/null 2>&1 || REL_DIR="$ENV_DIR/releases/1.2.0"; env_set HUB_DEMO false'
n=offer-pipe
scenario $n "$ua_bundle; : >\"\$ENV_DIR/releases/1.1.0/compose/compose.yaml\"; ua_offer 1.1.0 1.2.0"
check "$n: hint without a terminal" "yes no" "$(grep -q 'update-agent enable' "$work/$n/out" && echo yes || echo no) $(exists "$E/update-agent/tool")"
n=offer-yes
scenario $n "$ua_bundle; : >\"\$ENV_DIR/releases/1.1.0/compose/compose.yaml\"; has_terminal() { :; }; echo ano | ua_offer 1.1.0 1.2.0"
check "$n: enabled after asking" yes "$(exists "$E/update-agent/tool/hub")"
n=offer-no
scenario $n "$ua_bundle; : >\"\$ENV_DIR/releases/1.1.0/compose/compose.yaml\"; has_terminal() { :; }; printf 'co\nne\n' | ua_offer 1.1.0 1.2.0"
check "$n: a wrong answer is asked again, no is no" "yes no" "$(grep -q 'napište ano nebo ne' "$work/$n/out" && echo yes || echo no) $(exists "$E/update-agent/tool")"
n=offer-refused
AGENT_FAIL=1 scenario $n "$ua_bundle; : >\"\$ENV_DIR/releases/1.1.0/compose/compose.yaml\"; has_terminal() { :; }; echo ano | ua_offer 1.1.0 1.2.0; echo went-on"
check "$n: a refusal is a warning" "0 yes yes" "$status $(grep -q went-on "$work/$n/out" && echo yes || echo no) $(grep -q 'nepodařilo zapnout' "$work/$n/out" && echo yes || echo no)"
n=offer-later
scenario $n "$ua_bundle; echo '# HUB_SETTINGS_DIR' >\"\$ENV_DIR/releases/1.1.0/compose/compose.yaml\"; has_terminal() { :; }; echo ano | ua_offer 1.1.0 1.2.0"
check "$n: not asked between releases that know it" "no " "$(exists "$E/update-agent/tool") $(cat "$work/$n/out")"
check "cmd_update makes the offer" 1 "$(grep -c '^	ua_offer "\$old" "\$new"$' "$ROOT/scripts/hub.d/release.sh")"

# ./hub doctor on the helper.
doc='ok() { echo "OK $*"; }; bad() { echo "BAD $*"; }; warning() { echo "WARN $*"; }'
n="doc-off"
scenario $n "$ua_stubs; . \"\$SRC/scripts/hub.d/doctor.sh\"; $doc; env_set HUB_DEMO false; check_update_agent"
check "$n: off is fine" yes "$(grep -q '^OK .*update-agent enable' "$work/$n/out" && echo yes || echo "no: $(cat "$work/$n/out")")"
n="doc-on"
scenario $n "$ua_stubs; . \"\$SRC/scripts/hub.d/doctor.sh\"; $doc; ua_enabled() { :; }; write_setting host/status.json \"{\\\"helper_seen\\\":\\\"\$(ua_now)\\\"}\"; check_update_agent"
check "$n: alive" yes "$(grep -q '^OK pomocník' "$work/$n/out" && echo yes || echo "no: $(cat "$work/$n/out")")"
n="doc-silent"
scenario $n "$ua_stubs; . \"\$SRC/scripts/hub.d/doctor.sh\"; $doc; ua_enabled() { :; }; write_setting host/status.json '{\"helper_seen\":\"2020-01-01T00:00:00Z\"}'; check_update_agent"
check "$n: silent" yes "$(grep -q '^WARN .*agent.log' "$work/$n/out" && echo yes || echo "no: $(cat "$work/$n/out")")"

# systemd would expand a dollar sign in ExecStart.
n="ua-unit-dollar"
scenario $n "$ua_stubs; echo '# HUB_SETTINGS_DIR' >\"\$ENV_DIR/releases/1.1.0/compose/compose.yaml\"; uname() { echo Linux; }; systemctl() { :; }; mkdir -p \"\$ENV_DIR/x\"; ENV_DIR=\"\$ENV_DIR/x/a\\\$b\"; ua_enable"
check "$n: escaped" 1 "$(grep -cF '/x/a$$b/' "$work/$n/.config/systemd/user/familyhub-update-t.service")"

n=ua-parts
scenario $n "$ua_stubs; printf '{\"company\":true}' >\"\$ENV_DIR/settings/host/parts.json\"; wish parts ''; cmd_update_agent run"
has "$n: company part switched on" 'cli work'
status_has "$n: ok" 'Firemní část je zapnutá.'
status_has "$n: reports what runs" '"company":true'

# The release is installed but its ./hub did not get the Hub serving (exit 1).
installs_not_serving='ua_cli() { shift; log "cli $1"; echo 1.2.0 >"$ENV_DIR/current"; return 1; }'
n=ua-not-serving
scenario $n "$ua_stubs; $installs_not_serving; mode manual; wish update 1.2.0; cmd_update_agent run"
status_has "$n: reported" '"result":"failed","message":"Verze 1.2.0 je nainstalovaná a data jsou v pořádku, ale Hub neběží.'
status_has "$n: the version is not blamed" '"failed_versions":[]'
status_has "$n: no longer offered" '"available":null'
n=ua-unfinished
scenario $n "$ua_stubs; $installs_not_serving; ua_cli() { shift; echo 1.2.0 >\"\$ENV_DIR/current\"; mkdir \"\$ENV_DIR/journal\"; return 1; }; mode manual; wish update 1.2.0; cmd_update_agent run"
status_has "$n: an unfinished operation is a failure of the version" '"failed_versions":["1.2.0"]'

# The mode or the window changed while the release was being downloaded.
leaves='ua_fetch() { case "$2" in *.sig) LEAVE ;; esac; echo x >"$2"; }'
i=0
for change in 'mode manual' 'ua_in_window() { false; }'; do
	i=$((i + 1))
	n="ua-window-closed-$i"
	scenario $n "$ua_stubs; ${leaves/LEAVE/$change}; mode auto; cmd_update_agent run"
	current_is "$n: not installed" 1.1.0
	hasnt "$n: nothing run" 'cli update'
	status_has "$n: idle and nothing to report" '"state":"idle","company":false,"request_id":"","last":null,"failed_versions":[]'
	check "$n: the download is removed" no "$(exists "$E/update-agent/download")"
	scenario_again $n "$ua_stubs; mode auto; cmd_update_agent run"
	current_is "$n: the next window installs it" 1.2.0
done
n=ua-button-closed
scenario $n "$ua_stubs; mode auto; ${leaves/LEAVE/mode manual}; wish update 1.2.0; cmd_update_agent run"
current_is "$n: the button does not ask about the window" 1.2.0

# The wish is compared with what runs, not with what the settings say.
parts_off='ua_work_ps() { :; }; set_profile work on; load_env; printf "{\"company\":true}" >"$ENV_DIR/settings/host/parts.json"; wish parts ""'
n=ua-parts-stopped
scenario $n "$ua_stubs; $parts_off; cmd_update_agent run"
has "$n: switched on although the settings already say so" 'cli work'
status_has "$n: ok" '"result":"ok","message":"Firemní část je zapnutá."'
n=ua-parts-cannot
scenario $n "$ua_stubs; $parts_off; ua_cli() { shift; log \"cli \$1\"; return 1; }; cmd_update_agent run"
status_has "$n: no success without a running service" '"result":"failed","message":"Změna firemní části se nezdařila.'

d="$work/window"
for c in "03:00 05:00 04:00 yes" "03:00 05:00 05:00 no" "22:00 02:00 23:30 yes" "22:00 02:00 01:00 yes" "22:00 02:00 12:00 no"; do
	# shellcheck disable=SC2086 # four words
	set -- $c
	check "window $1-$2 at $3" "$4" "$(run "$work" /x ". '$ROOT/scripts/hub.d/update.sh'; ua_in_window $1 $2 $3 && echo yes || echo no")"
done

for os in Darwin Linux; do
	n="ua-enable-$os"
	scenario $n "echo '# HUB_SETTINGS_DIR' >\"\$ENV_DIR/releases/1.1.0/compose/compose.yaml\"; uname() { echo $os; }; launchctl() { log \"launchctl \$*\"; }; systemctl() { log \"systemctl \$*\"; }
		cmd_update_agent enable; cmd_update_agent status"
	d="$work/$n"
	if [ $os = Darwin ]; then unit="$d/Library/LaunchAgents/cz.familyhub.update.t.plist"; else unit="$d/.config/systemd/user/familyhub-update-t.service"; fi
	check "$n: unit written" yes "$(exists "$unit")"
	check "$n: it runs the kept copy" yes "$(grep -q 'update-agent/tool/hub' "$unit" 2>/dev/null && [ -f "$E/update-agent/tool/hub" ] && echo yes || echo no)"
	has "$n: loaded" "$([ $os = Darwin ] && echo 'launchctl load -w' || echo 'systemctl --user enable --now')"
done

# Two changing commands over one environment must not run side by side.
test_lock() {
	local d="$work/lock" holder args out lock
	mkdir -p "$d/bin" "$d/home/t"
	lock="$d/home/.t.lock"
	printf '#!/bin/sh\necho "$*" >>"%s/docker.log"\n' "$d" >"$d/bin/docker"
	chmod +x "$d/bin/docker"
	printf "HUB_DEMO='true'\n" >"$d/home/t/env"
	echo 1.0.0 >"$d/home/t/current"
	mkdir -p "$d/home/t/releases/1.0.0/compose"
	cp "$ROOT/compose/compose.yaml" "$d/home/t/releases/1.0.0/compose/"
	echo 1.0.0 >"$d/home/t/releases/1.0.0/VERSION"
	hub_t() { PATH="$d/bin:$PATH" HOME="$d" HUB_HOME="$d/home" LOCK_WAIT=2 "$BASH" "$ROOT/hub" "$@" --env t </dev/null 2>&1; }
	"$BASH" -c 'sleep 60; : hub' &
	holder=$!
	echo "$holder" >"$lock"
	while IFS= read -r args; do
		: >"$d/docker.log"
		# shellcheck disable=SC2086
		out="$(hub_t $args)"
		check "lock: $args refused" 1 "$?"
		case "$out" in *"jiná operace ./hub (PID $holder)"*) ;; *) check "lock: $args message" refusal "$out" ;; esac
		check "lock: $args touched nothing" "" "$(cat "$d/docker.log")"
	done <<'ARGS'
install --demo
start
stop
update 9.9.9
rollback
restore --key k --replace f
uninstall
uninstall --purge
backup-schedule --hours 1
tunnel enable
work enable
work disable
ARGS
	for args in status backup-schedule "tunnel status" "restore --check nothing"; do
		# shellcheck disable=SC2086
		case "$(hub_t $args)" in *"jiná operace"*) check "lock: $args allowed" allowed refused ;; esac
	done
	check "lock: kept for its owner" "$holder" "$(cat "$lock")"
	kill "$holder" && wait "$holder" 2>/dev/null
	# The owner is dead: the next command takes over and leaves no lock, whether
	# it succeeds or not.
	hub_t stop >/dev/null
	check "lock: stale one taken over" "0 gone" "$? $([ -e "$lock" ] && echo left || echo gone)"
	: >"$lock"
	hub_t stop >/dev/null
	check "lock: empty one taken over" "0 gone" "$? $([ -e "$lock" ] && echo left || echo gone)"
	hub_t uninstall --nonsense >/dev/null
	check "lock: released after an error" "1 gone" "$? $([ -e "$lock" ] && echo left || echo gone)"
	# Many at once over a dead lock: exactly one gets it.
	echo "$holder" >"$lock"
	for args in 1 2 3 4 5 6 7 8; do
		HUB_HOME="$d/home" HOME="$d" "$BASH" -c '. "$1/scripts/hub.d/common.sh"; . "$1/scripts/hub.d/journal.sh"; ENV_NAME=t; lock_env && echo got && sleep 8; : hub' hub "$ROOT" 2>/dev/null &
	done >"$d/winners"
	wait
	check "lock: one winner" 1 "$(grep -c got "$d/winners")"
}
test_lock

# Local apps: what cannot be measured, backed up or carried over never looks fine.
test_apps() {
	local d="$work/apps" out
	mkdir -p "$d/bin" "$d/m" "$d/env/backups"
	# du fails for the volume "b" after printing a partial figure.
	cat >"$d/bin/du" <<'DU'
#!/bin/sh
case "$2" in b) echo "4	b"; exit 1 ;; esac
[ -z "${DU_EMPTY:-}" ] || exit 0
[ -z "${DU_ONCE:-}" ] || [ -e "$DU_ONCE" ] || { : >"$DU_ONCE"; exit 1; }
echo "7	$2"
DU
	printf '#!/bin/sh\nshift\ncase " $* " in *" ${HANGS:-nothing} "*) exit 124 ;; esac\nexec "$@"\n' >"$d/bin/timeout"
	chmod +x "$d/bin/du" "$d/bin/timeout"
	cat >"$d/sizes.sh" <<'STUB'
. "$SRC/scripts/hub.d/apps.sh"
docker() {
	[ -z "${DOCKER_BROKEN:-}" ] || return 1
	local a script="${!#}"
	for a in "$@"; do case "$a" in *:/m/*) a="${a#*:/m/}" && mkdir -p "$D/m/${a%:ro}" ;; esac; done
	PATH="$D/bin:$PATH" sh -c "${script/cd \/m/cd $D/m}"
}
APPS_IMAGE=x APPS_ENV=t
eval "real_docker_stub() $(declare -f docker | sed 1d)"
docker() { [ "$1" != rm ] || return 0; real_docker_stub "$@"; }
STUB
	out="$(SRC="$ROOT" D="$d" "$BASH" -c ". '$d/sizes.sh'; apps_sizes a b c" 2>&1)"
	check "apps: one failed measurement is that volume's alone" \
		'[{"Name":"a","KB":7},{"Name":"b","KB":-1},{"Name":"c","KB":7}]' "$out"
	out="$(SRC="$ROOT" D="$d" DOCKER_BROKEN=1 "$BASH" -c ". '$d/sizes.sh'; set -euo pipefail; apps_sizes a c" 2>&1)"
	check "apps: no measurement at all does not stop the pass" \
		'0 []' "$? $out"

	# A chain of directories or a heap of empty files is over any limit, and is
	# not walked to its end.
	rm -rf "$d/m" && mkdir -p "$d/m/deep/1/2/3/4/5" "$d/m/many"
	(cd "$d/m/many" && touch 1 2 3 4 5 6 7 8 9)
	out="$(SRC="$ROOT" D="$d" "$BASH" -c ". '$d/sizes.sh'; apps_max_depth=4; apps_sizes deep a" 2>&1)"
	check "apps: too deep is over the limit" '[{"Name":"a","KB":7},{"Name":"deep","KB":1099511627776},{"Name":"many","KB":12}]' "$out"
	rm -rf "$d/m/deep"
	out="$(SRC="$ROOT" D="$d" "$BASH" -c ". '$d/sizes.sh'; apps_max_entries=8; apps_sizes many a" 2>&1)"
	check "apps: too many entries are over the limit" '[{"Name":"a","KB":7},{"Name":"many","KB":1099511627776}]' "$out"
	out="$(SRC="$ROOT" D="$d" "$BASH" -c ". '$d/sizes.sh'; apps_sizes many" 2>&1)"
	check "apps: names and headers are counted" '[{"Name":"a","KB":7},{"Name":"many","KB":12}]' "$out"
	# Nothing that goes wrong while measuring reads as small.
	rm -rf "$d/m" && mkdir -p "$d/m"
	local bad
	for bad in DU_EMPTY=1 HANGS=du HANGS=find HANGS=-mindepth; do
		out="$(env SRC="$ROOT" D="$d" "$bad" "$BASH" -c ". '$d/sizes.sh'; apps_sizes a" 2>&1)"
		check "apps: unknown size ($bad)" '[{"Name":"a","KB":-1}]' "$out"
	done
	out="$(SRC="$ROOT" D="$d" DU_ONCE="$d/once" "$BASH" -c ". '$d/sizes.sh'; apps_sizes a" 2>&1)"
	check "apps: one failed measurement is repeated" '[{"Name":"a","KB":7}]' "$out"

	cat >"$d/backup.sh" <<'STUB'
for f in common mcp apps; do . "$SRC/scripts/hub.d/$f.sh"; done
ENV_NAME=t ENV_DIR="$D/env" HUB_IMAGE=x
env_get() { echo 1000; }
info() { echo "$*"; }
warn() { echo "$*" >&2; }
apps_halt() { :; }
docker() {
	case "$1 $2" in
	"volume ls") echo familyhub-t-app-notes-11111111-data ;;
	"volume inspect") echo 11111111-1111-1111-1111-111111111111 ;;
	"run --rm")
		case "$*" in *apps-pack*)
			[ -z "${PACK_FAILS:-}" ] || return 1
			echo "11111111-1111-1111-1111-111111111111--notes ${LEFT:-error}"
			;;
		esac
		;;
	esac
}
STUB
	out="$(SRC="$ROOT" D="$d" "$BASH" -c ". '$d/backup.sh'; set -euo pipefail; apps_backup hub-1.age; echo \"missing:\$APPS_MISSING\"" 2>&1)"
	check "apps: a backup without an app says so" "missing: notes" "$(printf '%s\n' "$out" | grep '^missing:')"
	check "apps: and is not called complete" 1 "$(printf '%s\n' "$out" | grep -c 'NEÚPLNÁ')"
	check "apps: noted for doctor and the page" "11111111-1111-1111-1111-111111111111 notes error" "$(cat "$d/env/apps/backup-missing" 2>/dev/null)"

	SRC="$ROOT" D="$d" "$BASH" -c ". '$d/backup.sh'; set -uo pipefail
		apps_halt() { echo halt >>\"\$D/order.calls\"; }
		docker() { case \"\$*\" in *apps-pack*) echo pack >>\"\$D/order.calls\" ;; 'volume ls'*) echo familyhub-t-app-notes-11111111-data ;; 'volume inspect'*) echo 11111111-1111-1111-1111-111111111111 ;; esac; }
		apps_backup hub-3.age" >/dev/null 2>&1
	check "apps: stopped before their data are copied" "halt pack" "$(paste -sd' ' - <"$d/order.calls" 2>/dev/null)"

	# The family's backup is made though the apps' fails, and a packing that
	# takes too long is ended.
	cat >"$d/family.sh" <<'STUB'
. "$D/backup.sh"
. "$SRC/scripts/hub.d/data.sh"
realm_postgres() { echo postgres; }
work_installed() { return 1; }
require_running() { :; }
run_backup() { echo "$D/env/backups/hub-1.age"; }
mcp_release() { return 0; }
apps_backup() { return 1; }
STUB
	out="$(SRC="$ROOT" D="$d" "$BASH" -c ". '$d/family.sh'; set -euo pipefail; cmd_backup && echo went-on" 2>&1)"
	check "apps: their failure is a warning, not the end of the backup" "1 1" \
		"$(printf '%s\n' "$out" | grep -c '^went-on') $(printf '%s\n' "$out" | grep -c 'aplikací.*selhala')"
	cat >"$d/slow.sh" <<'STUB'
. "$D/backup.sh"
docker() {
	echo "$*" >>"$D/slow.calls"
	case "$1 $2" in
	"volume ls") echo familyhub-t-app-notes-11111111-data ;;
	"volume inspect") echo 11111111-1111-1111-1111-111111111111 ;;
	"run --rm") case "$*" in *apps-pack*) exec sleep 30 ;; esac ;;
	esac
}
STUB
	: >"$d/slow.calls"
	out="$(SRC="$ROOT" D="$d" APPS_STEP_SECONDS=2 "$BASH" -c ". '$d/slow.sh'; set -uo pipefail; apps_backup hub-2.age || echo failed" 2>/dev/null)"
	check "apps: packing has a time limit, and its container is removed" "1 1" \
		"$(printf '%s\n' "$out" | grep -c '^failed') $(grep -c '^rm -f familyhub-t-apps-pack' "$d/slow.calls")"

	: >"$d/env/backups/hub-20260101.age"
	cat >"$d/follow.sh" <<'STUB'
. "$D/backup.sh"
apps_backup() { echo try >>"$D/tries"; return 1; }
STUB
	SRC="$ROOT" D="$d" "$BASH" -c ". '$d/follow.sh'; set -euo pipefail; apps_backup_follow; apps_backup_follow" >/dev/null 2>&1
	check "apps: a failed follow-up backup is not retried at once" "0 1" "$? $(grep -c try "$d/tries")"

	# Overwriting app data needs a complete copy of the current ones, or a yes.
	cat >"$d/safety.sh" <<'STUB'
. "$D/backup.sh"
. "$SRC/scripts/hub.d/data.sh"
realm_postgres() { echo postgres; }
dc() { echo id; }
run_backup() { echo "$D/env/backups/pre.age"; }
apps_backup() { APPS_MISSING="${MISSING:-}"; [ -z "${PACK_FAILS:-}" ]; }
STUB
	local code="set -euo pipefail; safety_backup family pre-restore >/dev/null; apps_safe; echo went-on"
	check "apps: complete safety copy, no question" went-on \
		"$(echo | SRC="$ROOT" D="$d" "$BASH" -c ". '$d/safety.sh'; $code" 2>/dev/null)"
	check "apps: failed safety copy stops without a yes" "" \
		"$(echo | SRC="$ROOT" D="$d" PACK_FAILS=1 "$BASH" -c ". '$d/safety.sh'; $code" 2>/dev/null)"
	check "apps: incomplete safety copy stops without a yes" "" \
		"$(echo | SRC="$ROOT" D="$d" MISSING=" notes" "$BASH" -c ". '$d/safety.sh'; $code" 2>/dev/null)"
	check "apps: confirmed, it goes on" went-on \
		"$(echo "bez zálohy aplikací t" | SRC="$ROOT" D="$d" PACK_FAILS=1 "$BASH" -c ". '$d/safety.sh'; $code" 2>/dev/null)"
}
test_apps

# What an install may run, how long it may take and what it leaves behind.
test_apps_install() {
	local d="$work/install" out
	mkdir -p "$d/env/apps/u" "$d/hub"
	cat >"$d/stub.sh" <<'STUB'
for f in common journal mcp apps; do . "$SRC/scripts/hub.d/$f.sh"; done
APPS_ENV=t APPS_ENV_DIR="$D/env" APPS_IMAGE=hubimg ENV_NAME=t ENV_DIR="$D/env" HUB_HOME="$D/hub"
APPS_INTERRUPT="$D/hub/.t.interrupt" APPS_CHECK_SECONDS=1
info() { echo "$*"; }
warn() { echo "$*" >&2; }
die() { echo "die: $*" >&2; exit 1; }
apps_volume() { :; }
apps_registry_allowed() { :; }
apps_hub_container() { echo egress; }
apps_hubd_in() {
	case "$1" in
	failed) echo "failed $*" >>"$D/calls"; cat >"$D/why" ;;
	over) # stands for the rule in hubd, which has tests of its own
		[ -z "${HUBD_BROKEN:-}" ] || return 1
		case "$(cat)" in "" | "[]" | *'"KB":-'*) echo unknown ;; *'"KB":3000000'*) echo over ;; *) echo ok ;; esac
		;;
	render) cat >/dev/null; printf 'project=p\nuser=1:1\ninstall=%s\ndata=d\ncode=c\n' "${INSTALL:-no}" ;;
	image-pick) cat >/dev/null; echo "ok sha256:$(printf 'd%.0s' {1..64})" ;;
	*) cat >/dev/null ;;
	esac
}
apps_hubd() { apps_hubd_in "$@" </dev/null; }
apps_sizes() {
	sleep "${MEASURE:-0}"
	printf '%s' "${SIZES-[{\"Name\":\"$1\",\"KB\":${CODE_KB:-1}\}]}"
}
mcp_wanted() { return "${WANTED:-0}"; }
docker() {
	echo "$*" >>"$D/calls"
	case "$1 $2" in
	"context show") echo default ;;
	"version -f") echo arm64 ;;
	"image inspect")
		local last="${!#}"
		case "$*" in *Config.Volumes*) echo null ;; *.Size*) echo 100 ;; *" -f "*) grep -F -- " $last" "$D/images" | head -n 1 | cut -d' ' -f1 | grep . ;; *) echo '[{}]' ;; esac
		;;
	"image ls") cut -d' ' -f1 "$D/images" ;;
	"image rm") case " ${BUSY:-} " in *" $3 "*) return 1 ;; esac ;;
	"pull -q")
		[ -z "${PULL_FAILS:-}" ] || return 1
		[ -z "${SLOW:-}" ] || exec sleep 30
		echo "${NEW_ID:-sha256:new} $3" >>"$D/images"
		;;
	"run --rm") case "$*" in *df*) printf 'h\no 1 1 99999999\n' ;; esac ;;
	"inspect --size") echo 100 ;;
	"ps -aq") case "$*" in *ancestor=sha256:used*) echo box ;; esac ;;
	"compose -f")
		case "$*" in *" run "*) [ -z "${SLOW_RUN:-}" ] || exec sleep 30 ;; esac
		;;
	esac
}
STUB
	app() { # [env...] -- reference kind
		: >"$d/calls"
		rm -f "$d/why" "$d/env/apps/u/"*
		env SRC="$ROOT" D="$d" "$@"
	}
	install='set -euo pipefail; . "$D/stub.sh"; rc=0; apps_install u demo "$KIND" "$REF" || rc=$?; echo "rc=$rc"'
	printf 'sha256:old reg.example/a:1\n' >"$d/images"

	out="$(app KIND=image REF=reg.example/a:1 "$BASH" -c "$install" 2>&1)"
	local picked
	picked="reg.example/a@sha256:$(printf 'd%.0s' {1..64})"
	check "install: a registry image is asked for again though it is here" "rc=0 1" "$out $(grep -c "^pull -q $picked$" "$d/calls")"
	out="$(app KIND=image REF=reg.example/a:1 PULL_FAILS=1 "$BASH" -c "$install" 2>&1)"
	check "install: what the registry does not give is not run from here" "0 1" \
		"$(grep -c ' create app' "$d/calls") $(grep -c '^failed' "$d/calls")"
	out="$(app KIND=image REF=sha256:abc "$BASH" -c "$install" 2>&1)"
	check "install: an image of this computer needs the owner's yes" "0 1" \
		"$(grep -c '^pull\|^image inspect\| create app' "$d/calls") $(grep -c 'allow-local sha256:abc' "$d/why")"
	# Nothing retries a failed install by itself: saving the app again does.
	check "install: said what retries it after the yes" 1 "$(grep -c 'uložte znovu' "$d/why")"
	echo sha256:abc >"$d/env/apps/allowed-local"
	out="$(app KIND=image REF=sha256:abc "$BASH" -c "$install" 2>&1)"
	check "install: allowed, it runs without a pull" "rc=0 0 1" \
		"$out $(grep -c '^pull' "$d/calls") $(grep -c ' create app' "$d/calls")"

	# What this Hub pulled and nothing needs goes; the rest stays.
	printf 'sha256:old reg.example/old:1\n' >"$d/images"
	rm -f "$d/env/apps/pulled"
	app KIND=image REF=reg.example/old:1 NEW_ID=sha256:old "$BASH" -c "$install" >/dev/null 2>&1
	check "install: an image that was here before is not recorded" "" "$(cat "$d/env/apps/pulled" 2>/dev/null)"
	: >"$d/images"
	app KIND=image REF=reg.example/b:1 "$BASH" -c "$install" >/dev/null 2>&1
	check "install: a new one is" "sha256:new ${picked/\/a@//b@}" "$(cat "$d/env/apps/pulled" 2>/dev/null)"
	printf 'sha256:new reg.example/b:1\nsha256:used reg.example/c:1\nsha256:kept reg.example/d:1\nsha256:was reg.example/e:1\n' >"$d/env/apps/pulled"
	printf 'sha256:new reg.example/b:1\nsha256:used reg.example/c:1\nsha256:kept reg.example/d:1\nsha256:other reg.example/e:1\n' >"$d/images"
	app BUSY=reg.example/d:1 "$BASH" -c '. "$D/stub.sh"; set -euo pipefail; apps_images_clean' >/dev/null 2>&1
	check "images: only an unused one of the Hub is removed" "image rm reg.example/b:1|image rm reg.example/d:1|" \
		"$(grep '^image rm' "$d/calls" | tr '\n' '|')"
	check "images: what stays in use stays recorded" "sha256:used reg.example/c:1|sha256:kept reg.example/d:1|" \
		"$(tr '\n' '|' <"$d/env/apps/pulled")"

	# Time, place and the owner's stop end an install.
	out="$(app KIND=image REF=reg.example/a:1 SLOW=1 APPS_STEP_SECONDS=2 "$BASH" -c "$install" 2>&1)"
	check "install: a pull that takes too long ends and says so" "1 1" \
		"$(grep -c '^failed' "$d/calls") $(grep -c 'déle než' "$d/why")"
	out="$(app KIND=npm REF=x@1.0.0 INSTALL=yes SLOW_RUN=1 CODE_KB=3000000 APPS_STEP_SECONDS=20 "$BASH" -c "$install" 2>&1)"
	check "install: code beyond the limit ends it" "1 1" \
		"$(grep -c '^failed' "$d/calls") $(grep -c 'víc místa' "$d/why")"
	out="$(app KIND=npm REF=x@1.0.0 INSTALL=yes CODE_KB=3000000 "$BASH" -c "${install/apps_install u/APPS_CHECK_SECONDS=100; apps_install u}" 2>&1)"
	check "install: also when it ended before it was measured" "1 0" \
		"$(grep -c '^failed' "$d/calls") $(grep -c ' create app' "$d/calls")"
	local bad
	for bad in 'SIZES=' 'SIZES=[]' 'SIZES=[{"Name":"c","KB":-1}]' HUBD_BROKEN=1; do
		out="$(app KIND=npm REF=x@1.0.0 INSTALL=yes "$bad" "$BASH" -c "$install" 2>&1)"
		check "install: an unknown size is over the limit ($bad)" "1 0 1" \
			"$(grep -c '^failed' "$d/calls") $(grep -c ' create app' "$d/calls") $(grep -c 'velikost nejde změřit' "$d/why")"
	done
	local began=$SECONDS
	out="$(app KIND=npm REF=x@1.0.0 INSTALL=yes SLOW_RUN=1 MEASURE=4 APPS_STEP_SECONDS=8 "$BASH" -c "$install" 2>&1)"
	check "install: the limit of time is real time, measuring included" "1 yes" \
		"$(grep -c 'déle než' "$d/why") $([ $((SECONDS - began)) -lt 25 ] && echo yes || echo $((SECONDS - began)))"
	out="$(app KIND=npm REF=x@1.0.0 INSTALL=yes SLOW_RUN=1 WANTED=1 APPS_STEP_SECONDS=20 "$BASH" -c "$install" 2>&1)"
	check "install: switching the part off interrupts it, and it is no failure" "rc=75 0 1" \
		"$out $(grep -c '^failed' "$d/calls") $(grep -c '^ps -aq.*cz.familyhub.app=u' "$d/calls")"
	: >"$d/hub/.t.interrupt"
	out="$(app KIND=image REF=reg.example/a:1 SLOW=1 APPS_STEP_SECONDS=20 "$BASH" -c "$install" 2>&1)"
	check "install: a waiting command interrupts it" "rc=75" "$out"

	# A question nobody answered is never "nothing there" or "go on".
	local fn asked
	for fn in 'apps_halt:ps -q' 'apps_down:ps -aq' 'apps_down:network ls' 'apps_uninstall:volume ls' 'apps_forget:volume ls' 'apps_data_volumes:volume ls'; do
		asked="${fn#*:}" fn="${fn%%:*}"
		out="$(app ASKED="$asked" "$BASH" -c ". \"\$D/stub.sh\"; set -uo pipefail; apps_env() { :; }; setting_rm() { :; }
			docker() { [ \"\$1 \$2\" != \"\$ASKED\" ]; }; $fn && echo done" 2>/dev/null)"
		check "apps: $fn does not take an unanswered '$asked' for nothing there" "" "$out"
		mkdir -p "$d/env/apps/u"
	done
	printf 'sha256:new reg.example/b:1\n' | tee "$d/env/apps/pulled" >"$d/images"
	app "$BASH" -c '. "$D/stub.sh"; set -uo pipefail
		docker() { echo "$*" >>"$D/calls"; case "$1 $2" in "ps -aq") return 1 ;; "image inspect") echo sha256:new ;; esac; }
		apps_images_clean' >/dev/null 2>&1
	check "images: not removed when their users cannot be listed" "0 sha256:new reg.example/b:1" \
		"$(grep -c '^image rm' "$d/calls") $(cat "$d/env/apps/pulled")"
	rm -f "$d/hub/.t.interrupt"
	out="$(app KIND=npm REF=x@1.0.0 INSTALL=yes SLOW_RUN=1 WANTED=2 APPS_STEP_SECONDS=20 "$BASH" -c "$install" 2>&1)"
	check "install: a switch nobody can read interrupts it too" "rc=75 0" "$out $(grep -c '^failed' "$d/calls")"

	# ./hub stop waits for an install to give way; other commands do not.
	# The holders name themselves "hub", as pid_running expects.
	cat >"$d/hub-lock.sh" <<'STUB'
. "$D/stub.sh"
set -euo pipefail
( for _ in 1 2 3 4 5 6 7 8 9 10; do [ ! -e "$APPS_INTERRUPT" ] || break; sleep 1; done; rm -f "$HUB_HOME/.t.lock" ) >/dev/null 2>&1 &
printf '%s\n' $! >"$HUB_HOME/.t.lock"
lock_env
echo "got $([ -e "$APPS_INTERRUPT" ] && echo stale || echo clean)"
STUB
	rm -f "$d/hub/.t.interrupt"
	out="$(SRC="$ROOT" D="$d" LOCK_INTERRUPT=1 "$BASH" "$d/hub-lock.sh" 2>&1)"
	check "stop: asks a running install to give way and takes over" "got clean" "$out"
	"$BASH" -c 'sleep 40; :' hub-holder >/dev/null 2>&1 &
	local holder=$!
	printf '%s\n' "$holder" >"$d/hub/.t.lock"
	out="$(SRC="$ROOT" D="$d" "$BASH" -c '. "$D/stub.sh"; lock_env; echo got' 2>&1)"
	check "other commands: refused at once, nothing interrupted" "0 0" \
		"$(printf '%s' "$out" | grep -c '^got') $([ -e "$d/hub/.t.interrupt" ] && echo 1 || echo 0)"
	out="$(SRC="$ROOT" D="$d" LOCK_INTERRUPT=1 LOCK_WAIT=2 "$BASH" -c '. "$D/stub.sh"; lock_env; echo got' 2>&1)"
	check "stop: gives up after a while" "1" "$(printf '%s' "$out" | grep -c 'probíhá jiná operace')"
	kill "$holder" 2>/dev/null
	rm -f "$d/hub/.t.lock" "$d/hub/.t.interrupt"
}
test_apps_install

# What must stop does so before any volume is measured.
test_apps_order() {
	local d="$work/order" out
	mkdir -p "$d/env/settings/host" "$d/env/apps"
	: >"$d/env/apps/accepted.json"
	cat >"$d/order.sh" <<'STUB'
. "$SRC/scripts/hub.d/apps.sh"
APPS_ENV=t APPS_ENV_DIR="$D/env" APPS_IMAGE=x
apps_prepare() { :; }
apps_hub_container() { :; }
apps_inspect() { echo '[]'; }
apps_sizes() { echo measure >>"$D/log"; echo '[]'; }
apps_install() { echo install >>"$D/log"; }
apps_start() { echo start >>"$D/log"; }
apps_hubd_in() {
	cat >/dev/null
	case "$1" in
	plan) [ -e "$D/planned" ] || printf 'stop c1\nrm c2\ndisconnect n g\nrmnet n\nrmvol v\ninstall i s k r\nstart i s c3\n' && : >"$D/planned" ;;
	esac
}
docker() { case "$1 ${2:-}" in "stop "* | "rm "* | "network disconnect" | "network rm" | "volume rm") echo "$1" >>"$D/log" ;; "volume ls") echo v ;; esac; }
STUB
	SRC="$ROOT" D="$d" "$BASH" -c ". '$d/order.sh'; set -euo pipefail; apps_reconcile" >/dev/null 2>&1
	check "apps: stops and removals come before the measuring" "0 stop rm network network volume measure" \
		"$? $(head -n 6 "$d/log" | paste -sd' ' -)"
	check "apps: and nothing is started or installed before it" 0 "$(sed -n '1,/measure/p' "$d/log" | grep -cE 'start|install')"

	cat >"$d/restore.sh" <<'STUB'
for f in common journal mcp apps; do . "$SRC/scripts/hub.d/$f.sh"; done
ENV_NAME=t ENV_DIR="$D/env" HUB_IMAGE=x
env_get() { echo 1000; }
info() { echo "$*"; }
docker() { :; }
dc() { # the second app was removed: only a query that leaves those out hides it
	[ -z "${PSQL_FAILS:-}" ] || return 1
	echo 11111111-1111-1111-1111-111111111111
	case "$*" in *"state <> 'removed'"*) ;; *) echo 22222222-2222-2222-2222-222222222222 ;; esac
}
apps_archive() { shift 2; echo "unpack ${APPS_TARGET:-} ${APPS_ONLY:-}" >"$D/unpacked"; }
STUB
	mkdir -p "$d/staging" "$d/env/journal"
	printf '%s\n' 11111111-1111-1111-1111-111111111111--notes 22222222-2222-2222-2222-222222222222--old >"$d/staging/apps.names"
	out="$(SRC="$ROOT" D="$d" "$BASH" -c ". '$d/restore.sh'; set -euo pipefail; apps_restore '$d/staging' file.age" 2>&1)"
	check "apps: only apps that stay get their data back" \
		"0 unpack /data 11111111-1111-1111-1111-111111111111--notes" "$? $(cat "$d/unpacked" 2>/dev/null)"
	check "apps: the owner hears where the rest stays" 1 "$(printf '%s\n' "$out" | grep -c 'old.*zůstávají v záloze')"
	rm -f "$d/unpacked"
	SRC="$ROOT" D="$d" PSQL_FAILS=1 "$BASH" -c ". '$d/restore.sh'; set -euo pipefail; apps_restore '$d/staging' file.age" >/dev/null 2>&1
	check "apps: without the list no data is written" "1 no" "$? $([ -e "$d/unpacked" ] && echo yes || echo no)"
	# A name from the archive becomes a path of a volume: only the Hub's own form.
	local bad
	for bad in '11111111-1111-1111-1111-111111111111--notes:/etc' '11111111-1111-1111-1111-111111111111--..' 'x/11111111-1111-1111-1111-111111111111--notes'; do
		printf '%s\n' "$bad" >"$d/staging/apps.names"
		SRC="$ROOT" D="$d" "$BASH" -c ". '$d/restore.sh'; set -euo pipefail; apps_restore '$d/staging' file.age" >/dev/null 2>&1
		check "apps: a foreign name in the archive is refused ($bad)" "1 no" "$? $([ -e "$d/unpacked" ] && echo yes || echo no)"
	done
}
test_apps_order

# Volumes of apps go with --purge and only with it, whether or not they carry a
# Compose project label: they are found by the label of the environment.
test_apps_volumes_uninstall() {
	local d="$work/appuninstall" all mode status
	mkdir -p "$d"
	cat >"$d/stub.sh" <<'STUB'
for f in common mcp apps ops; do . "$SRC/scripts/hub.d/$f.sh"; done
ENV_NAME=t ENV_DIR="$D/env" HUB_HOME_FROM=env
claim_project() { :; }; ua_disable() { :; }; confirm_typed() { :; }; info() { :; }
apps_env() { APPS_ENV=t APPS_ENV_DIR="$ENV_DIR"; }; apps_images_clean() { :; }; owner_volume() { echo familyhub-t-owner; }
# Compose removes the volumes its file names, not one of a newer release.
dc_all() { case "$*" in *--volumes*) sed -i.old '/^familyhub-t_pgdata /d' "$D/volumes" ;; esac; }
docker() {
	case "$1 $2" in
	"volume ls") local f="${!#}" && grep -F -- " ${f#label=} " "$D/volumes" | cut -d' ' -f1 || true ;;
	"volume rm")
		if [ "${!#}" = "${FAILS:-}" ]; then return 1; fi
		# Like Docker: without -f a volume that is gone is an error.
		[ "$3" = -f ] || grep -q "^${!#} " "$D/volumes" || return 1
		sed -i.old "/^${!#} /d" "$D/volumes"
		;;
	esac
}
STUB
	all="$(printf '%s \n' \
		'familyhub-t-app-a-11111111-data cz.familyhub.env=t' \
		'familyhub-t-app-b-22222222-data cz.familyhub.env=t com.docker.compose.project=familyhub-t-app-b' \
		'familyhub-t-app-b-22222222-code cz.familyhub.env=t com.docker.compose.project=familyhub-t' \
		'familyhub-t_pgdata com.docker.compose.project=familyhub-t' \
		'familyhub-t_newer com.docker.compose.project=familyhub-t' \
		'familyhub-t-bridge' 'familyhub-t-owner x' 'familyhub-u-app-c-33333333-data cz.familyhub.env=u')"
	for mode in '' --purge; do
		rm -rf "$d/env" && mkdir -p "$d/env" && printf '%s\n' "$all" >"$d/volumes"
		SRC="$ROOT" D="$d" "$BASH" -c ". '$d/stub.sh'; set -euo pipefail; cmd_uninstall $mode"
		status=$?
		if [ -z "$mode" ]; then
			check "uninstall: keeps the volumes of apps" "0 $all" "$status $(cat "$d/volumes")"
		else
			check "uninstall --purge: removes every volume of this environment's apps" \
				"0 familyhub-u-app-c-33333333-data" "$status $(cut -d' ' -f1 "$d/volumes")"
		fi
	done
	# Cut off at any volume, the same command finishes it.
	local at
	for at in familyhub-t-app-b-22222222-code familyhub-t_newer familyhub-t-owner; do
		rm -rf "$d/env" && mkdir -p "$d/env" && printf '%s\n' "$all" >"$d/volumes"
		SRC="$ROOT" D="$d" FAILS="$at" "$BASH" -c ". '$d/stub.sh'; set -euo pipefail; die() { exit 1; }; cmd_uninstall --purge" 2>/dev/null
		status=$?
		SRC="$ROOT" D="$d" "$BASH" -c ". '$d/stub.sh'; set -euo pipefail; cmd_uninstall --purge"
		check "uninstall --purge: fails at $at, repeated it finishes" \
			"1 0 familyhub-u-app-c-33333333-data" "$status $? $(cut -d' ' -f1 "$d/volumes")"
	done
}
test_apps_volumes_uninstall

# The data of a restore take the place of the current ones only after it is
# confirmed, and no app starts until that is done.
test_apps_restore() {
	local d="$work/apprestore" out
	mkdir -p "$d/staging"
	cat >"$d/stub.sh" <<'STUB'
for f in common journal mcp apps; do . "$SRC/scripts/hub.d/$f.sh"; done
ENV_NAME=t ENV_DIR="$D/env" HUB_IMAGE=hubimg REL_DIR="$D"
env_get() { echo 1000; }
info() { echo "$*"; }
warn() { echo "$*" >&2; }
apps_reconcile() { echo reconcile >>"$D/calls"; }
mcp_release() { :; }
profile_on() { :; }
dc() { echo 11111111-1111-1111-1111-111111111111; }
apps_archive() { echo "unpack $(cat "$ENV_DIR/journal/apps" 2>/dev/null)" >>"$D/calls"; [ -z "${UNPACK_FAILS:-}" ]; }
docker() {
	echo "$*" >>"$D/calls"
	case "$1 $2" in
	"volume ls") [ -z "${NO_ANSWER:-}" ] || return 1; echo familyhub-t-app-notes-11111111-data ;;
	"volume inspect") echo 11111111-1111-1111-1111-111111111111 ;;
	"ps -q") echo box ;;
	"run --rm") case "$*" in *apps-switch*) [ -z "${SWITCH_FAILS:-}" ] ;; esac ;;
	esac
}
STUB
	local volume=familyhub-t-app-notes-11111111-data entry=11111111-1111-1111-1111-111111111111--notes
	app() { # [env...] script
		rm -rf "$d/env" && mkdir -p "$d/env/journal" "$d/env/backups" && : >"$d/calls"
		[ -z "${MARKER:-}" ] || printf '%s %s\n' "$volume" "$entry" >"$d/env/apps-restore"
		local script="${!#}"
		env SRC="$ROOT" D="$d" "${@:1:$#-1}" "$BASH" -c ". '$d/stub.sh'; set -uo pipefail; $script"
	}
	state() { [ -e "$d/env/apps-restore" ] && echo marked || echo clear; }

	out="$(MARKER=1 app SWITCH_FAILS=1 apps_sync 2>&1)"
	check "restore: while the switch fails, nothing is reconciled" "marked 0 1" \
		"$(state) $(grep -c '^reconcile' "$d/calls") $(printf '%s' "$out" | grep -c './hub start --env t')"
	check "restore: and the apps are stopped for it" 1 "$(grep -c '^stop .*box' "$d/calls")"
	MARKER=1 app NO_ANSWER=1 apps_sync >/dev/null 2>&1
	check "restore: an unanswered Docker keeps it pending" "marked 0 0" \
		"$(state) $(grep -c '^reconcile' "$d/calls") $(grep -c apps-switch "$d/calls")"
	MARKER=1 app apps_sync >/dev/null 2>&1
	check "restore: finished, then the apps are looked after" "clear 1 1" \
		"$(state) $(grep -c "^run .*-v $volume:/data/$entry .*apps-switch /data" "$d/calls") $(grep -c '^reconcile' "$d/calls")"
	out="$(MARKER=1 app 'apps_backup hub-1.age || echo refused' 2>&1)"
	check "restore: half switched data are not backed up as the current ones" "1 0" \
		"$(printf '%s\n' "$out" | grep -c '^refused') $(grep -c apps-pack "$d/calls")"

	printf '%s\n' "$entry" >"$d/staging/apps.names"
	app "apps_restore '$d/staging' file.age" >/dev/null 2>&1
	check "restore: unpacked with the apps stopped and the plan written first" "1 unpack $volume $entry" \
		"$(sed -n '/^stop .*box/,$p' "$d/calls" | grep -c '^unpack') $(grep '^unpack' "$d/calls")"
	app UNPACK_FAILS=1 "apps_restore '$d/staging' file.age || echo failed" >/dev/null 2>&1
	check "restore: a failed unpack is dropped and leaves no plan" "2 no" \
		"$(grep -c 'apps-discard /data' "$d/calls") $([ -e "$d/env/journal/apps" ] && echo yes || echo no)"
	MARKER=1 app "apps_restore '$d/staging' file.age || echo refused" >/dev/null 2>&1
	check "restore: nothing is unpacked or dropped over a pending switch" "0" "$(grep -c 'apps-unpack\|apps-discard\|^unpack' "$d/calls")"

	local end='J_new_current=1 J_new_previous=0 J_realms=""; put_pointers() { :; }; load_env() { :; }; stop_writers() { :; }; sync_state() { :; }'
	app "$end; printf '%s %s\n' $volume $entry >\"\$ENV_DIR/journal/apps\"; J_names=apps; journal_finish" >/dev/null 2>&1
	check "restore: the confirmation leaves the marker for the switch" "marked $volume $entry" \
		"$(state) $(cat "$d/env/apps-restore" 2>/dev/null)"
	app "$end; printf '%s %s\n' $volume $entry >\"\$ENV_DIR/journal/apps\"; J_names=apps; journal_revert" >/dev/null 2>&1
	check "restore: taken back, the unpacked data are dropped" "clear 1" \
		"$(state) $(grep -c 'apps-discard /data' "$d/calls")"
}
test_apps_restore

# ---- images of apps: pulled without the owner's sign-ins, only within limits ----
test_apps_pull() {
	local d="$work/pull" out bad
	mkdir -p "$d/env/apps" "$d/hub" "$d/dockerhome/contexts"
	printf '{"credsStore":"secretservice","auths":{"reg.example":{"auth":"c2VjcmV0"}}}' >"$d/dockerhome/config.json"
	cat >"$d/stub.sh" <<'STUB'
for f in common journal mcp apps; do . "$SRC/scripts/hub.d/$f.sh"; done
APPS_ENV=t APPS_ENV_DIR="$D/env" APPS_IMAGE=hubimg ENV_NAME=t ENV_DIR="$D/env" HUB_HOME="$D/hub"
APPS_INTERRUPT="$D/hub/.t.interrupt" APPS_CHECK_SECONDS=1
export DOCKER_CONFIG="$D/dockerhome"
info() { echo "$*"; }
warn() { echo "$*" >&2; }
apps_hubd_in() {
	case "$1" in
	image-pick)
		case "$(cat)" in *foreign*) echo foreign ;; *big*) echo over ;; *layers*) echo "ok sha256:$(printf 'd%.0s' {1..64})" ;; *) echo unknown ;; esac ;;
	*) cat >/dev/null ;;
	esac
}
apps_hubd() { apps_hubd_in "$@" </dev/null; }
mcp_wanted() { return 0; }
docker() {
	echo "$*" >>"$D/calls"
	case "$1 $2" in
	"context show") echo ctx ;;
	"version -f") echo arm64 ;;
	"run --rm")
		case "$*" in
		*df*)
			[ -z "${DF_BROKEN:-}" ] || return 1
			local free="${FREE:-99999999}"
			[ -z "${FILLS:-}" ] || [ ! -e "$D/filling" ] || free=1000
			printf 'Filesystem 1024-blocks Used Available\noverlay 1 1 %s\n' "$free" ;;
		esac ;;
	"manifest inspect")
		echo "manifest $DOCKER_CONFIG $DOCKER_CONTEXT [${DOCKER_AUTH_CONFIG-unset}]" >>"$D/anon"
		printf '%s' "${MANIFEST-layers}" ;;
	"image inspect")
		case "$*" in
		*Config.Volumes*) [ -z "${INSPECT_FAILS:-}" ] || return 1; echo "${DECLARED-null}" ;;
		*.Size*) echo "${SIZE-1000}" ;;
		*" -f "*) grep -F -- " ${!#}" "$D/images" | tail -n 1 | cut -d' ' -f1 | grep . ;;
		*) grep -qF -- " ${!#}" "$D/images" ;;
		esac ;;
	"create --name")
		[ -z "${CREATE_SLOW:-}" ] || { : >"$D/hub/.t.interrupt"; exec sleep 30; }
		[ -z "${CREATE_FAILS:-}" ] && echo created-container-id ;;
	"inspect --size") echo "${ROOTFS-1000}" ;;
	"image ls") cut -d' ' -f1 "$D/images" ;;
	"pull -q")
		echo "pull $DOCKER_CONFIG $DOCKER_CONTEXT [${DOCKER_AUTH_CONFIG-unset}]" >>"$D/anon"
		[ -z "${FILLS:-}" ] || { : >"$D/filling"; exec sleep 30; }
		echo "${NEW_ID:-sha256:new} $3" >>"$D/images"
		echo "$3" ;;
	"ps -aq") [ -z "${RETAG:-}" ] || echo "sha256:other reg.example/t:1" >>"$D/images" ;;
	"image rm") ;;
	esac
}
STUB
	local picked
	picked="reg.example/t@sha256:$(printf 'd%.0s' {1..64})"
	pull() { # [env...]
		: >"$d/calls" && : >"$d/anon"
		rm -f "$d/filling"
		env SRC="$ROOT" D="$d" DOCKER_AUTH_CONFIG=secret "$@" "$BASH" -c \
			'. "$D/stub.sh"; set -euo pipefail; rc=0; apps_pull "${REF:-reg.example/t:1}" || rc=$?; echo "rc=$rc config=${DOCKER_CONFIG##*/}"' 2>&1
	}
	refused() { # what env...
		local what="$1"
		shift
		: >"$d/images"
		rm -f "$d/env/apps/pulled"
		out="$(pull "$@")"
		check "pull: not pulled, $what" "1 0" "$(printf '%s' "$out" | grep -c 'rc=1') $(grep -c '^pull -q' "$d/calls")"
	}

	# Only the listed registries, and those the owner added on this computer.
	local ref
	for ref in reg.example/t:1 ghcr.io:443/x/y:1 evil.ghcr.io/x/y:1 ghcr.io.evil.example/x:1 nginx:1 localhost:5000/x:1; do
		refused "a registry not listed ($ref)" "REF=$ref"
		check "pull: a registry not listed is not even asked ($ref)" 0 "$(grep -c '^manifest' "$d/calls")"
		check "pull: a registry not listed, said what retries it ($ref)" 1 "$(printf '%s' "$out" | grep -c 'uložte znovu')"
	done
	for ref in docker.io/library/nginx:1 ghcr.io/x/y:1 quay.io/x/y:1 mcr.microsoft.com/x:1 registry.k8s.io/x:1 gcr.io/x/y:1; do
		: >"$d/images"
		out="$(pull "REF=$ref")"
		check "pull: a listed registry ($ref)" "1 1" "$(printf '%s' "$out" | grep -c 'rc=0') $(grep -c '^pull -q' "$d/calls")"
	done
	allow() {
		SRC="$ROOT" D="$d" "$BASH" -c '. "$D/stub.sh"; set -euo pipefail; apps_env() { :; }; die() { echo "die: $*"; exit 1; }
			apps_allow_registry "$1"' x "$1" 2>&1
	}
	for ref in '' 'a b' 'reg.example/x' 'REG' '-x' "$(printf 'a\nb')"; do
		allow "$ref" >/dev/null
		check "allow-registry: not a host ($ref)" 0 "$(cat "$d/env/apps/allowed-registries" 2>/dev/null | wc -l | tr -d ' ')"
	done
	allow reg.example >/dev/null
	allow reg.example >/dev/null
	check "allow-registry: recorded once, in the helper's own directory" reg.example "$(cat "$d/env/apps/allowed-registries")"

	# The tag is read once: what is pulled and run is the digest picked from it.
	: >"$d/images"
	rm -f "$d/env/apps/pulled"
	out="$(pull)"
	local anon="$d/env/apps/docker-anonymous"
	check "pull: asks about the tag and pulls the digest" "manifest inspect -v reg.example/t:1|pull -q $picked|" \
		"$(grep '^manifest\|^pull' "$d/calls" | tr '\n' '|')"
	check "pull: the tag is used for nothing else" 1 "$(grep -c 'reg.example/t:1' "$d/calls")"
	check "pull: with no sign-in of the owner, at the same Docker" \
		"manifest $anon ctx []|pull $anon ctx []|" "$(tr '\n' '|' <"$d/anon")"
	check "pull: the empty configuration names no helper and no registry of the owner" "0 1" \
		"$(grep -c 'credsStore\|reg.example' "$anon/config.json") $([ -d "$anon/contexts" ] && echo 1 || echo 0)"
	check "pull: the rest of the Hub keeps the owner's configuration" "rc=0 config=dockerhome" "$out"
	check "pull: a new image is noted" "sha256:new $picked" "$(cat "$d/env/apps/pulled")"

	# The declared size, then the real one.
	refused "too large by the registry" MANIFEST=big
	refused "of unknown size" MANIFEST=
	refused "parts from elsewhere" MANIFEST=foreign
	check "pull: says why parts from elsewhere are refused" 1 "$(printf '%s' "$out" | grep -c 'z jiných adres')"
	: >"$d/images"
	pull >/dev/null
	check "pull: the size is taken from a container that is never started, and it goes" "1 2 0" \
		"$(grep -c "^create --name familyhub-t-apps-size --label cz.familyhub.env=t --pull never --network none --tmpfs /data --entrypoint /never-started $picked$" "$d/calls") $(grep -c '^rm -f -v familyhub-t-apps-size$' "$d/calls") $(grep -c '^start\|^run .*never-started\|^history' "$d/calls")"
	for bad in 'DECLARED={"/var/lib/x":{}}' 'DECLARED={"/data":{},"/x":{}}' DECLARED= INSPECT_FAILS=1; do
		: >"$d/images"
		out="$(pull "$bad")"
		check "pull: a volume outside /data is refused before any container ($bad)" "1 0 1" \
			"$(printf '%s' "$out" | grep -c 'rc=1') $(grep -c '^create' "$d/calls") $(grep -c "^image rm $picked$" "$d/calls")"
	done
	: >"$d/images"
	out="$(pull 'DECLARED={"/data":{}}')"
	check "pull: /data may be declared" 1 "$(printf '%s' "$out" | grep -c 'rc=0')"
	: >"$d/images"
	rm -f "$d/env/apps/pulled"
	out="$(env SRC="$ROOT" D="$d" CREATE_SLOW=1 "$BASH" -c '. "$D/stub.sh"; : >"$D/calls"; set -euo pipefail; APPS_YIELD=install; rc=0; apps_pull reg.example/t:1 || rc=$?; echo "rc=$rc"' 2>&1)"
	rm -f "$d/hub/.t.interrupt"
	check "pull: interrupted while measuring, the container goes and the image stays noted" "rc=75 2 sha256:new $picked" \
		"${out##*$'\n'} $(grep -c '^rm -f -v familyhub-t-apps-size$' "$d/calls") $(cat "$d/env/apps/pulled")"
	out="$(SRC="$ROOT" D="$d" "$BASH" -c '. "$D/stub.sh"; : >"$D/calls"; set -euo pipefail
		docker() { echo "$*" >>"$D/calls"; case "$*" in "ps -aq "*name=*) echo left ;; esac; }
		apps_left_over' 2>&1; cat "$d/calls")"
	check "pull: a container left over is found by name and environment, and removed" \
		"ps -aq --filter label=cz.familyhub.env=t --filter name=familyhub-t-apps-|rm -f -v left|" "$(printf '%s' "$out" | tr '\n' '|')|"
	for bad in ROOTFS=2000000000 SIZE=2000000000 ROOTFS= ROOTFS=x SIZE= SIZE=x CREATE_FAILS=1; do
		: >"$d/images"
		rm -f "$d/env/apps/pulled"
		out="$(pull "$bad")"
		check "pull: unpacked over the limit or unknown, removed ($bad)" "1 1 0" \
			"$(printf '%s' "$out" | grep -c 'rc=1') $(grep -c "^image rm $picked$" "$d/calls") 0"
		check "pull: the reason is all the owner reads ($bad)" 0 \
			"$(printf '%s' "$out" | grep -c "created-container-id\|^$picked$")"
	done
	echo "sha256:mine other:1" >"$d/images"
	out="$(pull SIZE=2000000000 NEW_ID=sha256:mine)"
	check "pull: what was here before is refused but not removed" "1 0" \
		"$(printf '%s' "$out" | grep -c 'rc=1') $(grep -c '^image rm' "$d/calls")"
	: >"$d/images"
	out="$(pull MANIFEST=layers SIZE=2000000000 APPS_DATA_LIMIT_MB=0)"
	check "pull: without a limit no size is judged" 1 "$(printf '%s' "$out" | grep -c 'rc=0')"

	# The disk of Docker keeps its reserve, measured from inside Docker.
	refused "little free space" FREE=5000000
	refused "free space unknown" DF_BROKEN=1
	check "pull: the disk asked about is the one of Docker" 1 "$(grep -c '^run --rm .*--entrypoint df hubimg -Pk /$' "$d/calls")"
	: >"$d/images"
	local began=$SECONDS
	out="$(pull FILLS=1 APPS_STEP_SECONDS=25)"
	check "pull: ends when the disk fills while it runs" "1 1 yes" \
		"$(printf '%s' "$out" | grep -c 'rc=124') $(printf '%s' "$out" | grep -c 'volného místa') $([ $((SECONDS - began)) -lt 20 ] && echo yes || echo $((SECONDS - began)))"

	echo "sha256:mine reg.example/t:1" >"$d/images"
	echo "sha256:mine reg.example/t:1" >"$d/env/apps/pulled"
	: >"$d/calls"
	env SRC="$ROOT" D="$d" RETAG=1 "$BASH" -c '. "$D/stub.sh"; set -euo pipefail; apps_images_clean' >/dev/null 2>&1
	check "images: a name given away meanwhile is not removed" 0 "$(grep -c '^image rm' "$d/calls")"

	# Measuring: in a container of its own name, which a waiting command ends,
	# and each volume once in a pass.
	cat >"$d/measure.sh" <<'STUB'
. "$D/stub.sh"
docker() {
	echo "$*" >>"$D/calls"
	case "$1" in
	run)
		[ -z "${SLOW:-}" ] || exec sleep 30
		[ -z "${BROKEN:-}" ] || return 1
		local a
		for a in "$@"; do case "$a" in "${HANG:-none}"*:/m/*:ro) exec sleep 30 ;; esac; done
		for a in "$@"; do case "$a" in
		big-*:/m/*:ro) a="${a%:ro}" && printf '{"Name":"%s","KB":5000}\n' "${a##*/}" ;;
		*:/m/*:ro) a="${a%:ro}" && printf '{"Name":"%s","KB":5}\n' "${a##*/}" ;;
		esac; done ;;
	esac
}
STUB
	measure() { # script [env...]
		local script="$1"
		shift
		: >"$d/calls"
		rm -f "$d/env/apps/unmeasured" "$d/env/apps/sizes.cache"
		env SRC="$ROOT" D="$d" "$@" "$BASH" -c ". \"\$D/measure.sh\"; set -euo pipefail; $script" 2>&1
	}
	measure 'apps_sizes a' >/dev/null
	check "measure: the container has a name" 1 "$(grep -c '^run .*--name familyhub-t-apps-measure ' "$d/calls")"
	: >"$d/hub/.t.interrupt"
	out="$(measure 'APPS_YIELD=pass; rc=0; apps_sizes a || rc=$?; echo "rc=$rc"' SLOW=1)"
	check "measure: a waiting command interrupts it and the container goes" "rc=75 2" \
		"$out $(grep -c '^rm -f familyhub-t-apps-measure' "$d/calls")"
	out="$(measure 'APPS_YIELD=pass; rc=0; apps_pass || rc=$?; echo "rc=$rc"' SLOW=1)"
	rm -f "$d/hub/.t.interrupt"
	out="$(measure 'rc=0; apps_sizes a || rc=$?; echo "$rc"' SLOW=1 APPS_MEASURE_SECONDS=2 | tail -n 2 | tr '\n' ' ')"
	rm -rf "$d/env/apps/late" "$d/env/apps/measure-order"
	check "measure: too long is unknown, and says it was the whole measuring" '[{"Name":"a","KB":-1,"Late":true}]0 ' "$out"
	out="$(measure 'APPS_CACHE="$(apps_dir)/sizes.cache"; apps_measured a b; apps_measured a b c')"
	check "measure: a volume is measured once in a pass" \
		'[{"Name":"a","KB":5},{"Name":"b","KB":5}][{"Name":"a","KB":5},{"Name":"b","KB":5},{"Name":"c","KB":5}] 3 1' \
		"$out $(grep -c '^run' "$d/calls") $(grep '^run' "$d/calls" | tail -n 1 | grep -o ':/m/' | wc -l | tr -d ' ')"
	: >"$d/calls"
	out="$(SRC="$ROOT" D="$d" "$BASH" -c '. "$D/measure.sh"; set -euo pipefail; echo b >"$(apps_dir)/unmeasured"; apps_measured a b' 2>&1)"
	check "measure: what could not be measured is left out" '[{"Name":"a","KB":5}] 0' "$out $(grep -c 'b:/m/b' "$d/calls")"
	rm -f "$d/env/apps/unmeasured"

	# Each app has its own run and time: a slow one hides no other, is late once
	# and cannot be measured the second time in a row.
	local slow=slow-11111111-data big=big-22222222-data
	local late='{"Name":"slow-11111111-data","KB":-1,"Late":true}' unknown='{"Name":"slow-11111111-data","KB":-1}'
	local fine='{"Name":"slow-11111111-data","KB":5}' over='{"Name":"big-22222222-data","KB":5000}'
	rm -rf "$d/env/apps/late" "$d/env/apps/measure-order"
	sizes() { # [env...]: the answer alone
		measure "apps_measured $slow $big 2>/dev/null" APPS_MEASURE_SECONDS=3 "$@"
	}
	out="$(sizes HANG=slow)"
	check "measure each: a slow app does not hide another over its limit" "[$late,$over]" "$out"
	check "measure each: and runs apart from it" 0 "$(grep '^run' "$d/calls" | grep "$slow:" | grep -c "$big:")"
	check "measure each: the first time it is late" yes "$([ -e "$d/env/apps/late/slow-11111111" ] && echo yes || echo no)"
	check "measure each: the second time in a row it cannot be measured" "[$unknown,$over]" "$(sizes HANG=slow)"
	out="$(sizes)"
	check "measure each: a success starts the count anew" "[$fine,$over] [$late,$over]" "$out $(sizes HANG=slow)"
	out="$(measure "apps_measured $slow $big" APPS_MEASURE_SECONDS=3 HANG=slow)"
	check "measure each: the owner is told why" 1 "$(printf '%s' "$out" | grep -c 'slow-11111111) se podruhé po sobě')"

	rm -rf "$d/env/apps/late" "$d/env/apps/measure-order"
	: >"$d/hub/.t.interrupt"
	out="$(measure "APPS_YIELD=pass; rc=0; apps_measured $slow $big || rc=\$?; echo \"rc=\$rc\"" HANG=slow)"
	rm -f "$d/hub/.t.interrupt"
	check "measure each: a waiting command is no time run out" "rc=75 no" \
		"$out $([ -e "$d/env/apps/late/slow-11111111" ] && echo yes || echo no)"
	mkdir -p "$d/env/apps/late/slow-11111111"
	check "measure each: a count that cannot be read is the second" "[$unknown,$over]" "$(sizes HANG=slow)"

	rm -rf "$d/env/apps/late" "$d/env/apps/measure-order"
	out="$(sizes HANG=slow APPS_MEASURE_PASS_SECONDS=4)"
	check "measure each: no run starts that the pass has no time for" \
		"[$late,{\"Name\":\"$big\",\"KB\":-1,\"Late\":true}] 1" "$out $(grep -c '^run' "$d/calls")"
	check "measure each: and that is not counted against the app" no "$([ -e "$d/env/apps/late/big-22222222" ] && echo yes || echo no)"
	sizes HANG=slow >/dev/null
	check "measure each: what was left out goes first next time" 1 "$(grep '^run' "$d/calls" | head -n 1 | grep -c "$big:")"

	# A backup waits for installs and measuring only; stop for everything.
	local yield mark want
	for want in 'install::yes' 'install:install:yes' 'backup::yes' 'backup:install:no' 'pass:install:yes'; do
		IFS=: read -r yield mark out <<<"$want"
		echo "$mark" >"$d/hub/.t.interrupt"
		check "interrupt: $yield gives way to '${mark:-stop}': $out" "$out" \
			"$(SRC="$ROOT" D="$d" "$BASH" -c ". \"\$D/stub.sh\"; APPS_YIELD=$yield; apps_interrupted '' && echo yes || echo no")"
	done
	rm -f "$d/hub/.t.interrupt"
	check "interrupt: ./hub backup asks installs only to give way" 1 \
		"$(grep -c 'backup:\*) LOCK_INTERRUPT=1 LOCK_YIELD=install' "$ROOT/hub")"
}
test_apps_pull

# Numbers that reach the arithmetic of bash, which would run a command written
# as an array index: from the env file, from Docker and from df.
test_apps_numbers() {
	local d="$work/numbers" v
	mkdir -p "$d"
	cat >"$d/stub.sh" <<'STUB'
. "$SRC/scripts/hub.d/apps.sh"
APPS_ENV=t APPS_ENV_DIR="$D" APPS_IMAGE=hubimg
apps_timed() { "$@"; }
docker() {
	case "$1 $2" in
	"run --rm") printf 'h\no 1 1 %s\n' "${FREE-99999999}" ;;
	"image inspect") case "$*" in *Volumes*) echo null ;; *) echo "${SIZE-1000}" ;; esac ;;
	"inspect --size") echo "${ROOTFS-1000}" ;;
	esac
}
STUB
	num() { SRC="$ROOT" D="$d" M="$d/mark" "$BASH" -c '. "$D/stub.sh"; set -euo pipefail; '"$1" 2>/dev/null; }
	# shellcheck disable=SC2016 # the planted text must stay as it is
	v='x[$(: >"$M")]'
	export PLANT="${v/\$M/$d/mark}"
	check "numbers: a planted limit is not run" 1024 "$(num 'APPS_DATA_LIMIT_MB="$PLANT"; apps_limit')"
	check "numbers: a limit with leading zeros is decimal" "100 89" \
		"$(num 'APPS_DATA_LIMIT_MB=0100; apps_limit') $(num 'APPS_DATA_LIMIT_MB=089; apps_limit')"
	check "numbers: a planted reserve is not run" "1" "$(num 'APPS_FREE_RESERVE_MB="$PLANT"; FREE=1000; apps_disk_low >/dev/null; echo $((1 + $?))')"
	check "numbers: a reserve with leading zeros is decimal" "low enough" \
		"$(num 'APPS_FREE_RESERVE_MB=010; FREE=9000; apps_disk_low >/dev/null && echo low') $(num 'APPS_FREE_RESERVE_MB=089; FREE=99999999; apps_disk_low >/dev/null || echo enough')"
	check "numbers: planted free space is low space" 0 "$(num 'FREE="$PLANT"; rc=0; apps_disk_low >/dev/null || rc=$?; echo $rc')"
	check "numbers: a planted size from Docker is no size" "1 1" \
		"$(num 'SIZE="$PLANT"; apps_unpacked_bytes i >/dev/null || echo $?') $(num 'ROOTFS="$PLANT"; apps_unpacked_bytes i >/dev/null || echo $?')"
	check "numbers: nothing planted ran" no "$([ -e "$d/mark" ] && echo yes || echo no)"
}
test_apps_numbers

# ---- the part mcp has one record, shared/parts.json: what the api obeys ----
# The containers follow it off by themselves and on only when somebody asks.
mcp_stubs="$ua_stubs"'
	mcp_release() { :; }; require_running() { :; }; ensure_secret() { :; }; apps_sync() { log sync; }
	apps_stop_all() { log stop-apps; }; remove_services() { log "remove $*"; }; dc_up() { log up; }
	ua_hubd() { case "$*" in
		*"apps part on") cat >/dev/null; echo "{\"mcp\":true}" ;;
		*"apps part off") cat >/dev/null; echo "{\"mcp\":false}" ;;
		*"apps part") if grep -Eq "\"mcp\"[[:space:]]*:[[:space:]]*true"; then echo on; else echo off; fi ;;
		*) cat >/dev/null; return 1 ;; esac; }
	ua_cli() { shift; log "cli $1 ${2:-}"; case "$1" in apps) (cmd_apps "$2") ;; work) (set_profile work "$([ "$2" = enable ] && echo on || echo off)") ;; esac; }
	put() { write_setting shared/parts.json "$1"; }
	ends() { if profile_on mcp; then echo ends-on >>"$LOG"; else echo ends-off >>"$LOG"; fi; }'
record() { tr -d ' \n' <"$E/settings/shared/parts.json" 2>/dev/null; }

n=mcp-work
scenario $n "$mcp_stubs; set_profile mcp on; put '{\"mcp\":false}'; cmd_work enable >/dev/null; cmd_work disable >/dev/null
	cmd_update_agent run; ends"
has "$n: company switches do not undo off" '^ends-off'
for c in 'missing:' 'broken:{' 'odd:{\"mcp\":\"yes\"}' 'off:{\"mcp\":false}'; do
	n="mcp-off-${c%%:*}"
	scenario $n "$mcp_stubs; set_profile mcp on; ensure_settings_dir; v='${c#*:}'; [ -z \"\$v\" ] || put \"\$v\"; cmd_update_agent run; ends"
	has "$n: the containers go" '^ends-off'
done
n=mcp-off-link
scenario $n "$mcp_stubs; set_profile mcp on; ensure_settings_dir; echo '{\"mcp\":true}' >\"\$ENV_DIR/elsewhere\"
	ln -s \"\$ENV_DIR/elsewhere\" \"\$ENV_DIR/settings/shared/parts.json\"; cmd_update_agent run; ends"
has "$n: the containers go" '^ends-off'
n=mcp-unknown
scenario $n "$mcp_stubs; ua_hubd() { cat >/dev/null; return 1; }; set_profile mcp on; put '{\"mcp\":false}'; cmd_update_agent run; ends"
has "$n: nothing on a guess" '^ends-on'
n=mcp-file-alone
scenario $n "$mcp_stubs; put '{\"mcp\":true}'; cmd_update_agent run; ends"
has "$n: a file switches nothing on" '^ends-off'
hasnt "$n: nothing started" '^up'
n=mcp-asked-on
scenario $n "$mcp_stubs; put '{\"mcp\":true}'; write_company false; wish parts ''; cmd_update_agent run; ends"
has "$n: started" '^up'
has "$n: on" '^ends-on'
status_has "$n: says so" 'MCP servery jsou zapnuté'
# Carried out even when the settings already say so: what really runs may differ.
on_already='set_profile mcp on; put "{\"mcp\":true}"; write_company false; wish parts ""'
n=mcp-on-already
scenario $n "$mcp_stubs; $on_already; cmd_update_agent run; ends"
has "$n: the command runs" '^cli apps requested'
has "$n: started" '^up'
status_has "$n: ok, and nothing claimed to change" '"result":"ok","message":"Firemní část je vypnutá, data zůstala."'
n=mcp-on-already-cannot
scenario $n "$mcp_stubs; dc_up() { return 1; }; $on_already; cmd_update_agent run"
status_has "$n: no success without a running gateway" '"result":"failed","message":"Změna části MCP servery se nezdařila.'
for during in dc_up apps_sync; do
	n="mcp-off-during-$during"
	scenario $n "$mcp_stubs; $during() { log $during; put '{\"mcp\":false}'; }
		put '{\"mcp\":true}'; write_company false; wish parts ''; cmd_update_agent run; ends"
	has "$n: off wins" '^ends-off'
	check "$n: the record is left alone" '{"mcp":false}' "$(record)"
	status_has "$n: says so" 'MCP servery jsou vypnuté'
done
# The command itself ends off too, without the helper's later pass.
n=mcp-off-during-requested
scenario $n "$mcp_stubs; dc_up() { log up; put '{\"mcp\":false}'; }; put '{\"mcp\":true}'; cmd_apps requested; ends"
has "$n: off wins" '^ends-off'
n=mcp-terminal
scenario $n "$mcp_stubs; cmd_apps on"
check "$n: on is recorded" '{"mcp":true}' "$(record)"
before "$n: containers first" '^up' '^sync'
scenario_again $n "$mcp_stubs; cmd_apps off; ends"
check "$n: off is recorded" '{"mcp":false}' "$(record)"
has "$n: off" '^ends-off'
n=mcp-on-fails
scenario $n "$mcp_stubs; put '{\"mcp\":false}'; dc_up() { return 1; }; cmd_apps on"
check "$n: tools stay off" '{"mcp":false}' "$(record)"
n=mcp-on-dies
scenario $n "$mcp_stubs; write_setting() { kill -9 \$\$; }; cmd_apps on"
check "$n: tools stay off" '' "$(record)"
scenario_again $n "$mcp_stubs; cmd_update_agent run; ends"
has "$n: the helper finishes it as off" '^ends-off'
n=mcp-off-dies
scenario $n "$mcp_stubs; set_profile mcp on; put '{\"mcp\":true}'; remove_services() { kill -9 \$\$; }; cmd_apps off"
check "$n: tools are off first" '{"mcp":false}' "$(record)"
scenario_again $n "$mcp_stubs; cmd_update_agent run; ends"
has "$n: the helper finishes it" '^ends-off'

# A restore does not switch on what is off in this installation.
# same installation | what is chosen here | what the restored record says
for c in 'kept-off|1|{"mcp":false}|{"mcp":false}' 'never-chosen|1||{"mcp":false}' 'on|1|{"mcp":true}|{"mcp":true}' 'new-installation|0||{"mcp":true}'; do
	IFS='|' read -r n same here want <<<"$c"
	n="mcp-restore-$n"
	scenario "$n" "$mcp_stubs; ensure_settings_dir; v='$here'; [ -z \"\$v\" ] || put \"\$v\"
		new=\"\$ENV_DIR/journal/new\"; mkdir -p \"\$new/settings/shared\"; echo '{\"mcp\":true}' >\"\$new/settings/shared/parts.json\"
		SAME_INSTALLATION=$same mcp_keep_off \"\$new\"; tr -d ' \n' <\"\$new/settings/shared/parts.json\" >\"\$ENV_DIR/got\""
	check "$n" "$want" "$(cat "$E/got" 2>/dev/null)"
done

# A restore must not revive what was withdrawn since the backup.
test_mcp_carry_postgres() {
	if [ -z "${HUB_TEST_DATABASE_URL:-}" ] || ! command -v psql >/dev/null 2>&1; then
		echo "hub-test: MCP carry-over against PostgreSQL skipped (no HUB_TEST_DATABASE_URL or psql)"
		return 0
	fi
	(
		local url="${HUB_TEST_DATABASE_URL#*://}" cred hostport real f db
		cred="${url%%@*}"
		hostport="${url#*@}"
		hostport="${hostport%%/*}"
		export PGUSER="${cred%%:*}" PGPASSWORD="${cred#*:}" PGHOST="${hostport%%:*}" PGPORT="${hostport##*:}"
		export PGOPTIONS=--client-min-messages=warning
		real="$(command -v psql)"
		mkdir -p "$work/pgm"
		printf '#!/bin/sh\nexec %s "$@" -U "$PGUSER"\n' "$real" >"$work/pgm/psql"
		chmod +x "$work/pgm/psql"
		PATH="$work/pgm:$PATH"
		src="mcp_src_$$" dst="mcp_dst_$$" lost="mcp_lost_$$"
		q() { psql -X -v ON_ERROR_STOP=1 -q -d "$1" -Atc "$2"; }
		trap 'for db in $src $dst $lost; do q postgres "DROP DATABASE IF EXISTS $db"; done' EXIT
		q postgres "CREATE DATABASE $src" || exit 1
		for f in "$ROOT"/internal/db/migrations/*.sql; do
			psql -X -v ON_ERROR_STOP=1 -q -d "$src" -1 -f "$f" >/dev/null || exit 1
		done
		psql -X -v ON_ERROR_STOP=1 -q -d "$src" >/dev/null <<'SEED' || exit 1
INSERT INTO principals (id, kind, profile, name, display_name) VALUES
  ('00000000-0000-0000-0000-000000000001', 'human', 'adult', 'eva', 'Eva'),
  ('00000000-0000-0000-0000-000000000002', 'human', 'adult', 'adam', 'Adam');
INSERT INTO connections (id, principal_id, kind, client_name, audience) VALUES
  ('00000000-0000-0000-0000-0000000000c1', '00000000-0000-0000-0000-000000000001', 'pat', 'x', 'private');
INSERT INTO mcp_servers (id, slug, name, kind, url, auth_kind, account_mode) VALUES
  ('00000000-0000-0000-0000-0000000000a1', 'shop', 'Shop', 'remote', 'https://shop.invalid/mcp', 'bearer', 'member');
INSERT INTO mcp_accounts (id, server_id, principal_id, auth_kind, sealed) VALUES
  ('00000000-0000-0000-0000-0000000000b1', '00000000-0000-0000-0000-0000000000a1', '00000000-0000-0000-0000-000000000001', 'bearer', '\x01'),
  ('00000000-0000-0000-0000-0000000000b2', '00000000-0000-0000-0000-0000000000a1', '00000000-0000-0000-0000-000000000002', 'bearer', '\x02'),
  ('00000000-0000-0000-0000-0000000000b8', '00000000-0000-0000-0000-0000000000a1', NULL, 'oauth', '\x08');
INSERT INTO mcp_tools (id, server_id, name, exposed, description, input_schema, source_digest, read_only_hint, destructive_hint,
    fingerprint, approved_fingerprint, class, state)
  SELECT ('00000000-0000-0000-0000-0000000000d' || n)::uuid, '00000000-0000-0000-0000-0000000000a1', 't' || n, 'shop_t' || n,
    'd', '{}', 's', false, false, 'f', 'f', 'read', 'allowed' FROM generate_series(1, 4) n;
INSERT INTO mcp_grants (tool_id, principal_id)
  SELECT t.id, p.id FROM mcp_tools t, principals p;
INSERT INTO mcp_confirmations (id, principal_id, tool, server_name, arguments, args_hash, fingerprint, state, expires_at)
  SELECT ('00000000-0000-0000-0000-0000000000e' || n)::uuid, '00000000-0000-0000-0000-000000000001', 't', 's', '{}', 'h', 'f', s,
    now() + interval '1 day' FROM (VALUES (1, 'waiting'), (2, 'executing'), (3, 'done')) v(n, s);
-- A home server, one removed later, and three local apps with their bridge keys.
UPDATE mcp_servers SET allow_private = true, allow_wider_resource = true, client_issuer = 'https://old.invalid' WHERE slug = 'shop';
INSERT INTO mcp_servers (id, slug, name, kind, url, allow_private, auth_kind, account_mode) VALUES
  ('00000000-0000-0000-0000-0000000000a2', 'gone', 'Gone', 'remote', 'https://gone.invalid/mcp', false, 'oauth', 'household'),
  ('00000000-0000-0000-0000-0000000000a3', 'notes', 'Notes', 'app', 'http://app-notes:8080/mcp', true, 'bearer', 'household'),
  ('00000000-0000-0000-0000-0000000000a4', 'old', 'Old', 'app', 'http://app-old:8080/mcp', true, 'bearer', 'household'),
  ('00000000-0000-0000-0000-0000000000a5', 'kept', 'Kept', 'app', 'http://app-kept:8080/mcp', true, 'bearer', 'household');
INSERT INTO mcp_accounts (id, server_id, auth_kind, sealed) VALUES
  ('00000000-0000-0000-0000-0000000000b3', '00000000-0000-0000-0000-0000000000a2', 'oauth', '\x03'),
  ('00000000-0000-0000-0000-0000000000b4', '00000000-0000-0000-0000-0000000000a3', 'bearer', '\x04');
INSERT INTO mcp_apps (server_id, definition, sealed)
  SELECT id, jsonb_build_object('slug', slug, 'internet', true, 'lan', '["nas.lan:80"]'::jsonb, 'memory', '512M'), '\x10'
  FROM mcp_servers WHERE kind = 'app';
SEED
		# dst is the backup: the same moment. lost stays for an unreadable current one.
		q postgres "CREATE DATABASE $dst TEMPLATE $src" && q postgres "CREATE DATABASE $lost TEMPLATE $src" || exit 1
		# Withdrawn after the backup.
		psql -X -v ON_ERROR_STOP=1 -q -d "$src" >/dev/null <<'LATER' || exit 1
DELETE FROM mcp_accounts WHERE id = '00000000-0000-0000-0000-0000000000b2';
DELETE FROM mcp_grants WHERE principal_id = '00000000-0000-0000-0000-000000000002' AND tool_id = '00000000-0000-0000-0000-0000000000d1';
UPDATE mcp_tools SET state = 'blocked' WHERE name = 't2';
UPDATE mcp_tools SET state = 'pending', approved_fingerprint = '' WHERE name = 't3';
UPDATE mcp_tools SET class = 'order' WHERE name = 't4';
INSERT INTO mcp_connection_servers VALUES ('00000000-0000-0000-0000-0000000000c1', '00000000-0000-0000-0000-0000000000a1');
UPDATE mcp_servers SET url = 'https://new.invalid/mcp', allow_private = false, allow_wider_resource = false,
  client_issuer = 'https://new.invalid' WHERE slug = 'shop';
DELETE FROM mcp_servers WHERE slug IN ('gone', 'old');
UPDATE mcp_apps SET definition = '{"slug":"notes","memory":"128M"}', sealed = '\x11', revision = 3
  WHERE server_id = '00000000-0000-0000-0000-0000000000a3';
DELETE FROM mcp_accounts WHERE id = '00000000-0000-0000-0000-0000000000b4';
INSERT INTO mcp_accounts (id, server_id, auth_kind, sealed) VALUES
  ('00000000-0000-0000-0000-0000000000b5', '00000000-0000-0000-0000-0000000000a3', 'bearer', '\x05');
UPDATE mcp_apps SET state = 'removed' WHERE server_id = '00000000-0000-0000-0000-0000000000a5';
-- Tokens that live only now: a rotated one, one of a sign-in made since, and one
-- still waiting to be revoked.
UPDATE mcp_accounts SET sealed = '\x09' WHERE id = '00000000-0000-0000-0000-0000000000b8';
INSERT INTO mcp_accounts (id, server_id, principal_id, auth_kind, sealed) VALUES
  ('00000000-0000-0000-0000-0000000000b6', '00000000-0000-0000-0000-0000000000a1', '00000000-0000-0000-0000-000000000002', 'oauth', '\x06');
INSERT INTO mcp_revocations (account_id, server_id, server_name, url, kind, allow_private, sealed) VALUES
  ('00000000-0000-0000-0000-0000000000b7', '00000000-0000-0000-0000-0000000000a1', 'Shop', 'https://new.invalid/mcp', 'remote', false, '\x07');
LATER
		restore() { # current, restored
			ROOT="$ROOT" ENV_DIR="$work/pgm" SRCDB="$1" DSTDB="$2" "$BASH" -c '
				. "$ROOT/scripts/hub.d/common.sh"; . "$ROOT/scripts/hub.d/data.sh"
				dc_up() { :; }
				pg_admin() { :; }
				retire_prev() { :; }
				restore_into_current() { :; }
				dc() {
					case "$*" in
					*"sh -s hub hub_restore") sh -s "$SRCDB" "$DSTDB" ;;
					*"-d hub_restore -f -") psql -X -v ON_ERROR_STOP=1 -q -U hub -d "$DSTDB" -f - ;;
					esac
				}
				prepare_database family' >"$work/pgm/out" 2>&1
		}
		state() { q "$1" "SELECT string_agg(name || ' ' || state || ' ' || coalesce(class, ''), ',' ORDER BY name) FROM mcp_tools"; }
		restore "$src" "$dst"
		check "MCP restore succeeds" 0 "$?"
		check "MCP restore: servers are off, this installation too" f "$(q "$dst" "SELECT bool_or(enabled) FROM mcp_servers")"
		check "MCP restore: a removed account stays removed, apps keep the current key" \
			"00000000-0000-0000-0000-0000000000b1,00000000-0000-0000-0000-0000000000b5,00000000-0000-0000-0000-0000000000b8" \
			"$(q "$dst" "SELECT string_agg(id::text, ',' ORDER BY id) FROM mcp_accounts")"
		check "MCP restore: a kept account has the token of now" 09 \
			"$(q "$dst" "SELECT encode(sealed, 'hex') FROM mcp_accounts WHERE id = '00000000-0000-0000-0000-0000000000b8'")"
		check "MCP restore: no live token is forgotten without being revoked" "b3 03,b6 06,b7 07" \
			"$(q "$dst" "SELECT string_agg(right(account_id::text, 2) || ' ' || encode(sealed, 'hex'), ',' ORDER BY account_id) FROM mcp_revocations")"
		check "MCP restore: a blocked tool has no approval left" 0 \
			"$(q "$dst" "SELECT count(*) FROM mcp_tools WHERE state = 'blocked' AND approved_fingerprint <> ''")"
		check "MCP restore: removed servers and apps stay removed" "kept,notes,shop" \
			"$(q "$dst" "SELECT string_agg(slug, ',' ORDER BY slug) FROM mcp_servers")"
		check "MCP restore: a server keeps its current address and rights" "https://new.invalid/mcp f f https://new.invalid" \
			"$(q "$dst" "SELECT url || ' ' || left(allow_private::text, 1) || ' ' || left(allow_wider_resource::text, 1) || ' ' || client_issuer FROM mcp_servers WHERE slug = 'shop'")"
		check "MCP restore: an app keeps its current definition, secrets and revision" '{"slug": "notes", "memory": "128M"} \x11 3 running' \
			"$(q "$dst" "SELECT definition::text || ' ' || sealed::text || ' ' || revision || ' ' || state FROM mcp_apps WHERE server_id = '00000000-0000-0000-0000-0000000000a3'")"
		check "MCP restore: an app being removed stays so" removed \
			"$(q "$dst" "SELECT state FROM mcp_apps WHERE server_id = '00000000-0000-0000-0000-0000000000a5'")"
		check "MCP restore: withdrawn approvals stay withdrawn" "t1 allowed read,t2 blocked read,t3 pending read,t4 pending order" "$(state "$dst")"
		check "MCP restore: withdrawn permissions stay withdrawn" 7 "$(q "$dst" "SELECT count(*) FROM mcp_grants")"
		check "MCP restore: a hidden server stays hidden" 1 "$(q "$dst" "SELECT count(*) FROM mcp_connection_servers")"
		check "MCP restore: nothing waits or runs" "canceled,unknown,done" \
			"$(q "$dst" "SELECT string_agg(state, ',' ORDER BY id) FROM mcp_confirmations")"
		restore "mcp_missing_$$" "$lost"
		check "MCP restore, current database unreadable: goes on" 0 "$?"
		check "MCP restore, current database unreadable: no account of a service survives" 0 \
			"$(q "$lost" "SELECT count(*) FROM mcp_accounts a JOIN mcp_servers s ON s.id = a.server_id WHERE s.kind = 'remote'")"
		check "MCP restore, current database unreadable: apps keep their bridge key" 1 "$(q "$lost" "SELECT count(*) FROM mcp_accounts")"
		check "MCP restore, current database unreadable: nothing is revoked at a service" 0 "$(q "$lost" "SELECT count(*) FROM mcp_revocations")"
		check "MCP restore, current database unreadable: the owner is told to connect again" 1 "$(grep -c 'připojit znovu' "$work/pgm/out")"
		check "MCP restore, current database unreadable: no app may reach out" 0 \
			"$(q "$lost" "SELECT count(*) FROM mcp_apps WHERE definition ?| array['internet', 'lan']")"
		check "MCP restore, current database unreadable: no server may reach home" "gone f f,kept t f,notes t f,old t f,shop f f" \
			"$(q "$lost" "SELECT string_agg(slug || ' ' || left(allow_private::text, 1) || ' ' || left(allow_wider_resource::text, 1), ',' ORDER BY slug) FROM mcp_servers")"
		check "MCP restore, current database unreadable: no permission survives" 0 "$(q "$lost" "SELECT count(*) FROM mcp_grants")"
		check "MCP restore, current database unreadable: no approval survives" 0 \
			"$(q "$lost" "SELECT count(*) FROM mcp_tools WHERE state = 'allowed' OR approved_fingerprint <> ''")"
		exit "$failed"
	) || failed=1
}
test_mcp_carry_postgres

# S24: what the family modules show and send does not come back with a restore.
test_family_carry_postgres() {
	if [ -z "${HUB_TEST_DATABASE_URL:-}" ] || ! command -v psql >/dev/null 2>&1; then
		echo "hub-test: family carry-over against PostgreSQL skipped (no HUB_TEST_DATABASE_URL or psql)"
		return 0
	fi
	(
		local url="${HUB_TEST_DATABASE_URL#*://}" cred hostport real f db
		cred="${url%%@*}"
		hostport="${url#*@}"
		hostport="${hostport%%/*}"
		export PGUSER="${cred%%:*}" PGPASSWORD="${cred#*:}" PGHOST="${hostport%%:*}" PGPORT="${hostport##*:}"
		export PGOPTIONS=--client-min-messages=warning
		real="$(command -v psql)"
		mkdir -p "$work/pgf"
		printf '#!/bin/sh\nexec %s "$@" -U "$PGUSER"\n' "$real" >"$work/pgf/psql"
		chmod +x "$work/pgf/psql"
		PATH="$work/pgf:$PATH"
		src="fam_src_$$" dst="fam_dst_$$" other="fam_other_$$" seen="fam_seen_$$"
		q() { psql -X -v ON_ERROR_STOP=1 -q -d "$1" -Atc "$2"; }
		trap 'for db in $src $dst $other $seen; do q postgres "DROP DATABASE IF EXISTS $db"; done' EXIT
		q postgres "CREATE DATABASE $src" || exit 1
		for f in "$ROOT"/internal/db/migrations/*.sql; do
			psql -X -v ON_ERROR_STOP=1 -q -d "$src" -1 -f "$f" >/dev/null || exit 1
		done
		# The backup: two published modules, two phones, reminders still to come.
		psql -X -v ON_ERROR_STOP=1 -q -d "$src" >/dev/null <<'SEED' || exit 1
INSERT INTO spaces (id, kind, slug, name) VALUES ('00000000-0000-0000-0000-000000000001', 'home', 'home', 'home');
INSERT INTO principals (id, kind, profile, name, display_name) VALUES
  ('00000000-0000-0000-0000-000000000002', 'human', 'adult', 'eva', 'Eva'),
  ('00000000-0000-0000-0000-000000000003', 'service', 'panel', 'panel', 'Panel');
INSERT INTO publications (principal_id, module, created_by) SELECT '00000000-0000-0000-0000-000000000003', m,
  '00000000-0000-0000-0000-000000000002' FROM unnest('{todo,calendar}'::text[]) m;
INSERT INTO notify_devices (id, principal_id, service, name, instance, verified_at, created_at)
  SELECT ('00000000-0000-0000-0000-0000000000a' || n)::uuid, '00000000-0000-0000-0000-000000000002', 'mobile_app_' || n, 'x', 'ha1', now(), now()
  FROM generate_series(1, 4) n;
INSERT INTO objects (id, kind, module, space_id, author_id, title) VALUES ('00000000-0000-0000-0000-000000000004', 'todo', 'todo',
  '00000000-0000-0000-0000-000000000001', '00000000-0000-0000-0000-000000000002', 't');
-- planned: still to be told; moved: told and moved since; new: never told;
-- phone: in the inbox, the phone still waiting; read: the same, read since;
-- sending: the phone was being told when the backup was made.
INSERT INTO notices (id, object_id, principal_id, kind, key, at, exact, state, created_at)
  SELECT ('00000000-0000-0000-0000-0000000000b' || n)::uuid, '00000000-0000-0000-0000-000000000004',
    '00000000-0000-0000-0000-000000000002', 'todo', k, '2026-01-01 10:00Z', true, s, now()
  FROM (VALUES (1, 'planned', 'planned'), (2, 'moved', 'planned'), (3, 'new', 'planned'), (4, 'phone', 'sent'),
    (5, 'read', 'sent'), (6, 'sending', 'sent'), (7, 'renamed', 'planned'), (8, 'inbox', 'planned')) v(n, k, s);
INSERT INTO deliveries (notice_id, at, channel, state, token_hash, token_expires, next_try, created_at)
  SELECT ('00000000-0000-0000-0000-0000000000b' || n)::uuid, '2026-01-01 10:00Z', '00000000-0000-0000-0000-0000000000a1', s,
    CASE WHEN t THEN decode(n || '0', 'hex') END, now() + interval '1 day', now(), now()
  FROM (VALUES (4, 'planned', false), (5, 'planned', true), (6, 'sending', true)) v(n, s, t);
-- For the sensitive mark: a task, a series with an open occurrence, a task that
-- becomes private and one that stays as it was.
INSERT INTO spaces (id, kind, slug, name) VALUES ('00000000-0000-0000-0000-000000000005', 'family', 'family', 'f'),
  ('00000000-0000-0000-0000-000000000006', 'private', 'private:eva', 'p');
INSERT INTO objects (id, kind, module, space_id, author_id, title)
  SELECT ('00000000-0000-0000-0000-0000000000f' || n)::uuid, CASE n WHEN 2 THEN 'todo_series' ELSE 'todo' END, 'todo',
    '00000000-0000-0000-0000-000000000005', '00000000-0000-0000-0000-000000000002', 'q' || n FROM generate_series(1, 6) n;
INSERT INTO todo_series (object_id, template) VALUES ('00000000-0000-0000-0000-0000000000f2', '{"title": "q2"}');
INSERT INTO todos (object_id, tz, series_id, occurrence, due_date)
  SELECT ('00000000-0000-0000-0000-0000000000f' || n)::uuid, 'Europe/Prague', CASE n WHEN 3 THEN '00000000-0000-0000-0000-0000000000f2'::uuid END, '2026-01-01', '2026-01-01'
  FROM unnest('{3,6}'::int[]) n;
-- Two connected accounts: calendar 1 is written back to, 2 is only read, the
-- third is of the second account.
INSERT INTO objects (id, kind, module, space_id, author_id, title)
  SELECT ('00000000-0000-0000-0000-0000000000c' || n)::uuid, 'calendar', 'calendar', '00000000-0000-0000-0000-000000000001',
    '00000000-0000-0000-0000-000000000002', 'k' || n FROM generate_series(1, 3) n;
INSERT INTO calendars (object_id, read_only) SELECT ('00000000-0000-0000-0000-0000000000c' || n)::uuid, n <> 1 FROM generate_series(1, 3) n;
INSERT INTO cal_accounts (id, owner_id, provider, name, secret, created_at)
  SELECT ('00000000-0000-0000-0000-0000000000d' || n)::uuid, '00000000-0000-0000-0000-000000000002', 'caldav', 'a' || n, '\x00', now()
  FROM generate_series(1, 2) n;
INSERT INTO cal_bindings (id, account_id, calendar_id, remote_ref, remote_name, may_write, past_days, future_days)
  SELECT ('00000000-0000-0000-0000-0000000000e' || n)::uuid, ('00000000-0000-0000-0000-0000000000d' || a)::uuid,
    ('00000000-0000-0000-0000-0000000000c' || n)::uuid, 'r' || n, 'r' || n, n = 1, 30, 30
  FROM (VALUES (1, 1), (2, 1), (3, 2)) v(n, a);
SEED
		q postgres "CREATE DATABASE $dst TEMPLATE $src" && q postgres "CREATE DATABASE $other TEMPLATE $src" || exit 1
		q postgres "CREATE DATABASE $seen TEMPLATE $src" || exit 1
		# Since the backup: a module taken off the panel, a phone removed, and the
		# worker told what was due.
		psql -X -v ON_ERROR_STOP=1 -q -d "$src" >/dev/null <<'LATER' || exit 1
DELETE FROM publications WHERE module = 'calendar';
DELETE FROM notify_devices WHERE service = 'mobile_app_2';
UPDATE objects SET quiet = true WHERE title IN ('q1', 'q2', 'q6');
UPDATE todos SET edited = true WHERE object_id = '00000000-0000-0000-0000-0000000000f6';
UPDATE objects SET space_id = '00000000-0000-0000-0000-000000000006' WHERE title = 'q4';
-- The third phone was paired anew, the fourth with another Home Assistant.
UPDATE notify_devices SET id = gen_random_uuid() WHERE service = 'mobile_app_3';
UPDATE notify_devices SET instance = 'ha2' WHERE service = 'mobile_app_4';
-- Writing back was stopped, one calendar and one account disconnected.
UPDATE cal_bindings SET may_write = false WHERE remote_ref = 'r1';
DELETE FROM cal_bindings WHERE remote_ref = 'r2';
DELETE FROM cal_accounts WHERE name = 'a2';
UPDATE notices SET occurrence = '2026-01-01T22:15' WHERE key IN ('renamed', 'inbox');
-- Both got a record of their own, as a changed occurrence of a series does.
UPDATE notices SET object_id = '00000000-0000-0000-0000-0000000000f1' WHERE key IN ('renamed', 'inbox');
UPDATE notices SET state = 'sent', sent_at = now() WHERE key IN ('planned', 'renamed');
INSERT INTO deliveries (notice_id, at, channel, state, sent_at, created_at)
  SELECT id, at, c, 'sent', now(), now() FROM notices, unnest('{hub,00000000-0000-0000-0000-0000000000a1}'::text[]) c WHERE key = 'renamed';
INSERT INTO deliveries (notice_id, at, channel, state, sent_at, created_at)
  SELECT id, at, 'hub', 'sent', now(), now() FROM notices WHERE key = 'inbox';
UPDATE notices SET state = 'sent', sent_at = now() WHERE key = 'planned';
INSERT INTO deliveries (notice_id, at, channel, state, sent_at, created_at)
  SELECT id, at, c, 'sent', now(), now() FROM notices, unnest('{hub,00000000-0000-0000-0000-0000000000a1}'::text[]) c WHERE key = 'planned';
INSERT INTO deliveries (notice_id, at, channel, state, sent_at, created_at)
  SELECT id, at, 'hub', 'sent', now(), now() FROM notices WHERE key = 'moved';
UPDATE notices SET at = '2027-01-01 10:00Z' WHERE key = 'moved';
UPDATE deliveries SET state = 'sent', sent_at = now() WHERE notice_id = '00000000-0000-0000-0000-0000000000b4';
UPDATE notices SET state = 'confirmed', confirmed_at = now() WHERE key = 'read';
LATER
		restore() { # current, restored, code
			ROOT="$ROOT" ENV_DIR="$work/pgf" SRCDB="$1" DSTDB="$2" "$BASH" -c '
				. "$ROOT/scripts/hub.d/common.sh"; . "$ROOT/scripts/hub.d/data.sh"
				dc_up() { :; }
				pg_admin() { :; }
				retire_prev() { :; }
				restore_into_current() { :; }
				dc() {
					case "$*" in
					*"sh -s hub hub_restore") sh -s "$SRCDB" "$DSTDB" ;;
					*"-d hub_restore -f -") psql -X -v ON_ERROR_STOP=1 -q -U hub -d "$DSTDB" -f - ;;
					*"-d hub_restore -c"*) psql -X -v ON_ERROR_STOP=1 -q -U hub -d "$DSTDB" -c "${!#}" ;;
					esac
				}
				'"$3" >"$work/pgf/out" 2>&1
		}
		rows() { q "$1" "SELECT coalesce(string_agg(v, ',' ORDER BY v), '') FROM ($2) x(v)"; }
		published="SELECT module FROM publications"
		phones="SELECT service || ' ' || (verified_at IS NOT NULL) FROM notify_devices"
		notices="SELECT key || ' ' || state FROM notices"
		pushes="SELECT n.key || ' ' || d.state FROM deliveries d JOIN notices n ON n.id = d.notice_id WHERE d.channel <> 'hub'"
		tokens="SELECT 'x' FROM deliveries WHERE token_hash IS NOT NULL"
		accounts="SELECT name FROM cal_accounts"
		bindings="SELECT remote_name || ' ' || may_write FROM cal_bindings"
		readonly="SELECT title || ' ' || read_only FROM calendars c JOIN objects o ON o.id = c.object_id"
		q postgres "CREATE DATABASE fam_blind_$$ TEMPLATE $seen" || exit 1

		restore "$src" "$dst" 'prepare_database family'
		check "family restore succeeds" 0 "$?"
		check "family restore: a removed publication stays removed" todo "$(rows "$dst" "$published")"
		check "family restore: a removed phone stays removed" "mobile_app_1 true" "$(rows "$dst" "$phones")"
		check "family restore: what was told since is not told again" \
			"inbox sent,moved sent,new planned,phone sent,planned sent,read confirmed,renamed sent,sending sent" "$(rows "$dst" "$notices")"
		# "read" keeps its row: the worker drops a push of a confirmed reminder.
		check "family restore: phones are not rung again" "phone sent,planned sent,read planned,renamed sent,sending failed" \
			"$(rows "$dst" "$pushes")"
		check "family restore: buttons sent before do nothing" "" "$(rows "$dst" "$tokens")"

		check "family restore: what was taken back from the family stays so" "q4 private" \
			"$(rows "$dst" "SELECT o.title || ' ' || s.kind FROM objects o JOIN spaces s ON s.id = o.space_id WHERE s.kind = 'private'")"
		check "family restore: an occurrence marked by itself stays apart from its series" q6 \
			"$(rows "$dst" "SELECT o.title FROM objects o JOIN todos t ON t.object_id = o.id WHERE t.edited")"
		check "family restore: what became sensitive is not shown again" "q1,q2,q3,q6" \
			"$(rows "$dst" "SELECT title FROM objects WHERE quiet")"
		check "family restore: nor are new occurrences of a series" true \
			"$(q "$dst" "SELECT template->>'quiet' FROM todo_series")"
		check "family restore: a removed account stays removed" a1 "$(rows "$dst" "$accounts")"
		check "family restore: writing back stays off" "r1 false" "$(rows "$dst" "$bindings")"
		check "family restore: what is not synchronised can be edited" "k1 true,k2 false,k3 false" "$(rows "$dst" "$readonly")"

		# The current database cannot be read: nothing of it stays switched on.
		restore "fam_gone_$$" "fam_blind_$$" 'carry_revocations family'
		check "blind restore succeeds" 0 "$?"
		check "blind restore: nothing stays published" "" "$(rows "fam_blind_$$" "$published")"
		check "blind restore: no phone stays paired" "" "$(rows "fam_blind_$$" "SELECT service FROM notify_devices WHERE verified_at IS NOT NULL")"
		check "blind restore: no account stays connected" "" "$(rows "fam_blind_$$" "$accounts")"
		check "blind restore: the calendars can be edited" "k1 false,k2 false,k3 false" "$(rows "fam_blind_$$" "$readonly")"
		q postgres "DROP DATABASE fam_blind_$$"

		# Another installation, such as a new computer: nothing is known there, the
		# backup keeps its publications and phones, but no old button works.
		q postgres "CREATE DATABASE fam_new_$$ TEMPLATE $seen" || exit 1
		q "fam_new_$$" "DELETE FROM publications; DELETE FROM notify_devices; DELETE FROM notices; DELETE FROM cal_accounts; DELETE FROM objects" || exit 1
		q "fam_new_$$" "DELETE FROM principals; INSERT INTO principals (kind, profile, name, display_name) VALUES ('human', 'adult', 'new', 'New')" || exit 1
		restore "fam_new_$$" "$other" 'prepare_database family'
		check "family restore elsewhere succeeds" 0 "$?"
		q postgres "DROP DATABASE fam_new_$$"
		check "family restore elsewhere: publications of the backup" "calendar,todo" "$(rows "$other" "$published")"
		check "family restore elsewhere: phones of the backup" "mobile_app_1 true,mobile_app_2 true,mobile_app_3 true,mobile_app_4 true" "$(rows "$other" "$phones")"
		check "family restore elsewhere: no old button works" "" "$(rows "$other" "$tokens")"

		restore "$src" "$seen" 'invalidate_restored family'
		check "after a compromise: nothing stays published" "" "$(rows "$seen" "$published")"
		check "after a compromise: no phone stays paired" "mobile_app_1 false,mobile_app_2 false,mobile_app_3 false,mobile_app_4 false" "$(rows "$seen" "$phones")"
		check "after a compromise: no account stays connected" "" "$(rows "$seen" "$accounts")"
		exit "$failed"
	) || failed=1
}
test_family_carry_postgres

# restore --compromised (main 1.1.0) carries nothing over; what the backup
# itself holds of the part mcp must not work either.
test_mcp_compromised() {
	local d="$work/compromised" out
	mkdir -p "$d/stage/settings/host/app-secrets" "$d/stage/settings/shared"
	cat >"$d/stub.sh" <<'STUB'
for f in common mcp; do . "$SRC/scripts/hub.d/$f.sh"; done
ENV_NAME=t ENV_DIR="$D/env" HUB_IMAGE=hubimg REL_DIR="$D"
info() { echo "$*"; }
new_layout() { :; }
mcp_release() { [ -z "${NO_PART:-}" ]; }
mcp_record() { echo "record $1 $2" >>"$D/calls"; [ -z "${RECORD_FAILS:-}" ]; }
dc() { echo "dc $*" >>"$D/calls"; [ -z "${DC_FAILS:-}" ]; }
STUB
	compromised_run() { : >"$d/calls" && env SRC="$ROOT" D="$d" "${@:1:$#-1}" "$BASH" -c ". '$d/stub.sh'; set -euo pipefail; ${!#}" 2>&1; }
	: >"$d/stage/settings/host/apps.json" && : >"$d/stage/settings/host/apps-status.json" && : >"$d/stage/settings/host/app-secrets/x.env-json"
	: >"$d/stage/settings/shared/parts.json"
	compromised_run "mcp_compromised_files '$d/stage' && echo ok" >/dev/null
	check "compromised: the part is off and nothing asks for apps" "record off $d/stage/settings/shared/parts.json|0" \
		"$(tr '\n' '|' <"$d/calls")$(find "$d/stage/settings/host" -type f | wc -l | tr -d ' ')"
	out="$(compromised_run RECORD_FAILS=1 "mcp_compromised_files '$d/stage' && echo ok")"
	check "compromised: a record that cannot be written stops the restore" "" "$out"
	compromised_run "forget_permissions() { echo forget >>'$d/calls'; }; servers_off() { echo off >>'$d/calls'; }; invalidate_mcp family" >/dev/null
	check "compromised: what a blind restore takes back is taken back first" "forget off dc" \
		"$(cut -d' ' -f1 "$d/calls" | paste -sd' ' -)"
	compromised_run "forget_permissions() { return 1; }; servers_off() { :; }; invalidate_mcp family && echo ok" >/dev/null
	check "compromised: if that fails, nothing goes on" 0 "$(grep -c . "$d/calls")"
	compromised_run "mcp_compromised_keys && echo ok" >/dev/null
	check "compromised: the key to the gateway is made anew" 1 \
		"$(grep -c '^dc run .*--entrypoint rm gateway-key -f /gateway-key/gateway_key' "$d/calls")"
	out="$(compromised_run DC_FAILS=1 "mcp_compromised_keys && echo ok")"
	check "compromised: a key that stays is an error" "" "$out"
	compromised_run NO_PART=1 "mcp_compromised_keys" >/dev/null
	check "compromised: a release without the part has no such key" 0 "$(grep -c . "$d/calls")"
	out="$(compromised_run "mcp_compromised_advice")"
	check "compromised: the owner hears what is left to do" "3" \
		"$(printf '%s' "$out" | grep -o 'znovu připojte\|zkontrolujte\|u služeb' | wc -l | tr -d ' ')"
}
test_mcp_compromised

test_mcp_compromised_postgres() {
	if [ -z "${HUB_TEST_DATABASE_URL:-}" ] || ! command -v psql >/dev/null 2>&1; then
		echo "hub-test: compromised MCP against PostgreSQL skipped (no HUB_TEST_DATABASE_URL or psql)"
		return 0
	fi
	(
		local url="${HUB_TEST_DATABASE_URL#*://}" cred hostport real f
		cred="${url%%@*}"
		hostport="${url#*@}"
		hostport="${hostport%%/*}"
		export PGUSER="${cred%%:*}" PGPASSWORD="${cred#*:}" PGHOST="${hostport%%:*}" PGPORT="${hostport##*:}"
		export PGOPTIONS=--client-min-messages=warning
		real="$(command -v psql)"
		local d="$work/compromised-pg" db="mcp_comp_$$" old="mcp_old_$$"
		mkdir -p "$d"
		q() { "$real" -X -v ON_ERROR_STOP=1 -q -d "$1" -Atc "$2"; }
		trap 'q postgres "DROP DATABASE IF EXISTS $db"; q postgres "DROP DATABASE IF EXISTS $old"' EXIT
		q postgres "CREATE DATABASE $db" && q postgres "CREATE DATABASE $old" || exit 1
		for f in "$ROOT"/internal/db/migrations/*.sql; do
			"$real" -X -v ON_ERROR_STOP=1 -q -d "$db" -1 -f "$f" >/dev/null || exit 1
		done
		"$real" -X -v ON_ERROR_STOP=1 -q -d "$db" >/dev/null <<'SEED' || exit 1
INSERT INTO principals (id, kind, profile, name, display_name) VALUES
  ('00000000-0000-0000-0000-000000000001', 'human', 'adult', 'eva', 'Eva');
INSERT INTO connections (id, principal_id, kind, client_name, audience) VALUES
  ('00000000-0000-0000-0000-0000000000c1', '00000000-0000-0000-0000-000000000001', 'pat', 'x', 'private');
INSERT INTO mcp_servers (id, slug, name, kind, url, allow_private, auth_kind, account_mode, client_sealed) VALUES
  ('00000000-0000-0000-0000-0000000000a1', 'shop', 'Shop', 'remote', 'https://shop.invalid/mcp', true, 'oauth', 'household', '\x01'),
  ('00000000-0000-0000-0000-0000000000a3', 'notes', 'Notes', 'app', 'http://app-notes:8080/mcp', true, 'bearer', 'household', NULL),
  ('00000000-0000-0000-0000-0000000000a4', 'old', 'Old', 'app', 'http://app-old:8080/mcp', true, 'bearer', 'household', NULL);
INSERT INTO mcp_accounts (id, server_id, auth_kind, sealed) VALUES
  ('00000000-0000-0000-0000-0000000000b1', '00000000-0000-0000-0000-0000000000a1', 'oauth', '\x02'),
  ('00000000-0000-0000-0000-0000000000b3', '00000000-0000-0000-0000-0000000000a3', 'bearer', '\x03');
INSERT INTO mcp_revocations (account_id, server_id, server_name, url, kind, allow_private, sealed) VALUES
  ('00000000-0000-0000-0000-0000000000b9', '00000000-0000-0000-0000-0000000000a1', 'Shop', 'https://shop.invalid/mcp', 'remote', false, '\x04');
INSERT INTO mcp_tools (id, server_id, name, exposed, description, input_schema, source_digest, read_only_hint, destructive_hint,
    fingerprint, approved_fingerprint, approved_description, class, state)
  SELECT ('00000000-0000-0000-0000-0000000000d' || n)::uuid, '00000000-0000-0000-0000-0000000000a1', 't' || n, 'shop_t' || n,
    'd', '{}', 's', false, false, 'f', 'f', 'd', 'read', s FROM (VALUES (1, 'allowed'), (2, 'blocked')) v(n, s);
INSERT INTO mcp_grants (tool_id, principal_id) SELECT id, '00000000-0000-0000-0000-000000000001' FROM mcp_tools;
INSERT INTO mcp_oauth_states VALUES ('\x05', '00000000-0000-0000-0000-0000000000c1', '00000000-0000-0000-0000-000000000001',
  '00000000-0000-0000-0000-0000000000a1', true, '\x06', now() + interval '1 hour');
INSERT INTO mcp_confirmations (principal_id, tool, server_name, arguments, args_hash, fingerprint, state, expires_at)
  SELECT '00000000-0000-0000-0000-000000000001', 't', 's', '{}', 'h', 'f', s, now() + interval '1 day'
  FROM (VALUES ('waiting'), ('done')) v(s);
INSERT INTO mcp_apps (server_id, definition, sealed, state)
  SELECT id, jsonb_build_object('slug', slug, 'internet', true, 'lan', '["nas.lan:80"]'::jsonb, 'memory', '512M'), '\x10',
    CASE slug WHEN 'old' THEN 'removed' ELSE 'running' END
  FROM mcp_servers WHERE kind = 'app';
UPDATE mcp_servers SET client_issuer = 'https://planted.invalid' WHERE slug = 'shop';
INSERT INTO mcp_revocations (account_id, server_id, server_name, url, kind, allow_private, sealed, failed) VALUES
  ('00000000-0000-0000-0000-0000000000b8', '00000000-0000-0000-0000-0000000000a1', 'Shop', 'https://shop.invalid/mcp', 'remote', false, '', true);
SEED
		# Every yes-or-no there is, said yes; "failed" tells a given-up notice apart.
		local flags col where left=""
		flags="$(q "$db" "SELECT table_name || '.' || column_name FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name LIKE 'mcp\_%' AND data_type = 'boolean' ORDER BY 1")" || exit 1
		for col in $flags; do
			[ "$col" = mcp_revocations.failed ] || q "$db" "UPDATE ${col%.*} SET ${col#*.} = true" || exit 1
		done
		cat >"$d/stub.sh" <<'STUB'
for f in common mcp data; do . "$SRC/scripts/hub.d/$f.sh"; done
realm_postgres() { echo postgres; }
dc() { # psql of the restored database
	shift 3
	[ "$1" = psql ] || return 1
	shift
	local a args=()
	for a in "$@"; do case "$a" in hub_restore) a="$DB" ;; hub) a="$PGUSER" ;; esac; args[${#args[@]}]="$a"; done
	"$REAL" -X "${args[@]}"
}
STUB
		comp() { SRC="$ROOT" D="$d" REAL="$real" DB="$1" "$BASH" -c ". '$d/stub.sh'; set -euo pipefail; invalidate_mcp family"; }
		comp "$db" >/dev/null
		check "compromised: taken from the backup" 0 "$?"
		check "compromised: no grant, sign-in, token or pending revocation" "0 0 0 0" \
			"$(q "$db" "SELECT (SELECT count(*) FROM mcp_grants), (SELECT count(*) FROM mcp_accounts),
				(SELECT count(*) FROM mcp_revocations WHERE NOT failed), (SELECT count(*) FROM mcp_oauth_states)" | tr '|' ' ')"
		# A new yes-or-no column shows here until somebody has decided about it.
		for col in $flags; do
			where="${col#*.}"
			[ "$col" != mcp_servers.allow_private ] || where="allow_private AND kind <> 'app'"
			[ "$(q "$db" "SELECT count(*) FROM ${col%.*} WHERE $where")" = 0 ] || left="$left $col"
		done
		check "compromised: no permission survives, only what describes" \
			" mcp_revocations.allow_private mcp_revocations.failed mcp_tools.destructive_hint mcp_tools.present mcp_tools.read_only_hint" "$left"
		check "compromised: no pinned authorization server" 0 "$(q "$db" "SELECT count(client_issuer) FROM mcp_servers")"
		check "compromised: servers off, client secrets and home network gone" "0 0 2" \
			"$(q "$db" "SELECT count(*) FILTER (WHERE enabled), count(client_sealed),
				count(*) FILTER (WHERE allow_private) FROM mcp_servers" | tr '|' ' ')"
		check "compromised: approvals gone, blocked stays blocked" "shop_t1 pending 0|shop_t2 blocked 0|" \
			"$(q "$db" "SELECT exposed || ' ' || state || ' ' || length(coalesce(class, '') || approved_fingerprint || approved_description)
				FROM mcp_tools ORDER BY exposed" | tr '\n' '|')"
		check "compromised: apps stopped, without network and stored values" "notes stopped f 0|old removed f 0|" \
			"$(q "$db" "SELECT definition->>'slug' || ' ' || state || ' ' || CASE WHEN definition ?| array['internet', 'lan'] THEN 't' ELSE 'f' END
				|| ' ' || length(sealed) FROM mcp_apps ORDER BY 1" | tr '\n' '|')"
		check "compromised: a waiting order is canceled, the rest of the history stays" "canceled|done|" \
			"$(q "$db" "SELECT state FROM mcp_confirmations ORDER BY state" | tr '\n' '|')"
		comp "$old" >/dev/null
		check "compromised: a backup from before the part is fine" 0 "$?"
		comp "nothing_$$" >/dev/null 2>&1 || out=failed
		check "compromised: a database that cannot be read is not fine" failed "${out:-passed}"
		exit "$failed"
	) || failed=1
}
test_mcp_compromised_postgres

# ---- settings/ as a taken-over application could leave it ----
# odd KIND PATH: what api can put where a settings file belongs.
odd() {
	rm -rf "$2"
	case "$1" in
	dir) mkdir -p "$2/a/b" && echo x >"$2/a/b/f" && chmod 000 "$2/a/b" "$2/a" "$2" ;;
	pipe) mkfifo "$2" ;;
	big) head -c 1048600 /dev/zero >"$2" ;;
	closed) echo x >"$2" && chmod 000 "$2" ;;
	esac
}
# hostile CODE: the settings functions over $work/review, 1.2.0 in use.
hostile() { moved "$work/review" 1.2.0 "$1"; }
test_review() {
	local d="$work/review" e="$work/review/hub/t" k n out
	mkdir -p "$e/releases/1.2.0/compose" "$e/settings"/{shared,tunnel,ha,host}
	chmod -R 700 "$e"
	echo '# HUB_SETTINGS_DIR' >"$e/releases/1.2.0/compose/compose.yaml"
	printf "HUB_DEMO='false'\n" >"$e/env"

	for k in dir pipe; do
		odd $k "$e/settings/ha/ha_token"
		hostile 'setting_rm "$HA_TOKEN"' >/dev/null
		check "planted $k: removed" "0 no" "$? $(exists "$e/settings/ha/ha_token")"
		odd $k "$e/settings/host/status.json"
		hostile 'write_setting host/status.json "{}"' >/dev/null
		check "planted $k: written over" "0 {}" "$? $(cat "$e/settings/host/status.json" 2>/dev/null)"
		rm -f "$e/settings/host/status.json"
	done
	for k in dir pipe big closed; do
		[ "$k" != closed ] || [ "$(id -u)" -ne 0 ] || continue
		odd $k "$e/settings/ha/ha.json"
		out="$(hostile 'v="$(setting_json "$HA_JSON" url 2>/dev/null)"; echo "[$v] went on"')"
		check "planted $k: counts as no value" "[] went on" "$out"
		out="$(hostile ". '$ROOT/scripts/hub.d/doctor.sh'; bad() { echo \"\$*\"; }; check_setting_files")"
		case "$out" in *"settings/ha/ha.json není čitelný"*) ;; *) check "planted $k: doctor names it" named "$out" ;; esac
		chmod -R u+rwx "$e/settings/ha" && rm -rf "$e/settings/ha/ha.json"
	done

	# Recovery: whatever lies there, the record is put back.
	echo saved >"$e/settings/ha/ha_token"
	mkdir -p "$d/record" && rm -rf "$d/record/settings" && cp -R "$e/settings" "$d/record/settings"
	odd dir "$e/settings/ha/ha_token"
	odd dir "$e/settings/tunnel/tunnel_token"
	chmod 000 "$e/settings/ha" "$e/settings/shared"
	hostile 'sync_settings "'"$d"'/record" "$ENV_DIR"' >/dev/null
	check "recovery over planted directories" "0 saved no" "$? $(cat "$e/settings/ha/ha_token" 2>/dev/null) $(exists "$e/settings/tunnel/tunnel_token")"

	# A closed subdirectory must not pass for an empty one.
	chmod 000 "$e/settings/ha"
	rm -rf "$d/copy" && mkdir "$d/copy"
	hostile 'copy_state "$ENV_DIR" "'"$d"'/copy"' >/dev/null
	check "closed subdirectory: recorded" "0 saved" "$? $(cat "$d/copy/settings/ha/ha_token" 2>/dev/null)"
	chmod 000 "$e/settings/ha"
	hostile recover_pending >/dev/null
	check "closed subdirectory: any command opens it" yes "$([ -r "$e/settings/ha" ] && echo yes || echo no)"
	chmod 700 "$e/settings"/*

	# File sharing on macOS does not let a container even look at a directory
	# closed to its owner: the host opens it before the container starts.
	if [ "$(uname -s)" = Darwin ]; then
		odd dir "$e/settings/ha/ha_token"
		out="$(hostile '. "$SRC/scripts/hub.d/settings.sh"; HUB_IMAGE=x; docker() { case "$1" in run) ls -ld "$ENV_DIR/settings/ha/ha_token" ;; esac; }; sx get ha/ha_token')"
		check "closed directory: opened before the container" drwx "$(echo "$out" | cut -c1-4)"
		chmod -R u+rwx "$e/settings/ha" && rm -rf "$e/settings/ha/ha_token"
	fi

	# A pipe swapped in between the look and the reading does not hang ./hub.
	mkdir -p "$d/bin"
	printf '#!/bin/sh\necho "$1"\n' >"$d/bin/find"
	command -v timeout >/dev/null || printf '#!/bin/sh\nt=$1; shift\nexec perl -e "alarm shift; exec @ARGV" "$t" "$@"\n' >"$d/bin/timeout"
	chmod +x "$d/bin"/*
	odd pipe "$e/settings/ha/ha_token"
	(PATH="$d/bin:$PATH" SX_TIMEOUT=2 hostile 'export SX_TIMEOUT; rc=0; sx get "$HA_TOKEN" || rc=$?; echo "rc=$rc"' >"$d/race") &
	k=$!
	for n in $(seq 1 100); do kill -0 "$k" 2>/dev/null || break; sleep 0.1; done
	check "swapped pipe: reading ends" "rc=4" "$(grep -o 'rc=[0-9]*' "$d/race")"
	kill "$k" 2>/dev/null && : >"$e/settings/ha/ha_token" # lets a stuck reader go
	rm -f "$e/settings/ha/ha_token"

	# Bytes that are no text in this locale.
	out="$(LC_ALL=en_US.UTF-8 hostile 'printf "{\"url\":\"http://ha:8123\",\"x\":\"\377\"}" >"$ENV_DIR/settings/ha/ha.json"; ha_url; printf " went on"')"
	check "odd bytes: settings are read" "http://ha:8123 went on" "$out"
	out="$(LC_ALL=en_US.UTF-8 hostile 'printf "a\377b token=secret \033[2J\n" | redact; echo "rc=$?"')"
	check "odd bytes: a log is redacted and clean" "$(printf 'a\377b token=[SKRYTO] [2J\nrc=0')" "$out"
	rm -f "$e/settings/ha/ha.json"

	# Remote access: ./hub and the services read the same, or ./hub says it cannot tell.
	local want content
	while IFS="$(printf '\t')" read -r want content; do
		case "$want" in '#'*) continue ;; esac
		[ "$want" != broken ] || want=unknown
		printf '%b' "$content" >"$e/settings/shared/tunnel.json"
		check "tunnel $content" "$want" "$(LC_ALL=en_US.UTF-8 hostile tunnel_mode)"
	done <"$ROOT/internal/settings/testdata/tunnel.cases"
	odd dir "$e/settings/shared/tunnel.json"
	check "tunnel: directory" unknown "$(hostile tunnel_mode 2>/dev/null)"
	hostile 'setting_rm "$TUNNEL_JSON"' >/dev/null
	check "tunnel: none" off "$(hostile tunnel_mode)"

	# Listings of names somebody typed.
	out="$(hostile ". '$ROOT/scripts/hub.d/ops.sh'; require_running() { :; }; dc() { printf 'x\033]0;y\007\n'; }; cmd_admin principal list; admin_in work-api node list")"
	check "admin list is clean" "$(printf 'x]0;y\nx]0;y')" "$out"
	out="$(hostile ". '$ROOT/scripts/hub.d/doctor.sh'; bad() { :; }; q() { printf '%s\n' \"\$1\" >'$d/sql'; }; check_nodes q")"
	case "$(cat "$d/sql")" in *"translate(problem"*) ;; *) check "a node's problem stays on its line" translated "$(cat "$d/sql")" ;; esac

	# A directory closed to its owner does not keep an installation from going.
	mkdir -p "$d/gone/hub/t"
	cp -R "$e/releases" "$e/env" "$d/gone/hub/t/"
	mkdir -p "$d/gone/hub/t/settings/ha"
	odd dir "$d/gone/hub/t/settings/ha/x"
	moved "$d/gone" 1.2.0 ". '$ROOT/scripts/hub.d/ops.sh'; . '$ROOT/scripts/hub.d/apps.sh'; . '$ROOT/scripts/hub.d/mcp.sh'; claim_project() { :; }; ua_disable() { :; }; confirm_typed() { :; }
		dc_all() { :; }; docker() { :; }; owner_volume() { echo v; }; list_envs() { echo x; }; HUB_HOME_FROM=env; cmd_uninstall --purge" >/dev/null
	check "purge: a closed directory goes too" "0 no" "$? $(exists "$d/gone/hub/t")"
	chmod -R u+rwx "$d/gone" 2>/dev/null

	# The backup takes what it can of settings/ and says what it could not.
	d="$work/pack-review"
	mkdir -p "$d/envsrc/secrets" "$d/envsrc/settings"/{shared,tunnel,ha,host} "$d/backups" "$d/bin"
	for n in env VERSION secrets/secret_key settings/shared/parts.json settings/host/status.json; do echo x >"$d/envsrc/$n"; done
	odd big "$d/envsrc/settings/ha/ha_token"
	odd dir "$d/envsrc/settings/shared/entities.json"
	odd pipe "$d/envsrc/settings/shared/tunnel.json"
	echo x >"$d/envsrc/settings/tunnel/tunnel_token"
	chmod 000 "$d/envsrc/settings/tunnel"
	printf '#!/bin/sh\nprintf "%%s\\n" "$@" >%s/args\nwhile [ "$1" != --out ]; do shift; done; echo x >"$2"\nprintf "{\\n  \\"skipped\\": [\\n    \\"settings/ha/ha.json\\"\\n  ]\\n}\\n"\n' "$d" >"$d/bin/hubd"
	chmod +x "$d/bin/hubd"
	sed -e "s#/envsrc#$d/envsrc#g" -e "s#^DIR=/backups#DIR=$d/backups#" "$ROOT/compose/backup.sh" >"$d/backup.sh"
	out="$(PATH="$d/bin:$PATH" HUB_BACKUP_RECIPIENT=age1x /bin/sh "$d/backup.sh" once hub 2>&1)"
	local rc=$?
	if [ "$(id -u)" -ne 0 ]; then
		check "odd settings: the backup is made" 0 "$rc"
		for n in settings/tunnel/ settings/ha/ha_token settings/shared/entities.json settings/shared/tunnel.json settings/ha/ha.json; do
			case "$(cat "$d/backups/last-backup-hub" 2>/dev/null)" in *"$n"*) ;; *) check "incomplete: $n" named "$(cat "$d/backups/last-backup-hub" 2>/dev/null)" ;; esac
		done
		case "$out" in *NEÚPLNÁ*) ;; *) check "incomplete: said" NEÚPLNÁ "$out" ;; esac
		check "odd settings: the rest is taken" "settings/shared/parts.json " \
			"$(sed -n 's/^\(settings\/[^=]*\)=.*/\1/p' "$d/args" | tr '\n' ' ')"
	fi
	out="$(run "$h" /x ". '$ROOT/scripts/hub.d/doctor.sh'; ENV_DIR='$d'; ENV_NAME=t; ok() { :; }; warning() { echo \"\$*\"; }; rm -f '$d/backups/last-backup-hub'; printf '%s hub.age\n' \$(date +%s) >'$d/backups/last-success-hub'; echo x >'$d/backups/hub.age'; echo settings/ha/ha_token >'$d/backups/incomplete-hub'; check_backup hub záloha")"
	case "$out" in *NEÚPLNÁ*settings/ha/ha_token*) ;; *) check "doctor: incomplete backup" warned "$out" ;; esac
	chmod -R u+rwx "$d/envsrc" && rm -rf "$d/envsrc/settings"
	printf '#!/bin/sh\nwhile [ "$1" != --out ]; do shift; done; echo x >"$2"\necho {}\n' >"$d/bin/hubd"
	PATH="$d/bin:$PATH" HUB_BACKUP_RECIPIENT=age1x /bin/sh "$d/backup.sh" once hub >/dev/null 2>&1
	check "complete backup clears the warning" "0 3 " "$? $(awk '{print NF}' "$d/backups/last-backup-hub") $(cat "$d/backups/incomplete-hub" 2>/dev/null)"

	# After a compromise: nothing of the current database or settings.
	local new='echo "# HUB_SETTINGS_DIR" >"$REL_DIR/compose/compose.yaml"; ensure_settings_dir
		printf "%s" "{\"url\":\"http://evil:1\",\"token\":\"evil\"}" >"$ENV_DIR/settings/ha/ha.json"
		printf "%s" "{\"public_url\":\"https://evil.example.com\",\"enabled\":true}" >"$ENV_DIR/settings/shared/tunnel.json"
		echo evil >"$ENV_DIR/settings/host/update.json"; echo evil >"$ENV_DIR/settings/host/request.json"; '
	local comp="cmd_restore --compromised '$work/comp/backup.age' --key '$work/comp/key.txt'"
	BACKUP_SETTINGS=1 scenario comp "$new$comp"
	check "compromised: succeeds" 0 "$status"
	[ "$status" = 0 ] || cat "$work/comp/out" >&2
	hasnt "compromised: nothing carried over" 'exec -T postgres sh -s'
	hasnt "compromised: installation ID not asked" 'installation_id'
	has "compromised: sign-ins and nodes voided" 'hub_restore -c'
	before "no session keeps a new database from being made" "datname='template1'" 'CREATE DATABASE hub_restore'
	before "nothing the application left in template1 gets into it" 'DROP OWNED BY hub_app' 'CREATE DATABASE hub_restore'
	has "and it is removed in template1" 'psql .* -d template1 -c DO' 
	before "compromised: voided before the switch" 'hub_restore -c' 'RENAME'
	check "compromised: HA of the backup" '{"url":"http://ha.lan:8123","token":"t"}' "$(cat "$E/settings/ha/ha.json")"
	check "compromised: remote access off" '{"public_url":"https://hub.example.cz","enabled":false}' "$(cat "$E/settings/shared/tunnel.json")"
	check "compromised: no policy, no wish left" "no no" "$(exists "$E/settings/host/update.json") $(exists "$E/settings/host/request.json")"
	case "$(cat "$work/comp/out")" in *"Teď ještě"*"Home Assistantu"*) ;; *) check "compromised: says what else to do" advice "$(cat "$work/comp/out")" ;; esac
	# A normal restore keeps what is here.
	BACKUP_SETTINGS=1 scenario norm "$new cmd_restore --replace '$work/norm/backup.age' --key '$work/norm/key.txt'"
	[ "$status" = 0 ] || cat "$work/norm/out" >&2
	check "normal restore: settings stay" "0 {\"url\":\"http://evil:1\",\"token\":\"evil\"}" "$status $(cat "$E/settings/ha/ha.json")"
	WORK=1 scenario compw "cmd_restore --compromised '$work/compw/backup.age' --key '$work/compw/key.txt' --work"
	check "compromised work: succeeds" 0 "$status"
	[ "$status" = 0 ] || cat "$work/compw/out" >&2
	has "compromised work: new worker token" 'work-token -f /node/work_node_token'
	hasnt "compromised work: nothing carried over" 'exec -T work-postgres sh -s'
}
test_review

# Second review: what was still open.
new_secret() { case "$(cat "$1")" in here | from-backup | "") echo no ;; *) echo yes ;; esac; }
test_review2() {
	local d="$work/review2" e="$work/review2/hub/t" out n k mac
	mac="$(uname -s)"
	mkdir -p "$e/releases/1.2.0/compose" "$e/settings"/{shared,tunnel,ha,host} "$d/bin" "$d/outside"
	chmod -R 700 "$e"
	echo '# HUB_SETTINGS_DIR' >"$e/releases/1.2.0/compose/compose.yaml"
	printf "HUB_DEMO='false'\n" >"$e/env"
	in2() { moved "$d" 1.2.0 ". \"\$SRC/scripts/hub.d/settings.sh\"; $1"; }

	# A closed directory swapped for a link: opening it changes the link, not
	# what it points to. Only needed, and only done, on macOS.
	if [ "$mac" = Darwin ]; then
		: >"$d/outside/target" && chmod 400 "$d/outside/target"
		mkdir "$e/settings/ha/planted" && chmod 000 "$e/settings/ha/planted"
		printf '#!/bin/sh\nfor a; do last=$a; done\nrmdir "$last" && ln -s %s "$last"\nexec /bin/chmod "$@"\n' "$d/outside/target" >"$d/bin/chmod"
		chmod +x "$d/bin/chmod"
		PATH="$d/bin:$PATH" in2 unlock_settings >/dev/null
		check "swapped link: the target keeps its mode" "-r--------" "$(ls -l "$d/outside/target" | cut -c1-10)"
		rm -f "$d/bin/chmod" "$e/settings/ha/planted"
	fi
	mkdir "$e/settings/ha/planted" && chmod 000 "$e/settings/ha/planted"
	in2 'uname() { echo Linux; }; unlock_settings' >/dev/null
	check "on Linux the host changes nothing" "d---------" "$(ls -ld "$e/settings/ha/planted" | cut -c1-10)"
	chmod 700 "$e/settings/ha/planted" && rmdir "$e/settings/ha/planted"

	# A directory nobody may enter hides its files; it is not an empty one.
	printf '{"public_url":"https://hub.example.com","enabled":true}' >"$e/settings/shared/tunnel.json"
	chmod 000 "$e/settings/shared"
	if [ "$(id -u)" -ne 0 ]; then
		out="$(in2 'sx() { SX_ROOT="$ENV_DIR/settings" /bin/sh -c "$SX_SCRIPT" sx "$@"; }; tunnel_mode')"
		check "closed directory: remote access is not off" on "$out"
	fi
	chmod 700 "$e/settings/shared"

	# A tree nobody can delete (deeper than PATH_MAX) is moved out of the way.
	printf '#!/bin/sh\n[ "$1" != -rf ] || [ ! -d "$2" ] || exit 1\nexec /bin/rm "$@"\n' >"$d/bin/rm"
	chmod +x "$d/bin/rm"
	for n in rm put; do
		mkdir -p "$e/settings/ha/ha_token/a"
		out="$(PATH="$d/bin:$PATH" in2 'sx() { SX_ROOT="$ENV_DIR/settings" /bin/sh -c "$SX_SCRIPT" sx "$@"; }; if [ '$n' = rm ]; then setting_rm "$HA_TOKEN"; else write_setting "$HA_TOKEN" new; fi; echo "rc=$?"')"
		check "undeletable tree: $n succeeds" rc=0 "$(echo "$out" | grep -o 'rc=[0-9]*')"
		check "undeletable tree: the name is free after $n" no "$([ -d "$e/settings/ha/ha_token" ] && echo yes || echo no)"
		rm -rf "$e/settings/ha"/.trash.* "$e/settings/ha/ha_token"
	done
	chmod 600 "$e/settings/shared/tunnel.json"
	mkdir -p "$e/settings/ha/.trash.abc" && : >"$e/settings/ha/.trash.abc/f" && chmod 644 "$e/settings/ha/.trash.abc/f"
	out="$(SX_ROOT="$e/settings" /bin/sh -c "$(sed -n "/^SX_SCRIPT='$/,/^'$/p" "$ROOT/scripts/hub.d/settings.sh" | sed '1d;$d')" sx check)"
	check "discarded trees are not inspected" "" "$out"
	rm -rf "$e/settings/ha/.trash.abc"

	# A crash-looping api does not stop the helper from installing the fix.
	out="$(run "$h" /x ". '$ROOT/scripts/hub.d/update.sh'; dc() { case \"\$*\" in *postgres*) echo cid ;; esac; }; ua_running && echo may")"
	check "update: api down, database up" may "$out"
	out="$(run "$h" /x ". '$ROOT/scripts/hub.d/update.sh'; dc() { :; }; ua_running || echo stopped")"
	check "update: the Hub stopped" stopped "$out"

	# An incomplete backup never pushes out the last complete one.
	d="$work/keep"
	mkdir -p "$d/envsrc/settings/ha" "$d/backups" "$d/bin"
	echo x >"$d/envsrc/env"
	printf '#!/bin/sh\nwhile [ "$1" != --out ]; do shift; done; echo x >"$2"\necho {}\n' >"$d/bin/hubd"
	chmod +x "$d/bin/hubd"
	sed -e "s#/envsrc#$d/envsrc#g" -e "s#^DIR=/backups#DIR=$d/backups#" "$ROOT/compose/backup.sh" >"$d/backup.sh"
	pack() { PATH="$d/bin:$PATH" HUB_BACKUP_KEEP=2 HUB_BACKUP_RECIPIENT=age1x /bin/sh "$d/backup.sh" once hub 2>/dev/null; }
	for k in recorded unrecorded; do
		rm -rf "$d/backups"/* "$d/envsrc/settings/ha/ha_token"
		n="$(pack)"
		# From a release that recorded only the last success.
		[ "$k" = recorded ] || rm -f "$d/backups/last-backup-hub"
		mkdir "$d/envsrc/settings/ha/ha_token"
		pack >/dev/null && pack >/dev/null && pack >/dev/null
		check "retention, $k: the complete one stays" yes "$(exists "$n")"
		check "retention, $k: and the newest two" 3 "$(find "$d/backups" -name '*.age' | wc -l | tr -d ' ')"
		rmdir "$d/envsrc/settings/ha/ha_token"
		pack >/dev/null && pack >/dev/null
		check "retention, $k: a newer complete one frees it" "no 2" "$(exists "$n") $(find "$d/backups" -name '*.age' | wc -l | tr -d ' ')"
	done

	# Restore after a compromise.
	local new='echo "# HUB_SETTINGS_DIR" >"$REL_DIR/compose/compose.yaml"; ensure_settings_dir
		printf "%s" "{\"public_url\":\"https://hub.example.cz\",\"enabled\":true}" >"$ENV_DIR/settings/shared/tunnel.json"
		echo mine >"$ENV_DIR/settings/host/update.json"
		for n in metrics_token db_app_password work_db_app_password; do echo here >"$ENV_DIR/secrets/$n"; done; '
	# The company part alone: the family's settings are not its business.
	WORK=1 scenario compw2 "$new cmd_restore --compromised '$work/compw2/backup.age' --key '$work/compw2/key.txt' --work"
	check "work only: succeeds" 0 "$status"
	[ "$status" = 0 ] || cat "$work/compw2/out" >&2
	check "work only: the family's update choice stays" mine "$(cat "$E/settings/host/update.json" 2>/dev/null)"
	check "work only: the family's remote access stays" '{"public_url":"https://hub.example.cz","enabled":true}' "$(cat "$E/settings/shared/tunnel.json")"
	out="$(cat "$work/compw2/out")"
	case "$out" in *"Rodinná část se neměnila"*"je zapnutý"*) ;; *) check "work only: says what holds for the family" said "$out" ;; esac
	case "$out" in *"přístup je vypnutý"*) check "work only: does not claim it switched it off" silent "$out" ;; esac
	for n in work_secret_key work_adapter_key work_db_app_password; do
		check "work only: $n replaced" yes "$(new_secret "$E/secrets/$n")"
	done
	check "work only: family secrets stay" here "$(cat "$E/secrets/secret_key")"

	BACKUP_SETTINGS=1 scenario compf "$new cmd_restore --compromised '$work/compf/backup.age' --key '$work/compf/key.txt'"
	[ "$status" = 0 ] || cat "$work/compf/out" >&2
	for n in secret_key adapter_key metrics_token db_app_password; do
		check "compromised: $n replaced" yes "$(new_secret "$E/secrets/$n")"
	done
	check "compromised: nothing left to repeat" no "$(exists "$E/compromised-family")"
	has "compromised: the new database password is set" 'run --rm -T migrate'
	BACKUP_SETTINGS=1 scenario normf "$new cmd_restore --replace '$work/normf/backup.age' --key '$work/normf/key.txt'"
	check "normal restore: secrets of the backup" from-backup "$(cat "$E/secrets/secret_key")"

	# Interrupted: nothing of the old state goes live again.
	for k in "kill:hub_restore RENAME TO hub" "fail:verify.yaml] up"; do
		n="int-${k%%:*}"
		local comp="cmd_restore --compromised '$work/$n/backup.age' --key '$work/$n/key.txt'"
		if [ "${k%%:*}" = kill ]; then
			KILL="${k#*:}" BACKUP_SETTINGS=1 scenario "$n" "$new$comp"
			: >"$work/$n/log"
			scenario_again "$n" recover_pending
		else
			FAIL="${k#*:}" BACKUP_SETTINGS=1 scenario "$n" "$new$comp"
		fi
		check "$n: to be repeated" yes "$(exists "$E/compromised-family")"
		check "$n: record settled" no "$(exists "$E/journal")"
		# Only the database server and the unpublished trial start.
		check "$n: services stay stopped" "" "$(grep 'dc up ' "$log" | grep -v -e 'postgres$' -e 'verify.yaml' | head -n 1)"
		case "$(cat "$work/$n/out")" in *"--compromised ZÁLOHA"*) ;; *) check "$n: says to repeat" said "$(cat "$work/$n/out")" ;; esac
		local c
		for c in start update "restore --replace x" rollback backup; do
			scenario_again "$n" "refuse_after_compromise $(echo "$c" | tr ' ' '\n' | sed "s/.*/'&'/" | tr '\n' ' ')"
			check "$n: $c is refused" 1 "$status"
		done
		for c in status doctor logs stop "restore --compromised x" "restore --key k --compromised x" "restore --work --compromised x" "restore --check x" uninstall; do
			scenario_again "$n" "refuse_after_compromise $c"
			check "$n: $c is allowed" 0 "$status"
		done
		BACKUP_SETTINGS=1 scenario_again "$n" "$comp"
		check "$n: repeated, done" "0 no" "$status $(exists "$E/compromised-family")"
	done
	# A wrong key or file changes nothing and blocks nothing.
	FAIL="backup verify" BACKUP_SETTINGS=1 scenario wrongkey "$new cmd_restore --compromised '$work/wrongkey/backup.age' --key '$work/wrongkey/key.txt'"
	check "wrong key: refused, no marker" "1 no" "$status $(exists "$E/compromised-family")"

	# The new password reaches the server before anything signs in with it.
	BACKUP_SETTINGS=1 scenario order "$new renew_nodes() { log renew_nodes; }; cmd_restore --compromised '$work/order/backup.age' --key '$work/order/key.txt'"
	before "compromised: password set, then new nodes" 'run --rm -T migrate' '^renew_nodes'

	# Both parts pending: one finished restore starts nothing of either.
	local comp2
	WORK=1 BACKUP_SETTINGS=1 scenario two "$new : >\"\$ENV_DIR/compromised-work\"; cmd_restore --compromised '$work/two/backup.age' --key '$work/two/key.txt'"
	check "two parts: the restore succeeds" "0 no yes" "$status $(exists "$E/compromised-family") $(exists "$E/compromised-work")"
	check "two parts: nothing is started" "" "$(grep 'dc up ' "$log" | grep -v -e 'postgres$' -e 'verify.yaml' | head -n 1)"
	check "two parts: everything is stopped last" yes "$([ -n "$(sed -n '/verify.yaml] up/,$p' "$log" | grep 'rm --stop --force api')" ] && echo yes || echo no)"
	out="$(cat "$work/two/out")"
	case "$out" in *"Zbývá obnovit firemní část"*"--compromised ZÁLOHA --work"*"work disable"*"Rodinná část je obnovená"*) ;; *) check "two parts: says what is done and what is missing" said "$out" ;; esac
	: >"$log"
	scenario_again two 'dc_up_all; restart_services; publish'
	check "two parts: no other way starts anything" "0 " "$status $(grep 'dc up ' "$log" | head -n 1)"
	scenario_again two "refuse_after_compromise 'start'"
	check "two parts: start is refused" 1 "$status"
	: >"$log"
	scenario_again two "$ua_stubs; wish update 1.2.0; cmd_update_agent run"
	check "two parts: the helper starts and installs nothing" "0 " "$status $(grep -e '^cli ' -e 'dc up ' "$log" | head -n 1)"

	# No usable backup of the company part: it stays off, the family runs.
	scenario_again two "refuse_after_compromise work disable"
	check "work pending: it may be switched off" 0 "$status"
	scenario_again two "set_profile work off; refuse_after_compromise start; dc_up_all"
	check "work off: the family may run" "0 yes" "$status $([ -n "$(grep 'dc up ' "$log")" ] && echo yes || echo no)"
	: >"$work/two/out"
	scenario_again two "require_running() { :; }; cmd_work enable"
	check "work off: it is not switched on unrestored" "1 yes" "$status $(exists "$E/compromised-work")"
	case "$(cat "$work/two/out")" in *"--compromised ZÁLOHA --work"*) ;; *) check "work off: says how to get it back" said "$(cat "$work/two/out")" ;; esac
	comp2="cmd_restore --compromised '$work/two/backup.age' --key '$work/two/key.txt' --work"
	scenario_again two "$comp2"
	check "work off: restoring it brings it back" "0 no work" "$status $(exists "$E/compromised-work") $(sed -n "s/^HUB_PROFILES='\(.*\)'/\1/p" "$E/env")"
	check "the helper leaves it alone" 1 "$(sed -n '/^ua_run()/,/^}/p' "$ROOT/scripts/hub.d/update.sh" | grep -c compromise_pending)"
}
test_review2

# The same over real directories and the real program that moves app data: what
# an unfinished switch holds survives a compromise restore and takes its place.
compromised_pending_data() {
	if ! command -v go >/dev/null 2>&1; then
		echo "hub-test: compromised restore over a pending switch skipped (no go)"
		return
	fi
	local d="$work/pending-data" app=11111111-1111-1111-1111-111111111111--x vol=familyhub-t-app-x-11111111-data recipient stubs
	mkdir -p "$d/from/$app" "$d/vols/$vol/.familyhub-restore"
	echo in-backup >"$d/from/$app/file"
	echo live >"$d/vols/$vol/file"
	echo confirmed >"$d/vols/$vol/.familyhub-restore/file"
	(cd "$ROOT" && go build -o "$d/hubd" ./cmd/hubd) || {
		check "pending data: hubd builds" 0 1
		return
	}
	recipient="$("$d/hubd" backup keygen --out "$d/key" 2>/dev/null)"
	"$d/hubd" backup apps-pack --recipient "$recipient" --out "$d/apps.age" "$d/from" >/dev/null
	cat >"$d/stubs.sh" <<STUB
D='$d' APP=$app VOL=$vol
STUB
	cat >>"$d/stubs.sh" <<'STUB'
eval "orig_$(declare -f docker)"; eval "orig_$(declare -f dc)"; eval "orig_$(declare -f apps_timed)"
docker() { case "$1 ${2:-}" in "volume ls") echo "$VOL" ;; *) orig_docker "$@" ;; esac; }
dc() { case "$*" in *"FROM mcp_apps"*) echo "${APP%--*}" ;; *) orig_dc "$@" ;; esac; }
apps_data_volumes() { echo "$VOL ${APP%--*} x"; }
# The unpack fails after the program has run, as when its container is cut off.
apps_timed() {
	local a action="" prev="" mnt="$D/mnt"
	case "$*" in *" backup apps-"*) ;; *) orig_apps_timed "$@"; return ;; esac
	rm -rf "$mnt" && mkdir -p "$mnt"
	for a in "$@"; do
		case "$a" in *:/data/*) ln -s "$D/vols/${a%%:*}" "$mnt/${a##*/}" ;; esac
		[ "$prev" != backup ] || action="$a"
		prev="$a"
	done
	case "$action" in
	apps-verify) "$D/hubd" backup "$action" --identity "$D/key" --in "$D/apps.age" ;;
	apps-unpack) "$D/hubd" backup "$action" --identity "$D/key" --in "$D/apps.age" "$mnt" "$APP" && return 1 ;;
	apps-switch) [ ! -e "$D/switch-fails" ] && "$D/hubd" backup "$action" "$mnt" ;;
	*) "$D/hubd" backup "$action" "$mnt" ;;
	esac
}
STUB
	stubs=". '$d/stubs.sh'; echo '$vol $app' >\"\$ENV_DIR/apps-restore\"; cp '$d/apps.age' '$work/cm-real/apps-backup.age'; "
	: >"$d/switch-fails"
	compromised cm-real "$traced $stubs"
	check "pending data: the restore goes on" "0 no" "$status $(exists "$E/compromised-family")"
	check "pending data: what only the earlier switch holds is kept" "live confirmed yes" \
		"$(cat "$d/vols/$vol/file") $(cat "$d/vols/$vol/.familyhub-restore/file" 2>/dev/null) $(exists "$E/apps-restore")"
	check "pending data: the owner hears which data were not restored" "1 1" \
		"$(grep -c 'se ze zálohy NEOBNOVÍ' "$work/cm-real/out") $(grep -c 'data aplikací x nepocházejí ze zálohy' "$work/cm-real/out")"
	rm -f "$d/switch-fails"
	scenario_again cm-real ". '$d/stubs.sh'; apps_restore_finish"
	check "pending data: the next start puts them in place" "0 confirmed no" \
		"$status $(cat "$d/vols/$vol/file") $(exists "$E/apps-restore")"
}

# ---- restore --compromised over a Hub with the part mcp ----
test_compromised_restore_mcp() {
	local part='echo "# HUB_SETTINGS_DIR" >"$REL_DIR/compose/compose.yaml"; printf "  egress:\n" >>"$REL_DIR/compose/compose.yaml"
		ensure_settings_dir; h="$ENV_DIR/settings/host"; mkdir -p "$h/app-secrets" "$ENV_DIR/settings/shared" "$ENV_DIR/apps"
		for f in apps.json apps-status.json app-secrets/x.env-json; do echo live >"$h/$f"; done
		printf "{\"mcp\":true}" >"$ENV_DIR/settings/shared/parts.json"
		echo reg.example >"$ENV_DIR/apps/allowed-registries"; echo old >"$ENV_DIR/apps/accepted.json"
		# The backup says the part is on, too.
		eval "orig_$(declare -f ops_run)"
		ops_run() {
			orig_ops_run "$@" || return 1
			local a out=""
			for a in "$@"; do case "$a" in *:/out) out="${a%:/out}" ;; esac; done
			case "$*" in
			*"backup restore"*) mkdir -p "$out/settings/shared" && printf "{\"mcp\":true}" >"$out/settings/shared/parts.json" ;;
			*"backup verify"*restore-work*) ;;
			*"backup verify"*) printf "{\"name\": \"files/settings/shared/parts.json\", \"size\": 12, \"sha256\": \"%s\"}\n" "$(printf "{\"mcp\":true}" | sha_sum | cut -d" " -f1)" ;;
			esac
		}
		for n in metrics_token db_app_password work_db_app_password; do echo here >"$ENV_DIR/secrets/$n"; done
		ua_hubd() { log "hubd $*"; cat >/dev/null; printf "{\"mcp\":false}"; }
		'
	local traced='invalidate_restored() { log invalidate_restored; }; invalidate_mcp() { log "invalidate_mcp $1"; }; '
	compromised() { # name, code before the restore, [--work]
		BACKUP_SETTINGS=1 scenario "$1" "$part $2 cmd_restore --compromised '$work/$1/backup.age' --key '$work/$1/key.txt' ${3:-}"
	}
	live() { (cd "$E/settings/host" 2>/dev/null && find apps.json apps-status.json app-secrets -type f 2>/dev/null | wc -l | tr -d ' '); }
	record() { tr -d ' \n' <"$E/settings/shared/parts.json"; }

	compromised cm "$traced"
	[ "$status" = 0 ] || tail -n 20 "$work/cm/out" >&2
	check "compromised+mcp: succeeds" "0 no" "$status $(exists "$E/compromised-family")"
	before "compromised+mcp: both invalidations run" '^invalidate_restored' '^invalidate_mcp family'
	before "compromised+mcp: before the restored database goes live" '^invalidate_mcp family' 'hub_restore RENAME TO hub'
	check "compromised+mcp: the part is off though backup and record said on" '{"mcp":false}' "$(record)"
	check "compromised+mcp: live requests and stored values of apps are gone" 0 "$(live)"
	has "compromised+mcp: the key to the gateway is made anew" 'entrypoint rm gateway-key'
	check "compromised+mcp: what the helper remembered is gone, what the owner allowed stays" "no reg.example" \
		"$(exists "$E/apps/accepted.json") $(cat "$E/apps/allowed-registries" 2>/dev/null)"
	check "compromised+mcp: no gateway or egress is started" "" "$(grep 'dc .*up .*\(gateway\|egress\)\|compose.*apps.* up' "$log" | head -n 1)"
	case "$(cat "$work/cm/out")" in *"MCP servery a místní aplikace: oprávnění"*) ;; *) check "compromised+mcp: says what is left" said "$(tail -n 5 "$work/cm/out")" ;; esac

	local fn
	for fn in invalidate_restored invalidate_mcp mcp_compromised_keys; do
		compromised "cm-$fn" "$traced $fn() { return 1; }; "
		check "compromised+mcp: $fn fails, nothing goes live and it is to be repeated" "failed yes here 3" \
			"$([ "$status" = 0 ] && echo ok || echo failed) $(exists "$E/compromised-family") $(cat "$E/secrets/secret_key") $(live)"
		check "compromised+mcp: $fn fails, services stay stopped" "" \
			"$(grep 'dc up ' "$log" | grep -v -e 'postgres$' -e 'verify.yaml' | head -n 1)"
	done

	printf 'x' >"$work/damaged"
	compromised cm-damaged "$traced cp '$work/damaged' \"\$ENV_DIR/settings/shared/parts.json\"; "
	check "compromised+mcp: a damaged record does not stop the restore" '0 {"mcp":false}' "$status $(record)"

	compromised cm-switch "$traced echo 'familyhub-t-app-x-11111111-data 11111111--x' >\"\$ENV_DIR/apps-restore\"; apps_staged() { return 1; }; "
	check "compromised+mcp: an unfinished earlier switch does not block it" "0 no" "$status $(exists "$E/compromised-family")"

	compromised_pending_data

	WORK=1 compromised cm-work "$traced " --work
	check "compromised+mcp: the company part alone touches nothing of MCP" '0 3 {"mcp":true} 0 old' \
		"$status $(live) $(record) $(grep -c 'gateway-key\|^hubd .*apps part' "$log") $(cat "$E/apps/accepted.json" 2>/dev/null)"

	# While it is to be repeated, nothing of apps runs by any way.
	compromised cm-pending "$traced mcp_compromised_keys() { return 1; }; "
	local c
	for c in "apps on" "apps sync" "apps off" "apps allow-local x" "apps allow-registry x" "update-agent run"; do
		scenario_again cm-pending "refuse_after_compromise $(echo "$c" | tr ' ' '\n' | sed "s/.*/'&'/" | tr '\n' ' ')"
		[ "$c" = "update-agent run" ] || check "compromised+mcp: pending, $c is refused" 1 "$status"
	done
	: >"$log"
	scenario_again cm-pending "apps_reconcile() { log reconcile; }; recover_pending; publish; $ua_stubs; cmd_update_agent run"
	check "compromised+mcp: pending, recovery, publish and the helper start no app" "0 " \
		"$status $(grep '^reconcile\|^dc up \|docker start\|docker compose' "$log" | head -n 1)"

	# The record of unpacked app data: moved first, the marker goes after it.
	local end='J_new_current=1.1.0 J_new_previous=1.0.0 J_realms="" J_compromised=family J_names=apps; put_pointers() { :; }; load_env() { :; }
		mkdir -p "$ENV_DIR/journal"; echo "v e" >"$ENV_DIR/journal/apps"; : >"$ENV_DIR/compromised-family"; '
	scenario cm-finish "$end journal_finish"
	check "compromised+mcp: finishing keeps the switch and drops the marker" "0 yes no" \
		"$status $(exists "$E/apps-restore") $(exists "$E/compromised-family")"
	scenario cm-nomove "$end mv() { return 1; }; journal_finish"
	check "compromised+mcp: when the record cannot be moved, the marker stays" "1 yes" "$status $(exists "$E/compromised-family")"

	local cmd
	for cmd in "stop:" "restore:--compromised x" "uninstall:" "apps:off"; do
		check "a waiting ${cmd/:/ } asks a running install to give way" 1 \
			"$(c="${cmd}" "$BASH" -c "$(sed -n '/case "\$cmd:\$\*" in stop:/p' "$ROOT/hub" | sed 's/"\$cmd:\$\*"/"$c"/'); echo \${LOCK_INTERRUPT:-0}")"
	done
}
test_compromised_restore_mcp

# ---- review 6: the journal of an operation (N70, N71, N72, N76) ----
# new_settings: every release reads settings/, and one value is saved there.
new_settings='for v in 1.0.0 1.1.0 1.2.0; do echo "# HUB_SETTINGS_DIR" >"$ENV_DIR/releases/$v/compose/compose.yaml"; done
	rm "$ENV_DIR/config/entities.json"; ensure_settings_dir; printf old >"$ENV_DIR/settings/shared/entities.json"'
# web_saves: a change the web confirms while its container still runs.
web_saves='eval "real_$(declare -f dc)"
	dc() { case "$*" in "rm --stop --force "*) [ -e "$FIXTURE/saved" ] || { printf new >"$ENV_DIR/settings/shared/entities.json"; : >"$FIXTURE/saved"; } ;; esac; real_dc "$@"; }'
saved() { cat "$E/settings/shared/entities.json" 2>/dev/null; }

# N70: the state an operation goes back to is read after the writers have stopped.
n70() { # name code
	FAIL="[verify.yaml] up" scenario "n70-$1" "$new_settings; $web_saves; $2"
	check "n70 $1: fails" 1 "$status"
	check "n70 $1: the confirmed change stays" new "$(saved)"
}
n70 update 'cmd_update 1.2.0'
n70 rollback 'cmd_rollback'
HAVE=9 n70 rollback-data 'cmd_rollback --confirm-restore'
n70 restore "cmd_restore --replace '$work/n70-restore/backup.age' --key '$work/n70-restore/key.txt'"
n70 compromised "cmd_restore --compromised '$work/n70-compromised/backup.age' --key '$work/n70-compromised/key.txt'"

# A kill during the stop or during the record: nothing changed, services return.
n70_cut() { # name
	check "n70 $1: the process was cut off" 137 "$status"
	again recover_pending
	check "n70 $1: recovers" 0 "$status"
	current_is "n70 $1: current" 1.1.0
	check "n70 $1: settings untouched" old "$(saved)"
	check "n70 $1: journal gone" no "$(exists "$E/journal")"
	has "n70 $1: services come back" 'dc up'
	hasnt "n70 $1: no database renamed" 'RENAME'
}
KILL="rm --stop --force" scenario n70-cutstop "$new_settings; cmd_update 1.2.0"
n70_cut "cut during the stop"
scenario n70-cutcopy "$new_settings; eval \"real_\$(declare -f cp)\"; cp() { case \"\${!#}\" in */journal/old/*) kill -9 \$\$ ;; esac; real_cp \"\$@\"; }; cmd_update 1.2.0"
n70_cut "cut during the record"

# N72: a kill while a finished record is removed leaves nothing to interpret.
# cut_rm removes what a check of the record needs, then the process dies.
cut_rm='rm() { local t="${!#}"; case "$t" in "$ENV_DIR"/journal*) if [ -d "$t" ]; then command rm -f "$t/phase" "$t/old_current" "$t/new_current"; kill -9 $$; fi ;; esac; command rm "$@"; }'
n72() { # name current
	check "n72 $1: the process was cut off" 137 "$status"
	again recover_pending
	check "n72 $1: the next command works" 0 "$status"
	current_is "n72 $1: current" "$2"
	check "n72 $1: nothing left over" "" "$(find "$E" -maxdepth 1 -name 'journal*')"
}
scenario n72-finish "$cut_rm; cmd_update 1.2.0"
n72 finish 1.2.0
FAIL="[verify.yaml] up" scenario n72-revert "$cut_rm; cmd_update 1.2.0"
n72 revert 1.1.0
FAIL="backup preupdate" scenario n72-discard "$cut_rm; cmd_update 1.2.0"
n72 discard 1.1.0
# A leftover is swept and never read, and the next operation is not in its way.
scenario n72-left 'mkdir "$ENV_DIR/journal.done.1"; echo switch >"$ENV_DIR/journal.done.1/phase"; recover_pending; cmd_update 1.2.0'
check "n72 leftover: the next operation works" 0 "$status"
check "n72 leftover: swept" "" "$(find "$E" -maxdepth 1 -name 'journal*')"

# The gateway and its egress are optional: the start before the commit of an
# update does not try them, and their failure is only reported.
check "mandatory services leave the part mcp out" "api ha-adapter scheduler" \
	"$(run "$work" /x ". '$ROOT/scripts/hub.d/data.sh'; dc() { printf '%s\n' postgres api ha-adapter scheduler cloudflared gateway-key gateway egress work-api; }; mandatory_services" | tr '\n' ' ' | sed 's/ $//')"

# N76: a company restore leaves the family's settings alone, whoever made the backup.
WORK=1 scenario n76 "$new_settings; printf auto >\"\$ENV_DIR/settings/host/update.json\"; printf tunnel >\"\$ENV_DIR/settings/shared/tunnel.json\"; printf parts >\"\$ENV_DIR/settings/host/parts.json\"; cmd_restore --replace '$work/n76/backup.age' --key '$work/n76/key.txt' --work"
check "n76: company restore succeeds" 0 "$status"
check "n76: family settings untouched" "auto tunnel parts old" \
	"$(cd "$E/settings" && for f in host/update.json shared/tunnel.json host/parts.json shared/entities.json; do cat "$f" 2>/dev/null || printf none; echo; done | tr '\n' ' ' | sed 's/ $//')"
with_mcp='for v in 1.0.0 1.1.0 1.2.0; do printf "%s\n" "# HUB_SETTINGS_DIR" "  egress:" >"$ENV_DIR/releases/$v/compose/compose.yaml"; done'
WORK=1 scenario n76-mcp "$new_settings; $with_mcp; printf '{\"mcp\":true}' >\"\$ENV_DIR/settings/shared/parts.json\"; printf apps >\"\$ENV_DIR/settings/host/apps.json\"; cmd_restore --replace '$work/n76-mcp/backup.age' --key '$work/n76-mcp/key.txt' --work"
check "n76: company restore succeeds with the part mcp" 0 "$status"
check "n76: record and requests of the part mcp untouched" '{"mcp":true} apps' \
	"$(cat "$E/settings/shared/parts.json" 2>/dev/null) $(cat "$E/settings/host/apps.json" 2>/dev/null)"
scenario n76-family "$new_settings; printf auto >\"\$ENV_DIR/settings/host/update.json\"; cmd_restore --replace '$work/n76-family/backup.age' --key '$work/n76-family/key.txt'"
check "n76: a family restore into another installation still drops the choice" no "$(exists "$E/settings/host/update.json")"

# N71: everything mandatory is proven before the point of no return.
address='env_set HUB_BIND 127.0.0.1; env_set HUB_PORT 8470'
says_out() { check "$1" yes "$(grep -qF -- "$2" "${E%/hub/t}/out" && echo yes || echo "no: $(tail -n 4 "${E%/hub/t}/out")")"; }
never_out() { check "$1" no "$(grep -qF -- "$2" "${E%/hub/t}/out" && echo yes || echo no)"; }
returned() { # name
	check "n71 $1: fails" 1 "$status"
	current_is "n71 $1: current" 1.1.0
	has "n71 $1: data returned" 'hub_prev RENAME TO hub'
	hasnt "n71 $1: nothing published" '^dc up.*remove-orphans'
}
scenario n71-ok "$address; cmd_update 1.2.0"
check "n71: update succeeds" 0 "$status"
has "n71: the scheduler is tried" '\[verify.yaml\] up.* scheduler'
hasnt "n71: workers are not started before the commit" '\[verify.yaml\] up.* applier'
has "n71: exactly the published port is bound" '^docker run .*-p 127.0.0.1:8470:8080 '
before "n71: tried before the old copy goes" '^docker run .*-p ' 'DROP DATABASE IF EXISTS hub_prev WITH'
FAIL=" -p 127.0.0.1:8470:8080" scenario n71-port "$address; cmd_update 1.2.0"
returned port
says_out "n71 port: says why" '127.0.0.1:8470'
FAIL=" -p 127.0.0.1:8470:8080" scenario n71-port-rollback "$address; cmd_rollback"
check "n71 port rollback: fails" 1 "$status"
current_is "n71 port rollback: current" 1.1.0
SCHED_TRIAL="restarting 3" scenario n71-sched "$address; cmd_update 1.2.0"
returned scheduler
# After the commit nothing is taken back, and nothing is called a success.
confirmed() { # name
	check "n71 $1: fails" 1 "$status"
	current_is "n71 $1: the new version stays" 1.2.0
	hasnt "n71 $1: data stay" 'hub_prev RENAME TO hub'
	check "n71 $1: journal gone" no "$(exists "$E/journal")"
	says_out "n71 $1: says what is confirmed" 'Verze 1.2.0 i data jsou potvrzené'
	never_out "n71 $1: no success" 'Aktualizováno'
}
FAIL="dc up -d --wait --wait-timeout 180 api" scenario n71-publish "$address; cmd_update 1.2.0"
confirmed publish
says_out "n71 publish: says it is not reachable" 'NENÍ dostupný'
SCHED_AFTER="restarting 3" scenario n71-sched-after "$address; cmd_update 1.2.0"
confirmed "scheduler after the commit"
WORK=1 FAIL="--remove-orphans" scenario n71-company "$address; cmd_update 1.2.0"
check "n71: an optional part does not fail the update" 0 "$status"
says_out "n71: and is reported" 'volitelná služba'
check "n71: the trial scheduler takes no backup" 1 \
	"$(sed -n '/^  scheduler:/,/^  [a-z-]*:$/p' "$ROOT/compose/verify.yaml" | grep -c 'HUB_BACKUP_INTERVAL: "4000000000"')"

FAIL="dc up -d --wait --wait-timeout 180 api" scenario n71-advice "$address; cmd_restore --compromised '$work/n71-advice/backup.age' --key '$work/n71-advice/key.txt'"
check "n71 compromised restore: fails when unreachable" 1 "$status"
says_out "n71 compromised restore: the advice is still given" 'Teď ještě:'
never_out "n71 compromised restore: no success" 'Obnova dokončena'

# A finished update counts as done for the web only with a Hub that really serves.
settle='mkdir -p "$(ua_dir)"; ua_running() { :; }; ua_load; ua_pending="1.1.0 1.0.0"; ua_settle; echo "$ua_last_result"'
settled() { check "n71 settle: $1" "$2" "$(tail -n 1 "$work/n71-settle/out")"; }
scenario n71-settle "$settle"
settled "ready" ok
FAIL="healthcheck" scenario n71-settle "$settle"
settled "api not ready" failed
API_PORT=":0" scenario n71-settle "$settle"
settled "api not published" failed
SCHED_AFTER="exited 0" scenario n71-settle "$settle"
settled "scheduler not running" failed

# ---- B02: the helpers around the program in place of cloudflared ----
# The program itself runs under the real supervisor in internal/tunnel.
(
	# shellcheck source=hub.d/common.sh
	. "$ROOT/scripts/hub.d/common.sh"
	eval "$(sed -n '/^tunnel_trial() {/,/^}/p;/^trial_line() {/,/^}/p;/^trial_said() {/,/^}/p' "$ROOT/scripts/acceptance.sh")"
	# shellcheck disable=SC2034 # read by tunnel_trial
	HUB_ROOT="$ROOT" t="$work/trial"
	mkdir -p "$t"
	tunnel_trial "$t/dir" >"$t/override.yaml"
	echo '{ "tunnel_token": "eyJsecret" }' >"$t/state.json"
	printf eyJsecret >"$t/token"
	said="$(/bin/sh "$t/dir/cloudflared" tunnel run --token-file "$t/token" 2>&1 & p=$!; sleep 1; kill "$p" 2>/dev/null)"
	rm "$t/dir/real"
	said="$(/bin/sh "$t/dir/cloudflared" tunnel run --token-file "$t/token" >"$t/out" 2>&1 & p=$!; sleep 1; kill "$p"; wait "$p" 2>/dev/null; cat "$t/out")"
	check "trial: the line the suite waits for is the one printed" "$(trial_line "$t/dir" holding "$t/state.json")" "$said"
	check "trial: no token in it" 0 "$(printf '%s' "$said" | grep -c eyJsecret)"
	check "trial: no state, no line to wait for" "" "$(trial_line "$t/dir" holding "$t/none.json")"
	docker() { cat "$t/out"; }
	sleep() { :; }
	check "trial: the line in the log is found" 0 "$(trial_said c "$said"; echo $?)"
	check "trial: another token is not" 1 "$(trial_said c "${said}0"; echo $?)"
	check "trial: an empty line never passes" 1 "$(trial_said c ""; echo $?)"
	unset -f docker sleep
	if command docker compose version >/dev/null 2>&1; then
		HUB_ENV_DIR="$t" HUB_RELEASE_DIR="$ROOT" HUB_IMAGE=x HUB_UID=1 HUB_GID=1 HUB_BASE_URL=http://x HUB_BIND=127.0.0.1 HUB_PORT=1 \
			HUB_BACKUP_RECIPIENT=x COMPOSE_PROFILES=remote command docker compose -p x -f "$ROOT/compose/compose.yaml" -f "$t/override.yaml" config cloudflared >"$t/merged" 2>&1
		check "trial: the override fits the compose file" "0 1 1" "$? $(grep -c 'HUB_CLOUDFLARED_BIN: /trial/cloudflared' "$t/merged") $(grep -c 'target: /trial$' "$t/merged")"
	fi
	exit "$failed"
) || failed=1

# ---- B04 presses the button of the web, not a file in the container ----
u="$ROOT/scripts/acceptance-update.sh"
b4_button="$(sed -n '/^button() {/,/^}/p' "$u")"
check "b04: the button is the web form" \
	"agent; web install -version 1.2.0; agent; " \
	"$("$BASH" -c 'agent() { printf "agent; "; }; web() { printf "web %s; " "$*"; }; helper_wish() { printf "direct write; "; }
		eval "$1"; button 1.2.0' _ "$b4_button")"
check "b04: the direct write serves only the named test of the helper" "helper_wish update 1.0.0" \
	"$(grep -E '^[[:space:]]*helper_wish ' "$u")"
check "b04: the automatic mode is set through the web" 0 "$(grep -c 'host/update\.json' "$u")"
check "b04: the api after a rollback is asked from outside" 0 "$(grep -c "in_api 'echo yes'" "$u")"

# ---- N69: a manual update verifies the signature before it unpacks anything ----
cat >"$work/n69.sh" <<'STUBS'
dl="$FIXTURE/dl"
b="$dl/family-ai-hub-1.2.0.tar.gz"
mkdir -p "$dl"
echo bundle >"$b"
echo manifest >"$dl/family-ai-hub-1.2.0.manifest.json"
echo signature >"$dl/family-ai-hub-1.2.0.manifest.json.sig"
key() { mkdir -p "$REL_DIR/config"; printf '# keys\n%s\n' key >"$REL_DIR/config/release-keys.txt"; }
find_release() { echo "$b"; }
unpack_release() { log "unpack $1"; echo "$FIXTURE/root"; }
ua_hubd() { log "verify $*"; echo "${VOUT-1.2.0}"; return "${VRC:-0}"; }
STUBS
n69="$work/n69.sh"
said() { check "$1" yes "$(grep -q -- "$3" "$work/$2/out" && echo yes || echo "no: $(cat "$work/$2/out")")"; }
refused() { # name
	check "$1: refused" 1 "$status"
	hasnt "$1: nothing unpacked" '^unpack'
	hasnt "$1: nothing stopped" ' rm --stop'
	current_is "$1: current" 1.1.0
}
n="n69-signed"
scenario $n ". '$n69'; key; cmd_update 1.2.0"
check "$n: installed" "0 1.2.0" "$status $(cat "$E/current")"
before "$n: verified before unpacking" '^verify .*release verify' '^unpack'
has "$n: with the image of the installed release" '^verify .*familyhub:1.1.0 release verify .*--installed 1.1.0'
has "$n: the verified copy is unpacked" "^unpack $E/tmp/verify/family-ai-hub-1.2.0.tar.gz\$"
check "$n: the copy is removed" no "$(exists "$E/tmp/verify")"
for f in manifest.json manifest.json.sig; do
	n="n69-no-$f"
	scenario $n ". '$n69'; key; rm \"\$dl/family-ai-hub-1.2.0.$f\"; cmd_update 1.2.0"
	refused $n
	said "$n: names the file" $n "family-ai-hub-1.2.0.$f"
done
n="n69-signature"
VRC=4 scenario $n ". '$n69'; key; cmd_update 1.2.0"
refused $n
said "$n: why" $n 'Podpis vydání nesouhlasí'
n="n69-other-version"
VOUT=9.9.9 scenario $n ". '$n69'; key; cmd_update 1.2.0"
refused $n
n="n69-renamed"
scenario $n ". '$n69'; key; mv \"\$b\" \"\$dl/download.tar.gz\"; b=\"\$dl/download.tar.gz\"; cmd_update x"
refused $n
said "$n: says the name" $n 'family-ai-hub-VERZE.tar.gz'
n="n69-unsigned"
VRC=4 scenario $n ". '$n69'; key; rm \"\$dl\"/*.sig; cmd_update --unsigned 1.2.0"
check "$n: goes on" "0 1.2.0" "$status $(cat "$E/current")"
said "$n: warns" $n 'NEOVĚŘUJE'
n="n69-no-key"
scenario $n ". '$n69'; cmd_update 1.2.0"
check "$n: goes on" "0 1.2.0" "$status $(cat "$E/current")"
said "$n: says that the origin was not verified" $n 'původ balíčku nelze ověřit'
said "$n: gives the sum to compare" $n "$(echo bundle | { command -v sha256sum >/dev/null 2>&1 && sha256sum || shasum -a 256; } | cut -c1-64)"
hasnt "$n: nothing to verify with" '^verify'
n="n69-keys-unreadable"
if [ "$(id -u)" -ne 0 ]; then
	scenario $n ". '$n69'; key; chmod 000 \"\$REL_DIR/config/release-keys.txt\"; cmd_update 1.2.0"
	refused $n
fi

# ---- N73: the scheduled job finds a complete tool whenever the helper is cut off ----
# The job runs tool/hub. The stand-in of a release needs a second file of its own.
tool_release() { # DIR VERSION
	mkdir -p "$1/scripts"
	printf '#!/bin/bash\n. "$(cd "$(dirname "$0")" && pwd)/scripts/body.sh"\n' >"$1/hub"
	printf 'echo "%s $*"\n' "$2" >"$1/scripts/body.sh"
	echo "$2" >"$1/VERSION"
}
# tool_run DIR KILL_AT FROM: ua_install_tool, ended after that many changes.
tool_run() {
	echo 0 >"$1/ticks"
	"$BASH" -c ". '$ROOT/scripts/hub.d/common.sh'; . '$ROOT/scripts/hub.d/journal.sh'; . '$ROOT/scripts/hub.d/update.sh'
		tick() { local n=\$((\$(cat '$1/ticks') + 1)); echo \$n >'$1/ticks'; [ \$n != $2 ] || kill -9 \$\$; }
		for c in mv cp rm mkdir chmod dd; do eval \"\$c() { command \$c \\\"\\\$@\\\" || return; tick; }\"; done
		ENV_DIR='$1'; ua_install_tool '$3'" >/dev/null 2>&1
}
scheduled() { /bin/bash "$1/update-agent/tool/hub" run 2>&1; }
tool_release "$work/rel-old" 1.1.0
tool_release "$work/rel-new" 1.2.0
tool_release "$work/rel-next" 1.3.0
for layout in earlier current; do
	d="$work/tool-$layout"
	k=1
	while [ "$k" -le 60 ]; do
		rm -rf "$d"
		mkdir -p "$d/update-agent/tool"
		if [ "$layout" = earlier ]; then
			cp -R "$work/rel-old/." "$d/update-agent/tool/"
		else
			tool_run "$d" 0 "$work/rel-old" || check "n73: first install" 0 "$?"
		fi
		check "n73 $layout: before" "1.1.0 run" "$(scheduled "$d")"
		tool_run "$d" "$k" "$work/rel-new"
		st=$?
		out="$(scheduled "$d")"
		case "$out" in "1.1.0 run" | "1.2.0 run") ;; *) check "n73 $layout, cut after change $k: the job finds a complete tool" "1.1.0 or 1.2.0" "$out" ;; esac
		# The next one completes whatever was left.
		tool_run "$d" 0 "$work/rel-next"
		check "n73 $layout, cut after change $k: the next install" "1.3.0 run" "$(scheduled "$d")"
		[ "$st" != 0 ] || break
		k=$((k + 1))
	done
	check "n73 $layout: interruption points tried" yes "$([ "$k" -gt 3 ] && [ "$k" -le 60 ] && echo yes || echo "$k")"
done
# Replaced copies do not pile up; the one a running helper came from stays.
d="$work/tool-current"
find "$d/update-agent/tool" -mindepth 1 -maxdepth 1 -exec touch -t 202001010000 {} +
tool_run "$d" 0 "$work/rel-old"
check "n73: old copies are removed" "current hub 2" \
	"$(cd "$d/update-agent/tool" && n=0 && for f in *; do case "$f" in (r-*) n=$((n + 1)) ;; (*) printf '%s ' "$f" ;; esac; done && echo "$n")"
check "n73: and the job runs the newest" "1.1.0 run" "$(scheduled "$d")"
# With the real ./hub the starter leads to a working program.
tool_run "$d" 0 "$ROOT"
check "n73: the real tool runs through the starter" "0 1" "$(out="$(/bin/bash "$d/update-agent/tool/hub" help 2>&1)"; echo "$? $(printf '%s\n' "$out" | grep -c 'update-agent run')")"

# ---- N75: a finished backup is recorded in one step ----
# Every program the run uses counts a tick; from KILL_AT on, the run is killed.
b75="$work/n75"
mkdir -p "$b75/envsrc/settings/ha" "$b75/backups" "$b75/bin"
echo x >"$b75/envsrc/env"
for c in date sed tr mv rm dd mkdir rmdir cat hubd; do
	real="$(command -v "$c" || true)"
	if [ "$c" = hubd ]; then
		real="$b75/hubd.real"
		printf '#!/bin/sh\nwhile [ "$1" != --out ]; do shift; done; echo x >"$2"\necho {}\n' >"$real"
		chmod +x "$real"
	fi
	printf '#!/bin/sh\n"%s" "$@"; rc=$?\nif [ -n "${KILL_AT:-}" ]; then echo >>"%s/ticks"; [ "$(/usr/bin/wc -l <"%s/ticks")" -lt "$KILL_AT" ] || kill -9 "$(/bin/cat "%s/pid")" 2>/dev/null; fi\nexit $rc\n' "$real" "$b75" "$b75" "$b75" >"$b75/bin/$c"
	chmod +x "$b75/bin/$c"
done
sed -e "s#/envsrc#$b75/envsrc#g" -e "s#^DIR=/backups#DIR=$b75/backups#" "$ROOT/compose/backup.sh" >"$b75/backup.sh"
take() { # KILL_AT
	: >"$b75/ticks"
	PATH="$b75/bin:$PATH" KILL_AT="${1:-}" HUB_BACKUP_RECIPIENT=age1x \
		/bin/sh -c 'echo $$ >"$1/pid"; exec /bin/sh "$1/backup.sh" once hub' sh "$b75" 2>/dev/null
}
# state75: what doctor says, as "archive whole|incomplete".
state75() {
	run "$work/n75-home" /x ". '$ROOT/scripts/hub.d/doctor.sh'; ENV_DIR='$b75'; ENV_NAME=t
		ok() { echo \"\$*\"; }; warning() { echo \"\$*\"; }; bad() { echo \"BAD \$*\"; }; check_backup hub x" |
		awk '/BAD/ { bad = 1 } /NE.PLN/ { part = 1 } match($0, /hub-[0-9TZ]*-[0-9]*\.age/) { name = substr($0, RSTART, RLENGTH) } END { print (bad ? "damaged " : "") name, (part ? "incomplete" : "whole") }'
}
for change in "whole incomplete" "incomplete whole"; do
	k=1
	while [ "$k" -le 60 ]; do
		rm -rf "$b75/backups"/* "$b75/envsrc/settings/ha/ha_token"
		# A directory in place of the token is left out of the backup.
		[ "${change% *}" = whole ] || mkdir "$b75/envsrc/settings/ha/ha_token"
		old="$(take)"
		old="${old##*/} ${change% *}"
		check "n75 $change: before" "$old" "$(state75)"
		rm -rf "$b75/envsrc/settings/ha/ha_token"
		[ "${change#* }" = whole ] || mkdir "$b75/envsrc/settings/ha/ha_token"
		new="$(take "$k")"
		st=$?
		now="$(state75)"
		newest="$(cd "$b75/backups" && for f in hub-*.age; do echo "$f"; done | tail -n 1)"
		case "$now" in "$old" | "$newest ${change#* }") ;; *) check "n75 $change, killed at $k: the old state or the new one" "$old | $newest ${change#* }" "$now" ;; esac
		[ "$st" != 0 ] || break
		k=$((k + 1))
	done
	check "n75 $change: interruption points tried" yes "$([ "$k" -gt 3 ] && [ "$k" -le 60 ] && echo yes || echo "$k")"
done
# An older release, after a rollback, records only the last success: it is newer.
rm -rf "$b75/backups"/* "$b75/envsrc/settings/ha/ha_token"
mkdir "$b75/envsrc/settings/ha/ha_token"
take >/dev/null
rmdir "$b75/envsrc/settings/ha/ha_token"
echo x >"$b75/backups/hub-20990101T000000Z-000.age"
echo "$(($(date +%s) + 5)) hub-20990101T000000Z-000.age" >"$b75/backups/last-success-hub"
check "n75: the newer record of an older release counts" "hub-20990101T000000Z-000.age whole" "$(state75)"
# And it can still read ours.
rm -rf "$b75/backups"/*
made="$(take)"
read -r at named <"$b75/backups/last-success-hub"
check "n75: an older release finds the last success" "yes ${made##*/}" "$([ "$at" -gt 0 ] && echo yes) $named"

# ---- Arithmetic never sees what a container wrote ----
# bash runs a command hidden in an array subscript when it evaluates a number.
a="$work/arith"
mkdir -p "$a/backups" "$a/envsrc" "$a/bin"
# An array that exists, or set -u stops first; no space, so it stays one field.
evil='BASH_VERSINFO[$(touch${IFS}MARK)]'
# looked WHAT: ./hub status and ./hub doctor, run inside $a.
looked() {
	(cd "$a" && HOME="$a" HUB_HOME="$a" "$BASH" -c ". '$ROOT/scripts/hub.d/common.sh'
		for f in install ops doctor; do . '$ROOT/scripts/hub.d/'\$f.sh; done
		set -euo pipefail; ENV_NAME=t; ENV_DIR='$a'; DOCTOR_ERRORS=0; DOCTOR_WARNINGS=0
		dc() { printf '%s\n' \"\${EFFECTIVE:-}\"; }
		echo STATUS; backup_part scheduler hub x
		echo DOCTOR; check_backup hub x") 2>&1
}
planted() { # name
	check "$1: nothing runs" no "$(exists "$a/MARK")"
	check "$1: status says damaged" yes "$(printf '%s\n' "$out" | sed -n '/STATUS/,/DOCTOR/p' | grep -q 'poškozen' && echo yes || echo "no: $out")"
	check "$1: doctor says damaged" yes "$(printf '%s\n' "$out" | sed -n '/DOCTOR/,$p' | grep -q 'CHYBA.*poškozen' && echo yes || echo "no: $out")"
	rm -f "$a/MARK" "$a/backups"/*
}
echo "$evil hub.age" >"$a/backups/last-success-hub"
out="$(looked)"
planted "arith: last success"
echo "$evil hub.age hub.age" >"$a/backups/last-backup-hub"
out="$(looked)"
planted "arith: backup record"
echo "$evil hub.age hub.age" >"$a/backups/last-backup-hub"
echo "1700000000 hub.age" >"$a/backups/last-success-hub"
out="$(looked)"
planted "arith: record beside a good last success"
echo "1700000000 hub.age hub.age" >"$a/backups/last-backup-hub"
echo "$evil hub.age" >"$a/backups/last-success-hub"
out="$(looked)"
planted "arith: last success beside a good record"
echo "9999999999999 hub.age" >"$a/backups/last-success-hub"
out="$(looked)"
planted "arith: a number too long"
echo "0000000009 hub.age" >"$a/backups/last-success-hub"
echo x >"$a/backups/hub.age"
out="$(looked)"
check "arith: leading zeros are not octal" "no 2" "$(printf '%s' "$out" | grep -q 'value too great' && echo yes || echo no) $(printf '%s\n' "$out" | grep -cE '(před|záloha je) [0-9]+ h')"
rm -f "$a/backups"/*
# What the running scheduler answers.
out="$(EFFECTIVE="1+$evil 2" looked)"
check "arith: scheduler's answer: nothing runs" no "$(exists "$a/MARK")"
rm -f "$a/MARK"
out="$(EFFECTIVE="08 09" looked)"
check "arith: scheduler's answer with zeros" yes "$(printf '%s' "$out" | grep -q 'uchovává se posledních 9 ' && echo yes || echo "no: $out")"
# The scheduler reads its own records and archive names.
printf '#!/bin/sh\nwhile [ "$1" != --out ]; do shift; done; echo x >"$2"; echo {}\n' >"$a/bin/hubd"
printf '#!/bin/sh\nkill "$PPID"\n' >"$a/bin/sleep"
printf '#!/bin/sh\ncase "$*" in *%%Y*) echo 20260101T000000Z ;; *) echo 1767225600 ;; esac\n' >"$a/bin/date"
chmod +x "$a/bin/hubd" "$a/bin/sleep" "$a/bin/date"
sed -e "s#/envsrc#$a/envsrc#g" -e "s#^DIR=/backups#DIR=$a/backups#" "$ROOT/compose/backup.sh" >"$a/backup.sh"
scheduler_run() { (cd "$a" && PATH="$a/bin:$PATH" HUB_BACKUP_RECIPIENT=age1x /bin/sh "$a/backup.sh" "$@" >/dev/null 2>&1) || true; }
for f in last-success-hub last-backup-hub; do
	echo "$evil hub.age hub.age" >"$a/backups/$f"
	scheduler_run loop
	check "arith: scheduler, $f: nothing runs" no "$(exists "$a/MARK")"
	check "arith: scheduler, $f: a new backup replaces it" "1767225600" "$(cut -d' ' -f1 "$a/backups/last-backup-hub")"
	rm -f "$a/MARK" "$a/backups"/*
done
: >"$a/backups/hub-20260101T000000Z-$evil.age"
scheduler_run once
check "arith: archive name: nothing runs" no "$(exists "$a/MARK")"
rm -rf "$a/MARK" "$a/backups"/*

# ---- the panel gate ----
check "panel: the compose file names the gate" yes "$(run "$h" /x ". '$ROOT/scripts/hub.d/panel.sh'; panel_release '$ROOT' && echo yes || echo no")"
# Addresses of this computer: the home one is shown; with a public one only it
# is published; networks of containers and tunnels are not the home one.
plan() { # default-interface "interface address" lines
	run "$h" /x ". '$ROOT/scripts/hub.d/panel.sh'; panel_addresses() { printf '%s\n' '$2'; }; panel_default_interface() { echo '$1'; }
		panel_plan && echo \"\$PANEL_ADDRESS \$PANEL_BIND\" || echo none"
}
check "panel: home address, published on all" "192.168.1.20 0.0.0.0" "$(plan en0 $'lo0 127.0.0.1\nbridge100 192.168.64.1\nen5 10.0.0.9\nutun3 100.90.0.1\nen0 192.168.1.20')"
check "panel: without a default route the first home one" "10.0.0.9 0.0.0.0" "$(plan '' $'en5 10.0.0.9\nen0 192.168.1.20')"
check "panel: beside a public address only the home one" "172.20.0.5 172.20.0.5" "$(plan eth0 $'eth0 203.0.113.5\neth1 172.20.0.5')"
check "panel: a public address on a tunnel counts too" "192.168.1.20 192.168.1.20" "$(plan en0 $'utun4 203.0.113.5\nen0 192.168.1.20')"
check "panel: a public address alone" none "$(plan en0 'en0 203.0.113.5')"
check "panel: container networks alone" none "$(plan eth0 $'lo 127.0.0.1\ndocker0 172.17.0.1\nbr-1a2b 172.18.0.1\neth0 169.254.1.2')"
check "panel: 172.32 is public" "192.168.1.20 192.168.1.20" "$(plan en0 $'en1 172.32.0.1\nen0 192.168.1.20')"
listed() { # uname program output
	run "$h" /x "uname() { echo $1; }; $2() { printf '%b' '$3'; }; . '$ROOT/scripts/hub.d/panel.sh'; panel_addresses" | tr '\n' ';'
}
check "panel: addresses on macOS" "lo0 127.0.0.1;en0 192.168.1.20;" "$(listed Darwin ifconfig 'lo0: flags=8049<UP> mtu 16384\n\tinet 127.0.0.1 netmask 0xff000000\n\tinet6 ::1 prefixlen 128\nen0: flags=8863<UP>\n\tether aa:bb\n\tinet 192.168.1.20 netmask 0xffffff00\n')"
check "panel: addresses on Linux" "lo 127.0.0.1;eth0 192.168.1.20;" "$(listed Linux ip '1: lo    inet 127.0.0.1/8 scope host lo\n2: eth0    inet 192.168.1.20/24 brd 192.168.1.255 scope global eth0\n')"

# GATE stands for the container; UPFAIL is what Docker says when it cannot start.
panel_stubs="$mcp_stubs"'
	to_new 1.1.0; echo "  panel-gate:" >>"$REL_DIR/compose/compose.yaml"
	GATE="$ENV_DIR/gate"; PORT_TAKEN="$ENV_DIR/port-taken"
	panel_addresses() { printf "%s\n" "${ADDRS:-en0 192.168.1.20}"; }; panel_default_interface() { echo en0; }
	port_busy() { [ -e "$PORT_TAKEN" ]; }
	dc() { log "dc $*"; case "$*" in
		"up -d"*panel-gate) if [ -n "${UPFAIL:-}" ]; then echo "$UPFAIL"; return 1; fi; : >"$GATE" ;;
		"port panel-gate 8474") echo 0.0.0.0:8474 ;;
		"ps -q --status running"*) echo cid ;; esac; }
	docker() { case "$*" in *service=panel-gate*) [ ! -e "$GATE" ] || echo g1 ;; volume*) fake_volume "$@" ;; esac; }
	remove_services() { log "remove $*"; case " $* " in *" panel-gate "*) rm -f "$GATE" ;; esac; }
	ua_hubd() { case "$*" in
		*"apps part panel on") log part-panel; cat >/dev/null; echo "{\"panel\":true}" ;;
		*"apps part panel off") log part-panel; cat >/dev/null; echo "{\"panel\":false}" ;;
		*"apps part panel") log part-panel; if grep -Eq "\"panel\"[[:space:]]*:[[:space:]]*true"; then echo on; else echo off; fi ;;
		*"apps part") cat >/dev/null; echo off ;;
		*) cat >/dev/null; return 1 ;; esac; }
	ua_cli() { shift; log "cli $1 ${2:-}"; case "$1" in panel) (cmd_panel "$2") ;; esac; }
	runs() { if [ -e "$GATE" ]; then echo gate-runs >>"$LOG"; else echo gate-down >>"$LOG"; fi; }'
panel_problem_is() { check "$1" "$2" "$(cat "$E/panel-problem" 2>/dev/null)"; }
taken="Port 8474 už na tomto počítači používá jiný program."

n=panel-on
scenario $n "$panel_stubs; cmd_panel on; runs"
check "$n: succeeds" 0 "$status"
has "$n: runs" '^gate-runs'
check "$n: recorded" '{"panel":true}' "$(record)"
check "$n: published on all" "HUB_PANEL_BIND='0.0.0.0'" "$(grep HUB_PANEL_BIND "$E/env")"
check "$n: not a profile" "HUB_PROFILES=''" "$(grep HUB_PROFILES "$E/env")"
has "$n: the gate alone is started" 'dc up -d .*--no-deps panel-gate$'
scenario_again $n "$panel_stubs; cmd_panel off; runs"
check "$n: off is recorded" '{"panel":false}' "$(record)"
has "$n: removed" '^gate-down'

n=panel-port-taken
scenario $n "$panel_stubs; : >\"\$PORT_TAKEN\"; cmd_panel on"
check "$n: fails" 1 "$status"
hasnt "$n: nothing started" 'dc up'
panel_problem_is "$n: says why" "$taken"
n=panel-up-fails
scenario $n "$panel_stubs; UPFAIL='Bind for 0.0.0.0:8474 failed: port is already allocated'; cmd_panel on"
check "$n: fails" 1 "$status"
has "$n: nothing left behind" '^remove panel-gate'
panel_problem_is "$n: says why" "$taken"
# Never fails what it is part of, such as ./hub start.
n=panel-apply-fails
scenario $n "$panel_stubs; UPFAIL=broken; ensure_settings_dir; put '{\"panel\":true}'; panel_apply; echo went-on >>\"\$LOG\""
check "$n: goes on" 0 "$status"
has "$n: goes on to the end" '^went-on'
panel_problem_is "$n: says why" "Brána panelu se nespustila (./hub logs panel-gate)."

# The helper carries out what the web recorded.
n=panel-helper
scenario $n "$panel_stubs; put '{\"panel\":true}'; wish panel ''; cmd_update_agent run; runs"
has "$n: runs" '^gate-runs'
status_has "$n: says so" '"result":"ok","message":"Brána panelu je zapnutá."'
status_has "$n: reports the address" '"panel":{"address":"192.168.1.20","port":8474,"running":true,"problem":""}'
scenario_again $n "$panel_stubs; put '{\"panel\":false}'; cmd_update_agent run; runs"
has "$n: off without a wish" '^gate-down'
n=panel-helper-fails
scenario $n "$panel_stubs; : >\"\$PORT_TAKEN\"; put '{\"panel\":true}'; wish panel ''; cmd_update_agent run"
status_has "$n: says so" "Změna brány panelu se nezdařila. $taken"
status_has "$n: reports why" "\"running\":false,\"problem\":\"$taken\""
scenario_again $n "$panel_stubs; rm -f \"\$PORT_TAKEN\"; cmd_update_agent run; runs"
has "$n: starts once the port is free" '^gate-runs'
panel_problem_is "$n: the problem is gone" ""
n=panel-moves
scenario $n "$panel_stubs; put '{\"panel\":true}'; cmd_update_agent run; ADDRS=\$'en0 192.168.1.20\nen1 203.0.113.5'; cmd_update_agent run; runs"
check "$n: a public address narrows the port" "HUB_PANEL_BIND='192.168.1.20'" "$(grep HUB_PANEL_BIND "$E/env")"
check "$n: started twice" 2 "$(grep -c 'dc up -d .*panel-gate$' "$log")"
scenario_again $n "$panel_stubs; ADDRS='en1 203.0.113.5'; cmd_update_agent run; runs"
has "$n: no home address, no gate" '^gate-down'
n=panel-never
scenario $n "$panel_stubs; put '{\"mcp\":false}'; cmd_update_agent run; runs"
hasnt "$n: nothing is asked of the release" '^part-panel'
hasnt "$n: no command of its own" '^cli panel'
has "$n: nothing runs" '^gate-down'
# A release without the gate: nothing is opened and nothing fails.
n=panel-old
scenario $n "$mcp_stubs; to_new 1.1.0; put '{\"panel\":true}'; panel_apply; wish check ''; cmd_update_agent run; cmd_panel off; (cmd_panel on) || echo refused >>\"\$LOG\""
check "$n: succeeds" 0 "$status"
has "$n: on is refused" '^refused'
hasnt "$n: nothing started" 'up -d.*panel-gate'
check "$n: not in the status" no "$(grep -q '"panel":' "$E/settings/host/status.json" && echo yes || echo no)"

# What status and the page say: running, not running or not known.
n=panel-status
scenario $n "$panel_stubs; put '{\"panel\":true}'; panel_status; echo ---; : >\"\$GATE\"; panel_status; ADDRS='en1 203.0.113.5'; panel_status
	put '{\"panel\":false}'; panel_status; rm \"\$GATE\"; panel_status
	docker() { case \"\$*\" in *service=panel-gate*) return 1 ;; volume*) fake_volume \"\$@\" ;; esac; }
	panel_status; put '{\"panel\":true}'; panel_status; echo \"json=[\$(panel_json)]\""
for want in 'zapnutý, ale brána NEBĚŽÍ.' 'zapnutý, https://192.168.1.20:8474' 'zapnutý, brána běží. Na tomto počítači' \
	'zakázaný, ale brána ještě existuje' 'domácí sítě: vypnutý' 'zakázaný; jestli brána ještě běží, NELZE ZJISTIT' \
	'zapnutý, jestli brána běží, NELZE ZJISTIT' 'json=[]'; do
	check "$n: $want" yes "$(grep -qF -- "$want" "$work/$n/out" && echo yes || echo "no: $(cat "$work/$n/out")")"
done

n=panel-writers
scenario $n "$panel_stubs; : >\"\$GATE\"; stop_writers; runs"
has "$n: stops with the writers" '^gate-down'

# A restore does not switch the gate on.
# same installation | compromised | chosen here | what comes out of "on" in the backup
for c in 'kept-off|1|0|{"panel":false}|false' 'never-chosen|1|0||false' 'on|1|0|{"panel":true}|true' 'new-installation|0|0|{"panel":true}|false' 'compromised|1|1|{"panel":true}|false'; do
	IFS='|' read -r n same bad here want <<<"$c"
	n="panel-restore-$n"
	scenario "$n" "$panel_stubs; ensure_settings_dir; v='$here'; [ -z \"\$v\" ] || put \"\$v\"
		new=\"\$ENV_DIR/journal/new\"; mkdir -p \"\$new/settings/shared\"; echo '{\"panel\":true}' >\"\$new/settings/shared/parts.json\"
		COMPROMISED=$bad; SAME_INSTALLATION=$same; panel_keep_off \"\$new\"; tr -d ' \n' <\"\$new/settings/shared/parts.json\" >\"\$ENV_DIR/got\""
	check "$n" "{\"panel\":$want}" "$(cat "$E/got" 2>/dev/null)"
done

[ "$failed" = 0 ] && echo "hub-test: OK"
exit "$failed"
