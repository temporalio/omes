from datetime import timedelta
from typing import Optional

from temporalio import workflow
from temporalio.common import RawValue

from kitchen_sink import KitchenSinkWorkflow
from protos.kitchen_sink_pb2 import WorkflowInput


@workflow.defn(  # type: ignore[call-overload]
    name="kitchenSink",
    local_execution=workflow.LocalExecutionOptions(  # type: ignore[attr-defined]
        max_local_execution_time=timedelta(seconds=2),
    ),
)
class LocalExecutionKitchenSinkWorkflow(KitchenSinkWorkflow):
    allow_local_execution = True

    @workflow.run
    async def run(self, input: Optional[WorkflowInput] = None) -> RawValue:
        return await super().run(input)

    async def sleep(self, seconds: float) -> None:
        await workflow.sleep(seconds, allow_local_execution=True)  # type: ignore[call-arg]
