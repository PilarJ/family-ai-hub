# Worker on a Mac Studio

`hubd studio` is a native process (darwin/arm64, also runs on Linux) that picks up tasks from the Hub. It listens on nothing itself.

| Task | What it does | Where the content goes |
|---|---|---|
| `code.propose_change` | Claude Code edits an isolated copy of an assigned project, tests are run, and the diff and test result are returned. Nothing is deployed or written to the original. | to the cloud (Anthropic), so only a node with `engine=cloud` |
| `text.summarize` | Summary by a local model through an OpenAI-compatible interface. | with `engine=local` only to a loopback or private address |

## Installation

1. The binary for the Studio. With Go: `CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -o hubd ./cmd/hubd`. Without Go, through Docker from the same pinned image that `Dockerfile` uses (put the value after `FROM` in place of `IMAGE`):

   ```bash
   docker run --rm -v "$PWD":/src -w /src -e CGO_ENABLED=0 -e GOOS=darwin -e GOARCH=arm64 IMAGE go build -o hubd ./cmd/hubd
   ```

2. `deploy/studio/studio.sh install --binary ./hubd`. It creates `~/Library/Application Support/familyhub-studio/` (program, `studio.json`, `secrets/`), logs in `~/Library/Logs/familyhub-studio/` and the LaunchAgent `~/Library/LaunchAgents/cz.familyhub.studio.plist`. The option `--prefix /tmp/test` does the same as a dry run without `launchctl`.
3. On the Hub create two nodes (the command prints the token only once) and a cloud consent on the private space, otherwise the cloud node gets no task:

   ```bash
   hubd admin node create --name studio-code --kind studio --engine cloud --queues code --projects demo
   hubd admin node create --name studio-text --kind studio --engine local --queues text
   ```

   Then assign the project explicitly to everyone who may submit work for it. Without that nobody can submit it, not even the installation owner, and both an unknown and an unassigned project return the same error:

   ```bash
   hubd admin project grant --principal adam --project demo
   hubd admin project list
   hubd admin project revoke --principal adam --project demo
   ```

   Removal takes effect immediately: waiting tasks are no longer assigned (they end as cancelled) and neither results nor the diff of the project can be read. A task a node is working on runs to the end, but its result cannot be read.

   The engine entered on the Hub decides which spaces the node gets work from. It must match `studio.json`; the worker cannot verify this from the Hub's side.
4. Save the tokens to `secrets/node-code.token` and `secrets/node-text.token`, and the Claude sign-in to `secrets/claude-oauth.token` (`claude setup-token`). All `chmod 600`, otherwise the worker refuses the file.
5. Edit `studio.json` (template `deploy/studio/studio.example.json`, model variants `deploy/studio/inference.example.json`). Find the path to the CLI with `command -v claude`. If you need only one kind of task, delete the other node from `nodes`.
6. `studio.sh check`, then `studio.sh start`. State `studio.sh status`, stop `studio.sh stop`, uninstall `studio.sh uninstall` (`--purge` also deletes the configuration and secrets). After uninstalling, revoke the tokens: `hubd admin node revoke --name studio-code`.

`check` verifies the configuration, file permissions, CLI, git, sandbox, repositories, model and the Hub's `/healthz`. It does not verify node tokens or the Claude sign-in; only running it shows that.

`hub_url` points to the Hub's private interface. If the Hub runs on another machine, use TLS (`https`), otherwise the token travels the network unencrypted.

## Settings (`studio.json`)

- `projects`: the alias the Hub sends, mapped to the absolute path of a repository. The server never sends a path. `ref` is a fixed branch, tag or commit; uncommitted changes do not get into the copy.
- `test_command` is an array of arguments (no shell) and comes only from this file. `test_timeout`, `env` and `read_paths` (directories in the home directory that tests may read, for example `GOROOT` or a module cache).
- `claude`: `max_turns` (30), `max_budget_usd` (2), `timeout` (20m), optionally `model`. Sign-in by exactly one of `oauth_token_file`, `api_key_file`, `use_login`. With a file the CLI gets an empty temporary `HOME` (recommended). `use_login` shares the account's `HOME` including the keychain.
- `max_diff_bytes` (256 KiB, at most 512 KiB), `work_dir` for temporary copies.

## How a run is restricted

- The copy is made from `ref` without history, remote or the `.git` directory. The original is only read. The temporary directory is deleted after the run.
- Copies are made only in the `familyhub-studio-runs` subdirectory inside `work_dir`, with a marker carrying the random ID of the installation; the worker does not change other content of `work_dir`. After a forced termination it deletes, at the next start, only copies older than 24 hours that carry the same ID, belong to the same user, are not a link and are used by nobody (file lock). The worker does not use a non-empty subdirectory without a marker and fails.
- `.env*` (except `.env.example`, `.env.sample`, `.env.dist`), keys and certificates, `secrets.yaml`, `credentials*`, `.npmrc`, `.netrc`, `.claude/`, `.mcp.json` and similar are removed from the copy beforehand. Tests do not have these files. A project with a symbolic link pointing outside is refused.
- Claude Code gets only `Read, Edit, Write, Glob, Grep`, `dontAsk` mode, an empty MCP configuration, a clean environment and limits on turns, budget and time. The assignment goes through stdin, delimited as untrusted text.
- The diff is made right after the edit, before the tests. A binary file, a link, a nested `.git`, secret files, a private key and too large a diff are refused.
- Tests run code the model has just written. On macOS they run in `sandbox-exec`: no network (not even loopback or the Docker socket), writes only to the copy and the temporary directory, no reading of `/Users`, `/Volumes`, `/private/tmp` and the home directory (except `read_paths`), no keychain and no signals to other processes.

Limits to reckon with:

- The sandbox is an additional layer, not a virtual machine. Tests can read system files and other temporary files in `/private/var/folders`. Apple marks `sandbox-exec` as deprecated; after a macOS update run `studio.sh check`.
- Tests that open a port on localhost (for example `httptest`) fail in the sandbox. Network dependencies must be downloaded beforehand and listed in `read_paths`, or vendored.
- Test output and summaries are stored on the Hub. The worker's paths and secrets are removed from them; the content of project files may be in them.
- The Claude Code process does not run in the sandbox (it needs the network); it is protected by the CLI's tool restrictions. A real run was verified on 28 December 2026 on a trial repository (Claude Code 2.1.358, macOS, `use_login`): a one-file change, tests passed in the sandbox, the original unchanged, 13 s, 0.05 USD. No real run has been made with `oauth_token_file` or `api_key_file`.
- **Linux:** there is no test sandbox. A worker with `code.propose_change` starts only with `"sandbox": "none"`, and that only under a separate account without access to other people's data, ideally in a container or VM without a network path to home services.

## Running permanently

The LaunchAgent (default) runs after the user logs in and has access to the keychain. It does not start after a restart without a login.

A LaunchDaemon is an option for running without login: copy the generated plist to `/Library/LaunchDaemons/`, add the key `UserName` with a separate account (never root), set the owner to `root:wheel` and mode `644` and run `sudo launchctl bootstrap system /Library/LaunchDaemons/cz.familyhub.studio.plist`. Without a login there is no keychain, so use `oauth_token_file` or `api_key_file`. The script does not install this variant.

macOS privacy protection may block the service from repositories in `Documents`, `Desktop` or `Downloads`; put them elsewhere.

On Linux the script only installs the files into `~/.local/share/familyhub-studio/`; create the service in systemd (`ExecStart=…/bin/hubd studio --config …/studio.json`, `Restart=on-failure`).

## Outages

- Studio switched off: after 90 s the Hub shows the node as unavailable, tasks wait in the queue. Memory and sign-in keep working.
- Model unavailable: the task ends as failed (`inference_unavailable`). The text is never sent to another model, not even a cloud one. Submit the task again.
- Stopping the service: the worker returns a task in progress to the queue.

## Local voice services

`deploy/studio/voice.compose.yaml` runs Wyoming Whisper (port 10300, Czech) and Piper (10200, voice `cs_CZ-jirka-medium`) with pinned versions. The protocol has no authentication: by default it listens only on `127.0.0.1`. For HA on another machine:

```bash
VOICE_BIND=192.168.1.20 docker compose -f deploy/studio/voice.compose.yaml up -d
```

In HA add the Wyoming Protocol integration for both ports and choose them in the voice assistant settings. Models are downloaded on first start. On macOS the containers run on CPU only; check speed and Czech quality on site (`WHISPER_MODEL`, `PIPER_VOICE`). The Compose content has been reviewed; the services have not been started or tried with HA.
