#!/usr/bin/env bash
# Fails when a directory or Git repository holds something that must not be
# published. The checks are in cmd/publishcheck (read its first comment); this
# builds and runs it. Needs Go (the version in go.mod) and git; gitleaks is used
# too when installed. Go fetches the module it needs (golang.org/x/text) when it
# is not cached. Works with bash 3.2.
#
#   scripts/publish-check.sh [--deny FILE | --no-deny] [--allow-email ADDRESS]... DIR
#   scripts/publish-check.sh --list-deny      prints the deny list that would be used
#
# The deny list is your own untracked file: --deny, else $HUB_PUBLISH_DENY, else
# .publish-deny in this checkout or in the main checkout of this worktree. One
# text per line, "word:Name" for a whole word, # for comments. Accepted hits are
# listed in scripts/publish-allow.txt.
# Exit: 0 clean, 1 findings, 2 the check could not run.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd -P)"
command -v go >/dev/null || {
	echo "publish-check: Go is missing (version from go.mod); the check cannot run without it" >&2
	exit 2
}
work="$(mktemp -d)"
trap 'rm -rf "${work:?}"' EXIT
(cd "$ROOT" && go build -buildvcs=false -o "$work/publishcheck" ./cmd/publishcheck) || {
	echo "publish-check: the check could not be built" >&2
	exit 2
}
rc=0
"$work/publishcheck" -root "$ROOT" "$@" || rc=$?
exit "$rc"
