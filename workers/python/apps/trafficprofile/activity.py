from __future__ import annotations

import asyncio
import json
import os
import random
import time
from collections.abc import Iterator
from contextlib import ExitStack, contextmanager
from pathlib import Path
from threading import Event, Lock, Thread

from temporalio import activity
from temporalio.exceptions import ApplicationError

from .api import ACTIVITY_NAME, SPECULATIVE_SUPPORTED
from .config import ActivitySpec

_counts: dict[str, dict[str, int]] | None = None
_ActivityTiming = tuple[activity.Info, float, str, bool | None]
_timings: list[_ActivityTiming] | None = None
_telemetry_lock = Lock()
_TELEMETRY_INTERVAL_S = 5


@contextmanager
def activity_telemetry() -> Iterator[None]:
    """Flush worker-local attempt counts and timings while the registry runs the worker."""
    global _counts, _timings
    counts_dir = os.environ.get("TRAFFICPROFILE_ACTIVITY_COUNTS_DIR")
    times_dir = os.environ.get("TRAFFICPROFILE_ACTIVITY_TIMES_DIR")
    if not counts_dir and not times_dir:
        yield
        return
    instance = os.environ.get("TRAFFICPROFILE_OUTAGE_INSTANCE") or "worker"
    pid = os.getpid()
    stop = Event()
    counts: dict[str, dict[str, int]] = {}
    timings: list[_ActivityTiming] = []
    with ExitStack() as stack:
        counts_file = (
            stack.enter_context(
                (Path(counts_dir) / f"activity_counts-{instance}.jsonl").open(
                    "a", encoding="utf-8"
                )
            )
            if counts_dir
            else None
        )
        times_file = (
            stack.enter_context(
                (Path(times_dir) / f"activity_times-{instance}.jsonl").open(
                    "a", encoding="utf-8"
                )
            )
            if times_dir
            else None
        )

        def flush() -> None:
            with _telemetry_lock:
                snapshot = {name: values.copy() for name, values in counts.items()}
                finished = timings.copy()
                timings.clear()
            if counts_file is not None:
                counts_file.write(
                    json.dumps(
                        {
                            "t": time.time(),
                            "pid": pid,
                            "instance": instance,
                            "counts": snapshot,
                        }
                    )
                    + "\n"
                )
                counts_file.flush()
            if times_file is not None and finished:
                times_file.write(
                    "".join(
                        json.dumps(
                            {
                                "type": info.activity_type,
                                "workflow_id": info.workflow_id or "",
                                "activity_id": info.activity_id,
                                "attempt": info.attempt,
                                "scheduled": info.scheduled_time.timestamp(),
                                "attempt_scheduled": info.current_attempt_scheduled_time.timestamp(),
                                "started": info.started_time.timestamp(),
                                "ended": ended,
                                "outcome": outcome,
                                "speculative": speculative,
                                "pid": pid,
                            }
                        )
                        + "\n"
                        for info, ended, outcome, speculative in finished
                    )
                )
                times_file.flush()

        def write_periodically() -> None:
            # shortcut: SIGKILL can lose the counts and timings buffered since the previous 5 s flush.
            while not stop.wait(_TELEMETRY_INTERVAL_S):
                flush()
            flush()

        writer = Thread(target=write_periodically, daemon=True)
        _counts = counts if counts_file is not None else None
        _timings = timings if times_file is not None else None
        writer.start()
        try:
            yield
        finally:
            _counts = None
            _timings = None
            stop.set()
            writer.join()


def random_bytes(n: int) -> bytes:
    return random.randbytes(n)


@activity.defn(name=ACTIVITY_NAME)
async def traffic_activity(spec: ActivitySpec, _padding: bytes) -> bytes:
    """Execute the spec with the durations already scaled by the workflow."""
    info = activity.info()
    counts, timings = _counts, _timings
    if counts is None and timings is None:
        return await _execute_attempt(spec, info.attempt)

    # The pinned spec Core identifies precommit attempts with this task token prefix.
    speculative = (
        info.task_token.startswith(b"precommit_activity_")
        if SPECULATIVE_SUPPORTED
        else None
    )
    if counts is not None:
        with _telemetry_lock:
            tally = counts.get(info.activity_type)
            if tally is None:
                tally = counts[info.activity_type] = {"attempts": 0, "speculative": 0}
            tally["attempts"] += 1
            if speculative:
                tally["speculative"] += 1
    if timings is None:
        return await _execute_attempt(spec, info.attempt)

    outcome = "failed"
    try:
        result = await _execute_attempt(spec, info.attempt)
        outcome = "completed"
        return result
    except asyncio.CancelledError:
        outcome = "cancelled"
        raise
    finally:
        ended = time.time()
        with _telemetry_lock:
            timings.append((info, ended, outcome, speculative))


async def _execute_attempt(spec: ActivitySpec, attempt: int) -> bytes:
    if attempt <= spec.fail_attempts:
        if spec.fail_mode == "heartbeat_timeout":
            await activity.wait_for_cancelled()
            raise asyncio.CancelledError()
        await _run_with_heartbeats(spec.fail_after_ms, spec.heartbeat_interval_ms)
        raise ApplicationError("retryable error", None, type="RetryableError")

    await _run_with_heartbeats(spec.duration_ms, spec.heartbeat_interval_ms)
    return random_bytes(spec.output_bytes)


async def _run_with_heartbeats(duration_ms: int, interval_ms: int) -> None:
    if interval_ms <= 0:
        await asyncio.sleep(duration_ms / 1000)
        return

    loop = asyncio.get_running_loop()
    interval = interval_ms / 1000
    deadline = loop.time() + duration_ms / 1000
    activity.heartbeat()
    while True:
        remaining = deadline - loop.time()
        if remaining <= 0:
            return
        await asyncio.sleep(min(remaining, interval))
        if loop.time() < deadline:
            activity.heartbeat()
