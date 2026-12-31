# Upgrading from 1.2.0 to 1.3.0

Data, accounts, passwords, settings and connected applications stay. The Hub will be unavailable for a few
minutes. After the update, tasks, shopping lists and the calendar are on. The other new modules are **off**.

From 1.0.0 and 1.1.0 you can upgrade directly the same way; what the versions in between brought is described
in [CHANGELOG.md](../CHANGELOG.md).

## Before you start

1. Open Terminal.
2. Go to the **old** Hub folder (the one you installed from or last updated from) and check that the Hub is
   running:

   ```bash
   ./hub doctor --prod
   ```

   It should end with `Chyby: 0` (errors: 0). (If you have a test installation, write `--demo` instead of
   `--prod`.)
3. Check that the **backup recovery key** (`recovery-key.txt`) is also stored off this computer.

**Do not delete the old folder.** Sometimes it holds the data too (the `.hub-data` subfolder).

## Upgrade

1. Save the file `family-ai-hub-1.3.0.tar.gz` into one folder (for example Downloads). If
   `family-ai-hub-1.3.0.manifest.json` and `family-ai-hub-1.3.0.manifest.json.sig` come with it, save them
   next to it and do not rename them.
2. **Before unpacking**, compare the file's checksum with the SHA-256 value from the hand-over message. The
   value must arrive by a different route than the file itself:

   ```bash
   cd ~/Downloads
   shasum -a 256 family-ai-hub-1.3.0.tar.gz
   ```

   (On Linux `sha256sum`.) If it differs, do not unpack the file.
3. Unpack it, go to the new folder and run the update:

   ```bash
   tar -xzf family-ai-hub-1.3.0.tar.gz
   cd family-ai-hub-1.3.0
   ./hub update ../family-ai-hub-1.3.0.tar.gz --prod
   ```

The command first verifies the origin of the package, depending on what the installed release can do:

- **It has a release key:** it verifies the signature. Without both files next to the package, or with a bad
  signature, it ends and changes nothing.
- **It has no key** (1.2.0 was also released this way): it says that the origin cannot be verified and prints
  the SHA-256. That is why step 2 matters.

The `--unsigned` option switches signature verification off. It is only for your own builds from source code.

Finally verify the result:

```bash
./hub doctor --prod
```

If you have both a demo and a production installation on the computer, repeat the update with `--demo`.

## What to do after the update

1. **Modules.** In the web, **Vše, Moduly** (All, Modules; `/settings/modules`), switch on what you want to
   use: meal plan, property and servicing, documents and warranties, inventory, energy, pets, children's
   chores, subscriptions, album, morning digest. Switching a module off does not delete data. The description
   is in [modules.md](modules.md).
2. **Claude and other clients.** The connection stays. They see the new tools after the connector is
   refreshed (in Claude disconnect and reconnect, or start a new chat).
3. **Phone notifications.** Connect Home Assistant in **Nastavení** (Settings), and on the
   **Upozornění, Nastavení** (Notifications, Settings) page add a phone and copy the code that arrives on it.
4. **Dashboard in Home Assistant.** The steps are in
   [home-assistant-integration.md](home-assistant-integration.md). Home Assistant has to be able to reach the
   Hub over the network. A Hub that listens only on 127.0.0.1 you open to it on that page with the option
   **Přístup z domácí sítě** (Access from the home network), or with `./hub panel on`: only port 8474 and only
   what the integration uses. The update does not switch it on by itself and opens nothing to the network.
5. **iCloud and Google calendars.** The steps are in [calendar-setup.md](calendar-setup.md).

The update creates a new secret file `secrets/files_key`, used to encrypt attachments. It is in every backup
and you do not need to copy it anywhere out of the environment.

## If it fails

If the new version does not come up, the Hub returns to the original one by itself, with the data, and prints
the error. If the update is interrupted by the computer shutting down, run `./hub start --prod` from the new
folder. If the command prints that the version and data are committed but the Hub is not available, remove the
printed cause (usually an occupied port) and run `./hub start --prod` and `./hub doctor --prod`.

If cleanup cannot be finished after a committed update (the command warns about the `hub_prev` database, the
web shows **čeká na úklid**, waiting for cleanup), the Hub runs but does not send reminders or synchronize
calendars by itself (if only the company part remains to be cleaned up, those keep working). Remove the printed
cause and run `./hub start --prod` and `./hub doctor --prod`.

Until the new version is committed, it sends no notifications and writes to no external calendars.

## Going back to 1.2.0 by hand

From the **new** folder:

```bash
./hub rollback --prod
```

The database stays unchanged and nothing is lost. But 1.2.0 does not know the new modules: their data is
stored, only not visible, and **reminders are not sent**. After updating again they are back.
**1.2.0 cannot restore backups made by 1.3.0** (it ends with the message `nepodporovaná verze formátu zálohy
2`, unsupported backup format version 2, and changes nothing). This is intentional: a restore in 1.2.0 does
not know about calendars, phones or what is published to the panel and voice, so it would also bring back a
replaced password, a calendar write that was switched off or a removed phone. You can restore such a backup
once the installation runs 1.3.0 or newer again: update first, then restore (`./hub restore` from 1.3.0 or
newer). On a new computer install 1.3.0 straight away.

**Do not restore backups that 1.2.0 itself makes after a rollback in 1.2.0 either.** They contain the whole
database including the calendars, phones and publications from 1.3.0, and 1.2.0 cannot reject them: access
revoked after such a backup would come back. For these too, update to 1.3.0 first and restore there. In 1.2.0
restore only backups from before the first update to 1.3.0.

A restore learns what was revoked after the backup only from the **current database of the same
installation**. On a new computer or after losing the database it does not have it, so everything that was
valid at the time of the backup comes back: publications to the panel and voice, paired phones, connected
calendars and sign-ins. If you revoked something in the meantime and do not know exactly what, restore with
`./hub restore --prod --compromised BACKUP --key KEY`. It cancels sign-ins, publications, phone verification
and calendar connections, and you set them up again. Passwords, roles and accounts stay as in the backup, so
first keep the new computer reachable only by itself and check them. The steps are in the
[recovery protocol](recovery.md#lost-or-replaced-computer).

Whoever updated directly from **1.0.0 or 1.1.0** cannot go back without loss: the rollback restores the backup
from before the update and everything written after it disappears. The command says so in advance and changes
nothing without `--confirm-restore`.
