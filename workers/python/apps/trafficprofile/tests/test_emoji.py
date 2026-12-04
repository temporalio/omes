import logging
import shutil
import socket
import unittest
from collections import Counter
from unittest.mock import patch

from temporalio import activity
from temporalio.api.enums.v1 import EventType
from temporalio.testing import WorkflowEnvironment

from apps.registry import registry
from apps.trafficprofile.api import Input
from apps.trafficprofile.config import ActivitySpec, parse_profile
from harness import WorkerContext

from .test_config import EMOJI_SAMPLE

TASK_QUEUE = "test-traffic-profile"

received: list[tuple[ActivitySpec, bytes]] = []


@activity.defn(name="traffic_activity")
async def stub_activity(spec: ActivitySpec, padding: bytes) -> bytes:
    received.append((spec, padding))
    return b""


async def start_environment() -> WorkflowEnvironment:
    try:
        return await WorkflowEnvironment.start_time_skipping()
    except RuntimeError as error:
        temporal = shutil.which("temporal")
        if "download" not in str(error).lower() or temporal is None:
            raise
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    if port == 7233:
        raise RuntimeError("The test environment must use a port other than 7233")
    return await WorkflowEnvironment.start_local(
        dev_server_existing_path=temporal, port=port
    )


class EmojiTests(unittest.IsolatedAsyncioTestCase):
    async def test_sample_history(self) -> None:
        profile = parse_profile(EMOJI_SAMPLE.read_bytes())
        received.clear()
        context = WorkerContext(
            logger=logging.getLogger(__name__),
            task_queue=TASK_QUEUE,
            err_on_unimplemented=False,
            worker_kwargs={},
        )
        async with await start_environment() as env:
            with patch("apps.trafficprofile.app.traffic_activity", stub_activity):
                worker = registry["trafficprofile"].worker(env.client, context)
            async with worker:
                handle = await env.client.start_workflow(
                    profile.type,
                    Input(
                        time_scale=1,
                        params=profile.params,
                        padding=bytes(profile.input_bytes),
                    ),
                    id="test-emoji",
                    task_queue=TASK_QUEUE,
                    result_type=bytes,
                )
                self.assertEqual(len(await handle.result()), 104)
                events = (await handle.fetch_history()).events

        counts = Counter(event.event_type for event in events)
        expected = {
            EventType.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED: 1,
            EventType.EVENT_TYPE_ACTIVITY_TASK_STARTED: 1,
            EventType.EVENT_TYPE_ACTIVITY_TASK_COMPLETED: 1,
            EventType.EVENT_TYPE_TIMER_STARTED: 0,
            EventType.EVENT_TYPE_TIMER_FIRED: 0,
            EventType.EVENT_TYPE_TIMER_CANCELED: 0,
            EventType.EVENT_TYPE_MARKER_RECORDED: 0,
            EventType.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED: 1,
        }
        self.assertEqual({event: counts[event] for event in expected}, expected)
        self.assertEqual(len(received), 1)
        spec, padding = received[0]
        self.assertEqual(spec.duration_ms, 1453)
        self.assertEqual(len(padding), 144)
