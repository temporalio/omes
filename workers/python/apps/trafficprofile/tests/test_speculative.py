import asyncio
import contextvars
import inspect
import json
import logging
import os
import unittest
from datetime import timedelta
from pathlib import Path
from typing import Any
from unittest.mock import Mock, patch

import pytest
from apps.trafficprofile import api
from apps.trafficprofile import app as trafficprofile_app
from apps.trafficprofile.api import (
    ActivitySpec,
    Input,
    SingleActivityParams,
    decode_params,
    new_timer,
    start_activity,
)
from apps.trafficprofile.app import build_worker, lease_kwargs
from apps.trafficprofile.config import parse_config
from apps.trafficprofile.driver import Driver
from harness import ProjectInitContext, ProjectRunMetadata, WorkerContext
from temporalio.client import Client
from temporalio.worker._workflow_instance import _TimerOptionsCtxVar


def _capture_start_activity(
    speculative: bool | None,
    max_ms: int = 0,
    *,
    activity_kwargs: dict[str, Any] | None = None,
    **spec: Any,
) -> dict[str, Any]:
    def run() -> dict[str, Any]:
        if speculative is not None:
            decode_params(
                Input(1, {}, speculative=speculative, speculative_max_ms=max_ms),
                SingleActivityParams,
            )
        with (
            patch("temporalio.workflow.start_activity") as start,
            patch("temporalio.workflow.random"),
        ):
            start_activity(1, ActivitySpec(**spec), **(activity_kwargs or {}))
        return dict(start.call_args.kwargs)

    # decode_params sets a context var; keep it out of the other tests.
    return contextvars.copy_context().run(run)


def _start_activity_flag(
    speculative: bool | None, max_ms: int = 0, **spec: Any
) -> bool:
    return (
        _capture_start_activity(speculative, max_ms, **spec).get(
            "try_execute_locally", False
        )
        is True
    )


def test_start_activity_omits_flag_when_not_speculating() -> None:
    assert "try_execute_locally" not in _capture_start_activity(speculative=False)


def test_activity_can_force_durable_scheduling_in_a_speculative_workflow() -> None:
    captured = _capture_start_activity(
        speculative=True, activity_kwargs={"allow_speculation": False}
    )
    assert "try_execute_locally" not in captured


class SpeculativeActivityTests(unittest.TestCase):
    def test_activities_are_not_speculative_by_default(self) -> None:
        self.assertFalse(_start_activity_flag(None))
        self.assertFalse(_start_activity_flag(False))

    @pytest.mark.skipif(not api.SPECULATIVE_SUPPORTED, reason="needs SDK branch")
    def test_speculative_input_marks_activities(self) -> None:
        self.assertTrue(_start_activity_flag(True))
        self.assertTrue(_start_activity_flag(True, max_ms=0, duration_ms=10**9))

    @pytest.mark.skipif(not api.SPECULATIVE_SUPPORTED, reason="needs SDK branch")
    def test_only_short_activities_are_speculative_under_a_limit(self) -> None:
        self.assertTrue(_start_activity_flag(True, max_ms=5_000, duration_ms=5_000))
        self.assertFalse(_start_activity_flag(True, max_ms=5_000, duration_ms=5_001))

    @pytest.mark.skipif(not api.SPECULATIVE_SUPPORTED, reason="needs SDK branch")
    def test_failing_attempts_count_toward_the_limit(self) -> None:
        # Root Recovery: a 0.4 s activity whose first attempt fails after 26 min.
        self.assertFalse(
            _start_activity_flag(
                True, 600_000, duration_ms=419, fail_attempts=1, fail_after_ms=1_572_870
            )
        )
        # Setup: 22 s plus one attempt that waits out a 5 min heartbeat timeout.
        self.assertTrue(
            _start_activity_flag(
                True,
                600_000,
                duration_ms=22_038,
                fail_attempts=1,
                fail_mode="heartbeat_timeout",
                fail_after_ms=10**9,
                heartbeat_timeout_ms=300_000,
            )
        )

    def test_config_switch_defaults_off(self) -> None:
        base = '"time_scale": 1, "records_path": "r", "schedule": ["e"], "profiles": {"e": {"type": "AutomationEmojiGenerationWorkflow"}}'
        self.assertFalse(parse_config("{" + base + "}").speculative)
        config = parse_config(
            "{" + base + ', "speculative": true, "speculative_max_ms": 5000}'
        )
        self.assertTrue(config.speculative)
        self.assertEqual(config.speculative_max_ms, 5_000)


async def _make_timer(
    speculative: bool,
    max_ms: int = 0,
    timer_ms: int = 100,
    *,
    allow_speculation: bool = True,
) -> bool:
    decode_params(
        Input(1, {}, speculative=speculative, speculative_max_ms=max_ms),
        SingleActivityParams,
    )
    seen = []
    loop = asyncio.get_running_loop()
    initial_options = _TimerOptionsCtxVar.get()
    with patch.object(
        loop,
        "call_later",
        side_effect=lambda *_: seen.append(_TimerOptionsCtxVar.get()),
    ):
        new_timer(1, timer_ms, allow_speculation=allow_speculation)
    assert _TimerOptionsCtxVar.get() is initial_options
    (options,) = seen
    return getattr(options, "try_execute_locally", False) is True


def test_timer_skips_options_when_not_speculating(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    def reject_options(**_kwargs: Any) -> None:
        raise TypeError("stock timer options reject try_execute_locally")

    monkeypatch.setattr(api, "_TimerOptions", reject_options)
    assert not asyncio.run(_make_timer(speculative=False))


class SpeculativeTimerTests(unittest.IsolatedAsyncioTestCase):
    @pytest.mark.skipif(not api.SPECULATIVE_SUPPORTED, reason="needs SDK branch")
    async def test_timers_follow_the_input_flag(self) -> None:
        self.assertFalse(await _make_timer(False))
        self.assertTrue(await _make_timer(True))
        self.assertTrue(await _make_timer(True, max_ms=5_000, timer_ms=5_000))
        self.assertFalse(await _make_timer(True, max_ms=5_000, timer_ms=3_600_000))

    async def test_timer_can_force_durable_scheduling(self) -> None:
        self.assertFalse(await _make_timer(True, allow_speculation=False))


def test_driver_rejects_speculative_on_stock_sdk(
    monkeypatch: pytest.MonkeyPatch, tmp_path: Path
) -> None:
    monkeypatch.setattr(api, "SPECULATIVE_SUPPORTED", False)
    records_path = tmp_path / "records.jsonl"
    context = ProjectInitContext(
        logger=logging.getLogger(__name__),
        run=ProjectRunMetadata(run_id="run", execution_id="execution"),
        task_queue="queue",
        config_json=json.dumps(
            {
                "time_scale": 1,
                "records_path": str(records_path),
                "schedule": ["e"],
                "profiles": {"e": {"type": "AutomationEmojiGenerationWorkflow"}},
                "speculative": True,
            }
        ).encode(),
    )
    with pytest.raises(ValueError, match="speculative-execution"):
        asyncio.run(Driver().init(Mock(spec=Client), context))
    assert not records_path.exists()


@pytest.mark.parametrize(
    ("act", "worker_kwargs", "enabled"),
    [
        ("", {}, False),
        ("", {"speculative_workflow_task_on_activity_completion": True}, True),
        ("0", {"speculative_workflow_task_on_activity_completion": True}, False),
        ("1", {}, True),
    ],
)
def test_worker_logs_resolved_config(
    monkeypatch: pytest.MonkeyPatch,
    capsys: pytest.CaptureFixture[str],
    act: str,
    worker_kwargs: dict[str, bool],
    enabled: bool,
) -> None:
    if (
        enabled
        and "speculative_workflow_task_on_activity_completion"
        not in inspect.signature(trafficprofile_app.Worker).parameters
    ):
        pytest.skip("requires the ACT SDK")
    monkeypatch.setenv("TRAFFICPROFILE_ACT", act)
    monkeypatch.setenv("TRAFFICPROFILE_WFT_SLOTS", "8000")
    monkeypatch.delenv("TRAFFICPROFILE_WFT_LEASE", raising=False)
    context = WorkerContext(
        logger=logging.getLogger(__name__),
        task_queue="queue",
        err_on_unimplemented=False,
        worker_kwargs=worker_kwargs,
    )

    async def make_worker() -> None:
        client = await Client.connect("unused:1", lazy=True)
        bridge_client = Mock(
            _runtime=None, config=client.service_client.config, _bridge_client=object()
        )
        with (
            patch(
                "temporalio.worker._worker._extract_bridge_client_for_worker",
                return_value=bridge_client,
            ),
            patch("temporalio.bridge.worker.Worker.create"),
        ):
            build_worker(client, context)

    asyncio.run(make_worker())

    prefix = "trafficprofile worker config: "
    (line,) = (
        line for line in capsys.readouterr().out.splitlines() if line.startswith(prefix)
    )
    config = json.loads(line.removeprefix(prefix))
    assert config["max_cached_workflows"] == 8000
    assert config["max_concurrent_workflow_tasks"] == 8000
    assert (
        config.get("speculative_workflow_task_on_activity_completion", False) == enabled
    )


def test_worker_rejects_act_on_unsupported_sdk(monkeypatch: pytest.MonkeyPatch) -> None:
    class WorkerWithoutAct:
        pass

    monkeypatch.setenv("TRAFFICPROFILE_ACT", "1")
    monkeypatch.setattr(trafficprofile_app, "Worker", WorkerWithoutAct)
    context = WorkerContext(
        logger=logging.getLogger(__name__),
        task_queue="queue",
        err_on_unimplemented=False,
        worker_kwargs={},
    )

    async def make_worker() -> None:
        client = await Client.connect("unused:1", lazy=True)
        with pytest.raises(ValueError, match="TRAFFICPROFILE_ACT.*SDK"):
            build_worker(client, context)

    asyncio.run(make_worker())


class LeaseTests(unittest.TestCase):
    def test_lease_settings_from_environment(self) -> None:
        for value, expected in (
            (None, {}),
            ("", {}),
            (
                "10",
                {
                    "use_workflow_task_lease": True,
                    "max_workflow_task_lease_duration": timedelta(seconds=10),
                },
            ),
            (
                "0",
                {
                    "use_workflow_task_lease": True,
                    "max_workflow_task_lease_duration": None,
                },
            ),
        ):
            env = {} if value is None else {"TRAFFICPROFILE_WFT_LEASE": value}
            with patch.dict(os.environ, env, clear=True):
                self.assertEqual(lease_kwargs(), expected)
        with patch.dict(os.environ, {"TRAFFICPROFILE_WFT_SLOTS": "8000"}, clear=True):
            self.assertEqual(
                lease_kwargs(),
                {"max_concurrent_workflow_tasks": 8000, "max_cached_workflows": 8000},
            )
