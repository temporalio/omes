"""Print one line of structural counts per workflow history JSON file.

Usage: python3 history_counts.py FILE_OR_DIR...
Works on omes --export-histories-dir output and on `temporal workflow show -o json`.
"""
import glob
import json
import os
import sys

COUNTED = {
    "ACTIVITY_TASK_SCHEDULED": "act",
    "TIMER_STARTED": "t_start",
    "TIMER_FIRED": "t_fire",
    "TIMER_CANCELED": "t_cancel",
    "MARKER_RECORDED": "markers",
    "WORKFLOW_EXECUTION_SIGNALED": "signals",
    "WORKFLOW_EXECUTION_UPDATE_COMPLETED": "updates",
}

CLOSED = {"COMPLETED", "FAILED", "CANCELED", "TERMINATED", "TIMED_OUT", "CONTINUED_AS_NEW"}


def counts(path):
    events = json.load(open(path))["events"]
    row = {name: 0 for name in COUNTED.values()}
    row["type"] = events[0]["workflowExecutionStartedEventAttributes"]["workflowType"]["name"]
    row["max_attempt"] = 1
    for e in events:
        kind = e["eventType"].removeprefix("EVENT_TYPE_")
        if kind in COUNTED:
            row[COUNTED[kind]] += 1
        if kind == "ACTIVITY_TASK_STARTED":
            row["max_attempt"] = max(row["max_attempt"], int(e["activityTaskStartedEventAttributes"].get("attempt", 1)))
    row["events"] = len(events)
    last = events[-1]["eventType"].removeprefix("EVENT_TYPE_WORKFLOW_EXECUTION_")
    row["end"] = last if last in CLOSED else "OPEN"
    return row


def main(args):
    paths = []
    for a in args:
        paths += sorted(glob.glob(os.path.join(a, "**", "*.json"), recursive=True)) if os.path.isdir(a) else [a]
    for p in paths:
        r = counts(p)
        print(" ".join(f"{k}={r[k]}" for k in ["type", "events", "act", "t_start", "t_fire", "t_cancel", "markers", "signals", "updates", "max_attempt", "end"]))


if __name__ == "__main__":
    main(sys.argv[1:])
