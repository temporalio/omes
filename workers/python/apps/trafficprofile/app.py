from __future__ import annotations

import inspect
import json
import os
from datetime import timedelta
from importlib import import_module
from pkgutil import iter_modules

from harness import App, ProjectHandlers, WorkerContext, default_client_factory
from temporalio.client import Client
from temporalio.worker import (
    PollerBehaviorAutoscaling,
    PollerBehaviorSimpleMaximum,
    Worker,
)

from . import __path__
from .activity import traffic_activity
from .api import registrations
from .driver import Driver

# Workflow modules self-register on import. Each new type needs only its own file.
for module in iter_modules(__path__):
    if not module.ispkg and module.name not in {"activity", "api", "app", "config"}:
        import_module(f".{module.name}", __package__)


def lease_kwargs() -> dict[str, object]:
    """Worker settings for the speculative-execution SDK and Server branches; unset = stock worker.

    TRAFFICPROFILE_WFT_LEASE: Workflow Task lease per attempt in seconds, 0 = server cap.
    TRAFFICPROFILE_WFT_SLOTS: workflow-task slots and cache size. A leased task keeps its slot
    and cache entry for the whole wait, so long speculative waits need more than the defaults.
    """
    kwargs: dict[str, object] = {}
    if lease := os.environ.get("TRAFFICPROFILE_WFT_LEASE", ""):
        seconds = float(lease)
        kwargs["use_workflow_task_lease"] = True
        kwargs["max_workflow_task_lease_duration"] = (
            timedelta(seconds=seconds) if seconds > 0 else None
        )
    if slots := os.environ.get("TRAFFICPROFILE_WFT_SLOTS", ""):
        kwargs["max_concurrent_workflow_tasks"] = kwargs["max_cached_workflows"] = int(
            slots
        )
    return kwargs


def build_worker(client: Client, context: WorkerContext) -> Worker:
    kwargs = {**context.worker_kwargs, **lease_kwargs()}
    act = os.environ.get("TRAFFICPROFILE_ACT", "")
    option = "speculative_workflow_task_on_activity_completion"
    if act == "0":
        kwargs.pop(option, None)
    elif act == "1":
        if option not in inspect.signature(Worker).parameters:
            raise ValueError("TRAFFICPROFILE_ACT=1 requires the Python SDK with ACT")
        kwargs[option] = True
    elif act:
        raise ValueError("TRAFFICPROFILE_ACT must be 0 or 1")
    worker = Worker(
        client,
        task_queue=context.task_queue,
        workflows=[cls for _, cls in registrations],
        activities=[traffic_activity],
        **kwargs,
    )
    resolved: dict[str, str | int | float | bool | None] = {}
    for name, value in worker.config().items():
        if value is None or isinstance(value, (str, int, float, bool)):
            resolved[name] = value
        elif isinstance(value, timedelta):
            resolved[name] = value.total_seconds()
        elif isinstance(
            value, (PollerBehaviorAutoscaling, PollerBehaviorSimpleMaximum)
        ):
            resolved[name] = repr(value)
    print(
        f"trafficprofile worker config: {json.dumps(resolved, sort_keys=True)}",
        flush=True,
    )
    return worker


driver = Driver()


app = App(
    worker=build_worker,
    client_factory=default_client_factory,
    project=ProjectHandlers(init=driver.init, execute=driver.execute),
)
