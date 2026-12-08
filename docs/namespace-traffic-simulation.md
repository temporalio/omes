# Namespace traffic simulation

## Instrumentation

A measured run produces one archived **window** folder. `scripts/traffic_model/window.py` turns it into `window-summary.json` (format at the top of `window.py`). The report step reads that JSON. Three files define what gets measured:

| File | Defines |
|---|---|
| `scripts/traffic_model/buckets.json` | Ordered stack-frame rules that assign each CPU profile sample to one bucket, plus each bucket's operation-count denominator |
| `scripts/traffic_model/queries.json` | PromQL per resource and operation, the denominator counters (`ops_*`), and the mapping from `pg_stat_statements` rows to persistence operations |
| `scripts/traffic_model/local_bench/capture.sh` | Window layout on the local benchmark: `window.json`, `cpu-<n>.pb.gz`, `pg_stat_statements.{start,end}.csv`, `pg_sizes.{start,end}.csv` |

```sh
python3 scripts/traffic_model/window.py bench-out/<run>/window            # writes bench-out/<run>/window/window-summary.json
python3 scripts/traffic_model/window.py bench-out/quiet-1 --no-prometheus  # profiles and Postgres only
```

### Window layout

| File | Content |
|---|---|
| `window.json` | `{"start", "end"}` in unix seconds, plus `profiles` and `profile_seconds` |
| `cpu-<n>.pb.gz` | Go CPU profiles from the server's pprof endpoint (`/debug/pprof/profile?seconds=30`) |
| `pg_stat_statements.{start,end}.csv` | Per-statement calls, rows, exec time, block hits/reads/writes and WAL bytes |
| `pg_sizes.{start,end}.csv` | `relname, bytes, n_live_tup` per table, where bytes is `pg_total_relation_size` (table, indexes and TOAST). An optional `datname` column prefixes table names |
| `process_cpu.csv` (optional) | `unix,cpu_seconds[,pid]`: cumulative CPU of the server process, sampled with `ps -o time=`. This is a fallback for windows without the exporter |

### Server metrics (this build: `workers/go/.devserver` at `de3cfe9d`)

Every query is an instant query at the window end. `window.py` replaces `$range` with the window length, so `increase(x[$range])` is the increase over the window. On a single-process server, `service_name` (frontend, history, matching or worker) still identifies the service. Every query below returned data for the Automations window (`bench-out/automations-us-prod-0.001-20261204T131555/window`), except `cpu_seconds_by_service`, which is cell only.

| Resource | Query name | Metric and labels |
|---|---|---|
| History tasks | `history_tasks_by_type` | `task_requests{service_name="history"}` by `task_type`: `TimerActiveTaskUserTimer`, `TimerActiveTaskActivityTimeout`, `TimerActiveTaskWorkflowTaskTimeout`, `TimerActiveTaskWorkflowRunTimeout`, `TransferActiveTaskWorkflowTask`, `TransferActiveTaskCloseExecution`, `VisibilityTask*` and others |
| History task time | `history_task_processing_seconds_by_type` | `task_latency_processing_sum` by `operation` (task type). This is wall time, persistence waits included |
| API requests | `service_requests_by_operation`, `service_latency_seconds_by_operation`, `service_errors_by_operation` | `service_requests`, `service_latency_sum`, `service_error_with_type` by `service_name, operation` |
| Workflow commands | `commands_by_type` | `command` by `commandType`: StartTimer, ScheduleActivityTask, RecordMarker, CancelTimer, CompleteWorkflowExecution |
| Eager activities | `activity_eager_dispatch` | `activity_eager_execution`. The Go SDK requests eager dispatch for activities on the same task queue, so most activities skip `AddActivityTask` and transfer activity tasks |
| Matching | `matching_tasks_added_by_type`, `matching_polls_by_type`, `matching_polls_sync_by_type` | `tasks_added`, `poll_success`, `poll_success_sync` by `task_type` |
| Persistence | `persistence_requests_by_operation`, `persistence_latency_seconds_by_operation`, `persistence_latency_p99_by_operation`, `persistence_errors_by_operation` | `persistence_requests`, `persistence_latency_{sum,bucket}`, `persistence_error_with_type` by `operation` |
| Visibility | `visibility_requests_by_operation`, `visibility_latency_seconds_by_operation` | `visibility_persistence_requests`, `visibility_persistence_latency_sum` |
| Bytes | `history_event_bytes_by_operation`, `mutable_state_bytes_persisted` | `event_blob_size_sum` by operation, `persisted_mutable_state_size_sum` |
| CPU | `server_process_cpu_seconds`, `process_cpu_seconds_by_proc` | Local only: `bench_process_cpu_seconds_total{proc}` from `local_bench/procstat_exporter.py` (job `bench-procstat`); `proc` is `temporal-server`, `worker`, `driver` or `project-server` |
| CPU | `cpu_seconds_by_service` | Cell only: `container_cpu_usage_seconds_total` by container. Not verified locally (`local: false`) |
| Postgres | `postgres_counters` | Local only: `bench_pg_{xact_commit,xact_rollback,tup_inserted,tup_updated,tup_deleted,tup_fetched,blks_read,blks_hit,wal_records,wal_bytes}_total`, one series per `counter` label |
| Workload | `workflow_starts`, `workflow_closes`, `actions_by_type` | Frontend `service_requests` for Start and SignalWithStart (History counts them again), `workflow_success`, `action` by `action_type`. These match the Grafana dashboard `local_bench/grafana/dashboards/bench.json` |
| Denominators | `ops_timer_tasks`, `ops_transfer_tasks`, `ops_other_queue_tasks`, `ops_history_tasks`, `ops_workflow_task_completed`, `ops_workflow_task_started`, `ops_activity_task`, `ops_start_signal`, `ops_matching_dispatch`, `ops_frontend_requests`, `ops_persistence_requests` | Scalar counts referenced by `buckets.json` |

The Temporal server exposes no CPU counter of its own. `window.py` sets `cpu.process_cpu_s`, the server's CPU-seconds over the window, from the first of these sources that has data, and names the source in `process_cpu_source`:

1. The `server_process_cpu_seconds` query, which reads the local exporter.
2. `process_cpu.csv` in the window folder.

It always also reports `profile_estimate_cpu_s`: the CPU in the profiles divided by the profiled seconds, times the window length. Use `process_cpu_s` as `loaded_cpu_s` for `bucket_cpu`, and use `profile_estimate_cpu_s` only when `process_cpu_s` is null. `quiet-1` (13:09) predates the exporter, so its quiet CPU rate is the profile estimate, `cpu_per_s`. During warm-up, a 30 s profile and `ps` gave the same rate (0.12 cores). Over the Automations window, the profile estimate was 329 CPU-s, 14% below the exporter's 383 CPU-s. The `ps` file sampler gave 383.5 CPU-s, which matches the exporter, so the profile undercount is a sampling effect. Profiles give bucket shares, and the process counter gives the total.

### CPU buckets

`go tool pprof -raw` lists every sample's stack with inlined frames expanded. `window.py` joins a stack's function names (leaf first, one per line) and assigns the sample to the first rule in `buckets.json` whose regex matches anywhere in the stack. A sample that matches no rule goes to `other`. The rules run in this order:

| # | Bucket | Matches | Denominator |
|---|---|---|---|
| 1 | `gc` | GC mark, assist, sweep and scavenge frames, wherever they run | none |
| 2 | `timer_queue` | `timerQueue{Active,Standby}TaskExecutor`, and the SQL timer-task read and complete calls of the queue reader | `ops_timer_tasks` |
| 3 | `transfer_queue` | `transferQueue*TaskExecutor`, SQL transfer-task read and complete | `ops_transfer_tasks` |
| 4 | `history_queue_other` | Visibility, outbound and archival executors, their task reads and completes, the speculative workflow-task timeout queue, replication | `ops_other_queue_tasks` |
| 5 | `history_workflow_task_completed` | History `RespondWorkflowTaskCompleted`/`Failed`, which runs command processing and the mutable-state and history update | `ops_workflow_task_completed` |
| 6 | `history_workflow_task_started` | History `RecordWorkflowTaskStarted` | `ops_workflow_task_started` |
| 7 | `history_activity_task` | History `RecordActivityTask*` and `RespondActivityTask*` | `ops_activity_task` |
| 8 | `history_start_signal` | History `StartWorkflowExecution`, `SignalWorkflowExecution`, `SignalWithStartWorkflowExecution` | `ops_start_signal` |
| 9 | `matching` | `service/matching`, which covers task add, dispatch, long-poll and backlog | `ops_matching_dispatch` |
| 10 | `frontend` | `service/frontend` handlers, including their client calls to History and Matching | `ops_frontend_requests` |
| 11 | `history_queue_shared` | Generic queue machinery (`service/history/queues`, `common/tasks` schedulers) with no executor frame | `ops_history_tasks` |
| 12 | `history_other` | Any other History frame, such as shard management, cache and other APIs | none |
| 13 | `persistence` | Persistence layer and SQL driver frames that no operation above claims | `ops_persistence_requests` |
| 14 | `membership` | ringpop and tchannel | none |
| 15 | `telemetry_export` | Prometheus `/metrics` and pprof serving. This is measurement overhead | none |
| 16 | `serialization` | protobuf, JSON, codecs and compression that no operation claims | none |
| 17 | `rpc_transport` | gRPC/HTTP2 framing and socket I/O outside a handler | none |
| 18 | `runtime` | Stacks with only runtime, syscall and sync frames: scheduler, netpoll and thread wake-ups | none |

The order is a decision. GC is charged to `gc` wherever it runs. After that, an operation keeps its own persistence calls, serialization and outgoing RPCs, so its CPU per operation is complete. The generic buckets (13–18) catch only work that no operation frame claims. For persistence cost per operation, use the `pg_statements` and `persistence_*` results rather than the CPU `persistence` bucket.

All services run in one process locally, but RPCs between them still go over loopback gRPC. Each handler therefore runs on its own goroutine, and the server-side work lands in that service's bucket. A Frontend `RespondWorkflowTaskCompleted` costs one `frontend` sample set plus one `history_workflow_task_completed` sample set.

On the local Automations 0.1% window (0.21 server cores), `other` was 0% of samples. `runtime` was 59%: Go scheduler idle and wake-up work (netpoll `kevent`, `pthread_cond_signal`/`wait`) on an 18-core laptop. `gc` was 10.5% and `rpc_transport` 8.5%. The operation buckets together held about 18%. Runtime, GC and transport cost come from all operations but carry no operation frame. The report step (6.3) must either show them as shared buckets or spread them in proportion to operation CPU, and say which it did. Expect the runtime share to fall at higher load and on Linux.

`window.py` lists the largest unclaimed stacks under `cpu.other_top`. Use that list to add rules when the `other` share grows.

### Persistence statements and storage

`queries.json` `pg_statements` is an ordered list of case-insensitive regexes over the statement text. The first match names the group: `\1` and `\2` expand to the table name, for example `timer_tasks read` or `executions write`. Each group also names the persistence operations that issue the statement. Groups:

| Group | Issued by |
|---|---|
| transaction control | every transactional write |
| shards read-lock | every execution write (range check) |
| shards | UpdateShard |
| executions write, current_executions write | Create/UpdateWorkflowExecution |
| mutable-state maps write | Create/UpdateWorkflowExecution |
| executions read, mutable-state maps read | GetWorkflowExecution |
| current_executions read | GetCurrentExecution, and the current-run row lock inside every Create/UpdateWorkflowExecution |
| history append, read, delete | AppendHistoryNodes, ReadHistoryBranch, DeleteHistoryBranch |
| `<task table>` insert | Create/UpdateWorkflowExecution (new history tasks) |
| `<task table>` read | queue readers (Get*Tasks) |
| `<task table>` delete | queue checkpoints (RangeComplete*Tasks) |
| matching backlog tasks, matching task queue metadata | Matching persistence |
| visibility | visibility store |
| metadata and membership | namespace and cluster metadata, membership heartbeats |
| capture and schema | the capture queries and DDL, which are not server load |

For each group, `window.py` sums the per-statement deltas of calls, rows, exec time, block hit/read/write and WAL bytes. A delta is end minus start per `(datname, queryid)`. A statement that is new at the end counts from 0. Statements that no rule matches go to `unmapped`, and the largest are listed in `unmapped_top`.

Storage growth is end minus start of `pg_total_relation_size` and `n_live_tup` per table. Postgres does not return deleted space to the OS without `VACUUM FULL`, so task tables plateau at their high-water mark. Read retained storage from the growth of `executions`, `history_node` and the mutable-state map tables, and scale it by 1 / `time_scale` (D3). `capture.sh` connects to the `temporal` database only, so `pg_sizes` does not include `temporal_visibility`.

### Profile cadence

`capture.sh OUT SECONDS [N]` takes N (default 6) 30-second CPU profiles, one in the middle of each of N equal slices of the window. That is 180 s of profile per 30-minute window, at Go's 100 Hz sampling rate. With S samples in total, a bucket with share p has a standard error of about sqrt(p(1−p)/S). At 0.1% scale the server uses roughly 0.1–0.5 cores, which gives a few thousand samples. Shares under about 1% are noise at that sample count. Only one CPU profile can run at a time, so do not take ad-hoc profiles during a capture.

### Quiet interval and background CPU

Capture a quiet window with the same server build, configuration and shard count, and with the same workers connected and polling, but with no load driver: `capture.sh bench-out/quiet-<n> 300 3`. Run `window.py` on the quiet window to get `cpu_per_s` (or `process_cpu_s / seconds`) and its bucket samples. Then compute background per bucket with `server_cost.bucket_cpu`:

```python
bucket_cpu(loaded_cpu_s=loaded["cpu"]["process_cpu_s"] or loaded["cpu"]["profile_estimate_cpu_s"],
           loaded_samples=loaded["cpu"]["buckets"],
           quiet_cpu_per_s=quiet_cpu_s / quiet["window"]["seconds"],
           quiet_samples=quiet["cpu"]["buckets"],
           window_s=loaded["window"]["seconds"])
```

`net` is the CPU that the workload adds, per bucket. Background mostly lands in `runtime`, `membership`, `telemetry_export`, `history_queue_shared` and idle long-poll work in `matching`. Take the quiet window close in time to the loaded window, and take a new one after any server restart or configuration change. The counters have no namespace label on many series, such as history tasks and persistence, so run one namespace at a time.

### Local benchmark compared with a test cell

| | Local (`scripts/traffic_model/local_bench`) | Test cell |
|---|---|---|
| Topology | One `temporal-server` process with all four services, talking over loopback gRPC | Separate Frontend, History, Matching and Worker deployments, often several replicas each |
| CPU total | `server_process_cpu_seconds` (exporter reading `ps`). It covers the server process only. `process_cpu_seconds_by_proc` shows what the worker, driver and project server take from the same laptop. Postgres and Docker are not included | `cpu_seconds_by_service` per container |
| Profiles | One profile covers all services; buckets split them by frame | One profile per pod. Run `window.py` per service, or merge with `go tool pprof -proto` first |
| Persistence | Postgres 16 in Docker, `pg_stat_statements`, `pg_total_relation_size` | Production store (Cassandra or another SQL engine). `persistence_*` metrics carry over, but `pg_statements` and `pg_sizes` do not; storage comes from the store's own metrics |
| Host | Laptop shared with the load driver, the worker, Postgres and Prometheus. Contention inflates latency and scheduler cost, and the `runtime` share (kevent and thread wake-ups on macOS) is larger than on Linux | Dedicated nodes |
| Metric names | `service_name` label on one scrape target | Same metric names. Labels may add `pod` or `instance`, and the existing `sum by` queries absorb them |
