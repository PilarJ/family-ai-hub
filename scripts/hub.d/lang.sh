# shellcheck shell=bash
# The language of ./hub. The scripts here are the Czech source; scripts/en holds
# their English copies, made by scripts/i18n/build.sh. Sourced by hub before
# anything else, so nothing here may need the other files.

# Without an installation: English, unless this computer speaks Czech.
lang_locale() {
	case "${LC_ALL:-${LC_MESSAGES:-${LANG:-}}}" in cs | cs[_.@-]*) echo cs ;; *) echo en ;; esac
}

# lang_of FILE: what the env file says. An installation from before the choice
# has no HUB_LANG and stays Czech.
lang_of() {
	case "$(sed -n "s/^HUB_LANG=//p" "$1" 2>/dev/null | tail -n 1)" in "'en'" | en) echo en ;; *) echo cs ;; esac
}

# The directory of the installations, as resolve_home (common.sh) finds it, but
# without a word about what is wrong with it.
lang_home() {
	local home="${HUB_HOME:-}" pointer="$HOME/.family-ai-hub/location"
	if [ -z "$home" ] && [ -f "$pointer" ]; then IFS= read -r home <"$pointer" || true; fi
	printf '%s' "${home:-$HOME/.family-ai-hub}"
}

# lang_command ARGS...: the command; which installation may stand before it.
lang_command() {
	while :; do
		case "${1:-}" in
		--env) shift && { [ $# -eq 0 ] || shift; } ;;
		--demo | --prod | --env=*) shift ;;
		*) echo "${1:-}" && return 0 ;;
		esac
	done
}

# lang_decide ARGS...: the language of the command ./hub ARGS. In this order: the
# one the command itself names, HUB_LANG, the installation it is about (several
# and none named: English only when all are), this computer.
lang_decide() {
	local cmd name="" kind="" home file lang=""
	cmd="$(lang_command "$@")"
	while [ $# -gt 0 ]; do
		case "$1" in
		--demo | --prod) kind="${1#--}" ;;
		--env=*) name="${1#--env=}" ;;
		--env) name="${2:-}" && { [ $# -lt 2 ] || shift; } ;;
		--lang) [ "$cmd" != install ] || lang="${2:-}" ;;
		en | cs) [ "$cmd" != language ] || lang="$1" ;;
		esac
		shift
	done
	[ -n "$lang" ] || lang="${HUB_LANG:-}"
	case "$lang" in en | cs) echo "$lang" && return 0 ;; esac
	home="$(lang_home)" name="${name:-$kind}" lang=""
	if [ -n "$name" ]; then
		[ ! -f "$home/$name/env" ] || lang="$(lang_of "$home/$name/env")"
	else
		for file in "$home"/*/env; do
			[ -f "$file" ] || continue
			[ "$lang" = cs ] || lang="$(lang_of "$file")"
		done
	fi
	echo "${lang:-$(lang_locale)}"
}

# lang_asks ARGS...: an install at a terminal asks, unless it was told.
lang_asks() {
	[ "$(lang_command "$@")" = install ] && [ -t 0 ] || return 1
	case " $* " in *" --lang "* | *" --answers "*) return 1 ;; esac
}

lang_ask() { # default
	local answer=""
	while :; do
		printf 'Language / Jazyk (en/cs) [%s]: ' "$1" >&2
		IFS= read -r answer || answer="$1"
		case "${answer:-$1}" in en | cs) echo "${answer:-$1}" && return 0 ;; esac
	done
}

# lang_english ROOT: scripts/en is there and usable. A release brings it; sources
# make it when it is missing or older than what it comes from.
lang_english() {
	local file made="$1/scripts/en/hub" old=0
	[ -f "$made" ] || old=1
	if [ "$old" = 0 ] && [ -f "$1/go.mod" ]; then
		for file in "$1/hub" "$1"/scripts/hub.d/*.sh "$1"/scripts/i18n/*; do
			[ ! "$file" -nt "$made" ] || old=1
		done
	fi
	[ "$old" = 1 ] || return 0
	[ -f "$1/scripts/i18n/build.sh" ] && "$BASH" "$1/scripts/i18n/build.sh" "$1" >/dev/null 2>&1
}
