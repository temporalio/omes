# Namespace traffic benchmark — execution log

Every executed step of `docs/superpowers/plans/2026-12-04-namespace-load-and-cost.md` and every benchmark result, newest entries at the bottom of each section. Times are local (PST) on 2026-12-04 unless noted. Raw benchmark output lives in `bench-out/` (git-ignored); this file keeps the summaries.

## Environment

- Branch `trafficprofile`, worktree `.claude/worktrees/trafficprofile`, base `fde9262`. Nothing committed.
- Laptop: 18 cores, 36 GB. Go SDK v1.52.0. Temporal CLI 1.9.1 (dev server 1.32.0) for smoke runs.
- Local benchmark server: Temporal built from source at `de3cfe9d` (2026-11-17), single process, Postgres 16.8, 128 history shards.

## Phases 1–4: build and local smoke

| Step | Who | Result |
|---|---|---|
| 1.1 manifests | controller | Totals check printed `ok` |
| 1.2 rates, quotas, schedule | Haiku xhigh | 12 tests pass; all quota tables match |
| 6.2 cost functions | Haiku xhigh | Tests pass, Markdown output exact |
| 1.3 extract timelines | Sonnet | Reproduces every number in the sample table for all ten exports |
| 2.1 app skeleton and API | Sonnet | Tests and vet green. Controller fix: nonzero timers floored at 1 ms |
| 2.2 project driver | Sonnet | Tests green; config and records formats in `config.go` |
| 3.1 Setup, Recovery, Paid, Free | Haiku xhigh | Code from the plan, tests pass |
| 3.1 Processor, DotAutomation, Dreamer, Snapshot | Sonnet | Tests at sample-table counts |
| 3.1 OrbitVmOnDemand | Opus | 34 activities, 18/10/7 timers, 6 updates; updates made order-independent |
| (move) | controller | Work moved from `main` to the worktree |
| early smoke, 9 types | controller | All match; found extra `UPSERT_WORKFLOW_SEARCH_ATTRIBUTES` per version marker |
| fix: `version()` | controller | `SideEffect` instead of `GetVersion`; event counts then equal the source |
| 1.4 baseline, configure | Sonnet | Measured time_scale 0.00809935 (Automations), 0.05 (Flora) |
| 3.2 calibrated variants | Sonnet | Weighted means pass; Processor floor 4.00 vs 3.66 target |
| 4.1 smoke | Luna max fast | Stopped: Flora Setup failed at time_scale 0.001 (1 s floors invert its retry). Fix: Flora smoke at 0.01 |
| 4.1 smoke rerun | controller | All ten rows match the table |
| 4.2 reconcile | Luna max fast | 6 types: accepted 1, COMPLETED 1 |
| final review | Opus | 6 findings, all fixed: deadline floor min(unscaled, 10 s); driver sleeps through span before polling close; terminate on failed external call; reconcile filters by execution ID; `smoke-out/` ignored; incompressible payloads |
| 4.1 smoke after fixes | controller | All ten rows match again |

### Smoke result (local dev server, final run)

| Type | Events (source → smoke) | Activities | Timers s/f/c | Markers | Max attempt |
|---|---|---:|---|---:|---:|
| AutomationProcessor | 93 → 93 | 5 | 4/4/0 | 38 | 1 |
| ChatGPTAutomationPaidWorkflow | 58 → 58 | 4 | 3/3/0 | 14 | 1 |
| ChatGPTAutomationFreeWorkflow | 58 → 58 | 4 | 3/3/0 | 14 | 1 |
| DotAutomationWorkflow | 82 → 82 | 5 | 2/2/0 | 36 | 1 |
| DotDreamerWorkflow | 46 → 46 | 1 | 2/1/1 | 24 | 1 |
| AutomationEmojiGenerationWorkflow | 11 → 11 | 1 | 0/0/0 | 0 | 1 |
| OrbitVmOnDemandWorkflow | 310 → 305 | 34 | 18/10/7 | 10 | 2 |
| FloraWorkspaceSnapshotWorkflow | 822 → 823 | 74 | 75/74/0 | 2 | 1 |
| FloraWorkspaceSetupWorkflow | 11 → 11 | 1 | 0/0/0 | 0 | 2 |
| OrbitRootRecoveryWorkflow | 11 → 11 | 1 | 0/0/0 | 0 | 2 |

VM and Snapshot are open in the source; locally they complete after their last observed command (synthetic). VM groups some workflow tasks differently because the driver sends updates one at a time.

## Phase 4b: local benchmark

### Steps

| Time | Step | Result |
|---|---|---|
| 13:08 | `local_bench/server.sh up` | Postgres 16.8 and Prometheus up; schema created to latest version |
| 13:08 | `server.sh run` | Server up; metrics on :8000, pprof on :7936, Prometheus scraping |
| 13:08 | `temporal operator namespace create default` | Registered |
| 13:09 | quiet window `bench-out/quiet-1` | 300 s idle, 3 CPU profiles, Postgres snapshots |
| 13:14 | server restarted detached (`nohup`) | Background-task limit would have killed it mid-run |
| 13:14 | Run A, first attempt | Aborted after 1 min: namespace lacked `OmesExecutionID`, workflows untagged. Registered the attribute (`temporal operator search-attribute create --name OmesExecutionID --type Keyword`), terminated the ~130 leftover workflows |
| 13:15 | Run A: Automations at 0.1% (`run.sh automations-us-prod 0.001`) | Started: 2.149 starts/s target, max-concurrent 2,378, time_scale 0.0081. Workflows tagged. Measured window ≈ 13:46–14:16 |
| 13:18 | cleanup | Killed a worker and project server left over from the aborted attempt (they were polling the server) |
| 13:20 | step 6.1 (local) dispatched | Opus: CPU buckets, queries, `window.py`, Instrumentation section |
| 13:23 | web UI added (`compose.yml` service `ui`, http://localhost:8233) | Lists the run's workflows. It queries the server only while a page is open; closed during measured windows |
| 13:26 | `procstat_exporter.py` started (`server.sh exporter`, :9095), Prometheus job `bench-procstat` | Process CPU and RSS for temporal-server, worker, project-server and driver; Postgres commits, row inserts/updates/deletes and WAL bytes |
| 13:28 | Grafana added (`compose.yml` service `grafana`, http://localhost:3000), dashboard from `make_dashboard.py` | 12 panels; every query returns data |
| 13:31 | dashboard query fixes | Starts counted frontend only (history double-counted); closes use `workflow_success`. Starts read 2.146/s, matching the 2.149 target |
| 13:33 | `capture.sh` retries each CPU profile up to 3 times, 20 s apart | Go allows one CPU profile at a time, so a live flame graph during the window would otherwise drop a sample |
| 13:35 | dashboard rendered and checked | At 0.1% Automations: ~22 actions/s, ~2.15 starts/s, ~1 close/s (still ramping), top persistence ops (5 min rate) `UpdateWorkflowExecution` 31.8/s, `GetTimerTasks` 26.2/s, `GetTransferTasks` 13.5/s, `ReadHistoryBranch` 12.2/s |
| 14:16 | Run A measured window closed (13:45:55–14:15:55) | `capture.sh` wrote 6 CPU profiles and Postgres snapshots to `window/`; omes is in cooldown, waiting on 1,903 open workflows |
| 14:18 | step 6.1 (local) done | `buckets.json`, `queries.json`, `window.py` and `test_window.py` (36 tests pass), Instrumentation section; `window-summary.json` written for `quiet-1` and Run A |
| 14:22 | step 6.3 (local) dispatched | Codex gpt-6.2-sol high: `server_cost.py` main, tests, Run A report |
| 14:35 | plan: D7 and Phase 4c added (port to Python) | The exports' markers are `core_patch` (94) and `core_local_activity` (44), so the source runs a Core-based SDK. Go stays as the reference; Python measures from 4c on |
| 14:50 | step 6.3 (local) done | `server_cost.py` main + 3 tests (39 pass). Run A report `bench-out/automations-us-prod-0.001-20261204T131555/report.md`: CPU reconciliation PASS (343.454 = 61.663 exclusive + 281.791 shared + 0 unattributed, after 39.8 CPU-s quiet baseline). Timer queue latency not in the archive; from Prometheus for the window: p50 7.5 ms, p95 12.7 ms, p99 18.6 ms |
| 15:05 | workflow durations vs source (Run A, 7,734 workflows; Flora from the 0.01 smoke) | Long types within 1 s of the scaled source: Processor +0.97 s (+0.05%), Dot +0.95 s (+0.16%), Dreamer +0.02 s. Short types are not: Paid 3.12 s vs 0.57 s, Free 3.14 s vs 0.53 s, Emoji 0.049 s vs 0.013 s. Cause: the server fires any timer shorter than ~1 s at ~1 s (twenty-millisecond timers fire after 0.99–1.004 s; timers ≥ 1 s are within 3 ms). Flora smoke: VM exact, Setup and Root Recovery +1.2 s (1 s heartbeat/retry floors), Snapshot +1.5 s. The report's timer-queue latency (p50 7.5 ms) does not show this; lag must be measured as fired − (started + timeout) from histories. The omes process for Run A died at the session break: 1,302 Processor and 20 Dot workflows remain open without a worker |
| 15:20 | real-time run prepared (user: no compression, all ten types, stop at 90 min, Python) | Terminated the 1,322 Run A leftovers. `model.py configure --time-scale` added (1 = real time; max-concurrent capped at the schedule length), test added. `local_bench/realtime.sh`: both namespaces side by side at 0.1% (2.149 + 2.667 starts/s, 26,004 workflows), window = minutes 30–90, then stop and terminate open workflows. Exporter restarted. Waits for the Python port |
| 15:20 | Phase 4c started | 4c.1 (harness tagging) and 4c.2 (skeleton, helpers, Emoji) dispatched to Codex gpt-6.2-sol high in parallel |
| 15:40 | 4c.1 done | Python harness `ExecutionIDInterceptor` (client.py, wired in project.py Init); 13 harness tests pass, mypy clean. Live: Python helloworld via `run-scenario-with-worker --language python`, both workflows tagged with `OmesExecutionID` |
| 15:55 | 4c.2 done | `workers/python/apps/trafficprofile/` (api, config, activity, emoji, app), registry entry; 16 tests pass, mypy clean; Emoji counts equal Go |
| 16:00 | `version()` changed from `workflow.patched()` to a zero-length local activity | temporalio 1.31 (sdk-core flag `UpsertSearchAttributeOnPatch`, no opt-out) upserts `TemporalChangeVersion` per new patch; the ten source histories have 94 `core_patch` markers and 0 upserts. Avoids an extra event and visibility write per patch; marker name becomes `core_local_activity`. Plan 4c.2/4c.5 updated |
| 16:02 | 4c.3 dispatched (3 agents) | Luna max: Setup, Root Recovery, Paid, Free. Sol high: Processor, Dot, Dreamer. Sol high: VM, Snapshot |
| 16:10 | speculative-execution thread requested | User chose: once the Python port (4c.3, 4c.4) passes, local WIP commit on `trafficprofile`, then a new thread on branch `trafficprofile-speculative` to add `try_execute_locally` and workflow-task leases (sdk-python `klassenq/speculative-execution`) on its own server ports |
| 16:25 | 4c.3 Processor, Dot, Dreamer done | Counts equal Go: Processor 5 activities, timers 4/4/0, 38 markers; Dot 5, 2/2/0, 36; Dreamer 1, 2/1/1, 24; no upserts. Core elides a timer started and canceled in the same task (Dreamer with an early signal); Go emits both. The sampled path is unaffected |
| 16:25 | 4c.4 driver dispatched | Codex gpt-6.2-sol high |
| 16:35 | 4c.3 VM and Snapshot done | Counts equal Go: VM 34 activities, timers 18/10/7, 10 markers, 6 updates; Snapshot 74 activities, timers 75/74/0, 2 markers, 1 signal; synthetic completion with one timer pending; no upserts |
| 16:50 | 4c.4 driver done | `driver.py` + tests; 34 app tests pass, mypy clean; mocked run with 10,001 concurrent iterations wrote 10,001 records. Records appends are serialized through the asyncio executor; microsecond timestamps; `reconcile.py` reads them |
| 17:00 | 4c.3 Setup, Root Recovery, Paid, Free done | Counts equal Go: Setup and Recovery 1 activity each; Paid and Free 4 activities, timers 3/3/0, 14 markers (9 version + 5 local activities), no upserts. All 34 app tests pass, mypy clean |
| 17:02 | 4c.5 Python smoke started | Both namespaces in parallel against the local benchmark server (7233), `--language python`, histories to `smoke-out/py-*` |

### Results

| Run | Namespace | Scale | Achieved starts/s | Window | Server CPU | Top CPU bucket | Top persistence op | Notes |
|---|---|---|---|---|---|---|---|---|
| A | automations-us-prod | 0.1% | 2.148 | 13:46–14:16 | 383 CPU-s (0.21 cores) | runtime 58.9%, gc 10.5%, gRPC 8.5% | UpdateWorkflowExecution (89k calls) | 32.1 actions/s. Only ~18% of server CPU maps to an operation. Visibility writes lead Postgres time (9.0 s) and WAL (353 MB). Storage +138 MB, 121 MB in `history_node` |

## Phase 6: Temporal Cloud test cell

Cell `s-timli-oai-benchtest` (AWS us-west-2, template `v5-aws-prerelease`), namespace `ns-timli-oai-benchtest.e2e`, omes worker image `go-fde9262` (same commit as this worktree's base), scenario `throughput_stress`, run ID `marathon` (task queue `omes-cicd-go-marathon`).

| Time | Step | Outcome |
|---|---|---|
| ~13:00 | `ct scaffold environment create … --omes-image-tag go-fde9262` (dry run checked first; the first dry run still had the `<sha>-go-<sdkver>` placeholder) | Workflow `scaffold-v1/CreateCellTestEnvironment/aws/794038256379/us-west-2/s-timli-oai-benchtest` started |
| ~13:10 | local `ct` command exited 1 | Not a cell failure: `admintools` on control cell `s-a6001` restarted and cut the `kubectl exec` stream that `workflow execute` waits on. Workflow still running; do not re-run `create` |
| 13:45 | status check | `CreateCell` still waiting on control-plane request `DeployDataPlaneCell` (`in_progress`, started 21:03:36 UTC) |

## Speculative execution

Branch `trafficprofile-speculative`, worktree `.t3/worktrees/omes/trafficprofile-speculat-926673b0ae41897c`, base `45303ae`. The early prototype and solo runs predate the side-by-side commits. The `klassenq/speculative-execution` branches in Server, API, Core and sdk-python let workers run activities and timers marked `try_execute_locally=True` before the Workflow Task commits. `use_workflow_task_lease=True` lets one Workflow Task outlive its timeout.

### Setup

- **Server:** `temporalio/temporal@1f76b45` built with `CGO_ENABLED=0 go build ./cmd/server` in `~/code/spec/temporal`. Config `~/code/spec/data/server.yaml` is `config/development-sqlite-file.yaml` with every port moved off the benchmark server's: frontend gRPC 7333, HTTP 7343, history 7334, matching 7335, worker 7339, membership 7033–7039, metrics 8100, pprof 8036; SQLite files `~/code/spec/data/spec.db` and `spec-vis.db`; 1 history shard. Dynamic config = `development-sql.yaml` + `frontend.WorkerHeartbeatsEnabled`, `frontend.WorkerCommandsEnabled`, `frontend.enableServerVersionCheck: false`, Nexus callback template on 7343. Started with `nohup nice -n 5 ./temporal-server --config-file ~/code/spec/data/server.yaml --allow-no-auth start`; namespace `default` and `OmesExecutionID` registered with `--address 127.0.0.1:7333`.
- **SDK:** `uv add 'temporalio @ git+https://github.com/temporalio/sdk-python.git@d57cfcf3cfe6b14d2e0093a8633224e3c3db401c'` in `workers/python` (temporalio 1.37.0 from source; Rust 1.100 via Homebrew `rustup`, `RUSTUP_TOOLCHAIN=1.100`; build 3 min 23 s). The branch requires Python ≥ 3.11, so `requires-python` moved from `~=3.10.0` to `~=3.11.0` in `workers/python` and `workers/python/harness` (the Python image is already 3.11).
- **omes and Python 3.11:** omes generates its Python programs with `requires-python = "~=3.10"` (`features/sdkbuild/python.go`), which cannot install the branch. Runs use a prepared program instead, `workers/python/project-build-speculative/` (git-ignored by `project-build-*`; Python 3.11, the SDK pin and `omes` editable), passed as `--dir-name project-build-speculative --option prebuilt-project-dir=…`.
- **Switch (opt-in, off by default):**
  - `"speculative": true` at the top of the project config (`config.py`) → the driver sets `Input.speculative` → `decode_params` stores it in a context var → `start_activity` passes `try_execute_locally`, `new_timer` sets the SDK's timer options. `version()` (zero-length local activity) and `run_local_activity` are untouched. Off: same commands as before; the only change is a `"speculative": false` field (~20 bytes) in each workflow input.
  - Worker: `TRAFFICPROFILE_WFT_LEASE=<s>` (0 = server cap, 10 min) turns on `use_workflow_task_lease` and `max_workflow_task_lease_duration`; unset = stock worker. `OMES_WORKER_HEARTBEAT_INTERVAL_S` (harness) sets the Runtime's worker heartbeat interval; leases need heartbeats well inside the 10 s task timeout and the SDK default is 60 s. Speculative runs use `TRAFFICPROFILE_WFT_LEASE=0 OMES_WORKER_HEARTBEAT_INTERVAL_S=1`.
  - Timers: the only public route is `workflow.sleep(…, try_execute_locally=True)`, which issues its command a loop turn later and would reorder commands against the Go reference; `new_timer` instead sets the SDK's private `_TimerOptionsCtxVar` around `call_later` (marked `shortcut:` in `api.py`).
- **Scripts:** `scripts/traffic_model/speculative_counts.py` (per-type events, workflow tasks, and activities/timers resolved inside their own Workflow Task, from exported histories); `local_bench/run_speculative.sh` + `spec_window.py` (a copy of `run.sh` for 7333: metrics and server CPU snapshots at the window edges, then stop omes and terminate the run's open workflows; `run.sh` untouched).

### Steps

| Time | Step | Result |
|---|---|---|
| 15:14 | server branch cloned and built | `temporal-server` 1f76b45 |
| 15:16 | server started on 7333 (metrics 8100, pprof 8036, SQLite file) | namespace and `OmesExecutionID` registered |
| 15:17 | `brew install rustup`; `rustup toolchain install 1.100 --profile minimal` | rustc 1.100.1 |
| 15:18 | `uv add` SDK at d57cfcf3 | built and installed; Python 3.11 bump |
| 15:18 | app tests, harness tests, mypy | 7 app test modules failed to import: the branch's `nexus.temporal_operation` drops the `ctx` parameter and `TemporalStartOperationContext`. Fixed `nexus_service.py` (request ID from `nexus.info().request_id`). Then 39 app tests (34 + 5 new in `test_speculative.py`), 13 harness tests, mypy over all 40 worker modules: pass |
| 15:19 | doc `demo.py` against 7333 | run 1 "Workflow Tasks completed: 2" (worker heartbeat not yet registered, as the doc says), run 2 "Workflow Tasks completed: 1" |
| 15:19 | first smoke | failed: omes-built program pins Python ~=3.10, `apps` not importable. Fixed with the prepared program |
| 15:20 | smoke Automations, baseline | exit 0 (3 min 44 s) |
| 15:24 | smokes Flora baseline, Automations speculative, Flora speculative (parallel) | all exit 0 by 15:30. Core logs `TMPRL1104 Workflow task duration exceeded 5 seconds` for leased tasks (expected) |
| 15:32 | 0.1% comparison started: `run_speculative.sh <source> 0.001 base|spec 600 600 10`, four runs back to back | see below |
| 15:50 | user: repeat the real-time run (`LANGUAGE=python realtime.sh 90 0.001`, started 15:12:48 on the 7233 server) with speculation | Decisions (user): matched Postgres; start after the user's run ends; speculate short waits only; speculation-on run only, compared with the user's run (server de3cfe9d + temporalio 1.31 vs the branch builds: a confound) |
| 15:55 | `local_bench/spec_server.sh up`: Postgres 16.8 on 5433 (compose project `trafficprofile-spec`, own volume, same settings as `compose.yml`), schema from the branch source | created; the user's Postgres on 5432 untouched |
| 15:58 | user: speculation cut-off 10 min | `speculative_max_ms` (config and `Input`) added: with `speculative`, only activities and timers whose scaled wait is ≤ the limit are marked; an activity's wait includes its failing attempts (`fail_after_ms`, or `heartbeat_timeout_ms` for `heartbeat_timeout`), so Root Recovery (26 min failing attempt) stays on the server and Setup (22 s + 5 min heartbeat timeout) is speculative. Lease cap raised to 15m on this server (`history.workflowTaskMaxLeaseDuration` in `dynamicconfig.spec.yaml`). Snapshot's 599 s and 485 s timers are all under the cut-off, so each live Snapshot (~5,300 by minute 90) holds a leased task, a workflow-task slot and a cache entry for the whole wait: `TRAFFICPROFILE_WFT_SLOTS=8000` sets `max_concurrent_workflow_tasks` and `max_cached_workflows` (SDK defaults: slots from the tuner, cache 1,000). 41 app tests pass, mypy clean |
| 16:00 | `realtime_speculative.sh` (copy of `realtime.sh` for 7333; prom ports 9191/9193; `capture.sh` with `COMPOSE_FILE`/`PPROF_PORT` overrides; metrics + server CPU snapshots and worker RSS per minute) and a launcher queued | launches once the 4×20 batch and the user's `realtime.sh` have both exited: stops the SQLite server, starts `spec_server.sh run` (128 shards, connection limits and dynamic config as `server.sh`, plus the two speculative keys and the 15m lease cap), registers `default` and `OmesExecutionID`, reruns `demo.py`, then `realtime_speculative.sh 90 0.001 600000` |

### Smoke (plan 4c.5 commands with `--language python`, `--server-address 127.0.0.1:7333`)

Structural counts (`history_counts.py`) are identical with and without speculation for all ten types: activities, timers started/fired/canceled, markers, signals, updates, max attempt, all COMPLETED. Event totals and Workflow Tasks drop.

`in task` = resolved before its own Workflow Task committed (speculative). `server` = everything else; in a speculative run that is a handoff. Activity dispatch through matching = `poll_success{task_type="Activity"}` per task queue; every other activity was eager (`activity_eager_execution`) or speculative.

| Type | Events base → spec | WFT/run base → spec | Activities in task (spec) | Timers fired in task (spec) | Handoffs (spec): act + timer | Duration base → spec |
|---|---|---|---|---|---|---|
| AutomationEmojiGenerationWorkflow | 11 → 8 | 2 → 1 | 1/1 | – | 0 | 0.03 → 0.07 s |
| ChatGPTAutomationPaidWorkflow | 58 → 37 | 8 → 1 | 4/4 | 3/3 | 0 | 3.08 → 0.16 s |
| ChatGPTAutomationFreeWorkflow | 58 → 37 | 8 → 1 | 4/4 | 3/3 | 0 | 3.08 → 0.16 s |
| AutomationProcessor | 93 → 69 | 10 → 2 | 5/5 | 3/4 | 0 + 1 | 223.4 → 222.4 s |
| DotAutomationWorkflow | 82 → 64 | 8 → 2 | 5/5 | 1/2 | 0 + 1 | 73.8 → 72.8 s |
| DotDreamerWorkflow | 46 → 40 | 4 → 2 | 1/1 | 1/1 | 0 | 18.7 → 18.7 s |
| FloraWorkspaceSnapshotWorkflow | 823 → 382 | 149 → 2 | 74/74 | 73/74 | 0 + 1 | 360.8 → 360.4 s |
| OrbitVmOnDemandWorkflow | 311 → 281 | 50 → 40 | 11/34 | 5/10 | 23 + 5 | 156.3 → 156.3 s |
| FloraWorkspaceSetupWorkflow | 11 → 11 | 2 → 2 | 0/1 | – | 1 + 0 | 4.3 → 9.3 s |
| OrbitRootRecoveryWorkflow | 11 → 11 | 2 → 2 | 0/1 | – | 1 + 0 | 16.8 → 16.8 s |

Activity tasks dispatched through matching, per smoke run: Automations 0 → 0 (baseline: all 20 activities eager); Flora 3 → 3 (the second attempts of Setup and Root Recovery, and one VM retry). Eager dispatches: Automations 20 → 0, Flora 110 → 25 (the 25 handed-off activities). Workflow tasks added to matching: Automations 47 → 16, Flora 203 → 37.

Notes:
- Paid and Free: the baseline's 3.08 s is the server's ~1 s floor on sub-second timers (see 15:05 above); speculative timers fire on the worker at 21–51 ms for a 20 ms timer. At compressed scales speculation therefore also shortens these types' lifetimes and open inventory, not only their task count.
- Snapshot's 74 timer/activity cycles fit in one leased task (6 min < 10 min server cap); the remaining Workflow Task is the signal's.
- VM: every update (6) and the updates' release ends the leased task: History notifies the worker, the task completes, and in-flight speculative activities are adopted. Speculation still removes 10 of 50 tasks.
- Setup and Root Recovery (attempt 1 fails, attempt 2 succeeds): the speculative attempt-1 failure is not retried on the worker; the task stayed open for 8.0 s (Core's `TMPRL1104` reports `workflow_task_duration=8001`) and then handed the idle retry to the server, which dispatched it through matching. Setup took 5 s longer; no saving. These were the first tasks after worker start, so the lease may not yet have been granted.

### 0.1% comparison on the SQLite server (`run_speculative.sh … 600 600 10`)

Each run: 10 min warm-up, 10 min window, chains compressed to 10 min (`--chain-minutes 10`), then omes stopped and open workflows terminated. Speculative runs: every activity and timer speculative (`speculative_max_ms` 0), `TRAFFICPROFILE_WFT_LEASE=0` (server cap 10 min), SDK default workflow-task slots and cache. Window values from `spec_window.py` (server metrics on :8100 and `ps` CPU of the server process).

| Run | Starts in window | Closes | Server CPU | CPU ms / close | Persistence req / start | WFT completed / start | Activity polls (matching) | Eager activities |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| Automations base (15:32) | 1,291 | 1,302 | 76.9 s | 59.1 | 49.5 | 8.19 | 0 | 5,085 |
| Automations spec (15:52) | 111 | 109 | 38.5 s | 353 | 41.1 | 0.98 | 0 | 0 |
| Flora base (16:12) | 1,600 | 1,581 | 525.1 s | 332 | 272.6 | 57.02 | 1,017 | 45,674 |
| Flora spec (16:32) | 413 | 2 | 44.3 s | (22,130) | 22.0 | 0.20 | 3 | 66 |

**The speculative runs stalled; their per-start numbers are not comparable.** Start rates fell to 9% (Automations) and 26% (Flora) of target: omes reached max-concurrent (766 and 777 iterations open at cooldown) because the worker stopped making progress. Cause: with every wait speculative, each workflow sitting in a long scaled timer (Processor's 24 h timers ≈ 4 min at this scale, Snapshot's 8–10 min timers ≈ 25 s, Dreamer's 6 h timer) keeps its leased Workflow Task, and with it a workflow-task slot and cache entry, for the whole wait (up to the 10 min lease cap). Once the default slots are held by sleeping workflows, new and resumed workflows wait for a slot. Core logged `TMPRL1104 Workflow task duration exceeded 5 seconds` throughout. This is the limit the real-time run addresses with the `speculative_max_ms` cut-off and `TRAFFICPROFILE_WFT_SLOTS`. The Workflow Task count per start (8.19 → 0.98, 57.0 → 0.20) and persistence per start (49.5 → 41.1, 272.6 → 22.0) still show the direction, but the spec mix is skewed toward the workflows that did start and are mid-wait.

- 16:52 batch done. 16:53: the user's session started a second `realtime.sh 90 0.001` at 16:48:21 (`realtime-python-0.001-20261204T164821`); per the user's decision the speculative real-time run waits until it exits (~18:30).

### Real-time run with speculation (`realtime_speculative.sh 90 0.001 600000`)

| Time | Step | Result |
|---|---|---|
| 17:27 | launcher restarted | the first launcher hit the 90 min background-task limit while waiting (nothing had started); restarted with a 2 h limit |
| 18:21 | user's second `realtime.sh` exited | SQLite server stopped; `spec_server.sh run` (Postgres 5433, 128 shards); `default` and `OmesExecutionID` registered; `demo.py`: "Workflow Tasks completed: 2" then "1" |
| 18:21:55 | `realtime_speculative.sh 90 0.001 600000` started | task queues `omes-rts-automations-182155`, `omes-rts-flora-182155`. Window 18:51:55–19:51:55. First 100 s: Automations 2.11 starts/s (target 2.149), Flora 2.62 (target 2.667), no failed starts, workers ~70 MB each |
| 18:33 | health check | 2.2 and 2.7 starts/s, no failures; open 1,162 / 1,861; workers 183 / 98 MB |
| 18:43 | health check: 24 failed `OrbitVmOnDemandWorkflow` updates ("workflow execution already completed") | 87 of 97 VM workflows **failed**: the startup poll activity hit its 180 s **ScheduleToStart** timeout (`retryState` TIMEOUT). Flora had completed 0 workflows (Setup should complete ~0.9/s after 5 min); Automations 744. Matching on the Flora queue: 100 activity tasks dispatched (`poll_success`), backlog 2,819 |
| 18:47 | same check on the user's baseline (7233, read-only count queries, after that run ended) | `omes-rt-flora-151248`: **all 345 VM workflows Failed, 0 Setup Completed**. Not caused by speculation. Likely cause, common to both runs: Setup's first attempt (`fail_mode: heartbeat_timeout`) waits in `activity.wait_for_cancelled()` without heartbeating, so after the server's 5 min heartbeat timeout the worker never learns the attempt is over and keeps its activity slot (until `start_to_close` 30 min at most). At ~0.9 Setup starts/s the Flora worker's activity slots (the 100 dispatches suggest a default of 100) fill within minutes; every other Flora activity queues and VM's polls time out. Compressed runs hid this (1 s heartbeat floor). Automations is unaffected. Fix for a rerun of both: raise `--max-concurrent-activities` for the Flora worker, or end the `heartbeat_timeout` attempt locally after `heartbeat_timeout_ms` |
| 18:52 | run stopped (my misreading: the user asked to start a run now, and I took that as restart-with-fix after their answer; the user did not want this run stopped) | script, drivers, workers and project servers killed at 18:52:03, open workflows terminated. The window had just begun (18:51:55), so it has no window data; 30 min of load and records remain in the run directory |
| 18:55 | fix: `heartbeat_timeout` attempts end themselves | `activity.py`: the failing attempt waits for cancellation at most `heartbeat_timeout + 1 s`, then fails with retryable `HeartbeatTimeout` (server's timeout lands first; a speculative attempt is retried on the worker). Test added; 42 app tests pass, mypy clean. Not yet run |
| 18:54:55 | user: new 90-min run **without** the fix (same code as the stopped run, comparable with the user's baseline) | fix saved to `bench-out/heartbeat-fix.patch` and `activity.py`/`test_activity.py` restored; `realtime_speculative.sh 90 0.001 600000` started, queues `omes-rts-automations-185455`, `omes-rts-flora-185455`, window 19:24:55–20:24:55; first 100 s: 212 / 263 starts, no failures |

#### Stopped run (18:21:55–18:52:03): first 30 min against the user's baseline's first 30 min

Both runs start from an empty server, so these are warm-up totals, not steady state. Baseline = `realtime-python-0.001-20261204T151248` on 7233 (server de3cfe9d, temporalio 1.31), `increase(…[30m])` at 15:42:48 from the bench Prometheus; speculative = counters on 8100 at 18:51:55 since server start (18:21:3x; server CPU includes ~20 s of startup and the demo). Flora is broken in both (VM workflows fail on activity-slot starvation, see 18:47).

| First 30 min | Baseline (no speculation) | Speculative (≤ 10 min waits) | Change |
|---|---:|---:|---:|
| Starts | 8,667 | 8,665 | — |
| Closes | 1,039 | 1,052 | — |
| Server CPU | 463.2 s | 294.1 s | −37% |
| Server CPU per start | 53.4 ms | 33.9 ms | −37% |
| Persistence requests | 281,824 | 158,311 | −44% |
| Persistence requests per start | 32.5 | 18.3 | −44% |
| Workflow tasks completed | 24,265 | 8,116 | −67% |
| Workflow tasks per start | 2.80 | 0.94 | −67% |
| Activity tasks via matching | 134 | 154 | |
| Eager activity dispatches | 8,794 | 52 | |

Speculative run starts by type: Automations 3,882 (Processor 1,779, Paid 867, Dreamer 727, Dot 276, Free 137, Emoji 96), Flora 4,819 (Snapshot 1,740, Setup 1,628, Root Recovery 1,326, VM 125); 109 VM updates failed ("workflow execution already completed"). Worker RSS peaked at 345 MB. Worker CPU was not captured for the speculative run (the procstat exporter tracks the 7233 processes).

#### Real-time run 2 (18:54:55–20:25:10): measured window against the user's baseline

Window = minutes 30–90 in both: baseline 15:42:48–16:42:48 (`realtime-python-0.001-20261204T151248`, 7233, server de3cfe9d, temporalio 1.31; server counters from the bench Prometheus, process CPU from `bench_process_cpu_seconds_total`), speculative 19:24:55–20:24:55 (`realtime-spec-0.001-20261204T185455`, 7333, branch builds, `speculative_max_ms` 600000; counters from :8100, process CPU from `ps`). Postgres figures from each run's `pg_stat_statements` and `pg_sizes` snapshots at the window ends (same image and settings, separate containers). Same code as the user's run apart from speculation; Flora broken in both (activity-slot starvation, 18:47). Open at stop: 8,311 / 7,489 (baseline) and 8,313 / 7,488 (speculative).

| Window (60 min) | Baseline | Speculative | Change |
|---|---:|---:|---:|
| Starts | 17,336 | 17,337 | — |
| Closes | 2,229 | 2,227 | — |
| Server CPU | 1,896.6 s (0.53 cores) | 802.1 s (0.22 cores) | −58% |
| Server CPU per start | 109.4 ms | 46.3 ms | −58% |
| Persistence requests per start | 37.0 | 21.7 | −41% |
| Workflow tasks completed per start | 3.09 | 1.18 | −62% |
| Activity tasks via matching | 706 | 695 | −2% |
| Eager activity dispatches | 17,886 | 0 | |
| Postgres statements | 2,240,412 | 1,304,548 | −42% |
| Postgres execution time | 66.7 s | 74.1 s | +11% |
| Postgres WAL | 2,278 MB | 2,203 MB | −3% |
| Storage growth | 289.5 MB | 238.2 MB | −18% |
| Worker CPU | 1,847 s | not captured | |

- Server CPU and persistence calls fall with the Workflow Task count; WAL barely moves: the same history events are written, now in fewer, larger transactions (fewer statements, slightly more execution time).
- Confounds: server build and SDK version differ besides speculation; Flora's mix is distorted in both runs by the starved activity slots.
- `realtime_speculative.sh` exited before its summary: the Flora terminate batch hit "Max concurrent batch operations" and `pipefail` stopped the script. Terminated by hand and summarized with `spec_window.py`; the workers survived the process-group kill (as in the user's run) and were killed by name.
- **Correction (checked after the user asked where the baseline came from): the worker cache differs too.** The baseline (run 1) ran the committed 45303ae worker: Python's default 1,000-workflow cache against ~8k open workflows per queue. That cost 6,458 frontend `GetWorkflowExecutionHistory` calls in its window (full-history refetches after eviction). The speculative run set `TRAFFICPROFILE_WFT_SLOTS=8000` (cache 8,000) and had 0. Part of the −58% CPU and −41% persistence is therefore the cache, not speculation. The user fixed the cache (10,000) and activity slots (3,000) at 16:48, after run 1.
- The user's run 2 (`realtime-python-0.001-20261204T164821`, window 17:18:21–18:18:21) has 0 refetches, but it is not comparable with this run either: its Flora is healthy (8,086 closes against 2,229; 104,198 WFT completed, 6.01 per start; 1,229,572 persistence requests, 70.9 per start; 50,454 eager dispatches; server 1,249 CPU-s, workers 760 CPU-s), while this run had Flora starved. A matched comparison needs a speculative rerun with `--worker-max-concurrent-activities 3000` and a 10,000 cache, compared against run 2.

### Side-by-side (stock / spec)

Plan: `docs/superpowers/plans/2026-12-04-speculative-side-by-side.md`. Two arms at the same time: stock = server de3cfe9d + temporalio 1.37.0 (PyPI); spec = server 1f76b45 + SDK d57cfcf (1.37.0 tag + 23 commits, 0 behind). The requested server pins differ in ancestry, toolchain and dependencies as recorded below. Same worker settings and one shared dynamic config file.

| time | step | result |
|---|---|---|
| 2026-12-04 | stock SDK program `workers/python/project-build-stock` (Python ~=3.11.0, `temporalio==1.37.0`) | First `uv sync` installed the **git branch** as "1.37.0": the `omes` path dependency's `[tool.uv.sources]` git entry wins over the program's pin, and a root `temporalio = { index = "pypi" }` source alone does not override it. Fixed with `[tool.uv] override-dependencies = ["temporalio==1.37.0"]` plus the explicit PyPI index. Verified: lock source `registry = "https://pypi.org/simple"`, no `direct_url.json`, `start_activity` has no `try_execute_locally`. `import apps.registry` works (Nexus decorator warns: 2 annotated params, the branch signature). Workflows still pass `try_execute_locally` unconditionally, so the stock worker needs plan Task 1 before it can run. |
| 2026-12-04 | 1.1 Write compatibility tests | Added activity keyword omission, timer options omission and early unsupported-SDK rejection to `workers/python/apps/trafficprofile/tests/test_speculative.py`. |
| 2026-12-04 | 1.2 Observe compatibility failures | Three failures before the fix: unexpected activity keyword, timer options `TypeError`, and driver initialization did not raise. Bare `uv run pytest` hit a local shim with no pytest binary, so used `uv run --with pytest python -m pytest` with the same test selection. |
| 2026-12-04 | 1.3 Share the worker code | Added the SDK signature check and conditional activity/timer options in `api.py`, rejected unsupported configs in `driver.py` before it writes records, and moved the Nexus handler import inside `apps/worker/app.py`'s worker constructor. |
| 2026-12-04 | 1.4 Branch SDK and harness | Branch app: 45 passed, 10 subtests passed, including the worker config test from Step 1.6. Harness: 13 passed. Bare mypy could not import pytest, so ran `uv run --with pytest --with mypy python -m mypy apps/trafficprofile`: clean across 28 source files. |
| 2026-12-04 | 1.5 Stock SDK | `uv sync` completed and registry import printed `1.37.0` without the earlier Nexus warning. Lock source is `registry = "https://pypi.org/simple"`. Stock app: 41 passed, 4 SDK-specific tests skipped, 10 subtests passed, including the worker config test and unsupported-SDK rejection. Both worker programs use Python 3.11.16. |
| 2026-12-04 | 1.6 Resolved worker configuration | Logging test failed first because no matching stdout line existed. `app.py` now prints the resolved configuration as JSON once per Worker. The test uses a real Worker with the bridge stubbed and verifies 8,000 workflow slots and cache entries. Steps 1.4 and 1.5 covered the new test on both SDKs. An offline check with both prepared SDK programs confirmed 8,000 slots and cache entries, 100 activities, 5 workflow pollers and 5 activity pollers. The logged common fields were identical and only the four listed lease/speculation fields appeared on spec alone. |
| 2026-12-04 | 1.7 Record shared worker results | Recorded the compatibility changes, SDK pins, command adjustments and suite counts above. |
| 2026-12-04 | Task 1 review gate | gpt-6.2-sol, high, standard. Two findings addressed: provisioned pytest explicitly in the verification commands, and recorded the files and test counts. Sandbox check confirmed opt-in scheduling and a local version marker on both SDKs. Reruns passed on both SDKs, harness and mypy. |
| 2026-12-04 | 2.1 Copy the stock server tree | Copied the read-only devserver source into `~/code/spec/stock` excluding .git. The copied binary reports Temporal 1.33.0 and .sha `de3cfe9d19c05030674e27f95026287911e43d8b`. Spec source is `1f76b4542d05dbeca64e6f132a8f482f4b1e15a7` and its binary also reports 1.33.0. |
| 2026-12-04 | 2.2 Write arm setup | Added `arm_env.sh`, `compose.arms.yml`, and `arm_server.sh`. Both Bash syntax checks passed. Sourcing the settings for spec prints `127.0.0.1:7533 5435`. Compose resolves Postgres 16.8 at 5434 and 5435, with separate project names and fresh volumes. |
| 2026-12-04 | 2.3 Bring up the arms | Confirmed PID 14774 and its executable before sending TERM on 7333. Retired only Compose project `trafficprofile-spec`, with its pgdata volume retained. Created `tp-stock` and `tp-spec` on fresh volumes. Started both servers with nohup and new process sessions after the command runner reaped the first bare background launch. Logs are `~/code/spec/data/{stock,spec}-{up,server}.log`. |
| 2026-12-04 | 2.4 Verify the servers | Both SERVING. Exact persistence sample counts were 49 stock and 56 spec at check time. Both processes have the same absolute dynamic config path, gauges reported dynamic_config_update_failure=0, normalized env diff was empty, and the other frontend PID was still 76380. Stock warned on `history.workflowtaskmaxleaseduration`. Stock and spec logged 15 and 3 transient shard-initialization errors respectively, all within the first second. No recurring errors during verification. |
| 2026-12-04 | 2.5 Record ports and SHA | Stock PID 8768: frontend 7433/7443, metrics 8400, pprof 8436, Postgres 5434. Spec PID 6854: frontend 7533/7543, metrics 8500, pprof 8536, Postgres 5435. Binaries and SHAs in 2.1. Internal frontend ports are configured for both arms and unused by the default Temporal service set. |
| 2026-12-04 | Task 2 review gate | gpt-6.2-sol, high, standard. Six findings addressed. Verified and explicitly pinned the retired Compose project with its volume retained, cleared inherited server config/service selectors, confirmed fresh arm volumes, validated both schema versions (1.19/1.15) and pg_stat_statements, used retry-safe schema setup, checked exact counters and dynamic config gauges, and fixed config resolution after caller cwd changes. Re-ran syntax, env/path, health, schema and volume checks. |
| 2026-12-04 | 3.1 Exercise the dashboard self-check | Generator self-check failed before implementation with NameError as expected. |
| 2026-12-04 | 3.2 Generate the dashboard | `make_dashboard_ab.py` writes valid `grafana-ab/dashboards/ab.json` with 6 stat panels and 14 time-series panels. All 33 targets aggregate by arm; JSON generation and parsing completed quietly. |
| 2026-12-04 | 3.3 Parameterize the exporter | Exporter argv self-check passes with both a simulated unset env and tp-stock settings. In the live probe at 9999, stock emitted 39 bench samples including selected Temporal CPU and `executions` updates. The probe was stopped. No live exporter was started with defaults. |
| 2026-12-04 | 3.4 Bring up and verify the monitoring targets | Started exporters via nohup in new process sessions, PIDs 10256 (9495) and 10257 (9595). `tp-monitor` started on loopback (Prometheus 9290, Grafana 3100). Prometheus has one up temporal-server and procstat target per arm; both omes targets per arm are down pending a run. Grafana API and dashboard route returned 200. The protected 9090/3000 listeners stayed on the same Docker PID 31468. |
| 2026-12-04 | 3.5 Inspect the Grafana dashboard | Opened `/d/trafficprofile-ab` in the browser. Both arms render in all 20 panels, including separate N/A values when zero starts make the five ratios undefined. All 33 live queries executed successfully. Verified stock blue/spec orange in the legend and no No data on the time series. |
| 2026-12-04 | 3.6 Launcher hook | Deferred with Task 6 as specified. The current Prometheus query `count by (arm)(up{job="temporal-server"}==1)` returns both arms. |
| 2026-12-04 | 3.7 Record monitor files and ports | `compose.monitor.yml`, `prometheus.ab.yml`, `grafana-ab/`, `make_dashboard_ab.py`, `procstat_exporter.py`, and arm exporter settings provide http://localhost:3100/d/trafficprofile-ab. Monitor startup and exporter logs are in `~/code/spec/data/`. |
| 2026-12-04 | Task 3 review gate | gpt-6.2-sol, high, standard. Four findings addressed: suppressed unscoped driver samples in arm mode, removed server-process zero fallback, displayed separate N/A fields in idle ratio panels, and ranked top-N operations over the selected range. Re-ran both self-checks, live probe (39 samples), all 33 queries, top-N range checks, target and HTTP checks, and all 20 browser panels. Exporters now run as stock PID 13054 and spec PID 13063. |
| 2026-12-04 | 4.1 Write per-arm snapshots | Added executable `snap_arm.sh ARM DIR LABEL` with arm-scoped metrics, listener CPU time, epoch and four Postgres CSVs. The script stages results so acquisition failures publish no files. `bash -n` passed. |
| 2026-12-04 | 4.2 Verify live snapshots | Stock snapshot had all seven non-empty files. Its table CSV has one header, 43 table rows across temporal and temporal_visibility, and all three required relations. A mocked failed scrape left an existing snapshot file unchanged and published no new files. |
| 2026-12-04 | Task 4 review gate | gpt-6.2-sol, high, standard. Three findings addressed. Publication rollback restored all seven previous files when a WAL move was forced to fail, colliding directories were rejected, and header-only table CSVs were rejected. Re-ran Bash syntax and the live seven-file check, including both databases and required tables. |
| 2026-12-04 | 5.1 Check retained metric names | Ran the plan's grep on the retained real metrics. Confirmed matching poll_success task_type values Activity and Workflow, frontend service_requests operations, history workflow close counters, and activity_eager_execution. |
| 2026-12-04 | Binary provenance audit | Both binaries embed the requested SHAs. `git cat-file -p` shows the direct parent of spec 1f76b45 is `f0d313442c0d6ced4e1ade7e68aa82e9dc58abe1`, disproving the plan's one-commit comparison to stock de3cfe9d. Stock uses Go 1.27.3 and spec uses Go 1.27.4. Their go.mod files also differ in non-prototype dependencies, including the OpenTelemetry metrics exporter, x/sync and x/text. Spec embeds `vcs.modified=true`; its tracked source is currently clean. The requested binaries remain running. A matched server baseline is needed before attributing Task 6 or 7 results solely to speculation. |
| 2026-12-04 | 5.2 Write comparison fixtures | Added eight unittest cases covering all requested assertions plus matching labels, schema size shrinkage, grouped-counter resets, zero starts and CLI report behavior. |
| 2026-12-04 | 5.3 Observe failing import | `python3 -m unittest test_compare_arms -v` failed with expected ModuleNotFoundError before the implementation existed. |
| 2026-12-04 | 5.4 Implement comparison | `compare_arms.py` reads seven-file snapshots, checks deltas and start validity, and writes compare.md and compare.json. CLI check read real idle snapshots and retained both output files on gate failure. In scratch fixtures, 100 paired starts passed and 13 seconds of first-start skew failed while still writing both reports. |
| 2026-12-04 | 5.5 Run comparison tests | Ran all eight tests successfully on Python 3.9.6. No workload was launched. |
| 2026-12-04 | Task 5 review gate | gpt-6.2-sol, high, standard. Two findings addressed. Counter checks now retain the full Prometheus label set before aggregation, and first-start skew uses the first start or signal-with-start record in each source instead of the first generic call. Both regressions failed before the fix and passed afterward. All eight tests and the CLI smoke checks passed, and the legacy spec_window output still matches all 11 retained fields. |
| 2026-12-04 | 6 pilot prerequisites | Both arms reported SERVING, and Prometheus saw both server and procstat targets up. The normalized server env diff was empty. Both listening PIDs used the same absolute dynamic config path. The four omes scrape ports were free, and a loopback HTTP probe reached the host from the Prometheus container. Verified both installed SDK sources and Python 3.11.16. Go CLI tests and all eight comparison tests passed. The model suite passed 14 of 15 tests. The existing smoke fixture assertion differed only in the absolute `records_path` for this worktree. Both measured schedules used an explicit path and included all ten workflow types across the two sources. |
| 2026-12-04 | 6 register benchmark namespace | The two fresh servers contained only `temporal-system`. Created and verified `default` with identical 72-hour retention on 7433 and 7533. Both traffic sources use this Temporal namespace and separate task queues, matching the baseline setup. |
| 2026-12-04 | 6.1 Launcher and per-type report | Added `side_by_side.sh` and `per_type.sh`. macOS Bash 3.2 syntax, invalid arguments, exact resolved SDK settings, and an offline export of two histories sharing an ID passed. Live per-type SQL on both empty arms returned the expected CSV schema. The launcher validates the two arm-specific record paths separately when comparing workload configs. |
| 2026-12-04 | Task 6 launcher review | gpt-6.2-sol, high, standard. Five findings. Verified exact per-arm server runtime environment before frontend calls, tagged owned process groups and verified live members before signaling, combined both queues per arm into one termination batch with count verification, and bounded snapshots and per-type SQL. Scoped mock tests rejected the wrong database port, reached a surviving snapshot child, skipped a reused PID, and verified one batch per arm. The interval trend check is handled separately for the main run. |
| 23:19:26 PST | 6.2–6.3 Start pilot | Confirmed the protected worktree had no active scenario. Launched `side_by_side.sh 20 0.001 600000 10` from `db2cb5d` in a detached session with a one-hour timeout, supervisor PID 50942. Artifacts are in `bench-out/side-by-side-0.001-20261204T231920`. Snapshot 00 completed for both arms. The measured window is 23:29:26–23:39:26 PST. |
| 23:19 PST | 6.4 Live pilot startup checks | All four drivers recorded successful starts. Stock workers 51455 and 51456 had only `TRAFFICPROFILE_WFT_SLOTS=8000` among the benchmark variables. Spec workers 51463 and 51460 also had lease 0 and heartbeat interval 1 s. The resolved worker config and all four omes Prometheus target checks passed. First-start skew by source was 0.020 s for Automations and 0.235 s for Flora. |
| 23:23 PST | Prepare main-run validity analysis | Added an optional comparison of every adjacent five-minute snapshot and first-to-last ratios. The three-argument pilot invocation retains its existing report on valid input. Independent review by gpt-6.2-sol found three gaps. Added checks for duplicate timestamps and malformed Postgres CSV, and included the informational solo baseline ratios. All 13 comparator tests passed, including the 06–120 main window. |
| 23:39–23:41 PST | 6.5 Validate completed pilot | Both 601-second measurement snapshots closed with 2,890 stock and 2,889 spec starts, 0.035% apart. First starts were 0.091 s apart. All ten workflow types appeared in both visibility reports. Both history summaries regenerated from 120 histories. Spec had fewer completed workflow tasks per start and zero eager activities during measurement. The dynamic config SHA-256 matched at launch and end. The launcher verified both cleanup batches and exited valid. |
| 23:41 PST | 6.6 Review and record the pilot | Independent review by gpt-6.2-sol, high, standard, passed all Task 6 checks. No blocking findings. Both arms had 64 failed Orbit VM workflows and no successful Flora closes. Spec had 47 eager activities before the measurement window. The measured database growth of 240 MiB projects to about 14.0 GiB over ten hours. See [the pilot report](trafficprofile-side-by-side-pilot.md). |

#### Pilot headline per start (minutes 10–20)

| Metric | Stock | Spec | Spec vs stock (Δ%) |
| --- | ---: | ---: | ---: |
| persistence.total | 33.7744 | 18.4361 | -45.4% |
| persistence.UpdateWorkflowExecution | 8.75502 | 3.05469 | -65.1% |
| persistence.CreateWorkflowExecution | 1 | 1 | +0.0% |
| persistence.AppendHistoryNodes | 0 | 0 | — |
| wft.completed | 2.92111 | 1.01419 | -65.3% |
| wft.polls | 2.92076 | 1.01281 | -65.3% |
| activity.polls | 0.0155709 | 0.017307 | +11.1% |
| activity.eager | 1.03668 | 0 | -100.0% |
| pg.temporal.xact_commit | 90.326 | 53.8387 | -40.4% |
| pg.temporal.rows_written | 58.9896 | 28.1443 | -52.3% |
| pg.table.temporal.executions.n_tup_upd | 8.74567 | 3.05746 | -65.0% |
| pg.wal_bytes | 108895 | 106619 | -2.1% |
| pg.temporal.bytes | 16162.9 | 13511.6 | -16.4% |
| pg.temporal_visibility.bytes | 29539.4 | 27825.6 | -5.8% |
| server_cpu_s | 0.0422249 | 0.0294012 | -30.4% |

#### Ten-hour main run

| time | step | result |
|---|---|---|
| 23:42 PST | 7.1 Main-run protections and preflight | The pilot had no running workflows after cleanup. The two Postgres containers reported 15.76 GiB free on their shared Docker filesystem. The pilot measured 14.0 GiB of projected database growth over ten hours. The launcher now runs interval validation on full-length runs and checks free space before launch and at every snapshot. It stops owned workloads if available space falls below 2 GiB. Cleanup resumes after an interrupted batch submission. Bash syntax, all 13 comparator tests, and the free-space boundary checks passed. |
| 23:42:56 PST | 7.1 Launch ten-hour main run | Started `side_by_side.sh 600 0.001 600000 30` at commit `8245a04` in a detached session with an 11-hour timeout, supervisor PID 65545. Artifacts are in `bench-out/side-by-side-0.001-20261204T234246`. The load window ends December 5 at 09:42:56 PST, with measurement starting at 00:12:56 PST. Verified both server environments and matching config SHA-256, four live omes targets, four live worker environments, and snapshot 00 on both arms. First-start skew by source was 0.007 s for Automations and 0.078 s for Flora. Go build metadata records revision `8245a04` with `vcs.modified=true` in the worktree carrying earlier solo benchmark files. |
| Dec 5 06:22:57 PST | 7.1 Main run stopped at minute 400 | Both arms completed snapshot 80. The shared Docker filesystem had 2,044,596 KiB free (1.95 GiB), triggering the 2 GiB stop threshold. The launcher stopped its four workloads, verified zero running workflows after both termination batches, and exited invalid because the ten-hour window was incomplete. Snapshots 00–80 are retained. At the 08:34 PST check, all four omes targets were down and both Temporal and procstat targets remained up. |
| Dec 05 14:19:33 PST | Benchmark namespace retention | After Docker Desktop expanded the disk image, started only the stock and spec Postgres containers on their existing volumes. Both recovered and reported about 279 GiB free. Updated the `default` namespace from 72 h to 12 h on both benchmark servers and verified 43,200 s on each. Workflows that closed before the change retain their original cleanup timers. |

#### Eighteen-hour main run

| time | step | result |
|---|---|---|
| Dec 5 14:23:36 PST | First launch blocked before load | Started the benchmark Prometheus and Grafana after the Docker resize. Both Temporal servers were healthy, both namespaces had 12 h retention, and the Docker filesystem had about 279 GiB free. Launched `side_by_side.sh 1080 0.001 600000 30`. All four Python project Init requests exceeded the 4 MiB gRPC limit. Their serialized sizes ranged from 4,586,588 to 6,996,576 bytes. No workflow starts were recorded and all four queues were empty after cleanup. Artifacts are in `bench-out/side-by-side-0.001-20261205T142043`. |
| Dec 05 14:26:57 PST | Raise benchmark project RPC receive limit | Both arms opt in to a bounded 16 MiB receive limit for the Python project server. The default gRPC limit remains in effect for other launches. An independent review found no blocking issues. Loopback regression tests passed with both pinned SDKs for default rejection and the opt-in limit. Real 18-hour configs initialized locally on both SDKs with all 139,225 Automations and 172,825 Flora schedule entries preserved. |
| Dec 5 14:27:07 PST | Launch verified 18-hour main run | Started `side_by_side.sh 1080 0.001 600000 30` at `dfffc67` in a detached session with a 20-hour launcher timeout, supervisor PID 51580. Both namespaces use 12 h retention. The shared Docker filesystem had about 279 GiB free at startup and retains the 2 GiB stop threshold. The 30-minute warmup ends at 14:57:07 PST, and load is scheduled to end Dec 6 at 08:27:07 PST. Both arms matched server and worker settings and generated configs. Verified four successful initial workflow starts, all four scrape targets and both initial snapshots. Artifacts are in `bench-out/side-by-side-0.001-20261205T142702`. |
