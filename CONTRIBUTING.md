# Contributing

Contributions are welcome. Code, comments and commit messages are in English; the web interface and `./hub` are in
English and Czech. Pull requests from forks do not run CI; see [CI](#ci-and-pull-requests).

Do not report security bugs in an issue or a pull request, but as described in [SECURITY.md](SECURITY.md).
For a larger change, open an issue first and describe what you want to solve. A contribution is released
under the MIT licence ([LICENSE](LICENSE)).

## What you need

- Go in the version from `go.mod`, Git, bash,
- PostgreSQL 18 (superuser) for the database tests, most easily in Docker,
- [shellcheck](https://www.shellcheck.net) for changes in scripts,
- Docker with Compose and buildx for building the package and trying the installation.

```bash
docker run -d --name hub-dev-db -e POSTGRES_PASSWORD=dev -p 127.0.0.1:55432:5432 postgres:18
export HUB_TEST_DATABASE_URL=postgres://postgres:dev@127.0.0.1:55432/postgres
```

## Build and tests

```bash
make build                                   # bin/hubd
scripts/verify.sh                            # build for the target systems, gofmt, vet, tests, secrets
bash scripts/hub-test.sh                     # ./hub helper scripts, without Docker
bash scripts/publish-check-test.sh           # the pre-publication check
make shellcheck
scripts/build-release.sh X.Y.Z --allow-dirty # trial package
./hub test --acceptance                      # acceptance run in temporary environments, see docs/testing.md
```

`scripts/verify.sh`, `scripts/hub-test.sh` and shellcheck must pass before you submit. Without
`HUB_TEST_DATABASE_URL` part of the tests is skipped; such a run is not enough.

- Non-trivial logic has a test written together with the change, ideally before it. A bug fix always has a
  test that fails without the fix.
- Tests use stand-in servers and made-up people. No test may really order anything or touch a running
  installation.
- Real names, addresses, domains and keys do not belong in the repository, not even in tests.
  `scripts/publish-check.sh` guards this before publication. In examples use the domains `example.*`,
  `.test` or `.invalid`; record any other made-up value that the check finds in
  `scripts/publish-allow.txt` (path, kind, SHA-256, reason).

## Style

- Code, comments and commits in English. Texts shown by the web and `./hub` are written in Czech with diacritics
  in the source, with the English in `internal/i18n/en/*.json` and `scripts/i18n/en.tsv`; documentation in English.
- Prefer the standard library; new dependencies only with a good reason
  ([docs/architecture.md](docs/architecture.md#code-conventions)).
- Scripts must run in bash 3.2 (macOS).
- Change only what the task requires.

## Commits and pull requests

Commit message: `<type>: <description>` in English, types `feat`, `fix`, `refactor`, `docs`, `test`,
`chore`, `perf`, `ci`. As the author use an address you are willing to have public for good (GitHub offers
`…@users.noreply.github.com`).

In the pull request write what changes and why, and what you actually ran.

## CI and pull requests

CI and releases run on the project's own runner (`runs-on: [self-hosted, srv]`), nothing runs on GitHub's
machines. Third-party code therefore must not run on it by itself:

| Workflow | Triggered by |
|---|---|
| `ci.yml` | push to a branch of this repository, manual run, call from `release.yml` |
| `release.yml` | push of a `v*` tag |

Neither has `pull_request` or `pull_request_target`, and neither may get them. **A pull request from a fork
therefore runs no tests**; run them on your side. The maintainer reads the change first (including
`.github/`, scripts and tests) and only then may push it to a branch of their own, where CI runs.

A missing `pull_request` alone does not protect the runner: a pull request can bring **its own workflow
file** that asks for the runner. The maintainer therefore has to set in the repository:

- *Settings > Actions > General > Approval for running fork pull request workflows from
  contributors*: **Require approval for all external contributors**, and approve no third-party workflow
  without reading it, in this project preferably none at all,
- *Workflow permissions*: read only, without approving pull requests from Actions,
- leave Dependabot updates off: its branches are created in the repository, so their push would start CI on
  the runner.

GitHub [advises against](https://docs.github.com/en/actions/reference/security/secure-use) self-hosted
runners for public repositories; this project's runner should be a separate machine or VM with no access to
anything else.
