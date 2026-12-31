# Running Family AI Hub

## Requirements

Docker Engine with Compose 2.24.4 or newer and a shell (macOS with Colima, or Linux), arm64 or amd64, at least 2 GB
of memory for Docker (4 GB recommended) and a few GB of disk space. Go, Node and Python are not needed. The first
installation downloads the PostgreSQL image (and `cloudflared` when the tunnel is turned on).

### Where the data is and Colima shared directories

The data folder (`HUB_HOME`) is determined in this order:

1. the `HUB_HOME` environment variable,
2. the path written in the file `~/.family-ai-hub/location`,
3. the default `~/.family-ai-hub`.

Colima shares only the directories listed under the `mounts` key with its virtual machine. When Docker cannot see the
default folder during the first installation and `HUB_HOME` is not set, the installer uses `.hub-data` inside the
package folder, if Docker can see it there, writes the path to `~/.family-ai-hub/location` and says so. Later
commands, and a new package after an update, find the data through this file. **Do not delete a package folder that
contains `.hub-data`**: it holds data, secrets and backups. When the pointer leads to a folder that does not exist,
`./hub` fails and creates nothing new.

If Docker sees neither folder, add a directory to `mounts` (`colima start --edit`, entry
`{location: /Users/<you>/.family-ai-hub, writable: true}`), or set `HUB_HOME` to a folder that is already shared.
You then need the variable set for **every** command (for example in `~/.zshrc`).

## Installation

```bash
./hub install --demo     # trial environment with made-up data, port 8480
./hub doctor

./hub install --prod     # wizard, port 8470
./hub doctor --prod
```

The installer creates `$HUB_HOME/<environment>/` with an `env` file, a `secrets/` directory (0700, files
0600), a copy of the release files, backups and random keys. **Running it again keeps the data, keys
and IDs.** A first installation that was interrupted (power failure, Ctrl-C, network error) is finished by running the
same command again; passwords and keys already created do not change. In production, running it in a terminal (or with
`--answers`) makes the wizard ask again and offer the current values as defaults; plain Enter (and an empty value in
the answers file) means no change. For TLS it also offers the current server name and the current certificate: `ca` is
the local CA's certificate (a new one is issued when the name changes, and also when the current one has expired or has
less than 30 days left), `keep` keeps the current certificate unchanged, otherwise enter the path to a new
one. Listening on this computer only means HTTP without TLS. Incomplete parts (HA, OIDC, TLS) leave the Hub local only
and are listed.

The wizard also asks **Turn on updates from the browser? (yes/no)** (default `yes`; in
the answers file `UPDATE_AGENT`; on later runs the current state is offered). When launchd or systemd refuses the
helper, the installation only warns and continues.

**Replacing the certificate.** Enter the path to the new certificate and key (or `ca`). The installer saves them into
`tls/` next to the current ones under its own name (`own-…`, for the local CA `ca-…`), checks that the key belongs to
the certificate, and only then switches to them, together with the address, in a single write to `env`. A mismatched or
unreadable pair is rejected and the Hub keeps using the original one. After an interruption (disk error, power failure)
either the whole old state or the whole new state applies; just run the command again. Replaced files are deleted only
after the services have started. Do not overwrite files in `tls/` by hand.

### Certificate renewal

A local CA certificate is valid for 820 days, the CA for ten years. `./hub doctor` reports an error 30 days before the
end.

- **Local CA:** run `./hub install --prod` in a terminal (or with `--answers`), keep the server name and confirm `ca`
  for the certificate. The installer issues a new certificate under the same CA, so clients do not need any change. A
  valid certificate stays unchanged.
- **Your own certificate:** the installer does not replace it, it only warns. Run `./hub install --prod` and enter the
  path to the new certificate and key.
- **The local CA itself is expiring:** a certificate issued under it ends no later than the CA does, and the installer
  does not issue a new one (it would not help). Move the old CA aside, run the installation and add the new
  `ca/ca.crt` to the trusted certificates of all clients:

  ```bash
  # in the unpacked package folder; use your $HUB_HOME instead of ~/.family-ai-hub if set
  mkdir ~/.family-ai-hub/prod/ca-old
  mv ~/.family-ai-hub/prod/ca/ca.crt ~/.family-ai-hub/prod/ca/ca.key ~/.family-ai-hub/prod/ca-old/
  ./hub install --prod                # for the certificate enter "ca"
  ```

  From the moment the old CA is moved aside until the new one is added, clients will not trust the Hub.

### Project reservation in Docker

Two installations with the same environment name on one Docker would share containers and data. Before creating
anything, the installer therefore creates a volume `familyhub-<environment>-owner` labelled with the random ID of the
installation (file `installation-id` in the environment folder; it moves with the folder when you move `HUB_HOME`). The
first installation wins. Another one fails without touching Docker, and `./hub uninstall` from a foreign folder removes
nothing. `./hub uninstall --purge` releases the volume.

- If the volume is missing for an existing installation (manual cleanup, `docker volume prune --all`), the next
  `./hub install` or `./hub uninstall` creates it again.
- When Docker does not respond, installation and uninstallation stop and change nothing.
- If the volume remains after an installation whose folder no longer exists, make sure there is no other installation
  of that name on this Docker and delete it: `docker volume rm familyhub-<environment>-owner`. The installer will not
  take over the data of the vanished installation (`familyhub-<environment>_…`) until you delete it.
- If you deleted only the `installation-id` file, restore it from the label value
  `docker volume inspect --format '{{index .Labels "cz.familyhub.installation"}}' familyhub-<environment>-owner`.

- Without questions: `./hub install --prod --answers answers.txt` (template `config/prod/answers.example`).
- An address other than this computer requires TLS: your own certificate, or a local CA that the installer creates.
  Add the file `ca/ca.crt` to the trusted certificates of your clients; never give `ca/ca.key` to anyone.
- Remote access: [cloudflare.md](cloudflare.md).
- Home Assistant, allowed entities and remote access: in the browser, see below. An HA running on the same computer is
  reachable from the container as `host.docker.internal`.

## Language

An installation speaks one language, English or Czech: the web, the messages of the services, the tools for AI and
`./hub`. There is no choice per member.

- **A new installation** asks (`Language / Jazyk (en/cs)`) when you install it in a terminal. The offered default is
  English, or Czech when the computer's locale is Czech. `./hub install --lang en|cs` sets it without the question; an
  install with `--answers` or without a terminal takes the default.
- **An installation from before the choice** stays Czech until you change it.
- **Changing it:** `./hub language en --prod` (or `cs`). A running Hub restarts its services with the new language.
- **Texts already stored stay as they are**, for example the names of spaces, default lists and calendars, records and
  notifications created earlier.
- **Search** understands Czech word forms. In other languages it finds exact words, the start of a word and a common
  typo. Accents are ignored.
- **The Studio worker and the Home Assistant apps** have no language setting of their own yet. They write in Czech unless
  `HUB_LANG=en` is in their environment. The launchd job that `studio.sh` installs sets only `PATH`, and the apps have no
  option for it; in an app you build yourself you can add `ENV HUB_LANG=en` to its `Dockerfile`.

## Making the Hub reachable on the home network

An installation that listens only on `127.0.0.1` (the default) opens only on the computer it runs on. This also applies
to confirming orders from third-party servers: you cannot open the link from a phone or another computer. The Hub does
not change this setting by itself. You change it on the computer running the Hub:

1. Run `./hub install --prod` in a terminal. For questions you do not want to change, just press Enter.
2. “Address the Hub should listen on”: the address of this computer on the
   home network (for example `192.168.1.10`; have your router always assign the same one).
3. “Name or IP address that clients will use to reach the Hub”: the same address, or a name that resolves to it on your network.
4. Certificate: your own, or let the installer create a local CA and add the file `ca/ca.crt` to the trusted
   certificates on every device (see [Installation](#installation)).
5. Run `./hub doctor --prod` and try the address from a second device.

This changes the Hub's address (`https://…` instead of `http://127.0.0.1:…`): update it in the clients that have it
saved (for example Claude Code or the app in Home Assistant). An account on a third-party server where you registered
the client yourself also needs the new redirect address at that server (`<Hub address>/connections/mcp/callback`).
Confirming from the internet is still not possible.

If only Home Assistant with the Family Hub integration needs the Hub on the network, do not do this; turn on the panel
gate instead.

### Panel gate

`./hub panel on|off|status` (the same on the page **All > Dashboard in Home Assistant**) starts or removes the
`panel-gate` service: port **8474** on the home network, HTTPS only with its own certificate, only the integration's
operations and only with the panel account's token. Another port: `HUB_PANEL_PORT='…'` in the installation's `env` file,
then `./hub panel on`. If the computer also has a public address, the port is published only on the home one. If the
computer's addresses change, the helper adjusts the gate within two minutes; without the helper run `./hub panel on`.
When the gate does not start (port in use, no home address), the Hub keeps running and both the page and `./hub status`
show the reason. Without a running helper the page does not know whether the gate is running (“state unknown”): `./hub panel status` shows it. Turning it off on the page blocks access immediately, but the port is removed
only by the helper or by `./hub panel off`.

**macOS firewall** (System Settings, Network, Firewall): if it is on, it must allow incoming connections for the program
that publishes Docker's ports (Docker Desktop, or with Colima `limactl` or `ssh`), otherwise Home Assistant cannot
connect. Try from another device: `curl -k https://<computer-address>:8474/v1/me` should answer `401`.

The gate's certificate and key are in the `panel-tls` volume and are not part of backups: after restoring on another
computer, turn the gate on again and confirm the new fingerprint in Home Assistant. A restore does not turn the gate on
by itself.

## Confirming orders

The Hub sends an order to a third-party server, requested by an AI, only after a person confirms it on the web.

- Confirmation is possible only within 15 minutes of signing in. Anyone signed in longer signs in again; the password
  is not entered a second time at the confirmation itself.
- An account that signs in only through an external provider needs the provider to send the sign-in time
  (`auth_time`). Without it, orders cannot be confirmed.
- When the same order (same tool and parameters, key order does not matter) went through in the last 24 hours, is being
  sent or has an unknown result, the Hub warns you and requires an extra checkbox.
- One member can have at most 20 pending confirmations, and order parameters can be at most 32 KiB.
- Removing a permission, blocking or changing a tool, turning a server off, hiding it for the given connection, or
  revoking the connection cancels pending confirmations immediately. They are not restored when the permission is given
  back. Turning off the **Servers for AI** part does the same.
- After changing `HUB_SECRET_KEY`, stored secrets can no longer be read: accounts have to be connected again, for a
  local application you enter all secret values again when editing it, and your own OAuth client details on the
  server's page.
- Your own OAuth client is bound to the authorization server on the first connection (the server's page shows it). You
  can change to a different one only by removing the server and adding it again.
- When the Hub cannot revoke the token of a disconnected account at the service, it shows this to the owner and to the
  account's holder for 30 days; then revoke the access directly at the service.

## Settings in the browser

After installation open `<Hub address>/settings` and sign in as the installation's owner. The page is available only on
the local interface, not through the tunnel. There you set up Home Assistant (address, token, list of allowed entities),
remote access and the token for Claude Code. Changes take effect within a few seconds; nothing restarts.

The values are in `$HUB_HOME/<environment>/settings/` (directories 0700). `./hub install` and `./hub tunnel` write the
same files. Each service sees only its own part, so the service exposed to the internet cannot even read any token:

| File | Contents | Read by |
|---|---|---|
| `shared/tunnel.json` | public address and whether access is turned on | `public`, `cloudflared`, `ha-adapter` |
| `shared/entities.json` | entities the family may read | `public`, `cloudflared`, `ha-adapter` |
| `tunnel/tunnel_token` | tunnel token | `cloudflared` |
| `shared/parts.json` | Hub parts that are turned on | Hub services |
| `ha/ha.json`, `ha/ha_token` | Home Assistant address and token (secret: the token is in both) | `ha-adapter`, in demo also the simulator |
| `host/` | requests for the helper on this computer and its reports | `api` only |

Of the containers, the private `api` service writes there; `ha/` is written only by `ha-adapter`, to which the web hands
over the address and token; `api` does not see the stored Home Assistant token. `api` can read the tunnel token because
it writes it to `tunnel/` itself. The web server has no access to Docker: the `ha-adapter`, `public` and `cloudflared`
services run all the time and watch the files. `cloudflared` writes the tunnel state to the `tunnel-status` volume,
which `api` only reads; that is why `api` does not join the tunnel network. Similarly, `public` confirms a new public
address through the `public-status` volume: until the running public service confirms it, the web does not turn remote
access on (`./hub status`, `./hub logs public`).

Hub services write into the `settings/` directory, so `./hub` does not trust it: it does not open the files in it
directly but through a one-off container that has nothing else, and a link, pipe or large file is rejected.
`./hub doctor` lists them.

**Moving from the older layout.** `./hub install`, `start` and `update` move values from `secrets/`, `env` and
`config/entities.json` into `settings/`; an interruption does no harm, the next run finishes the move. `./hub rollback`
to a release that does not know `settings/` moves them back. Step by step:
[upgrade-1.1.0.md](upgrade-1.1.0.md), for 1.2.0 [upgrade-1.2.0.md](upgrade-1.2.0.md). Releasing new versions:
[releasing.md](releasing.md).

**What `./hub` takes over from the web.** A web service writes into `settings/`, so `./hub` uses or prints each value
only when it has the expected form (address, token, time, version). Any other value behaves as not set, and
`./hub doctor` reports `CHYBA` (error) for it with the file name.

## Choosing the environment

All commands accept `--demo`, `--prod` or `--env NAME`. With a single installation you can leave the option out; with
more than one, the command fails and lists them. Production is never assumed.

## Commands

| Command | What it does |
|---|---|
| `./hub status` | version, address, services, nodes |
| `./hub doctor` | checks permissions, TLS, database, schema, MCP, nodes, HA, tunnel, update helper, backups and disk; `OK` / `WARNING` / `ERROR`, non-zero exit code only on error |
| `./hub start`, `./hub stop` | start and stop; data stays |
| `./hub logs [service] [--task ID] [--tail N]` | logs with tokens, passwords and invitations removed |
| `./hub invite [account]` | one-time link; without an account, a wizard for a new user |
| `./hub admin ...` | management of accounts, roles, connections and nodes (`./hub admin` lists subcommands) |
| `./hub backup` | immediate encrypted backup |
| `./hub backup-schedule [--hours N] [--keep N]` | state and settings of scheduled backups |
| `./hub restore --check FILE` | trial restore into an isolated project; try a backup from a version with family modules only with scripts of the same or a newer version, older ones do not stop the sending of reminders. For the family part it prints counts at the end: accounts, notes, attachments (of notes and records), AI tasks, homework and other records |
| `./hub restore --replace FILE [--work]` | overwrite data with a backup (with confirmation) |
| `./hub restore --compromised FILE [--work]` | after a compromise: from the backup only, revokes sign-ins and tokens ([recovery.md](recovery.md)) |
| `./hub update VERSION\|file.tar.gz` | update with a backup and checks |
| `./hub rollback [--confirm-restore]` | return to the previous release |
| `./hub panel on\|off\|status` | [panel gate](#panel-gate): Home Assistant access from the home network, port 8474 |
| `./hub update-agent run\|enable\|disable\|status` | helper for updates from the Settings page |
| `./hub tunnel enable\|disable\|rotate-token\|status` | remote access (also possible in the browser) |
| `./hub work enable\|disable\|admin ...` | separate company part (own database, accounts, keys), port 8472 |
| `./hub uninstall` | removes the services; data stays |
| `./hub uninstall --purge` | after you retype a confirmation, also deletes the database and the environment directory |
| `./hub test`, `./hub test --acceptance`, `./hub test --live`, `./hub benchmark` | acceptance tests and measurement in temporary environments, see [testing.md](testing.md) |

## Backups and restore

The `scheduler` service in Compose creates a backup after start and then every 24 hours; it needs neither cron nor
launchd. The last 14 backups are kept (`./hub backup-schedule --keep N`) and, in addition, always the last complete one,
even if newer incomplete ones pushed it out. The interval and count apply to both the family and the company scheduler;
`./hub status` and `./hub backup-schedule` show the settings the running schedulers really use and the last successful
backup of each part separately (files `backups/last-backup-hub` and `last-backup-work`: one line with the time, the
archive name, the last complete backup and what is missing from the archive; written in one step, so an interrupted
backup leaves the previous record). Next to them, `last-success-*` remain for older releases after a rollback. When
`./hub doctor` warns and when it reports an error is described in [Diagnostics](#diagnostics-hub-doctor).
Backups made before an update (`preupdate-`), a restore (`pre-restore-`) and a rollback (`pre-rollback-`) are counted
separately. Pre-update backups are deleted only after a successful update, and never those that allow a rollback from
the current or previous release, even if that leaves more of them than the set number. A company part that is turned on
is backed up separately (`work-`, `work-preupdate-`, `work-pre-restore-`, `work-pre-rollback-`).

A backup name consists of the kind, the UTC time and a sequence number (`hub-20260101T020000Z-000.age`), so even backups
from the same second sort by creation order. A backup is confirmed (written to the record) only when the resulting file
exists and also contains the certificate and key the settings refer to; otherwise the attempt fails. After a settings
change `./hub` recreates the scheduler by itself. If you edit the `env` file by hand, run `./hub start`.

Step-by-step procedures for a lost computer, a damaged database or a bad release:
[recovery.md](recovery.md).

A backup (`*.age`) contains the database including attachments, the settings, the required keys and certificates: the
local CA (`ca/`) and the certificate and key the Hub runs under (`tls/`, including your own ones entered at
installation). Backups made by an older release do not contain the `tls/` folder; they can be restored, and on a new
computer you then add the certificate by hand or with a new installation.
**It does not contain the recovery key.** That is created at installation (default
`$HUB_HOME/<environment>/recovery-key.txt`). Copy it off the computer (password manager, paper) and delete the local
file; for a restore then pass it with `--key`. Without the key nobody can restore a backup.

**Copying off the host is not automatic.** Copy the files from `backups/` to another disk or storage, for example
`rsync -a "$HUB_HOME/prod/backups/" nas:hub-backups/`. After a record is deleted in the Hub, its content stays in older
backups until they expire.

A backup is **encrypted but not signed**: whoever knows the public key can make another one. Restore only files from a
place you trust.

Test your restores regularly:

```bash
./hub restore --prod --check "$HUB_HOME/prod/backups/hub-....age" --key /path/recovery-key.txt
```

A separate project with its own volumes, ports and passwords is created, the backup is restored into it, row counts and
checksums are compared, the interface is started and the project is deleted again. Production data is only read.
The command recognizes the part (family or company) from the backup's contents. For the company one it starts the company
database, the adapter and the interface, signs in with a test token of an account with the `work_reader` role and runs
an accounting query. When the backup has no such account, the command says explicitly that sign-in and query were not
verified. The test opens stored files and calendar sign-ins only with the key that is in the backup, never with a key
from this computer: if it passes, the backup opens them on a clean computer too.

A backup made by version 1.3.0 or newer cannot be restored by an older release (“unsupported version of the backup format”,
unsupported backup format version): it does not know what may have been revoked since the backup. After going back to
1.2.0, therefore update again first and only then restore.

### Restoring over existing data

```bash
./hub restore --prod --replace FILE --key KEY          # family part
./hub restore --prod --replace FILE --key KEY --work   # company part
```

1. The backup is verified first (key, integrity, correct part). If it fails, nothing changes.
2. After you confirm with the environment name, all services except the databases are stopped and a safety backup of
   the current state is saved. If the database is not running (after `./hub stop`), it is started first. When the backup
   cannot be made, you can continue only by retyping `without backup <environment>`; the original
   database then stays on the database server (`hub_prev`, the next operation renames it to `hub_kept_…`).
3. The backup is loaded into a **new database** next to the existing one, and the files being restored (keys, settings,
   certificates, `env`) are prepared aside and compared with the checksums in the backup. Only then are the database and
   files swapped. Any copy, read or write error stops the restore before that.
4. If the restored database contains files, it is checked before the swap that the `secrets/files_key`, in the form it
   will have after the restore, really decrypts them (name, content and preview of every file, and the sign-in data of
   connected calendars). If not, the restore is not carried out. Move a damaged or foreign key on this computer
   elsewhere and repeat the command: the restore then takes the key from the backup. `restore --check` verifies the same.
5. The interface is started **without a published port and without a tunnel** and checked from inside. Until the restore
   is committed, nothing can be written to the Hub and the Hub sends nothing: neither reminders nor token revocations at
   services run (`HUB_SENDERS=false`). This also applies to `update`, `rollback` and a trial restore.
   Independently of this, a new release sends nothing while the previous database `hub_prev` exists on the database
   server (it is deleted at commit). This also protects an update started from `./hub` 1.2.0.
6. After commit the services are published; committed data is no longer reverted. When the interface cannot be published
   or a required service (HA adapter, backup scheduler) is not running, the command fails and says what to do. When an
   optional part (tunnel, company part, MCP server gateway) does not come up, it only warns. Local applications do not
   run while the new version is being checked; they are started only after commit.

Before committing, `update` and `rollback` additionally check that all required services of the new version come up (the
backup scheduler does not back up yet at this point) and that the interface's address and port can really be taken (a
briefly started container takes them and disappears again). If not, the original version and data are restored. Demo
workers are started only after commit.

During a restore the Hub does not respond, and the disk needs room for the database twice.

### Interrupted or failed restore, update and rollback

The procedure is the same for `restore --replace`, `update` and `rollback`. Progress is written to
`$HUB_HOME/<environment>/journal/`. On an error before commit, or on Ctrl-C, the database, the files (including removal
of those that did not exist before) and the version numbers are reverted. When someone kills the process or the computer
restarts, **the next `./hub` command** that changes something (for example `./hub start`) does the same; a committed
operation, on the other hand, is finished. `status`, `doctor` and `logs` only point out an unfinished operation. After a
computer restart in the middle of an operation, the services stay stopped until you run such a command. Do not delete
the `journal` directory by hand. The state the operation returns to is written only after the services are stopped, so
it includes everything the web managed to commit. A finished record is first renamed to `journal.done.…` and only then
deleted; leftovers of an interrupted deletion are removed by the next command, which never interprets them.

When the previous database `hub_prev` cannot be removed after commit, the operation stays committed and the Hub publishes
it, but the record is not closed: while `hub_prev` exists, reminders are not sent and calendars are not synchronized.
Remove the cause and run `./hub start`, which repeats the cleanup (every other command that changes something also tries
it). Until then you cannot run `update`, `rollback` or another restore. If the update helper is running, the web shows
this as “waiting for clean-up” with this instruction.

Before every irreversible step the record is confirmed to disk; when that fails, the operation fails and restores the
original state. When the record cannot be read (disk or permission error), `./hub` changes and deletes nothing, fails,
and once the cause is removed `./hub start` resolves the operation; the services may stay stopped until then.
`./hub` does not interpret an incomplete or damaged record: it changes nothing and fails. In that case keep a copy of
the whole `$HUB_HOME/<environment>/` (including `journal/old`, where the original files are) and restore the state from
the `pre-restore-`, `preupdate-` or `pre-rollback-` backup according to [recovery.md](recovery.md).

Revocations made after the backup are carried from the current database into the restored one: revoked connections and
invitations, disabled accounts and tool restrictions, removed or changed roles, cloud consents and projects, revoked
nodes and changed passwords, and within the same installation also passwords and calendar sign-ins changed after the
backup (if the file `secrets/files_key` is missing from it at restore time, such an account is disconnected and has to be
connected again). Likewise, removed publications for the panel and voice do not come back, nor do removed phones, the
"sensitive" mark, records their author has since taken back to a private space (they stay there), disconnected external
accounts and calendars, or writing into them that was turned off; a phone paired again after the backup (or with another
Home Assistant) has to be paired again after the restore. A reminder that was sent in the meantime is not sent again.
Buttons in notifications sent to phones before a restore stop working after every restore. When the current database
cannot be read, and after a restore following a compromise, publications for the panel and voice, phone verifications and
connected external calendars are removed; set them up again. When the current database cannot be read, the command says
so; check access by hand then. Pending change approvals are invalidated in the restored database, and a change that was
just being written ends as failed, even if the current database cannot be read; when this fails, the restore is not
carried out. Into another installation (a new computer), sign-ins are carried over from the backup unchanged, and with
them publications and phones: check by hand there what was removed after the backup, or restore with `--compromised`,
which removes them all. There it is also impossible to know what was already sent after the backup; a reminder whose time
passed at most two hours ago (the set delay limit) may arrive a second time, older ones are only shown as missed.

**A backup also brings back** deleted or edited notes and their sharing. Settings (`settings/` with the entity list and
the Home Assistant and tunnel tokens, OIDC, certificate and local CA) stay current within the same installation; only
what is missing is filled in from the backup (certificate with its key and CA with its key always as a pair). Into
another installation the settings are taken from the backup. A restore of the company part (`--work`) never changes the
family settings (update choice, tunnel, parts turned on), wherever the backup comes from. The Home Assistant address and
the public address (`ha/ha.json`, `shared/tunnel.json`) are never restored from a backup; set them again in the browser.
An older backup with values in `secrets/` and `config/` can also be restored; the files are converted into `settings/`
in the process. After a restore the local CA must have a certificate and a key that belong together; otherwise the
restore is not carried out and lists which files to move.

The temporary unencrypted database dump during a backup exists only in memory (`tmpfs` 1 GB). A larger database would
need the limit in `compose/compose.yaml` raised. During a restore a company backup is unpacked with the same capacity the
scheduler has (`compose/work-restore.yaml`: `tmpfs` 1 GB, memory 2 GB); normal migrations keep their limits unchanged.
Docker Compose 2.24.4 or newer is required.

## Restart after an outage

The services have `restart: unless-stopped`, so they come up by themselves when Docker starts (except those you stopped
with `./hub stop`). What matters is that Docker starts after a restart:

- **Linux:** `sudo systemctl enable docker`.
- **macOS with Colima:** `brew services start colima` starts Colima **only after a user logs in**.
  Without a login it is started by the LaunchDaemon below.

### Colima without login (macOS)

> **Verification status:** the script, the syntax of its plist (`plutil -lint`) and writing and deleting the file in a
> substitute folder are tested. **Neither installation into the system nor a restart of a physical Mac has been carried
> out.** It is therefore not verified that Colima really comes up from the LaunchDaemon without a login; only the test
> below will show that.

**FileVault:** with FileVault on, the disk is not mounted after a restart until someone enters the password at the Mac.
Until then no LaunchDaemon and no Hub runs. Check the state with `fdesetup status`. For unattended operation either turn
FileVault off (the data on the disk is then not protected against theft), or expect that after an outage someone has to
enter the password. `sudo fdesetup authrestart` skips the prompt only for one planned restart; it does not help after a
power failure.

```bash
sh deploy/macos/colima-daemon.sh print            # only prints the plist, changes nothing
sudo sh deploy/macos/colima-daemon.sh install     # writes /Library/LaunchDaemons/cz.familyhub.colima.plist
sh deploy/macos/colima-daemon.sh status
sudo sh deploy/macos/colima-daemon.sh uninstall
```

Options: `--profile NAME` (a Colima profile other than the default), `--user NAME` (default is the one who ran `sudo`),
`--colima PATH`. `install` neither starts nor stops a running Colima; the service takes effect after a restart. Colima
that crashed with an error is started again after 60 s; after a deliberate `colima stop` it does not start by itself.
The service's output is in that user's `~/Library/Logs/familyhub-colima.log`.

### Restart test

The Hub will be unavailable for a few minutes during the test.

1. `fdesetup status` must report `FileVault is Off`. With `On` the test does not pass without entering the password.
2. `sh deploy/macos/colima-daemon.sh print`, check the user and the path to `colima`, then
   `sudo sh deploy/macos/colima-daemon.sh install`.
3. If Homebrew starts Colima (`brew services list`), turn that off: `brew services stop colima`. This stops Colima
   immediately and the Hub does not run until the restart.
4. The Mac should switch itself on after a power failure: `sudo pmset -a autorestart 1`.
5. `sudo shutdown -r now`. **Do not log in at the Mac**, and turn off automatic login too.
6. After 5 minutes, from **another** computer:
   `curl -fsS --cacert ca.crt https://<hub-address>:8470/readyz` must exit with code 0. For an installation reachable
   only locally through a tunnel: `curl -fsS https://<public-address>/.well-known/oauth-protected-resource/mcp`;
   without a tunnel connect to the Mac over SSH and try `curl -fsS http://127.0.0.1:8470/readyz`.
7. Over SSH: `stat -f %Su /dev/console` must print `root` (nobody is logged in at the screen),
   `sh deploy/macos/colima-daemon.sh status` a loaded service and `./hub doctor --prod` no `CHYBA` (error).
8. On a desktop Mac also try cutting the power: unplug, plug in and repeat steps 6 and 7.
9. Only now log in to the Mac. Within a few minutes `./hub doctor --prod` should show, for the update helper, a time
   (UTC) from after the login. On macOS the helper is a LaunchAgent: **it does not run without a logged-in user**, so
   until login neither the update button nor automatic updates work, and after an hour `doctor` points this out with a
   warning. The Hub itself does not depend on it.

Write down the date, the macOS and Colima versions and the result. When the Hub does not come up, look into the service
log and run `colima start` by hand; to return to the original state use `uninstall` and `brew services start colima`.

#### Restart test record

**Status: the test has not been carried out yet.** None of the entries below is documented; whoever carries out the test
fills them in. The watchdog must be running on another computer during the test (section below), so that both
notifications arrive.

| Item | Value |
|---|---|
| Who carried out the test | _not filled in_ |
| Date | _not filled in_ |
| Mac, macOS, Colima (versions) | _not filled in_ |
| FileVault (`fdesetup status`) | _not filled in_ |
| Time of restart | _not filled in_ |
| Time of the first successful request from another computer (`/readyz`) | _not filled in_ |
| Time of the outage notification | _not filled in_ |
| Time of the recovery notification | _not filled in_ |
| Nobody was logged in (`stat -f %Su /dev/console`) | _not filled in_ |
| `./hub doctor --prod` after the restart | _not filled in_ |
| Update helper runs after login (`./hub doctor --prod`) | _not filled in_ |
| Result (passed / failed) and note | _not filled in_ |

When the Hub comes up before the watchdog has made three failed checks, no notification arrives; write that down and
cause an outage for the report with a longer power-off (step 8).

### Outage alerts from another computer

The Hub cannot report its own outage. `deploy/watchdog/hub-watchdog.sh` (only `sh` and `curl`) belongs on **another**
computer: after three failed checks in a row it sends one outage alert, and after recovery one alert that it is back.
When an alert cannot be delivered, it sends it on the next run.

```bash
mkdir -p ~/hub-watchdog && cp deploy/watchdog/hub-watchdog.sh ~/hub-watchdog/   # on the watching computer
(umask 077; cat > ~/hub-watchdog/webhook)      # paste the webhook address, Enter, Ctrl-D
~/hub-watchdog/hub-watchdog.sh --url https://<hub-address>:8470/readyz --cacert ~/hub-watchdog/ca.crt \
  --webhook-file ~/hub-watchdog/webhook
```

- **Check address from the private network:** `/readyz` on the Hub's network address; copy `ca.crt` from
  `$HUB_HOME/prod/ca/`. `/readyz` requires no sign-in and also fails when the API runs but the database or schema are
  not ready. Do not use `/healthz` for monitoring: it answers 200 even when the database is unavailable. An
  installation listening only on `127.0.0.1` cannot be watched from another computer this way.
- **Public tunnel (a separate second watchdog):** the public address offers neither `/readyz` nor `/healthz`. A second
  run with its own `--state` watches
  `https://<public-address>/.well-known/oauth-protected-resource/mcp` (without `--cacert`):

  ```bash
  ~/hub-watchdog/hub-watchdog.sh --url https://<public-address>/.well-known/oauth-protected-resource/mcp \
    --webhook-file ~/hub-watchdog/webhook --state ~/hub-watchdog/state-tunnel
  ```

  It only verifies that the tunnel and the public listener respond, **not the database**. Without its own `--state` the
  two watchdogs would overwrite each other's state.
- **Webhook:** the file must have `0600` permissions; the address does not appear in arguments or in output. It sends
  `{"text": "..."}` (Slack, Mattermost). For other services use `--notify-cmd PROGRAM`, which receives the text as its
  only argument.
- **Repetition:** examples for cron, launchd and a systemd timer are in `deploy/watchdog/examples/`.
- **Delivery test:** run it once with a non-working address and the options `--fails 1 --state /tmp/test`.
  An outage alert must arrive.

The script does not report its own outage: when the watching computer or its network is down, nothing arrives.

## Diagnostics (`./hub doctor`)

- **Nodes:** a node is available only when it is not revoked, has reported in the last 90 s and has no recorded problem,
  the same as in the application. For a node with a problem (for example an `engine` different from the one registered)
  the reason and `WARNING` (warning) are printed. With the company part on, the nodes of the company database are
  evaluated the same way (`./hub status` lists them separately). A required worker (`work-worker`, in demo the simulator
  and applier) that is not registered, or is revoked without a replacement, gives `WARNING`; for the company one
  `./hub work disable` and `./hub work enable` help, for the demo `./hub install --demo`. Revoked optional and replaced
  nodes are not reported by doctor. An unavailable company database is `CHYBA` (error).
- **Backups:** the limits follow the set interval (`./hub backup-schedule`), separately for both parts.

| State | Result |
|---|---|
| last backup younger than interval + 1 h | `OK` |
| older than interval + 1 h | `WARNING` |
| older than two intervals + 1 h | `CHYBA` |
| the last backup's file is missing or empty, or the record is damaged | `CHYBA` |
| no successful backup and the last attempt failed | `CHYBA` |
| no successful backup yet (fresh installation) | `WARNING` |
| the last attempt failed, but an earlier backup is within limits | `WARNING` |
| `scheduler` is not running, or `work-scheduler` with the company part on | `CHYBA` |

- **Update helper:** turned off is fine. Turned on but silent for an hour is `WARNING`; the log is in
  `$HUB_HOME/<environment>/update-agent/agent.log`.
- **Unfinished installation** is `CHYBA`; run the same `./hub install` command again.

## Update and rollback

```bash
./hub update /path/family-ai-hub-1.3.0.tar.gz --prod   # or just the version number
./hub rollback --prod
```

For a version number the package is looked for in the current directory, next to `./hub`, in `dist/` and in
`$HUB_HOME/downloads`; `update` itself downloads nothing from the internet (only the helper below does).

**Verifying origin.** If the installed release has a key (`config/release-keys.txt`), `update` verifies the signature
**before unpacking**, the same way the helper does, with the keys and tool of the installed version. The other two
release files must lie next to the package under their own names (`family-ai-hub-X.Y.Z.manifest.json` and
`.manifest.json.sig`), and the package must not be renamed. A missing or invalid signature, an older version or too big a
jump mean rejection and nothing changes; go back to an older version with `./hub rollback`.
Install your own unsigned build only explicitly: `./hub update --unsigned FILE` (prints a warning and the SHA-256). If
the installed release has no key (1.0.0 too), `update` continues but says that the origin cannot be verified and prints
the package's SHA-256 for comparison.

Verification protects you only when it is done by code you already trust: run `./hub update` from your **existing**
folder. If you run it from a newly unpacked package, first compare (before unpacking) `shasum -a 256 FILE` with the value
from the release announcement. After updating from the existing folder, run `./hub update-agent enable` in the new folder
so the helper gets the new tools.

### Files key

Attachments and calendar sign-in data are encrypted with the key `secrets/files_key`. Older releases did not have it; the
new release creates it by itself, even when the update is run by `./hub` from the existing folder (step `gateway-key` in
`compose.yaml`). An existing key is never replaced, and the interface receives it as a copy in its own `files-key`
volume; a lost file is restored from that copy on the next start.

`./hub` 1.2.0 does not restore the file `secrets/files_key` when restoring a newer backup. The backup therefore also
carries the key as `config/files_key`, from where the next update to a new release (or a restore with the new `./hub`)
takes it over. A restore into another installation and `restore --check` take the key from the backup wherever it is in
it. When `./hub doctor` reports that the files cannot be opened:

1. If `$HUB_HOME/<environment>/config/files_key` holds the key from a backup, move `secrets/files_key` elsewhere and run
   `./hub stop` and `./hub start`.
2. Otherwise restore the backup the files come from (`./hub restore --replace`), with `secrets/files_key` moved away; the
   restore takes the key from the backup. The key cannot be obtained without a backup.

`update` further verifies `SHA256SUMS` (corruption check) and the architecture, saves the current version's image, makes
an encrypted backup and a copy of the database, runs migrations and checks health **without a published port**. The
version number is switched only after a successful check; until then nothing can be written and the Hub does not respond
for a few minutes. When the new version does not come up, the database is restored from the copy along with the original
version, whatever the migrations did. A company part that is turned on is backed up and checked together with the family
one; its failure does not revert the family part, only a warning is printed.

Before switching the version (for `update` and `rollback`), all required services of the new version must come up
(interface, HA adapter, public listener, backup scheduler, in demo the simulator) and the interface's address must be
available; otherwise the original version and data are restored. After the switch nothing is reverted any more, so that
nothing users wrote in the meantime gets lost: when the Hub is not published or a required service is not running, the
command fails (version and data are committed) and you need to remove the cause and run `./hub start` and
`./hub doctor`.

`rollback` returns only the programs if the schema of both databases is compatible (the data stays). Otherwise it
requires `--confirm-restore` and retyping the environment name: it verifies the backups from before the update, saves the
current state as `pre-rollback-` and restores the backups (the company ones too) the same way as `restore --replace`,
including carrying over revocations. **Everything else written after the update is lost.** A wrong key, a damaged backup
or an error during the restore change nothing.

Compatibility has three outcomes: yes, provably no, cannot be determined. When the database does not respond or its
schema cannot be read, `rollback` fails and does not offer a data restore, not even with `--confirm-restore`.
Check `./hub status` and `./hub logs postgres` and repeat the command.

**Image for rollback.** So that a rollback works even after `docker image prune -a`, the image of a release you can
return to is saved to `$HUB_HOME/<environment>/releases/<version>/image.tar.gz` with a checksum (about 16 MB per release
on arm64). Archives of older releases are deleted. From source code only the version the sources themselves have is
built, never an older number.

Two builds of a package can have the same version number. Each therefore carries a unique identifier (file `BUILD_ID` and
image label `cz.familyhub.build`) and its image is named `familyhub:VERSION-BUILD_ID`, so an installation from another
build on the same Docker does not overwrite it (from source code it stays `familyhub:VERSION`). When the image is missing
in Docker, `./hub` loads it from the package or from the saved archive, and when neither is at hand, it fails.
`./hub install` from another build of the same version does not overwrite a finished installation: repeat it from the
original package, or update with a package of a higher version number through `./hub update`. Likewise `./hub update`
rejects a package that has the number of the kept previous release but is a different build: it would overwrite the
release you can return to. Use `./hub rollback`, or a package with a higher number. The same build of the previous
release can be installed.

After an update use `./hub` from the new package. After moving from a release without the helper, `./hub update` in a
terminal offers it once (otherwise it prints how to turn it on).

### Updating from the Settings page (helper)

```bash
./hub update-agent enable --env prod    # once; status | disable | run
```

The web has no access to Docker. The helper runs on the computer with the Hub (launchd, on Linux a systemd user timer;
to run without login `sudo loginctl enable-linger`; on macOS it runs only after a user logs in), reads requests from the
pages **Updates** and **Parts of the Hub** every 2 minutes and writes the state. From the web it
accepts only an action and a version number.

- The release source is `config/update-feed.txt` from the package, or `HUB_UPDATE_FEED` in `env` (only `https://`).
  While it is empty, the page reports that no source is set.
- It checks once a day and on the button. It installs only a release signed with a key that the **installed** version
  knows (`config/release-keys.txt`), and only a newer one.
- When the new version is already installed and the data committed, but the Hub cannot be started (for example, a port in
  use), the web reports failure and asks you to run `./hub start` and `./hub doctor` on the computer with the Hub. The
  version is not considered bad.
- Automatic mode installs within the chosen window in the installation's time zone. A version that failed, or that you
  came back from with `./hub rollback`, it does not try again by itself; the button can. Just before installing (after
  downloading and verifying), the mode and window are checked again; if they no longer apply, installation waits for the
  next window. If the download itself regularly took longer than the window, automatic installation would never happen:
  widen the window, or update with the button.
- An interrupted update (computer switched off) is completed by rolling back on the next start, and reported.
- Details of the last operation are in `$HUB_HOME/<environment>/update-agent/last.log`.
- After restoring a backup into another installation the mode is manual and the helper has to be turned on again.

**Updating from release 1.0.0** (settings move into `settings/`): run `./hub update` from the **new** package. The old
`./hub` cannot do the move, so its update fails and returns the original version. Also run `./hub rollback` from the new
package: the old one would leave the values in `settings/`, where release 1.0.0 does not look for them.

Building a release (on a development computer with Docker buildx, with emulation for the second architecture):
`scripts/build-release.sh 1.3.0`. It requires a clean working tree; `--allow-dirty` only for trials.

## Privacy and the host administrator

The application keeps private records separate even between adults. **Whoever administers the host** (Docker, files, the
database, or the backups with the recovery key) can, however, read everything. The installation owner in the Hub does not
have this right; the computer's administrator does. Tell everyone who uses the Hub.

The event overview in the web administration shows the installation owner their own events, management of accounts,
connections, nodes and backups, and events about notes, attachments, tasks and proposals that they are allowed to read
themselves. There is nothing about other people's private or deleted content, not even a time or identifier. The complete
`audit` table (identifiers, operations, times, no texts) is available only to the host administrator directly in the
database.

## Troubleshooting

| Symptom | What to do |
|---|---|
| `the Docker daemon is not running` | `colima start`, or start the Docker service |
| `Docker does not see the files in …` | see Colima shared directories above |
| `the file … points to the directory …, which does not exist` | put back the moved or deleted folder, or fix the path in `~/.family-ai-hub/location` |
| `Docker already has data of the environment …` | run the command with the `HUB_HOME` of the original installation, or choose another `--env` |
| `Docker has run out of address ranges` (`all predefined address pools …`) | see below |
| `port … is in use` | `./hub install ... --port N` |
| `there are several installations` | add `--demo`, `--prod` or `--env` |
| services did not start | `./hub status`, `./hub logs <service>`, `./hub doctor` |
| `permissions too open` | `chmod 700 .../secrets; chmod 600 .../secrets/* .../env` |
| lost demo node token (`secrets/node_token_*`) | `./hub install --demo` revokes the old node and creates a replacement (`simulator-2`, …) |
| `another ./hub operation is running` | at most one changing command runs per environment; wait for the other to finish. The next command takes over the lock of a killed process by itself. If the reported PID belongs to another program, delete `$HUB_HOME/.<environment>.lock` |
| warning about an unfinished restore or update | `./hub start`, see above |
| backup fails | `./hub logs scheduler`, free space, database size against the `tmpfs` limit |
| invitation expired | `./hub invite account` |
| tunnel not connected | `./hub logs cloudflared`, token, outgoing port 7844 |

### Docker network address ranges exhausted

Docker assigns every network a range from a limited pool (usually about 30 networks). One Hub installation uses 3
networks, 4 with the tunnel, and 2 more with the company part. Free what you do not need
(`./hub uninstall --env NAME`, or `docker network prune`, which deletes **all** unused networks, including those of other
projects), or enlarge the pool and restart Docker:

```json
{ "default-address-pools": [{ "base": "10.201.0.0/16", "size": 24 }] }
```

On Linux this goes into `/etc/docker/daemon.json`, with Colima into the `docker:` key in `colima start --edit`.
The chosen range must not collide with your network.
