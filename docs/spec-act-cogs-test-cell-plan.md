# SPEC and ACT COGS test plan and experiment results

SPEC uses speculative Workflow Task commands and leases. ACT uses activity-driven workflow progress commits. This document covers the [Dec 8–9 cloud benchmark](#experiment-results) and a proposed follow-up using the local benchmark fixtures. Both compare modeled Temporal Cloud cost of goods sold (COGS) per million successful workflow completions across Stock, SPEC only, ACT only, and SPEC+ACT. [SPEC and ACT benchmark](spec-act-best-case-benchmark.md) · [SAA COGS test plan](https://app.notion.com/p/3298fc5677388024b4cad49593fb8592)

## Experiment results

### Modeled COGS savings

**SPEC+ACT saved an estimated $14.55 per million successful workflow completions (29.4%) versus Stock** over the measured three-hour windows. Holding hourly Astra spend at Stock’s level gives **$5.85 per million (11.8%)** in savings. Astra is the Cassandra service used to price persistence requests in the model.

| USD per million successful workflow completions | Stock | SPEC only | ACT only | SPEC+ACT |
| --- | ---: | ---: | ---: | ---: |
| Cassandra requests at Astra rates | $19.62 | $20.13 | $19.66 | $10.92 |
| Mutable-state and history-event write-ahead log (WAL) writes | $7.08 | $4.58 | $5.98 | $4.27 |
| Visibility write tasks | $2.75 | $2.73 | $2.74 | $2.73 |
| History, Frontend and Matching compute | $7.66 | $5.80 | $5.68 | $4.64 |
| Stock shared overhead carried forward | $12.37 | $12.37 | $12.38 | $12.37 |
| Adjustment for rounding at display precision | −$0.01 | +$0.01 | −$0.01 | $0.00 |
| **Modeled COGS** | **$49.47** | **$45.62** | **$46.43** | **$34.93** |
| **Savings vs. Stock** | — | **$3.86 (7.8%)** | **$3.04 (6.1%)** | **$14.55 (29.4%)** |
| Savings vs. Stock with hourly Astra spend held at Stock’s level | — | $4.37 (8.8%) | $3.06 (6.2%) | $5.85 (11.8%) |

The rounding row reconciles the displayed component costs with the totals. Savings use unrounded totals. Recalculating from the rounded inputs below gives $3.85 for SPEC-only savings and $2.75 for ACT-only visibility costs, each within one cent of the reported value.

The benchmark namespace’s estimated `workflow_success` counter increases during the three-hour usage windows were 22,624 for Stock, 22,622 for SPEC only, 22,608 for ACT only, and 22,620 for SPEC+ACT.

Using the reported savings, SPEC+ACT saved $7.65 more per million than the sum of the standalone savings, and $1.58 less per million with hourly Astra spend held at Stock’s level.

### Dec 8–9 overnight cloud benchmark

The cloud run used production-derived Automations and Flora traffic profiles. The per-start metrics use the benchmark’s 52,000 starts per arm, comprising 23,200 Automations and 28,800 Flora starts in the first three hours. Workers used the same seeded kill schedule with 99.5% configured availability. Server and worker builds differed by arm. Grafana shifts the SPEC+ACT series 49m 46s earlier to align the arms by elapsed time. [Grafana dashboard](https://grafana.tmprl-internal.cloud/d/spec-act-cogs-20261209/fa881fc?orgId=1&from=2026-12-09T06%3A55%3A26.000Z&to=2026-12-09T09%3A55%3A26.000Z&timezone=utc) · [Benchmark parameters and cohort results](https://app.notion.com/p/4318fc567738815db632c41549bb09fb)

| Parameter | Stock | SPEC only | ACT only | SPEC+ACT |
| --- | --- | --- | --- | --- |
| Test cell | `s-timli-stock-python` | `s-timli-spec-1207` | `s-timli-act-1208` | `s-timli-spec-act-1208` |
| Measured load on Dec 9, 2026 (UTC) | 06:55:26–09:55:26 | 06:55:26–09:55:26 | 06:55:26–09:55:26 | 07:45:12–10:45:12 |
| Start and end (Unix seconds) | 1796799326–1796810126 | 1796799326–1796810126 | 1796799326–1796810126 | 1796802312–1796813112 |

### Four-cell comparison

Raw rows report measured usage per start before the idle adjustment. Net, or idle-adjusted, rows subtract six times the usage in each cell’s Dec 9 18:30–19:00 UTC idle window before dividing by the start count. Raw totals come from the archived Grafana results. Net figures follow the benchmark report. The later idle window is the baseline for net CPU and persistence. It included retention cleanup, which affects the estimated Astra savings. [Benchmark results](https://app.notion.com/p/4318fc567738815db632c41549bb09fb)

| Metric | Stock | SPEC only | ACT only | SPEC+ACT |
| --- | ---: | ---: | ---: | ---: |
| Persistence requests per start, raw | 205.0 | 178.6 | 190.0 | 174.5 |
| Persistence requests per start, net | 133.5 | 105.1 | 120.7 | 95.4 |
| `UpdateWorkflowExecution` requests per start, net | 31.6 | 21.9 | 27.3 | 20.6 |
| `GetTimerTasks` requests per start, net | 37.0 | 30.0 | 36.1 | 29.4 |
| `GetTransferTasks` requests per start, net | 19.5 | 12.9 | 15.4 | 12.2 |
| `ReadHistoryBranch` requests per start, net | 10.1 | 6.7 | 7.9 | 5.7 |
| History CPU per start, net (ms) | 106.2 | 81.8 | 64.0 | 48.0 |
| History + Frontend + Matching CPU per start, raw (ms) | 507.3 | 468.7 | 459.0 | 446.5 |
| History + Frontend + Matching CPU per start, net (ms) | 151.9 | 115.6 | 102.4 | 81.4 |
| Successful workflow completions in the exported cohort | 28,574 | 28,574 | 28,571 | 28,573 |
| State transitions per completed workflow | 30.24 | 27.17 | 30.12 | 27.09 |
| ChatGPT Paid mean workflow duration (s) | 71.3 | 63.7 | 62.9 | 63.4 |
| Emoji Generation mean workflow duration (s) | 2.33 | 1.47 | 1.64 | 1.47 |

Relative to Stock, SPEC+ACT used **28.5% fewer net persistence requests** and **46.4% less net History, Frontend, and Matching CPU** per start. The raw reductions were **14.9%** and **12.0%**, respectively.

The visibility exports contain 51,998–52,001 records per arm for workflows started in the three-hour window. Cohort totals include later completions. The analysis applies a 4h 30m cutoff from the start of load to Flora because of worker out-of-memory failures. The Automations analysis counts completions throughout the export.

### COGS calculation

The model uses Capacity’s August 2026 discounted us-east-1 rates. Each 1,000 ops/sec costs $1.35575/hr for Cassandra queries and batches (`cassandra_query` and `cassandra_batch`, each batch counted once), $0.20/hr for each WAL stream (`wal_latency_count`), and $1.7639/hr for visibility write tasks (`task_requests`). [Capacity rates](https://app.notion.com/p/3b48fc5677388074b7fcc0c5b13d10ac) · [SAA pricing precedent](https://app.notion.com/p/4308fc567738819eb2c0dd912b8d8e5b)

Stock compute uses 157.09 net state transitions/sec and hourly rates of $0.17248 for History, $0.15232 for Frontend plus Envoy, and $0.04312 for Matching per 1,000 state transitions/sec. Candidate service costs scale by the ratio of candidate to Stock net CPU for that service. Frontend CPU serves as the proxy for Frontend plus Envoy. Shared overhead is 25% of Stock’s total hourly cost, or one-third of its direct hourly cost, carried forward at the same hourly amount for every arm. The model covers the measured load windows. Full retention lifecycle costs and actual cloud spend remain unmeasured.

| Idle-adjusted COGS input per second, unless noted | Stock | SPEC only | ACT only | SPEC+ACT |
| --- | ---: | ---: | ---: | ---: |
| Cassandra queries and batches | 109.13 | 111.99 | 109.27 | 60.75 |
| Mutable-state plus history-event WAL writes | 266.79 | 172.79 | 225.29 | 160.99 |
| Visibility write tasks | 11.74 | 11.68 | 11.73 | 11.65 |
| History CPU (cores) | 0.5113 | 0.3937 | 0.3044 | 0.2311 |
| Frontend CPU (cores) | 0.1499 | 0.1137 | 0.1396 | 0.1137 |
| Matching CPU (cores) | 0.0703 | 0.0489 | 0.0452 | 0.0473 |

```text
Net resource rate = loaded rate − same-cell idle rate
Noncompute hourly cost = sum(net noncompute rates in rate-card units × hourly unit prices)
Direct hourly cost = noncompute hourly cost + compute hourly cost
Window cost = (direct hourly cost + allocated shared hourly cost) × window hours
COGS per million = 1,000,000 × window cost ÷ successful completions in the same window
Savings per million = COGS per million(reference) − COGS per million(candidate)
Improvement (%) = 100 × savings per million ÷ COGS per million(reference)
Interaction = savings(Stock → SPEC+ACT) − savings(Stock → SPEC only) − savings(Stock → ACT only)
```

Convert counter increases to average rates by dividing by the window duration. For example, divide net ops/sec by 1,000 before applying a rate quoted per 1,000 ops/sec. For the Astra sensitivity calculation, use Stock’s hourly Cassandra cost in each candidate before dividing by that candidate’s completion count.

## Proposed follow-up using local benchmark fixtures

Run the local benchmark fixtures in four matched cloud test cells to isolate the feature effects. The local runner calls SPEC+ACT `combined`, while the overnight cloud launcher calls it `spec-act`.

| Arm | Local runner argument | SPEC speculative prefix and Workflow Task leases | ACT progress commits |
| --- | --- | --- | --- |
| Stock | `--stock` | Off | Off |
| SPEC only | `--spec` | On | Off |
| ACT only | `--act` | Off | On |
| SPEC+ACT | `--combined` | On | On |

Use the same prototype Server image and combined Python SDK build with its matching native bridge in all cells. Match region, shard count, service replicas and instance types, persistence and visibility backends, retention, and namespace configuration. Give each arm its own namespace and isolated task queue. Keep worker and load-generator sizing and placement equivalent. Measure Temporal Cloud service usage and record application worker usage separately.

The local benchmark enables `frontend.WorkerHeartbeatsEnabled` and `frontend.WorkerCommandsEnabled` on the common build and uses a `history.workflowTaskMaxLeaseDuration` of `15m`. The runner requests a lease only for SPEC and SPEC+ACT. Enable `history.enableWorkflowProgressCommit` and the worker option `speculative_workflow_task_on_activity_completion` only for ACT and SPEC+ACT. The current local runner uses unauthenticated connections and a single namespace argument. Validate authenticated connections and namespace mappings before reusing its workload driver in the cloud. [Benchmark runner](../scripts/traffic_model/local_bench/spec_act_best_case.py) · [Cloud test-cell runbook](https://github.com/temporalio/runbooks/blob/main/docs/how-to/load-generation/omes/run-on-a-test-cell.md)

### Workload and load

| Fixture | Workflow | Time scale |
| --- | --- | ---: |
| `paid-3` | ChatGPT paid automation, three polls | 0.1 |
| `paid-4` | ChatGPT paid automation, four polls | 0.1 |
| `flora-74` | Flora workspace snapshot, 74 cycles | 0.01 |

Match workflow definitions, signal timing, payloads, and Activity behavior across cells, including the 15-second floor on scaled Activity deadlines. Start with the local cadence of one start per fixture per minute in each arm, then raise rates evenly until CPU and persistence changes can be measured reliably. Keep offered rates and mix identical. Record achieved throughput and completion mix. Use single-fixture runs for per-fixture COGS. [Benchmark workloads and cadence](spec-act-best-case-benchmark.md)

### Run sequence

1. Record cell IDs, build revisions, feature settings, store types, capacity, and namespaces. Capture a quiet window in each cell with workers connected and polling. Record unrelated load and retention cleanup in both windows.
2. Smoke-test all four cells. Check namespace capabilities, workflow outcomes and histories, durable scheduling for terminal Activities, and the ACT close path. Record Workflow Tasks per completion, speculative Activity tokens, timers that fired under a lease, ACT progress metadata, and Frontend `CommitWorkflowProgress` counts. Replay sample histories by arm and workload.
3. Use a common UTC load window. Allow resource rates and active workflows to stabilize, including the longer Flora runs. Measure the same steady-state interval in all cells and capture the drain separately to verify cohort outcomes.
4. Check starts and successful completions per second, backlog, errors, and per-fixture p95 duration. Charge all measured workload traffic, including retries, with successful completions as the denominator. Resolve mismatched throughput, mix, growing backlog, or missing evidence before interpreting cost differences. Repeat comparable runs to measure variation.
5. Save time windows, Grafana links, the run manifest, history evidence, raw usage and completion counts, and the rate-card version. Measure delayed storage and cleanup through retention or document the projection used in all arms.

### Metrics and comparisons

| Component | Measure |
| --- | --- |
| Service compute | CPU and relevant memory or provisioned capacity for Frontend, History, Matching, and server Worker. |
| Persistence and WAL | Reads, writes, batches, WAL usage, and separately priced store-side compute. Record the backend and billable units. |
| Visibility and storage | Index operations, retained history and mutable-state bytes, visibility storage, and expiry or cleanup operations. |
| Protocol evidence | Workflow Tasks, lease and heartbeat traffic, progress commits, and history events or bytes. Price these counters only where they map to billable usage without double-counting. |

Apply the COGS calculation to each arm using the same metrics, rate card, and overhead allocation. Report the idle-adjusted estimate and any allocated shared costs. Include lifecycle costs once, either in the hourly model or as a per-million adjustment. If Vantage data is available, compare the model with aligned billing windows. [Capacity rates and assumptions](https://app.notion.com/p/3b48fc5677388074b7fcc0c5b13d10ac) · [SAA measurement precedent](https://app.notion.com/p/3298fc5677388024b4cad49593fb8592)

| Comparison | Savings measured |
| --- | --- |
| Stock → SPEC only | SPEC on its own |
| Stock → ACT only | ACT on its own |
| Stock → SPEC+ACT | Both features together |
| SPEC only → SPEC+ACT | ACT with SPEC enabled |
| ACT only → SPEC+ACT | SPEC with ACT enabled |

Report the interaction in dollars per million. A positive interaction means the savings with both features exceed the sum of the standalone savings.

## Commands used for the overnight cloud benchmark

Cell creation and feature flags come from shell history. The saved `launchd` files and run logs supply the launcher arguments and timing. [Schedules Test Cluster setup reference](https://app.notion.com/p/3e98fc56773880e98f46eec46f031443) · [Four-cell benchmark parameters](https://app.notion.com/p/4318fc567738815db632c41549bb09fb)

### Cell and namespace creation

Scaffold created the namespaces along with the cells. The overnight `trafficprofile` drivers and workers ran in Docker on the laptop and connected over mTLS using the `.e2e` namespaces. Stock’s separate OMES throughput-stress worker was active during the measured run, according to the cell-wide success metric.

```sh
ct scaffold environment create \
  --cell-id s-timli-stock-python --yaml v5-aws-prerelease \
  --namespace ns-timli-stock-python --omes-enabled \
  --omes-scenario throughput_stress --omes-sdk python \
  --omes-run-id marathon --omes-image-tag python-1.15.0

ct scaffold environment create \
  --cell-id s-timli-spec-1207 --yaml v5-aws-prerelease \
  --namespace ns-timli-spec-1207 \
  --temporal-version 68fda632 --agent-version 68fda632

ct scaffold environment create \
  --cell-id s-timli-act-1208 --yaml v5-aws-prerelease \
  --namespace ns-timli-act-1208 \
  --temporal-version 19f8066b --agent-version 19f8066b

ct scaffold environment create \
  --cell-id s-timli-spec-act-1208 --yaml v5-aws-prerelease \
  --namespace ns-timli-spec-act-1208 \
  --temporal-version 19f8066b --agent-version 19f8066b
```

### Feature configuration

The benchmark log also records routing the public `GetSystemInfo` call to Frontend for ACT and SPEC+ACT before launch. The launcher checked capabilities against those endpoints.

```sh
omni ocld test dc cell patch -c s-timli-spec-1207 --json '{
  "frontend.WorkerCommandsEnabled": [{"constraints": null, "value": true}],
  "history.workflowTaskMaxLeaseDuration": [{"constraints": null, "value": "15m"}]
}'

ct ocld test dc cell patch -c s-timli-act-1208 --json '{
  "history.enableWorkflowProgressCommit": [
    {"value": true, "constraints": {"namespace": "ns-timli-act-1208.e2e"}}
  ]
}'

ct ocld test dc cell patch -c s-timli-spec-act-1208 --json '{
  "history.enableWorkflowProgressCommit": [
    {"value": true, "constraints": {"namespace": "ns-timli-spec-act-1208.e2e"}}
  ],
  "frontend.WorkerCommandsEnabled": [
    {"value": true, "constraints": {"namespace": "ns-timli-spec-act-1208.e2e"}}
  ],
  "frontend.WorkerHeartbeatsEnabled": [
    {"value": true, "constraints": {"namespace": "ns-timli-spec-act-1208.e2e"}}
  ]
}'
```

### Launch OMES

The two archived `launchd` jobs were configured for 12 hours with `MINS=720`. These shell commands reproduce the saved program arguments.

```sh
benchmark_dir="$HOME/.t3/worktrees/omes/trafficprofile-speculat-926673b0ae41897c/bench-out/sdk-replay-publish-20261208"

# local.omes.nde-three-12h-20261208T225307.plist
MINS=720 /usr/bin/caffeinate -ims /opt/homebrew/bin/bash \
  "$benchmark_dir/run-paired-24h.sh" stock spec act

# local.omes.spec-act-12h.20261208T234310.plist
MINS=720 /usr/bin/caffeinate -ims /opt/homebrew/bin/bash \
  "$benchmark_dir/run-paired-24h.sh" spec-act
```

The launcher called `python3 scripts/traffic_model/model.py configure` for `automations-us-prod` and `flora-us-prod` with `--mode measured --scale .001 --duration 720m --seed 1 --time-scale 1`. It started the Python workers with `temporal-omes run-worker --app trafficprofile` and the paired drivers with `temporal-omes run-scenario --scenario project`. Each worker and driver pair used the same run ID and source suffix. The launcher checked poller readiness before releasing load at the recorded start time.

### Export workflows and query metrics

The archived `export.sh` used `temporal workflow list` over mTLS, filtering by the OMES task queue and by start time in `[T0, T0+3h)`. These invocations cover both traffic sources for all four arms. They use the original run IDs and UTC epoch start times.

```sh
cd "$benchmark_dir/four-cell-analysis" || exit 1
three_arm_run=nde-720m-20261208225323-79606
combined_run=nde-720m-20261208234310-13456

for source in automations flora; do
  bash export.sh stock ns-timli-stock-python.e2e "$three_arm_run" 1796799326 "$source"
  bash export.sh spec ns-timli-spec-1207.e2e "$three_arm_run" 1796799326 "$source"
  bash export.sh act ns-timli-act-1208.e2e "$three_arm_run" 1796799326 "$source"
  bash export.sh spec-act ns-timli-spec-act-1208.e2e "$combined_run" 1796802312 "$source"
done
python3 analyze.py "$benchmark_dir"
```

For the initial server check, `pq.py` called `ct kubectl --context <cell> -d 2h get --raw` against the cell’s `monitoring/thanos-query` API proxy. The full comparison used Grafana’s `dev thanos` data source because the first part of the run had already aged out of cell-local Prometheus. The cost model uses instant PromQL `increase` queries over `[3h]` ending at `1796810126` for Stock, SPEC, and ACT, and `1796813112` for SPEC+ACT. It takes the `[30m]` idle increase ending at `1796842800` and multiplies that by six before subtraction. [Grafana queries and dashboard](https://grafana.tmprl-internal.cloud/d/spec-act-cogs-20261209/fa881fc?orgId=1)
