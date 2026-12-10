import asyncio
import os
import unittest
import zlib
from datetime import timedelta
from unittest.mock import AsyncMock, patch

from temporalio.worker._workflow_instance import _WorkflowBeingEvictedError

from apps.trafficprofile.api import (
    ActivitySpec,
    activity_options,
    new_timer,
    result,
    run_local_activity,
    scaled,
    scaled_deadline,
    scaled_floor_1s,
    start_activity,
    version,
)


class HelperTests(unittest.TestCase):
    def test_scaled(self) -> None:
        self.assertEqual(scaled(1_453, 0.001), timedelta(microseconds=1_453))
        self.assertEqual(scaled(0, 0.001), timedelta())

    def test_timeout_and_retry_floor(self) -> None:
        self.assertEqual(scaled_floor_1s(500, 0.001), timedelta(seconds=1))
        self.assertEqual(scaled_floor_1s(5_000, 0.5), timedelta(seconds=2.5))
        self.assertEqual(scaled_floor_1s(0, 0.001), timedelta())

    def test_deadline_floor(self) -> None:
        self.assertEqual(scaled_deadline(60_000, 0.0081), timedelta(seconds=10))
        self.assertEqual(scaled_deadline(500, 0.001), timedelta(milliseconds=500))
        self.assertEqual(scaled_deadline(60_000, 0.5), timedelta(seconds=30))
        self.assertEqual(scaled_deadline(0, 0.001), timedelta())

    def test_activity_options(self) -> None:
        options = activity_options(
            0.001,
            ActivitySpec(
                schedule_to_close_ms=60_000,
                heartbeat_timeout_ms=10_000,
                retry_initial_ms=200,
                retry_backoff=3,
                retry_max_interval_ms=4_000_000,
                retry_max_attempts=2,
            ),
        )
        self.assertIsNone(options["start_to_close_timeout"])
        self.assertEqual(options["schedule_to_close_timeout"], timedelta(seconds=10))
        self.assertEqual(options["heartbeat_timeout"], timedelta(seconds=1))
        retry = options["retry_policy"]
        self.assertEqual(retry.initial_interval, timedelta(seconds=1))
        self.assertEqual(retry.backoff_coefficient, 3)
        self.assertEqual(retry.maximum_interval, timedelta(seconds=4))
        self.assertEqual(retry.maximum_attempts, 2)

        defaults = activity_options(0.001, ActivitySpec())
        self.assertEqual(defaults["start_to_close_timeout"], timedelta(minutes=10))
        self.assertIsNone(defaults["schedule_to_close_timeout"])
        self.assertIsNone(defaults["heartbeat_timeout"])
        self.assertEqual(
            defaults["retry_policy"].initial_interval, timedelta(seconds=1)
        )
        self.assertEqual(defaults["retry_policy"].maximum_attempts, 0)

    def test_result(self) -> None:
        payload = result(256 * 1024)
        self.assertEqual(len(payload), 256 * 1024)
        self.assertEqual(result(500), payload[:500])
        self.assertGreaterEqual(len(zlib.compress(payload)), len(payload))
        self.assertEqual(result(0), b"")

    def test_minimum_attempts_preserves_unlimited_and_higher_limits(self) -> None:
        with patch.dict(os.environ, {"TRAFFICPROFILE_MIN_ATTEMPTS": "4"}):
            for configured, expected in ((0, 0), (1, 4), (5, 5)):
                with self.subTest(configured=configured):
                    options = activity_options(
                        1, ActivitySpec(retry_max_attempts=configured)
                    )
                    self.assertEqual(options["retry_policy"].maximum_attempts, expected)

    def test_version_is_a_zero_length_local_activity(self) -> None:
        with patch(
            "apps.trafficprofile.api.run_local_activity", new=AsyncMock()
        ) as local, patch("temporalio.workflow.patched") as patched:
            asyncio.run(version("change"))
        local.assert_awaited_once_with(1, 0)
        patched.assert_not_called()

    def test_start_activity_scales_spec_without_mutating_it(self) -> None:
        spec = ActivitySpec(
            duration_ms=19, fail_after_ms=21, heartbeat_interval_ms=9, input_bytes=3
        )
        with (
            patch("temporalio.workflow.start_activity") as start,
            patch("temporalio.workflow.random") as workflow_random,
        ):
            workflow_random.return_value.randbytes.return_value = b"abc"
            self.assertIs(start_activity(0.1, spec), start.return_value)

        (name,) = start.call_args.args
        sent, payload = start.call_args.kwargs["args"]
        self.assertEqual(name, "traffic_activity")
        self.assertEqual(payload, b"abc")
        self.assertEqual(sent.duration_ms, 1)
        self.assertEqual(sent.fail_after_ms, 2)
        self.assertEqual(sent.heartbeat_interval_ms, 0)
        self.assertEqual(spec.duration_ms, 19)


class AsyncHelperTests(unittest.IsolatedAsyncioTestCase):
    async def test_timer_starts_immediately_with_a_one_millisecond_floor(self) -> None:
        loop = asyncio.get_running_loop()
        with patch.object(loop, "call_later") as call_later:
            self.assertTrue(new_timer(0.001, 0).done())
            self.assertTrue(new_timer(1, -1).done())
            call_later.assert_not_called()
            timer = new_timer(0.001, 1)
            delay, fire, *args = call_later.call_args.args
            self.assertEqual(delay, 0.001)
            self.assertFalse(timer.done())
            fire(*args)
            await timer

    async def test_timer_cancellation_reaches_the_sdk_handle(self) -> None:
        loop = asyncio.get_running_loop()
        with patch.object(loop, "call_later") as call_later:
            timer = new_timer(1, 100)
            timer.cancel()
            call_later.return_value.cancel.assert_called_once_with()

    async def test_timer_cancellation_during_eviction_does_not_raise(self) -> None:
        loop = asyncio.get_running_loop()
        with patch.object(loop, "call_later") as call_later:
            call_later.return_value.cancel.side_effect = _WorkflowBeingEvictedError()
            timer = new_timer(1, 100)
            self.assertTrue(timer.cancel())
            self.assertTrue(timer.cancelled())

    async def test_local_activity_runs_even_with_zero_duration(self) -> None:
        with patch(
            "temporalio.workflow.execute_local_activity", new_callable=AsyncMock
        ) as execute:
            await run_local_activity(0.001, 0)
        self.assertEqual(execute.call_args.args, ("traffic_activity",))
        self.assertEqual(execute.call_args.kwargs["args"], [ActivitySpec(), b""])
        self.assertEqual(execute.call_args.kwargs["retry_policy"].maximum_attempts, 1)
