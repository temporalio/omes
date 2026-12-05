from __future__ import annotations

import asyncio
import json
import logging
import runpy
import tempfile
import unittest
from base64 import b64decode
from datetime import datetime, timedelta
from pathlib import Path
from typing import Any
from unittest.mock import create_autospec, patch

from temporalio.client import (
    Client,
    WorkflowExecutionDescription,
    WorkflowExecutionStatus,
    WorkflowHandle,
)
from temporalio.exceptions import WorkflowAlreadyStartedError

from apps.trafficprofile.app import app
from apps.trafficprofile.driver import Driver
from harness import ProjectExecuteContext, ProjectInitContext, ProjectRunMetadata

WORKFLOW = "AutomationEmojiGenerationWorkflow"
RECONCILE = (
    Path(__file__).resolve().parents[5] / "scripts" / "traffic_model" / "reconcile.py"
)
LOGGER = logging.getLogger(__name__)


def context(execution_id: str, iteration: int) -> ProjectExecuteContext:
    return ProjectExecuteContext(
        logger=LOGGER,
        run=ProjectRunMetadata(run_id="run", execution_id=execution_id),
        task_queue="queue",
        iteration=iteration,
    )


class DriverTests(unittest.IsolatedAsyncioTestCase):
    def setUp(self) -> None:
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.driver = Driver()
        self.records = Path(directory.name) / "nested" / "records.jsonl"
        self.config: dict[str, Any] = {
            "time_scale": 0.001,
            "records_path": str(self.records),
            "schedule": ["a", "b"],
            "profiles": {
                "a": {
                    "type": WORKFLOW,
                    "variant": "a",
                    "input_bytes": 4,
                    "run_timeout_ms": 10,
                    "params": {"result_bytes": 5},
                },
                "b": {
                    "type": WORKFLOW,
                    "variant": "b",
                    "span_ms": 100,
                    "external": [
                        {"offset_ms": 2, "kind": "update", "name": "u", "bytes": 2},
                        {
                            "offset_ms": 0,
                            "kind": "signal_with_start",
                            "name": "s",
                            "bytes": 3,
                        },
                        {"offset_ms": 1, "kind": "signal", "name": "s2"},
                    ],
                },
            },
        }
        self.client = create_autospec(Client, instance=True)
        self.run_handle = create_autospec(WorkflowHandle, instance=True)
        self.external_handle = create_autospec(WorkflowHandle, instance=True)
        self.description = create_autospec(WorkflowExecutionDescription, instance=True)
        self.description.status = WorkflowExecutionStatus.COMPLETED
        self.client.start_workflow.return_value = self.run_handle
        self.client.get_workflow_handle.return_value = self.external_handle
        self.external_handle.describe.return_value = self.description

    async def init_driver(self) -> None:
        await self.driver.init(
            self.client,
            ProjectInitContext(
                logger=LOGGER,
                run=context("e1", 0).run,
                task_queue="queue",
                config_json=json.dumps(self.config).encode(),
            ),
        )

    async def execute(self, execution_id: str, iteration: int) -> None:
        await self.driver.execute(self.client, context(execution_id, iteration))

    def load_records(self) -> list[dict[str, Any]]:
        return [
            json.loads(line)
            for line in self.records.read_text(encoding="utf-8").splitlines()
        ]

    async def test_app_wires_project_driver(self) -> None:
        assert app.project is not None and app.project.init is not None
        await app.project.init(
            self.client,
            ProjectInitContext(
                logger=LOGGER,
                run=context("wired", 0).run,
                task_queue="queue",
                config_json=json.dumps(self.config).encode(),
            ),
        )
        await app.project.execute(self.client, context("wired", 0))

        self.assertEqual(self.load_records()[0]["workflow_id"], f"wired-{WORKFLOW}-0")

    async def test_init_validates_config(self) -> None:
        for change, message in (
            ({"schedule": ["unknown"]}, "no profile"),
            ({"profiles": {"a": {"type": "unknown"}}}, "not registered"),
            ({"time_scale": 0}, "time_scale"),
        ):
            with self.subTest(message=message), patch.dict(self.config, change):
                with self.assertRaisesRegex(ValueError, message):
                    await self.init_driver()
        self.assertFalse(self.records.exists())

    async def test_schedule_start_options_and_records(self) -> None:
        await self.init_driver()
        self.assertTrue(self.records.is_file())
        await self.execute("e1", 0)
        await self.execute("e2", 0)
        self.external_handle.signal.side_effect = RuntimeError("already completed")
        await self.execute("e2", 1)

        first, second, third = self.client.start_workflow.await_args_list
        self.assertEqual(first.args[0], WORKFLOW)
        self.assertEqual(first.args[1].time_scale, 0.001)
        self.assertFalse(first.args[1].speculative)
        self.assertEqual(first.args[1].params, {"result_bytes": 5})
        self.assertEqual(len(b64decode(first.args[1].padding, validate=True)), 4)
        self.assertEqual(first.kwargs["id"], f"e1-{WORKFLOW}-0")
        self.assertEqual(second.kwargs["id"], f"e2-{WORKFLOW}-0")
        self.assertEqual(first.kwargs["task_queue"], "queue")
        self.assertEqual(first.kwargs["run_timeout"], timedelta(seconds=1))
        self.assertEqual(third.kwargs["id"], f"e2-{WORKFLOW}-1")
        self.assertEqual(third.kwargs["start_signal"], "s")
        self.assertEqual(len(third.kwargs["start_signal_args"]), 1)
        self.assertIsInstance(third.kwargs["start_signal_args"][0], bytes)
        self.assertEqual(len(third.kwargs["start_signal_args"][0]), 3)
        self.assertIsNone(third.kwargs["run_timeout"])
        self.client.get_workflow_handle.assert_called_once_with(f"e2-{WORKFLOW}-1")
        self.external_handle.signal.assert_awaited_once_with("s2", b"")
        self.external_handle.describe.assert_awaited_once()
        self.external_handle.terminate.assert_not_awaited()
        self.external_handle.execute_update.assert_awaited_once()
        update_name, update_arg = self.external_handle.execute_update.await_args.args
        self.assertEqual(update_name, "u")
        self.assertIsInstance(update_arg, bytes)
        self.assertEqual(len(update_arg), 2)
        self.assertEqual(self.run_handle.result.await_count, 3)

        parser = runpy.run_path(str(RECONCILE))
        records = parser["load_records"](self.records)
        self.assertEqual(
            [(r["call"], r["ok"], r["err"]) for r in records],
            [
                ("start", True, ""),
                ("start", True, ""),
                ("signal_with_start", True, ""),
                ("signal", False, "already completed"),
                ("update", True, ""),
            ],
        )
        self.assertEqual(
            set(records[0]),
            {"ts", "workflow_id", "type", "variant", "call", "ok", "err"},
        )
        self.assertTrue(records[0]["ts"].endswith("Z"))
        datetime.fromisoformat(records[0]["ts"].replace("Z", "+00:00"))
        self.assertEqual(records[-1]["variant"], "b")
        current = parser["for_execution"](records, "e2")
        self.assertEqual(parser["accepted_by_type"](current), {WORKFLOW: 2})

    async def test_external_error_terminates_running_workflow(self) -> None:
        await self.init_driver()
        self.external_handle.signal.side_effect = RuntimeError("unavailable")
        self.description.status = WorkflowExecutionStatus.RUNNING

        with self.assertRaisesRegex(RuntimeError, "signal s2: unavailable"):
            await self.execute("e3", 1)

        self.external_handle.describe.assert_awaited_once()
        self.external_handle.terminate.assert_awaited_once_with(
            reason="traffic driver: signal s2 failed"
        )
        self.external_handle.execute_update.assert_not_awaited()
        self.run_handle.result.assert_not_awaited()
        self.assertEqual(self.load_records()[-1]["err"], "unavailable")

    async def test_start_error_is_recorded_and_propagated(self) -> None:
        await self.init_driver()
        self.client.start_workflow.side_effect = RuntimeError("unavailable")

        with self.assertRaisesRegex(RuntimeError, "unavailable"):
            await self.execute("e1", 0)

        (record,) = self.load_records()
        self.assertEqual(
            (record["call"], record["ok"], record["err"]),
            ("start", False, "unavailable"),
        )
        self.run_handle.result.assert_not_awaited()

    async def test_plain_start_reuses_an_already_running_workflow(self) -> None:
        await self.init_driver()
        workflow_id = f"e1-{WORKFLOW}-0"
        self.client.start_workflow.side_effect = WorkflowAlreadyStartedError(
            workflow_id, WORKFLOW, run_id="existing-run"
        )
        self.client.get_workflow_handle.return_value = self.run_handle

        await self.execute("e1", 0)

        self.client.get_workflow_handle.assert_called_once_with(
            workflow_id, run_id="existing-run"
        )
        self.run_handle.result.assert_awaited_once()
        self.assertTrue(self.load_records()[0]["ok"])

    async def test_scaled_offsets_and_span_from_same_start(self) -> None:
        await self.init_driver()
        now = 0.0
        calls = []

        async def sleep(delay: float) -> None:
            nonlocal now
            now += delay

        def capture(call: str) -> Any:
            async def invoke(*args: Any) -> None:
                calls.append((call, now))

            return invoke

        self.external_handle.signal.side_effect = capture("signal")
        self.external_handle.execute_update.side_effect = capture("update")
        self.run_handle.result.side_effect = capture("result")

        with (
            patch("apps.trafficprofile.driver.monotonic", side_effect=lambda: now),
            patch("apps.trafficprofile.driver.asyncio.sleep", side_effect=sleep),
        ):
            await self.execute("e2", 1)

        self.assertEqual(
            calls, [("signal", 0.000001), ("update", 0.000002), ("result", 0.0001)]
        )

    async def test_concurrent_appends_keep_complete_lines(self) -> None:
        await self.init_driver()
        await asyncio.gather(*(self.execute("e1", 2 * i) for i in range(40)))
        records = self.load_records()
        self.assertCountEqual(
            [r["workflow_id"] for r in records],
            [f"e1-{WORKFLOW}-{2 * i}" for i in range(40)],
        )
