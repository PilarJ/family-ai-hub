# MCP servers and local applications

A guide for the owner of the Hub. An MCP server is a program that gives your AI more tools (a shopping cart, notes, smart devices). The Hub supports two kinds:

- **remote server**: runs elsewhere, you enter its address,
- **local application**: a third-party program that the Hub runs in a closed container on your computer.

The Hub does not trust a third-party server. What it returns is only text for the Hub and for the AI, not an instruction.

## Switching on

1. The helper must be running on the computer with the Hub: `./hub update-agent enable`. It starts and stops the containers that belong to this part.
2. In the web, open **Settings > Parts of the Hub**, tick the servers for AI and save.
3. Within a minute the helper starts the gateway (`gateway`) and the outgoing proxy (`egress`). `./hub status` shows “MCP servers: on”.

Switching the part off stops the gateway, the proxy and the applications. Server data and settings stay. Switching off works without a running helper too: the Hub stops using the servers immediately and cancels waiting orders, and the helper stops the containers once it runs again. You can stop them at once with `./hub apps off`. Switching on requires the helper. Whether the part is on is stated by a single record (`settings/shared/parts.json`) that both the Hub and the helper follow: whatever is not clearly on in it is off, and the helper stops the containers accordingly on every run. It never switches anything on by itself. `./hub apps on|off` writes the record. When switching on, the record remembers the time: an order created earlier can no longer be confirmed. A restore into the same installation does not switch on what is now off.

Without the helper it can be done by hand: `./hub apps on`, `./hub apps off`, `./hub apps sync`. Local applications are not installed without the helper, though, and nobody watches their disk limit.

## Remote server

**Settings > Servers for AI > Add your own address**.

| Field | Meaning |
|---|---|
| Short name | prefix of the tools the AI sees (`shortname__tool`); cannot be changed later |
| Address on the home network | tick only for a server in your home; also allows a connection without HTTPS |
| Sign-in | none, token, custom header, or sign-in on the server (OAuth) |
| Whose account | shared by the household, or each member their own |
| Time limit | at most 120 seconds, default 30 |

Then:

1. **Connect an account.** Everyone enters their own token or header on the page **Connections > Server accounts**; only the owner enters a shared account. With OAuth the Hub redirects you to the server's page; it does not see your password there.
2. **Test the connection and load tools**.
3. **Approve the tools** and choose for each what it does: only reads, changes data, or orders or pays. When your choice differs from what the tool claims about itself, you have to confirm the difference. You can handle new tools all at once at the top, in the section **Decide about new tools all at once**, including the choice of who may use them; you enter your password once.
4. **Decide who may use them.** With nothing ticked, nobody can. A voice device can get only read tools.

Rules that always apply:

- nobody can call a new tool of a server until you approve it,
- when the server changes a tool (description, parameters), the tool is blocked until it is approved again,
- removing a permission takes effect immediately, even in an open conversation,
- on the page with accounts at servers, everyone can choose which servers each of their AIs gets.

### Orders and payments

A tool classified as ordering or paying is not sent on its own. The AI gets only a link. A person opens the page **Order confirmations** on the home network, checks the exact content and confirms. A confirmation:

- is valid for 15 minutes and only for the displayed content and the approved form of the tool,
- can be carried out only shortly after signing in to the web (an AI token is not enough),
- is used at most once,
- for a child's order is given by the owner.

When the Hub does not know whether the server accepted the order, it writes “We do not know whether the order went through” and does not repeat it. Check it with the shop.

### Rohlík

The **Rohlík** button (a Czech online grocer) pre-fills the address. At Rohlík the service is experimental and meant only for your own shopping. The order is completed in the e-shop. We have not verified the Hub's connection to Rohlík live.

## Local applications

**Settings > Servers for AI > Add a local app**. This is a third-party program on your computer: it sees the secrets you give it and what the AI sends it.

| Kind | Reference |
|---|---|
| container image | `registry/image:1.2.3` or with `@sha256:…`; the program talks over standard input and output |
| image with its own HTTP server | image plus port and path |
| npm package | `name@1.2.3` |
| PyPI package | `name==1.2.3` |

An image is entered with its registry (`docker.io/library/…`, `ghcr.io/…`) and the Hub always takes it from the registry. An image that exists only on this computer has to be allowed first with `./hub apps allow-local IMAGE` and then entered as the printed `sha256:…`. The permission applies to one installation (after a restore onto another computer, give it again), and a failed installation does not repeat on its own: save the application again in Settings.

How the Hub downloads an image:

- **Only from listed registries:** `docker.io`, `ghcr.io`, `quay.io`, `mcr.microsoft.com`, `registry.k8s.io`, `gcr.io` (exactly these names, without a port). Allow another registry on the computer with the Hub with `./hub apps allow-registry HOST`; the web cannot do it.
- **Without your registry logins.** The application is chosen in the Hub, so downloading must not reach your private images. Download a private image yourself (`docker pull`) and allow it with `allow-local`.
- **By digest.** The Hub reads a tag (`:1.2`) once: it finds out which image it means, downloads exactly `image@sha256:…` and runs that one. The Hub rejects an image whose parts would be downloaded from other addresses (`urls`, "foreign" layers).
- **Only up to the limit.** The size the registry states (compressed) and the real size of the unpacked layers after download are compared with the application's data limit (`HUB_APPS_DATA_LIMIT_MB`). What cannot be determined is over the limit. Layers are unpacked before the real size is measured, so for that time an image can take more disk.
- **Disk reserve.** When free space on Docker's disk drops below 5 GB (`HUB_APPS_FREE_RESERVE_MB`), the download is terminated.
- **Cleanup.** The Hub deletes only images it downloaded itself under a name that was not on the computer before. If you use the same image yourself right at the moment of cleanup, the Hub may remove it; just download it again.

When the size of an application's data cannot be measured, the application stays stopped and the Hub does not measure it again until you stop and start it. Each application is measured separately (at most 120 seconds, a whole round at most 600 seconds, the one not measured for the longest time first). When that is missed once (a computer that slept looks like this too), the application keeps running, a stopped one is not started, and the page says so. When it is missed twice in a row, the same applies as for an application that cannot be measured: it is stopped. A successful measurement resets the counter.

At most 16 applications run. Downloading an image and installation each have 15 minutes to finish, and the installed code has the same space limit as data. `./hub stop` and switching the part off interrupt a running installation; it finishes later. Images that the Hub downloaded itself and that nothing uses any more are deleted.

An application starts with the fewest rights:

- it does not see the database, the Hub, other applications, Docker or the computer's files,
- **no internet** and **no home network**. You allow the internet and individual devices (`address:port`) explicitly; the traffic goes through a proxy that lets nothing else through. The home network never means this computer through Docker: names like `host.docker.internal`, names of the Hub's networks and addresses from container networks cannot be allowed. When Docker on this computer uses the same addresses as a device on your network, the entry is closed and the server's page says so next to it; change the address range of Docker networks. When the Hub cannot determine the addresses of this computer, it closes the home network for that time. An application whose definition the helper rejects stays stopped with the stated reason and can be removed; the others run on. When the request as a whole cannot be read, all of them stay stopped until the Hub saves it again.
- it runs without administrator rights, with a read-only system, with limits on memory, processor and number of processes,
- it may store only in the `/data` folder. When an application reports `read-only file system`, give it a path with a variable according to its documentation (`@modelcontextprotocol/server-memory`: `MEMORY_FILE_PATH` = `/data/memory.jsonl`). The Hub rejects an image that requires another volume of its own.

After installation, proceed as with a remote server: load the tools, approve, allow.

Stopping an application takes one click; starting or changing it needs the password. When removing it, you choose whether to delete the data too.

### When an application is stopped

- **The gateway is not running** or is unhealthy: all applications are stopped. When it returns, they start again.
- **Data exceeded the limit** (1024 MB per application by default, data and installed program together): only that one is stopped and the page says so. The same happens to an application whose data cannot be measured. Change the limit in the installation's `env` file with the line `HUB_APPS_DATA_LIMIT_MB='2048'`.
- **Installation or start failed**: the Hub does not repeat it on its own. Save the application again; the error output is on its page.
- **The helper is switched off**: applications are stopped when it is switched off.
- After `./hub stop` the applications are stopped too; `./hub start` starts them.

The disk limit and the state of the gateway are checked by the helper, so about once a minute. After a reboot of the computer, Docker starts the applications before the helper runs; until then they are not checked.

While the helper is installing an application, other `./hub` commands that change the installation wait or refuse.

## Backups and restore

- Next to the database backup `backups/hub-….age`, a file `backups/apps-hub-….age` with application data is created, encrypted with the same key. **Copy and move both files together.**
- `./hub backup` makes both right away. The helper adds the application archive to regular backups; without the helper, application data is not in regular backups.
- While the data is being copied, the application stops for a moment.
- An application whose data is over the limit or cannot be read completely is **not included** in the backup. The others are backed up, the command and `./hub doctor` say which one is missing, and on restore it keeps its current data.
- When the current application data cannot be backed up completely before a restore, the restore asks whether to continue.
- A backup before an update does not contain application data; an update does not touch it.
- Servers, permissions, accounts and application definitions are in the database backup.

Restore: `./hub restore --replace backups/hub-….age --key recovery-key.txt`. The application archive is taken from the same folder; when it is missing, the Hub warns and leaves the application data as it is.

After a restore, applications are installed again (npm and PyPI therefore need the internet). Whether the part is on follows the backup if it was set from the web; otherwise switch it on with `./hub apps on`.

**After every restore, even into the same installation,** all servers and applications are **switched off**. Switch each on separately with your password. In another installation (a new computer, a second environment), expect a new sign-in for servers with OAuth, because it has a different address.

A restore does not bring back what you removed after the backup (applies to a restore of the same installation):

- disconnected accounts stay disconnected,
- removed permissions and tool approvals do not return,
- a server hidden from some connection stays hidden,
- removed servers and applications stay removed (application data remains in the backup archive),
- servers and applications you still have keep their current address, settings, secrets and access to the internet and the home network,
- signed-in accounts you still have keep their current tokens; sign-ins that the restore does not take over are signed out at the services by the Hub.

When the current database cannot be read, all permissions, tool approvals, signed-in service accounts and the access of applications and servers to the internet and the home network are cancelled. Members connect their accounts again and you grant access again. Access to the home network cannot be switched on afterwards for a remote server there; remove it and add it again. Orders that were waiting for confirmation in the backup are cancelled; those that were just being sent have the state "unknown" and are not repeated.

What happens to individual data is in the [recovery protocol](recovery.md#mcp-servers-after-a-restore).

## Updates and going back

- An update keeps applications and their data.
- Going back to release 1.1.0 stops the applications and keeps their data. After updating again they start.
- `./hub uninstall` removes application containers and keeps the data. `./hub uninstall --purge` deletes the data too.

## Security and known limitations

- The application gets the key between the gateway and the application in an environment variable. A file would not hide it from the application (it runs under the same user), and access to `docker inspect` means full rights anyway.
- Network isolation from the computer (`gateway_mode_ipv4=isolated`) was verified on Docker Engine 29.5.2. On Docker Desktop, other versions and amd64, verify it with `scripts/acceptance-mcp.sh`.
- An application can use an image from a private registry that Docker on the computer is logged in to.
- Docker cannot limit the size of the downloaded image itself.
- By approving a tool you do not guarantee what the server does inside. A remote server sees everything the AI sends it.

## Troubleshooting

| Symptom | What to check |
|---|---|
| “The update helper is not running” | `./hub update-agent enable` |
| servers switched on, nothing works | `./hub doctor`, `./hub logs gateway egress` |
| application is stopped | the reason is on the server's page; `./hub doctor` |
| the AI does not see a tool | approved, allowed for that member, server switched on, tool not changed in the meantime, not hidden from the connection |
| “You do not have this tool available” | the same |

A test of the whole feature on your computer, in a throwaway environment and only with test servers: `scripts/acceptance-mcp.sh`.
