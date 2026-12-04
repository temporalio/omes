from __future__ import annotations

from temporalio import workflow

with workflow.unsafe.imports_passed_through():
    from .api import Input, register, single_activity


@register("AutomationEmojiGenerationWorkflow")
class AutomationEmojiGenerationWorkflow:
    @workflow.run
    async def run(self, in_: Input) -> bytes:
        return await single_activity(in_)
