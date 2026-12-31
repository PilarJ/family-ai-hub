# shellcheck shell=bash
# Local apps (MCP servers in containers). The Hub decides what runs ("hubd apps"
# renders one Compose project per app); here only fixed docker commands run.
# apps_reconcile is level triggered: every call compares what should run with
# what Docker really runs. Call it on every tick of the helper and after every
# start, update or restore of the Hub.
# Must work with macOS bash 3.2. Needs:
#   APPS_ENV      name of the environment
#   APPS_ENV_DIR  its directory (settings/host inside)
#   APPS_IMAGE    image of the Hub
# Optional: APPS_HUB_PROJECT (default familyhub-ENV), the Compose project that
# runs the services "gateway" and "egress"; APPS_USER (uid:gid of the services);
# APPS_DATA_LIMIT_MB, disk space one app may take; APPS_INTERRUPT, a file that
# asks a running install to give way.
# No file of settings/ is opened here: the api container writes there, so only
# one-off containers read it.

# What an app can make of names alone is limited as in its backup (internal/
# backup): deeper or with more entries counts as over any limit.
apps_max_depth=64
apps_max_entries=200000

apps_dir() { printf '%s/apps' "$APPS_ENV_DIR"; }
apps_user() { printf '%s' "${APPS_USER:-$(id -u):$(id -g)}"; }
apps_limit() {
	case "${APPS_DATA_LIMIT_MB:-}" in
	"" | *[!0-9]* | ??????????*) echo 1024 ;;
	*) echo "$((10#$APPS_DATA_LIMIT_MB))" ;; # "010" is ten, not octal
	esac
}

apps_hubd() { # action [flags...]
	apps_hubd_in "$@" </dev/null
}

apps_hubd_in() { # the same, passing standard input on
	docker run --rm -i --network none --read-only --cap-drop ALL --security-opt no-new-privileges \
		--user "$(apps_user)" -e "HUB_LANG=${HUB_LANG:-cs}" \
		-v "$APPS_ENV_DIR/settings/host:/host" -v "$APPS_ENV_DIR/settings/shared:/shared:ro" \
		-v "$(apps_dir):/apps" "$APPS_IMAGE" apps "$@"
}

apps_compose() { # id, compose arguments...
	local id="$1"
	shift
	docker compose -f "$(apps_dir)/$id/compose.json" "$@" </dev/null
}

apps_label() { printf 'label=cz.familyhub.env=%s' "$APPS_ENV"; }

apps_hub_container() { # service
	docker ps -q --filter "label=com.docker.compose.project=${APPS_HUB_PROJECT:-familyhub-$APPS_ENV}" \
		--filter "label=com.docker.compose.service=$1" | head -n 1
}

# The helper's own directory; the egress proxy mounts its rules.
apps_dirs() {
	local d
	d="$(apps_dir)"
	mkdir -p "$d/rules" && chmod 700 "$d" "$d/rules" || return 1
	[ -f "$d/rules/rules.json" ] || printf '{"apps":[]}' >"$d/rules/rules.json" || return 1
	[ "$(id -u)" -ne 0 ] || chown -R "$(apps_user)" "$d"
}

# The bridge program comes from the Hub image, so it follows its version.
apps_prepare() {
	local s
	# Docker would follow a link there on this computer.
	for s in settings/host settings/shared; do
		[ -d "$APPS_ENV_DIR/$s" ] && [ ! -L "$APPS_ENV_DIR/$s" ] || return 1
	done
	apps_dirs || return 1
	docker volume create "familyhub-$APPS_ENV-bridge" >/dev/null || return 1
	docker run --rm --network none --read-only --cap-drop ALL --user 0:0 \
		-v "familyhub-$APPS_ENV-bridge:/hub-bridge" --entrypoint sh "$APPS_IMAGE" \
		-c 'cp "$(command -v hubd)" /hub-bridge/hubd.new && chmod 755 /hub-bridge/hubd.new && mv /hub-bridge/hubd.new /hub-bridge/hubd' </dev/null
}

# apps_sizes VOLUME...: what each takes on the disk, as a JSON list. One that
# cannot be measured whole and in time is -1, which the planner treats as over
# the limit; it never ends the pass, so the other apps are still looked after.
# When the run as a whole runs out of time, all are -1 and "Late": once, that
# stops nothing (apps_measured).
# When the measuring itself does not run, nothing is said about any volume.
# It gives way like an install does (75).
apps_sizes() {
	local v out mounts rc=0 name="familyhub-${APPS_ENV:-}-apps-measure"
	local APPS_WATCH="" APPS_STEP_SECONDS="${APPS_MEASURE_SECONDS:-120}"
	mounts=()
	for v in "$@"; do mounts[${#mounts[@]}]="-v" && mounts[${#mounts[@]}]="$v:/m/$v:ro"; done
	if [ "$#" -eq 0 ]; then
		echo '[]'
		return
	fi
	# Left behind by a command that was killed.
	docker rm -f "$name" >/dev/null 2>&1 </dev/null || true
	# Files of the app's user are read only with this one capability.
	out="$(apps_timed docker run --rm --name "$name" --network none --read-only --cap-drop ALL --cap-add DAC_READ_SEARCH --user 0:0 \
		"${mounts[@]}" --entrypoint sh "$APPS_IMAGE" -c "depth=$apps_max_depth entries=$apps_max_entries"'
		# Any step that fails leaves the size unknown, never small. A step that
		# ran out of time says nothing about how deep or how many.
		measure() {
			deep=$({ timeout 30 find "$1" -mindepth $((depth + 1)) -maxdepth $((depth + 1)) 2>/dev/null || echo fail; } | head -n 1)
			[ "$deep" != fail ] || return 1
			[ -z "$deep" ] || { echo 1099511627776; return; }
			n=$({ timeout 30 find "$1" -maxdepth "$depth" 2>/dev/null || echo fail; } | head -n $((entries + 2)) |
				awk "\$0 == \"fail\" { f = 1 } END { print f ? \"fail\" : NR }")
			[ "$n" != fail ] && [ -n "$n" ] || return 1
			[ "$n" -le $((entries + 1)) ] || { echo 1099511627776; return; }
			full=$(timeout 30 du -sk "$1" 2>/dev/null) || return 1
			full=${full%%[!0-9]*}
			[ -n "$full" ] || return 1
			# Names cost place too, though du counts no empty file.
			echo $((full + n / 2))
		}
		cd /m && for v in *; do
			# A second try, because an app writing while it is measured fails it.
			kb=$(measure "$v") || kb=$(measure "$v") || kb=-1
			printf "{\"Name\":\"%s\",\"KB\":%s}\n" "$v" "$kb"
		done')" || rc=$?
	# Ending the client does not end its container.
	[ "$rc" = 0 ] || docker rm -f "$name" >/dev/null 2>&1 </dev/null || true
	case "$rc" in
	0) ;;
	75) return 75 ;;
	124) out="$(apps_late "$@")" ;;
	*) out="" ;;
	esac
	printf '[%s]' "$(printf '%s' "$out" | paste -sd, -)"
}

apps_late() { printf '{"Name":"%s","KB":-1,"Late":true}\n' "$@"; }

# apps_measured is apps_sizes for a pass: what the planner could not measure
# before is left out, and what APPS_CACHE holds is not measured again. Each app
# (its volumes differ in the last part of the name) has a run and a time of its
# own, and the least recently measured goes first. No run starts that could not
# end within the time of the pass; what is left over goes first next time.
apps_measured() { # volume...
	local v new="" known="" out key keys mine began=$SECONDS ran=0
	for v in "$@"; do
		! grep -qxF -- "$v" "$(apps_dir)/unmeasured" 2>/dev/null || continue
		if [ -n "${APPS_CACHE:-}" ] && out="$(grep -F -- "{\"Name\":\"$v\"," "$APPS_CACHE" 2>/dev/null)"; then
			known="$known$out"$'\n'
		else
			new="$new$v"$'\n'
		fi
	done
	keys="$(printf '%s' "$new" | sed 's/-[^-]*$//' | awk -v order="$(apps_dir)/measure-order" '
		BEGIN { while ((getline line < order) > 0) at[line] = ++n }
		!seen[$0]++ { print (($0 in at) ? at[$0] : 0), NR, $0 }' | sort -k1,1n -k2,2n | awk '{ print $3 }')" || return 1
	for key in $keys; do
		mine="$(printf '%s' "$new" | awk -v key="$key" '{ k = $0; sub(/-[^-]*$/, "", k) } k == key')" || return 1
		if [ "$ran" = 1 ] &&
			[ $((SECONDS - began + ${APPS_MEASURE_SECONDS:-120})) -gt "${APPS_MEASURE_PASS_SECONDS:-600}" ]; then
			# shellcheck disable=SC2086 # names of volumes are separate words
			out="$(apps_late $mine)"
		else
			! apps_interrupted "" || return 75
			# shellcheck disable=SC2086
			out="$(apps_sizes $mine)" || return $?
			ran=1
			out="${out#\[}"
			out="$(apps_count_late "$key" "${out%]}")" || return 1
		fi
		out="$(printf '%s' "$out" | sed 's/},{/}\n{/g')"
		[ -n "$out" ] || continue
		[ -z "${APPS_CACHE:-}" ] || printf '%s\n' "$out" >>"$APPS_CACHE" || return 1
		known="$known$out"$'\n'
	done
	printf '[%s]' "$(printf '%s' "$known" | paste -sd, -)"
}

# apps_count_late APP SIZES prints SIZES as the planner is to see them: the
# second time in a row the app runs out of time, it cannot be measured. The
# first time is a file beside the helper's other memory, out of reach of the
# containers; whatever is there counts, and so does a failure to write it.
apps_count_late() {
	local dir order mark
	dir="$(apps_dir)/late" order="$(apps_dir)/measure-order" mark="$(apps_dir)/late/$1"
	{ grep -vxF -- "$1" "$order" 2>/dev/null || true; printf '%s\n' "$1"; } >"$order.new" &&
		mv -f "$order.new" "$order" || return 1
	case "$2" in
	*'"Late":true'*)
		if [ ! -e "$mark" ] && [ ! -L "$mark" ] && { mkdir -p "$dir" && : >"$mark"; } 2>/dev/null; then
			warn "velikost dat aplikace ($1) se nepodařilo změřit včas; zatím běží dál, příště se změří znovu"
			printf '%s' "$2"
		else
			warn "velikost dat aplikace ($1) se podruhé po sobě nepodařilo změřit včas: aplikace se zastaví (docs/mcp-servers.md)"
			printf '%s' "$2" | sed 's/,"Late":true//g'
		fi
		return
		;;
	'' | *'"KB":-1'*) ;;
	*) rm -rf "$mark" ;;
	esac
	printf '%s' "$2"
}

apps_inspect() { # kind, ids...
	local kind="$1"
	shift
	if [ "$#" -eq 0 ]; then
		echo '[]'
		return
	fi
	docker "$kind" inspect "$@" </dev/null
}

# What Docker really runs, as one document on standard output. Any failure ends
# the pass: nothing is assumed. It goes from here straight to hubd, never to a
# file: it holds the environment of the containers.
apps_observe() { # [quick]: without measuring the volumes
	local boxes hub nets vols gateway egress part
	boxes="$(docker ps -aq --no-trunc --filter "$(apps_label)")" || return 1
	gateway="$(apps_hub_container gateway)" || return 1
	egress="$(apps_hub_container egress)" || return 1
	nets="$(docker network ls -q --filter "$(apps_label)")" || return 1
	vols="$(docker volume ls -q --filter "$(apps_label)")" || return 1
	# shellcheck disable=SC2086 # ids are separate words
	{
		part="$(apps_inspect container $boxes)" || return 1
		printf '{"containers":%s,' "$part"
		hub="$(apps_inspect container $gateway $egress)" || return 1
		printf '"hub":%s,' "$hub"
		part="$(apps_inspect network $nets)" || return 1
		printf '"networks":%s,' "$part"
		part="$(apps_inspect volume $vols)" || return 1
		printf '"volumes":%s,' "$part"
		# Every network, ours or not: the proxy keeps the home network apart.
		part="$(docker network ls -q)" || return 1
		part="$(apps_inspect network $part)" || return 1
		printf '"allNetworks":%s,' "$part"
		part='[]'
		[ "${1:-}" = quick ] || part="$(apps_measured $vols)" || return $?
		printf '"sizes":%s}' "$part"
	}
}

# The marker keeps the volume non-empty: Docker gives an empty one the owner of
# the directory in the image (usually root) when it is first mounted.
apps_volume() { # name, owner uid:gid, app id
	docker volume create --label "cz.familyhub.env=$APPS_ENV" --label "cz.familyhub.app=$3" "$1" >/dev/null || return 1
	docker run --rm --network none --read-only --cap-drop ALL --cap-add CHOWN --cap-add DAC_OVERRIDE --user 0:0 \
		-v "$1:/v" --entrypoint sh "$APPS_IMAGE" -c 'touch /v/.familyhub && chown -R "$1" /v' sh "$2" </dev/null
}

# The value of "key=..." in the answer of "hubd apps render".
apps_value() { printf '%s\n' "$1" | sed -n "s/^$2=//p"; }

apps_interrupt() { printf '%s' "${APPS_INTERRUPT:-$(apps_dir)/interrupt}"; }

# What APPS_YIELD says gives way to a waiting command of ./hub, an install also
# to the part switched off meanwhile. A command that only asks installs and
# measuring to give way (a backup) says so in the file.
apps_interrupted() { # "due" when it is time to ask about the switch
	local rc=0 asked
	[ -n "${APPS_YIELD:-}" ] || return 1
	if [ -e "$(apps_interrupt)" ]; then
		asked="$(cat "$(apps_interrupt)" 2>/dev/null)" || asked=""
		[ "$asked" = install ] && [ "$APPS_YIELD" = backup ] || return 0
	fi
	[ "$APPS_YIELD" = install ] && [ -n "$1" ] &&
		command -v mcp_wanted >/dev/null 2>&1 || return 1
	mcp_wanted >/dev/null 2>&1 || rc=$?
	# Off, or nobody can tell: an install waits for a later pass.
	[ "$rc" != 0 ]
}

# The volume of installed code has the limit of the app's data, judged by the
# planner's rule. No verdict is a verdict against it.
apps_code_over() { # volume
	local limit verdict sizes APPS_MEASURE_SECONDS="${APPS_MEASURE_SECONDS:-600}"
	limit="$(apps_limit)"
	[ "$limit" -gt 0 ] || return 1
	sizes="$(apps_sizes "$1")" || return $?
	verdict="$(printf '%s' "$sizes" | apps_hubd_in over --data-limit-mb "$limit")" || verdict=""
	case "$verdict" in
	ok) return 1 ;;
	over) echo "Instalace zabrala víc místa, než aplikace smí ($limit MB)." ;;
	*) echo "Místo, které instalace zabrala, nelze ověřit proti limitu $limit MB: velikost nejde změřit." ;;
	esac
}

apps_kill() { # pid
	local n=0
	kill "$1" 2>/dev/null || true
	while kill -0 "$1" 2>/dev/null && [ "$n" -lt 10 ]; do sleep 1 && n=$((n + 1)); done
	kill -9 "$1" 2>/dev/null || true
	wait "$1" 2>/dev/null || true
}

# apps_timed runs a docker command that may take long, without the standard
# input. It ends it after APPS_STEP_SECONDS (124), when the volume in APPS_WATCH
# outgrows the limit (124), with APPS_DISK when the disk of Docker runs full
# (124), or when it is to give way (75).
apps_timed() { # command...
	local pid due rc limit="${APPS_STEP_SECONDS:-900}" every="${APPS_CHECK_SECONDS:-15}" start=$SECONDS looked=$SECONDS
	# APPS_SILENT drops only what the command prints, not what is said here.
	if [ -n "${APPS_SILENT:-}" ]; then exec 5>/dev/null; else exec 5>&1; fi
	local APPS_SILENT=""
	if [ -n "${APPS_ANONYMOUS:-}" ]; then
		# As a prefix of the command, so that the process stays the one to end.
		DOCKER_CONFIG="$APPS_ANONYMOUS" DOCKER_CONTEXT="$APPS_CONTEXT" DOCKER_AUTH_CONFIG="" "$@" </dev/null >&5 5>&- &
	else
		"$@" </dev/null >&5 5>&- &
	fi
	pid=$!
	exec 5>&-
	while kill -0 "$pid" 2>/dev/null; do
		sleep 1
		# By the clock: asking and measuring take time themselves.
		due=""
		[ $((SECONDS - looked)) -lt "$every" ] || due=due
		if apps_interrupted "$due"; then
			apps_kill "$pid"
			return 75
		fi
		if [ $((SECONDS - start)) -ge "$limit" ]; then
			echo "Trvalo to déle než povolených $limit sekund."
		else
			[ -n "$due" ] || continue
			looked=$SECONDS rc=1
			[ -z "${APPS_WATCH:-}" ] || { rc=0 && apps_code_over "$APPS_WATCH"; } || rc=$?
			[ -z "${APPS_DISK:-}" ] || ! apps_disk_low || rc=0
			[ "$rc" != 1 ] || continue
			if [ "$rc" = 75 ]; then
				apps_kill "$pid"
				return 75
			fi
		fi
		apps_kill "$pid"
		return 124
	done
	wait "$pid"
}

# apps_anonymous writes a Docker configuration that signs in nowhere and still
# finds the contexts: an app is chosen by the Hub, so its image must not be
# fetched with what this computer's user is signed in to. The made-up entry
# keeps Docker from looking for a keychain by itself.
apps_anonymous() { # directory
	local real="${DOCKER_CONFIG:-$HOME/.docker}"
	mkdir -p "$1" && chmod 700 "$1" || return 1
	printf '{"auths":{"registry.invalid":{}}}\n' >"$1/config.json" || return 1
	rm -f "$1/contexts" || return 1
	[ ! -d "$real/contexts" ] || ln -s "$real/contexts" "$1/contexts"
}

# Images come from these registries, or from one the owner named on this
# computer (./hub apps allow-registry), which the web containers cannot write.
# Docker on this computer fetches the image, so the Hub must not choose where.
apps_registry_allowed() { # reference
	case "$1" in
	docker.io/* | ghcr.io/* | quay.io/* | mcr.microsoft.com/* | registry.k8s.io/* | gcr.io/*) return 0 ;;
	*/*) grep -qxF -- "${1%%/*}" "$(apps_dir)/allowed-registries" 2>/dev/null ;;
	*) return 1 ;;
	esac
}

# apps_disk_low succeeds when the disk where Docker keeps its data has less free
# than the reserve, or nobody can tell. Asked from a container: its root is there.
apps_disk_low() {
	local free reserve="${APPS_FREE_RESERVE_MB:-5120}"
	case "$reserve" in "" | *[!0-9]* | ??????????*) reserve=5120 ;; esac
	reserve=$((10#$reserve))
	free="$(docker run --rm --network none --read-only --cap-drop ALL --entrypoint df "$APPS_IMAGE" -Pk / </dev/null | awk 'NR == 2 { print $4 }')" || free=""
	case "$free" in
	"" | *[!0-9]*) ;;
	*) [ "$free" -lt $((reserve * 1024)) ] || return 1 ;;
	esac
	echo "Na disku Dockeru není dost volného místa (rezerva $reserve MB), nebo ho nejde zjistit."
}

# apps_unpacked_bytes: what an image takes on the disk, the larger of what a
# container made of it has as its file system and what the image store says.
# The container is never started. Nothing the author of the image wrote about
# its sizes counts. Without both figures there is none (1); interrupted is 75.
apps_unpacked_bytes() { # reference
	local name="familyhub-$APPS_ENV-apps-size" root="" image n declared rc=0 APPS_DISK=1
	# Making a container fills a volume for every declared path: only /data may
	# be declared (as when rendering), and a tmpfs takes its place.
	declared="$(docker image inspect -f '{{json .Config.Volumes}}' "$1" </dev/null)" || declared=""
	case "$declared" in
	null | "{}" | '{"/data":{}}') ;;
	*)
		echo "Obraz chce vlastní svazek mimo /data, nebo to nejde zjistit." >&2
		return 1
		;;
	esac
	docker rm -f -v "$name" >/dev/null 2>&1 </dev/null || true
	# The command is never run; an image without one could not be created.
	APPS_SILENT=1 apps_timed docker create --name "$name" --label "cz.familyhub.env=$APPS_ENV" --pull never --network none \
		--tmpfs /data --entrypoint /never-started "$1" || rc=$?
	if [ "$rc" = 0 ]; then
		root="$(docker inspect --size -f '{{.SizeRootFs}}' "$name" </dev/null)" || root=""
	fi
	docker rm -f -v "$name" >/dev/null 2>&1 </dev/null || true
	[ "$rc" != 75 ] || return 75
	image="$(docker image inspect -f '{{.Size}}' "$1" </dev/null)" || image=""
	for n in "$root" "$image"; do
		case "$n" in "" | *[!0-9]* | ???????????????????*) return 1 ;; esac
	done
	[ "$root" -ge "$image" ] || root="$image"
	echo "$root"
}

# apps_left_over removes what a command that was killed left of its helpers.
apps_left_over() {
	local x list
	list="$(docker ps -aq --filter "$(apps_label)" --filter "name=familyhub-$APPS_ENV-apps-" </dev/null)" || return 0
	for x in $list; do
		docker rm -f -v "$x" >/dev/null </dev/null || true
	done
}

# apps_pull reads the tag once: it asks the registry which image it means and how
# large it is, pulls exactly that digest and leaves it in APPS_PULLED. What was
# not here before is noted, to be removed once unused.
apps_pull() { # reference
	local before got limit arch raw answer digest repo size rc=0
	local APPS_ANONYMOUS="" APPS_CONTEXT="" APPS_DISK=""
	apps_registry_allowed "$1" || {
		echo "Obrazy se stahují jen z docker.io, ghcr.io, quay.io, mcr.microsoft.com, registry.k8s.io a gcr.io. Jiný registr povolte na tomto počítači: ./hub apps allow-registry HOST, potom aplikaci v Nastavení uložte znovu."
		return 1
	}
	before="$(docker image ls -q --no-trunc </dev/null)" || return 1
	APPS_CONTEXT="$(docker context show </dev/null)" || return 1
	arch="$(docker version -f '{{.Server.Arch}}' </dev/null)" || return 1
	apps_anonymous "$(apps_dir)/docker-anonymous" || return 1
	APPS_ANONYMOUS="$(apps_dir)/docker-anonymous"
	raw="$(apps_timed docker manifest inspect -v "$1" 2>/dev/null)" || rc=$?
	[ "$rc" != 75 ] || return 75
	[ "$rc" = 0 ] || raw=""
	limit="$(apps_limit)"
	answer="$(printf '%s' "$raw" | apps_hubd_in image-pick --arch "$arch" --data-limit-mb "$limit")" || answer=""
	case "$answer" in
	"ok sha256:"*) digest="${answer#ok }" ;;
	foreign)
		echo "Obraz má části, které by se stahovaly z jiných adres, než je jeho registr. Takový obraz Hub nestahuje."
		return 1
		;;
	over)
		echo "Obraz je větší, než aplikace smí ($limit MB stlačených dat)."
		return 1
		;;
	*)
		echo "Registr neřekl, který obraz to je a jak je velký, proto se nestahuje."
		return 1
		;;
	esac
	case "${digest#sha256:}" in "" | *[!0-9a-f]*) return 1 ;; esac
	repo="${1%@*}"
	case "${repo##*/}" in *:*) repo="${repo%:*}" ;; esac
	APPS_PULLED="$repo@$digest"
	! apps_disk_low || return 1
	APPS_DISK=1
	APPS_SILENT=1 apps_timed docker pull -q "$APPS_PULLED" || return $?
	APPS_ANONYMOUS="" APPS_DISK=""
	got="$(docker image inspect -f '{{.Id}}' "$APPS_PULLED" </dev/null)" || return 1
	# Noted before it is measured: whatever happens then, it is not lost track of.
	printf '%s\n' "$before" | grep -qxF -- "$got" || printf '%s %s\n' "$got" "$APPS_PULLED" >>"$(apps_dir)/pulled"
	# Unpacked it is larger than the registry says; this is what it really takes.
	[ "$limit" -gt 0 ] || return 0
	size="$(apps_unpacked_bytes "$APPS_PULLED")" || rc=$?
	[ "$rc" != 75 ] || return 75
	if [ "$rc" != 0 ] || [ "$size" -gt $((limit * 1048576)) ]; then
		echo "Rozbalený obraz zabírá víc, než aplikace smí ($limit MB), nebo to nejde zjistit."
		printf '%s\n' "$before" | grep -qxF -- "$got" || docker image rm "$APPS_PULLED" >/dev/null </dev/null || true
		return 1
	fi
}

# apps_images_clean removes images of apps that are no longer used: only those
# apps_pull noted, only under the name it pulled, never by force.
apps_images_clean() {
	local file id ref keep="" users
	file="$(apps_dir)/pulled"
	[ -s "$file" ] || return 0
	while read -r id ref <&4; do
		# The name means another image now: it is no longer ours to remove.
		[ "$(docker image inspect -f '{{.Id}}' "$ref" 2>/dev/null </dev/null)" = "$id" ] || continue
		# Asked again right before: the name may have been given away meanwhile.
		if users="$(docker ps -aq --filter "ancestor=$id" </dev/null)" && [ -z "$users" ] &&
			[ "$(docker image inspect -f '{{.Id}}' "$ref" 2>/dev/null </dev/null)" = "$id" ] &&
			docker image rm "$ref" >/dev/null 2>&1 </dev/null; then
			continue
		fi
		keep="$keep$id $ref"$'\n'
	done 4<"$file"
	printf '%s' "$keep" >"$file"
}

# apps_steps runs inside apps_install: any failure is reported with its output.
# It only prepares; starting is a step of its own.
apps_steps() { # id, slug, kind, reference
	local id="$1" kind="$3" ref="$4" d out project user egress code lock APPS_PULLED=""
	d="$(apps_dir)/$id"
	case "$kind" in
	image | http)
		case "$ref" in
		sha256:*)
			grep -qxF -- "$ref" "$(apps_dir)/allowed-local" 2>/dev/null || {
				echo "Obraz, který je jen na tomto počítači, musíte nejdřív povolit: ./hub apps allow-local $ref, potom aplikaci v Nastavení uložte znovu."
				return 1
			}
			;;
		*) apps_pull "$ref" || return $? ;;
		esac
		docker image inspect "${APPS_PULLED:-$ref}" >"$d/inspect.json" || return 1
		;;
	esac
	if [ -f "$d/inspect.json" ]; then
		out="$(apps_hubd_in render --env "$APPS_ENV" --id "$id" --hub-image "$APPS_IMAGE" --inspect - <"$d/inspect.json")" || return 1
	else
		out="$(apps_hubd render --env "$APPS_ENV" --id "$id" --hub-image "$APPS_IMAGE")" || return 1
	fi
	project="$(apps_value "$out" project)"
	user="$(apps_value "$out" user)"
	apps_volume "$(apps_value "$out" data)" "$user" "$id" || return 1
	rm -f "$d/lock"
	if [ "$(apps_value "$out" install)" = yes ]; then
		# A new install starts from empty code.
		code="$(apps_value "$out" code)"
		docker volume rm -f "$code" >/dev/null || return 1
		apps_volume "$code" "$user" "$id" || return 1
		apps_timed docker compose -f "$d/compose.json" --profile install create install || return $?
		egress="$(apps_hub_container egress)"
		[ -n "$egress" ] && docker network connect --alias egress "$project" "$egress" </dev/null || return 1
		APPS_WATCH="$code"
		apps_timed docker compose -f "$d/compose.json" --profile install run --rm -T install || return $?
		APPS_WATCH=""
		local over=0
		apps_code_over "$code" || over=$?
		[ "$over" != 75 ] || return 75
		[ "$over" = 1 ] || return 1
		apps_compose "$id" --profile install rm -f -s install || return 1
		docker network disconnect "$project" "$egress" </dev/null || return 1
		apps_hubd "done" --id "$id" || return 1
		lock=package-lock.json
		[ "$kind" != pypi ] || lock=report.json
		docker run --rm --network none --read-only --cap-drop ALL --user "$user" -v "$code:/code:ro" \
			--entrypoint cat "$APPS_IMAGE" "/code/$lock" </dev/null >"$d/lock" || return 1
	fi
	apps_compose "$id" create app || return 1
	if [ -f "$d/lock" ]; then
		apps_hubd_in ready --id "$id" --lock - <"$d/lock"
	else
		apps_hubd ready --id "$id"
	fi
}

apps_install() { # id, slug, kind, reference
	local id="$1" d rc=0 x
	local APPS_WATCH="" APPS_YIELD=install
	d="$(apps_dir)/$id"
	mkdir -p "$d" && chmod 700 "$d" || return 1
	apps_steps "$@" >"$d/log" 2>&1 || rc=$?
	[ "$rc" != 0 ] || return 0
	[ ! -f "$d/compose.json" ] || apps_compose "$id" --profile install rm -f -s >/dev/null 2>&1 || true
	# A step that was cut off may have left its one-off container.
	case "$rc" in
	75 | 124)
		for x in $(docker ps -aq --filter "$(apps_label)" --filter "label=cz.familyhub.app=$id" </dev/null); do
			docker rm -f "$x" >/dev/null </dev/null || true
		done
		;;
	esac
	# Interrupted is not failed: it is installed by a later pass.
	[ "$rc" != 75 ] || return 75
	apps_hubd_in failed --id "$id" --error-file - <"$d/log"
}

# A start counts only when the container is still the first one after a moment:
# otherwise it is stopped and not tried again until the owner asks.
apps_start() { # id, container
	local d
	d="$(apps_dir)/$1"
	mkdir -p "$d" || return 1
	if docker start "$2" </dev/null >"$d/log" 2>&1; then
		sleep 3
		[ "$(docker inspect -f '{{.State.Running}} {{.State.Restarting}} {{.RestartCount}}' "$2")" != "true false 0" ] || return 0
		docker logs --tail 20 "$2" >"$d/log" 2>&1 || true
	fi
	docker stop -t 2 "$2" </dev/null >/dev/null || return 1
	apps_hubd_in failed --id "$1" --error-file - <"$d/log"
}

# apps_pass runs one plan. It succeeds when there was nothing to do. A quick
# one only stops, removes and withdraws (the plan also writes the egress rules):
# measuring takes time and nothing requested to end waits for it.
apps_pass() { # [quick]
	local seen plan verb a b c d unattached=" " limit
	limit="$(apps_limit)"
	[ "${1:-}" != quick ] || limit=0
	local rc=0
	seen="$(apps_observe "${1:-}")" || rc=$?
	[ "$rc" != 75 ] || return 3
	[ "$rc" = 0 ] || return 2
	plan="$(printf '%s' "$seen" | apps_hubd_in plan --env "$APPS_ENV" --data-limit-mb "$limit")" || return 2
	[ -n "$plan" ] || return 0
	while read -r verb a b c d <&3; do
		case "${1:-} $verb" in "quick install" | "quick attach" | "quick start") continue ;; esac
		case "$verb" in
		stop) docker stop -t 5 "$a" >/dev/null ;;
		rm) docker rm -f -v "$a" >/dev/null ;;
		disconnect) docker network disconnect -f "$a" "$b" >/dev/null ;;
		rmnet) docker network rm "$a" >/dev/null ;;
		rmvol) docker volume rm -f "$a" >/dev/null ;;
		install)
			rc=0
			apps_install "$a" "$b" "$c" "$d" || rc=$?
			[ "$rc" != 75 ] || return 3
			# Its code volume is new: what was measured of the app is old.
			if [ -n "${APPS_CACHE:-}" ] && [ -f "$APPS_CACHE" ]; then
				grep -vF -- "-${a%%-*}-" "$APPS_CACHE" >"$APPS_CACHE.new" || true
				mv -f "$APPS_CACHE.new" "$APPS_CACHE"
			fi
			[ "$rc" = 0 ]
			;;
		attach) # app container, container of the Hub, network, alias
			if ! docker network connect --alias "$d" "$c" "$b" >/dev/null; then
				unattached="$unattached$a "
				docker stop -t 5 "$a" >/dev/null
			fi
			;;
		start) # id, slug, app container
			case "$unattached" in *" $c "*) ;; *) apps_start "$a" "$c" ;; esac
			;;
		*) false ;;
		esac </dev/null || warn "místní aplikace: krok $verb $a se nezdařil"
	done 3<<PLAN
$plan
PLAN
	return 1
}

apps_reconcile() {
	local result APPS_CACHE APPS_YIELD=pass
	# Nothing was ever asked for.
	[ -e "$APPS_ENV_DIR/settings/host/apps.json" ] || [ -L "$APPS_ENV_DIR/settings/host/apps.json" ] ||
		[ -f "$(apps_dir)/accepted.json" ] || return 0
	apps_prepare || return 1
	apps_left_over
	APPS_CACHE="$(apps_dir)/sizes.cache"
	rm -f "$APPS_CACHE"
	result=0
	apps_pass quick || result=$?
	[ "$result" -le 1 ] || return 1
	# An install and the start after it are two passes.
	for _ in 1 2 3; do
		result=0
		apps_pass || result=$?
		[ "$result" -ne 3 ] || { warn "práce s místními aplikacemi byla přerušena" && return 0; }
		[ "$result" -ne 0 ] || break
		[ "$result" -eq 1 ] || return 1
	done
	[ "$result" -ne 0 ] || apps_images_clean || warn "nepoužité obrazy aplikací se nepodařilo odstranit"
	local seen rc=0
	seen="$(apps_observe)" || rc=$?
	[ "$rc" != 75 ] || { warn "práce s místními aplikacemi byla přerušena" && return 0; }
	[ "$rc" = 0 ] || return 1
	printf '%s' "$seen" | apps_hubd_in report --env "$APPS_ENV" --data-limit-mb "$(apps_limit)"
}

# apps_halt stops every app of this environment. Stopped by hand, Docker does
# not start them again; the next reconcile does, if they should run.
apps_halt() {
	local x list
	list="$(docker ps -q --filter "$(apps_label)")" || return 1
	for x in $list; do
		docker stop -t 10 "$x" >/dev/null || return 1
	done
}

# apps_down removes containers and networks; the volumes stay.
apps_down() {
	local x h list
	list="$(docker ps -aq --filter "$(apps_label)")" || return 1
	for x in $list; do
		docker rm -f -v "$x" >/dev/null || return 1
	done
	list="$(docker network ls -q --filter "$(apps_label)")" || return 1
	for x in $list; do
		for h in $(apps_hub_container gateway) $(apps_hub_container egress); do
			docker network disconnect -f "$x" "$h" >/dev/null 2>&1 || true
		done
		docker network rm "$x" >/dev/null || return 1
	done
}

# apps_uninstall removes every app of this environment with its data, found by
# label: never by a name another environment could share.
apps_uninstall() {
	local x list
	apps_down || return 1
	list="$(docker volume ls -q --filter "$(apps_label)")" || return 1
	for x in $list; do
		docker volume rm -f "$x" >/dev/null || return 1
	done
	docker volume rm -f "familyhub-$APPS_ENV-bridge" >/dev/null || return 1
	apps_images_clean || true
	rm -rf "$(apps_dir)"
}
