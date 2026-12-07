#!/usr/bin/env bash
# side_by_side.sh [MINUTES=90] [SCALE=0.001] [MAX_MS=600000] [WARM_MIN=30]
# WORKERS_PER_SOURCE (default 1): workers sharing each source's queue in each arm.
# OUTAGE_AVAILABILITY (unset = off): per-worker availability, with 2 * WORKERS_PER_SOURCE * (1 - A) < 1.
# OUTAGE_DOWNTIMES_S (default 30,180,300): comma-separated seconds, sampled uniformly per outage.
# OUTAGE_MODE (default kill): kill and restart, or stop and resume (SIGSTOP/SIGCONT).
# OUTAGE_SEED (default 1): both arms use the same schedule, with one worker down at a time.
# MIN_ATTEMPTS (unset = off): floor on finite activity retry limits in both arms.
# SPEC_WFT_LEASE (default 0): spec Workflow Task lease in seconds per attempt, 0 = server's 15 min cap.
# Sets TRAFFICPROFILE_ACTIVITY_COUNTS_DIR per source for 5 s activity_counts-<source>-w<k>.jsonl snapshots.
# Sets TRAFFICPROFILE_ACTIVITY_TIMES_DIR per source for activity_times-<source>-w<k>.jsonl batches every 5 s.
set -euo pipefail
set -m

usage() {
  printf 'usage: %s [MINUTES=90] [SCALE=0.001] [MAX_MS=600000] [WARM_MIN=30]\n' "$0" >&2
  exit 2
}

[[ $# -le 4 ]] || usage
mins="${1:-90}"
scale="${2:-0.001}"
max_ms="${3:-600000}"
warm="${4:-30}"
for value in "$mins" "$max_ms" "$warm"; do
  [[ "$value" =~ ^[0-9]{1,9}$ ]] || usage
done
mins=$((10#$mins))
warm=$((10#$warm))
max_ms=$((10#$max_ms))
(( mins > warm && mins % 5 == 0 && warm % 5 == 0 )) || usage
[[ "$scale" =~ ^([0-9]+([.][0-9]*)?|[.][0-9]+)([eE][+-]?[0-9]+)?$ ]] || usage
python3 -c 'import math, sys; x = float(sys.argv[1]); sys.exit(not (math.isfinite(x) and x > 0))' "$scale" || usage
outage_availability="${OUTAGE_AVAILABILITY:-}"
outage_downtimes="${OUTAGE_DOWNTIMES_S:-30,180,300}"
outage_mode="${OUTAGE_MODE:-kill}"
outage_seed="${OUTAGE_SEED:-1}"
workers_per_source="${WORKERS_PER_SOURCE:-1}"
min_attempts="${MIN_ATTEMPTS:-}"
spec_wft_lease="${SPEC_WFT_LEASE:-0}"
[[ "$workers_per_source" =~ ^[1-9][0-9]{0,8}$ ]] || { echo "need WORKERS_PER_SOURCE to be a positive integer" >&2; exit 2; }
[[ -z "$min_attempts" || "$min_attempts" =~ ^[1-9][0-9]*$ ]] || { echo "need MIN_ATTEMPTS to be a positive integer" >&2; exit 2; }
[[ "$outage_mode" == kill || "$outage_mode" == stop ]] || { echo "need OUTAGE_MODE=kill or stop" >&2; exit 2; }
python3 -c 'import sys; from datetime import timedelta; seconds = float(sys.argv[1]); timedelta(seconds=seconds); sys.exit(seconds < 0)' \
  "$spec_wft_lease" 2>/dev/null || { echo "need SPEC_WFT_LEASE to be a nonnegative duration in seconds" >&2; exit 2; }
if [[ -n "$outage_availability" ]]; then
  python3 -c '
import math, sys
a, n, downtimes = sys.argv[1:]
a = float(a)
sys.exit(not (0 < 2 * int(n) * (1 - a) < 1 and all(math.isfinite(d) and d > 0 for d in map(float, downtimes.split(",")))))
' "$outage_availability" "$workers_per_source" "$outage_downtimes" 2>/dev/null || {
    echo "need 0 < 2 * WORKERS_PER_SOURCE * (1 - OUTAGE_AVAILABILITY) < 1 and positive finite OUTAGE_DOWNTIMES_S" >&2
    exit 2
  }
fi

here="$(cd "$(dirname "$0")" && pwd)"
repo="$(cd "$here/../../.." && pwd)"
source "$here/arm_env.sh"
cd "$repo"
arms=(stock spec)
sources=(automations-us-prod flora-us-prod)
instances=()
for src in "${sources[@]}"; do
  for (( worker=0; worker<workers_per_source; worker++ )); do
    instances+=("$src-w$worker")
  done
done
outage_fleet=$(IFS=,; printf '%s' "${instances[*]}")
local_env=(env -i "PATH=$PATH" "HOME=$HOME" "TMPDIR=${TMPDIR:-/tmp}")
temporal_cli=("${local_env[@]}" temporal --disable-config-env --disable-config-file --namespace default --color never --command-timeout 15s)
run_env=("${local_env[@]}" UV_NO_SYNC=1 UV_NO_ENV_FILE=1 PYTHONDONTWRITEBYTECODE=1 OMES_BENCH_LARGE_PROJECT_REQUESTS=1)
# Resolve the local Docker context and keep host-local reads off inherited proxies.
unset DOCKER_HOST DOCKER_CONTEXT
export NO_PROXY='*' no_proxy='*'

lock="/tmp/omes-trafficprofile-side-by-side-$UID.lock"
locked=0
critical=0
pending_signal=0
out=
start_hash=
hash_checked=0
owner=
drivers=()
worker_pids=()
worker_logs=()
programs=()
addresses=()
queues=()
directories=()
server_pids=()
snapshots=()
caffeinate_pid=
stopped=0
terminated=0
cleanup_failed=0
exec 3>&1

log() {
  printf '%s\n' "$*"
  if [[ -n "$out" ]]; then
    printf '%s\n' "$*" >&3 || true
  fi
}

fail() {
  log "ERROR: $*"
  exit 1
}

on_signal() {
  if (( critical )); then
    pending_signal=$1
  else
    exit "$1"
  fi
}

leave_critical() {
  critical=0
  if (( pending_signal )); then
    exit "$pending_signal"
  fi
}

owned_groups() {
  local candidates pid pgid kind environment cwd
  local tracked="${drivers[*]} ${worker_pids[*]-} ${snapshots[*]-}"
  candidates=$(ps -axww -o pid=,pgid=,command= | awk -v tracked="$tracked" -v repo="$repo" '
    BEGIN {
      n = split(tracked, ids, " ")
      for (i = 1; i <= n; i++) groups[ids[i]] = 1
    }
    { cmd = $0; sub(/^[[:space:]]*[0-9]+[[:space:]]+[0-9]+[[:space:]]+/, "", cmd) }
    groups[$2] || (index(cmd, repo "/workers/python/project-build-") == 1 &&
      $0 ~ /\/\.venv\/bin\/python -m apps\.registry --app trafficprofile (worker|project-server)( |$)/) {
      print $1, $2, "known"
      next
    }
    $3 ~ /(^|\/)uv$/ && $4 == "run" && $5 == "python" &&
      $6 == "-m" && $7 == "apps.registry" && $8 == "--app" && $9 == "trafficprofile" &&
      ($10 == "worker" || $10 == "project-server") { print $1, $2, "uv" }
  ') || return 1
  while read -r pid pgid kind; do
    [[ "$pid" =~ ^[0-9]+$ && "$pgid" =~ ^[0-9]+$ ]] && (( pgid > 1 )) || continue
    if [[ "$kind" == uv ]]; then
      cwd=$(lsof -anP -p "$pid" -d cwd -Fn 2>/dev/null) || continue
      case "$cwd"$'\n' in
        *$'\n'"n$repo/workers/python/project-build-stock"$'\n'*|*$'\n'"n$repo/workers/python/project-build-speculative"$'\n'*) ;;
        *) continue ;;
      esac
    fi
    environment=$(ps eww -o command= -p "$pid" 2>/dev/null) || continue
    if [[ " $environment " == *" OMES_AB_OWNER=$owner "* ]]; then
      printf '%s\n' "$pgid"
    fi
  done <<< "$candidates"
}

signal_runs() {
  local signal=$1 groups group
  # Select live members by the run marker even when the group leader has exited.
  groups=$(owned_groups | sort -u) || return 1
  for group in $groups; do
    kill "-$signal" -- "-$group" 2>/dev/null || true
  done
}

stop_runs() {
  local pid groups
  (( ! stopped && ${#drivers[@]} )) || return 0
  signal_runs TERM || return 1
  sleep 15
  signal_runs KILL || return 1
  for pid in "${drivers[@]}" "${worker_pids[@]+"${worker_pids[@]}"}" "${snapshots[@]+"${snapshots[@]}"}"; do
    wait "$pid" 2>/dev/null || true
  done
  groups=$(owned_groups) || return 1
  if [[ -n "$groups" ]]; then
    sleep 1
    groups=$(owned_groups) || return 1
    [[ -z "$groups" ]] || return 1
  fi
  stopped=1
  log "Stopped owned drivers, workers and application processes"
}

terminate_runs() {
  local i base count query queue queue_list address output attempt deadline
  local batch_addresses=() batch_queries=()
  (( ! terminated )) || return 0
  for (( i=0; i<${#drivers[@]}; i++ )); do
    queue=${queues[i]}
    address=${addresses[i]}
    query="TaskQueue = '$queue' AND ExecutionStatus = 'Running'"
    if count=$("${temporal_cli[@]}" --address "$address" workflow count --query "$query" 2>&1); then
      log "$address $queue running workflows: $count"
    else
      log "WARNING: count failed for $address $queue: $count"
    fi
  done
  # Submit one batch per namespace so the two queues never contend for its single batch slot.
  for (( base=0; base<${#drivers[@]}; base+=${#sources[@]} )); do
    address=${addresses[base]}
    queue_list=
    for (( i=base; i<base+${#sources[@]} && i<${#drivers[@]}; i++ )); do
      queue_list="${queue_list:+$queue_list,}'${queues[i]}'"
    done
    query="TaskQueue IN ($queue_list) AND ExecutionStatus = 'Running'"
    count=$("${temporal_cli[@]}" --address "$address" workflow count --query "$query" 2>&1) || true
    [[ "$count" != 'Total: 0' ]] || continue
    for (( attempt=0; attempt<=10; attempt++ )); do
      if output=$("${temporal_cli[@]}" --address "$address" workflow terminate --query "$query" \
        --reason "side_by_side.sh stopped $queue_list" --yes 2>&1); then
        log "$address $queue_list: $output"
        batch_addresses+=("$address")
        batch_queries+=("$query")
        break
      fi
      if [[ "$output" != *'Max concurrent batch operations'* ]] || (( attempt == 10 )); then
        log "WARNING: termination failed for $address $queue_list: $output"
        cleanup_failed=1
        break
      fi
      log "$address $queue_list: batch limit reached, retrying in 15s"
      sleep 15
    done
  done
  deadline=$(( $(date +%s) + 45 * 60 ))
  for (( i=0; i<${#batch_addresses[@]}; i++ )); do
    address=${batch_addresses[i]}
    query=${batch_queries[i]}
    while :; do
      count=$("${temporal_cli[@]}" --address "$address" workflow count --query "$query" 2>&1) || true
      if [[ "$count" == 'Total: 0' ]]; then
        log "$address batch cleanup verified (no running workflows for $query)"
        break
      fi
      if (( $(date +%s) >= deadline )); then
        log "WARNING: batch cleanup incomplete on $address ($count) for $query"
        cleanup_failed=1
        break
      fi
      sleep 15
    done
  done
  terminated=1
}

check_final_hash() {
  local end_hash
  [[ -n "$start_hash" && "$hash_checked" -eq 0 ]] || return 0
  hash_checked=1
  end_hash=$(shasum -a 256 "$DYNCFG") || return 1
  log "Dynamic config at end: $end_hash"
  [[ "$start_hash" == "$end_hash" ]]
}

finish() {
  local status=$1
  trap - EXIT
  trap '' HUP INT TERM
  set +e
  if ! stop_runs; then
    log "ERROR: could not verify that all owned processes stopped. Lock retained at $lock"
    status=1
  fi
  if [[ -n "$caffeinate_pid" ]]; then
    kill "$caffeinate_pid" 2>/dev/null || true
    wait "$caffeinate_pid" 2>/dev/null || true
  fi
  if ! check_final_hash; then
    log "ERROR: dynamic config changed or could not be read"
    status=1
  fi
  terminate_runs
  (( ! cleanup_failed )) || status=1
  if (( locked && (stopped || ! ${#drivers[@]}) )); then
    rmdir "$lock" || status=1
  fi
  if [[ -n "$out" ]]; then
    if (( status )); then
      log "INVALID run (exit $status). Artifacts: $out"
    else
      log "VALID run. Artifacts: $out"
    fi
  fi
  exit "$status"
}

trap 'finish "$?"' EXIT
trap 'on_signal 129' HUP
trap 'on_signal 130' INT
trap 'on_signal 143' TERM
critical=1
mkdir "$lock" 2>/dev/null || fail "another launcher owns $lock, or a previous run requires cleanup"
locked=1
leave_critical

mkdir -p "$repo/bench-out"
run_stamp=$(date +%Y%m%dT%H%M%S)
run_dir="$repo/bench-out/side-by-side-$scale-$run_stamp"
mkdir "$run_dir"
out=$run_dir
exec >> "$out/launcher.log" 2>&1
log "Output: $out"

check_idle() {
  local other="$HOME/code/omes/.claude/worktrees/trafficprofile" processes pid cmd cwd port arm
  processes=$(ps -axww -o pid=,command= | awk '
    $2 !~ /(^|\/)(awk|sh|bash|zsh)$/ &&
      $0 ~ / run-scenario(-with-worker)?( |$)/ { print }') || fail "could not inspect active omes processes"
  while read -r pid cmd; do
    [[ "$pid" =~ ^[0-9]+$ ]] || continue
    cwd=$(lsof -anP -p "$pid" -d cwd -Fn 2>/dev/null || true)
    if [[ "$cmd " == *"$other/"* || "$cmd " == *"$other "* ||
          "$cwd"$'\n' == *$'\n'"n$other"$'\n'* || "$cwd" == *$'\n'"n$other/"* ]]; then
      fail "the other worktree has an active scenario (PID $pid)"
    fi
  done <<< "$processes"
  for arm in "${arms[@]}"; do
    arm_env "$arm"
    for port in "$ARM_PROM_BASE" "$((ARM_PROM_BASE + 2))"; do
      if lsof -nP -tiTCP:"$port" -sTCP:LISTEN; then
        fail "$arm omes metrics port $port is already in use"
      fi
    done
  done
}

prom_ready() {
  local job=$1 stock_port=$2 spec_port=$3 query
  query="up{job=\"$job\"} == 1"
  if [[ "$job" == omes ]]; then
    query="$query and (timestamp(up{job=\"$job\"}) >= $t0)"
  fi
  curl -q --noproxy '*' --max-time 5 -fsSG 'http://127.0.0.1:9290/api/v1/query' --data-urlencode "query=$query" |
    python3 -c '
import json, sys
job, stock, spec = sys.argv[1:]
expected = {(arm, f"host.docker.internal:{port + offset}")
            for arm, port in (("stock", int(stock)), ("spec", int(spec)))
            for offset in ((0, 2) if job == "omes" else (0,))}
data = json.load(sys.stdin)
samples = data["data"]["result"]
actual = {(s["metric"].get("arm"), s["metric"].get("instance"))
          for s in samples if float(s["value"][1]) == 1}
sys.exit(data["status"] != "success" or actual != expected or len(samples) != len(expected))
' "$job" "$stock_port" "$spec_port"
}

listener_pid() {
  lsof -nP -tiTCP:"${1##*:}" -sTCP:LISTEN | sort -u
}

check_server() {
  local arm=$1 pid address=$ARM_FRONTEND command
  pid=$(listener_pid "$address") && [[ "$pid" =~ ^[0-9]+$ ]] || fail "$arm needs exactly one frontend listener"
  command=$(ps -ww -o command= -p "$pid") || fail "cannot read $arm server command"
  [[ "$command" == "$ARM_SRC/temporal-server "* ]] || fail "PID $pid is not the prepared $arm server"
  "$here/arm_server.sh" "$arm" env --raw > "$out/$arm/server.env.raw"
  ps eww -o command= -p "$pid" | python3 -c '
import re, sys
command = sys.stdin.read()
for line in open(sys.argv[1]):
    key, value = line.rstrip("\n").split("=", 1)
    pattern = re.escape(key + "=" + value)
    if not re.search(r"(?<!\S)" + pattern + r"(?=\s|$)", command):
        sys.exit(f"server PID {sys.argv[2]} has unexpected {key}")
' "$out/$arm/server.env.raw" "$pid" || fail "$arm server environment verification failed"
  "${temporal_cli[@]}" --address "$address" operator cluster health || fail "$arm cluster is unhealthy"
  "${temporal_cli[@]}" --address "$address" operator namespace describe > /dev/null || fail "$arm default namespace is unavailable"
  server_pids+=("$pid")
  log "$arm frontend PID $pid uses the expected server environment and $DYNCFG"
}

check_program() {
  local arm=$1
  "${run_env[@]}" "$repo/workers/python/$ARM_PROGRAM/.venv/bin/python" - "$arm" > "$out/$arm/sdk-worker-keys.json" <<'PY'
import json
import sys
from importlib.metadata import distribution
from temporalio.worker import WorkerConfig

arm = sys.argv[1]
dist = distribution("temporalio")
source = json.loads(dist.read_text("direct_url.json") or "{}")
commit = source.get("vcs_info", {}).get("commit_id")
if sys.version_info[:2] != (3, 11):
    sys.exit(f"{arm}: expected the prepared Python 3.11 environment")
if arm == "stock" and (dist.version != "1.37.0" or source):
    sys.exit("stock: expected Temporal SDK 1.37.0 from PyPI")
if arm == "spec" and commit != "d57cfcf3cfe6b14d2e0093a8633224e3c3db401c":
    sys.exit("spec: expected the prepared speculative Temporal SDK")
print(json.dumps(sorted(WorkerConfig.__annotations__)))
PY
}

check_storage() {
  local arm kib
  for arm in "${arms[@]}"; do
    kib=$(gtimeout --kill-after=2s 10s "$here/arm_server.sh" "$arm" disk-free) ||
      fail "could not check $arm Postgres disk headroom"
    [[ "$kib" =~ ^[0-9]+$ ]] || fail "$arm Postgres reported an invalid free disk value"
    log "$arm Postgres volume free space: $kib KiB"
    # Reserve space for both clusters' WAL and cleanup on a shared Docker filesystem.
    (( kib >= 2 * 1024 * 1024 )) || fail "$arm Postgres has less than 2 GiB free"
  done
}

check_idle
command -v gtimeout >/dev/null || fail "gtimeout is required to bound snapshots"
for arm in "${arms[@]}"; do
  mkdir -p "$out/$arm/snap"
  "$here/arm_server.sh" "$arm" env > "$out/$arm/server.env"
  arm_env "$arm"
  check_server "$arm"
  check_program "$arm" || fail "$arm SDK verification failed"
done
diff -u "$out/stock/server.env" "$out/spec/server.env" || fail "normalized server settings differ"
arm_env stock
stock_prom=$ARM_PROM_BASE
stock_metrics=${ARM_METRICS%/metrics}
arm_env spec
spec_prom=$ARM_PROM_BASE
spec_metrics=${ARM_METRICS%/metrics}
prom_ready temporal-server "${stock_metrics##*:}" "${spec_metrics##*:}" ||
  fail "Prometheus must scrape both temporal-server targets"
log "Server environment, SDK pins and Prometheus preflight passed"

comparison_options=()
if (( mins >= 90 )); then
  comparison_options+=(--check-intervals)
  check_storage
fi

bin="$out/omes-bin"
GOFLAGS= go build -o "$bin" ./cmd/omes || fail "could not build omes"
rates=()
concurrency=()
for src in "${sources[@]}"; do
  stock="$out/stock/$src"
  spec="$out/spec/$src"
  mkdir "$stock" "$spec"
  python3 scripts/traffic_model/model.py configure --source "$src" --mode measured --scale "$scale" \
    --duration "${mins}m" --seed 1 --time-scale 1 --out "$stock/config.json" \
    --records-path "$stock/records.jsonl" > "$stock/configure.txt"
  cp "$stock/configure.txt" "$spec/configure.txt"
  read -r rate_flag rate concurrent_flag concurrent extra <<< "$(grep '^--max-iterations-per-second ' "$stock/configure.txt")"
  [[ "$rate_flag" == --max-iterations-per-second && "$concurrent_flag" == --max-concurrent &&
     "$concurrent" =~ ^[1-9][0-9]*$ && -z "$extra" ]] || fail "invalid model flags for $src"
  rates+=("$rate")
  concurrency+=("$concurrent")
  python3 - "$stock" "$spec" "$max_ms" <<'PY'
import json
import sys
from pathlib import Path

stock, spec = map(Path, sys.argv[1:3])
max_ms = int(sys.argv[3])
spec_settings = {"speculative": True, "speculative_max_ms": max_ms}
config = json.loads((stock / "config.json").read_text())
if not config["schedule"] or config.keys() & spec_settings.keys():
    sys.exit("expected a non-empty stock schedule without speculation settings")
(spec / "config.json").write_text(json.dumps({
    **config, **spec_settings, "records_path": str(spec / "records.jsonl"),
}) + "\n")
paired = []
for directory in (stock, spec):
    arm_config = json.loads((directory / "config.json").read_text())
    if arm_config.pop("records_path") != str(directory / "records.jsonl"):
        sys.exit(f"{directory}: unexpected records_path")
    paired.append(arm_config)
for key, value in spec_settings.items():
    actual = paired[1].pop(key)
    if type(actual) is not type(value) or actual != value:
        sys.exit(f"unexpected spec config field {key}")
if json.dumps(paired[0], sort_keys=True) != json.dumps(paired[1], sort_keys=True):
    sys.exit("stock and spec workload configs differ")
PY
  log "$src configs match with their arm-specific records paths and speculation settings accounted for"
done

run_time=${run_stamp##*T}
for arm in "${arms[@]}"; do
  arm_env "$arm"
  printf 'time,task_queue,rss_mib\n' > "$out/$arm/worker_rss.csv"
  for src in "${sources[@]}"; do
    run_id="ab-$arm-${src%%-*}-$run_time"
    directory="$out/$arm/$src"
    queue="omes-$run_id"
    count=$("${temporal_cli[@]}" --address "$ARM_FRONTEND" workflow count --query "TaskQueue = '$queue'") ||
      fail "could not check whether $queue is available"
    [[ "$count" == 'Total: 0' ]] || fail "$ARM_FRONTEND queue $queue already has executions or count failed validation"
    printf '%s\n' "$run_id" > "$directory/run_id"
    queues+=("$queue")
    directories+=("$directory")
    addresses+=("$ARM_FRONTEND")
    programs+=("$ARM_PROGRAM")
  done
done
check_idle
start_hash=$(shasum -a 256 "$DYNCFG")
log "Dynamic config at launch: $start_hash"
owner=$(python3 -c 'from uuid import uuid4; print(uuid4().hex)')
critical=1
caffeinate -i -w "$$" &
caffeinate_pid=$!
leave_critical
t0=$(date +%s)
for (( i=0; i<${#queues[@]}; i++ )); do
  arm=${arms[i / ${#sources[@]}]}
  arm_env "$arm"
  src_index=$((i % ${#sources[@]}))
  directory=${directories[i]}
  program=${programs[i]}
  settings=(TRAFFICPROFILE_WFT_SLOTS=8000 OMES_AB_OWNER="$owner"
    TRAFFICPROFILE_ACTIVITY_COUNTS_DIR="$directory" TRAFFICPROFILE_ACTIVITY_TIMES_DIR="$directory")
  if [[ "$ARM_SPEC" == 1 ]]; then
    settings+=(TRAFFICPROFILE_WFT_LEASE="$spec_wft_lease" OMES_WORKER_HEARTBEAT_INTERVAL_S=1)
  fi
  if [[ -n "$min_attempts" ]]; then
    settings+=(TRAFFICPROFILE_MIN_ATTEMPTS="$min_attempts")
  fi
  if [[ -n "$outage_availability" ]]; then
    # Same seed and start in both arms; outages begin after the 120 s startup checks.
    settings+=(TRAFFICPROFILE_OUTAGE_AVAILABILITY="$outage_availability" TRAFFICPROFILE_OUTAGE_DOWNTIMES_S="$outage_downtimes"
      TRAFFICPROFILE_OUTAGE_MODE="$outage_mode"
      TRAFFICPROFILE_OUTAGE_START=$((t0 + 120)) TRAFFICPROFILE_OUTAGE_SEED="$outage_seed"
      TRAFFICPROFILE_OUTAGE_INSTANCES="$outage_fleet")
  fi
  worker_options=(--language python --app trafficprofile --run-id "${queues[i]#omes-}"
    --server-address "${addresses[i]}" --dir-name "$program"
    --worker-max-concurrent-activities 1000 --worker-max-concurrent-workflow-pollers 5 --worker-max-concurrent-activity-pollers 5)
  critical=1
  "${run_env[@]}" "${settings[@]}" TRAFFICPROFILE_OUTAGE_INSTANCE="${sources[src_index]}-w0" \
    "$bin" run-scenario-with-worker "${worker_options[@]}" --scenario project \
    --max-iterations-per-second "${rates[src_index]}" --max-concurrent "${concurrency[src_index]}" \
    --duration "${mins}m" --timeout "$((mins + 10))m" --continue-on-iteration-failure \
    --prom-listen-address "127.0.0.1:$((ARM_PROM_BASE + 2 * src_index))" \
    --option "prebuilt-project-dir=$repo/workers/python/$program" \
    --option language=python --option project-name=trafficprofile --option "project-config-file=$directory/config.json" \
    > "$directory/omes.log" 2>&1 &
  drivers+=("$!")
  leave_critical
  for (( worker=1; worker<workers_per_source; worker++ )); do
    worker_log="$directory/worker-w$worker.log"
    critical=1
    # The project config belongs to the driver. Worker-only processes need the same program and queue.
    "${run_env[@]}" "${settings[@]}" TRAFFICPROFILE_OUTAGE_INSTANCE="${sources[src_index]}-w$worker" \
      "$bin" run-worker "${worker_options[@]}" > "$worker_log" 2>&1 &
    worker_pids+=("$!")
    worker_logs+=("$worker_log")
    leave_critical
  done
done
log "T0=$t0, launched ${queues[*]} with WORKERS_PER_SOURCE=$workers_per_source MIN_ATTEMPTS=${min_attempts:-unset} SPEC_WFT_LEASE=$spec_wft_lease"
[[ -z "$outage_availability" ]] ||
  log "Worker outages from $((t0 + 120)): availability $outage_availability per worker, downtimes_s=$outage_downtimes mode=$outage_mode seed=$outage_seed fleet=$outage_fleet"
log "Dashboard: http://localhost:3100/d/trafficprofile-ab?from=$((t0 * 1000))&to=$(((t0 + mins * 60) * 1000))"

start_snapshot() {
  local label=$1 arm pid index
  for index in 0 1; do
    arm=${arms[index]}
    pid=$(listener_pid "${addresses[index * ${#sources[@]}]}") || fail "cannot find $arm frontend listener"
    [[ "$pid" == "${server_pids[index]}" ]] || fail "$arm frontend listener changed during the run"
  done
  critical=1
  for arm in "${arms[@]}"; do
    env OMES_AB_OWNER="$owner" gtimeout --kill-after=5s 45s "$here/snap_arm.sh" "$arm" "$out/$arm/snap" "$label" &
    snapshots+=("$!")
  done
  leave_critical
}

finish_snapshot() {
  local label=$1 pid failed=0
  for pid in "${snapshots[@]}"; do
    wait "$pid" || failed=1
  done
  (( failed == 0 )) || fail "snapshot $label failed"
  snapshots=()
  log "Captured snapshot $label for both arms"
  if (( ${#comparison_options[@]} )); then
    check_storage
  fi
}

check_processes() {
  local i code phase=${1:-running}
  for (( i=0; i<${#drivers[@]}; i++ )); do
    if ! kill -0 "${drivers[i]}" 2>/dev/null; then
      code=0
      wait "${drivers[i]}" || code=$?
      if (( code == 0 )) && [[ "$phase" == finished ]]; then
        continue
      fi
      fail "${queues[i]} driver exited early (status $code), see ${directories[i]}/omes.log"
    fi
  done
  for (( i=0; i<${#worker_pids[@]}; i++ )); do
    if ! kill -0 "${worker_pids[i]}" 2>/dev/null; then
      code=0
      wait "${worker_pids[i]}" || code=$?
      fail "worker exited early (status $code), see ${worker_logs[i]}"
    fi
  done
}

check_workers() {
  python3 - "$out" "$workers_per_source" "$spec_wft_lease" "${directories[@]}" <<'PY'
import difflib
import json
import sys
from datetime import timedelta
from pathlib import Path

out = Path(sys.argv[1])
workers = int(sys.argv[2])
lease_seconds = float(sys.argv[3])
lease = timedelta(seconds=lease_seconds).total_seconds() if lease_seconds > 0 else None
directories = list(map(Path, sys.argv[4:]))
prefix = "trafficprofile worker config: "
configs = {}
for directory in directories:
    for worker in range(workers):
        stem = "omes" if worker == 0 else f"worker-w{worker}"
        log_path = directory / f"{stem}.log"
        if not log_path.exists():
            continue
        key = (directory, worker)
        with log_path.open(errors="replace") as log:
            for line in log:
                if not line.startswith(prefix) or not line.endswith("\n"):
                    continue
                config = json.loads(line[len(prefix):])
                if key in configs:
                    sys.exit(f"{log_path}: multiple worker configurations")
                suffix = "" if worker == 0 else f"-w{worker}"
                (directory / f"worker_config{suffix}.json").write_text(json.dumps(config, indent=2, sort_keys=True) + "\n")
                configs[key] = config
if len(configs) != len(directories) * workers:
    sys.exit(2)

stock_keys = set(json.loads((out / "stock/sdk-worker-keys.json").read_text()))
spec_keys = set(json.loads((out / "spec/sdk-worker-keys.json").read_text()))
expected = {
    "max_concurrent_workflow_tasks": 8000, "max_cached_workflows": 8000,
    "max_concurrent_activities": 1000,
    "max_concurrent_workflow_task_polls": 5, "max_concurrent_activity_task_polls": 5,
}
arm_size = len(directories) // 2
pairs = zip(directories[:arm_size], directories[arm_size:])
for stock_dir, spec_dir, worker in ((s, p, w) for s, p in pairs for w in range(workers)):
    instance = f"{stock_dir.name}-w{worker}"
    stock, spec = (configs[d, worker].copy() for d in (stock_dir, spec_dir))
    for directory, config, keys in ((stock_dir, stock, stock_keys), (spec_dir, spec, spec_keys)):
        queue = "omes-" + (directory / "run_id").read_text().strip()
        if config.pop("task_queue", None) != queue:
            sys.exit(f"{directory}: w{worker} started on the wrong task queue, expected {queue}")
        if config.keys() - keys:
            sys.exit(f"{directory}: w{worker} has unexpected worker keys {sorted(config.keys() - keys)}")
    if (spec.get("use_workflow_task_lease") is not True
            or "max_workflow_task_lease_duration" not in spec
            or spec["max_workflow_task_lease_duration"] != lease):
        sys.exit(f"{spec_dir}: w{worker} expected Workflow Task lease {lease!r}")
    allowed = sorted(spec.keys() & (spec_keys - stock_keys))
    for key in allowed:
        spec.pop(key)
    left, right = (json.dumps(c, indent=2, sort_keys=True).splitlines() for c in (stock, spec))
    if left != right:
        print("\n".join(difflib.unified_diff(left, right, str(stock_dir), str(spec_dir), lineterm="")))
        sys.exit(1)
    for key, value in expected.items():
        if stock.get(key) != value:
            sys.exit(f"{instance}: expected worker {key}={value!r}, got {stock.get(key)!r} in both arms")
    print(f"{instance}: worker configs match; allowed differences: task_queue, {', '.join(allowed)}")
PY
}

record_rss() {
  local timestamp=$1 processes i arm prefix mib
  # Sum the Python worker processes sharing each queue, including their supervisors when enabled.
  processes=$(ps -axww -o rss=,command=)
  for (( i=0; i<${#queues[@]}; i++ )); do
    arm=${arms[i / ${#sources[@]}]}
    prefix="$repo/workers/python/${programs[i]}/.venv/bin/python -m apps.registry --app trafficprofile worker --task-queue ${queues[i]}"
    mib=$(printf '%s\n' "$processes" | awk -v prefix="$prefix" '
      { rss = $1; sub(/^[[:space:]]*[0-9]+[[:space:]]+/, "", $0) }
      index($0 " ", prefix " ") == 1 { total += rss; found = 1 }
      END { if (found) printf "%.1f", total / 1024 }')
    printf '%s,%s,%s\n' "$timestamp" "${queues[i]}" "$mib" >> "$out/$arm/worker_rss.csv"
  done
}

next_rss=$((t0 + 60))
sample_if_due() {
  if (( now >= next_rss )); then
    record_rss "$now"
    next_rss=$((t0 + ((now - t0) / 60 + 1) * 60))
  fi
}

start_snapshot 00
worker_ready=0
while :; do
  now=$(date +%s)
  (( now <= t0 + 120 )) || fail "startup timed out (worker configs ready: $worker_ready); check omes logs and Prometheus targets"
  sample_if_due
  check_processes
  if (( ! worker_ready )); then
    if check_workers; then
      worker_ready=1
    else
      result=$?
      (( result == 2 )) || fail "worker configuration verification failed"
    fi
  fi
  if (( worker_ready )) && prom_ready omes "$stock_prom" "$spec_prom"; then
    log "All worker configurations and four Prometheus driver scrape checks passed"
    break
  fi
  sleep 2
done
finish_snapshot 00

for (( k=1; k<=mins / 5; k++ )); do
  deadline=$((t0 + 300 * k))
  while :; do
    now=$(date +%s)
    sample_if_due
    check_processes
    (( now < deadline )) || break
    delay=$((deadline - now))
    (( delay <= 5 )) || delay=5
    sleep "$delay"
  done
  label=$(printf '%02d' "$k")
  start_snapshot "$label"
  finish_snapshot "$label"
done

check_processes finished
stop_runs || fail "could not stop owned processes"
check_final_hash || fail "dynamic config changed or could not be read"
summary_failed=0
for index in 0 1; do
  arm=${arms[index]}
  "$here/per_type.sh" "$arm" "$out/$arm" "${queues[@]:index * ${#sources[@]}:${#sources[@]}}" || summary_failed=1
done
terminate_runs
python3 "$here/compare_arms.py" "$out" "$(printf '%02d' "$((warm / 5))")" "$(printf '%02d' "$((mins / 5))")" \
  "${comparison_options[@]+"${comparison_options[@]}"}" ||
  fail "comparison failed, see $out/compare.md if available"
(( summary_failed == 0 )) || fail "per-type reporting failed"
(( ! cleanup_failed )) || fail "workflow cleanup was incomplete"
