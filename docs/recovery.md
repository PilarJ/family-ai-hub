# Recovery procedures

Procedures for three situations and a record of the tests that were actually carried out. Command details:
[operations.md](operations.md). The examples use the `--prod` environment.

## What to prepare in advance

- **The recovery key** off the computer (password manager or paper). A backup cannot be restored without it.
- **Copies of backups** off the computer (`hub-*.age`, and `work-*.age` for the company part). Copying is not
  automatic.
- **A release package** of the same or a newer version than the one the backup was made by.

## Lost or replaced computer

A new installation does not know what you revoked after the backup. So keep it reachable only from that computer until
you have checked access.

1. Install Docker, unpack the package and run `./hub install --prod`. Leave the address
   `127.0.0.1` and remote access off.
2. Copy the backup and the recovery key to the new computer.
3. Trial: `./hub restore --prod --check BACKUP --key KEY`.
4. `./hub restore --prod --compromised BACKUP --key KEY`, confirm with the environment name. The data stays
   complete; sign-ins, tokens, publications for the panel and voice, phone verifications and calendar connections are
   removed. Use the `--replace` option, which keeps them, only if you know for certain that you revoked nothing after
   the backup: the Hub sends reminders and synchronizes calendars immediately after the restore.
5. Company part: `./hub work enable --prod`, then the same with the `work-*.age` backup and the `--work` option.
6. Open `<Hub address>/settings` and check accounts and roles: passwords, roles and accounts come from the backup,
   including those you removed in the meantime. Disable them and change the passwords.
7. Only then make the Hub available to others (`./hub install --prod` with a different address) and set up
   Home Assistant and remote access (the addresses are not carried over), see [cloudflare.md](cloudflare.md).
8. `./hub doctor --prod`. After `--replace`, sign-ins, tokens and nodes from the backup remain valid. So after a
   computer theft revoke them (`./hub admin --prod connection list` and `connection revoke`), change passwords and
   replace the Home Assistant and tunnel tokens.

## Damaged database

1. `./hub doctor --prod` and `./hub logs postgres --prod`. Check free disk space.
2. Pick the last good backup and verify it with `restore --check`.
3. `./hub restore --prod --replace BACKUP --key KEY`. When the safety backup of the current state fails, the command
   asks you to retype `without backup prod`. Do so only knowing that the current state may be lost;
   revocations made after the backup may not be carried over, so check access.
4. When the database server does not start at all, first keep a copy of the volume and only then delete it:

   ```bash
   ./hub stop --prod
   docker run --rm -v familyhub-prod_pgdata:/from:ro -v "$PWD":/to alpine tar -czf /to/pgdata-damaged.tar.gz -C /from .
   ./hub uninstall --prod                      # removes containers, data and settings stay
   docker volume rm familyhub-prod_pgdata
   ./hub restore --prod --replace BACKUP --key KEY
   ```

   Revocations from the damaged database are not carried over in this case.

## Compromised application (normal restore, or `--compromised`)

| Situation | Command | What stays from the current state |
|---|---|---|
| damaged database or a mistake in your own data on the same installation | `--replace` | revocations made after the backup, passwords, identity links, roles, allowed tools, settings |
| suspicion that someone took control of the Hub (an account, password or setting you did not change) | `--compromised` | nothing |

A normal restore carries state over from the current database so that access you revoked after the backup does not come
back. After a compromise it is the other way round: the attacker's password or identity link would be carried over too.

1. Stop the whole Hub: `./hub stop --prod`. Turning off only remote access is not enough; the compromised application
   would keep running.
2. Pick a backup from **before** the compromise and copy it elsewhere. Scheduled backups of the compromised state
   gradually delete older ones.
3. Update to a fixed version only after the restore, not before it. Do not use `./hub rollback
   --confirm-restore` after a compromise: it restores the state from the pre-update backup and carries passwords,
   identity links and roles over from the current state.
4. `./hub restore --prod --compromised BACKUP --key KEY` (with `--work` for the company part), confirm with the
   environment name.

Only what is in the backup is taken. All sign-ins, tokens, connected applications, invitations and node tokens are
revoked, remote access stays off and updates are not installed automatically. The installation identifier in the current
database does not matter. With `--work` only the company part is restored; the settings of the family part (its remote
access too) stay, and the command prints what state it is in.

When a restore after a compromise is interrupted or fails, the services **stay stopped**: the current state is the
compromised one. `./hub start`, `update` and the update helper refuse it until the `restore --compromised` command
succeeds. Delete the file `compromised-family` (`compromised-work`) in the environment directory only if you know the Hub
was not compromised.

When both parts were compromised, restore them one after the other. After the first, everything stays stopped and the
command says what is still missing; the services start only after the second.

**Without a usable backup:**

- company part: `./hub work disable --prod`, then `./hub start --prod`. The family part runs, the company part stays off
  and `work enable` refuses to turn it on. When a backup turns up, restore it with
  `restore --compromised ... --work`; that turns the part on again.
- family part: a compromised state cannot be repaired. Set up a new installation (new owner password, new Home Assistant
  and tunnel tokens) and remove the old one after saving what you want to copy over by hand.

Treat everything the application could read as disclosed:

| Secret | What to do with it |
|---|---|
| `secret_key` (signs approval links), `adapter_key`, `metrics_token`, `db_app_password`; for the company part `work_secret_key`, `work_adapter_key`, `work_db_app_password` | replaced automatically |
| node tokens | revoked; built-in nodes get new ones |
| `oidc_client_secret` (sign-in through an identity provider) | generate a new one at the provider |
| Home Assistant token | revoke it in Home Assistant and save a new one |
| tunnel token | Refresh token in Cloudflare, only then turn remote access on |
| account passwords | change them; check accounts, roles and linked identities: what you revoked only after the backup has come back |

Whoever had `metrics_token` in monitoring copies the new value there from `secrets/metrics_token`.

After the restore: `./hub doctor --prod`, update to a fixed version, reconnect applications and your own nodes. A restore
does not address how the attacker got in.

## Bad release

1. When the new version does not come up, `update` itself returns the original version and the database from the state
   before the update.
2. When it came up but behaves wrongly: `./hub rollback --prod`.
3. If the command reports incompatible migrations, read what will be lost and run
   `./hub rollback --prod --confirm-restore`. The recovery key must be at the path named in the error.
4. `./hub doctor --prod`, then check signing in and the latest notes.

## Interrupted restore, update or rollback

1. Delete nothing, especially not `$HUB_HOME/prod/journal/`.
2. Run `./hub start --prod`. It reverts an uncommitted operation (database, files and version numbers), finishes a
   committed one and starts the services.
3. When the command fails (full disk, database does not start, operation record cannot be read), remove the cause and run
   it again.
4. `./hub doctor --prod`.

The state of the databases can be checked by hand:

```bash
docker exec familyhub-prod-postgres-1 psql -U hub -d postgres -c '\l'
```

`hub` is in use, `hub_prev` is the state before the operation in progress, `hub_restore` an unused attempt (the next
operation deletes it), `hub_kept_…` a database kept after an operation without a safety backup (delete it yourself once
you no longer need it).

## MCP servers after a restore

A restore must not bring back what was removed or narrowed after the backup. The table says, for every column, where its
value comes from after a restore:

- **same installation**: the current database can be read and shares at least one account with the backup,
- **other installation**: a new computer, or the current database shares no account with the backup,
- **unreadable**: the current database cannot be read,
- **after compromise**: a restore after a compromise, which takes nothing over from the current state.

"Backup" means unchanged from the backup, "current" the value from the database before the restore. In all four cases all
servers are off after the restore, and the owner turns them on one by one with the password.

| Table and columns | same installation | other installation | unreadable | after compromise |
|---|---|---|---|---|
| **mcp_servers**: the whole row of a server that no longer exists | does not come back (nor do its accounts, tools, permissions and applications) | backup | backup | backup (off, without accounts) |
| `id`, `created_at` | backup | backup | backup | backup |
| `slug`, `name`, `kind`, `url`, `auth_kind`, `header_name`, `account_mode`, `timeout_seconds` | current | backup | backup | backup |
| `allow_private` (access to the home network) | current | backup | off for remote servers; backup for local applications (it belongs to their connection) | off for remote servers; backup for local applications |
| `allow_wider_resource` | current | backup | off | off |
| `client_sealed`, `client_issuer` (manual client and its authorization server) | current | backup | backup | **deleted** |
| `enabled` | off | off | off | off |
| **mcp_accounts**: service accounts (`id`, `server_id`, `principal_id`, `auth_kind`, `sealed`, `status`, `expires_at`, `refresh_lease`, `refresh_until`, `created_at`) | only those that still exist, with current tokens; disconnected ones do not come back, and sign-ins the restore does not take over are signed out at the services | backup | **all deleted**, members connect them again | **all deleted** |
| the account with which the Hub calls a local application (the same columns) | current | backup | backup | **deleted**; a new one with new keys is created when you save the application |
| **mcp_tools**: `id`, `server_id`, `name`, `exposed`, `description`, `input_schema`, `source_digest`, `read_only_hint`, `destructive_hint`, `fingerprint`, `approved_description`, `approved_schema` | backup (refreshed at the next tool load) | backup | backup | `approved_description` and `approved_schema` empty, the rest from the backup |
| `class` (read, change, order) | current, an order does not go back to a weaker class | backup | backup; the tool is unapproved, you confirm the class again | empty; you confirm the class again |
| `present` | current | backup | backup | backup |
| `state` | an allowed one stays allowed only with the same approval and class as now, otherwise it is pending; a blocked one stays blocked | backup | blocked stay blocked, the rest await approval | blocked stay blocked, the rest await approval |
| `approved_fingerprint` | backup only when the tool stayed allowed, otherwise empty | backup | empty | empty |
| **mcp_grants** (`tool_id`, `principal_id`) | only permissions that are still valid now | backup | **all deleted** | **all deleted** |
| **mcp_connection_servers** (`connection_id`, `server_id`; a row hides a server) | backup and current, a hidden one stays hidden | backup | backup (later hiding is not known; servers are off and permissions deleted) | backup |
| **mcp_oauth_states** (`state_hash`, `connection_id`, `principal_id`, `server_id`, `household`, `sealed`, `expires_at`) | deleted | deleted | deleted | deleted |
| **mcp_confirmations**: `state` | pending ones are cancelled, ones being sent have an unknown state | same | same | same |
| `id`, `principal_id`, `connection_id`, `tool_id`, `account_id`, `tool`, `server_name`, `arguments`, `args_hash`, `same_hash`, `fingerprint`, `created_at`, `expires_at`, `decided_by`, `decided_at`, `result`, `error_code` | backup; orders created after the backup are missing from history | backup | backup | backup |
| **mcp_revocations** (`account_id`, `server_id`, `principal_id`, `server_name`, `url`, `kind`, `allow_private`, `sealed`, `attempts`, `failed`, `created_at`) | backup, plus pending sign-outs from the current database and sign-outs of accounts the restore does not take over | backup; the new installation sends the pending sign-outs | pending ones are dropped, nothing is revoked at services; `failed` records stay | pending ones are dropped, nothing is revoked at services; `failed` records stay |
| **mcp_apps**: the whole row of an application that no longer exists | does not come back; its data stays in the `apps-….age` archive | backup | backup | backup (stopped) |
| `server_id` | backup | backup | backup | backup |
| `definition` (kind, program, command, memory, CPU, names of secret values) | current | backup | backup | backup |
| `definition`: `internet`, `lan` | current | backup | **deleted**, you allow them again | **deleted**, you allow them again |
| `sealed` (secret values), `revision`, `state`, `remove_data` | current | backup | backup | `sealed` **deleted** (you enter them again), `revision` one higher, `state` stopped (a removed one stays removed), `remove_data` off |

Application data from the `apps-….age` archive is restored only to applications that are in the database after the
restore and are not removed.

Before the restore is committed, application data is unpacked next to the current data and takes its place only after
commit. When the restore is reverted, the unpacked copy is deleted. When the swap is interrupted or fails, the
applications stay stopped and `./hub start` finishes it (`./hub doctor` shows the state). When unpacking fails, the
restore continues, application data stays current and `./hub` says so.

## Tests carried out

28 December 2026, revision `8b30940` with uncommitted changes, macOS (arm64), Colima, demo environment `dev-r4` with the
company part on, packages 0.9.0 and 0.9.1 built with
`scripts/build-release.sh … --arch arm64 --allow-dirty` from the same sources, and a deliberately faulty 0.9.2.
An incompatible schema was simulated by lowering the `SCHEMA` number of the old release, image removal by
`docker rmi` (not `docker image prune -a`).

| Test | Result |
|---|---|
| Script tests without Docker (`bash scripts/hub-test.sh`) | passed |
| `restore --replace` while watching the port | no published port during preparation, swap and commit |
| `kill -9` during a restore after the swap, then `./hub start` | database and files restored, the added file removed |
| Restore after which the interface does not come up (faulty `entities.json`) | previous state restored |
| Company interface port in use during a restore | warning only, the restored data stayed |
| Update to the faulty release 0.9.2 | back to 0.9.1 with the database, version pointers unchanged |
| `kill -9` during an update, then `./hub start` | back to 0.9.0 |
| `rollback` after `docker rmi` of the old image, from a newer package | image loaded from the saved archive |
| `rollback --confirm-restore` with the company part | both databases from the pre-update backup |
| `restore --check` of a family and a company backup | passed, the company one including sign-in and the accounting query |
| Change of `entities.json` and `./hub start` | interface recreated, the new list applies |
| `backup-schedule --hours 1` | both schedulers have the new setting |
| Deleted simulator token, `install --demo` | replacement node `simulator-2`, worker runs |
| `tunnel enable` with an invalid token | listener check passed, the tunnel did not come up, setting reverted |

After these tests the way the operation record is written to disk changed (only the affected files instead of a
system-wide `sync`). Since then the script tests and acceptance tests A10 and A15 passed on revision `e032269`;
`kill -9` was tried again on 29 December, see below.

Additional tests on 29 December 2026 in a separate VM (2 vCPU, 4 GiB) on the tree of revision `e032269` before commit:

| Test | Result |
|---|---|
| Company backup with a 97 MiB database dump | with the earlier limits the restore failed; with `compose/work-restore.yaml` check 21 s, swap 34 s, data checksum matches |
| Restore of certificate and key in `tls/` into the same installation | the files came back from the backup |
| Interrupted first demo installation and repeating the command | the installation completed |

Test between two releases on revision `c5bf2ea`, 29 December 2026, the same VM, demo with the company part on.
Release 0.9.0 is this revision, 0.9.1 the same revision with one added incompatible migration, for the test only.
Data retention was followed on accounts created in both databases before and after the update. The whole test was last
repeated on 30 December 2026 on revision `e5a4480` with the same results.

| Test | Result |
|---|---|
| `kill -9` during `update` after the migration, then `./hub start` | back to 0.9.0, original schema and data, no unfinished operation |
| `update` to 0.9.1 | both databases migrated, `doctor` without errors |
| `rollback` without confirmation | refused with an explanation, nothing changed |
| `rollback --confirm-restore` | both databases in the pre-update state, the newer state saved as `pre-rollback-` |
| `kill -9` during `restore --replace` after the database rename, then `./hub start` | the pre-restore state returned, including newer data |
| `restore --replace` of the family part | data from the backup, company database unchanged |

An earlier test the same day between revisions `e032269` and `093d725` also verified a rollback without a data restore
when the schema is backward compatible. Image names and the way an update is recorded have changed since then.

Test after further fixes, 29 December 2026, the same VM, trial packages from the tree just before commit, production
installation with TLS on an address reachable only inside the VM. Repeated on 30 December 2026 on revision `e5a4480`
with packages 1.1.0 and 1.1.1.

| Test | Result |
|---|---|
| replacing your own certificate, then switching to the local CA | the server served the new certificate immediately |
| certificate with a foreign key | rejected, the original stayed in effect |
| second installation from a build of the same version, then `work enable` in the first | each ran from its own build |
| `update` with a different build of the saved previous release | rejected, the previous release's files unchanged; the same build passed |
| revoked company worker | `doctor` warned, after `work disable` and `work enable` it was available |
| `restore --replace` into the same installation | the certificate stayed |
| `restore --replace` into a new installation with a different certificate | it took over the certificate and CA from the backup, a client trusting the original CA connected |
| stopped database | `/healthz` 200, `/readyz` 503 |

During this test `doctor` reported four connection errors because it ran on the VM's host, from which the address inside
the VM is not reachable. This test therefore does not demonstrate an actual connection from a home network.

On 28 December (before the operation record was introduced) the following also passed: carrying over revocations at
restore, a foreign key, restore into a new installation and restore without a safety backup; they were not repeated live
in this form.

**Not tried:** the procedure with a database server that does not start (step 4), a real computer restart and power loss,
a restore on a physically different computer, a real Home Assistant and Cloudflare tunnel,
`docker image prune -a`, Linux, amd64.

Tests of release 1.1.0 on revision `e5a4480`, 30 December 2026, the same VM.

| Test | Result |
|---|---|
| the real 1.0.0 package with 300 notes and 20 tasks, `update` to 1.1.0 | all records stayed, the content checksum did not change |
| `rollback` to 1.0.0 and `update` again | no loss, no data restore |
| backup from 1.0.0 restored in version 1.1.0 | all records back |
| `kill -9` during a production update after the migration, then `./hub start` | back to 1.0.0 with the original schema and data |
| `update` with the old command from 1.0.0 | does not pass and returns 1.0.0 with the data |
| `uninstall --purge` of both environments | no container or volume remained |
| `--compromised` restore of the family and company parts, also interrupted | only the backup's content, sign-ins revoked, nothing runs until finished |
