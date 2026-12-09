from __future__ import annotations

from dataclasses import dataclass, field

from temporalio import workflow

with workflow.unsafe.imports_passed_through():
    from . import api
    from .api import Input, register
    from .config import ActivitySpec


@dataclass(frozen=True)
class ChatGPTAutomationParams:
    startup_local_ms: int = 0
    timer_ms: int = 0
    loads: list[ActivitySpec] = field(default_factory=list)
    status: ActivitySpec = field(default_factory=ActivitySpec)
    result_bytes: int = 0


@register("ChatGPTAutomationPaidWorkflow")
class ChatGPTAutomationPaidWorkflow:
    @workflow.run
    async def run(self, in_: Input) -> bytes:
        return await _chat_gpt_automation(in_)


@register("ChatGPTAutomationFreeWorkflow")
class ChatGPTAutomationFreeWorkflow:
    @workflow.run
    async def run(self, in_: Input) -> bytes:
        return await _chat_gpt_automation(in_)


async def _chat_gpt_automation(in_: Input) -> bytes:
    params = api.decode_params(in_, ChatGPTAutomationParams)
    scale = in_.time_scale

    await api.version("p1")
    await api.version("p2")
    await api.run_local_activity(scale, params.startup_local_ms)
    await api.version("p3")
    await api.run_local_activity(scale, params.startup_local_ms)
    await api.version("p4")

    for i, load in enumerate(params.loads):
        if i == 1:
            await api.version("p8")
        await api.new_timer(scale, params.timer_ms)
        await api.run_local_activity(scale, 0)
        if i == 0:
            await api.version("p5")
            await api.version("p6")
            await api.version("p7")
        if in_.durable_terminal_activity and i == len(params.loads) - 1:
            # The simulated patch marker uses a Local Activity. Put it in the
            # prefix so the terminal Activity is the checkpoint's only command.
            await api.version("p9")
        await api.start_activity(scale, load)

    if not in_.durable_terminal_activity or not params.loads:
        await api.version("p9")
    await api.start_activity(
        scale, params.status, allow_speculation=not in_.durable_terminal_activity
    )
    return api.result(params.result_bytes)
