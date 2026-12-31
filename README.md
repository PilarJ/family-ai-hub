# Family AI Hub

A self-hosted home server that gives a family's AI clients one shared memory, a task queue with approvals,
read access to chosen Home Assistant entities and a single gateway to other MCP servers, over MCP and REST.
Private records are kept separate even between adults. It runs in Docker Compose on your own computer and
your data stays with you; the company part is optional and fully separate. MIT licence.

**The web interface and the CLI (`./hub`) are in English or Czech**, one language per installation
([how it is chosen](docs/operations.md#language)). This documentation is in English and quotes the English
labels.

**Version 1.4.0 has not been approved by an independent review**, and parts of the Hub have never been tried
with real services or devices; see [Limits](#limits-what-has-not-been-verified-yet).

## What it is

**Who it is for:** a household with a computer that runs all the time (Mac or Linux) and someone who can
manage a few terminal commands during installation. The other members only use the web and their AI client.

**What it does not do:**

- it has no model or chat of its own; it is a service for the clients you already use, and it cannot force
  them to call a tool,
- it does not control devices in the home; it only reads Home Assistant and proposes changes to its
  configuration for approval (automatic deployment is off after installation),
- it does not search by meaning, only by words (including the start of a word and a common typo),
- it has no mobile app,
- the company part can only read an invoice summary.

## Requirements

Docker with Compose 2.24.4 or newer (on macOS for example Colima), arm64 or amd64, at least 2 GB of memory
for Docker (4 GB recommended) and a few GB of disk space. Go, Node and Python are not needed. The first
installation downloads images from the internet.

## What is set up in the browser

You need the terminal for the first installation, restoring from a backup and troubleshooting. The rest is at
`<Hub address>/settings` (installation owner only, home network only):

- Home Assistant: address, token and the choice of what the Hub may read from it,
- remote access through Cloudflare,
- a token and ready-made commands for Claude Code,
- AI servers (MCP): addresses, accounts, tool approval and who may use the tools,
- updates: with a button, or automatically in a night window,
- switching parts of the Hub on.

## Quick install: demo

From a release package (in a directory that holds only it):

```bash
tar -xzf family-ai-hub-*.tar.gz && cd family-ai-hub-*/
./hub install --demo
./hub doctor
```

From the source repository the second and third command are enough; the image is built the first time, which
takes a few minutes.

The demo runs at `http://127.0.0.1:8480` with a made-up household, a simulated Home Assistant and a worker.
It needs no external AI API.

## Production install

```bash
./hub install --prod
./hub doctor --prod
```

The wizard asks for the address and port (default `127.0.0.1:8470`), identity, the first owner, Home
Assistant, updates from the browser and where to put the backup recovery key. An address other than this
computer requires TLS (your own certificate, or a local CA that the installer creates). Running it again
keeps data, keys and IDs; in the wizard a bare Enter keeps the current value, including the server name and
certificate. Without questions: `./hub install --prod --answers FILE`, with a template in
`config/prod/answers.example`.

## Updates

With the helper enabled, from the **Settings > Updates** page
(`./hub update-agent enable` enables it later). By hand from an unpacked new package:

```bash
./hub update ../family-ai-hub-X.Y.Z.tar.gz --prod
./hub rollback --prod      # go back
```

To 1.3.0: [docs/upgrade-1.3.0.md](docs/upgrade-1.3.0.md). To 1.2.0:
[docs/upgrade-1.2.0.md](docs/upgrade-1.2.0.md). From 1.0.0 to 1.1.0:
[docs/upgrade-1.1.0.md](docs/upgrade-1.1.0.md). What changed: [CHANGELOG.md](CHANGELOG.md).

Connecting Claude, Home Assistant, Rohlík and Alza step by step: [docs/connecting.md](docs/connecting.md).

Tasks, shopping, calendar and other family modules for household members: [docs/modules.md](docs/modules.md).
Connecting iCloud, Nextcloud, Google Calendar and ICS: [docs/calendar-setup.md](docs/calendar-setup.md).

## First sign-in

The installer prints one-time links (in the demo for the accounts `adam` and `eva`, in production for the
owner). A link is valid for 30 minutes; open it in a browser and set a password. A new link:

```bash
./hub invite adam --demo
```

`./hub invite` without an account name creates a new user. If there is more than one installation on the
computer, add `--demo`, `--prod` or `--env NAME` to every command.

## Optional parts

Accounts, memory and tasks work without them.

| Part | What it adds | Guide |
|---|---|---|
| Home Assistant | reading chosen entities, voice through Assist, change proposals | [docs/home-assistant.md](docs/home-assistant.md) |
| Remote access | connecting from the internet through Cloudflare Tunnel | [docs/cloudflare.md](docs/cloudflare.md) |
| AI servers (MCP) | remote MCP servers behind the Hub's gateway, orders only after a person confirms | [docs/mcp-servers.md](docs/mcp-servers.md) |
| Local applications | a third-party MCP program run in a closed container on your computer | [docs/mcp-servers.md](docs/mcp-servers.md#local-applications) |
| Mac Studio | code work and a local model | [docs/mac-studio.md](docs/mac-studio.md) |
| Company | a separate invoice summary | [docs/company.md](docs/company.md) |

AI servers and local applications need the helper (`./hub update-agent enable`). The Hub does not trust a
third-party server or application, and nobody can call a tool until you approve it.

## Connecting clients

The MCP server is at `<Hub address>/mcp`.

- **On this computer or in the home network** (for example Claude Code) with a personal token that works only
  locally:

  Do not type the token on the command line (it would stay in the shell history and the process list). Save
  it to a file only you can read and pass Claude Code an environment variable:

  ```bash
  (umask 077; ./hub admin --demo token create --principal adam --name claude-code | tail -n 1 > ~/.family-hub-token)
  export FAMILY_HUB_TOKEN="$(cat ~/.family-hub-token)"
  ```

  Only the variable name goes into `.mcp.json` in the project directory
  ([`${VAR}` expansion](https://code.claude.com/docs/en/mcp) works for `headers` too):

  ```json
  {
    "mcpServers": {
      "family-hub": {
        "type": "http",
        "url": "http://127.0.0.1:8480/mcp",
        "headers": { "Authorization": "Bearer ${FAMILY_HUB_TOKEN}" }
      }
    }
  }
  ```

  Start `claude` from a shell where the variable is set, and allow the server from `.mcp.json` when asked.

- **From the internet** (Claude, ChatGPT and others with OAuth sign-in) through Cloudflare Tunnel:
  [docs/cloudflare.md](docs/cloudflare.md).
- What has actually been tried with which client: [docs/compatibility.md](docs/compatibility.md).

Revoking a client: `./hub admin connection list`, then `./hub admin connection revoke --id <ID>`.

## Backups

An encrypted backup is made after start and then every 24 hours. With local applications a second file,
`apps-hub-….age`, is made next to it; move both together
([details](docs/mcp-servers.md#backups-and-restore)).

```bash
./hub backup
./hub backup-schedule
./hub restore --check PATH/hub-....age --key PATH/recovery-key.txt
```

The **recovery key** is created at installation. Copy it off the computer; a backup cannot be restored
without it. Copy backups to another device. Details, restore and updates:
[docs/operations.md](docs/operations.md).

If you suspect someone else got into the Hub, restore from a backup taken before that with
`./hub restore --compromised BACKUP --key KEY` (the company part separately with `--work`). It takes nothing
over from the current state, cancels all sign-ins and tokens, switches off remote access and the MCP servers,
and says what remains to be done by hand.

## Troubleshooting

Start with `./hub doctor`, then `./hub status` and `./hub logs <service>`. 

| Symptom | Fix |
|---|---|
| `the Docker daemon is not running` | `colima start`, on Linux start the Docker service |
| `Docker does not see the files in …` | Colima shares only the directories in `mounts`. The installer tries `.hub-data` in the package folder by itself; if even that does not help, add the directory (`colima start --edit`) or set `HUB_HOME` to a shared folder |
| data is in `.hub-data` | do not delete the package folder; `~/.family-ai-hub/location` holds the path |
| `port … is in use` | `./hub install --demo --port 8481` |
| `all predefined address pools …` | Docker has run out of network ranges: remove unused environments or networks, see [docs/operations.md](docs/operations.md) |
| `there are several installations` | add `--demo`, `--prod` or `--env` |
| invitation expired | `./hub invite ACCOUNT` |

Stopping: `./hub stop`. Removing the services while keeping data: `./hub uninstall`; `--purge` also deletes
the data and the backups in the environment.

## Security in a few sentences

- Administration and approvals are available only on this computer or in the home network. From the
  internet, and only after the tunnel is switched on, only MCP and OAuth sign-in are visible.
- The web has no access to Docker or to system commands; a helper on the computer does that with a fixed set
  of actions.
- Stored secrets are encrypted or kept in files readable only by the service account. Backups are encrypted,
  not signed.
- The Hub accepts an update from the browser only if it is signed with a key it already knows.
- **Whoever administers the computer running the Hub can read everything** (the database and the backups
  with the key). Privacy between members holds inside the application, not against the computer's
  administrator
  ([details](docs/operations.md#privacy-and-the-host-administrator)).

Report vulnerabilities privately as described in [SECURITY.md](SECURITY.md).

## Limits: what has not been verified yet

Expect mainly this:

- 1.4.0 has not been approved by an independent review. The fixes for the last round of findings were not
  reviewed again, and on the final revision only the tests of the last changed packages ran: not the full
  test suite, not an update dry run, not the acceptance run from a package,
- very little has been tried outside the development environment, at most installation and sign-in,
- ChatGPT, Claude, Grok and Dot on an iPhone (chat or voice) have not been tried,
- Home Assistant only against a stand-in; neither of the two Home Assistant apps has been installed into a
  real one,
- remote access only in a local simulation, without a real domain and tunnel,
- updates from the browser only against a stand-in release source,
- the MCP gateway only with test servers; Rohlík and installing applications from npm and PyPI have not been
  tried,
- calendar synchronization (iCloud, Nextcloud, Google, ICS) has not been tried with real accounts,
- isolation of local applications verified on Docker Engine 29.5.2, arm64; Linux amd64 is only built,
- the company part works with test invoices,
- the project has not had a security audit; reviews were done by AI tools.

## Repository layout

| Path | Contents |
|---|---|
| `hub`, `scripts/hub.d/` | installation and operation |
| `compose/`, `Dockerfile`, `config/` | runtime environment and default settings |
| `cmd/`, `internal/` | the `hubd` server and the `hubtest` test client (Go) |
| `api/` | OpenAPI, MCP tools, error codes |
| `deploy/`, `examples/` | Home Assistant apps, Mac Studio and examples |
| `scripts/` | acceptance, benchmark, release build |
| `docs/` | operations, architecture ([architecture.md](docs/architecture.md)), decisions, testing |

Development and submitting changes: [CONTRIBUTING.md](CONTRIBUTING.md). Building a release:
`scripts/build-release.sh X.Y.Z`. Installation tests: `./hub test`, `./hub test --acceptance`,
`./hub test --live` and `./hub benchmark`, both in the sources and in an unpacked release package
([docs/testing.md](docs/testing.md)).

## Links

- Operations, backups, restore, troubleshooting: [docs/operations.md](docs/operations.md)
- Language of an installation: [docs/operations.md#language](docs/operations.md#language)
- Changes between versions: [CHANGELOG.md](CHANGELOG.md)
- Tried clients: [docs/compatibility.md](docs/compatibility.md)
- Architecture: [docs/architecture.md](docs/architecture.md)
- Reporting security bugs: [SECURITY.md](SECURITY.md), contributions: [CONTRIBUTING.md](CONTRIBUTING.md)

## Licence

MIT, see [LICENSE](LICENSE). The licences of the libraries used are in the file `THIRD_PARTY_LICENSES` in
the release package.
