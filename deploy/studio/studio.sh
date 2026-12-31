#!/usr/bin/env bash
# Install and control the Family Hub worker on the Mac Studio (LaunchAgent) or
# on Linux (files only). Nothing needs root.
#
#   studio.sh install --binary PATH   copy the binary, config template and plist
#   studio.sh check                   hubd studio check
#   studio.sh start | stop | status
#   studio.sh uninstall [--purge]     --purge also removes config and secrets
#
# --prefix DIR installs under DIR instead of $HOME and never calls launchctl.
set -euo pipefail

LABEL=cz.familyhub.studio
here=$(cd "$(dirname "$0")" && pwd)

die() { echo "Error: $*" >&2; exit 1; }

command=${1:-}
[ $# -gt 0 ] && shift
prefix="" binary="" purge=0
while [ $# -gt 0 ]; do
	case $1 in
	--prefix) [ $# -ge 2 ] || die "--prefix needs a directory"; prefix=$2; shift 2 ;;
	--binary) [ $# -ge 2 ] || die "--binary needs a path"; binary=$2; shift 2 ;;
	--purge) purge=1; shift ;;
	*) die "unknown option $1" ;;
	esac
done

root=${prefix:-$HOME}
case $root in /*) ;; *) die "--prefix must be an absolute path" ;; esac
os=$(uname -s)
if [ "$os" = Darwin ]; then
	base="$root/Library/Application Support/familyhub-studio"
	logs="$root/Library/Logs/familyhub-studio"
else
	base="$root/.local/share/familyhub-studio"
	logs="$base/logs"
fi
bin="$base/bin/hubd"
config="$base/studio.json"
plist="$root/Library/LaunchAgents/$LABEL.plist"

xml() { printf '%s' "$1" | sed -e 's/&/\&amp;/g' -e 's/</\&lt;/g' -e 's/>/\&gt;/g'; }
# Escapes a value for the replacement part of sed with | as the delimiter.
repl() { printf '%s' "$1" | sed -e 's/[\\&|]/\\&/g'; }

launch() {
	[ "$os" = Darwin ] || die "start and stop through launchd are macOS only; on Linux see docs/mac-studio.md"
	if [ -n "$prefix" ]; then
		echo "Test mode: launchctl $*"
	else
		launchctl "$@"
	fi
}

case $command in
install)
	[ -n "$binary" ] || die "give --binary with the path of a built hubd"
	[ -f "$binary" ] && [ -x "$binary" ] || die "$binary is not an executable file"
	umask 077
	mkdir -p "$base/bin" "$base/secrets" "$logs"
	chmod 700 "$base" "$base/secrets"
	cp "$binary" "$bin.new"
	chmod 755 "$bin.new"
	mv "$bin.new" "$bin"
	if [ -e "$config" ]; then
		echo "The configuration exists already, keeping it: $config"
	else
		cp "$here/studio.example.json" "$config"
		echo "Fill in the configuration: $config"
	fi
	if [ "$os" = Darwin ]; then
		mkdir -p "$(dirname "$plist")"
		sed -e "s|@BIN@|$(repl "$(xml "$bin")")|g" \
			-e "s|@CONFIG@|$(repl "$(xml "$config")")|g" \
			-e "s|@LOG@|$(repl "$(xml "$logs/worker.log")")|g" \
			"$here/$LABEL.plist.tmpl" >"$plist"
		plutil -lint "$plist" >/dev/null || die "the generated plist is not valid"
		echo "LaunchAgent: $plist"
	fi
	echo "Put the secrets in $base/secrets (chmod 600), then run: studio.sh check and studio.sh start"
	;;
check)
	[ -x "$bin" ] || die "the worker is not installed"
	exec "$bin" studio check --config "$config"
	;;
start)
	[ -f "$plist" ] || die "the worker is not installed"
	launch bootstrap "gui/$(id -u)" "$plist"
	;;
stop)
	launch bootout "gui/$(id -u)/$LABEL"
	;;
status)
	launch print "gui/$(id -u)/$LABEL"
	;;
uninstall)
	if [ "$os" = Darwin ]; then
		if [ -z "$prefix" ] && launchctl print "gui/$(id -u)/$LABEL" >/dev/null 2>&1; then
			launch bootout "gui/$(id -u)/$LABEL"
		fi
		rm -f "$plist"
	fi
	rm -f "$bin"
	if [ "$purge" = 1 ]; then
		rm -rf "$base" "$logs"
		echo "Removed including configuration and secrets."
	else
		echo "Removed the program and the service. Configuration and secrets stayed in $base (--purge removes them)."
	fi
	echo "Also revoke the node tokens on the Hub."
	;;
*)
	die "usage: studio.sh install|check|start|stop|status|uninstall [--prefix DIR] [--binary PATH] [--purge]"
	;;
esac
