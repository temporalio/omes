"""Per-type workflow-task and speculation counts for exported histories.

Usage: python3 speculative_counts.py DIR...   (omes --export-histories-dir output)

A speculative activity or timer that resolved before its Workflow Task committed has its
result event before that task's WORKFLOW_TASK_COMPLETED (ordered history). Anything else
was run by the server: in a speculative run, that is a handoff.
"""
import glob
import json
import os
import sys
from collections import defaultdict

RESULTS = {
    "ACTIVITY_TASK_COMPLETED": "activityTaskCompletedEventAttributes",
    "ACTIVITY_TASK_FAILED": "activityTaskFailedEventAttributes",
    "ACTIVITY_TASK_TIMED_OUT": "activityTaskTimedOutEventAttributes",
}
COLUMNS = ["events", "wft", "wft_failed", "act", "act_in_task", "t_fire", "t_in_task"]


def counts(events):
    row = dict.fromkeys(COLUMNS, 0)
    row["events"] = len(events)
    committed_by = {}  # command event ID -> WORKFLOW_TASK_COMPLETED event ID
    timers = {}
    for e in events:
        kind, eid = e["eventType"].removeprefix("EVENT_TYPE_"), int(e["eventId"])
        if kind == "WORKFLOW_TASK_COMPLETED":
            row["wft"] += 1
        elif kind in ("WORKFLOW_TASK_FAILED", "WORKFLOW_TASK_TIMED_OUT"):
            row["wft_failed"] += 1
        elif kind == "ACTIVITY_TASK_SCHEDULED":
            row["act"] += 1
            committed_by[eid] = int(e["activityTaskScheduledEventAttributes"]["workflowTaskCompletedEventId"])
        elif kind == "TIMER_STARTED":
            attrs = e["timerStartedEventAttributes"]
            timers[attrs["timerId"]] = int(attrs["workflowTaskCompletedEventId"])
        elif kind in RESULTS:
            # Only the final attempt has an event; count each activity once.
            scheduled = int(e[RESULTS[kind]]["scheduledEventId"])
            row["act_in_task"] += eid < committed_by[scheduled]
        elif kind == "TIMER_FIRED":
            row["t_fire"] += 1
            row["t_in_task"] += eid < timers[e["timerFiredEventAttributes"]["timerId"]]
    return row


def main(dirs):
    by_type = defaultdict(list)
    for d in dirs:
        for path in sorted(glob.glob(os.path.join(d, "**", "*.json"), recursive=True)):
            events = json.load(open(path))["events"]
            name = events[0]["workflowExecutionStartedEventAttributes"]["workflowType"]["name"]
            by_type[name].append(counts(events))
    print("| type | n | " + " | ".join(COLUMNS) + " | handoffs |")
    print("|---|---:|" + "---:|" * (len(COLUMNS) + 1))
    for name, rows in sorted(by_type.items()):
        mean = {c: sum(r[c] for r in rows) / len(rows) for c in COLUMNS}
        mean["handoffs"] = mean["act"] - mean["act_in_task"] + mean["t_fire"] - mean["t_in_task"]
        cells = " | ".join(f"{mean[c]:g}" for c in COLUMNS + ["handoffs"])
        print(f"| {name} | {len(rows)} | {cells} |")


def _self_check():
    ev = lambda i, k, **a: {"eventId": str(i), "eventType": "EVENT_TYPE_" + k, **a}
    sched = lambda i, wft: ev(i, "ACTIVITY_TASK_SCHEDULED", activityTaskScheduledEventAttributes={"workflowTaskCompletedEventId": str(wft)})
    done = lambda i, s: ev(i, "ACTIVITY_TASK_COMPLETED", activityTaskCompletedEventAttributes={"scheduledEventId": str(s)})
    # Activity 2 resolves inside task 4; activity 5 is handed off and completes at 6.
    row = counts([ev(1, "WORKFLOW_TASK_STARTED"), sched(2, 4), done(3, 2), ev(4, "WORKFLOW_TASK_COMPLETED"),
                  sched(5, 4), done(6, 5)])
    assert (row["act"], row["act_in_task"], row["wft"]) == (2, 1, 1), row


_self_check()
if __name__ == "__main__":
    main(sys.argv[1:])
