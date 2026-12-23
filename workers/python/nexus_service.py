from __future__ import annotations

import json
from datetime import timedelta
from typing import cast

import nexusrpc
import nexusrpc.handler
import temporalio.common
from temporalio import nexus
from temporalio.api.common.v1 import Payload
from temporalio.client import WithStartWorkflowOperation, WorkflowUpdateStage

from activity_dispatch import (
    activity_name_and_args,
    retry_policy_or_none,
    timeout_or_none,
)
from kitchen_sink import KITCHEN_SINK_SERVICE_NAME, KitchenSinkWorkflow
from protos.kitchen_sink_pb2 import (
    DoQuery,
    DoSignal,
    DoUpdate,
    NexusOperationRequest,
    WorkflowInput,
)


def _json_result(value: str) -> temporalio.common.RawValue:
    return temporalio.common.RawValue(
        Payload(metadata={"encoding": b"json/plain"}, data=json.dumps(value).encode())
    )


def _signal_name_and_args(signal: DoSignal) -> tuple[str, list[object]]:
    if signal.HasField("do_signal_actions"):
        return "do_actions_signal", [signal.do_signal_actions]
    if signal.HasField("custom"):
        return signal.custom.name, [
            temporalio.common.RawValue(p) for p in signal.custom.args
        ]
    raise ValueError("signal has no variant")


def _update_name_and_args(update: DoUpdate) -> tuple[str, list[object]]:
    if update.HasField("do_actions"):
        return "do_actions_update", [update.do_actions]
    if update.HasField("custom"):
        return update.custom.name, [
            temporalio.common.RawValue(p) for p in update.custom.args
        ]
    raise ValueError("update has no variant")


def _query_name_and_args(query: DoQuery) -> tuple[str, list[object]]:
    if query.HasField("report_state"):
        return "report_state", [
            temporalio.common.RawValue(p) for p in query.report_state.payloads
        ] or [None]
    if query.HasField("custom"):
        return query.custom.name, [
            temporalio.common.RawValue(p) for p in query.custom.args
        ]
    raise ValueError("query has no variant")


@nexusrpc.service(name=KITCHEN_SINK_SERVICE_NAME)
class KitchenSinkNexusService:
    execute: nexusrpc.Operation[
        NexusOperationRequest, temporalio.common.RawValue
    ] = nexusrpc.Operation(name="execute")


@nexusrpc.handler.service_handler(service=KitchenSinkNexusService)
class KitchenSinkNexusServiceHandler:
    @nexus.temporal_operation  # type: ignore[arg-type]
    async def execute(
        self,
        client: nexus.TemporalNexusClient,
        input: NexusOperationRequest,
    ) -> nexus.TemporalOperationResult[temporalio.common.RawValue]:
        action = input.WhichOneof("action")
        if action == "echo":
            return nexus.TemporalOperationResult.sync(_json_result(input.echo))
        if action == "workflow_action":
            workflow_action = input.workflow_action
            workflow_id = workflow_action.workflow_id or getattr(
                nexus.info(), "request_id", ""
            )
            start = workflow_action.start_options
            workflow_input = (
                start.workflow_input
                if start.HasField("workflow_input")
                else WorkflowInput()
            )
            policy = temporalio.common.WorkflowIDConflictPolicy(
                cast(int, start.workflow_id_conflict_policy)
            )
            if workflow_action.HasField("start"):
                return await client.start_workflow(
                    KitchenSinkWorkflow.run,
                    workflow_input,
                    id=workflow_id,
                    task_queue=start.task_queue or None,
                    id_conflict_policy=policy,
                    execution_timeout=timedelta(minutes=60),
                )
            if workflow_action.HasField("signal"):
                signal = workflow_action.signal
                name, args = _signal_name_and_args(signal)
                if signal.with_start:
                    await client.client.start_workflow(
                        KitchenSinkWorkflow.run,
                        workflow_input,
                        id=workflow_id,
                        task_queue=start.task_queue or nexus.info().task_queue,
                        id_conflict_policy=policy,
                        execution_timeout=timedelta(minutes=60),
                        start_signal=name,
                        start_signal_args=args,
                    )
                else:
                    handle = client.client.get_workflow_handle(
                        workflow_id, run_id=workflow_action.run_id or None
                    )
                    await handle.signal(name, args=args)
                return nexus.TemporalOperationResult.sync(_json_result(workflow_id))
            if workflow_action.HasField("update"):
                update = workflow_action.update
                name, args = _update_name_and_args(update)
                if update.with_start:
                    start_op = WithStartWorkflowOperation(
                        workflow=KitchenSinkWorkflow.run,
                        args=[workflow_input],
                        id=workflow_id,
                        task_queue=start.task_queue or nexus.info().task_queue,
                        id_conflict_policy=policy,
                    )
                    result = await client.client.execute_update_with_start_workflow(
                        name,
                        args=args,
                        start_workflow_operation=start_op,
                        id=update.update_id or None,
                        result_type=temporalio.common.RawValue,
                    )
                    return nexus.TemporalOperationResult.sync(result)
                return await client.start_workflow_update(
                    workflow_id,
                    name,
                    args=args,
                    wait_for_stage=WorkflowUpdateStage.ACCEPTED,
                    update_id=update.update_id or None,
                    run_id=workflow_action.run_id or None,
                    result_type=temporalio.common.RawValue,
                )
            if workflow_action.HasField("query"):
                name, args = _query_name_and_args(workflow_action.query)
                handle = client.client.get_workflow_handle(
                    workflow_id, run_id=workflow_action.run_id or None
                )
                result = await handle.query(
                    name, args=args, result_type=temporalio.common.RawValue
                )
                return nexus.TemporalOperationResult.sync(result)
        if action == "start_activity":
            activity = input.start_activity
            name, args = activity_name_and_args(activity)
            return await client.start_activity(
                name,
                args=args,
                id=f"nexus-standalone-activity-{getattr(nexus.info(), 'request_id', '')}",
                task_queue=activity.task_queue or nexus.info().task_queue,
                start_to_close_timeout=timeout_or_none(
                    activity, "start_to_close_timeout"
                )
                or timedelta(seconds=30),
                schedule_to_close_timeout=timeout_or_none(
                    activity, "schedule_to_close_timeout"
                ),
                retry_policy=retry_policy_or_none(activity),
                result_type=temporalio.common.RawValue,
            )

        raise nexusrpc.HandlerError(
            "Nexus operation request has no supported action set",
            type=nexusrpc.HandlerErrorType.BAD_REQUEST,
        )
