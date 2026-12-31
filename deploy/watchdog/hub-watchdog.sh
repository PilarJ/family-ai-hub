#!/bin/sh
# Watches Family AI Hub from ANOTHER computer and reports when it stops
# answering and when it answers again. One run is one check; cron, launchd or a
# systemd timer repeats it (see examples/). Needs only sh and curl.
#
#   hub-watchdog.sh --url URL (--webhook-file FILE | --notify-cmd PROGRAM)
#                   [--fails 3] [--state FILE] [--cacert FILE] [--timeout 10]
#
#   --url           address that answers 2xx while the Hub is healthy; on the
#                   private network https://HUB:8470/readyz (database too)
#   --webhook-file  file with mode 0600 holding the webhook address; the message
#                   is POSTed as {"text": "..."}
#   --notify-cmd    program called with the message as its only argument
#   --fails         failed checks in a row before an outage is reported
#
# Exit code: 0 checked, 1 the message could not be delivered (it is sent again
# on the next run), 2 wrong configuration.
set -u
umask 077

die() {
	printf 'hub-watchdog: %s\n' "$1" >&2
	exit 2
}

url="" webhook_file="" notify_cmd="" state="" cacert="" fails=3 timeout=10
while [ $# -gt 0 ]; do
	[ $# -ge 2 ] || die "option $1 needs a value"
	case "$1" in
	--url) url="$2" ;;
	--webhook-file) webhook_file="$2" ;;
	--notify-cmd) notify_cmd="$2" ;;
	--state) state="$2" ;;
	--cacert) cacert="$2" ;;
	--fails) fails="$2" ;;
	--timeout) timeout="$2" ;;
	*) die "unknown option: $1" ;;
	esac
	shift 2
done

plain_url() {
	case "$1" in *'"'* | *\\* | *[[:space:]]*) return 1 ;; esac
	case "$1" in http://?* | https://?*) return 0 ;; esac
	return 1
}
plain_url "$url" || die "give --url http(s)://..."
for number in "$fails" "$timeout"; do
	case "$number" in "" | 0* | *[!0-9]*) die "--fails and --timeout must be positive numbers" ;; esac
done
command -v curl >/dev/null 2>&1 || die "curl is missing"

address=""
if [ -n "$webhook_file" ]; then
	[ -z "$notify_cmd" ] || die "choose only one of --webhook-file and --notify-cmd"
	[ -f "$webhook_file" ] && [ ! -L "$webhook_file" ] || die "the file with the webhook address was not found: $webhook_file"
	# shellcheck disable=SC2012 # only the mode column is read
	case "$(ls -ld "$webhook_file" | cut -c1-10)" in
	-rw------- | -r--------) ;;
	*) die "file $webhook_file must have mode 0600" ;;
	esac
	IFS= read -r address <"$webhook_file" || true
	plain_url "$address" || die "file $webhook_file holds no http(s):// address"
else
	[ -n "$notify_cmd" ] && [ -x "$notify_cmd" ] || die "give --webhook-file, or an executable --notify-cmd"
fi

[ -n "$state" ] || state="${XDG_STATE_HOME:-$HOME/.local/state}/family-hub-watchdog/state"
mkdir -p "$(dirname "$state")" || die "cannot create the directory for $state"

# The webhook address goes to curl on its standard input, never as an argument,
# and curl's own messages (which may quote it) are dropped.
notify() { # message
	if [ -n "$notify_cmd" ]; then
		"$notify_cmd" "$1"
	else
		printf 'url = "%s"\n' "$address" |
			curl -q --silent --fail --proto '=http,https' --max-time "$timeout" -H 'Content-Type: application/json' \
				--data "{\"text\": \"$1\"}" -K - >/dev/null 2>&1
	fi
}

report() { # new status, message
	if notify "$2"; then
		status="$1"
		printf '%s %s\n' "$(date '+%Y-%m-%d %H:%M:%S')" "$2"
	else
		printf '%s the report could not be sent: %s\n' "$(date '+%Y-%m-%d %H:%M:%S')" "$2" >&2
		delivery=1
	fi
}

status=up count=0 delivery=0
if [ -f "$state" ]; then
	read -r status count <"$state" || true
	case "$status" in up | down) ;; *) status=up ;; esac
	case "$count" in "" | *[!0-9]*) count=0 ;; esac
fi

set -- --silent --proto '=http,https' --max-time "$timeout" -o /dev/null -w '%{http_code}'
[ -z "$cacert" ] || set -- "$@" --cacert "$cacert"
code="$(curl -q "$@" --url "$url" 2>/dev/null)"
rc=$?

case "$rc:$code" in
0:2??)
	count=0
	[ "$status" = up ] || report up "Family AI Hub RECOVERED: $url answers again."
	;;
*)
	[ "$count" -ge "$fails" ] || count=$((count + 1))
	if [ "$status" = up ] && [ "$count" -ge "$fails" ]; then
		report down "Family AI Hub DOWN: $url does not answer (checks in a row: $count, HTTP $code, curl $rc)."
	fi
	;;
esac

printf '%s %s\n' "$status" "$count" >"$state.tmp" && mv "$state.tmp" "$state" || die "cannot save the state to $state"
exit "$delivery"
