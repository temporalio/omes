from __future__ import annotations

from collections.abc import Iterator, Mapping
from contextlib import contextmanager
from contextvars import ContextVar
from typing import NoReturn

from temporalio.api.common.v1 import Payload
from temporalio.worker import (
    ContinueAsNewInput,
    Interceptor,
    SignalExternalWorkflowInput,
    StartActivityInput,
    StartChildWorkflowInput,
    StartLocalActivityInput,
    WorkflowInboundInterceptor,
    WorkflowInterceptorClassInput,
    WorkflowOutboundInterceptor,
)
from temporalio.workflow import ActivityHandle, ChildWorkflowHandle

_headers: ContextVar[Mapping[str, Payload] | None] = ContextVar("headers", default=None)
_disable_eager: ContextVar[bool] = ContextVar("disable_eager", default=False)


@contextmanager
def workflow_command_options(
    headers: Mapping[str, Payload], *, disable_eager: bool = False
) -> Iterator[None]:
    headers_token = _headers.set(headers)
    eager_token = _disable_eager.set(disable_eager)
    try:
        yield
    finally:
        _disable_eager.reset(eager_token)
        _headers.reset(headers_token)


class KitchenSinkCommandInterceptor(Interceptor):
    def workflow_interceptor_class(
        self, input: WorkflowInterceptorClassInput
    ) -> type[WorkflowInboundInterceptor]:
        return _Inbound


class _Inbound(WorkflowInboundInterceptor):
    def init(self, outbound: WorkflowOutboundInterceptor) -> None:
        super().init(_Outbound(outbound))


class _Outbound(WorkflowOutboundInterceptor):
    def start_activity(self, input: StartActivityInput) -> ActivityHandle:
        input.headers = {**input.headers, **(_headers.get() or {})}
        input.disable_eager_execution |= _disable_eager.get()
        return super().start_activity(input)

    def start_local_activity(self, input: StartLocalActivityInput) -> ActivityHandle:
        input.headers = {**input.headers, **(_headers.get() or {})}
        return super().start_local_activity(input)

    async def start_child_workflow(
        self, input: StartChildWorkflowInput
    ) -> ChildWorkflowHandle:
        input.headers = {**input.headers, **(_headers.get() or {})}
        return await super().start_child_workflow(input)

    def continue_as_new(self, input: ContinueAsNewInput) -> NoReturn:
        input.headers = {**input.headers, **(_headers.get() or {})}
        super().continue_as_new(input)

    async def signal_external_workflow(
        self, input: SignalExternalWorkflowInput
    ) -> None:
        input.headers = {**input.headers, **(_headers.get() or {})}
        await super().signal_external_workflow(input)
