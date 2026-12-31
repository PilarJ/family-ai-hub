#!/bin/sh
# A LaunchDaemon that runs "colima start --foreground" as one user from the start
# of the Mac, without anybody logging in. Nothing is changed unless the owner
# runs install or uninstall, and neither starts nor stops the running Colima.
#
#   sh colima-daemon.sh print|install|uninstall|status
#        [--user NAME] [--profile NAME] [--colima PATH] [--home DIR]
#
# install and uninstall need root (run them with sudo yourself).
# With FileVault on, the disk stays locked after a restart until somebody types a
# password, and nothing of this runs before that.
set -eu

die() {
	printf 'Error: %s\n' "$1" >&2
	exit 1
}
usage="usage: sh colima-daemon.sh print|install|uninstall|status [--user NAME] [--profile NAME] [--colima PATH] [--home DIR]"

system_dir=/Library/LaunchDaemons
dir="${HUB_LAUNCHD_DIR:-$system_dir}" # another directory is for tests

[ $# -gt 0 ] || die "$usage"
action="$1"
shift
user="" profile="" colima="" home=""
while [ $# -gt 0 ]; do
	[ $# -ge 2 ] || die "option $1 needs a value"
	case "$1" in
	--user) user="$2" ;;
	--profile) profile="$2" ;;
	--colima) colima="$2" ;;
	--home) home="$2" ;;
	*) die "$usage" ;;
	esac
	shift 2
done

# Values end up in XML and in file names, so only plain ones are accepted.
plain_name() { case "$1" in "" | -* | .* | *[!A-Za-z0-9._-]*) return 1 ;; esac; }
plain_path() {
	case "$1" in *'<'* | *'>'* | *'&'*) return 1 ;; esac
	case "$1" in /*) return 0 ;; esac
	return 1
}

[ "$profile" != default ] || profile=""
[ -z "$profile" ] || plain_name "$profile" || die "invalid Colima profile name"
label="cz.familyhub.colima${profile:+.$profile}"
plist="$dir/$label.plist"

resolve() {
	[ -n "$user" ] || user="${SUDO_USER:-$(id -un)}"
	plain_name "$user" || die "invalid user name"
	[ "$user" != root ] || die "Colima should not run as root; give --user"
	id -u "$user" >/dev/null 2>&1 || die "user $user does not exist"
	if [ -z "$home" ] && command -v dscl >/dev/null 2>&1; then
		home="$(dscl . -read "/Users/$user" NFSHomeDirectory 2>/dev/null | sed -n 's/^NFSHomeDirectory: //p')"
	fi
	[ -n "$home" ] || home="/Users/$user"
	if [ -z "$colima" ]; then
		# Under sudo the PATH usually lacks Homebrew.
		for colima in "$(command -v colima || true)" /opt/homebrew/bin/colima /usr/local/bin/colima; do
			[ -n "$colima" ] && [ -x "$colima" ] && break
		done
	fi
	plain_path "$home" || die "invalid home directory: $home"
	plain_path "$colima" || die "colima not found; give --colima /path/to/colima"
}

render() {
	log="$home/Library/Logs/familyhub-colima${profile:+-$profile}.log"
	cat <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>$label</string>
	<key>UserName</key>
	<string>$user</string>
	<key>ProgramArguments</key>
	<array>
		<string>$colima</string>
		<string>start</string>
${profile:+		<string>$profile</string>
}		<string>--foreground</string>
	</array>
	<key>EnvironmentVariables</key>
	<dict>
		<key>HOME</key>
		<string>$home</string>
		<key>USER</key>
		<string>$user</string>
		<key>LOGNAME</key>
		<string>$user</string>
		<key>PATH</key>
		<string>${colima%/*}:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin</string>
	</dict>
	<key>WorkingDirectory</key>
	<string>$home</string>
	<key>RunAtLoad</key>
	<true/>
	<!-- Restarted after a failure, not after a deliberate "colima stop". -->
	<key>KeepAlive</key>
	<dict>
		<key>SuccessfulExit</key>
		<false/>
	</dict>
	<key>ThrottleInterval</key>
	<integer>60</integer>
	<key>StandardOutPath</key>
	<string>$log</string>
	<key>StandardErrorPath</key>
	<string>$log</string>
</dict>
</plist>
PLIST
}

need_root() {
	[ "$dir" != "$system_dir" ] || [ "$(id -u)" -eq 0 ] ||
		die "writing to $system_dir needs root: sudo sh $0 $action ..."
}
loaded() { [ "$dir" = "$system_dir" ] && launchctl print "system/$label" >/dev/null 2>&1; }

login_agent() { # warns about the Homebrew service that would start a second Colima
	agent="$home/Library/LaunchAgents/homebrew.mxcl.colima.plist"
	[ ! -f "$agent" ] ||
		printf 'Note: the Homebrew service (%s) starts Colima after login too. After checking a restart, turn it off as %s: brew services stop colima (it also stops the running Colima).\n' "$agent" "$user"
}

case "$action" in
print)
	resolve
	render
	;;
install)
	need_root
	resolve
	[ "$dir" != "$system_dir" ] || [ -x "$colima" ] || die "$colima cannot be started"
	(umask 022 && render >"$plist.tmp")
	chmod 644 "$plist.tmp"
	[ "$(id -u)" -ne 0 ] || chown root:wheel "$plist.tmp"
	mv "$plist.tmp" "$plist"
	printf 'Written: %s\n' "$plist"
	printf 'The running Colima did not change. The service starts after the Mac restarts; check it as described in docs/operations.md.\n'
	login_agent
	if command -v fdesetup >/dev/null 2>&1 && fdesetup status 2>/dev/null | grep -q 'is On'; then
		printf 'Note: FileVault is on. After a restart nothing starts until someone at the Mac enters the disk password.\n'
	fi
	;;
uninstall)
	need_root
	rm -f "$plist"
	printf 'Removed: %s\n' "$plist"
	if loaded; then
		printf 'The service is still loaded and disappears after a restart. Right now: sudo launchctl bootout system/%s (it also stops the Colima it started).\n' "$label"
	fi
	;;
status)
	resolve
	if [ -f "$plist" ]; then
		printf 'LaunchDaemon: installed (%s)\n' "$plist"
	else
		printf 'LaunchDaemon: not installed\n'
	fi
	if loaded; then
		printf 'launchd: the service is loaded\n'
		launchctl print "system/$label" | grep -E '^[[:space:]]*(state|pid|last exit code) =' || true
	else
		printf 'launchd: the service is not loaded\n'
	fi
	login_agent
	;;
*) die "$usage" ;;
esac
