# shellcheck shell=bash
# One journal for every operation that replaces data or the release
# (restore, update, rollback): $ENV_DIR/journal. Phases:
#   prepare  nothing of the installation changed yet: forget the operation
#   switch   files and databases may be half replaced: go back
#   commit   confirmed: go forward
# The same recovery runs after an error or Ctrl-C (EXIT trap) and, from the next
# ./hub command, after a killed process or a restart of the host.

# settings/ is copied apart: only the files of SETTINGS_STATE, through sx.
STATE_DIRS="secrets config ca tls"

# flush_file writes one file to the disk. The sync command is not used: it waits
# for every disk of the computer and never returns when an unrelated one hangs.
flush_file() {
	dd if=/dev/null of="$1" conv=notrunc,fsync count=0 2>/dev/null || {
		warn "nelze potvrdit zápis souboru $1 na disk"
		return 1
	}
}

# jput KEY VALUE: the old record stays unless the new one reached the disk.
jput() {
	local file="$ENV_DIR/journal/$1"
	printf '%s\n' "$2" >"$file.tmp" && flush_file "$file.tmp" && mv "$file.tmp" "$file" && flush_file "$file"
}
previous_version() { [ ! -e "$ENV_DIR/previous" ] || cat "$ENV_DIR/previous"; }

# The record as journal_load read it. Every decision rests on these values: a
# read that failed must not pass for an empty value, which would decide otherwise.
J_pid="" J_op="" J_phase="" J_old_current="" J_old_previous="" J_new_current=""
J_new_previous="" J_realms="" J_keep_prev="" J_copied="" J_backup="" J_backup_work="" J_compromised="" J_names=""

journal_load() {
	local key value
	J_names="$(ls "$ENV_DIR/journal")" || return 1
	for key in pid op phase old_current old_previous new_current new_previous realms keep_prev copied backup backup_work compromised; do
		value=""
		! journal_has "$key" || value="$(cat "$ENV_DIR/journal/$key")" || return 1
		printf -v "J_$key" '%s' "$value"
	done
}
journal_has() {
	case "
$J_names
" in *"
$1
"*) return 0 ;; esac
	return 1
}

# /proc first: the ps of busybox (Alpine) has no -p.
pid_running() {
	[ -n "$1" ] && [ "$1" != "$$" ] || return 1
	if [ -r "/proc/$1/cmdline" ]; then
		tr '\0' ' ' <"/proc/$1/cmdline"
	else
		ps -p "$1" -o command= 2>/dev/null
	fi | grep hub >/dev/null
}

# lock_env: one changing command per environment at a time. The lock lies beside
# the environment, which "install" is yet to create and "uninstall --purge"
# removes. The one of a dead process is taken over, so a kill needs no repair.
LOCK_FILE=""
lock_env() {
	local file="$HUB_HOME/.$ENV_NAME.lock" pid tries=0 waited=0
	[ -z "$LOCK_FILE" ] || return 0
	(umask 077 && mkdir -p "$HUB_HOME") || die "nelze vytvořit $HUB_HOME"
	until (umask 077 && set -C && printf '%s\n' "$$" >"$file") 2>/dev/null; do
		[ -e "$file" ] || die "do $HUB_HOME nelze zapisovat"
		tries=$((tries + 1))
		[ "$tries" -le 5 ] || die "zámek $file nelze převzít; nic se nezměnilo. Když žádný jiný příkaz ./hub neběží, smažte $file a $file.takeover"
		pid="$(cat "$file" 2>/dev/null)" || pid=""
		# Empty: created this very moment, or cut off before the number was written.
		[ -n "$pid" ] || { sleep 1 && pid="$(cat "$file" 2>/dev/null)"; } || pid=""
		if pid_running "$pid"; then
			# Stopping waits a while and asks an install that runs to give way.
			[ "${LOCK_INTERRUPT:-0}" = 1 ] && [ "$waited" -lt "${LOCK_WAIT:-60}" ] ||
				die "probíhá jiná operace ./hub (PID $pid) nad prostředím $ENV_NAME; počkejte na její dokončení. Nic se nezměnilo."
			echo "${LOCK_YIELD:-}" >"$HUB_HOME/.$ENV_NAME.interrupt"
			sleep 1
			waited=$((waited + 1)) tries=0
			continue
		fi
		# One command at a time removes a dead lock, and only if it is still the
		# dead one: another may have taken it over since.
		mkdir "$file.takeover" 2>/dev/null || { sleep 1 && continue; }
		[ "$(cat "$file" 2>/dev/null)" != "$pid" ] || rm -f "$file"
		rmdir "$file.takeover"
	done
	LOCK_FILE="$file"
	rm -f "$HUB_HOME/.$ENV_NAME.interrupt"
	trap unlock_env EXIT
}

unlock_env() {
	[ -n "$LOCK_FILE" ] || return 0
	[ "$(cat "$LOCK_FILE" 2>/dev/null)" != "$$" ] || rm -f "$LOCK_FILE"
	LOCK_FILE=""
}

# journal_unsettled: an operation that is neither confirmed nor taken back yet.
# A confirmed one may keep its record only to repeat the cleanup.
journal_unsettled() {
	[ -d "$ENV_DIR/journal" ] && [ "$(cat "$ENV_DIR/journal/phase" 2>/dev/null)" != commit ]
}

# cleanup_owed: confirmed, but the cleanup did not finish (keep_record).
cleanup_owed() {
	[ -d "$ENV_DIR/journal" ] && [ "$(cat "$ENV_DIR/journal/phase" 2>/dev/null)" = commit ] && ! journal_busy
}

# A record that waits for its cleanup lets no other operation in.
refuse_unfinished() {
	[ ! -d "$ENV_DIR/journal" ] || journal_busy ||
		die "předchozí operace ještě není uklizená (databázi hub_prev se nepodařilo odstranit); po odstranění příčiny spusťte ./hub start --env $ENV_NAME a příkaz opakujte. Nic se nezměnilo."
}

# An owner that cannot be read counts as running: nothing may be removed then.
journal_busy() {
	local pid
	[ -e "$ENV_DIR/journal/pid" ] || return 1
	pid="$(cat "$ENV_DIR/journal/pid")" || return 0
	pid_running "$pid"
}

# copy_state FROM TO copies everything an operation may replace, except databases.
copy_state() {
	local d
	for d in $STATE_DIRS; do
		[ ! -d "$1/$d" ] || cp -Rp "$1/$d" "$2/" || return 1
	done
	# Also when there is none yet: a migration may create it, and going back must
	# then empty it.
	(umask 077 && mkdir -p "$2/settings") || return 1
	local n rc
	# A directory a service has closed would hide its files from the record.
	(ENV_DIR="$1" && heal_settings) || return 1
	for n in $SETTINGS_STATE; do
		(ENV_DIR="$1" && setting_there "$n") || continue
		(umask 077 && mkdir -p "$2/settings/${n%/*}") || return 1
		rc=0
		(ENV_DIR="$1" && sx get "$n" </dev/null) >"$2/settings/$n" || rc=$?
		case "$rc" in
		0) continue ;;
		3) ;;
		# A link or pipe planted there is left out: it must not stop every update.
		4) warn "settings/$n není obyčejný soubor, do záznamu se nepřebírá" ;;
		# Anything else: without the value a rollback would remove it.
		*) return 1 ;;
		esac
		rm -f "$2/settings/$n" || return 1
	done
	cp -p "$1/env" "$2/env"
}

# sync_settings FROM TO: the record is the host's own, TO/settings is not.
sync_settings() {
	local n
	# A record written by a release up to 1.0.0 knows nothing of settings/.
	[ -d "$1/settings" ] || return 0
	(ENV_DIR="$2" && ensure_settings_dir) || return 1
	for n in $SETTINGS_STATE; do
		if [ -f "$1/settings/$n" ]; then
			! (ENV_DIR="$2" && setting_get "$n" 2>/dev/null) | cmp -s - "$1/settings/$n" || continue
			(ENV_DIR="$2" && sx put "$n" <"$1/settings/$n") || return 1
		else
			(ENV_DIR="$2" && setting_rm "$n") || return 1
		fi
	done
}

# sync_file renames a finished copy over the target, so a file is never half written.
sync_file() { # from to
	! cmp -s "$1" "$2" || return 0
	cp -p "$1" "$2.hub-new" && flush_file "$2.hub-new" && mv -f "$2.hub-new" "$2"
}

# sync_state FROM TO makes the files of TO exactly those of FROM, including the
# removal of files FROM does not have. The directories themselves stay, so
# nothing that has them mounted is left with a deleted one.
sync_state() {
	local d rel list="$ENV_DIR/journal/list"
	sync_settings "$1" "$2" || return 1
	for d in $STATE_DIRS; do
		if [ -d "$1/$d" ]; then
			(umask 077 && mkdir -p "$2/$d") || return 1
			(cd "$1/$d" && find . -type f) >"$list" || return 1
			while IFS= read -r rel; do
				mkdir -p "$2/$d/${rel%/*}" && sync_file "$1/$d/$rel" "$2/$d/$rel" || return 1
			done <"$list" || return 1
		fi
		[ -d "$2/$d" ] || continue
		(cd "$2/$d" && find . -type f) >"$list" || return 1
		while IFS= read -r rel; do
			[ -f "$1/$d/$rel" ] || rm -f "$2/$d/$rel" || return 1
		done <"$list" || return 1
	done
	sync_file "$1/env" "$2/env"
}

put_file_line() { # value file
	printf '%s\n' "$1" >"$2.tmp" && flush_file "$2.tmp" && mv "$2.tmp" "$2"
}

put_pointers() { # current previous
	put_file_line "$1" "$ENV_DIR/current" || return 1
	if [ -n "$2" ]; then
		put_file_line "$2" "$ENV_DIR/previous"
	else
		rm -f "$ENV_DIR/previous"
	fi
}

# journal_begin OPERATION opens the record, stops the writers and only then takes
# the state to go back to: what the web confirmed until then is part of it. A
# kill before "switch" changes nothing, so a partial record is just forgotten.
journal_begin() {
	local broken="záznam operace nelze bezpečně zapsat na disk (plný disk?); nic se nezměnilo"
	local current previous
	current="$(cat "$ENV_DIR/current")" && previous="$(previous_version)" ||
		die "číslo verze nelze přečíst; nic se nezměnilo"
	refuse_unfinished
	(umask 077 && mkdir "$ENV_DIR/journal") 2>/dev/null || die "probíhá jiná operace ($ENV_DIR/journal)"
	{ jput pid "$$" && jput op "$1" && jput phase prepare &&
		jput old_current "$current" &&
		jput old_previous "$previous" &&
		jput realms ""; } || die "$broken"
	trap abort_operation EXIT
	trap 'exit 130' INT TERM HUP
	stop_writers
	(umask 077 && mkdir "$ENV_DIR/journal/old") && copy_state "$ENV_DIR" "$ENV_DIR/journal/old" ||
		die "$broken"
}

# journal_phase NAME records the next phase, after everything it relies on.
journal_phase() {
	local file files
	files="$(find "$ENV_DIR/journal" -type f)" || return 1
	while IFS= read -r file; do
		flush_file "$file" || return 1
	done <<<"$files" || return 1
	jput phase "$1"
}

# journal_commit CURRENT PREVIOUS: the point of no return. Only after it are the
# services published again.
journal_commit() {
	{ jput new_current "$1" && jput new_previous "$2" && journal_phase commit; } || {
		# The record may be there without having reached the disk. Take it back,
		# so that the recovery returns the old state as the message says.
		{ printf 'switch\n' >"$ENV_DIR/journal/phase.tmp" && mv "$ENV_DIR/journal/phase.tmp" "$ENV_DIR/journal/phase"; } || true
		die "potvrzení operace nelze bezpečně zapsat na disk, vracím původní stav"
	}
	trap - EXIT
	journal_load || die "operace je potvrzená, ale její záznam nelze přečíst; po odstranění příčiny ji dokončí ./hub start --env $ENV_NAME"
	journal_finish
}

# journal_close ends a record. It is renamed away in one step and only then
# removed: a kill leaves it whole, or under a name that nothing ever reads.
journal_close() {
	local junk="$ENV_DIR/journal.done.$$"
	rm -rf "$junk" && mv "$ENV_DIR/journal" "$junk" ||
		die "záznam operace nelze uklidit; po odstranění příčiny spusťte ./hub start --env $ENV_NAME"
	sweep_journals
}
sweep_journals() { rm -rf "$ENV_DIR"/journal.done.* 2>/dev/null || true; }

# journal_check: a record that is incomplete or damaged is never interpreted.
journal_check() {
	local need f
	case "$J_phase" in
	prepare) return 0 ;;
	switch) need="op old_current old_previous realms" ;;
	commit) need="op new_current new_previous realms" ;;
	"") # killed between creating the record and writing its first line
		! journal_has phase && ! journal_has old && ! journal_has copied
		return
		;;
	*) return 1 ;;
	esac
	for f in $need; do journal_has "$f" || return 1; done
	[ -n "$J_op" ] || return 1
	case "$J_phase" in
	switch) [ -n "$J_old_current" ] && [ -s "$ENV_DIR/journal/old/env" ] || return 1 ;;
	commit) [ -n "$J_new_current" ] || return 1 ;;
	esac
	# Only a rollback may leave every database as it is.
	[ "$J_op" = rollback ] || [ -n "$J_realms" ]
}

journal_finish() {
	local r left="" release="$ENV_DIR/releases/$J_new_current"
	# An update: the backups that lead back from the confirmed release.
	if journal_has backup; then
		put_file_line "$J_backup" "$release/preupdate-backup" &&
			if [ -n "$J_backup_work" ]; then
				put_file_line "$J_backup_work" "$release/preupdate-backup-work"
			else
				rm -f "$release/preupdate-backup-work"
			fi || die "nelze zapsat odkaz na zálohu před aktualizací; po uvolnění disku spusťte ./hub start"
	fi
	put_pointers "$J_new_current" "$J_new_previous" || die "nelze zapsat číslo verze; po uvolnění disku spusťte ./hub start"
	load_env
	for r in $J_realms; do
		if [ -n "$J_keep_prev" ]; then
			# Under the name hub_prev it would mean "not confirmed yet" to the Hub.
			{ dc_up --wait "$(realm_postgres "$r")" && retire_prev "$r"; } ||
				{ warn "původní databázi hub_prev se nepodařilo přejmenovat" && left=1; }
		elif ! { dc_up --wait "$(realm_postgres "$r")" && pg_admin "$r" "DROP DATABASE IF EXISTS hub_prev WITH (FORCE)"; }; then
			warn "starou databázi hub_prev se nepodařilo smazat"
			left=1
		fi
	done
	# Unpacked data of apps now belong to the restored state.
	! journal_has apps || mv "$ENV_DIR/journal/apps" "$ENV_DIR/apps-restore" ||
		die "záznam o datech aplikací nelze uložit; po uvolnění disku spusťte ./hub start"
	# The restore after a compromise is done: the marker goes with its record.
	# Removed from the record too: a repeated finish must not take a newer marker.
	[ -z "$J_compromised" ] ||
		{ rm -f "$ENV_DIR/compromised-$J_compromised" && rm -f "$ENV_DIR/journal/compromised"; } ||
		die "značku obnovy po napadení nelze smazat; po odstranění příčiny spusťte ./hub start"
	[ -z "$left" ] || { keep_record; return 0; }
	journal_close
}

# keep_record: the Hub sends nothing while hub_prev exists, so the record stays
# for the next command to repeat the cleanup. A confirmed operation stays so.
keep_record() {
	warn "dokud existuje rodinná databáze hub_prev, Hub sám neposílá připomínky ani nesynchronizuje kalendáře; po odstranění příčiny spusťte ./hub start --env $ENV_NAME, úklid se zopakuje"
}

# journal_revert returns files, release pointers and databases to the state from
# before the operation. It can be repeated: a step already done is skipped.
journal_revert() {
	local r rc retry="vraťte stav po odstranění příčiny příkazem ./hub start --env $ENV_NAME; postup: docs/recovery.md"
	stop_writers
	sync_state "$ENV_DIR/journal/old" "$ENV_DIR" || die "soubory se nepodařilo vrátit; $retry"
	put_pointers "$J_old_current" "$J_old_previous" || die "číslo verze se nepodařilo vrátit; $retry"
	load_env
	for r in $J_realms; do
		dc_up --wait "$(realm_postgres "$r")" || die "databázi nelze spustit; $retry"
		rc=0
		db_exists "$r" hub_prev || rc=$?
		case "$rc" in
		0) unswap_database "$r" || die "databázi se nepodařilo vrátit; $retry" ;;
		1) ;;
		*) die "stav databáze nelze zjistit; $retry" ;;
		esac
	done
	# The data of apps were not touched; only what was unpacked beside them goes.
	! journal_has apps || apps_staged apps-discard "$ENV_DIR/journal/apps" ||
		warn "rozbalenou kopii dat aplikací se nepodařilo smazat"
	journal_close
}

journal_discard() {
	local r left=""
	# The copies an update took are not needed: nothing was changed.
	if [ -n "$J_copied" ]; then
		for r in $J_realms; do
			{ dc_up --wait "$(realm_postgres "$r")" && pg_admin "$r" "DROP DATABASE IF EXISTS hub_prev WITH (FORCE)"; } ||
				{ warn "nepotřebnou kopii databáze hub_prev se nepodařilo smazat" && left=1; }
		done
	fi
	[ -z "$left" ] || { keep_record; return 0; }
	journal_close
}

journal_recover() {
	[ -d "$ENV_DIR/journal" ] || return 0
	journal_load || die "záznam nedokončené operace v $ENV_DIR/journal nelze přečíst (chyba disku nebo práv), nic neměním ani nemažu. Po odstranění příčiny spusťte ./hub start --env $ENV_NAME"
	! pid_running "$J_pid" || die "probíhá jiná operace ./hub (PID $J_pid); počkejte na její dokončení"
	journal_check || die "záznam nedokončené operace v $ENV_DIR/journal je neúplný nebo poškozený, nic neměním. Složku nemažte; postup: docs/operations.md, oddíl Interrupted or failed restore, update and rollback"
	trap '' INT TERM HUP
	case "$J_phase" in
	commit)
		warn "dokončuji potvrzenou operaci ($J_op)"
		journal_finish
		;;
	switch)
		warn "vracím stav před nedokončenou operací ($J_op)"
		journal_revert
		;;
	prepare | "") journal_discard ;; # "": only the just created record, see journal_check
	esac
	trap 'exit 130' INT TERM HUP
}

# restart_services brings the installation back up after a recovery.
restart_services() {
	! held_back || return 0
	use_release "$(cat "$ENV_DIR/current")"
	dc_up --wait --wait-timeout 180 || warn "služby se nepodařilo spustit: ./hub start --env $ENV_NAME"
	! command -v apps_sync >/dev/null 2>&1 || apps_sync
	! command -v panel_apply >/dev/null 2>&1 || panel_apply
}

# EXIT trap of a running operation.
abort_operation() {
	trap - EXIT
	journal_recover
	drop_staging
	restart_services
}

# recover_pending: every command that changes something starts with this.
recover_pending() {
	heal_settings
	sweep_journals
	[ -d "$ENV_DIR/journal" ] || return 0
	journal_recover
	drop_staging
	restart_services
}
