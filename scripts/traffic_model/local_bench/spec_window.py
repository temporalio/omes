"""Summarize a run_speculative.sh window: metric deltas and server CPU between two snapshots.

Usage: python3 spec_window.py WINDOW_DIR   (prints JSON)
"""
import json
import re
import sys
from collections import defaultdict
from pathlib import Path

LINE = re.compile(r'^(\w+)\{(.*)\} (\S+)$')
LABEL = re.compile(r'(\w+)="((?:[^"\\]|\\.)*)"')


def sums(text, *, per_series=False):
    """Sum counters by metric dimensions, optionally retaining the full label set."""
    out = defaultdict(float)
    for line in text.splitlines():
        m = LINE.match(line)
        if not m or m[1].endswith(("_bucket", "_sum", "_count")):
            continue
        labels = dict(LABEL.findall(m[2]))
        key = (m[1], labels.get("service_name", ""), labels.get("operation", ""), labels.get("task_type", ""))
        if per_series:
            key += (tuple(sorted(labels.items())),)
        out[key] += float(m[3])
    return out


def cpu_seconds(text):
    # ps -o time= on macOS: [H:]M:SS.ss
    seconds = 0.0
    for part in text.strip().split(":"):
        seconds = seconds * 60 + float(part)
    return seconds


def delta(a, b, name, service="", operation=None, task_type=None):
    return sum(v - a.get(k, 0) for k, v in b.items()
               if k[0] == name and (not service or k[1] == service)
               and (operation is None or k[2] == operation) and (task_type is None or k[3] == task_type))


def summarize(d):
    read = lambda f: (d / f).read_text()
    a, b = sums(read("metrics.start.txt")), sums(read("metrics.end.txt"))
    starts = sum(delta(a, b, "service_requests", "frontend", op)
                 for op in ("StartWorkflowExecution", "SignalWithStartWorkflowExecution"))
    closes = delta(a, b, "workflow_success", "history")
    wft = delta(a, b, "service_requests", "frontend", "RespondWorkflowTaskCompleted")
    persistence = delta(a, b, "persistence_requests")
    cpu = cpu_seconds(read("cpu.end.txt")) - cpu_seconds(read("cpu.start.txt"))
    seconds = int(read("time.end.txt")) - int(read("time.start.txt"))
    return {
        "window_s": seconds, "starts": starts, "closes": closes, "server_cpu_s": round(cpu, 2),
        "server_cpu_ms_per_close": round(1000 * cpu / closes, 1) if closes else None,
        "persistence_per_start": round(persistence / starts, 1) if starts else None,
        "wft_completed_per_start": round(wft / starts, 2) if starts else None,
        "activity_matching_polls": delta(a, b, "poll_success", "matching", task_type="Activity"),
        "activity_eager": delta(a, b, "activity_eager_execution"),
        "wft_completed": wft, "persistence_requests": persistence,
    }


assert cpu_seconds("1:02.50") == 62.5 and cpu_seconds("1:00:00.00") == 3600
if __name__ == "__main__":
    print(json.dumps(summarize(Path(sys.argv[1])), indent=1))
