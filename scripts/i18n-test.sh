#!/usr/bin/env bash
# Tests of the two languages of ./hub. Needs no Docker and touches nothing
# outside a temporary directory (and scripts/en, which is generated).
set -uo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
export HOME="$work/home" HUB_HOME="$work/hub"
unset HUB_LANG LC_ALL LC_MESSAGES LANG
mkdir -p "$HOME" "$HUB_HOME"
failed=0
check() { # name want got
	if [ "$2" = "$3" ]; then echo "ok   $1"; else
		printf 'FAIL %s\n  want: %s\n  got:  %s\n' "$1" "$2" "$3"
		failed=1
	fi
}
table="$ROOT/scripts/i18n/en.tsv"

# ---- the table and the copy ----
check "every Czech line has an English one" "0 " "$(out="$(bash "$ROOT/scripts/i18n/build.sh" --strict "$ROOT" 2>&1)"; echo "$? $out")"
check "a tab separates two texts on every line" "" "$(awk -F '\t' 'NF != 2 || $1 == "" || $2 == ""' "$table")"
check "no Czech line is there twice" "" "$(cut -f 1 "$table" | LC_ALL=C sort | uniq -d)"
check "no English line is left without its Czech one" "" "$(LC_ALL=C awk -F '\t' '
	FILENAME == ARGV[1] { want[$1] = 1; next }
	{ sub(/^[ \t]+/, ""); sub(/[ \t]+$/, ""); delete want[$0] }
	END { for (line in want) print line }' "$table" "$ROOT/hub" "$ROOT"/scripts/hub.d/*.sh)"
check "the English copy is ASCII outside comments" "" \
	"$(LC_ALL=C grep -n '[^ -~	]' "$ROOT/scripts/en/hub" "$ROOT"/scripts/en/hub.d/*.sh | grep -v ':[0-9]*:[[:space:]]*#')"
for file in "$ROOT/hub" "$ROOT"/scripts/hub.d/*.sh; do
	copy="$ROOT/scripts/en/${file#"$ROOT/"}"
	copy="${copy/scripts\/en\/scripts/scripts/en}"
	check "bash -n and length: ${copy#"$ROOT/"}" "0 $(wc -l <"$file")" "$(bash -n "$copy" 2>&1; echo "$? $(wc -l <"$copy")")"
done

# ---- which language ----
. "$ROOT/scripts/hub.d/lang.sh"
check "no installation, no locale" en "$(lang_decide help)"
check "no installation, Czech computer" cs "$(LANG=cs_CZ.UTF-8 lang_decide help)"
check "no installation, LC_ALL goes first" en "$(LC_ALL=C LANG=cs_CZ.UTF-8 lang_decide help)"
check "HUB_LANG goes before the locale" cs "$(HUB_LANG=cs lang_decide install --demo)"
check "HUB_LANG that means nothing is ignored" en "$(HUB_LANG=xx lang_decide help)"
check "install --lang goes before HUB_LANG" cs "$(HUB_LANG=en lang_decide install --prod --lang cs)"
mkdir -p "$HUB_HOME/prod" "$HUB_HOME/t"
echo "HUB_DEMO='false'" >"$HUB_HOME/prod/env"
check "an installation from before the choice is Czech" cs "$(lang_decide status --prod)"
check "an installation from before the choice, none named" cs "$(lang_decide status)"
check "install over it stays Czech" cs "$(lang_decide install --prod)"
check "another one that is not there yet" en "$(lang_decide install --demo)"
printf "HUB_LANG='en'\n" >"$HUB_HOME/t/env"
check "the named one decides" "en en cs" "$(echo "$(lang_decide status --env t) $(lang_decide --env=t status) $(lang_decide status --prod)")"
check "several of them in two languages" cs "$(lang_decide status)"
check "HUB_LANG goes before the installation" cs "$(HUB_LANG=cs lang_decide status --env t)"
check "install after the environment is install" cs "$(lang_decide --demo install --lang cs)"
check "language speaks the new one" "en cs" "$(echo "$(lang_decide language en --prod) $(lang_decide language cs --env t)")"
check "an environment named en is not a language" cs "$(lang_decide language --env en cs)"
printf "HUB_LANG='en'\n" >"$HUB_HOME/prod/env"
check "several of them, all English" en "$(lang_decide status)"
check "the pointer to the directory is followed" en "$(
	mkdir -p "$HOME/.family-ai-hub" && echo "$HUB_HOME" >"$HOME/.family-ai-hub/location"
	HUB_HOME="" LANG=cs_CZ lang_decide status
)"
rm -rf "$HOME/.family-ai-hub" "$work/hub"

# ---- ./hub itself ----
first() { "$@" 2>&1 | head -n 1; }
check "help in English" "Usage:" "$(HUB_LANG=en first "$ROOT/hub" help | cut -d ' ' -f 1)"
check "help in Czech" "Použití:" "$(HUB_LANG=cs first "$ROOT/hub" help | cut -d ' ' -f 1)"
check "the exit status comes through" "1 Error: unknown command: nothing" "$(out="$(HUB_LANG=en "$ROOT/hub" nothing 2>&1)"; echo "$? $(printf '%s\n' "$out" | grep '^Error')")"
check "an unknown language is refused" "Error: the language can be en or cs, not de" "$(first "$ROOT/hub" install --demo --lang de </dev/null)"

# ---- a source that changes, a package that brings its copy ----
mkdir -p "$work/src/scripts"
cp "$ROOT/hub" "$work/src/"
cp -R "$ROOT/scripts/hub.d" "$ROOT/scripts/i18n" "$work/src/scripts/"
: >"$work/src/go.mod"
check "sources make the copy themselves" Usage: "$(HUB_LANG=en first "$work/src/hub" help | cut -d ' ' -f 1)"
touch -t 202001010000 "$work/src/scripts/en/hub"
HUB_LANG=en "$work/src/hub" help >/dev/null 2>&1
check "and make it again when it is old" "" "$(find "$work/src/hub" -newer "$work/src/scripts/en/hub")"
rm "$work/src/go.mod"
touch -t 202001010000 "$work/src/scripts/en/hub"
stamp="$(ls -l "$work/src/scripts/en/hub")"
HUB_LANG=en "$work/src/hub" help >/dev/null 2>&1
check "a package is left as it is" "$stamp" "$(ls -l "$work/src/scripts/en/hub")"
rm -rf "$work/src/scripts/en" "$work/src/scripts/i18n"
check "without the copy it speaks Czech" "Použití:" "$(HUB_LANG=en first "$work/src/hub" help | cut -d ' ' -f 1)"

# ---- answers of the wizard ----
answer_in() { # directory key default answer
	(
		# shellcheck source=scripts/hub.d/common.sh
		. "$ROOT/$1/common.sh"
		# shellcheck source=scripts/hub.d/install.sh
		. "$ROOT/$1/install.sh"
		# shellcheck disable=SC2034 # ask reads it
		ANSWERS=""
		ask "$2" question "$3" 2>/dev/null <<<"$4"
		var="ANS_$2"
		printf '%s ' "${!var}"
	)
}
for dir in scripts/hub.d scripts/en/hub.d; do
	check "answers mean the same: $dir" "ano ano ne ne ano ponechat ponechat " "$(
		answer_in $dir REMOTE no yes
		answer_in $dir REMOTE ne ano
		answer_in $dir REMOTE yes no
		answer_in $dir REMOTE ano ne
		answer_in $dir UPDATE_AGENT yes ""
		answer_in $dir TLS_CERT keep ""
		answer_in $dir TLS_CERT "" ponechat
	)"
done

# ---- ./hub language ----
switch() { # language running(0 = yes)
	local running="$2"
	(
		. "$ROOT/scripts/hub.d/common.sh"
		. "$ROOT/scripts/hub.d/ops.sh"
		# shellcheck disable=SC2034 # cmd_language reads it
		ENV_DIR="$work/env" REL_DIR="$ROOT"
		ua_running() { return "$running"; }
		cmd_start() { echo "start in $HUB_LANG"; }
		info() { :; }
		HUB_LANG=cs
		cmd_language "$1" 2>/dev/null
	)
	echo "$? $(grep -c '^HUB_LANG=' "$work/env/env") $(lang_of "$work/env/env")"
}
mkdir -p "$work/env"
echo "HUB_DEMO='false'" >"$work/env/env"
running() { switch "$1" 0 | tr '\n' ' '; }
check "language: nothing is changed by a wrong one" "1 0 cs" "$(switch de 1)"
check "language: a stopped Hub is not started" "0 1 en" "$(switch en 1)"
check "language: a running one starts with the new one" "start in cs 0 1 cs " "$(running cs)"
check "language: and back" "start in en 0 1 en " "$(running en)"

[ "$failed" = 0 ] && echo "all passed"
exit "$failed"
