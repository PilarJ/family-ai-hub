#!/usr/bin/env bash
# Makes scripts/en, the English copy of ./hub, from the Czech source.
#
#   scripts/i18n/build.sh [--strict] [ROOT]
#
# scripts/i18n/en.tsv holds one line for every line of the source that a person
# reads: the Czech one without the space around it, a tab, the English one. Both
# are whole lines of shell code, exactly as they stand (a tab inside one is not
# possible). A line that is not there stays as it is; one with other than ASCII
# characters outside a comment is reported, and with --strict it is an error.
set -euo pipefail
export LC_ALL=C

strict=0
[ "${1:-}" != --strict ] || { strict=1 && shift; }
root="${1:-$(cd "$(dirname "$0")/../.." && pwd)}"
table="$root/scripts/i18n/en.tsv"
out="$root/scripts/en"
[ -r "$table" ] || { echo "missing $table" >&2 && exit 1; }
missing=0

translate() { # from to
	local rc=0
	awk -v table="$table" -v name="${1#"$root/"}" '
		BEGIN {
			while ((getline line < table) > 0) {
				tab = index(line, "\t")
				if (tab) english[substr(line, 1, tab - 1)] = substr(line, tab + 1)
			}
		}
		{
			text = $0
			sub(/^[ \t]+/, "", text)
			indent = substr($0, 1, length($0) - length(text))
			sub(/[ \t]+$/, "", text)
			if (text in english) { print indent english[text]; next }
			print
			if (text !~ /^#/ && text ~ /[^ -~\t]/) {
				printf "%s:%d: no English line: %s\n", name, NR, text >"/dev/stderr"
				missing = 1
			}
		}
		END { exit missing ? 3 : 0 }' "$1" >"$2.tmp.$$" || rc=$?
	[ "$rc" = 0 ] || [ "$rc" = 3 ] || { rm -f "$2.tmp.$$" && exit 1; }
	[ "$rc" = 0 ] || missing=1
	mv -f "$2.tmp.$$" "$2"
}

mkdir -p "$out/hub.d"
for file in "$root"/scripts/hub.d/*.sh; do translate "$file" "$out/hub.d/${file##*/}"; done
for file in "$out"/hub.d/*.sh; do
	[ -f "$root/scripts/hub.d/${file##*/}" ] || rm -f "$file"
done
# Last: its time says how old the whole copy is.
translate "$root/hub" "$out/hub"
chmod 755 "$out/hub"
[ "$missing" = 0 ] || [ "$strict" = 0 ]
