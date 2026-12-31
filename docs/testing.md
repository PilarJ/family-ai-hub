# Testing

The tests are black box: they install the Hub with `./hub` into a disposable environment and talk
to it only through REST, MCP, HTML forms and operational commands. The client is `cmd/hubtest`.

## Commands

| Command | What it does |
|---|---|
| `./hub test` | basic suite: A01–A06 and A09 |
| `./hub test --acceptance` | everything that can be checked locally: A01–A11, A13–A16 and a local simulation of A17; about 40 minutes |
| `./hub test --acceptance --no-benchmark` | the same without the A16 measurement, about 20 minutes; A16 then stays not run |
| `./hub test --live` | live A17 and a guide for testing real clients (A12) |
| `./hub benchmark` | only performance and memory (A16), three runs, about 25 minutes |
| `./hub benchmark --quick` | shortened run for development, **does not count as evidence for A16** |

The live test selects the environment with `--env` (for example `./hub test --live --env prod`)
when there is more than one installation.

## Requirements

- Docker with Compose 2.24.4 or newer and at least 4 GB of memory.
- `HUB_HOME` (default `~/.family-ai-hub`) must be in a directory that Docker can see. Colima shares
  only configured directories (`colima start --edit`, key `mounts`).
- Neither Go nor buildx is needed. An unpacked release bundle uses the `bin/hubtest-*` and
  `bin/hubd-*` binaries (verified against `SHA256SUMS`) and the bundle's own image
  `familyhub:VERSION-BUILD_ID`; nothing is built. The bundle has binaries for `linux-arm64`,
  `linux-amd64` and `darwin-arm64`.
- In the sources (where `go.mod` is), the Dockerfile builds `hubtest` and `hubd` and the scripts copy
  them out of the image. The source directory is not mounted into containers.
- In a bundle, the search for keys in source code (A11) is not performed; it appears as `not_run` in
  the results. Without `git` on the host, the Studio code task (A14) is not performed and the suite
  does not pass.
- `summary.md` and `report.json` give the version, revision and build time (in the sources
  `git rev-parse HEAD` and the `dirty` flag).
- Another Docker machine is selected with `DOCKER_CONTEXT`, for example
  `DOCKER_CONTEXT=colima-test HUB_HOME=$HOME/.familyhub-test ./hub test --acceptance`.
- Part A14 runs `hubd studio` natively on the host and needs `git`.

The test environments are called `dev-acc-*` and `dev-bench-*`, live in `$HUB_HOME/.testenvs` and are
deleted after the run (also after an error or Ctrl-C). `HUB_KEEP_TESTENV=1` keeps them.

## Results

`test-results/<time>/` (another place: `HUB_RESULTS_DIR`):

- `results.jsonl`: one line per check `{id, name, status, detail, ms}`;
- `summary.md`: a table of A01–A17;
- `logs/`: logs of all services (of each container from its start) with keys hidden.

Statuses: `pass`, `fail`, `skip` (the check could not be done because a previous step failed) and
`not_run`. The exit code is non-zero when anything failed. Passwords, tokens and note text are not
written into the results.

A green result requires all mandatory checks of the given mode: the list is in
`scripts/acceptance.sh` (`required_checks`), for the live test it is built from the parts that were
run. A missing or skipped mandatory check is a `fail`, and so is a non-zero exit code of a script
phase or of a `hubtest` step, even if it printed only `pass` before that. When you add a check,
extend the list too.

## What each test checks

| ID | How |
|---|---|
| A01 | clean demo install, repeated install; IDs, keys, notes and attachments unchanged; in acceptance also the quick install exactly as in the README, see below |
| A02 | two concurrent MCP identities (personal tokens and real OAuth: client registration, PKCE, sign-in, consent); after revocation an open session must get exactly HTTP 401 (before revocation the same call gets 200) |
| A03 | scenario M1: the first MCP client uses `memory_save` to store a family trip and a private gift (checks ID, space and recipient) and ends the connection; a second, independent MCP client finds the trip and finds the gift nowhere, not even when paging through all records, and the count matches. The same for list, search, detail, counts, export and web of the second adult; all in both directions; a refusal must have the exact status and code (`not_found`); the installation owner does not see in the administration history even the ID of another adult's private note, attachment or task |
| A04 | allowing and removing voice access after repeated reading; neither a personal nor an OAuth token may allow voice access; the voice profile neither sees nor downloads an attachment |
| A05 | tools of the child and voice profile called with valid arguments; a refusal is only that the tool is not offered to this caller (`unknown tool`) or `forbidden`, a connection error does not pass; a forged `user_id` (`invalid_request`) and "I am Adam" (`not_found`) |
| A06 | identical concurrent requests, restart of database and API without a worker, completion after the worker returns |
| A07 | fingerprints of target files before approval; opening the link adds no approval record to the task history, approving adds exactly one; an old approval after a change of the base, after a change of the proposal content (a different diff is produced), after expiry and after removal of the role; submitting the old form must end with exactly HTTP 409 and must change neither the number of approvals, the new proposal nor the page of the original proposal |
| A08 | demo markers `[demo:invalid]`, `[demo:apply-fail]`, `[demo:rollback-fail]` |
| A09 | memory works without workers; a cloud node gets a task only after consent; a node whose reported processing does not match its registration gets 403 (with the correct value it gets the task); the Hub refuses to register `ha_bridge` with local processing |
| A10 | backup, `restore --check`, restore into a second installation, comparison of data, attachments, permissions, tokens and passwords; `restore --replace` in the same installation after revoking a token and a connection, disabling an account and recovering an account by invitation (nothing comes back, a deleted note does, a newer `config/entities.json` stays); refusal of a foreign key and of a company backup without `--work` |
| A11 | completeness of log collection: every service the environment has enabled in Compose (`docker compose config --services`, running or not, for the main one also `public`) must leave a log, as must the native Studio and the fake Home Assistant if the suite started them (the Studio log must not be empty); known values of the run in the logs of all services, the diagnostics export, the results written before the check and in the outputs of the A16 measurement (there also in unredacted service logs, which are deleted after the search); a planted test value must be found; separately, anything that looks like a key, in the listed folders of the set (`cmd`, `internal`, `scripts`, `compose`, `config`, `docs`, `deploy`, `api`, `examples`, the `hub` file) and in the installations' configuration |
| A13 | leases with two manually driven clients (concurrency, crash, late and repeated result) and two real `hubd applier` processes over a shared target, see below |
| A14 | Studio with a fake `claude` over a temporary repository; company totals in two currencies against `config/work/expected.json` |
| A15 | see below |
| A16 | last part of `./hub test --acceptance`, separately `./hub benchmark` |
| A17 | locally **simulated**: the public listener without cloudflared, tried from the network the tunnel would use; 10 wrong passwords lock public sign-in, the private one keeps working |
| B03 | the owner opens the settings page, other accounts, tokens, a signed-out user, a foreign web and the public address do not; secret values of the test must not appear in responses, logs or the audit, see below |
| B04 | `scripts/acceptance-update.sh`, see below |
| B05 | server search through `hubtest typing`; the behavior of the script in a browser separately, see below |

### B02: a settings change really takes effect

- **Home Assistant:** two independent simulators run, each with its own token and a different value of
  the same entity (`HUB_SIM_BATTERY`). After the address and token are changed in the web, the Hub must
  return the value of the second one.
- **Tunnel token:** `scripts/acceptance-tunnel-trial.sh` stands in front of `cloudflared` and writes to
  the log a salted fingerprint of the token with which the supervisor started it, never the token. First
  it passes on to the real `cloudflared` (status "could not connect"), then it keeps running on its own;
  a line with the fingerprint of the new token can therefore only appear because the supervisor ended the
  running process and started a new one. A real connection through Cloudflare is not verified this way.

### A01: quick install as in the README

Only `./hub test --acceptance`, before the other environments of the suite. It runs both commands from
the README section "Quick install: demo" (`./hub install --demo` and `./hub doctor`) exactly as written
there, with a clean home directory inside the suite's working folder and without `HUB_*` variables, that
is with the default environment name and port 8480. The output with keys, version, revision and
`BUILD_ID` hidden is in `logs/quickstart.log`, container logs are among the others, and A11 searches
them for secrets. After the test (also after an error or Ctrl-C) `./hub uninstall --purge` removes the
environment.

This environment is the Compose project `familyhub-demo`. When its container, volume or network already
exists on the Docker machine, port 8480 is taken, or an installation lies in `.hub-data/demo`, the test
is not started and is `not_run` with a reason; the suite does not touch someone else's demo. After a hard
kill of the suite (`kill -9`) the project may remain: `docker compose -p familyhub-demo down -v` deletes
its data, so first make sure it is not yours.

### B03: searching for secret values

The list of searched values is built one per line: the installation's secrets (`hubtest needles`, each
from its own file; a missing, empty or too short to search file is a `fail`), the recovery key, the token
of the fake Home Assistant and everything the test creates or enters (invitations, personal tokens,
passwords, tunnel tokens and the token of refused attempts). The session cookie and OAuth tokens are
searched for only in logs and the audit, in responses they are there by design. In addition, for each of
the three sets (responses, logs, audit) every value is separately inserted into a copy of the set and
must be found; the inserted secrets are read directly from the files, not from the list, so a
concatenated or incomplete list does not pass.

### A13: two real appliers

Both appliers (`hubd applier` from the tested set) share the target folder and the backups. `hubtest
fakeha` answers instead of Home Assistant. Over **the whole task, separately per process and without
resetting between appliers**, it counts writes to each file (inotify, so also a write of the same
content) and reloads per domain. It can hold back a chosen check or reload and, as a proxy in front of
the Hub, also the submission of the result (`POST /v1/work/{id}/result`); a held result never reaches the
Hub. At that moment the script kills the first applier (`docker kill`) and starts the second.

| When the first one dies | End of task and files | Writes | Reloads per domain over the whole task |
|---|---|---|---|
| before writing | `verified`, new | each file once | one |
| during writing | `failed`, original | each once by both processes | one |
| after writing, before reload | `verified`, new | first process only | one |
| between reloading automations and scripts | `verified`, new | first process only | one (the successor reloads only scripts; the held request does not count) |
| after reload, before confirmation | `verified`, new | first process only | one |
| after successful confirmation, before submitting the result | `verified`, new | first process only | one |
| before writing and the approver loses the role | `awaiting_approval`, original | none | none |
| (does not die) the approver loses the role during preparation | `awaiting_approval`, original | none | none |

An interruption exactly between the writes of two files cannot be produced without a hook in the product:
the applier is killed after writing both and the test restores one file, which is the same state on disk
(mark of a started write, one file new, the other old). The fake Home Assistant is not the real one; its
answers are checked by a unit test against the product's verifier.

### B01 and B04: upgrade from 1.0.0 and updating from the web

`scripts/acceptance-update.sh` installs 1.0.0, upgrades it to the new version (also with an
interruption) and then tries updates from a test release source on this computer. Everything the owner
does goes through the web (`hubtest webupdate`): sign-in, **Check now**, the button
with a password (a wrong password must be refused) and the choice of automatic mode. Then the helper is
run and the result is checked on the updates page, with the real `/readyz` of the running api and with
control data. Writing a request directly, outside the web, serves only a separately named test of the
helper (a request for an older version).

### Search as you type in a browser

`scripts/acceptance.sh` sends the queries over HTTP and runs no JavaScript. The script
`internal/ui/static/search.js` (delayed responses, a quick Enter, a click on an old result) is tested by
`node --test internal/ui/search.test.mjs`; `scripts/verify.sh` runs it when `node` is present, otherwise
it says explicitly that it was skipped. In a real browser, open `internal/ui/search_browser.html` and
wait until the title shows `PASS` or `FAIL` (details are on the page); `?delay=1000` changes the delay of
the responses.

### A15: first release

A15 treats the Hub as a first release with no previous version. It therefore tests the migration from the
base migration 1 with test data to the current migrations, a data check, a write after the update (it
must succeed and exist exactly once before the restore, otherwise A15 does not pass), going back by
restoring a backup taken before the upgrade, and a repeated start after a hard kill of the database and
API. After the restore `./hub restore` runs the migrations again, so what is verified is the return of
the **data**; the suite does not try going back to an older program (`./hub rollback` after
`./hub update`).

## Live tests (A12 and A17)

The automated part needs the tunnel turned on: it checks HTTPS, OAuth metadata, 401, internal paths and
a real MCP call. The public address is called only through OAuth (name and password, entered hidden and
not stored; without a terminal `HUBTEST_ACCOUNT` and `HUBTEST_PASSWORD`). When asked, it stops
`cloudflared` and, after signing in on the local address, checks a memory write and lookup (it deletes
the test note), creating and looking up a task (it cancels it right away) and, if Home Assistant is
connected, reading one specific value (`HUBTEST_HA_ALIAS`, otherwise the first allowed one): the source
must be Home Assistant (not demo data), the value must have a measurement time, be just read and not be
marked as stale. A list of aliases alone is not enough. Finally it checks that remote access is restored.
A personal token (`HUBTEST_TOKEN`) serves only for the local part, for example when signing in through
OIDC.

**External client (A17).** The computer the guide runs on only controls the test. Before the tunnel is
stopped and after it is restored, the guide shows a one-time random value that a person stores into
private memory from another device outside the home network, through a client connected to the public
address. `pass` requires both: the Hub has a record that the value arrived through an OAuth connection
of that account on the public address (the suite's own `hubtest-*` clients do not count), and the person
confirms that the call came from another network. The Hub cannot verify the network itself. Without that
the step is `not_run` and the live A17 is not demonstrated.

Before the steps in Home Assistant, the guide checks that `input_boolean.hub_test` is in `entities.json`
and asks for confirmation that the automation exists (see `docs/home-assistant.md`, First live test; the
Hub cannot verify it). It judges separately the proposal, the possibility of approving it
(`manual_deploy_required` is a failure of the approval, deployment is then `not_run`) and the deployment
(state `verified` and confirmation by a person).

After scenario A12 the guide goes through the **individual clients and modes** of the matrix in
[compatibility.md](compatibility.md): ChatGPT dot (chat, call), ChatGPT, Claude and Grok on iPhone (chat,
voice), HA Assist, Claude Code on a Mac (personal token, OAuth) and both workers. For each client mode
there is separately read, write and task lookup, and revocation of its connection (the others must keep
working; connect the client again after the test). For workers it is task claim, proposal submission and
result check. Write and task lookup for HA Assist are `unsupported` on purpose, it does not ask about
them. Each step is stored separately (in the results under `M4`) as verified, failed, unsupported or not
performed with a reason; Enter means not performed. Without a terminal everything is not performed. An
interrupted guide (Ctrl-C, process termination) ends with a non-zero code and writes the steps it did not
reach into the results as not performed with a reason; it does not store them in the Hub. Task lookup
assumes that the account already has a task.

A12 is one scenario over one task: The dot on iPhone creates it, Claude Code in HA returns a proposal,
Claude on iPhone under the same account looks up the result without retyping the request, and HA Assist
reads the summary only after it has been published. Each step is judged separately and stored in the Hub
(`./hub admin --prod connector-check list`, the **Connections** page). Each time is written
down separately from the task history:

| Time | From when to when |
|---|---|
| task accepted | moment of creation (not a duration) |
| waiting in the queue | creation to claim by a worker |
| preparing the copy | claim to start of Claude Code |
| Claude Code run | start to finish |
| proposal check | finish of Claude Code to submission of the result |
| total worker run | claim to submission of the result |
| publishing the result in the Hub | submission to a state visible to clients (processing on the server, usually milliseconds) |
| waiting for a person | approval request to decision |
| waiting for the applier | decision to start of deployment |
| deployment and verification | start of deployment to final state |

The Hub writes the start and finish of Claude Code into the history from the worker's reports; if these
records are missing, three of the sub-phases are `not_run` and are not estimated. A phase the task did
not go through or did not finish is `not_run`, not zero. Without a terminal the steps are `not_run`.
Without a domain and a tunnel the live part of A17 is `not_run`, not met.

## Benchmark

- A new installation, 4 users, 10,000 Czech notes and 1,000 tasks; a simulator processes the tasks and
  only then is the data saved as the starting copy (`CREATE DATABASE … TEMPLATE`). If the queue does not
  empty within three minutes, the run continues and the report lists this among the limits of
  comparability.
- Before each re-creation of containers and at the end, the log of every service that Compose has enabled
  must be collected, and after each run also the output of the load generator and the memory sampler.
  Otherwise the measurement is invalid and containers with an uncollected log are not re-created (check
  "complete log collection of the A16 measurement").
- The core (api, worker, postgres) is pinned to 2 CPUs and has 4 GiB together without swap.
- The placement of the load generator is controlled by `HUB_BENCH_LOADGEN`: `container` (a container on
  the remaining CPUs of the same Docker machine), `host` (a native process outside the Docker VM through
  the published port) or `auto` (default: on macOS with at most 2 CPUs in the VM `host`, otherwise
  `container`). For A16 on a Mac the cleanest setup is a separate VM with 2 vCPUs and 4 GiB and the
  generator on the host: `colima start --profile bench --cpu 2 --memory 4` and
  `DOCKER_CONTEXT=colima-bench ./hub benchmark`.
- Open loop of 20 requests/s: 50 % `task_get`, 30 % `memory_search` (limit 20), 20 % `task_create` with
  unique keys. Latency is measured from the planned moment of sending.
- 1 minute of warm-up, 5 minutes of measurement, three runs; after each the returned IDs are compared
  with the database. There must be exactly as many confirmed IDs as successful inserts including warm-up,
  and at most as many extra rows in the database as there were inserts that ended with an error;
  otherwise the measurement is invalid.
- Memory: every second `/metrics` of api and worker (sum, peak, VmHWM). CPU separately for api, worker,
  postgres, the whole stack, the memory sampler, foreign containers and the generator in a container
  (`docker stats`, each line with a time). The load generator also measures its own CPU (`getrusage` at
  the start and end of the measured interval, also as a native process outside Docker) and the report
  gives it separately.

Targets in every run: p95 `task_get` ≤ 50 ms, `memory_search` ≤ 150 ms, `task_create` ≤ 100 ms, no
errors, timeouts, lost or duplicate tasks, peak of the RSS sum ≤ 256 MiB.

A run with insufficient coverage is **invalid** and does not pass regardless of latencies: a measured
interval shorter than planned (or more than 10 % longer), a number of operations other than 20 ×
duration, an operation ratio off 50/30/20 by more than 1 percentage point, throughput under 95 % of the
target, more than 5 % of memory samples missing and, outside `--quick`, also a plan shorter than 5
minutes, a rate other than 20 requests/s, a warm-up shorter than 60 s, a memory sampling interval other
than 1 s or a number of runs other than three.

A run without usable CPU data is also invalid: the generator's CPU is missing, the `stats.csv` record is
empty, more than 1 % of its lines cannot be read, or one of the groups api, worker, postgres, stack and
memory sampler does not have on average at least one sample per 5 s of warm-up and measurement (360 s =
72 samples), has a gap between samples longer than 15 s, or its samples from first to last cover more
than 15 s less. `docker stats` takes about 2 s and the sampler waits 1 s between calls (in RC9 117 to 119
samples per run), so the limits also tolerate a slower machine.

There is one verdict: `report.json`, `report.md`, the `results.jsonl` lines (including the summary line
"a valid measurement of three runs met the targets") and the exit
code all come from it. An unfinished run, uncollected logs and a test key or text found in the
measurement outputs are part of it too. A shortened `--quick` run has the summary line `not_run`.

The output is `test-results/bench-<time>/report.json` and `report.md`. The `comparability` field says how
far the result can be compared: `limited` gives the reasons (few CPUs, foreign load), `invalid` means a
shortened, unfinished or otherwise invalid measurement. A measurement in a virtual machine on a
development computer is not the same as a separate server with 2 vCPUs.

Task creation has no rate limit in the Hub. Sign-in, OAuth client registration and token exchange are
limited by address; on a 429 response a client waits and retries.

## Client tests and unit tests

```sh
go test -race ./cmd/hubtest
HUB_TEST_DATABASE_URL=postgres://… go test -race ./...
```
