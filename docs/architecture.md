# Architecture and module contract

The source of truth for the interfaces between modules. Types are defined in `internal/domain`, the schema in `internal/db/migrations`.

## Processes

One binary `hubd`; each mode is a separate process with its own credentials.

| Service (Compose) | Command | Networks | Credentials |
|---|---|---|---|
| `postgres` | – | db | schema owner password |
| `migrate` (one-off) | `hubd migrate` | db | schema owner, password of the `hub_app` role |
| `api` | `hubd serve --listener private` :8080 | db, ha, host, gw, panel | `hub_app`, Hub secret key, shared adapter key |
| `panel-gate` (profile `panel`) | `hubd panel-gate` :8474 (TLS), health on 127.0.0.1:8475; the only port in the home network | panel | none; only its own key and certificate (volume `panel-tls`), writes the public part to `panel-cert` |
| `public` | `hubd serve --listener public` :8081, network alias `hub`; answers 404 while remote access is off | db, edge | `hub_app`, Hub secret key |
| `cloudflared` | `hubd tunnel` :9101 over the pinned cloudflared binary; waits without a token | edge | tunnel token from `settings/tunnel/` |
| `worker` | `hubd worker` | host | node token (queue home, propose) |
| `applier` | `hubd applier` | host | node token (queue home, apply), write access to the target |
| `ha-adapter` | `hubd ha-adapter` :8090; without settings it is healthy and answers reads with "not connected" | ha, host | HA address and token in `settings/ha/` (the only service that writes and reads them), shared adapter key |
| `ha-sim` (demo) | `hubd ha-sim` :8123 | ha | test token |
| `scheduler` | regular encrypted backups (`compose/backup.sh loop`) | db | schema owner, public backup key; reads `env` and the secrets for the backup |
| `ops` (profile `ops`, one-off) | maintenance called from `./hub` (backup, restore, `hubd tls`, `hubd backup keygen`) | db | same as `scheduler` |
| `demo-init` (demo, one-off) | fills an empty demo target with sample configuration and sets permissions | none | none |
| `gateway-key` (one-off) | creates the shared gateway key in the `gateway-key` volume if missing | none | none |
| `gateway` (profile `mcp`) | `hubd gateway`: the only path to third-party MCP servers; `api` and `public` call it over the `gw` network | gw, egress, app networks | gateway key; receives a server's secrets only with a call |
| `egress` (profile `mcp`) | `hubd egress`: outbound proxy of local apps with rules from `apps/rules` | egress, app networks | proxy rules and keys |
| `work-*` (profile `work`) | `hubd serve --listener work` :8082, its own `work-postgres`, `work-migrate`, `work-scheduler`, `work-adapter` | work-db, work | completely separate |
| `work-worker` (profile `work`) | `hubd work-worker`: the company database queue, invoice summary only | work | `work_node_token`, adapter key |
| `work-token` (profile `work`, one-off) | creates `work_node_token` in the `work-node` volume if missing | none | none |

`hubd tls --out DIR --hosts a,b` creates a local CA and a server certificate when production listens beyond this computer and has no certificate of its own. There are deliberately as few networks as possible, because Docker assigns each one its own address range from a limited pool.

Outside Compose run `hubd studio --config FILE` (natively on a Mac Studio, `docs/mac-studio.md`) and two HA apps (`docs/home-assistant.md`).

**The panel gate** (`internal/panelgate`) only forwards: a fixed list of methods and paths of the integration (others get 404 without asking the Hub, ids must be UUIDs), of the headers only `Authorization`, `Accept`, `Content-Type`, a body of up to 64 KiB, and back only the status, type and body. It marks every request with the `X-Familyhub-Gate` header (a mark sent by the client is dropped); `api` accepts such a request only on `/v1/` (not `/v1/work/`), only with a personal token of an account with the `panel` profile and only while the gate is turned on. The mark only narrows rights, so it needs no secret. The choice is `panel` in `settings/shared/parts.json`; the web writes it and asks the helper (`action: panel`), and `scripts/hub.d/panel.sh` starts or removes the container. The service is not in `HUB_PROFILES`, so starting the Hub does not fail on a taken port. `HUB_PANEL_BIND` (set by `./hub`) is `0.0.0.0`, or the home address if the computer also has a public one. The gate's connection to `api` inside the `panel` network does not verify the certificate of `api`.

The public listener is a separate container, so from the `edge` network there is no path to the private listener, the database, HA or the workers. Neither `worker` nor `applier` has access to the database, they talk only to `/v1/work/*`.

## Setup from the browser

The installation owner configures Home Assistant and remote access on the `/settings` page of the private listener. The web has no access to Docker and must not have it, so the affected services run all the time and are controlled by files. The only source of these values is the folder `$ENV_DIR/settings` (0700, owned by HUB_UID), `/settings` in containers: `api` writes `shared/`, `tunnel/` and `host/`, `ha-adapter` writes `ha/`, the others only read. `./hub` writes the same files.

The folder is divided into subfolders (0700) and each service gets only those it needs, always at the same path. `api` does not have the `ha/` folder mounted at all, so it cannot read the Home Assistant token even if compromised. A test over `compose.yaml` (`cmd/hubd/compose_test.go`) guards this division. An unmounted sibling subfolder is not an error.

The tunnel token is not separated like this: `tunnel/` is a folder `api` writes into, so it can also read the token from it. The owner enters the token in the web and `api` shares no network with `cloudflared` (and should not), so it has no way to hand it over other than a file.

| File | Content | Read by |
|---|---|---|
| `shared/tunnel.json` | `{"public_url":"https://hub.example.cz","enabled":true}`; missing = off | `public`, `cloudflared` |
| `shared/entities.json` | selected entities | `public`, `ha-adapter` |
| `shared/public_check.json` | the address whose confirmation the web is waiting for | `public` |
| `ha/ha.json` | `{"url":"http://192.168.1.10:8123","token":"…"}` (0600); missing = not connected. Without `token` (older layout) `ha/ha_token` applies | `ha-adapter` |
| `ha/ha_token` | a copy of the Home Assistant token (0600) for the simulator and older releases | `ha-adapter`, in the demo `ha-sim` (the whole `ha/` directory) |
| `tunnel/tunnel_token` | tunnel token (0600) | `cloudflared` |
| `shared/parts.json` | enabled parts of the Hub | `public` |
| `host/*.json` | exchange with the update helper | only `api` and the helper on the host |

There is nothing secret in `shared/`; the `public` service therefore has no readable token.

- Writing: a temporary file in the same folder, fsync, rename, fsync of the folder. The HA address and token change with a single rename of `ha.json`, so a reader always sees the old or the new pair; writes run one at a time. That is the only moment of commit: the `ha_token` copy is prepared before it, so a full disk changes nothing. If only moving it fails, the web reports that the change applies and the copy does not match yet, and the adapter fixes it itself (it tries every 3 s, also after a change from `./hub`). Disconnecting deletes the copy first and `ha.json` last.
- Readers look every 3 s and pick up changes without a restart. A damaged file does not change the last working state; it is reported in the log and on the page.
- Tokens are write-only from the web. They are not in the page, log, audit, error or process arguments.
- Turning on remote access and replacing the token require the owner's password again (with the same lockout as sign-in). An account without a password (signing in only through an external provider) needs instead a session from the last 5 minutes for which the provider confirmed a fresh sign-in in `auth_time`. The link **Sign in again** sends `prompt=login` and `max_age=0`, so `auth_time` is mandatory under OIDC. If it is missing or older, the session does not count as fresh and the page explains it; with such a provider, remote access is turned on with `./hub tunnel enable`. Turning on and changing the address complete only after the running public service confirms it. `api` and `public` therefore share no network for calls: `api` writes the address being tried with a random number into `shared/public_check.json`, `public` builds a handler for it itself, passes the same checks as `check_public` in `./hub` (and verifies the database) and writes the result with the same number into the `public-status` volume, which `api` has read-only. `api` waits at most 15 s and only then writes the token and `tunnel.json`; without an answer or on failure nothing is turned on. The address being tried turns nothing on (`cloudflared` reads only `tunnel.json`), `api` deletes it afterwards, and a forgotten one is no longer valid after a minute.
- Tunnel status: `hubd tunnel` offers it on `GET :9101/status` (network `edge`) and writes it every 3 s into the `tunnel-status` volume, which `api` has read-only. So `api` learns the status without joining the `edge` network. A status older than 15 s is ignored. The image has `/tunnel-status` with mode 1777, which a new volume takes over; services run as the installation's user.
- For the pages the adapter has (adapter key) `GET`, `PUT` and `DELETE /v1/connection`, `POST /v1/test` and `GET /v1/entities`. `GET` returns only the address, `connected` and `broken`, never the token. `PUT` receives the address and token once, verifies and stores them itself. Neither testing nor storing follows redirects, and the stored token is sent only to the address it was stored for; the adapter enforces this, because `api` is considered attackable. When the adapter does not answer, the page says so and nothing changes. Password confirmation and audit stay in the web; the password is asked for with every entered token.
- The demo does not allow turning on remote access: the web refuses it, `hubd tunnel` does not run and the public listener answers 404.

### Updates and parts of the Hub

- The web installs and runs nothing. It writes the request into `settings/host/` (`update.json` = manual or automatic and a time window, `request.json` = one request valid for 10 minutes, `parts.json` = the company part) and reads `status.json`, written by the helper on the host (`./hub update-agent`). Only `api` sees `host/`.
- `status.json` is untrusted input: at most 64 KiB, an unknown state is shown as unknown, invalid versions, addresses and times are dropped, texts are truncated. The helper counts as not running when it has not reported for 10 minutes (an hour during an operation).
- Installing a version requires the owner's password or a fresh external sign-in, like remote access. Turning on automatic updates requires the same confirmation, because installation then happens without a person present. Turning them off and changing the time window do not.
- Company part: the web shows what runs on the host (`company` in `status.json`, at most 10 minutes old, otherwise `host/parts.json`), no matter who turned it on.
- `shared/parts.json` (`home`, `studio`, `company`, `mcp`) says which parts are turned on. A turned-off part disappears from navigation, pages, MCP tools and `/v1/me`, no tasks can be created in it and the household cannot be read; data stays and permission checks do not change. Until the owner chooses, what is in use is on; a new installation has nothing on.

## Local apps

Go decides (`hubd apps render|plan|report`, package `internal/apps`), the shell on the host (`scripts/hub.d/apps.sh`, `mcp.sh`) only runs fixed Docker commands. The helper compares the actual state with the desired one on every run and after start, update, rollback and restore; `./hub apps on|off|sync` does the same under the environment lock. Each app has its own project `familyhub-<env>-app-<slug>`, its own internal network and volumes labeled with the server id. It does not run without a healthy gateway or over the disk limit. The host opens no files in `settings/`, only one-off containers read them. A description for the owner: [mcp-servers.md](mcp-servers.md).

## Modules and ownership

| Package | Content | Implements |
|---|---|---|
| `internal/domain` | types, rules, interfaces | – |
| `internal/db`, `audit`, `config`, `ui` | foundation | – |
| `internal/identity` | accounts, spaces, invitations, tokens, sessions | `Authenticator`, `Accounts`, `Sessions` |
| `internal/oauth` | OAuth 2.1 AS, OIDC sign-in, consent | http.Handler |
| `internal/czech` | normalization, stop words, light stemmer | – |
| `internal/memory` | notes, sharing, attachments, export | `Memories` |
| `internal/tasks` | queue, proposals, approvals, nodes | `Tasks`, `WorkQueue`, `NodeAdmin` |
| `internal/home` | adapter client, periodic refresh, adapter, HA simulator | `Home` |
| `internal/settings` | settings files: writing, reading, periodic watching | – |
| `internal/tunnel` | supervision of cloudflared | – |
| `internal/httpapi` | REST, worker API, errors, middleware, listener assembly | – |
| `internal/mcpapi` | MCP tools | – |
| `internal/web` | administration and approval in the browser | – |
| `internal/worker` | queue client, simulator, applier, HA bridge | – |
| `internal/studio` | code worker, local inference | – |
| `internal/work` | company adapter and tool | – |
| `internal/backup` | backup and restore | – |
| `cmd/hubd` | commands in `cmd_*.go`, registration into `commands` in `init` | – |
| `cmd/hubtest` | acceptance and measurement over a running installation | – |

### Constructors

```go
identity.New(pool *pgxpool.Pool) *identity.Service              // Authenticator, Accounts, Sessions
identity.HashToken(token string) []byte                         // SHA-256
identity.NewToken(prefix string) string                         // prefix + 32 random bytes base64url
oauth.New(oauth.Config{Pool, Identity, Audience, BaseURL, OIDC *oauth.OIDCConfig, SecureCookies bool, WorkRealm bool, Demo bool}) (*oauth.Server, error)
(*oauth.Server).Routes(mux *http.ServeMux)                      // /.well-known/*, /oauth/*
(*oauth.Server).SessionToken(r *http.Request) string            // value of the session cookie
(*oauth.Server).SetSession(w, token string, secure bool); (*oauth.Server).ClearSession(w, secure bool)
memory.New(pool) *memory.Service
tasks.New(tasks.Config{Pool, SecretKey []byte, Demo bool}) *tasks.Service
home.NewService(home.ServiceConfig{Pool, AdapterURL, AdapterKey, Entities []home.Entity, Demo bool}) *home.Service
home.LoadEntities(path string) ([]home.Entity, error)           // JSON
mcpapi.New(mcpapi.Config{Version, Memories, Tasks, Home, WorkInvoices mcpapi.InvoiceSummarizer, Demo}) http.Handler  // identity from domain.IdentityFrom(ctx)
web.New(web.Config{Accounts, Sessions, Memories, Tasks, Nodes, Home, Pool, SecureCookies, Demo, Version}) *web.UI
(*web.UI).Routes(mux *http.ServeMux)
httpapi.NewPrivate(httpapi.Deps) http.Handler; httpapi.NewPublic(httpapi.Deps) http.Handler; httpapi.NewWork(httpapi.Deps) http.Handler
```

`InvoiceSummarizer`: `Summary(ctx, asOf time.Time) (work.Summary, error)`; defined by `internal/work`.

## HTTP

Private listener: `/mcp`, `/v1/*`, `/v1/work/*`, `/oauth/*`, `/.well-known/*`, UI (`/`, `/login`, `/logout`, `/invite/{token}`, `/memories…`, `/tasks…`, `/approve/{token}`, `/home`, `/connections`, `/admin…`, `/settings…` only for the installation owner), `/static/`, `/healthz` (process), `/readyz` (database and schema), `/metrics` (requires the bearer `HUB_METRICS_TOKEN`).
Public listener: only `/mcp`, `/oauth/*`, `/.well-known/oauth-*`, `/.well-known/openid-configuration`, `/static/style.css`. Everything else is 404. Health through `hubd healthcheck` on loopback :8091.
Company listener: `/mcp`, `/v1/me`, `/v1/work-invoices/summary`, `/v1/tasks`, `/v1/tasks/{id}`, `/v1/work/*`, OAuth, sign-in, `/healthz`, `/readyz`. The same identity code over a different database.

Bearer in `Authorization` for `/mcp` and `/v1`. The `hub_session` cookie (company listener `hub_work_session`, likewise `hub_oidc`; with HTTPS always with `__Host-` and no fallback name) only for the UI and OAuth consent. REST error: `{"error":{"code","message","correlation_id"}}`. MCP tool error: `isError` and the same code in the text and in the structured form. `X-Correlation-ID` is generated by the server.

MCP runs statelessly (`Stateless`, `JSONResponse`). Every tool call is checked separately against the database, there is no authorization cache. Revocation therefore takes effect immediately, even in an open client session.

### Search as you type on the web

The field in the header (`internal/web/search.go`, `internal/ui/static/search.js`) uses `search.Find` like `GET /v1/search`, but over its own paths `GET|POST /search` and `POST /search/save` with the browser session: REST deliberately does not accept cookies. The query goes only in the POST body, so it is not in the address, browser history, operational log or audit. The script sends `Accept: application/json`, without the script the same paths return pages. Only pages with the field have `script-src 'self'; connect-src 'self'` in CSP; the public listener exposes neither the script nor the paths. **Save as a private note** calls `Memories.Save` without a space.

Known limitation: search time grows with the amount of text the caller may see. Measured: 10,000 ordinary notes p95 around 30 ms, 10,000 very long ones on a loaded machine up to 1 s.

## Confirming changes of sign-in and rights

A browser session alone is not enough (stolen or forgotten). The owner's password, or for an account without a password a sign-in at the external provider from the last 5 minutes, is required for: creating an account, the first invitation from the web, blocking and restoring, roles, allowed tools, a new personal token, OAuth consent (access for an application), installing a version, turning on automatic updates, remote access and saving a new Home Assistant address or token (not the selection of readable items). Wrong passwords count toward the same account pause as wrong sign-ins.

- Only for OAuth consent it also holds for an account with a password that a session signed in during the last 5 minutes is confirmed; whoever has just signed in to connect an application does not enter the password again. The time of sign-in counts, not of last activity.
- The web does not create a recovery link for an account that already signs in (one's own or another's), only a first invitation. You change your own password knowing the old one (on **Connections**, Connections), otherwise with `./hub invite`.
- Changing the password signs out other browsers; applications and tokens stay.
- An external account is linked only through an invitation; the web cannot change it otherwise.
- An account without a password at a provider that does not send `auth_time` cannot make such changes in the web, including allowing an application.

## OAuth

- Issuer = base URL of the listener without a path, `resource` = `<base>/mcp`. Metadata at `/.well-known/oauth-protected-resource/mcp` and also without the suffix.
- Registration: DCR (`/oauth/register`), CIMD (`client_id` as an HTTPS URL, protected against SSRF) and a pre-registered client with a secret (`hubd admin oauth-client create`) for the HA `mcp` integration.
- PKCE S256 is mandatory. `iss` in the authorization response. `resource` is optional (HA does not send it); when given, it must match. Unknown parameters are ignored.
- Allowed redirects: HTTPS hosts from `HUB_OAUTH_REDIRECT_HOSTS` (default `claude.ai,claude.com,chatgpt.com,my.home-assistant.io`), loopback with any port. For a pre-registered client the exact URI.
- Access token 1 h, refresh token 60 days with rotation. Within 30 s the same refresh token may be used once more; this invalidates the previously issued descendant. Any further use, including use of the invalidated descendant, revokes the connection.
- Consent is a POST from a session on the same listener, and shows the client, the redirect host, the account and the spaces.
- Identity provider: built in (`issuer = "local"`, argon2id password) or external OIDC. Mapping through `identity_links(issuer, subject)`. An unknown subject gets no account; it is linked only through a valid invitation.
- Wrong passwords are counted and locked separately for the public and the private listener. An invitation for an account that already has a sign-in is a recovery: it revokes all connections and removes the old password and external links.

## Tasks

`internal/domain/task.go` defines the state machine, `work.go` the worker protocol.

- A code project has its own permission (`project_grants`): creating, claiming work and reading the result require a valid grant to the requester (`hubd admin project grant|revoke|list`). Nothing is granted implicitly, not even to the installation owner. An unknown and a not granted project return the same error.
- Claim does not hand out a task whose requester is disabled, revoked, has no write access to the space or no granted project; such a task goes to `cancelled`. A deployment in progress (`applying`) is not blocked by this.
- Claim: `FOR UPDATE SKIP LOCKED`, a short transaction. A node gets only tasks of its queue, operation and project. A node with `engine=cloud` only from spaces with consent. A task waiting because of that has a `state_note`.
- Claim for `apply` verifies the approval again in the same transaction: not consumed, not expired, the fingerprint matches the last open proposal, the approver is active and still `home_admin`. Then it consumes it. An invalid approval does not deploy the task and returns it for a new approval.
- The applier confirms the first write by calling `POST /v1/work/{id}/start` after the backup. The Hub verifies the approval and permissions again; after a refusal (`approval_invalid`) nothing is written and the task returns for a new decision (`not_started`, even on the first claim). A partly written change is completed or reverted without this query.
- Upgrade order: the Hub first, then the appliers. An older applier keeps running with a new Hub, but verifies approval only at claim. A new applier with an older Hub writes nothing and the task ends as `rollback_required` after `MaxApplyAttempts`.
- A heartbeat with the phase `cli_started` / `cli_finished` writes `Claude Code started` / `Claude Code finished` (in a Czech installation the Czech texts) into the history, once per run.
- Lease expiry during `applying`: the task stays `applying`, the next applier gets `reconcile=true`. After `MaxApplyAttempts` it goes to `rollback_required`. At claim the applier reloads only domains with a confirmed mismatch, and only when it started writing itself and has a verified backup. Without that it only asks what HA is running with: a confirmed change is `applied`, a confirmed mismatch is `rollback_required` (writing started, or it is a takeover and the backup is missing or damaged), otherwise `base_changed`. After a started write without a usable backup a new deployment is never begun; when the HA state cannot be determined, it submits no result and neither reloads nor reverts anything.
- The diff shown to a person for a proposal to approve is computed by the server from the file contents.
- An HA change the applier must not deploy (target outside the list, forbidden area) arrives as `completed` with `manual_deploy` (reason) and `diff`, without files. The task ends in the final state `manual_deploy_required` (proposal ready, NOT DEPLOYED): no proposal or approval is created. It is a separate state because `verified` for `ha.propose_change` means deployed and verified.
- The company realm (`tasks.Config.WorkRealm`) has its own registry `domain.WorkTaskTypes` with the single type `work.invoice_summary` (queue `work`), the family realm `domain.TaskTypes`. Creating and handing out work follow the realm. A node of kind `work` may only use the queue `work` and no other node may have it. Creating, reading and claiming require `Identity.CanReadWork` (role `work_reader` and the tool `work_invoice_summary`).
- Demo: a task and its result carry a permanent flag. The markers `[demo:invalid]`, `[demo:apply-fail]`, `[demo:rollback-fail]`, `[demo:slow]` in the request control the simulator and work only in demo mode.

## Configuration (`HUB_*` variables, each also with the `_FILE` suffix)

| Variable | Service | Meaning |
|---|---|---|
| `HUB_DATABASE_URL` | api, public, work | without password; the password is in `HUB_APP_DB_PASSWORD` |
| `HUB_OWNER_DATABASE_URL` | migrate, backup | without password; the password is in `HUB_OWNER_DB_PASSWORD` |
| `HUB_APPS_DATA_LIMIT_MB` | helper (installation `env`) | disk limit of one local app, default 1024 |
| `HUB_APPS_FREE_RESERVE_MB` | helper (installation `env`) | free space that must remain on the Docker disk when pulling an app image, default 5120 |
| `HUB_SECRET_KEY` | api, public | 32 bytes base64, signing of links |
| `HUB_BASE_URL` | api | e.g. `http://127.0.0.1:8480` |
| `HUB_SETTINGS_DIR` | api, public, ha-adapter, cloudflared | settings folder, `/settings`; the public address is in `shared/tunnel.json` |
| `HUB_TUNNEL_STATUS_FILE` | api, cloudflared | file with the tunnel status in the `tunnel-status` volume |
| `HUB_PUBLIC_STATUS_FILE` | api, public | confirmation of the public service in the `public-status` volume |
| `HUB_PANEL_CERT_FILE` | api | public part of the gate certificate in the `panel-cert` volume (for the fingerprint on the dashboard page) |
| `HUB_PANEL_BIND`, `HUB_PANEL_PORT` | compose (installation `env`) | where the gate is published; default 127.0.0.1 and 8474, the address is set by `./hub` |
| `HUB_GATE_UPSTREAM`, `HUB_GATE_UPSTREAM_TLS`, `HUB_GATE_TLS_DIR`, `HUB_GATE_PUBLIC_CERT_FILE` | panel-gate | address of `api` (default `http://api:8080`, with TLS `https`), key folder, file of the public part |
| `HUB_CLOUDFLARED_BIN` | cloudflared | default `cloudflared` |
| `HUB_LISTEN` | serve, adapters | listen address |
| `HUB_TLS_CERT_FILE`, `HUB_TLS_KEY_FILE` | api | optional TLS in the network |
| `HUB_TIMEZONE` | all | default `Europe/Prague` |
| `HUB_DEMO` | all | `true` in the demo |
| `HUB_DB_MAX_CONNS` | api | default 10 |
| `HUB_OIDC_ISSUER`, `_CLIENT_ID`, `_CLIENT_SECRET`, `_NAME` | api, public | external provider |
| `HUB_OAUTH_REDIRECT_HOSTS` | api, public | allowed hosts |
| `HUB_METRICS_TOKEN` | api, worker | reading `/metrics` |
| `HUB_ADAPTER_URL`, `HUB_ADAPTER_KEY` | api, ha-adapter | internal calls, the public process does not have them |
| `HUB_GATEWAY_URL`, `HUB_GATEWAY_KEY` | api, public (the key also gateway) | gateway to third-party MCP servers; without them the feature is off |
| `HUB_HOME_REFRESH` | api, public | how often the private process stores the household state for the public interface (default 30 s); the public process only reads from the database and marks a value as stale after three times that period |
| `HUB_HA_TOKEN` | ha-sim | test token |
| `HUB_WORK_INVOICES_FILE` | work-adapter | optional other test data |
| `HUB_WORK_NODE_TOKEN_PATH` | work-migrate | file with the token under which the company node is registered; only in the database `hub` (not in `hub_restore` during a restore), if missing nothing happens |
| `HUB_API_URL`, `HUB_NODE_TOKEN` | worker, applier, bridge | queue |
| `HUB_TARGET_DIR`, `HUB_BACKUP_DIR` | worker (ro), applier (rw) | target files |
| `HUB_WORKER_MODE` | worker | `simulator` (demo only) or `ha-bridge`; default by `HUB_DEMO` |
| `HUB_VERIFIER` | applier | `demo` (demo only) or `ha`; default by `HUB_DEMO` |
| `HUB_HA_URL`, `HUB_HA_TOKEN` | applier | Core API; the token falls back to `SUPERVISOR_TOKEN` |
| `HUB_ALLOWED_FILES`, `HUB_DENY_KEYWORDS` | worker, applier | allowed files and additional forbidden words |
| `HUB_AUTO_APPLY_ENTITIES` | worker, applier, bridge | exact `entity_id`s for automatic deployment; empty = nothing is deployed (the demo has its own made-up devices) |
| `HUB_SIM_CONFIG_DIR` | ha-sim | optional folder from which the HA simulator loads automations and scripts |
| `HUB_SIM_BATTERY` | ha-sim | a different battery charge value, so that acceptance can tell two simulators apart |
| `HUB_SIM_IGNORE_RELOAD` | ha-sim | `true`: reload returns success but loads nothing (test of deployment confirmation) |
| `CLAUDE_CODE_OAUTH_TOKEN` | bridge | Claude Code sign-in (without the `HUB_` prefix) |
| `HUB_CLAUDE_BIN`, `_MODEL`, `_MAX_TURNS`, `_MAX_BUDGET_USD`, `_TIMEOUT` | bridge | default `claude`, the account's model, 25, 1, 10m |
| `HUB_CLAUDE_RUN_AS` | bridge | `uid:gid` of the CLI process; mandatory if the bridge runs as root |
| `HUB_WORK_DIR` | bridge | where working copies are created, default the system temp |
| `HUB_OPTIONS_FILE` | worker, applier | HA app options (`/data/options.json`) |

## Outbound connections (gateway and egress)

- Names are dialed over IPv4 only. A home device with a global IPv6 would otherwise look like a server on the internet. An IPv6 address is reachable only when written directly and allowed by the owner.
- A remaining case: the router's own public IPv4 counts as the internet, so through hairpin NAT whatever the router itself provides or forwards on it is reachable.
- Hiding credentials in a third-party server's responses is a safety net against a server bug, not a guarantee against a hostile server: it knows the value and can encode it any way it likes.
- Responses of a third-party server are limited in length, number of values, depth and the total number of operations in progress in the gateway (12, at most 4 per server). A slot is taken before the operation starts: a shortage is reported as "busy" and nothing is sent.
- Egress judges the actually connected address by the same rule when establishing and when checking open tunnels: the internet is only a public IPv4; IPv6 and a local address need a local network entry.

### Calendar synchronization

The family calendar (CalDAV, ICS subscription, Google) is downloaded and written by `api`, not by the gateway: it needs the database and the file key with which the account credentials are encrypted. It dials only the addresses of accounts adult members entered, through the same address rule as the gateway (`internal/netguard`); only the owner can allow a server in the home network, on an account of their own. A change of an event leaves a row in `cal_changes`, whichever process made it; the loop in `api` looks for them every few seconds. The public service does not read the account credentials and does not synchronize. In the `host` network `api` already has a way out because of the published port.

## Code conventions

Go 1.27, standard library preferred, no dependencies beyond those in `go.mod`. Comments in English and only where they explain a reason. User-facing texts are written in Czech, with diacritics, and translated to English in `internal/i18n` (the Czech text is the key) and, for `./hub`, in `scripts/i18n/en.tsv`. Errors through `domain.Err*`. Parameterized SQL. No note text, task request or token in the log or audit. Tests against a real PostgreSQL through `internal/db/dbtest`.
