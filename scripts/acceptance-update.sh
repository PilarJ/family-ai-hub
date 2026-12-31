#!/usr/bin/env bash
# B01 and B04 against real containers: an installation of 1.0.0 with data moves
# to the new release (also when killed half way) and back; the owner updates it
# through the web page from a substitute release feed on this computer and the
# update helper does the work. Uses one disposable
# demo environment and removes it. Must work with macOS bash 3.2; needs Docker,
# openssl, python3 and dist/family-ai-hub-1.0.0.tar.gz.
#
#   scripts/acceptance-update.sh
#
# HUB_UPDATE_BUNDLES=DIR keeps the three test releases and their keys there, so
# that a second run does not build them again. Result lines start with {"id":.
set -uo pipefail

# The suite checks the Czech mode of the Hub.
export HUB_LANG=cs

SRC="$(cd "$(dirname "$0")/.." && pwd)"
# shellcheck disable=SC2034 # read by testenv.sh
HUB_ROOT="$SRC"
# shellcheck source=hub.d/testenv.sh
. "$SRC/scripts/hub.d/testenv.sh"

OLD_BUNDLE="$SRC/dist/family-ai-hub-1.0.0.tar.gz"
NEW=1.1.0 NEXT=1.2.0 BROKEN=1.3.0
FAILED=0 SERVER=""

emit() { # id status name [detail]
	local detail
	detail="$(printf '%s' "${4:-}" | tr -d '"\\' | tr '\n\t' '  ' | cut -c1-400)"
	printf '{"id":"%s","name":"%s","status":"%s","detail":"%s","ms":0}\n' "$1" "$3" "$2" "$detail"
	[ "$2" = pass ] || FAILED=1
}
note() { echo "== $*" >&2; }
# verdict ID NAME: reports what the expectations since the last verdict found.
PROBLEMS=""
expect() { # text expected actual
	[ "$2" = "$3" ] || PROBLEMS="$PROBLEMS $1: expected $2, got $3;"
}
verdict() {
	if [ -z "$PROBLEMS" ]; then emit "$1" pass "$2"; else emit "$1" fail "$2" "$PROBLEMS"; fi
	PROBLEMS=""
}

[ -f "$OLD_BUNDLE" ] || {
	emit B01 fail "a 1.0.0 install with data moves to the new version" "$OLD_BUNDLE is missing"
	exit 1
}

(umask 077 && mkdir -p "$HUB_HOME")
WORK="$(mktemp -d "$HUB_HOME/.update-acceptance.XXXXXX")" || die "cannot create the working directory"
BUNDLES="${HUB_UPDATE_BUNDLES:-$WORK/bundles}"
TEST_HUB_HOME="$WORK/hub"
NAME="upd-$(random_hex 4)"
ENV="$TEST_HUB_HOME/$NAME"

cleanup() {
	trap - EXIT
	trap '' INT TERM
	[ -z "$SERVER" ] || kill "$SERVER" 2>/dev/null
	[ ! -d "$ENV" ] || testenv_destroy "$NAME" >&2 || echo "environment $NAME could not be removed" >&2
	rm -rf "$WORK"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

# ---- three releases signed with a key of this run ----
build_bundles() {
	local copy="$WORK/src" v
	mkdir -p "$copy" "$BUNDLES"
	(cd "$SRC" && git ls-files -z --cached --others --exclude-standard | while IFS= read -r -d '' f; do
		[ -f "$f" ] || continue
		mkdir -p "$copy/$(dirname "$f")" && cp -p "$f" "$copy/$f" || exit 1
	done) || return 1
	"$WORK/bin/hubd" release keygen --out "$BUNDLES/test.key" >"$BUNDLES/test.pub" || return 1
	"$WORK/bin/hubd" release keygen --out "$BUNDLES/other.key" >/dev/null || return 1
	cat "$BUNDLES/test.pub" >>"$copy/config/release-keys.txt"
	(
		cd "$copy" && git init -q && git add -A &&
			git -c user.name=test -c user.email=test@example.test commit -qm test || exit 1
		for v in "$NEW" "$NEXT" "$BROKEN"; do
			# The last one cannot start its api.
			if [ "$v" = "$BROKEN" ]; then
				sed 's/command: \["serve", "--listener", "private"\]/command: ["serve", "--no-such-flag"]/' \
					compose/compose.yaml >compose.tmp && mv compose.tmp compose/compose.yaml || exit 1
			fi
			HUB_RELEASE_KEY_FILE="$BUNDLES/test.key" HUB_RELEASE_NOTES_URL="https://github.com/example/hub/releases/tag/v$v" \
				scripts/build-release.sh "$v" --arch "$(docker_arch)" --allow-dirty >&2 || exit 1
			cp dist/family-ai-hub-"$v".* "$BUNDLES/" || exit 1
		done
	)
}

mkdir -p "$WORK/bin" && test_binaries "$WORK/bin" >&2 || die "the test client cannot be built"
if [ ! -f "$BUNDLES/family-ai-hub-$BROKEN.manifest.json.sig" ]; then
	note "building three test releases"
	build_bundles || die "the test releases cannot be built"
fi
mkdir -p "$WORK/old" "$WORK/new" "$WORK/feed" "$WORK/curl"
tar -xzf "$OLD_BUNDLE" -C "$WORK/old" || die "the 1.0.0 package cannot be unpacked"
tar -xzf "$BUNDLES/family-ai-hub-$NEW.tar.gz" -C "$WORK/new" || die "the $NEW package cannot be unpacked"
OLD_HUB="$WORK/old/family-ai-hub-1.0.0/hub"
NEW_HUB="$WORK/new/family-ai-hub-$NEW/hub"

# ---- the substitute feed: curl of the helper is pointed at this computer ----
PORT="$(free_port $((20000 + RANDOM % 20000)))"
openssl req -x509 -newkey rsa:2048 -nodes -days 2 -keyout "$WORK/certkey.pem" -out "$WORK/cert.pem" \
	-subj /CN=github.com -addext 'subjectAltName=DNS:github.com,DNS:api.example.test' 2>/dev/null ||
	die "the certificate of the test feed cannot be created"
cat >"$WORK/serve.py" <<'PY'
import functools, http.server, ssl, sys
directory, port, cert, key = sys.argv[1:]
handler = functools.partial(http.server.SimpleHTTPRequestHandler, directory=directory)
server = http.server.ThreadingHTTPServer(("127.0.0.1", int(port)), handler)
context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
context.load_cert_chain(cert, key)
server.socket = context.wrap_socket(server.socket, server_side=True)
server.serve_forever()
PY
python3 -I "$WORK/serve.py" "$WORK/feed" "$PORT" "$WORK/cert.pem" "$WORK/certkey.pem" >"$WORK/feed.log" 2>&1 &
SERVER=$!
printf '%s\n' "connect-to = \"github.com:443:127.0.0.1:$PORT\"" "connect-to = \"api.example.test:443:127.0.0.1:$PORT\"" \
	"cacert = \"$WORK/cert.pem\"" >"$WORK/curl/.curlrc"
# The helper calls "curl -q", which reads no .curlrc: a stand-in on PATH adds it.
printf '#!/bin/sh\nexec "%s" -K "%s" "$@"\n' "$(command -v curl)" "$WORK/curl/.curlrc" >"$WORK/curl/curl"
chmod 755 "$WORK/curl/curl"
export PATH="$WORK/curl:$PATH"

# offer VERSION [KEY]: what the feed announces; KEY signs instead of the right one.
offer() {
	local v="$1" d="$WORK/feed/$1" name assets="" hubd
	rm -rf "$d" && mkdir -p "$d"
	if [ "$v" = 1.0.0 ]; then
		cp "$OLD_BUNDLE" "$d/family-ai-hub-1.0.0.tar.gz"
	else
		cp "$BUNDLES/family-ai-hub-$v".* "$d/"
	fi
	if [ -n "${2:-}" ] || [ "$v" = 1.0.0 ]; then
		hubd="$WORK/new/family-ai-hub-$NEW/bin/hubd-$([ "$(uname -s)" = Darwin ] && echo darwin || echo linux)-$(docker_arch)"
		"$hubd" release sign --bundle "$d/family-ai-hub-$v.tar.gz" --key "$BUNDLES/${2:-test.key}" >/dev/null || return 1
	fi
	for name in "family-ai-hub-$v.tar.gz" "family-ai-hub-$v.manifest.json" "family-ai-hub-$v.manifest.json.sig"; do
		assets="$assets${assets:+,}{\"name\":\"$name\",\"browser_download_url\":\"https://github.com/$v/$name\"}"
	done
	printf '{"tag_name":"v%s","html_url":"https://github.com/example/hub/releases/tag/v%s","assets":[%s]}\n' \
		"$v" "$v" "$assets" >"$WORK/feed/latest"
}

# ---- the installation ----
hub_new() { HUB_HOME="$TEST_HUB_HOME" "$NEW_HUB" "$@" --env "$NAME"; }
current() { cat "$ENV/current" 2>/dev/null; }
# back: 1.0.0 cannot read the new database, so the way back restores the backup
# made before the update, and only after a typed confirmation.
back() {
	local out
	if out="$(hub_new rollback </dev/null 2>&1)"; then
		PROBLEMS="$PROBLEMS rollback without confirmation went through;"
	elif ! printf '%s' "$out" | grep -q -- '--confirm-restore'; then
		PROBLEMS="$PROBLEMS rollback did not say a restore is needed;"
	fi
	printf '%s\n' "$NAME" | hub_new rollback --confirm-restore >&2 || PROBLEMS="$PROBLEMS rollback failed;"
}
marker() { testenv_use "$NAME" && testenv_sql "SELECT count(*) FROM principals WHERE name='update-marker'" 2>/dev/null; }
in_api() { testenv_use "$NAME" && testenv_dc exec -T api sh -c "$1"; }
status() { cat "$ENV/settings/host/status.json" 2>/dev/null; }
status_field() { status | sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p"; }
last_result() { status | sed -n 's/.*"last":{[^}]*"result":"\([^"]*\)".*/\1/p'; }
agent() { hub_new update-agent run >>"$WORK/agent.log" 2>&1; }

# ---- what the owner does in the browser ----
WENV="$WORK/web-env.json"
# web STEP [FLAGS]: signs in as the owner and does STEP on the update page
# (cmd/hubtest, webupdate). What went wrong joins the problems of the verdict.
web() {
	local out
	out="$("$WORK/bin/hubtest" webupdate -env "$WENV" -step "$@" 2>&1)" && return 0
	PROBLEMS="$PROBLEMS web $1: $(printf '%s' "$out" | sed -n 's/.*"detail":"\(.*\)","ms".*/\1/p');"
	return 1
}
# check_feed: "Check now" on the page, then the helper.
check_feed() {
	agent # the page offers buttons only while the helper reports
	web check && agent
}
# button VERSION: the button with the password on the page, then the helper.
button() {
	agent
	web install -version "$1" && agent
}
# The real api from outside, as a person would reach it.
ready() { curl -fsS --max-time 10 --retry 30 --retry-delay 2 --retry-all-errors "$TEST_URL/readyz" >/dev/null 2>&1; }

# For the named tests of the helper alone: a request written past the web, as a
# compromised api could write it.
helper_wish() { # action version
	local id
	id="$(random_hex 16 | sed 's/^\(.\{8\}\)\(.\{4\}\)\(.\{4\}\)\(.\{4\}\)/\1-\2-\3-\4-/')"
	in_api "printf '%s' '{\"id\":\"$id\",\"action\":\"$1\",\"version\":\"$2\",\"at\":\"$(date -u +%Y-%m-%dT%H:%M:%SZ)\"}' >/settings/host/request.json"
}
# kill_midway COMMAND...: kill -9 to the whole process group once the operation
# has its journal and has worked a little.
kill_midway() {
	local pid n=0
	set -m
	"$@" >>"$WORK/killed.log" 2>&1 &
	pid=$!
	set +m
	while [ ! -d "$ENV/journal" ] && [ "$n" -lt 600 ] && kill -0 "$pid" 2>/dev/null; do
		sleep 1
		n=$((n + 1))
	done
	sleep "${KILL_AFTER:-5}"
	expect "the operation was running when interrupted" yes "$([ -d "$ENV/journal" ] && kill -0 "$pid" 2>/dev/null && echo yes || echo no)"
	kill -9 -- "-$pid" 2>/dev/null
	wait "$pid" 2>/dev/null
}

note "instaluji 1.0.0"
HUB_HOME="$TEST_HUB_HOME" "$OLD_HUB" install --demo --env "$NAME" --port "$(free_port $((20000 + RANDOM % 20000)))" >&2 ||
	die "instalace 1.0.0 selhala"
testenv_use "$NAME"
testenv_dc run --rm -T --no-deps api admin principal create --name update-marker --profile adult </dev/null >&2 ||
	die "the test data cannot be created"
expect "data before the update" 1 "$(marker)"

# ---- B01 ----
note "moving to $NEW interrupted by kill -9"
kill_midway hub_new update "$BUNDLES/family-ai-hub-$NEW.tar.gz"
hub_new start >&2 || PROBLEMS="$PROBLEMS start after the interruption failed;"
v="$(current)"
case "$v" in 1.0.0 | "$NEW") ;; *) PROBLEMS="$PROBLEMS after the interruption the version is $v;" ;; esac
expect "data after the interruption" 1 "$(marker)"
if [ "$v" = "$NEW" ]; then back; fi
hub_new update "$BUNDLES/family-ai-hub-$NEW.tar.gz" >&2 || PROBLEMS="$PROBLEMS the repeated update failed;"
expect "version" "$NEW" "$(current)"
expect "data" 1 "$(marker)"
back
expect "version after rollback" 1.0.0 "$(current)"
expect "data after rollback" 1 "$(marker)"
verdict B01 "interrupted conversion and return"
hub_new update "$BUNDLES/family-ai-hub-$NEW.tar.gz" >&2 || PROBLEMS="$PROBLEMS aktualizace selhala;"
expect "version" "$NEW" "$(current)"
expect "data" 1 "$(marker)"
verdict B01 "a 1.0.0 install with data moves to the new version"

# ---- B04 ----
printf "HUB_UPDATE_FEED='https://api.example.test/latest'\n" >>"$ENV/env"
# The owner of the demo gets a password for the browser, by invitation.
testenv_use "$NAME"
invite="$(testenv_dc run --rm -T --no-deps api admin invite --principal adam --json </dev/null |
	sed -n 's/.*"url": *"\([^"]*\)".*/\1/p')"
printf 'base %s\naccount owner adam\ninvite owner %s\n' "$TEST_URL" "$invite" |
	"$WORK/bin/hubtest" setup -env "$WENV" >&2 || die "the owner cannot sign in on the web"

note "older version"
offer 1.0.0
check_feed
web not-offered -version 1.0.0
expect "version" "$NEW" "$(current)"
verdict B04 "older version refused"
helper_wish update 1.0.0
agent
expect "result" refused "$(last_result)"
expect "version" "$NEW" "$(current)"
verdict B04 "the helper refuses a hand-written request for an older version"

note "automatic update in the window"
offer "$NEXT"
web mode -mode manual -from 00:00 -to 23:59
check_feed
agent
expect "manual mode does not install" "$NEW" "$(current)"
# A window that has just closed, in the time zone of the installation.
zone="$(sed -n "s/^HUB_TIMEZONE='\(.*\)'/\1/p" "$ENV/env")"
hour="$(TZ="${zone:-Europe/Prague}" date +%H)"
web mode -mode auto -from "$(printf '%02d:00' $(((10#$hour + 2) % 24)))" -to "$(printf '%02d:00' $(((10#$hour + 3) % 24)))"
agent
expect "mimo okno neinstaluje" "$NEW" "$(current)"
web mode -mode auto -from "$(printf '%02d:00' $((10#$hour)))" -to "$(printf '%02d:00' $(((10#$hour + 2) % 24)))"
agent
expect "installs within the window" "$NEXT" "$(current)"
web result -want ok -version "$NEXT" -installed "$NEXT"
expect "the API answers" yes "$(ready && echo yes || echo no)"
expect "data" 1 "$(marker)"
verdict B04 "automatic update in the window"
hub_new rollback >&2 || PROBLEMS="$PROBLEMS rollback failed;"
agent
expect "after a manual rollback it does not install itself again" "$NEW" "$(current)"
verdict B04 "automatic updates respect a manual rollback"
web mode -mode manual -from 00:00 -to 23:59

note "bad signature"
offer "$NEXT" other.key
check_feed
button "$NEXT"
web result -want refused -version "$NEXT" -installed "$NEW" -message "Podpis vydání nesouhlasí"
expect "version" "$NEW" "$(current)"
verdict B04 "bad signature refused"

note "update by button"
offer "$NEXT"
check_feed
button "$NEXT"
expect "version" "$NEXT" "$(current)"
web result -want ok -version "$NEXT" -installed "$NEXT"
expect "the API answers" yes "$(ready && echo yes || echo no)"
expect "data" 1 "$(marker)"
verdict B04 "update by button"
hub_new rollback >&2 || PROBLEMS="$PROBLEMS rollback failed;"
expect "version after rollback" "$NEW" "$(current)"

note "helper killed halfway"
check_feed
web install -version "$NEXT" && kill_midway agent
agent
expect "state" idle "$(status_field state)"
case "$(current):$(last_result)" in
"$NEW:rolled_back" | "$NEXT:ok") ;;
*) PROBLEMS="$PROBLEMS after the kill the version is $(current), result $(last_result);" ;;
esac
expect "data" 1 "$(marker)"
[ "$(current)" = "$NEXT" ] || button "$NEXT"
expect "retry by button" "$NEXT" "$(current)"
expect "the API answers" yes "$(ready && echo yes || echo no)"
verdict B04 "interrupted helper"

note "faulty version"
offer "$BROKEN"
check_feed
button "$BROKEN"
web result -want rolled_back -version "$BROKEN" -installed "$NEXT"
expect "version" "$NEXT" "$(current)"
expect "faulty version remembered" yes "$(status | grep -q "\"failed_versions\":\[[^]]*\"$BROKEN\"" && echo yes || echo no)"
expect "data" 1 "$(marker)"
expect "the API answers after the rollback" yes "$(ready && echo yes || echo no)"
verdict B04 "return after a faulty version"

if [ "$FAILED" != 0 ]; then
	echo "--- update-agent ---" >&2
	tail -n 40 "$WORK/agent.log" "$ENV/update-agent/last.log" >&2 2>/dev/null
	exit 1
fi
