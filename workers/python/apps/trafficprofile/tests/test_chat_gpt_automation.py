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

from .test_config import GO_CONFIGS

TASK_QUEUE = "test-traffic-profile"
PROFILE_NAMES = (
    "ChatGPTAutomationPaidWorkflow",
    "ChatGPTAutomationFreeWorkflow",
)


@activity.defn(name="traffic_activity")
async def stub_activity(_spec: ActivitySpec, _padding: bytes) -> bytes:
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


class ChatGPTAutomationTests(unittest.IsolatedAsyncioTestCase):
    async def test_sample_histories(self) -> None:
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
                for name in PROFILE_NAMES:
                    profile = parse_profile(
                        (
                            GO_CONFIGS
                            / "profiles"
                            / f"{name}.sample.json"
                        ).read_bytes()
                    )
                    handle = await env.client.start_workflow(
                        profile.type,
                        Input(
                            time_scale=1,
                            params=profile.params,
                            padding=bytes(profile.input_bytes),
                        ),
                        id=f"test-{name}",
                        task_queue=TASK_QUEUE,
                        result_type=bytes,
                    )
                    result = await handle.result()
                    events = (await handle.fetch_history()).events

                    counts = Counter(event.event_type for event in events)
                    expected = {
                        EventType.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED: 4,
                        EventType.EVENT_TYPE_ACTIVITY_TASK_STARTED: 4,
                        EventType.EVENT_TYPE_ACTIVITY_TASK_COMPLETED: 4,
                        EventType.EVENT_TYPE_TIMER_STARTED: 3,
                        EventType.EVENT_TYPE_TIMER_FIRED: 3,
                        EventType.EVENT_TYPE_TIMER_CANCELED: 0,
                        EventType.EVENT_TYPE_MARKER_RECORDED: 14,
                        EventType.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED: 1,
                    }
                    self.assertEqual(
                        {event: counts[event] for event in expected}, expected, name
                    )
                    self.assertEqual(
                        counts[EventType.EVENT_TYPE_UPSERT_WORKFLOW_SEARCH_ATTRIBUTES],
                        0,
                        name,
                    )
                    self.assertEqual(len(result), profile.params["result_bytes"], name)
