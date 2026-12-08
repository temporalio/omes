"""Seeded worker outages: a supervisor kills/restarts or stops/resumes its worker.

TRAFFICPROFILE_OUTAGE_AVAILABILITY  per-worker availability in (0, 1), e.g. 0.99; unset = no outages
TRAFFICPROFILE_OUTAGE_DOWNTIMES_S   comma-separated seconds, sampled uniformly (default 30,180,300)
TRAFFICPROFILE_OUTAGE_MODE          kill or stop (default kill)
TRAFFICPROFILE_OUTAGE_START         Unix time the schedule starts from (default: now)
TRAFFICPROFILE_OUTAGE_SEED          schedule seed (default "1")
TRAFFICPROFILE_OUTAGE_INSTANCES     comma-separated names of all workers in the fleet (default: this one)
TRAFFICPROFILE_OUTAGE_INSTANCE      this worker's name (default "worker")

One fleet-wide timeline of non-overlapping outages; each outage hits one worker picked at random, so
two workers are never down at once. Gaps between outages are exponential, sized so each worker's
long-run availability is A. Workers sharing these values (e.g. the same fleet in two arms) compute
the same wall-clock schedule, so they crash and restart together.
"""

from __future__ import annotations

import os
import random
import signal
import subprocess
import sys
import time
from collections.abc import Iterator, Sequence
from itertools import chain
from math import isfinite
from statistics import mean

AVAILABILITY = "TRAFFICPROFILE_OUTAGE_AVAILABILITY"


def enabled() -> bool:
    return bool(os.environ.get(AVAILABILITY))


def schedule(
    availability: float,
    downtimes_s: Sequence[float],
    start: float,
    seed: str,
    instances: Sequence[str],
) -> Iterator[tuple[float, float, str]]:
    """Yield (outage time, downtime seconds, instance) forever."""
    # Fraction of time some worker is down; each of the N workers is down 1/N of that.
    fleet_down = len(instances) * (1 - availability)
    if (
        not 0 < availability < 1
        or not instances
        or len(set(instances)) != len(instances)
        or fleet_down >= 1
        or not downtimes_s
        or not all(isfinite(down) and down > 0 for down in downtimes_s)
    ):
        raise ValueError(
            f"need a unique nonempty fleet, positive finite downtimes and 0 < "
            f"{len(instances)} x (1 - availability) < 1, got {availability}, {downtimes_s}"
        )
    rng = random.Random(seed)
    mean_gap_s = mean(downtimes_s) * (1 - fleet_down) / fleet_down
    at = start
    while True:
        at += rng.expovariate(1 / mean_gap_s)
        who = rng.choice(instances)
        down = rng.choice(downtimes_s) if len(downtimes_s) > 1 else downtimes_s[0]
        yield at, down, who
        at += down


def _log(message: str) -> None:
    print(f"trafficprofile outage: {message}", flush=True)


def _wait_until(child: subprocess.Popen[bytes], deadline: float) -> int | None:
    """Return the child's exit code if it exits before the wall-clock deadline, else None."""
    # Short slices: macOS coalesces long background timers and fired a single long wait 15-17 s late.
    while (remaining := deadline - time.time()) > 0:
        try:
            return child.wait(timeout=min(remaining, 0.5))
        except subprocess.TimeoutExpired:
            pass
    return None


def supervise(command: Sequence[str]) -> int:
    """Run command as the worker and apply the outage schedule from the environment.

    Returns the worker's exit code once it exits on its own or after a forwarded SIGINT/SIGTERM.
    """
    availability = float(os.environ[AVAILABILITY])
    downtimes_text = os.environ.get("TRAFFICPROFILE_OUTAGE_DOWNTIMES_S") or "30,180,300"
    downtimes_text = ",".join(part.strip() for part in downtimes_text.split(","))
    downtimes = tuple(map(float, downtimes_text.split(",")))
    mode = os.environ.get("TRAFFICPROFILE_OUTAGE_MODE") or "kill"
    if mode not in {"kill", "stop"}:
        raise ValueError("TRAFFICPROFILE_OUTAGE_MODE must be kill or stop")
    start = float(os.environ.get("TRAFFICPROFILE_OUTAGE_START") or time.time())
    if not isfinite(start):
        raise ValueError("TRAFFICPROFILE_OUTAGE_START must be finite")
    seed = os.environ.get("TRAFFICPROFILE_OUTAGE_SEED") or "1"
    me = os.environ.get("TRAFFICPROFILE_OUTAGE_INSTANCE") or "worker"
    fleet = (os.environ.get("TRAFFICPROFILE_OUTAGE_INSTANCES") or me).split(",")
    if me not in fleet:
        raise ValueError(f"outage instance {me!r} is not in {fleet}")
    timeline = schedule(availability, downtimes, start, seed, fleet)
    # Validate before launching a child.
    outages = (
        (at, down) for at, down, who in chain((next(timeline),), timeline) if who == me
    )
    # The child runs the plain worker.
    env = {k: v for k, v in os.environ.items() if k != AVAILABILITY}
    child: subprocess.Popen[bytes] | None = None
    shutdown_signal = 0

    def forward(signum: int, _frame: object) -> None:
        nonlocal shutdown_signal
        shutdown_signal = signum
        if child is not None:
            if mode == "stop":
                child.send_signal(signal.SIGCONT)
            child.send_signal(signum)

    signal.signal(signal.SIGINT, forward)
    signal.signal(signal.SIGTERM, forward)
    child = subprocess.Popen(command, env=env)
    if shutdown_signal:
        forward(shutdown_signal, None)
        return child.wait()
    _log(
        f"availability={availability} downtimes_s={downtimes_text} mode={mode} start={start:.0f} seed={seed}"
        f" instance={me} fleet={','.join(fleet)} pid={child.pid}"
    )
    for at, down in outages:
        if shutdown_signal:
            return child.wait()
        up_at = at + down
        if up_at <= time.time():
            continue
        if (code := _wait_until(child, at)) is not None:
            return code
        if shutdown_signal:
            return child.wait()
        if mode == "stop":
            child.send_signal(signal.SIGSTOP)
            # A shutdown signal may have arrived just before SIGSTOP.
            if shutdown_signal:
                child.send_signal(signal.SIGCONT)
                return child.wait()
            _log(
                f"stopped pid={child.pid} at={time.time():.3f} down_s={float(down)} mode=stop instance={me}"
            )
            if (code := _wait_until(child, up_at)) is not None:
                return code
            if shutdown_signal:
                return child.wait()
            child.send_signal(signal.SIGCONT)
            _log(f"resumed pid={child.pid} at={time.time():.3f} instance={me}")
            continue
        child.kill()
        child.wait()
        _log(
            f"killed pid={child.pid} at={time.time():.3f} down_s={float(down)} mode=kill instance={me}"
        )
        while not shutdown_signal and (remaining := up_at - time.time()) > 0:
            time.sleep(min(remaining, 0.1))
        if shutdown_signal:
            return 128 + shutdown_signal
        child = subprocess.Popen(command, env=env)
        if shutdown_signal:
            forward(shutdown_signal, None)
            return child.wait()
        _log(f"restarted pid={child.pid} at={time.time():.3f} instance={me}")
    raise AssertionError("unreachable")


def supervise_worker(argv: Sequence[str]) -> int:
    """Re-run this worker command line (registry argv) as a supervised child."""
    return supervise([sys.executable, "-m", "apps.registry", *argv])
