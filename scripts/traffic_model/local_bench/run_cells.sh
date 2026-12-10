#!/bin/bash
# Run the all-types best-case benchmark at 0.1% production traffic, in real time,
# in the four SPEC/ACT test cells. Each cell runs one trafficprofile worker Job
# (IMAGE must contain apps/trafficprofile/best_case.py); one local runner process
# per arm sends that arm's traffic, and all four start at the same Unix second.
#
#   IMAGE=<ecr>/omes@sha256:... scripts/traffic_model/local_bench/run_cells.sh 7200 bench-out/cells-0p1-rt-01
#
# PYTHON may name an interpreter that already has the combined SDK on PYTHONPATH;
# by default the locked worker project builds it. CERT and KEY default to the
# shared cell client certificate; CT to ~/.cloud-tools/ct.py.
set -euo pipefail
duration=${1:?usage: run_cells.sh DURATION_SECONDS OUT_DIR}
out=${2:?usage: run_cells.sh DURATION_SECONDS OUT_DIR}
image=${IMAGE:?IMAGE must name the best-case worker image by digest}
cert=${CERT:-$HOME/cell.crt}
key=${KEY:-$HOME/cell.key}
ct=${CT:-$HOME/.cloud-tools/ct.py}
read -r -a python <<< "${PYTHON:-uv run --project workers/python --locked python}"
cd "$(git -C "$(dirname "$0")" rev-parse --show-toplevel)"

arms=(stock spec act combined)
contexts=(s-timli-stock-python s-timli-spec-1207 s-timli-act-1208 s-timli-spec-act-1208)
namespaces=(ns-timli-stock-python.e2e ns-timli-spec-1207.e2e ns-timli-act-1208.e2e ns-timli-spec-act-1208.e2e)
secrets=(ns-timli-stock-python-e2e-omes-worker tp-certs tp-certs tp-certs)
run=bc-$(date -u +%m%dt%H%M%S)
queue() { echo "omes-$run-$1"; } # OMES names a worker's queue omes-<run-id>
kube() { # context, kubectl args...
  local context=$1; shift
  "$ct" kubectl --context "$context" -d 8h "$@"
}
tctl() { # namespace, temporal args...
  local ns=$1; shift
  temporal "$@" --address "$ns.tmprl-test.cloud:7233" --namespace "$ns" \
    --tls-cert-path "$cert" --tls-key-path "$key" --command-timeout 20s
}

# One worker Job per cell: same image, slots and cache in every arm; arm features from env.
worker_job() { # index
  local arm=${arms[$1]} ns=${namespaces[$1]}
  ARM=$arm NS=$ns SECRET=${secrets[$1]} RUN=$run IMAGE=$image DEADLINE=$((duration + 3600)) python3 - <<'PY'
import json, os
arm, ns, run = os.environ["ARM"], os.environ["NS"], os.environ["RUN"]
spec, act = arm in ("spec", "combined"), arm in ("act", "combined")
env = {"PYTHONDONTWRITEBYTECODE": "1", "TRAFFICPROFILE_WFT_SLOTS": "6000",
       "TRAFFICPROFILE_ACT": "1" if act else "0"}
if spec:
    env.update(TRAFFICPROFILE_WFT_LEASE="0", OMES_WORKER_HEARTBEAT_INTERVAL_S="1")
labels = {"run": run, "app": "bc-worker"}
pod = {
    "automountServiceAccountToken": False,
    "restartPolicy": "OnFailure",
    "tolerations": [{"effect": "NoSchedule", "key": k, "operator": "Equal", "value": "infra"}
                    for k in ("k8s.tmprl.cloud/node-type", "app")],
    "volumes": [{"name": "certs", "secret": {"secretName": os.environ["SECRET"]}}],
    "containers": [{
        "name": "omes", "image": os.environ["IMAGE"], "command": ["/app/temporal-omes"],
        "args": ["run-worker", "--language", "python", "--dir-name", "prepared", "--app", "trafficprofile",
                 "--run-id", f"{run}-{arm}", "--namespace", ns, "--server-address", f"{ns}.tmprl-test.cloud:7233",
                 "--tls", "--tls-cert-path", "/certs/tls.crt", "--tls-key-path", "/certs/tls.key",
                 "--worker-max-concurrent-activities", "1000",
                 "--worker-max-concurrent-workflow-pollers", "5", "--worker-max-concurrent-activity-pollers", "5",
                 "--worker-prom-listen-address", "0.0.0.0:9090"],
        "env": [{"name": k, "value": v} for k, v in env.items()],
        "volumeMounts": [{"name": "certs", "mountPath": "/certs", "readOnly": True}],
        "resources": {"requests": {"cpu": "1", "memory": "2Gi"}, "limits": {"cpu": "4", "memory": "8Gi"}},
    }],
}
print(json.dumps({"apiVersion": "batch/v1", "kind": "Job",
    "metadata": {"name": f"{run}-worker", "namespace": "omes", "labels": labels},
    "spec": {"backoffLimit": 1000, "activeDeadlineSeconds": int(os.environ["DEADLINE"]),
             "ttlSecondsAfterFinished": 86400,
             "template": {"metadata": {"labels": {**labels, "temporal_team": "saas"},
                          # Karpenter ignores safe-to-evict; consolidation would kill the worker mid-run.
                          "annotations": {"cluster-autoscaler.kubernetes.io/safe-to-evict": "false",
                                          "karpenter.sh/do-not-disrupt": "true"}},
                          "spec": pod}}}))
PY
}
delete_workers() {
  for context in "${contexts[@]}"; do
    kube "$context" --write -n omes delete jobs -l "run=$run" --ignore-not-found > /dev/null || true
  done
}

[ ! -e "$out" ] || { echo "$out already exists" >&2; exit 1; }
for ns in "${namespaces[@]}"; do
  running=$(tctl "$ns" workflow count --query "ExecutionStatus='Running'")
  [ "$running" = 'Total: 0' ] || { echo "$ns must be idle ($running)" >&2; exit 1; }
done
mkdir -p "$out"
git rev-parse HEAD > "$out/revision.txt"
git diff HEAD > "$out/working-tree.patch"
echo "$run" > "$out/run-id.txt"
echo "$image" > "$out/image.txt"

pids=()
cleanup() {
  for pid in ${pids[@]+"${pids[@]}"}; do kill -TERM "$pid" 2>/dev/null || true; done
  delete_workers
}
trap cleanup EXIT
for i in 0 1 2 3; do
  worker_job "$i" > "$out/worker-${arms[$i]}.json"
  kube "${contexts[$i]}" --write -n omes create -f - < "$out/worker-${arms[$i]}.json"
done

# Wait until every cell worker polls both its Workflow and Activity queues.
for i in 0 1 2 3; do
  for attempt in $(seq 120); do
    polls=$(tctl "${namespaces[$i]}" task-queue describe --task-queue "$(queue "${arms[$i]}")" -o json \
      | python3 -c 'import json,sys; d=json.load(sys.stdin); print(len({p.get("taskQueueType") for p in d.get("pollers") or []}))' || echo 0)
    [ "$polls" -ge 2 ] && break
    [ "$attempt" -lt 120 ] || { echo "${arms[$i]} worker never polled" >&2; exit 1; }
    sleep 5
  done
  echo "${arms[$i]} worker polling $(queue "${arms[$i]}")"
done

queues=()
for arm in "${arms[@]}"; do queues+=(--$arm-task-queue "$(queue "$arm")"); done
endpoints=()
for i in 0 1 2 3; do
  endpoints+=(--${arms[$i]} "${namespaces[$i]}.tmprl-test.cloud:7233" --${arms[$i]}-namespace "${namespaces[$i]}")
done
start_at=$(( $(date +%s) + 120 ))
echo "traffic starts at $(date -u -r "$start_at" +%FT%TZ) ($start_at)"
for arm in "${arms[@]}"; do
  PYTHONDONTWRITEBYTECODE=1 "${python[@]}" -u scripts/traffic_model/local_bench/spec_act_best_case.py \
    "${endpoints[@]}" "${queues[@]}" --external-workers --tls-cert-path "$cert" --tls-key-path "$key" \
    --arms "$arm" --start-at "$start_at" \
    --all-types --traffic-scale 0.001 --speculative-max-ms 60000 --server-lease-cap \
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
pids=()
# Long types keep running past the window; end only this run's queues, then remove the workers.
for i in 0 1 2 3; do
  tctl "${namespaces[$i]}" workflow terminate --query "TaskQueue='$(queue "${arms[$i]}")' AND ExecutionStatus='Running'" \
    --reason "best-case window ended" --yes > "$out/terminate-${arms[$i]}.log" 2>&1 || rc=1
done
echo "$rc" > "$out/exit-code.txt"
exit "$rc"
