# TypeScript Kitchen Sink fuzzer correctness

Use `--worker-err-on-unimplemented` for every TypeScript fuzzer run. The
TypeScript worker has no Kitchen Sink Nexus service, so use one of the checked-in
generator configurations until that service is implemented:

```sh
go run ./cmd/omes run-scenario-with-worker \
  --scenario fuzzer --iterations 1 --language typescript --embedded-server \
  --worker-err-on-unimplemented \
  --option seed=1 \
  --option config=scenarios/fuzz_configs/typescript-small-no-nexus.json \
  --option output-file=last_fuzz_run.proto
```

Replay with `--option input-file=last_fuzz_run.proto`, removing `seed`, `config`,
and `output-file`. The binary input is authoritative; changing the generator
changes what a seed produces.

## Triage findings

The local triage corpus and full worker/server output are saved in the separate
TypeScript worktree's `.triage` directory. Each run has a seed or input name, a
`.proto` input, a `.log`, and an `.exit` result. The embedded server logs only
errors. These findings do not indicate a TypeScript SDK defect.

| Input | Observation | Classification and resolution |
| --- | --- | --- |
| Default seed 1, and `nexus-minimal.proto` | Initial Nexus action fails immediately. | TypeScript Kitchen Sink harness has no Nexus operation or service. The generator can omit its mandatory Nexus lifecycle set when using a constrained config. |
| Small seed 2, and `unfinished-handler-minimal.proto` | Run exits successfully but warns that a signal handler is unfinished. | TypeScript worker now waits for handlers before returning. Both saved inputs replay without the warning. |
| Default sized non Nexus seed 1, and `heartbeat-cancel-minimal.proto` | An update fails at an activity StartToClose timeout. | Generator paired cancellation after start with a retry fixture whose first attempt intentionally withholds heartbeats until after its timeout. Retry fixtures now always wait for completion. The saved old input still reproduces the invalid combination. |
| Default sized non Nexus seed 1, and `describe-memo-minimal.proto` | A client activity's high level describe call fails on an opaque memo payload with `Unknown encoding`. | TypeScript harness now calls the raw describe RPC and checks that it returned execution info. The reduced input replays successfully. |
| Default sized non Nexus seed 2, and `child-update-minimal.proto` | A child started from a client update repeatedly fails workflow tasks with `Unknown encoding`. | JSON serialization of a nested `Uint8Array` changed raw payload bytes to numeric-key objects. The TypeScript harness now normalizes these bytes when constructing a raw payload. The reduced input replays successfully. |
| Saved default sized non Nexus seed 2 after fixes | The full input completed in 59.6 seconds with no repeated workflow task failures. | Two `Activity not found on completion` warnings remain for a heartbeat and timeout activity whose completion raced cancellation or timeout. These are recorded as an ambiguous cancellation race, not an SDK defect. |
| Saved default sized non Nexus seed 1 after fixes | The full input completed in 2 minutes 7 seconds. The earlier update completion and child workflow task failures did not recur. | Activity completion warnings remain for cancelled or timed-out activity attempts; no workflow task failure or skipped action appeared. |

## Observations still under investigation

The cancelled/timed-out activity completion warnings above remain ambiguous.
Both saved default-sized inputs completed after the payload fix. The earlier
update completion failure on seed 1 did not recur on replay; the input and
prior failure log remain in `.triage` for further investigation. Neither
observation has been classified as an SDK defect.

## Coverage inventory

| Area | Current state |
| --- | --- |
| Client signal, query, update, describe, nested and concurrent actions | Generated. The Go scenario executor performs the top level sequence; the TypeScript client activity handles nested client sequences. Expected query and update failures are asserted in both paths. TypeScript concurrent client actions now execute rather than skip. Query values and describe fields are fetched but not checked against an expected value in the proto. |
| Signal deduplication and handlers | The generator sends a duplicate ID whose action would fail if run. TypeScript tracks IDs, waits for expected IDs, and waits for signal and update handlers before completion. |
| Activity variants | Delay, payload, client, noop, retryable error, timeout, and heartbeat are generated. The worker executes each, but generic activity return values have no expected output field and are not compared by the workflow. |
| Workflow state, patch markers, timers, memo, search attributes, child workflows, continue as new | Generated. State waits use a stable key. TypeScript now applies memo and decodes search attribute values, preserves raw child and continue as new arguments, and awaits child results. Child options and continue as new options are only partly forwarded. Memo and search attribute results are not queried back by the scenario executor. |
| Nexus | Generated by default, including a deterministic lifecycle. TypeScript does not register a Nexus service or execute Nexus workflow actions. Constrained configs set `nexus_operation` to zero and disable the lifecycle. |
| Standalone Nexus, standalone activity, operator commands | Optional generator set requires `enable_standalone_commands`. Top level Go executor handles these and checks results. TypeScript client activity supports standalone activity; standalone Nexus and operator commands fail in strict mode. |
| External workflow signal, cancel, await pending | Proto variants exist; external commands are enabled in the generator only for Python. TypeScript does not implement these workflow actions. |

The TypeScript client activity still does not implement `wait_for_current_run_to_finish_at_end`
or compare query results to expected values; those are open coverage gaps.

## Verification

The TypeScript Kitchen Sink Go suite passed with `SDK=typescript go test -v -race
./loadgen -run TestKitchenSink`. The TypeScript harness tests, type check,
lint/format check, and Rust formatting check passed. Five final small seeds
passed with strict unsupported-action handling and no skipped actions,
unfinished handlers, workflow task failures, or fatal worker errors in the
logs. The two saved default-sized, non Nexus inputs also completed on replay;
their activity completion warnings are described above.
