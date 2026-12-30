# Omes - a load generator for Temporal

This project is for testing load generation scenarios against Temporal. This is primarily used by the Temporal team to
benchmark features and situations. Backwards compatibility may not be maintained.

## Documentation

- **[Running & configuring omes](./docs/running.md)** — run commands, load configuration, worker
  profiles, [running an independent load](./docs/running.md#running-an-independent-load), and running against
  a specific SDK version.
- **[Authoring scenarios](./docs/authoring-scenarios.md)** — writing a new scenario, choosing an
  executor, exposing options, and authoring conventions.
- **[Standalone activity load](./docs/standalone-activity.md)** — activity-only load with
  independent input/output payload sizes.
- **[The throughput_stress scenario](./docs/throughput-stress.md)** — sleep activities, Nexus,
  standalone activities, and standalone Nexus operations.

## Why the weird name?

Omes (pronounced oh-mess) is the Hebrew word for "load" (עומס).

## Prerequisites

- [mise](https://mise.jdx.dev/), which installs the pinned development tools from `mise.toml`
- A bootstrap Go installation to run `go run ./cmd/dev` before mise is activated

Run `mise install` to install every pinned development tool. SDK and Temporal server references are also in `mise.toml`.

The upstream Temporal API protos are a git submodule at `workers/proto/api_upstream`. Kitchen-sink code generation
imports them, so clone with `--recursive`, or check the submodule out after the fact:

```sh
git submodule update --init --recursive
```

## Architecture

This (simplified) diagram shows the main components of Omes:

```mermaid
flowchart TD
    subgraph "CLI"
        RunWorker["run-worker"]
        RunScenario["run-scenario"]
        RunScenarioWithWorker["run-scenario-with-worker"]
    end

    Workers["Worker(s)"]
    WorkflowsAndActivities["Workflows and Activities"]
    
    RunScenarioWithWorker --> RunWorker
    RunScenarioWithWorker --> RunScenario
    RunWorker --> |"start"| Workers
    RunScenario --> |"start"| Scenario
    Scenario --> |"start"| Executor
    Workers --> |"consume"| WorkflowsAndActivities
    Executor --> |"produce"| WorkflowsAndActivities
```

* **Scenario**: starts an Executor to run a particular load configuration
* **Executor**: produces concurrent executions of workflows and activities requested by the Scenario
* **Workers**: consumes the workflows and activities started by the Executor

### Process Metrics Sidecar

Omes includes a process metrics sidecar - a Go-based HTTP server that monitors CPU and memory usage of the worker process. The sidecar is started by `run-worker` (or `run-scenario-with-worker`) after spawning the worker subprocess.

**Endpoints:**
- `/metrics` - Prometheus-format metrics (`process_cpu_percent`, `process_resident_memory_bytes`)
- `/info` - JSON metadata (`sdk_version`, `build_id`, `language`)

**Configuration flags:**
- `--worker-process-metrics-address` - Address for the sidecar HTTP server (required to enable)
- `--worker-metrics-version-tag` - SDK version to report in `/info` (defaults to `--version`)

**Example:**
```sh
go run ./cmd/omes run-worker --language python --run-id my-run \
    --worker-process-metrics-address :9091 \
    --worker-metrics-version-tag v1.24.0
```

**Metrics export:**

When using the Prometheus instance (`--prom-instance-addr`), sidecar metrics can be exported to parquet files on shutdown. The export includes SDK version, build ID, and language from the `/info` endpoint.

- `--prom-export-worker-metrics` - Path to export metrics parquet file
- `--prom-export-process-job` - Prometheus job name for process metrics (default: `omes-worker-process`)
- `--prom-export-worker-info-address` - Address to fetch `/info` from during export (e.g., `localhost:9091`)

## Usage

### Define a scenario

Scenarios are plain Go files in the [scenarios](./scenarios/) folder that register themselves from
`init()`. The file name becomes the scenario name, and most scenarios use the `KitchenSinkExecutor`, which
runs the Kitchen Sink workflow — implemented in every worker language — from a declarative action tree.

See **[docs/authoring-scenarios.md](./docs/authoring-scenarios.md)** for writing one: registration and the
filename rule, choosing between `KitchenSinkExecutor` and a custom `Executor`, exposing `--option`
values, and the authoring conventions.

### Running and configuring omes

See **[docs/running.md](./docs/running.md)** for how to run omes (`run-scenario-with-worker`,
`run-worker`, `run-scenario`, `cleanup-scenario`), configure the offered load, select a worker profile,
and run against a specific SDK version.

### Building and publishing docker images

For example, to build a go worker image using v1.24.0 of the Temporal Go SDK:

```sh
go run ./cmd/dev build-worker-image --language go --version v1.24.0
```

This will produce an image tagged like `<current git commit hash>-go-v1.24.0`.
If version is not specified, the SDK version specified in `mise.toml` will be used.

Publishing images is done via CI, using the `build-push-worker-image` command.
See the GHA workflows for more information.

## Specific Scenarios

### Project

The `project` scenario is different from the built-in kitchen-sink style scenarios. It is intended
to be a more ergnomomic way of writing load tests, akin to writing a Temporal sample.

Instead of driving workflows and activities that Omes owns (through a client that Omes owns), the 
`project` scenario enables you to write a project where you configure the worker(s), client, and load 
(workflows, activites, Nexus operations, etc.), and pass them as entrypoints to a harness. Omes calls into
this harness repeatedly (i.e. for 'x' `--iterations` or 'y' `--duration`) through a gRPC interface to 
generate load.

As such, it's a **good fit** if you:
- need to write a load test
- are more familiar with Temporal-native code than Omes's framework

and are not restricted by the **current limitations**:
- the load pattern is limited to a steady-rate executor (i.e. "run 'x' times or run for 'y' duration),
  more nuanced load patterns will need to create their own scenario + executor (the existing method)

#### Writing your first project

Writing a project should be fairly similar to writing a Temporal sample, and requires only a little
familiarity with the project harness interface.

To get started:
- projects should be written as apps under `workers/<lang>/apps/<name>`
- register the app in `workers/<lang>/apps/registry.*`
- use the `helloworld` app in each worker language as a reference to get started
- take a look at the language harness entrypoint (for example
  `workers/python/harness/src/harness/__init__.py`) to see how worker and project-server modes dispatch

#### How projects run (optional)

On the worker-side, it's fairly similar to how Omes starts and runs workers already:
  - Omes builds a program that can start a worker via a command
  - Omes executes the command that starts the worker process against the built program
The only difference is that the program is now your project + harness.

On the runner-side, it's a bit different than typical Omes scenarios because the runner needs to call into
the harness to drive load. Consequently, it too needs to build your project + harness to run. So the flow looks like:
  - Omes runner builds a program that can start a gRPC server (`project-server`) via a command
    - `project-server` is language-agnostic interface for runner to tell your project to create load
  - Omes runner executes the command that starts the `project-server` in another process
  - Omes runner calls into gRPC server repeatedly over the course of the load test to spawn load
  - Omes runner shuts down `project-server` on conclusion of load test

#### Running a Project

To run a project:
1) Run your project worker:
```sh
go run ./cmd/omes run-worker \
  --language <lang> \
  --app helloworld \
  --run-id local-project-test \
  --server-address <your server address>
```
Make sure to point your `server-address` to a running Temporal server. Alternatively, use the
`--embedded-server` to spin one up for you.

2) Run the project scenario
```sh
go run ./cmd/omes run-scenario \
  --scenario project \
  --iterations 1 \
  --server-address <your server address> \
  --run-id local-project-test \
  --option language=<lang> \
  --option project-name=helloworld \
  --option project-server-ready-timeout=15s
```

For local all-in-one development, run the worker and scenario together:

```sh
go run ./cmd/omes run-scenario-with-worker \
  --scenario project \
  --iterations 1 \
  --language <lang> \
  --app helloworld \
  --run-id local-project-test \
  --embedded-server \
  --option language=<lang> \
  --option project-name=helloworld
```

To run a project via Docker:

```sh
docker build \
  -f dockerfiles/<lang>.Dockerfile \
  --build-arg SDK_VERSION=<sdk-version> \
  -t omes-<lang> .

# For TypeScript images, also add:
# --build-arg PNPM_VERSION="$(mise config get tools.pnpm)"

docker network create omes-project-net

docker run -d --rm \
  --name omes-<lang>-project-worker \
  --network omes-project-net \
  omes-<lang> \
  --app helloworld \
  --run-id local-project-test \
  --embedded-server-address 0.0.0.0:7233

docker run --rm \
  --network omes-project-net \
  --entrypoint /app/temporal-omes \
  omes-<lang> \
  run-scenario \
  --scenario project \
  --run-id local-project-test \
  --server-address omes-<lang>-project-worker:7233 \
  --iterations 1 \
  --connect-timeout 30s \
  --option language=<lang> \
  --option project-name=helloworld \
  --option prebuilt-project-dir=/app/workers/<lang>/prepared

docker stop omes-<lang>-project-worker
docker network rm omes-project-net
```

Worker images contain a single prepared worker package for their language. Select the app at runtime
with `--app` for workers and `--option project-name=...` for project scenarios.

### ThroughputStress

The general-purpose load scenario, used for release validation and standing load. It drives
workflows with child workflows, activities, signals, queries, updates, continue-as-new, and
optionally Nexus operations.

Its options — sleep activities, Nexus, standalone activities and standalone Nexus operations — are
documented in **[The throughput_stress scenario](./docs/throughput-stress.md)**.

### Standalone activity

The `standalone_activity` scenario drives standalone payload activities without workflows, with a
configurable start rate and separate input and output byte sizes. See
[Standalone activity load](./docs/standalone-activity.md) for options and examples.

### Fuzzer

The fuzzer scenario makes use of the kitchen sink workflow (see below) to exercise a wide
range of possible actions. Actions are pre-generated by the `kitchen-sink-gen` tool, written in
Rust, and are some combination of actions provided to the workflow as input, and actions to be
run by a client inside the scenario executor.

You can run the fuzzer with new random actions like so:

```sh
go run ./cmd/omes run-scenario-with-worker --scenario fuzzer --iterations 1 --language cs
```

The fuzzer automatically creates a Nexus endpoint and generates Nexus operations. To use an existing endpoint instead:

```sh
go run ./cmd/omes run-scenario-with-worker --scenario fuzzer --iterations 1 --language go --option nexus-endpoint=my-endpoint
```

The generated Python cases include Nexus workflow update callbacks. For the fuzzer scenario,
the embedded dev server enables the required callback and standalone activity flags. When using an external server,
enable `history.enableUpdateCallbacks`, `history.enableCHASMCallbacks`, and
`history.enableCHASMSignalBacklinks` before running these cases. Generator configuration can
opt into `enable_standalone_commands` (standalone Nexus and activity commands) and
`enable_external_workflow_commands` (Python, Go, and TypeScript workflow signal and cancel commands). These
features require the corresponding server flags.

For a short TypeScript run exercising external workflow and standalone Nexus commands, use
[`typescript-small-nexus.json`](./scenarios/fuzz_configs/typescript-small-nexus.json):

```sh
go run ./cmd/omes run-scenario-with-worker --scenario fuzzer --iterations 1 \
  --language typescript --embedded-server --worker-err-on-unimplemented \
  --option config=scenarios/fuzz_configs/typescript-small-nexus.json --option seed=1
```

The dotnet worker serves Kitchen Sink Nexus operations called from workflows. Use the checked-in
[`dotnet_supported.json`](./scenarios/fuzz_configs/dotnet_supported.json) generator config to
exercise the supported actions, including Nexus calls. Enable strict worker handling so
unsupported client actions fail instead of being skipped:

```sh
go run ./cmd/omes run-scenario-with-worker --scenario fuzzer --iterations 1 \
  --language cs --worker-err-on-unimplemented \
  --option config=scenarios/fuzz_configs/dotnet_supported.json --option seed=1 \
  --option output-file=last_fuzz_run.proto
```

Replay the saved input with `--option input-file=last_fuzz_run.proto` in place of the config and
seed options.

By default, the scenario will spit out a `last_fuzz_run.proto` binary file containing the generated
actions. To re-run the same set of actions, you can pass in such a file like so:

```sh
go run ./cmd/omes run-scenario-with-worker --scenario fuzzer --iterations 1 --language cs --option input-file=last_fuzz_run.proto
```

Or you can run with a specific seed (seeds are printed at the start of the scenario):

```sh
go run ./cmd/omes run-scenario-with-worker --scenario fuzzer --iterations 1 --language cs --option seed=131962944538087455
```

However, the fuzzer is also sensitive to its configuration, and thus the seed will only produce
the exact same set of actions if the config has also not changed. Thus you should prefer to save
binary files rather than seeds.

Please do collect interesting fuzz cases in the `scenarios/fuzz_cases.yaml` file. This file
currently has seeds, but could also easily reference stored binary files instead.

## Design decisions

### Kitchen Sink Workflow

The Kitchen Sink workflows accepts a DSL generated by the `kitchen-sink-gen` Rust tool, allowing us
to test a wide variety of scenarios without having to imagine all possible edge cases that could
come up in workflows. Input may be saved for regression testing, or hand written for specific cases.

Build by running `go run ./cmd/dev build-proto`.
Test by running `go test -v ./loadgen -run TestKitchenSink`.
Prefix with env variable `SDK=<sdk>` to test a specific SDK only.

### Scenario Failure

A scenario can only fail if an `Execute` method returns an error, that means the control is fully in the scenario
authors's hands. For enforcing a timeout for a scenario, use options like workflow execution timeouts or write a
workflow that waits for a signal for a configurable amount of time.

## TODO

- Nicer output that includes resource utilization for the worker (when running all-in-one)
- Ruby worker

## Development

Use the dev command for development tasks:

```sh
mise install                       # Install all configured tools
go run ./cmd/dev install python    # Install selected tools and Python dependencies
go run ./cmd/dev lint-and-format  # Lint and format workers (default: all)
go run ./cmd/dev test             # Test workers (default: all)
go run ./cmd/dev build-worker-image --language go # Build a worker image locally
go run ./cmd/dev clean            # Clean worker artifacts (default: all)
go run ./cmd/dev build-proto      # Build kitchen-sink proto
```

Or target specific languages: `go run ./cmd/dev lint-and-format go java python`

All development tool, SDK, and server versions are defined in `mise.toml`.

After changing an SDK version in `[_.sdk]`, synchronize the corresponding worker dependency files:

```sh
mise run sync-sdk:typescript # Sync one SDK
mise run sync-sdk            # Sync every SDK
```

The sync tasks use each ecosystem's package manager to update declared SDK requirements and lockfiles to
the versions in `mise.toml`. Review and commit the generated changes; CI reruns the aggregate task and
fails if the committed dependency files have drifted.

## Fuzzer trophy case

* Python upsert SA with no initial attributes: [PR](https://github.com/temporalio/sdk-python/pull/440)
* Core cancel-before-start on abandon activities: [PR](https://github.com/temporalio/sdk-core/pull/652)
* Core panic on evicting run with buffered tasks: [PR](https://github.com/temporalio/sdk-core/pull/660)
* Out of order replay for local activity + cancel: [PR](https://github.com/temporalio/sdk-core/issues/803)
