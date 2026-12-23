from __future__ import annotations

from temporalio.client import Client
from temporalio.worker import Worker

from activities import (
    create_client_activity,
    delay_activity,
    heartbeat_activity,
    noop_activity,
    payload_activity,
    retryable_error_activity,
    timeout_activity,
)
from harness import App, WorkerContext, default_client_factory
from kitchen_sink import KitchenSinkWorkflow


def build_worker(client: Client, context: WorkerContext) -> Worker:
    # Single-session workers must not poll the shared task queue, which Nexus tasks
    # come from, and activities-only workers take nothing but activities. Multi-session
    # workers skip Nexus too: importing the Nexus handler only when it is used lets
    # session workers run on SDKs that predate its Nexus API.
    nexus_service_handlers = []
    if not context.activities_only and "session_config" not in context.worker_kwargs:
        from nexus_service import KitchenSinkNexusServiceHandler

        nexus_service_handlers.append(KitchenSinkNexusServiceHandler())
    return Worker(
        client,
        task_queue=context.task_queue,
        workflows=[] if context.activities_only else [KitchenSinkWorkflow],
        activities=[
            noop_activity,
            delay_activity,
            payload_activity,
            retryable_error_activity,
            timeout_activity,
            heartbeat_activity,
            create_client_activity(
                client,
                context.err_on_unimplemented,
            ),
        ],
        nexus_service_handlers=nexus_service_handlers,
        **context.worker_kwargs,
    )


app = App(
    worker=build_worker,
    client_factory=default_client_factory,
)
