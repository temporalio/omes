from __future__ import annotations

from dataclasses import dataclass, field

from temporalio import workflow

with workflow.unsafe.imports_passed_through():
    from . import api
    from .api import Input, register
    from .config import ActivitySpec


@dataclass(frozen=True)
class _StartupParams:
    startup_timer_ms: int = 0
    load: ActivitySpec = field(default_factory=ActivitySpec)
    loads: int = 0


@dataclass(frozen=True)
class _AutomationParams(_StartupParams):
    long_timers_ms: list[int] = field(default_factory=list)
    jitter_ms: int = 0
    sync: ActivitySpec = field(default_factory=ActivitySpec)
    status: ActivitySpec = field(default_factory=ActivitySpec)
    dispatch: ActivitySpec = field(default_factory=ActivitySpec)
    final: ActivitySpec = field(default_factory=ActivitySpec)
    result_bytes: int = 0


async def _versions(*change_ids: str) -> None:
    for change_id in change_ids:
        await api.version(change_id)


async def _startup_and_load(scale: float, params: _StartupParams) -> None:
    await _versions("p1", "p2")
    await api.run_local_activity(scale, 0)
    await api.version("p3")
    await api.run_local_activity(scale, 0)
    await api.version("p4")
    await api.new_timer(scale, params.startup_timer_ms)

    await api.run_local_activity(scale, 0)
    await _versions("p5", "p6", "p7")
    for _ in range(params.loads):
        await api.start_activity(scale, params.load)


async def _startup_phase(scale: float, params: _AutomationParams) -> None:
    await _startup_and_load(scale, params)

    await _versions("p8", "p9")
    await api.run_local_activity(scale, 0)
    await api.version("p10")
    await api.run_local_activity(scale, 0)
    await _versions("p11", "p12", "p13", "p14", "p15")
    await api.start_activity(scale, params.sync)

    await api.version("p16")
    await api.run_local_activity(scale, 0)
    await api.version("p17")
    await api.run_local_activity(scale, 0)
    await api.version("p18")


async def _finish_markers(scale: float) -> None:
    await api.run_local_activity(scale, 0)
    await api.run_local_activity(scale, 0)
    await api.version("p24")


async def _finish_phase(
    scale: float, params: _AutomationParams, *, durable_terminal_activity: bool
) -> None:
    await api.run_local_activity(scale, 0)
    await api.start_activity(scale, params.status)

    await api.run_local_activity(scale, 0)
    await _versions("p19", "p20")
    await api.run_local_activity(scale, 0)
    await _versions("p21", "p22", "p23")
    if durable_terminal_activity:
        # A schedule-only checkpoint can anchor the final Activity's progress commit.
        await _finish_markers(scale)
    await api.start_activity(scale, params.dispatch)

    if not durable_terminal_activity:
        await _finish_markers(scale)
    await api.start_activity(
        scale, params.final, allow_speculation=not durable_terminal_activity
    )


@register("AutomationProcessor")
class AutomationProcessor:
    @workflow.run
    async def run(self, in_: Input) -> bytes:
        params = api.decode_params(in_, _AutomationParams)
        scale = in_.time_scale
        await _startup_phase(scale, params)
        for timer_ms in params.long_timers_ms:
            await api.new_timer(scale, timer_ms)
            await api.run_local_activity(scale, 0)
        await api.new_timer(scale, params.jitter_ms)
        await _finish_phase(
            scale, params, durable_terminal_activity=in_.durable_terminal_activity
        )
        return api.result(params.result_bytes)
