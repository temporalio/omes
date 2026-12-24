from __future__ import annotations

import argparse
import asyncio
import os
import signal
import unittest
from collections.abc import Awaitable, Callable, Sequence
from datetime import timedelta
from typing import cast
from unittest.mock import AsyncMock, Mock, create_autospec, patch

from temporalio.client import Client
from temporalio.common import VersioningBehavior, WorkerDeploymentVersion
from temporalio.worker import Worker, WorkerDeploymentConfig

from harness import worker


class FakeWorker:
    def __init__(self, on_run: Callable[[], Awaitable[None]]) -> None:
        self._on_run = on_run
        self.run_calls = 0
        self.shutdown_calls = 0

    async def run(self) -> None:
        self.run_calls += 1
        await self._on_run()

    async def shutdown(self) -> None:
        self.shutdown_calls += 1


class HarnessWorkerTests(unittest.IsolatedAsyncioTestCase):
    async def test_run_passes_shared_client_and_context_to_each_worker_factory(
        self,
    ) -> None:
        client = create_autospec(Client, instance=True, spec_set=True)
        config = object()
        created_workers = [object(), object()]
        worker_factory = Mock(side_effect=created_workers)
        client_factory = AsyncMock(return_value=client)
        run_workers = AsyncMock()

        with (
            patch.object(
                worker, "build_client_config", autospec=True, return_value=config
            ) as build_client_config,
            patch.object(worker, "_run_workers", new=run_workers),
        ):
            await worker._run(
                worker_factory,
                client_factory,
                asyncio.Event(),
                [
                    "--task-queue",
                    "omes",
                    "--task-queue-suffix-index-start",
                    "1",
                    "--task-queue-suffix-index-end",
                    "2",
                ],
            )

        build_client_config.assert_called_once_with(
            server_address="localhost:7233",
            namespace="default",
            auth_header="",
            tls=False,
            tls_cert_path="",
            tls_key_path="",
            prom_listen_address=None,
            worker_heartbeat_interval=None,
        )
        client_factory.assert_awaited_once_with(config)
        run_workers.assert_awaited_once_with(created_workers, unittest.mock.ANY)
        self.assertEqual(worker_factory.call_count, 2)
        first_client, first_context = worker_factory.call_args_list[0].args
        second_client, second_context = worker_factory.call_args_list[1].args
        self.assertIs(first_client, client)
        self.assertIs(second_client, client)
        self.assertEqual(first_context.task_queue, "omes-1")
        self.assertEqual(second_context.task_queue, "omes-2")

    async def test_run_workers_shuts_down_all_workers_when_one_fails(self) -> None:
        async def fail_immediately() -> None:
            raise RuntimeError("boom")

        async def succeed_immediately() -> None:
            return None

        failing_worker = FakeWorker(fail_immediately)
        successful_worker = FakeWorker(succeed_immediately)

        with self.assertRaisesRegex(RuntimeError, "boom"):
            await worker._run_workers(
                [cast(Worker, failing_worker), cast(Worker, successful_worker)],
                asyncio.Event(),
            )

        self.assertEqual(failing_worker.run_calls, 1)
        self.assertEqual(successful_worker.run_calls, 1)
        self.assertEqual(failing_worker.shutdown_calls, 1)
        self.assertEqual(successful_worker.shutdown_calls, 1)

    async def test_run_adds_control_worker_with_only_die(self) -> None:
        client = create_autospec(Client, instance=True, spec_set=True)
        app_worker = object()
        run_workers = AsyncMock()

        with (
            patch.object(worker, "build_client_config", autospec=True),
            patch.object(worker, "Worker", autospec=True) as worker_class,
            patch.object(worker, "_run_workers", new=run_workers),
        ):
            await worker._run(
                Mock(return_value=app_worker),
                AsyncMock(return_value=client),
                asyncio.Event(),
                ["--task-queue", "omes", "--identity", "A", "--control-queue", "true"],
            )

        worker_class.assert_called_once_with(
            client, task_queue="omes-ctl-A", activities=[worker.die], identity="A"
        )
        run_workers.assert_awaited_once_with(
            [app_worker, worker_class.return_value], unittest.mock.ANY
        )

    async def test_run_rejects_control_queue_without_identity(self) -> None:
        with self.assertRaisesRegex(ValueError, "--control-queue requires --identity"):
            await worker._run(
                Mock(), AsyncMock(), asyncio.Event(), ["--control-queue", "true"]
            )

    async def test_run_passes_heartbeat_interval_to_client_config(self) -> None:
        with (
            patch.object(
                worker, "build_client_config", autospec=True
            ) as build_client_config,
            patch.object(worker, "_run_workers", new=AsyncMock()),
        ):
            await worker._run(
                Mock(), AsyncMock(), asyncio.Event(), ["--heartbeat-interval", "1m30s"]
            )

        self.assertEqual(
            build_client_config.call_args.kwargs["worker_heartbeat_interval"],
            timedelta(seconds=90),
        )

    def test_auth_header_falls_back_to_env_var_with_tls(self) -> None:
        parser = worker._build_parser()
        with patch.dict(os.environ, {worker.AUTH_HEADER_ENV_VAR: "Bearer env"}):
            for flags, want in [
                (["--tls=true"], "Bearer env"),
                (["--tls=true", "--auth-header="], "Bearer env"),
                (["--tls=true", "--auth-header=Bearer flag"], "Bearer flag"),
                ([], ""),
            ]:
                with self.subTest(flags=flags):
                    args = parser.parse_args(flags)
                    self.assertEqual(
                        worker.resolve_auth_header(args.auth_header, args.tls), want
                    )
        with patch.dict(os.environ, clear=True):
            self.assertEqual(worker.resolve_auth_header("", True), "")

    def test_parse_duration(self) -> None:
        self.assertEqual(worker._parse_duration("1s"), timedelta(seconds=1))
        self.assertEqual(worker._parse_duration("1.5s"), timedelta(seconds=1.5))
        self.assertEqual(worker._parse_duration("500ms"), timedelta(milliseconds=500))
        for value in ["", "1", "1x", "s", "1s "]:
            with self.subTest(value=value), self.assertRaises(
                argparse.ArgumentTypeError
            ):
                worker._parse_duration(value)

    def test_build_worker_kwargs_sets_deployment_config(self) -> None:
        parser = worker._build_parser()
        for flags, behavior in [
            ([], VersioningBehavior.AUTO_UPGRADE),
            (["--default-versioning-behavior", "pinned"], VersioningBehavior.PINNED),
        ]:
            with self.subTest(flags=flags):
                kwargs = worker._build_worker_kwargs(
                    parser.parse_args(
                        ["--deployment-name", "d", "--deployment-build-id", "v1"]
                        + flags
                    )
                )
                self.assertEqual(
                    kwargs["deployment_config"],
                    WorkerDeploymentConfig(
                        version=WorkerDeploymentVersion(
                            deployment_name="d", build_id="v1"
                        ),
                        use_worker_versioning=True,
                        default_versioning_behavior=behavior,
                    ),
                )
        self.assertNotIn(
            "deployment_config", worker._build_worker_kwargs(parser.parse_args([]))
        )

    def test_build_worker_kwargs_rejects_bad_deployment_flags(self) -> None:
        parser = worker._build_parser()
        for argv, message in [
            (
                [
                    "--deployment-name",
                    "d",
                    "--deployment-build-id",
                    "v1",
                    "--build-id",
                    "b",
                ],
                "mutually exclusive",
            ),
            (["--deployment-name", "d"], "--deployment-build-id is required"),
            (["--deployment-build-id", "v1"], "requires --deployment-name"),
        ]:
            with self.subTest(argv=argv), self.assertRaisesRegex(ValueError, message):
                worker._build_worker_kwargs(parser.parse_args(argv))
        with self.assertRaisesRegex(ValueError, "--deployment-name"):
            worker._build_worker_kwargs(
                parser.parse_args(
                    ["--deployment-name", "d", "--deployment-build-id", "v1"]
                ),
                "some-profile",
            )
        with self.assertRaises(argparse.ArgumentTypeError):
            worker._parse_versioning_behavior("sometimes")


class HarnessWorkerCliTests(unittest.TestCase):
    def test_signals_interrupt_run(self) -> None:
        # The run only completes if a handler set the event; without one, SIGINT raises
        # KeyboardInterrupt inside it and SIGTERM kills the test process.
        completed: list[int] = []
        for signum in (signal.SIGINT, signal.SIGTERM):

            async def run(
                worker_factory: object,
                client_factory: object,
                interrupt_event: asyncio.Event,
                argv: Sequence[str],
                worker_profile: str | None = None,
            ) -> None:
                os.kill(os.getpid(), signum)
                await asyncio.wait_for(interrupt_event.wait(), timeout=5)
                completed.append(signum)

            with self.subTest(signal=signum), patch.object(worker, "_run", new=run):
                worker.run_worker_cli(Mock(), AsyncMock(), [])
                self.assertEqual(completed[-1:], [signum])
