# shellcheck shell=bash
# Daily operation commands.

require_running() {
	[ -n "$(dc ps -q --status running postgres 2>/dev/null)" ] || die "Hub neběží; spusťte ./hub start --env $ENV_NAME"
}

# work_sql QUERY: like sql (common.sh), over the company database.
work_sql() { dc exec -T work-postgres psql -v ON_ERROR_STOP=1 -U hub -d hub -Atc "$1" </dev/null; }

# node_list QUERY_FUNCTION: one line per node, revoked ones included.
node_list() {
	"$1" "SELECT translate(name, E'\n\r', '  ') || '  ' || translate(kind, E'\n\r', '  ') || '  ' || CASE WHEN revoked_at IS NOT NULL THEN 'odvolaný'
		WHEN problem <> '' THEN 'nedostává úkoly: ' || translate(problem, E'\n\r', '  ')
		WHEN last_seen_at > now() - interval '90 seconds' THEN 'dostupný' ELSE 'nedostupný' END
		FROM nodes ORDER BY name"
}

work_node_status() {
	local rows
	info ""
	info "Firemní uzly:"
	rows="$(node_list work_sql 2>/dev/null)" || {
		info "  nelze zjistit (firemní databáze neodpovídá)"
		return 0
	}
	[ -z "$rows" ] || printf '%s\n' "$rows" | clean | LC_ALL=C sed 's/^/  /'
	# A release from before the company worker does not have it.
	case "$(dc config --services 2>/dev/null || true)" in
	"" | *work-worker*)
		printf '%s\n' "$rows" | grep -q '^work-worker  ' || info "  work-worker  work  není registrovaný"
		;;
	esac
}

cmd_status() {
	local mode=prod
	[ "$(env_get HUB_DEMO)" != true ] || mode=demo
	info "Prostředí: $ENV_NAME ($mode), verze $(cat "$ENV_DIR/current")"
	info "Adresa: $HUB_BASE_URL"
	local parts url
	parts="$(env_get HUB_PROFILES)"
	info "Volitelné části: ${parts:-žádné}"
	url="$(ha_url)"
	info "Home Assistant: ${url:-nepřipojen}"
	local remote
	remote="$(tunnel_mode)"
	case "$remote" in
	on)
		url="$(public_url)"
		info "Vzdálený přístup: ${url:-adresa nemá platný tvar (./hub doctor)}"
		;;
	off) info "Vzdálený přístup: vypnutý" ;;
	*) info "Vzdálený přístup: NELZE ZJISTIT, může být zapnutý (./hub doctor)" ;;
	esac
	info ""
	dc ps -a --format 'table {{.Service}}\t{{.State}}\t{{.Status}}'
	if [ -n "$(dc ps -q --status running postgres 2>/dev/null)" ]; then
		info ""
		info "Uzly:"
		node_list sql | clean | sed 's/^/  /'
	fi
	! profile_on work || work_node_status
	info ""
	! command -v panel_status >/dev/null 2>&1 || panel_status
	apps_status
	info ""
	backup_status
}

# backup_part shows what a running scheduler really uses and its last success.
backup_part() { # service prefix label
	local effective every="" kept="" at="" file=""
	effective="$(dc exec -T "$1" sh -c 'echo "$HUB_BACKUP_INTERVAL $HUB_BACKUP_KEEP"' </dev/null 2>/dev/null)" || effective=""
	# What a container answers is checked before it is computed with.
	read -r every kept <<<"$effective" || true
	if every="$(decimal "$every")" && kept="$(decimal "$kept")"; then
		info "$3: každých $((every / 3600)) h, uchovává se posledních $kept (běžící plánovač)"
	else
		info "$3: plánovač neběží"
	fi
	last_backup "$2"
	# shellcheck disable=SC2154 # set by last_backup (common.sh)
	at="$b_at" file="$b_file"
	[ -z "$b_bad" ] || info "  POZOR: záznam o poslední záloze je poškozený (backups/last-backup-$2, last-success-$2)"
	if [ -n "$at" ]; then
		info "  poslední úspěšná: $file, před $((($(date +%s) - at) / 3600)) h"
		[ -s "$ENV_DIR/backups/$file" ] || info "  POZOR: soubor této zálohy CHYBÍ nebo je prázdný"
	elif [ -z "$b_bad" ]; then
		info "  zatím žádná úspěšná záloha"
	fi
	[ ! -f "$ENV_DIR/backups/last-failure-$2" ] || info "  POZOR: poslední pokus selhal (./hub logs $1)"
}

backup_status() {
	info "Zálohy v $ENV_DIR/backups:"
	backup_part scheduler hub "Rodinná část"
	! profile_on work || backup_part work-scheduler work "Firemní část"
}

cmd_start() {
	ensure_image "$(cat "$ENV_DIR/current")"
	dc_up_all || die "služby se nespustily (./hub doctor, ./hub logs)"
	apps_sync
	! command -v panel_apply >/dev/null 2>&1 || panel_apply
	info "Hub běží: $HUB_BASE_URL"
}

cmd_stop() {
	apps_stop_all || die "zastavení selhalo"
	dc_all stop >/dev/null 2>&1 || die "zastavení selhalo"
	info "Zastaveno. Data zůstávají zachovaná; spuštění: ./hub start --env $ENV_NAME"
}

cmd_logs() {
	local tail=500 task="" services
	services=()
	while [ $# -gt 0 ]; do
		case "$1" in
		--task) task="${2:?--task potřebuje ID}" && shift ;;
		--tail) tail="${2:?--tail potřebuje číslo}" && shift ;;
		-*) die "neznámá volba: $1" ;;
		*) services[${#services[@]}]="$1" ;;
		esac
		shift
	done
	if [ -n "$task" ]; then
		printf '%s' "$task" | grep -Eq '^[A-Za-z0-9-]+$' || die "neplatné ID úkolu"
		[ "$tail" != 500 ] || tail=all
		dc_all logs --no-color --timestamps --tail "$tail" ${services[@]+"${services[@]}"} 2>&1 |
			redact | { grep -F -- "$task" || info "Žádný záznam k úkolu $task."; }
	else
		dc_all logs --no-color --timestamps --tail "$tail" ${services[@]+"${services[@]}"} 2>&1 | redact
	fi
}

cmd_admin() {
	require_running
	admin_in api "$@"
}

# admin_in SERVICE ARGS: a listing shows names that others have typed, so it goes
# through clean(). Every other command keeps the terminal, which may ask.
admin_in() {
	local service="$1"
	shift
	case " $* " in
	*" list "*) dc run --rm -T --no-deps "$service" admin "$@" </dev/null | clean ;;
	*) dc run --rm --no-deps "$service" admin "$@" ;;
	esac
}

cmd_invite() {
	require_running
	if [ $# -gt 0 ] && [ "${1#-}" = "$1" ]; then
		local name="$1"
		shift
		hubd_run api admin invite --principal "$name" "$@"
		return
	fi
	if [ $# -gt 0 ]; then
		hubd_run api admin invite "$@"
		return
	fi
	[ -t 0 ] || die "použití: ./hub invite ÚČET"
	local name display profile
	info "Založení nového uživatele"
	printf 'Přihlašovací jméno (malá písmena): ' >&2
	IFS= read -r name
	printf 'Zobrazované jméno: ' >&2
	IFS= read -r display
	printf 'Profil (adult/child/voice) [adult]: ' >&2
	IFS= read -r profile
	if [ "${profile:-adult}" = child ]; then
		local guardian
		printf 'Jména rodičů oddělená čárkou: ' >&2
		IFS= read -r guardian
		hubd_run api admin principal create --name "$name" --display "$display" --profile child --guardian "$guardian"
	else
		hubd_run api admin principal create --name "$name" --display "$display" --profile "${profile:-adult}"
	fi
	hubd_run api admin invite --principal "$name"
}

cmd_uninstall() {
	local purge=0
	[ "${1:-}" != --purge ] || { purge=1 && shift; }
	[ $# -eq 0 ] || die "použití: ./hub uninstall [--purge]"
	# Never remove what another installation holds.
	claim_project
	ua_disable
	apps_env
	if [ "$purge" = 0 ]; then
		apps_down || die "odstranění místních aplikací selhalo"
		dc_all down --remove-orphans >/dev/null 2>&1 || die "odstranění služeb selhalo"
		info "Služby a sítě odstraněny. Data (volumes) a $ENV_DIR zůstaly; obnovení: ./hub start --env $ENV_NAME"
		info "Úplné smazání: ./hub uninstall --env $ENV_NAME --purge"
		return
	fi
	confirm_typed "smazat $ENV_NAME" "NEVRATNĚ se smaže databáze, všechny volumes a adresář $ENV_DIR včetně záloh a souboru s obnovovacím klíčem, pokud tam leží."
	apps_uninstall || die "odstranění místních aplikací selhalo"
	dc_all down --volumes --remove-orphans >/dev/null 2>&1 || die "odstranění selhalo"
	# Compose removes the volumes its file names. After a rollback that is the
	# file of the older release, which does not know those of the newer one.
	local volume volumes
	volumes="$(docker volume ls -q --filter "label=com.docker.compose.project=$(project)")" ||
		die "zbývající svazky nelze zjistit; příkaz zopakujte"
	for volume in $volumes; do
		docker volume rm "$volume" >/dev/null || die "svazek $volume se nepodařilo odstranit; příkaz zopakujte"
	done
	# Before the directory: cut off here, a repeated purge still knows its ID.
	# Ours, as claim_project has shown; a failure must not be taken for success.
	docker volume rm "$(owner_volume)" >/dev/null || die "svazek $(owner_volume) se nepodařilo odstranit; příkaz zopakujte"
	# A directory a service has closed to its owner could not be removed.
	[ ! -d "$ENV_DIR/settings" ] || chmod -R u+rwx "$ENV_DIR/settings" 2>/dev/null || true
	rm -rf "$ENV_DIR"
	info "Prostředí $ENV_NAME bylo smazáno."
	if [ "$HUB_HOME_FROM" = pointer ] && [ -z "$(list_envs)" ]; then
		rm -f "$HUB_POINTER"
	fi
}

cmd_backup_schedule() {
	local hours="" keep=""
	while [ $# -gt 0 ]; do
		case "$1" in
		--hours) hours="${2:?}" && shift ;;
		--keep) keep="${2:?}" && shift ;;
		*) die "použití: ./hub backup-schedule [--hours N] [--keep N]" ;;
		esac
		shift
	done
	local v
	for v in "$hours" "$keep"; do
		[ -z "$v" ] || printf '%s' "$v" | grep -Eq '^[1-9][0-9]{0,3}$' || die "zadejte kladné celé číslo"
	done
	[ -z "$hours" ] || env_set HUB_BACKUP_INTERVAL "$((hours * 3600))"
	[ -z "$keep" ] || env_set HUB_BACKUP_KEEP "$keep"
	if [ -n "$hours$keep" ]; then
		dc_up scheduler || die "restart plánovače selhal"
		! profile_on work || dc_up work-scheduler || die "restart firemního plánovače selhal"
	fi
	backup_status
	info "Plánovače jsou služby v Compose; po restartu počítače se spustí spolu s Dockerem."
}

# cmd_language en|cs: the pages and messages of the services and ./hub itself.
cmd_language() {
	case "$#:${1:-}" in 1:en | 1:cs) ;; *) die "použití: ./hub language en|cs" ;; esac
	grep -q 'HUB_LANG:' "$REL_DIR/compose/compose.yaml" || die "nainstalované vydání volbu jazyka nezná; nejdřív ho aktualizujte"
	env_set HUB_LANG "$1" || die "nastavení jazyka nelze uložit"
	export HUB_LANG="$1" # Compose prefers it to the env file
	if ! ua_running; then
		info "Jazyk je uložený ($1), Hub ho použije po spuštění."
		return
	fi
	cmd_start
	info "Jazyk je nastavený ($1)."
}

# ---- remote access ----

local_ready() {
	command -v curl >/dev/null 2>&1 || die "chybí curl"
	local_curl /readyz --fail >/dev/null || die "místní Hub není připravený; nejdřív ./hub doctor"
}

read_tunnel_token() {
	read_hidden "Token tunelu z Cloudflare (vstup se nezobrazuje): " TUNNEL_TOKEN
	TUNNEL_TOKEN="$(printf '%s' "$TUNNEL_TOKEN" | tr -d '[:space:]')"
	printf '%s' "$TUNNEL_TOKEN" | grep -Eq '^[A-Za-z0-9+/=_-]{40,}$' ||
		die "to nevypadá jako token tunelu (vložte jen samotný token, ne celý příkaz)"
}

# tunnel_state: off, connecting, connected or failed, as cloudflared's supervisor
# reports it; nothing when it does not answer.
tunnel_state() {
	dc exec -T cloudflared wget -qO- http://127.0.0.1:9101/status </dev/null 2>/dev/null |
		LC_ALL=C sed -n 's/.*"state"[[:space:]]*:[[:space:]]*"\([a-z]*\)".*/\1/p'
}

tunnel_connected() {
	for _ in 1 2 3 4 5 6 7 8 9 10; do
		[ "$(tunnel_state)" != connected ] || return 0
		sleep 2
	done
	return 1
}

tunnel_up() {
	dc_up --wait --wait-timeout 90 --no-deps --force-recreate cloudflared && tunnel_connected || {
		warn "tunel se nepřipojil (./hub logs cloudflared). Zkontrolujte token a odchozí port 7844."
		return 1
	}
}

# public_request METHOD PATH: the raw answer of the public listener, asked from
# inside its container (it has no published port).
public_request() {
	dc exec -T public sh -c 'printf "%s %s HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Length: 0\r\nConnection: close\r\n\r\n" "$1" "$2" | nc -w 5 127.0.0.1 8081' \
		sh "$1" "$2" </dev/null | LC_ALL=C tr -d '\r'
}

answers() { # response status fragment...
	local out="$1" part
	case "$out" in "HTTP/1.1 $2"*) ;; *) return 1 ;; esac
	shift 2
	for part in "$@"; do
		case "$out" in *"$part"*) ;; *) return 1 ;; esac
	done
}

# check_public URL: what the internet would see once the tunnel runs.
check_public() {
	local url="$1" path out
	out="$(public_request GET /.well-known/oauth-protected-resource/mcp)" || return 1
	answers "$out" 200 "\"$url/mcp\"" "\"$url\"" || { warn "OAuth metadata zdroje neukazují na $url"; return 1; }
	out="$(public_request GET /.well-known/oauth-authorization-server)" || return 1
	answers "$out" 200 "\"issuer\":\"$url\"" || { warn "OAuth metadata serveru neukazují na $url"; return 1; }
	out="$(public_request POST /mcp)" || return 1
	answers "$out" 401 "resource_metadata=\"$url/.well-known/oauth-protected-resource/mcp\"" ||
		{ warn "/mcp bez přihlášení neodpovídá 401 s výzvou"; return 1; }
	for path in "GET /admin" "GET /metrics" "POST /v1/work/claim" "GET /approve/x"; do
		# shellcheck disable=SC2086 # method and path
		out="$(public_request $path)" || return 1
		answers "$out" 404 || { warn "vnitřní cesta ${path#* } není na veřejném listeneru vypnutá"; return 1; }
	done
}

# public_follows URL: the listener reads the settings every few seconds.
public_follows() {
	local out
	for _ in 1 2 3 4 5 6 7 8; do
		out="$(public_request GET /.well-known/oauth-protected-resource/mcp)" || out=""
		! answers "$out" 200 "\"$1/mcp\"" || return 0
		sleep 2
	done
	return 1
}

# tunnel_restore puts back the settings from before an enable or a new token.
tunnel_restore() {
	trap - EXIT INT TERM
	if [ -n "$TUNNEL_OLD_JSON" ]; then
		write_setting "$TUNNEL_JSON" "$TUNNEL_OLD_JSON"
	else
		setting_rm "$TUNNEL_JSON"
	fi || warn "nastavení tunelu nelze vrátit; vypněte ho: ./hub tunnel disable"
	if [ -n "$TUNNEL_OLD_TOKEN" ]; then
		write_setting "$TUNNEL_TOKEN_FILE" "$TUNNEL_OLD_TOKEN"
	else
		setting_rm "$TUNNEL_TOKEN_FILE"
	fi || warn "token tunelu nelze vrátit; vypněte tunel: ./hub tunnel disable"
	dc_up --no-deps --force-recreate public cloudflared || warn "služby tunelu se nepodařilo obnovit (./hub logs cloudflared)"
}

tunnel_guard() {
	TUNNEL_OLD_JSON="$(setting_get "$TUNNEL_JSON" 2>/dev/null || true)"
	TUNNEL_OLD_TOKEN="$(tunnel_token_value 2>/dev/null || true)"
	trap tunnel_restore EXIT
	trap 'exit 130' INT TERM
}

# The settings of an older release are changed by its own ./hub.
require_new_layout() {
	new_layout || die "nainstalované vydání ukládá nastavení tunelu postaru; aktualizujte (./hub update z nového balíčku), nebo použijte ./hub z jeho balíčku"
}

cmd_tunnel() {
	case "${1:-status}" in
	enable)
		[ "$(env_get HUB_DEMO)" != true ] || die "demo se do internetu nevystavuje; použijte produkční instalaci"
		require_new_layout
		require_running
		local_ready
		sql "SELECT 1 FROM principals p WHERE p.is_owner AND (
			EXISTS(SELECT 1 FROM local_credentials c WHERE c.principal_id=p.id) OR
			EXISTS(SELECT 1 FROM identity_links l WHERE l.principal_id=p.id))" | grep -q 1 ||
			die "vlastník ještě nemá nastavené přihlášení; nejdřív použijte pozvánku (./hub invite)"
		local url default host
		default="$(public_url)"
		# What is stored may come from the application: said, not slipped in.
		printf 'Veřejná adresa Hubu, např. https://ai.example.cz%s [%s]: ' "${default:+ (Enter = uložená v Hubu, zkontrolujte ji)}" "$default" >&2
		IFS= read -r url || true
		url="${url:-$default}"
		url="${url%/}"
		printf '%s' "$url" | grep -Eq '^https://[A-Za-z0-9][A-Za-z0-9.-]*\.[A-Za-z]{2,}$' ||
			die "adresa musí být https://jméno.doména bez cesty a portu"
		host="${url#https://}"
		info "V Cloudflare musí trasa $host směřovat na http://hub:8081 (docs/cloudflare.md)."
		confirm_typed "zapnout" "Po zapnutí bude přihlašovací stránka a MCP na $url dostupné z celého internetu."
		tunnel_guard
		# Checked while nothing can reach it from outside.
		dc stop cloudflared >/dev/null 2>&1 || die "zastavení tunelu selhalo"
		write_tunnel "$url" true || die "nastavení tunelu nelze uložit"
		dc_up --wait --wait-timeout 90 --no-deps public || die "veřejný listener se nespustil (./hub logs public); nastavení vráceno"
		{ public_follows "$url" && check_public "$url"; } || die "veřejný listener neprošel kontrolou, tunel se nezapnul; nastavení vráceno"
		read_tunnel_token
		write_setting "$TUNNEL_TOKEN_FILE" "$TUNNEL_TOKEN" || die "token nelze uložit"
		tunnel_up || die "vzdálený přístup není funkční; nastavení vráceno"
		trap - EXIT INT TERM
		info "Tunel připojen. Ověřte zvenčí: ./hub doctor --env $ENV_NAME   MCP: $url/mcp"
		;;
	rotate-token)
		require_new_layout
		tunnel_on || die "tunel není zapnutý"
		tunnel_guard
		read_tunnel_token
		write_setting "$TUNNEL_TOKEN_FILE" "$TUNNEL_TOKEN" || die "token nelze uložit"
		tunnel_up || die "nový token nefunguje, vracím původní"
		trap - EXIT INT TERM
		info "Nový token je použit. Staré spojení odpojte v Cloudflare (Refresh token > odpojit repliky), viz docs/cloudflare.md."
		;;
	disable)
		require_new_layout
		write_tunnel "$(public_url)" false || die "vypnutí selhalo"
		setting_rm "$TUNNEL_TOKEN_FILE" || die "token nelze smazat"
		# At once, not after the next look at the files.
		dc restart cloudflared public >/dev/null 2>&1 || warn "služby tunelu se nepodařilo restartovat; nastavení si přečtou samy do několika sekund (./hub status)"
		info "Vzdálený přístup vypnut a token smazán. Místní přístup běží dál."
		info "Tunel zrušte i v Cloudflare, pokud ho už nebudete používat."
		;;
	status)
		if ! tunnel_on; then
			info "Vzdálený přístup je vypnutý."
			return
		fi
		local shown
		shown="$(public_url)"
		info "Veřejná adresa: ${shown:-nemá platný tvar (./hub doctor)}"
		! new_layout || info "Spojení: $(tunnel_state)"
		dc ps -a --format 'table {{.Service}}\t{{.State}}\t{{.Status}}' public cloudflared
		;;
	*) die "použití: ./hub tunnel enable|disable|rotate-token|status" ;;
	esac
}

# ---- company realm ----

cmd_work() {
	local sub="${1:-}"
	[ $# -gt 0 ] && shift
	case "$sub" in
	enable)
		[ ! -e "$ENV_DIR/compromised-work" ] ||
			die "firemní část čeká na obnovu po napadení: ./hub restore --env $ENV_NAME --compromised ZÁLOHA --work (postup: docs/recovery.md)"
		require_running
		ensure_secret work_db_owner_password "$(random_hex 24)"
		ensure_secret work_db_app_password "$(random_hex 24)"
		ensure_secret work_secret_key "$(random_base64 32)"
		ensure_secret work_adapter_key "$(random_hex 32)"
		set_profile work on
		dc_up --wait --wait-timeout 180 || die "firemní část se nespustila (./hub logs work-api)"
		write_company true || warn "stránka Části Hubu se o změně nedozví"
		info "Firemní část běží na http://127.0.0.1:$HUB_WORK_PORT (vlastní databáze, účty a klíče)."
		info "Založte v ní účet: ./hub work admin --env $ENV_NAME principal create --name NÁZEV --profile adult --owner"
		info "  ./hub work admin --env $ENV_NAME grant --principal NÁZEV --space work --role work_reader"
		info "  ./hub work admin --env $ENV_NAME invite --principal NÁZEV"
		;;
	disable)
		remove_services work-worker work-scheduler work-api work-adapter work-migrate work-token work-postgres || die "vypnutí selhalo"
		# The worker's token goes with the service; "enable" makes a new one.
		docker volume rm --force "$(project)_work-node" >/dev/null 2>&1 || warn "svazek $(project)_work-node se nepodařilo odstranit"
		set_profile work off
		write_company false || warn "stránka Části Hubu se o změně nedozví"
		info "Firemní část vypnuta; její data zůstala zachovaná."
		;;
	admin)
		profile_on work || die "firemní část není zapnutá"
		admin_in work-api "$@"
		;;
	*) die "použití: ./hub work enable|disable|admin ..." ;;
	esac
}

# test and benchmark build their own temporary environments (testenv.sh).
cmd_test() {
	local cmd="$1" script
	shift
	if [ "$cmd" = benchmark ]; then
		script="$ROOT/scripts/benchmark.sh"
	else
		script="$ROOT/scripts/acceptance.sh"
		# No flag means the basic automatic suite.
		[ $# -gt 0 ] || set -- --basic
	fi
	[ -f "$script" ] || die "$script v tomto vydání není"
	HUB_ROOT="$ROOT" HUB_HOME="$HUB_HOME" HUB_ENV="$ENV_NAME" exec bash "$script" "$@"
}
