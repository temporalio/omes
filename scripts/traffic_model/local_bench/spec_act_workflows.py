"""Benchmark-only Workflow Types. Keep the source Workflow bodies and handlers."""

from apps.trafficprofile.automation_processor import AutomationProcessor
from apps.trafficprofile.chat_gpt_automation import (
    ChatGPTAutomationFreeWorkflow,
    ChatGPTAutomationPaidWorkflow,
)
from apps.trafficprofile.dot_automation import DotAutomationWorkflow
from apps.trafficprofile.dot_dreamer import DotDreamerWorkflow
from apps.trafficprofile.emoji import AutomationEmojiGenerationWorkflow
from apps.trafficprofile.flora_workspace_setup import FloraWorkspaceSetupWorkflow
from apps.trafficprofile.flora_workspace_snapshot import FloraWorkspaceSnapshotWorkflow
from apps.trafficprofile.orbit_root_recovery import OrbitRootRecoveryWorkflow
from apps.trafficprofile.orbit_vm_on_demand import OrbitVmOnDemandWorkflow
from temporalio import workflow

with workflow.unsafe.imports_passed_through():
    from apps.trafficprofile.api import Input


# The SDK inherits message handlers, but requires @workflow.run on each definition.
@workflow.defn
class AutomationEmojiGenerationWorkflowBestCase(AutomationEmojiGenerationWorkflow):
    @workflow.run
    async def run(self, in_: Input) -> bytes:
        return await super().run(in_)


@workflow.defn
class AutomationProcessorBestCase(AutomationProcessor):
    @workflow.run
    async def run(self, in_: Input) -> bytes:
        return await super().run(in_)


@workflow.defn
class ChatGPTAutomationFreeWorkflowBestCase(ChatGPTAutomationFreeWorkflow):
    @workflow.run
    async def run(self, in_: Input) -> bytes:
        return await super().run(in_)


@workflow.defn
class ChatGPTAutomationPaidWorkflowBestCase(ChatGPTAutomationPaidWorkflow):
    @workflow.run
    async def run(self, in_: Input) -> bytes:
        return await super().run(in_)


@workflow.defn
class DotAutomationWorkflowBestCase(DotAutomationWorkflow):
    @workflow.run
    async def run(self, in_: Input) -> bytes:
        return await super().run(in_)


@workflow.defn
class DotDreamerWorkflowBestCase(DotDreamerWorkflow):
    @workflow.run
    async def run(self, in_: Input) -> bytes:
        return await super().run(in_)


@workflow.defn
class FloraWorkspaceSetupWorkflowBestCase(FloraWorkspaceSetupWorkflow):
    @workflow.run
    async def run(self, in_: Input) -> bytes:
        return await super().run(in_)


@workflow.defn
class FloraWorkspaceSnapshotWorkflowBestCase(FloraWorkspaceSnapshotWorkflow):
    @workflow.run
    async def run(self, in_: Input) -> None:
        await super().run(in_)


@workflow.defn
class OrbitRootRecoveryWorkflowBestCase(OrbitRootRecoveryWorkflow):
    @workflow.run
    async def run(self, in_: Input) -> bytes:
        return await super().run(in_)


@workflow.defn
class OrbitVmOnDemandWorkflowBestCase(OrbitVmOnDemandWorkflow):
    @workflow.run
    async def run(self, in_: Input) -> None:
        await super().run(in_)


ALL_WORKFLOWS = [
    AutomationEmojiGenerationWorkflowBestCase,
    AutomationProcessorBestCase,
    ChatGPTAutomationFreeWorkflowBestCase,
    ChatGPTAutomationPaidWorkflowBestCase,
    DotAutomationWorkflowBestCase,
    DotDreamerWorkflowBestCase,
    FloraWorkspaceSetupWorkflowBestCase,
    FloraWorkspaceSnapshotWorkflowBestCase,
    OrbitRootRecoveryWorkflowBestCase,
    OrbitVmOnDemandWorkflowBestCase,
]
