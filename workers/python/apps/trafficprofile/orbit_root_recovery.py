from __future__ import annotations

from temporalio import workflow

with workflow.unsafe.imports_passed_through():
    from . import api
    from .api import Input, register


@register("OrbitRootRecoveryWorkflow")
class OrbitRootRecoveryWorkflow:
    @workflow.run
    async def run(self, in_: Input) -> bytes:
        return await api.single_activity(in_)
