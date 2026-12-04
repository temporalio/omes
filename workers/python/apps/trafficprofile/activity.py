from __future__ import annotations

import asyncio
import random

from temporalio import activity
from temporalio.exceptions import ApplicationError

from .api import ACTIVITY_NAME
from .config import ActivitySpec


def random_bytes(n: int) -> bytes:
    return random.randbytes(n)


@activity.defn(name=ACTIVITY_NAME)
async def traffic_activity(spec: ActivitySpec, _padding: bytes) -> bytes:
    """Execute the spec with the durations already scaled by the workflow."""
    if activity.info().attempt <= spec.fail_attempts:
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
