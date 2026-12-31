# shellcheck shell=bash
# What is set up in the browser: $ENV_DIR/settings, the single source of the Home
# Assistant connection, the entity list and remote access. The web writes it,
# ./hub writes the same files, the services follow them without a restart.
# A service mounts only its part, so the internet facing one can read no token:
#   shared/  tunnel.json entities.json   public, cloudflared, ha-adapter
#   tunnel/  tunnel_token                cloudflared
#   ha/      ha.json ha_token            ha-adapter (ha-sim: only the token)
# Sourced by common.sh. Releases up to 1.0.0 kept these values in env, secrets/
# and config/; migrate_settings and unmigrate_settings move them between the two,
# and exactly one of the two holds them at any time.

HA_JSON=ha/ha.json
HA_TOKEN=ha/ha_token
ENTITIES_JSON=shared/entities.json
TUNNEL_JSON=shared/tunnel.json
TUNNEL_TOKEN_FILE=tunnel/tunnel_token
SETTINGS_FILES="$HA_JSON $HA_TOKEN $ENTITIES_JSON $TUNNEL_JSON $TUNNEL_TOKEN_FILE"
# What the record of an operation keeps: the values and the owner's choices, not
# the requests and reports that pass between the web and the helper.
# shellcheck disable=SC2034 # journal.sh
SETTINGS_STATE="$SETTINGS_FILES shared/parts.json host/update.json host/parts.json"

# The api container can write settings/, so nothing in it is trusted: a link or a
# pipe there must not make ./hub (which may run as root) read or write anything
# else. No command of the host opens a file in it; this script does, inside a
# throwaway container that has nothing but settings/ mounted. api cannot replace
# the subdirectories themselves: it has each of them as a mount of its own.
# shellcheck disable=SC2016 # expanded by the shell it is given to
SX_SCRIPT='
set -eu
umask 077
S="${SX_ROOT:-/s}"
die() { echo "nastavení: $1" >&2; exit 4; }
# A file may be swapped for a pipe between the look and the reading: not for ever.
limit() { if command -v timeout >/dev/null; then timeout "${SX_TIMEOUT:-20}" "$@"; else "$@"; fi; }
plain() { [ ! -L "$1" ] && [ -n "$(find "$1" -prune -type f -links 1)" ] && [ -r "$1" ] && [ "$(limit head -c 1048577 "$1" | wc -c)" -le 1048576 ]; }
# Whatever lies at the name goes, a directory with its content too: nothing api
# can put there may stop ./hub. Only ever a name inside settings/. A directory is
# first renamed away: that works however deep it is, removing it may not.
drop() {
	if [ -d "$1" ] && [ ! -L "$1" ]; then
		junk="$(mktemp -u "${1%/*}/.trash.XXXXXX")"
		mv "$1" "$junk"
		chmod -R u+rwx "$junk" 2>/dev/null || true
		rm -rf "$junk" 2>/dev/null || true
	else
		rm -f "$1"
	fi
}
cmd="$1" name="${2:-}"
if [ "$cmd" = check ]; then
	find "$S" -name ".trash.*" -prune -o \( ! -type f ! -type d -o -type f ! -links 1 -o -perm -040 -o -perm -004 \) -print
	exit 0
fi
# usable NAME...: those that lie there but cannot be taken, all in one container.
if [ "$cmd" = usable ]; then
	shift
	for name; do
		f="$S/$name"
		{ [ ! -e "$f" ] && [ ! -L "$f" ]; } || plain "$f" || printf "%s\n" "$name"
	done
	exit 0
fi
case "$name" in shared/* | tunnel/* | ha/* | host/*) ;; *) die "neznámé jméno $name" ;; esac
case "${name#*/}" in "" | */* | .*) die "neznámé jméno $name" ;; esac
d="$S/${name%/*}" f="$S/$name"
[ ! -L "$d" ] && [ -d "$d" ] || die "${name%/*} není složka"
chmod u+rwx "$d" 2>/dev/null || true
case "$cmd" in
get)
	[ -e "$f" ] || [ -L "$f" ] || exit 3
	plain "$f" || die "$name není obyčejný soubor (odkaz, roura nebo přes 1 MiB)"
	limit head -c 1048576 "$f" || die "$name nelze přečíst"
	;;
put)
	t="$(mktemp "$d/.tmp.XXXXXX")"
	trap "rm -f \"$t\"" EXIT
	head -c 1048577 >"$t"
	plain "$t" || die "$name je příliš velký"
	[ -f "$f" ] && [ ! -L "$f" ] || drop "$f"
	! command -v fsync >/dev/null || fsync "$t"
	mv -f "$t" "$f"
	;;
rm) drop "$f" ;;
*) die "neznámý příkaz" ;;
esac
'

# File sharing on macOS does not let a container even look at a directory closed
# to its owner, let alone remove it: there the host opens such directories first.
# The api may swap one for a link at any moment, so chmod changes the name itself
# (-h) from inside its parent (-execdir), never what a link points to. On Linux
# the container does all of it.
unlock_settings() {
	[ "$(uname -s)" = Darwin ] && [ -d "$ENV_DIR/settings" ] || return 0
	find "$ENV_DIR/settings" -type d ! -perm -u=rwx -execdir chmod -h u+rwx {} \; 2>/dev/null || true
}

# sx get|put|rm NAME, sx check, sx usable NAME...: SX_SCRIPT as the user of the services.
sx() {
	unlock_settings
	docker image inspect "$HUB_IMAGE" >/dev/null 2>&1 || (ensure_image "${REL_DIR##*/}") >&2 || return 1
	docker run --rm -i --pull never --network none --read-only --cap-drop ALL \
		--user "$(env_get HUB_UID):$(env_get HUB_GID)" -v "$ENV_DIR/settings:/s" \
		--entrypoint /bin/sh "$HUB_IMAGE" -c "$SX_SCRIPT" sx "$@"
}

# setting_there NAME: without opening it. A directory that cannot be entered
# hides what it holds: that is not "nothing there", the container has to look.
setting_there() {
	local d="$ENV_DIR/settings/${1%/*}"
	[ ! -d "$d" ] || [ -x "$d" ] || return 0
	[ -e "$ENV_DIR/settings/$1" ] || [ -L "$ENV_DIR/settings/$1" ]
}

# setting_get NAME prints it; nothing when there is none. It fails with 4 when
# what lies there is not a readable plain file.
setting_get() {
	local rc=0
	setting_there "$1" || return 0
	sx get "$1" </dev/null || rc=$?
	[ "$rc" != 3 ] || return 0
	return "$rc"
}

# setting_value NAME, setting_json NAME KEY: a planted object counts as no
# value, so that it stops no command.
setting_value() { setting_get "$1" || [ $? -eq 4 ]; }
setting_json() { setting_value "$1" | json_parse "$2"; }
setting_rm() { ! setting_there "$1" || sx rm "$1" </dev/null; }

# new_layout [RELEASE_DIR]: does that release read settings/?
new_layout() { grep -q HUB_SETTINGS_DIR "${1:-$REL_DIR}/compose/compose.yaml" 2>/dev/null; }

# heal_settings gives the owner back the directories a service has closed.
heal_settings() { [ ! -d "$ENV_DIR/settings" ] || ensure_settings_dir || true; }

ensure_settings_dir() {
	local d
	for d in "" /shared /tunnel /ha /host; do
		d="$ENV_DIR/settings$d"
		if [ -L "$d" ]; then
			warn "$d je odkaz, ne složka; nic se do ní nezapíše"
			return 1
		fi
		(umask 077 && mkdir -p "$d") && chmod 700 "$d" || return 1
		[ "$(id -u)" -ne 0 ] || chown -h 10001:10001 "$d" || return 1
	done
}

# settings/ and the release feed are written by others. The host uses a value of
# theirs in a command, or prints it, only when it has exactly its shape; anything
# else counts as no value, and ./hub doctor says which file it is in.
PUBLIC_URL_RE='https://[A-Za-z0-9][A-Za-z0-9.-]*\.[A-Za-z]{2,}'
HA_URL_RE='https?://(\[[0-9A-Fa-f:.]+\]|[A-Za-z0-9][A-Za-z0-9_.-]*)(:[0-9]{1,5})?(/[A-Za-z0-9._~%+=,:@&/-]*)?'
# Printable ASCII, no leading dash.
HA_TOKEN_RE='[!-,.-~][!-~]*'
TUNNEL_TOKEN_RE='[A-Za-z0-9+/=_][A-Za-z0-9+/=_-]*'
# shellcheck disable=SC2034 # update.sh
FEED_URL_RE='https://[A-Za-z0-9][A-Za-z0-9.-]*(:[0-9]{1,5})?(/[A-Za-z0-9._~%+-]*)*'
# shellcheck disable=SC2034 # update.sh, doctor.sh
TIME_RE='[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z'

matches_value() { # pattern value
	case "$2" in *[[:cntrl:][:space:]]*) return 1 ;; esac
	[ "${#2}" -le 4096 ] && printf '%s\n' "$2" | LC_ALL=C grep -Eqx -e "$1"
}
checked() { ! matches_value "$1" "$2" || printf '%s' "$2"; }

# json_get FILE KEY: a string value, nothing when the file or the key is missing.
json_get() {
	[ -f "$1" ] || return 0
	json_parse "$2" <"$1"
}
json_parse() {
	LC_ALL=C tr -d '\r\n' | LC_ALL=C sed -En 's/.*"'"$1"'"[[:space:]]*:[[:space:]]*"(([^"\\]|\\.)*)".*/\1/p' |
		LC_ALL=C sed -e 's/\\u0026/\&/g' -e 's/\\\(["\\/]\)/\1/g'
}

json_string() { printf '"%s"' "$(printf '%s' "$1" | LC_ALL=C sed -e 's/\\/\\\\/g' -e 's/"/\\"/g')"; }

# put_setting NAME FROM / write_setting NAME VALUE: the reader sees the old file
# or the new one, never half; the value stays inside the shells, never in argv.
put_setting() { ensure_settings_dir && sx put "$1" <"$2"; }
write_setting() { ensure_settings_dir && printf '%s' "$2" | sx put "$1"; }
# write_company true|false: what the page "Části Hubu" shows for the company realm.
write_company() { ! new_layout || write_setting host/parts.json "{\"company\":$1}"; }

# ha.json holds the address and the token together, so that a token never meets
# an address it was not saved for: it is a secret. ha/ha_token stays beside it
# for the simulator, and counts only while ha.json has none.
write_ha() { write_setting "$HA_JSON" "{\"url\":$(json_string "$1")${2:+,\"token\":$(json_string "$2")}}"; }
ha_token_value() {
	local t
	t="$(setting_json "$HA_JSON" token)" || return 1
	[ -n "$t" ] || t="$(setting_value "$HA_TOKEN")" || return 1
	checked "$HA_TOKEN_RE" "$t"
}

tunnel_token_value() {
	local t
	t="$(setting_value "$TUNNEL_TOKEN_FILE")" || return 1
	checked "$TUNNEL_TOKEN_RE" "$t"
}

write_tunnel() { # public url, true|false
	write_setting "$TUNNEL_JSON" "{\"public_url\":$(json_string "$1"),\"enabled\":$2}"
}

# The following answer for the installed release, old or new.
ha_url() {
	local v
	if new_layout; then v="$(setting_json "$HA_JSON" url)" || return 1; else v="$(env_get HUB_HA_URL)" || return 1; fi
	checked "$HA_URL_RE" "$v"
}

public_url() {
	local v
	if new_layout; then v="$(setting_json "$TUNNEL_JSON" public_url)" || return 1; else v="$(env_get HUB_PUBLIC_URL)" || return 1; fi
	checked "$PUBLIC_URL_RE" "$v"
}

# tunnel_mode prints on, off, or unknown for a file the services refuse (they
# then go on with what they had, which may be "on"). The patterns accept exactly
# what internal/settings accepts: testdata/tunnel.cases holds both to it.
tunnel_mode() {
	if new_layout; then
		tunnel_file_mode
	elif profile_on tunnel; then
		echo on
	else
		echo off
	fi
}

# The same for the file in settings/, whatever release is in use.
tunnel_file_mode() {
	local raw rc=0
	setting_there "$TUNNEL_JSON" || { echo off; return 0; }
	# NUL would be dropped by the shell, so it becomes a byte no pattern allows.
	raw="$(sx get "$TUNNEL_JSON" </dev/null 2>/dev/null | LC_ALL=C tr '\r\n\t\000' '   \001')" || rc=$?
	case "$rc" in
	0) ;;
	3) echo off; return 0 ;;
	*) echo unknown; return 0 ;;
	esac
	local start='^ *[{] *"public_url" *: *"' next='" *, *"enabled" *: *' end=' *[}] *$'
	if printf '%s\n' "$raw" | LC_ALL=C grep -Eq -e "$start$PUBLIC_URL_RE${next}true$end"; then
		echo on
	elif printf '%s\n' "$raw" | LC_ALL=C grep -Eq -e "$start($PUBLIC_URL_RE)?${next}false$end"; then
		echo off
	else
		echo unknown
	fi
}

# Unknown counts as on: nothing may claim that remote access is off.
tunnel_on() { [ "$(tunnel_mode)" != off ]; }

entities_content() {
	if new_layout; then setting_value "$ENTITIES_JSON"; else cat "$ENV_DIR/config/entities.json" 2>/dev/null; fi
}

# drop_legacy_env removes the old keys and profiles in one rename.
drop_legacy_env() {
	local tmp="$ENV_DIR/env.tmp" profiles="" p rc=0
	grep -qE "^HUB_(HA_URL|PUBLIC_URL|ADAPTER_URL)=|^HUB_PROFILES='[^']*(ha|tunnel)" "$ENV_DIR/env" || return 0
	for p in $(env_get HUB_PROFILES | tr ',' ' '); do
		case "$p" in ha | tunnel) ;; *) profiles="${profiles:+$profiles,}$p" ;; esac
	done
	(
		umask 077
		grep -vE '^HUB_(HA_URL|PUBLIC_URL|ADAPTER_URL|PROFILES)=' "$ENV_DIR/env" >"$tmp" || rc=$?
		[ "$rc" -le 1 ] && printf "HUB_PROFILES='%s'\n" "$profiles" >>"$tmp" && flush_file "$tmp"
	) && mv "$tmp" "$ENV_DIR/env" && chown_runtime "$ENV_DIR/env" || return 1
	export HUB_HA_URL="" HUB_PUBLIC_URL="" HUB_ADAPTER_URL="" COMPOSE_PROFILES
	COMPOSE_PROFILES="$(with_remote "$profiles")"
}

# migrate_settings moves the old values into settings/. An old value that is still
# there is the newer one (only an old release writes it), so it wins. Safe to
# repeat after a kill at any point: every new file is complete before the old
# value goes, and env loses its keys in one step.
migrate_settings() {
	local url on=false
	ensure_settings_dir || return 1
	if [ -f "$ENV_DIR/config/entities.json" ]; then
		put_setting "$ENTITIES_JSON" "$ENV_DIR/config/entities.json" || return 1
	fi
	[ ! -s "$ENV_DIR/secrets/ha_token" ] || put_setting "$HA_TOKEN" "$ENV_DIR/secrets/ha_token" || return 1
	[ ! -s "$ENV_DIR/secrets/tunnel_token" ] || put_setting "$TUNNEL_TOKEN_FILE" "$ENV_DIR/secrets/tunnel_token" || return 1
	url="$(env_get HUB_HA_URL)" || return 1
	if [ -n "$url" ] && { profile_on ha || profile_on demo; }; then
		write_ha "$url" "$(ha_token_value)" || return 1
	fi
	url="$(env_get HUB_PUBLIC_URL)" || return 1
	if [ -n "$url" ]; then
		! profile_on tunnel || on=true
		write_tunnel "$url" "$on" || return 1
	fi
	drop_legacy_env || return 1
	if profile_on work && ! setting_there host/parts.json; then
		write_company true || return 1
	fi
	[ ! -s "$ENV_DIR/secrets/ha_token" ] || write_secret ha_token "" || return 1
	[ ! -s "$ENV_DIR/secrets/tunnel_token" ] || write_secret tunnel_token "" || return 1
	rm -f "$ENV_DIR/config/entities.json"
}

# unmigrate_settings puts the values back where a release up to 1.0.0 reads them
# (REL_DIR is that release). Only ever inside a journaled rollback, which restores
# both places if it does not finish.
unmigrate_settings() {
	local url value demo kind=prod n tmp="$ENV_DIR/config/entities.json.tmp"
	demo="$(env_get HUB_DEMO)" || return 1
	[ "$demo" != true ] || kind=demo
	mkdir -p "$ENV_DIR/config" && rm -f "$tmp" || return 1
	if setting_there "$ENTITIES_JSON"; then
		setting_value "$ENTITIES_JSON" >"$tmp" || return 1
		[ -s "$tmp" ] || rm -f "$tmp"
	fi
	if [ ! -f "$tmp" ] && [ ! -f "$ENV_DIR/config/entities.json" ]; then
		cp "$REL_DIR/config/$kind/entities.json" "$tmp" || return 1
	fi
	if [ -f "$tmp" ]; then
		chmod 644 "$tmp" && mv "$tmp" "$ENV_DIR/config/entities.json" &&
			chown_runtime "$ENV_DIR/config/entities.json" || return 1
	fi
	value="$(ha_token_value)" || return 1
	[ -z "$value" ] || write_secret ha_token "$value" || return 1
	value="$(tunnel_token_value)" || return 1
	[ -z "$value" ] || write_secret tunnel_token "$value" || return 1
	url="$(setting_json "$HA_JSON" url)" || return 1
	if matches_value "$HA_URL_RE" "$url"; then
		env_set HUB_HA_URL "$url" && env_set HUB_ADAPTER_URL http://ha-adapter:8090 || return 1
		[ "$demo" = true ] || set_profile ha on
	elif [ -n "$url" ]; then
		warn "uložená adresa Home Assistantu není platná, nepřevádí se"
	fi
	url="$(setting_json "$TUNNEL_JSON" public_url)" || return 1
	if matches_value "$PUBLIC_URL_RE" "$url"; then
		env_set HUB_PUBLIC_URL "$url" || return 1
		if [ "$demo" != true ] && [ -s "$ENV_DIR/secrets/tunnel_token" ] && [ "$(tunnel_file_mode)" = on ]; then
			set_profile tunnel on
		fi
	elif [ -n "$url" ]; then
		warn "uložená veřejná adresa není platná, nepřevádí se"
	fi
	for n in $SETTINGS_FILES; do setting_rm "$n" || return 1; done
}

# switch_layout FROM_RELEASE_DIR: the values follow the release now in use.
switch_layout() {
	if new_layout; then
		migrate_settings
	elif new_layout "$1"; then
		unmigrate_settings
	fi
}

# layout_path PATH: where a file of a backup belongs in the release in use.
layout_path() {
	if new_layout; then
		case "$1" in
		config/entities.json) echo "settings/$ENTITIES_JSON" ;;
		secrets/ha_token) echo "settings/$HA_TOKEN" ;;
		secrets/tunnel_token) echo "settings/$TUNNEL_TOKEN_FILE" ;;
		*) echo "$1" ;;
		esac
	else
		case "$1" in
		"settings/$ENTITIES_JSON") echo config/entities.json ;;
		"settings/$HA_TOKEN") echo secrets/ha_token ;;
		"settings/$TUNNEL_TOKEN_FILE") echo secrets/tunnel_token ;;
		*) echo "$1" ;;
		esac
	fi
}

# The simulator needs a token before it can start.
ensure_demo_token() {
	[ -n "$ENV_DIR" ] && new_layout && [ "$(env_get HUB_DEMO)" = true ] || return 0
	setting_there "$HA_TOKEN" || write_setting "$HA_TOKEN" "demo-$(random_hex 24)"
}
