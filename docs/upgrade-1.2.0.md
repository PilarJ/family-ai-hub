# Upgrading from 1.1.0 to 1.2.0

Data, accounts, passwords, settings and connected applications stay. The Hub will be unavailable for a few
minutes. The new MCP servers and local applications are **off** after the update.

From 1.0.0 you can upgrade directly the same way; what 1.1.0 brought is described in
[CHANGELOG.md](../CHANGELOG.md).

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

1. Save the file `family-ai-hub-1.2.0.tar.gz` into one folder (for example Downloads). If
   `family-ai-hub-1.2.0.manifest.json` and `family-ai-hub-1.2.0.manifest.json.sig` come with it, save them
   next to it and do not rename them.
2. **Before unpacking**, compare the file's checksum with the SHA-256 value from the hand-over message. The
   value must arrive by a different route than the file itself:

   ```bash
   cd ~/Downloads
   shasum -a 256 family-ai-hub-1.2.0.tar.gz
   ```

   (On Linux `sha256sum`.) If it differs, do not unpack the file.
3. Unpack it, go to the new folder and run the update:

   ```bash
   tar -xzf family-ai-hub-1.2.0.tar.gz
   cd family-ai-hub-1.2.0
   ./hub update ../family-ai-hub-1.2.0.tar.gz --prod
   ```

The command first verifies the origin of the package, depending on what the installed release can do:

- **It has a release key:** it verifies the signature. Without both files next to the package, or with a bad
  signature, it ends and changes nothing.
- **It has no key** (1.1.0 was also released this way): it says that the origin cannot be verified and prints
  the SHA-256. That is why step 2 matters.

The `--unsigned` option switches signature verification off. It is only for your own builds from source code.

Finally verify the result:

```bash
./hub doctor --prod
```

If you have both a demo and a production installation on the computer, repeat the update with `--demo`.

## Switching on MCP servers

This is not needed for ordinary operation. If you want them:

1. `./hub update-agent enable --prod` (the helper on the computer; without it local applications are not
   installed).
2. In the web (1.2.0 is in Czech), **Nastavení, Části Hubu** (Settings, Parts of the Hub), tick the AI servers and save.

Then continue with [mcp-servers.md](mcp-servers.md).

## If it fails

If the new version does not come up, the Hub returns to the original one by itself, with the data, and prints
the error. If the update is interrupted by the computer shutting down, run `./hub start --prod` from the new
folder. If the command prints that the version and data are committed but the Hub is not available, remove the
printed cause (usually an occupied port) and run `./hub start --prod` and `./hub doctor --prod`.

If only the gateway for MCP servers does not come up, the Hub keeps working and `./hub doctor` reports it.

## Going back to 1.1.0 by hand

From the **new** folder:

```bash
./hub rollback --prod
```

Data written after the update stays. Local applications stop, their data stays, and they start again after you
update once more. If the rollback were not possible without restoring from a backup, the command says so,
changes nothing and lists what would be lost.
