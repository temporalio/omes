#!/usr/bin/env bash
# run.sh SOURCE SCALE [WARMUP_S] [MEASURE_S]
# One measured run against the local benchmark server: generates the config, drives load for
# WARMUP_S + MEASURE_S seconds (default 1800 + 1800), captures the last MEASURE_S as a window,
# then drains. Output: bench-out/<source>-<scale>-<timestamp>/.
set -euo pipefail
src="$1"; scale="$2"; warm="${3:-1800}"; meas="${4:-1800}"
here="$(cd "$(dirname "$0")" && pwd)"
repo="$(cd "$here/../../.." && pwd)"
out="$repo/bench-out/$src-$scale-$(date +%Y%m%dT%H%M%S)"
mkdir -p "$out"
cd "$repo"
flags=$(python3 scripts/traffic_model/model.py configure --source "$src" --mode measured --scale "$scale" \
  --chain-minutes 30 --duration 1h --seed 1 --out "$out/config.json" --records-path "$out/records.jsonl" | tee "$out/configure.txt" | grep -- --max-iterations-per-second)
run_id="bench-${src%%-*}-${scale/./}-$(date +%H%M%S)"
echo "$run_id" > "$out/run_id"
# shellcheck disable=SC2086
caffeinate -i go run ./cmd/omes run-scenario-with-worker --scenario project --language go --app trafficprofile \
  --run-id "$run_id" $flags --duration "$((warm + meas))s" --timeout "$((warm + meas + 2400))s" \
  --continue-on-iteration-failure --prom-listen-address 127.0.0.1:9091 \
  --option language=go --option project-name=trafficprofile --option project-config-file="$out/config.json" \
  > "$out/omes.log" 2>&1 &
omes=$!
sleep "$warm"
"$here/capture.sh" "$out/window" "$meas"
wait "$omes"; echo "omes exit=$?" | tee -a "$out/omes.log"
echo "$out"
