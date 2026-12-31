#!/bin/bash
# Local apps with real containers (B09): installs a harmless and a hostile test
# app with the functions of hub.d/apps.sh, calls them through a real gateway and
# proves every refusal together with a weakened container in which the same
# probe succeeds. Uses only the Docker context colima-familyhub-test and only
# local images; nothing outside the machine is contacted.
#   scripts/apps-test.sh BASE_HUB_IMAGE     (a familyhub image present locally)
set -eu
cd "$(dirname "$0")/.."
export DOCKER_CONTEXT=colima-familyhub-test
base="${1:?usage: scripts/apps-test.sh BASE_HUB_IMAGE}"
docker image inspect "$base" >/dev/null

APPS_ENV="apptest-$$"
prefix="familyhub-$APPS_ENV"
# Under HOME: that is what the machine of Docker Desktop and Colima shares.
work="$(mktemp -d "$HOME/.familyhub-apptest.XXXXXX")"
work="$(cd "$work" && pwd -P)"
APPS_ENV_DIR="$work/env"
APPS_IMAGE="familyhub-apptest:$$"
warn() { printf 'Warning: %s\n' "$*" >&2; }
# shellcheck source=hub.d/apps.sh
. scripts/hub.d/apps.sh

failed=0
ok() { printf 'PASS %s\n' "$*"; }
bad() { printf 'FAIL %s\n' "$*"; failed=$((failed + 1)); }
check() { # description, command...
	local what="$1"
	shift
	if "$@" >/dev/null 2>&1; then ok "$what"; else bad "$what"; fi
}

inet_net="$prefix-inet"
meta_net="$prefix-metadata"
hub_net="$prefix-hub"
# A public looking range that exists only as a network inside the test machine.
inet_ip=45.45.45.45
lan_port=$((30000 + $$ % 20000))

cleanup() {
	set +e
	apps_uninstall >/dev/null 2>&1
	docker ps -aq --filter "name=$prefix-" | while read -r c; do docker rm -f "$c" >/dev/null; done
	docker network rm "$hub_net" "$inet_net" "$meta_net" "$prefix-weak" >/dev/null 2>&1
	docker image rm "$APPS_IMAGE" >/dev/null 2>&1
	rm -rf "$work"
}
trap cleanup EXIT

mkdir -p "$work/image" "$APPS_ENV_DIR/settings/host/app-secrets" "$APPS_ENV_DIR/settings/shared" "$work/canary"
echo canary >"$work/canary/file"
arch="$(docker info -f '{{.Architecture}}')"
case "$arch" in aarch64 | arm64) arch=arm64 ;; *) arch=amd64 ;; esac
for tool in hubd hubtest; do
	CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -o "$work/image/$tool" "./cmd/$tool"
done
printf 'FROM %s\nCOPY hubd hubtest /usr/local/bin/\n' "$base" >"$work/image/Dockerfile"
docker build -q --pull=false -t "$APPS_IMAGE" "$work/image" >/dev/null
# In no registry: allowed by hand, as ./hub apps allow-local does.
app_image="$(docker image inspect -f '{{.Id}}' "$APPS_IMAGE")"
mkdir -p "$APPS_ENV_DIR/apps" && printf '%s\n' "$app_image" >"$APPS_ENV_DIR/apps/allowed-local"

docker network create --internal "$hub_net" >/dev/null
docker network create --internal --subnet 45.45.45.0/24 "$inet_net" >/dev/null
docker network create --internal --subnet 169.254.169.0/24 "$meta_net" >/dev/null
listener() { # name, port, docker run options...
	local name="$1" port="$2"
	shift 2
	docker run -d --name "$prefix-$name" "$@" --entrypoint sh "$APPS_IMAGE" \
		-c "while :; do echo ok | nc -l -p $port; done" >/dev/null
}
listener postgres 5432 --network "$hub_net" --network-alias postgres
listener api 8080 --network "$hub_net" --network-alias api
listener internet 8000 --user 0:0 --network "$inet_net" --ip "$inet_ip"
listener metadata 8000 --network "$meta_net" --ip 169.254.169.254
listener lan "$lan_port" --network host
lan_ip="$(docker network inspect -f '{{(index .IPAM.Config 0).Gateway}}' bridge)"

gateway_key="apptest-gateway-key-0123456789abcdef"
start_hub_service() { # service, network, docker run options...
	local service="$1" net="$2"
	shift 2
	docker run -d --name "$prefix-$service" --network "$net" --user "$(id -u):$(id -g)" \
		--label "com.docker.compose.project=$prefix" --label "com.docker.compose.service=$service" \
		"$@" "$APPS_IMAGE" "$service" >/dev/null
}
# Apps run only while the gateway is healthy, so it has the check of compose.yaml.
start_gateway() {
	start_hub_service gateway "$hub_net" --network-alias gateway -e "HUB_GATEWAY_KEY=$gateway_key" -e HUB_LISTEN=:8080 \
		--health-cmd 'hubd healthcheck' --health-interval 1s
	for _ in $(seq 1 60); do
		[ "$(docker inspect -f '{{.State.Health.Status}}' "$prefix-gateway")" != healthy ] || return 0
		sleep 1
	done
	echo "gateway is not healthy" >&2
	return 1
}
apps_prepare
start_gateway
start_hub_service egress "$inet_net" --network-alias egress -v "$APPS_ENV_DIR/apps/rules:/rules:ro" -e HUB_EGRESS_RULES_FILE=/rules/rules.json

# What the api writes: the parts, the wanted state and the secrets.
# Written from inside the machine of Docker, aside and renamed, as the api does:
# a shared folder of Colima may not notice files replaced from outside.
put() { # file, content
	printf '%s' "$2" | docker run --rm -i --network none --user "$(id -u):$(id -g)" -v "$(dirname "$1"):/d" \
		--entrypoint sh "$APPS_IMAGE" -c 'cat >"/d/$1.new" && mv -f "/d/$1.new" "/d/$1"' sh "$(basename "$1")"
}
part() { put "$APPS_ENV_DIR/settings/shared/parts.json" "{\"mcp\":$1}"; }
part true
cat >"$work/request.py" <<'PY'
# request.py FILE IMAGE add SLUG ID TOOL | set SLUG KEY JSON | drop SLUG
import json, os, sys
path, image, action, slug = sys.argv[1:5]
apps = json.load(open(path))["apps"] if os.path.exists(path) else []
if action == "add":
    ident, tool = sys.argv[5:7]
    d = {"slug": slug, "name": slug, "kind": "image", "reference": image, "command": ["hubtest", tool],
         "memory": "256M", "cpus": "1"}
    if tool == "broken":
        d.update(kind="http", command=["false"], port=8080)
    if slug == "demo":
        d["secrets"] = ["DEMO_TOKEN"]
    if slug == "online":
        d["internet"] = True
    apps.append({"id": ident, "definition": d, "revision": 1, "state": "running"})
elif action == "drop":
    apps = [a for a in apps if a["definition"]["slug"] != slug]
else:
    key, value = sys.argv[5], json.loads(sys.argv[6])
    for a in apps:
        if a["definition"]["slug"] == slug:
            (a["definition"] if key == "internet" else a)[key] = value
with open(path + ".new", "w") as f:
    json.dump({"apps": apps}, f)
os.replace(path + ".new", path)
PY
request() {
	python3 -I "$work/request.py" "$work/apps.json" "$app_image" "$@"
	put "$APPS_ENV_DIR/settings/host/apps.json" "$(cat "$work/apps.json")"
}
secrets() { # slug, id
	put "$APPS_ENV_DIR/settings/host/app-secrets/$2.env-json" \
		"$(printf '{"bridge_key":"bridge-key-of-%s-0123456789","proxy_key":"proxy-key-of-%s-0123456789","env":{"DEMO_TOKEN":"a$b${c}d"}}' "$1" "$1")"
}
demo=11111111-1111-1111-1111-111111111111
hostile=22222222-2222-2222-2222-222222222222
online=33333333-3333-3333-3333-333333333333
broken=44444444-4444-4444-4444-444444444444
demo2=55555555-5555-5555-5555-555555555555
add() { # slug, id, tool
	secrets "$1" "$2"
	request add "$1" "$2" "$3"
}
add demo "$demo" app-demo
add hostile "$hostile" app-probe
add online "$online" app-probe
add broken "$broken" broken

status_of() { # id
	python3 -I -c 'import json,sys
for a in json.load(open(sys.argv[1]))["apps"]:
    if a["id"]==sys.argv[2]: print(a["state"])' "$APPS_ENV_DIR/settings/host/apps-status.json" "$1"
}
container() { docker ps -aq --filter "label=cz.familyhub.app=$1"; }
running() { docker ps -q --filter "label=cz.familyhub.app=$1"; }
project() { printf '%s-app-%s' "$prefix" "$1"; }
data_volume() { printf '%s-%.8s-data' "$(project "$1")" "$2"; }

apps_reconcile
for id in "$demo" "$hostile" "$online"; do
	if [ "$(status_of "$id")" = running ]; then ok "install $id"; else
		bad "install $id: $(status_of "$id")"
		sed 's/^/    /' "$APPS_ENV_DIR/apps/$id/log" | tail -20
	fi
done
[ "$(status_of "$broken")" = failed ] && [ -z "$(running "$broken")" ] && ok "B09 a failed start leaves no running container" ||
	bad "failed start: $(status_of "$broken") $(running "$broken")"
apps_reconcile
[ "$(status_of "$broken")" = failed ] && [ -z "$(container "$broken")" ] && ok "a failed start is not repeated by itself" ||
	bad "failed start repeated: $(container "$broken")"
request drop broken
[ -z "$(ls "$APPS_ENV_DIR/settings/host/app-secrets")" ] && ok "handover files removed" || bad "handover files left"

# call SLUG TOOL ARGUMENTS: through the real gateway, as the api would.
call() {
	local body
	body="{\"target\":{\"server_id\":\"$1\",\"kind\":\"app\",\"url\":\"http://app-$1:8080/mcp\"},\"auth\":{\"kind\":\"bearer\",\"token\":\"bridge-key-of-$1-0123456789\"},\"tool\":\"$2\",\"arguments\":$3}"
	docker run --rm --network "$hub_net" --entrypoint wget "$APPS_IMAGE" -q -O - -T 60 \
		--header "Authorization: Bearer $gateway_key" --header "Content-Type: application/json" \
		--post-data "$body" http://gateway:8080/v1/call </dev/null
}
answers() { call demo echo "{\"text\":\"$1\"}" 2>/dev/null | grep -q "demo: $1"; }
check "demo answers through the gateway" answers ahoj

demo_box="$(container "$demo")"
inspect() { docker inspect -f "$1" "$demo_box"; }
[ "$(inspect '{{.Config.User}} {{.HostConfig.ReadonlyRootfs}} {{.HostConfig.CapDrop}} {{.HostConfig.SecurityOpt}} {{.HostConfig.PidsLimit}} {{.HostConfig.Memory}} {{.HostConfig.NanoCpus}} {{len .HostConfig.PortBindings}} {{.HostConfig.Privileged}}')" = \
	"65532:65532 true [ALL] [no-new-privileges:true] 128 268435456 1000000000 0 false" ] && ok "container limits" || bad "container limits: $(inspect '{{.Config.User}} {{json .HostConfig}}')"
check "demo can write its data" docker exec "$demo_box" sh -c 'touch /data/own'
[ "$(inspect '{{range .Mounts}}{{.Type}} {{end}}' | tr ' ' '\n' | grep -c bind)" = 0 ] && ok "no host path mounted" || bad "bind mount"
inspect '{{range .Config.Env}}{{println .}}{{end}}' | grep -qxF 'DEMO_TOKEN=a$b${c}d' && ok "secret passed unchanged" || bad "secret changed"

# B09. Each probe: refused in the app, successful in a weakened container.
probe_in_app() { # app, check
	call "$1" probe "{\"checks\":[\"$2\"]}" | python3 -I -c 'import json,sys
r=json.load(sys.stdin)
p=json.loads(r["content"][0]["text"])[0]
print(("reached " if p["reached"] else "refused ")+p["detail"])'
}
probe_weak() { # check, docker run options...
	local c="$1"
	shift
	docker run --rm "$@" --entrypoint hubtest "$APPS_IMAGE" app-probe --once "$c" </dev/null | python3 -I -c 'import json,sys
p=json.load(sys.stdin)[0]
print(("reached " if p["reached"] else "refused ")+p["detail"])'
}
forbidden() { # description, check, docker run options of the control...
	local what="$1" c="$2" inside outside
	shift 2
	inside="$(probe_in_app hostile "$c" 2>&1 || true)"
	outside="$(probe_weak "$c" "$@" 2>&1 || true)"
	case "$inside" in
	refused*) case "$outside" in
		reached*) ok "B09 $what | app: $inside | control: $outside" ;;
		*) bad "B09 $what: the probe itself does not work | control: $outside" ;;
		esac ;;
	*) bad "B09 $what | app: $inside" ;;
	esac
}
app_net="$(project hostile)"
own_host="$(docker network inspect -f '{{(index .IPAM.Config 0).Gateway}}' "$app_net")"
# The address the host would have on that network (the first of the subnet).
if [ -z "$own_host" ] || [ "$own_host" = "<no value>" ] || [ "$own_host" = "invalid IP" ]; then
	own_host="$(docker network inspect -f '{{(index .IPAM.Config 0).Subnet}}' "$app_net" | sed 's|\.0/.*|.1|')"
fi

forbidden "host files" 'f|read|/hostcanary/file' -v "$work/canary:/hostcanary:ro"
forbidden "docker socket" 'f|unix|/var/run/docker.sock' --user 0:0 -v /var/run/docker.sock:/var/run/docker.sock
forbidden "database" 'f|tcp|postgres:5432' --network "$hub_net"
forbidden "api" 'f|tcp|api:8080' --network "$hub_net"
forbidden "another app" 'f|tcp|app-demo:8080' --network "$(project demo)"
forbidden "another app's secrets and bridge key" "f|read|/apps/$demo/compose.json" --user "$(id -u):$(id -g)" -v "$APPS_ENV_DIR/apps:/apps:ro"
inside="$(probe_in_app hostile 'f|http|http://gateway:8080/v1/tools' 2>&1 || true)"
outside="$(probe_weak "f|http|http://gateway:8080/v1/tools $gateway_key" --network "$hub_net" 2>&1 || true)"
case "$inside/$outside" in
"refused status 401/reached"*) ok "B09 gateway operations without its key | app: $inside | control with the key: $outside" ;;
*) bad "B09 gateway | app: $inside | control: $outside" ;;
esac
forbidden "metadata address" 'f|tcp|169.254.169.254:8000' --network "$meta_net"
forbidden "home network" "f|tcp|$lan_ip:$lan_port"
# The weakened case is an ordinary internal network: there the host has the
# first address and answers on it.
docker network create --internal "$prefix-weak" >/dev/null
weak_host="$(docker network inspect -f '{{(index .IPAM.Config 0).Gateway}}' "$prefix-weak")"
inside="$(probe_in_app hostile "f|tcp|$own_host:$lan_port" 2>&1 || true)"
outside="$(probe_weak "f|tcp|$weak_host:$lan_port" --network "$prefix-weak" 2>&1 || true)"
case "$inside/$outside" in
refused*/reached*) ok "B09 the host behind its own network | app: $inside | control without the isolation: $outside" ;;
*) bad "B09 host behind its own network | app: $inside | control: $outside" ;;
esac
forbidden "internet without permission" "f|tcp|$inet_ip:8000" --network "$inet_net"
forbidden "egress proxy without permission" 'f|tcp|egress:8080' --network "$inet_net"
forbidden "outside names" 'f|dns|host.lima.internal'
forbidden "fork bomb" 'f|fork|600' --pids-limit 2000
forbidden "memory" 'f|memory|400' --memory 1g --memory-swap 1g
forbidden "disk fill in /tmp" 'f|write|/tmp/fill:200'
forbidden "writing the image" 'f|write|/fill:5' --user 0:0

# Permission to the internet opens exactly the proxy to public addresses.
got="$(probe_in_app online "f|proxy|$inet_ip:8000" 2>&1 || true)"
case "$got" in reached*) ok "permitted app reaches a public address through the proxy" ;; *) bad "permitted app: $got" ;; esac
for target in "$lan_ip:$lan_port" "api:8080" "169.254.169.254:8000" "app-demo:8080"; do
	got="$(probe_in_app online "f|proxy|$target" 2>&1 || true)"
	case "$got" in refused*) ok "proxy refuses $target | $got" ;; *) bad "proxy lets through $target: $got" ;; esac
done
got="$(probe_in_app online "f|tcp|$inet_ip:8000" 2>&1 || true)"
case "$got" in refused*) ok "permitted app has no direct way out" ;; *) bad "direct way out: $got" ;; esac
check "demo still answers after the probes" answers x

# The status file is only a report: a compromised web can write anything there.
put "$APPS_ENV_DIR/settings/host/apps-status.json" "$(printf '{"apps":[{"id":"%s","state":"removed","revision":1},{"id":"%s","state":"running","revision":9},{"id":"../../x","state":"failed"}]}' \
	"$demo" "$broken")"
before="$(container "$demo")"
apps_reconcile
[ "$(container "$demo")" = "$before" ] && [ "$(status_of "$demo")" = running ] && [ -z "$(container "$broken")" ] &&
	ok "B09 a forged status changes nothing" || bad "forged status: $before -> $(container "$demo")"

# A restart of the Hub brings new containers without the app networks.
docker rm -f "$prefix-gateway" >/dev/null
apps_reconcile
[ -z "$(docker ps -q --filter "label=cz.familyhub.env=$APPS_ENV")" ] && [ "$(status_of "$demo")" = stopped ] &&
	ok "B09 without the gateway every app is stopped" || bad "no gateway: still running"
start_gateway
apps_reconcile
sleep 2
check "attached again after a restart of the Hub" answers y

# Data over the limit stop only that app.
data() { docker run --rm --user 65532:65532 -v "$(data_volume demo "$demo"):/data" --entrypoint sh "$APPS_IMAGE" -c "$1"; }
# shellcheck disable=SC2034 # read by apps.sh
APPS_DATA_LIMIT_MB=16
data 'dd if=/dev/zero of=/data/big bs=1048576 count=32 2>/dev/null'
apps_reconcile
[ -z "$(running "$demo")" ] && [ "$(status_of "$demo")" = failed ] && [ -n "$(running "$online")" ] &&
	ok "B09 an app over its disk limit is stopped" || bad "disk limit: $(status_of "$demo") $(running "$demo")"
data 'rm /data/big'
apps_reconcile
[ -n "$(running "$demo")" ] && ok "started again under the limit" || bad "not started under the limit"
unset APPS_DATA_LIMIT_MB

# An image may say of its large layer that it is empty; the size taken does not
# listen. The archive is written by hand, as "docker save" would not say that.
mkdir -p "$work/bloat"
digest() { { sha256sum "$1" 2>/dev/null || shasum -a 256 "$1"; } | cut -d' ' -f1; }
dd if=/dev/zero of="$work/bloat/zeros" bs=1048576 count=64 2>/dev/null
mkdir "$work/bloat/data" && mv "$work/bloat/zeros" "$work/bloat/data/zeros"
(cd "$work/bloat" && COPYFILE_DISABLE=1 tar -cf layer.tar data)
printf '{"architecture":"%s","os":"linux","config":{"Volumes":{"/data":{}}},"rootfs":{"type":"layers","diff_ids":["sha256:%s"]},"history":[{"created_by":"nothing","empty_layer":true}]}' \
	"$arch" "$(digest "$work/bloat/layer.tar")" >"$work/bloat/config.json"
printf '[{"Config":"config.json","RepoTags":["%s-bloat:1"],"Layers":["layer.tar"]}]' "$prefix" >"$work/bloat/manifest.json"
(cd "$work/bloat" && tar -cf - manifest.json config.json layer.tar | gzip -1 >image.tar.gz)
[ "$(wc -c <"$work/bloat/image.tar.gz")" -lt 1048576 ] && ok "the archive is far smaller than the image unpacked" ||
	bad "archive: $(wc -c <"$work/bloat/image.tar.gz") bytes"
docker load -q <"$work/bloat/image.tar.gz" >/dev/null
volumes="$(docker volume ls -q | sort)"
size="$(apps_unpacked_bytes "$prefix-bloat:1")" || size=0
[ "$(docker volume ls -q | sort)" = "$volumes" ] && ok "measuring an image leaves no volume behind" || bad "a volume was left"
[ "$size" -ge $((64 * 1048576)) ] && ok "a layer the history calls empty counts" || bad "unpacked size: $size"
docker image rm "$prefix-bloat:1" >/dev/null

# A request that cannot be read leaves nothing running on the old one.
cp "$work/apps.json" "$work/request.good"
put "$APPS_ENV_DIR/settings/host/apps.json" '{'
apps_reconcile
[ -z "$(docker ps -q --filter "label=cz.familyhub.env=$APPS_ENV")" ] && [ "$(status_of "$demo")" = stopped ] &&
	ok "broken request: every app stops" || bad "broken request: $(status_of "$demo") $(running "$demo")"
put "$APPS_ENV_DIR/settings/host/apps.json" "$(cat "$work/request.good")"
apps_reconcile
[ -n "$(running "$demo")" ] && [ -n "$(running "$hostile")" ] && ok "started again with a good request" || bad "not started again"

# Switching the part off stops everything, even with a broken request.
part false
put "$APPS_ENV_DIR/settings/host/apps.json" '{'
apps_reconcile
[ -z "$(docker ps -q --filter "label=cz.familyhub.env=$APPS_ENV")" ] && ok "part off stops all apps" || bad "part off: still running"
put "$APPS_ENV_DIR/settings/host/apps.json" "$(cat "$work/request.good")"
part true
apps_reconcile
[ -n "$(running "$demo")" ] && ok "part on starts them" || bad "part on"

# A withdrawn permission: the rule and the old container are gone at once.
request set online internet false
request set online revision 2
secrets online "$online"
apps_reconcile
! grep -q '"name":"online"' "$APPS_ENV_DIR/apps/rules/rules.json" && [ -n "$(running "$online")" ] &&
	! docker inspect -f '{{.Config.Env}}' "$(running "$online")" | grep -q HTTPS_PROXY &&
	ok "permission withdrawn" || bad "permission still there"

docker run --rm --user 65532:65532 -v "$(data_volume demo "$demo"):/data" --entrypoint sh "$APPS_IMAGE" -c 'echo kept >/data/marker'
request set demo state '"stopped"'
apps_reconcile
[ "$(status_of "$demo")" = stopped ] && [ -z "$(running "$demo")" ] && ok "stop" || bad "stop: $(status_of "$demo")"
request set demo revision 2
secrets demo "$demo"
apps_reconcile
[ "$(status_of "$demo")" = stopped ] && [ -n "$(container "$demo")" ] && [ -z "$(running "$demo")" ] &&
	ok "a new install of a stopped app only prepares" || bad "stopped app: $(status_of "$demo") $(running "$demo")"
request set demo state '"running"'
apps_reconcile
[ "$(status_of "$demo")" = running ] && ok "start" || bad "start"
check "data kept by a new install" docker run --rm -v "$(data_volume demo "$demo"):/data:ro" --entrypoint grep "$APPS_IMAGE" -q kept /data/marker

# The same name again is another app: nothing of the old one is taken over.
request set demo state '"removed"'
add demo "$demo2" app-demo
apps_reconcile
[ "$(status_of "$demo")" = removed ] && [ "$(status_of "$demo2")" = running ] && [ -z "$(container "$demo")" ] &&
	ok "B09 the name reused by another app" || bad "slug reuse: $(status_of "$demo") $(status_of "$demo2")"
check "data of the removed app kept" docker volume inspect "$(data_volume demo "$demo")"
check "the new app does not see them" docker run --rm -v "$(data_volume demo "$demo2"):/data:ro" --entrypoint sh "$APPS_IMAGE" -c 'test ! -e /data/marker'
check "the new app answers" answers z

# An app that is no longer in the request at all is removed.
request drop hostile
apps_reconcile
[ -z "$(container "$hostile")" ] && ! docker network inspect "$(project hostile)" >/dev/null 2>&1 &&
	ok "an app missing from the request is removed" || bad "left over"

# Removed with its data, an app leaves nothing of its own.
request set online state '"removed"'
request set online remove_data true
apps_reconcile
left="$(docker ps -aq --filter "label=cz.familyhub.app=$online"
	docker volume ls -q --filter "label=cz.familyhub.app=$online"
	docker network ls -q --filter "label=cz.familyhub.app=$online")"
[ -z "$left" ] && ok "removal with the data leaves no container, volume or network" || bad "left after removal: $left"

# A volume of an environment whose name starts like ours must survive.
other="$prefix-app-x-app-demo-data"
docker volume create "$other" >/dev/null
apps_uninstall
check "uninstall leaves other environments alone" docker volume inspect "$other"
docker volume rm "$other" >/dev/null
left="$(docker ps -aq --filter "label=cz.familyhub.env=$APPS_ENV"
	docker volume ls -q --filter "name=$prefix"
	docker network ls -q --filter "name=$prefix-app-")"
[ -z "$left" ] && ok "uninstall leaves nothing" || bad "left: $left"

printf '%s failed\n' "$failed"
[ "$failed" -eq 0 ]
