# Java Kitchen Sink fuzzer correctness

## Reproduction and evidence

Run the fuzzer with `--worker-err-on-unimplemented` and replay a saved binary input rather than regenerating from a seed:

```sh
go run ./cmd/omes run-scenario-with-worker --scenario fuzzer --language java \
  --iterations 1 --embedded-server --worker-err-on-unimplemented \
  --option input-file=scenarios/fuzz_repros/java/reduced-signal-dedup.proto
```

For new Java-compatible cases, pass `--option config=scenarios/fuzz_java_config.json` and save the generated `.proto` before replay. The local investigation saved each seed's generator log, `.proto`, decoded textproto, scenario result, and combined and split worker/server logs under `fuzz-evidence/` in the Java worktree. That directory is intentionally outside this change because the default-sized logs are large. The reference seeds were 1 through 8 for the small config, 1 for the upstream default config, and 1, 4, and 5 for the Java-compatible default-sized config. A generated binary input is the replay source; protobuf map order means two generations from the same seed need not have identical bytes.

## Triage

| Observation | Smallest saved case | Classification | Finding |
| --- | --- | --- | --- |
| `signal deduplication not implemented` before initial actions completed | `scenarios/fuzz_repros/java/reduced-signal-dedup.proto` | Java harness | The generator always sends a duplicate signal, while Java rejected any expected signal count. Java now tracks received IDs and waits for expected IDs before returning. |
| `ExecuteNexusOperation is not supported` in the small and default inputs | `small-1.proto` | Java harness coverage | The generator inserted a Nexus lifecycle sequence even when the Nexus weight was zero. Zero now disables that sequence and the weighted selection no longer selects zero-weight actions at boundaries. Nexus remains unsupported by Java. |
| Server rejected `StartChildWorkflowExecutionCommand` with an empty ID | `scenarios/fuzz_repros/java/reduced-child-id.proto` | Java harness | The generator omits a child ID to ask the SDK to choose one. Java's untyped child stub sent an empty ID. Java now supplies a workflow-deterministic UUID. Both reduced and original inputs passed that point on replay. |
| A timeout test activity with `cancel_after_started` failed after the timeout despite cancellation | `scenarios/fuzz_repros/java/reduced-timeout-cancel.proto` | Generator/framework | The same reduced input failed on Java and Go. Retry, timeout, and heartbeat test activities now use `wait_finish` so their intended retry result is observed. |
| Default-sized Java-compatible input timed out after 80 seconds | Original saved `default-java-1.proto` | Run policy | Live history grew from event 541 to 927 and then continued as new. At the deadline it reached client set 71/100 and a cancelled timeout activity failed in a concurrent set. The regenerated input with corrected retry choices passed in 2m17s under a 190-second bound. This was progressing, not a stuck workflow. |
| A 231-set default-sized input exceeded a 190-second scenario deadline | Saved `default-java-4.proto` | Run policy | The worker was still completing activities at the deadline. Replaying the identical input under a 450-second bound passed in 4m56s, without skipped actions, unfinished handlers, or workflow task warnings. |
| One workflow task warning in the passing default-sized run: server history below worker cache progress | `default-java-1-fixed.proto` | Unresolved | The warning recurred at workflow task started event 1528 in two replays of the same saved input; event 1529 records a workflow task failure sourced to JavaSDK, after which the worker recovered and the workflow completed. No minimal reproducer or SDK attribution yet. Late activity completion `NOT_FOUND` warnings occurred after intentional timeout attempts. |
| A separate workflow task completion returned `NOT_FOUND` in a passing default-sized run | `default-java-5.proto` | Unresolved | Seed 5 recorded a workflow task progress warning at started event 8 in a child run and then completed. The warning has no minimal reproducer or established SDK attribution. |
| Unfinished signal handler warning at continue-as-new in the passing default-sized run | `default-java-1-fixed.proto` | Java harness | Java now waits for handlers to finish before returning or continuing as new. A replay of the same default-sized input passed with no unfinished-handler warning. |

## Verification

- `SDK=java go test -v -race ./loadgen -run TestKitchenSink` passed.
- `./gradlew test spotlessCheck` passed.
- `cargo fmt --check` and `cargo test` passed; the generator crate has no unit tests.
- The reduced signal deduplication and child ID inputs passed again with strict unsupported-action handling after the final worker build.
- Five iterations of `workflow_with_single_noop_activity` passed with the Java worker and embedded server, matching CI's smoke scenario and iteration count.
- Eight saved small seeds passed with strict unsupported-action handling and no skip or warning lines.
- Default-sized Java-compatible saved inputs 1 and 5 passed under a 190-second bound (seed 1 twice in 2m17s and 2m20s; seed 5 in 2m27s). Seed 4's 231-set input passed under a 450-second bound in 4m56s after reaching the shorter bound while progressing.

## Coverage inventory

| Area | Current generator and Java behavior |
| --- | --- |
| Nexus workflow and standalone operations | Generated by default, unsupported by Java. A zero Nexus weight now permits a strict Java corpus. Standalone Nexus is only generated with `enable_standalone_commands` and is unsupported. |
| Standalone activity and operator commands | Standalone activity generation is opt-in and Java runs it. Pause, reset, and update operator commands are opt-in and unsupported by Java. |
| Activity variants | Delay, noop, payload, client, retryable error, timeout, and heartbeat are generated. Generic and resources are not generated. Java now dispatches generic by name with raw arguments and rejects unknown variants instead of executing noop. Java now checks the returned byte count for awaited payload activities and standalone payload activities; abandoned or cancelled activity results cannot be checked. Local activity generation is disabled by default. |
| Client actions | Signal, query, update, describe, and nesting are generated. Java now executes concurrent sets and checks that expected query/update failures actually occur. Query values and describe fields are not asserted. Java does not support the client activity's `wait_for_current_run_to_finish_at_end` flag and now fails explicitly when it appears. |
| Workflow actions and state | Timers, child workflows, patch markers, state sets/waits, memo/search attribute upserts, and nested sets are generated. External signal/cancel are gated by `enable_external_workflow_commands` and are currently Python-only. `await_pending_actions` is never generated. State waits check a stable key; memo and search attribute values are not read back. |
| Child and continue-as-new options | The generator sets child timeouts, retry, memo, and cancellation choices. Java currently applies child ID and search attributes, but not most other child options. Continue-as-new carries the input argument and typed search attributes, but does not apply all proto options. |
| Scenario executor | A missing input file and invalid generator protobuf previously became an empty `TestInput`; these now return errors. The executor does not compare the final workflow result to an expected result in the generated input. |

No Java SDK defect is confirmed by these runs. The worker cache progress warning remains an observation pending a minimal reproducer.
