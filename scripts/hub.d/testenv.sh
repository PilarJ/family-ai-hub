# shellcheck shell=bash
# Library for scripts/acceptance.sh and scripts/benchmark.sh: disposable
# environments that cannot touch the user's installations. Source it, then:
#
#   testenv_new [PREFIX]      install a demo environment PREFIX-xxxxxxxx on a free
#                             port; sets TEST_ENV, TEST_URL, TEST_ENV_DIR
#   testenv_use NAME          switch the TEST_* variables to an earlier one
#   testenv_hub ARGS...       ./hub ARGS against TEST_ENV
#   testenv_dc ARGS...        docker compose of TEST_ENV
#   testenv_sql SQL           psql (schema owner) in TEST_ENV
#   testenv_services NAME     services switched on in environment NAME
#   testenv_destroy NAME      remove containers, volumes, networks and files
#
#   testenv_stop              stop every service of every environment created
#   logs_start DIR PREFIX     follow the logs of every service container of the
#                             environments PREFIX-* from their start, so that
#                             nothing is lost when a container is removed
#   logs_stop                 end the collection; call testenv_stop first
#   logs_gaps                 print what was not collected (nothing = complete)
#   check_required FILE       stdin "ID|name" lines; print those that FILE, a
#                             results file, does not report as passed
#
#   test_binaries DIR         hubtest and hubd for this host into DIR
#   test_tools DIR            image with hubtest for containers; then tools_run
#   build_info                sets BUILD_VERSION, BUILD_REVISION, BUILD_TIME
#
# A release bundle (no go.mod) is tested with what it carries: the binaries in
# bin/ and its own familyhub:VERSION image. Nothing is built from it.
#
# Every environment created is destroyed on exit (also on error or Ctrl-C),
# unless HUB_KEEP_TESTENV=1. Set HUB_HOME beforehand to keep them elsewhere;
# by default they live in a hidden subdirectory ./hub never auto-selects.
# shellcheck disable=SC2034 # these variables are read by the sourcing scripts


HUB_ROOT="${HUB_ROOT:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)}"
ROOT="$HUB_ROOT"
# shellcheck source=common.sh
. "$HUB_ROOT/scripts/hub.d/common.sh"

# A disposable installation never registers the update helper with this
# computer's launchd or systemd.
export HUB_NO_UPDATE_AGENT=1
# The suites expect Czech messages.
export HUB_LANG=cs
TEST_HUB_HOME="$HUB_HOME/.testenvs"
TESTENVS=""

testenv_use() {
	TEST_ENV="$1"
	TEST_ENV_DIR="$TEST_HUB_HOME/$1"
	TEST_URL="$(ENV_DIR="$TEST_ENV_DIR" env_get HUB_BASE_URL)"
}

testenv_new() {
	local name port
	name="${1:-test}-$(random_hex 4)"
	valid_env_name "$name" || die "neplatný prefix testovacího prostředí"
	port="$(free_port $((20000 + RANDOM % 20000)))"
	TESTENVS="$TESTENVS $name"
	# A caller with an exit trap of its own removes the environments there.
	if [ -z "$(trap -p EXIT)" ]; then
		trap testenv_cleanup EXIT
		trap 'exit 130' INT TERM
	fi
	HUB_HOME="$TEST_HUB_HOME" "$HUB_ROOT/hub" install --demo --env "$name" --port "$port" >&2 || return 1
	testenv_use "$name"
}

testenv_hub() { HUB_HOME="$TEST_HUB_HOME" "$HUB_ROOT/hub" "$@" --env "$TEST_ENV"; }

testenv_dc() {
	(
		ENV_NAME="$TEST_ENV"
		ENV_DIR="$TEST_ENV_DIR"
		load_env
		dc "$@"
	)
}

# The services Compose has switched on in environment NAME, running or not.
testenv_services() {
	(testenv_use "$1" && testenv_dc config --services)
}

testenv_sql() { testenv_dc exec -T postgres psql -v ON_ERROR_STOP=1 -U hub -d hub -Atc "$1" </dev/null; }

testenv_destroy() {
	(
		ENV_NAME="$1"
		ENV_DIR="$TEST_HUB_HOME/$1"
		[ -d "$ENV_DIR" ] || exit 0
		down=0
		if [ -f "$ENV_DIR/env" ]; then
			load_env
			dc_all down --volumes --remove-orphans >/dev/null 2>&1 || down=1
		fi
		# Also an installation that got no further than its reservation.
		[ "$down" = 0 ] && release_project ||
			warn "uklidit ručně: docker compose -p familyhub-$1 down -v; docker volume rm $(owner_volume)"
		rm -rf "$ENV_DIR"
	)
}

testenv_cleanup() {
	[ "${HUB_KEEP_TESTENV:-}" != 1 ] || return 0
	local name
	for name in $TESTENVS; do testenv_destroy "$name"; done
	TESTENVS=""
}

testenv_stop() {
	local name rc=0
	for name in $TESTENVS; do
		(
			ENV_NAME="$name"
			ENV_DIR="$TEST_HUB_HOME/$name"
			[ -f "$ENV_DIR/env" ] || exit 0
			load_env
			dc_all stop >/dev/null 2>&1
		) || rc=1
	done
	return "$rc"
}

# ---- complete logs ----
# One-off "compose run" containers are not services (their output goes to the
# caller and may hold freshly issued tokens) and are skipped, unless the test
# named them itself familyhub-dev-*.

LOGS_RAW=""
LOGS_PROJECTS=""
LOGS_EVENTS_PID=""
LOGS_FOLLOW_PID=""

logs_start() {
	LOGS_RAW="$1"
	LOGS_PROJECTS="familyhub-$2-"
	mkdir -p "$LOGS_RAW" && mkfifo "$LOGS_RAW/events" || return 1
	docker events --filter type=container --filter event=start \
		--format '{{.Actor.ID}}|{{index .Actor.Attributes "com.docker.compose.project"}}|{{index .Actor.Attributes "com.docker.compose.service"}}|{{index .Actor.Attributes "com.docker.compose.oneoff"}}|{{index .Actor.Attributes "name"}}' \
		>"$LOGS_RAW/events" 2>"$LOGS_RAW/events.err" &
	LOGS_EVENTS_PID=$!
	(
		n=0
		while IFS='|' read -r id project service oneoff name; do
			case "$project" in "$LOGS_PROJECTS"*) ;; *) continue ;; esac
			if [ "$oneoff" = True ]; then
				# Compose names its own one-off containers PROJECT-SERVICE-run-ID.
				case "$name" in "$project"-*) continue ;; familyhub-dev-*) ;; *) continue ;; esac
			fi
			n=$((n + 1))
			f="$LOGS_RAW/$project.$service.$n"
			echo "$id" >"$f.id"
			(
				docker logs -f --timestamps "$id" >"$f.log" 2>&1 &
				echo $! >"$f.pid"
				wait $!
				echo $? >"$f.rc"
			) &
		done
		wait
	) <"$LOGS_RAW/events" &
	LOGS_FOLLOW_PID=$!
	sleep 1 # let the daemon subscribe before the first container starts
}

logs_stop() {
	local i=0 f
	[ -n "$LOGS_EVENTS_PID" ] || return 0
	sleep 2 # start events still on the way
	kill -0 "$LOGS_EVENTS_PID" 2>/dev/null || echo "sledování kontejnerů skončilo předčasně" >"$LOGS_RAW/broken"
	kill "$LOGS_EVENTS_PID" 2>/dev/null
	LOGS_EVENTS_PID=""
	# Followers end by themselves once their containers stop.
	while [ "$i" -lt 60 ] && kill -0 "$LOGS_FOLLOW_PID" 2>/dev/null; do
		sleep 1
		i=$((i + 1))
	done
	if kill -0 "$LOGS_FOLLOW_PID" 2>/dev/null; then
		for f in "$LOGS_RAW"/*.pid; do kill "$(cat "$f")" 2>/dev/null; done
	fi
	wait "$LOGS_FOLLOW_PID" 2>/dev/null
}

# logs_gaps has to run before the containers are removed.
logs_gaps() {
	local f id name n=0
	[ ! -f "$LOGS_RAW/broken" ] || cat "$LOGS_RAW/broken"
	[ ! -s "$LOGS_RAW/events.err" ] || echo "sledování kontejnerů hlásilo chybu: $(head -n 1 "$LOGS_RAW/events.err")"
	for f in "$LOGS_RAW"/*.id; do
		[ -f "$f" ] || continue
		n=$((n + 1))
		f="${f%.id}"
		[ "$(cat "$f.rc" 2>/dev/null)" = 0 ] || echo "log ${f##*/} se nesebral celý"
	done
	[ "$n" -gt 0 ] || echo "nebyl sebrán žádný log"
	for name in $TESTENVS; do
		for id in $(docker ps -aq --no-trunc --filter "label=com.docker.compose.project=familyhub-$name" \
			--filter "label=com.docker.compose.oneoff=False"); do
			# A container that was only created never wrote anything.
			[ "$(docker inspect --format '{{.State.StartedAt}}' "$id")" != 0001-01-01T00:00:00Z ] || continue
			# No pipe: with pipefail, grep -q closing it early would look like a miss.
			grep -qx "$id" "$LOGS_RAW"/*.id 2>/dev/null ||
				echo "chybí log kontejneru $(docker inspect --format '{{.Name}}' "$id")"
		done
	done
}

# logs_missing DIR PROJECT SERVICE...: names the services that left no log.
# Needs no container, so a service removed long ago is still missed.
logs_missing() {
	local dir="$1" project="$2" service f found
	shift 2
	for service in "$@"; do
		found=0
		for f in "$dir/$project.$service".*.log; do [ ! -f "$f" ] || found=1; done
		[ "$found" = 1 ] || echo "chybí log služby $project/$service"
	done
}

check_required() { # results file; "ID|name" lines on stdin, repeated lines count
	sort | uniq -c | while read -r want line; do
		have="$(grep -cF "\"id\":\"${line%%|*}\",\"name\":\"${line#*|}\",\"status\":\"pass\"" "$1")"
		[ "$have" -ge "$want" ] || echo "$line"
	done
}

from_sources() { [ -f "$HUB_ROOT/go.mod" ]; }

# bundle_copy NAME TARGET: a file of the bundle, only if it matches SHA256SUMS.
bundle_copy() {
	local want
	[ -f "$HUB_ROOT/$1" ] || { warn "v balíčku chybí $1"; return 1; }
	want="$(awk -v f="$1" '$2 == f { print $1 }' "$HUB_ROOT/SHA256SUMS" 2>/dev/null)"
	[ -n "$want" ] && [ "$want" = "$(sha_sum "$HUB_ROOT/$1" | cut -d' ' -f1)" ] ||
		{ warn "$1 nesouhlasí se SHA256SUMS"; return 1; }
	cp "$HUB_ROOT/$1" "$2" && chmod 755 "$2"
}

# build_from_sources OS ARCH DIR NAME...: built by the Dockerfile and copied
# out, so neither Go nor a mount of the sources is needed.
build_from_sources() {
	local os="$1" arch="$2" dir="$3" image id name rc=0
	shift 3
	image="familyhub-dev-hostbin:$$-$RANDOM"
	DOCKER_BUILDKIT=1 docker build --quiet --target build-tools --build-arg TARGETOS="$os" --build-arg TARGETARCH="$arch" \
		-t "$image" "$HUB_ROOT" >/dev/null || return 1
	if id="$(docker create "$image")"; then
		for name in "$@"; do docker cp "$id:/out/$name" "$dir/$name" || rc=1; done
		docker rm "$id" >/dev/null
	else
		rc=1
	fi
	docker image rm "$image" >/dev/null 2>&1
	return "$rc"
}

test_binaries() {
	local os arch
	os="$(uname -s | tr '[:upper:]' '[:lower:]')"
	arch="$(uname -m)"
	case "$arch" in x86_64) arch=amd64 ;; aarch64) arch=arm64 ;; esac
	if from_sources; then
		build_from_sources "$os" "$arch" "$1" hubtest hubd
	else
		bundle_copy "bin/hubtest-$os-$arch" "$1/hubtest" && bundle_copy "bin/hubd-$os-$arch" "$1/hubd"
	fi
}

TOOLS_IMAGE=""
TOOLS_VOLUME=""
TOOLS_BUILT=""

# In a bundle the image belongs to the installation (and to the user), so only
# hubtest for the Docker server is mounted into it and it is never removed.
# DIR has to be visible to Docker.
test_tools() {
	local arch
	[ -z "$TOOLS_IMAGE" ] || return 0
	if from_sources; then
		TOOLS_IMAGE="familyhub-dev-tools:$$-$RANDOM"
		TOOLS_BUILT="$TOOLS_IMAGE"
		DOCKER_BUILDKIT=1 docker build --quiet --target tools -t "$TOOLS_IMAGE" "$HUB_ROOT" >/dev/null
	else
		arch="$(docker version --format '{{.Server.Arch}}')"
		bundle_copy "bin/hubtest-linux-$arch" "$1/hubtest-linux" || return 1
		TOOLS_IMAGE="$(image_ref "$HUB_ROOT" "$(cat "$HUB_ROOT/VERSION")")"
		TOOLS_VOLUME="$1/hubtest-linux:/usr/local/bin/hubtest:ro"
		docker image inspect "$TOOLS_IMAGE" >/dev/null
	fi
}

# tools_run DOCKER_RUN_OPTIONS... -- HUBTEST_ARGUMENTS...
tools_run() {
	local opts
	opts=()
	while [ $# -gt 0 ] && [ "$1" != -- ]; do
		opts[${#opts[@]}]="$1"
		shift
	done
	shift
	docker run ${TOOLS_VOLUME:+-v "$TOOLS_VOLUME"} --entrypoint hubtest --user "$(id -u):$(id -g)" \
		"${opts[@]}" "$TOOLS_IMAGE" "$@"
}

test_tools_remove() { [ -z "$TOOLS_BUILT" ] || docker image rm "$TOOLS_BUILT" >/dev/null 2>&1; }

build_info() {
	if from_sources; then
		BUILD_VERSION=0.0.0-dev
		BUILD_TIME="ze zdrojů"
		BUILD_REVISION="$(git -C "$HUB_ROOT" rev-parse HEAD 2>/dev/null)" || BUILD_REVISION=""
		if [ -z "$BUILD_REVISION" ]; then
			BUILD_REVISION="neznámá (není git)"
		elif [ -n "$(git -C "$HUB_ROOT" status --porcelain 2>/dev/null)" ]; then
			BUILD_REVISION="$BUILD_REVISION dirty"
		fi
	else
		BUILD_VERSION="$(cat "$HUB_ROOT/VERSION")"
		BUILD_REVISION="$(sed -n 's/^revision //p' "$HUB_ROOT/VERSIONS")"
		BUILD_TIME="$(sed -n 's/^built //p' "$HUB_ROOT/VERSIONS")"
	fi
}
