# shellcheck shell=bash
# shellcheck disable=SC2034 # the trial gets an environment of its own
# restore --check: a backup is restored into a throwaway project and started
# there; the installation is not touched. Used by data.sh.

cleanup_check() {
	if [ -n "${CHECK_NAME:-}" ]; then
		(
			ENV_NAME="$CHECK_NAME"
			ENV_DIR="$CHECK_HOME/$CHECK_NAME"
			[ -f "$ENV_DIR/env" ] || exit 0
			load_env
			dc_all down --volumes --remove-orphans >/dev/null 2>&1 || warn "uklidit: docker compose -p $(project) down -v"
			rm -rf "$ENV_DIR"
		)
		CHECK_NAME=""
	fi
}

# restore_check restores into a throwaway project with its own volumes,
# networks, passwords and port. The source environment is only read.
restore_check() { # file key
	local src="$ENV_DIR" version name port s
	version="$(cat "$src/current")"
	ensure_image "$version"
	name="check-$(random_hex 4)"
	CHECK_HOME="$HUB_HOME/.checks"
	CHECK_NAME="$name"
	trap cleanup_check EXIT INT TERM
	(umask 077 && mkdir -p "$CHECK_HOME/$name/secrets" "$CHECK_HOME/$name/backups" "$CHECK_HOME/$name/ca" "$CHECK_HOME/$name/tls" "$CHECK_HOME/$name/releases")
	mkdir -p "$CHECK_HOME/$name/config"
	cp -R "$src/releases/$version" "$CHECK_HOME/$name/releases/"
	cp "$src/env" "$src/current" "$CHECK_HOME/$name/"
	cp -R "$src/config/." "$CHECK_HOME/$name/config/"
	# Only the entity list: the check must reach neither Home Assistant nor Cloudflare.
	(ENV_DIR="$CHECK_HOME/$name" && ensure_settings_dir)
	local n
	for n in "$ENTITIES_JSON" shared/parts.json; do
		(ENV_DIR="$src" && setting_get "$n") >"$CHECK_HOME/$name/settings/$n" 2>/dev/null &&
			[ -s "$CHECK_HOME/$name/settings/$n" ] || rm -f "$CHECK_HOME/$name/settings/$n"
	done

	ENV_NAME="$name"
	ENV_DIR="$CHECK_HOME/$name"
	load_env
	port="$(free_port 18470)"
	env_set HUB_BIND 127.0.0.1
	env_set HUB_PORT "$port"
	env_set HUB_WORK_PORT "$(free_port $((port + 1)))"
	env_set HUB_BASE_URL "http://127.0.0.1:$port"
	env_set HUB_PROFILES ""
	# A trial must not send what the backup still had to send.
	env_set HUB_SENDERS false
	export COMPOSE_PROFILES=""
	local key
	for key in HUB_TLS_CERT_FILE HUB_TLS_KEY_FILE HUB_OIDC_ISSUER HUB_ADAPTER_URL HUB_HA_URL HUB_PUBLIC_URL; do
		env_set "$key" ""
	done
	ensure_secrets
	chown_runtime "$ENV_DIR"
	stage_restore "$ENV_DIR/tmp" "$1" "$2"

	local realm
	realm="$(ops_run -v "$ENV_DIR/tmp/in:/in:ro" -- backup verify --identity /in/key.txt --in /in/backup.age)" ||
		die "záloha neprošla ověřením (poškozená, klíč nepatří, nebo je z novější verze Hubu: pak nejdřív aktualizujte)"
	realm="$(backup_realm "$realm")"
	apps_stage "$1" "$ENV_DIR/tmp" || die "záloha dat místních aplikací neprošla ověřením"

	info "Zkušební obnova do izolovaného projektu $(project)..."
	case "$realm" in
	family) check_family ;;
	work) check_work ;;
	*) die "ze zálohy nelze poznat, zda patří rodinné, nebo firemní části" ;;
	esac
	cleanup_check
	trap - EXIT INT TERM
	info "OK: záloha se obnovila, počty a kontrolní součty souhlasí a Hub nad ní naběhl. Provozní data zůstala beze změny."
}

check_family() {
	local s key
	dc_up --wait --quiet-pull postgres || die "zkušební databáze se nespustila"
	restore_into_current "$ENV_DIR/tmp" "" || die "obnova neprošla; důvod je vypsán výše (poškozená záloha, cizí klíč, nesouhlasící data nebo nedostatek místa)"
	for s in secret_key adapter_key; do
		[ ! -s "$ENV_DIR/tmp/out/secrets/$s" ] || put_file "$ENV_DIR/tmp/out/secrets/$s" "$ENV_DIR/secrets/$s" ||
			die "klíče ze zálohy nelze zapsat"
	done
	# The key to the files is the one the backup holds, never one of this
	# computer; after a restore under 1.2.0 it lies only in config/.
	key="$ENV_DIR/tmp/out/secrets/files_key"
	[ -s "$key" ] || key="$ENV_DIR/tmp/out/config/files_key"
	[ ! -s "$key" ] || put_file "$key" "$ENV_DIR/secrets/files_key" || die "klíče ze zálohy nelze zapsat"
	dc run --rm -T migrate </dev/null >/dev/null || die "migrace obnovené databáze selhala"
	# The one in the backup alone: secrets/ may hold a key made here or copied
	# with config/, which a clean computer would not have.
	files_readable "$key" ||
		die "záloha obsahuje šifrované soubory, které její klíč k souborům neotevře (chybí v ní, nepatří k nim, nebo je poškozená)"
	dc up -d --wait --wait-timeout 120 api >/dev/null 2>"$ENV_DIR/tmp/up.log" || {
		{ cat "$ENV_DIR/tmp/up.log"; dc logs --no-color --tail 20 api; } 2>&1 | redact >&2
		die "Hub se nad obnovenými daty nespustil"
	}
	if command -v curl >/dev/null 2>&1; then
		local_curl /readyz --fail >/dev/null || die "obnovený Hub není připravený"
	fi
	check_summary
}

# check_summary: what came back, in numbers. The family modules came with one
# release; a database of 1.2.0 that was not migrated has none of their tables.
check_summary() {
	local modern files=0 todos=0 records=0
	modern="$(sql "SELECT to_regclass('public.files') IS NOT NULL")" || return 1
	if [ "$modern" = t ]; then
		files="(SELECT count(*) FROM files)"
		todos="(SELECT count(*) FROM objects WHERE kind = 'todo' AND deleted_at IS NULL)"
		records="(SELECT count(*) FROM objects WHERE kind <> 'todo' AND deleted_at IS NULL)"
	fi
	sql "SELECT 'účty: ' || (SELECT count(*) FROM principals) || ', poznámky: ' || (SELECT count(*) FROM memories)
		|| ', přílohy: ' || ((SELECT count(*) FROM attachments) + $files) || ', úkoly pro AI: ' || (SELECT count(*) FROM tasks)
		|| ', domácí úkoly: ' || $todos || ', ostatní záznamy: ' || $records"
}

# The company realm: its own database and interface, a sign-in of an account that
# may read the accounts, and one accounting query.
check_work() {
	local s name token auth="$ENV_DIR/tmp/auth" path
	set_profile work on
	ensure_secret work_db_owner_password "$(random_hex 24)"
	ensure_secret work_db_app_password "$(random_hex 24)"
	ensure_secret work_secret_key "$(random_base64 32)"
	ensure_secret work_adapter_key "$(random_hex 32)"
	chown_runtime "$ENV_DIR/secrets"
	dc_up --wait --quiet-pull work-postgres || die "zkušební databáze se nespustila"
	HUB_COMPOSE_OVERRIDE="$ROOT/compose/work-restore.yaml" dc run --rm -T --no-deps -v "$ENV_DIR/tmp/in:/in:ro" -v "$ENV_DIR/tmp/out:/out" work-migrate \
		backup restore --identity /in/key.txt --in /in/backup.age --files-out /out </dev/null >/dev/null ||
		die "obnova neprošla; důvod je vypsán výše (poškozená záloha, cizí klíč, nesouhlasící data nebo nedostatek místa)"
	for s in $WORK_SECRETS; do
		[ ! -s "$ENV_DIR/tmp/out/secrets/$s" ] || put_file "$ENV_DIR/tmp/out/secrets/$s" "$ENV_DIR/secrets/$s" ||
			die "klíče ze zálohy nelze zapsat"
	done
	dc run --rm -T work-migrate </dev/null >/dev/null || die "migrace obnovené databáze selhala"
	dc up -d --wait --wait-timeout 120 work-adapter work-api >/dev/null 2>"$ENV_DIR/tmp/up.log" || {
		{ cat "$ENV_DIR/tmp/up.log"; dc logs --no-color --tail 20 work-api; } 2>&1 | redact >&2
		die "firemní Hub se nad obnovenými daty nespustil"
	}
	name="$(dc exec -T work-postgres psql -U hub -d hub -Atc "SELECT p.name FROM principals p
		JOIN memberships m ON m.principal_id=p.id JOIN spaces s ON s.id=m.space_id
		WHERE s.slug='work' AND m.role='work_reader' AND p.status='active' ORDER BY p.name LIMIT 1" </dev/null)" ||
		die "obnovenou databázi nelze číst"
	if [ -z "$name" ]; then
		warn "databáze a služby jsou v pořádku, ale v záloze není aktivní účet s rolí work_reader: přihlášení a účetní dotaz se NEOVĚŘILY"
		return 0
	fi
	# A token that lives only in this throwaway project; never on a command line.
	token="$(hubd_run work-api admin token create --principal "$name" --name restore-check | tail -n 1 | tr -d '\r')" ||
		die "v obnovené firemní části nelze vytvořit přihlášení"
	(umask 077 && printf 'Authorization: Bearer %s\n' "$token" >"$auth")
	for path in /v1/me /v1/work-invoices/summary; do
		curl -q --silent --show-error --max-time 20 --proto '=http' --fail -o /dev/null -H "@$auth" --url "http://127.0.0.1:$HUB_WORK_PORT$path" ||
			die "obnovená firemní část neprošla kontrolou $path"
	done
	rm -f "$auth"
	info "Firemní část: přihlášení účtu $name a účetní dotaz prošly."
	dc exec -T work-postgres psql -U hub -d hub -Atc "SELECT 'účty: ' || count(*) FROM principals" </dev/null
}
