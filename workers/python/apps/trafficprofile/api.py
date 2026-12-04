from __future__ import annotations

import asyncio
from base64 import b64encode
from collections.abc import Callable
from dataclasses import dataclass, field, replace
from datetime import timedelta
from hashlib import shake_256
from typing import Any, TypedDict, TypeVar

from temporalio import workflow
from temporalio.common import RetryPolicy
from temporalio.converter import value_to_type
from temporalio.exceptions import ApplicationError

from .config import ActivitySpec

ACTIVITY_NAME = "traffic_activity"
DEFAULT_ACTIVITY_TIMEOUT = timedelta(minutes=10)
_ONE_SECOND = timedelta(seconds=1)
_ONE_MILLISECOND = timedelta(milliseconds=1)

_T = TypeVar("_T")
registrations: list[tuple[str, type]] = []


@dataclass(frozen=True)
class Input:
    """Workflow input. Padding is serialized as base64 to match Go's JSON shape."""

    time_scale: float
    params: dict[str, Any]
    padding: str | bytes = ""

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


def activity_options(scale: float, spec: ActivitySpec) -> ActivityOptions:
    start_to_close = scaled_deadline(spec.start_to_close_ms, scale) or None
    schedule_to_close = scaled_deadline(spec.schedule_to_close_ms, scale) or None
    if start_to_close is None and schedule_to_close is None:
        start_to_close = DEFAULT_ACTIVITY_TIMEOUT

    return {
        "start_to_close_timeout": start_to_close,
        "schedule_to_close_timeout": schedule_to_close,
        "heartbeat_timeout": scaled_floor_1s(spec.heartbeat_timeout_ms, scale) or None,
        "retry_policy": RetryPolicy(
            initial_interval=scaled_floor_1s(spec.retry_initial_ms, scale)
            or _ONE_SECOND,
            backoff_coefficient=spec.retry_backoff or 2.0,
            maximum_interval=scaled_floor_1s(spec.retry_max_interval_ms, scale) or None,
            maximum_attempts=spec.retry_max_attempts,
        ),
    }


def _scaled_ms(ms: int, scale: float) -> int:
    return int(scaled(ms, scale) / _ONE_MILLISECOND)


def start_activity(scale: float, spec: ActivitySpec) -> workflow.ActivityHandle[bytes]:
    scaled_spec = replace(
        spec,
        duration_ms=_scaled_ms(spec.duration_ms, scale),
        fail_after_ms=_scaled_ms(spec.fail_after_ms, scale),
        heartbeat_interval_ms=_scaled_ms(spec.heartbeat_interval_ms, scale),
    )
    padding = workflow.random().randbytes(spec.input_bytes)
    return workflow.start_activity(
        ACTIVITY_NAME,
        args=[scaled_spec, padding],
        result_type=bytes,
        **activity_options(scale, spec),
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
    def __init__(self, delay: float) -> None:
        super().__init__()
        # The workflow event loop issues the durable timer command immediately.
        self._timer = self.get_loop().call_later(delay, self.set_result, None)

    def cancel(self, msg: Any = None) -> bool:
        if not super().cancel(msg):
            return False
        self._timer.cancel()
        return True


def new_timer(scale: float, ms: int) -> asyncio.Future[None]:
    delay = scaled(ms, scale)
    if ms > 0:
        delay = max(delay, _ONE_MILLISECOND)
    if delay > timedelta():
        return _TimerFuture(delay.total_seconds())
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
