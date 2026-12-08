import asyncio
import unittest
from collections import Counter

from temporalio.api.enums.v1 import EventType
from temporalio.worker import Worker

from apps.trafficprofile.api import Input, registrations
from apps.trafficprofile.config import parse_profile

from .test_config import GO_CONFIGS
from .test_emoji import start_environment, stub_activity

WORKFLOW_TYPE = "FloraWorkspaceSnapshotWorkflow"
TASK_QUEUE = "test-flora-workspace-snapshot"


class FloraWorkspaceSnapshotTests(unittest.IsolatedAsyncioTestCase):
    async def test_sample_history(self) -> None:
        profile = parse_profile(
            (GO_CONFIGS / "profiles" / f"{WORKFLOW_TYPE}.sample.json").read_bytes()
        )
        workflows = [cls for name, cls in registrations if name == WORKFLOW_TYPE]
        self.assertEqual(len(workflows), 1, "sample type must self-register")

        async with await start_environment() as env:
            scale = 1 if env.supports_time_skipping else 0.0001
            async with Worker(
                env.client,
                task_queue=TASK_QUEUE,
                workflows=workflows,
                activities=[stub_activity],
            ):
                handle = await env.client.start_workflow(
                    profile.type,
                    Input(scale, profile.params, bytes(profile.input_bytes)),
                    id=TASK_QUEUE,
                    task_queue=TASK_QUEUE,
                )
                (entry,) = profile.external
                await handle.signal(entry.name, bytes(entry.bytes))
                self.assertIsNone(await asyncio.wait_for(handle.result(), timeout=30))
                events = (await handle.fetch_history()).events

        counts = Counter(event.event_type for event in events)
        expected = {
            EventType.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED: 74,
            EventType.EVENT_TYPE_ACTIVITY_TASK_STARTED: 74,
            EventType.EVENT_TYPE_ACTIVITY_TASK_COMPLETED: 74,
            EventType.EVENT_TYPE_TIMER_STARTED: 75,
            EventType.EVENT_TYPE_TIMER_FIRED: 74,
            EventType.EVENT_TYPE_TIMER_CANCELED: 0,
            EventType.EVENT_TYPE_MARKER_RECORDED: 2,
            EventType.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED: 1,
            EventType.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED: 1,
            EventType.EVENT_TYPE_UPSERT_WORKFLOW_SEARCH_ATTRIBUTES: 0,
        }
        self.assertEqual({event: counts[event] for event in expected}, expected)

        timer, completion = events[-2:]
        self.assertEqual(timer.event_type, EventType.EVENT_TYPE_TIMER_STARTED)
        self.assertEqual(
            completion.event_type, EventType.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED
        )
        self.assertEqual(
            timer.timer_started_event_attributes.workflow_task_completed_event_id,
            completion.workflow_execution_completed_event_attributes.workflow_task_completed_event_id,
        )
