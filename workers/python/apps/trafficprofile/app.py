from __future__ import annotations

from importlib import import_module
from pkgutil import iter_modules

from temporalio.client import Client
from temporalio.worker import Worker

from harness import App, ProjectHandlers, WorkerContext, default_client_factory

from . import __path__
from .activity import traffic_activity
from .api import registrations
from .driver import Driver

# Workflow modules self-register on import. Each new type needs only its own file.
for module in iter_modules(__path__):
    if not module.ispkg and module.name not in {"activity", "api", "app", "config"}:
        import_module(f".{module.name}", __package__)


def build_worker(client: Client, context: WorkerContext) -> Worker:
    return Worker(
        client,
        task_queue=context.task_queue,
        workflows=[cls for _, cls in registrations],
        activities=[traffic_activity],
        **context.worker_kwargs,
    )


driver = Driver()


app = App(
    worker=build_worker,
    client_factory=default_client_factory,
    project=ProjectHandlers(init=driver.init, execute=driver.execute),
)
