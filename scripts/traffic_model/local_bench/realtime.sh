#!/usr/bin/env bash
# realtime.sh [MINUTES] [SCALE]
# Every workflow uncompressed (time_scale 1): Automations and Flora side by side on the local
# benchmark server, LANGUAGE (default python) workers. Captures minutes 30..MINUTES as a window,
# then at MINUTES (default 90) stops drivers and workers and terminates the workflows still open.
# Output: bench-out/realtime-<lang>-<scale>-<timestamp>/{window,<source>/}.
set -euo pipefail
set -m  # each background job gets its own process group, so the stop reaches the worker and project server
mins="${1:-90}"; scale="${2:-0.001}"; lang="${LANGUAGE:-python}"
here="$(cd "$(dirname "$0")" && pwd)"
repo="$(cd "$here/../../.." && pwd)"
out="$repo/bench-out/realtime-$lang-$scale-$(date +%Y%m%dT%H%M%S)"
mkdir -p "$out"
cd "$repo"
pids=(); queues=(); port=9091
for src in automations-us-prod flora-us-prod; do
  d="$out/$src"; mkdir -p "$d"
  flags=$(python3 scripts/traffic_model/model.py configure --source "$src" --mode measured --scale "$scale" \
    --duration "${mins}m" --seed 1 --time-scale 1 --out "$d/config.json" --records-path "$d/records.jsonl" \
    | tee "$d/configure.txt" | grep -- --max-iterations-per-second)
  run_id="rt-${src%%-*}-$(date +%H%M%S)"
  echo "$run_id" > "$d/run_id"; queues+=("omes-$run_id")
  # shellcheck disable=SC2086
  caffeinate -i go run ./cmd/omes run-scenario-with-worker --scenario project --language "$lang" --app trafficprofile \
    --run-id "$run_id" $flags --duration "${mins}m" --timeout "$((mins + 10))m" \
    --continue-on-iteration-failure --prom-listen-address "127.0.0.1:$port" \
    --option language="$lang" --option project-name=trafficprofile --option project-config-file="$d/config.json" \
    > "$d/omes.log" 2>&1 &
  pids+=($!); port=$((port + 2))
done
echo "started ${queues[*]} at $(date +%H:%M:%S)" | tee "$out/realtime.log"
sleep 1800
"$here/capture.sh" "$out/window" "$(( (mins - 30) * 60 ))"
for p in "${pids[@]}"; do kill -TERM -- "-$p" 2>/dev/null || true; done
sleep 15
for p in "${pids[@]}"; do kill -KILL -- "-$p" 2>/dev/null || true; done
echo "stopped at $(date +%H:%M:%S)" | tee -a "$out/realtime.log"
for q in "${queues[@]}"; do
  temporal workflow count --query "TaskQueue='$q' AND ExecutionStatus='Running'" | tee -a "$out/realtime.log"
  temporal workflow terminate --query "TaskQueue='$q' AND ExecutionStatus='Running'" --reason "realtime.sh stop at ${mins}m" --yes \
    | tee -a "$out/realtime.log"
done
echo "$out"
