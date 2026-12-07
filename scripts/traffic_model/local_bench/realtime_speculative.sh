#!/usr/bin/env bash
# realtime_speculative.sh [MINUTES] [SCALE] [MAX_MS]
# realtime.sh against the speculative-execution server (spec_server.sh: 7333, pprof 8036, metrics 8100,
# Postgres 5433) with speculation on: config "speculative": true and "speculative_max_ms" = MAX_MS
# (default 600000, waits up to 10 min), Workflow Task leases at the server cap (15m in
# dynamicconfig.spec.yaml), worker heartbeats every 1 s, and TRAFFICPROFILE_WFT_SLOTS slots and cache.
# Same load as realtime.sh: time_scale 1, both namespaces, window = minutes 30..MINUTES, then stop and
# terminate. Extra in window/: server metrics and process CPU at both ends (spec_window.py), and
# worker RSS once a minute. Output: bench-out/realtime-spec-<scale>-<timestamp>/.
set -euo pipefail
set -m  # each background job gets its own process group, so the stop reaches the worker and project server
mins="${1:-90}"; scale="${2:-0.001}"; max_ms="${3:-600000}"
addr=127.0.0.1:7333; metrics=http://127.0.0.1:8100/metrics
here="$(cd "$(dirname "$0")" && pwd)"
repo="$(cd "$here/../../.." && pwd)"
out="$repo/bench-out/realtime-spec-$scale-$(date +%Y%m%dT%H%M%S)"
mkdir -p "$out/window"
cd "$repo"
export TRAFFICPROFILE_WFT_LEASE=0 OMES_WORKER_HEARTBEAT_INTERVAL_S=1 TRAFFICPROFILE_WFT_SLOTS="${TRAFFICPROFILE_WFT_SLOTS:-8000}"
# The SDK branch needs Python 3.11; omes-generated programs pin ~=3.10, so use the prepared program.
prog=project-build-speculative
server_pid=$(pgrep -f "$HOME/code/spec/temporal/temporal-server" | head -1)
pids=(); queues=(); port=9191
for src in automations-us-prod flora-us-prod; do
  d="$out/$src"; mkdir -p "$d"
  flags=$(python3 scripts/traffic_model/model.py configure --source "$src" --mode measured --scale "$scale" \
    --duration "${mins}m" --seed 1 --time-scale 1 --out "$d/config.json" --records-path "$d/records.jsonl" \
    | tee "$d/configure.txt" | grep -- --max-iterations-per-second)
  python3 -c "import json,sys; p=sys.argv[1]; c=json.load(open(p)); c.update(speculative=True, speculative_max_ms=int(sys.argv[2])); json.dump(c,open(p,'w'))" "$d/config.json" "$max_ms"
  run_id="rts-${src%%-*}-$(date +%H%M%S)"
  echo "$run_id" > "$d/run_id"; queues+=("omes-$run_id")
  # shellcheck disable=SC2086
  caffeinate -i go run ./cmd/omes run-scenario-with-worker --scenario project --language python --app trafficprofile \
    --run-id "$run_id" $flags --duration "${mins}m" --timeout "$((mins + 10))m" \
    --continue-on-iteration-failure --prom-listen-address "127.0.0.1:$port" --server-address "$addr" \
    --dir-name "$prog" --option prebuilt-project-dir="$repo/workers/python/$prog" \
    --option language=python --option project-name=trafficprofile --option project-config-file="$d/config.json" \
    > "$d/omes.log" 2>&1 &
  pids+=($!); port=$((port + 2))
done
echo "started ${queues[*]} at $(date +%H:%M:%S)" | tee "$out/realtime.log"
# Worker memory: a leased task keeps its workflow cached for the whole wait.
( while sleep 60; do echo "$(date +%H:%M:%S) $(ps -axo rss=,command= | grep -E "$prog/.venv/bin/python -m apps.registry --app trafficprofile worker" | grep -v grep | awk '{printf "%d MB ", $1/1024}')"; done ) > "$out/window/worker_rss.txt" 2>&1 &
rss=$!
snap() { curl -sf "$metrics" > "$out/window/metrics.$1.txt"; ps -o time= -p "$server_pid" | tr -d ' ' > "$out/window/cpu.$1.txt"; date +%s > "$out/window/time.$1.txt"; }
sleep 1800
snap start
COMPOSE_FILE="$here/compose.spec.yml" PPROF_PORT=8036 "$here/capture.sh" "$out/window" "$(( (mins - 30) * 60 ))"
snap end
for p in "${pids[@]}"; do kill -TERM -- "-$p" 2>/dev/null || true; done
sleep 15
for p in "${pids[@]}"; do kill -KILL -- "-$p" 2>/dev/null || true; done
kill "$rss" 2>/dev/null || true
echo "stopped at $(date +%H:%M:%S)" | tee -a "$out/realtime.log"
for q in "${queues[@]}"; do
  temporal workflow count --address "$addr" --query "TaskQueue='$q' AND ExecutionStatus='Running'" | tee -a "$out/realtime.log"
  temporal workflow terminate --address "$addr" --query "TaskQueue='$q' AND ExecutionStatus='Running'" --reason "realtime_speculative.sh stop at ${mins}m" --yes \
    | tee -a "$out/realtime.log"
done
python3 "$here/spec_window.py" "$out/window" | tee "$out/window/spec_window.json"
echo "$out"
