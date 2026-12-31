#!/usr/bin/env bash
# ./hub benchmark: the reproducible load of A16 in a disposable environment.
# The core (api, worker, postgres) shares exactly two CPUs and 4 GiB; the load
# generator and the memory sampler run on other CPUs when the machine has them.
# Every run starts from the same copy of the database. Must work with macOS
# bash 3.2.
#
#   scripts/benchmark.sh [--quick]     --quick is for development, not for A16
set -uo pipefail

HUB_ROOT="${HUB_ROOT:-$(cd "$(dirname "$0")/.." && pwd)}"
QUICK=false
WARMUP=60
DURATION=300
RUNS=3
NOTES=10000
TASKS=1000
RATE=20
while [ $# -gt 0 ]; do
	case "$1" in
	--quick) QUICK=true WARMUP=10 DURATION=30 ;;
	*) echo "usage: scripts/benchmark.sh [--quick]" >&2; exit 2 ;;
	esac
	shift
done

# shellcheck source=hub.d/testenv.sh
. "$HUB_ROOT/scripts/hub.d/testenv.sh"

STAMP="$(date +%Y%m%d-%H%M%S)"
RESULTS_DIR="${HUB_RESULTS_DIR:-$HUB_ROOT/test-results}/bench-$STAMP"
mkdir -p "$RESULTS_DIR/logs" || die "cannot create $RESULTS_DIR"
(umask 077 && mkdir -p "$HUB_HOME")
WORK="$(mktemp -d "$HUB_HOME/.benchmark.XXXXXX")" || die "cannot create the working directory"
# Every secret and private text of the run goes into one registry as soon as it
# exists, as in the acceptance suite; hubtest writes to the same file.
export HUBTEST_REGISTRY="$WORK/registry.txt"
(umask 077 && : >"$HUBTEST_REGISTRY") || die "cannot create the registry of test values"
STATS_PID=""
PROJECT=""
LOGS_FAILED=0
LOGS_DUMPED=0

# dump_logs LABEL: the logs of every service container, redacted in the results
# and as written in $WORK/raw, which is searched and then removed. Recreating a
# container throws its log away, so this runs before each recreation and at the
# end. Every service Compose has switched on, running or not, has to leave its
# log at every collection; otherwise the benchmark fails and this returns
# non-zero, so that nothing is recreated.
dump_logs() {
	local expected ids id name got=" " rc=0
	mkdir -p "$WORK/raw" || rc=1
	expected="$(testenv_dc config --services)" && [ -n "$expected" ] ||
		{ warn "the list of services cannot be read ($1)"; rc=1; }
	ids="$(docker ps -aq --filter "label=com.docker.compose.project=$PROJECT" --filter label=com.docker.compose.oneoff=False)" || rc=1
	for id in $ids; do
		name="$(docker inspect --format '{{index .Config.Labels "com.docker.compose.service"}}' "$id")"
		if (umask 077 && docker logs --timestamps "$id" >"$WORK/raw/$1-$name.log" 2>&1) &&
			redact <"$WORK/raw/$1-$name.log" >"$RESULTS_DIR/logs/$1-$name.log"; then
			got="$got$name "
		else
			warn "the log of service $name ($1) was not collected"
			rc=1
		fi
	done
	for name in $expected; do
		case "$got" in *" $name "*) ;; *) warn "the log of service $name ($1) is missing"; rc=1 ;; esac
	done
	[ "$rc" = 0 ] || LOGS_FAILED=1
	return "$rc"
}

# keep_output NAME FILE: what the generator or the sampler said, redacted.
keep_output() {
	redact <"$WORK/raw/$1.log" >"$2" || { warn "output $1 was not saved"; rm -f "$2"; LOGS_FAILED=1; }
}

finish() {
	local rc=$?
	trap - EXIT
	trap '' INT TERM # a second Ctrl-C must not cut the cleanup short
	[ -z "$STATS_PID" ] || kill "$STATS_PID" 2>/dev/null
	if [ -n "$PROJECT" ]; then
		local c
		for c in $(docker ps -aq --filter "name=^$PROJECT-(load|rss)-"); do docker rm -f "$c" >/dev/null 2>&1; done
		if [ "$LOGS_DUMPED" = 0 ]; then
			testenv_stop
			dump_logs end
		fi
	fi
	testenv_cleanup
	test_tools_remove
	rm -rf "$WORK"
	rmdir "$TEST_HUB_HOME" 2>/dev/null
	if [ "$LOGS_FAILED" != 0 ]; then
		echo '{"id":"A16","name":"the logs of all services were collected","status":"fail","detail":"","ms":0}' | tee -a "$RESULTS_DIR/results.jsonl"
		[ "$rc" -ne 0 ] || rc=1
	fi
	echo "Results: $RESULTS_DIR"
	exit "$rc"
}
trap finish EXIT
trap 'exit 130' INT TERM

fail() { printf 'Error: %s\n' "$*" >&2; exit 1; }

# ---- prerequisites ----

NCPU="$(docker info --format '{{.NCPU}}')" || fail "Docker is not running"
[ "$NCPU" -ge 2 ] || fail "Docker needs at least 2 CPUs"
# container: the generator is pinned to the CPUs the core does not use.
# host: the generator is a native process outside the Docker VM and calls the
# published port; the right choice when the VM is the 2 CPU reference machine.
LOADGEN="${HUB_BENCH_LOADGEN:-auto}"
if [ "$LOADGEN" = auto ]; then
	if [ "$NCPU" -le 2 ] && [ "$(uname -s)" = Darwin ]; then LOADGEN=host; else LOADGEN=container; fi
fi
case "$LOADGEN" in host | container) ;; *) fail "HUB_BENCH_LOADGEN is host, container or auto" ;; esac
CORE_CPUS="0,1"
if [ "$NCPU" -ge 4 ]; then
	GEN_CPUS="2-$((NCPU - 1))"
elif [ "$NCPU" -eq 3 ]; then
	GEN_CPUS="2"
else
	GEN_CPUS="0,1"
fi

build_info
info "Version $BUILD_VERSION, revision $BUILD_REVISION, build $BUILD_TIME"
info "== Preparing the test tools"
test_binaries "$WORK" || fail "preparing hubtest failed"

info "== Installing an isolated environment"
testenv_new dev-bench 2>"$WORK/install.log"
rc=$?
redact <"$WORK/install.log" >"$RESULTS_DIR/logs/install.log"
[ "$rc" -eq 0 ] || fail "installation failed: $(tail -n 3 "$RESULTS_DIR/logs/install.log")"
PROJECT="familyhub-$TEST_ENV"
test_tools "$WORK" || fail "preparing the test image failed"

admin() { testenv_dc run --rm -T --no-deps api admin "$@" </dev/null; }
json_field() { sed -n "s/.*\"$1\": *\"\([^\"]*\)\".*/\1/p" | head -n 1; }

info "== Creating four users"
: >"$WORK/setup.txt"
chmod 600 "$WORK/setup.txt"
echo "base $TEST_URL" >>"$WORK/setup.txt"
for n in 1 2 3 4; do
	role=""
	[ "$n" != 1 ] || role="--home-role home_admin"
	# shellcheck disable=SC2086
	admin principal create --name "bench$n" --display "Bench $n" --profile adult $role >/dev/null || fail "creating the account failed"
	token="$(admin token create --principal "bench$n" --name hubtest --json | json_field token)"
	[ -n "$token" ] || fail "no token was created"
	printf 'account bench%s bench%s\npat bench%s %s\n' "$n" "$n" "$n" "$token" >>"$WORK/setup.txt"
	printf '%s\n' "$token" >>"$HUBTEST_REGISTRY"
done
"$WORK/hubtest" setup -env "$WORK/env.json" <"$WORK/setup.txt" || fail "preparing the accounts failed"

info "== Filling in $NOTES notes and $TASKS tasks (the queue must drain)"
"$WORK/hubtest" seed -env "$WORK/env.json" -out "$WORK/seed.json" -notes "$NOTES" -tasks "$TASKS" -drain 3m || fail "filling failed"

psql_admin() { testenv_dc exec -T postgres psql -v ON_ERROR_STOP=1 -U hub -d postgres "$@" </dev/null; }
testenv_dc exec -T postgres psql -v ON_ERROR_STOP=1 -U hub -d hub -c 'VACUUM ANALYZE' </dev/null >/dev/null || fail "VACUUM failed"
testenv_dc stop api worker scheduler >/dev/null 2>&1
psql_admin -c 'CREATE DATABASE hub_seed TEMPLATE hub OWNER hub' >/dev/null || fail "saving the starting copy of the data failed"

# The limits of the reference core. api and worker keep their deployment limits,
# postgres gets the rest of 4 GiB.
cat >"$WORK/override.yaml" <<YAML
services:
  api: {cpuset: "$CORE_CPUS", mem_limit: 512m, memswap_limit: 512m}
  worker: {cpuset: "$CORE_CPUS", mem_limit: 128m, memswap_limit: 128m}
  postgres: {cpuset: "$CORE_CPUS", mem_limit: 3712m, memswap_limit: 3712m}
YAML
bench_dc() {
	(
		# shellcheck disable=SC2034 # read by the sourced library
		ENV_NAME="$TEST_ENV"
		ENV_DIR="$TEST_ENV_DIR"
		load_env
		docker compose --ansi never -p "$(project)" --env-file "$ENV_DIR/env" -f "$REL_DIR/compose/compose.yaml" \
			-f "$WORK/override.yaml" "$@"
	)
}

sample_stats() { # output file
	local i=0
	while :; do
		i=$((i + 1))
		# The time shows whether the samples cover the whole run. Names of
		# unrelated containers on this machine are not stored.
		docker stats --no-stream --format "$i,{{.Name}},{{.CPUPerc}},{{.MemUsage}},$(date +%s)" 2>/dev/null |
			awk -F, -v OFS=, -v p="$PROJECT-" 'index($2, p) != 1 { $2 = "external" } { print }' >>"$1"
		sleep 1
	done
}

tool() { # name suffix, mounts and hubtest arguments
	local name="$1"
	shift
	tools_run --name "$PROJECT-$name" --network "${PROJECT}_host" "$@"
}

run_one() { # number
	local n="$1" dir="$RESULTS_DIR/run-$1"
	mkdir -p "$dir"
	info "== Run $n/$RUNS: warm-up ${WARMUP} s, measurement ${DURATION} s, $RATE requests/s"
	bench_dc stop api worker scheduler >/dev/null 2>&1
	psql_admin -c 'DROP DATABASE hub WITH (FORCE)' -c 'CREATE DATABASE hub TEMPLATE hub_seed OWNER hub' >/dev/null || return 1
	bench_dc stop postgres >/dev/null 2>&1
	dump_logs "before-run-$n" || return 1
	bench_dc up -d --wait --wait-timeout 180 --force-recreate postgres api worker >/dev/null 2>&1 || return 1
	bench_dc up -d scheduler >/dev/null 2>&1
	local c
	for c in api worker postgres; do
		[ "$(docker inspect --format '{{.HostConfig.CpusetCpus}} {{.HostConfig.Memory}}' "$(bench_dc ps -q "$c")" | cut -d' ' -f1)" = "$CORE_CPUS" ] ||
			{ warn "the CPU limit did not apply to $c"; return 1; }
	done

	local out="$WORK/run-$n"
	mkdir -p "$out"
	uptime >"$dir/host-load-before.txt"
	sample_stats "$dir/stats.csv" &
	STATS_PID=$!
	tool "rss-$n" -d --cpuset-cpus "$GEN_CPUS" -v "$TEST_ENV_DIR/secrets/metrics_token:/token:ro" -- \
		rss -token-file /token -out /tmp/rss.json -duration "$((WARMUP + DURATION + 3))s" \
		-target api=http://api:8080/metrics -target worker=http://worker:9100/metrics >/dev/null || return 1
	local load=(load -rate "$RATE" -typing-rate 2 -warmup "${WARMUP}s" -duration "${DURATION}s" -run "$n")
	if [ "$LOADGEN" = host ]; then
		"$WORK/hubtest" "${load[@]}" -env "$WORK/env.json" -base "$TEST_URL" -seed-file "$WORK/seed.json" \
			-ids "$out/ids.txt" -out "$out/load.json" >"$WORK/raw/load-$n.log" 2>&1
	else
		tool "load-$n" --rm --cpuset-cpus "$GEN_CPUS" -v "$WORK:/w" -e HUBTEST_REGISTRY=/w/registry.txt -- \
			"${load[@]}" -env /w/env.json \
			-base http://api:8080 -seed-file /w/seed.json -ids "/w/run-$n/ids.txt" -out "/w/run-$n/load.json" \
			>"$WORK/raw/load-$n.log" 2>&1
	fi
	local load_rc=$?
	keep_output "load-$n" "$dir/load.log"
	cat "$dir/load.log" >&2
	uptime >"$dir/host-load-after.txt"
	docker wait "$PROJECT-rss-$n" >/dev/null 2>&1
	if docker logs "$PROJECT-rss-$n" >"$WORK/raw/rss-$n.log" 2>&1; then
		keep_output "rss-$n" "$dir/rss.log"
	else
		warn "the log of the memory sampler (run $n) was not collected"
		LOGS_FAILED=1
	fi
	docker cp "$PROJECT-rss-$n:/tmp/rss.json" "$dir/rss.json" >/dev/null 2>&1
	docker rm -f "$PROJECT-rss-$n" >/dev/null 2>&1
	kill "$STATS_PID" 2>/dev/null
	wait "$STATS_PID" 2>/dev/null
	STATS_PID=""
	cp "$out/ids.txt" "$out/load.json" "$dir/" 2>/dev/null
	[ "$load_rc" -eq 0 ] || return 1

	testenv_dc exec -T postgres psql -v ON_ERROR_STOP=1 -U hub -d hub -At -F "$(printf '\t')" \
		-c "SELECT id, idempotency_key FROM tasks WHERE idempotency_key LIKE 'load-$n-%'" </dev/null >"$dir/db.txt" || return 1
	"$WORK/hubtest" reconcile -ids "$dir/ids.txt" -db "$dir/db.txt" -out "$dir/reconcile.json"
}

# LC_ALL=C: a Czech locale would print a decimal comma and break the JSON.
gib() { LC_ALL=C awk -v b="$1" 'BEGIN { printf "%.1f", b / 1073741824 }'; }
json_text() { printf '%s' "$1" | tr -d '"\\' | tr '\n\t' '  '; }

describe() { # writes meta.json
	local host_cpu host_mem host_cpus external services limited="" context elsewhere=0 generator
	if [ "$(uname -s)" = Darwin ]; then
		host_cpu="$(sysctl -n machdep.cpu.brand_string)"
		host_mem="$(sysctl -n hw.memsize)"
		host_cpus="$(sysctl -n hw.ncpu)"
	else
		host_cpu="$(sed -n 's/^model name[[:space:]]*: //p' /proc/cpuinfo | head -n 1)"
		host_mem="$(($(sed -n 's/^MemTotal:[[:space:]]*\([0-9]*\).*/\1/p' /proc/meminfo) * 1024))"
		host_cpus="$(getconf _NPROCESSORS_ONLN)"
	fi
	external="$(docker ps --format '{{.Names}}' | grep -cv "^$PROJECT-")"
	services="$(bench_dc ps --services --status running 2>/dev/null | LC_ALL=C sort | tr '\n' ' ')"
	if [ "$LOADGEN" = host ]; then
		generator="a native process on the host outside the Docker VM, over the published port $TEST_URL; the memory sampler runs inside"
		# Containers of other Docker contexts load the same physical machine.
		for context in $(docker context ls --format '{{.Name}}' 2>/dev/null); do
			[ "$context" != "$(docker context show)" ] || continue
			case "$(docker context inspect "$context" --format '{{.Endpoints.docker.Host}}' 2>/dev/null)" in
			unix://*) elsewhere=$((elsewhere + $(docker --context "$context" ps -q 2>/dev/null | grep -c .))) ;;
			esac
		done
		[ "$elsewhere" -eq 0 ] || limited="\"$elsewhere foreign containers in other Docker contexts run on the same physical machine\""
	else
		generator="a container on CPU $GEN_CPUS of the same Docker machine, connected over the Compose network to api:8080"
		[ "$NCPU" -ge 4 ] || limited="\"Docker has $NCPU CPUs, the load generator shares CPU with the core\""
	fi
	[ "$external" -eq 0 ] || limited="${limited:+$limited,}\"$external other containers run on the same Docker machine\""
	grep -q '"queue_drained":true' "$WORK/seed.json" ||
		limited="${limited:+$limited,}\"no worker processed the prepared text.summarize tasks, they stayed in the queue\""
	local build_image
	if from_sources; then
		build_image="$(sed -n 's/^FROM .*\(golang:[^@ ]*\).*/\1/p' "$HUB_ROOT/Dockerfile")"
	else
		build_image="$(sed -n 's/^base-image \(golang:[^@ ]*\).*/\1/p' "$HUB_ROOT/VERSIONS")"
	fi
	cat >"$WORK/meta.json" <<JSON
{"limited":[$limited],"environment":{
"host_os":"$(json_text "$(uname -sr)")","host_arch":"$(uname -m)","host_cpu":"$(json_text "$host_cpu")","host_cpus":$host_cpus,"host_memory_gib":$(gib "$host_mem"),
"docker_server":"$(json_text "$(docker version --format '{{.Server.Version}}')")","docker_os":"$(json_text "$(docker info --format '{{.OperatingSystem}} {{.KernelVersion}}')")",
"docker_arch":"$(docker info --format '{{.Architecture}}')","docker_cpus":$NCPU,"docker_memory_gib":$(gib "$(docker info --format '{{.MemTotal}}')"),
"hub_version":"$(json_text "$(cat "$TEST_ENV_DIR/current")")",
"build_image":"$(json_text "$build_image")",
"version":"$(json_text "$BUILD_VERSION")","revision":"$(json_text "$BUILD_REVISION")","built":"$(json_text "$BUILD_TIME")",
"postgres_version":"$(json_text "$(testenv_sql 'SHOW server_version')")",
"core_limits":"api, worker, postgres on CPU $CORE_CPUS; memory 256 + 128 + 3712 = 4096 MiB without swap",
"load_generator":"$(json_text "$generator")","docker_context":"$(docker context show)",
"host_load":"$(json_text "$(uptime)")",
"running_services":"$(json_text "$services")","external_containers":$external,
"data":"$NOTES notes, $TASKS tasks, 4 users, every run from the same database copy",
"load":"open loop $RATE requests/s (50 % task_get, 30 % memory_search limit 20, 20 % task_create), warm-up ${WARMUP} s, measurement ${DURATION} s, the simulator worker runs; plus 2 searches while typing/s (GET /v1/search), judged separately",
"latency":"from the planned send time until the whole body is read"}}
JSON
}

failed=0
# Everything that went wrong is handed to the report, so that its files, its
# result lines and its exit status say the same.
problems=()
n=1
while [ "$n" -le "$RUNS" ]; do
	if ! run_one "$n"; then
		warn "run $n did not finish"
		problems=(${problems[@]+"${problems[@]}"} -failed "run $n did not finish")
	fi
	n=$((n + 1))
done

describe
testenv_stop
dump_logs end
LOGS_DUMPED=1
# Every run has to have left what its load generator and memory sampler said.
n=1
while [ "$n" -le "$RUNS" ]; do
	for f in load rss; do
		[ -f "$RESULTS_DIR/run-$n/$f.log" ] || { warn "output $f of run $n is missing"; LOGS_FAILED=1; }
	done
	n=$((n + 1))
done
[ "$LOGS_FAILED" = 0 ] || problems=(${problems[@]+"${problems[@]}"} -failed "the logs of all services were not collected")

# Nothing this run created may show up in what it keeps or in the logs as the
# services wrote them: the registry and the keys of the installation. Every
# seeded note and task holds one of the two prefixes, which stand for all eleven
# thousand of them.
for f in "$TEST_ENV_DIR"/secrets/*; do [ ! -s "$f" ] || { cat "$f" && echo; }; done >>"$WORK/registry.txt"
grep -h '^AGE-SECRET-KEY' "$TEST_ENV_DIR/recovery-key.txt" >>"$WORK/registry.txt" 2>/dev/null
{
	printf '%s\n' "Nákupní seznam č." "Poznámka č. "
	LC_ALL=C sort -u "$WORK/registry.txt" | LC_ALL=C grep -vF -e "Nákupní seznam č." -e "Poznámka č. "
} >"$WORK/needles.txt"
mkdir -p "$WORK/raw"
if ! "$WORK/hubtest" scan -needles "$WORK/needles.txt" -label "outputs of the A16 measurement" \
	"$RESULTS_DIR" "$WORK/meta.json" "$WORK/raw" >"$WORK/scan.jsonl"; then
	problems=(${problems[@]+"${problems[@]}"} -failed "the measurement outputs contain a test value")
fi

"$WORK/hubtest" report -dir "$RESULTS_DIR" -meta "$WORK/meta.json" -project "$PROJECT" -runs "$RUNS" -quick="$QUICK" \
	${problems[@]+"${problems[@]}"} | tee "$RESULTS_DIR/results.jsonl"
[ "${PIPESTATUS[0]}" -eq 0 ] || failed=1
tee -a "$RESULTS_DIR/results.jsonl" <"$WORK/scan.jsonl"
logs_status=pass
[ "$LOGS_FAILED" = 0 ] || logs_status=fail
printf '{"id":"A11","name":"complete log collection of the A16 measurement","status":"%s","detail":"","ms":0}\n' "$logs_status" |
	tee -a "$RESULTS_DIR/results.jsonl"
[ -f "$RESULTS_DIR/report.md" ] && cat "$RESULTS_DIR/report.md"
exit "$failed"
