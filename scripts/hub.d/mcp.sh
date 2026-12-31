# shellcheck shell=bash
# The part "mcp" of an installation: the services gateway and egress, the local
# apps (apps.sh) with their data in backups, and ./hub apps, which the helper
# calls. Everything here runs under the lock of the environment.

# What apps.sh needs, for the environment in use.
# shellcheck disable=SC2034 # read by apps.sh
apps_env() {
	APPS_ENV="$ENV_NAME" APPS_ENV_DIR="$ENV_DIR" APPS_IMAGE="${HUB_IMAGE:-}"
	APPS_USER="$(env_get HUB_UID):$(env_get HUB_GID)"
	APPS_DATA_LIMIT_MB="$(env_get HUB_APPS_DATA_LIMIT_MB)"
	APPS_FREE_RESERVE_MB="$(env_get HUB_APPS_FREE_RESERVE_MB)"
	APPS_INTERRUPT="$HUB_HOME/.$ENV_NAME.interrupt"
}

# Does the release in use know gateway and local apps?
mcp_release() { grep -q '^  egress:' "${1:-$REL_DIR}/compose/compose.yaml" 2>/dev/null; }

apps_any() { [ -n "$(docker ps -aq --filter "label=cz.familyhub.env=$ENV_NAME" 2>/dev/null)" ]; }

# Stopping is never skipped: a failure is reported.
apps_stop_all() {
	apps_env
	apps_halt || {
		warn "místní aplikace se nepodařilo zastavit (docker ps --filter label=cz.familyhub.env=$ENV_NAME)"
		return 1
	}
}

# apps_sync brings the apps to what they should be now. A release without the
# part stops them and leaves their data.
apps_sync() {
	# Half switched data of a restore: nothing is started on them.
	apps_restore_finish || return 0
	apps_env
	if ! mcp_release; then
		apps_stop_all || true
		return 0
	fi
	{ profile_on mcp || [ -d "$ENV_DIR/apps" ] || apps_any; } || return 0
	apps_reconcile || warn "místní aplikace se nepodařilo srovnat s nastavením (./hub logs, ./hub doctor)"
}

# Volumes with data of apps, as "volume app-id slug" lines.
apps_data_volumes() {
	local v id slug prefix list
	prefix="familyhub-$ENV_NAME-app-"
	list="$(docker volume ls -q --filter "label=cz.familyhub.env=$ENV_NAME")" || return 1
	for v in $list; do
		case "$v" in "$prefix"*-data) ;; *) continue ;; esac
		id="$(docker volume inspect -f '{{index .Labels "cz.familyhub.app"}}' "$v")" || return 1
		slug="${v#"$prefix"}"
		slug="${slug%-????????-data}"
		printf '%s %s %s\n' "$v" "$id" "$slug"
	done
}

# apps_backup NAME: the data of all apps beside the database backup NAME, under
# the same key. The apps stand while it is copied.
apps_backup() {
	local list v id slug out skipped running x rc=0
	local mounts
	APPS_MISSING=""
	! apps_restoring || {
		warn "data místních aplikací čekají na dokončení obnovy (./hub start --env $ENV_NAME)"
		return 1
	}
	list="$(apps_data_volumes)" || return 1
	[ -n "$list" ] || return 0
	mounts=()
	while read -r v id slug; do
		mounts[${#mounts[@]}]="-v" && mounts[${#mounts[@]}]="$v:/data/$id--$slug:ro"
	done <<<"$list"
	apps_env
	out="apps-$1"
	running="$(docker ps -q --filter "label=cz.familyhub.env=$ENV_NAME")" || return 1
	apps_halt || return 1
	# A limit of time, and a waiting ./hub stop ends it.
	local APPS_YIELD=backup APPS_STEP_SECONDS="${APPS_STEP_SECONDS:-1800}" name="familyhub-$ENV_NAME-apps-pack"
	skipped="$(apps_timed docker run --rm --name "$name" --network none --read-only --cap-drop ALL --cap-add DAC_READ_SEARCH --cap-add DAC_OVERRIDE \
		--user 0:0 -e "HUB_LANG=${HUB_LANG:-cs}" "${mounts[@]}" -v "$ENV_DIR/backups:/backups" "$HUB_IMAGE" backup apps-pack \
		--recipient "$(env_get HUB_BACKUP_RECIPIENT)" --limit-mb "$(apps_limit)" --out "/backups/$out" /data)" || {
		rc=1
		docker rm -f "$name" >/dev/null 2>&1 </dev/null || true
	}
	for x in $running; do
		docker start "$x" >/dev/null || warn "aplikaci se po záloze nepodařilo spustit, spustí ji pomocník"
	done
	[ "$rc" = 0 ] || return 1
	docker run --rm --network none --read-only --cap-drop ALL --cap-add CHOWN --user 0:0 -v "$ENV_DIR/backups:/backups" \
		--entrypoint chown "$HUB_IMAGE" "$APPS_USER" "/backups/$out" </dev/null || return 1
	apps_note_missing "$skipped" || return 1
	if [ -z "$APPS_MISSING" ]; then
		info "Data místních aplikací: $ENV_DIR/backups/$out"
	else
		warn "záloha dat místních aplikací je NEÚPLNÁ, chybí:$APPS_MISSING (docs/mcp-servers.md)"
		info "Data ostatních aplikací: $ENV_DIR/backups/$out"
	fi
}

# apps_note_missing "volume why" lines: what the newest backup lacks, for
# doctor and the status page.
apps_note_missing() {
	local name why note=""
	while read -r name why; do
		[ -n "$name" ] || continue
		APPS_MISSING="$APPS_MISSING ${name#*--}"
		note="$note${name%--*} ${name#*--} $why"$'\n'
	done <<<"$1"
	if [ -z "$note" ]; then
		rm -f "$(apps_dir)/backup-missing"
		return 0
	fi
	apps_dirs && printf '%s' "$note" >"$(apps_dir)/backup-missing"
}

# apps_backup_follow adds the app data to the newest scheduled backup: the
# scheduler runs in a container and cannot stop apps. A failed attempt waits six
# hours, each one stops the apps.
apps_backup_follow() {
	local f name newest="" failed="$ENV_DIR/apps/backup-failed"
	for f in "$ENV_DIR"/backups/hub-[0-9]*.age; do
		[ ! -f "$f" ] || newest="$f"
	done
	name="${newest##*/}"
	if [ -n "$newest" ] && [ ! -e "$ENV_DIR/backups/apps-$name" ] &&
		! { [ "$(cat "$failed" 2>/dev/null)" = "$name" ] && [ -n "$(find "$failed" -mmin -360)" ]; }; then
		if apps_backup "$name"; then
			rm -f "$failed"
		else
			warn "data místních aplikací se nepodařilo zazálohovat, další pokus za několik hodin"
			mkdir -p "$ENV_DIR/apps" && printf '%s\n' "$name" >"$failed"
		fi
	fi
	# They go together with their database backup.
	for f in "$ENV_DIR"/backups/apps-*.age; do
		[ ! -f "$f" ] || [ -e "$ENV_DIR/backups/${f##*/apps-}" ] || rm -f "$f"
	done
}

# apps_safe: before app data are overwritten, their current copy is complete
# (safety_backup notes it) or the owner says to go on without.
apps_safe() {
	[ "${APPS_SAFETY:-ok}" != ok ] || return 0
	confirm_typed "bez zálohy aplikací $ENV_NAME" "Data místních aplikací se před obnovou NEPODAŘILO celá zazálohovat. Když budete pokračovat, obnova je přepíše a o současný stav můžete nenávratně přijít."
}

# apps_archive ACTION STAGING [docker options...]: reads the archive staged for a
# restore, without network.
apps_archive() {
	local action="$1" staging="$2" name="familyhub-$ENV_NAME-$1"
	local APPS_STEP_SECONDS="${APPS_STEP_SECONDS:-1800}"
	shift 2
	# shellcheck disable=SC2086 # APPS_ONLY is a list of checked volume names
	apps_timed docker run --rm --name "$name" --network none --read-only --cap-drop ALL --cap-add DAC_READ_SEARCH --cap-add DAC_OVERRIDE \
		--cap-add CHOWN --cap-add FOWNER --user 0:0 -v "$staging/in:/in:ro" "$@" "$HUB_IMAGE" backup "$action" \
		--identity /in/key.txt --in /in/apps.age ${APPS_TARGET:+"$APPS_TARGET"} ${APPS_ONLY:-} || {
		docker rm -f "$name" >/dev/null 2>&1 </dev/null || true
		return 1
	}
}

# apps_stage FILE STAGING: the app data that belong to the database backup FILE,
# read completely before anything changes. Without such a file nothing is staged.
apps_stage() {
	local sibling
	sibling="$(dirname "$1")/apps-${1##*/}"
	if [ ! -f "$sibling" ]; then
		local volumes
		volumes="$(apps_data_volumes)" && [ -z "$volumes" ] ||
			warn "vedle zálohy není $sibling: data místních aplikací se neobnoví a zůstanou současná"
		return 0
	fi
	{ cp "$sibling" "$2/in/apps.age" && chmod 600 "$2/in/apps.age" && chown_runtime "$2/in/apps.age"; } || return 1
	apps_archive apps-verify "$2" >"$2/apps.names"
}

# apps_forget removes all that the helper made, but the data: after a restore it
# installs the apps anew from what the restored Hub asks for.
apps_forget() {
	local v list
	apps_env
	apps_down || return 1
	list="$(docker volume ls -q --filter "$(apps_label)")" || return 1
	for v in $list; do
		case "$v" in *-code) docker volume rm -f "$v" >/dev/null || return 1 ;; esac
	done
	# What the owner allowed and what the Hub pulled stays known.
	[ ! -d "$ENV_DIR/apps" ] ||
		find "$ENV_DIR/apps" -mindepth 1 -maxdepth 1 ! -name pulled ! -name allowed-local ! -name allowed-registries -exec rm -rf {} + || return 1
	setting_rm host/apps.json && setting_rm host/apps-status.json
}

# The part "mcp" has one record, settings/shared/parts.json: what the api obeys.
# The containers follow it off by themselves and on only when somebody asks.

# mcp_content prints the record; nothing when there is none, or when it is not an
# ordinary file (which the api does not take either). Fails when Docker does.
mcp_content() {
	local rc=0 out
	setting_there shared/parts.json || return 0
	out="$(sx get shared/parts.json </dev/null)" || rc=$?
	case "$rc" in 0) printf '%s' "$out" ;; 3 | 4) ;; *) return 1 ;; esac
}

# mcp_wanted: 0 on, 1 off, 2 unknown, and nothing is done on a guess. Read by
# the same code as the api reads it.
mcp_wanted() {
	local content out
	content="$(mcp_content)" || return 2
	[ -n "$content" ] || return 1
	out="$(printf '%s' "$content" | ua_hubd "$HUB_IMAGE" apps part)" || return 2
	case "$out" in on) return 0 ;; off) return 1 ;; *) return 2 ;; esac
}

# mcp_record on|off [FILE]: the choice made in the terminal, the other parts stay
# as they are. FILE instead of the record of this installation.
mcp_record() {
	local content rc=0 new
	new_layout || return 0
	if [ -n "${2:-}" ]; then
		content="$(cat "$2")" || return 1
	else
		if [ "$1" = off ]; then
			mcp_wanted || rc=$?
			[ "$rc" != 1 ] || return 0 # off already, nothing to damage
		fi
		content="$(mcp_content)" || return 1
	fi
	new="$(printf '%s' "$content" | ua_hubd "$HUB_IMAGE" apps part "$1")" || return 1
	if [ -n "${2:-}" ]; then printf '%s\n' "$new" >"$2"; else write_setting shared/parts.json "$new"; fi
}

# mcp_keep_off DIR: a restore does not switch on what is off in this
# installation. DIR holds the files as they will be. Another installation with
# nothing chosen yet takes the choice of the backup.
mcp_keep_off() {
	local f="$1/settings/shared/parts.json" rc=0
	[ -f "$f" ] || return 0
	[ "${SAME_INSTALLATION:-0}" = 1 ] || setting_there shared/parts.json || return 0
	mcp_wanted || rc=$?
	case "$rc" in 0) return 0 ;; 2) return 1 ;; esac
	mcp_record off "$f"
}

# apps_part: after a restore the profile of this computer follows the record.
# Without that the gateway never starts and the web, which already shows the part
# on, never asks the helper for it.
apps_part() {
	local rc=0
	mcp_wanted || rc=$?
	case "$rc" in
	0) set_profile mcp on ;;
	1)
		profile_on mcp || return 0
		mcp_stop
		;;
	*) return 1 ;;
	esac
}

# apps_restore STAGING FILE: before the restore is confirmed, the data of the
# apps the restored database still has are unpacked beside the current ones. An
# app removed since the backup stays removed and its data stay in the archive
# beside FILE. journal/apps lists "volume name" of what was unpacked.
apps_restore() {
	local name id slug volume wanted list=""
	local mounts
	[ -s "$1/apps.names" ] || return 0
	# The volumes hold what only the pending switch can put in place.
	! apps_restoring || return 1
	wanted="$(dc exec -T postgres psql -v ON_ERROR_STOP=1 -U hub -d hub -Atc \
		"SELECT server_id FROM mcp_apps WHERE state <> 'removed'" </dev/null)" || return 1
	apps_env
	mounts=()
	APPS_ONLY=""
	while IFS= read -r name; do
		printf '%s\n' "$name" | grep -Eqx '[0-9a-f-]{36}--[a-z][a-z0-9]{0,23}' || return 1
		id="${name%--*}" slug="${name#*--}"
		if ! printf '%s\n' "$wanted" | grep -qx -- "$id"; then
			info "Aplikace $slug byla po záloze odstraněna: její data se neobnovují a zůstávají v záloze $(dirname "$2")/apps-${2##*/}."
			continue
		fi
		volume="familyhub-$ENV_NAME-app-$slug-${id:0:8}-data"
		docker volume create --label "cz.familyhub.env=$ENV_NAME" --label "cz.familyhub.app=$id" "$volume" >/dev/null || return 1
		mounts[${#mounts[@]}]="-v" && mounts[${#mounts[@]}]="$volume:/data/$name"
		APPS_ONLY="${APPS_ONLY:+$APPS_ONLY }$name"
		list="$list$volume $name"$'\n'
	done <"$1/apps.names"
	[ -n "$APPS_ONLY" ] || return 0
	# No app runs from here until its data are switched. The record comes first:
	# whatever happens now, what is unpacked is switched or dropped.
	apps_halt && jput apps "$list" || return 1
	# No switch is pending, so what lies under the names of its steps is left
	# over, or an app put it there to stop this.
	apps_staged apps-discard "$ENV_DIR/journal/apps" &&
		APPS_TARGET=/data apps_archive apps-unpack "$1" "${mounts[@]}" && return 0
	apps_staged apps-discard "$ENV_DIR/journal/apps" || true
	rm -f "$ENV_DIR/journal/apps"
	return 1
}

# The confirmation of a restore turns journal/apps into this file, which stays
# until the unpacked data have taken their place.
apps_restoring() { [ -e "$ENV_DIR/apps-restore" ]; }

# apps_staged ACTION LIST: apps-switch or apps-discard on the volumes of LIST
# that still exist. It needs neither the archive nor the key, and can be repeated.
apps_staged() {
	local volume entry have name="familyhub-$ENV_NAME-$1"
	local mounts APPS_STEP_SECONDS="${APPS_STEP_SECONDS:-1800}"
	mounts=()
	have="$(docker volume ls -q --filter "label=cz.familyhub.env=$ENV_NAME")" || return 1
	while read -r volume entry; do
		[ -n "$volume" ] && printf '%s\n' "$have" | grep -qxF -- "$volume" || continue
		mounts[${#mounts[@]}]="-v" && mounts[${#mounts[@]}]="$volume:/data/$entry"
	done <"$2"
	[ "${#mounts[@]}" -gt 0 ] || return 0
	apps_timed docker run --rm --name "$name" --network none --read-only --cap-drop ALL --cap-add DAC_READ_SEARCH \
		--cap-add DAC_OVERRIDE --cap-add CHOWN --cap-add FOWNER --user 0:0 "${mounts[@]}" "$HUB_IMAGE" backup "$1" /data || {
		docker rm -f "$name" >/dev/null 2>&1 </dev/null || true
		return 1
	}
}

apps_restore_finish() {
	apps_restoring || return 0
	apps_env
	apps_halt && apps_staged apps-switch "$ENV_DIR/apps-restore" && rm -f "$ENV_DIR/apps-restore" && return 0
	warn "obnova dat místních aplikací není dokončená, aplikace zůstávají stát. Dokončí ji ./hub start --env $ENV_NAME; stav před obnovou je v $ENV_DIR/backups/apps-pre-restore-*"
	return 1
}

# ---- restore --compromised ----
# A compromise restore takes nothing from the current state, and nothing that
# signs in, permits or runs from the backup either (cmd_restore, data.sh). Data
# of apps are restored as usual: stopped apps without stored values do not use
# any data until the owner saves them again, which also makes new bridge and
# proxy keys.

# invalidate_mcp REALM: first what a restore with nothing to compare with takes
# back (forget_permissions and servers_off, data.sh), then only what is stricter.
# A new column belongs there; docs/recovery.md says what happens to each.
invalidate_mcp() {
	[ "$1" != work ] || return 0 # the part is the family's
	forget_permissions && servers_off &&
		dc exec -T postgres psql -v ON_ERROR_STOP=1 -q -U hub -d hub_restore -f - >/dev/null <<'SQL'
DO $$ BEGIN
  IF to_regclass('public.mcp_apps') IS NOT NULL THEN
    PERFORM pg_advisory_xact_lock(hashtextextended('mcp-withdraw', 0));
    DELETE FROM mcp_oauth_states;
    UPDATE mcp_confirmations SET state = 'canceled' WHERE state = 'waiting';
    -- The keys by which the Hub calls its apps go too. After the accounts:
    -- deleting them may queue a token once more.
    DELETE FROM mcp_accounts;
    DELETE FROM mcp_revocations WHERE NOT failed;
    UPDATE mcp_tools SET class = NULL, approved_description = '', approved_schema = '';
    UPDATE mcp_servers SET client_sealed = NULL, client_issuer = NULL;
    UPDATE mcp_apps SET sealed = ''::bytea, revision = revision + 1, remove_data = false,
      state = CASE state WHEN 'removed' THEN 'removed' ELSE 'stopped' END;
  END IF;
END $$;
SQL
}

# mcp_compromised_files DIR: the part stays off, and neither a request for apps
# nor handed over values come back.
mcp_compromised_files() {
	new_layout || return 0
	{ [ ! -f "$1/settings/shared/parts.json" ] || mcp_record off "$1/settings/shared/parts.json"; } &&
		rm -rf "$1/settings/host/apps.json" "$1/settings/host/apps-status.json" "$1/settings/host/app-secrets"
}

# mcp_compromised_keys: the next start makes a new key between the Hub and the
# gateway.
mcp_compromised_keys() {
	mcp_release || return 0
	dc run --rm -T --no-deps --entrypoint rm gateway-key -f /gateway-key/gateway_key </dev/null >/dev/null
}

# mcp_untrusted NAMES: the apps whose data the backup has no copy of (NAMES lists
# the copies). They stay as the compromised Hub left them.
mcp_untrusted() {
	local list v id slug out=""
	list="$(apps_data_volumes)" || {
		printf ' (všech, nelze je vyjmenovat)'
		return 0
	}
	while read -r v id slug; do
		[ -n "$v" ] || continue
		[ -n "$1" ] && grep -qs -- "^$id--" "$1" || out="$out $slug"
	done <<<"$list"
	printf '%s' "$out"
}

# mcp_compromised_advice UNTRUSTED
mcp_compromised_advice() {
	info "MCP servery a místní aplikace: oprávnění, schválení nástrojů a všechna přihlášení k cizím službám jsou zrušená, servery i celá část jsou vypnuté. Ještě:"
	info "  - u služeb, kam byl Hub přihlášený, zrušte jeho přístup a vydejte nové tokeny a klíče (Hub je sám neodvolal);"
	info "  - zkontrolujte místní aplikace a adresy serverů, teprve pak v Nastavení část MCP zapněte;"
	info "  - znovu zadejte tajné údaje aplikací, povolte jim internet a domácí síť jen podle potřeby, znovu připojte účty a schvalte nástroje."
	[ -z "${1:-}" ] ||
		info "  - data aplikací$1 nepocházejí ze zálohy: než takovou aplikaci znovu uložíte, rozhodněte, zda jim věříte. Pokud ne, odeberte ji i s daty a přidejte znovu."
}

mcp_start() {
	mcp_release || die "nainstalované vydání MCP servery nezná; nejdřív ho aktualizujte"
	require_running
	set_profile mcp on
	dc_up --wait --wait-timeout 180 gateway egress || die "brána MCP se nespustila (./hub logs gateway egress)"
}

mcp_stop() {
	apps_stop_all || die "místní aplikace se nepodařilo zastavit, nic se nevypnulo"
	remove_services gateway egress || die "vypnutí selhalo"
	set_profile mcp off
}

# On: containers first, then the record. Off: the record first. Whatever fails in
# between leaves the tools off, and the helper takes the containers down.
apps_on() {
	mcp_start
	mcp_record on || die "volbu částí nelze zapsat"
	apps_sync
}

apps_off() {
	mcp_record off || die "volbu částí nelze zapsat, nic se nevypnulo"
	mcp_stop
}

# apps_settle: the containers follow the record off.
apps_settle() {
	local rc=0
	mcp_release && profile_on mcp || return 0
	mcp_wanted || rc=$?
	[ "$rc" != 1 ] || mcp_stop
}

# apps_requested: what the web asked the helper for. The record is the owner's:
# it is read, again at the end, and never written.
apps_requested() {
	local rc=0
	mcp_wanted || rc=$?
	case "$rc" in
	0)
		mcp_start
		apps_sync
		apps_settle
		;;
	1) apps_settle ;;
	*) die "volbu částí nelze přečíst" ;;
	esac
}

# ./hub apps on|off|sync; settle and requested are the helper's.
# apps_allow_local lets apps run an image that no registry has. Only this command
# of the computer can: the Hub cannot reach the list.
apps_allow_local() { # image
	local id
	[ -n "${1:-}" ] || die "použití: ./hub apps allow-local OBRAZ"
	id="$(docker image inspect -f '{{.Id}}' "$1" 2>/dev/null </dev/null)" || die "obraz $1 na tomto počítači není"
	apps_env
	apps_dirs || die "nelze zapsat do $(apps_dir)"
	grep -qxF -- "$id" "$(apps_dir)/allowed-local" 2>/dev/null || printf '%s\n' "$id" >>"$(apps_dir)/allowed-local" ||
		die "povolení nelze zapsat"
	info "Povoleno. Aplikaci přidejte s odkazem $id (tu, která kvůli tomu selhala, v Nastavení uložte znovu)."
}

# apps_allow_registry lets images come from one more registry. Like
# allow-local, only the owner of the computer can.
apps_allow_registry() { # host[:port]
	local LC_ALL=C # a-z means only those
	case "${1:-}" in
	"" | -* | *[!a-z0-9.:-]*) die "použití: ./hub apps allow-registry HOST (například registry.example.com)" ;;
	esac
	apps_env
	apps_dirs || die "nelze zapsat do $(apps_dir)"
	grep -qxF -- "$1" "$(apps_dir)/allowed-registries" 2>/dev/null || printf '%s\n' "$1" >>"$(apps_dir)/allowed-registries" ||
		die "povolení nelze zapsat"
	info "Povoleno. Hub z registru $1 smí stahovat obrazy aplikací; aplikaci, která kvůli tomu selhala, v Nastavení uložte znovu."
}

cmd_apps() {
	case "${1:-}" in
	allow-local) apps_allow_local "${2:-}" ;;
	allow-registry) apps_allow_registry "${2:-}" ;;
	on) apps_on ;;
	off) apps_off ;;
	settle) apps_settle ;;
	requested) apps_requested ;;
	sync)
		apps_sync
		! mcp_release || [ -z "$(dc ps -q --status running postgres 2>/dev/null)" ] || apps_backup_follow
		;;
	*) die "použití: ./hub apps on|off|sync|allow-local OBRAZ|allow-registry HOST" ;;
	esac
}

# For status.
apps_status() {
	mcp_release || return 0
	if ! profile_on mcp; then
		info "MCP servery: vypnuté"
		return 0
	fi
	info "MCP servery: zapnuté"
	! apps_any || docker ps -a --filter "label=cz.familyhub.env=$ENV_NAME" --format 'table {{.Label "cz.familyhub.slug"}}\t{{.State}}\t{{.Status}}'
}

# For doctor.
apps_doctor() {
	local slug state
	! apps_restoring || warning "obnova dat místních aplikací není dokončená, aplikace stojí; dokončí ji ./hub start --env $ENV_NAME"
	mcp_release && profile_on mcp || return 0
	service_health gateway "brána MCP" || true
	service_health egress "výstup místních aplikací" || true
	while read -r slug state; do
		[ -n "$slug" ] || continue
		case "$state" in
		running) ok "místní aplikace $slug" ;;
		*) warning "místní aplikace $slug stojí (stav a důvod: stránka MCP servery)" ;;
		esac
	done <<<"$(docker ps -a --filter "label=cz.familyhub.env=$ENV_NAME" --format '{{.Label "cz.familyhub.slug"}} {{.State}}')"
	local missing why
	while read -r missing slug why; do
		[ -z "$slug" ] || warning "poslední záloha NEOBSAHUJE data aplikace $slug ($why)"
	done <<<"$(cat "$ENV_DIR/apps/backup-missing" 2>/dev/null)"
	ua_enabled || warning "pomocník je vypnutý: místní aplikace se neinstalují a jejich limit disku nikdo nehlídá"
}
