# Running omes

How to run omes and configure the load it generates. This is the reference for local runs (laptop or a
dev server) and applies equally whether you're self-hosting Temporal or running against a Temporal Cloud
namespace.

For authoring new scenarios, see the [README](../README.md#usage). For running against Temporal Cloud
cells inside Temporal's own infra (scaffold / VCR), see the internal runbooks.

## The commands

omes has three ways to run, plus cleanup. Each takes a **scenario** and a **run-id**.

> **`--run-id` is not a Temporal workflow Run ID.** A Temporal Run ID identifies a single workflow
> execution; omes's run-id is a label for the entire load run. omes uses it to name the task queue
> (`omes-<run-id>`) and to prefix the workflow IDs it starts
> (`w-<run-id>-<execution-id>-<iteration>`). Because the task queue is derived from it, a worker and the
> scenario driving it **must be given the same run-id**.

### Run a scenario with a worker (local all-in-one)

Easiest during development — starts the worker and the scenario together. Add `--embedded-server` to
also start an embedded Temporal server instead of connecting to one you're already running.

```sh
go run ./cmd/omes run-scenario-with-worker --scenario workflow_with_single_noop_activity --language go
```

### Run a worker on its own

```sh
go run ./cmd/omes run-worker --run-id local-test-run --language go
```

### Run a scenario against an already-running worker

```sh
go run ./cmd/omes run-scenario --scenario workflow_with_single_noop_activity --run-id local-test-run
```

### Clean up after a run

```sh
go run ./cmd/omes cleanup-scenario --scenario workflow_with_single_noop_activity --run-id local-test-run
```

Run any command with `--help` for the full, authoritative flag list.

## Configuring the load

Run configuration comes in **two separate channels**, split along one line:

> **Run flags shape the load. Scenario options decide what the load does.**
>
> How many iterations, how fast, how long, how many at once — that is the same question for every
> scenario, so it is a built-in flag. What each iteration actually executes is particular to one
> scenario, so it is an `--option`.

`list-scenarios` shows both for a given scenario: the run configuration it will use, with the flag that
overrides each value, and the options it accepts.

### 1. Built-in run flags (typed)

These flags configure the scenario run:

| Flag | Meaning |
| --- | --- |
| `--iterations` | Total iterations to run (mutually exclusive with `--duration`). |
| `--duration` | How long to keep starting new iterations (mutually exclusive with `--iterations`). |
| `--max-concurrent` | Max iterations running at once. |
| `--max-iterations-per-second` | Rate limit on starting iterations (0 = unlimited). |
| `--max-iteration-attempts` | Attempts per iteration (default 1). |
| `--namespace-not-active-retry-window` | Per-iteration retry window for `NamespaceNotActive` in the generic executor. The default is `0` (disabled). |
| `--timeout` | Hard stop; cancels in-flight iterations and exits non-zero. |

A positive `--namespace-not-active-retry-window` starts a separate retry budget at the first failure
whose causes are all `NamespaceNotActive`. Each retry replays the iteration from its start, and starts
a new workflow with a new default ID where the scenario starts one, unless `--ignore-already-started` is set.
`--max-iteration-attempts` governs only the ordinary attempts. Enable it only for
scenarios whose iterations are safe to repeat. A retry is made only if its short backoff fits in the
window, so an iteration whose window has run out fails even when ordinary attempts remain.

The retry applies to scenarios that run on the generic executor. `ebb_and_flow` and
`state_transitions_steady` use their own loops. Scenarios that run through the project harness cannot
use it: the harness reports handler errors to the executor as gRPC statuses, so the typed
`NamespaceNotActive` error never reaches the retry.

If you set neither `--iterations` nor `--duration`, the scenario's own default applies — and most
scenarios declare none, in which case omes's default does. `list-scenarios` states which is the case for
each scenario.

### 2. Per-scenario options (`--option key=value`)

Scenario-specific knobs are passed as repeated `--option key=value` pairs. Each scenario declares the
options it accepts; `list-scenarios` prints them with their types and defaults. A value may be loaded
from a file with `@`: `--option sleep-activity-json=@sleep.json`.

Some options are feature options: they turn on by default when the server reports support for the
underlying capability — some capabilities are reported per namespace, others by the server as a whole
— and off when it does not. Pass `=false` to force one off regardless; explicitly passing `=true`
where support is not reported fails the run. `list-scenarios` marks these with a dynamic default
instead of a fixed one.

```sh
go run ./cmd/omes run-scenario-with-worker --scenario throughput_stress --language go \
  --option nexus-endpoint=my-endpoint --run-id my-run
```

### One scenario per run

A single omes run executes exactly **one** scenario, which can compose multiple load shapes.
To run different scenarios at the same time, start separate runs, each with its own `--run-id`
(hence its own task queue).

### Running an independent load

A separate scheduler gives additional load its own rate and concurrency limits, so slow tests do not
occupy the main load's scheduling slots. The loads still share server and machine resources.
A scenario can implement this using separate `GenericExecutor` instances for the main and additional
loads. See [client-side load without a workflow](./authoring-scenarios.md#client-side-load-without-a-workflow).

#### Example: operator commands in throughput_stress

`throughput_stress` runs standalone-activity operator checks in a separate driver loop when the
namespace reports support. The existing `include-standalone-activity-operator-commands` option controls
this load. No additional CLI invocation is needed, and baseline workflow iterations do not wait for
operator tests. Both loops use the same client, worker, and task queue.

For example:

```sh
go run ./cmd/omes run-scenario-with-worker \
  --scenario throughput_stress --language go \
  --run-id mixed-load --server-address 127.0.0.1:17233 \
  --duration 30s --max-concurrent 2 --max-iterations-per-second 2 --timeout 2m \
  --option standalone-activity-operator-max-concurrent=3 \
  --option standalone-activity-operator-max-iterations-per-second=1
```

The standard flags control the main load. The `throughput_stress`-specific operator options control
operator tests, defaulting to concurrency 3 with no rate cap.

When baseline completes, the operator loop stops starting new tests and waits up to
`standalone-activity-operator-drain-timeout` (default 30s) for ongoing work. Failure, timeout, or
cancellation stops both loops. Operator work and final drain time are excluded from baseline
completion counts and throughput.

To run operator load on its own, use the standard rate and concurrency flags:

```sh
go run ./cmd/omes run-scenario-with-worker \
  --scenario standalone_activity_operator_commands --language go \
  --run-id operator-only --server-address 127.0.0.1:17233 \
  --duration 30s --max-concurrent 3 --max-iterations-per-second 1 --timeout 1m
```

## Worker configuration

`run-worker` (and `run-scenario-with-worker`) accept worker-tuning options:

- `--worker-profile <name>` selects a code-defined worker configuration profile in the language harness.
  It is forwarded to the worker via the `OMES_WORKER_PROFILE` env var (it is not a worker CLI flag), and
  when set it **takes precedence over** the individual tuning flags (poller counts, autoscale, slot
  counts, activity rate limits, versioning). Non-tuning flags (task queue, client connection, logging,
  metrics, `--worker-err-on-unimplemented`) still apply. Built-in profiles:
  - `resource-based-default` — the SDK resource-based worker tuner.
  - `throughput-stress-baseline` — a fixed config for `throughput_stress` runs (workflow cache 50, 8
    workflow-task slots, 32 activity/local-activity slots, 2 workflow-task pollers, 4 activity pollers).
  - `throughput-stress-baseline-x2`, `-x4`, `-x8`, `-x16`, `-x32`, `-x64` — `throughput-stress-baseline` with every
    limit multiplied by 2, 4, 8, 16, 32, or 64.
- `--task-queue-suffix-index-start` / `--task-queue-suffix-index-end` run the worker across an inclusive
  range of task queues (`<task-queue>-<start>` … `<task-queue>-<end>`), for multi-task-queue scenarios.
- `--worker-max-heartbeat-throttle-interval` caps heartbeat RPC batching for Go
  workers. Zero keeps the SDK default; a worker profile takes precedence.
- `--embedded-server` starts an embedded localhost server (cannot be combined with TLS or a non-default
  `--server-address`).

```sh
go run ./cmd/omes run-scenario-with-worker --scenario throughput_stress --language go \
    --run-id local-profile-test --worker-profile resource-based-default
```

## Running a specific SDK version

`--version` accepts a released version (`v1.24.0`) or a local path to an SDK checkout — useful for
testing unreleased SDKs:

```sh
go run ./cmd/omes run-scenario-with-worker \
  --scenario workflow_with_single_noop_activity --language go --version /path/to/go-sdk
```

## Gotchas

- **A default run is quiet.** Per-iteration progress logs at debug level, so at the default `info` level
  you'll see a connect line, a long silence, then a completion line. Pass `--log-level debug` to watch
  iterations, and always sanity-check that work actually ran rather than trusting the absence of errors.
- **Not every worker can serve Nexus operations.** Scenarios with Nexus load (e.g. `throughput_stress`)
  enable it when the server supports Nexus, and route operations to the worker under test. The Rust
  worker can't handle them, so `run-scenario-with-worker --language rust` defaults
  `--option nexus-enabled=false`; with plain `run-scenario`, pass it yourself or point
  `--option nexus-endpoint` at an endpoint served by another worker.
- **Language names and aliases.** `--language` accepts `go`, `python` (`py`), `java`, `typescript`
  (`ts`), `dotnet` (`cs`), `ruby` (`rb`), `rust` (`rs`). If you pass an unknown value the error message lists the
  accepted set.
- **A scenario accepts exactly the options it declares.** An unknown name or a value of the wrong type
  is rejected before the run starts — before omes even connects, and before
  `run-scenario-with-worker` builds a worker — and every problem is reported at once.
  `list-scenarios` shows what each scenario accepts, including defaults. A scenario that declares no
  options accepts none.
- **Feature options are on by default against a capable namespace.** They resolve after omes connects,
  by probing the namespace's reported capabilities, so pass `=false` explicitly to force one off.
  Explicitly passing `=true` against a namespace that doesn't report the capability fails the run.
- **`--iterations` and `--duration` are mutually exclusive.** Setting both is rejected before the run
  starts.
- **Bad input prints as a message, not a stack trace.** An unknown scenario or option, a malformed
  `--option`, a feature the namespace doesn't support, or conflicting run flags print one line and exit
  non-zero. A stack trace means something failed *during* the run — so if you see one, read it as a real
  failure rather than a typo.
- **Some option names read like run flags but are not.** `throughput_stress` accepts
  `--option internal-iterations`, which sets how much work happens *inside* one iteration; `--iterations`
  sets how many iterations run. Setting the wrong one produces a valid run at the wrong load rather than
  an error, so check `list-scenarios` when a name looks familiar.

## Machine-readable run results

Use `--export-result-file <path>` with `run-scenario` or `run-scenario-with-worker`:

```json
{
  "outcome": "failed",
  "error": "iteration 2 failed: workflow failed",
  "iterations": {"started": 2, "succeeded": 1, "failed": 1},
  "failures": [{"iteration": 2, "attempt": 1, "error": "workflow failed"}],
  "scenarioState": {"completed": 1}
}
```

- Written on exit, including validation, connection, and worker-startup failures.
- `--export-result-interval <duration>` also rewrites the file with `outcome: "running"` while the
  scenario executes; it requires `--export-result-file`, and the final result replaces the last snapshot.
- Outcomes: `passed` succeeded; `failed` has run/iteration errors; `timedOut` exceeded the run timeout;
  `interrupted` was cancelled; `running` is a snapshot taken while the scenario executes.
- `iterations` matches run logs and counts each scenario iteration once, however many attempts it took.
  `iterations.namespaceNotActiveRetries` counts the retries scheduled during a handover, including one abandoned while it waited, and is omitted when zero.
- `failures` retains up to 100 terminal failures after retries; messages keep at most 1 KiB plus a
  truncation marker.
- `scenarioState` contains the scenario's own state, or null if unsupported.
