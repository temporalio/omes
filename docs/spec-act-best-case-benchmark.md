# Local SPEC and ACT workflow benchmark

The runner starts matching workloads on four isolated task queues. The default
suite contains two paid automation fixtures and a Flora snapshot fixture.
`--all-types` adds a suite covering every trafficprofile Workflow Type. Use
four instances of the same prototype Server build with the same persistence
settings to compare server metrics.

| Arm | Speculative prefix and Workflow Task leases | ACT progress commits |
| --- | --- | --- |
| `stock` | Off | Off |
| `spec` | On | Off |
| `act` | Off | On |
| `combined` | On | On |

The SPEC and combined arms mark timers and eligible Activities with scaled
waits of up to 10 seconds for speculative execution and request a maximum
Workflow Task lease of 10 minutes. All arms use a 10-second Workflow Task
timeout. The runner records these settings in `run.json`.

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
run_best_case --all-types --duration 1 --flora-scale 0.0025 --out bench-out/spec-act-all-types-smoke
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

## All trafficprofile types

`--all-types` registers 10 local Workflow Types with the `BestCase` suffix.
It starts 11 fixtures in each arm, including both paid poll counts. All arms
use the same source fixtures, payload sizes, timing and messages. The
benchmark compresses long timers and external offsets and removes injected
failures from Flora setup, Orbit root recovery, and Orbit VM on demand. These
changes represent favorable execution conditions. The 15-second deadline floor
also applies to configured Activity heartbeat timeouts in this suite.

| Workflow Type | Fixture and benchmark behavior |
| --- | --- |
| `AutomationEmojiGenerationWorkflowBestCase` | One Activity |
| `AutomationProcessorBestCase` | Five Activities and four short timers. The final Activity gets a schedule-only checkpoint. |
| `ChatGPTAutomationFreeWorkflowBestCase` | Three polls and a server-scheduled status Activity |
| `ChatGPTAutomationPaidWorkflowBestCase` | Three- and four-poll fixtures with a server-scheduled status Activity |
| `DotAutomationWorkflowBestCase` | The no-op signal arrives with the start. Startup and jitter timers use 2-second waits, and the final Activity gets a schedule-only checkpoint. |
| `DotDreamerWorkflowBestCase` | A post-start signal ends the workflow during the long timer wait. |
| `FloraWorkspaceSetupWorkflowBestCase` | One successful setup Activity |
| `FloraWorkspaceSnapshotWorkflowBestCase` | 74 timer and Activity cycles with a server-scheduled final Activity |
| `OrbitRootRecoveryWorkflowBestCase` | One successful recovery Activity |
| `OrbitVmOnDemandWorkflowBestCase` | 34 Activities, 18 timer starts, 10 fires, seven cancellations, and six Updates delivered in fixture order |

The benchmark replays one exported history per fixture and arm and checks
successful completion, Activity attempts, workload shape, and required
messages. The ChatGPT automation, Flora snapshot, AutomationProcessor, and
DotAutomation cases require an ACT close from the last Activity in ACT-enabled
arms. AutomationProcessor and DotAutomation emit three bookkeeping markers
before dispatch so the last Activity's checkpoint can anchor ACT. DotDreamer
closes on its `s1` signal after canceling the pending timer. In the combined
arm SPEC can finish an Activity before the Server schedules it, so the ACT
progress result count can be zero. Use the reported Workflow Task counts,
speculative attempts and timer firings, and ACT progress results to compare
each type.
`run.json`, `records.jsonl`, and `summary.json` include the Workflow Type for
each case. `--all-types` works with the runner's local workers or with `--external-workers`.

## Run all types against the four test cells

`run_cells.sh` runs `--all-types` at 0.1% of production traffic in real time
(`--traffic-scale 0.001`, `--speculative-max-ms 60000`, the Server's lease cap)
in the four test cells: `s-timli-stock-python`, `s-timli-spec-1207`,
`s-timli-act-1208` and `s-timli-spec-act-1208` (the `combined` arm). The
`BestCase` types live in `workers/python/apps/trafficprofile/best_case.py` and
register with the worker app, so the in-cell worker runs them.

The script creates one worker Job in each cell's `omes` namespace from `IMAGE`.
Every arm uses the same image, 6,000 Workflow Task slots and cache entries, and
1,000 Activity slots. The environment sets the arm: `TRAFFICPROFILE_WFT_LEASE=0`
(server lease cap) and a one-second worker heartbeat for SPEC, and
`TRAFFICPROFILE_ACT=1` for ACT. After the four workers poll, one local runner
process per arm starts that arm's traffic with `--external-workers`, all at the
same second. Each namespace must have no running workflows. The spec and
spec-act cells need `history.workflowTaskMaxLeaseDuration` set to `15m`.

```sh
IMAGE=450777629615.dkr.ecr.us-west-2.amazonaws.com/omes@sha256:<digest> \
  scripts/traffic_model/local_bench/run_cells.sh 7200 bench-out/cells-0p1-rt-01
```

Build `IMAGE` from a combined SDK worker image, such as
`omes:python-bench-20261209-spec-act-evictfix` (SDK `cf6b9d67`, native bridge
`38e79f31…`), with this branch's `workers/python/apps/trafficprofile`. The
script uses `~/cell.crt`, `~/cell.key` and `~/.cloud-tools/ct.py` unless `CERT`,
`KEY` and `CT` are set, and `uv run --project workers/python --locked python`
unless `PYTHON` names an interpreter with the combined SDK. After the window it
terminates the workflows still running on each arm's queue and deletes the
worker Jobs. Each `run-<arm>/window.json` holds the traffic window for the cell
metric queries.

## Run against test-cell workers

Use the same combined Python worker image in each cell, built with Python SDK
`cf6b9d67856a43882af5ec13f88880b4d93b0e26` and native Core
`cf43e8fe71d794d75e0bb487510640eef7b61443`. Set
`OMES_APP=trafficprofile` in the Python OMES container environment, or pass
`--app trafficprofile` to `temporal-omes run-worker`. Give each arm an isolated
namespace and task queue. OMES derives the queue as `omes-<run-id>` for a worker
started with `--run-id <run-id>` and queue suffixes disabled.

| Arm | `TRAFFICPROFILE_WFT_LEASE` | `OMES_WORKER_HEARTBEAT_INTERVAL_S` | `TRAFFICPROFILE_ACT` |
| --- | --- | --- | --- |
| `stock` | Unset | Unset | `0` |
| `spec` | `600` | `1` | `0` |
| `act` | Unset | Unset | `1` |
| `combined` | `600` | `1` | `1` |

Start the workers and confirm they are polling their queues. Run the driver
from the OMES repository root. The locked Python project builds the same SDK
and native Core as the worker image.

```sh
uv run --project workers/python --locked python \
  scripts/traffic_model/local_bench/spec_act_best_case.py --external-workers \
  --stock "$stock_address" --stock-namespace "$stock_namespace" --stock-task-queue "$stock_queue" \
  --spec "$spec_address" --spec-namespace "$spec_namespace" --spec-task-queue "$spec_queue" \
  --act "$act_address" --act-namespace "$act_namespace" --act-task-queue "$act_queue" \
  --combined "$combined_address" --combined-namespace "$combined_namespace" --combined-task-queue "$combined_queue" \
  --tls-cert-path "$cert_path" --tls-key-path "$key_path" \
  --duration 1 --flora-scale 0.0025 --out bench-out/spec-act-cell-smoke
```

If a cell has its own mTLS credentials, pass both `--<arm>-tls-cert-path` and
`--<arm>-tls-key-path` for that arm. `run.json` records the endpoint, namespace,
and queue per arm. The lease value in `run.json` is the expected worker
setting. Confirm the worker reports a 600-second lease in its resolved config
log in the SPEC and combined arms. The driver checks Activity completions
preceding their linked Workflow Task checkpoint for SPEC and uses workflow
progress metadata for ACT. Worker attempt and token fields are `null` with
`--external-workers`.
