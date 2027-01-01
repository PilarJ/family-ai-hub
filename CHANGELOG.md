# Changes

## 1.5.2

**New**

- The page for connecting an Apple calendar says step by step where to get the app-specific password for iCloud.

## 1.5.1

**Fixed**

- With automatic updates on, a new version can plainly be installed by hand too: the button is at the top of the page,
  says when the version would install itself, and no longer disappears while the Hub looks for new versions.
- After an update the Hub looks for new versions at once, so the settings page no longer shows the result of a check made
  by the previous version.

## 1.5.0

**New**

- **Your Google and Apple calendars are the family calendar.** A new event goes into a connected calendar, not into one
  only in the Hub. When the Hub may not write to any connected calendar of the space, it refuses the event and says
  which one to allow.
- **Several at once.** After signing in you tick all the calendars you want and set who sees them, whose they are and
  whether the Hub may write.
- **Common and personal calendars.** A calendar can belong to a person; its events then count as theirs in lists,
  overlaps and the morning summary. Each space can have a default calendar.
- **Every adult connects their own account** and manages only that one. For Google the client entered by the owner is
  enough.
- **Changes are sent within seconds**, and Google and CalDAV calendars are read every 5 minutes instead of 15. An event
  says when it is waiting to be sent or when sending failed.

**Changed**

- A space with a connected calendar that is only read used to get a calendar of its own in the Hub with the first
  event. Now the event is refused until you allow writing or choose another calendar.

**Removed**

- The energy module was removed, energy belongs in Home Assistant. Its stored data stays in the database unused.

Synchronization is still verified only against simulators, see
[docs/calendar-setup.md](docs/calendar-setup.md). The upgrade from 1.4.0 changes the database (migration 0023) and has
no special steps.

## 1.4.0

**New**

- **English and Czech.** The web, notifications, the texts for AI clients and `./hub` are in one language per
  installation. A new installation asks for it, an existing one stays Czech; `./hub language en --prod` changes it.
- **Updates from GitHub.** Releases are signed and the Hub knows where to find them, so the button in the settings and
  automatic updates work from this version on.
- The guides and the API descriptions are in English.

**Fixed**

- The settings page no longer reloads while you are writing into a form, for example when creating a dashboard account.

The upgrade from 1.3.0 has no special steps and does not change the database.

## 1.3.0

The Hub now runs the whole household, not just memory. The upgrade steps from 1.2.0 are in
[docs/upgrade-1.3.0.md](docs/upgrade-1.3.0.md), the modules are described in
[docs/modules.md](docs/modules.md).

**New**

- **Notifications without AI**: reminders, quiet hours, an inbox in the Hub and the phone through Home
  Assistant with Done and Postpone buttons. After an outage each arrives once; an old one is recorded as
  missed.
- **Family tasks**: due dates, repetition including rotating people, templates, each person separately or
  anyone.
- **Shopping lists** with merging of items and transfer to Rohlík through its MCP server. The Hub orders
  nothing by itself.
- **Property and servicing**: cars, devices, readings, maintenance plans, roadworthiness inspection, motorway
  vignette, costs.
- **Calendar** with overlaps, picking up children, blocking time for a task, and connections to iCloud,
  CalDAV, Google and ICS.
- **Documents, warranties and inventory**, including what has been lent to whom.
- **Meal plan** with recipes, dietary restrictions and export of ingredients to shopping.
- **Children's chores** with points and rewards, **pets**, **subscriptions**, a **family album**,
  **energy** with a recommended time for appliances, and a **morning digest**.
- **Dashboard in Home Assistant**: a custom integration with tasks, shopping, calendars and sensors.
- **Access from the home network for the dashboard**: an optional small gateway on port 8474 passes only the
  integration's calls with the panel token; the Hub itself stays on 127.0.0.1. It does not switch itself on.
- Every module has the same functions in the web, over MCP and over REST, and can be switched off.
  Attachments are encrypted.

**Changes**

- The home page of the web is **Today**. Notes and tasks for AI stayed at their addresses.
- Older versions cannot restore a backup from 1.3.0: they would not know the new access grants and would
  bring back revoked ones too.
- The `api` service may use 512 MB of memory (previously 256 MB), because of large photos.
- The original eight MCP tools have the same shape as in 1.2.0.
- The list of open tasks shows only the missed, today's and the next occurrence of a repetition.

## 1.2.0

The upgrade steps from 1.1.0 are in [docs/upgrade-1.2.0.md](docs/upgrade-1.2.0.md).

**New**

- **MCP servers**: in **Settings** the owner connects a remote server (sign-in with a token, a
  header or OAuth) and allows members individual tools. Orders and payments are confirmed by a person on a
  Hub page.
- **Deciding about tools in bulk**: you classify a server's new tools and allow them to members in one form
  with one password.
- **Local applications** (a container image, an npm or PyPI package in an exact version): each in its own
  container, with outbound access only where you let it. Images are downloaded only from listed registries;
  `./hub apps allow-registry HOST` allows another, `./hub apps allow-local` an image from this computer.
- The data of local applications is backed up in a second file next to the main one.
- A pre-publication check and preparation of a public repository (`scripts/publish-*.sh`).

**Changes**

- The whole part is off after the update; it is switched on in **Settings**.
- `./hub restore --compromised` additionally cancels the permissions and sign-ins of MCP servers, removes
  stored secrets and network access from applications, and leaves the whole part off.
- `./hub backup` asks a running application installation to give way, and does not end with an error.
- The test child in the demo is called Matýsek (Matty in English); an earlier demo keeps the one it has.

## 1.1.0

The main thing: after installation, ordinary setup is done in the browser and new versions can be installed
from it. The upgrade steps from 1.0.0 are in [docs/upgrade-1.1.0.md](docs/upgrade-1.1.0.md).

**New**

- A **Settings** page (owner only and home network only): connecting Home Assistant and choosing
  what the Hub may read from it, remote access through Cloudflare, a token and commands for Claude Code,
  switching parts of the Hub on. Changes apply without a restart.
- **Updates from the browser**: with a button, or automatically in a night window. A small helper on the
  computer running the Hub installs them, only a release signed with a known key and only a newer one. If the
  new version does not come up, the original one returns.
- Search as you type in notes and tasks at the same time; it also finds the start of a word and a common
  typo.

**Changes**

- Before a sensitive change (credentials, permissions) the Hub asks for the password again.
- The Home Assistant token is saved and read only by the service that reads the household; the web service
  has no access to the stored file at all.
- Remote access is switched on from the web only after the running public service confirms that it serves
  the entered address.
- Settings that used to be in the `env`, `secrets/` and `config/entities.json` files move by themselves to
  the `settings/` folder during the upgrade.
- The installation wizard checks every answer immediately and also asks about updates from the browser.
- `./hub` uses values written through the web only if they have the right shape; `./hub doctor` reports the
  others.
- `./hub restore --compromised` for recovery after an attack: it takes nothing over from the current state,
  cancels all sign-ins and tokens and switches off remote access.
- A damaged file in `settings/` does not stop a restore, backup or update; both the backup and `./hub doctor`
  say that it is incomplete and what is missing. A finished backup is test-read before older ones are removed.
- Recovery after an attack replaces the secret keys the Hub creates by itself, and leaves the services
  stopped after an interruption.
- Migrations reset the settings of the application's database role to their defaults.
- Update and rollback verify before committing that the required services come up and that the port can be
  taken. If the Hub still is not published after committing, the command says so and does not report success.
- A settings change saved just before an update or restore is not lost on rollback.
- Restoring the company part does not change the family's settings.
- An incomplete backup does not push out the last complete one.
- `./hub update` verifies the package signature if the installed release knows the key. Otherwise it says
  that the origin cannot be verified and prints the package's SHA-256.
- An automatic update does not start if the night window closes or the mode changes during the download.
- `./hub status` does not rely on unverified data from files written by containers.
- `./hub start` really publishes the Hub after an occupied port is freed; previously it could report an
  unreachable Hub as running.
- A Hub listening on a local address other than `127.0.0.1` shows the correct address.
- A crashing application no longer blocks an update from the browser; a running database is enough.
- The project licence is MIT.

**Watch out for**

- From 1.0.0, update with the `./hub` command from the **new** folder. The old command does not finish the
  update and returns the original version.
- Updates from the browser start working once a release carries the source address and the public key.

## 1.0.0

First release: shared memory and tasks with approvals for AI clients (MCP and REST), accounts for adults,
children and voice with separate private records, reading chosen entities from Home Assistant, sign-in with a
password or through an external provider, remote access through Cloudflare Tunnel, encrypted backups and
restore, update and rollback from the terminal, a separate company part.
