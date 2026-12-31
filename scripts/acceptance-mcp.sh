#!/usr/bin/env bash
# Acceptance of MCP servers (B06-B11) on a really running installation: a demo
# environment installed by ./hub from these sources, used through the web pages
# and the MCP endpoint, with the update helper run by hand. Every MCP server and
# app is synthetic; nothing outside this computer is contacted. Result lines in
# the format of scripts/acceptance.sh go to standard output.
# Must work with macOS bash 3.2.
#
#   scripts/acceptance-mcp.sh
set -uo pipefail

# The suite checks the Czech mode of the Hub.
export HUB_LANG=cs

HUB_ROOT="${HUB_ROOT:-$(cd "$(dirname "$0")/.." && pwd)}"
# shellcheck source=hub.d/testenv.sh
. "$HUB_ROOT/scripts/hub.d/testenv.sh"

from_sources || die "the MCP acceptance test needs the source code"

(umask 077 && mkdir -p "$HUB_HOME")
WORK="$(mktemp -d "$HUB_HOME/.acceptance-mcp.XXXXXX")" || die "cannot create the working directory"
SHOP=""
ENVS=""
FAILED=0

# emit ID STATUS NAME [DETAIL]
emit() {
	local detail="${4:-}"
	detail="$(printf '%s' "$detail" | tr -d '"\\' | tr '\n\t' '  ' | cut -c1-400)"
	[ "$2" != fail ] || FAILED=1
	printf '{"id":"%s","name":"%s","status":"%s","detail":"%s","ms":0}\n' "$1" "$3" "$2" "$detail"
}
# check ID NAME COMMAND...: pass when the command succeeds.
check() {
	local id="$1" name="$2"
	shift 2
	if "$@" >"$WORK/check.log" 2>&1; then
		emit "$id" pass "$name"
	else
		emit "$id" fail "$name" "$(redact <"$WORK/check.log" | tail -n 3)"
		return 1
	fi
}

# A disposable environment with its apps: they are no Compose services of it.
mcp_cleanup() {
	local name x
	[ "${HUB_KEEP_TESTENV:-}" != 1 ] || return 0
	[ -z "$SHOP" ] || docker rm -f "$SHOP" >/dev/null 2>&1
	for name in $ENVS; do
		for x in $(docker ps -aq --filter "label=cz.familyhub.env=$name"); do docker rm -f "$x" >/dev/null; done
		testenv_destroy "$name"
		for x in $(docker network ls -q --filter "label=cz.familyhub.env=$name"); do docker network rm "$x" >/dev/null; done
		for x in $(docker volume ls -q --filter "label=cz.familyhub.env=$name"); do docker volume rm "$x" >/dev/null; done
		docker volume rm "familyhub-$name-bridge" >/dev/null 2>&1
	done
	test_tools_remove
	rm -rf "$WORK"
}
trap mcp_cleanup EXIT
trap 'exit 130' INT TERM

new_env() { # prefix
	testenv_new "$1" >"$WORK/install-$1.log" 2>&1 || die "instalace selhala: $(redact <"$WORK/install-$1.log" | tail -n 3)"
	ENVS="$ENVS $TEST_ENV"
	# The helper must not ask the public feed about releases.
	printf "HUB_UPDATE_FEED='https://127.0.0.1:9/latest'\n" >>"$TEST_ENV_DIR/env"
}
# One pass of the helper, as its timer would do it.
agent() { testenv_hub update-agent run </dev/null >>"$WORK/agent.log" 2>&1; }
web() { # step, env file
	"$WORK/hubtest" mcpweb -env "$2" -step "$1" -shop "127.0.0.1:$SHOP_PORT" -image "$APP_IMAGE" | tee "$WORK/step.log"
	local rc="${PIPESTATUS[0]}"
	! grep -q '"status":"fail"' "$WORK/step.log" || FAILED=1
	[ "$rc" = 0 ] && [ -s "$WORK/step.log" ] || grep -q '"status":"fail"' "$WORK/step.log" ||
		emit B06 fail "step $1 ended with an error" "exit code $rc"
}
admin() { testenv_dc run --rm -T --no-deps api admin "$@" </dev/null; }
json_field() { sed -n "s/.*\"$1\": *\"\([^\"]*\)\".*/\1/p" | head -n 1; }
boxes() { docker ps -q --filter "label=cz.familyhub.env=$TEST_ENV" | grep -c . || true; }
# apps_running N: the helper installs until N apps run, as told to the web.
apps_running() {
	local i=0
	while [ "$i" -lt 8 ]; do
		agent || return 1
		[ "$(grep -o '"state": *"running"' "$TEST_ENV_DIR/settings/host/apps-status.json" 2>/dev/null | grep -c .)" != "$1" ] || return 0
		i=$((i + 1))
		sleep 3
	done
	cat "$TEST_ENV_DIR/settings/host/apps-status.json"
	return 1
}
healthy() { # service
	local i=0 box
	while [ "$i" -lt 60 ]; do
		box="$(testenv_dc ps -q "$1")"
		[ -n "$box" ] && [ "$(docker inspect -f '{{.State.Health.Status}}' "$box")" = healthy ] && return 0
		i=$((i + 1))
		sleep 2
	done
	return 1
}
shop_join() { docker network connect --alias shop "familyhub-${TEST_ENV}_egress" "$SHOP"; }
data_volume() { docker volume ls -q --filter "label=cz.familyhub.env=$TEST_ENV" | grep -- '-app-demo-.*-data$'; }
in_volume() { docker run --rm --network none --user 65532:65532 -v "$(data_volume):/data" --entrypoint sh "$APP_IMAGE" -c "$1"; }

test_binaries "$WORK" || die "the test programs cannot be built"
test_tools "$WORK" >"$WORK/tools.log" 2>&1 || die "image with the test client cannot be built"
APP_IMAGE="$(docker image inspect -f '{{.Id}}' "$TOOLS_IMAGE")" || die "the image of the test apps is missing"
SHOP_PORT="$(free_port $((20000 + RANDOM % 20000)))"

new_env mcp
A="$TEST_ENV"
{
	echo "base $TEST_URL"
	for role in adam:adam eva:eva kid:matysek; do
		echo "account ${role%:*} ${role#*:}"
		echo "pat ${role%:*} $(admin token create --principal "${role#*:}" --name hubtest --json | json_field token)"
		[ "${role%:*}" = kid ] || echo "invite ${role%:*} $(admin invite --principal "${role#*:}" --json | json_field url)"
	done
} | "$WORK/hubtest" setup -env "$WORK/a.json" || die "the accounts cannot be prepared"

# ---- B06 ----
agent
web parts "$WORK/a.json"
agent
check B06 "the helper started the gateway and the egress proxy" healthy gateway
check B06 "the egress proxy is healthy" healthy egress

SHOP="familyhub-dev-shop-$A"
docker run -d --name "$SHOP" -p "127.0.0.1:$SHOP_PORT:8000" --entrypoint hubtest "$TOOLS_IMAGE" \
	mcp-shop -tokens house=house-token-0123456789,adam=adam-token-0123456789,eva=eva-token-0123456789 >/dev/null ||
	die "the test server did not start"
shop_join || die "the test server cannot be connected"

# ---- B06 B07 B08 B10 ----
web remote "$WORK/a.json"
web tools "$WORK/a.json"
web orders "$WORK/a.json"
web limits "$WORK/a.json"

# ---- B09 ----
# The image of the test apps is in no registry: the owner allows it on the computer.
testenv_hub apps allow-local "$APP_IMAGE" </dev/null || die "image of the test apps nejde povolit"
web apps-add "$WORK/a.json"
check B09 "the helper installed and started the apps" apps_running 3
web apps-use "$WORK/a.json"
docker stop "$(testenv_dc ps -q gateway)" >/dev/null
agent
check B09 "without the gateway the apps are stopped" test "$(boxes)" = 0
testenv_dc start gateway >/dev/null 2>&1
healthy gateway
check B09 "with the gateway it runs again" apps_running 3
web apps-call "$WORK/a.json"
check B09 "stop stops the apps too" testenv_hub stop </dev/null
check B09 "after stop no app runs" test "$(boxes)" = 0
check B09 "start" testenv_hub start </dev/null
check B09 "after start the apps run" apps_running 3
web apps-call "$WORK/a.json"
check B09 "doctor knows about the apps" sh -c "HUB_HOME='$TEST_HUB_HOME' '$HUB_ROOT/hub' doctor --env '$A' </dev/null | grep -q 'místní aplikace demo'"

# ---- B10: what the Hub was entrusted with is written nowhere in the clear ----
# Tokens of accounts and the gateway key, against the logs of the services that
# hold them and against settings/, where requests and reports for apps lie.
secrets_hidden() {
	local d="$WORK/scan" t
	(umask 077 && mkdir -p "$d/set") || return 1
	testenv_dc run --rm -T --no-deps --entrypoint cat gateway-key /gateway-key/gateway_key </dev/null >"$d/gateway.key" || return 1
	for t in house adam eva; do printf '%s\n' "$t-token-0123456789" >"$d/$t.token"; done
	testenv_dc logs --no-color api gateway egress >"$d/set/services.log" 2>&1 || return 1
	cp -R "$TEST_ENV_DIR/settings" "$d/set/settings" || return 1
	"$WORK/hubtest" needles -id B10 -out "$d/needles" "$d/gateway.key" "$d/house.token" "$d/adam.token" "$d/eva.token" || return 1
	"$WORK/hubtest" scan -id B10 -needles "$d/needles" -label "logs and settings after using MCP servers" "$d/set"
}
secrets_hidden | tee "$WORK/step.log"
rc="${PIPESTATUS[0]}"
if grep -q '"status":"fail"' "$WORK/step.log"; then
	FAILED=1
elif [ "$rc" != 0 ]; then
	emit B10 fail "the search for secret values ended with an error" "exit code $rc"
fi

# ---- B11 ----
check B11 "the app has its own data" in_volume 'echo kept >/data/marker'
if testenv_hub backup </dev/null >"$WORK/backup.log" 2>&1; then
	file="$(ls "$TEST_ENV_DIR"/backups/hub-*.age | tail -n 1)"
	check B11 "the backup holds the app data archive too" test -s "$(dirname "$file")/apps-${file##*/}"
	check B11 "after the backup the app runs again" test "$(boxes)" = 3
	key="$TEST_ENV_DIR/recovery-key.txt"
	# The same installation: what was withdrawn since the backup stays withdrawn.
	web withdraw "$WORK/a.json"
	check B11 "app data changed after the backup" in_volume 'echo later >/data/marker'
	restore_same() { printf '%s\n' "$A" | testenv_hub restore --replace "$file" --key "$key"; }
	if check B11 "restore of the same installation" restore_same; then
		check B11 "app data are from the backup again" in_volume 'grep -q kept /data/marker'
		agent
		shop_join >/dev/null 2>&1 || true
		web restored "$WORK/a.json"
		web resume "$WORK/a.json"
		check B11 "after turning on the app runs again" apps_running 3
		web kept "$WORK/a.json"
	fi
	testenv_dc stop >/dev/null 2>&1
	for x in $(docker ps -q --filter "label=cz.familyhub.env=$A"); do docker stop -t 5 "$x" >/dev/null; done
	docker network disconnect "familyhub-${A}_egress" "$SHOP" >/dev/null

	new_env mcpb
	B="$TEST_ENV"
	# What the owner allowed by hand belongs to one installation; a failed install
	# is not repeated, so it comes before anything of the backup is there.
	testenv_hub apps allow-local "$APP_IMAGE" </dev/null || die "image of the test apps nejde povolit"
	restore_into() { printf '%s\n' "$B" | testenv_hub restore --replace "$file" --key "$key"; }
	if check B11 "restore into another installation" restore_into; then
		check B11 "app data were restored" in_volume 'grep -q kept /data/marker'
		sed "s|\"base_url\": *\"[^\"]*\"|\"base_url\": \"$TEST_URL\"|" "$WORK/a.json" >"$WORK/b.json"
		agent
		check B11 "settings of the parts were restored" grep -q '"mcp": *true' "$TEST_ENV_DIR/settings/shared/parts.json"
		check B11 "gateway in the new installation" healthy gateway
		shop_join
		agent
		check B11 "restored apps start nothing by themselves" test "$(boxes)" = 0
		web restored "$WORK/b.json"
		web resume "$WORK/b.json"
		check B11 "after confirmation the apps are installed again" apps_running 3
		web works "$WORK/b.json"
		check B11 "app data remain after start" in_volume 'grep -q kept /data/marker'
		# The synthetic server is not the Hub's: attached, it would keep the network.
		docker network disconnect "familyhub-${B}_egress" "$SHOP" >/dev/null
		purge() { printf 'smazat %s\n' "$B" | testenv_hub uninstall --purge; }
		check B11 "uninstall --purge removes the apps too" purge
		check B11 "no network remains after purge" test -z "$(docker network ls -q --filter "label=cz.familyhub.env=$B")$(docker network ls -q --filter "label=com.docker.compose.project=familyhub-$B")"
		check B11 "no volume or container remains after purge" test -z "$(docker volume ls -q --filter "label=cz.familyhub.env=$B")$(docker ps -aq --filter "label=cz.familyhub.env=$B")$(docker volume ls -q --filter "label=com.docker.compose.project=familyhub-$B")$(docker ps -aq --filter "label=com.docker.compose.project=familyhub-$B")"
	fi
else
	emit B11 fail "backup" "$(redact <"$WORK/backup.log" | tail -n 3)"
fi

emit B09 not_run "local app from npm" "installing needs the Node base image from a public registry, the test downloads nothing from outside"
emit B09 not_run "local app from PyPI" "installing needs the Python base image from a public registry, the test downloads nothing from outside"

if [ "$FAILED" != 0 ]; then
	echo "--- helper ---" >&2
	redact <"$WORK/agent.log" | tail -n 40 >&2
	exit 1
fi
