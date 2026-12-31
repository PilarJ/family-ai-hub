# shellcheck shell=bash
# Shared helpers of ./hub. Must work with macOS bash 3.2: no associative arrays,
# no mapfile, no ${var,,}. Sourced by hub and by scripts/hub.d/testenv.sh.

HUB_DEFAULT_HOME="$HOME/.family-ai-hub"
HUB_POINTER="$HUB_DEFAULT_HOME/location"
ENV_NAME=""
ENV_DIR=""
REL_DIR=""

# Nothing printed may steer the terminal: messages can carry values and file
# names that others wrote. Drops control characters, keeps tabs and line ends. C1
# ones become a question mark: dropping them could join the bytes around into a new one.
clean() {
	LC_ALL=C tr -d '\000-\010\013-\037\177' | LC_ALL=C sed "s/$(printf '\302')[$(printf '\200')-$(printf '\237')]/?/g"
}
printable() {
	case "$*" in *[[:cntrl:]]* | *[![:print:]]*) printf '%s' "$*" | clean ;; *) printf '%s' "$*" ;; esac
}
die() { printf 'Chyba: %s\n' "$(printable "$*")" >&2; exit 1; }
info() { printf '%s\n' "$(printable "$*")"; }
warn() { printf 'Varování: %s\n' "$(printable "$*")" >&2; }

# resolve_home: HUB_HOME from the environment, else the pointer file written by
# install, else the default. A dangling pointer is an error, never a silent
# fallback: that would create a second, empty installation.
# shellcheck disable=SC2034 # HUB_HOME_FROM is read by install.sh and ops.sh
resolve_home() {
	HUB_HOME_FROM="env"
	[ -z "${HUB_HOME:-}" ] || return 0
	if [ -f "$HUB_POINTER" ]; then
		HUB_HOME_FROM=pointer
		IFS= read -r HUB_HOME <"$HUB_POINTER" || true
		[ -d "$HUB_HOME" ] || die "soubor $HUB_POINTER odkazuje na složku \"$HUB_HOME\", která neexistuje. Vraťte ji na místo (nebo cestu v souboru opravte); ukazatel smažte jen tehdy, když o data nestojíte."
		return 0
	fi
	HUB_HOME_FROM=default
	HUB_HOME="$HUB_DEFAULT_HOME"
}
resolve_home

# shellcheck source=settings.sh
. "${BASH_SOURCE[0]%common.sh}settings.sh"

valid_env_name() { printf '%s' "$1" | grep -Eq '^[a-z0-9][a-z0-9-]{0,30}$'; }
valid_version() { case "$1" in *[[:cntrl:]]*) return 1 ;; esac && printf '%s' "$1" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$'; }

list_envs() {
	local d
	for d in "$HUB_HOME"/*/; do
		[ -f "${d}env" ] && basename "$d"
	done
	return 0
}

# select_env picks the only installation when none was named. With several,
# nothing is assumed: in particular never production.
select_env() {
	if [ -z "$ENV_NAME" ]; then
		local found count
		found="$(list_envs)"
		count="$(printf '%s' "$found" | grep -c . || true)"
		[ "$count" -ge 1 ] || die "v $HUB_HOME není žádná instalace (./hub install --demo nebo --prod)"
		[ "$count" -eq 1 ] || die "je více instalací, zvolte --demo, --prod nebo --env JMÉNO: $(printf '%s' "$found" | tr '\n' ' ')"
		ENV_NAME="$found"
	fi
	valid_env_name "$ENV_NAME" || die "neplatné jméno prostředí: $ENV_NAME"
	ENV_DIR="$HUB_HOME/$ENV_NAME"
	[ -f "$ENV_DIR/env" ] || die "prostředí $ENV_NAME není nainstalované ($ENV_DIR)"
	load_env
}

# env_get KEY prints the stored value without evaluating the file as shell code.
env_get() {
	local rc=0 line=""
	[ ! -e "$ENV_DIR/env" ] || line="$(grep -E "^$1=" "$ENV_DIR/env")" || rc=$?
	[ "$rc" -le 1 ] || return 1 # 1: no such key, more: the file cannot be read
	line="${line##*"
"}"
	line="${line#*=}"
	line="${line#\'}"
	printf '%s' "${line%\'}"
}

# env_set KEY VALUE rewrites one line. Values are single quoted so that Compose
# does not interpolate them.
env_set() {
	case "$2" in
	*\'* | *'
'*) die "hodnota $1 nesmí obsahovat apostrof ani konec řádku" ;;
	esac
	local tmp="$ENV_DIR/env.tmp"
	(
		umask 077
		rc=0
		if [ -e "$ENV_DIR/env" ]; then grep -vE "^$1=" "$ENV_DIR/env" >"$tmp" || rc=$?; else : >"$tmp" || rc=2; fi
		[ "$rc" -le 1 ] && printf "%s='%s'\n" "$1" "$2" >>"$tmp"
	) || return 1
	mv "$tmp" "$ENV_DIR/env" || return 1
	chown_runtime "$ENV_DIR/env" || return 1
	export "$1=$2"
}

# load_env exports the stored settings. Exported shell variables would otherwise
# take precedence over the env file inside Compose.
load_env() {
	local key
	for key in HUB_UID HUB_GID HUB_BIND HUB_PORT HUB_BASE_URL HUB_PUBLIC_URL HUB_TIMEZONE HUB_DEMO \
		HUB_OIDC_ISSUER HUB_OIDC_CLIENT_ID HUB_OIDC_NAME HUB_OAUTH_REDIRECT_HOSTS HUB_HA_URL \
		HUB_ADAPTER_URL HUB_TLS_CERT_FILE HUB_TLS_KEY_FILE HUB_WORK_PORT HUB_BACKUP_RECIPIENT \
		HUB_BACKUP_KEEP HUB_BACKUP_INTERVAL \
		HUB_PANEL_BIND HUB_PANEL_PORT; do
		local value
		value="$(env_get "$key")" || die "nelze přečíst $ENV_DIR/env"
		export "$key=$value"
	done
	# The services and every ./hub started from here speak the language of the
	# installation, whatever this one command was asked to speak.
	HUB_LANG="$(env_get HUB_LANG)" || die "nelze přečíst $ENV_DIR/env"
	[ "$HUB_LANG" = en ] || HUB_LANG=cs
	export HUB_LANG COMPOSE_PROFILES
	COMPOSE_PROFILES="$(env_get HUB_PROFILES)" || die "nelze přečíst $ENV_DIR/env"
	COMPOSE_PROFILES="$(with_remote "$COMPOSE_PROFILES")"
	export HUB_ENV_DIR="$ENV_DIR"
	# Tells the compose file that this ./hub knows settings/ (service
	# use-hub-from-new-bundle).
	export HUB_LAYOUT=2
	if [ -f "$ENV_DIR/current" ]; then use_release "$(cat "$ENV_DIR/current")"; fi
}

use_release() {
	REL_DIR="$ENV_DIR/releases/$1"
	[ -f "$REL_DIR/compose/compose.yaml" ] || die "chybí soubory vydání $1 v $REL_DIR"
	export HUB_RELEASE_DIR="$REL_DIR"
	export HUB_IMAGE
	HUB_IMAGE="$(image_ref "$REL_DIR" "$1")"
}

# image_ref RELEASE_DIR VERSION: the image of exactly this release. Two builds
# can carry the same version, so the tag of a build also names it; a release from
# the sources has no BUILD_ID.
image_ref() {
	local id
	id="$(cat "$1/BUILD_ID" 2>/dev/null || true)"
	printf 'familyhub:%s%s' "$2" "${id:+-$id}"
}

# tls_path KEY [ENV_DIR]: the file on this computer behind HUB_TLS_CERT_FILE or
# HUB_TLS_KEY_FILE; nothing when TLS is off. Every pair has names of its own.
tls_path() {
	local dir="${2:-$ENV_DIR}" value
	value="$(ENV_DIR="$dir" && env_get "$1")" || return 1
	[ -z "$value" ] || printf '%s/tls/%s' "$dir" "${value##*/}"
}

project() { printf 'familyhub-%s' "$ENV_NAME"; }

# The project of an environment is reserved in Docker by a volume labelled with
# the ID of the installation. "volume create" of an existing name keeps the first
# label, so exactly one of concurrent installers wins, which no check of what
# already exists can promise. Compose does not know this volume.
OWNER_LABEL=cz.familyhub.installation

owner_volume() { printf '%s-owner' "$(project)"; }

# The ID lies in the directory of the installation, so it moves with HUB_HOME.
installation_id() { cat "$ENV_DIR/installation-id" 2>/dev/null; }

# The ID Docker holds; fails without a reservation or when Docker cannot tell.
project_owner() {
	docker volume inspect --format "{{index .Labels \"$OWNER_LABEL\"}}" "$(owner_volume)" 2>/dev/null
}

# claim_project reserves the project for the installation in ENV_DIR, or proves
# that it holds it already. Everything that creates or removes resources of the
# project comes after it. A missing reservation is taken again; an answer Docker
# does not give is never read as "free".
claim_project() {
	local file="$ENV_DIR/installation-id" id have
	if [ ! -s "$file" ]; then
		# "ln" keeps the file of a command that was faster.
		(umask 077 && random_hex 16 >"$file.$$") && { ln "$file.$$" "$file" 2>/dev/null || [ -s "$file" ] || mv "$file.$$" "$file"; } ||
			die "nelze zapsat $file"
		rm -f "$file.$$"
	fi
	id="$(installation_id)" && [ -n "$id" ] || die "nelze přečíst $file; nic se nezměnilo"
	docker volume create --label "$OWNER_LABEL=$id" "$(owner_volume)" >/dev/null 2>&1 || true
	have="$(project_owner)" ||
		die "v Dockeru nelze zjistit, komu patří projekt $(project) (docker volume inspect $(owner_volume)); nic se nezměnilo"
	[ "$have" = "$id" ] ||
		die "projekt $(project) v tomto Dockeru patří jiné instalaci (svazek $(owner_volume)), nic se nezměnilo. Použijte HUB_HOME té instalace, nebo jiné --env. Pokud ta instalace už neexistuje, postupujte podle docs/operations.md, oddíl Project reservation in Docker."
}

# release_project removes the reservation, if it is this installation's.
release_project() {
	local id
	id="$(installation_id)" && [ -n "$id" ] && [ "$(project_owner)" = "$id" ] || return 0
	docker volume rm "$(owner_volume)" >/dev/null
}

# with_remote PROFILES: every installation but a demo runs the public listener and
# cloudflared; they stay idle until remote access is switched on in settings/.
with_remote() {
	if [ "$(env_get HUB_DEMO)" = true ]; then
		printf '%s' "$1"
	else
		printf '%s' "${1:+$1,}remote"
	fi
}

# files_sha FILE...: changes with the content of any of them.
files_sha() { cat "$@" 2>/dev/null | cksum | tr -d ' '; }

dc() {
	# A container keeps the old file when a single mounted file is replaced by
	# name. Each fingerprint is a label of the services concerned, so "up"
	# recreates them after a change. Those of the entities and the HA token are
	# for releases up to 1.0.0, which read them only at start.
	local s="$ENV_DIR/secrets"
	HUB_ENTITIES_SHA="$(cksum 2>/dev/null <"$ENV_DIR/config/entities.json" | tr -d ' ')" \
	HUB_BACKUP_SHA="$(files_sha "$ENV_DIR/env" "$s/db_owner_password" "$REL_DIR/VERSION" "$REL_DIR/compose/backup.sh")" \
	HUB_WORK_BACKUP_SHA="$(files_sha "$s/work_db_owner_password" "$s/work_db_app_password" "$s/work_secret_key" "$s/work_adapter_key" "$REL_DIR/VERSION" "$REL_DIR/compose/backup.sh")" \
	HUB_HA_TOKEN_SHA="$(files_sha "$s/ha_token")" \
	HUB_OIDC_SECRET_SHA="$(files_sha "$s/oidc_client_secret")" \
	HUB_FILES_KEY_SHA="$(files_sha "$s/files_key")" \
		docker compose --ansi never --progress quiet -p "$(project)" --env-file "$ENV_DIR/env" \
		-f "$REL_DIR/compose/compose.yaml" ${HUB_COMPOSE_OVERRIDE:+-f "$HUB_COMPOSE_OVERRIDE"} "$@"
}

# dc_up ARGS: "dc up -d" that stays quiet, but explains the failures whose cause
# Docker's own message hides from a user.
dc_up() {
	local log rc=0 last="${!#}"
	# A missing hub image comes back from its archive or bundle before Compose
	# looks for it elsewhere; a failure is explained by ensure_image. In a
	# subshell and never fatal here: the database servers do not need it.
	case "$last" in
	*postgres) ;;
	*)
		ensure_demo_token || warn "token simulátoru nelze uložit"
		[ -z "$REL_DIR" ] || (ensure_image "${REL_DIR##*/}") || true
		# Before Compose mounts it, which would make it as root.
		! profile_on mcp || ! command -v apps_dirs >/dev/null 2>&1 || (apps_env && apps_dirs) ||
			warn "složku místních aplikací nelze připravit"
		;;
	esac
	log="$(dc up -d "$@" 2>&1)" || rc=$?
	case "$rc:$log" in
	0:*) case "$last" in *postgres) ;; *) refresh_schedulers && ports_published || rc=1 ;; esac ;;
	*"address pools"*)
		warn "Dockeru došly adresní rozsahy pro nové sítě. Odstraňte nepoužívaná prostředí (./hub uninstall) nebo nepoužívané sítě (docker network prune smaže všechny, i cizí), případně zvětšete \"default-address-pools\" v nastavení démona. Postup: docs/operations.md."
		;;
	*"port is already allocated"* | *"address already in use"*)
		warn "některý port je obsazený jiným programem; u instalace zvolte jiný pomocí --port."
		;;
	esac
	return "$rc"
}

# ports_published: what runs is reachable. A container that could not start once
# because its port was taken is later started by Docker without any port, and
# Compose sees nothing to change; only a new container gets the port.
ports_published() {
	local s port
	[ -z "${HUB_COMPOSE_OVERRIDE:-}" ] || return 0
	for s in api:8080 work-api:8082; do
		port="${s#*:}" s="${s%:*}"
		[ -n "$(dc ps -q --status running "$s" 2>/dev/null)" ] || continue
		port_missing "$s" "$port" || continue
		dc up -d --wait --wait-timeout 180 --no-deps --force-recreate "$s" >/dev/null 2>&1 && ! port_missing "$s" "$port" || {
			warn "služba $s běží, ale její port nejde zveřejnit (obsazený port nebo adresa?)"
			return 1
		}
	done
}
port_missing() { # service port
	case "$(dc port "$1" "$2" 2>/dev/null)" in "" | *:0) return 0 ;; esac
	return 1
}

# A restore --compromised was started and has not finished: what is there now is
# the compromised state, so nothing of it may run. A company part that has been
# switched off holds nothing back; switching it on is refused instead (cmd_work).
family_pending() { [ -e "$ENV_DIR/compromised-family" ]; }
work_pending() { [ -e "$ENV_DIR/compromised-work" ] && profile_on work; }
compromise_pending() { family_pending || work_pending; }

compromise_message() {
	local out="Obnova po napadení nedokončena: služby zůstávají zastavené."
	local restore="./hub restore --env $ENV_NAME --compromised ZÁLOHA"
	! family_pending || out="$out Zbývá obnovit rodinnou část: $restore."
	! work_pending || out="$out Zbývá obnovit firemní část: $restore --work (bez použitelné zálohy ji vypněte: ./hub work disable --env $ENV_NAME)."
	printf '%s Postup: docs/recovery.md.' "$out"
}

# The one gate before services are brought up for good.
held_back() {
	compromise_pending || return 1
	stop_writers
	warn "$(compromise_message)"
}

# refuse_after_compromise COMMAND ARGS: what may run while one is pending.
refuse_after_compromise() {
	compromise_pending || return 0
	case "$*" in
	status* | doctor* | logs* | stop* | uninstall* | "work disable"* | restore*" --compromised"* | restore*" --check"*) ;;
	*) die "$(compromise_message)" ;;
	esac
}

# dc_up_all: everything, healthy. A tunnel that cannot connect (wrong token,
# blocked port) is only reported: it must not fail a start of the whole Hub.
dc_up_all() {
	local list s first names
	! held_back || return 0
	first=()
	names=()
	list="$(dc config --services 2>/dev/null)" || list=""
	if ! grep -qx cloudflared <<<"$list"; then
		dc_up --wait --wait-timeout 180 --remove-orphans
		return
	fi
	# dc_up looks at the last name: a database server comes first.
	for s in $list; do
		case "$s" in
		cloudflared) ;;
		*postgres) first[${#first[@]}]="$s" ;;
		*) names[${#names[@]}]="$s" ;;
		esac
	done
	dc_up --wait --wait-timeout 180 --remove-orphans ${first[@]+"${first[@]}"} ${names[@]+"${names[@]}"} || return 1
	dc_up --no-deps cloudflared ||
		warn "služba vzdáleného přístupu se nespustila (./hub logs cloudflared); ostatní běží"
}

# "up" of other services does not touch the schedulers, but what they mount may
# have changed with the settings. Compose leaves an up to date one alone.
refresh_schedulers() {
	local s
	for s in scheduler work-scheduler; do
		[ -z "$(dc ps -q --status running "$s" 2>/dev/null)" ] || dc up -d --no-deps "$s" >/dev/null 2>&1 ||
			warn "plánovač záloh ($s) se nepodařilo obnovit: ./hub start --env $ENV_NAME"
	done
}

# hubd_run SERVICE ARGS... runs a one-off hubd command with that service's
# configuration, secrets and networks.
hubd_run() {
	local service="$1"
	shift
	dc run --rm -T --no-deps "$service" "$@" </dev/null
}

profile_on() {
	local profiles
	profiles="$(env_get HUB_PROFILES)" || die "nelze přečíst $ENV_DIR/env"
	case ",$profiles," in *",$1,"*) return 0 ;; esac
	return 1
}

set_profile() { # name on|off
	local out="" p old
	old="$(env_get HUB_PROFILES)"
	for p in $(printf '%s' "$old" | tr ',' ' '); do
		[ "$p" = "$1" ] || out="${out:+$out,}$p"
	done
	[ "$2" = on ] && out="${out:+$out,}$1"
	env_set HUB_PROFILES "$out"
	export COMPOSE_PROFILES
	COMPOSE_PROFILES="$(with_remote "$out")"
}

random_hex() { # bytes
	if command -v openssl >/dev/null 2>&1; then
		openssl rand -hex "$1"
	else
		head -c "$1" /dev/urandom | od -An -v -tx1 | tr -d ' \n'
		printf '\n'
	fi
}

random_base64() { head -c "$1" /dev/urandom | base64 | tr -d '\n'; printf '\n'; }

# write_secret NAME VALUE stores a secret file (0600). Empty VALUE creates the
# placeholder Compose needs for an unused secret.
write_secret() {
	(
		umask 077
		printf '%s' "$2" >"$ENV_DIR/secrets/$1.tmp"
	) || return 1
	mv "$ENV_DIR/secrets/$1.tmp" "$ENV_DIR/secrets/$1" || return 1
	chown_runtime "$ENV_DIR/secrets/$1"
}

# ensure_secret NAME VALUE keeps an existing non-empty value, so repeated
# installs keep keys, passwords and IDs.
ensure_secret() {
	[ -s "$ENV_DIR/secrets/$1" ] || write_secret "$1" "$2"
}

# adopt_files_key [DIR]: a restore by ./hub 1.2.0 knows nothing of
# secrets/files_key; the key of its backup then lies in config/.
adopt_files_key() {
	local dir="${1:-$ENV_DIR}"
	[ ! -s "$dir/secrets/files_key" ] && [ -s "$dir/config/files_key" ] || return 0
	(umask 077 && cp "$dir/config/files_key" "$dir/secrets/files_key") && chown_runtime "$dir/secrets/files_key"
}

# files_readable KEY [DATABASE_URL]: does the key file open the files stored in
# the restored database? Nothing is asked of a release from before the files, and
# nothing is demanded of a database without any.
files_readable() {
	local dir="$ENV_DIR/tmp/restore-key-$$" url_args
	grep -qs HUB_FILES_KEY_FILE "${REL_DIR:-}/compose/compose.yaml" || return 0
	url_args=()
	[ -z "${2:-}" ] || url_args=(--database-url "$2")
	# A directory, so that Docker does not make one in place of a missing key.
	{ (umask 077 && mkdir -p "$dir") && { [ ! -f "$1" ] || cp "$1" "$dir/files_key"; } &&
		chown_runtime "$dir"; } || return 1
	ops_run -v "$dir:/key:ro" -- files check --key-file /key/files_key ${url_args[@]+"${url_args[@]}"} >/dev/null
}

# Installed by root: containers run as 10001 and must still read their files.
chown_runtime() {
	if [ "$(id -u)" -eq 0 ]; then chown -R 10001:10001 "$1"; fi
}

confirm_typed() { # expected prompt
	local answer=""
	printf '%s\nPro potvrzení napište přesně "%s": ' "$2" "$1" >&2
	IFS= read -r answer || true
	[ "$answer" = "$1" ] || die "nepotvrzeno, nic se nezměnilo"
}

read_hidden() { # prompt variable
	# The local name must differ from the caller's variable, or printf -v would
	# fill this function's copy and the typed secret would be lost.
	local hidden_input=""
	# Echo goes off before the prompt appears, so fast or pasted input never shows.
	if [ -t 0 ]; then
		trap 'stty echo; exit 130' INT TERM
		stty -echo
	fi
	printf '%s' "$1" >&2
	IFS= read -r hidden_input || true
	if [ -t 0 ]; then
		stty echo
		trap - INT TERM
		printf '\n' >&2
	fi
	printf -v "$2" '%s' "$hidden_input"
}

docker_arch() {
	case "$(docker info --format '{{.Architecture}}' 2>/dev/null)" in
	aarch64 | arm64) echo arm64 ;;
	x86_64 | amd64) echo amd64 ;;
	*) echo unsupported ;;
	esac
}

sha_check() { # directory containing SHA256SUMS
	if command -v sha256sum >/dev/null 2>&1; then
		(cd "$1" && sha256sum -c SHA256SUMS >/dev/null)
	else
		(cd "$1" && shasum -a 256 -c SHA256SUMS >/dev/null)
	fi
}

sha_sum() { if command -v sha256sum >/dev/null 2>&1; then sha256sum "$@"; else shasum -a 256 "$@"; fi; }

ALL_PROFILES="demo,ha,tunnel,remote,work,mcp,panel,ops"

# For down/stop: also reach services of profiles that were switched off.
dc_all() { COMPOSE_PROFILES="$ALL_PROFILES" dc "$@"; }

sql() { dc exec -T postgres psql -v ON_ERROR_STOP=1 -U hub -d hub -Atc "$1" </dev/null; }

ops_run() { # [docker run options...] -- hubd arguments
	local opts
	opts=()
	while [ "$1" != "--" ]; do
		opts[${#opts[@]}]="$1"
		shift
	done
	shift
	dc run --rm -T --no-deps ${opts[@]+"${opts[@]}"} ops "$@" </dev/null
}

port_busy() { (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null; }

free_port() { # start
	local p="$1"
	while port_busy "$p"; do p=$((p + 1)); done
	printf '%s' "$p"
}

# Removes secrets from anything that leaves the containers as text.
# LC_ALL=C: a log may hold any byte. Also what a terminal would obey is removed.
redact() {
	LC_ALL=C sed -E \
		-e 's/(Bearer )[A-Za-z0-9._~+\/=-]+/\1[SKRYTO]/g' \
		-e 's#(postgres(ql)?://[^:/@ "]+:)[^@ "]+@#\1[SKRYTO]@#g' \
		-e 's/AGE-SECRET-KEY-1[A-Z0-9]+/[SKRYTO]/g' \
		-e 's#/(invite|approve)/[A-Za-z0-9._~-]+#/\1/[SKRYTO]#g' \
		-e 's/eyJ[A-Za-z0-9+\/=._-]{20,}/[SKRYTO]/g' \
		-e 's/hub[a-z]{0,4}_[A-Za-z0-9_-]{20,}/[SKRYTO]/g' \
		-e 's/((access_token|refresh_token|id_token|client_secret|code_verifier|code|token|password)=)[^&" ]+/\1[SKRYTO]/g' \
		-e 's/("(access_token|refresh_token|id_token|client_secret|token|password|authorization)": *")[^"]*"/\1[SKRYTO]"/g' |
		clean
}

# base_url_curl PATH: request to the private listener from the host.
local_curl() { # path [curl options...]
	local path="$1" base host port bind
	shift
	base="$HUB_BASE_URL"
	case "$base" in
	https://*)
		host="${base#https://}"
		host="${host%%[:/]*}"
		port="$HUB_PORT"
		bind="$HUB_BIND"
		case "$bind" in 0.0.0.0) bind=127.0.0.1 ;; ::) bind='[::1]' ;; *:*) bind="[$bind]" ;; esac
		set -- --resolve "$host:$port:$bind" "$@"
		[ -f "$ENV_DIR/ca/ca.crt" ] && set -- --cacert "$ENV_DIR/ca/ca.crt" "$@"
		;;
	esac
	curl -q --silent --show-error --max-time 10 --proto '=http,https' "$@" --url "$base$path"
}

# decimal VALUE: a number a container wrote, as plain decimal of sane length, or a
# failure. Nothing else may reach $(( )): bash runs commands hidden in it.
decimal() {
	case "$1" in "" | *[!0-9]*) return 1 ;; esac
	[ "${#1}" -le 12 ] || return 1
	printf '%s' "$((10#$1))"
}

# last_backup PREFIX: the last finished backup, as b_at b_file and b_left (what
# it left out); b_bad=1 when a record is damaged, b_at then comes from the other
# one or is empty. The same reader for the scheduler is in compose/backup.sh.
# shellcheck disable=SC2034 # the results are read by doctor.sh and ops.sh
last_backup() {
	local dir="$ENV_DIR/backups" s_at="" s_file="" complete=""
	b_at="" b_file="" b_left="" b_bad=""
	[ ! -f "$dir/last-backup-$1" ] || read -r b_at b_file complete b_left <"$dir/last-backup-$1" || true
	[ ! -f "$dir/last-success-$1" ] || read -r s_at s_file <"$dir/last-success-$1" || true
	[ -z "$b_at" ] || b_at="$(decimal "$b_at")" || b_bad=1
	[ -z "$s_at" ] || s_at="$(decimal "$s_at")" || b_bad=1
	# A newer last success without a newer record was written by an older release.
	if [ -z "$b_at" ] || [ "${s_at:-0}" -gt "$b_at" ]; then
		b_at="$s_at" b_file="$s_file" b_left=""
		[ ! -f "$dir/incomplete-$1" ] || b_left="$(cat "$dir/incomplete-$1" 2>/dev/null)"
	fi
	# A record that is there and says nothing usable is damaged too.
	{ [ -n "$b_at" ] && [ -n "$b_file" ]; } ||
		{ [ ! -e "$dir/last-backup-$1" ] && [ ! -e "$dir/last-success-$1" ]; } || b_bad=1
}
