import asyncio
import time
import uuid
from datetime import timedelta
from typing import Callable

from temporalio.api.workflowservice.v1 import ResetActivityExecutionRequest
from temporalio.client import (
    ActivityExecutionDescription,
    ActivityExecutionStatus,
    ActivityOptionsKeys,
    Client,
    PendingActivityState,
    WithStartWorkflowOperation,
)
from temporalio.common import RawValue, WorkflowIDConflictPolicy

from activity_dispatch import (
    activity_name_and_args,
    retry_policy_or_none,
    timeout_or_none,
)
from protos.kitchen_sink_pb2 import (
    ClientAction,
    ClientActionSet,
    ClientSequence,
    DoQuery,
    DoSignal,
    DoStandaloneActivity,
    DoStandaloneActivityOperatorCommands,
    DoUpdate,
    WorkflowState,
)


class ClientActionExecutor:
    def __init__(
        self,
        client: Client,
        workflow_id: str,
        task_queue: str,
        err_on_unimplemented: bool = False,
    ):
        self.client = client
        self.workflow_id: str = workflow_id
        self.workflow_type: str = "kitchenSink"
        self.workflow_input = None
        self.task_queue: str = task_queue
        self.err_on_unimplemented: bool = err_on_unimplemented

    async def execute_client_sequence(self, client_seq: ClientSequence):
        for action_set in client_seq.action_sets:
            await self._execute_client_action_set(action_set)

    async def _execute_client_action_set(self, action_set: ClientActionSet):
        if action_set.concurrent:
            tasks = [
                asyncio.create_task(self._execute_client_action(action))
                for action in action_set.actions
            ]
            try:
                await asyncio.gather(*tasks)
            except BaseException:
                for task in tasks:
                    task.cancel()
                await asyncio.gather(*tasks, return_exceptions=True)
                raise
            if action_set.HasField("wait_at_end"):
                wait = action_set.wait_at_end
                await asyncio.sleep(wait.seconds + wait.nanos / 1_000_000_000)
        else:
            for action in action_set.actions:
                await self._execute_client_action(action)

    async def _execute_client_action(self, action: ClientAction):
        if action.HasField("do_signal"):
            await self._execute_signal_action(action.do_signal)
        elif action.HasField("do_update"):
            await self._execute_update_action(action.do_update)
        elif action.HasField("do_query"):
            await self._execute_query_action(action.do_query)
        elif action.HasField("do_describe"):
            handle = self.client.get_workflow_handle(self.workflow_id)
            await handle.describe()
        elif action.HasField("do_cancel"):
            handle = self.client.get_workflow_handle(self.workflow_id)
            await handle.cancel(reason=action.do_cancel.reason)
        elif action.HasField("nested_actions"):
            await self._execute_client_action_set(action.nested_actions)
        elif action.HasField("do_standalone_nexus_operation"):
            await self._execute_standalone_nexus_operation(
                action.do_standalone_nexus_operation.operation
            )
        elif action.HasField("do_standalone_activity"):
            await self._execute_standalone_activity(action.do_standalone_activity)
        elif action.HasField("do_standalone_activity_operator_commands"):
            await self._execute_standalone_activity_operator_commands(
                action.do_standalone_activity_operator_commands
            )
        else:
            raise ValueError("Client action must have a recognized variant")

    async def _execute_signal_action(self, signal: DoSignal):
        if signal.HasField("do_signal_actions"):
            signal_name = "do_actions_signal"
            signal_args = signal.do_signal_actions
        elif signal.HasField("custom"):
            signal_name = signal.custom.name
            signal_args = list(signal.custom.args) if signal.custom.args else []  # type: ignore
        else:
            raise ValueError("DoSignal must have a recognizable variant")

        if signal.with_start:
            handle = await self.client.start_workflow(
                self.workflow_type,
                self.workflow_input,
                id=self.workflow_id,
                task_queue=self.task_queue,
                start_signal=signal_name,
                start_signal_args=[signal_args],
            )
        else:
            handle = self.client.get_workflow_handle(self.workflow_id)
            await handle.signal(signal_name, signal_args)

    async def _execute_update_action(self, update: DoUpdate):
        if update.HasField("do_actions"):
            update_name = "do_actions_update"
            update_args = update.do_actions
        elif update.HasField("custom"):
            update_name = update.custom.name
            update_args = list(update.custom.args) if update.custom.args else []  # type: ignore
        else:
            raise ValueError("DoUpdate must have a recognizable variant")

        try:
            result_type = WorkflowState if update.HasField("do_actions") else None
            if update.with_start:
                start_op: WithStartWorkflowOperation = WithStartWorkflowOperation(
                    workflow=self.workflow_type,
                    args=[self.workflow_input],
                    id=self.workflow_id,
                    task_queue=self.task_queue,
                    id_conflict_policy=WorkflowIDConflictPolicy.USE_EXISTING,
                )

                result = await self.client.execute_update_with_start_workflow(
                    update_name,
                    update_args,
                    start_workflow_operation=start_op,
                    id=update.update_id or None,
                    result_type=result_type,
                )

            else:
                handle = self.client.get_workflow_handle(self.workflow_id)
                result = await handle.execute_update(
                    update_name,
                    update_args,
                    id=update.update_id or None,
                    result_type=result_type,
                )
            if update.HasField("do_actions") and not isinstance(result, WorkflowState):
                raise ValueError("do_actions update did not return WorkflowState")
        except Exception:
            if not update.failure_expected:
                raise
        else:
            if update.failure_expected:
                raise AssertionError("update succeeded although failure was expected")

    async def _execute_standalone_activity(self, sa: DoStandaloneActivity):
        if not sa.HasField("activity"):
            raise ValueError("DoStandaloneActivity.activity is required")
        act = sa.activity
        act_type, args = activity_name_and_args(act)
        await self.client.execute_activity(
            act_type,
            args=args,
            id=f"standalone-{self.workflow_id}-{time.time_ns()}",
            task_queue=act.task_queue or self.task_queue,
            schedule_to_close_timeout=timeout_or_none(act, "schedule_to_close_timeout"),
            schedule_to_start_timeout=timeout_or_none(act, "schedule_to_start_timeout"),
            start_to_close_timeout=timeout_or_none(act, "start_to_close_timeout"),
            heartbeat_timeout=timeout_or_none(act, "heartbeat_timeout"),
            retry_policy=retry_policy_or_none(act),
        )

    async def _execute_standalone_activity_operator_commands(
        self, command: DoStandaloneActivityOperatorCommands
    ) -> None:
        if not command.HasField("activity"):
            raise ValueError("operator command requires an activity")
        act = command.activity
        act_type, args = activity_name_and_args(act)
        handle = await self.client.start_activity(
            act_type,
            args=args,
            id=f"standalone-activity-operator-{uuid.uuid4()}",
            task_queue=act.task_queue or self.task_queue,
            schedule_to_close_timeout=timeout_or_none(act, "schedule_to_close_timeout"),
            start_to_close_timeout=timeout_or_none(act, "start_to_close_timeout"),
            heartbeat_timeout=timeout_or_none(act, "heartbeat_timeout"),
            retry_policy=retry_policy_or_none(act),
        )

        async def wait_for_state(
            predicate: Callable[[ActivityExecutionDescription], bool]
        ) -> ActivityExecutionDescription:
            async def poll() -> ActivityExecutionDescription:
                while True:
                    description = await handle.describe()
                    if predicate(description):
                        return description
                    if description.status not in (
                        ActivityExecutionStatus.RUNNING,
                        ActivityExecutionStatus.PAUSED,
                    ):
                        raise RuntimeError(
                            f"activity closed before operator command state: {description.status}"
                        )
                    await asyncio.sleep(0.1)

            return await asyncio.wait_for(poll(), timeout=10)

        try:
            started = await wait_for_state(
                lambda d: d.status == ActivityExecutionStatus.RUNNING
                and d.run_state == PendingActivityState.STARTED
            )
            if command.command_type == command.COMMAND_TYPE_PAUSE:
                await handle.pause(reason="omes operator command")
                await wait_for_state(
                    lambda d: d.status == ActivityExecutionStatus.PAUSED
                    and d.run_state == PendingActivityState.PAUSED
                )
                await handle.unpause(reason="omes operator command")
                await wait_for_state(
                    lambda d: d.status == ActivityExecutionStatus.RUNNING
                    and d.run_state == PendingActivityState.STARTED
                )
            elif command.command_type == command.COMMAND_TYPE_RESET:
                previous_started = started.last_started_time
                await self.client.workflow_service.reset_activity_execution(
                    ResetActivityExecutionRequest(
                        namespace=self.client.namespace,
                        activity_id=handle.id,
                        run_id=handle.run_id or "",
                        identity="omes",
                        resource_id=f"activity:{handle.id}",
                        request_id=str(uuid.uuid4()),
                        reset_heartbeat=True,
                    )
                )
                await wait_for_state(
                    lambda d: d.status == ActivityExecutionStatus.RUNNING
                    and d.run_state == PendingActivityState.STARTED
                    and d.last_started_time is not None
                    and (
                        previous_started is None
                        or d.last_started_time > previous_started
                    )
                )
            elif command.command_type == command.COMMAND_TYPE_UPDATE:
                updated = await handle.update_options(
                    [
                        ActivityOptionsKeys.heartbeat_timeout.value_set(
                            timedelta(seconds=4)
                        )
                    ]
                )
                if updated.heartbeat_timeout != timedelta(seconds=4):
                    raise RuntimeError(
                        "activity heartbeat timeout update was not applied"
                    )
            else:
                raise ValueError(
                    f"unknown operator command type: {command.command_type}"
                )
            await asyncio.wait_for(handle.result(), timeout=25)
        except BaseException:
            try:
                await handle.terminate(reason="omes operator command cleanup")
            except Exception:
                pass
            raise

    async def _execute_standalone_nexus_operation(self, operation):
        if not operation.HasField("input"):
            raise ValueError("standalone Nexus operation requires input")
        if operation.HasField(
            "awaitable_choice"
        ) and not operation.awaitable_choice.HasField("wait_finish"):
            raise ValueError("standalone Nexus operation requires wait_finish")
        nexus_client = self.client.create_nexus_client(
            service="kitchen-sink", endpoint=operation.endpoint
        )
        result = await nexus_client.execute_operation(
            operation.operation,
            operation.input,
            id=f"standalone-nexus-{self.workflow_id}-{time.time_ns()}",
            result_type=RawValue,
            schedule_to_close_timeout=timedelta(seconds=90),
        )
        if (
            operation.HasField("expected_output")
            and result.payload != operation.expected_output
        ):
            raise ValueError(
                f"standalone Nexus output mismatch: expected {operation.expected_output!r}, got {result.payload!r}"
            )

    async def _execute_query_action(self, query: DoQuery):
        try:
            if query.HasField("report_state"):
                handle = self.client.get_workflow_handle(self.workflow_id)
                result = await handle.query(
                    "report_state", None, result_type=WorkflowState
                )
                if not isinstance(result, WorkflowState):
                    raise ValueError("report_state query did not return WorkflowState")
            elif query.HasField("custom"):
                handle = self.client.get_workflow_handle(self.workflow_id)
                query_args = list(query.custom.args) if query.custom.args else None
                await handle.query(query.custom.name, *query_args if query_args else [])
            else:
                raise ValueError("DoQuery must have a recognizable variant")
        except Exception:
            if not query.failure_expected:
                raise
        else:
            if query.failure_expected:
                raise AssertionError("query succeeded although failure was expected")
