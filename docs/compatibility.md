# Client compatibility

As of 2026-12-28. Values: **verified**, **failed**, **simulated**, **unsupported**, **not performed**. Vendor documentation is not evidence, so it has its own column.

| Client | Version | Account | Mode | Read | Write | Task lookup | What the documentation says | Reason for the status |
|---|---|---|---|---|---|---|---|---|
| MCP Go SDK 1.9.1 (test client) | 1.9.1 | two fictitious | HTTP, OAuth and personal token | verified | verified | verified | – | automated tests A02–A06 |
| ChatGPT dot (iPhone) | not determined | – | chat, call | not performed | not performed | not performed | custom MCP in Dot is not explicitly confirmed | no public address and no access to a phone |
| ChatGPT (iPhone) | not determined | – | chat | not performed | not performed | not performed | sources disagree on plans; custom MCP is certain on the web for Business, Enterprise and Edu | same |
| ChatGPT (iPhone) | not determined | – | voice | not performed | not performed | not performed | a write is approved on screen | same |
| Claude (iPhone) | not determined | – | chat | not performed | not performed | not performed | supported, one connector on the free plan | same |
| Claude (iPhone) | not determined | – | voice | not performed | not performed | not performed | supported, including Czech | same |
| Grok (iPhone) | not determined | – | chat, voice | not performed | not performed | not performed | custom MCP on the web; iPhone, voice and OAuth registration not determined | same |
| Claude Code (Mac) | 2.1.358 | two fictitious | CLI, personal token | verified | verified | verified | supported | manual run on 2026-12-28: write, lookup in a new session, the second account saw nothing |
| Claude Code (Mac) | 2.1.358 | – | CLI, OAuth sign-in | not performed | not performed | not performed | supported | needs consent in a browser; the OAuth flow was verified by the test client |
| HA Assist | Core 2026.12.2 | microphone | MCP client | not performed | unsupported on purpose | unsupported on purpose | the `mcp` integration can do OAuth with a pre-registered client | waiting for a public address or a trusted certificate |

## Instructions shown in the web administration

Checked on 2026-12-29 only by reading the official documentation, without signing in and without a live test.

| Where in the administration | What was checked | Source |
|---|---|---|
| Remote access, steps in Cloudflare | Networking > Tunnels, Create a tunnel, Create Tunnel; Routes tab, Add route > Published application, Service URL | https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/get-started/create-remote-tunnel/ |
| Remote access, connecting Claude | claude.ai/customize/connectors, Add > Add custom connector, Continue, Add, Connect; limit of the free plan | https://claude.com/docs/connectors/custom/remote-mcp, https://support.claude.com/en/articles/11175166-get-started-with-custom-connectors-using-remote-mcp |
| Token page, Claude Code | `claude mcp add --transport http --scope user … --header`, `claude mcp list` (✔ Connected), `claude mcp remove` | https://code.claude.com/docs/en/mcp |

These pages describe the use of a connector in the mobile app only in general terms; see the "Claude (iPhone)" rows above.

## Third-party MCP servers (the Hub as a client)

| Counterpart | Status | How it was checked |
|---|---|---|
| test server (`hubtest mcp-shop`): no sign-in, token, custom header, OAuth with PKCE | simulated | `scripts/acceptance-mcp.sh` |
| local app from an image and with its own HTTP server | verified with test programs | `scripts/acceptance-mcp.sh`, `scripts/apps-test.sh`; Colima, arm64, Docker Engine 29.5.2 |
| local app from npm and PyPI | not performed | installation needs the public registry |
| Rohlík | not performed | documentation only, see [mcp-servers.md](mcp-servers.md) |

## Workers

A worker is not an MCP client: it neither reads nor writes memory. Only what a test actually checks is recorded.

| Worker | Version | Account | Mode | Task claim | Proposal submission | Result check | What the documentation says | Reason for the status |
|---|---|---|---|---|---|---|---|---|
| Claude Code (Studio worker) | 2.1.358 | Claude Code sign-in on a Mac, fictitious Hub account | worker | verified | verified (change proposal only) | verified | non-interactive mode is supported | one real run on 2026-12-28 on a test repository |
| Claude Code in HA (bridge) | CLI pinned in the app | – | worker | simulated | simulated | simulated | separate HA app | not installed into a live HA |

`./hub test --live` walks through the steps for every row and mode, see [testing.md](testing.md): for
clients read, write, task lookup and revocation, for workers task claim, proposal submission and
result check. A test makes sure the guide covers the rows of the mobile clients, HA Assist and the
workers; when you add a client or a mode, also extend the table in `scripts/live.sh`.

## ChatGPT dot: approach in order of priority

1. **Direct tool call.** The Dot documentation describes plugins but does not explicitly confirm a custom MCP server in a Dot. A live test with `./hub test --live` decides.
2. **Operating a signed-in page.** A Dot can work with the web. The Hub administration is, however, deliberately available only on the private network, so a cloud Dot cannot open it. Making it public would break the requirement to keep administration separate. WebMCP is a browser interface and does not solve this limitation.
3. **If the first path fails, it is a limitation of Dot.** Giving a task through The dot is then not available and is not replaced by another chat.

## Known third-party limitations

- The HA `mcp` integration supports neither dynamic registration nor a private certificate authority.
- The Hub cannot force a client to call a tool or send it a notification. State is returned when asked.
- A mobile app subscription does not mean API credits. Basic operation of the Hub needs no API credits.
