# Family Hub Applier

Applies to the Home Assistant configuration only those proposals that a household administrator approved in the Hub. It contains neither Claude Code nor a shell.

## How it applies

1. It verifies the fingerprint of the approved proposal, the allowed files, the forbidden areas (heating, air conditioning, locks, alarm, inverter and solar system, shell commands) and that all target entities are in the `auto_apply_entities` option. That option is empty by default, so nothing is applied. For a script, scene or group on the list, you vouch for its content.
2. It checks that the current configuration passes `check_config` and that the files have not changed since the proposal was created.
3. It saves a backup to `/data/backups/<proposal id>` and reads it back.
4. It writes the files, runs `check_config`, reloads automations, scripts, scenes and templates, and verifies that nothing stopped being available and that the changed automations and scripts run exactly in the proposed form (`automation/config`, `script/config`).
5. On error it restores the backup and verifies it. If that fails, or someone else changed a file in the meantime, it overwrites nothing and the task in the Hub ends in a state that needs intervention.

## Permissions

Writing to the Home Assistant configuration and calling its API (`homeassistant_api`). The process runs as root, because the configuration files belong to root.

## Manual restore

The original files are in `/data/backups/<proposal id>/files/`, and any foreign edits found during a rollback are in `found/`. The app's `/data` folder is part of Home Assistant backups.

After deployment, an already verified change cannot be rolled back automatically; use this backup or create a new task.

## HTTPS with your own authority

A Hub made available on the network uses HTTPS. If its certificate was issued by the local authority of the installation, copy `ca.crt` (never `ca.key`) into the Home Assistant configuration as `family-hub-ca.crt` and set the `ca_file` option to `/homeassistant/family-hub-ca.crt`.
