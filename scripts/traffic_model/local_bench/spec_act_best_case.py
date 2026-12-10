"""Compare SPEC and ACT on simulated trafficprofile workloads in four Temporal arms."""

from __future__ import annotations

import argparse
import asyncio
import inspect
import json
import random
import shlex
import sys
import time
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
from spec_act_workflows import ALL_WORKFLOWS

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import model  # noqa: E402
from temporalio import activity
from temporalio.api.enums.v1 import EventType
from temporalio.api.history.v1 import HistoryEvent
from temporalio.api.workflowservice.v1 import (
    DescribeNamespaceRequest,
    GetSystemInfoRequest,
)
from temporalio.client import (
    Client,
    WorkflowExecutionStatus,
    WorkflowHandle,
    WorkflowHistory,
    WorkflowUpdateStage,
)
from temporalio.runtime import Runtime, TelemetryConfig
from temporalio.service import RPCError, TLSConfig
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
    durable_terminal_activity: bool = False
    timers_canceled: int = 0
    timers_pending: int = 0
    require_signal_interruption: bool = False
    require_act_only_progress: bool = False


def registered_workflows(all_types: bool) -> Sequence[type]:
    return ALL_WORKFLOWS if all_types else WORKFLOWS


def cases(
    flora_scale: float, *, all_types: bool = False, real_time: bool = False
) -> list[Case]:
    # Real time runs every fixture unscaled with its source timings.
    fast = 1 if real_time else 0.1
    flora_scale = 1 if real_time else flora_scale
    def activity_deadlines(spec: dict[str, Any], scale: float) -> dict[str, Any]:
        # Core reserves 5s to run locally and 5s to flush each ACT result.
        # Give every arm the same headroom after scaling the fixture timeout.
        minimum = ceil(15_000 / scale)
        timeouts = ("start_to_close_ms", "schedule_to_close_ms")
        if all_types:
            timeouts += ("heartbeat_timeout_ms",)
        return {
            **spec,
            **{key: max(spec[key], minimum) for key in timeouts if spec.get(key)},
        }

    def load(
        filename: str,
        scale: float,
        *,
        span_ms: int | None = None,
        offsets_ms: tuple[int, ...] | None = None,
        **timings: int | list[int],
    ) -> Profile:
        profile = parse_profile((PROFILES / f"{filename}.json").read_bytes())
        if real_time:
            span_ms = offsets_ms = None
            timings = {}
        # Dictionaries and the list-valued loads parameter hold ActivitySpecs.
        def prepare(spec: dict[str, Any]) -> dict[str, Any]:
            prepared = activity_deadlines(spec, scale)
            if all_types and prepared.get("fail_attempts"):
                prepared.update(fail_attempts=0, fail_mode="", fail_after_ms=0)
            return prepared

        params = {}
        for key, value in profile.params.items():
            if isinstance(value, dict):
                value = prepare(value)
            elif key == "loads" and isinstance(value, list):
                value = [prepare(spec) for spec in value]
            params[key] = value
        external = (
            profile.external
            if offsets_ms is None
            else [
                replace(entry, offset_ms=offset)
                for entry, offset in zip(profile.external, offsets_ms, strict=True)
            ]
        )
        return replace(
            profile,
            span_ms=profile.span_ms if span_ms is None else span_ms,
            external=external,
            params={**params, **timings},
        )

    selected = [
        Case(
            "paid-3",
            load("ChatGPTAutomationPaidWorkflow.sample", fast),
            fast,
            4,
            3,
            14,
            durable_terminal_activity=True,
        ),
        Case(
            "paid-4",
            load("ChatGPTAutomationPaidWorkflow.calibrated-ceiling", fast),
            fast,
            5,
            4,
            15,
            durable_terminal_activity=True,
        ),
        Case(
            "flora-74",
            load("FloraWorkspaceSnapshotWorkflow.sample", flora_scale),
            flora_scale,
            74,
            74,
            2,
            durable_terminal_activity=True,
            timers_pending=1,
        ),
    ]
    if not all_types:
        return selected

    scale = fast
    orbit_scale = 1 if real_time else 0.0025
    selected.extend(
        [
            Case(
                "emoji",
                load("AutomationEmojiGenerationWorkflow.sample", scale),
                scale,
                1,
                0,
                0,
                require_act_only_progress=True,
            ),
            Case(
                "automation-processor",
                load(
                    "AutomationProcessor.sample",
                    scale,
                    span_ms=90_000,
                    long_timers_ms=[20_000, 20_000],
                    jitter_ms=20_000,
                ),
                scale,
                5,
                4,
                38,
                durable_terminal_activity=True,
            ),
            Case(
                "free-3",
                load("ChatGPTAutomationFreeWorkflow.sample", scale),
                scale,
                4,
                3,
                14,
                durable_terminal_activity=True,
            ),
            Case(
                "dot-automation",
                load(
                    "DotAutomationWorkflow.sample",
                    scale,
                    span_ms=55_000,
                    jitter_ms=20_000,
                ),
                scale,
                5,
                2,
                36,
                durable_terminal_activity=True,
            ),
            Case(
                "dot-dreamer",
                load(
                    "DotDreamerWorkflow.sample",
                    scale,
                    span_ms=130_000,
                    startup_timer_ms=2_000,
                    # Make the interruptible wait visible before the signal arrives.
                    long_timer_ms=120_000,
                    offsets_ms=(25_000,),
                ),
                scale,
                1,
                1,
                24,
                timers_canceled=1,
                require_signal_interruption=True,
            ),
            Case(
                "flora-setup",
                load("FloraWorkspaceSetupWorkflow.sample", scale, span_ms=25_000),
                scale,
                1,
                0,
                0,
                require_act_only_progress=True,
            ),
            Case(
                "orbit-root-recovery",
                load("OrbitRootRecoveryWorkflow.sample", scale, span_ms=3_000),
                scale,
                1,
                0,
                0,
                require_act_only_progress=True,
            ),
            Case(
                "orbit-vm-on-demand",
                load(
                    "OrbitVmOnDemandWorkflow.sample",
                    orbit_scale,
                    span_ms=6_000_000,
                    lifetime_timer_ms=3_800_000,
                    idle_timer_ms=1_600_000,
                    # Give turn 2 time to cancel turn 1's poll while keeping
                    # maintenance loops shorter than their paired idle wait.
                    poll_timer_ms=320_000,
                    offsets_ms=(
                        760_000,
                        780_000,
                        2_600_000,
                        2_920_000,
                        3_200_000,
                        3_600_000,
                    ),
                ),
                orbit_scale,
                34,
                10,
                10,
                timers_canceled=7,
                timers_pending=1,
                require_act_only_progress=True,
            ),
        ]
    )
    return [
        replace(
            case, profile=replace(case.profile, type=f"{case.profile.type}BestCase")
        )
        for case in selected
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
    canceled_timers = [
        (event.timer_canceled_event_attributes.started_event_id, event.event_id)
        for event in events
        if event.event_type == E.EVENT_TYPE_TIMER_CANCELED
    ]
    signals = [
        event.event_id
        for event in events
        if event.event_type == E.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED
    ]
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
        "timers_canceled": len(canceled_timers),
        "timer_canceled_after_signal": any(
            started in timers and started < signal < canceled
            for started, canceled in canceled_timers
            for signal in signals
        ),
        "markers": kinds[E.EVENT_TYPE_MARKER_RECORDED],
        "signals": len(signals),
        "updates_accepted": kinds[E.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_ACCEPTED],
        "updates_completed": kinds[E.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_COMPLETED],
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
    signals = sum(entry.kind != "update" for entry in case.profile.external)
    updates = len(case.profile.external) - signals
    expected = {
        "workflow_task_failures": 0,
        "activities_scheduled": case.activities,
        "activities_completed": case.activities,
        "activities_completed_on_first_attempt": case.activities,
        "timers_started": case.timers + case.timers_canceled + case.timers_pending,
        "timers_fired": case.timers,
        "timers_canceled": case.timers_canceled,
        "markers": case.markers,
        "signals": signals,
        "updates_accepted": updates,
        "updates_completed": updates,
    }
    if not external_workers:
        expected["activity_attempts"] = case.activities
    if case.require_signal_interruption:
        expected["timer_canceled_after_signal"] = True
    if case.durable_terminal_activity:
        expected["speculative_timers_fired"] = case.timers if spec else 0
        expected["terminal_act_close"] = act
        if external_workers:
            expected["activities_completed_before_workflow_task_checkpoint"] = (
                case.activities - 1 if spec else 0
            )
            expected["terminal_durable_schedule"] = True
        else:
            expected["speculative_activity_attempts"] = (
                case.activities - 1 if spec else 0
            )
            expected["terminal_durable"] = True
    if not spec:
        expected["speculative_timers_fired"] = 0
        if not external_workers:
            expected["speculative_activity_attempts"] = 0
    if not act:
        expected["act_activity_results"] = 0
    errors = [
        f"{key}={row[key]}, expected {value}"
        for key, value in expected.items()
        if row[key] != value
    ]
    if (
        spec
        and not external_workers
        and not case.durable_terminal_activity
        and not row["speculative_activity_attempts"]
    ):
        errors.append("no speculative Activity attempt")
    if (
        act
        and not spec
        and case.require_act_only_progress
        and not row["act_activity_results"]
    ):
        errors.append("no ACT Activity result")
    return errors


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
    client: Client,
    arm: str,
    queue: str,
    attempts: RecordActivityAttempts,
    workflows: Sequence[type],
    lease: timedelta | None = MAX_WORKFLOW_TASK_LEASE_DURATION,
    max_cached_workflows: int = 1000,
) -> Worker:
    spec, act = ARMS[arm]
    return Worker(
        client,
        task_queue=queue,
        workflows=workflows,
        activities=[traffic_activity],
        interceptors=[attempts],
        use_workflow_task_lease=spec,
        max_workflow_task_lease_duration=lease if spec else None,
        max_cached_workflows=max_cached_workflows,
        speculative_workflow_task_on_activity_completion=act,
    )


def base_row(arm: str, case: Case, index: int, workflow_id: str) -> dict[str, Any]:
    return {
        "arm": arm,
        "case": case.name,
        "workflow_type": case.profile.type,
        "index": index,
        "workflow_id": workflow_id,
        "errors": [],
    }


async def begin(
    client: Client,
    arm: str,
    queue: str,
    case: Case,
    index: int,
    workflow_id: str,
    speculative_max_ms: int,
) -> tuple[WorkflowHandle[Any, Any], list[Any]]:
    """Start the workflow and deliver its signals and Updates at their offsets."""
    profile = case.profile
    spec, _ = ARMS[arm]
    payloads = random.Random(index)
    arguments = Input(
        case.scale,
        profile.params,
        payloads.randbytes(profile.input_bytes),
        speculative=spec,
        speculative_max_ms=speculative_max_ms if spec else 0,
        durable_terminal_activity=case.durable_terminal_activity,
    )
    external = sorted(profile.external, key=lambda entry: entry.offset_ms)
    # Deliver the offset-zero no-op signals without interrupting a leased task.
    start_signal = (
        external.pop(0)
        if external and external[0].offset_ms == 0 and external[0].kind == "signal"
        else None
    )
    result_bytes = profile.params.get("result_bytes")
    handle = await client.start_workflow(
        profile.type,
        arguments,
        id=workflow_id,
        task_queue=queue,
        execution_timeout=deadline(case),
        task_timeout=WORKFLOW_TASK_TIMEOUT,
        result_type=bytes if result_bytes is not None else None,
        start_signal=start_signal.name if start_signal else None,
        start_signal_args=[payloads.randbytes(start_signal.bytes)]
        if start_signal
        else [],
    )
    start = monotonic()
    updates = []
    for entry in external:
        await asyncio.sleep(
            max(0, start + case.scale * entry.offset_ms / 1000 - monotonic())
        )
        payload = payloads.randbytes(entry.bytes)
        if entry.kind == "update":
            # Wait for acceptance to preserve message order. A handler
            # can finish later while the main workflow processes turns.
            updates.append(
                await handle.start_update(
                    entry.name,
                    payload,
                    wait_for_stage=WorkflowUpdateStage.ACCEPTED,
                )
            )
        else:
            await handle.signal(entry.name, payload)
    return handle, updates


def deadline(case: Case) -> timedelta:
    return timedelta(seconds=case.scale * case.profile.span_ms / 1000 + 120)


async def execute(
    client: Client,
    arm: str,
    queue: str,
    case: Case,
    index: int,
    workflow_id: str,
    out: Path,
    evidence: RecordActivityAttempts | None,
    speculative_max_ms: int = SPECULATIVE_MAX_MS,
) -> tuple[dict[str, Any], WorkflowHistory | None]:
    row = base_row(arm, case, index, workflow_id)
    result_bytes = case.profile.params.get("result_bytes")
    history = None
    try:
        async with asyncio.timeout(deadline(case).total_seconds() + 15):
            handle, updates = await begin(
                client, arm, queue, case, index, workflow_id, speculative_max_ms
            )
            actual = await handle.result()
            for update in updates:
                await update.result()
            history = await handle.fetch_history()
            (out / f"{case.name}-{index:04d}.json").write_text(history.to_json() + "\n")
        expected = result(result_bytes) if result_bytes is not None else None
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


def traffic_schedule(
    scale: float, seconds: int, workloads: Sequence[Case]
) -> list[tuple[float, Case]]:
    """Start offsets for the seeded Automations and Flora production mix at this scale."""
    by_key: dict[str, Case] = {}
    for case in workloads:
        type_ = case.profile.type.removesuffix("BestCase")
        by_key.setdefault(f"{type_}.{case.profile.variant}", case)
    starts = []
    for source in ("automations-us-prod", "flora-us-prod"):
        config, info = model.configure(
            source, "measured", scale, 30, f"{seconds}s", 1, time_scale=1
        )
        rate = info["max_iterations_per_second"]
        starts += [(i / rate, by_key[key]) for i, key in enumerate(config["schedule"])]
    return sorted(starts, key=lambda start: start[0])


async def collect(
    client: Client,
    arm: str,
    started: dict[str, tuple[Case, int]],
    failures: dict[str, str],
    evidence: RecordActivityAttempts | None,
    out: Path,
) -> tuple[list[dict[str, Any]], dict[str, WorkflowHistory]]:
    """Record every started workflow's status and check each completed history."""
    samples: dict[str, WorkflowHistory] = {}
    # Describe each workflow: a visibility listing shifts while workflows close.
    limit = asyncio.Semaphore(32)

    async def one(workflow_id: str, case: Case, index: int) -> dict[str, Any]:
        row = base_row(arm, case, index, workflow_id)
        if workflow_id in failures:
            row["errors"].append(failures[workflow_id])
        async with limit:
            handle = client.get_workflow_handle(workflow_id)
            try:
                description = await handle.describe()
            except RPCError as error:
                row["errors"] = row["errors"] or [repr(error)]
                return row
            status = description.status
            row["status"] = status.name if status else None
            row["close_time"] = (
                description.close_time.timestamp() if description.close_time else None
            )
            if status == WorkflowExecutionStatus.COMPLETED:
                history = await handle.fetch_history()
                attempts = (
                    evidence.attempts.pop(workflow_id, []) if evidence else None
                )
                row.update(history_evidence(history.events, attempts))
                row["errors"].extend(
                    check_evidence(case, arm, row, external_workers=evidence is None)
                )
                if case.name not in samples:
                    samples[case.name] = history
                    (out / f"{case.name}-{index:04d}.json").write_text(
                        history.to_json() + "\n"
                    )
            # The run terminates workflows still open when the window ends.
            elif status not in (
                WorkflowExecutionStatus.RUNNING,
                WorkflowExecutionStatus.TERMINATED,
            ):
                row["errors"].append(f"closed as {row['status']}")
        return row

    rows = await asyncio.gather(
        *(one(workflow_id, case, index) for workflow_id, (case, index) in started.items())
    )
    return list(rows), samples


async def capture(command: str | None, label: str) -> None:
    if command:
        process = await asyncio.create_subprocess_exec(*shlex.split(command), label)
        if await process.wait():
            raise RuntimeError(f"capture {label} failed")


async def run_traffic(
    args: argparse.Namespace,
    clients: dict[str, Client],
    queues: dict[str, str],
    attempts: dict[str, RecordActivityAttempts],
    workloads: Sequence[Case],
) -> tuple[list[dict[str, Any]], dict[str, WorkflowHistory], dict[str, float]]:
    starts = traffic_schedule(args.traffic_scale, args.duration, workloads)
    counts: Counter[str] = Counter()
    started: dict[str, dict[str, tuple[Case, int]]] = {arm: {} for arm in ARMS}
    tasks: dict[str, asyncio.Task[Any]] = {}
    await asyncio.sleep(max(0, (args.start_at or 0) - time.time()))
    await capture(args.capture, "start")
    window = {"start_unix": time.time()}
    start = monotonic()
    print(
        f"Starting {len(starts)} paired workflows per arm over {args.duration}s. "
        f"Results in {args.out}",
        flush=True,
    )
    max_lag = 0.0
    for number, (offset, case) in enumerate(starts):
        await asyncio.sleep(max(0, start + offset - monotonic()))
        max_lag = max(max_lag, monotonic() - start - offset)
        index = counts[case.name]
        counts[case.name] += 1
        for arm in ARMS:
            workflow_id = f"{queues[arm]}-{case.name}-{index}"
            started[arm][workflow_id] = (case, index)
            tasks[workflow_id] = asyncio.create_task(
                begin(
                    clients[arm],
                    arm,
                    queues[arm],
                    case,
                    index,
                    workflow_id,
                    args.speculative_max_ms,
                )
            )
        if number % 3000 == 0:
            print(f"{offset:.0f}s: {number} started, max start lag {max_lag:.2f}s", flush=True)
    await asyncio.sleep(max(0, start + args.duration - monotonic()))
    await capture(args.capture, "end")
    window["end_unix"] = time.time()
    window["max_start_lag_seconds"] = max_lag
    # Keep collection traffic out of another arm process's end-of-window capture.
    await asyncio.sleep(30)
    for task in tasks.values():
        task.cancel()
    outcomes = await asyncio.gather(*tasks.values(), return_exceptions=True)
    failures = {
        workflow_id: repr(outcome)
        for workflow_id, outcome in zip(tasks, outcomes)
        if isinstance(outcome, BaseException)
        and not isinstance(outcome, asyncio.CancelledError)
    }
    collected = await asyncio.gather(
        *(
            collect(
                clients[arm],
                arm,
                started[arm],
                failures,
                attempts[arm],
                args.out / arm,
            )
            for arm in ARMS
        )
    )
    rows = [row for arm_rows, _ in collected for row in arm_rows]
    samples = {
        f"{arm}/{name}": history
        for arm, (_, arm_samples) in zip(ARMS, collected)
        for name, history in arm_samples.items()
    }
    return rows, samples, window


def summarize(
    rows: list[dict[str, Any]],
    replay_errors: dict[str, str],
    workloads: Sequence[Case],
    *,
    external_workers: bool,
) -> dict[str, Any]:
    report = {}
    for arm in ARMS:
        report[arm] = {}
        for case in workloads:
            subset = [
                row for row in rows if row["arm"] == arm and row["case"] == case.name
            ]
            finished = [row for row in subset if "workflow_tasks_started" in row]
            report[arm][case.name] = {
                "workflow_type": case.profile.type,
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
                "replay_error": replay_errors.get(f"{arm}/{case.name}"),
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

    # Only the lease arms need one-second worker heartbeats.
    default_runtime = Runtime(telemetry=TelemetryConfig())
    spec_runtime = Runtime(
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
                        runtime=spec_runtime if ARMS[arm][0] else default_runtime,
                    )
                    for arm in ARMS
                )
            ),
        )
    )
    await asyncio.gather(*(check_arm_capabilities(clients[arm], arm) for arm in ARMS))
    workloads = cases(
        args.flora_scale,
        all_types=args.all_types,
        real_time=args.traffic_scale is not None,
    )
    lease = (
        None
        if args.server_lease_cap
        else MAX_WORKFLOW_TASK_LEASE_DURATION
    )
    workflows = registered_workflows(args.all_types)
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
        "all_types": args.all_types,
        "cases": {
            case.name: {
                "workflow_type": case.profile.type,
                "source_variant": case.profile.variant,
                "time_scale": case.scale,
            }
            for case in workloads
        },
        "duration_seconds": args.duration,
        "start_interval_seconds": args.interval,
        "flora_scale": args.flora_scale,
        "traffic_scale": args.traffic_scale,
        "max_cached_workflows": args.max_cached_workflows,
        "speculative_max_ms": args.speculative_max_ms,
        "max_workflow_task_lease_duration_seconds": lease.total_seconds()
        if lease
        else "server cap",
        "workflow_task_timeout_seconds": WORKFLOW_TASK_TIMEOUT.total_seconds(),
    }
    (args.out / "run.json").write_text(json.dumps(metadata, indent=2) + "\n")
    async with AsyncExitStack() as stack:
        for arm, evidence in attempts.items():
            worker = arm_worker(
                clients[arm],
                arm,
                queues[arm],
                evidence,
                workflows,
                lease,
                args.max_cached_workflows,
            )
            await stack.enter_async_context(worker)
        if attempts:
            await asyncio.sleep(2)
        if args.traffic_scale is not None:
            rows, samples, window = await run_traffic(
                args, clients, queues, attempts, workloads
            )
            (args.out / "window.json").write_text(json.dumps(window, indent=2) + "\n")
            with (args.out / "records.jsonl").open("w") as records:
                records.writelines(json.dumps(row) + "\n" for row in rows)
        else:
            rows, samples = await run_interval(args, clients, queues, attempts, workloads, prefixes)

    replayer = Replayer(workflows=workflows)
    replay_errors = {}
    for arm in ARMS:
        for case in workloads:
            key = f"{arm}/{case.name}"
            # Real-time runs close only the shorter types inside the window.
            if key not in samples and args.traffic_scale is not None:
                continue
            try:
                if samples.get(key) is None:
                    raise ValueError("sample history unavailable")
                await replayer.replay_workflow(samples[key])
            except Exception as error:
                replay_errors[key] = repr(error)

    report = json.dumps(
        summarize(
            rows, replay_errors, workloads, external_workers=args.external_workers
        ),
        indent=2,
    )
    (args.out / "summary.json").write_text(report + "\n")
    print(report)
    return int(bool(replay_errors) or any(row["errors"] for row in rows))


async def run_interval(
    args: argparse.Namespace,
    clients: dict[str, Client],
    queues: dict[str, str],
    attempts: dict[str, RecordActivityAttempts],
    workloads: Sequence[Case],
    prefixes: dict[str, str],
) -> tuple[list[dict[str, Any]], dict[str, WorkflowHistory | None]]:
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
                args.speculative_max_ms,
            )
            records.write(json.dumps(row) + "\n")
            return row, history if index == 0 else None

        tasks = []
        for index, offset in enumerate(range(0, args.duration, args.interval)):
            await asyncio.sleep(max(0, start + offset - monotonic()))
            tasks.extend(
                asyncio.create_task(execute_and_record(arm, case, index))
                for arm in ARMS
                for case in workloads
            )
        await asyncio.sleep(max(0, start + args.duration - monotonic()))
        outcomes = await asyncio.gather(*tasks)
    samples = {
        f"{row['arm']}/{row['case']}": history
        for row, history in outcomes
        if row["index"] == 0
    }
    return [row for row, _ in outcomes], samples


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
        "--all-types",
        action="store_true",
        help="Run all ten trafficprofile types under BestCase workflow names",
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
        "--traffic-scale",
        type=float,
        help="Start the seeded production mix at this fraction of production "
        "traffic, with every fixture in real time (time scale 1)",
    )
    parser.add_argument(
        "--speculative-max-ms",
        type=int,
        default=SPECULATIVE_MAX_MS,
        help="Longest scaled wait that SPEC arms run speculatively",
    )
    parser.add_argument(
        "--server-lease-cap",
        action="store_true",
        help="Request the Server's maximum Workflow Task lease instead of 10 minutes",
    )
    parser.add_argument(
        "--max-cached-workflows",
        type=int,
        default=1000,
        help="Sticky cache size of each arm's local worker",
    )
    parser.add_argument(
        "--arms",
        default=",".join(ARMS),
        help="Comma-separated arms this process runs, to give each arm its own worker process",
    )
    parser.add_argument(
        "--start-at",
        type=float,
        help="Unix time at which traffic starts, to align arm processes",
    )
    parser.add_argument(
        "--capture",
        help="Command run with 'start' and 'end' at the traffic window edges",
    )
    parser.add_argument(
        "--out",
        type=Path,
        required=True,
        help="new directory for histories and reports",
    )
    args = parser.parse_args(argv)
    arms = args.arms.split(",")
    if not arms or not set(arms) <= set(ARMS):
        parser.error(f"--arms takes a subset of {','.join(ARMS)}")
    # shortcut: narrows the module-level arm table in place; pass arms explicitly if this grows.
    for arm in set(ARMS) - set(arms):
        del ARMS[arm]
    if args.all_types and args.external_workers:
        parser.error("--all-types requires the benchmark's local workers")
    if args.traffic_scale is not None and not (
        args.all_types and 0 < args.traffic_scale <= 1
    ):
        parser.error("--traffic-scale requires --all-types and a scale in (0, 1]")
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
