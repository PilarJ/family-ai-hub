# shellcheck shell=bash
# ./hub install. Every step keeps what already exists, so a repeated run never
# changes keys, passwords, IDs or data.

POSTGRES_IMAGE="postgres:18.7-alpine3.25@sha256:8b91ad9fee480dd9c050dd82285299bd6922db2a7cf19afb00fdb936ec561ce5"

source_version() { if [ -f "$ROOT/VERSION" ]; then cat "$ROOT/VERSION"; else echo 0.0.0-dev; fi; }

schema_version() { # release root
	if [ -f "$1/SCHEMA" ]; then cat "$1/SCHEMA"; else ls "$1"/internal/db/migrations/*.sql | wc -l | tr -d ' '; fi
}

# copy_release ROOT VERSION places compose files and config of a release into
# the environment, so later commands do not depend on where the bundle lies.
copy_release() {
	local from="$1" to="$ENV_DIR/releases/$2"
	mkdir -p "$to"
	cp -R "$from/compose" "$from/config" "$to/"
	# An archive kept under this number may hold the image of another build.
	cmp -s "$from/BUILD_ID" "$to/BUILD_ID" || rm -f "$to/image.tar.gz" "$to/image.sha256" "$to/BUILD_ID"
	[ ! -f "$from/BUILD_ID" ] || cp "$from/BUILD_ID" "$to/"
	schema_version "$from" >"$to/SCHEMA"
	printf '%s\n' "$2" >"$to/VERSION"
	chmod -R u+rwX,go+rX "$to"
	chown_runtime "$to"
}

# image_matches IMAGE BUILD_ID: present and, unless BUILD_ID is empty, made by that
# build. The image ID cannot be used: it differs between Docker's image stores.
image_matches() {
	local have
	have="$(docker image inspect --format '{{index .Config.Labels "cz.familyhub.build"}}' "$1" 2>/dev/null)" || return 1
	[ -z "$2" ] || [ "$have" = "$2" ]
}

# ensure_image VERSION [build]: present, from the archive kept for a rollback,
# built from the sources (only their own version) or from the bundled archive.
# "build" rebuilds an existing image of the sources' version. The image of a
# bundle is tagged and labelled with its build (image_ref).
ensure_image() {
	local image kept="$ENV_DIR/releases/$1" arch tarball source=0 rebuild=0 want=""
	image="$(image_ref "$kept" "$1")"
	# Sources never fill the tag that names a bundle's build.
	[ ! -f "$ROOT/go.mod" ] || [ "$1" != "$(source_version)" ] || [ -f "$kept/BUILD_ID" ] || source=1
	{ [ "$source" = 1 ] && [ "${2:-}" = build ] && [ "${HUB_SKIP_BUILD:-}" != 1 ]; } && rebuild=1
	[ "$source" = 1 ] || want="$(cat "$kept/BUILD_ID" 2>/dev/null || true)"
	[ "$rebuild" = 1 ] || ! image_matches "$image" "$want" || return 0
	arch="$(docker_arch)"
	tarball="$ROOT/images/familyhub-$arch.tar.gz"
	if [ "$rebuild" = 0 ] && [ -f "$kept/image.tar.gz" ]; then
		(cd "$kept" && sha_sum -c image.sha256 >/dev/null 2>&1) || die "uložený archiv image $1 je poškozený ($kept/image.tar.gz)"
		info "Načítám uložený image verze $1..."
		docker load -i "$kept/image.tar.gz" >/dev/null || die "načtení image selhalo"
	elif [ "$source" = 1 ]; then
		info "Sestavuji image $image ze zdrojů (poprvé to trvá několik minut)..."
		DOCKER_BUILDKIT=1 docker build --quiet --target hub --build-arg "VERSION=$1" -t "$image" "$ROOT" >/dev/null ||
			die "sestavení image selhalo"
		return 0
	elif [ -f "$tarball" ] && [ "$(source_version)" = "$1" ] &&
		[ "$(cat "$ROOT/BUILD_ID" 2>/dev/null)" = "$want" ]; then
		info "Načítám image z balíčku..."
		docker load -i "$tarball" >/dev/null || die "načtení image selhalo"
	else
		die "image $image${want:+ (sestavení $want)} v Dockeru není a není odkud ho vzít; spusťte příkaz z balíčku verze $1, ze kterého se instalovalo"
	fi
	image_matches "$image" "$want" || die "archiv neobsahuje image $image${want:+ sestavení $want}"
}

pull_image() {
	docker image inspect "$1" >/dev/null 2>&1 && return 0
	info "Stahuji ${1%@*}..."
	docker pull --quiet "$1" >/dev/null || die "stažení image selhalo (první instalace potřebuje připojení k internetu)"
}

# docker_sees DIR: with Colima only some host directories are shared with the VM;
# an unshared one appears empty inside containers instead of failing.
docker_sees() {
	local probe="$1/.probe" token seen
	mkdir -p "$probe"
	token="$(random_hex 8)"
	printf '%s\n' "$token" >"$probe/token"
	seen="$(docker run --rm --network none -v "$probe:/probe:ro" --entrypoint cat "$POSTGRES_IMAGE" /probe/token 2>/dev/null || true)"
	rm -f "$probe/token"
	rmdir "$probe"
	[ "$seen" = "$token" ]
}

# refuse_orphan_volumes: volumes of this project without its directory mean an
# installation kept elsewhere; a new one would take them over with other secrets.
refuse_orphan_volumes() { # home
	[ -f "$1/$ENV_NAME/env" ] ||
		[ -z "$(docker volume ls -q --filter "label=com.docker.compose.project=familyhub-$ENV_NAME")" ] ||
		die "v Dockeru už jsou data prostředí $ENV_NAME, ale v $1 instalace není. Spusťte příkaz s HUB_HOME původní instalace, nebo zvolte jiné --env."
}

# refuse_other_release VERSION: what a repeated install must not do to an
# existing installation. Called before the recovery of an interrupted operation,
# so that a refusal changes nothing, and again after it: only then "current" is
# the release that really runs.
refuse_other_release() {
	local current=""
	if [ -e "$ENV_DIR/current" ]; then
		current="$(cat "$ENV_DIR/current")" || die "nelze přečíst $ENV_DIR/current; nic se nezměnilo"
	fi
	# Another build over a finished installation would migrate its data with no
	# backup and no way back.
	if [ ! -f "$ROOT/go.mod" ] && [ "$(env_get HUB_INSTALL)" != started ] && [ "$current" = "$1" ] &&
		[ "$(cat "$ROOT/BUILD_ID" 2>/dev/null)" != "$(cat "$ENV_DIR/releases/$1/BUILD_ID" 2>/dev/null)" ]; then
		die "prostředí $ENV_NAME má nainstalované jiné sestavení verze $1. Zopakujte ./hub install z původního balíčku, nebo aktualizujte balíčkem s vyšším číslem verze přes ./hub update"
	fi
	# An unfinished operation may still change the version.
	[ -z "$current" ] || [ "$current" = "$1" ] || [ -d "$ENV_DIR/journal" ] ||
		die "nainstalovaná je verze $current; na verzi $1 přejděte přes ./hub update"
}

# ensure_visible_home keeps HUB_HOME when Docker can read it. On a fresh machine
# with the default location it falls back to a directory inside the bundle and
# remembers it in the pointer file. It never moves away from existing data.
ensure_visible_home() {
	! docker_sees "$HUB_HOME" || return 0
	local advice="U Colimy přidejte adresář do \"mounts\" (colima start --edit), nebo nastavte HUB_HOME do už sdíleného adresáře."
	{ [ "$HUB_HOME_FROM" = default ] && [ -z "$(list_envs)" ]; } || die "Docker nevidí soubory v $HUB_HOME. $advice"
	local local_home="$ROOT/.hub-data" created=0
	[ -d "$local_home" ] || created=1
	(umask 077 && mkdir -p "$local_home") 2>/dev/null || die "Docker nevidí soubory v $HUB_HOME. $advice"
	if ! docker_sees "$local_home"; then
		[ "$created" = 0 ] || rmdir "$local_home"
		die "Docker nevidí soubory v $HUB_HOME ani v $local_home. $advice"
	fi
	refuse_orphan_volumes "$local_home"
	printf '%s\n' "$local_home" >"$HUB_POINTER.tmp"
	mv "$HUB_POINTER.tmp" "$HUB_POINTER"
	info "Docker nevidí $HUB_HOME. Data ukládám do $local_home a cestu jsem zapsal do $HUB_POINTER."
	info "Složku balíčku proto nemažte: jsou v ní data, tajné údaje i zálohy."
	HUB_HOME="$local_home"
	HUB_HOME_FROM=pointer
}

# compose/work-restore.yaml uses "!override", which older Compose cannot read.
COMPOSE_MIN=2.24.4

compose_version() { docker compose version --short 2>/dev/null || true; }

compose_supported() {
	local have major minor patch
	have="$(compose_version)"
	have="${have#v}"
	have="${have%%[-+]*}"
	printf '%s' "$have" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$' || return 1
	IFS=. read -r major minor patch <<VERSION
$have
VERSION
	# COMPOSE_MIN as one number; three digits for each part.
	[ $((10#$major * 1000000 + 10#$minor * 1000 + 10#$patch)) -ge 2024004 ]
}

preflight() {
	local arch free_kb mem
	command -v docker >/dev/null 2>&1 || die "chybí docker (na macOS např. Colima a docker CLI)"
	docker info >/dev/null 2>&1 || die "Docker daemon neběží nebo k němu nemáte přístup (colima start)"
	compose_supported || die "Docker Compose (příkaz \"docker compose\") chybí nebo je starý (nalezeno: $(compose_version)). Potřebná je verze $COMPOSE_MIN nebo novější."
	arch="$(docker_arch)"
	[ "$arch" != unsupported ] || die "nepodporovaná architektura, je potřeba arm64 nebo amd64"

	(umask 077 && mkdir -p "$HUB_HOME") || die "nelze vytvořit $HUB_HOME"
	[ -w "$HUB_HOME" ] || die "do $HUB_HOME nelze zapisovat"
	free_kb="$(df -Pk "$HUB_HOME" | awk 'NR==2{print $4}')"
	[ "$free_kb" -ge 1048576 ] || die "na disku s $HUB_HOME je méně než 1 GB volného místa"
	[ "$free_kb" -ge 5242880 ] || warn "na disku je méně než 5 GB volného místa"
	mem="$(docker info --format '{{.MemTotal}}')"
	[ "$mem" -ge 1800000000 ] || die "Docker má méně než 2 GB paměti"
	[ "$mem" -ge 3900000000 ] || warn "Docker má méně než 4 GB paměti (Colima: colima start --memory 4)"

	pull_image "$POSTGRES_IMAGE"
	ensure_visible_home
}

# An empty answer means the default, like Enter at the prompt.
answer() { # KEY default: value from the answers file
	local line=""
	line="$(grep -E "^$1=" "$ANSWERS" | tail -n 1 || true)"
	if [ -n "${line#*=}" ]; then printf '%s' "${line#*=}"; else printf '%s' "$2"; fi
}

matches() { printf '%s' "$2" | LC_ALL=C grep -Eq "$1"; }

# valid_ipv4 and valid_ip accept what Docker publishes on: a whole address in
# numbers, IPv4 without leading zeros. No tool beyond grep is needed.
valid_ipv4() {
	local byte='(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])'
	matches "^($byte\.){3}$byte\$" "$1"
}
valid_ip() {
	local addr="$1" tail groups
	valid_ipv4 "$addr" && return 0
	case "$addr" in *:*) ;; *) return 1 ;; esac
	# An IPv4 address at the end stands for two groups.
	case "$addr" in *.*)
		tail="${addr##*:}"
		valid_ipv4 "$tail" || return 1
		addr="${addr%"$tail"}0:0"
		;;
	esac
	# Only hex groups; one "::" at most; no single colon at either end.
	matches '^[0-9a-fA-F:]+$' "$addr" && ! matches ':::|::.*::|[0-9a-fA-F]{5}|^:[^:]|[^:]:$' "$addr" || return 1
	groups="$(printf '%s\n' "$addr" | tr -s ':' '\n' | grep -c . || true)"
	case "$addr" in *::*) [ "$groups" -le 7 ] ;; *) [ "$groups" -eq 8 ] ;; esac
}

# The rule of the server (internal/identity).
valid_owner_name() { matches '^[a-z][a-z0-9_-]{0,31}$' "$1"; }

# A zone is a file of exactly this name: a case insensitive disk finds others too.
known_timezone() {
	[ ! -d /usr/share/zoneinfo ] ||
		{ [ -f "/usr/share/zoneinfo/$1" ] && [ -n "$(cd /usr/share/zoneinfo/ && find . -path "./$1" 2>/dev/null)" ]; }
}

# answer_problem KEY VALUE says what is wrong with an answer, nothing when it can
# be used. Asked right after typing: later a mistake would stop a half finished
# installation. The answers file may leave out what the summary then reports.
answer_problem() {
	case "$1" in
	BIND)
		[ "$2" = localhost ] || valid_ip "$2" ||
			printf 'zadejte IP adresu, například 127.0.0.1'
		;;
	PORT)
		if ! matches '^[1-9][0-9]{0,4}$' "$2" || [ "$2" -gt 65535 ]; then
			printf 'zadejte číslo od 1 do 65535'
		elif [ "$2" != "$(env_get HUB_PORT)" ] && port_busy "$2"; then
			printf 'port %s je obsazený, zvolte jiný' "$2"
		fi
		;;
	TIMEZONE)
		{ matches '^[A-Za-z][A-Za-z0-9_+/-]*$' "$2" && known_timezone "$2"; } ||
			printf 'neznámé časové pásmo, zadejte například Europe/Prague'
		;;
	HOSTNAME)
		if [ -z "$2" ] || [ "$2" = 0.0.0.0 ]; then
			[ -n "$ANSWERS" ] || printf 'zadejte jméno nebo IP adresu tohoto počítače v domácí síti'
		else
			matches '^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$' "$2" || printf 'zadejte jen jméno nebo IP adresu, bez https:// a bez portu'
		fi
		;;
	TLS_CERT)
		case "$2" in '' | ca | ponechat) ;; *) [ -f "$2" ] || printf 'soubor s certifikátem nenalezen' ;; esac
		;;
	TLS_KEY) [ -f "$2" ] || printf 'soubor s klíčem nenalezen' ;;
	ISSUER) [ "$2" = local ] || matches "^https?://[^/[:space:]'][^[:space:]']*\$" "$2" || printf 'zadejte "local", nebo adresu začínající https://' ;;
	# Stored in the env file, which holds no apostrophe.
	OIDC_CLIENT_ID | OIDC_NAME) case "$2" in *"'"*) printf 'bez apostrofu' ;; esac ;;
	OWNER_NAME)
		if [ -n "$2" ]; then
			valid_owner_name "$2" ||
				printf 'jen malá písmena bez háčků a čárek, číslice, _ a -, na začátku písmeno, nejvýše 32 znaků; například adam'
		elif [ -z "$ANSWERS" ] && [ "$(env_get HUB_INSTALL)" = started ]; then
			printf 'jméno je potřeba, například adam'
		fi
		;;
	OWNER_DISPLAY)
		if matches '[[:cntrl:]]' "$2"; then
			printf 'bez tabulátorů a jiných řídicích znaků'
		elif [ "${#2}" -gt 80 ]; then
			printf 'nejvýše 80 znaků'
		fi
		;;
	HA_URL) [ -z "$2" ] || matches_value "$HA_URL_RE" "$2" || printf 'zadejte adresu začínající http:// nebo https://, nebo jen Enter' ;;
	REMOTE | UPDATE_AGENT) case "$2" in ano | ne) ;; *) printf 'napište ano nebo ne' ;; esac ;;
	RECOVERY_KEY)
		if [ -d "$2" ]; then
			printf 'to je složka, zadejte cestu k souboru'
		elif [ -e "$2" ] && ! cmp -s "$ENV_DIR/tmp/keygen/key.txt" "$2"; then
			printf 'soubor už existuje, zvolte jiný'
		fi
		;;
	esac
}

ask() { # KEY prompt default [secret]
	local value="" problem="" eof=0
	while :; do
		if [ -n "$ANSWERS" ]; then
			value="$(answer "$1" "$3")"
		elif [ "${4:-}" = secret ]; then
			read_hidden "$2 (vstup se nezobrazuje, Enter = přeskočit): " value
		else
			printf '%s [%s]: ' "$2" "$3" >&2
			IFS= read -r value || eof=1
			[ -n "$value" ] || value="$3"
		fi
		# The same answers in both languages.
		case "$1:$value" in
		TLS_CERT:keep) value=ponechat ;;
		REMOTE:yes | REMOTE:y | UPDATE_AGENT:yes | UPDATE_AGENT:y) value=ano ;;
		REMOTE:no | REMOTE:n | UPDATE_AGENT:no | UPDATE_AGENT:n) value=ne ;;
		esac
		case "$1:$value" in TLS_CERT:'~/'* | TLS_KEY:'~/'* | RECOVERY_KEY:'~/'*) value="$HOME/${value#??}" ;; esac
		problem="$(answer_problem "$1" "$value")"
		[ -n "$problem" ] || break
		[ -z "$ANSWERS" ] || die "soubor s odpověďmi, $1: $problem"
		# No one is there to ask again.
		[ "$eof" = 0 ] || { [ -n "$value" ] && die "$2: $problem"; } || break
		printf '  %s\n' "$problem" >&2
	done
	# Docker publishes addresses, not names.
	[ "$1:$value" != BIND:localhost ] || value=127.0.0.1
	printf -v "ANS_$1" '%s' "$value"
}

is_loopback() { case "$1" in 127.* | localhost | ::1) return 0 ;; esac; return 1; }

# save_network BIND PORT BASE_URL [CERT KEY]: listening address, public address
# and both TLS paths (as the container sees them) change in one rename, so they
# never contradict each other.
save_network() {
	local cert="${4:-}" key="${5:-}" tmp="$ENV_DIR/env.tmp"
	case "$1$2$3" in *\'* | *'
'*) die "adresa ani port nesmí obsahovat apostrof ani konec řádku" ;; esac
	(
		umask 077
		rc=0
		grep -vE '^HUB_(BIND|PORT|BASE_URL|TLS_CERT_FILE|TLS_KEY_FILE)=' "$ENV_DIR/env" >"$tmp" || rc=$?
		[ "$rc" -le 1 ] && printf "HUB_BIND='%s'\nHUB_PORT='%s'\nHUB_BASE_URL='%s'\nHUB_TLS_CERT_FILE='%s'\nHUB_TLS_KEY_FILE='%s'\n" \
			"$1" "$2" "$3" "$cert" "$key" >>"$tmp" && flush_file "$tmp"
	) && mv "$tmp" "$ENV_DIR/env" && chown_runtime "$ENV_DIR/env" || die "nastavení adresy nelze uložit"
	export HUB_BIND="$1" HUB_PORT="$2" HUB_BASE_URL="$3" HUB_TLS_CERT_FILE="$cert" HUB_TLS_KEY_FILE="$key"
}

# prod_wizard stores the answers in the environment. Unfinished parts stay off
# and are reported, so the service remains local only.
# Current values are the defaults, so running it again changes only what the
# owner actually types.
current() { # env key, fallback
	local v
	v="$(env_get "$1")"
	printf '%s' "${v:-$2}"
}

prod_wizard() {
	local host="" mode="" have=0 issued=0
	MISSING=()
	case "$(env_get HUB_BASE_URL)" in
	https://*)
		host="$(env_get HUB_BASE_URL)"
		host="${host#https://}"
		host="${host%:*}"
		;;
	esac
	# "ca" is a certificate of the local CA, "ponechat" one the owner supplied;
	# setup_tls names the files accordingly.
	local cert_file key_file
	cert_file="$(tls_path HUB_TLS_CERT_FILE)"
	key_file="$(tls_path HUB_TLS_KEY_FILE)"
	if [ -s "$cert_file" ] && [ -s "$key_file" ]; then
		have=1 mode=ponechat
		case "${cert_file##*/}" in ca-*) issued=1 mode=ca ;; esac
	fi
	ask BIND "Adresa, na které má Hub naslouchat (127.0.0.1 = jen tento počítač)" "$(current HUB_BIND 127.0.0.1)"
	ask PORT "Port" "${OPT_PORT:-$(current HUB_PORT 8470)}"
	ask TIMEZONE "Časové pásmo" "$(current HUB_TIMEZONE Europe/Prague)"
	env_set HUB_TIMEZONE "$ANS_TIMEZONE"
	NET_BIND=127.0.0.1 NET_PORT="$ANS_PORT" NET_BASE="http://127.0.0.1:$ANS_PORT" NET_CERT="" NET_KEY=""
	ANS_TLS_CERT=""
	if is_loopback "$ANS_BIND"; then
		NET_BIND="$ANS_BIND"
		case "$ANS_BIND" in *:*) NET_BASE="http://[$ANS_BIND]:$ANS_PORT" ;; *) NET_BASE="http://$ANS_BIND:$ANS_PORT" ;; esac
	else
		ask HOSTNAME "Jméno nebo IP adresa, pod kterou budou klienti Hub volat" "$host"
		if [ "$have" = 1 ]; then
			ask TLS_CERT "Certifikát (cesta k vlastnímu, \"ca\" = místní CA, \"ponechat\" = současný)" "$mode"
		else
			ask TLS_CERT "Vlastní certifikát (cesta, Enter = vytvořit místní CA)" ""
		fi
		local choice="$ANS_TLS_CERT"
		case "$choice" in ca | ponechat) ANS_TLS_CERT="" ;; esac
		[ -z "$ANS_TLS_CERT" ] || ask TLS_KEY "Soukromý klíč k certifikátu" ""
		if [ -z "$ANS_HOSTNAME" ] || [ "$ANS_HOSTNAME" = 0.0.0.0 ]; then
			ANS_TLS_CERT=""
			MISSING[${#MISSING[@]}]="Bez jména serveru nelze vydat certifikát: Hub zůstává jen místní. Spusťte instalaci znovu."
		else
			NET_BIND="$ANS_BIND" NET_BASE="https://$ANS_HOSTNAME:$ANS_PORT"
			# The current pair; a new one is switched in by setup_tls.
			NET_CERT="$(env_get HUB_TLS_CERT_FILE)" NET_KEY="$(env_get HUB_TLS_KEY_FILE)"
			# A certificate that stays valid for this choice is not issued again.
			if [ -z "$ANS_TLS_CERT" ] && ! { [ "$have" = 1 ] && { [ "$choice" = ponechat ] ||
				{ [ "$issued" = 1 ] && [ "$ANS_HOSTNAME" = "$host" ]; }; }; }; then
				TLS_HOST="$ANS_HOSTNAME"
			elif [ -z "$ANS_TLS_CERT" ]; then
				# Kept for now; check_kept_cert looks at its end.
				KEPT_CERT=own
				[ "$issued" = 0 ] || [ "$choice" = ponechat ] || KEPT_CERT=ca
			fi
		fi
	fi
	if [ -z "$TLS_HOST$ANS_TLS_CERT" ]; then
		save_network "$NET_BIND" "$NET_PORT" "$NET_BASE" "$NET_CERT" "$NET_KEY"
	elif [ -z "$(env_get HUB_BASE_URL)" ]; then
		# Compose needs an address already for issuing the certificate.
		save_network 127.0.0.1 "$NET_PORT" "http://127.0.0.1:$NET_PORT"
	fi

	ask ISSUER "Vydavatel identity: local (hesla v Hubu) nebo adresa OIDC issueru" "$(current HUB_OIDC_ISSUER local)"
	if [ "$ANS_ISSUER" != local ]; then
		ask OIDC_CLIENT_ID "OIDC client ID" "$(env_get HUB_OIDC_CLIENT_ID)"
		ask OIDC_CLIENT_SECRET "OIDC client secret" "" secret
		ask OIDC_NAME "Název tlačítka přihlášení" "$(current HUB_OIDC_NAME "Externí účet")"
		if [ -n "$ANS_OIDC_CLIENT_ID" ]; then
			env_set HUB_OIDC_ISSUER "$ANS_ISSUER"
			env_set HUB_OIDC_CLIENT_ID "$ANS_OIDC_CLIENT_ID"
			env_set HUB_OIDC_NAME "$ANS_OIDC_NAME"
			[ -z "$ANS_OIDC_CLIENT_SECRET" ] || write_secret oidc_client_secret "$ANS_OIDC_CLIENT_SECRET"
		else
			MISSING[${#MISSING[@]}]="OIDC není nastaveno (chybí client ID), přihlašuje se místním heslem."
		fi
	else
		env_set HUB_OIDC_ISSUER ""
	fi

	ask OWNER_NAME "Přihlašovací jméno prvního vlastníka (malá písmena bez diakritiky)" ""
	ask OWNER_DISPLAY "Zobrazované jméno" "$ANS_OWNER_NAME"
	local settings_url="${NET_BASE}/settings"
	local stored ha_prompt="Adresa Home Assistantu (Enter = zatím bez HA)"
	stored="$(checked "$HA_URL_RE" "$(setting_json "$HA_JSON" url 2>/dev/null || true)")"
	# What is stored may come from the application: said, not slipped in.
	[ -z "$stored" ] || ha_prompt="Adresa Home Assistantu (Enter = uložená v Hubu, zkontrolujte ji)"
	ask HA_URL "$ha_prompt" "$stored"
	if [ -n "$ANS_HA_URL" ]; then
		if [ -n "$ANSWERS" ] && [ -n "$(answer HA_TOKEN_FILE "")" ]; then
			ANS_HA_TOKEN="$(cat "$(answer HA_TOKEN_FILE "")")"
		else
			ask HA_TOKEN "Token Home Assistantu" "" secret
		fi
		if [ -n "$ANS_HA_TOKEN" ] || setting_there "$HA_TOKEN"; then
			[ -n "$ANS_HA_TOKEN" ] || ANS_HA_TOKEN="$(ha_token_value)"
			write_setting "$HA_TOKEN" "$ANS_HA_TOKEN" && write_ha "$ANS_HA_URL" "$ANS_HA_TOKEN" ||
				die "nastavení Home Assistantu nelze uložit"
			MISSING[${#MISSING[@]}]="Vyberte povolené entity v prohlížeči: $settings_url"
		else
			MISSING[${#MISSING[@]}]="Chybí token Home Assistantu, HA není připojen: $settings_url"
		fi
	else
		MISSING[${#MISSING[@]}]="Home Assistant není připojen (volitelné): $settings_url"
	fi
	ask REMOTE "Chcete později zapnout vzdálený přístup přes Cloudflare Tunnel? (ano/ne)" ne
	[ "$ANS_REMOTE" != ano ] || MISSING[${#MISSING[@]}]="Vzdálený přístup zapnete v prohlížeči podle postupu na stránce: $settings_url"
	# A new installation is offered the helper; later the current state is kept.
	if [ -z "${HUB_NO_UPDATE_AGENT:-}" ]; then
		local agent=ano
		[ "$(env_get HUB_INSTALL)" = started ] || ua_enabled || agent=ne
		ask UPDATE_AGENT "Zapnout aktualizace z prohlížeče? (ano/ne)" "$agent"
	fi
}

# cert_state FILE prints ok, expiring (less than 30 days, the limit of
# ./hub doctor) or expired.
cert_state() {
	ops_run -v "${1%/*}:/pair:ro" -- tls --state "/pair/${1##*/}" | tr -d '\r'
}

CA_RENEWAL="Novou CA vytvoříte podle docs/operations.md, oddíl Certificate renewal."

# check_kept_cert: a certificate that stays gets a successor under the same CA
# when it is one of the local CA and ends; otherwise the owner is told.
check_kept_cert() {
	local state ca=ok
	state="$(cert_state "$(tls_path HUB_TLS_CERT_FILE)")" || state=""
	case "$state" in
	ok) return 0 ;;
	expired) state="TLS certifikát už vypršel" ;;
	expiring) state="TLS certifikát vyprší do 30 dnů" ;;
	*)
		warn "platnost TLS certifikátu nelze zjistit (./hub doctor)"
		return 0
		;;
	esac
	if [ "$KEPT_CERT" != ca ]; then
		warn "$state. Instalátor ho sám nemění: spusťte instalaci znovu a zadejte cestu k novému certifikátu a klíči (nebo \"ca\" pro místní CA)."
		return 0
	fi
	[ ! -f "$ENV_DIR/ca/ca.crt" ] || ca="$(cert_state "$ENV_DIR/ca/ca.crt")" || ca=""
	if [ "$ca" != ok ]; then
		warn "$state a místní CA také končí, takže nový certifikát pod ní by nepomohl. $CA_RENEWAL"
		return 0
	fi
	info "$state, vydávám nový pod stejnou místní CA."
	TLS_HOST="$ANS_HOSTNAME"
}

# setup_tls puts the new pair beside the one in use, checks it and only then
# switches the settings to it together with the address. Until that one rename
# the installation keeps what it had.
setup_tls() {
	local kind=ca cert="$ENV_DIR/ca/tls.crt" key="$ENV_DIR/ca/tls.key" name
	mkdir -p "$ENV_DIR/ca" "$ENV_DIR/tls"
	if [ -n "${ANS_TLS_CERT:-}" ]; then
		[ -f "$ANS_TLS_CERT" ] && [ -f "${ANS_TLS_KEY:-}" ] || die "certifikát nebo klíč nenalezen"
		kind=own cert="$ANS_TLS_CERT" key="$ANS_TLS_KEY"
	else
		# Cut off between the two CA files: a key without its certificate cannot
		# be loaded, so no new certificate could ever be issued. It is set aside,
		# not deleted.
		if [ -f "$ENV_DIR/ca/ca.key" ] && [ ! -f "$ENV_DIR/ca/ca.crt" ]; then
			mv -f "$ENV_DIR/ca/ca.key" "$ENV_DIR/ca/ca.key.orphan"
		fi
		chown_runtime "$ENV_DIR/ca"
		if [ -f "$ENV_DIR/ca/ca.crt" ]; then
			case "$(cert_state "$ENV_DIR/ca/ca.crt" || true)" in
			expired) die "místní CA už vypršela, nový certifikát pod ní nevydám; adresa i dosavadní certifikát zůstaly beze změny. $CA_RENEWAL" ;;
			expiring) warn "místní CA vyprší do 30 dnů a certifikát s ní. $CA_RENEWAL" ;;
			esac
		fi
		ops_run -v "$ENV_DIR/ca:/ca" -- tls --out /ca --hosts "$TLS_HOST" >/dev/null || die "vytvoření certifikátu selhalo"
		info "Klientům přidejte mezi důvěryhodné certifikát $ENV_DIR/ca/ca.crt."
	fi
	name="$kind-$(random_hex 6)"
	cp "$cert" "$ENV_DIR/tls/$name.crt" && chmod 644 "$ENV_DIR/tls/$name.crt" &&
		(umask 077 && cp "$key" "$ENV_DIR/tls/$name.key") && chmod 600 "$ENV_DIR/tls/$name.key" &&
		flush_file "$ENV_DIR/tls/$name.crt" && flush_file "$ENV_DIR/tls/$name.key" &&
		chown_runtime "$ENV_DIR/tls" ||
		die "certifikát nelze uložit (plný disk, práva?); adresa i dosavadní certifikát zůstaly beze změny"
	if ! ops_run -v "$ENV_DIR/tls:/pair:ro" -- tls --check --cert "/pair/$name.crt" --key "/pair/$name.key" >/dev/null; then
		rm -f "$ENV_DIR/tls/$name.crt" "$ENV_DIR/tls/$name.key"
		die "certifikát a soukromý klíč k sobě nepatří nebo je nelze načíst; adresa i dosavadní certifikát zůstaly beze změny"
	fi
	if [ "$kind" = own ]; then
		case "$(cert_state "$ENV_DIR/tls/$name.crt" || true)" in
		expired) warn "zadaný TLS certifikát už vypršel" ;;
		expiring) warn "zadaný TLS certifikát vyprší do 30 dnů" ;;
		esac
	fi
	save_network "$NET_BIND" "$NET_PORT" "$NET_BASE" "/etc/familyhub-tls/$name.crt" "/etc/familyhub-tls/$name.key"
}

# prune_tls removes replaced and unfinished pairs. Only once the services run
# with the current one: until then a restarted container may still want the old.
prune_tls() {
	local cert key f
	cert="$(tls_path HUB_TLS_CERT_FILE)"
	key="$(tls_path HUB_TLS_KEY_FILE)"
	[ -n "$cert" ] || return 0
	for f in "$ENV_DIR"/tls/*.crt "$ENV_DIR"/tls/*.key; do
		[ "$f" = "$cert" ] || [ "$f" = "$key" ] || rm -f "$f"
	done
}

ensure_secrets() {
	ensure_secret db_owner_password "$(random_hex 24)"
	ensure_secret db_app_password "$(random_hex 24)"
	ensure_secret secret_key "$(random_base64 32)"
	ensure_secret adapter_key "$(random_hex 32)"
	ensure_secret metrics_token "$(random_hex 32)"
	# Seals the files of the family modules. Never replaced: see renew_secrets.
	adopt_files_key || die "klíč pro soubory nelze zapsat"
	ensure_secret files_key "$(random_base64 32)"
	local s
	# Compose requires every referenced file to exist.
	for s in oidc_client_secret ha_token node_token_simulator node_token_applier tunnel_token \
		work_db_owner_password work_db_app_password work_secret_key work_adapter_key; do
		[ -f "$ENV_DIR/secrets/$s" ] || write_secret "$s" ""
	done
}

ensure_recovery_key() { # requested path
	local key="${1:-$ENV_DIR/recovery-key.txt}" tmp="$ENV_DIR/tmp/keygen" recipient
	# Read later from other directories.
	case "$key" in /*) ;; *) key="$PWD/$key" ;; esac
	if [ -n "$(env_get HUB_BACKUP_RECIPIENT)" ]; then
		rm -rf "$tmp"
		return 0
	fi
	if [ -e "$key" ]; then
		# Only the key an interrupted run of this installation put there is adopted.
		cmp -s "$tmp/key.txt" "$key" ||
			die "soubor $key už existuje, nepřepíšu ho; zvolte jinou cestu pro obnovovací klíč"
	else
		rm -rf "$tmp"
		(umask 077 && mkdir -p "$tmp")
		chown_runtime "$tmp"
		ops_run -v "$tmp:/keyout" -- backup keygen --out /keyout/key.txt >/dev/null 2>&1 ||
			die "vytvoření obnovovacího klíče selhalo"
		(umask 077 && mkdir -p "$(dirname "$key")" && cp "$tmp/key.txt" "$key.tmp")
		mv "$key.tmp" "$key"
	fi
	chmod 600 "$key"
	recipient="$(sed -n 's/^# public key: //p' "$key" | tr -d '\r')"
	case "$recipient" in age1*) ;; *) die "vytvoření obnovovacího klíče selhalo" ;; esac
	env_set HUB_RECOVERY_KEY_PATH "$key"
	env_set HUB_BACKUP_RECIPIENT "$recipient"
	rm -rf "$tmp"
	printf '\n!!! DŮLEŽITÉ: obnovovací klíč záloh je v souboru\n!!!   %s\n!!! Zkopírujte ho MIMO tento počítač (správce hesel, vytištěná kopie) a zde smažte.\n!!! Bez něj žádnou zálohu nelze obnovit.\n\n' "$key"
}

# ensure_node NAME KIND SECRET QUEUES keeps the node whose token is stored here.
# A lost or revoked token cannot be recovered and a node name is never reused, so
# the node is revoked and replaced by NAME-2, NAME-3 and so on.
ensure_node() {
	local file="$ENV_DIR/secrets/$3" name="$1" n=1 family taken old out token hash
	if [ -s "$file" ]; then
		hash="$(tr -d '\r\n' <"$file" | sha_sum | cut -d' ' -f1)"
		! sql "SELECT 1 FROM nodes WHERE token_hash=decode('$hash','hex') AND revoked_at IS NULL" | grep -q 1 || return 0
	fi
	family="(name='$1' OR name ~ '^$1-[0-9]+\$')"
	taken="$(sql "SELECT name FROM nodes WHERE $family")" || die "uzly nelze zjistit"
	for old in $(sql "SELECT name FROM nodes WHERE $family AND revoked_at IS NULL"); do
		warn "token uzlu $old tu není; uzel odvolávám a zakládám náhradní"
		hubd_run api admin node revoke --name "$old" >/dev/null || die "odvolání uzlu $old selhalo"
	done
	while printf '%s\n' "$taken" | grep -qx "$name"; do
		n=$((n + 1))
		name="$1-$n"
	done
	out="$(hubd_run api admin node create --name "$name" --kind "$2" --engine local --queues "$4" --json)" ||
		die "vytvoření uzlu $name selhalo"
	token="$(printf '%s\n' "$out" | sed -n 's/.*"token": *"\([^"]*\)".*/\1/p')"
	[ -n "$token" ] || die "uzel $name nevrátil token"
	write_secret "$3" "$token"
	NODES_CHANGED=1
}

has_login() { # principal name (already validated)
	sql "SELECT 1 FROM principals p WHERE p.name='$1' AND (
		EXISTS(SELECT 1 FROM local_credentials c WHERE c.principal_id=p.id) OR
		EXISTS(SELECT 1 FROM identity_links l WHERE l.principal_id=p.id))" | grep -q 1
}

invite_if_needed() {
	if has_login "$1"; then
		info "Účet $1 už má přihlášení, nový odkaz nevytvářím."
	else
		hubd_run api admin invite --principal "$1"
	fi
}

cmd_install() {
	local kind="$1" version key_path=""
	shift
	OPT_PORT=""
	OPT_LANG=""
	ANSWERS=""
	while [ $# -gt 0 ]; do
		case "$1" in
		--port) OPT_PORT="${2:?--port potřebuje číslo}" && shift ;;
		--answers) ANSWERS="${2:?--answers potřebuje soubor}" && shift ;;
		--lang) OPT_LANG="${2:?--lang potřebuje en nebo cs}" && shift ;;
		*) die "neznámá volba: $1" ;;
		esac
		shift
	done
	[ -n "$kind" ] || die "zvolte --demo nebo --prod"
	case "$OPT_LANG" in "" | en | cs) ;; *) die "jazyk může být en nebo cs, ne $OPT_LANG" ;; esac
	[ -z "$ANSWERS" ] || [ -f "$ANSWERS" ] || die "soubor s odpověďmi nenalezen: $ANSWERS"
	valid_env_name "$ENV_NAME" || die "neplatné jméno prostředí: $ENV_NAME"
	lock_env
	preflight

	ENV_DIR="$HUB_HOME/$ENV_NAME"
	! compromise_pending || die "$(compromise_message)"
	version="$(source_version)"
	if [ -f "$ENV_DIR/env" ]; then
		refuse_other_release "$version"
		claim_project
		if [ -d "$ENV_DIR/journal" ]; then
			load_env
			recover_pending
			! compromise_pending || die "$(compromise_message)"
			refuse_other_release "$version"
		fi
		# Without a recorded kind nothing of the installation has happened yet.
		local have="$kind"
		case "$(env_get HUB_DEMO)" in
		true) have=demo ;;
		false) have=prod ;;
		esac
		[ "$have" = "$kind" ] || die "prostředí $ENV_NAME už existuje jako $have"
	else
		refuse_orphan_volumes "$HUB_HOME"
		(umask 077 && mkdir -p "$ENV_DIR") || die "nelze vytvořit $ENV_DIR"
		claim_project
	fi

	(umask 077 && mkdir -p "$ENV_DIR/secrets" "$ENV_DIR/backups" "$ENV_DIR/tmp" "$ENV_DIR/ca" "$ENV_DIR/tls")
	mkdir -p "$ENV_DIR/config" "$ENV_DIR/releases"
	ensure_settings_dir || die "nelze vytvořit $ENV_DIR/settings"
	# The kind and the "unfinished" mark appear together with the file, in one
	# rename. An installation without the mark is a finished one.
	if [ ! -f "$ENV_DIR/env" ] || [ -z "$(env_get HUB_DEMO)" ]; then
		local demo=false
		[ "$kind" != demo ] || demo=true
		(
			umask 077
			{
				cat "$ENV_DIR/env" 2>/dev/null || true
				printf "HUB_DEMO='%s'\nHUB_INSTALL='started'\n" "$demo"
				[ -z "$OPT_LANG" ] || printf "HUB_LANG='%s'\n" "$OPT_LANG"
			} >"$ENV_DIR/env.tmp"
		)
		mv "$ENV_DIR/env.tmp" "$ENV_DIR/env"
		chown_runtime "$ENV_DIR/env"
	fi
	[ -z "$OPT_LANG" ] || [ "$(env_get HUB_LANG)" = "$OPT_LANG" ] || env_set HUB_LANG "$OPT_LANG"
	if [ -z "$(env_get HUB_UID)" ] || [ -z "$(env_get HUB_GID)" ]; then
		if [ "$(id -u)" -eq 0 ]; then
			env_set HUB_UID 10001
			env_set HUB_GID 10001
		else
			env_set HUB_UID "$(id -u)"
			env_set HUB_GID "$(id -g)"
		fi
	fi

	copy_release "$ROOT" "$version"
	printf '%s\n' "$version" >"$ENV_DIR/current.tmp"
	mv "$ENV_DIR/current.tmp" "$ENV_DIR/current"

	load_env
	# An installation of an earlier release kept its settings elsewhere.
	migrate_settings || die "nastavení nelze přesunout do $ENV_DIR/settings; po odstranění příčiny příkaz opakujte"
	setting_there "$ENTITIES_JSON" ||
		put_setting "$ENTITIES_JSON" "$ENV_DIR/releases/$version/config/$kind/entities.json" ||
		die "seznam entit nelze uložit"
	TLS_HOST=""
	KEPT_CERT=""
	MISSING=()
	ANS_UPDATE_AGENT=""
	if [ "$kind" = demo ]; then
		# Every step fills in only what is missing, so a cut off run is completed.
		if [ -n "$OPT_PORT" ] || [ -z "$(env_get HUB_BASE_URL)" ]; then
			local port="${OPT_PORT:-$(current HUB_PORT 8480)}"
			env_set HUB_BIND 127.0.0.1
			env_set HUB_PORT "$port"
			env_set HUB_BASE_URL "http://127.0.0.1:$port"
		fi
		[ -n "$(env_get HUB_TIMEZONE)" ] || env_set HUB_TIMEZONE Europe/Prague
		profile_on demo || set_profile demo on
		setting_there "$HA_TOKEN" || write_setting "$HA_TOKEN" "demo-$(random_hex 24)" ||
			die "token simulátoru nelze uložit"
		setting_there "$HA_JSON" || write_ha http://ha-sim:8123 "$(setting_value "$HA_TOKEN")" || die "nastavení simulátoru nelze uložit"
	else
		# Without a terminal or --answers a finished installation is left as is.
		if [ "$(env_get HUB_INSTALL)" = started ] || [ -z "$(env_get HUB_BASE_URL)" ] || [ -n "$ANSWERS" ] || [ -t 0 ]; then
			mkdir -p "$ENV_DIR/secrets"
			prod_wizard
		fi
	fi
	[ -n "$(env_get HUB_WORK_PORT)" ] || env_set HUB_WORK_PORT "$(free_port 8472)"
	ensure_secrets
	chown_runtime "$ENV_DIR/secrets"
	chown_runtime "$ENV_DIR/backups"
	load_env

	if [ -z "$(dc ps -q api 2>/dev/null)" ] && port_busy "$HUB_PORT"; then
		die "port $HUB_PORT je obsazený; zvolte jiný pomocí --port"
	fi
	ensure_image "$version" build
	[ -z "$KEPT_CERT" ] || check_kept_cert
	[ -z "$TLS_HOST${ANS_TLS_CERT:-}" ] || setup_tls
	[ -n "$ANSWERS" ] && key_path="$(answer RECOVERY_KEY "")"
	if [ -z "$ANSWERS" ] && [ "$kind" = prod ] && [ -z "$(env_get HUB_BACKUP_RECIPIENT)" ]; then
		ask RECOVERY_KEY "Kam uložit obnovovací klíč záloh" "$ENV_DIR/recovery-key.txt"
		key_path="$ANS_RECOVERY_KEY"
	fi
	ensure_recovery_key "$key_path"

	info "Spouštím databázi a migrace..."
	dc_up --wait --quiet-pull postgres || die "databáze se nespustila (./hub logs postgres)"
	dc run --rm -T migrate </dev/null >/dev/null || die "migrace selhala"

	if [ "$kind" = demo ]; then
		hubd_run api admin demo-seed >/dev/null || die "příprava demo účtů selhala"
		NODES_CHANGED=0
		ensure_node simulator simulator node_token_simulator home,text
		ensure_node applier applier node_token_applier home
		# A running worker still holds the old token file.
		[ "$NODES_CHANGED" = 0 ] || dc_all rm --stop --force worker applier >/dev/null 2>&1 || die "restart workerů selhal"
	fi

	info "Spouštím služby..."
	dc_up_all || {
		dc ps >&2
		die "služby se nespustily včas (./hub logs, ./hub doctor)"
	}
	apps_sync
	! command -v panel_apply >/dev/null 2>&1 || panel_apply
	prune_tls

	printf '\nHub %s běží (prostředí %s): %s\n' "$version" "$ENV_NAME" "$HUB_BASE_URL"
	if [ "$kind" = demo ]; then
		info "Demo: smyšlená domácnost, simulovaný Home Assistant a worker. Přihlaste se jednorázovými odkazy:"
		invite_if_needed adam
		invite_if_needed eva
		info "Další účty (matysek, mikrofon): ./hub invite --env $ENV_NAME JMÉNO"
	else
		local owner="${ANS_OWNER_NAME:-}"
		if ! sql "SELECT 1 FROM principals WHERE is_owner" | grep -q 1; then
			if [ -n "$owner" ]; then
				hubd_run api admin principal create --name "$owner" --display "${ANS_OWNER_DISPLAY:-$owner}" \
					--profile adult --owner --home-role home_admin || die "vytvoření vlastníka selhalo"
				invite_if_needed "$owner"
			else
				MISSING[${#MISSING[@]}]="Chybí první vlastník: ./hub admin --env $ENV_NAME principal create --name ... --owner --home-role home_admin, poté ./hub invite."
			fi
		elif [ -n "$owner" ] && valid_owner_name "$owner"; then
			invite_if_needed "$owner"
		fi
		local m
		if [ "${#MISSING[@]}" -gt 0 ]; then
			info "Zbývá dokončit:"
			for m in "${MISSING[@]}"; do info "  - $m"; done
		fi
	fi
	[ "$(env_get HUB_INSTALL)" != started ] || env_set HUB_INSTALL 'done'
	info "Kontrola: ./hub doctor --env $ENV_NAME    Nápověda: docs/operations.md"
	case "$ANS_UPDATE_AGENT" in
	ano) ua_try_enable ;;
	ne) ! ua_enabled || ua_disable ;;
	esac
	ua_enabled || info "Aktualizace ze stránky Nastavení zapnete jednou: ./hub update-agent enable --env $ENV_NAME"
	[ "$kind" != prod ] || info "Vše další nastavíte v prohlížeči: $HUB_BASE_URL/settings"
}
