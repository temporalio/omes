from __future__ import annotations

import logging
import os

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
from nexus_service import KitchenSinkNexusServiceHandler
from workflow_commands import KitchenSinkActivityInterceptor

logger = logging.getLogger(__name__)


def build_worker(client: Client, context: WorkerContext) -> Worker:
    workflow_type: type[KitchenSinkWorkflow] = KitchenSinkWorkflow
    if os.environ.get("OMES_LOCAL_WORKFLOW_EXECUTION") == "1":
        from temporalio.bridge import temporal_sdk_bridge

        from local_execution_kitchen_sink import LocalExecutionKitchenSinkWorkflow

        workflow_type = LocalExecutionKitchenSinkWorkflow
        logger.info(
            "Local Workflow Execution enabled for namespace=%s task_queue=%s bridge=%s",
            client.namespace,
            context.task_queue,
            temporal_sdk_bridge.__file__,
        )
    return Worker(
        client,
        task_queue=context.task_queue,
        workflows=[
            workflow_type,
        ],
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
        nexus_service_handlers=[KitchenSinkNexusServiceHandler()],
        interceptors=[KitchenSinkActivityInterceptor()],
        **context.worker_kwargs,
    )


app = App(
    worker=build_worker,
    client_factory=default_client_factory,
)
