from __future__ import annotations

import asyncio
from dataclasses import dataclass, field

from temporalio import workflow
from temporalio.exceptions import ApplicationError

with workflow.unsafe.imports_passed_through():
    from . import api
    from .config import ActivitySpec


@dataclass(frozen=True)
class _OrbitVmParams:
    lifetime_timer_ms: int = 0
    first_idle_timer_ms: int = 0
    idle_timer_ms: int = 0
    poll_timer_ms: int = 0
    polls: list[int] = field(default_factory=list)
    poll: ActivitySpec = field(default_factory=ActivitySpec)
    poll_retry: ActivitySpec = field(default_factory=ActivitySpec)
    prepare: ActivitySpec = field(default_factory=ActivitySpec)
    work: ActivitySpec = field(default_factory=ActivitySpec)
    notify: ActivitySpec = field(default_factory=ActivitySpec)
    finish: ActivitySpec = field(default_factory=ActivitySpec)
    idle: ActivitySpec = field(default_factory=ActivitySpec)


@api.register("OrbitVmOnDemandWorkflow")
class OrbitVmOnDemandWorkflow:
    def __init__(self) -> None:
        self._arrived = 0
        self._released = 0
        self._waited = 0

    @workflow.update
    async def prepare_turn(self, _payload: bytes) -> None:
        await self._hold_update()

    @workflow.update
    async def track_child_turn(self, _payload: bytes) -> None:
        await self._hold_update()

    async def _hold_update(self) -> None:
        index = self._arrived
        self._arrived += 1
        await workflow.wait_condition(lambda: self._released > index)

    async def _wait_for_update(self) -> None:
        self._waited += 1
        await workflow.wait_condition(lambda: self._arrived >= self._waited)

    @workflow.run
    async def run(self, in_: api.Input) -> None:
        params = api.decode_params(in_, _OrbitVmParams)
        if len(params.polls) != 5 or params.polls[1] < 1 or params.polls[4] < 1:
            raise ApplicationError(
                f"polls must have 5 entries, entries 1 and 4 >= 1: {params.polls}"
            )
        scale = in_.time_scale

        def timer(ms: int) -> asyncio.Future[None]:
            return api.new_timer(scale, ms)

        def start(spec: ActivitySpec) -> workflow.ActivityHandle[bytes]:
            return api.start_activity(scale, spec)

        async def poll_loop(
            count: int, first: asyncio.Future[None] | None = None
        ) -> None:
            for i in range(count):
                if i == 0 and first is not None:
                    await first
                else:
                    await timer(params.poll_timer_ms)
                await start(params.poll)

        for change_id in ("p1", "p2", "p3", "p4"):
            await api.version(change_id)
        lifetime = timer(params.lifetime_timer_ms)
        startup_poll = start(params.poll)
        idle = timer(params.first_idle_timer_ms)
        await startup_poll
        for i in range(params.polls[0]):
            await timer(params.poll_timer_ms)
            await start(params.poll)
            if i == 0:
                await api.version("p5")

        # Turn 1. Leave its poll timer running until turn 2 prepares.
        await self._wait_for_update()
        await api.version("p6")
        await start(params.prepare)
        lifetime.cancel()
        work = start(params.work)
        await start(params.poll)
        poll_timer = timer(params.poll_timer_ms)
        idle.cancel()
        await work
        await api.version("p7")
        notify = start(params.notify)
        self._released += 1
        await start(params.finish)
        await notify
        idle = timer(params.idle_timer_ms)

        # Turn 2. Start the maintenance loop timer alongside work.
        await self._wait_for_update()
        await start(params.prepare)
        poll_timer.cancel()
        await start(params.poll)
        loop_timer = timer(params.poll_timer_ms)
        await start(params.work)
        await api.version("p8")
        notify = start(params.notify)
        lifetime = timer(params.lifetime_timer_ms)
        self._released += 1
        idle.cancel()
        await start(params.finish)
        await notify
        idle_fire = timer(params.idle_timer_ms)
        await poll_loop(params.polls[1], loop_timer)
        await idle_fire
        await start(params.idle)

        # Turn 3. Leave the retried poll running across the first child turn.
        await self._wait_for_update()
        await start(params.prepare)
        lifetime.cancel()
        work = start(params.work)
        await start(params.poll)
        loop_timer = timer(params.poll_timer_ms)
        await work
        await api.version("p9")
        notify = start(params.notify)
        lifetime = timer(params.lifetime_timer_ms)
        idle = timer(params.idle_timer_ms)
        self._released += 1
        await notify
        await loop_timer
        retry_poll = start(params.poll_retry)

        await self._wait_for_update()
        await start(params.prepare)
        self._released += 1
        await retry_poll
        await start(params.poll)
        await poll_loop(params.polls[2])

        await self._wait_for_update()
        await start(params.prepare)
        self._released += 1
        await start(params.poll)
        await poll_loop(params.polls[3])
        idle.cancel()

        # Turn 4. The lifetime timer at the end stays pending at synthetic completion.
        await self._wait_for_update()
        await start(params.prepare)
        lifetime.cancel()
        work = start(params.work)
        await start(params.poll)
        loop_timer = timer(params.poll_timer_ms)
        await work
        await api.version("p10")
        notify = start(params.notify)
        timer(params.lifetime_timer_ms)
        finish = start(params.finish)
        self._released += 1
        await notify
        await finish
        idle_fire = timer(params.idle_timer_ms)
        await poll_loop(params.polls[4], loop_timer)
        await idle_fire
        await start(params.idle)
        await workflow.wait_condition(workflow.all_handlers_finished)
