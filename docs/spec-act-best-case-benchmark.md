# Local SPEC and ACT workflow benchmark

The runner starts the same three workloads on four isolated task queues. Use
four instances of the same prototype Server build, with the same persistence
settings, to compare server metrics.

| Arm | Speculative prefix and Workflow Task leases | ACT progress commits |
| --- | --- | --- |
| `stock` | Off | Off |
| `spec` | On | Off |
| `act` | Off | On |
| `combined` | On | On |

The workloads use the existing three- and four-poll ChatGPT paid automation
fixtures and the 74-cycle Flora snapshot fixture. Paid uses a 0.1 time scale
(2-second poll intervals). Flora uses 0.01 (about six minutes to completion).
The runner delivers Flora's offset-zero signal with the start request so its
arrival cannot split a leased Workflow Task. All arms use a 15-second floor
for scaled Activity deadlines, which gives ACT its local processing and flush
windows. The simulated step durations are the same across arms.

The paid status Activity and Flora's last snapshot receive a Server schedule
even in SPEC arms. The paid benchmark records the emulated `p9` patch marker
just before the last poll's load. This lets the leased checkpoint schedule the
status Activity with no outstanding Local Activity. Flora still issues the
pending timer at close.

## Run

Use the combined `sdk-python-combined-progress-leases` checkout with its
matching compiled native bridge. A Python package that exposes the worker flag
with a bridge from another build can produce a different protocol path. The
local Server used for the benchmark was `ebaa8a8f20021abc607ab070088217509020bbb0`.
Set `frontend.WorkerHeartbeatsEnabled` and `frontend.WorkerCommandsEnabled` to
`true`, and set `history.workflowTaskMaxLeaseDuration` to `15m`. Enable
`history.enableWorkflowProgressCommit` on the ACT and combined servers. Register
the `default` namespace on each instance.

From the repository root, with the four local ports mapped as shown below:

```sh
sdk=/Users/timli/code/sdk-python-combined-progress-leases
uv venv --python 3.11 /tmp/omes-bestcase-python
uv pip install --python /tmp/omes-bestcase-python/bin/python \
  'nexus-rpc==1.6.0' 'protobuf>=4.21.12,<8' 'typing-extensions>=4.2,<5'

run_best_case() {
  env PYTHONDONTWRITEBYTECODE=1 \
    PYTHONPATH="$sdk:workers/python:workers/python/harness/src" \
    /tmp/omes-bestcase-python/bin/python \
    scripts/traffic_model/local_bench/spec_act_best_case.py \
    --stock 127.0.0.1:17233 --spec 127.0.0.1:17333 \
    --act 127.0.0.1:17433 --combined 127.0.0.1:17533 "$@"
}

run_best_case --duration 1 --flora-scale 0.0025 --out bench-out/spec-act-smoke
run_best_case --duration 3600 --interval 60 --out bench-out/spec-act-1h
```

The output directory must be new. The one-hour run starts one copy of each
workload per arm every minute, then drains the remaining workflows. The smoke
uses one copy per arm and shortens Flora to about 90 seconds.

`records.jsonl` records the Workflow Task count, speculative Activity tokens,
timers resolved before their lease checkpoint, and Activity results carrying
native `workflowProgressMetadata`. The terminal check requires a server-issued
token and a committed schedule in history. An ACT close also requires that the
terminal Activity result directly produced the workflow close. The runner
exports the histories, replays one history per workload and arm, and returns a
nonzero status if an execution, evidence check, or sample replay fails.
`summary.json` reports Workflow Tasks per completed workflow and the distribution
for each workload. On isolated servers, compare start/end deltas of
`service_requests{operation="CommitWorkflowProgress",service_name="frontend"}`
to verify the native RPC count.
