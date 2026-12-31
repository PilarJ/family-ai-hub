# Releasing new versions

For the project owner. An installed Hub accepts from the internet only a release signed with a key it already knows.
**Therefore write the key and the source address into the repository before you build the first published release**;
installations without them will not update from the browser.

## Publishing: steps only the owner takes

No script does any of this section on its own. Start once you have decided to publish.

### 1. Decide

- **What will be public.** Everything tracked by Git except the paths in `scripts/publish-exclude.txt`. Left out are the
  original assignments, the raw review reports and test output, the integration's brand picture folder (published in the
  integration's own repository, `scripts/ha-repo.sh`) and the working records of development (status, reviews, trials
  and designs). Nothing is deleted from your repository; remove a line from that file to publish the path. Links into
  excluded paths lead nowhere in the public copy.
- **Names in tests.** Tests use names of people as made-up ones. If any of them belongs to a member of your family,
  change it before publishing.
- **Runner.** A self-hosted runner on a public repository is a risk
  ([CONTRIBUTING.md](../CONTRIBUTING.md#ci-and-pull-requests)). Either give it a dedicated machine or VM and set up
  approval as in step 3, or do not connect a runner to the public repository, turn Actions off in it and build releases
  by hand (end of the Releasing section). Do not use a shared server with other services for this.
- **Identity.** A name and an `…@users.noreply.github.com` address (GitHub, *Settings > Emails*; turn on keeping the
  address private and blocking pushes that expose it there too).

### 2. Prepare the repository

Add a section for the version being released to [CHANGELOG.md](../CHANGELOG.md) and commit. In the root of the main
working directory create a file `.publish-deny` (Git ignores it): on each line one text that must not be published, that
is your private addresses, domains, MCP server addresses, machine names and family surnames or first names
(`word:Name` matches whole words only). Then:

You need Go (version from `go.mod`), and `gitleaks` is recommended. The check overlooks nothing by its looks except
documentation forms (domains `example.*`, `.test`, `.invalid`, `.example`, complete placeholder values such as
`${PASSWORD}` or `<password>`, GitHub noreply addresses). Every other accepted finding is one line in
`scripts/publish-allow.txt` (path, kind, SHA-256 of the exact text, reason), valid only for that path and that text. Go
through that file: it is the list of everything you knowingly publish. Findings from the `.publish-deny` list cannot be
allowed. A private key is allowed only as a whole block up to its `END` line; a header without a readable body cannot be
allowed (in tests split it into two strings).

```bash
bash scripts/publish-check-test.sh
scripts/publish-prepare.sh ../family-ai-hub-public \
  --name "YOUR NAME" --email "NUMBER+ACCOUNT@users.noreply.github.com"
```

This creates a new repository with one commit, without history and without a remote, and checks it with
`scripts/publish-check.sh` (with `gitleaks` too, if installed). Do not continue on any finding. Go through the file
list: `git -C ../family-ai-hub-public ls-files`. Never upload the old repository; its history contains a private address.

From now on development happens in the new repository. Set the identity in it before you commit anything:

```bash
cd ../family-ai-hub-public
git config user.name "YOUR NAME"
git config user.email "NUMBER+ACCOUNT@users.noreply.github.com"
git config commit.gpgsign false      # if your signing key carries a private address
```

Before every further push run `HUB_PUBLISH_DENY=/path/to/.publish-deny scripts/publish-check.sh .`

### 3. Create it on GitHub

```bash
gh repo create OWNER/REPOSITORY --public      # empty, no push yet
```

**Before the first push**, set in the repository under *Settings > Actions > General*:

- *Approval for running fork pull request workflows from contributors*: **Require approval for all
  external contributors**,
- *Workflow permissions*: read contents; do not allow creating and approving pull requests.

Then connect the runner (*Settings > Actions > Runners*, label `srv`; it needs Docker with buildx and `gh`) and upload
the content. The push starts CI:

```bash
git remote add origin https://github.com/OWNER/REPOSITORY.git
git push -u origin main
```

The repository must be public: the Hub asks for releases without signing in.

### 4. Turn on private vulnerability reporting

*Settings > Advanced Security > Private vulnerability reporting > Enable*. Without it the procedure in
[SECURITY.md](../SECURITY.md) does not work.

### 5. Create the key

From an unpacked package (on another system pick the matching file in `bin/`):

```bash
./bin/hubd-darwin-arm64 release keygen --out ~/family-hub-release.key
```

The file `~/family-hub-release.key` is the **private key**. Do not put it into the repository or send it anywhere, and
keep one copy off the computer (password manager). The command prints the **public key**, one line; that one is not
secret.

### 6. Record the public key

Add it as a new line to `config/release-keys.txt`.

### 7. Store the private key as a secret

```bash
gh secret set HUB_RELEASE_KEY --repo OWNER/REPOSITORY < ~/family-hub-release.key
```

### 8. Record the source address

Add this line to `config/update-feed.txt`:

```
https://api.github.com/repos/OWNER/REPOSITORY/releases/latest
```

Files are downloaded only from `github.com` and its storage. An individual installation can override the source with the
`HUB_UPDATE_FEED` value in `env`. Commit and push steps 6 and 8; wait until CI passes.

### 9. First tag

```bash
git tag v1.4.0
git push origin v1.4.0
```

Installations that do not yet have the key and address will not find this release from the browser. Update them once by
hand from an unpacked package (`./hub update ../family-ai-hub-1.4.0.tar.gz --prod`); they will see later releases.

## What to test before every release

```bash
make test                                 # Go and scripts (database tests need PostgreSQL)
make shellcheck
bash scripts/acceptance.sh --acceptance   # acceptance tests in temporary environments
bash scripts/acceptance-update.sh         # update from 1.0.0 and through the helper
bash scripts/acceptance-restore.sh        # normal restore and restore after a compromise
./hub test --live                         # real clients, phone, tunnel; manual
```

The update test needs `dist/family-ai-hub-1.0.0.tar.gz`, `openssl` and `python3`. Add a section about the new version to
[CHANGELOG.md](../CHANGELOG.md).

## Releasing

```bash
git tag vX.Y.Z
git push origin vX.Y.Z
```

The `release` workflow runs the tests, builds the package, signs it and creates a release with three files:
`family-ai-hub-X.Y.Z.tar.gz`, `.manifest.json` and `.manifest.json.sig`. The Hub offers neither a draft nor a
pre-release. After releasing, click **Check now** on one installation.

By hand without GitHub: `HUB_RELEASE_KEY_FILE=~/family-hub-release.key scripts/build-release.sh X.Y.Z`
(requires a clean working tree).

Without a runner on the repository (Actions turned off), create the release yourself from the same commit after pushing
the tag:

```bash
HUB_RELEASE_KEY_FILE=~/family-hub-release.key scripts/build-release.sh X.Y.Z
gh release create vX.Y.Z dist/family-ai-hub-X.Y.Z.{tar.gz,manifest.json,manifest.json.sig} \
  --repo OWNER/REPOSITORY --verify-tag --title vX.Y.Z --generate-notes
```

## Bad release

Delete the release on GitHub or mark it as a pre-release, and release a fix with a **higher** number; the Hub does not
offer an older version. Where the bad version already runs, go back with `./hub rollback`. Where it did not come up, the
Hub went back by itself.

## Replacing and revoking the key

An installation trusts the keys of **its** installed version. A key cannot be revoked remotely, only replaced by a new
release.

1. Create a new key (step 5) and **add** its public part to `config/release-keys.txt`; leave the old one there for now.
2. Release a version signed with the **old** key (secret unchanged).
3. Replace the `HUB_RELEASE_KEY` secret with the new key, remove the old public key from the file and release another
   version.

An installation that skipped step 2 rejects the newer version and has to be updated by hand.

**When the private key has leaked:** first secure the GitHub account (someone who cannot publish a release in your source
cannot misuse the key), then do steps 1 to 3 of this section right after one another. Until an installation updates, it
trusts the old key; until then you can turn automatic updates off on it.
