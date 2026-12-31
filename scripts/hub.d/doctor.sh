# shellcheck shell=bash
# ./hub doctor: independent checks, none prints a secret.

ok() { printf 'OK        %s\n' "$(printable "$*")"; }
bad() { printf 'CHYBA     %s\n' "$(printable "$*")"; DOCTOR_ERRORS=$((DOCTOR_ERRORS + 1)); }
warning() { printf 'VAROVÁNÍ  %s\n' "$(printable "$*")"; DOCTOR_WARNINGS=$((DOCTOR_WARNINGS + 1)); }

service_health() { # service label
	local id state
	id="$(dc ps -a -q "$1" 2>/dev/null | head -n 1)"
	if [ -z "$id" ]; then
		bad "$2: služba $1 neexistuje"
		return 1
	fi
	state="$(docker inspect --format '{{.State.Status}}/{{if .State.Health}}{{.State.Health.Status}}{{end}}' "$id")"
	case "$state" in
	running/healthy | running/) ok "$2" ;;
	running/starting) warning "$2: služba $1 se teprve spouští" ;;
	*)
		bad "$2: služba $1 je ve stavu $state"
		return 1
		;;
	esac
}

check_compose() {
	if compose_supported; then
		ok "Docker Compose $(compose_version)"
	else
		bad "Docker Compose $(compose_version) je starý nebo chybí, potřebná je verze $COMPOSE_MIN nebo novější (obnova firemní části by selhala)"
	fi
}

# value_of FILE PATTERN VALUE: a stored value nothing on this computer will use.
value_of() {
	[ -z "$3" ] || matches_value "$2" "$3" ||
		bad "settings/$1: hodnota nemá platný tvar, nepoužívá se; nastavte ji znovu na stránce Nastavení"
}

# What a service can put in the place of a settings file or directory.
check_setting_files() {
	local n rows
	for n in shared tunnel ha host; do
		n="$ENV_DIR/settings/$n"
		[ ! -d "$n" ] || { [ -r "$n" ] && [ -x "$n" ]; } ||
			bad "settings/${n##*/} nejde číst (práva), záloha ho neobsahuje; opraví ho ./hub start"
	done
	# shellcheck disable=SC2086 # fixed names
	rows="$(sx usable $SETTINGS_STATE </dev/null 2>/dev/null)" || rows=""
	for n in $rows; do
		bad "settings/$n není čitelný obyčejný soubor do 1 MiB: nepoužije se a záloha ho neobsahuje; nastavte hodnotu znovu na stránce Nastavení"
	done
	[ "$(tunnel_mode)" != unknown ] ||
		bad "settings/shared/tunnel.json nemá očekávaný tvar: jestli je vzdálený přístup zapnutý, nelze zjistit (může běžet s dřívějším nastavením). Vypněte ho: ./hub tunnel disable --env $ENV_NAME"
}

check_setting_values() {
	check_setting_files
	local window='([01][0-9]|2[0-3]):[0-5][0-9]'
	value_of ha/ha.json "$HA_URL_RE" "$(setting_json "$HA_JSON" url 2>/dev/null || true)"
	value_of ha/ha.json "$HA_TOKEN_RE" "$(setting_json "$HA_JSON" token 2>/dev/null || true)"
	value_of ha/ha_token "$HA_TOKEN_RE" "$(setting_get "$HA_TOKEN" 2>/dev/null || true)"
	value_of shared/tunnel.json "$PUBLIC_URL_RE" "$(setting_json "$TUNNEL_JSON" public_url 2>/dev/null || true)"
	value_of tunnel/tunnel_token "$TUNNEL_TOKEN_RE" "$(setting_get "$TUNNEL_TOKEN_FILE" 2>/dev/null || true)"
	value_of host/status.json "$TIME_RE" "$(setting_json host/status.json helper_seen 2>/dev/null || true)"
	value_of host/request.json "$TIME_RE" "$(setting_json host/request.json at 2>/dev/null || true)"
	value_of host/request.json '[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?' "$(setting_json host/request.json version 2>/dev/null || true)"
	value_of host/update.json "$window" "$(setting_json host/update.json window_start 2>/dev/null || true)"
	value_of host/update.json "$window" "$(setting_json host/update.json window_end 2>/dev/null || true)"
}

# The helper behind the page of updates. It is optional.
check_update_agent() {
	local seen at=""
	if ! ua_enabled; then
		ok "aktualizace z prohlížeče nejsou zapnuté (volitelné: ./hub update-agent enable --env $ENV_NAME)"
		return 0
	fi
	seen="$(checked "$TIME_RE" "$(setting_json host/status.json helper_seen 2>/dev/null || true)")"
	[ -z "$seen" ] || at="$(ua_epoch "$seen")" || at=""
	# It runs every two minutes; a long download keeps it busy for longer.
	if [ -n "$at" ] && [ $(($(date +%s) - at)) -le 3600 ]; then
		ok "pomocník pro aktualizace se ozývá (naposledy $seen)"
	else
		warning "pomocník pro aktualizace je zapnutý, ale neozývá se (${seen:-ještě nikdy}); záznam je v $ENV_DIR/update-agent/agent.log, znovu ho zapnete přes ./hub update-agent enable --env $ENV_NAME"
	fi
}

check_permissions() {
	local loose
	local private f
	private=("$ENV_DIR/secrets" "$ENV_DIR/env" "$ENV_DIR/secrets"/*)
	[ ! -d "$ENV_DIR/settings" ] || private[${#private[@]}]="$ENV_DIR/settings"
	loose="$(ls -ld "${private[@]}" |
		awk '{ if (substr($1,5,6) != "------") print $NF }')"
	if [ -d "$ENV_DIR/settings" ] && [ -n "$HUB_IMAGE" ]; then
		f="$(sx check </dev/null 2>/dev/null)" || f="settings/ (kontrolu nelze spustit)"
		[ -z "$f" ] || loose="$loose${loose:+
}$(printf '%s' "$f" | LC_ALL=C sed 's#^/s#settings#')"
	fi
	if [ -z "$loose" ]; then
		ok "práva konfigurace a tajných souborů"
	else
		bad "příliš volná práva nebo odkaz místo souboru: $(printf '%s' "$loose" | LC_ALL=C tr '\n' ' ') (chmod 700 na adresář, 600 na soubory)"
	fi
	local key
	key="$(env_get HUB_RECOVERY_KEY_PATH)"
	case "$key" in
	"$ENV_DIR"/*) [ ! -f "$key" ] || warning "obnovovací klíč leží vedle záloh ($key); přesuňte kopii mimo počítač a tento soubor smažte" ;;
	esac
}

check_tls() {
	if [ -z "$(env_get HUB_TLS_CERT_FILE)" ]; then
		case "$HUB_BIND" in
		127.* | localhost | ::1) ok "TLS: nepotřebné, rozhraní jen na tomto počítači" ;;
		*) bad "rozhraní na $HUB_BIND běží bez TLS" ;;
		esac
		return
	fi
	local cert
	cert="$(tls_path HUB_TLS_CERT_FILE)"
	if [ ! -f "$cert" ] || [ ! -f "$(tls_path HUB_TLS_KEY_FILE)" ]; then
		bad "TLS certifikát nebo jeho klíč chybí"
	elif ! command -v openssl >/dev/null 2>&1; then
		warning "TLS: platnost nelze ověřit (chybí openssl)"
	else
		check_tls_end "$cert"
	fi
}

# check_tls_end CERT: the served certificate, the CA behind it, and the way out.
check_tls_end() {
	local month=$((30 * 86400)) ca="$ENV_DIR/ca/ca.crt" rerun="./hub install --prod --env $ENV_NAME"
	case "${1##*/}" in
	ca-*)
		if [ -f "$ca" ] && ! openssl x509 -in "$ca" -noout -checkend "$month" >/dev/null; then
			bad "místní CA vyprší do 30 dnů nebo už vypršela; novou vytvoříte podle docs/operations.md, oddíl Certificate renewal"
			return
		fi
		rerun="obnova: $rerun (jméno ponechte, certifikát \"ca\")"
		;;
	*) rerun="obnova: $rerun a zadejte cestu k novému certifikátu a klíči" ;;
	esac
	if openssl x509 -in "$1" -noout -checkend "$month" >/dev/null; then
		ok "TLS certifikát platí déle než 30 dní"
	else
		bad "TLS certifikát vyprší do 30 dnů nebo už vypršel; $rerun"
	fi
}

check_http() {
	if ! command -v curl >/dev/null 2>&1; then
		warning "HTTP kontroly přeskočeny (chybí curl)"
		return
	fi
	local out code
	if local_curl /healthz --fail >/dev/null 2>&1; then ok "místní rozhraní odpovídá"; else bad "místní rozhraní neodpovídá na $HUB_BASE_URL"; fi
	if local_curl /readyz --fail >/dev/null 2>&1; then ok "databáze a schéma podle aplikace"; else bad "aplikace hlásí, že není připravená (/readyz)"; fi
	out="$(local_curl /mcp -D - -o /dev/null -X POST -H 'Content-Type: application/json' -d '{}' 2>/dev/null || true)"
	code="$(printf '%s\n' "$out" | awk 'NR==1{print $2}')"
	if [ "$code" = 401 ] && printf '%s' "$out" | grep -qi 'resource_metadata='; then
		ok "MCP bez přihlášení odmítá (401 s odkazem na metadata)"
	else
		bad "MCP bez přihlášení vrací $code, čekáno 401 s resource_metadata"
	fi
	if local_curl /.well-known/oauth-protected-resource/mcp --fail 2>/dev/null | grep -q '"resource"'; then
		ok "OAuth metadata"
	else
		bad "OAuth metadata nejsou dostupná"
	fi
}

check_database() {
	local have need
	if ! dc exec -T postgres pg_isready -q -h 127.0.0.1 -U hub -d hub </dev/null 2>/dev/null; then
		bad "databáze neodpovídá"
		return 1
	fi
	ok "databáze přijímá spojení"
	have="$(sql "SELECT coalesce(max(version),0) FROM schema_migrations")"
	need="$(cat "$REL_DIR/SCHEMA")"
	if [ "$have" = "$need" ]; then
		ok "schéma databáze verze $have"
	elif [ "$have" -gt "$need" ]; then
		local rc=0
		db_compatible "$(cat "$ENV_DIR/current")" || rc=$?
		case "$rc" in
		0) ok "schéma $have je novější, ale kompatibilní" ;;
		1) bad "schéma databáze je $have, vydání potřebuje $need" ;;
		*) warning "schéma databáze $have je novější než vydání ($need) a nelze zjistit, zda je kompatibilní" ;;
		esac
	else
		bad "schéma databáze je $have, vydání potřebuje $need"
	fi
}

# A node is available under the same conditions as in the application
# (internal/tasks/nodes.go): not revoked, no problem, heard from lately. A node
# with a problem keeps calling, but is given no work. A revoked node is silent
# (that is often intended, also after a replacement), unless a required one is
# left without any successor.
# check_nodes [QUERY_FUNCTION [LABEL [name=NAME|kind=KIND...]]]
check_nodes() {
	local query="${1:-sql}" label="${2:-}" rows name kind revoked seen problem want have gone
	if [ $# -ge 2 ]; then shift 2; else set --; fi
	# One row per line: a line break in a value would forge a result of its own.
	rows="$("$query" "SELECT translate(name, E'|\n\r', '   '), translate(kind, E'|\n\r', '   '), revoked_at IS NOT NULL, coalesce(last_seen_at > now() - interval '90 seconds', false), translate(problem, E'\n\r', '  ') FROM nodes ORDER BY name" 2>/dev/null)" || {
		bad "${label}uzly nelze zjistit (databáze neodpovídá)"
		return 0
	}
	while IFS='|' read -r name kind revoked seen problem; do
		[ -n "$name" ] && [ "$revoked" != t ] || continue
		if [ -n "$problem" ]; then
			warning "${label}uzel $name nedostává úkoly: $problem"
		elif [ "$seen" = t ]; then
			ok "${label}uzel $name je dostupný"
		else
			warning "${label}uzel $name se neozval déle než 90 s"
		fi
	done <<NODES
$rows
NODES
	for want in "$@"; do
		have=0 gone=0
		while IFS='|' read -r name kind revoked seen problem; do
			case "$want" in "name=$name" | "kind=$kind") ;; *) continue ;; esac
			if [ "$revoked" = t ]; then gone=1; else have=1; fi
		done <<NODES
$rows
NODES
		[ "$have" = 0 ] || continue
		case "$want" in
		kind=*) want="uzel druhu ${want#kind=}" ;;
		*) want="uzel ${want#name=}" ;;
		esac
		if [ "$gone" = 1 ]; then
			warning "povinný ${label}$want je odvolaný, jeho úkoly čekají (docs/operations.md, Diagnostics)"
		else
			warning "povinný ${label}$want není registrovaný, jeho úkoly čekají (docs/operations.md, Diagnostics)"
		fi
	done
}

# Limits follow HUB_BACKUP_INTERVAL. One hour of grace covers the scheduler's
# five-minute poll and the backup itself. A warning means a run is late, an
# error that two periods have passed or there is nothing to restore from.
check_backup() { # prefix label
	local at="" file="" age interval failure="$ENV_DIR/backups/last-failure-$1"
	interval="$(decimal "$(env_get HUB_BACKUP_INTERVAL)")" || interval=86400
	last_backup "$1"
	if [ -n "$b_bad" ]; then
		bad "$2: záznam o poslední záloze je poškozený (backups/last-backup-$1, backups/last-success-$1)"
		return 0
	fi
	if [ -z "$b_at" ]; then
		if [ -f "$failure" ]; then
			bad "$2: žádná úspěšná záloha a poslední pokus selhal (./hub logs)"
		else
			warning "$2: zatím žádná úspěšná záloha"
		fi
		return 0
	fi
	# shellcheck disable=SC2154 # set by last_backup (common.sh)
	at="$b_at" file="$b_file"
	age=$(($(date +%s) - at))
	if [ ! -s "$ENV_DIR/backups/$file" ]; then
		bad "$2: soubor poslední zálohy $file chybí nebo je prázdný"
	elif [ "$age" -gt $((2 * interval + 3600)) ]; then
		bad "$2: poslední úspěšná záloha je $((age / 3600)) h stará, nastaveno je každých $((interval / 3600)) h"
	elif [ "$age" -gt $((interval + 3600)) ]; then
		warning "$2: poslední úspěšná záloha je $((age / 3600)) h stará, nastaveno je každých $((interval / 3600)) h"
	else
		ok "$2: poslední úspěšná před $((age / 3600)) h ($file)"
	fi
	[ ! -f "$failure" ] || warning "$2: poslední pokus o zálohu selhal (./hub logs)"
	[ -z "$b_left" ] ||
		warning "$2 je NEÚPLNÁ, chybí v ní: $b_left (co je s nimi, ukazuje tento doctor výše)"
}

check_disk() {
	local free
	free="$(df -Pk "$ENV_DIR" | awk 'NR==2{print $4}')"
	if [ "$free" -lt 524288 ]; then
		bad "na disku zbývá méně než 512 MB"
	elif [ "$free" -lt 2097152 ]; then
		warning "na disku zbývá méně než 2 GB"
	else
		ok "volné místo na disku $((free / 1048576)) GB"
	fi
}

resolves() { # host: 0 yes, 1 no, 2 no tool
	if command -v dscacheutil >/dev/null 2>&1; then
		dscacheutil -q host -a name "$1" | grep -q address
	elif command -v getent >/dev/null 2>&1; then
		getent hosts "$1" >/dev/null
	else
		return 2
	fi
}

# Four separate results, so it is visible where remote access breaks.
check_tunnel() {
	local url host rc meta code
	url="$(public_url)"
	if [ -z "$url" ]; then
		bad "tunel: veřejná adresa chybí nebo nemá tvar https://jméno.doména"
		return 0
	fi
	host="${url#https://}"
	rc=0
	resolves "$host" || rc=$?
	case $rc in
	0) ok "tunel/DNS: $host se překládá" ;;
	2) warning "tunel/DNS: nelze ověřit" ;;
	*) bad "tunel/DNS: $host se nepřekládá" ;;
	esac
	local connected=0
	if new_layout; then
		[ "$(tunnel_state)" != connected ] || connected=1
	elif dc exec -T cloudflared cloudflared tunnel --metrics 127.0.0.1:20241 ready </dev/null >/dev/null 2>&1; then
		connected=1
	fi
	if [ "$connected" = 1 ]; then
		ok "tunel/spojení: cloudflared je připojen k Cloudflare"
	else
		bad "tunel/spojení: cloudflared není připojen (token, odchozí port 7844)"
	fi
	service_health public "tunel/veřejný listener" || true
	command -v curl >/dev/null 2>&1 || return 0
	meta="$(curl -q --silent --max-time 15 --proto '=https' --fail --url "$url/.well-known/oauth-protected-resource/mcp" || true)"
	if printf '%s' "$meta" | grep -qF "\"$url/mcp\""; then
		ok "tunel/OAuth: metadata přes $url jsou správná"
	else
		bad "tunel/OAuth: přes $url nejsou dostupná správná metadata"
	fi
	code="$(curl -q --silent --max-time 15 --proto '=https' -o /dev/null -w '%{http_code}' --url "$url/admin" || true)"
	if [ "$code" = 404 ]; then
		ok "tunel: správa není zvenčí dostupná"
	else
		bad "tunel: $url/admin vrací $code, čekáno 404"
	fi
}

cmd_doctor() {
	[ $# -eq 0 ] || die "použití: ./hub doctor"
	DOCTOR_ERRORS=0
	DOCTOR_WARNINGS=0
	info "Kontrola prostředí $ENV_NAME (verze $(cat "$ENV_DIR/current"))"
	[ "$(env_get HUB_INSTALL)" != started ] ||
		bad "instalace nebyla dokončena, spusťte znovu ./hub install s volbou --demo nebo --prod"
	check_permissions
	if ! docker info >/dev/null 2>&1; then
		bad "Docker daemon neběží"
	else
		check_compose
		check_tls
		if check_database; then
			if profile_on demo; then
				check_nodes sql "" kind=simulator kind=applier
			else
				check_nodes
			fi
		fi
		files_readable "$ENV_DIR/secrets/files_key" ||
			bad "uložené soubory a přihlášení ke kalendářům nejdou otevřít klíčem secrets/files_key: klíč ze zálohy získáte postupem v docs/operations.md (Files key)"
		service_health api "rozhraní Hubu" || true
		service_health scheduler "plánovač záloh" || true
		check_http
		if new_layout; then
			# Always running; unconfigured is a healthy state.
			service_health ha-adapter "adaptér Home Assistantu" || true
			[ -n "$(ha_url)" ] || ok "Home Assistant není nastaven (volitelné; $HUB_BASE_URL/settings)"
		elif [ -n "$(env_get HUB_ADAPTER_URL)" ]; then
			service_health ha-adapter "adaptér Home Assistantu" || true
		else
			ok "Home Assistant není nastaven (volitelné)"
		fi
		if profile_on demo; then
			service_health ha-sim "simulátor HA" || true
			service_health worker "simulovaný worker" || true
			service_health applier "applier" || true
		fi
		if tunnel_on; then check_tunnel; else ok "vzdálený přístup vypnutý"; fi
		! new_layout || check_setting_values
		! new_layout || check_update_agent
		apps_doctor
		! command -v panel_doctor >/dev/null 2>&1 || panel_doctor
		if profile_on work; then
			service_health work-api "firemní rozhraní" || true
			service_health work-adapter "firemní adaptér" || true
			# A release from before the company worker does not have it.
			case "$(dc config --services 2>/dev/null || true)" in
			"" | *work-worker*)
				service_health work-worker "firemní pracovník (work-worker)" || true
				check_nodes work_sql "firemní " name=work-worker
				;;
			*) check_nodes work_sql "firemní " ;;
			esac
			service_health work-scheduler "plánovač záloh firemní části (work-scheduler)" || true
			check_backup work "záloha firemní části"
		fi
	fi
	check_backup hub "záloha"
	check_disk
	info ""
	info "Chyby: $DOCTOR_ERRORS, varování: $DOCTOR_WARNINGS"
	[ "$DOCTOR_ERRORS" -eq 0 ]
}
