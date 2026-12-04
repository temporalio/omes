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
