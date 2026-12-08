#!/usr/bin/env bash
# run_speculative.sh SOURCE SCALE MODE [WARMUP_S] [MEASURE_S] [CHAIN_MIN]
# run.sh against the speculative-execution server (frontend 7333, metrics 8100), MODE base|spec.
# spec sets "speculative": true in the config and turns on Workflow Task leases in the worker.
# Window = the last MEASURE_S seconds; server metrics and process CPU are snapshotted at both ends,
# then omes is stopped and the run's open workflows are terminated (no drain).
# Output: bench-out/spec-<source>-<scale>-<mode>-<timestamp>/{config.json,omes.log,window/,summary.json}.
set -euo pipefail
src="$1"; scale="$2"; mode="$3"; warm="${4:-600}"; meas="${5:-600}"; chain="${6:-10}"
addr=127.0.0.1:7333; metrics=http://127.0.0.1:8100/metrics
here="$(cd "$(dirname "$0")" && pwd)"
repo="$(cd "$here/../../.." && pwd)"
out="$repo/bench-out/spec-$src-$scale-$mode-$(date +%Y%m%dT%H%M%S)"
mkdir -p "$out/window"
cd "$repo"
pid=$(pgrep -f 'temporal-server --config-file .*/spec/data/server.yaml')
flags=$(python3 scripts/traffic_model/model.py configure --source "$src" --mode measured --scale "$scale" \
  --chain-minutes "$chain" --duration 1h --seed 1 --out "$out/config.json" --records-path "$out/records.jsonl" | tee "$out/configure.txt" | grep -- --max-iterations-per-second)
if [ "$mode" = spec ]; then
  python3 -c "import json,sys; p=sys.argv[1]; c=json.load(open(p)); c['speculative']=True; json.dump(c,open(p,'w'))" "$out/config.json"
  export TRAFFICPROFILE_WFT_LEASE=0 OMES_WORKER_HEARTBEAT_INTERVAL_S=1
fi
run_id="spec-${src%%-*}-${scale/./}-$mode-$(date +%H%M%S)"
echo "$run_id" > "$out/run_id"
# The SDK branch needs Python 3.11; omes-generated programs pin ~=3.10, so use the prepared program.
prog=project-build-speculative
# shellcheck disable=SC2086
caffeinate -i go run ./cmd/omes run-scenario-with-worker --scenario project --language python --app trafficprofile \
  --run-id "$run_id" $flags --duration "$((warm + meas))s" --timeout "$((warm + meas + 2400))s" \
  --continue-on-iteration-failure --server-address "$addr" --dir-name "$prog" \
  --option prebuilt-project-dir="$repo/workers/python/$prog" \
  --option language=python --option project-name=trafficprofile --option project-config-file="$out/config.json" \
  > "$out/omes.log" 2>&1 &
omes=$!
snap() { curl -sf "$metrics" > "$out/window/metrics.$1.txt"; ps -o time= -p "$pid" | tr -d ' ' > "$out/window/cpu.$1.txt"; date +%s > "$out/window/time.$1.txt"; }
sleep "$warm"; snap start
sleep "$meas"; snap end
kill "$omes" 2>/dev/null || true; wait "$omes" 2>/dev/null || true
temporal workflow terminate --address "$addr" --query "TaskQueue='omes-$run_id' AND ExecutionStatus='Running'" --reason "bench window over" --yes > "$out/terminate.txt" 2>&1 || true
python3 "$here/spec_window.py" "$out/window" | tee "$out/summary.json"
echo "$out"
