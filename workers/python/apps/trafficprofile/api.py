from __future__ import annotations

import asyncio
import inspect
import os
from base64 import b64encode
from collections.abc import Callable
from contextvars import ContextVar
from dataclasses import dataclass, field, replace
from datetime import timedelta
from hashlib import shake_256
from typing import Any, TypedDict, TypeVar

from temporalio import workflow
from temporalio.common import RetryPolicy
from temporalio.converter import value_to_type
from temporalio.exceptions import ApplicationError
from temporalio.worker._workflow_instance import (
    _TimerOptions,
    _TimerOptionsCtxVar,
    _WorkflowBeingEvictedError,
)

from .config import ActivitySpec

ACTIVITY_NAME = "traffic_activity"
DEFAULT_ACTIVITY_TIMEOUT = timedelta(minutes=10)
SPECULATIVE_SUPPORTED = (
    "try_execute_locally" in inspect.signature(workflow.start_activity).parameters
)
_ONE_SECOND = timedelta(seconds=1)
_ONE_MILLISECOND = timedelta(milliseconds=1)

_T = TypeVar("_T")
registrations: list[tuple[str, type]] = []
# Longest wait to run speculatively, None = off. Set from Input by decode_params; every activity and
# timer is started from the run coroutine.
_speculative: ContextVar[timedelta | None] = ContextVar(
    "trafficprofile_speculative", default=None
)


@dataclass(frozen=True)
class Input:
    """Workflow input. Padding is serialized as base64 to match Go's JSON shape."""

    time_scale: float
    params: dict[str, Any]
    padding: str | bytes = ""
    # Mark remote activities and timers try_execute_locally (sdk-python klassenq/speculative-execution).
    speculative: bool = False
    # With speculative: only waits up to this long (scaled ms) are speculative; 0 = no limit.
    speculative_max_ms: int = 0
    # Benchmark the paid automation and Flora snapshot with a server-scheduled final Activity.
    durable_terminal_activity: bool = False

    def __post_init__(self) -> None:
        if isinstance(self.padding, bytes):
            object.__setattr__(self, "padding", b64encode(self.padding).decode("ascii"))


def register(name: str) -> Callable[[type[_T]], type[_T]]:
    """Define and register a workflow under its source type name."""

    def decorate(cls: type[_T]) -> type[_T]:
        defined = workflow.defn(name=name)(cls)
        if not workflow.unsafe.in_sandbox():
            registrations.append((name, defined))
        return defined

    return decorate


def decode_params(in_: Input, params_type: type[_T]) -> _T:
    limit = timedelta(milliseconds=in_.speculative_max_ms) or timedelta.max
    _speculative.set(limit if in_.speculative else None)
    try:
        params: _T = value_to_type(params_type, in_.params)
        return params
    except TypeError as error:
        raise ApplicationError(
            "invalid workflow parameters", type="InvalidParams"
        ) from error


def scaled(ms: int, scale: float) -> timedelta:
    # Truncate at the precision supported by the SDK's timedelta arguments.
    return timedelta(microseconds=int(float(ms) * scale * 1_000))


def scaled_floor_1s(ms: int, scale: float) -> timedelta:
    if ms <= 0:
        return timedelta()
    return max(scaled(ms, scale), _ONE_SECOND)


def scaled_deadline(ms: int, scale: float) -> timedelta:
    if ms <= 0:
        return timedelta()
    return max(scaled(ms, scale), timedelta(milliseconds=min(ms, 10_000)))


class ActivityOptions(TypedDict):
    start_to_close_timeout: timedelta | None
    schedule_to_close_timeout: timedelta | None
    heartbeat_timeout: timedelta | None
    retry_policy: RetryPolicy


class _SpeculativeActivityOptions(TypedDict, total=False):
    try_execute_locally: bool


def activity_options(scale: float, spec: ActivitySpec) -> ActivityOptions:
    start_to_close = scaled_deadline(spec.start_to_close_ms, scale) or None
    schedule_to_close = scaled_deadline(spec.schedule_to_close_ms, scale) or None
    if start_to_close is None and schedule_to_close is None:
        start_to_close = DEFAULT_ACTIVITY_TIMEOUT

    attempts = spec.retry_max_attempts
    if attempts > 0:
        # The benchmark sets the same override on every worker that can replay these workflows.
        with workflow.unsafe.sandbox_unrestricted():
            minimum = os.environ.get("TRAFFICPROFILE_MIN_ATTEMPTS", "")
        try:
            attempts = max(attempts, int(minimum)) if minimum else attempts
        except ValueError:
            pass

    return {
        "start_to_close_timeout": start_to_close,
        "schedule_to_close_timeout": schedule_to_close,
        "heartbeat_timeout": scaled_floor_1s(spec.heartbeat_timeout_ms, scale) or None,
        "retry_policy": RetryPolicy(
            initial_interval=scaled_floor_1s(spec.retry_initial_ms, scale)
            or _ONE_SECOND,
            backoff_coefficient=spec.retry_backoff or 2.0,
            maximum_interval=scaled_floor_1s(spec.retry_max_interval_ms, scale) or None,
            maximum_attempts=attempts,
        ),
    }


def _speculate(wait: timedelta) -> bool:
    limit = _speculative.get()
    return limit is not None and wait <= limit


def _activity_wait(scale: float, spec: ActivitySpec) -> timedelta:
    # Failing attempts run fail_after_ms, or until the heartbeat timeout, before the one that succeeds.
    fail_ms = (
        spec.heartbeat_timeout_ms
        if spec.fail_mode == "heartbeat_timeout"
        else spec.fail_after_ms
    )
    return scaled(spec.duration_ms + spec.fail_attempts * fail_ms, scale)


def _scaled_ms(ms: int, scale: float) -> int:
    return int(scaled(ms, scale) / _ONE_MILLISECOND)


def start_activity(
    scale: float, spec: ActivitySpec, *, allow_speculation: bool = True
) -> workflow.ActivityHandle[bytes]:
    scaled_spec = replace(
        spec,
        duration_ms=_scaled_ms(spec.duration_ms, scale),
        fail_after_ms=_scaled_ms(spec.fail_after_ms, scale),
        heartbeat_interval_ms=_scaled_ms(spec.heartbeat_interval_ms, scale),
    )
    padding = workflow.random().randbytes(spec.input_bytes)
    speculative_options: _SpeculativeActivityOptions = {}
    if allow_speculation and _speculate(_activity_wait(scale, spec)):
        speculative_options["try_execute_locally"] = True
    return workflow.start_activity(
        ACTIVITY_NAME,
        args=[scaled_spec, padding],
        result_type=bytes,
        **activity_options(scale, spec),
        **speculative_options,
    )


async def run_local_activity(scale: float, duration_ms: int) -> None:
    spec = ActivitySpec(duration_ms=_scaled_ms(duration_ms, scale))
    await workflow.execute_local_activity(
        ACTIVITY_NAME,
        args=[spec, b""],
        result_type=bytes,
        start_to_close_timeout=DEFAULT_ACTIVITY_TIMEOUT,
        retry_policy=RetryPolicy(maximum_attempts=1),
    )


class _TimerFuture(asyncio.Future[None]):
    def __init__(self, delay: float, *, allow_speculation: bool) -> None:
        super().__init__()
        # The workflow event loop issues the durable timer command immediately.
        # shortcut: workflow.sleep(try_execute_locally=) is the only public route and would issue the
        # command one loop turn later, reordering commands; the SDK's private timer-options context
        # var keeps the order. Switch if the SDK exposes timer options on call_later.
        token = (
            _TimerOptionsCtxVar.set(_TimerOptions(try_execute_locally=True))
            if allow_speculation and _speculate(timedelta(seconds=delay))
            else None
        )
        try:
            self._timer = self.get_loop().call_later(delay, self.set_result, None)
        finally:
            if token is not None:
                _TimerOptionsCtxVar.reset(token)

    def cancel(self, msg: Any = None) -> bool:
        if not super().cancel(msg):
            return False
        try:
            self._timer.cancel()
        except _WorkflowBeingEvictedError:
            # Eviction cancels this future from Task.cancel inside the SDK's cancel-everything loop;
            # letting this escape aborts that loop, so the eviction never completes and the slot leaks.
            pass
        return True


def new_timer(
    scale: float, ms: int, *, allow_speculation: bool = True
) -> asyncio.Future[None]:
    delay = scaled(ms, scale)
    if ms > 0:
        delay = max(delay, _ONE_MILLISECOND)
    if delay > timedelta():
        return _TimerFuture(delay.total_seconds(), allow_speculation=allow_speculation)
    ready = asyncio.get_running_loop().create_future()
    ready.set_result(None)
    return ready


async def version(change_id: str) -> None:
    # One marker per patch, as in the source. workflow.patched() would also upsert TemporalChangeVersion
    # (sdk-core flag UpsertSearchAttributeOnPatch, no opt-out); the source histories have no upserts, and
    # each is an extra event plus a visibility write. A zero-length local activity records the marker alone.
    del change_id
    await run_local_activity(1, 0)


def result(n: int) -> bytes:
    return shake_256(b"trafficprofile result seed 1").digest(n)


@dataclass(frozen=True)
class SingleActivityParams:
    activity: ActivitySpec = field(default_factory=ActivitySpec)
    result_bytes: int = 0


async def single_activity(in_: Input) -> bytes:
    params = decode_params(in_, SingleActivityParams)
    await start_activity(in_.time_scale, params.activity)
    return result(params.result_bytes)
