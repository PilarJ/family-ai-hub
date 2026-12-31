# Family Hub Bridge

Picks up tasks of the type "propose a configuration change" from Family AI Hub, runs Claude Code over a copy of the allowed files and returns a proposal. It deploys nothing; deployment is done by the Family Hub Applier app, only after approval in the Hub.

## What it sees

- It has the Home Assistant configuration mounted read-only.
- Only `automations.yaml`, `scripts.yaml`, `scenes.yaml` and `packages/*.yaml` get into the working copy. Never `secrets.yaml`, `.storage`, databases, hidden files or symbolic links.
- The content of these files and the instruction are sent to Anthropic's service. The node in the Hub therefore has to be of the type `cloud` and the `home` space must have cloud consent granted.
- Claude Code may only read and edit files in the working copy (Read, Edit, Glob, Grep). It has no shell, web or MCP.

## What can be deployed

The bridge offers for approval only a change that the applier may deploy: all target entities must be in the `auto_apply_entities` option (enter it the same as in the applier; it is empty by default). Otherwise, as with forbidden areas, the task ends in the state "proposal ready, NOT APPLIED, apply it by hand" with the whole diff and the reason. Only an invalid proposal fails as an error.

## Separation of Claude Code

The `hubd` process runs in the container as root (the configuration is mounted read-only). It starts Claude Code under a separate account 65532 without supplementary groups. This account owns only the working copy and its temporary HOME. The configuration is mounted in `/private/homeassistant` under a directory accessible only to root, and `/data` with the app options is closed to 0700 at startup, so the CLI cannot read the live configuration, `secrets.yaml`, the app options or the Hub token. The CLI necessarily has access to its own Claude Code login token.

## Setup

1. In the Hub, create a node of the type `ha_bridge`, engine `cloud`, queue `home`, operation `propose`, and copy the token.
2. On your computer, run `claude setup-token` (requires a Claude subscription).
3. Fill in the options and start the app. Automatic start after a reboot is switched off; switch it on only after the first verification.

Detailed procedure: `docs/home-assistant.md` in the Family AI Hub repository.

## HTTPS with your own authority

A Hub made available on the network uses HTTPS. If its certificate was issued by the local authority of the installation, copy `ca.crt` (never `ca.key`) into the Home Assistant configuration as `family-hub-ca.crt` and set the `ca_file` option to `/private/homeassistant/family-hub-ca.crt`.
