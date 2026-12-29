from __future__ import annotations

import asyncio
import json
from datetime import timedelta
from typing import Any, Awaitable, Callable, Coroutine, Optional, TypeVar, Union, cast

import temporalio.workflow
from google.protobuf import json_format
from temporalio import exceptions, workflow
from temporalio.api.common.v1 import Payload, SearchAttributes
from temporalio.common import (
    Priority,
    RawValue,
    SearchAttributeKey,
    SearchAttributeUpdate,
    WorkflowIDReusePolicy,
)
from temporalio.workflow import ActivityHandle, ChildWorkflowHandle

from activity_dispatch import (
    activity_name_and_args,
    retry_policy_or_none,
    timeout_or_none,
)
from protos.kitchen_sink_pb2 import (
    Action,
    ActionSet,
    ActivityCancellationType,
    AwaitableChoice,
    DoActionsUpdate,
    DoSignal,
    ExecuteActivityAction,
    ExecuteNexusOperation,
    SendSignalAction,
    WorkflowInput,
    WorkflowState,
)

with workflow.unsafe.imports_passed_through():
    from workflow_commands import remote_activity_eager_option

KITCHEN_SINK_SERVICE_NAME = "kitchen-sink"


@workflow.defn(name="kitchenSink")
class KitchenSinkWorkflow:
    def __init__(self) -> None:
        self.action_set_queue: asyncio.Queue[ActionSet] = asyncio.Queue()
        self.workflow_state = WorkflowState()
        self.pending_actions: list[asyncio.Task] = []
        self.signal_tracking_ready = False
        self.expected_signal_ids: set[int] = set()
        self.received_signal_ids: set[int] = set()

    @workflow.signal
    async def do_actions_signal(self, signal_actions: DoSignal.DoSignalActions) -> None:
        await workflow.wait_condition(lambda: self.signal_tracking_ready)
        signal_id = signal_actions.signal_id
        if signal_id:
            if signal_id in self.received_signal_ids:
                return
            self.received_signal_ids.add(signal_id)
            self.expected_signal_ids.discard(signal_id)
        if signal_actions.HasField("do_actions_in_main"):
            self.action_set_queue.put_nowait(signal_actions.do_actions_in_main)
        else:
            await self.handle_action_set(signal_actions.do_actions)

    @workflow.update
    async def do_actions_update(self, actions_update: DoActionsUpdate) -> Any:
        # IF variant was rejected we wouldn't even be in here, so access action set directly
        retval = await self.handle_action_set(actions_update.do_actions)
        if retval is not None:
            return RawValue(retval)
        return self.workflow_state

    @do_actions_update.validator
    def do_actions_update_val(self, actions_update: DoActionsUpdate):
        if actions_update.HasField("reject_me"):
            raise exceptions.ApplicationError("Rejected")

    @workflow.query
    def report_state(self, _: Any) -> WorkflowState:
        return self.workflow_state

    @workflow.run
    async def run(self, input: Optional[WorkflowInput] = None) -> RawValue:
        try:
            return await self.run_actions(input)
        except (asyncio.CancelledError, exceptions.FailureError) as err:
            if (
                input is None
                or not input.HasField("on_cancel")
                or workflow.cancellation_reason() is None
                or not exceptions.is_cancelled_exception(err)
            ):
                raise

            behavior = input.on_cancel
            try:
                result = await asyncio.shield(
                    self.handle_action_set(behavior.cleanup_actions)
                )
            except exceptions.FailureError:
                if behavior.swallow_cancel:
                    raise
            else:
                if behavior.swallow_cancel:
                    if result is None:
                        result = workflow.payload_converter().to_payloads([None])[0]
                    return RawValue(result)
            raise

    async def run_actions(self, input: Optional[WorkflowInput]) -> RawValue:
        workflow.logger.debug("Started kitchen sink workflow")
        if input:
            self.expected_signal_ids = set(input.expected_signal_ids)
            if not self.expected_signal_ids and input.expected_signal_count:
                self.expected_signal_ids = set(
                    range(1, input.expected_signal_count + 1)
                )
            self.received_signal_ids = set(input.received_signal_ids)
        self.signal_tracking_ready = True

        # Run all initial input actions
        initial_return_value = None
        if input and input.initial_actions:
            for action_set in input.initial_actions:
                return_value = await self.handle_action_set(action_set)
                if return_value is not None:
                    # Store return value but continue to check signal deduplication
                    initial_return_value = return_value
                    break

        # If initial actions returned a value, return it now
        if initial_return_value is not None:
            await self.wait_for_expected_signals()
            return RawValue(initial_return_value)

        # Run all actions from signals
        while True:
            action_set = await self.action_set_queue.get()
            return_value = await self.handle_action_set(action_set)
            if return_value is not None:
                await self.wait_for_expected_signals()
                return RawValue(return_value)

    async def wait_for_expected_signals(self) -> None:
        execution_timeout = workflow.info().execution_timeout
        timeout = (
            max(execution_timeout.total_seconds() - 10, 1) if execution_timeout else 60
        )
        try:
            await workflow.wait_condition(
                lambda: not self.expected_signal_ids
                and workflow.all_handlers_finished(),
                timeout=timeout,
            )
        except asyncio.TimeoutError as err:
            raise exceptions.ApplicationError(
                f"missing signals: {sorted(self.expected_signal_ids)}"
            ) from err

    async def handle_action_set(self, action_set: ActionSet) -> Optional[Payload]:
        return_value = None
        # If these are non-concurrent, just execute and return if requested
        if not action_set.concurrent:
            for action in action_set.actions:
                return_value = await self.handle_action(action)
                if return_value is not None:
                    return return_value
            return return_value

        # With a concurrent set, we'll create a task for each, only updating
        # return values if we should return, then awaiting on that or completion
        async def run_action(action: Action) -> None:
            maybe_return_value = await self.handle_action(action)

            if maybe_return_value is not None:
                nonlocal return_value
                return_value = maybe_return_value

        gather_fut = asyncio.gather(*[run_action(a) for a in action_set.actions])
        should_return_task = asyncio.create_task(
            workflow.wait_condition(lambda: return_value is not None)
        )
        # mypy cannot handle the heterogeneous arguments to `wait`
        try:
            done, _ = await workflow.wait(
                [gather_fut, should_return_task], return_when=asyncio.FIRST_COMPLETED
            )  # type: ignore
            for fut in done:
                await fut  # type: ignore
        finally:
            should_return_task.cancel()
        return return_value

    async def handle_action(self, action: Action) -> Optional[Payload]:
        if action.HasField("return_result"):
            return action.return_result.return_this
        elif action.HasField("return_error"):
            raise exceptions.ApplicationError(action.return_error.failure.message)
        elif action.HasField("continue_as_new"):
            new = action.continue_as_new
            if new.headers:
                raise exceptions.ApplicationError(
                    "continue-as-new headers are unsupported"
                )
            args = [RawValue(i) for i in new.arguments]
            await workflow.wait_condition(lambda: workflow.all_handlers_finished())
            workflow.continue_as_new(  # type: ignore[misc]
                args=args,
                workflow=new.workflow_type or "kitchenSink",
                task_queue=new.task_queue or None,
                run_timeout=duration_or_none(new, "workflow_run_timeout"),
                task_timeout=duration_or_none(new, "workflow_task_timeout"),
                retry_policy=retry_policy_or_none(new),
                memo={k: RawValue(v) for k, v in new.memo.items()} or None,
                search_attributes=decode_search_attributes(new.search_attributes),
                versioning_intent=workflow.VersioningIntent(new.versioning_intent)
                if new.versioning_intent
                else None,
            )
        elif action.HasField("timer"):
            await handle_awaitable_choice(
                asyncio.sleep(action.timer.milliseconds / 1000),
                action.timer.awaitable_choice,
                pending=self.pending_actions,
            )
        elif action.HasField("exec_activity"):
            await handle_awaitable_choice(
                launch_activity(action.exec_activity),
                action.exec_activity.awaitable_choice,
                pending=self.pending_actions,
            )
        elif action.HasField("exec_child_workflow"):
            child_action = action.exec_child_workflow
            if child_action.namespace or child_action.headers:
                raise exceptions.ApplicationError(
                    "child workflow namespace and headers are unsupported"
                )
            child = child_action.workflow_type or "kitchenSink"
            args = [RawValue(i) for i in child_action.input]
            await handle_awaitable_choice(
                workflow.start_child_workflow(
                    child,
                    id=child_action.workflow_id or None,
                    args=args,
                    result_type=RawValue,
                    task_queue=child_action.task_queue or None,
                    execution_timeout=duration_or_none(
                        child_action, "workflow_execution_timeout"
                    ),
                    run_timeout=duration_or_none(child_action, "workflow_run_timeout"),
                    task_timeout=duration_or_none(
                        child_action, "workflow_task_timeout"
                    ),
                    parent_close_policy=workflow.ParentClosePolicy(
                        child_action.parent_close_policy
                    ),
                    cancellation_type=workflow.ChildWorkflowCancellationType(
                        child_action.cancellation_type
                    ),
                    id_reuse_policy=WorkflowIDReusePolicy(
                        cast(int, child_action.workflow_id_reuse_policy) or 1
                    ),
                    retry_policy=retry_policy_or_none(child_action),
                    cron_schedule=child_action.cron_schedule,
                    memo={k: RawValue(v) for k, v in child_action.memo.items()} or None,
                    search_attributes=decode_search_attributes(
                        child_action.search_attributes
                    ),
                    versioning_intent=workflow.VersioningIntent(
                        child_action.versioning_intent
                    )
                    if child_action.versioning_intent
                    else None,
                ),
                child_action.awaitable_choice,
                after_started_fn=wait_task_complete,
                after_completed_fn=wait_child_wf_complete,
                cancel_started_fn=cancel_started_child_wf,
                pending=self.pending_actions,
            )
        elif action.HasField("set_patch_marker"):
            if action.set_patch_marker.deprecated:
                workflow.deprecate_patch(action.set_patch_marker.patch_id)
                was_patched = True
            else:
                was_patched = workflow.patched(action.set_patch_marker.patch_id)

            if was_patched:
                return await self.handle_action(action.set_patch_marker.inner_action)
        elif action.HasField("set_workflow_state"):
            self.workflow_state = action.set_workflow_state
        elif action.HasField("await_workflow_state"):
            await workflow.wait_condition(
                lambda: self.workflow_state.kvs.get(action.await_workflow_state.key)
                == action.await_workflow_state.value
            )
        elif action.HasField("upsert_memo"):
            workflow.upsert_memo(
                {
                    key: RawValue(value) if value.data or value.metadata else None
                    for key, value in action.upsert_memo.upserted_memo.fields.items()
                }
            )
        elif action.HasField("upsert_search_attributes"):
            updates: list[SearchAttributeUpdate[Any]] = []
            for k, v in action.upsert_search_attributes.search_attributes.items():
                value = json.loads(v.data)
                if k == "KS_Keyword":
                    updates.append(SearchAttributeKey.for_keyword(k).value_set(value))
                elif k == "KS_Int":
                    updates.append(SearchAttributeKey.for_int(k).value_set(value))
                else:
                    raise exceptions.ApplicationError(
                        f"unknown search attribute key: {k}"
                    )
            workflow.upsert_search_attributes(updates)
        elif action.HasField("nested_action_set"):
            return await self.handle_action_set(action.nested_action_set)
        elif action.HasField("nexus_operation"):
            await handle_nexus_operation(
                action.nexus_operation, pending=self.pending_actions
            )
        elif action.HasField("await_pending_actions"):
            await handle_await_pending_actions(self.pending_actions)
        elif action.HasField("send_signal"):
            await handle_send_signal(action.send_signal, pending=self.pending_actions)
        elif action.HasField("cancel_workflow"):
            cancel = action.cancel_workflow
            await workflow.get_external_workflow_handle(
                cancel.workflow_id, run_id=cancel.run_id or None
            ).cancel()
        else:
            raise exceptions.ApplicationError("unrecognized action: " + str(action))

        return None


def duration_or_none(message: Any, field: str) -> Optional[timedelta]:
    if not message.HasField(field):
        return None
    value = getattr(message, field)
    return timedelta(seconds=value.seconds, microseconds=value.nanos / 1_000)


def decode_search_attributes(fields: Any) -> Any:
    if not fields:
        return None
    return temporalio.converter.decode_typed_search_attributes(
        SearchAttributes(indexed_fields=fields)
    )


def launch_activity(execute_activity: ExecuteActivityAction) -> ActivityHandle:
    act_type, args = activity_name_and_args(execute_activity)
    if execute_activity.headers:
        raise exceptions.ApplicationError(
            "activity headers are unsupported by the Python worker", non_retryable=True
        )

    if execute_activity.HasField("is_local"):
        if execute_activity.HasField("priority") or execute_activity.fairness_key:
            raise exceptions.ApplicationError(
                "local activity priority is unsupported", non_retryable=True
            )
        activity_task = workflow.start_local_activity(
            activity=act_type,
            args=args,
            schedule_to_close_timeout=timeout_or_none(
                execute_activity, "schedule_to_close_timeout"
            ),
            start_to_close_timeout=timeout_or_none(
                execute_activity, "start_to_close_timeout"
            ),
            schedule_to_start_timeout=timeout_or_none(
                execute_activity, "schedule_to_start_timeout"
            ),
            retry_policy=retry_policy_or_none(execute_activity),
            # TODO: cancel type can be in local
        )
    else:
        priority = Priority(
            priority_key=execute_activity.priority.priority_key or None,
            fairness_key=execute_activity.fairness_key or None,
            fairness_weight=execute_activity.fairness_weight or None,
        )
        with remote_activity_eager_option(
            execute_activity.remote.do_not_eagerly_execute
        ):
            activity_task = workflow.start_activity(
                activity=act_type,
                args=args,
                task_queue=execute_activity.task_queue,
                schedule_to_close_timeout=timeout_or_none(
                    execute_activity, "schedule_to_close_timeout"
                ),
                start_to_close_timeout=timeout_or_none(
                    execute_activity, "start_to_close_timeout"
                ),
                schedule_to_start_timeout=timeout_or_none(
                    execute_activity, "schedule_to_start_timeout"
                ),
                heartbeat_timeout=timeout_or_none(
                    execute_activity, "heartbeat_timeout"
                ),
                retry_policy=retry_policy_or_none(execute_activity),
                cancellation_type=convert_act_cancel_type(
                    execute_activity.remote.cancellation_type
                ),
                priority=priority,
                versioning_intent=workflow.VersioningIntent(
                    execute_activity.remote.versioning_intent
                )
                if execute_activity.remote.versioning_intent
                else None,
            )

    return activity_task


async def brief_wait(_: asyncio.Task):
    await asyncio.sleep(0.001)


async def wait_task_complete(task: asyncio.Task):
    await task


async def wait_child_wf_complete(task: asyncio.Task[ChildWorkflowHandle]):
    res = await task
    await res


async def cancel_started_child_wf(task: asyncio.Task[ChildWorkflowHandle]) -> None:
    child = await task
    child.cancel()
    await child


async def handle_nexus_operation(
    nexus_op: ExecuteNexusOperation,
    pending: Optional[list[asyncio.Task]] = None,
):
    client = workflow.create_nexus_client(
        endpoint=nexus_op.endpoint,
        service=KITCHEN_SINK_SERVICE_NAME,
    )
    choice = nexus_op.awaitable_choice

    # Track whether the operation has started so we can wait for it
    op_started = False

    # Wrap in a coroutine that starts and then awaits the result.
    # This keeps the task alive so cancellation can propagate to the operation.
    async def start_and_complete():
        nonlocal op_started
        handle = await client.start_operation(
            nexus_op.operation,
            nexus_op.input,
            output_type=RawValue,
        )
        op_started = True
        result = await handle
        if nexus_op.HasField("expected_output") and not payloads_match(
            nexus_op.expected_output, result.payload
        ):
            raise exceptions.ApplicationError(
                f"expected output {nexus_op.expected_output!r}, got {result.payload!r}"
            )

    async def after_nexus_started(task: asyncio.Task):
        # Wait until the operation has started (but the task is still alive,
        # awaiting the result, so it can be cancelled).
        await workflow.wait_condition(lambda: op_started)

    await handle_awaitable_choice(
        start_and_complete(),
        choice,
        after_started_fn=after_nexus_started,
        after_completed_fn=wait_task_complete,
        pending=pending,
    )


def payloads_match(expected: Payload, actual: Payload) -> bool:
    if expected == actual:
        return True
    message_type = b"temporal.omes.kitchen_sink.WorkflowState"
    if (
        expected.metadata.get("messageType") != message_type
        or actual.metadata.get("messageType") != message_type
    ):
        return False

    def decode_state(payload: Payload) -> WorkflowState:
        if payload.metadata.get("encoding") == b"binary/protobuf":
            return WorkflowState.FromString(payload.data)
        if payload.metadata.get("encoding") == b"json/protobuf":
            return json_format.Parse(payload.data.decode(), WorkflowState())
        raise ValueError("unsupported WorkflowState payload encoding")

    return decode_state(expected) == decode_state(actual)


async def handle_await_pending_actions(pending: list[asyncio.Task]) -> None:
    to_await = list(pending)
    pending.clear()
    owner = asyncio.current_task()
    for i, task in enumerate(to_await):
        try:
            await task
        except Exception as e:
            if (
                owner is not None
                and owner.cancelling()
                and exceptions.is_cancelled_exception(e)
            ):
                raise
            raise exceptions.ApplicationError(f"pending action {i} failed: {e}") from e


async def handle_send_signal(
    action: SendSignalAction, pending: Optional[list[asyncio.Task]] = None
) -> None:
    async def deliver() -> None:
        ext_handle = workflow.get_external_workflow_handle(
            action.workflow_id, run_id=action.run_id or None
        )
        await ext_handle.signal(action.signal_name, arg=RawValue(action.arg))

    await handle_awaitable_choice(deliver(), action.awaitable_choice, pending=pending)


async def handle_awaitable_choice(
    awaitable: Union[Coroutine, asyncio.Task],
    choice: AwaitableChoice,
    after_started_fn: Callable[[asyncio.Task], Awaitable] = brief_wait,
    after_completed_fn: Callable[[asyncio.Task], Awaitable] = wait_task_complete,
    pending: Optional[list[asyncio.Task]] = None,
    cancel_started_fn: Optional[Callable[[asyncio.Task], Awaitable]] = None,
):
    if isinstance(awaitable, asyncio.Task):
        task = awaitable
    else:
        # Place the awaitable into a task so we can cancel it easily
        task = asyncio.create_task(awaitable)

    did_cancel = False
    owner = asyncio.current_task()
    try:
        if choice.HasField("abandon"):
            # Do nothing
            return
        elif choice.HasField("cancel_before_started"):
            task.cancel()
            did_cancel = True
            await task
        elif choice.HasField("cancel_after_started"):
            await after_started_fn(task)
            did_cancel = True
            if cancel_started_fn is not None:
                await cancel_started_fn(task)
            else:
                task.cancel()
                await task
        elif choice.HasField("cancel_after_completed"):
            await after_completed_fn(task)
            task.cancel()
            did_cancel = True
        elif choice.HasField("wait_started"):
            await after_started_fn(task)
            if pending is not None:
                pending.append(task)
            return
        else:
            await after_completed_fn(task)
    except (asyncio.CancelledError, exceptions.NexusOperationError):
        if not did_cancel or (owner is not None and owner.cancelling()):
            raise
    except (exceptions.ActivityError, exceptions.ChildWorkflowError) as err:
        if (
            not did_cancel
            or (owner is not None and owner.cancelling())
            or not exceptions.is_cancelled_exception(err)
        ):
            raise


# Various proto conversions below ==============================================


def convert_act_cancel_type(
    ctype: ActivityCancellationType,
) -> temporalio.workflow.ActivityCancellationType:
    if ctype == ActivityCancellationType.TRY_CANCEL:
        return temporalio.workflow.ActivityCancellationType.TRY_CANCEL
    elif ctype == ActivityCancellationType.WAIT_CANCELLATION_COMPLETED:
        return temporalio.workflow.ActivityCancellationType.WAIT_CANCELLATION_COMPLETED
    elif ctype == ActivityCancellationType.ABANDON:
        return temporalio.workflow.ActivityCancellationType.ABANDON
    else:
        raise NotImplementedError("Unknown cancellation type " + str(ctype))
