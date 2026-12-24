from __future__ import annotations

import argparse
import asyncio
import logging
import os
import re
import signal
from collections.abc import Callable, Sequence
from contextlib import suppress
from dataclasses import dataclass
from datetime import timedelta
from typing import Any

from temporalio import activity
from temporalio.client import Client
from temporalio.common import VersioningBehavior, WorkerDeploymentVersion
from temporalio.worker import (
    PollerBehaviorAutoscaling,
    SingleSessionAdmission,
    Worker,
    WorkerDeploymentConfig,
    WorkerSessionConfig,
)

from harness.client import (
    AUTH_HEADER_ENV_VAR,
    ClientFactory,
    build_client_config,
    resolve_auth_header,
)
from harness.helpers import configure_logger
from harness.profiles import (
    DEFAULT_POLLER_COUNT,
    WORKER_PROFILE_ENV_VAR,
    lookup_profile,
)


@dataclass(frozen=True)
class WorkerContext:
    logger: logging.Logger
    task_queue: str
    # Kitchen sink specific field - tells the client action executor
    # whether to error or not for unimplemented actions.
    err_on_unimplemented: bool
    # Kitchen sink specific field - registers only activities, so the worker
    # never takes workflow tasks.
    activities_only: bool
    worker_kwargs: dict[str, Any]


WorkerFactory = Callable[[Client, WorkerContext], Worker]


def run_worker_cli(
    worker_factory: WorkerFactory,
    client_factory: ClientFactory,
    argv: Sequence[str],
) -> None:
    interrupt_event = asyncio.Event()
    loop = asyncio.new_event_loop()
    try:
        try:
            loop.add_signal_handler(signal.SIGINT, interrupt_event.set)
            loop.add_signal_handler(signal.SIGTERM, interrupt_event.set)
        except NotImplementedError:
            pass
        loop.run_until_complete(
            _run(
                worker_factory,
                client_factory,
                interrupt_event,
                argv,
                os.environ.get(WORKER_PROFILE_ENV_VAR),
            )
        )
    except KeyboardInterrupt:
        interrupt_event.set()
        loop.run_until_complete(
            asyncio.gather(*asyncio.all_tasks(loop), return_exceptions=True)
        )
    finally:
        loop.run_until_complete(loop.shutdown_asyncgens())
        loop.close()


async def _run(
    worker_factory: WorkerFactory,
    client_factory: ClientFactory,
    interrupt_event: asyncio.Event,
    argv: Sequence[str],
    worker_profile: str | None = None,
) -> None:
    args = _build_parser().parse_args(argv)

    if args.task_queue_suffix_index_start > args.task_queue_suffix_index_end:
        raise ValueError("Task queue suffix start after end")
    if args.session_stable_identity and args.multi_session:
        raise ValueError(
            "--session-stable-identity and --multi-session cannot be combined"
        )
    # A stable identity names one worker, so the workers of a suffix range cannot
    # share it.
    if args.session_stable_identity and args.task_queue_suffix_index_end > 0:
        raise ValueError(
            "--session-stable-identity cannot be combined with a task queue suffix range"
        )
    # The workers of a suffix range share one identity, by which callers tell
    # multi-session workers apart.
    if args.multi_session and args.task_queue_suffix_index_end > 0:
        raise ValueError(
            "--multi-session cannot be combined with a task queue suffix range"
        )
    # The identity names the control queue, so callers can address this process.
    if args.control_queue and not args.identity:
        raise ValueError("--control-queue requires --identity")

    logger = configure_logger(args.log_level, args.log_encoding)
    config = build_client_config(
        server_address=args.server_address,
        namespace=args.namespace,
        auth_header=resolve_auth_header(args.auth_header, args.tls),
        tls=args.tls,
        tls_cert_path=args.tls_cert_path,
        tls_key_path=args.tls_key_path,
        prom_listen_address=args.prom_listen_address,
        worker_heartbeat_interval=args.heartbeat_interval,
    )
    client = await client_factory(config)

    task_queues = _build_task_queues(
        logger,
        args.task_queue,
        args.task_queue_suffix_index_start,
        args.task_queue_suffix_index_end,
    )
    worker_kwargs = _build_worker_kwargs(args, worker_profile)
    workers = [
        worker_factory(
            client,
            WorkerContext(
                logger=logger,
                task_queue=task_queue,
                err_on_unimplemented=args.err_on_unimplemented,
                activities_only=args.activities_only,
                worker_kwargs=worker_kwargs,
            ),
        )
        for task_queue in task_queues
    ]
    if args.control_queue:
        # The control worker is not versioned: its queue belongs to this process, not to a
        # deployment version, and would otherwise block moving Current to a version that
        # does not poll it.
        workers.append(
            Worker(
                client,
                task_queue=f"{args.task_queue}-ctl-{args.identity}",
                activities=[die],
                identity=args.identity,
            )
        )
    await _run_workers(workers, interrupt_event)


@activity.defn
async def die() -> None:
    """Ends this worker process the way an orchestrator stops it."""
    os.kill(os.getpid(), signal.SIGTERM)


async def _run_workers(workers: list[Worker], interrupt_event: asyncio.Event) -> None:
    # Start all workers, throwing on first exception
    all_workers_task = asyncio.gather(*[worker.run() for worker in workers])
    interrupt_task = asyncio.create_task(interrupt_event.wait())
    try:
        # Wait for worker fail or interrupt (this will not throw)
        await asyncio.wait(  # type: ignore[type-var]
            [all_workers_task, interrupt_task],
            return_when=asyncio.FIRST_COMPLETED,
        )
        # Shut all workers down (shutdown waits for complete but does not throw)
        await asyncio.gather(*[worker.shutdown() for worker in workers])
        # Now await the original run task in case it threw
        await all_workers_task
    finally:
        interrupt_task.cancel()
        with suppress(asyncio.CancelledError):
            await interrupt_task


def _build_parser() -> argparse.ArgumentParser:
    parse_bool = (
        lambda value: value
        if isinstance(value, bool)
        else value.lower() in ("true", "1", "yes")
    )
    parser = argparse.ArgumentParser()
    parser.add_argument("-q", "--task-queue", default="omes", help="Task queue to use")
    parser.add_argument(
        "--task-queue-suffix-index-start",
        default=0,
        type=int,
        help="Inclusive start for task queue suffix range",
    )
    parser.add_argument(
        "--task-queue-suffix-index-end",
        default=0,
        type=int,
        help="Inclusive end for task queue suffix range",
    )
    parser.add_argument(
        "--max-concurrent-activity-pollers",
        type=int,
        help="Max concurrent activity pollers",
    )
    parser.add_argument(
        "--max-concurrent-workflow-pollers",
        type=int,
        help="Max concurrent workflow pollers",
    )
    parser.add_argument(
        "--activity-poller-autoscale-max",
        type=int,
        help="Max for activity poller autoscaling (overrides max-concurrent-activity-pollers)",
    )
    parser.add_argument(
        "--workflow-poller-autoscale-max",
        type=int,
        help="Max for workflow poller autoscaling (overrides max-concurrent-workflow-pollers)",
    )
    parser.add_argument(
        "--max-concurrent-activities", type=int, help="Max concurrent activities"
    )
    parser.add_argument(
        "--max-concurrent-workflow-tasks",
        type=int,
        help="Max concurrent workflow tasks",
    )
    parser.add_argument(
        "--activities-per-second",
        type=float,
        help="Per-worker activity rate limit",
    )
    parser.add_argument(
        "--err-on-unimplemented",
        default=False,
        type=parse_bool,
        help="Error when receiving unimplemented actions (currently only affects concurrent client actions)",
    )
    parser.add_argument(
        "--log-level", default="info", help="(debug info warn error panic fatal)"
    )
    parser.add_argument("--log-encoding", default="console", help="(console json)")
    parser.add_argument(
        "-n", "--namespace", default="default", help="Namespace to connect to"
    )
    parser.add_argument(
        "-a",
        "--server-address",
        default="localhost:7233",
        help="Address of Temporal server",
    )
    parser.add_argument(
        "--tls",
        type=parse_bool,
        default=False,
        help="Enable TLS (true/false)",
    )
    parser.add_argument(
        "--tls-cert-path", default="", help="Path to client TLS certificate"
    )
    parser.add_argument("--tls-key-path", default="", help="Path to client private key")
    parser.add_argument("--prom-listen-address", help="Prometheus listen address")
    parser.add_argument(
        "--auth-header",
        default="",
        help=f"Authorization header value (can also be set via {AUTH_HEADER_ENV_VAR} env var when --tls is on)",
    )
    parser.add_argument("--build-id", default="", help="Build ID")
    parser.add_argument(
        "--deployment-name",
        default="",
        help="Worker Deployment name; enables Worker Deployment Versioning with --deployment-build-id",
    )
    parser.add_argument(
        "--deployment-build-id",
        default="",
        help="Build ID within the Worker Deployment",
    )
    parser.add_argument(
        "--default-versioning-behavior",
        type=_parse_versioning_behavior,
        default=VersioningBehavior.AUTO_UPGRADE,
        help="Versioning behavior of workflows that set none: pinned or auto-upgrade (the default)",
    )
    parser.add_argument(
        "--session-stable-identity",
        help="Run as a single-session worker with this stable identity",
    )
    parser.add_argument(
        "--multi-session",
        default=False,
        type=parse_bool,
        help="Run as a multi-session worker",
    )
    parser.add_argument("--identity", help="Worker identity")
    parser.add_argument(
        "--control-queue",
        default=False,
        type=parse_bool,
        help="Also run a worker on task queue <task-queue>-ctl-<identity> whose only activity, die, sends SIGTERM to this process",
    )
    parser.add_argument(
        "--heartbeat-interval",
        type=_parse_duration,
        help="Worker heartbeat interval, e.g. 1s (unset uses the SDK default)",
    )
    parser.add_argument(
        "--activities-only",
        default=False,
        type=parse_bool,
        help="Register only activities, so the worker takes no workflow tasks (kitchen sink worker only)",
    )
    return parser


def _parse_duration(value: str) -> timedelta:
    # Omes passes durations in Go's format, e.g. 1s or 1m30s.
    units = {"h": 3600, "m": 60, "s": 1, "ms": 1e-3, "us": 1e-6, "µs": 1e-6, "ns": 1e-9}
    parts = re.findall(r"(\d+(?:\.\d+)?)(h|ms|us|µs|ns|m|s)", value)
    if not parts or "".join(number + unit for number, unit in parts) != value:
        raise argparse.ArgumentTypeError(f"invalid duration: {value}")
    return timedelta(seconds=sum(float(number) * units[unit] for number, unit in parts))


def _parse_versioning_behavior(value: str) -> VersioningBehavior:
    # As the Go harness, empty means auto-upgrade.
    behaviors = {
        "": VersioningBehavior.AUTO_UPGRADE,
        "auto-upgrade": VersioningBehavior.AUTO_UPGRADE,
        "pinned": VersioningBehavior.PINNED,
    }
    if value not in behaviors:
        raise argparse.ArgumentTypeError(
            f"invalid versioning behavior {value!r} (expected pinned or auto-upgrade)"
        )
    return behaviors[value]


def _build_task_queues(
    logger: logging.Logger, task_queue: str, suffix_start: int, suffix_end: int
) -> list[str]:
    if suffix_end == 0:
        logger.info("Python worker will run on task queue %s", task_queue)
        return [task_queue]
    task_queues = [f"{task_queue}-{i}" for i in range(suffix_start, suffix_end + 1)]
    logger.info("Python worker will run on %s task queue(s)", len(task_queues))
    return task_queues


def _build_worker_kwargs(
    args: argparse.Namespace, profile_name: str | None = None
) -> dict[str, Any]:
    if profile_name:
        if (
            args.session_stable_identity
            or args.multi_session
            or args.identity
            or args.deployment_name
        ):
            raise ValueError(
                "Worker profiles cannot be combined with --session-stable-identity, --multi-session, --identity or --deployment-name"
            )
        return lookup_profile(profile_name)

    worker_kwargs: dict[str, Any] = {}
    if args.identity:
        worker_kwargs["identity"] = args.identity
    if args.deployment_name:
        if args.build_id:
            raise ValueError(
                "--build-id and --deployment-name are mutually exclusive; use --deployment-build-id with --deployment-name"
            )
        if not args.deployment_build_id:
            raise ValueError(
                "--deployment-build-id is required when --deployment-name is set"
            )
        worker_kwargs["deployment_config"] = WorkerDeploymentConfig(
            version=WorkerDeploymentVersion(
                deployment_name=args.deployment_name,
                build_id=args.deployment_build_id,
            ),
            use_worker_versioning=True,
            default_versioning_behavior=args.default_versioning_behavior,
        )
    elif args.deployment_build_id:
        raise ValueError("--deployment-build-id requires --deployment-name")
    if args.session_stable_identity:
        worker_kwargs["session_config"] = WorkerSessionConfig(
            admission=SingleSessionAdmission(
                stable_identity=args.session_stable_identity
            )
        )
    elif args.multi_session:
        # No admission serves any number of sessions.
        worker_kwargs["session_config"] = WorkerSessionConfig()
    if args.activity_poller_autoscale_max is not None:
        worker_kwargs["activity_task_poller_behavior"] = PollerBehaviorAutoscaling(
            maximum=args.activity_poller_autoscale_max
        )
    elif args.max_concurrent_activity_pollers is not None:
        worker_kwargs[
            "max_concurrent_activity_task_polls"
        ] = args.max_concurrent_activity_pollers
    else:
        worker_kwargs["max_concurrent_activity_task_polls"] = DEFAULT_POLLER_COUNT
    if args.workflow_poller_autoscale_max is not None:
        worker_kwargs["workflow_task_poller_behavior"] = PollerBehaviorAutoscaling(
            maximum=args.workflow_poller_autoscale_max
        )
    elif args.max_concurrent_workflow_pollers is not None:
        worker_kwargs[
            "max_concurrent_workflow_task_polls"
        ] = args.max_concurrent_workflow_pollers
    else:
        worker_kwargs["max_concurrent_workflow_task_polls"] = DEFAULT_POLLER_COUNT
    if args.max_concurrent_activities is not None:
        worker_kwargs["max_concurrent_activities"] = args.max_concurrent_activities
    if args.max_concurrent_workflow_tasks is not None:
        worker_kwargs[
            "max_concurrent_workflow_tasks"
        ] = args.max_concurrent_workflow_tasks
    if args.activities_per_second is not None:
        worker_kwargs["max_activities_per_second"] = args.activities_per_second
    return worker_kwargs
