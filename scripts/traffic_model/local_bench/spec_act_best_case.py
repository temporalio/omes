"""Run the simulated paid automation and Flora snapshot in four Temporal arms."""

from __future__ import annotations

import argparse
import asyncio
import inspect
import json
import random
from collections import Counter, defaultdict
from collections.abc import Sequence
from contextlib import AsyncExitStack
from dataclasses import dataclass, replace
from datetime import timedelta
from math import ceil
from pathlib import Path
from statistics import mean
from time import monotonic
from typing import Any
from uuid import uuid4

from apps.trafficprofile.activity import traffic_activity
from apps.trafficprofile.api import SPECULATIVE_SUPPORTED, Input, result
from apps.trafficprofile.chat_gpt_automation import ChatGPTAutomationPaidWorkflow
from apps.trafficprofile.config import Profile, parse_profile
from apps.trafficprofile.flora_workspace_snapshot import FloraWorkspaceSnapshotWorkflow
from temporalio import activity
from temporalio.api.enums.v1 import EventType
from temporalio.api.history.v1 import HistoryEvent
from temporalio.api.workflowservice.v1 import (
    DescribeNamespaceRequest,
    GetSystemInfoRequest,
)
from temporalio.client import Client, WorkflowHistory
from temporalio.runtime import Runtime, TelemetryConfig
from temporalio.service import TLSConfig
from temporalio.worker import (
    ActivityInboundInterceptor,
    ExecuteActivityInput,
    Interceptor,
    Replayer,
    Worker,
)

PROFILES = (
    Path(__file__).resolve().parents[3]
    / "workers/go/apps/trafficprofile/configs/profiles"
)
WORKFLOWS = [ChatGPTAutomationPaidWorkflow, FloraWorkspaceSnapshotWorkflow]
ARMS = {
    "stock": (False, False),
    "spec": (True, False),
    "act": (False, True),
    "combined": (True, True),
}
SPECULATIVE_MAX_MS = 10_000
MAX_WORKFLOW_TASK_LEASE_DURATION = timedelta(minutes=10)
WORKFLOW_TASK_TIMEOUT = timedelta(seconds=10)
ATTEMPTS = dict[str, list[tuple[str, int, bool]]]
E = EventType


@dataclass(frozen=True)
class Case:
    name: str
    profile: Profile
    scale: float
    activities: int
    timers: int
    markers: int


def cases(flora_scale: float) -> list[Case]:
    def activity_deadlines(spec: dict[str, Any], scale: float) -> dict[str, Any]:
        # Core reserves 5s to run locally and 5s to flush each ACT result.
        # Give every arm the same headroom after scaling the fixture timeout.
        minimum = ceil(15_000 / scale)
        return {
            **spec,
            **{
                key: max(spec[key], minimum)
                for key in ("start_to_close_ms", "schedule_to_close_ms")
                if spec.get(key)
            },
        }

    def load(filename: str, scale: float) -> Profile:
        profile = parse_profile((PROFILES / f"{filename}.json").read_bytes())
        params = profile.params.copy()
        if "snapshot" in params:
            params["snapshot"] = activity_deadlines(params["snapshot"], scale)
        else:
            params["loads"] = [
                activity_deadlines(spec, scale) for spec in params["loads"]
            ]
            params["status"] = activity_deadlines(params["status"], scale)
        return replace(profile, params=params)

    return [
        Case(
            "paid-3", load("ChatGPTAutomationPaidWorkflow.sample", 0.1), 0.1, 4, 3, 14
        ),
        Case(
            "paid-4",
            load("ChatGPTAutomationPaidWorkflow.calibrated-ceiling", 0.1),
            0.1,
            5,
            4,
            15,
        ),
        Case(
            "flora-74",
            load("FloraWorkspaceSnapshotWorkflow.sample", flora_scale),
            flora_scale,
            74,
            74,
            2,
        ),
    ]


class RecordActivityAttempts(Interceptor):
    def __init__(self) -> None:
        self.attempts: ATTEMPTS = defaultdict(list)

    def intercept_activity(
        self, next: ActivityInboundInterceptor
    ) -> ActivityInboundInterceptor:
        return _RecordActivityAttempt(next, self.attempts)


class _RecordActivityAttempt(ActivityInboundInterceptor):
    def __init__(self, next: ActivityInboundInterceptor, attempts: ATTEMPTS) -> None:
        super().__init__(next)
        self.attempts = attempts

    async def execute_activity(self, input: ExecuteActivityInput) -> Any:
        info = activity.info()
        if not info.is_local and info.workflow_id is not None:
            self.attempts[info.workflow_id].append(
                (
                    info.activity_id,
                    info.attempt,
                    info.task_token.startswith(b"precommit_activity_"),
                )
            )
        return await super().execute_activity(input)


def history_evidence(
    events: Sequence[HistoryEvent], attempts: list[tuple[str, int, bool]] | None
) -> dict[str, int | float | bool | None]:
    kinds = Counter(event.event_type for event in events)
    checkpoints = {
        event.event_id
        for event in events
        if event.event_type == E.EVENT_TYPE_WORKFLOW_TASK_COMPLETED
    }
    schedules = [
        event
        for event in events
        if event.event_type == E.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED
    ]
    completed = [
        event
        for event in events
        if event.event_type == E.EVENT_TYPE_ACTIVITY_TASK_COMPLETED
    ]
    starts = {
        event.event_id: event.activity_task_started_event_attributes
        for event in events
        if event.event_type == E.EVENT_TYPE_ACTIVITY_TASK_STARTED
    }
    schedules_by_id = {event.event_id: event for event in schedules}
    first_attempt_results = results_before_checkpoint = 0
    for event in completed:
        attributes = event.activity_task_completed_event_attributes
        start = starts.get(attributes.started_event_id)
        if (
            start is not None
            and start.scheduled_event_id == attributes.scheduled_event_id
            and start.attempt == 1
        ):
            first_attempt_results += 1
        schedule = schedules_by_id[attributes.scheduled_event_id]
        checkpoint = (
            schedule.activity_task_scheduled_event_attributes.workflow_task_completed_event_id
        )
        if (
            checkpoint in checkpoints
            and schedule.event_id < event.event_id < checkpoint
        ):
            results_before_checkpoint += 1
    progress_results = {
        event.event_id
        for event in completed
        if event.HasField("workflow_progress_metadata")
    }
    timers = {
        event.event_id: event.timer_started_event_attributes.workflow_task_completed_event_id
        for event in events
        if event.event_type == E.EVENT_TYPE_TIMER_STARTED
    }
    terminal_schedule = schedules[-1]
    terminal_attributes = terminal_schedule.activity_task_scheduled_event_attributes
    terminal_completion = completed[-1]
    terminal_attempts = [
        (attempt, local)
        for activity_id, attempt, local in attempts or []
        if activity_id == terminal_attributes.activity_id
    ]
    checkpoint = terminal_attributes.workflow_task_completed_event_id
    scheduled_by_workflow_task = (
        checkpoint in checkpoints and checkpoint < terminal_schedule.event_id
    )
    scheduled_by_progress = (
        0 < terminal_schedule.last_processed_event_id < terminal_schedule.event_id
        and terminal_schedule.last_processed_event_id in progress_results
    )
    terminal_durable_schedule = (
        terminal_completion.activity_task_completed_event_attributes.scheduled_event_id
        == terminal_schedule.event_id
        and (scheduled_by_workflow_task or scheduled_by_progress)
        and terminal_schedule.event_id < terminal_completion.event_id
    )
    terminal_durable = (
        terminal_durable_schedule and terminal_attempts == [(1, False)]
        if attempts is not None
        else None
    )
    return {
        "events": len(events),
        "workflow_tasks_started": kinds[E.EVENT_TYPE_WORKFLOW_TASK_STARTED],
        "workflow_tasks_completed": len(checkpoints),
        "workflow_task_failures": kinds[E.EVENT_TYPE_WORKFLOW_TASK_FAILED]
        + kinds[E.EVENT_TYPE_WORKFLOW_TASK_TIMED_OUT],
        "activities_scheduled": len(schedules),
        "activities_completed": len(completed),
        "activity_attempts": len(attempts) if attempts is not None else None,
        "speculative_activity_attempts": sum(local for _, _, local in attempts)
        if attempts is not None
        else None,
        "activities_completed_on_first_attempt": first_attempt_results,
        "activities_completed_before_workflow_task_checkpoint": results_before_checkpoint,
        "speculative_timers_fired": sum(
            event.event_id < timers[event.timer_fired_event_attributes.started_event_id]
            for event in events
            if event.event_type == E.EVENT_TYPE_TIMER_FIRED
        ),
        "timers_started": len(timers),
        "timers_fired": kinds[E.EVENT_TYPE_TIMER_FIRED],
        "markers": kinds[E.EVENT_TYPE_MARKER_RECORDED],
        "signals": kinds[E.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED],
        "act_activity_results": len(progress_results),
        "terminal_durable": terminal_durable,
        "terminal_durable_schedule": terminal_durable_schedule,
        "terminal_act_close": (
            terminal_durable_schedule
            and (attempts is None or terminal_durable is True)
            and terminal_completion.event_id in progress_results
            and events[-1].event_type == E.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED
            and events[-1].last_processed_event_id == terminal_completion.event_id
        ),
        "duration_seconds": (
            events[-1].event_time.ToDatetime() - events[0].event_time.ToDatetime()
        ).total_seconds(),
    }


def check_evidence(
    case: Case, arm: str, row: dict[str, Any], *, external_workers: bool = False
) -> list[str]:
    spec, act = ARMS[arm]
    expected = {
        "workflow_task_failures": 0,
        "activities_scheduled": case.activities,
        "activities_completed": case.activities,
        "speculative_timers_fired": case.timers if spec else 0,
        "timers_started": case.timers + len(case.profile.external),
        "timers_fired": case.timers,
        "markers": case.markers,
        "signals": len(case.profile.external),
        "terminal_act_close": act,
    }
    if external_workers:
        expected["activities_completed_on_first_attempt"] = case.activities
        expected["activities_completed_before_workflow_task_checkpoint"] = (
            case.activities - 1 if spec else 0
        )
        expected["terminal_durable_schedule"] = True
    else:
        expected["activity_attempts"] = case.activities
        expected["speculative_activity_attempts"] = case.activities - 1 if spec else 0
        expected["terminal_durable"] = True
    if not act:
        expected["act_activity_results"] = 0
    return [
        f"{key}={row[key]}, expected {value}"
        for key, value in expected.items()
        if row[key] != value
    ]


async def check_arm_capabilities(client: Client, arm: str) -> None:
    spec, act = ARMS[arm]
    ns = await client.workflow_service.describe_namespace(
        DescribeNamespaceRequest(namespace=client.namespace)
    )
    system = await client.workflow_service.get_system_info(GetSystemInfoRequest())
    capabilities = ns.namespace_info.capabilities
    if spec and not (
        system.capabilities.workflow_commands_and_events
        and capabilities.worker_heartbeats
        and capabilities.worker_commands
    ):
        raise RuntimeError(
            f"{arm}: namespace or Server is missing ordered history or lease capabilities"
        )
    if act and not (
        system.capabilities.workflow_progress_commit
        and capabilities.workflow_progress_commit
    ):
        raise RuntimeError(
            f"{arm}: namespace or Server is missing workflow progress commits"
        )


def arm_worker(
    client: Client, arm: str, queue: str, attempts: RecordActivityAttempts
) -> Worker:
    spec, act = ARMS[arm]
    return Worker(
        client,
        task_queue=queue,
        workflows=WORKFLOWS,
        activities=[traffic_activity],
        interceptors=[attempts],
        use_workflow_task_lease=spec,
        max_workflow_task_lease_duration=MAX_WORKFLOW_TASK_LEASE_DURATION
        if spec
        else None,
        speculative_workflow_task_on_activity_completion=act,
    )


async def execute(
    client: Client,
    arm: str,
    queue: str,
    case: Case,
    index: int,
    workflow_id: str,
    out: Path,
    evidence: RecordActivityAttempts | None,
) -> tuple[dict[str, Any], WorkflowHistory | None]:
    profile = case.profile
    spec, _ = ARMS[arm]
    row: dict[str, Any] = {
        "arm": arm,
        "case": case.name,
        "index": index,
        "workflow_id": workflow_id,
        "errors": [],
    }
    payloads = random.Random(index)
    arguments = Input(
        case.scale,
        profile.params,
        payloads.randbytes(profile.input_bytes),
        speculative=spec,
        speculative_max_ms=SPECULATIVE_MAX_MS if spec else 0,
        durable_terminal_activity=True,
    )
    signal = profile.external[0] if profile.external else None
    # Include the fixture's offset-zero, no-op signal atomically in every arm.
    if signal is not None and (
        len(profile.external) != 1 or signal.offset_ms != 0 or signal.kind != "signal"
    ):
        raise ValueError(f"{case.name}: expected one offset-zero signal")
    deadline = timedelta(seconds=case.scale * profile.span_ms / 1000 + 120)
    history = None
    try:
        async with asyncio.timeout(deadline.total_seconds() + 15):
            handle = await client.start_workflow(
                profile.type,
                arguments,
                id=workflow_id,
                task_queue=queue,
                execution_timeout=deadline,
                task_timeout=WORKFLOW_TASK_TIMEOUT,
                result_type=bytes if signal is None else None,
                start_signal=signal.name if signal else None,
                start_signal_args=[payloads.randbytes(signal.bytes)] if signal else [],
            )
            actual = await handle.result()
            history = await handle.fetch_history()
            (out / f"{case.name}-{index:04d}.json").write_text(history.to_json() + "\n")
        expected = None if signal else result(profile.params["result_bytes"])
        if actual != expected:
            row["errors"].append("unexpected workflow result")
        attempts = evidence.attempts.pop(workflow_id, []) if evidence else None
        row.update(history_evidence(history.events, attempts))
        row["errors"].extend(
            check_evidence(case, arm, row, external_workers=evidence is None)
        )
    except Exception as error:
        row["errors"].append(repr(error))
    return row, history


def summarize(
    rows: list[dict[str, Any]], replay_errors: dict[str, str], *, external_workers: bool
) -> dict[str, Any]:
    report = {}
    for arm in ARMS:
        report[arm] = {}
        for case in ("paid-3", "paid-4", "flora-74"):
            subset = [row for row in rows if row["arm"] == arm and row["case"] == case]
            finished = [row for row in subset if "workflow_tasks_started" in row]
            report[arm][case] = {
                "starts_scheduled": len(subset),
                "completed": len(finished),
                "invalid_runs": sum(bool(row["errors"]) for row in subset),
                "server_workflow_tasks_per_complete": mean(
                    row["workflow_tasks_started"] for row in finished
                )
                if finished
                else None,
                "server_workflow_tasks_distribution": dict(
                    Counter(row["workflow_tasks_started"] for row in finished)
                ),
                "speculative_activity_attempts": sum(
                    row["speculative_activity_attempts"] for row in finished
                )
                if not external_workers
                else None,
                "activities_completed_before_workflow_task_checkpoint": sum(
                    row["activities_completed_before_workflow_task_checkpoint"]
                    for row in finished
                ),
                "speculative_timers_fired": sum(
                    row["speculative_timers_fired"] for row in finished
                ),
                "act_activity_results": sum(
                    row["act_activity_results"] for row in finished
                ),
                "terminal_act_closes": sum(
                    row["terminal_act_close"] for row in finished
                ),
                "mean_duration_seconds": mean(
                    row["duration_seconds"] for row in finished
                )
                if finished
                else None,
                "replay_error": replay_errors.get(f"{arm}/{case}"),
            }
    return report


def arm_tls(args: argparse.Namespace, arm: str) -> TLSConfig | None:
    cert_path = getattr(args, f"{arm}_tls_cert_path") or args.tls_cert_path
    key_path = getattr(args, f"{arm}_tls_key_path") or args.tls_key_path
    if cert_path is None:
        return None
    return TLSConfig(
        client_cert=cert_path.read_bytes(),
        client_private_key=key_path.read_bytes(),
    )


async def run(args: argparse.Namespace) -> int:
    if (
        not SPECULATIVE_SUPPORTED
        or "speculative_workflow_task_on_activity_completion"
        not in inspect.signature(Worker).parameters
    ):
        raise RuntimeError(
            "Use the Python SDK and native Core build with both speculative leases and ACT"
        )

    runtime = Runtime(
        telemetry=TelemetryConfig(), worker_heartbeat_interval=timedelta(seconds=1)
    )
    endpoints = {arm: getattr(args, arm) or args.address for arm in ARMS}
    namespaces = {
        arm: getattr(args, f"{arm}_namespace") or args.namespace for arm in ARMS
    }
    tls = {arm: arm_tls(args, arm) for arm in ARMS}
    clients = dict(
        zip(
            ARMS,
            await asyncio.gather(
                *(
                    Client.connect(
                        endpoints[arm],
                        namespace=namespaces[arm],
                        tls=tls[arm],
                        runtime=runtime,
                    )
                    for arm in ARMS
                )
            ),
        )
    )
    await asyncio.gather(*(check_arm_capabilities(clients[arm], arm) for arm in ARMS))
    workflows = cases(args.flora_scale)
    run_id = uuid4().hex[:12]
    prefixes = {arm: f"bestcase-{run_id}-{arm}" for arm in ARMS}
    queues = (
        {arm: getattr(args, f"{arm}_task_queue") for arm in ARMS}
        if args.external_workers
        else prefixes
    )
    attempts = (
        {} if args.external_workers else {arm: RecordActivityAttempts() for arm in ARMS}
    )

    args.out.mkdir(parents=True)
    for arm in ARMS:
        (args.out / arm).mkdir()
    metadata = {
        "namespace": args.namespace,
        "namespaces": namespaces,
        "endpoints": endpoints,
        "queues": queues,
        "run_id": run_id,
        "external_workers": args.external_workers,
        "duration_seconds": args.duration,
        "start_interval_seconds": args.interval,
        "flora_scale": args.flora_scale,
        "speculative_max_ms": SPECULATIVE_MAX_MS,
        "max_workflow_task_lease_duration_seconds": MAX_WORKFLOW_TASK_LEASE_DURATION.total_seconds(),
        "workflow_task_timeout_seconds": WORKFLOW_TASK_TIMEOUT.total_seconds(),
    }
    (args.out / "run.json").write_text(json.dumps(metadata, indent=2) + "\n")
    async with AsyncExitStack() as stack:
        for arm, evidence in attempts.items():
            worker = arm_worker(clients[arm], arm, queues[arm], evidence)
            await stack.enter_async_context(worker)
        if attempts:
            await asyncio.sleep(2)
        start = monotonic()
        print(
            f"Starting four arms for {args.duration}s, paired starts every {args.interval}s. Results in {args.out}",
            flush=True,
        )

        with (args.out / "records.jsonl").open("w", buffering=1) as records:

            async def execute_and_record(
                arm: str, case: Case, index: int
            ) -> tuple[dict[str, Any], WorkflowHistory | None]:
                row, history = await execute(
                    clients[arm],
                    arm,
                    queues[arm],
                    case,
                    index,
                    f"{prefixes[arm]}-{case.name}-{index}",
                    args.out / arm,
                    attempts.get(arm),
                )
                records.write(json.dumps(row) + "\n")
                return row, history if index == 0 else None

            tasks = []
            for index, offset in enumerate(range(0, args.duration, args.interval)):
                await asyncio.sleep(max(0, start + offset - monotonic()))
                tasks.extend(
                    asyncio.create_task(execute_and_record(arm, case, index))
                    for arm in ARMS
                    for case in workflows
                )
            await asyncio.sleep(max(0, start + args.duration - monotonic()))
            outcomes = await asyncio.gather(*tasks)

    replayer = Replayer(workflows=WORKFLOWS)
    replay_errors = {}
    for row, history in outcomes:
        if row["index"] != 0:
            continue
        try:
            if history is None:
                raise ValueError("sample history unavailable")
            await replayer.replay_workflow(history)
        except Exception as error:
            replay_errors[f"{row['arm']}/{row['case']}"] = repr(error)

    rows = [row for row, _ in outcomes]
    report = json.dumps(
        summarize(rows, replay_errors, external_workers=args.external_workers), indent=2
    )
    (args.out / "summary.json").write_text(report + "\n")
    print(report)
    return int(bool(replay_errors) or any(row["errors"] for row in rows))


def parse_args(argv: Sequence[str] | None = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument(
        "--address",
        default="127.0.0.1:7233",
        help="default Temporal address for all arms",
    )
    for arm in ARMS:
        parser.add_argument(f"--{arm}", help=f"Temporal address for the {arm} arm")
        parser.add_argument(f"--{arm}-namespace", help=f"Namespace for the {arm} arm")
        parser.add_argument(
            f"--{arm}-task-queue", help=f"External worker queue for {arm}"
        )
        parser.add_argument(f"--{arm}-tls-cert-path", type=Path)
        parser.add_argument(f"--{arm}-tls-key-path", type=Path)
    parser.add_argument(
        "--namespace", default="default", help="Default Temporal namespace"
    )
    parser.add_argument(
        "--tls-cert-path", type=Path, help="Default mTLS client certificate"
    )
    parser.add_argument("--tls-key-path", type=Path, help="Default mTLS client key")
    parser.add_argument(
        "--external-workers",
        action="store_true",
        help="Use prestarted workers on explicit queues",
    )
    parser.add_argument(
        "--duration",
        type=int,
        default=3600,
        help="seconds to admit paired starts before draining",
    )
    parser.add_argument(
        "--interval", type=int, default=60, help="seconds between paired starts"
    )
    parser.add_argument(
        "--flora-scale",
        type=float,
        default=0.01,
        help="Flora timing scale, minimum 0.0025 to keep timers above one second",
    )
    parser.add_argument(
        "--out",
        type=Path,
        required=True,
        help="new directory for histories and reports",
    )
    args = parser.parse_args(argv)
    if (
        args.duration <= 0
        or args.interval <= 0
        or not 0.0025 <= args.flora_scale <= 0.01
    ):
        parser.error(
            "duration and interval must be positive, and Flora scale must be between 0.0025 and 0.01"
        )
    if (args.tls_cert_path is None) != (args.tls_key_path is None):
        parser.error("--tls-cert-path and --tls-key-path must be supplied together")
    for arm in ARMS:
        if args.external_workers and not getattr(args, f"{arm}_task_queue"):
            parser.error(f"--external-workers requires --{arm}-task-queue")
        if not args.external_workers and getattr(args, f"{arm}_task_queue"):
            parser.error(f"--{arm}-task-queue requires --external-workers")
        cert_path = getattr(args, f"{arm}_tls_cert_path")
        key_path = getattr(args, f"{arm}_tls_key_path")
        if (cert_path is None) != (key_path is None):
            parser.error(
                f"--{arm}-tls-cert-path and --{arm}-tls-key-path must be supplied together"
            )
    if args.external_workers:
        targets = {
            (
                getattr(args, arm) or args.address,
                getattr(args, f"{arm}_namespace") or args.namespace,
                getattr(args, f"{arm}_task_queue"),
            )
            for arm in ARMS
        }
        if len(targets) != len(ARMS):
            parser.error("each arm requires an isolated task queue in its namespace")
    return args


def main() -> int:
    return asyncio.run(run(parse_args()))


if __name__ == "__main__":
    raise SystemExit(main())
