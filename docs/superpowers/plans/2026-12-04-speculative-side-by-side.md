# Speculative Execution Side-by-Side Evaluation Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Run the stock server + stock Python SDK and the speculative-execution server + SDK at the same time, on the same machine, from the same traffic schedule. Then compare persistence requests, workflow tasks, Postgres writes and workflow-execution updates per start.

**Architecture:** There are two arms. Each has its own Temporal server process, its own fresh Postgres container and its own omes runs for Automations and Flora:
- **stock**: server de3cfe9d (1.33.0) with temporalio 1.37.0 from PyPI.
- **spec**: server 1f76b45 with the SDK at d57cfcf, speculation on.

The server binaries use the requested pins. The direct parent of spec 1f76b45 is f0d31344, and the stock and spec builds differ in Go version and dependencies. The spec binary also records a modified build tree. The SDK branch d57cfcf is 23 commits ahead of the 1.37.0 tag. Interpret the results as a comparison of these pinned builds. Attribution to speculation alone requires a matched baseline.

A single launcher starts all four omes runs with identical schedules. Every five minutes it snapshots each arm's server `/metrics`, process CPU and Postgres statistics. A comparison script diffs the snapshots at the configured warmup and run end.

**Tech Stack:** bash, Python 3 stdlib (`unittest`), omes `run-scenario-with-worker`, Temporal CLI, Docker Compose with Postgres 16.8 and `pg_stat_statements`, uv.

**Spec:** this plan stands in for the spec. It is based on:
- the user's request ("run them side by side at the same time with same time and same parameter … persistence request, workflow tasks, db writes, workflowExecution updates");
- the user's later decisions: identical worker and server parameters, one shared dynamic config file, stock SDK 1.37.0, no control arm;
- the baseline run description (`realtime.sh 90 0.001`, started 15:12:48);
- the "Speculative execution" section of `docs/namespace-traffic-benchmark-log.md`.

## Global Constraints

- Do not touch the other session's benchmark. That means:
  - its server on 7233, its pprof on 7936 and its metrics on 8000;
  - its Postgres on 5432;
  - Prometheus 9090, Grafana 3000, exporter 9095 and UI 8233;
  - its worktree `~/code/omes/.claude/worktrees/trafficprofile`. Reading from it and copying files out of it is allowed.
- Do not start the pilot or the main run while the other session has an active omes run (`pgrep -f 'omes.*run-scenario.*' -a | grep .claude/worktrees/trafficprofile` is not empty). Its eight leftover worker processes from the 15:12 and 16:48 runs (pids 54501, 54502, 54536, 54537, 94691, 94692, 94706, 94707; 0% CPU) are idle orphans. They don't block a run. Don't kill them: they belong to that session.
- Commit the implementation, run records and pilot review in scoped steps. Do not push. No Claude or AI attribution anywhere.
- Don't edit `run.sh`, `realtime.sh` or `realtime_speculative.sh` in place. Create new files instead.
- Speculation stays opt-in and off by default. `version()` stays a non-speculative local activity.
- SDK pins:
  - stock arm: `temporalio==1.37.0`;
  - spec arm: `temporalio` git rev `d57cfcf3cfe6b14d2e0093a8633224e3c3db401c`.
  - Both programs use Python `~=3.11.0`.
- Load must match the baseline:
  - `model.py configure --mode measured --scale 0.001 --seed 1 --time-scale 1`, with the duration set to the run length;
  - sample variants and `--continue-on-iteration-failure`;
  - both namespaces;
  - pilot window from minute 10 to minute 20 and main window from minute 30 to minute 600.
- Identical worker and server settings in both arms. Only the speculation switches may differ.
  - Both arms get `TRAFFICPROFILE_WFT_SLOTS=8000` (8000 workflow-task slots and 8000 cache entries) and `--worker-max-concurrent-activities 100`. They also get the harness's explicit 5 workflow pollers and 5 activity pollers. Explicit values remove any dependence on SDK defaults.
  - Spec-only switches, which are the feature itself:
    - `speculative: true` and `speculative_max_ms: 600000` in the config;
    - `TRAFFICPROFILE_WFT_LEASE=0` and `OMES_WORKER_HEARTBEAT_INTERVAL_S=1`.
  - Both servers read the same dynamic config file, `scripts/traffic_model/local_bench/dynamicconfig.spec.yaml`, by absolute path. It is not a per-arm copy or a per-arm setting. Its three extra keys over `dynamicconfig.yaml` (worker heartbeats, worker commands, a 15m lease cap) do nothing unless a worker asks for leases. A stock server ignores keys it doesn't know.
  - Same shard count, SQL pool sizes and Postgres image and settings in both arms.
  - Enforced, not assumed: each worker logs its resolved `Worker.config()` at startup. Each server's resolved env and dynamic config path are checked. The launcher diffs them and stops on any difference outside the allowlist (Task 6).
- The heartbeat-timeout fix (`bench-out/heartbeat-fix.patch`) is **not** applied in the main run. That matches run 2, as the user chose. Task 8 repeats the run with the fix, and only if the user approves.
- Each run uses its own task queue, `omes-<run_id>`.
- Record every executed step and result in `docs/namespace-traffic-benchmark-log.md`, under a new `### Side-by-side (stock / spec)` subsection of "Speculative execution".

### Arm table (the single source of these values: `local_bench/arm_env.sh`)

| arm | server source | worker program | speculative | d |
|---|---|---|---|---|
| stock | `~/code/spec/stock` (copy of the other worktree's `workers/go/.devserver`, de3cfe9d) | `project-build-stock` | no | 4 |
| spec | `~/code/spec/temporal` (1f76b45) | `project-build-speculative` | yes | 5 |

Ports are derived from the digit d:

| what | port |
|---|---|
| frontend gRPC | 7d33 |
| frontend HTTP | 7d43 |
| history | 7d34 |
| matching | 7d35 |
| worker | 7d39 |
| internal frontend gRPC / HTTP | 7d36 / 7d46 |
| membership (frontend, history, matching, worker, internal frontend) | 6d33, 6d34, 6d35, 6d39, 6d36 |
| pprof | 8d36 |
| metrics | 8d00 |
| Postgres | 543d |
| omes Prometheus, Automations / Flora | 9d91 / 9d93 |

Each arm uses compose project `tp-<arm>`. None of these ports collide with the other session's, or with the current spec server on 7333 and 5433. That server gets stopped in Task 2; its volume is kept.

## Review Focus

1. If a config asks for speculation on the stock SDK, the run must fail at driver start with a clear error. It must not run silently as a baseline. Tested in Task 1.
2. The spec arm's lease and heartbeat env vars must not leak into the stock workers. Pinned by the per-arm `env` in Task 6, and checked on the live processes in the pilot (Task 6, Step 4).
3. A counter that goes down between snapshots means a server or Postgres restarted mid-run. `compare_arms.py` must stop with an error that names the arm and the counter. It must not report a negative delta. Tested in Task 5.
4. A metric present in only one arm, such as a persistence operation only the branch issues, shows 0 for the other arm. It must not raise `KeyError`. Tested in Task 5.
5. Arms whose schedules or start counts drift apart make every comparison invalid. The launcher refuses non-identical configs. `compare_arms.py` reports a failed gate when window starts differ by more than 0.5% or first starts differ by more than 10 s. Tested in Task 5.

---

### Task 1: Shared worker code runs on stock 1.37.0 too

Both arms run one code tree. Checked against 1.37.0:
- It has no `try_execute_locally` on `workflow.start_activity`. `api.py:150` passes it on every call.
- It has `_TimerOptionsCtxVar`, but `_TimerOptions` takes no `try_execute_locally`. `api.py:173-175` builds one on every timer.
- It still has `nexus.TemporalStartOperationContext`, which the branch removed. Our `nexus_service.py` uses the branch signature, and `apps/worker/app.py:17` imports it whenever `apps.registry` loads.

So the stock worker cannot start today.

**Files:**
- Modify: `workers/python/apps/trafficprofile/api.py:146-151, 165-179`
- Modify: `workers/python/apps/trafficprofile/driver.py:42-47`
- Modify: `workers/python/apps/trafficprofile/app.py`, for the config log in Step 6
- Modify: `workers/python/apps/worker/app.py:17, 39`. Move the `nexus_service` import inside the function that builds the Worker.
- Create: `workers/python/project-build-stock/pyproject.toml` (git-ignored by `project-build-*`)
- Test: `workers/python/apps/trafficprofile/tests/test_speculative.py`

**Interfaces:**
- Produces:
  - `api.SPECULATIVE_SUPPORTED: bool`, defined as `"try_execute_locally" in inspect.signature(workflow.start_activity).parameters`;
  - the `project-build-stock` program dir.

- [ ] **Step 1: Write the failing tests** in `test_speculative.py`:

```python
def test_start_activity_omits_flag_when_not_speculating(monkeypatch):
    # speculative off: the kwarg must be absent, so stock start_activity accepts the call
    kwargs = _capture_start_activity(monkeypatch, speculative=False)
    assert "try_execute_locally" not in kwargs

def test_timer_skips_options_when_not_speculating(monkeypatch):
    monkeypatch.setattr(api, "_TimerOptions", _raise)  # stock _TimerOptions rejects try_execute_locally
    _make_timer(monkeypatch, speculative=False)  # must not raise

def test_driver_rejects_speculative_on_stock_sdk(monkeypatch):
    monkeypatch.setattr(api, "SPECULATIVE_SUPPORTED", False)
    with pytest.raises(ValueError, match="speculative-execution"):
        _driver_input(speculative=True)
```

  Build `_capture_start_activity`, `_make_timer` and `_driver_input` from the helpers the existing activity, timer and driver tests in this file already use. `_raise` is any callable that raises `TypeError`. Mark the existing tests that set `speculative=True` with `@pytest.mark.skipif(not api.SPECULATIVE_SUPPORTED, reason="needs SDK branch")`.

- [ ] **Step 2: Run them and confirm they fail.**
  Run: `cd workers/python && uv run pytest apps/trafficprofile/tests/test_speculative.py -q`
  Expected: 3 failures. The first because `try_execute_locally` is present, the second with `TypeError`, the third because nothing raises.

- [ ] **Step 3: Implement.**
  - `api.py`: define `SPECULATIVE_SUPPORTED`.
  - `start_activity`: pass `try_execute_locally=True` only when `_speculate(...)` is True.
  - `_TimerFuture`: build `_TimerOptions` and set or reset the context var only when `_speculate(...)` is True.
  - `driver.py`: raise `ValueError("speculative needs the sdk-python speculative-execution branch")` before building `Input` when `config.speculative and not api.SPECULATIVE_SUPPORTED`.
  - `apps/worker/app.py`: import `KitchenSinkNexusServiceHandler` inside the worker-building function.

- [ ] **Step 4: Run the full app and harness suites on the branch SDK.**
  Run: `cd workers/python && uv run pytest apps/trafficprofile/tests -q && (cd harness && uv run pytest -q) && uv run mypy apps/trafficprofile`
  Expected: 44 app tests pass (41 + 3), 13 harness tests pass, mypy clean.

- [ ] **Step 5: Create the stock program and run the app suite on 1.37.0.**
  Done on 2026-12-04: `project-build-stock/pyproject.toml` pins `temporalio==1.37.0` with `[tool.uv] override-dependencies` and an explicit PyPI index. Without the override, `omes`'s git source installs the branch under the same version number. Before trusting a run, check: the lock shows `source = { registry = "https://pypi.org/simple" }` for temporalio.

  Run:
  ```
  cd workers/python/project-build-stock && uv sync && uv run python -c "import importlib.metadata as m, apps.registry; print(m.version('temporalio'))"
  cd .. && uv run --project project-build-stock pytest apps/trafficprofile/tests -q
  ```
  Expected: prints `1.37.0`. Tests pass, with the `speculative=True` tests skipped and `test_driver_rejects_speculative_on_stock_sdk` passing.

- [ ] **Step 6: Log the resolved worker settings.**
  - Test `test_worker_logs_resolved_config`: build the trafficprofile Worker with a fake client and `TRAFFICPROFILE_WFT_SLOTS=8000`. Assert that one stdout line starts with `trafficprofile worker config: ` and is followed by JSON in which `max_cached_workflows == 8000` and `max_concurrent_workflow_tasks == 8000`.
  - Implement in `app.py`: after the Worker is built, print that prefix plus `json.dumps` of `worker.config()`. Include only the values that are str, int, float, bool or None, plus timedeltas as seconds and poller behaviours as `repr`. Drop clients, workflows, activities, interceptors and the like.
  - Run the test on both SDKs, as in Steps 4 and 5.
- [ ] **Step 7: Log** the step in the benchmark log's new subsection: files changed, test counts on both SDKs.

### Task 2: Two servers on fresh databases

**Files:**
- Create: `scripts/traffic_model/local_bench/arm_env.sh`
- Create: `scripts/traffic_model/local_bench/compose.arms.yml`: `compose.spec.yml` with no `name:` and with `ports: ["${PG_PORT:?}:5432"]`
- Create: `scripts/traffic_model/local_bench/arm_server.sh`

**Interfaces:**
- Produces `arm_env.sh`. It is sourced. `arm_env ARM` exports the following and fails on an unknown arm:
  - `ARM_D`, `ARM_SRC`, `ARM_PROGRAM`, `ARM_SPEC` (0 or 1);
  - `DYNCFG`: one constant, the absolute path of `dynamicconfig.spec.yaml`, the same for both arms. There is no per-arm dynamic config variable;
  - `ARM_FRONTEND` (`127.0.0.1:7d33`), `ARM_METRICS` (`http://127.0.0.1:8d00/metrics`), `ARM_PG_PORT` (`543d`);
  - `ARM_PROJECT` (`tp-<arm>`), `ARM_PROM_BASE` (`9d91`).
- Produces `arm_server.sh ARM up|run|down|env|psql DB SQL`:
  - `up`: compose up with `-p $ARM_PROJECT` and `PG_PORT`, wait for `pg_isready`, build `$ARM_SRC/temporal-sql-tool` if missing, create and update both schemas from `$ARM_SRC/schema`, and create `pg_stat_statements`.
  - `run`: execs the server with `spec_server.sh run`'s environment block, using the arm's ports and `DYNAMIC_CONFIG_FILE_PATH=$DYNCFG`.
  - `down`: compose down without `-v`.
  - `env`: prints the sorted server environment `run` would use, with the arm's port values replaced by `<port>`.
  - `psql DB SQL`: prints CSV from `docker compose -p $ARM_PROJECT exec -T postgres psql -U temporal -d DB --csv -c SQL`.

- [ ] **Step 1: Copy the stock server tree.**
  Run:
  ```
  rsync -a --exclude .git ~/code/omes/.claude/worktrees/trafficprofile/workers/go/.devserver/ ~/code/spec/stock/
  ~/code/spec/stock/temporal-server --version; cat ~/code/spec/stock/.sha
  ```
  Expected: `temporal version 1.33.0` and `de3cfe9d19c05030674e27f95026287911e43d8b`.

- [ ] **Step 2: Write `arm_env.sh`, `compose.arms.yml` and `arm_server.sh`.** Check that `bash -n` passes on both scripts, and that `source arm_env.sh; arm_env spec; echo $ARM_FRONTEND $ARM_PG_PORT` prints `127.0.0.1:7533 5435`.

- [ ] **Step 3: Stop the idle spec server and bring up the arms.**
  - Kill pid 14774, the `~/code/spec/temporal/temporal-server` on 7333. Check with `lsof -tiTCP:7333 -sTCP:LISTEN` before killing.
  - Run `spec_server.sh down`.
  - For each arm: `arm_server.sh $arm up`, then `arm_server.sh $arm run > ~/code/spec/data/$arm-server.log 2>&1 &` (run in the background with a 2-hour or longer limit, or `nohup`).

- [ ] **Step 4: Verify both servers.**
  - Run, for each arm: `temporal operator cluster health --address $ARM_FRONTEND && curl -sf $ARM_METRICS | grep -c persistence_requests`. Expected: `SERVING`, and a nonzero count, for both.
  - The other session's 7233 is untouched: `lsof -tiTCP:7233` still shows pid 76380.
  - `ps eww -o command= -p <pid on 7d33>` shows the same `DYNAMIC_CONFIG_FILE_PATH` for both servers.
  - `diff <(arm_server.sh stock env) <(arm_server.sh spec env)` prints nothing.
  - `~/code/spec/data/stock-server.log` shows the file loaded, with nothing worse than unknown-key warnings. Record any such warnings in the log: they name the keys de3cfe9d does not have.

- [ ] **Step 5: Log** the ports, binaries and SHAs.

### Task 3: Live side-by-side dashboard (prerequisite for the pilot and the main run)

A live view of both arms while they run, so a stall, a failure burst or a settings mistake shows up within a minute instead of at the end. It is for watching only. `snap_arm.sh` snapshots (Task 4) stay the source of the reported numbers.

Approach: reuse the repo's existing Prometheus + Grafana pattern (`compose.yml`, `prometheus.yml`, `make_dashboard.py`, `procstat_exporter.py`), with its own compose project and ports. The images `prom/prometheus:latest` and `grafana/grafana:11.3.0` are already on this machine. Grafana reads only Prometheus, never a Temporal server. The 5 s scrape of each server's `/metrics` is the same small load on both arms.

Considered and rejected:
- A hand-written HTML page polling `/metrics`: needs CORS handling, counter-rate math and its own history store. That is Prometheus again, done worse.
- The other session's Prometheus (9090) and Grafana (3000): off limits.

**Files:**
- Modify: `scripts/traffic_model/local_bench/procstat_exporter.py`. Parameterize with env vars whose defaults keep today's behaviour exactly:
  - `PROCSTAT_PORT` (default 9095);
  - `PROCSTAT_COMPOSE_PROJECT`: when set, run psql through `docker compose -p <project> -f compose.arms.yml` instead of `compose.yml`;
  - `PROCSTAT_SERVER_PORT`: when set, the `temporal-server` process is the pid listening on that port, from `lsof -tiTCP:<port> -sTCP:LISTEN`, because spec and stock may share a command-line pattern;
  - `PROCSTAT_PROGRAM`: when set, `worker` and `project-server` lines match only command lines containing that program dir.
  - Also add `bench_pg_table_writes_total{relname,kind}` from `pg_stat_user_tables` (`kind` is ins, upd or del), for these tables: `executions`, `current_executions`, `history_node`, `history_tree`, `transfer_tasks`, `timer_tasks`, `visibility_tasks`, `tasks`, `task_queues`.
- Create: `scripts/traffic_model/local_bench/compose.monitor.yml`. Compose project `tp-monitor`, with:
  - Prometheus on `127.0.0.1:9290`, config `prometheus.ab.yml`, retention 7d;
  - Grafana 11.3.0 on `127.0.0.1:3100`, anonymous Viewer, home dashboard `ab.json`, provisioning from `grafana-ab/`.
- Create: `scripts/traffic_model/local_bench/prometheus.ab.yml`. Scrape every 5 s. Every target carries an `arm` label:

  | job | stock | spec |
  |---|---|---|
  | temporal-server | `host.docker.internal:8400` | `host.docker.internal:8500` |
  | procstat | `host.docker.internal:9495` | `host.docker.internal:9595` |
  | omes | `:9491`, `:9493` | `:9591`, `:9593` |

- Create: `scripts/traffic_model/local_bench/grafana-ab/provisioning/{datasources/prom.yml,dashboards/ab.yml}`: copies of `grafana/provisioning/*`, with the datasource URL `http://prometheus:9090` (the in-network port).
- Create: `scripts/traffic_model/local_bench/make_dashboard_ab.py`, which writes `grafana-ab/dashboards/ab.json`.
- Modify: `scripts/traffic_model/local_bench/arm_server.sh`. Add `exporter`, which execs `procstat_exporter.py` with `PROCSTAT_PORT=9d95`, `PROCSTAT_COMPOSE_PROJECT=$ARM_PROJECT`, `PROCSTAT_SERVER_PORT=7d33` and `PROCSTAT_PROGRAM=$ARM_PROGRAM`.
- Modify: `scripts/traffic_model/local_bench/arm_env.sh`. Add `ARM_PROCSTAT` (`9d95`).

**Interfaces:**
- Consumes `arm_env`, `arm_server.sh` from Task 2.
- Produces:
  - Grafana at `http://localhost:3100/d/trafficprofile-ab`;
  - Prometheus at `http://localhost:9290`;
  - `arm_server.sh ARM exporter`;
  - `make_dashboard_ab.py OUT`.

Dashboard layout (`make_dashboard_ab.py`). Every query aggregates `by (arm)`, so stock and spec are two lines on the same axes, with fixed colours (stock blue, spec orange) set through field overrides on the `arm` value. Rates use `[1m]`.
- **Top row: stat panels, stock and spec next to each other.** Totals over the dashboard time range (`increase(...[$__range])`):
  - starts;
  - persistence requests per start;
  - `UpdateWorkflowExecution` per start;
  - `RespondWorkflowTaskCompleted` per start;
  - Postgres rows written per start (inserted + updated + deleted);
  - WAL bytes per start.
- **Time series, two per row:**
  1. workflow starts and closes per second (`service_requests` Start + SignalWithStart; `workflow_success`);
  2. failed, timed-out and terminated closes per second;
  3. persistence requests per second, total;
  4. `UpdateWorkflowExecution` per second (workflow-execution updates);
  5. persistence by operation, top 8 per arm (legend `{{arm}} {{operation}}`);
  6. workflow tasks completed and failed per second;
  7. activity polls through matching and eager dispatches per second;
  8. Postgres commits, rows inserted, updated and deleted per second;
  9. `executions` table updates per second (`bench_pg_table_writes_total{relname="executions",kind="upd"}`);
  10. WAL bytes per second;
  11. worker heartbeats per second (frontend `RecordWorkerHeartbeat`), the speculation feature's own cost;
  12. matching backlog by task type;
  13. persistence latency p95, top 5 operations per arm, to see host contention;
  14. process CPU (cores) and resident memory, for server and worker.

- [ ] **Step 1: Write a failing self-check for the generator** at the bottom of `make_dashboard_ab.py`, in the same style as `speculative_counts.py`'s `_self_check`:
  - every target expression contains `by (arm)` or `by (arm,`;
  - every panel id is unique;
  - the stat row has 6 panels;
  - at least one panel's expression contains `operation="UpdateWorkflowExecution"`, and one contains `RecordWorkerHeartbeat`.

  Run `python3 make_dashboard_ab.py /dev/null`. Expected: fails (`NameError` or `AssertionError`) before the panels exist.
- [ ] **Step 2: Implement `make_dashboard_ab.py`** to the layout above, using `make_dashboard.py`'s panel loop as the model. Run `python3 make_dashboard_ab.py grafana-ab/dashboards/ab.json && python3 -c "import json; json.load(open('grafana-ab/dashboards/ab.json'))"`. Expected: no output, valid JSON.
- [ ] **Step 3: Parameterize `procstat_exporter.py`.**
  - Extend its `__main__` self-check: a helper that builds the psql argv returns `compose.yml` with no env, and `-p tp-stock -f compose.arms.yml` with `PROCSTAT_COMPOSE_PROJECT=tp-stock`.
  - Never run it with default env here: that would query the other session's Postgres.
  - Run: `PROCSTAT_PORT=9999 PROCSTAT_COMPOSE_PROJECT=tp-stock PROCSTAT_SERVER_PORT=7433 PROCSTAT_PROGRAM=project-build-stock python3 procstat_exporter.py & sleep 2; curl -s localhost:9999 | grep -c '^bench_'; kill %1`
  - Expected: a nonzero count, including `bench_process_cpu_seconds_total{proc="temporal-server"}` and `bench_pg_table_writes_total`.
- [ ] **Step 4: Bring it up and check every target.**
  ```
  for a in stock spec; do arm_server.sh $a exporter > ~/code/spec/data/$a-exporter.log 2>&1 & done
  docker compose -p tp-monitor -f compose.monitor.yml up -d
  curl -s 'localhost:9290/api/v1/query?query=count%20by%20(arm,job)(up==1)'
  curl -s -o /dev/null -w '%{http_code}\n' localhost:3100/api/dashboards/uid/trafficprofile-ab
  ```
  Expected:
  - `temporal-server` and `procstat` are up for both `stock` and `spec`. The omes targets stay down until a run starts.
  - Grafana returns `200`.
  - `lsof -nP -iTCP:9090 -iTCP:3000 -sTCP:LISTEN` still shows only the other session's containers.
- [ ] **Step 5: Look at the dashboard.** Open `http://localhost:3100/d/trafficprofile-ab`. Every panel renders with a stock and a spec series (flat near zero before a run), with no "No data" on the server and Postgres panels.
- [ ] **Step 6: Launcher hook** (folded into Task 6's launcher):
  - precondition: `count by (arm)(up{job="temporal-server"}==1)` returns both arms; otherwise refuse to start;
  - at launch, print and log `http://localhost:3100/d/trafficprofile-ab?from=<T0 ms>&to=<T0 + MINUTES min ms>`.
- [ ] **Step 7: Log** the ports, the files and the dashboard URL in the benchmark log.

### Task 4: Per-arm snapshot

**Files:**
- Create: `scripts/traffic_model/local_bench/snap_arm.sh`

**Interfaces:**
- Consumes `arm_env`, `arm_server.sh psql`.
- Produces `snap_arm.sh ARM DIR LABEL`. It writes these files to `DIR/`:

| file | contents |
|---|---|
| `metrics.L.txt` | `curl $ARM_METRICS` |
| `cpu.L.txt` | `ps -o time=` of the pid listening on 7d33 (`lsof -tiTCP:7d33 -sTCP:LISTEN`) |
| `time.L.txt` | `date +%s` |
| `pg_db.L.csv` | `SELECT datname, xact_commit, tup_inserted, tup_updated, tup_deleted, pg_database_size(datname) AS bytes FROM pg_stat_database WHERE datname IN ('temporal','temporal_visibility')` |
| `pg_wal.L.csv` | `SELECT wal_records, wal_bytes FROM pg_stat_wal` |
| `pg_tables.L.csv` | `SELECT current_database() AS db, relname, n_tup_ins, n_tup_upd, n_tup_del FROM pg_stat_user_tables`, run in both DBs and concatenated, with one header |
| `pgss.L.csv` | `SELECT sum(calls) AS calls, sum(rows) AS rows, sum(total_exec_time) AS exec_ms, sum(wal_bytes) AS wal_bytes FROM pg_stat_statements` |

- [ ] **Step 1: Write `snap_arm.sh`.**
- [ ] **Step 2: Verify against a live arm.**
  Run: `d=$(mktemp -d) && snap_arm.sh stock $d 00 && wc -l $d/*`
  Expected: 7 non-empty files. `pg_tables.00.csv` has rows for both `temporal` and `temporal_visibility`, including `executions`, `history_node` and `executions_visibility`.

### Task 5: `compare_arms.py`

**Files:**
- Create: `scripts/traffic_model/local_bench/compare_arms.py`
- Test: `scripts/traffic_model/local_bench/test_compare_arms.py` (`unittest`, the same style as `scripts/traffic_model/test_window.py`)

**Interfaces:**
- Consumes the snapshot files from Task 4, and `spec_window.sums` and `spec_window.cpu_seconds`, by importing `spec_window`.
- Produces:
  - `load_arm(snap_dir: Path, start: str, end: str) -> dict[str, float]`. It returns flat counter deltas, keyed as follows:
    - `starts`: frontend `service_requests` for `StartWorkflowExecution` plus `SignalWithStartWorkflowExecution`;
    - `closes.completed`, `closes.failed`, `closes.timed_out`, `closes.terminated`: `workflow_success`, `workflow_failed`, `workflow_timeout` and `workflow_terminate`;
    - `wft.completed`, `wft.failed`: frontend `RespondWorkflowTaskCompleted` and `RespondWorkflowTaskFailed`;
    - `wft.polls`, `activity.polls`: matching `poll_success`, by `task_type`;
    - `activity.eager`;
    - `persistence.total` and `persistence.<operation>`, summed over services;
    - `pg.<db>.xact_commit`, `pg.<db>.tup_inserted`, `pg.<db>.tup_updated`, `pg.<db>.tup_deleted`, `pg.<db>.bytes`;
    - `pg.wal_bytes`, `pg.wal_records`;
    - `pg.table.<db>.<relname>.n_tup_ins`, `pg.table.<db>.<relname>.n_tup_upd`, `pg.table.<db>.<relname>.n_tup_del`;
    - `pgss.calls`, `pgss.exec_ms`, `pgss.wal_bytes`;
    - `server_cpu_s`, `window_s`.
    - It raises `ValueError(f"{arm}: {key} went down")` on a negative delta of any counter. `pg.<db>.bytes` is a gauge and may shrink.
  - `gates(arms: dict[str, dict[str, float]], first_start: dict[str, float]) -> list[str]` returns the failed checks, or an empty list.
  - `render(arms: dict[str, dict[str, float]], failed: list[str]) -> str` returns markdown.
  - `series(snap_dir: Path, labels: list[str]) -> list[dict[str, float]]` returns per-interval `persistence.total / starts` and `wft.completed / starts`.
  - CLI: `python3 compare_arms.py OUT START END` reads `OUT/stock/snap/` and `OUT/spec/snap/`. It writes `OUT/compare.md` and `OUT/compare.json`, and exits 1 when a gate fails. It still writes both files in that case.

- [ ] **Step 1: Check the metric names** against real snapshots before writing the tests. Run `grep -oE '^(workflow_(success|failed|timeout|terminate)|poll_success|service_requests)\{[^}]*' bench-out/realtime-spec-0.001-20261204T185455/window/metrics.end.txt | sort -u | head -40`. Use the label values it shows, such as `task_type="Activity"` and `"Workflow"`, in the tests.

- [ ] **Step 2: Write the failing tests.** Each test writes tiny fixture files into a `tempfile.TemporaryDirectory`.

```python
def test_counter_deltas(self):        # persistence_requests{operation="UpdateWorkflowExecution",service_name="history"} 10 -> 25
    self.assertEqual(r["persistence.UpdateWorkflowExecution"], 15); self.assertEqual(r["persistence.total"], 15)
def test_starts_include_signal_with_start(self):  # Start 4->10, SignalWithStart 1->3
    self.assertEqual(r["starts"], 8)
def test_table_writes(self):          # temporal,executions n_tup_upd 100 -> 160
    self.assertEqual(r["pg.table.temporal.executions.n_tup_upd"], 60)
def test_counter_reset_raises(self):  # wal_bytes 500 -> 100
    with self.assertRaisesRegex(ValueError, "pg.wal_bytes went down"): load_arm(d, "00", "01")
def test_missing_metric_renders_zero(self):  # persistence.Foo only in spec
    self.assertIn("| persistence.Foo | 0 |", render({"stock": {...}, "spec": {..., "persistence.Foo": 5}}, []))
def test_render_shows_change_vs_stock(self):  # persistence.total 200 vs 100, starts 10 vs 10
    self.assertIn("-50.0%", render(arms, []))
def test_gate_start_mismatch(self):   # starts 1000 vs 990
    self.assertTrue(any("starts" in g for g in gates(arms, {"stock": 0, "spec": 0})))
def test_gate_start_skew(self):       # first starts 0 vs 12 s
    self.assertTrue(any("first start" in g for g in gates(same, {"stock": 0, "spec": 12})))
```

- [ ] **Step 3: Run them and confirm they fail.**
  Run: `cd scripts/traffic_model/local_bench && python3 -m unittest test_compare_arms -v`
  Expected: `ModuleNotFoundError: compare_arms`.

- [ ] **Step 4: Implement `compare_arms.py`.** Layout of `render`:
  - **Validity**: the gates, plus each arm's starts, closes and first-start offset.
  - **Headline per start**, one row each:
    - `persistence.total`, `persistence.UpdateWorkflowExecution`, `persistence.CreateWorkflowExecution`, `persistence.AppendHistoryNodes`;
    - `wft.completed`, `wft.polls`, `activity.polls`, `activity.eager`;
    - `pg.temporal.xact_commit`, `pg.temporal.tup_inserted + tup_updated + tup_deleted`, `pg.table.temporal.executions.n_tup_upd`, `pg.wal_bytes`;
    - `pg.temporal.bytes` and `pg.temporal_visibility.bytes`, as growth;
    - `server_cpu_s`.

    Columns: stock, spec, and spec vs stock (Δ%).
  - **All persistence operations**: every operation present in either arm, sorted by the stock count. Absolute values, plus per start.
  - **All table writes**: every `(db, table)` with a nonzero change in either arm.

- [ ] **Step 5: Run the tests and confirm they pass.** Same command. Expected: 8 tests, OK.

### Task 6: Side-by-side launcher, per-type summary, pilot

**Files:**
- Create: `scripts/traffic_model/local_bench/per_type.sh`
- Create: `scripts/traffic_model/local_bench/side_by_side.sh`

**Interfaces:**
- Consumes `arm_env`, `arm_server.sh env|psql`, `snap_arm.sh`, `compare_arms.py`, `scripts/traffic_model/speculative_counts.py`.
- Produces `per_type.sh ARM ARM_DIR QUEUE...`. It writes `ARM_DIR/per_type.csv` from the visibility DB:

  ```sql
  SELECT task_queue, workflow_type_name, status, count(*) AS n,
         avg(history_length) AS history_length, avg(state_transition_count) AS state_transitions,
         avg(extract(epoch FROM close_time - start_time)) AS seconds
  FROM executions_visibility WHERE task_queue IN (<queues>) GROUP BY 1,2,3 ORDER BY 1,2,3
  ```

  It also exports up to 20 completed histories per type (`status = 2`, latest `close_time` first) with `temporal workflow show --address $ARM_FRONTEND -w ID -r RUN --output json > ARM_DIR/hist/<type>/<ID>.json`. Then it writes `python3 scripts/traffic_model/speculative_counts.py ARM_DIR/hist > ARM_DIR/per_type_wft.md`.
- Produces `side_by_side.sh [MINUTES=90] [SCALE=0.001] [MAX_MS=600000] [WARM_MIN=30]`. Output goes to `bench-out/side-by-side-<scale>-<ts>/`, with `launcher.log`, `compare.md`, `compare.json`, and these per arm:
  - `<arm>/<src>/{config.json,configure.txt,omes.log,records.jsonl,run_id,worker_config.json}`;
  - `<arm>/snap/`;
  - `<arm>/per_type.csv`, `<arm>/per_type_wft.md`, `<arm>/hist/`.

The launcher's behaviour, in order:
1. Refuse to start in any of these cases:
   - the other session has an active omes run (the Global Constraints check);
   - the monitor's Prometheus doesn't show `up{job="temporal-server"}==1` for both arms (Task 3);
   - either arm fails `temporal operator cluster health`;
   - `arm_server.sh stock env` and `arm_server.sh spec env` differ;
   - a running server (the pid listening on 7d33) was not started with `DYNAMIC_CONFIG_FILE_PATH=$DYNCFG`. Check with `ps eww -o command= -p $pid`.

   Record `shasum -a 256 $DYNCFG` in `launcher.log` at launch and again at the end. If the hashes differ, the file changed mid-run: mark the run invalid.
2. `go build -o $out/omes-bin ./cmd/omes` once. Every run uses this binary, so builds don't skew the start times.
3. For each source, run `model.py configure` once and copy `config.json` to both arms. For the spec arm only, add `speculative: true, speculative_max_ms: MAX_MS`. Then assert that both arms' configs are identical once those two keys are removed, and fail otherwise.
4. Launch all four omes processes back to back with `set -m`:
   - run ID `ab-<arm>-<src%%-*>-<HHMMSS>`;
   - `--prom-listen-address 127.0.0.1:$((ARM_PROM_BASE + 2*i))`;
   - `--server-address $ARM_FRONTEND --dir-name $ARM_PROGRAM --option prebuilt-project-dir=…`;
   - `--worker-max-concurrent-activities 100`;
   - the other flags exactly as in `realtime_speculative.sh`.

   Each arm gets its environment through `env`, not `export`:
   - both arms: `TRAFFICPROFILE_WFT_SLOTS=8000`;
   - spec only: `TRAFFICPROFILE_WFT_LEASE=0 OMES_WORKER_HEARTBEAT_INTERVAL_S=1`;
   - stock: `env -u` for those two variables.

   Record T0 as the launch time.

   Within 2 minutes, read the `trafficprofile worker config:` line from each `omes.log` and diff stock against spec for each source. Allowed differences:
   - keys present only in the spec arm's SDK: `use_workflow_task_lease`, `max_workflow_task_lease_duration`, `max_workflow_task_lease_events`, `omit_completed_speculative_activity_inputs`, and any other key absent from stock 1.37.0's `Worker.config()`. List them in `launcher.log`.
   - `task_queue`.

   Any other difference means: stop every run, write the diff to `launcher.log`, and exit 1. Save each line as `<arm>/<src>/worker_config.json`.
5. Snapshot loop: at `T0 + 300k` for `k = 0..MINUTES/5`, run `snap_arm.sh` for both arms in parallel (`&` then `wait`), with label `%02d` of k. Also log worker RSS once a minute, per arm, as `realtime_speculative.sh` does.
6. At the end:
   - Send TERM, then KILL, to each process group. Then `pkill -f "$ARM_PROGRAM/.venv/bin/python -m apps.registry --app trafficprofile worker"`. Never use a pattern that matches the launcher or its monitors.
   - Run `per_type.sh` for each arm, before terminating, so statuses are not overwritten.
   - Count, then terminate, the running workflows per queue. On `Max concurrent batch operations`, retry up to 10 times, 15 s apart. Never let terminate failures exit the script: `|| true`, no `pipefail` on these lines.
   - Run `compare_arms.py $out $(printf %02d $((WARM_MIN/5))) $(printf %02d $((MINUTES/5)))`, with first starts taken from the first `ts` in each `records.jsonl`.

- [ ] **Step 1: Write both scripts.** Check that `bash -n` passes on both.
- [ ] **Step 2: Check the precondition.** Run the Global Constraints check for an active omes run in the other worktree. Expected: empty. If not, wait or ask the user. Do not proceed.
- [ ] **Step 3: Run a 20-minute pilot with a 10-minute warmup.**
  Run (in the background with a 1-hour limit): `scripts/traffic_model/local_bench/side_by_side.sh 20 0.001 600000 10`
- [ ] **Step 4: While the pilot runs, check that env vars don't leak.** For each worker pid (from `pgrep -f "$ARM_PROGRAM/.venv/bin/python -m apps.registry --app trafficprofile worker"`), run `ps eww -o command= -p $pid | tr ' ' '\n' | grep -E 'TRAFFICPROFILE|OMES_WORKER'`.
  - Expected: `TRAFFICPROFILE_WFT_SLOTS`, `TRAFFICPROFILE_WFT_LEASE` and `OMES_WORKER_HEARTBEAT_INTERVAL_S` for spec workers.
  - Only `TRAFFICPROFILE_WFT_SLOTS` for stock workers.
  - `launcher.log` shows that the worker-config, server-env and dynamic-config checks passed.
- [ ] **Step 5: Verify the pilot output.**
  - `compare.md` exists with no failed gates. Starts per arm differ by ≤0.5%, and first starts by ≤10 s.
  - `per_type.csv` has rows for every type in both arms.
  - `per_type_wft.md` parses, with no `KeyError` from `speculative_counts.py`.
  - spec `wft.completed / starts` < stock's, and spec `activity.eager` = 0. This shows speculation was on, and only in spec.
- [ ] **Step 6: Review and record the pilot.** Have an independent reviewer check the completed artifacts against Step 5. Commit a short Markdown summary and record the pilot settings, checks and headline table in the benchmark log before launching the main run.

### Task 7: Main run and analysis

- [ ] **Step 1: Check the precondition again** (Task 6, Step 2). After a passing pilot review, run in the background with an 11-hour limit using `scripts/traffic_model/local_bench/side_by_side.sh 600 0.001 600000 30`. Commit the launch details and verify all four workloads started.
  If the run dies, record the time and cause in the log and report it.
- [ ] **Step 2: Validity checks**, all in `compare.md`:
  - The gates pass.
  - Each arm's `series` is flat over minutes 30–600, with no trend over ±10% between the first and last 5-minute intervals.
  - For information only: stock `persistence.total / starts` and `wft.completed / starts` next to the solo baseline's 37.0 and 3.09. The solo baseline used SDK 1.31.0 and default slots and cache, so a gap is expected and is not a failure.
- [ ] **Step 3: Interpret.** For each headline row, give the spec vs stock Δ. Then go through `per_type.csv` and `per_type_wft.md`, type by type, using mean `history_length`, `state_transitions` and WFTs per completed run:
  - Gains: lower per-run state transitions or WFTs in spec than in stock.
  - Losses: higher in spec, or more failed or timed-out closes, for example Setup's longer run time and Flora VM schedule-to-start timeouts.
  - Prototype limits seen: lease cap, slot and cache hold, heartbeat requirement, and anything new.
- [ ] **Step 4: Log and report.** Add the headline table, the per-type table and the validity results to the benchmark log's side-by-side subsection. Report to the user: the headline Δs, gains and losses by type, limits, and validity caveats.

### Task 8 (only if the user approves): repeat with the heartbeat fix

The Flora failures (Setup's heartbeat-timeout attempt holds activity slots, then VM polls hit their 180 s schedule-to-start timeout) affect both arms. They dominate Flora's numbers.

- [ ] **Step 1:** `git apply bench-out/heartbeat-fix.patch`. Then run `cd workers/python && uv run pytest apps/trafficprofile/tests -q && uv run --project project-build-stock pytest apps/trafficprofile/tests -q`. Expected: both pass, one more test than in Task 1.
- [ ] **Step 2:** Repeat Task 7, Steps 1–4. Also compare against the Task 7 run: Automations rows should match within ±10%, which gives a repeatability check.
- [ ] **Step 3:** Leave the fix in place or revert it, as the user decides. Log the choice.
