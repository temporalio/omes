from __future__ import annotations

from temporalio import workflow

from .automation_processor import _AutomationParams, _finish_phase, _startup_phase

with workflow.unsafe.imports_passed_through():
    from . import api
    from .api import Input, register


@register("DotAutomationWorkflow")
class DotAutomationWorkflow:
    @workflow.signal(name="s1")
    def discard_signal(self, _payload: bytes) -> None:
        pass

    @workflow.run
    async def run(self, in_: Input) -> bytes:
        params = api.decode_params(in_, _AutomationParams)
        scale = in_.time_scale
        await _startup_phase(scale, params)
        await api.new_timer(scale, params.jitter_ms)
        await _finish_phase(
            scale, params, durable_terminal_activity=in_.durable_terminal_activity
        )
        return api.result(params.result_bytes)
