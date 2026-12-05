from __future__ import annotations

import asyncio
import json
from contextlib import suppress
from datetime import datetime, timezone
from pathlib import Path
from time import monotonic
from typing import Any

from temporalio.client import Client, WorkflowExecutionStatus, WorkflowHandle
from temporalio.exceptions import WorkflowAlreadyStartedError

from harness import ProjectExecuteContext, ProjectInitContext

from . import api
from .activity import random_bytes
from .api import Input, scaled, scaled_floor_1s
from .config import Profile, ProjectConfig, parse_config


class Driver:
    def __init__(self) -> None:
        self._config: ProjectConfig | None = None
        self._records_lock = asyncio.Lock()

    async def init(self, _client: Client, context: ProjectInitContext) -> None:
        config = parse_config(context.config_json)
        if config.speculative and not api.SPECULATIVE_SUPPORTED:
            raise ValueError(
                "speculative needs the sdk-python speculative-execution branch"
            )
        path = Path(config.records_path)
        path.parent.mkdir(parents=True, exist_ok=True)
        _append(path, "")
        self._config = config

    async def execute(self, client: Client, context: ProjectExecuteContext) -> None:
        config = self._config
        assert config is not None, "project driver must be initialized before Execute"
        profile = config.profiles[
            config.schedule[context.iteration % len(config.schedule)]
        ]
        workflow_id = f"{context.run.execution_id}-{profile.type}-{context.iteration}"
        path = Path(config.records_path)
        scale = config.time_scale
        workflow_input = Input(
            scale,
            profile.params,
            random_bytes(profile.input_bytes),
            speculative=config.speculative,
            speculative_max_ms=config.speculative_max_ms,
        )
        external = sorted(profile.external, key=lambda entry: entry.offset_ms)
        start_signal = (
            external.pop(0)
            if external and external[0].kind == "signal_with_start"
            else None
        )
        start_call = "signal_with_start" if start_signal is not None else "start"
        start_error: BaseException | None = None
        try:
            try:
                run = await client.start_workflow(
                    profile.type,
                    workflow_input,
                    id=workflow_id,
                    task_queue=context.task_queue,
                    run_timeout=scaled_floor_1s(profile.run_timeout_ms, scale) or None,
                    start_signal=start_signal.name
                    if start_signal is not None
                    else None,
                    start_signal_args=[random_bytes(start_signal.bytes)]
                    if start_signal is not None
                    else [],
                )
            except WorkflowAlreadyStartedError as error:
                if start_signal is not None:
                    raise
                # Go's default ExecuteWorkflow returns the existing run in this case.
                run = client.get_workflow_handle(workflow_id, run_id=error.run_id)
        except (Exception, asyncio.CancelledError) as error:
            start_error = error
            raise
        finally:
            await self._record(path, workflow_id, profile, start_call, start_error)

        begin = monotonic()
        if external:
            # Follow the current run for calls, including after continue-as-new.
            current = client.get_workflow_handle(workflow_id)
            for entry in external:
                await _sleep_until(
                    begin + scaled(entry.offset_ms, scale).total_seconds()
                )
                argument = random_bytes(entry.bytes)
                try:
                    if entry.kind == "update":
                        await current.execute_update(entry.name, argument)
                    else:
                        await current.signal(entry.name, argument)
                except (Exception, asyncio.CancelledError) as error:
                    await self._record(path, workflow_id, profile, entry.kind, error)
                    if isinstance(error, asyncio.CancelledError):
                        raise
                    if await _still_running(current):
                        with suppress(Exception):
                            await current.terminate(
                                reason=f"traffic driver: {entry.kind} {entry.name} failed"
                            )
                        raise RuntimeError(
                            f"{entry.kind} {entry.name}: {error}"
                        ) from error
                else:
                    await self._record(path, workflow_id, profile, entry.kind)

        # Defer history polling so it contributes minimal server load during the span.
        await _sleep_until(begin + scaled(profile.span_ms, scale).total_seconds())
        await run.result()

    async def _record(
        self,
        path: Path,
        workflow_id: str,
        profile: Profile,
        call: str,
        error: BaseException | None = None,
    ) -> None:
        record = {
            "ts": datetime.now(timezone.utc).isoformat().replace("+00:00", "Z"),
            "workflow_id": workflow_id,
            "type": profile.type,
            "variant": profile.variant,
            "call": call,
            "ok": error is None,
            "err": str(error) if error is not None else "",
        }
        # Let an append keep the lock until the file write completes, even on cancellation.
        await asyncio.shield(self._append_record(path, json.dumps(record) + "\n"))

    async def _append_record(self, path: Path, line: str) -> None:
        async with self._records_lock:
            with suppress(OSError):
                await asyncio.to_thread(_append, path, line)


def _append(path: Path, line: str) -> None:
    with path.open("a", encoding="utf-8") as records:
        records.write(line)


async def _sleep_until(deadline: float) -> None:
    delay = deadline - monotonic()
    if delay > 0:
        await asyncio.sleep(delay)


async def _still_running(handle: WorkflowHandle[Any, Any]) -> bool:
    try:
        description = await handle.describe()
    except Exception:
        return False
    return description.status == WorkflowExecutionStatus.RUNNING
