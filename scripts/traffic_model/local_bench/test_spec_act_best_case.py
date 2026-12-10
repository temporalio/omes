import asyncio
from pathlib import Path

import pytest
import spec_act_best_case as bench
from apps.trafficprofile.config import Profile
from temporalio import workflow
from temporalio.api.history.v1 import HistoryEvent
from temporalio.worker.workflow_sandbox import SandboxedWorkflowRunner


def test_all_types_selects_distinct_sandboxed_workflow_types() -> None:
    args = bench.parse_args(["--all-types", "--out", "unused"])
    cases = bench.cases(args.flora_scale, all_types=args.all_types)
    assert {case.profile.type for case in cases} == {
        "AutomationEmojiGenerationWorkflowBestCase",
        "AutomationProcessorBestCase",
        "ChatGPTAutomationFreeWorkflowBestCase",
        "ChatGPTAutomationPaidWorkflowBestCase",
        "DotAutomationWorkflowBestCase",
        "DotDreamerWorkflowBestCase",
        "FloraWorkspaceSetupWorkflowBestCase",
        "FloraWorkspaceSnapshotWorkflowBestCase",
        "OrbitRootRecoveryWorkflowBestCase",
        "OrbitVmOnDemandWorkflowBestCase",
    }

    async def load_workflow_definitions() -> set[str | None]:
        runner = SandboxedWorkflowRunner()
        definitions = [
            workflow._Definition.must_from_class(cls)
            for cls in bench.registered_workflows(args.all_types)
        ]
        for definition in definitions:
            runner.prepare_workflow(definition)
        return {definition.name for definition in definitions}

    assert asyncio.run(load_workflow_definitions()) == {
        case.profile.type for case in cases
    }
    assert {case.profile.type for case in bench.cases(args.flora_scale)} == {
        "ChatGPTAutomationPaidWorkflow",
        "FloraWorkspaceSnapshotWorkflow",
    }


def test_worker_app_registers_every_best_case_type() -> None:
    import apps.trafficprofile.app  # noqa: F401  (imports every workflow module)
    from apps.trafficprofile.api import registrations

    registered = dict(registrations)
    for cls in bench.registered_workflows(all_types=True):
        name = workflow._Definition.must_from_class(cls).name
        assert registered.get(name) is cls
    args = bench.parse_args(["--all-types", "--external-workers", "--out", "unused"]
        + [flag for arm in bench.ARMS for flag in (f"--{arm}-task-queue", f"q-{arm}")])
    assert args.all_types and args.external_workers


def test_all_types_preserves_required_messages_and_removes_injected_failures() -> None:
    cases = {case.profile.type: case for case in bench.cases(0.0025, all_types=True)}
    orbit = cases["OrbitVmOnDemandWorkflowBestCase"]
    assert [entry.name for entry in orbit.profile.external] == [
        "prepare_turn",
        "prepare_turn",
        "prepare_turn",
        "track_child_turn",
        "track_child_turn",
        "prepare_turn",
    ]
    assert orbit.profile.params["poll_retry"]["fail_attempts"] == 0
    dreamer = cases["DotDreamerWorkflowBestCase"]
    assert [entry.name for entry in dreamer.profile.external] == ["s1"]
    signal_offset = dreamer.profile.external[0].offset_ms
    assert dreamer.profile.params["startup_timer_ms"] < signal_offset
    assert signal_offset < dreamer.profile.params["long_timer_ms"]
    setup = cases["FloraWorkspaceSetupWorkflowBestCase"]
    assert setup.profile.params["activity"]["fail_attempts"] == 0
    assert setup.profile.params["activity"]["duration_ms"] == 22038
    recovery = cases["OrbitRootRecoveryWorkflowBestCase"]
    assert (
        recovery.profile.params["activity"]["heartbeat_timeout_ms"] * recovery.scale
        >= 15_000
    )


def test_supported_cases_require_positive_feature_evidence() -> None:
    case = next(
        case for case in bench.cases(0.0025, all_types=True) if case.name == "emoji"
    )
    events = [
        HistoryEvent(event_id=1, event_type=bench.E.EVENT_TYPE_WORKFLOW_TASK_COMPLETED),
        HistoryEvent(
            event_id=2,
            event_type=bench.E.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED,
            activity_task_scheduled_event_attributes={
                "activity_id": "1",
                "workflow_task_completed_event_id": 1,
            },
        ),
        HistoryEvent(
            event_id=3,
            event_type=bench.E.EVENT_TYPE_ACTIVITY_TASK_STARTED,
            activity_task_started_event_attributes={
                "scheduled_event_id": 2,
                "attempt": 1,
            },
        ),
        HistoryEvent(
            event_id=4,
            event_type=bench.E.EVENT_TYPE_ACTIVITY_TASK_COMPLETED,
            activity_task_completed_event_attributes={
                "scheduled_event_id": 2,
                "started_event_id": 3,
            },
        ),
    ]
    ordinary = bench.history_evidence(events, [("1", 1, False)])
    assert bench.check_evidence(case, "stock", ordinary) == []
    assert bench.check_evidence(case, "spec", ordinary) == [
        "no speculative Activity attempt"
    ]
    assert bench.check_evidence(case, "act", ordinary) == ["no ACT Activity result"]
    speculative = bench.history_evidence(events, [("1", 1, True)])
    assert bench.check_evidence(case, "combined", speculative) == []


@pytest.mark.parametrize("signal_id, interrupted", [(3, False), (5, True)])
def test_timer_interruption_requires_the_signal_to_arrive_during_the_wait(
    signal_id: int, interrupted: bool
) -> None:
    events = [
        HistoryEvent(event_id=1, event_type=bench.E.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED),
        HistoryEvent(
            event_id=2,
            event_type=bench.E.EVENT_TYPE_ACTIVITY_TASK_COMPLETED,
            activity_task_completed_event_attributes={"scheduled_event_id": 1},
        ),
        HistoryEvent(event_id=4, event_type=bench.E.EVENT_TYPE_TIMER_STARTED),
        HistoryEvent(
            event_id=signal_id,
            event_type=bench.E.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED,
        ),
        HistoryEvent(
            event_id=6,
            event_type=bench.E.EVENT_TYPE_TIMER_CANCELED,
            timer_canceled_event_attributes={"started_event_id": 4},
        ),
    ]
    events.sort(key=lambda event: event.event_id)
    assert (
        bench.history_evidence(events, [])["timer_canceled_after_signal"] is interrupted
    )


def test_external_worker_tls_is_resolved_per_arm(tmp_path: Path) -> None:
    cert, key = tmp_path / "cert.pem", tmp_path / "key.pem"
    spec_cert, spec_key = tmp_path / "spec-cert.pem", tmp_path / "spec-key.pem"
    for path in (cert, key, spec_cert, spec_key):
        path.write_bytes(path.name.encode())
    args = bench.parse_args(
        [
            "--out",
            str(tmp_path / "run"),
            "--external-workers",
            "--namespace",
            "default.e2e",
            "--spec-namespace",
            "spec.e2e",
            "--tls-cert-path",
            str(cert),
            "--tls-key-path",
            str(key),
            "--spec-tls-cert-path",
            str(spec_cert),
            "--spec-tls-key-path",
            str(spec_key),
            "--stock-task-queue",
            "shared-q",
            "--spec-task-queue",
            "shared-q",
            "--act-task-queue",
            "act-q",
            "--combined-task-queue",
            "combined-q",
        ]
    )
    assert args.spec_namespace == "spec.e2e"
    assert args.spec_task_queue == "shared-q"
    stock_tls = bench.arm_tls(args, "stock")
    spec_tls = bench.arm_tls(args, "spec")
    assert stock_tls is not None and stock_tls.client_cert == b"cert.pem"
    assert spec_tls is not None and spec_tls.client_cert == b"spec-cert.pem"
    assert spec_tls.client_private_key == b"spec-key.pem"


def test_external_workers_require_explicit_queues(tmp_path: Path) -> None:
    with pytest.raises(SystemExit, match="2"):
        bench.parse_args(["--out", str(tmp_path / "run"), "--external-workers"])


def test_external_arms_cannot_share_a_task_queue(
    capsys: pytest.CaptureFixture[str],
) -> None:
    with pytest.raises(SystemExit, match="2"):
        bench.parse_args(
            [
                "--out",
                "unused",
                "--external-workers",
                "--stock-task-queue",
                "shared-q",
                "--spec-task-queue",
                "shared-q",
                "--act-task-queue",
                "act-q",
                "--combined-task-queue",
                "combined-q",
            ]
        )
    assert "isolated task queue" in capsys.readouterr().err


def test_external_history_records_ordered_spec_and_act_evidence() -> None:
    kinds = bench.E
    events = [
        HistoryEvent(
            event_id=1, event_type=kinds.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED
        ),
        HistoryEvent(
            event_id=2,
            event_type=kinds.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED,
            activity_task_scheduled_event_attributes={
                "workflow_task_completed_event_id": 5,
                "activity_id": "early",
            },
        ),
        HistoryEvent(
            event_id=3,
            event_type=kinds.EVENT_TYPE_ACTIVITY_TASK_STARTED,
            activity_task_started_event_attributes={
                "scheduled_event_id": 2,
                "attempt": 1,
            },
        ),
        HistoryEvent(
            event_id=4,
            event_type=kinds.EVENT_TYPE_ACTIVITY_TASK_COMPLETED,
            activity_task_completed_event_attributes={
                "scheduled_event_id": 2,
                "started_event_id": 3,
            },
        ),
        HistoryEvent(event_id=5, event_type=kinds.EVENT_TYPE_WORKFLOW_TASK_COMPLETED),
        HistoryEvent(
            event_id=6,
            event_type=kinds.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED,
            activity_task_scheduled_event_attributes={
                "workflow_task_completed_event_id": 5,
                "activity_id": "terminal",
            },
        ),
        HistoryEvent(
            event_id=7,
            event_type=kinds.EVENT_TYPE_ACTIVITY_TASK_STARTED,
            activity_task_started_event_attributes={
                "scheduled_event_id": 6,
                "attempt": 1,
            },
        ),
        HistoryEvent(
            event_id=8,
            event_type=kinds.EVENT_TYPE_ACTIVITY_TASK_COMPLETED,
            activity_task_completed_event_attributes={
                "scheduled_event_id": 6,
                "started_event_id": 7,
            },
            workflow_progress_metadata={},
        ),
        HistoryEvent(
            event_id=9,
            event_type=kinds.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED,
            last_processed_event_id=8,
        ),
    ]
    case = bench.Case(
        "fixture", Profile(type="fixture"), 1, 2, 0, 0, durable_terminal_activity=True
    )

    external = bench.history_evidence(events, None)
    assert external["activity_attempts"] is None
    assert external["speculative_activity_attempts"] is None
    assert external["terminal_durable"] is None
    assert external["activities_completed_before_workflow_task_checkpoint"] == 1
    assert external["terminal_act_close"] is True
    assert bench.check_evidence(case, "combined", external, external_workers=True) == []
    assert bench.check_evidence(case, "act", external, external_workers=True) == [
        "activities_completed_before_workflow_task_checkpoint=1, expected 0"
    ]

    local_without_tokens = bench.history_evidence(events, [])
    assert local_without_tokens["terminal_act_close"] is False
    assert bench.check_evidence(case, "combined", local_without_tokens)


def test_traffic_schedule_uses_real_time_production_mix():
    workloads = bench.cases(0.01, all_types=True, real_time=True)
    assert {case.scale for case in workloads} == {1}
    dreamer = next(case for case in workloads if case.name == "dot-dreamer")
    assert [entry.offset_ms for entry in dreamer.profile.external] == [18_669_840]
    starts = bench.traffic_schedule(0.001, 3600, workloads)
    assert [offset for offset, _ in starts] == sorted(offset for offset, _ in starts)
    assert starts[-1][0] < 3600
    counts = {}
    for _, case in starts:
        counts[case.name] = counts.get(case.name, 0) + 1
    # About 2.15 Automations and 2.67 Flora starts per second at 0.1%.
    assert abs(len(starts) / 3600 - 4.82) < 0.01
    assert "paid-4" not in counts
    assert abs(counts["flora-74"] / 3600 - 0.974) < 0.01
    assert counts["orbit-vm-on-demand"] > 0 and counts["emoji"] > 0


def test_arms_flag_narrows_arm_table(monkeypatch):
    monkeypatch.setattr(bench, "ARMS", dict(bench.ARMS))
    args = bench.parse_args(["--arms", "spec", "--out", "x"])
    assert list(bench.ARMS) == ["spec"] and args.start_at is None
    with pytest.raises(SystemExit):
        bench.parse_args(["--arms", "nope", "--out", "x"])
