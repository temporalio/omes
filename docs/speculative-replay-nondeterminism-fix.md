# Fix replay after an empty workflow task in ordered history

The failure is in SDK Core's replay sequence boundaries. Ordered history
intentionally records a speculative prefix between `WorkflowTaskStarted` and
`WorkflowTaskCompleted`. Its command events reference the later completion.
The speculative server implements this by inserting the prefix before the
completion and filling in those references afterward. The captured histories
follow the [ordered checkpoint and replay design](https://github.com/temporalio/sdk-rust/blob/f93fb3fe8ec2d1275efce4319d7072732f119a1a/arch_docs/speculative_activities_and_timers.md#checkpoints-and-replay).

## Root cause and fix

In Core `crates/sdk-core/src/worker/workflow/history_update.rs`,
`find_end_index_of_next_wft_seq_chunked` sets `saw_command_or_started` after a
command event or `WorkflowExecutionStarted`. The original checks at lines
860–865 and 939–945 use that state to choose where to yield. After a task emits
no commands, its completion and the external event that schedules the next
task leave the flag false. If the next `WorkflowTaskStarted` is followed
immediately by an inline command, the scanner continues through the start and
batches the command with it. Core applies that command before the language SDK
gets its activation.

- Snapshot task start 13 followed the commandless signal task at 9–10.
  Core reached local-activity marker 14 before the workflow created
  `LocalActivity(2)`.
- Orbit 7205 task start 116 followed the commandless task at 111–112.
  Core reached `TimerStarted` 117 before the workflow issued the timer command.

In Orbit 7205 the earlier pair at starts 70 and 75 survives because the
lookahead for update event 81 returns the latest recorded start before the
update's sequencing ID 78. That returns start 75 even though the old
command check initially skipped it. The scanner has no such update to
recover start 116.

The fix ends the current sequence at an ordered task start when the next
event is a command, or when the start is the final or already-validated
boundary. An incomplete page ending at an unvalidated start still requires
lookahead. The test builds a synthetic history with a no-op signal between
two timer tasks and exercises three page boundaries. Two cases failed on the
original Core. All three pass after the fix.

Independent review exposed a second edge case. Two inline results could
satisfy the paginator's two-sequence threshold before the update included
completion metadata and patch markers needed by replay. A mocked paginator
reproduced the missing metadata with the previous completed and current live
task IDs a worker receives on a poll. The ordered paginator now keeps all
remaining pages for the poll together. The new test checks that replay can
see both the completion flags and a patch marker. It failed before the
pagination change and passes after it. Ordered replay may wait longer and
retain more events before its first activation on large paginated histories.
Legacy-format pagination uses its existing streaming behavior.

## Local setup

The SDK checkout and its Core submodule both use the local branch
`speculative-replay-nde-fix`. The SDK base is
`b2525c340ec4dfeaec94d033c045fe62eed8c04c` and the Core base is
`f93fb3fe8ec2d1275efce4319d7072732f119a1a`. The fix and regression are
working-tree changes in Core at `~/code/sdk-python-nde/temporalio/bridge/sdk-core`.

The scratch clone was created with these commands.

```sh
git clone --filter=blob:none --no-checkout https://github.com/temporalio/sdk-python.git ~/code/sdk-python-nde
git -C ~/code/sdk-python-nde switch -c speculative-replay-nde-fix b2525c340ec4dfeaec94d033c045fe62eed8c04c
git -C ~/code/sdk-python-nde submodule update --init --recursive
git -C ~/code/sdk-python-nde/temporalio/bridge/sdk-core switch -c speculative-replay-nde-fix
```

With the patched SDK checkout available, run these commands from the omes
root. The local project uses an editable symlink and a uv dependency override
to select the patched SDK for both `omes` and `harness`.

```sh
OMES="$PWD"
SDK="$HOME/code/sdk-python-nde"
PROGRAM="$OMES/workers/python/project-build-spec-nde-fix"
ln -s "$SDK" "$PROGRAM/sdk-python"
uv sync --locked --project "$SDK" --python 3.11 --no-install-project
uv sync --locked --project "$PROGRAM" --python 3.11 --no-install-package temporalio
cd "$SDK"
UV_OFFLINE=1 CARGO_NET_OFFLINE=true RUSTUP_TOOLCHAIN=1.100 VIRTUAL_ENV="$SDK/.venv" .venv/bin/maturin develop --uv --locked
UV_OFFLINE=1 CARGO_NET_OFFLINE=true RUSTUP_TOOLCHAIN=1.100 VIRTUAL_ENV="$PROGRAM/.venv" .venv/bin/maturin develop --uv --locked
```

The final rebuild used cached dependencies and Homebrew's Rust 1.98.1, which
was first on the local `PATH`. On a fresh machine, fetch the build dependencies
first or omit the two offline environment variables from the initial build.

## Offline verification

The corpus and its replay script live in the ignored local directory
`bench-out/spec-nde-fix/nondeterminism/`, copied from
`bench-out/cell-k8s-pair/runs/kp1149-20261208T114913/nondeterminism/`
in the parent worktree. Replay reports counts in stdout, including when a
history fails.

Run the corpus from `workers/python`, with `OMES`, `SDK`, and `PROGRAM`
set as above.

```sh
cd "$OMES/workers/python"
OUT="$OMES/bench-out/spec-nde-fix"
N="$OUT/nondeterminism"
export PYTHONDONTWRITEBYTECODE=1 TMPDIR="$OUT/tmp" XDG_CACHE_HOME="$OUT/cache"
export PYTHONPATH="$PWD:$SDK"
for group in histories histories-pass-spec histories-pass-stock; do
  "$PROGRAM/.venv/bin/python" "$N/replay.py" "$N/$group/"*.json
done
```

| Corpus | Original SDK passed / failed | Patched SDK passed / failed |
| --- | ---: | ---: |
| Previously failing speculative histories | 0 / 51 | 51 / 0 |
| Speculative controls | 60 / 0 | 60 / 0 |
| Stock controls | 20 / 0 | 20 / 0 |

The baseline used the parent `project-build-spec-b2525c34/.venv/bin/python`
and `PYTHONPATH="$PWD"` to load the current workflow source with the original
installed SDK. The final project used the SDK and native bridge from the
scratch checkout.

Core tests ran from `$SDK/temporalio/bridge/sdk-core`.

```sh
CARGO_PROFILE_TEST_DEBUG=0 cargo test --locked -j 8 -p temporalio-sdk-core --lib
```

Core reported 713 passed, zero failed, and one ignored coverage reporter.
The suite includes all 54 history-update tests.

Run Python tests with the local server wrappers in `$OUT`. The application
wrapper supplies the pre-staged Temporal Java time-skipping test server
1.42.0 for macOS arm64. The SDK wrapper supplies the installed Temporal CLI
1.9.1 dev server on loopback. Both use OS-assigned ports.

```sh
cd "$OMES/workers/python"
"$PROGRAM/.venv/bin/python" "$OUT/run_time_skipping_pytest.py" -q -rs -p no:cacheprovider \
  --basetemp="$OUT/final-pytest-tmp-trafficprofile" apps/trafficprofile/tests

cd "$SDK"
export PYTHONPATH="$SDK"
.venv/bin/python "$OUT/run_local_cli_pytest.py" -q -rs -p no:cacheprovider \
  --basetemp="$OUT/final-pytest-tmp-sdk-replayer" tests/worker/test_replayer.py
.venv/bin/python "$OUT/run_local_cli_pytest.py" -q -rs -p no:cacheprovider \
  --basetemp="$OUT/final-pytest-tmp-sdk-speculative" tests/worker/test_speculative_execution.py
```

- Trafficprofile passed 59 tests and 13 subtests.
- SDK replayer passed 16 tests. Two tests require Python 3.12 or later and
  skipped under Python 3.11.
- Both SDK speculative live integration tests skipped because the local stock
  CLI server lacks ordered workflow task completions. The Rust regressions
  and captured histories exercise ordered replay offline.

Verification logs are in `$OUT/logs/`.

## Worker image

The next cloud run needs a new `omes:python-<omes-sha7>` image. That requires a
published fixed Core revision, a Python SDK revision that pins it, and an
omes worker build that pins the published Python SDK revision. The current
worker image was built with `b2525c34`.
