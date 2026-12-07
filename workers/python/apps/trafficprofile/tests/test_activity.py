import asyncio
import json
import os
import time
import unittest
from dataclasses import replace
from datetime import datetime, timezone
from pathlib import Path

import pytest
from temporalio.exceptions import ApplicationError
from temporalio.testing import ActivityEnvironment

from apps.trafficprofile import activity
from apps.trafficprofile.activity import activity_telemetry, traffic_activity
from apps.trafficprofile.api import SPECULATIVE_SUPPORTED
from apps.trafficprofile.config import ActivitySpec


class ActivityTests(unittest.IsolatedAsyncioTestCase):
    async def test_retryable_failure_then_success(self) -> None:
        env = ActivityEnvironment()
        heartbeats = []
        env.on_heartbeat = lambda *details: heartbeats.append(details)
        spec = ActivitySpec(
            fail_attempts=1,
            fail_mode="retryable",
            heartbeat_interval_ms=10_000,
            output_bytes=104,
        )

        with self.assertRaises(ApplicationError) as failure:
            await env.run(traffic_activity, spec, b"padding")
        self.assertEqual(failure.exception.type, "RetryableError")
        self.assertEqual(failure.exception.message, "retryable error")
        self.assertFalse(failure.exception.non_retryable)
        self.assertEqual(heartbeats, [()])

        env.info = replace(env.info, attempt=2)
        self.assertEqual(len(await env.run(traffic_activity, spec, b"padding")), 104)
        self.assertEqual(heartbeats, [(), ()])

    async def test_heartbeat_timeout_waits_for_cancellation(self) -> None:
        env = ActivityEnvironment()
        env.on_heartbeat = lambda *details: self.fail("unexpected heartbeat")
        spec = ActivitySpec(
            fail_attempts=1, fail_mode="heartbeat_timeout", heartbeat_interval_ms=1
        )

        attempt = asyncio.create_task(env.run(traffic_activity, spec, b""))
        await asyncio.sleep(0)
        self.assertFalse(attempt.done())
        env.cancel()
        with self.assertRaises(asyncio.CancelledError):
            await attempt


def test_activity_counts_append_per_process_snapshots(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    instance = "flora-us-prod-w2"
    monkeypatch.setenv("TRAFFICPROFILE_ACTIVITY_COUNTS_DIR", str(tmp_path))
    monkeypatch.setenv("TRAFFICPROFILE_OUTAGE_INSTANCE", instance)
    monkeypatch.setattr(activity, "_TELEMETRY_INTERVAL_S", 0.01)
    path = tmp_path / f"activity_counts-{instance}.jsonl"
    env = ActivityEnvironment()
    env.info = replace(env.info, activity_type="traffic_activity")

    async def run_attempt() -> None:
        await env.run(traffic_activity, ActivitySpec(), b"")

    with activity_telemetry():
        asyncio.run(run_attempt())
        # The branch SDK exposes its precommit token in activity.info().task_token.
        env.info = replace(env.info, task_token=b"precommit_activity_test")
        asyncio.run(run_attempt())
        deadline = time.monotonic() + 2
        while not path.read_text():
            assert time.monotonic() < deadline
            time.sleep(0.01)
    first_run = path.read_text().splitlines()
    assert len(first_run) >= 2  # One periodic snapshot plus the final snapshot.
    with activity_telemetry():
        asyncio.run(run_attempt())

    lines = path.read_text().splitlines()
    assert lines[: len(first_run)] == first_run
    first, last = map(json.loads, (first_run[-1], lines[-1]))
    assert first["t"] <= last["t"]
    for row, attempts in ((first, 2), (last, 1)):
        assert row["pid"] == os.getpid()
        assert row["instance"] == instance
        assert row["counts"] == {
            "traffic_activity": {
                "attempts": attempts,
                "speculative": int(SPECULATIVE_SUPPORTED),
            }
        }


def test_activity_times_flush_finished_attempts(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    instance = "automations-us-prod-w1"
    monkeypatch.delenv("TRAFFICPROFILE_ACTIVITY_COUNTS_DIR", raising=False)
    monkeypatch.setenv("TRAFFICPROFILE_ACTIVITY_TIMES_DIR", str(tmp_path))
    monkeypatch.setenv("TRAFFICPROFILE_OUTAGE_INSTANCE", instance)
    monkeypatch.setattr(activity, "_TELEMETRY_INTERVAL_S", 0.01)
    path = tmp_path / f"activity_times-{instance}.jsonl"
    env = ActivityEnvironment()
    env.info = replace(
        env.info,
        activity_type="traffic_activity",
        workflow_id="workflow",
        activity_id="activity",
        attempt=2,
        scheduled_time=datetime.fromtimestamp(100, timezone.utc),
        current_attempt_scheduled_time=datetime.fromtimestamp(101, timezone.utc),
        started_time=datetime.fromtimestamp(102, timezone.utc),
        task_token=b"precommit_activity_test",
    )

    async def run_attempts() -> None:
        await env.run(traffic_activity, ActivitySpec(), b"")
        with pytest.raises(ApplicationError):
            await env.run(traffic_activity, ActivitySpec(fail_attempts=2), b"")
        started = asyncio.Event()

        async def cancel_attempt() -> None:
            started.set()
            await traffic_activity(
                ActivitySpec(fail_attempts=2, fail_mode="heartbeat_timeout"),
                b"",
            )

        waiting = asyncio.create_task(env.run(cancel_attempt))
        await started.wait()
        env.cancel()
        with pytest.raises(asyncio.CancelledError):
            await waiting

    with activity_telemetry():
        before = time.time()
        asyncio.run(run_attempts())
        deadline = time.monotonic() + 2
        while not path.exists() or len(path.read_text().splitlines()) < 3:
            assert time.monotonic() < deadline
            time.sleep(0.01)

    rows = [json.loads(line) for line in path.read_text().splitlines()]
    assert [row.pop("outcome") for row in rows] == ["completed", "failed", "cancelled"]
    for row in rows:
        assert before <= row.pop("ended") <= time.time()
        assert row == {
            "type": "traffic_activity",
            "workflow_id": "workflow",
            "activity_id": "activity",
            "attempt": 2,
            "scheduled": 100.0,
            "attempt_scheduled": 101.0,
            "started": 102.0,
            "speculative": True if SPECULATIVE_SUPPORTED else None,
            "pid": os.getpid(),
        }
