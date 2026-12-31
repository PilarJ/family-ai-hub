#!/bin/sh
# Encrypted backup inside the ops/scheduler containers (busybox sh).
#   backup.sh once [prefix]   create one backup, print its path
#   backup.sh loop            create one whenever the last is older than the interval
# /envsrc holds what belongs into the backup besides the database. The recovery
# key is deliberately not mounted here.
set -eu
umask 077

DIR=/backups
keep=${HUB_BACKUP_KEEP:-14}
interval=${HUB_BACKUP_INTERVAL:-86400}

# say CZECH ENGLISH: a message in the language of the installation.
say() { if [ "${HUB_LANG:-}" = en ]; then echo "$2" >&2; else echo "$1" >&2; fi; }

# An archive is named prefix-time-sequence.age, so names are unique and sort in
# the order they were taken, within one second too. reserve takes the next name
# with an empty directory, which only one run can create; it is kept until the
# archive is confirmed.
reserve() { # prefix: sets out and lock
	stamp=$(date -u +%Y%m%dT%H%M%SZ)
	n=0
	for f in "$DIR/$1-$stamp-"*.age "$DIR/.lock-$1-$stamp-"*; do
		[ -e "$f" ] || continue
		seq=${f##*Z-}
		seq=${seq%.age}
		seq=$(decimal "$seq") || continue # not a name of ours
		[ "$seq" -lt "$n" ] || n=$((seq + 1))
	done
	while [ "$n" -lt 1000 ]; do
		name=$(printf '%s-%s-%03d' "$1" "$stamp" "$n")
		out="$DIR/$name.age" lock="$DIR/.lock-$name"
		if mkdir "$lock" 2>/dev/null; then
			[ -e "$out" ] || return 0
			rmdir "$lock"
		fi
		n=$((n + 1))
	done
	echo "no free backup name in $DIR" >&2
	return 1
}

# A backup without a file the settings point to would restore into a broken
# installation, or one with another certificate. This also catches a container
# that still sees a replaced env file.
referenced_files_present() {
	[ -f /envsrc/env ] || return 0
	for key in HUB_TLS_CERT_FILE HUB_TLS_KEY_FILE; do
		value=$(sed -n "s/^$key=//p" /envsrc/env | tail -n 1 | tr -d "'") || return 1
		[ -z "$value" ] || [ -f "/envsrc/tls/${value##*/}" ] || {
			say "Chyba: nastavení $key odkazuje na tls/${value##*/}, ten ale v záloze není; záloha se nepotvrdí (./hub start obnoví plánovač, ./hub doctor zkontroluje certifikát)" \
				"Error: the setting $key points to tls/${value##*/}, which is not in the backup; the backup is not confirmed (./hub start renews the scheduler, ./hub doctor checks the certificate)"
			return 1
		}
	done
}

# listed FILE: the directory has the name, even when the file cannot be looked at.
listed() {
	for g in "${1%/*}"/*; do
		[ "$g" != "$1" ] || return 0
	done
	return 1
}

once() {
	prefix=${1:-hub}
	# An unreadable directory would match nothing and silently drop out.
	for f in /envsrc/secrets /envsrc/config /envsrc/settings /envsrc/ca /envsrc/tls; do
		[ ! -e "$f" ] || ls "$f" >/dev/null || return 1
	done
	# The api container can write inside settings/: nothing there may stop a
	# backup, or with it every update. What cannot be taken is named.
	skipped=""
	for f in /envsrc/settings/shared /envsrc/settings/tunnel /envsrc/settings/ha /envsrc/settings/host; do
		[ -e "$f" ] || continue
		[ -r "$f" ] && [ -x "$f" ] && ls "$f" >/dev/null || skipped="$skipped ${f#/envsrc/}/"
	done
	referenced_files_present || return 1
	set --
	for f in /envsrc/env /envsrc/VERSION /envsrc/secrets/* /envsrc/config/* /envsrc/ca/* /envsrc/tls/* \
		/envsrc/settings/ha/ha.json /envsrc/settings/ha/ha_token /envsrc/settings/shared/entities.json \
		/envsrc/settings/shared/tunnel.json /envsrc/settings/tunnel/tunnel_token \
		/envsrc/settings/shared/parts.json /envsrc/settings/host/update.json /envsrc/settings/host/parts.json; do
		case "$prefix:${f##*/}" in
		work*:work_*) ;;
		*:work_*) continue ;; # the company realm is backed up separately
		esac
		# Plain files only, so that a link there brings nothing else into the backup.
		case "$f" in
		/envsrc/settings/*)
			# A closed directory on a macOS share can be listed but not looked at.
			if [ ! -e "$f" ] && [ ! -L "$f" ] && listed "$f"; then
				skipped="$skipped ${f#/envsrc/}"
				continue
			fi
			if [ -L "$f" ] || { [ -e "$f" ] && { [ -z "$(find "$f" -prune -type f -links 1)" ] || [ ! -r "$f" ] || [ "$(wc -c <"$f")" -gt 1048576 ]; }; }; then
				skipped="$skipped ${f#/envsrc/}"
				continue
			fi
			;;
		esac
		[ "$f" != /envsrc/config/files_key ] || continue # written below
		[ -f "$f" ] && set -- "$@" --include "${f#/envsrc/}=$f"
	done
	# The key of the stored files once more, under config/: a restore by ./hub
	# 1.2.0 puts back what is there and knows nothing of secrets/files_key.
	case $prefix in
	work*) ;;
	*)
		f=/envsrc/secrets/files_key
		[ -s "$f" ] || f=/envsrc/config/files_key
		[ ! -f "$f" ] || set -- "$@" --include "config/files_key=$f"
		;;
	esac
	reserve "$prefix" || return 1
	rc=0
	confirm "$prefix" "$@" || rc=1
	rmdir "$lock" || true
	[ "$rc" = 0 ] && printf '%s\n' "$out"
}

# decimal VALUE: digits only, of sane length and without the leading zeros that
# would make it octal. Nothing else may reach $(( )).
decimal() {
	case $1 in "" | *[!0-9]*) return 1 ;; esac
	[ "${#1}" -le 12 ] || return 1
	v=${1#"${1%%[!0]*}"}
	printf '%s' "${v:-0}"
}

# last_backup PREFIX: the last finished backup, as b_at b_file b_complete (the
# last one with nothing left out) and b_left (what this one left out). The same
# reader for ./hub is in scripts/hub.d/common.sh.
# shellcheck disable=SC2034 # the results are read by the callers
last_backup() {
	b_at="" b_file="" b_complete="" b_left="" s_at="" s_file=""
	[ ! -f "$DIR/last-backup-$1" ] || read -r b_at b_file b_complete b_left <"$DIR/last-backup-$1" || true
	[ "$b_complete" != - ] || b_complete=""
	[ ! -f "$DIR/last-success-$1" ] || read -r s_at s_file <"$DIR/last-success-$1" || true
	[ -z "$b_at" ] || b_at=$(decimal "$b_at") || b_at=""
	[ -z "$s_at" ] || s_at=$(decimal "$s_at") || s_at=""
	# A newer last success without a newer record was written by an older release.
	if [ -n "$b_at" ] && [ "${s_at:-0}" -le "$b_at" ]; then
		return 0
	fi
	b_at=$s_at b_file=$s_file b_left=""
	[ ! -f "$DIR/incomplete-$1" ] || b_left=$(cat "$DIR/incomplete-$1")
	if [ -f "$DIR/last-complete-$1" ]; then
		read -r b_complete <"$DIR/last-complete-$1" || true
	elif [ -z "$b_left" ]; then
		b_complete=$s_file
	fi
}

# put FILE LINE: replaces FILE in one step, flushed first where dd can.
put() {
	printf '%s\n' "$2" >"$DIR/.record-$name" || return 1
	dd if=/dev/null of="$DIR/.record-$name" conv=notrunc,fsync count=0 2>/dev/null ||
		say "Varování: záznam o záloze nelze vynutit na disk" "Warning: the backup record cannot be flushed to disk"
	mv "$DIR/.record-$name" "$1"
}

# confirm PREFIX INCLUDES...: writes $out and records it as the last success.
confirm() {
	prefix=$1
	shift
	manifest=$(hubd backup create --recipient "$HUB_BACKUP_RECIPIENT" --out "$out" "$@") || return 1
	[ -s "$out" ] || {
		say "Chyba: záloha $out nevznikla" "Error: the backup $out was not created"
		return 1
	}
	# Also what hubd had to leave out: a file may change after the look above.
	skipped="$skipped $(printf '%s' "$manifest" | tr -d ' \t\r\n' | sed -n 's/.*"skipped":\[\([^]]*\)\].*/\1/p' | tr -d '"' | tr ',' ' ')"
	# shellcheck disable=SC2086 # fixed names, one space between them
	skipped=$(printf '%s ' $skipped)
	skipped=${skipped% }
	if [ -n "$skipped" ]; then
		say "Varování: záloha ${out##*/} je NEÚPLNÁ, chybí v ní: $skipped (./hub doctor)" \
			"Warning: the backup ${out##*/} is INCOMPLETE, missing: $skipped (./hub doctor)"
	fi
	# One record says it all, so that a run cut off anywhere leaves the previous
	# state or this one. The complete one is kept by prune even when newer,
	# incomplete ones fill the count.
	last_backup "$prefix"
	complete=$b_complete
	[ -n "$skipped" ] || complete=${out##*/}
	at=$(date +%s) || return 1
	put "$DIR/last-backup-$prefix" "$at ${out##*/} ${complete:--}${skipped:+ $skipped}" || return 1
	# What a release before this one reads after a rollback.
	put "$DIR/last-success-$prefix" "$at ${out##*/}" || return 1
	rm -f "$DIR/incomplete-$prefix" "$DIR/last-complete-$prefix"
	# Update backups are what a rollback restores, so only ./hub removes them,
	# after a confirmed update (release.sh).
	case $prefix in
	preupdate | work-preupdate) ;;
	*) prune "$prefix" ;;
	esac
}

# Reverse lexical order is newest first. An archive whose name is still reserved
# belongs to a run that has not finished, this one included, and stays.
prune() {
	# A reservation left by a killed run stops protecting after a day.
	find "$DIR" -maxdepth 1 -type d -name '.lock-*' -mtime +0 -exec rmdir {} \; 2>/dev/null || true
	find "$DIR" -maxdepth 1 -type f -name '.record-*' -mtime +0 -exec rm -f {} \; 2>/dev/null || true
	last_backup "$1"
	complete=$b_complete
	# shellcheck disable=SC2010 # only our own timestamped names are matched
	ls -1 "$DIR" | grep -E "^$1-[0-9]{8}T.*\.age$" | sort -r | tail -n +"$((keep + 1))" |
		while IFS= read -r old; do
			[ "$old" = "$complete" ] || [ -d "$DIR/.lock-${old%.age}" ] || rm -f "$DIR/$old"
		done
}

case ${1:-} in
once) once "${2:-hub}" ;;
loop)
	trap 'exit 0' TERM INT
	prefix=${HUB_BACKUP_PREFIX:-hub}
	while :; do
		last_backup "$prefix"
		last=${b_at:-0}
		wait=300
		if [ $(($(date +%s) - last)) -ge "$interval" ]; then
			if once "$prefix"; then
				rm -f "$DIR/last-failure-$prefix"
			else
				date +%s >"$DIR/last-failure-$prefix"
				echo "backup failed, retrying in one hour" >&2
				wait=3600
			fi
		fi
		sleep "$wait" &
		wait $!
	done
	;;
*)
	echo "usage: backup.sh once [prefix] | loop" >&2
	exit 2
	;;
esac
