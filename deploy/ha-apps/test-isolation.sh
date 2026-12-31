#!/bin/sh
# Builds the bridge image and checks that the account Claude Code runs under can
# read its working copy and nothing else of value. A fake Hub hands out one task
# and a shell script stands in for the CLI; nothing leaves the machine.
#   deploy/ha-apps/test-isolation.sh aarch64|amd64
# Needs Docker and the python:3.12-alpine image. No host bind mounts are used.
set -eu

arch=${1:?"usage: $0 aarch64|amd64"}
root=$(cd "$(dirname "$0")/../.." && pwd)
p=familyhub-dev-iso
work=$(mktemp -d)

cleanup() {
  docker rm -f $p-hub $p-bridge >/dev/null 2>&1 || true
  docker volume rm $p-config $p-data >/dev/null 2>&1 || true
  docker network rm $p >/dev/null 2>&1 || true
  docker image rm $p-bridge >/dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT
cleanup
mkdir -p "$work"

cat > "$work/hub.py" <<'EOF'
import http.server, json
done = False
class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a): pass
    def reply(self, code, body=None):
        raw = b"" if body is None else json.dumps(body).encode()
        self.send_response(code); self.send_header("Content-Length", str(len(raw))); self.end_headers(); self.wfile.write(raw)
    def do_POST(self):
        global done
        req = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        if self.path == "/v1/work/claim":
            if done: return self.reply(204)
            done = True
            return self.reply(200, {"task_id": "t", "lease_id": "l", "type": "ha.propose_change", "operation": "propose",
                "instruction": "x", "deadline": "2099-01-01T00:00:00Z"})
        if self.path.endswith("/result"): print("RESULT " + json.dumps(req), flush=True)
        self.reply(200, {})
http.server.ThreadingHTTPServer(("0.0.0.0", 8480), H).serve_forever()
EOF

cat > "$work/claude" <<'EOF'
#!/bin/sh
cat >/dev/null
can() { if cat "$1" >/dev/null 2>&1; then echo yes; else echo no; fi; }
live=$(can /private/homeassistant/automations.yaml)
secrets=$(can /private/homeassistant/secrets.yaml)
options=$(can /data/options.json)
parent=$(can /proc/$PPID/environ)
init=$(can /proc/1/environ)
token=no; env | grep -q node-token-value && token=yes
copy=$(can ./automations.yaml)
copied=$(ls -A | tr '\n' ' ')
sed -i 's/22:00:00/23:00:00/' automations.yaml
echo "{\"subtype\":\"success\",\"is_error\":false,\"result\":\"uid=$(id -u) groups=$(id -G) live=$live secrets=$secrets options=$options parent=$parent init=$init token=$token copy=$copy files=$copied\"}"
EOF
chmod 0755 "$work/claude"

"$root/deploy/ha-apps/package.sh" "$arch" >/dev/null
docker build -q -t $p-bridge "$root/dist/ha-apps/$arch/family_hub_bridge" >/dev/null
docker network create --internal $p >/dev/null

# World-readable on purpose: only the directories above may protect these files.
seed() { docker run --rm -i -v "$1:/v" --entrypoint sh $p-bridge -c "cat > /v/$2 && chmod 0644 /v/$2"; }
printf -- '- id: a\n  alias: Test\n  triggers:\n    - trigger: time\n      at: "22:00:00"\n  actions:\n    - action: switch.turn_on\n      target:\n        entity_id: switch.test\n' | seed $p-config automations.yaml
echo 'password: top-secret' | seed $p-config secrets.yaml
echo '{"api_url":"http://familyhub-dev-iso-hub:8480","node_token":"node-token-value","claude_code_oauth_token":"oauth-value","auto_apply_entities":["switch.test"]}' | seed $p-data options.json

docker create --name $p-hub --network $p --network-alias $p-hub python:3.12-alpine python -I /hub.py >/dev/null
docker cp "$work/hub.py" $p-hub:/hub.py >/dev/null
docker start $p-hub >/dev/null

docker create --name $p-bridge --network $p --init -e HUB_CLAUDE_BIN=/fake-claude \
  -v $p-config:/private/homeassistant:ro -v $p-data:/data $p-bridge >/dev/null
docker cp "$work/claude" $p-bridge:/fake-claude >/dev/null
docker start $p-bridge >/dev/null

i=0
until docker logs $p-hub 2>&1 | grep -q '^RESULT'; do
  i=$((i + 1))
  if [ $i -gt 60 ]; then
    docker logs $p-bridge >&2
    echo "FAIL: no result" >&2
    exit 1
  fi
  sleep 1
done
result=$(docker logs $p-hub 2>&1 | grep '^RESULT')

want='uid=65532 groups=65532 live=no secrets=no options=no parent=no init=no token=no copy=yes files=automations.yaml'
case "$result" in
  *"$want\""*) ;;
  *) echo "FAIL: $result" >&2; exit 1 ;;
esac
case "$result" in
  *'"outcome": "proposal"'*) echo "OK: $want" ;;
  *) echo "FAIL: the proposal is missing: $result" >&2; exit 1 ;;
esac
