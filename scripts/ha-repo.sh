#!/bin/sh
# ha-repo.sh DIR: puts what the separate repository of the Home Assistant
# integration holds into DIR, from the last commit. DIR is empty or a checkout of
# that repository; its files are replaced, its history stays. The change is
# staged; nothing is committed or sent.
set -eu
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
SRC=deploy/ha-integration
stop() { echo "ha-repo: $*" >&2; exit 1; }

[ $# -eq 1 ] || stop "usage: scripts/ha-repo.sh DIR"
mkdir -p "$1"
out="$(cd "$1" && pwd)"
case "$out/" in "$ROOT/"*) stop "the target must be outside this project" ;; esac
if [ -n "$(ls -A "$out")" ]; then
	[ -e "$out/.git" ] && [ -f "$out/hacs.json" ] || stop "the target is neither empty nor the integration repository: $out"
	[ -z "$(git -C "$out" status --porcelain)" ] || stop "the target has uncommitted changes: $out"
	git -C "$out" rm -rq --ignore-unmatch .
fi
[ -z "$(git -C "$ROOT" status --porcelain -- "$SRC" LICENSE)" ] ||
	echo "ha-repo: WARNING: uncommitted changes are not carried over, the last commit is used" >&2

git -C "$ROOT" archive --format=tar "HEAD:$SRC" -- README.md hacs.json custom_components lovelace automations | tar -xf - -C "$out"
git -C "$ROOT" show HEAD:LICENSE >"$out/LICENSE"
[ ! -e "$out/.git" ] || git -C "$out" add -A
version="$(sed -n 's/^  "version": "\([0-9][0-9.]*\)".*/\1/p' "$out/custom_components/family_hub/manifest.json")"
[ -n "$version" ] || stop "manifest.json has no version"
echo "ha-repo: ready in $out, version $version (name the GitHub release v$version)"
