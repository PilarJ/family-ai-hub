#!/usr/bin/env bash
# Prepares the public repository: a new one in an empty local directory, with ONE
# new commit holding the tracked files of the current commit, without the paths
# in scripts/publish-exclude.txt and without any history. Then runs
# publish-check.sh on it. It never adds a remote and never pushes. It needs your
# deny list (see publish-check.sh) and does not start without it.
#
#   scripts/publish-prepare.sh TARGET --name NAME --email ADDRESS [--force]
#
# ADDRESS is written into the public history for good, so only a GitHub noreply
# address is taken (GitHub: Settings > Emails); --force allows another one.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd -P)"

usage() {
	echo "usage: scripts/publish-prepare.sh TARGET --name NAME --email ADDRESS [--force]" >&2
	exit 2
}
stop() {
	echo "publish-prepare: $*" >&2
	exit 2
}

target="" name="" email="" force=""
while [ $# -gt 0 ]; do
	case "$1" in
	--name)
		[ $# -ge 2 ] || usage
		name="$2"
		shift
		;;
	--email)
		[ $# -ge 2 ] || usage
		email="$2"
		shift
		;;
	--force) force=1 ;;
	-*) usage ;;
	*)
		[ -z "$target" ] || usage
		target="$1"
		;;
	esac
	shift
done
[ -n "$target" ] && [ -n "$name" ] && [ -n "$email" ] || usage
case "$email" in
*@users.noreply.github.com) ;;
*) [ -n "$force" ] || stop "--email is not a GitHub noreply address; if that is intended, add --force" ;;
esac

[ "$(git -C "$ROOT" rev-parse --show-toplevel)" = "$ROOT" ] || stop "the script must lie in the repository"
# Checked before anything is created, so a refused target stays untouched.
parent="$(cd "$(dirname "$target")" 2>/dev/null && pwd -P)" || stop "the parent directory of the target does not exist"
full="$parent/$(basename "$target")"
case "$full/" in "$ROOT"/*) stop "the target must not lie inside this repository" ;; esac
if [ -e "$full" ]; then
	[ -d "$full" ] && [ -z "$(ls -A "$full")" ] || stop "the target must be an empty or missing directory"
fi

[ -z "$(git -C "$ROOT" status --porcelain)" ] ||
	echo "publish-prepare: WARNING: uncommitted changes do not get into the copy, the last commit is used" >&2

deny="$(bash "$ROOT/scripts/publish-check.sh" --list-deny)" || stop "create the deny list first"

pathspec=()
while IFS= read -r line || [ -n "$line" ]; do
	case "$line" in '' | '#'*) continue ;; esac
	pathspec[${#pathspec[@]}]=":(exclude,literal)$line"
done <"$ROOT/scripts/publish-exclude.txt"

work="$(mktemp -d)"
trap 'rm -rf "${work:?}"' EXIT
# What the commit must hold, to compare with what it does hold.
git -C "$ROOT" ls-tree -r --full-tree HEAD >"$work/all"
git -C "$ROOT" archive --format=tar HEAD -- . ${pathspec[@]+"${pathspec[@]}"} >"$work/tree.tar"
tar -tf "$work/tree.tar" | grep -v '/$' | LC_ALL=C sort >"$work/want"
awk -F'\t' 'NR == FNR { keep[$0] = 1; next } $2 in keep' "$work/want" "$work/all" | LC_ALL=C sort >"$work/expected"

mkdir -p "$full"
tar -xf "$work/tree.tar" -C "$full"
# No template, hook, signature or setting of this computer gets into the result.
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
export GIT_AUTHOR_NAME="$name" GIT_AUTHOR_EMAIL="$email" GIT_COMMITTER_NAME="$name" GIT_COMMITTER_EMAIL="$email"
git init -q --template= "$full"
git -C "$full" symbolic-ref HEAD refs/heads/main
git -C "$full" add -A -f
git -C "$full" -c core.quotePath=true commit -q -m "chore: initial public release"

git -C "$full" ls-tree -r --full-tree HEAD | LC_ALL=C sort >"$work/got"
cmp -s "$work/expected" "$work/got" || stop "the new commit does not match the source tree, do not publish: $full"

allow=()
[ -z "$force" ] || allow=(--allow-email "$email")
if ! bash "$ROOT/scripts/publish-check.sh" --deny "$deny" ${allow[@]+"${allow[@]}"} "$full"; then
	echo "publish-prepare: the check failed; fix the source, remove $full and run again" >&2
	exit 1
fi
echo "publish-prepare: ready in $full (one commit, no remote, nothing was sent)"
