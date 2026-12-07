from __future__ import annotations

import itertools
import os
import signal
import subprocess
import sys
import threading
import time
from pathlib import Path

import pytest

from apps.trafficprofile import outage

FLEET = tuple(
    f"{source}-w{k}"
    for source in ("automations-us-prod", "flora-us-prod")
    for k in range(3)
)


def test_schedule_is_seeded_one_at_a_time_and_meets_availability() -> None:
    downtimes = (30, 180, 300)
    first = list(
        itertools.islice(outage.schedule(0.99, downtimes, 1000.0, "1", FLEET), 50)
    )
    again = list(
        itertools.islice(outage.schedule(0.99, downtimes, 1000.0, "1", FLEET), 50)
    )
    other = list(
        itertools.islice(outage.schedule(0.99, downtimes, 1000.0, "2", FLEET), 50)
    )
    assert first == again
    assert first != other
    assert {down for _, down, _ in first} == set(downtimes)
    # Never two workers down at once.
    assert all(b[0] >= a[0] + a[1] for a, b in itertools.pairwise(first))

    outages = list(
        itertools.islice(outage.schedule(0.99, downtimes, 0.0, "1", FLEET), 50000)
    )
    end = outages[-1][0] + outages[-1][1]
    for name in FLEET:
        down = sum(d for _, d, who in outages if who == name)
        assert down / end == pytest.approx(0.01, rel=0.05)


@pytest.mark.parametrize(
    "availability,downtimes,fleet",
    [
        (0, (30,), FLEET),
        (1, (30,), FLEET),
        (0.99, (0,), FLEET),
        (0.99, (float("inf"),), FLEET),
        (0.99, (), FLEET),
        (0.99, (30,), ()),
        (0.83, (30,), FLEET),
    ],
)
def test_schedule_rejects_bad_settings(
    availability: float, downtimes: tuple[float, ...], fleet: tuple[str, ...]
) -> None:
    with pytest.raises(ValueError):
        next(outage.schedule(availability, downtimes, 0.0, "1", fleet))


def test_supervise_kills_restarts_and_forwards_sigterm(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    starts = tmp_path / "starts"
    child = f"open({str(starts)!r}, 'a').write('x'); import time; time.sleep(60)"
    monkeypatch.setenv(outage.AVAILABILITY, "0.6")
    monkeypatch.setenv("TRAFFICPROFILE_OUTAGE_DOWNTIMES_S", "0.1")
    monkeypatch.delenv("TRAFFICPROFILE_OUTAGE_MODE", raising=False)
    monkeypatch.setenv("TRAFFICPROFILE_OUTAGE_START", str(time.time()))
    monkeypatch.setenv("TRAFFICPROFILE_OUTAGE_INSTANCE", FLEET[-1])
    monkeypatch.setenv("TRAFFICPROFILE_OUTAGE_INSTANCES", ",".join(FLEET[-2:]))
    handlers = {s: signal.getsignal(s) for s in (signal.SIGINT, signal.SIGTERM)}
    timer = threading.Timer(3, os.kill, (os.getpid(), signal.SIGTERM))
    timer.start()
    try:
        code = outage.supervise([sys.executable, "-c", child])
    finally:
        timer.cancel()
        for s, handler in handlers.items():
            signal.signal(s, handler)
    # SIGTERM is forwarded to the running worker, or ends the supervisor during a downtime.
    assert code in (-signal.SIGTERM, 128 + signal.SIGTERM)
    assert len(starts.read_text()) >= 3
    logs = capsys.readouterr().out.splitlines()
    assert any(
        "killed pid=" in line and f"down_s=0.1 mode=kill instance={FLEET[-1]}" in line
        for line in logs
    )
    assert any(
        "restarted pid=" in line and line.endswith(f"instance={FLEET[-1]}")
        for line in logs
    )


@pytest.mark.parametrize("shutdown_during_stop", [False, True])
def test_stop_resumes_the_same_child_including_at_shutdown(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    shutdown_during_stop: bool,
) -> None:
    marker = tmp_path / "terminated"
    child = (
        "import os, signal, time; "
        f"signal.signal(signal.SIGTERM, lambda *_: open({str(marker)!r}, 'w').write(str(os.getpid())) and exit(0)); "
        "time.sleep(60)"
    )
    monkeypatch.setenv(outage.AVAILABILITY, "0.99")
    monkeypatch.setenv("TRAFFICPROFILE_OUTAGE_MODE", "stop")
    monkeypatch.setenv("TRAFFICPROFILE_OUTAGE_INSTANCE", FLEET[-1])
    down = 60.0 if shutdown_during_stop else 0.5
    signals = tmp_path / "signals"
    supervisor = (
        "import sys, time; from apps.trafficprofile import outage; "
        f"signals = open({str(signals)!r}, 'w', buffering=1); "
        "sys.addaudithook(lambda event, args: signals.write(str(int(args[1])) + '\\n') "
        "if event == 'os.kill' else None); "
        f"start = time.time(); outage.schedule = lambda *_: iter([(start + 0.3, {down}, {FLEET[-1]!r}), "
        f"(start + 60, {down}, {FLEET[-1]!r})]); "
        f"sys.exit(outage.supervise([sys.executable, '-c', {child!r}]))"
    )
    log = tmp_path / "supervisor.log"
    with log.open("w") as output, subprocess.Popen(
        [sys.executable, "-c", supervisor], stdout=output, start_new_session=True
    ) as process:
        try:
            deadline = time.monotonic() + 5
            event = "stopped" if shutdown_during_stop else "resumed"
            while f"trafficprofile outage: {event} pid=" not in log.read_text():
                assert process.poll() is None, log.read_text()
                assert time.monotonic() < deadline, log.read_text()
                time.sleep(0.01)
            process.terminate()
            assert process.wait(timeout=5) == 0
        finally:
            if process.poll() is None:
                os.killpg(process.pid, signal.SIGKILL)
    pid = marker.read_text()
    logs = log.read_text().splitlines()
    assert any(
        f"stopped pid={pid} " in line and f"mode=stop instance={FLEET[-1]}" in line
        for line in logs
    )
    assert any(f"resumed pid={pid} " in line for line in logs) != shutdown_during_stop
    sent = list(map(int, signals.read_text().splitlines()))
    assert sent[0] == signal.SIGSTOP
    assert sent[-2:] == [signal.SIGCONT, signal.SIGTERM]
