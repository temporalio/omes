#!/bin/bash
# Run the all-types best-case benchmark at 0.1% production traffic, in real time,
# against the four SPEC/ACT test cells. One runner process (with its own worker)
# per arm, all released at the same Unix second.
#
#   scripts/traffic_model/local_bench/run_cells.sh 7200 bench-out/cells-0p1-rt-01
#
# PYTHON may name an interpreter that already has the combined SDK on PYTHONPATH;
# by default the locked worker project builds it. CERT and KEY default to the
# shared cell client certificate.
set -euo pipefail
duration=${1:?usage: run_cells.sh DURATION_SECONDS OUT_DIR}
out=${2:?usage: run_cells.sh DURATION_SECONDS OUT_DIR}
cert=${CERT:-$HOME/cell.crt}
key=${KEY:-$HOME/cell.key}
read -r -a python <<< "${PYTHON:-uv run --project workers/python --locked python}"
cd "$(git -C "$(dirname "$0")" rev-parse --show-toplevel)"

arms=(stock spec act combined)
namespaces=(ns-timli-stock-python.e2e ns-timli-spec-1207.e2e ns-timli-act-1208.e2e ns-timli-spec-act-1208.e2e)
endpoints=()
for i in 0 1 2 3; do
  ns=${namespaces[$i]}
  endpoints+=(--${arms[$i]} "$ns.tmprl-test.cloud:7233" --${arms[$i]}-namespace "$ns")
done
tctl() { # namespace, temporal args...
  local ns=$1; shift
  temporal "$@" --address "$ns.tmprl-test.cloud:7233" --namespace "$ns" \
    --tls-cert-path "$cert" --tls-key-path "$key" --command-timeout 20s
}

[ ! -e "$out" ] || { echo "$out already exists" >&2; exit 1; }
for ns in "${namespaces[@]}"; do
  running=$(tctl "$ns" workflow count --query "ExecutionStatus='Running'")
  [ "$running" = 'Total: 0' ] || { echo "$ns must be idle ($running)" >&2; exit 1; }
done
mkdir -p "$out"
git rev-parse HEAD > "$out/revision.txt"
git diff HEAD > "$out/working-tree.patch"

pids=()
cleanup() { for pid in "${pids[@]}"; do kill -TERM "$pid" 2>/dev/null || true; done; }
trap cleanup EXIT

start_at=$(( $(date +%s) + 120 ))
echo "traffic starts at $(date -u -r "$start_at" +%FT%TZ) ($start_at)"
for arm in "${arms[@]}"; do
  PYTHONDONTWRITEBYTECODE=1 "${python[@]}" -u scripts/traffic_model/local_bench/spec_act_best_case.py \
    "${endpoints[@]}" --tls-cert-path "$cert" --tls-key-path "$key" \
    --arms "$arm" --start-at "$start_at" \
    --all-types --traffic-scale 0.001 --speculative-max-ms 60000 --server-lease-cap --max-cached-workflows 6000 \
    --duration "$duration" --out "$out/run-$arm" > "$out/runner-$arm.log" 2>&1 &
  pids+=("$!")
done

# A runner that fails its capability check exits before T0; release none of the arms then.
while [ "$(date +%s)" -lt "$start_at" ]; do
  for i in 0 1 2 3; do
    kill -0 "${pids[$i]}" 2>/dev/null || { echo "${arms[$i]} exited before T0; see $out/runner-${arms[$i]}.log" >&2; exit 1; }
  done
  sleep 5
done

rc=0
for pid in "${pids[@]}"; do wait "$pid" || rc=1; done
trap - EXIT
# Long types keep running past the window; end only this run's queues.
for i in 0 1 2 3; do
  queue=$(python3 -c 'import json,sys; print(*json.load(open(sys.argv[1]))["queues"].values())' "$out/run-${arms[$i]}/run.json")
  tctl "${namespaces[$i]}" workflow terminate --query "TaskQueue='$queue' AND ExecutionStatus='Running'" \
    --reason "best-case window ended" --yes > "$out/terminate-${arms[$i]}.log" 2>&1 || rc=1
done
echo "$rc" > "$out/exit-code.txt"
exit "$rc"
