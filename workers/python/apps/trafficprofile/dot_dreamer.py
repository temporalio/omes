from __future__ import annotations

import asyncio
from dataclasses import dataclass

from temporalio import workflow

from .automation_processor import _startup_and_load, _StartupParams, _versions

with workflow.unsafe.imports_passed_through():
    from . import api
    from .api import Input, register


@dataclass(frozen=True)
class _DreamerParams(_StartupParams):
    long_timer_ms: int = 0
    result_bytes: int = 0


@register("DotDreamerWorkflow")
class DotDreamerWorkflow:
    def __init__(self) -> None:
        self._signaled = False

    @workflow.signal(name="s1")
    def interrupt_wait(self, _payload: bytes) -> None:
        self._signaled = True

    @workflow.run
    async def run(self, in_: Input) -> bytes:
        params = api.decode_params(in_, _DreamerParams)
        scale = in_.time_scale
        await _startup_and_load(scale, params)

        await _versions("p8", "p9")
        await api.run_local_activity(scale, 0)
        await api.version("p10")
        await api.run_local_activity(scale, 0)
        await _versions("p11", "p12", "p13")
        await api.run_local_activity(scale, 0)
        await api.version("p14")
        await api.run_local_activity(scale, 0)
        await api.version("p15")
        await api.run_local_activity(scale, 0)
        await api.version("p16")

        timer = api.new_timer(scale, params.long_timer_ms)
        try:
            await workflow.wait_condition(lambda: self._signaled or timer.done())
        except asyncio.CancelledError:
            # Go's selector can resolve through a canceled timer, whose error is ignored.
            pass
        finally:
            timer.cancel()
        return api.result(params.result_bytes)
