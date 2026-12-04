import asyncio
import unittest
from dataclasses import replace

from temporalio.exceptions import ApplicationError
from temporalio.testing import ActivityEnvironment

from apps.trafficprofile.activity import traffic_activity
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
