# Benchmark Temporal server cost by operation — implementation plan

> **For agentic workers:** Use superpowers:subagent-driven-development or superpowers:executing-plans. Execute the numbered steps in "How to execute this plan cheaply", each on the tier it names. The sections before it are reference data.

**Goal:** Build an OMES simulator that reproduces the ten selected workflows’ server traffic, lifetimes and timers. For each namespace, identify which operations account for the largest share of server CPU, persistence work and storage at the achieved workload.

**Architecture:** Run the six-type Automations mix and four-type Flora mix independently on an instrumented Temporal test deployment. Join the simulator’s operation counts to service metrics, database telemetry and sampled server profiles from the same measurement window. Publish the measured operation rankings, their attribution coverage and the evidence behind each finding.

**First runnable slice:** Smoke-test one short profile per namespace to verify the counters end to end. Next profile AutomationProcessor and OrbitVmOnDemandWorkflow in their respective namespaces. They account for about 44% and 63% of their scoped billable Actions and expose different timer and activity patterns. Those shares determine where to instrument first; the benchmark determines which operations consume the most server resources.

**Tech stack:** OMES Go project harness and Temporal Go SDK testsuite (reference implementation), OMES Python project harness and Temporal Python SDK (measured implementation from Phase 4c, see D7), instrumented Temporal Server and persistence backend, Prometheus, sampled CPU profiles, Python standard library for aggregation.

**Spec:** The following scope, target tables and trace observations transcribe the user’s dashboard and ten JSON exports. They are the implementation reference. [Original dashboard](/Users/timli/.t3/userdata/attachments/92ceda78-eea4-40c6-8c73-afb40bbc03dc-23bd2f1a-52b3-4e87-940e-1f1e8aba0fea.png)

## Global constraints

- “ignore workflowtype and namespace that i did not mention in the prompt” — use exactly the ten namespace/type pairs below. Exclude any out-of-scope child execution and disclose the resulting difference in the parent’s observable actions.
- The source names identify traffic profiles. Use a local server for development and two dedicated test namespaces for load generation and server telemetry. Pass the destination namespace separately from the source profile.
- The dashboard covers seven complete days, or 604,800 seconds. Its counts are rounded and its exact UTC bounds and within-week time series are unspecified. Capture the dashboard query, timezone and bounds with any follow-up export.
- Run synthetic operations. Keep business payloads, identities, production queue names and external service calls out of fixtures. Store structural data, duration, attempt and payload-size information. Work stays uncommitted unless explicitly requested.

## What runs on the server

Every call that creates load is real Temporal traffic. Schedule each remote activity on its worker queue. Use the existing OMES worker activities for elapsed service time, heartbeat, retry, or synthetic payload behavior. Register no business services. The workflow creates durable SDK timers for the waits seen in history, awaits their futures, and cancels outstanding timers on the same signal or update paths as the source. Long-lived workflows stay open between tasks. An activity’s process timer consumes a worker slot without adding a durable timer to the history.

For example, the Paid trace schedules three 20-second durable timers and four remote activities over about 71 seconds. The Emoji trace schedules one activity that idles for about 1.45 seconds and has zero durable timers. Both can reproduce their server interaction patterns with no model inference, VM, workspace, or automation execution. Keep full elapsed time for measured runs. Scale **arrivals** to fit the test environment. Accelerated time is for functional smoke tests.

## The result each namespace should produce

A ranked table must answer two questions: **Which operation consumes the most resources at this workload? Which operation is expensive each time it occurs?** For example, report timer expiration as CPU-seconds/hour, share of measured server CPU and CPU-ms per expiration. A cheap operation that repeats millions of times can be the largest cost center.

Report three separate rankings: server CPU, persistence reads/writes (and physical bytes or IOPS where available), and retained storage or byte-hours. Record operation rate and end-to-end latency alongside them. Workflow type is a drill-down dimension. The dashboard’s billable Actions are an input for matching production traffic. A dollar ranking requires deployment-specific infrastructure unit costs and non-overlapping resource categories; resource rankings are the primary deliverable.

## Production targets

All volume columns are **millions in seven days**. Runs/s is the mean **completed-run** rate. Actions/run is a window-level intensity for reconciliation. Actions can come from workflows open across either window boundary. Neither quantity directly identifies independent client starts. Use the original column values as input and round only for display.

### Default benchmark scale

Use **1% of each namespace’s seven-day average throughput** for the first operation-cost ranking. Apply the same 0.01 multiplier to each type’s independent arrivals and external traffic, preserving dependencies so linked signals, retries and continuations are generated only once. Keep timer deadlines, activity durations and retry backoff at real time. Run the namespaces separately.

| Namespace | Completed runs/s | Completed activities/s | Billable Actions/s |
|---|---:|---:|---:|
| automations-us-prod | 21.49 | 81.16 | 305.26 |
| flora-us-prod | 26.67 | 97.15 | 210.36 |

These are steady-state validation targets for the selected profiles. Configure the driver in independent starts/s. At 1%, measure CPU and persistence cost per operation after timer cohorts have warmed up. Report rankings at the tested scale, since server batching, cache behavior and contention can change at higher throughput.

### automations-us-prod

| Workflow type | Runs M | Activities M | Billable actions M | Runs/s | Actions/run |
|---|---:|---:|---:|---:|---:|
| AutomationProcessor | 589.10 | 2,160 | 8,080 | 974.04 | 13.716 |
| ChatGPTAutomationPaidWorkflow | 293.93 | 1,250 | 4,750 | 486.00 | 16.160 |
| DotDreamerWorkflow | 250.46 | 835.09 | 3,160 | 414.12 | 12.617 |
| DotAutomationWorkflow | 88.04 | 367.12 | 1,330 | 145.57 | 15.107 |
| ChatGPTAutomationFreeWorkflow | 47.36 | 266.09 | 1,080 | 78.31 | 22.804 |
| AutomationEmojiGenerationWorkflow | 30.54 | 30.54 | 62.27 | 50.50 | 2.039 |
| **Scoped total** | **1,299.43** | **4,908.84** | **18,462.27** | **2,148.53** | |

The mean is 30,526.24 billable actions/s. AutomationProcessor drives about 44% of the selected action volume. Calibrate it first, then check Paid and Free independently even though their sample traces look alike.

### flora-us-prod

| Workflow type | Runs M | Activities M | Billable actions M | Runs/s | Actions/run |
|---|---:|---:|---:|---:|---:|
| OrbitVmOnDemandWorkflow | 38.65 | 3,780 | 8,020 | 63.91 | 207.503 |
| FloraWorkspaceSnapshotWorkflow | 588.91 | 1,110 | 2,660 | 973.73 | 4.517 |
| FloraWorkspaceSetupWorkflow | 542.08 | 542.07 | 1,110 | 896.30 | 2.048 |
| OrbitRootRecoveryWorkflow | 443.39 | 443.39 | 932.86 | 733.12 | 2.104 |
| **Scoped total** | **1,613.03** | **5,875.46** | **12,722.86** | **2,667.05** | |

The mean is 21,036.47 billable actions/s. OrbitVmOnDemandWorkflow represents only 2.4% of these runs and about 63% of the actions. A uniform workflow mix would miss the dominant cost driver. Both namespace action rates here are billable volume divided by time. Compare capacity limits using the service’s operating APS metric.

### Additional dashboard calibration inputs

“Activities/WF” belongs to completed executions. The six columns to its right in the screenshot use **potential workflow starts**. SWS means Signal-With-Start. Retain these columns independently until the dashboard query establishes the denominator, attribution rules and exact counts. In particular, a Signal-With-Start request can reach an already-running execution.

| Workflow | Activities/WF | Activity | Child WF | Nexus | Signal | SWS | Timer |
|---|---:|---:|---:|---:|---:|---:|---:|
| AutomationProcessor | 3.66 | 3.96 | .03 | 0 | .03 | .09 | 2.34 |
| ChatGPTAutomationPaidWorkflow | 4.27 | 3.61 | .02 | 0 | .01 | .04 | 2.09 |
| DotDreamerWorkflow | 3.33 | 2.96 | 0 | 0 | .08 | .21 | 1.75 |
| DotAutomationWorkflow | 4.17 | 3.59 | 0 | 0 | .01 | .15 | 1.98 |
| ChatGPTAutomationFreeWorkflow | 5.62 | 3.40 | 0 | 0 | .03 | .08 | 2.68 |
| AutomationEmojiGenerationWorkflow | 1.00 | 1.00 | 0 | 0 | 0 | 0 | 0 |
| OrbitVmOnDemandWorkflow | 97.93 | 93.61 | 0 | 0 | 0 | 0 | 81.37 |
| FloraWorkspaceSnapshotWorkflow | 1.88 | 1.68 | 0 | 0 | 0 | .19 | 1.28 |
| FloraWorkspaceSetupWorkflow | 1.00 | 1.00 | 0 | 0 | 0 | 0 | 0 |
| OrbitRootRecoveryWorkflow | 1.00 | 1.00 | 0 | 0 | 0 | 0 | 0 |

## What the samples establish

A trace is one example of ordering and timing. Counts below show **scheduled remote activities**, **started/fired/canceled timers**, and **patch/local-activity markers**. “Prior” means this run began through Continue-As-New. Preserve run boundaries in accounting. Open traces end at the last exported event.

| Type | Events | Completed workflow tasks | Remote | Timers | Markers | Observed span | Distinguishing behavior |
|---|---:|---:|---:|---|---|---|---|
| AutomationProcessor | 93 | 10 | 5 | 4/4/0 | 24/14 | 61h45m | Prior. Startup, two day-long waits and a jittered wait, dispatch, status sync, completion |
| ChatGPTAutomationPaidWorkflow | 58 | 8 | 4 | 3/3/0 | 9/5 | 71s | Prior. Three 20s timers and startup loads, status sync, completion |
| DotDreamerWorkflow | 46 | 4 | 1 | 2/1/1 | 16/8 | 5h11m | Prior. An inbound signal interrupts a long wait, then completion |
| DotAutomationWorkflow | 82 | 8 | 5 | 2/2/0 | 24/12 | 20h12m | Inbound signal, startup and jittered wait, dispatch and status sync, completion |
| ChatGPTAutomationFreeWorkflow | 58 | 8 | 4 | 3/3/0 | 9/5 | 65s | Prior. Same observed remote sequence as Paid, different population mean |
| AutomationEmojiGenerationWorkflow | 11 | 2 | 1 | 0/0/0 | 0/0 | 1.61s | Single completed activity |
| OrbitVmOnDemandWorkflow | 310 | 50 | 34 | 18/10/7 | 10/0 | ≥4h20m | Prior. Six accepted and completed updates, maintenance and claim loops, one pending timer, open |
| FloraWorkspaceSnapshotWorkflow | 822 | 149 | 74 | 75/74/0 | 2/0 | ≥10h00m | Initial schedule_snapshot signal, repeated ~8-minute timer and snapshot activity, one pending timer, open |
| FloraWorkspaceSetupWorkflow | 11 | 2 | 1 | 0/0/0 | 0/0 | 5m23s | Attempt 2 after a heartbeat timeout. Dashboard also flags markers across this type |
| OrbitRootRecoveryWorkflow | 11 | 2 | 1 | 0/0/0 | 0/0 | 26m14s | Successful activity start records attempt 2 |

No sample records a child initiation. Five start from a previous run. The VM sample also contains an activity on attempt 2. Neither a retry probability nor a continuation frequency can be inferred from these observations alone.

## How to execute this plan cheaply

Every step is self-contained. Give a worker **only** its step, the "Fixed decisions" section and the files under **Reads**. Each step names the cheapest tier that can do it reliably.

| Tier | Use for | Models |
|---|---|---|
| **S** | Steps written as exact instructions: copy given code or data, implement a function against given test values, run commands and compare output with a given table | Claude Haiku at xhigh effort, Luna at max effort, or DeepSeek V4.1 Flash at max effort |
| **M** | A scoped feature whose spec leaves some design to the worker | Claude Sonnet, GPT standard-class, Gemini Pro |
| **L** | Temporal semantics, ambiguous trace interpretation, attribution method, final conclusions | Claude Opus or the top reasoning model of any provider |
| **H** | Human: cloud credentials, cell creation, cost approval | — |

### Rules for S workers

S steps are written so that no design decision is left to the worker. Follow them literally.

1. Do the numbered sub-steps in order. Run the check after each sub-step before starting the next.
2. Create or edit only the files the step lists. Copy given code and JSON exactly, including names, field names and numbers.
3. Do not change a test or an expected value to make a check pass. Do not refactor, rename or "improve" code you were not asked to write.
4. If a check fails, read the error, fix only your own new code, and rerun. After **two** failed fixes, stop.
5. Stop immediately, without guessing, when the step says "stop and report", when a file or function the step names does not exist, or when an instruction contradicts what you see.
6. End with this report:

```
Step: <number>
Result: done | stopped
Files changed: <paths>
Check command: <command>
Check output (last 20 lines):
<output>
If stopped, why: <one sentence>
```

### Rules for M and L workers

- Write only the files under **Writes**. If another file must change, stop and report.
- Run the **Done when** check and paste the tail of its output in your report. A red check means not done.
- When **Escalate if** fires, or after two failed attempts at the same approach, hand the step to the next tier with the failing output and what was tried.

For every worker: never commit, and never copy payloads, identities, queue names or other business data from the exports into any file. Keep only structure, durations, attempts and byte sizes.

Dependency order (steps on the same line can run in parallel):

```
0.1 (H + S, alongside phases 1–4)
1.1 · 1.3 · 2.1 · 6.2
1.2 (after 1.1) · 2.2 (after 2.1) · 3.1-S steps (after 2.1) · 3.1-M/L steps (after 1.3 and 2.1)
1.4 and 3.2 (after 1.2 and all of 3.1)
4.1 → 4.2
6.1 → 5.1 → 5.2 → 5.3 → 5.4
6.3 (after 5.3) → 6.4 → 7.1
```

## Fixed decisions

Changing one of these is an L-tier decision.

**D1 — Ten workflows of our own.** Each source type gets its own Go workflow function in `workers/go/apps/trafficprofile/`, registered under the source type name. Each file registers itself from `init()` through `register` (step 2.1), so parallel steps never edit a shared file. Durations, counts and byte sizes come from the workflow input, so sample and calibrated variants are data. Continue-as-new uses `workflow.GetInfo(ctx).WorkflowType.Name`. The Go kitchen sink is not used: it hard-codes `"kitchenSink"` for continue-as-new and child starts (`workers/go/workerlib/kitchensink/kitchen_sink.go:271,285`), and its signals carry action sets.

**D2 — One activity.** `traffic_activity` covers every remote and local activity; its behavior is fixed in step 2.1. One scheduled activity per source activity keeps dispatch, completion and history counts equal to the source.

**D3 — Compressed time: a measured run takes about one hour.** Each namespace runs with one `time_scale` so its longest profile lasts 30 minutes:

| Namespace | Longest profile | time_scale |
|---|---|---|
| automations-us-prod | AutomationProcessor, 61h45m = 222,300 s | 1,800 / 222,300 ≈ 0.0081 |
| flora-us-prod | FloraWorkspaceSnapshotWorkflow, observed prefix ≥ 10h = 36,000 s | 1,800 / 36,000 = 0.05 |

A measured run is 30 minutes of warm-up, which fills open inventory to steady state, then 30 minutes of measurement. `time_scale` multiplies timers, activity durations, external-event offsets, timeouts and retry intervals; scaled heartbeat timeouts and retry intervals are floored at 1 s, and start- and schedule-to-close timeouts at min(unscaled, 10 s), because no trace relies on them firing and a 1 s deadline fails on ordinary queueing delay. The driver sleeps through each profile's scaled `span_ms` before waiting for the close, so its history long polls do not add measurable server load. Start rates stay at 1% of production.

Compression keeps operation rates at steady state and the operations per run. It changes these, which every report must state:

- open inventory and retained storage shrink by `time_scale`; report storage scaled back by 1 / `time_scale` and label it as an estimate;
- timers and activities shorter than about a second become sub-second;
- heartbeat counts and worker slot occupancy shrink.

Step 5.2 measures whether per-operation server cost changes with the scale. Because chains last at most 30 minutes, `Execute` waits for its chain to close, as `workers/go/apps/helloworld/helloworld.go` does. Concurrency is about 1.25 × start rate × mean scaled lifetime. A workflow whose source trace is still open ends itself right after issuing the trace's last command, so a pending timer is started but never fires or is canceled. That completion is synthetic; reports label it.

**D4 — Configs live in the Go module** at `workers/go/apps/trafficprofile/configs/`. The Go worker image copies `workers/go`, so a cell driver can read them; step 0.1 confirms the in-image path.

**D5 — Formats.** Formats that an S step reads or writes are fixed in this plan: the manifest (1.1), the Go helper API, `ActivitySpec`, the profile file (2.1), and the records file (2.2). S models copy formats; they do not design them. Every other format is defined by the step that first writes it and documented at the top of the defining file. Later steps read the definition and do not change it; if they need a change, they report it back.

**D6 — Run tracking is already in place.** The Go harness tags every workflow that a project starts or signal-with-starts with the `OmesExecutionID` search attribute (`workers/go/harness/execution_id.go`). If the namespace lacks the attribute, it logs a warning and starts untagged. `--export-histories-dir` reads only the first page of `ListWorkflowExecutions`, so use it for smoke runs only. `scripts/traffic_model/history_counts.py` (already in the repo) prints structural counts for any exported history file or folder.

**D7 — Python measures, Go stays as the reference (added 2026-12-04).** The source workers run a Core-based SDK: across the ten exports every patch is a `core_patch` marker (94) and every local activity a `core_local_activity` marker (44), with no Go `Version`, `SideEffect` or `LocalActivity` markers. The Go app reproduces event counts but not the SDK's command batching, poller behaviour, eager-activity handling or marker shapes, all of which the server pays for. Phase 4c ports the app to Python, the user's chosen Core-based SDK. Python runs every measured run from Phase 4c on (local runs after Run A, and the cell). The Go app stays in the repo, unchanged, as the tested reference: Python steps port from it, and 4c.6 compares the two to measure how much the SDK moves server cost. Both read the same config files (D4) and write the same records format (2.2), so `model.py`, `reconcile.py`, `window.py` and `server_cost.py` do not change.

## Phase 0 — confirm the test-cell path

### 0.1 [H + S] Run a project app on a test cell with helloworld

**Goal:** find out how to run a custom project app on a test cell, before any trafficprofile code exists. The S worker reads and drafts; the human runs every `ct` command.

**Create:** the file `docs/namespace-traffic-simulation.md` with only a heading `# Namespace traffic simulation` and a section `## Cell setup`.

S sub-steps:

1. Read these files completely: `/Users/timli/code/runbooks/docs/how-to/load-generation/omes/run-on-a-test-cell.md`, `/Users/timli/code/runbooks/docs/how-to/load-generation/omes/verify-a-load-run.md`, `/Users/timli/code/runbooks/docs/how-to/test-cells/create.md`, `dockerfiles/go.Dockerfile`, `dockerfiles/cli.Dockerfile`.
2. Under `## Cell setup`, write these four questions as `###` headings, and under each write what the files say, quoting the line and file name. Write "Not answered by the docs" where they are silent. Do not guess.
   1. How do we pass `--app helloworld` to the Go worker that Scaffold deploys? (Fact: `go.Dockerfile` has `ENTRYPOINT ["/app/temporal-omes", "run-worker", "--language", "go", "--dir-name", "prepared"]`, so extra arguments are appended.)
   2. Which image and command can run the driver `run-scenario --scenario project --option language=go --option project-name=helloworld --option prebuilt-project-dir=<dir>`? (Facts: `cli.Dockerfile` builds only the omes binary, not the Go worker program; `ct omes run` accepts only scenario, sdk, max-concurrent and duration.)
   3. At which path inside the Go worker image does a file from `workers/go/apps/<app>/configs/` appear?
   4. Does Scaffold register the `OmesExecutionID` search attribute on the cell namespace?
3. Under a `### Commands for the human` heading, write the Scaffold dry-run command from `run-on-a-test-cell.md` with `--omes-image-tag` left as `<TAG>`, and the driver command for question 2 with every unknown written as `<UNKNOWN: what is needed>`.
4. Stop and report. The human runs the commands, fills in the unknowns, and runs helloworld for 10 iterations.

**Done when (human):** helloworld runs 10 iterations on a cell, the `verify-a-load-run.md` checks pass, and the four answers in the doc are complete. **Escalate if:** an image or chart change is needed. A Dockerfile change in this repo is an M step; a saas-components change needs human approval.

## Phase 1 — offline model (Python standard library only)

All files are in `scripts/traffic_model/` unless noted. Test command: `python3 -m unittest discover -s scripts/traffic_model`.

### 1.1 [S] Write the two manifests

**Create exactly:** `workers/go/apps/trafficprofile/configs/automations-us-prod.manifest.json` and `workers/go/apps/trafficprofile/configs/flora-us-prod.manifest.json`.

1. Create the folder `workers/go/apps/trafficprofile/configs/` if it does not exist.
2. Write this text, unchanged, to `automations-us-prod.manifest.json`:

```json
{"source": "automations-us-prod", "window_seconds": 604800, "rows": [
  {"type": "AutomationProcessor", "runs": 589100000, "activities": 2160000000, "actions": 8080000000, "activities_per_completed_run": 3.66, "per_potential_start": {"activity": 3.96, "child_wf": 0.03, "nexus": 0.0, "signal": 0.03, "signal_with_start": 0.09, "timer": 2.34}},
  {"type": "ChatGPTAutomationPaidWorkflow", "runs": 293930000, "activities": 1250000000, "actions": 4750000000, "activities_per_completed_run": 4.27, "per_potential_start": {"activity": 3.61, "child_wf": 0.02, "nexus": 0.0, "signal": 0.01, "signal_with_start": 0.04, "timer": 2.09}},
  {"type": "DotDreamerWorkflow", "runs": 250460000, "activities": 835090000, "actions": 3160000000, "activities_per_completed_run": 3.33, "per_potential_start": {"activity": 2.96, "child_wf": 0.0, "nexus": 0.0, "signal": 0.08, "signal_with_start": 0.21, "timer": 1.75}},
  {"type": "DotAutomationWorkflow", "runs": 88040000, "activities": 367120000, "actions": 1330000000, "activities_per_completed_run": 4.17, "per_potential_start": {"activity": 3.59, "child_wf": 0.0, "nexus": 0.0, "signal": 0.01, "signal_with_start": 0.15, "timer": 1.98}},
  {"type": "ChatGPTAutomationFreeWorkflow", "runs": 47360000, "activities": 266090000, "actions": 1080000000, "activities_per_completed_run": 5.62, "per_potential_start": {"activity": 3.4, "child_wf": 0.0, "nexus": 0.0, "signal": 0.03, "signal_with_start": 0.08, "timer": 2.68}},
  {"type": "AutomationEmojiGenerationWorkflow", "runs": 30540000, "activities": 30540000, "actions": 62270000, "activities_per_completed_run": 1.0, "per_potential_start": {"activity": 1.0, "child_wf": 0.0, "nexus": 0.0, "signal": 0.0, "signal_with_start": 0.0, "timer": 0.0}}
]}
```

3. Write this text, unchanged, to `flora-us-prod.manifest.json`:

```json
{"source": "flora-us-prod", "window_seconds": 604800, "rows": [
  {"type": "OrbitVmOnDemandWorkflow", "runs": 38650000, "activities": 3780000000, "actions": 8020000000, "activities_per_completed_run": 97.93, "per_potential_start": {"activity": 93.61, "child_wf": 0.0, "nexus": 0.0, "signal": 0.0, "signal_with_start": 0.0, "timer": 81.37}},
  {"type": "FloraWorkspaceSnapshotWorkflow", "runs": 588910000, "activities": 1110000000, "actions": 2660000000, "activities_per_completed_run": 1.88, "per_potential_start": {"activity": 1.68, "child_wf": 0.0, "nexus": 0.0, "signal": 0.0, "signal_with_start": 0.19, "timer": 1.28}},
  {"type": "FloraWorkspaceSetupWorkflow", "runs": 542080000, "activities": 542070000, "actions": 1110000000, "activities_per_completed_run": 1.0, "per_potential_start": {"activity": 1.0, "child_wf": 0.0, "nexus": 0.0, "signal": 0.0, "signal_with_start": 0.0, "timer": 0.0}},
  {"type": "OrbitRootRecoveryWorkflow", "runs": 443390000, "activities": 443390000, "actions": 932860000, "activities_per_completed_run": 1.0, "per_potential_start": {"activity": 1.0, "child_wf": 0.0, "nexus": 0.0, "signal": 0.0, "signal_with_start": 0.0, "timer": 0.0}}
]}
```

4. Run this check from the repository root. It must print `ok`:

```sh
python3 - <<'EOF'
import json
d = "workers/go/apps/trafficprofile/configs/"
a = json.load(open(d + "automations-us-prod.manifest.json"))
f = json.load(open(d + "flora-us-prod.manifest.json"))
assert [r["type"] for r in a["rows"]] == ["AutomationProcessor", "ChatGPTAutomationPaidWorkflow", "DotDreamerWorkflow", "DotAutomationWorkflow", "ChatGPTAutomationFreeWorkflow", "AutomationEmojiGenerationWorkflow"]
assert [r["type"] for r in f["rows"]] == ["OrbitVmOnDemandWorkflow", "FloraWorkspaceSnapshotWorkflow", "FloraWorkspaceSetupWorkflow", "OrbitRootRecoveryWorkflow"]
assert sum(r["actions"] for r in a["rows"]) == 18_462_270_000
assert sum(r["runs"] for r in a["rows"]) == 1_299_430_000
assert sum(r["activities"] for r in a["rows"]) == 4_908_840_000
assert sum(r["actions"] for r in f["rows"]) == 12_722_860_000
assert sum(r["runs"] for r in f["rows"]) == 1_613_030_000
assert sum(r["activities"] for r in f["rows"]) == 5_875_460_000
print("ok")
EOF
```

### 1.2 [S] Rates, quotas and schedule

**Create exactly:** `scripts/traffic_model/model.py` and `scripts/traffic_model/test_model.py`. **Needs:** step 1.1.

1. In `model.py`, write these four functions with exactly these names and arguments. Use only the Python standard library.

```python
def load_manifest(path):
    """Return the parsed manifest JSON (a dict with "source", "window_seconds", "rows")."""

def rates(row, seconds):
    """Return {"runs_s": row["runs"] / seconds,
               "activities_s": row["activities"] / seconds,
               "actions_s": row["actions"] / seconds}."""

def quotas(rows, n):
    """Split n iterations across rows in proportion to row["runs"].
    1. total = sum of row["runs"].
    2. For each row: base = (n * row["runs"]) // total and remainder = (n * row["runs"]) % total.
       Use integers only, never floats.
    3. left = n - sum of all base values.
    4. Sort rows by (-remainder, row["type"]) and add 1 to the base of the first `left` rows.
    5. Return a dict {type: count} with keys in the manifest's row order."""

def schedule(rows, n, seed):
    """Return a list of n type names: each type repeated quotas(rows, n)[type] times,
    in manifest row order, then shuffled with random.Random(seed).shuffle(list)."""
```

2. In `test_model.py`, write a `unittest.TestCase` that loads both manifests from `workers/go/apps/trafficprofile/configs/` using a path built from `os.path.dirname(__file__)` (two folders up is the repo root), and asserts exactly these values:

| Call | Expected |
|---|---|
| `round(rates(automations_rows[0], 604800)["runs_s"], 2)` | `974.04` |
| `round(sum(rates(r, 604800)["runs_s"] for r in automations_rows) / 100, 2)` | `21.49` |
| `round(sum(rates(r, 604800)["activities_s"] for r in automations_rows) / 100, 2)` | `81.16` |
| `round(sum(rates(r, 604800)["actions_s"] for r in automations_rows) / 100, 2)` | `305.26` |
| `round(sum(rates(r, 604800)["runs_s"] for r in flora_rows) / 100, 2)` | `26.67` |
| `round(sum(rates(r, 604800)["activities_s"] for r in flora_rows) / 100, 2)` | `97.15` |
| `round(sum(rates(r, 604800)["actions_s"] for r in flora_rows) / 100, 2)` | `210.36` |
| `quotas(automations_rows, 1)` | `{"AutomationProcessor": 1, "ChatGPTAutomationPaidWorkflow": 0, "DotDreamerWorkflow": 0, "DotAutomationWorkflow": 0, "ChatGPTAutomationFreeWorkflow": 0, "AutomationEmojiGenerationWorkflow": 0}` |
| `quotas(automations_rows, 10)` | `{"AutomationProcessor": 5, "ChatGPTAutomationPaidWorkflow": 2, "DotDreamerWorkflow": 2, "DotAutomationWorkflow": 1, "ChatGPTAutomationFreeWorkflow": 0, "AutomationEmojiGenerationWorkflow": 0}` |
| `quotas(automations_rows, 10000)` | `{"AutomationProcessor": 4534, "ChatGPTAutomationPaidWorkflow": 2262, "DotDreamerWorkflow": 1927, "DotAutomationWorkflow": 678, "ChatGPTAutomationFreeWorkflow": 364, "AutomationEmojiGenerationWorkflow": 235}` |
| `quotas(flora_rows, 1)` | `{"OrbitVmOnDemandWorkflow": 0, "FloraWorkspaceSnapshotWorkflow": 1, "FloraWorkspaceSetupWorkflow": 0, "OrbitRootRecoveryWorkflow": 0}` |
| `quotas(flora_rows, 10)` | `{"OrbitVmOnDemandWorkflow": 0, "FloraWorkspaceSnapshotWorkflow": 4, "FloraWorkspaceSetupWorkflow": 3, "OrbitRootRecoveryWorkflow": 3}` |
| `quotas(flora_rows, 10000)` | `{"OrbitVmOnDemandWorkflow": 239, "FloraWorkspaceSnapshotWorkflow": 3651, "FloraWorkspaceSetupWorkflow": 3361, "OrbitRootRecoveryWorkflow": 2749}` |
| `quotas([{"type": "b", "runs": 1}, {"type": "a", "runs": 1}], 1)` | `{"b": 0, "a": 1}` (tie broken by name) |
| `schedule(automations_rows, 10, 7) == schedule(automations_rows, 10, 7)` | `True` |
| `sorted(schedule(automations_rows, 10, 7))` | the 10 names from `quotas(automations_rows, 10)`, sorted |

3. Run `python3 -m unittest discover -s scripts/traffic_model -v`. Every test must pass.

### 1.3 [M] Extract structural timelines from the ten exports

**Reads:** one export to learn its shape: `{"events": [...]}` with `eventId`, `eventType`, `eventTime` and `*EventAttributes`. The ten exports are the `*-json.json` files in `/Users/timli/.t3/userdata/attachments/`; that folder also holds unrelated HTML and PNG files. Also read the "What the samples establish" table and `scripts/traffic_model/history_counts.py`.
**Writes:** `model.py` (`extract` subcommand), `test_model.py`, small hand-made fixtures in `scripts/traffic_model/testdata/` (never copies of the exports).

`model.py extract --history-dir DIR --out FILE` reads `DIR/*.json`, keeps files whose start event's `workflowType.name` is one of the ten types, and fails on a duplicate or missing type. Per type it writes the totals in the sample table and an ordered timeline: for each completed workflow task, its offset and the commands it issued; for each inbound signal or update, its offset; for each activity, its scheduled, started and closed offsets, attempt, retry policy, timeouts and input/output byte lengths after base64 decoding. Offsets are milliseconds from the start event. No payload contents. Document the output format at the top of `model.py` (D5); the M and L steps of 3.1 read it.

**Done when** the test command is green, the tests cover reordered files, an unrelated type, a missing type and a truncated open trace, and running on the real exports reproduces every number in the sample table. `history_counts.py` already reproduces events, activities, timers and markers for all ten exports and can be used to cross-check. **Escalate if** a count still disagrees after one fix: an L worker decides whether the table or the event interpretation is wrong.

### 1.4 [M] `baseline` and `configure`

**Reads:** steps 1.2 and 1.3, D3, D4, the config format from step 2.2, "Default benchmark scale".
**Writes:** `model.py`, `test_model.py`, `workers/go/apps/trafficprofile/configs/{automations,flora}-us-prod.smoke.json`.

- `model.py baseline --source NAME` prints per-type rates, mix and activity counts at 1×, 1% and 0.1%.
- `model.py configure --source NAME --mode smoke|measured --scale 0.01 --chain-minutes 30 --duration 1h --seed N --out FILE` builds a step-2.2 config from the manifest and the profiles in `configs/profiles/`. Smoke: one iteration per type, `time_scale` 0.001 (Automations) or 0.01 (Flora: at 0.001 the 1 s floors break FloraWorkspaceSetupWorkflow's retry), and the records path set to the absolute path of `smoke-out/<source>.records.jsonl` (step 4.1 and 4.2 read it there). Measured: `time_scale` = chain-minutes × 60 ÷ the longest profile span (D3), and a schedule from `schedule(rows, n, seed)` with n = round(namespace runs/s × scale × duration seconds), cycled by iteration. It prints the matching `--max-iterations-per-second` (runs/s × scale) and `--max-concurrent` = ceil(1.25 × that rate × mean scaled lifetime in seconds).

**Done when** the test command is green, both smoke configs are generated, a test checks that the six-entry Automations smoke schedule names six distinct types, and a test checks that measured `time_scale` is 0.0081 ± 0.0001 for Automations and 0.05 for Flora.

## Phase 2 — Go app foundation

Test command: `go -C workers/go test ./apps/trafficprofile ./apps`.

### 2.1 [M] App skeleton, fixed helper API, Emoji as the worked example

The S steps in phase 3 paste code that calls this API, so its names, signatures and JSON keys are fixed (D5). Implement exactly this surface; internal details are yours.

**Reads:** D1–D5, `workers/go/apps/helloworld/helloworld.go`, `workers/go/harness/worker.go`, `workers/go/workerlib/kitchensink/kitchen_sink.go:510-575`.
**Writes:** `workers/go/apps/trafficprofile/{app.go, api.go, activity.go, automation_emoji_generation_workflow.go, automation_emoji_generation_workflow_test.go, testhelper_test.go, activity_test.go}`, `workers/go/apps/trafficprofile/configs/profiles/AutomationEmojiGenerationWorkflow.sample.json`, plus one line in `workers/go/apps/registry.go` (`"trafficprofile": trafficprofile.App`).

Fixed API in package `trafficprofile`:

```go
// Input is the single argument of every traffic workflow.
type Input struct {
	TimeScale float64         `json:"time_scale"`
	Params    json.RawMessage `json:"params"`
	Padding   []byte          `json:"padding"` // sized by the profile's input_bytes
}

// ActivitySpec configures one traffic_activity call. Durations are unscaled milliseconds.
type ActivitySpec struct {
	DurationMs          int64   `json:"duration_ms"`
	InputBytes          int     `json:"input_bytes"`
	OutputBytes         int     `json:"output_bytes"`
	FailAttempts        int32   `json:"fail_attempts"`         // attempts 1..FailAttempts fail
	FailMode            string  `json:"fail_mode"`             // "retryable" or "heartbeat_timeout"
	FailAfterMs         int64   `json:"fail_after_ms"`         // retryable: run this long, then fail
	HeartbeatIntervalMs int64   `json:"heartbeat_interval_ms"` // 0 = never heartbeat
	StartToCloseMs      int64   `json:"start_to_close_ms"`
	ScheduleToCloseMs   int64   `json:"schedule_to_close_ms"`
	HeartbeatTimeoutMs  int64   `json:"heartbeat_timeout_ms"`
	RetryInitialMs      int64   `json:"retry_initial_ms"`
	RetryBackoff        float64 `json:"retry_backoff"`
	RetryMaxIntervalMs  int64   `json:"retry_max_interval_ms"`
	RetryMaxAttempts    int32   `json:"retry_max_attempts"` // 0 = unlimited
}

func register(name string, workflowFunc any)                                      // call from init()
func decodeParams(in Input, out any) error                                         // json.Unmarshal of in.Params
func startActivity(ctx workflow.Context, scale float64, spec ActivitySpec) workflow.Future
func runLocalActivity(ctx workflow.Context, scale float64, durationMs int64) error  // local traffic_activity, waits
func newTimer(ctx workflow.Context, scale float64, ms int64) workflow.Future       // durable timer
func version(ctx workflow.Context, changeID string)                                // one MARKER_RECORDED via SideEffect (GetVersion would also upsert TemporalChangeVersion)
func result(n int) []byte                                                          // n zero bytes

type singleActivityParams struct {
	Activity    ActivitySpec `json:"activity"`
	ResultBytes int          `json:"result_bytes"`
}

// singleActivity runs params.Activity once and returns result(params.ResultBytes).
func singleActivity(ctx workflow.Context, in Input) ([]byte, error)
```

Every workflow has the signature `func(ctx workflow.Context, in Input) ([]byte, error)`.

`traffic_activity` behavior (D2): attempts `1..fail_attempts` fail — `heartbeat_timeout` blocks on `ctx.Done()` without heartbeating; `retryable` runs `fail_after_ms` (heartbeating at the interval) then returns a retryable application error. Later attempts run `duration_ms` (heartbeating at the interval) and return `output_bytes` random bytes. Its input is `input_bytes` random bytes plus the spec. `startActivity` scales durations and intervals by `scale`, floors nonzero timeouts and retry intervals at 1 s, and leaves zero values unset. Copy logic from `Delay`, `Payload`, `RetryableError` and `Heartbeat` in `kitchen_sink.go`.

Fixed profile file format (`configs/profiles/<Type>.<variant>.json`):

```json
{"type": "<workflow type>", "variant": "sample", "input_bytes": 144, "run_timeout_ms": 900000,
 "external": [], "params": {}}
```

`external` entries are `{"offset_ms": 0, "kind": "signal" | "update" | "signal_with_start", "name": "...", "bytes": 0}`. `params` is the type's own parameter object.

Fixed test helper in `testhelper_test.go`:

```go
type sampleCounts struct {
	Activities, TimersStarted, TimersFired, TimersCanceled, LocalActivities int
	Completed                                                               bool
}

// runSample loads the profile file (path relative to the package directory), runs its
// workflow in go.temporal.io/sdk/testsuite with time_scale 1 and traffic_activity mocked
// to succeed at once, delivers its external entries with RegisterDelayedCallback, and
// returns the counts. Activities counts distinct activity IDs.
func runSample(t *testing.T, profilePath string) sampleCounts
```

The worked example, which the S steps copy:

- `automation_emoji_generation_workflow.go` registers `AutomationEmojiGenerationWorkflow` and returns `singleActivity(ctx, in)`.
- The profile is `{"type": "AutomationEmojiGenerationWorkflow", "variant": "sample", "input_bytes": 144, "run_timeout_ms": 900000, "external": [], "params": {"activity": {"duration_ms": 1453, "input_bytes": 144, "output_bytes": 104, "start_to_close_ms": 120000, "schedule_to_close_ms": 900000, "retry_initial_ms": 1000, "retry_backoff": 2, "retry_max_interval_ms": 100000, "retry_max_attempts": 2}, "result_bytes": 104}}`.
- The test asserts `runSample(...) == sampleCounts{Activities: 1, Completed: true}`.

`activity_test.go` uses `testsuite.TestActivityEnvironment` to test retryable failure then success on attempt 2, heartbeat-timeout mode blocking until cancel, output size, and scaled duration.

**Done when** the test command is green, `go -C workers/go vet ./apps/trafficprofile` is clean, and every name above exists with the exact signature (S steps will paste code against it).

### 2.2 [M] Project driver

**Reads:** D3, D5, D6, `workers/go/harness/project.go`, `workers/go/apps/helloworld/helloworld.go`, `api.go` from 2.1.
**Writes:** `workers/go/apps/trafficprofile/{config.go, driver.go, driver_test.go}`, and the `Project: &harness.ProjectHandlers{Init: ..., Execute: ...}` wiring in `app.go`.

- Define the config format in `config.go` (D5 owner): source, mode, seed, `time_scale`, records path, a schedule of profile keys, and the profiles (same object as the 2.1 profile file).
- `Init` validates the config (every schedule key has a profile, every profile type is registered) and opens the records file for append behind a mutex.
- Records format, fixed because S step 4.2 reads it: one JSON object per line, `{"ts": "<RFC3339Nano>", "workflow_id": "...", "type": "...", "variant": "...", "call": "start" | "signal_with_start" | "signal" | "update", "ok": true, "err": ""}`.
- `Execute` picks the profile for `iteration % len(schedule)`. Workflow ID: `<executionID>-<type>-<iteration>`. It starts the workflow (input: `time_scale`, the profile's `params`, `input_bytes` of padding; run timeout from `run_timeout_ms` scaled with the 1 s floor; 0 = none) or signal-with-starts it, sends `external` entries at their scaled offsets (`SignalWorkflow`; `UpdateWorkflow` waiting for completion), and waits for the run to close. It records every call and returns on context cancellation. The harness adds `OmesExecutionID` (D6).
- Tests use `go.temporal.io/sdk/mocks.Client`: config validation errors, selection by iteration, IDs unique across execution IDs, record lines written, waiting for close.

**Done when** the test command is green.

## Phase 3 — The ten workflows

Emoji is done in 2.1. Four types are S steps with the code given below. The other five need judgment and are M or L.

### 3.1-S1 [S] FloraWorkspaceSetupWorkflow and OrbitRootRecoveryWorkflow

**Needs:** step 2.1. **Create exactly:** `workers/go/apps/trafficprofile/flora_workspace_setup_workflow.go`, `orbit_root_recovery_workflow.go`, `single_activity_types_test.go`, `configs/profiles/FloraWorkspaceSetupWorkflow.sample.json`, `configs/profiles/OrbitRootRecoveryWorkflow.sample.json`.

1. Check that `workers/go/apps/trafficprofile/automation_emoji_generation_workflow.go` exists and that `api.go` defines `singleActivity`, `register` and `Input`. If not, stop and report.
2. Write `flora_workspace_setup_workflow.go`:

```go
package trafficprofile

import "go.temporal.io/sdk/workflow"

func init() { register("FloraWorkspaceSetupWorkflow", floraWorkspaceSetupWorkflow) }

// floraWorkspaceSetupWorkflow runs one activity; attempt 1 fails by heartbeat timeout.
func floraWorkspaceSetupWorkflow(ctx workflow.Context, in Input) ([]byte, error) {
	return singleActivity(ctx, in)
}
```

3. Write `orbit_root_recovery_workflow.go`:

```go
package trafficprofile

import "go.temporal.io/sdk/workflow"

func init() { register("OrbitRootRecoveryWorkflow", orbitRootRecoveryWorkflow) }

// orbitRootRecoveryWorkflow runs one activity; attempt 1 fails with a retryable error.
func orbitRootRecoveryWorkflow(ctx workflow.Context, in Input) ([]byte, error) {
	return singleActivity(ctx, in)
}
```

4. Write `configs/profiles/FloraWorkspaceSetupWorkflow.sample.json`:

```json
{"type": "FloraWorkspaceSetupWorkflow", "variant": "sample", "input_bytes": 624, "run_timeout_ms": 2100000,
 "external": [],
 "params": {"activity": {"duration_ms": 22038, "input_bytes": 624, "output_bytes": 3024,
   "fail_attempts": 1, "fail_mode": "heartbeat_timeout", "heartbeat_interval_ms": 60000,
   "start_to_close_ms": 1800000, "schedule_to_close_ms": 2100000, "heartbeat_timeout_ms": 300000,
   "retry_initial_ms": 1000, "retry_backoff": 2, "retry_max_interval_ms": 100000, "retry_max_attempts": 2},
  "result_bytes": 3024}}
```

5. Write `configs/profiles/OrbitRootRecoveryWorkflow.sample.json`:

```json
{"type": "OrbitRootRecoveryWorkflow", "variant": "sample", "input_bytes": 400, "run_timeout_ms": 4500000,
 "external": [],
 "params": {"activity": {"duration_ms": 419, "input_bytes": 400, "output_bytes": 76,
   "fail_attempts": 1, "fail_mode": "retryable", "fail_after_ms": 1572870, "heartbeat_interval_ms": 30000,
   "start_to_close_ms": 3600000, "schedule_to_close_ms": 4500000, "heartbeat_timeout_ms": 60000,
   "retry_initial_ms": 1000, "retry_backoff": 2, "retry_max_interval_ms": 100000, "retry_max_attempts": 0},
  "result_bytes": 76}}
```

6. Write `single_activity_types_test.go`:

```go
package trafficprofile

import "testing"

func TestFloraWorkspaceSetupWorkflow(t *testing.T) {
	got := runSample(t, "configs/profiles/FloraWorkspaceSetupWorkflow.sample.json")
	if want := (sampleCounts{Activities: 1, Completed: true}); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestOrbitRootRecoveryWorkflow(t *testing.T) {
	got := runSample(t, "configs/profiles/OrbitRootRecoveryWorkflow.sample.json")
	if want := (sampleCounts{Activities: 1, Completed: true}); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}
```

7. Run `go -C workers/go test ./apps/trafficprofile -run 'TestFloraWorkspaceSetupWorkflow|TestOrbitRootRecoveryWorkflow' -v`. Both tests must pass. Then run `go -C workers/go vet ./apps/trafficprofile`; it must print nothing.

Where the numbers come from, for the reviewer: Setup's attempt 1 hits the 300 s heartbeat timeout and attempt 2 runs 22,038 ms; Recovery's attempt 1 runs about 1,572,870 ms before an application error and attempt 2 runs 419 ms. Attempt behavior is checked against a real server in 4.1, because the test helper mocks the activity.

### 3.1-S2 [S] ChatGPTAutomationPaidWorkflow and ChatGPTAutomationFreeWorkflow

**Needs:** step 2.1. **Create exactly:** `workers/go/apps/trafficprofile/chat_gpt_automation.go`, `chat_gpt_automation_test.go`, `configs/profiles/ChatGPTAutomationPaidWorkflow.sample.json`, `configs/profiles/ChatGPTAutomationFreeWorkflow.sample.json`.

1. Check that `api.go` defines `register`, `Input`, `ActivitySpec`, `decodeParams`, `startActivity`, `runLocalActivity`, `newTimer`, `version` and `result`. If any is missing, stop and report.
2. Write `chat_gpt_automation.go`. The comments map each part to the workflow task it reproduces in the source trace.

```go
package trafficprofile

import "go.temporal.io/sdk/workflow"

func init() {
	register("ChatGPTAutomationPaidWorkflow", chatGPTAutomationPaidWorkflow)
	register("ChatGPTAutomationFreeWorkflow", chatGPTAutomationFreeWorkflow)
}

// chatGPTAutomationParams drives both ChatGPT automation types.
type chatGPTAutomationParams struct {
	StartupLocalMs int64 `json:"startup_local_ms"`
	TimerMs        int64 `json:"timer_ms"`
	// Loads is the variable block: each entry adds one timer, one local
	// activity and one load activity. Step 3.2 changes its length.
	Loads       []ActivitySpec `json:"loads"`
	Status      ActivitySpec   `json:"status"`
	ResultBytes int            `json:"result_bytes"`
}

func chatGPTAutomationPaidWorkflow(ctx workflow.Context, in Input) ([]byte, error) {
	return chatGPTAutomation(ctx, in)
}

func chatGPTAutomationFreeWorkflow(ctx workflow.Context, in Input) ([]byte, error) {
	return chatGPTAutomation(ctx, in)
}

func chatGPTAutomation(ctx workflow.Context, in Input) ([]byte, error) {
	var p chatGPTAutomationParams
	if err := decodeParams(in, &p); err != nil {
		return nil, err
	}
	s := in.TimeScale

	// Workflow task 1: four version markers and two local activities.
	version(ctx, "p1")
	version(ctx, "p2")
	if err := runLocalActivity(ctx, s, p.StartupLocalMs); err != nil {
		return nil, err
	}
	version(ctx, "p3")
	if err := runLocalActivity(ctx, s, p.StartupLocalMs); err != nil {
		return nil, err
	}
	version(ctx, "p4")

	for i, load := range p.Loads {
		if i == 1 {
			version(ctx, "p8")
		}
		if err := newTimer(ctx, s, p.TimerMs).Get(ctx, nil); err != nil {
			return nil, err
		}
		if err := runLocalActivity(ctx, s, 0); err != nil {
			return nil, err
		}
		if i == 0 {
			version(ctx, "p5")
			version(ctx, "p6")
			version(ctx, "p7")
		}
		if err := startActivity(ctx, s, load).Get(ctx, nil); err != nil {
			return nil, err
		}
	}

	version(ctx, "p9")
	if err := startActivity(ctx, s, p.Status).Get(ctx, nil); err != nil {
		return nil, err
	}
	return result(p.ResultBytes), nil
}
```

3. Write `configs/profiles/ChatGPTAutomationPaidWorkflow.sample.json`:

```json
{"type": "ChatGPTAutomationPaidWorkflow", "variant": "sample", "input_bytes": 436, "run_timeout_ms": 0,
 "external": [],
 "params": {"startup_local_ms": 3700, "timer_ms": 20000,
  "loads": [
   {"duration_ms": 373, "input_bytes": 240, "output_bytes": 1992, "start_to_close_ms": 60000, "retry_initial_ms": 1000, "retry_backoff": 2, "retry_max_interval_ms": 3600000, "retry_max_attempts": 36},
   {"duration_ms": 488, "input_bytes": 240, "output_bytes": 1996, "start_to_close_ms": 60000, "retry_initial_ms": 1000, "retry_backoff": 2, "retry_max_interval_ms": 3600000, "retry_max_attempts": 36},
   {"duration_ms": 285, "input_bytes": 240, "output_bytes": 1992, "start_to_close_ms": 60000, "retry_initial_ms": 1000, "retry_backoff": 2, "retry_max_interval_ms": 3600000, "retry_max_attempts": 36}],
  "status": {"duration_ms": 1233, "input_bytes": 120, "output_bytes": 88, "start_to_close_ms": 60000, "retry_initial_ms": 1000, "retry_backoff": 2, "retry_max_interval_ms": 100000, "retry_max_attempts": 3},
  "result_bytes": 76}}
```

4. Write `configs/profiles/ChatGPTAutomationFreeWorkflow.sample.json`:

```json
{"type": "ChatGPTAutomationFreeWorkflow", "variant": "sample", "input_bytes": 440, "run_timeout_ms": 0,
 "external": [],
 "params": {"startup_local_ms": 30, "timer_ms": 20000,
  "loads": [
   {"duration_ms": 337, "input_bytes": 240, "output_bytes": 1940, "start_to_close_ms": 60000, "retry_initial_ms": 1000, "retry_backoff": 2, "retry_max_interval_ms": 3600000, "retry_max_attempts": 36},
   {"duration_ms": 590, "input_bytes": 240, "output_bytes": 1940, "start_to_close_ms": 60000, "retry_initial_ms": 1000, "retry_backoff": 2, "retry_max_interval_ms": 3600000, "retry_max_attempts": 36},
   {"duration_ms": 3442, "input_bytes": 240, "output_bytes": 1940, "start_to_close_ms": 60000, "retry_initial_ms": 1000, "retry_backoff": 2, "retry_max_interval_ms": 3600000, "retry_max_attempts": 36}],
  "status": {"duration_ms": 339, "input_bytes": 120, "output_bytes": 88, "start_to_close_ms": 60000, "retry_initial_ms": 1000, "retry_backoff": 2, "retry_max_interval_ms": 100000, "retry_max_attempts": 3},
  "result_bytes": 76}}
```

5. Write `chat_gpt_automation_test.go`:

```go
package trafficprofile

import "testing"

func TestChatGPTAutomationWorkflows(t *testing.T) {
	want := sampleCounts{Activities: 4, TimersStarted: 3, TimersFired: 3, LocalActivities: 5, Completed: true}
	for _, path := range []string{
		"configs/profiles/ChatGPTAutomationPaidWorkflow.sample.json",
		"configs/profiles/ChatGPTAutomationFreeWorkflow.sample.json",
	} {
		if got := runSample(t, path); got != want {
			t.Fatalf("%s: got %+v, want %+v", path, got, want)
		}
	}
}
```

6. Run `go -C workers/go test ./apps/trafficprofile -run TestChatGPTAutomationWorkflows -v`. It must pass. Then run `go -C workers/go vet ./apps/trafficprofile`; it must print nothing.

The source traces have 9 version markers and 5 local-activity markers each (14 `MARKER_RECORDED` events); step 4.1 checks that on a real server.

### 3.1-M/L Five types that need judgment

**Reads:** D1–D3, D5, `api.go` and `testhelper_test.go` from 2.1, `chat_gpt_automation.go` from 3.1-S2 as a style example, the step-1.3 timeline for the type, its row in "What the samples establish", and the output of `python3 scripts/traffic_model/history_counts.py <export>` for that type.
**Writes:** `workers/go/apps/trafficprofile/<type_snake>.go`, `<type_snake>_test.go`, `configs/profiles/<Type>.sample.json`.

Reproduce the trace's commands in its workflow-task grouping, using the 2.1 API. Comment each workflow task as 3.1-S2 does. Mark the variable activity block with a comment naming its count parameter, for step 3.2. The test asserts the sample-table row through `runSample`. **Done when** `go -C workers/go test ./apps/trafficprofile -run Test<Type>` passes. **Escalate if** the trace needs a behavior the 2.1 API or helper cannot express; report it, since 2.1 owns them.

| Type | Tier | Notes |
|---|---|---|
| AutomationProcessor | M | Two 86,400 s timers plus a jittered wait, dispatch and status sync; 5 activities, 4 timers, 24 version and 14 local-activity markers |
| DotAutomationWorkflow | M | Inbound signal, startup, jittered wait, dispatch and status sync |
| DotDreamerWorkflow | M | An inbound signal cancels the pending long timer: 2 started, 1 fired, 1 canceled |
| FloraWorkspaceSnapshotWorkflow | M | Initial `schedule_snapshot` signal, then 74 cycles of an ~8-minute timer plus a snapshot activity, then one more timer started, after which the workflow returns (D3) |
| OrbitVmOnDemandWorkflow | L | Six updates (four `prepare_turn`, two `track_child_turn`) racing maintenance timers, concurrent timers and one retry: 34 activities; 18 timers started, 10 fired and 7 canceled at the cutoff, after which the workflow returns (D3) |

### 3.2 [M] Calibrated variants

**Reads:** the 3.1 workflows and profiles, the "Additional dashboard calibration inputs" table.
**Writes:** `model.py` (`configure --variants calibrated`), `test_model.py`, `configs/profiles/<Type>.calibrated-*.json`.

For each type, emit floor and ceiling variants of the marked count parameter (for ChatGPT types, the length of `loads`) whose weights reproduce the dashboard's Activities/WF mean: Automations 3.66, 4.27, 3.33, 4.17, 5.62, 1.00; Flora VM 97.93, Snapshot 1.88, Setup 1.00, Recovery 1.00. Keep mandatory operations. When the sampled mandatory count already exceeds the target, use a documented short path. For Snapshot, the two-point case (1 activity vs 74) gives a long-run fraction of (1.88 − 1)/(74 − 1) ≈ 1.21%; label it a hypothesis. Name every calibrated variant `synthetic`. Signal-With-Start, signal and continuation frequencies stay off until same-window production counts exist.

**Done when** the test command is green and a test checks each type's weighted activity mean against its target within 0.01.

## Phase 4 — Local smoke

### 4.1 [S] Smoke both namespaces on a local dev server

**Needs:** steps 1.4, 2.2 and all of 3.1. **Changes no files.** Run every command from the repository root.

1. Start a local server in the background and leave it running through step 4.2:

```sh
mkdir -p smoke-out
temporal server start-dev --headless --port 7233 --db-filename smoke-out/dev.db > smoke-out/server.log 2>&1 &
for i in $(seq 1 30); do temporal workflow list --limit 1 > /dev/null 2>&1 && echo server-up && break; sleep 1; done
```

It must print `server-up`. If not, stop and report the last 20 lines of `smoke-out/server.log`.

2. Run both smokes. Each must end with exit code 0:

```sh
smoke() {
  go run ./cmd/omes run-scenario-with-worker --scenario project \
    --language go --app trafficprofile --run-id "$1-smoke" --iterations "$2" \
    --max-concurrent "$2" --timeout 10m --option language=go \
    --option project-name=trafficprofile --option project-config-file="$3" \
    --export-histories-dir "smoke-out/$1" > "smoke-out/$1.log" 2>&1
  echo "exit=$?"
}
smoke automations 6 workers/go/apps/trafficprofile/configs/automations-us-prod.smoke.json
smoke flora 4 workers/go/apps/trafficprofile/configs/flora-us-prod.smoke.json
```

If either prints an exit code other than 0, stop and report the last 50 lines of its log. Do not edit code.

3. Print the history counts:

```sh
python3 scripts/traffic_model/history_counts.py smoke-out/automations smoke-out/flora
```

4. Compare each line with this table. `act`, `t_start`, `t_fire`, `t_cancel` and `max_attempt` must match exactly. `markers` must match where a number is given. 

| type | act | t_start | t_fire | t_cancel | markers | max_attempt | end |
|---|---|---|---|---|---|---|---|
| AutomationEmojiGenerationWorkflow | 1 | 0 | 0 | 0 | 0 | 1 | COMPLETED |
| ChatGPTAutomationPaidWorkflow | 4 | 3 | 3 | 0 | 14 | 1 | COMPLETED |
| ChatGPTAutomationFreeWorkflow | 4 | 3 | 3 | 0 | 14 | 1 | COMPLETED |
| AutomationProcessor | 5 | 4 | 4 | 0 | — | 1 | COMPLETED |
| DotAutomationWorkflow | 5 | 2 | 2 | 0 | — | 1 | COMPLETED |
| DotDreamerWorkflow | 1 | 2 | 1 | 1 | — | 1 | COMPLETED |
| FloraWorkspaceSetupWorkflow | 1 | 0 | 0 | 0 | 0 | 2 | COMPLETED |
| OrbitRootRecoveryWorkflow | 1 | 0 | 0 | 0 | 0 | 2 | COMPLETED |
| FloraWorkspaceSnapshotWorkflow | 74 | 75 | 74 | 0 | — | 1 | COMPLETED |
| OrbitVmOnDemandWorkflow | 34 | 18 | 10 | 7 | — | 2 | COMPLETED |

Snapshot and VM are open in production; here they complete right after their last observed command (D3).

5. Report the full output of step 3 and list every row that differs from the table. Leave the server running for 4.2.

### 4.2 [S] Reconcile script

**Needs:** step 4.1 with its server still running, and the records files it wrote. **Create exactly:** `scripts/traffic_model/reconcile.py`, `scripts/traffic_model/test_reconcile.py`, and files under `scripts/traffic_model/testdata/reconcile/`.

1. The Automations smoke records are in `smoke-out/automations-us-prod.records.jsonl`. Its execution ID is the part of any `workflow_id` before `-<type>-<iteration>`. Capture real CLI output into test data:

```sh
ID=<execution id>
mkdir -p scripts/traffic_model/testdata/reconcile
temporal workflow list --query "OmesExecutionID='$ID'" -o json > scripts/traffic_model/testdata/reconcile/list.json
cp smoke-out/automations-us-prod.records.jsonl scripts/traffic_model/testdata/reconcile/records.jsonl
```

`list.json` is a JSON array. In each element, the type name is at `["type"]["name"]` and the status at `["status"]`, for example `"WORKFLOW_EXECUTION_STATUS_COMPLETED"`.

2. Write `reconcile.py` with:

```python
def load_records(path):
    """Return the list of JSON objects in the records file, one per line."""

def accepted_by_type(records):
    """Return {type: number of records with call in ("start", "signal_with_start") and ok == True}."""

def status_by_type(executions):
    """executions is the parsed list.json. Return {type: {status: count}}, where status is
    the status string with the prefix "WORKFLOW_EXECUTION_STATUS_" removed."""

def report(accepted, statuses):
    """Return a text table with one row per type, sorted by type name, and the columns
    type, accepted, COMPLETED, FAILED, CANCELED, TERMINATED, TIMED_OUT, RUNNING (missing counts are 0),
    separated by two spaces."""

def main(argv):
    """Usage: reconcile.py --records FILE --execution-id ID [--address HOST:PORT] [--namespace NS]
    Runs `temporal workflow list --query "OmesExecutionID='ID'" -o json` (adding --address and
    --namespace when given) with subprocess.run(..., capture_output=True, check=True),
    then prints report(...)."""
```

3. Write `test_reconcile.py` that uses the captured `list.json` and `records.jsonl` and asserts: `accepted_by_type` gives 1 for each of the six Automations types; `status_by_type` gives `{"COMPLETED": 1}` for each of them; `report` contains one line per type. Add one test for `main` that replaces `subprocess.run` with `unittest.mock.patch` returning the captured `list.json` text.
4. Run `python3 -m unittest discover -s scripts/traffic_model -v`. All tests must pass.
5. Run the real command and report its output:

```sh
python3 scripts/traffic_model/reconcile.py --records smoke-out/automations-us-prod.records.jsonl --execution-id "$ID"
```

6. Stop the dev server: `kill %1` or `pkill -f "temporal server start-dev"`.

## Phase 4b — Local benchmark (added 2026-12-04, alongside the cell)

A dry run of phases 5–6 on the laptop, so the measurement pipeline and a first ranking exist before the cell. Its numbers are indicative only: all server services share one process, persistence is Postgres 16 rather than the production store, and the driver and worker share the laptop's CPU.

- **Setup** (`scripts/traffic_model/local_bench/`): `server.sh up` starts Postgres (with `pg_stat_statements`) and Prometheus in Docker and creates the schema; `server.sh run` runs the Temporal server built from source (`workers/go/.devserver`) with pprof on 7936 and metrics on 8000. Register the namespace and the search attribute once: `temporal operator namespace create default` and `temporal operator search-attribute create --name OmesExecutionID --type Keyword` (the project scenario does not register it against this server).
- **Quiet window:** `capture.sh bench-out/quiet-N 300 3` on the idle server gives the background CPU that `bucket_cpu` subtracts.
- **Measured run:** `run.sh <source> <scale>` generates the config, drives load for 30 min of warm-up and 30 min of measurement with `--continue-on-iteration-failure`, captures the measured window (`capture.sh`: 6 CPU profiles, `pg_stat_statements` and table sizes at both ends, window bounds for Prometheus), then drains. Run one namespace at a time.
- **Scale:** 0.1% first for both namespaces, then step up (0.3%, 1%) until backlog growth, timer lateness or throttling appears; report the highest sustained scale.
- **Analysis:** step 6.1 defines `buckets.json`, `queries.json` and `window.py` against this server; step 6.3 turns each window summary into the per-namespace report. Both carry over to the cell.

## Phase 4c — Python app (added 2026-12-04, see D7)

Port `workers/go/apps/trafficprofile/` to `workers/python/apps/trafficprofile/` with the same behaviour, configs and records. The Go files are the spec: when this section and a Go file disagree, the Go file wins and the step reports the difference. Python test command (from `workers/python`): `uv run python -m unittest discover -s apps/trafficprofile/tests -t .` (the repo uses `unittest`; harness tests: `cd harness && uv run python -m unittest discover -s tests -p 'test_*.py'`). The local benchmark server on 7233 already has `OmesExecutionID` registered; use it instead of starting a dev server on the same port.

### 4c.1 [M] Harness: execution-ID tagging and a helloworld check

**Writes:** `workers/python/harness/src/harness/client.py` (or a new `execution_id.py` next to it), its test in `workers/python/harness/tests/`.

Port `workers/go/harness/execution_id.go`: a client interceptor that adds `OmesExecutionID=<execution_id>` to the search attributes of every `start_workflow` and signal-with-start the project issues, merged with any attributes the caller set. When the namespace rejects the attribute, log one warning, start untagged, and skip the attribute for the rest of the run. Install it in the project server's client from `Init` (`harness/project.py`), not in the worker's client. Then confirm that the existing Python helloworld project runs through the same path the smoke uses: `go run ./cmd/omes run-scenario-with-worker --scenario project --language python --app helloworld --run-id py-hello --iterations 2 --max-concurrent 2 --timeout 2m --option language=python --option project-name=helloworld` against a local dev server, and `temporal workflow list --query "OmesExecutionID IS NOT NULL"` lists both workflows. **Done when** the harness tests pass and both workflows are tagged.

### 4c.2 [M] App skeleton, helper API, activity, Emoji as the worked example

**Reads:** `api.go`, `activity.go`, `app.go`, `config.go`, `emoji*.go` and their tests. **Writes:** `workers/python/apps/trafficprofile/{__init__.py, app.py, api.py, activity.py, config.py, emoji.py}`, `tests/`, and the `"trafficprofile"` entry in `workers/python/apps/registry.py`.

Keep the Go helper names in snake_case and the same semantics: `scaled`, `scaled_deadline` (floor at min(unscaled, 10 s)), `new_timer` (floor 1 ms for non-zero waits), heartbeat and retry floors of 1 s, `result(n)` (n incompressible bytes; any fixed-seed generator), and the config and `ActivitySpec` parsing from `config.go`, reading the same JSON. Use the SDK's own constructs where the source used them, since D7 is about matching the SDK:

- `version(change_id)` is `async` and awaits a zero-length `traffic_activity` local activity: one marker, no other event. `workflow.patched()` is not used: sdk-core (flag `UpsertSearchAttributeOnPatch`, no opt-out in temporalio 1.31) also upserts `TemporalChangeVersion` per new patch ID, and the source histories have 94 `core_patch` markers and no upserts, so it would add an event and a visibility write per patch. The marker name differs from the source (`core_local_activity`); the server cost of a marker does not depend on its name.
- Local activities use `workflow.execute_local_activity`, which records `core_local_activity` markers.
- `traffic_activity` keeps the Go activity's sleep, heartbeat, failure and payload behaviour.

Each workflow module registers itself in a module-level list that `app.py` imports, so the parallel 4c.3 steps never edit a shared file. Tests use `temporalio.testing.WorkflowEnvironment.start_time_skipping()` with `traffic_activity` replaced by a test activity, and assert the same event counts as the Go test for the type. **Done when** the Emoji test passes and its history counts equal the Go test's.

### 4c.3 [S × 5, M × 5] Port the other nine workflows

One step per Go workflow file, in the same split as Phase 3. The five types from 3.1-S1 and 3.1-S2 are S; the five from 3.1-M/L are M. Each step reads its Go file and test, `api.py` and `emoji.py`, and writes only `<type>.py` and its test. Rules: the same commands in the same order; the same timer, cancel, signal, update and continue-as-new paths; durations, counts and sizes from the input only. Each test asserts the Go test's event counts for the type. **Done when** every test passes; a type whose counts cannot match reports why instead of changing the counts.

### 4c.4 [M] Project driver

**Reads:** `driver.go`, `driver_test.go`, `harness/project.py`. **Writes:** `workers/python/apps/trafficprofile/driver.py`, its test, and the `ProjectHandlers` wiring in `app.py`.

Port the driver from `driver.go` with the same behaviour:

- Profile selection by iteration, workflow IDs unique across execution IDs, and padding and args from random bytes.
- The same records-file lines (2.2), written to a directory created if missing.
- External signals and updates at their scaled offsets. On an external-call error, terminate the workflow if it is still running and fail the iteration.
- A sleep through the scaled `span_ms` before awaiting the result.

The config arrives as `ProjectInitContext.config_json`; parse it once in `init`. Tests use a mocked client, as `driver_test.go` does, including the terminate-on-error case. **Done when** the tests pass.

### 4c.5 [S] Python smoke and reconcile

Repeat 4.1 and 4.2 with the language switched. In the step-4.1 `smoke` function, replace `--language go` and `--option language=go` with `--language python` and `--option language=python`, and write to `smoke-out/py-$1` instead of `smoke-out/$1`. Run both smokes against a fresh dev server, then run `python3 scripts/traffic_model/history_counts.py smoke-out/py-automations smoke-out/py-flora` and the step-4.2 `reconcile.py` command on the Python records file. Expected:

- the 4.1 table, with the same two known differences (VM 305, Snapshot 823);
- markers named `core_local_activity` only (see 4c.2 on `version`);
- no `UPSERT_WORKFLOW_SEARCH_ATTRIBUTES` event that the Go history lacks;
- reconcile reports every record matched.

Report each row that differs, side by side with the Go smoke row. **Done when** all four hold, or the differences are reported and an L worker accepts them.

### 4c.6 [M] Local benchmark: Go against Python

Add a `LANGUAGE` environment variable (default `python`) to `local_bench/run.sh`, used for `--language` and `--option language=`. Repeat Run A (Automations at 0.1%) with Python and generate its report with `server_cost.py`. Compare it with the Go Run A report:

- server CPU-ms per workflow task, timer fire and activity completion;
- persistence requests per start;
- Postgres WAL per start;
- worker CPU;
- workflow-task schedule-to-start latency.

Log the comparison in `docs/namespace-traffic-benchmark-log.md`. A Python worker is single-threaded for workflow code. If its CPU nears one core, or schedule-to-start latency grows, at a scale step, add worker processes on the same task queue before reading server limits, and record the worker count. From here, Flora at 0.1%, the step-ups, and the Phase 5 cell use Python.

## Phase 5 — Test cell (needs 0.1, 4c and 6.1)

### 5.1 [H + S] Build images and deploy

**S part:** read the "Cell setup" section of `docs/namespace-traffic-simulation.md`. Print the build, Scaffold and driver commands from it with `<TAG>` replaced by `python-$(git rev-parse HEAD)` (worker, built from `dockerfiles/python.Dockerfile`; D7) and `cli-$(git rev-parse HEAD)` (driver), and every other placeholder left as is. Run no `ct` command. **H part:** run them; allow at least an hour for image propagation to ECR. Record the worker and driver image tags, commit, SDK version and server version in the run manifest. For a server branch, Scaffold takes `--temporal-version` and `--agent-version` with the eight-character image tag from the server PR's Release → tag-images job. The image-tag guidance in `deploy-branch.md` is a draft and conflicts with `run-on-a-test-cell.md`; follow the latter.

### 5.2 [H + S, L reads the result] Check that compression does not change per-operation cost

Run the Flora mix at 1% twice, each for 30 minutes of warm-up and 30 minutes of measurement: once at `time_scale` 0.05 and once at 0.1. With the step-6.1 telemetry and step-6.2 functions, compare CPU-ms per timer fire, per activity completion and per workflow-task completion, and persistence writes per operation. The L worker decides whether the difference exceeds the window-to-window spread. If it does, stop and report to the user before 5.3, because the one-hour design would then bias the ranking.

### 5.3 [H + S] Measured runs

**S part, before each run:** run `python3 scripts/traffic_model/model.py configure --source <NAME> --mode measured --scale <0.001 or 0.01> --chain-minutes 30 --duration 1h --seed 1 --out <FILE>` and print the driver command with the `--max-iterations-per-second` and `--max-concurrent` values it printed, `--duration 1h` and `--timeout 90m`. **S part, after each run:** run `reconcile.py` and the checks in `verify-a-load-run.md` that need no credentials, and record accepted starts per minute from the records file.

**H part:** run each namespace separately, first at 0.1% and then at 1%. The first 30 minutes are warm-up and the last 30 are the measured window; at 1% repeat at least three times for a spread. Keep workers running through drain. If the driver falls behind its rate, split the work across drivers with disjoint run IDs and sum their offered rates. Record the first scale with persistent backlog growth, timer lateness or throttling; if 1% is not sustainable, report the highest sustained scale and its bottleneck.

### 5.4 [H] Teardown

After telemetry is archived: `ct scaffold environment omes teardown --cell-id "$CELL" --namespace "$CELL-marathon"`. On abort, cancel only workflows with this run's `OmesExecutionID`.

## Phase 6 — Attribute server resource use to operations

### 6.1 [L] Telemetry and bucket definitions

**Reads:** the deployed server's metric names (verify against the build, for example in `/Users/timli/code/saas-temporal`), [Temporal Server metrics reference](https://docs.temporal.io/references/service-metrics).
**Writes:** `scripts/traffic_model/buckets.json`, the "Instrumentation" section of `docs/namespace-traffic-simulation.md`.

Define the PromQL queries per resource (Frontend, History and Matching CPU; persistence requests and latency by `operation`, for example `sum by (service_name, operation) (increase(persistence_requests[10m]))`; History task processing counts; bytes where available) and the stack-frame patterns that assign a CPU sample to one bucket (timer queue processing, workflow-task completion and history update, matching dispatch, serialization, GC, other). Specify a quiet interval with the same topology and pollers, CPU profiles at several evenly spaced points per window, and running one namespace at a time when counters lack namespace labels. **Done when** the queries return data against a test cell running helloworld (from 0.1).

### 6.2 [S] Cost functions with tests

**Create exactly:** `scripts/traffic_model/server_cost.py` and `scripts/traffic_model/test_server_cost.py`. Pure functions only; reading telemetry files is step 6.3. Python standard library only.

1. Write these functions in `server_cost.py`:

```python
def counter_delta(values):
    """Increase of a monotonic counter sampled in order. For each consecutive pair (a, b):
    add b - a if b >= a, otherwise the counter was reset, so add b. Return the sum (0 for fewer than 2 values)."""

def bucket_cpu(loaded_cpu_s, loaded_samples, quiet_cpu_per_s, quiet_samples, window_s):
    """loaded_samples and quiet_samples map bucket name -> number of CPU profile samples.
    For every bucket in loaded_samples:
      gross = loaded_cpu_s * loaded_samples[b] / sum(loaded_samples.values())
      background = quiet_cpu_per_s * window_s * quiet_samples.get(b, 0) / sum(quiet_samples.values())
                   (background = 0 when quiet_cpu_per_s == 0)
      net = gross - background
    Raise ValueError if quiet_cpu_per_s > 0 and quiet_samples is empty.
    Return {bucket: {"gross": gross, "background": background, "net": net}}."""

def cost_table(units, counts, window_s):
    """units maps bucket -> resource units used in the window (for example net CPU-seconds).
    counts maps bucket -> number of operations, or None when unknown.
    For each bucket return {"bucket", "per_hour": units * 3600 / window_s,
    "share": units / sum(units.values()), "per_op": units / count, or None when count is None or 0}.
    Raise ValueError if sum(units.values()) <= 0. Sort by per_hour, largest first."""

def to_markdown(rows, unit):
    """Return a Markdown table:
    | Operation | <unit>/h | Share | <unit>/op |
    |---|---:|---:|---:|
    one line per row: bucket, per_hour with 1 decimal, share as a percent with 1 decimal and "%",
    per_op formatted with f"{v:.6g}" or "n/a" when None. Lines joined with "\\n", no trailing newline."""
```

2. In `test_server_cost.py`, assert exactly these cases. Compare floats with `assertAlmostEqual`.

| Call | Expected |
|---|---|
| `counter_delta([10, 15, 3, 8])` | `13` (5, then a reset adds 3, then 5) |
| `counter_delta([5])` | `0` |
| `bucket_cpu(600, {"timer": 120, "other": 80}, 0, {}, 600)` | timer: gross 360, background 0, net 360; other: gross 240, background 0, net 240 |
| `bucket_cpu(600, {"timer": 120, "other": 80}, 0.1, {"timer": 50, "other": 50}, 600)` | timer: background 30, net 330; other: background 30, net 210 |
| `bucket_cpu(600, {"timer": 1}, 0.1, {}, 600)` | raises `ValueError` |
| `cost_table({"timer": 360, "other": 240}, {"timer": 40000, "other": None}, 600)` | first row: bucket "timer", per_hour 2160, share 0.6, per_op 0.009; second row: "other", 1440, 0.4, None |
| `cost_table({"cheap": 100, "rare": 10}, {"cheap": 1000000, "rare": 10}, 3600)` | rows in order cheap, rare; cheap per_op 0.0001; rare per_op 1.0 (cheap ranks first though each op is cheaper) |
| `cost_table({"shared:timer+task": 50}, {"shared:timer+task": None}, 600)[0]["bucket"]` | `"shared:timer+task"` (shared buckets are never split) |
| `cost_table({"a": 0}, {"a": 1}, 600)` | raises `ValueError` |
| `to_markdown(cost_table({"timer": 360, "other": 240}, {"timer": 40000, "other": None}, 600), "CPU-s")` | `"| Operation | CPU-s/h | Share | CPU-s/op |\n|---|---:|---:|---:|\n| timer | 2160.0 | 60.0% | 0.009 |\n| other | 1440.0 | 40.0% | n/a |"` |

3. Run `python3 -m unittest discover -s scripts/traffic_model -v`. All tests must pass.

### 6.3 [M] Read telemetry and generate the per-namespace reports

**Writes:** `server_cost.py` (a `main` that reads one archived window folder in the layout 6.1 defines and calls the 6.2 functions), `test_server_cost.py`, the reports.

A report starts with achieved vs target load, `time_scale` and its D3 caveats, the step-5.2 result, timer fidelity (fire lag p50/p95/p99), steady-window bounds and cluster configuration. Then, per operation: service, count/s, CPU-s/h and share, CPU-ms/op, DB reads and writes per hour, bytes per hour, and the unattributed share. Storage is reported separately with observation time and scaled by 1 / `time_scale` as an estimate. Exclusive bucket CPU plus unattributed CPU must sum to each service total; DB counters are reconciled separately. **Done when** both reports exist and the sums reconcile.

### 6.4 [L] Findings

For each namespace and resource, name the dominant operation and the types that drive it, and say whether volume, per-operation cost or both explain it. Start with Flora VM timer wakeups vs activity completion and history persistence, and with Automations Processor, Paid and Dreamer (86.6% of scoped Actions). Give the query or profile stack, the range over repeated windows, and whether the order changes near saturation. When types cannot be separated in a mixed run, compare isolated runs of each type at the same per-type rate and report the mixed-load residual. Report ties and unresolved attribution as such.

## Phase 7

### 7.1 [S] Documentation

**Edit only:** `docs/namespace-traffic-simulation.md`.

1. Keep the existing "Cell setup" and "Instrumentation" sections unchanged.
2. Add these sections in this order, each filled only with commands and facts copied from the plan steps and reports named: `## Offline model` (commands from 1.2–1.4), `## Local smoke` (commands from 4.1 and 4.2, and the 4.1 expected table), `## Measured runs` (commands from 5.3 and the D3 time-compression caveats), `## Reports` (a link to each report from 6.3 and to its archived window folder).
3. Run every command in "Offline model" and "Local smoke" once. If any fails, stop and report it; do not change the command.

## Completion criteria

The simulator contains exactly the six Automations and four Flora workflows. Smoke histories match the step-4.1 table. Each namespace report names the highest measured resource consumers with supporting telemetry, scale, `time_scale`, uncertainty and unattributed share. The primary deliverable is the ranking at 1% with its observed steady-state rates; operations without enough samples to rank are marked as such.
