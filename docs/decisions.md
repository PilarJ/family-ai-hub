# Decisions

As of 2026-12-28.

## Versions and architectures

| Component | Version | Digest / checksum | License | arm64 | amd64 |
|---|---|---|---|---|---|
| Go | 1.27.5 (`golang:1.27.5-alpine3.25`) | `sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa` | BSD-3 | yes | yes |
| Runtime base | `alpine:3.25` | `sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e` | various (see the license list) | yes | yes |
| PostgreSQL | 18.7 (`postgres:18.7-alpine3.25`) | `sha256:8b91ad9fee480dd9c050dd82285299bd6922db2a7cf19afb00fdb936ec561ce5` | PostgreSQL | yes | yes |
| cloudflared | 2026.12.2 | `sha256:1984c699f48667554b8249e4f4953bf3d217ec20a9f6974a3770fb79712087e4` | Apache-2.0 | yes | yes |
| MCP Go SDK | 1.9.1 | `go.sum` | see `THIRD_PARTY_LICENSES` | – | – |
| pgx | 5.14.1 | `go.sum` | MIT | – | – |
| age | 1.4.0 | `go.sum` | BSD-3 | – | – |
| go-oidc | 3.22.0 | `go.sum` | Apache-2.0 | – | – |

## Architectural decisions

1. **The Hub is its own OAuth authorization server.** MCP clients need registration (DCR or CIMD), which common identity providers do not offer. Signing in a person is delegated to an external OIDC provider, or to the built-in password provider. Risk: our own security-sensitive code. Tests and independent review counter it.
2. **Opaque tokens instead of JWT, no authorization cache.** Every request reads the current permissions. Revocation takes effect immediately, at the cost of one indexed query.
3. **Stateless MCP with JSON responses.** An open session holds no permissions, and clients do not mind a server restart. The server sends no unsolicited notifications; a client asks for the task state.
4. **The public listener is a separate container.** A second port in the same process would be reachable from the tunnel network together with the private one.
5. **The applier is separate from the proposal.** The process with Claude Code cannot write the configuration, and the process that writes has no Claude Code. In HA these are two separate apps.
6. **A separate HA app instead of extending Claude Terminal Pro.** Its `init_commands` run a process as root without supervision, and the CLI is installed in an unpinned version. The existing add-on stays unchanged. Installing new apps is the owner's decision.
7. **HA as an MCP client uses a pre-registered OAuth client.** The `mcp` integration in HA 2026.12.2 supports neither DCR nor CIMD.
8. **Attachments are in PostgreSQL.** Up to 5 MiB this is acceptable, and the backup is consistent without coordinating two stores.
9. **Search handles Czech in the application** (normalization, stop words, a light stemmer) and stores a `tsvector`. It needs no database extension.
10. **The `voice` space is a view of family records**, not a copy. Removing the flag therefore takes effect immediately.
11. **The company is a second instance of the same code** with its own database, secret keys and network. A family token does not exist in it.
12. **The company has its own worker on the same kind of queue** (M5). The same tables, the same `/v1/work/*` protocol and the same client loop as for family nodes, only over the company database; no second queue mechanism was created. The single task type `work.invoice_summary` has its own registry, so that the family interfaces neither offer nor accept it. The worker token is created in a Compose volume (not in `secrets/`), because this way start, update, rollback and restoring an older backup work without another step in `./hub`, and the token does not need to be backed up.
13. **OpenClaw, Hindsight and ContextForge are not included.** No need for them was demonstrated for the required features.
14. **`detail_path` points only where the detail really is.** The private interface returns the web page `/tasks/{id}`, the company one `/v1/tasks/{id}`. The public interface (tunnel) has only MCP and sign-in, and deliberately exposes neither a task page nor task REST. It therefore omits the field and refers to the `task_get` tool.

15. **Setup in the browser without access to Docker.** A web application with access to the Docker socket would turn a sign-in bug into control of the whole computer. That is why `ha-adapter`, `public` and `cloudflared` run all the time and watch files in `settings/`. `cloudflared` runs `hubd tunnel` from the Hub image with a binary copied from the pinned image (same digest); the same service restarts it when the token changes and stops it when it is turned off.

16. **`settings/` is untrusted input for the host.** The `api` and `ha-adapter` containers write it, but
    scripts on the host also read and change it, on Linux sometimes as root. A check "it is not a link"
    followed by opening the file would be a race while `api` is running. So the host opens no file in the
    directory: a script does it in a one-off container under the services' user, with a read-only system,
    no network and only `settings/` (`SX_SCRIPT` in `scripts/hub.d/settings.sh`). A link has nowhere to
    lead there. `api` has each subdirectory as its own mount, so that it cannot replace it with a link
    that Docker would follow on the host when starting another service. That is why the simulator mounts
    the `settings/ha` directory, not a single file.
    **Only the adapter holds the Home Assistant token:** `api` does not have the `settings/ha` folder
    mounted. It passes the address and token to the adapter once over an internal interface protected by
    a key; the adapter verifies and stores them, and it neither hands out the stored token nor sends it to
    another address. Password confirmation and the audit stay in the web application.

17. **Updates are run by a helper on the host, not by the web.** The web only writes down the request (action and version).
    The helper verifies the signature with a tool from the installed image before it runs anything from
    the downloaded bundle, and uses the same path as `./hub update`.
18. **Confirming an operation and operating are two things.** Before confirmation, everything that can be checked
    without user writes is checked: the required services come up and the port can be taken; otherwise both
    data and version are rolled back. After confirmation nothing is rolled back any more (it would discard
    writes), but until the Hub really serves, the command does not end successfully and the helper does not
    report the update as successful. The scheduler started for the trial gets an interval that never occurs
    (`compose/verify.yaml`), so that no backup is made of a state that may still be discarded. The state
    snapshot for a rollback is taken only after the services that write are stopped.
