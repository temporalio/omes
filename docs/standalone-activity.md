# Standalone activity load

`standalone_activity` starts one `payload` activity directly from the driver per iteration and waits
for its result. It uses existing kitchen-sink workers and creates no workflows. The target namespace
must report standalone activity support (`activity.enableStandalone`).

```sh
go run ./cmd/omes run-scenario-with-worker \
  --scenario standalone_activity --language go \
  --run-id saa-benchmark --server-address <address> --namespace <namespace> \
  --duration 10m --max-iterations-per-second 1000 --max-concurrent 2000 \
  --option input-payload-bytes=1024 \
  --option output-payload-bytes=4096 \
  --option activity-timeout=30s
```

`--max-iterations-per-second` caps activity starts per second; concurrency, workers, and server limits
can reduce the achieved rate. `--max-concurrent` limits in-flight iterations, including queue wait.
For separate driver and worker deployments, use the same namespace and `--run-id`, and an image
containing this scenario. Each driver applies its own rate and concurrency limits; divide the totals
across processes. See [Running omes](./running.md) for the standard run and connection flags.

| Scenario option | Default | Meaning |
| --- | --- | --- |
| `input-payload-bytes` | `256` | Input byte-array length; may be zero. |
| `output-payload-bytes` | `256` | Result byte-array length; may be zero. |
| `activity-timeout` | `30s` | Schedule-to-close and start-to-close timeouts. Must be positive. |

Payload sizes exclude serialization metadata and the output-size argument. Server payload limits
still apply. The driver reuses incompressible input bytes; the worker generates the output bytes.

Activities and scenario iterations default to one attempt. With `--max-iteration-attempts` greater
than one, retries reuse the iteration's activity ID and attach to a running execution. After closure,
a retry may start another execution, including after success if its result was not received, so
iteration retries can add load. Errors include the activity ID and, for result failures, the Run ID.
A hard driver timeout stops waiting; started activities may continue until their activity timeout.

The completion summary reports successful activities/sec including drain time. Standard iteration
counters, `omes_execute_histogram` latency metrics, and `--export-result-file` results correspond to
activities in this scenario.

## Experimental server-side fan-out

Use a test cell with `activity.enableCollectionFanout` enabled. The workload uses the same
`payload` Activity and worker in both modes. Keep `--option eager-start=false` for this comparison.

| `--option fanout-batch-size` | `--max-iterations-per-second` | Offered items/sec |
| --- | ---: | ---: |
| Unset | 100 | 100 |
| `100` | 1 | 100 |
| `10` | 10 | 100 |

In fan-out mode each iteration submits one collection and waits for its per-item outcomes. Match
the input and output sizes, timeouts, and worker settings across modes. Fan-out limits the encoded
start request to 512 KiB and each encoded result to 8 KiB. The rate limit applies
per driver, so divide the iteration rate across drivers. Use the server's successful Activity
completions to compare steady throughput. The OMES summary and
`omes_standalone_activity_items_total` report item counts. Submitted counts include driver retry
attempts. Completed and failed counts use each iteration’s final outcome, and failed counts
include items without a confirmed result when the iteration fails. OMES iteration metrics
and exports count batches in fan-out mode.
