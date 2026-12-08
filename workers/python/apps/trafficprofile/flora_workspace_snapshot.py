from __future__ import annotations

from dataclasses import dataclass, field

from temporalio import workflow

with workflow.unsafe.imports_passed_through():
    from . import api
    from .config import ActivitySpec


@dataclass(frozen=True)
class _FloraSnapshotParams:
    cycles: int = 0
    first_timer_ms: int = 0
    timer_ms: int = 0
    snapshot: ActivitySpec = field(default_factory=ActivitySpec)


@api.register("FloraWorkspaceSnapshotWorkflow")
class FloraWorkspaceSnapshotWorkflow:
    @workflow.signal
    def schedule_snapshot(self, _payload: bytes) -> None:
        # The Go signal drain consumes arrivals without gating the timer loop.
        pass

    @workflow.run
    async def run(self, in_: api.Input) -> None:
        params = api.decode_params(in_, _FloraSnapshotParams)
        scale = in_.time_scale
        for i in range(params.cycles):
            timer_ms = params.timer_ms
            if i == 0:
                await api.version("p1")
                timer_ms = params.first_timer_ms
            await api.new_timer(scale, timer_ms)
            if i == 0:
                await api.version("p2")
            await api.start_activity(scale, params.snapshot)

        # The source trace ends with this timer pending.
        api.new_timer(scale, params.timer_ms)
