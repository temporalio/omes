from __future__ import annotations

from collections.abc import Iterator
from contextlib import contextmanager
from contextvars import ContextVar

from temporalio.worker import (
    Interceptor,
    StartActivityInput,
    WorkflowInboundInterceptor,
    WorkflowInterceptorClassInput,
    WorkflowOutboundInterceptor,
)
from temporalio.workflow import ActivityHandle

_disable_eager: ContextVar[bool] = ContextVar("disable_eager", default=False)


@contextmanager
def remote_activity_eager_option(disable_eager: bool) -> Iterator[None]:
    eager_token = _disable_eager.set(disable_eager)
    try:
        yield
    finally:
        _disable_eager.reset(eager_token)


class KitchenSinkActivityInterceptor(Interceptor):
    def workflow_interceptor_class(
        self, input: WorkflowInterceptorClassInput
    ) -> type[WorkflowInboundInterceptor]:
        return _Inbound


class _Inbound(WorkflowInboundInterceptor):
    def init(self, outbound: WorkflowOutboundInterceptor) -> None:
        super().init(_Outbound(outbound))


class _Outbound(WorkflowOutboundInterceptor):
    def start_activity(self, input: StartActivityInput) -> ActivityHandle:
        input.disable_eager_execution |= _disable_eager.get()
        return super().start_activity(input)
