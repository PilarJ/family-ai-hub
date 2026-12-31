# Upgrading from 1.0.0 to 1.1.0

Data, accounts, passwords and connected applications stay. The Hub will be unavailable for a few minutes.

## Before you start

1. Open Terminal.
2. Check that the Hub is running. Go to the **old** Hub folder (the one you installed from) and run:

   ```bash
   ./hub doctor --prod
   ```

   It should end with `Chyby: 0` (errors: 0). (If you have a test installation, write `--demo` instead of
   `--prod`.)
3. Check that the **backup recovery key** (the file `recovery-key.txt`) is also stored off this computer.

**Do not delete the old folder.** Sometimes it holds the data too (the `.hub-data` subfolder).

## Upgrade

1. Save the file `family-ai-hub-1.1.0.tar.gz`, for example to Downloads.
2. **Before unpacking it**, verify that it is exactly the file you were given. Version 1.0.0 cannot verify
   release signatures, so this is the only check of origin:

   ```bash
   cd ~/Downloads
   shasum -a 256 family-ai-hub-1.1.0.tar.gz
   ```

   (On Linux `sha256sum family-ai-hub-1.1.0.tar.gz`.) The printed string of 64 characters must match the
   whole SHA-256 value in the hand-over message you received with the package. If you do not have the value or
   it differs, do not unpack the file and ask for it again. Compare with a value that arrived by a different
   route than the file itself.
3. Unpack it and go to the new folder:

   ```bash
   tar -xzf family-ai-hub-1.1.0.tar.gz
   cd family-ai-hub-1.1.0
   ```

4. Run one command:

   ```bash
   ./hub update ../family-ai-hub-1.1.0.tar.gz --prod
   ```

   You must run it from the **new** folder, as above.

## What you will see

Lines like these are printed one after another:

```
Varování: nainstalované vydání nemá klíč pro ověření podpisu, původ balíčku nelze ověřit...
SHA-256 balíčku: ...
Ukládám image verze 1.0.0 pro případný návrat...
Zálohuji stav před aktualizací (1.0.0 -> 1.1.0)...
Zkouším verzi 1.1.0 bez zveřejnění (migrace a kontrola zdraví)...
Aktualizováno na 1.1.0. Záloha před aktualizací: ...
Zapnout aktualizace z prohlížeče? (ano/ne) [ano]:
```

In English: warning that the installed release has no key to verify the signature, so the origin of the
package cannot be verified; SHA-256 of the package; saving the 1.0.0 images for a possible rollback; backing
up before the update; trying 1.1.0 without publishing it (migration and health check); updated to 1.1.0, with
the backup taken before the update; switch on updates from the browser? (yes/no) [yes].

The warning at the start is expected when coming from 1.0.0; the printed SHA-256 is the same one you compared
in step 2. For the last question Enter is enough. The helper then runs on the computer every two minutes and
the next version can be installed from the page. If the system refuses the helper, a warning is printed; the
Hub runs anyway.

Finally verify the result and open the Hub in the browser as usual. The settings are at
`<Hub address>/settings`.

```bash
./hub doctor --prod
```

For a few minutes after the update `doctor` may warn that the helper has not reported yet. That is fine, it
first runs within two minutes; then repeat the command.

If you have both a demo and a production installation on the computer, repeat the command with `--demo`.

## If it fails

If the new version does not come up, the Hub returns to 1.0.0 by itself, with the data, and prints the error.
You need to do nothing else; copy the error and try the command again later. If the update is interrupted by
the computer shutting down, run `./hub start --prod` from the new folder. If the command prints that the
version and data are committed but the Hub is not available, it no longer returns to 1.0.0 by itself: remove
the printed cause (usually an occupied port) and run `./hub start --prod` and `./hub doctor --prod`.

## Going back to 1.0.0 by hand

From the **new** folder:

```bash
./hub rollback --prod
```

Data written after the update stays. If that were not possible without restoring from a backup, the command
says so, changes nothing and lists what would be lost. You switch off the update helper with
`./hub update-agent disable --prod`.
