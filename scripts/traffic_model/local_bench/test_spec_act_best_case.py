from pathlib import Path

import pytest
import spec_act_best_case as bench
from apps.trafficprofile.config import Profile
from temporalio.api.history.v1 import HistoryEvent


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
    case = bench.Case("fixture", Profile(type="fixture"), 1, 2, 0, 0)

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
