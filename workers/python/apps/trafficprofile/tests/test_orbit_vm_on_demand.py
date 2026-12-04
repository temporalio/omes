import asyncio
import unittest
from collections import Counter

from temporalio.api.enums.v1 import EventType
from temporalio.client import WorkflowUpdateStage
from temporalio.worker import Worker

from apps.trafficprofile.api import Input, registrations
from apps.trafficprofile.config import parse_profile

from .test_config import GO_CONFIGS
from .test_emoji import start_environment, stub_activity

WORKFLOW_TYPE = "OrbitVmOnDemandWorkflow"
TASK_QUEUE = "test-orbit-vm-on-demand"


class OrbitVmOnDemandTests(unittest.IsolatedAsyncioTestCase):
    async def test_sample_history(self) -> None:
        profile = parse_profile(
            (GO_CONFIGS / "profiles" / f"{WORKFLOW_TYPE}.sample.json").read_bytes()
        )
        workflows = [cls for name, cls in registrations if name == WORKFLOW_TYPE]
        self.assertEqual(len(workflows), 1, "sample type must self-register")

        async with await start_environment() as env:
            scale = 1 if env.supports_time_skipping else 0.001
            async with Worker(
                env.client,
                task_queue=TASK_QUEUE,
                workflows=workflows,
                activities=[stub_activity],
            ):
                start = await env.get_current_time()
                handle = await env.client.start_workflow(
                    profile.type,
                    Input(scale, profile.params, bytes(profile.input_bytes)),
                    id=TASK_QUEUE,
                    task_queue=TASK_QUEUE,
                )
                updates = []
                for entry in profile.external:
                    elapsed = (await env.get_current_time() - start).total_seconds()
                    delay = entry.offset_ms * scale / 1000 - elapsed
                    if delay > 0:
                        await env.sleep(delay)
                    # Go's test delivers the next update without waiting for completion.
                    updates.append(
                        await handle.start_update(
                            entry.name,
                            bytes(entry.bytes),
                            wait_for_stage=WorkflowUpdateStage.ACCEPTED,
                        )
                    )

                self.assertIsNone(await asyncio.wait_for(handle.result(), timeout=30))
                for update in updates:
                    self.assertIsNone(await update.result())
                events = (await handle.fetch_history()).events

        counts = Counter(event.event_type for event in events)
        expected = {
            EventType.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED: 34,
            EventType.EVENT_TYPE_ACTIVITY_TASK_STARTED: 34,
            EventType.EVENT_TYPE_ACTIVITY_TASK_COMPLETED: 34,
            EventType.EVENT_TYPE_TIMER_STARTED: 18,
            EventType.EVENT_TYPE_TIMER_FIRED: 10,
            EventType.EVENT_TYPE_TIMER_CANCELED: 7,
            EventType.EVENT_TYPE_MARKER_RECORDED: 10,
            EventType.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_ACCEPTED: 6,
            EventType.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_COMPLETED: 6,
            EventType.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED: 1,
            EventType.EVENT_TYPE_UPSERT_WORKFLOW_SEARCH_ATTRIBUTES: 0,
        }
        self.assertEqual({event: counts[event] for event in expected}, expected)

        # The startup markers, timers and first poll belong to the same task.
        first_task_end = next(
            i
            for i, event in enumerate(events, start=1)
            if event.event_type == EventType.EVENT_TYPE_WORKFLOW_TASK_COMPLETED
        )
        self.assertEqual(
            [event.event_type for event in events[first_task_end : first_task_end + 7]],
            [EventType.EVENT_TYPE_MARKER_RECORDED] * 4
            + [
                EventType.EVENT_TYPE_TIMER_STARTED,
                EventType.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED,
                EventType.EVENT_TYPE_TIMER_STARTED,
            ],
        )
