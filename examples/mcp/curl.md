# Examples with curl

Issue a personal token in the web administration, under **Connections**. It is valid only on the private listener. Do not store it in your shell history.

```bash
export HUB=http://127.0.0.1:8480
read -rs FAMILY_HUB_TOKEN; export FAMILY_HUB_TOKEN
auth() { printf 'header = "Authorization: Bearer %s"\n' "$FAMILY_HUB_TOKEN"; }
hub() { auth | curl -sS -K - "$@"; }   # the token does not appear in the process list
```

## REST

```bash
hub "$HUB/v1/me"

hub -H 'Content-Type: application/json' \
  -d '{"space":"family","text":"We are going on a trip on Saturday."}' "$HUB/v1/memories"

hub --get --data-urlencode 'q=trip' -d limit=5 "$HUB/v1/memories"

hub -X PATCH -H 'Content-Type: application/json' \
  -d '{"version":1,"text":"The trip is on Sunday."}' "$HUB/v1/memories/$MEMORY_ID"

hub -H 'Content-Type: image/jpeg' --data-binary @foto.jpg \
  "$HUB/v1/memories/$MEMORY_ID/attachments?filename=foto.jpg"

# 202 for a new task, 200 with the same ID when repeated
hub -i -H 'Content-Type: application/json' \
  -d '{"type":"ha.propose_change","space":"home","instruction":"Propose a change to the water heating.","idempotency_key":"demo-boiler-001"}' \
  "$HUB/v1/tasks"

hub "$HUB/v1/tasks/$TASK_ID"
hub "$HUB/v1/tasks/$TASK_ID/events"
hub "$HUB/v1/home/entities"
hub -o export.jsonl "$HUB/v1/export"
```

## MCP

The server is stateless; `tools/call` can be sent without prior initialization.

```bash
hub -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}' "$HUB/mcp"

hub -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"memory_search","arguments":{"query":"trip"}}}' \
  "$HUB/mcp"
```

## Claude Code

Copy `.mcp.json` into the root of your project and set the variables `FAMILY_HUB_URL` (only if it differs from the default) and `FAMILY_HUB_TOKEN` in the environment you start Claude Code from. The file contains no key. Add the content of `CLAUDE.md` to your project instructions. With your own local CA, add `NODE_EXTRA_CA_CERTS=/path/to/ca.crt`.
