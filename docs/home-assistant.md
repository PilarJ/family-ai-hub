# Home Assistant and Family AI Hub

The family dashboard with tasks, shopping and calendar is a separate integration: [home-assistant-integration.md](home-assistant-integration.md).

Status as of 28 December 2026. **Nothing in this document has been tried against a real Home Assistant installation.** The last section says what was verified and how.

## Compatibility and design choices

| Component | Finding |
|---|---|
| HA OS 18.4, Core 2026.12.2, Supervisor 2026.12.4 (aarch64, x86_64) | Target setup. A local app is built from its Dockerfile directly in HA. |
| Claude Terminal Pro 2.5.16 (`789f524e`) | MIT licence (add-on code only). It is built locally and always installs the latest Claude Code CLI, so the add-on version does not tell you the CLI version of an installation. |
| Extending that add-on with a worker | Technically possible through the `init_commands` option. |

Why there is a separate app instead of `init_commands`:

- the commands run as root, with the HA configuration mounted read-write and with the Supervisor role `manager`,
- nobody watches or restarts the started process,
- the token from the add-on options is not yet in the environment at that point,
- the CLI version is not pinned, so the behaviour of the safety switches can change.

**Decide before you install.** This adds two new apps with their own access to the configuration, and another Claude login. An existing Claude Terminal Pro stays unchanged and its login is not used.

## What gets installed

| Part | Where it runs | Access |
|---|---|---|
| `hubd ha-adapter` | next to the Hub (Compose) | HA token; reads only the aliases from `entities.json` |
| Family Hub Bridge | app in HA | read-only configuration, Claude Code 2.1.358, `ha_bridge` node token |
| Family Hub Applier | app in HA | writable configuration, Core API, `applier` node token, no Claude and no shell |

The apps open only outgoing connections to the Hub. HA sends nothing into them and they open no port.

## Installation

### 1. Reading entities

1. In HA, create a user just for the Hub and a long-lived access token for it. Reading needs neither the configuration check nor writing, so do not give the user administrator rights.
2. Open `<Hub address>/settings` > Home Assistant, enter the address and the token and choose **Test the connection**. (`./hub install --prod` asks for the same.)
3. On the page **What it may read**, tick only the items the family should read. The choice is saved to `settings/shared/entities.json` of the installation:

```json
[{"alias": "battery", "entity_id": "sensor.battery_charge", "label": "Battery charge", "voice_allowed": true, "stale_after": "15m"}]
```

`alias` is the only thing clients see. `voice_allowed` also makes the value available to a microphone. `stale_after` marks an older reading as out of date. When HA is unreachable, the Hub returns the last known value with the `stale` flag and the time of the reading.

Remotely (through the tunnel), `home_read` never asks HA: the public service can reach neither HA nor the adapter. While it runs, the private service refreshes the values of the listed aliases in the database with one request every 30 s (`HUB_HOME_REFRESH` in the instance env file), and the public interface returns the latest of them with the time of the reading. A value gets `stale` when it has not been refreshed for more than three intervals (90 s by default), so an HA outage shows remotely with that delay. After the tunnel is switched on, the first value is available within one interval. An alias removed from the list stops being returned within a few seconds. A stored value belongs to the `entity_id` it was read from: after an alias is pointed at another entity, the old value is not returned, even when HA is unreachable.

Everyone with a role in the `home` space can read, and so can a voice account (only `voice_allowed`). A parent without a role in the household must not read.

### 2. Nodes and consent

```sh
./hub admin node create --name ha-bridge --kind ha_bridge --engine cloud --queues home
./hub admin node create --name ha-applier --kind applier --engine local --queues home
./hub admin consent --space home --cloud on
```

Each token is shown only once. Without cloud consent, the bridge picks up no task from the `home` space. Consent means that the instruction and the allowed configuration files are sent to Anthropic's service.

### 3. Network

The apps call the private interface of the Hub. The Hub therefore has to listen on the home network too, and the `api_url` option takes exactly the value of `HUB_BASE_URL` (the Hub rejects any other address). The public address through the tunnel does not work for work nodes; the `/v1/work/*` interface is not there.

With HTTPS from a local authority, copy `ca.crt` (never `ca.key`) into the HA configuration as `family-hub-ca.crt` and set the `ca_file` option. The path differs between the apps: in the bridge `/private/homeassistant/family-hub-ca.crt`, in the applier `/homeassistant/family-hub-ca.crt`. Over unencrypted HTTP, the node token would cross the network in readable form.

### 4. Apps

1. On a computer with the source code, run `deploy/ha-apps/package.sh aarch64` (or `amd64`). With `HUBD_BINARY=<path>`, a release binary is used instead of building one.
2. Copy the content of `dist/ha-apps/<arch>/` (the folders `family_hub_bridge` and `family_hub_applier`) over Samba or SSH into the shared folder `local_apps` (formerly `addons`).
3. In HA, open the app store, choose to check for updates and install both apps. Building the bridge downloads about 100 MB from the npm registry and verifies the checksum.
4. Create a token for Claude Code on your computer with `claude setup-token` and put it into the `claude_code_oauth_token` option. It is stored in the app configuration and in HA backups.
5. Fill in `api_url`, `node_token` and, if needed, `ca_file`. Enter `deny_keywords` and `auto_apply_entities` identically in both apps. With an empty `auto_apply_entities`, nothing is applied automatically.

Both apps have automatic start after a reboot switched off (`boot: manual`).

## First live test

Use a helper entity that nothing depends on.

1. Create a full HA backup and check that you can download it.
2. In HA, create a toggle helper `input_boolean.hub_test` and, by hand, an automation that switches it on at a certain time (it must be saved in `automations.yaml`).
3. In the Hub settings, add `input_boolean.hub_test` to the allowed items and check that you can read its value through the Hub.
4. Enter `input_boolean.hub_test` into `auto_apply_entities` of both apps. Start both apps and check that `./hub admin node list` shows the nodes as available.
5. Create a task of type `ha.propose_change` in the `home` space, with this instruction: “In the automation for hub_test, move the time by five minutes.”
6. Check the diff in the Hub. It must concern only this automation. Only then approve it. If the task ends in the state `manual_deploy_required` instead of waiting for approval, the proposal is ready but NOT APPLIED and cannot be approved: compare `auto_apply_entities` of both apps and the difference shown in the task detail.
7. Check that the task ended in the state `verified`, the automation in HA has the new time and is not unavailable. The `./hub test --live` guide asks for the same instruction and rates the proposal, the possibility to approve and the deployment separately.
8. Going back: request the opposite change, or restore the file from the backup in `/data/backups/<proposal id>/files/` of the Applier app and reload automations in HA.

If any of this does not match, stop both apps and revoke the nodes: `./hub admin node revoke --name ha-applier`.

## What the bridge and the applier allow

- The files `automations.yaml`, `scripts.yaml`, `scenes.yaml` and `packages/*.yaml`. Never `secrets.yaml`, `.storage`, databases, hidden files or symbolic links.
- In packages only the keys `automation`, `script`, `scene`, `template`, because the applier can reload only those.
- No new or moved `!secret`, `!include`, `!env_var` and no unknown YAML tags.
- YAML that cannot be parsed unambiguously (multiple documents, duplicate keys in the changed part) is rejected.
- A changed automation, script or scene whose target cannot be told from the text is rejected with the reason “the target cannot be verified”: `device_id`, `area_id`, `floor_id`, `label_id`, `use_blueprint`, a template in the action name, in `entity_id`, in `target`, in action data other than the listed harmless values or in a key name, `entity_id: all` and an internal entity identifier. The harmless values are only brightness, colour, transition, volume, position, duration and the text or title of a message (the list `harmlessValues` in `internal/worker/yamlunits.go`). Templates are allowed in those and in conditions (`value_template`); the list of forbidden words applies to them. If a change goes into an automation that already contains one of these things (for example a device action from the HA editor), apply it by hand.

### What may be applied automatically

The `auto_apply_entities` option (the same in both apps, in the `HUB_AUTO_APPLY_ENTITIES` variables) is a list of exact `entity_id` values. **It is empty by default: nothing is applied automatically.** The demo has its own list of made-up devices. The applier decides about applying again, even when the bridge let the proposal through. Besides `entity_id`, an action may carry only ordinary parameters (brightness, colour, temperature, value…); any other parameter means applying by hand, because it could point at another device.

Only a change that meets all of the following can be applied automatically:

- it changes only automations (with an `id`) and scripts; scenes, templates and other kinds cannot be verified after applying,
- every action in the changed automation or script (before and after the change) names its target entities explicitly and all of them are on the list,
- the service belongs to the same domain as the entity (`light.turn_on` on `light.…`), except for `homeassistant.turn_on`, `turn_off` and `toggle`,
- a script called by name (`script.vecer`) must be on the list itself,
- it contains no `event`, no `notify` without a target entity, no unknown kind of action and no `!secret` or `!include`.

A script, scene or group on the list counts only if you put it there yourself. **By doing that you vouch for its content**; the Hub does not check it. Forbidden areas apply to listed items too.

A proposal outside the list or in a forbidden area can be neither approved nor applied. The task ends in the state `manual_deploy_required`: **proposal ready, NOT APPLIED, apply it by hand**. The task detail shows the reason (which targets) and the whole diff (up to 1 MiB, with the same check for secrets as other proposals); over MCP a long diff is truncated. Only an invalid proposal ends as failed (a disallowed file, invalid or ambiguous YAML, a new reference to a secret, a credential in the content).

### When a task is `verified`

After `check_config` and a reload (only of those of `automation` and `script` that the change touches), the applier asks over the WebSocket API (`automation/config`, `script/config`) which configuration the changed entities are running. It must match the proposal and the entity must not be unavailable; a deleted one must not be loaded. A successful `reload` response alone is not enough.

When HA demonstrably does not run the proposal, the applier restores the backup and confirms that in the same way. If that fails, the task ends in a state that needs intervention (`rollback_required`). The comparison is strict: a notation that HA reads differently from the applier (for example a date without quotes) ends in a rollback, not in a false confirmation. A script renamed in the entity registry (an `entity_id` other than the key in the YAML) cannot be confirmed. The commands require an administrator; according to the HA sources the Supervisor user is one, but this is not verified on a live installation.

A rollback overwrites nothing if any affected file cannot be read, is too large or has content other than the original or the proposed one. The task ends as `rollback_required` with a list of the files, and the other content that was found is also saved to `found/`.

After creating the backup and right before the first write, the applier asks the Hub whether the approval is still valid. If it is not (it expired during preparation, the approver lost the role, the applier restarted), nothing is written and the proposal waits for a new approval. A write in progress is finished or rolled back. When updating, update the Hub first, then the Applier app.

If the applier takes over a written change after its predecessor crashed, it finds out per domain (`automation`, `script`) what HA is running. It reloads only the domains where a mismatch is confirmed; the others it only confirms. It reloads only when it started the write itself and has a verified backup; without one it only asks what HA is running, and an unconfirmed change ends as `rollback_required`. For this, the list of automations and scripts that were unavailable before the first load is saved with the backup (`unavailable.json`).

When the state cannot be determined (REST or WebSocket does not answer, HA is starting or runs in `safe_mode`), the applier asks five times, 3 seconds apart. After that it neither loads nor rolls back anything and hands in no result: the written files stay, the lease expires and another attempt takes over the task. After three attempts it ends in the state `rollback_required` and a person checks the configuration.

An error around the reload itself is judged the same way: if no response arrives and HA demonstrably runs the old configuration, the applier reloads the domains that were not loaded (at most five times). If it keeps failing without a response (or with status 408, 429, 502, 503, 504), it leaves the task to the next takeover and rolls nothing back. If HA answers `reload` with another error status (for example 500), that is a refusal: after the same attempts and a confirmed mismatch, the applier restores the original files; if the rollback fails the same way, the task ends as `rollback_required` with the original files. If the state cannot be determined even before the first write, nothing is written and another attempt takes over the task.

Recovery mode (`recovery_mode`) means that HA did not accept the configuration. Before the first write, the task fails and nothing is written. After a write and on takeover, the applier restores the original files; because a rollback cannot be verified in recovery mode, the task ends as `rollback_required`.

Nothing is applied automatically if the changed automation or script touches heating and air conditioning, locks and alarm, the inverter and solar system, shell and REST commands, `python_script`, restart and system administration, or your own forbidden words. You get such changes as a proposal to apply by hand, with a warning.

**Limits of this check.** It is a list of words and rules over parsed YAML. It does not detect an innocently named relay, script, scene or group behind which there is heating or a lock. That is why your `auto_apply_entities` list and your review of the diff before approval decide; do not put anything on the list if you do not know what it controls.

### Isolation of Claude Code in the bridge

- `hubd` runs in the container as root and has the configuration read-only.
- It starts Claude Code under the account 65532 without supplementary groups. The account owns only the working copy and its temporary HOME.
- The configuration is in `/private/homeassistant` under a `0700 root` directory, `/data` with the options is closed to `0700` at startup, and the environment of the `hubd` process (node token) belongs to root.
- `deploy/ha-apps/test-isolation.sh aarch64` verifies this on the built image: under the CLI account, the configuration, `secrets.yaml`, the app options and the `hubd` environment cannot be read, and the copy can.

Remaining risks:

- The CLI has its own login token in its environment and has network access. The web and shell tools are switched off, but it is the CLI itself that switches them off.
- Between the CLI and the kernel there is only the ordinary boundary of user accounts in a container. A kernel bug or wrong permissions in the image can break it. No custom AppArmor profile is shipped, because there was nothing to verify it on.
- The `hubd` process runs as root and processes the output of the CLI (it reads the working copy without following links).
- A process that the CLI detached from its process group would keep running under the account 65532 after the task ends, until the app restarts.
- The content of the allowed files and the instruction are sent to Anthropic's service.

## Home Assistant as an MCP client (voice assistant)

HA connects to the Hub with the "Model Context Protocol" integration, and a conversation agent can then use the tools.

### Account for voice

```sh
./hub admin principal create --name mikrofon --display "Mikrofon" --profile voice
./hub admin invite --principal mikrofon
```

Set a password through the invitation. This account may only use `whoami`, `memory_search` (family notes allowed for voice) and `home_read` (aliases with `voice_allowed`). It can neither create nor approve tasks.

### OAuth client registered in advance

HA cannot do dynamic client registration, so create the client by hand:

```sh
./hub admin oauth-client create --name "Home Assistant" --redirect-uri https://my.home-assistant.io/redirect/oauth
```

If your HA installation does not have the `my` component, use `<HA address>/auth/external/callback` as the address. The address must match exactly.

1. In HA, add the Model Context Protocol integration with the address `<HUB_BASE_URL>/mcp` (or the public `<HUB_PUBLIC_URL>/mcp`).
2. When asked, enter the Client ID and Client secret from the command above (Application Credentials).
3. When redirected, sign in **as `mikrofon`**, not as an adult. Everyone who talks to the assistant will have the rights of this account.
4. In the settings of the conversation agent, in the section with tools for AI, select the API from this integration.

Limitations:

- Only agents with a language model can use the tools (for example Anthropic, OpenAI, Google, Ollama). The built-in Assist agent does not use them; leave ordinary household commands to it.
- With a cloud agent, the question and the tool results go to its provider. Consider that before allowing voice access to notes.
- HA has a 30 s limit for both the connection and a tool call, and refreshes the tool list every 30 minutes.
- The Hub is not told which HA user is asking.
- With HTTPS, HA verifies the certificate against public authorities and will not accept the Hub's local authority. Use the public address through the tunnel, or a certificate from a public authority.
- Revoking: `./hub admin connection list` and `./hub admin connection revoke`.

## What stays switched off

- approving changes by voice and creating technical tasks by voice,
- automatic applying in protected areas (see above),
- automatic start of both apps after a reboot,
- automatic update of Claude Code in the bridge (the version is pinned; verify a new version against the tests first),
- consent to cloud processing for the `home` space, until you switch it on.

## Verified and not verified

Verified:

- automated tests of the worker, the applier (including interruption between backup, write and verification), the service, the adapter and the simulator, also with `-race`,
- confirmation of the loaded configuration only against a fake HA (`internal/home`, including the mode "reload returns 200 but loads nothing"; `hubd ha-sim` switches it on with `HUB_SIM_CONFIG_DIR` and `HUB_SIM_IGNORE_RELOAD`); the shape of the commands and the behaviour of `raw_config` according to the HA core 2026.12.2 sources,
- the path proposal → approval → deployment against the real queue and worker API of the Hub on PostgreSQL, with demo verification,
- building both images for linux/arm64 (Docker in Colima) and running them against a fake Hub and `ha-sim`, with a stand-in script instead of Claude,
- separation of the CLI account in the built bridge image for linux/arm64 (`test-isolation.sh`),
- the CLI switches according to `claude --help` 2.1.358; the help does not list `--max-turns`, but the string is in the Linux binary.

Not verified:

- anything against a live HA: the Supervisor build, AppArmor, the options mode and the mount into `/private` under the Supervisor, `check_config`, `reload`, states and WebSocket through the Supervisor proxy, the token's rights to `automation/config`, whether `raw_config` matches the YAML of real automations, and the state of a deleted automation,
- a real run of Claude Code with these switches and its login with the token,
- building and running on linux/amd64 (only the compilation of the binary is verified),
- the MCP integration in HA and its whole OAuth flow.
