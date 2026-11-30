# Standalone activity load

The `standalone_activity` scenario starts one standalone `payload` activity directly from the driver
per iteration and waits for its result. It creates no workflows and runs no operator-command tests.
It uses the existing kitchen-sink workers, so the worker does not need standalone-activity client
support. The target namespace must report standalone activity support (`activity.enableStandalone`).

## Run the load

```sh
go run ./cmd/omes run-scenario-with-worker \
  --scenario standalone_activity --language go \
  --run-id saa-benchmark --server-address <address> --namespace <namespace> \
  --duration 10m --max-iterations-per-second 1000 --max-concurrent 2000 \
  --option input-payload-bytes=1024 \
  --option output-payload-bytes=4096 \
  --option activity-timeout=30s
```

For separately deployed workers, use `run-worker` and `run-scenario` with the same `--run-id` and
connection settings, as described in [Running omes](./running.md).

The standard run flags control the offered load:

- `--max-iterations-per-second` caps activity starts per second (0 means unlimited).
- `--max-concurrent` limits in-flight activities, including time spent waiting in the task queue.
- `--duration` controls how long to start activities; outstanding activities drain afterward.
  Alternatively, use `--iterations` for a fixed number of activities.
- `--timeout` stops the driver waiting for outstanding work. Started activities may still execute
  until their activity timeout expires.

The start rate is a cap, not a guarantee. Too few concurrency slots, insufficient workers, namespace
limits, or cell saturation can reduce the achieved rate. Size concurrency to cover the target rate
multiplied by expected end-to-end activity latency, with headroom.

## Payloads and failures

| Scenario option | Default | Meaning |
| --- | --- | --- |
| `input-payload-bytes` | `256` | Input byte-array length; may be zero. |
| `output-payload-bytes` | `256` | Result byte-array length; may be zero. |
| `activity-timeout` | `30s` | Schedule-to-close and start-to-close timeouts. Must be positive. |

Sizes describe application byte arrays. Serialization metadata and the additional output-size
argument contribute overhead to the wire and persisted payload sizes. Namespace/server payload limits
still apply. The driver reuses incompressible input bytes; the worker generates the output bytes.

Activities have one attempt, so activity failures surface instead of generating retry traffic.
Scenario iterations also default to one attempt. With `--max-iteration-attempts` greater than one,
retries reuse the iteration's activity ID and attach to its execution while it is still running.
Once that execution closes, a retry may start a new execution with the same ID, even if the previous
execution succeeded but its result was not received. Iteration retries can therefore add executions
to the measured load. Errors include the activity ID and, for result failures, its execution Run ID.
The schedule-to-close timeout bounds execution including task-queue wait.

The completion summary reports successful activities per second over the full execution interval,
including drain time. Standard iteration counters, `omes_execute_histogram` latency metrics, and
`--export-result-file` results correspond to activities in this scenario.

## Deploying the load

Use the same driver and kitchen-sink worker deployment as other OMES scenarios. Select
`standalone_activity` for the driver and pass its payload options, rate, concurrency, and duration.
Use an image built from a commit that contains this scenario. The driver and workers must connect
to the same namespace and use the same `--run-id`, which determines their task queue.

When starting multiple driver processes, divide the desired total rate and concurrency across them;
each process applies its own limits. Supply only this scenario's declared options rather than options
specific to another scenario.
