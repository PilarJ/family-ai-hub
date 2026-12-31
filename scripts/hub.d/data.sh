# shellcheck shell=bash
# Backup and restore. The work is done by "hubd backup" in the ops container.

# Loaded with it, so that whoever takes this file has all of a restore.
# shellcheck source=scripts/hub.d/revoke.sh
. "$(dirname "${BASH_SOURCE[0]}")/revoke.sh"
# shellcheck source=scripts/hub.d/trial.sh
. "$(dirname "${BASH_SOURCE[0]}")/trial.sh"

run_backup() { # prefix service: prints the path of the new file on the host
	local out
	heal_settings
	out="$(dc run --rm -T --no-deps --entrypoint sh "$2" /opt/familyhub/backup.sh once "$1" </dev/null)" ||
		return 1
	printf '%s/backups/%s' "$ENV_DIR" "$(printf '%s\n' "$out" | tail -n 1 | tr -d '\r' | sed 's#.*/##')"
}

cmd_backup() {
	[ $# -eq 0 ] || die "použití: ./hub backup"
	require_running
	local file
	file="$(run_backup hub ops)" || die "záloha selhala"
	info "Záloha: $file"
	local family="${file##*/}"
	if profile_on work; then
		file="$(run_backup work work-scheduler)" || die "záloha firemní části selhala"
		info "Záloha firemní části: $file"
	fi
	# Last, and no more than a warning: the household's backup never fails
	# because of an app.
	apps_backup "$family" ||
		warn "záloha dat místních aplikací selhala: databáze zálohované jsou, data aplikací ne (./hub doctor)"
	info "Zkopírujte zálohu i mimo tento počítač. Zkouška obnovy: ./hub restore --env $ENV_NAME --check $ENV_DIR/backups/..."
}

# stage_restore DIR FILE KEY copies the inputs where every Docker setup can
# mount them and makes an empty output directory.
stage_restore() {
	{ (umask 077 && mkdir -p "$1/in" "$1/out") &&
		cp "$2" "$1/in/backup.age" &&
		cp "$3" "$1/in/key.txt" &&
		chmod 600 "$1/in/backup.age" "$1/in/key.txt" &&
		chown_runtime "$1"; } || die "soubory pro obnovu nelze připravit (plný disk, práva?)"
}

# verify_backup DIR REALM checks the staged backup before anything is deleted:
# it must decrypt, be intact and belong to the realm (family or work) whose
# database it is about to replace. Both realms use the same schema, so loading
# the wrong one would succeed and silently lose the data.
verify_backup() {
	local manifest realm
	manifest="$(ops_run -v "$1/in:/in:ro" -- backup verify --identity /in/key.txt --in /in/backup.age)" ||
		die "záloha neprošla ověřením; nic se nezměnilo (je-li z novější verze Hubu, nejdřív aktualizujte)"
	printf '%s\n' "$manifest" >"$1/manifest.json" || die "manifest zálohy nelze uložit (plný disk?); nic se nezměnilo"
	realm="$(backup_realm "$manifest")"
	[ "$realm" = "$2" ] && return 0
	case "$realm" in
	work) die "tohle je záloha firemní části, použijte ./hub restore --replace SOUBOR --work; nic se nezměnilo" ;;
	family) die "tohle je záloha rodinné části, vynechte --work; nic se nezměnilo" ;;
	*) die "ze zálohy nelze poznat, zda patří rodinné, nebo firemní části; nic se nezměnilo" ;;
	esac
}

# Each realm's backup always contains its own secret key, never the other one.
backup_realm() { # manifest JSON
	case "$1" in
	*'"files/secrets/work_secret_key"'*) echo work ;;
	*'"files/secrets/secret_key"'*) echo family ;;
	*) echo unknown ;;
	esac
}

restore_into_current() { # staging dir, database url ("" = family)
	local url_args
	url_args=()
	[ -z "$2" ] || url_args=(--database-url "$2")
	ops_run -v "$1/in:/in:ro" -v "$1/out:/out" -- backup restore --identity /in/key.txt --in /in/backup.age \
		--files-out /out ${url_args[@]+"${url_args[@]}"}
}

# same_installation: the backup was made by this very installation, so its files
# are older versions of the ones here. A withdrawn entity or a replaced token
# must not come back; only what is missing is taken from the backup. A current
# database that cannot be read counts as this installation, for the same reason.
# 0 yes, 1 no, 2 the restored database cannot tell.
same_installation() { # realm
	local query="SELECT value #>> '{}' FROM settings WHERE key='installation_id'" here there
	there="$(dc exec -T "$(realm_postgres "$1")" psql -U hub -d hub_restore -Atc "$query" </dev/null)" || return 2
	here="$(dc exec -T "$(realm_postgres "$1")" psql -U hub -d hub -Atc "$query" </dev/null 2>/dev/null)" || {
		warn "současnou databázi nelze přečíst, ponechávám nastavení této instalace a ze zálohy doplním jen chybějící"
		return 0
	}
	[ -n "$here" ] && [ "$here" = "$there" ]
}

# What a restore may bring from a backup, as paths under the environment.
FAMILY_SECRETS="secret_key files_key adapter_key metrics_token node_token_simulator node_token_applier oidc_client_secret ha_token tunnel_token"
WORK_SECRETS="work_secret_key work_adapter_key"
ENV_KEYS="HUB_OIDC_ISSUER HUB_OIDC_CLIENT_ID HUB_OIDC_NAME HUB_OAUTH_REDIRECT_HOSTS"

# keeps_current REALM PATH DIR: does the installation in DIR keep its own PATH?
# Another installation takes everything the backup has. A certificate and its
# key belong together, and so does the local CA.
keeps_current() {
	[ "${COMPROMISED:-0}" != 1 ] || return 1
	# A token belongs to the address configured here, whatever the backup.
	case "$2" in
	"settings/$HA_TOKEN") [ ! -f "$3/settings/$HA_JSON" ] || return 0 ;;
	"settings/$TUNNEL_TOKEN_FILE") [ ! -f "$3/settings/$TUNNEL_JSON" ] || return 0 ;;
	esac
	[ "${SAME_INSTALLATION:-0}" = 1 ] || return 1
	case "$2" in
	tls/*) [ -s "$(tls_path HUB_TLS_CERT_FILE "$3")" ] && [ -s "$(tls_path HUB_TLS_KEY_FILE "$3")" ] ;;
	ca/*) [ -s "$3/ca/ca.crt" ] && [ -s "$3/ca/ca.key" ] ;;
	*) [ -s "$3/$2" ] ;;
	esac
}

# restorable REALM PATH: is PATH one of the files this realm restores?
restorable() {
	local s
	if [ "$1" = work ]; then
		for s in $WORK_SECRETS; do [ "$2" != "secrets/$s" ] || return 0; done
		return 1
	fi
	case "$2" in
	config/* | ca/* | tls/*) return 0 ;;
	# The addresses (ha.json, tunnel.json) are restored only when nothing here
	# can be trusted.
	"settings/$HA_JSON" | "settings/$TUNNEL_JSON") [ "${COMPROMISED:-0}" = 1 ] && return 0 || return 1 ;;
	"settings/$ENTITIES_JSON" | "settings/$HA_TOKEN" | "settings/$TUNNEL_TOKEN_FILE") return 0 ;;
	settings/shared/parts.json | settings/host/parts.json) return 0 ;;
	# Updates installed by themselves stay a choice of this computer.
	settings/host/update.json) [ "${SAME_INSTALLATION:-0}" = 1 ] && return 0 || return 1 ;;
	esac
	for s in $FAMILY_SECRETS; do [ "$2" != "secrets/$s" ] || return 0; done
	return 1
}

# usable_ca FILES SCRATCH: the local CA in FILES, if there is one, is complete and
# can issue a certificate. Tried on a copy, because issuing writes beside the CA.
usable_ca() {
	[ -e "$1/ca/ca.crt" ] || [ -e "$1/ca/ca.key" ] || return 0
	[ -s "$1/ca/ca.crt" ] && [ -s "$1/ca/ca.key" ] || return 1
	(umask 077 && mkdir -p "$2" && cp "$1/ca/ca.crt" "$1/ca/ca.key" "$2/") && chown_runtime "$2" || return 1
	ops_run -v "$2:/ca" -- tls --out /ca --hosts localhost >/dev/null
}

# put_file FROM TO: a byte copy through a temporary name.
put_file() {
	cp "$1" "$2.hub-new" && mv -f "$2.hub-new" "$2" && chown_runtime "$2"
}

staged_env() { # key, env file of the backup
	local rc=0 line
	line="$(grep -E "^$1=" "$2")" || rc=$?
	[ "$rc" -le 1 ] || return 1
	printf '%s' "$line" | sed -n "s/^$1='\(.*\)'\$/\1/p"
}

# takes_env KEY VALUE DIR: does the backup's VALUE replace the setting in DIR?
takes_env() {
	local have
	[ -n "$2" ] || return 1
	[ "${SAME_INSTALLATION:-0}" = 1 ] || return 0
	have="$(ENV_DIR="$3" && env_get "$1")" || return 2
	[ -z "$have" ]
}

# restored_tls DIR FILES: the certificate and key settings the backup unpacked in
# FILES brings to the installation in DIR, as "CERT KEY"; nothing when DIR keeps
# its own pair or serves plain HTTP.
restored_tls() {
	local cert key have
	! keeps_current family tls/pair "$1" || return 0
	have="$(ENV_DIR="$1" && env_get HUB_TLS_CERT_FILE)" || return 1
	[ -n "$have" ] && [ -f "$2/env" ] || return 0
	cert="$(staged_env HUB_TLS_CERT_FILE "$2/env")" && key="$(staged_env HUB_TLS_KEY_FILE "$2/env")" || return 1
	[ -n "$cert" ] && [ -n "$key" ] && [ -f "$2/tls/${cert##*/}" ] && [ -f "$2/tls/${key##*/}" ] || return 0
	printf '%s %s' "$cert" "$key"
}

# The backup's settings name a certificate or key that it does not carry: say so,
# because the restore goes on with whatever this installation has.
warn_missing_pair() { # unpacked files
	local key v missing=""
	for key in HUB_TLS_CERT_FILE HUB_TLS_KEY_FILE; do
		v="$(staged_env "$key" "$1/env")" || return 1
		[ -z "$v" ] || [ -f "$1/tls/${v##*/}" ] || missing="$missing tls/${v##*/}"
	done
	[ -z "$missing" ] ||
		warn "záloha neobsahuje soubory, na které její nastavení odkazuje:$missing. Certifikát a klíč se NEOBNOVILY a adresa certifikátu se nezměnila; po obnově spusťte ./hub doctor a případně znovu ./hub install."
}

# apply_restored_files REALM [STAGING] copies the staged files into $ENV_DIR.
# Every step returns its failure: callers test the result, so set -e is off here.
apply_restored_files() {
	local staging out list f rel from decided="" group key v rc pair=""
	staging="${2:-$(staging_of "$1")}"
	out="$staging/out"
	[ -d "$out" ] || return 0
	list="$staging/files"
	(cd "$out" && find . -type f) >"$list" || return 1
	# Whether a pair is kept is decided before its first file changes it.
	for group in tls ca; do
		! keeps_current "$1" "$group/x" "$ENV_DIR" || decided="$decided $group"
	done
	[ "$1" = work ] || pair="$(restored_tls "$ENV_DIR" "$out")" || return 1
	if [ "$1" != work ] && [ -f "$out/env" ] && ! keeps_current "$1" tls/pair "$ENV_DIR"; then
		warn_missing_pair "$out" || return 1
	fi
	while IFS= read -r f; do
		from="${f#./}"
		rel="$(layout_path "$from")"
		restorable "$1" "$rel" || continue
		# An empty secret is only the placeholder of an unused one.
		case "$from" in secrets/*) [ -s "$out/$from" ] || continue ;; esac
		case "$rel" in
		tls/* | ca/*) case "$decided " in *" ${rel%%/*} "*) continue ;; esac ;;
		*) ! keeps_current "$1" "$rel" "$ENV_DIR" || continue ;;
		esac
		case "$rel" in settings/*) (umask 077 && mkdir -p "$ENV_DIR/${rel%/*}") || return 1 ;; esac
		mkdir -p "$ENV_DIR/${rel%/*}" && put_file "$out/$from" "$ENV_DIR/$rel" || return 1
	done <"$list" || return 1
	[ "$1" != work ] && [ -f "$out/env" ] || return 0
	# The names of the pair that came with the files.
	if [ -n "$pair" ]; then
		env_set HUB_TLS_CERT_FILE "${pair% *}" && env_set HUB_TLS_KEY_FILE "${pair#* }" || return 1
	fi
	for key in $ENV_KEYS; do
		v="$(staged_env "$key" "$out/env")" || return 1
		rc=0
		takes_env "$key" "$v" "$ENV_DIR" || rc=$?
		case "$rc" in
		0) env_set "$key" "$v" || return 1 ;;
		1) ;;
		*) return 1 ;;
		esac
	done
}

# check_prepared NEW OLD REALM... compares the prepared files with what they have to
# be: every file the backup brings matches the checksum in its manifest, every
# other one is untouched.
check_prepared() {
	local new="$1" old="$2" realm staging list expected="" sum path from rel f rc v have pair
	shift 2
	for realm in "$@"; do
	staging="$(staging_of "$realm")"
	list="$staging/members"
	# One member per line; the last one needs its newline too, or read drops it.
	{ tr -d '\n' <"$staging/manifest.json" && echo; } | tr '{' '\n' |
		sed -n 's/.*"name": *"files\/\([^"]*\)".*"sha256": *"\([0-9a-f]*\)".*/\2 \1/p' >"$list" || return 1
	grep -q ' secrets/' "$list" || return 1
	while read -r sum from; do
		path="$(layout_path "$from")"
		restorable "$realm" "$path" || continue
		! keeps_current "$realm" "$path" "$old" || continue
		# The empty placeholder of an unused secret is never taken.
		case "$from:$sum" in secrets/*:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855) continue ;; esac
		have="$(sha_sum <"$new/$path")" || return 1
		[ "${have%% *}" = "$sum" ] || return 1
		expected="$expected|$path|"
	done <"$list" || return 1
	done
	staging="$(staging_of "$1")" # the settings file comes with the first realm
	list="$staging/members"
	(cd "$new" && find . -type f) >"$list" || return 1
	while IFS= read -r f; do
		rel="${f#./}"
		case "$expected" in *"|$rel|"*) continue ;; esac
		[ "$rel" = env ] || cmp -s "$new/$rel" "$old/$rel" || return 1
	done <"$list" || return 1
	(cd "$old" && find . -type f) >"$list" || return 1
	while IFS= read -r f; do
		# Nothing of the current settings stays after a compromise.
		case "${COMPROMISED:-0}:${f#./}" in 1:settings/*) [ "$1" = work ] || continue ;; esac
		[ -f "$new/${f#./}" ] || return 1
	done <"$list" || return 1
	[ "$1" != work ] && [ -f "$staging/out/env" ] || { cmp -s "$new/env" "$old/env"; return; }
	for f in $ENV_KEYS; do
		v="$(staged_env "$f" "$staging/out/env")" || return 1
		rc=0
		takes_env "$f" "$v" "$old" || rc=$?
		case "$rc" in
		0) ;;
		1) v="$(ENV_DIR="$old" && env_get "$f")" || return 1 ;;
		*) return 1 ;;
		esac
		have="$(ENV_DIR="$new" && env_get "$f")" || return 1
		[ "$have" = "$v" ] || return 1
	done
	pair="$(restored_tls "$old" "$staging/out")" || return 1
	for f in HUB_TLS_CERT_FILE HUB_TLS_KEY_FILE; do
		if [ -z "$pair" ]; then
			v="$(ENV_DIR="$old" && env_get "$f")" || return 1
		elif [ "$f" = HUB_TLS_CERT_FILE ]; then
			v="${pair% *}"
		else
			v="${pair#* }"
		fi
		have="$(ENV_DIR="$new" && env_get "$f")" || return 1
		[ "$have" = "$v" ] || return 1
	done
}

# ---- replacing the data of an installation ----
# Everything is prepared beside the running installation: the backup goes into a
# second database (hub_restore), the files into the journal. Only then do the two
# change places, the result is started without published ports, and only a
# verified result is committed. journal.sh returns the old state otherwise.

realm_postgres() { if [ "$1" = work ]; then echo work-postgres; else echo postgres; fi; }
realm_api() { if [ "$1" = work ]; then echo work-api; else echo api; fi; }
# The process ID makes every attempt use a new path. Docker on macOS remembers a
# deleted directory for a moment, so a reused one can look empty to a container.
staging_of() { echo "$ENV_DIR/tmp/restore-$1-$$"; }

pg_admin() { # realm SQL
	dc exec -T -e PGOPTIONS=--client-min-messages=warning "$(realm_postgres "$1")" psql -v ON_ERROR_STOP=1 -q -U hub -d postgres -c "$2" </dev/null >/dev/null
}

# db_exists: 0 yes, 1 no, 2 the server cannot tell.
db_exists() { # realm name
	local out
	out="$(dc exec -T "$(realm_postgres "$1")" psql -U hub -d postgres -Atc "SELECT 1 FROM pg_database WHERE datname='$2'" </dev/null)" || return 2
	[ "$out" = 1 ]
}

# retire_prev keeps a "hub_prev" left from an operation without a safety backup:
# it may be the only copy of that data.
retire_prev() { # realm
	local rc=0 kept
	db_exists "$1" hub_prev || rc=$?
	case "$rc" in
	1) return 0 ;;
	0) ;;
	*) return 1 ;;
	esac
	kept="hub_kept_$(date -u +%Y%m%d%H%M%S)"
	pg_admin "$1" "ALTER DATABASE hub_prev RENAME TO $kept" || return 1
	warn "starší databáze bez zálohy zůstává na serveru $(realm_postgres "$1") jako $kept"
}

drop_staging() { rm -rf "$ENV_DIR/tmp"/restore*; }

# stage_and_verify REALM FILE KEY changes nothing but the staging directory.
stage_and_verify() {
	local staging
	staging="$(staging_of "$1")"
	rm -rf "$staging"
	stage_restore "$staging" "$2" "$3"
	verify_backup "$staging" "$1"
}

# remove_services NAME...: stops and removes those of NAME the active compose file
# knows; an older release does not have every service, and Compose refuses the
# whole command over one it does not know. Containers of services unknown to it
# were started by another release and nothing else would stop them.
remove_services() {
	local known name id service containers names
	known="$(dc_all config --services)" && [ -n "$known" ] || return 1
	names=()
	for name in "$@"; do
		! grep -qx "$name" <<<"$known" || names[${#names[@]}]="$name"
	done
	# Without a name "rm" would take every service, the databases too.
	[ "${#names[@]}" -eq 0 ] || dc_all rm --stop --force "${names[@]}" >/dev/null 2>&1 || return 1
	containers="$(docker ps -a --filter "label=com.docker.compose.project=$(project)" \
		--format '{{.ID}} {{.Label "com.docker.compose.service"}}')" || return 1
	while read -r id service; do
		[ -n "$id" ] && ! grep -qx "$service" <<<"$known" || continue
		docker stop "$id" >/dev/null && docker rm "$id" >/dev/null || return 1
	done <<<"$containers"
}

# Everything but the database servers. Removed, not only stopped: nothing starts
# them again after a restart of the host, and they are created anew afterwards.
stop_writers() {
	apps_stop_all || die "zastavení služeb selhalo"
	remove_services api public cloudflared scheduler worker applier ha-adapter gateway egress panel-gate \
		work-worker work-api work-scheduler work-adapter || die "zastavení služeb selhalo"
}

# safety_backup REALM LABEL saves the current state. Without it, nothing goes on
# unless the owner says so in so many words.
safety_backup() {
	local postgres service=ops prefix="$2" file
	postgres="$(realm_postgres "$1")"
	if [ "$1" = work ]; then
		service="work-scheduler"
		prefix="work-$2"
	fi
	[ -n "$(dc ps -q --status running "$postgres" 2>/dev/null)" ] || dc_up --wait "$postgres" ||
		die "databázi nelze spustit, nic se nezměnilo. Postup: docs/recovery.md"
	if file="$(run_backup "$prefix" "$service")"; then
		info "Stav před obnovou uložen do $file"
		[ "$1" != work ] || return 0
		# shellcheck disable=SC2034 # APPS_SAFETY is read by apps_safe
		APPS_SAFETY=ok APPS_MISSING=""
		apps_backup "${file##*/}" || APPS_SAFETY=failed
		# shellcheck disable=SC2034
		[ -z "$APPS_MISSING" ] || APPS_SAFETY=incomplete
		return 0
	fi
	confirm_typed "bez zálohy $ENV_NAME" "Bezpečnostní záloha současného stavu SELHALA (poškozená nebo prázdná databáze, plný disk). Když budete pokračovat, o současný stav můžete nenávratně přijít."
	jput keep_prev 1 || die "záznam obnovy nelze bezpečně zapsat na disk; nic se nezměnilo"
}

# normalize_queue REALM: what was in progress when the backup was made is not
# resumed. Only the restored database is needed, so this happens even when the
# current one cannot be read. A failure stops the restore.
normalize_queue() {
	dc exec -T "$(realm_postgres "$1")" psql -v ON_ERROR_STOP=1 -q -U hub -d hub_restore -f - >/dev/null <<'SQL'
BEGIN;
SELECT pg_advisory_xact_lock(hashtextextended('mcp-withdraw', 0));
-- Approvals given before the backup must be given again.
UPDATE approvals SET invalidated_at = now() WHERE consumed_at IS NULL AND invalidated_at IS NULL;
UPDATE proposals p SET status = 'open' FROM tasks t
  WHERE t.id = p.task_id AND p.status = 'approved' AND t.state = 'awaiting_approval';
-- A change that was being applied may have happened since; it is not repeated.
UPDATE proposals p SET status = 'expired' FROM tasks t
  WHERE t.id = p.task_id AND p.status IN ('open', 'approved') AND t.state = 'applying';
WITH stopped AS (
  UPDATE tasks SET state = 'failed', finished_at = now(), updated_at = now(),
    lease_id = NULL, lease_node_id = NULL, lease_until = NULL, error_code = 'restored',
    error_message = 'Obnova ze zálohy přerušila zápis změny. Zkontrolujte cíl a zadejte úkol znovu.'
  WHERE state = 'applying' RETURNING id)
INSERT INTO task_events (task_id, from_state, to_state, note)
  SELECT id, 'applying', 'failed', 'obnova ze zálohy' FROM stopped;
-- An order waiting in the backup is not confirmed any more, one that was being
-- sent may have arrived.
DO $$ BEGIN
  IF to_regclass('public.mcp_confirmations') IS NOT NULL THEN
    UPDATE mcp_confirmations SET state = CASE state WHEN 'waiting' THEN 'canceled' ELSE 'unknown' END
      WHERE state IN ('waiting', 'executing');
    DELETE FROM mcp_oauth_states;
  END IF;
END $$;
-- A button of a phone notification sent before this moment does nothing any
-- more, and a notification that was being sent may have arrived.
DO $$ BEGIN
  IF to_regclass('public.deliveries') IS NOT NULL THEN
    UPDATE deliveries SET token_hash = NULL, token_expires = NULL WHERE token_hash IS NOT NULL;
    UPDATE deliveries SET state = 'failed', error = 'restored' WHERE state = 'sending';
  END IF;
END $$;
COMMIT;
SQL
}

prepare_database() { # realm
	local staging url postgres
	staging="$(staging_of "$1")"
	postgres="$(realm_postgres "$1")"
	url="postgres://hub@$postgres:5432/hub_restore?sslmode=disable"
	dc_up --wait "$postgres" || return 1
	retire_prev "$1" || return 1
	pg_admin "$1" "DROP DATABASE IF EXISTS hub_restore WITH (FORCE)" || return 1
	# A new database is a copy of template1: whatever the application role left
	# there would collide with what the backup loads. The migration that takes it
	# back runs only after the loading. In batches: the server cannot lock tens of
	# thousands of large objects in one transaction.
	dc exec -T "$postgres" psql -v ON_ERROR_STOP=1 -q -U hub -d template1 -c "DO \$\$ BEGIN
		LOOP
			PERFORM lo_unlink(oid) FROM (SELECT o.oid FROM pg_largeobject_metadata o
				JOIN pg_roles r ON r.oid = o.lomowner WHERE r.rolname = 'hub_app' LIMIT 1000) batch;
			EXIT WHEN NOT FOUND;
			COMMIT;
		END LOOP;
		IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'hub_app') THEN DROP OWNED BY hub_app; END IF;
		END \$\$" </dev/null >/dev/null || return 1
	# And it cannot be copied while anyone is in it.
	pg_admin "$1" "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname='template1'" || return 1
	pg_admin "$1" "CREATE DATABASE hub_restore" || return 1
	if [ "$1" = work ]; then
		# The ops container has no route to the work network, so run in work-migrate.
		HUB_COMPOSE_OVERRIDE="$ROOT/compose/work-restore.yaml" dc run --rm -T --no-deps -v "$staging/in:/in:ro" -v "$staging/out:/out" work-migrate \
			backup restore --identity /in/key.txt --in /in/backup.age --files-out /out --database-url "$url" \
			</dev/null >/dev/null || return 1
		dc run --rm -T --no-deps -e "HUB_OWNER_DATABASE_URL=$url" work-migrate </dev/null >/dev/null || return 1
	else
		restore_into_current "$staging" "$url" >/dev/null || return 1
		dc run --rm -T --no-deps -e "HUB_OWNER_DATABASE_URL=$url" migrate </dev/null >/dev/null || return 1
	fi
	normalize_queue "$1" || return 1
	if [ "${COMPROMISED:-0}" = 1 ]; then
		invalidate_restored "$1" && invalidate_mcp "$1"
	else
		carry_revocations "$1" && { [ "$1" = work ] || servers_off; }
	fi
}

# prepare_files REALM builds the files as they will be, in the journal.
prepare_files() {
	local new="$ENV_DIR/journal/new" staging
	staging="$(staging_of "$1")"
	if [ ! -d "$new" ]; then
		(umask 077 && mkdir "$new") && copy_state "$ENV_DIR" "$new" || return 1
		# After a compromise no current setting survives into the new state.
		if [ "${COMPROMISED:-0}" = 1 ] && [ "$1" != work ]; then
			rm -rf "$new/settings" && (umask 077 && mkdir -p "$new/settings") || return 1
		fi
	fi
	(ENV_DIR="$new" && apply_restored_files "$1" "$staging")
}

disconnect_sql="SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname IN ('hub','hub_restore','hub_prev') AND pid <> pg_backend_pid()"

# Both renames are one statement string, hence one transaction: there is always
# a database called "hub", the old one or the new one.
swap_database() { # realm
	pg_admin "$1" "$disconnect_sql" || return 1
	pg_admin "$1" "ALTER DATABASE hub RENAME TO hub_prev; ALTER DATABASE hub_restore RENAME TO hub"
}

# What it moves aside was never published, so it holds no writes of users.
unswap_database() { # realm
	pg_admin "$1" "DROP DATABASE IF EXISTS hub_restore WITH (FORCE)" || return 1
	pg_admin "$1" "$disconnect_sql" || return 1
	pg_admin "$1" "ALTER DATABASE hub RENAME TO hub_restore; ALTER DATABASE hub_prev RENAME TO hub"
}

# replace_data REALM...: the staged backups become the data. Every database and
# file is prepared before the first one is switched.
replace_data() {
	local r
	for r in "$@"; do
		prepare_database "$r" || die "obnova selhala, stávající data zůstala beze změny; po odstranění příčiny příkaz opakujte"
	done
	local rc=0
	# Nothing the current database says, its installation ID included, counts
	# after a compromise.
	if [ "${COMPROMISED:-0}" = 1 ]; then
		rc=1
	else
		same_installation "$1" || rc=$?
	fi
	case "$rc" in
	0) SAME_INSTALLATION=1 ;;
	1) SAME_INSTALLATION=0 ;;
	*) die "obnovenou databázi nelze přečíst; nic se nezměnilo" ;;
	esac
	for r in "$@"; do
		prepare_files "$r" || die "soubory z této zálohy nelze připravit; nic se nezměnilo"
	done
	check_prepared "$ENV_DIR/journal/new" "$ENV_DIR/journal/old" "$@" ||
		die "připravené soubory neodpovídají záloze; nic se nezměnilo"
	[ "$1" = work ] || usable_ca "$ENV_DIR/journal/new" "$(staging_of "$1")/ca-check" ||
		die "místní certifikační autorita po obnově by nebyla použitelná (chybí certifikát nebo klíč, případně k sobě nepatří); nic se nezměnilo. Přesuňte $ENV_DIR/ca/ca.crt a ca.key jinam (obnova pak vezme pár ze zálohy) a příkaz opakujte"
	# Into another installation: nothing installs by itself until its owner says so.
	# A company backup says nothing about the family's settings.
	[ "$SAME_INSTALLATION" = 1 ] || [ "$1" = work ] ||
		rm -f "$ENV_DIR/journal/new/settings/host/update.json" ||
		die "nastavení aktualizací nelze upravit; nic se nezměnilo"
	# After the check: from here the record of parts may differ from the backup.
	# A compromise takes nothing from here, and switches the part off.
	[ "${COMPROMISED:-0}" = 1 ] || [ "$1" = work ] || ! mcp_release || mcp_keep_off "$ENV_DIR/journal/new" ||
		die "volbu částí nelze přečíst; nic se nezměnilo"
	[ "$1" = work ] || ! command -v panel_release >/dev/null 2>&1 || ! panel_release ||
		panel_keep_off "$ENV_DIR/journal/new" ||
		die "volbu přístupu z domácí sítě nelze přečíst; nic se nezměnilo"
	[ "${COMPROMISED:-0}" != 1 ] || [ "$1" = work ] || mcp_compromised_files "$ENV_DIR/journal/new" ||
		die "část MCP servery nelze v obnoveném stavu vypnout; nic se nezměnilo"
	[ "${COMPROMISED:-0}" != 1 ] || [ "$1" = work ] || remote_off "$ENV_DIR/journal/new" ||
		die "vzdálený přístup nelze v obnoveném stavu vypnout; nic se nezměnilo"
	[ "${COMPROMISED:-0}" != 1 ] || renew_secrets "$ENV_DIR/journal/new/secrets" "$1" ||
		die "tajné klíče nelze vyměnit; nic se nezměnilo"
	# A backup from a restore under 1.2.0 holds the key only in config/: into
	# another installation it goes before the key generated here.
	[ "$SAME_INSTALLATION" = 1 ] || [ "$1" = work ] || [ -s "$(staging_of "$1")/out/secrets/files_key" ] ||
		[ ! -s "$(staging_of "$1")/out/config/files_key" ] ||
		put_file "$(staging_of "$1")/out/config/files_key" "$ENV_DIR/journal/new/secrets/files_key" ||
		die "klíč k souborům nelze zapsat; nic se nezměnilo"
	[ "$1" = work ] || adopt_files_key "$ENV_DIR/journal/new" || die "klíč k souborům nelze zapsat; nic se nezměnilo"
	# With the key as it will lie after the restore. The company part has no files.
	[ "$1" = work ] || files_readable "$ENV_DIR/journal/new/secrets/files_key" \
		"postgres://hub@postgres:5432/hub_restore?sslmode=disable" ||
		die "uložené soubory ze zálohy nejdou otevřít klíčem secrets/files_key (chybí, je jiný, nebo je záloha poškozená); nic se nezměnilo. Je-li klíč na tomto počítači poškozený nebo cizí, přesuňte $ENV_DIR/secrets/files_key jinam (obnova pak vezme klíč ze zálohy) a příkaz opakujte"
	journal_phase switch || die "záznam obnovy nelze bezpečně zapsat na disk; nic se nezměnilo"
	for r in "$@"; do
		swap_database "$r" || die "přepnutí databáze selhalo"
	done
	sync_state "$ENV_DIR/journal/new" "$ENV_DIR" || die "obnovené soubory nelze zapsat"
}

# verify_hidden SERVICE starts it without a published port and asks it from inside.
verify_hidden() {
	local port=8080 scheme=http
	if [ "$1" = work-api ]; then
		port=8082
	elif [ -n "${HUB_TLS_CERT_FILE:-}" ]; then
		scheme=https
	fi
	HUB_COMPOSE_OVERRIDE="$ROOT/compose/verify.yaml" dc_up --wait --wait-timeout 180 "$1" &&
		dc exec -T "$1" hubd healthcheck --url "$scheme://127.0.0.1:$port/readyz" </dev/null >/dev/null
}

# mandatory_services: what the family needs running in the release in use. The
# company part, the tunnel and the part mcp may fail alone and are only
# reported; one-shot services and the database come with the ones that depend
# on them.
mandatory_services() {
	local list
	list="$(dc config --services)" && [ -n "$list" ] || return 1
	printf '%s\n' "$list" | grep -Evx 'postgres|migrate|demo-init|use-hub-from-new-bundle|ops|cloudflared|gateway-key|gateway|egress|work-.*'
}

# service_state SERVICE prints "status restarts" of its container.
service_state() {
	local id
	id="$(dc ps -a -q "$1" 2>/dev/null)" && [ -n "$id" ] || return 1
	docker inspect --format '{{.State.Status}} {{.RestartCount}}' "$id" 2>/dev/null
}

# stays_up SERVICE: "up --wait" is content the moment a container without a
# health check runs; one that fails at its start shows only a little later.
stays_up() {
	sleep 5
	[ "$(service_state "$1")" = "running 0" ]
}

# ports_bindable ADDRESS:PORT:PORT NETWORK: a short-lived container of the image
# in use takes exactly what compose is about to publish, and is removed again.
# Retried, because a port just given up can stay taken for a moment.
ports_bindable() {
	local name try
	name="$(project)-portcheck"
	for try in 1 2 3; do
		docker rm -f "$name" >/dev/null 2>&1 || true
		! docker run --rm --pull never --name "$name" --label "com.docker.compose.project=$(project)" \
			--network "$2" --read-only --cap-drop ALL -p "$1" --entrypoint /bin/true "$HUB_IMAGE" >/dev/null || return 0
		[ "$try" = 3 ] || sleep 2
	done
	docker rm -f "$name" >/dev/null 2>&1 || true
	return 1
}

# verify_release proves, before the point of no return, what can be proven
# without accepting writes of users: every mandatory service of the release comes
# up, the scheduler told to take no backup yet (compose/verify.yaml), and the
# published address is free. The demo workers would act on the queue: they are
# started only after the commit.
verify_release() {
	local names
	verify_hidden api || return 1
	names="$(mandatory_services | grep -Evx 'worker|applier')" || return 1
	# shellcheck disable=SC2086 # service names
	HUB_COMPOSE_OVERRIDE="$ROOT/compose/verify.yaml" dc_up --wait --wait-timeout 180 $names &&
		HUB_COMPOSE_OVERRIDE="$ROOT/compose/verify.yaml" stays_up scheduler || {
		warn "některá povinná služba nové verze nenaběhla (./hub logs, ./hub logs scheduler)"
		return 1
	}
	ports_bindable "$HUB_BIND:$HUB_PORT:8080" "$(project)_host" || {
		warn "adresu $HUB_BIND:$HUB_PORT nelze obsadit (obsazený port nebo adresa, která tomuto počítači nepatří)"
		return 1
	}
}

# hub_ready: the Hub serves for good, not only for a verification: the interface
# is ready and published and the scheduler runs. It waits for a start to finish.
hub_ready() {
	local try scheme=http
	[ -z "${HUB_TLS_CERT_FILE:-}" ] || scheme=https
	for try in 1 2 3 4 5 6; do
		if dc exec -T api hubd healthcheck --url "$scheme://127.0.0.1:8080/readyz" </dev/null >/dev/null 2>&1; then
			case "$(dc port api 8080 2>/dev/null)" in
			*:[1-9]*) case "$(service_state scheduler)" in "running "*) return 0 ;; esac ;;
			esac
		fi
		[ "$try" = 6 ] || sleep 5
	done
	return 1
}

# publish follows a commit: nothing here may take the data back any more, and
# nothing short of a serving Hub is a success.
publish() {
	! held_back || return 0
	local names confirmed help
	confirmed="Verze $(cat "$ENV_DIR/current") i data jsou potvrzené a zůstávají"
	help="Po odstranění příčiny spusťte ./hub start --env $ENV_NAME a zkontrolujte ./hub doctor --env $ENV_NAME."
	dc_up --wait --wait-timeout 180 api ||
		die "$confirmed, ale Hub NENÍ dostupný: rozhraní se nepodařilo zveřejnit (obsazený port nebo adresa?). $help"
	# shellcheck disable=SC2086 # service names
	names="$(mandatory_services)" && dc_up --wait --wait-timeout 180 $names && stays_up scheduler ||
		die "$confirmed, ale některá povinná služba (například plánovač záloh) neběží. Důvod: ./hub logs. $help"
	dc_up --wait --wait-timeout 180 --remove-orphans ||
		warn "některá volitelná služba nenaběhla (./hub status --env $ENV_NAME, ./hub logs); data tím dotčena nejsou"
	apps_sync
	! command -v panel_apply >/dev/null 2>&1 || panel_apply
	! profile_on work || stays_up work-scheduler ||
		warn "plánovač záloh firemní části neběží (./hub logs work-scheduler); rodinná část tím dotčena není"
}

cmd_restore() {
	local mode="" file="" key="" work=0
	COMPROMISED=0
	while [ $# -gt 0 ]; do
		case "$1" in
		--check) mode=check && file="${2:?--check potřebuje soubor}" && shift ;;
		--replace) mode=replace ;;
		--compromised) mode=replace && COMPROMISED=1 ;;
		--key) key="${2:?--key potřebuje soubor}" && shift ;;
		--work) work=1 ;;
		-*) die "neznámá volba: $1" ;;
		*) file="$1" ;;
		esac
		shift
	done
	[ -n "$mode" ] && [ -n "$file" ] || die "použití: ./hub restore --check SOUBOR | --replace SOUBOR | --compromised SOUBOR [--key KLÍČ] [--work]"
	[ -f "$file" ] || die "soubor zálohy nenalezen: $file"
	[ -n "$key" ] || key="$(env_get HUB_RECOVERY_KEY_PATH)"
	[ -f "$key" ] || die "obnovovací klíč nenalezen; zadejte --key SOUBOR"

	if [ "$mode" = check ]; then
		restore_check "$file" "$key"
		return
	fi
	local realm=family reopen=0
	if [ "$work" = 1 ]; then
		realm=work
		if ! profile_on work; then
			# Switched off while it waits for this restore: the restore brings it back.
			[ "$COMPROMISED" = 1 ] && [ -e "$ENV_DIR/compromised-work" ] || die "firemní část není zapnutá"
			reopen=1
		fi
	fi
	ensure_image "$(cat "$ENV_DIR/current")"
	if [ "$realm" != work ] && ! apps_restore_finish; then
		# After a compromise nothing may stand in the way of the restore.
		[ "$COMPROMISED" = 1 ] || die "nejdřív je potřeba dokončit předchozí obnovu dat aplikací; nic se nezměnilo"
		warn "předchozí obnova dat aplikací zůstává nedokončená, pokračuji v obnově po napadení"
	fi
	trap drop_staging EXIT
	stage_and_verify "$realm" "$file" "$key"
	[ "$realm" = work ] || apps_stage "$file" "$(staging_of "$realm")" ||
		die "záloha dat místních aplikací neprošla ověřením; nic se nezměnilo"
	local warning="Data prostředí $ENV_NAME budou NAHRAZENA obsahem zálohy. Vše novější se ztratí."
	[ "$COMPROMISED" != 1 ] || warning="$warning Ze současné databáze a nastavení se NEPŘEVEZME NIC (ani odvolání po záloze), všechna přihlášení a tokeny se zruší a vzdálený přístup se vypne."
	local untrusted=""
	if [ "$COMPROMISED" = 1 ] && [ "$realm" = family ]; then
		warning="$warning U serverů MCP se zruší oprávnění, schválení nástrojů i přihlášené účty, servery i celá část zůstanou vypnuté."
		local copies
		copies="$(staging_of "$realm")/apps.names"
		! apps_restoring || copies="" # none of them is used
		untrusted="$(mcp_untrusted "$copies")"
		[ -z "$untrusted" ] || warning="$warning POZOR: data aplikací$untrusted se ze zálohy neobnoví, zůstanou tak, jak je nechal napadený Hub."
	fi
	refuse_unfinished
	confirm_typed "$ENV_NAME" "$warning"
	# Before anything changes: from here on only a finished restore starts the Hub.
	[ "$COMPROMISED" != 1 ] || put_file_line "$$" "$ENV_DIR/compromised-$realm" ||
		die "záznam obnovy nelze bezpečně zapsat na disk; nic se nezměnilo"
	[ "$reopen" = 0 ] || set_profile work on
	journal_begin restore
	[ "$COMPROMISED" != 1 ] || jput compromised "$realm" ||
		die "záznam obnovy nelze bezpečně zapsat na disk; nic se nezměnilo"
	jput realms "$realm" || die "záznam obnovy nelze bezpečně zapsat na disk; nic se nezměnilo"
	safety_backup "$realm" pre-restore
	[ "$realm" = work ] || [ ! -s "$(staging_of "$realm")/apps.names" ] || apps_restoring || apps_safe
	replace_data "$realm"
	load_env
	if [ "$COMPROMISED" = 1 ]; then
		# The new database password reaches the server only through a migration,
		# and registering the nodes already signs in with it.
		local migrate=migrate
		[ "$realm" != work ] || migrate="work-migrate"
		dc run --rm -T "$migrate" </dev/null >/dev/null || die "nové heslo databáze nelze nastavit, vracím původní stav"
		renew_nodes "$realm" || die "nové tokeny uzlů nelze vytvořit, vracím původní stav"
		# The key between the Hub and its gateway, and what the helper still
		# remembers of the apps: neither may outlive a confirmed restore.
		if [ "$realm" = family ]; then
			mcp_compromised_keys || die "klíč brány MCP nelze vyměnit, vracím původní stav"
			apps_forget || die "místní aplikace nelze odstranit, vracím původní stav"
		fi
		# Wishes and reports the old application left for the helper.
		if [ "$realm" = family ] && new_layout; then
			setting_rm host/app-secrets || die "tajné hodnoty aplikací nelze smazat, vracím původní stav"
			setting_rm host/request.json && setting_rm host/status.json ||
				die "staré požadavky pro pomocníka nelze smazat, vracím původní stav"
		fi
	fi
	verify_hidden "$(realm_api "$realm")" || die "Hub se nad obnovenými daty nespustil, vracím původní stav"
	if [ "$realm" != work ] && mcp_release; then
		if apps_restoring; then
			# Only after a compromise; otherwise the restore has stopped above.
			warn "data místních aplikací se ze zálohy NEOBNOVÍ: nejdřív se musí dokončit dřívější obnova (./hub start --env $ENV_NAME), potom obnovu opakujte"
		elif ! apps_restore "$(staging_of "$realm")" "$file"; then
			warn "data místních aplikací se NEOBNOVÍ a zůstanou současná; záloha před obnovou je v $ENV_DIR/backups/apps-pre-restore-*"
			[ "$COMPROMISED" != 1 ] || untrusted="$(mcp_untrusted "")"
		fi
	fi
	local current previous
	current="$(cat "$ENV_DIR/current")" && previous="$(previous_version)" ||
		die "číslo verze nelze přečíst, vracím původní stav"
	journal_commit "$current" "$previous"
	if [ "$realm" != work ] && mcp_release; then
		apps_forget || warn "místní aplikace se nepodařilo připravit na novou instalaci (./hub doctor)"
		apps_restore_finish || true # says itself what is left to do
		apps_part ||
			warn "část MCP servery se nepodařilo srovnat se zálohou (./hub apps on|off --env $ENV_NAME)"
	fi
	drop_staging
	[ "$reopen" = 0 ] || write_company true || warn "stránka Části Hubu se o změně nedozví"
	# The advice after a compromise is owed also when the Hub does not come up.
	(publish) || {
		[ "$COMPROMISED" != 1 ] || compromised_advice "$realm"
		exit 1
	}
	[ "$realm" = work ] || ! mcp_release ||
		info "Připojené servery MCP a místní aplikace jsou po obnově vypnuté, dokud je v Nastavení znovu nezapnete."
	if compromise_pending; then
		local done_part="Rodinná"
		[ "$realm" != work ] || done_part="Firemní"
		info "$done_part část je obnovená. Služby zůstávají zastavené, dokud nebude obnovená i druhá část (viz výše)."
	else
		info "Obnova dokončena. Ověřte: ./hub doctor --env $ENV_NAME"
	fi
	[ "$COMPROMISED" != 1 ] || compromised_advice "$realm"
	[ "$COMPROMISED" != 1 ] || [ "$realm" = work ] || ! mcp_release || mcp_compromised_advice "$untrusted"
}
