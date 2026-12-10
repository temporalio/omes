import asyncio
import logging
import unittest
from collections import Counter
from typing import Literal
from unittest.mock import patch

from temporalio.api.enums.v1 import EventType
from temporalio.client import WorkflowHistory

from apps.registry import registry
from apps.trafficprofile.api import Input
from apps.trafficprofile.config import parse_profile
from harness import WorkerContext

from .test_config import GO_CONFIGS
from .test_emoji import start_environment, stub_activity

TASK_QUEUE = "test-traffic-profile-dot-workflows"

MARKER = EventType.EVENT_TYPE_MARKER_RECORDED
ACTIVITY = EventType.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED
TIMER = EventType.EVENT_TYPE_TIMER_STARTED
CANCEL = EventType.EVENT_TYPE_TIMER_CANCELED
COMPLETE = EventType.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED


class DotWorkflowTests(unittest.IsolatedAsyncioTestCase):
    async def run_sample(
        self,
        workflow_type: str,
        *,
        external: Literal["profile", "none", "cancel"] = "profile",
        durable_terminal_activity: bool = False,
    ) -> WorkflowHistory:
        profile = parse_profile(
            (GO_CONFIGS / "profiles" / f"{workflow_type}.sample.json").read_bytes()
        )
        context = WorkerContext(
            logger=logging.getLogger(__name__),
            task_queue=TASK_QUEUE,
            err_on_unimplemented=False,
            worker_kwargs={},
        )
        # The signal test needs time to see the long timer before interrupting it.
        interrupt_timer = workflow_type == "DotDreamerWorkflow" and external != "none"
        scale = 0.001 if interrupt_timer else 0.00001
        async with await start_environment() as env:
            with patch("apps.trafficprofile.app.traffic_activity", stub_activity):
                worker = registry["trafficprofile"].worker(env.client, context)
            async with worker:
                handle = await env.client.start_workflow(
                    profile.type,
                    Input(
                        scale,
                        profile.params,
                        bytes(profile.input_bytes),
                        durable_terminal_activity=durable_terminal_activity,
                    ),
                    id=profile.type,
                    task_queue=TASK_QUEUE,
                    result_type=bytes,
                )
                if interrupt_timer:
                    # Wait until the pending timer is durable. Result polling can
                    # advance the time-skipping server past the signal's window.
                    async def wait_for_long_timer() -> None:
                        while True:
                            history = await handle.fetch_history()
                            if sum(e.event_type == TIMER for e in history.events) == 2:
                                return
                            await asyncio.sleep(0.01)

                    await asyncio.wait_for(wait_for_long_timer(), timeout=10)
                if external == "cancel":
                    await handle.cancel()
                elif external == "profile":
                    for signal in profile.external:
                        self.assertEqual(signal.kind, "signal")
                        await handle.signal(signal.name, bytes(signal.bytes))
                self.assertEqual(
                    len(await asyncio.wait_for(handle.result(), timeout=10)),
                    profile.params["result_bytes"],
                )
                return await handle.fetch_history()

    def assert_history(
        self,
        history: WorkflowHistory,
        *,
        activities: int,
        timers: tuple[int, int, int],
        versions: int,
        local_activities: int,
        signals: int,
        commands: list[str],
    ) -> None:
        counts = Counter(event.event_type for event in history.events)
        expected = {
            ACTIVITY: activities,
            EventType.EVENT_TYPE_ACTIVITY_TASK_STARTED: activities,
            EventType.EVENT_TYPE_ACTIVITY_TASK_COMPLETED: activities,
            TIMER: timers[0],
            EventType.EVENT_TYPE_TIMER_FIRED: timers[1],
            CANCEL: timers[2],
            MARKER: versions + local_activities,
            EventType.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED: signals,
            COMPLETE: 1,
            EventType.EVENT_TYPE_UPSERT_WORKFLOW_SEARCH_ATTRIBUTES: 0,
        }
        self.assertEqual({event: counts[event] for event in expected}, expected)

        # Compare command order within each workflow task that emitted commands.
        # Both actual local activities and version stand-ins have the same marker.
        command_codes = {
            MARKER: "M",
            ACTIVITY: "A",
            TIMER: "T",
            CANCEL: "C",
            COMPLETE: "F",
        }
        batches: list[str] = []
        batch = ""
        for event in history.events:
            if (
                event.event_type == EventType.EVENT_TYPE_WORKFLOW_TASK_COMPLETED
                and batch
            ):
                batches.append(batch)
                batch = ""
            if event.event_type == MARKER:
                self.assertEqual(
                    event.marker_recorded_event_attributes.marker_name,
                    "core_local_activity",
                )
            batch += command_codes.get(event.event_type, "")
        self.assertEqual([*batches, batch], commands)

    async def test_automation_processor_sample(self) -> None:
        self.assert_history(
            await self.run_sample("AutomationProcessor"),
            activities=5,
            timers=(4, 4, 0),
            versions=24,
            local_activities=14,
            signals=0,
            commands=[
                "MMMMMMT",
                "MMMMA",
                "MMMMMMMMMMA",
                "MMMMMT",
                "MT",
                "MT",
                "MA",
                "MMMMMMMA",
                "MMMA",
                "F",
            ],
        )

    async def test_dot_automation_sample(self) -> None:
        self.assert_history(
            await self.run_sample("DotAutomationWorkflow"),
            activities=5,
            timers=(2, 2, 0),
            versions=24,
            local_activities=12,
            signals=1,
            commands=[
                "MMMMMMT",
                "MMMMA",
                "MMMMMMMMMMA",
                "MMMMMT",
                "MA",
                "MMMMMMMA",
                "MMMA",
                "F",
            ],
        )

    async def test_best_case_terminal_activity_is_the_only_command_at_its_checkpoint(
        self,
    ) -> None:
        for workflow_type in ("AutomationProcessor", "DotAutomationWorkflow"):
            with self.subTest(workflow_type=workflow_type):
                history = await self.run_sample(
                    workflow_type, durable_terminal_activity=True
                )
                final_schedule = next(
                    event
                    for event in reversed(history.events)
                    if event.event_type == ACTIVITY
                )
                checkpoint = (
                    final_schedule.activity_task_scheduled_event_attributes.workflow_task_completed_event_id
                )
                self.assertEqual(
                    [
                        event.event_type
                        for event in history.events
                        if checkpoint < event.event_id <= final_schedule.event_id
                        and event.event_type
                        != EventType.EVENT_TYPE_WORKFLOW_TASK_COMPLETED
                    ],
                    [ACTIVITY],
                )

    async def test_dot_dreamer_sample(self) -> None:
        self.assert_history(
            await self.run_sample("DotDreamerWorkflow"),
            activities=1,
            timers=(2, 1, 1),
            versions=16,
            local_activities=8,
            signals=1,
            commands=["MMMMMMT", "MMMMA", "MMMMMMMMMMMMMMT", "CF"],
        )

    async def test_dot_dreamer_timer_wins_without_signal(self) -> None:
        self.assert_history(
            await self.run_sample("DotDreamerWorkflow", external="none"),
            activities=1,
            timers=(2, 2, 0),
            versions=16,
            local_activities=8,
            signals=0,
            commands=["MMMMMMT", "MMMMA", "MMMMMMMMMMMMMMT", "F"],
        )

    async def test_dot_dreamer_completes_if_canceled_during_wait(self) -> None:
        self.assert_history(
            await self.run_sample("DotDreamerWorkflow", external="cancel"),
            activities=1,
            timers=(2, 1, 1),
            versions=16,
            local_activities=8,
            signals=0,
            commands=["MMMMMMT", "MMMMA", "MMMMMMMMMMMMMMT", "CF"],
        )
