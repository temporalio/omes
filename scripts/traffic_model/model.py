"""Offline traffic model: per-type rates, quotas and schedules from a manifest, and
structural timelines extracted from workflow history exports.

CLI: python3 model.py extract --history-dir DIR --out FILE
     python3 model.py baseline --source NAME
     python3 model.py configure --source NAME --mode smoke|measured --scale 0.01 --chain-minutes 30
                      --duration 1h --seed N --out FILE [--variants sample|calibrated] [--records-path P]
     python3 model.py calibrate        (regenerates configs/profiles/<Type>.calibrated-*.json)

configure writes a project config (format: top of workers/go/apps/trafficprofile/config.go) from
configs/<NAME>.manifest.json and the profiles in configs/profiles/.
- smoke: schedule = one entry per manifest row (manifest order), time_scale SMOKE_TIME_SCALE[source], records_path =
  <repo>/smoke-out/<NAME>.records.jsonl.
- measured: time_scale = chain-minutes*60 / L, L = the longest profile "span_ms" (D3) rounded DOWN to whole
  minutes (this gives Flora exactly 0.05 and Automations 0.0081), unless --time-scale overrides it (1 = real time); n = round(runs/s * scale * duration);
  schedule = schedule(rows, n, seed). It prints --max-iterations-per-second (runs/s * scale) and
  --max-concurrent = ceil(1.25 * that rate * mean scaled lifetime), the mean over runs of span_ms * time_scale.
- --variants calibrated (step 3.2): each type that has calibrated files uses them instead of the sample.
  Weights live in the SCHEDULE: a type's quota is split between its floor and ceiling variant by the weights
  from calibrated_weights() (integers out of WEIGHT_DENOM), so repeat counts carry them. Types without
  calibrated files (Emoji, Setup, Recovery: one activity, nothing to vary) keep their sample profile.
  Calibrated variants are named "synthetic-floor" / "synthetic-ceiling". Their span_ms is the sample's
  (informational; lifetime and concurrency are then an over-estimate for short variants).
  Signal-With-Start, signal and continuation frequencies stay off.
  AutomationProcessor short path: its mandatory remote activities (sync, status, dispatch, final = 4) already
  exceed the dashboard mean 3.66, so only a floor variant (loads 0, weight 1) is emitted; mean = 4.00.
  Snapshot's two-point case (1 vs 74 cycles, ceiling weight ~1.2%) is a hypothesis; the Orbit ceiling
  (polls [50,30,30,33,30] = 200 activities) is a chosen upper point, also a hypothesis.

extract output format (JSON, no payload contents, identities, queue names or workflow IDs;
only structure, durations, attempts and byte lengths). All offsets and durations are
milliseconds; offsets are measured from the WORKFLOW_EXECUTION_STARTED event.

{"source_types": [<the ten type names>],
 "types": {<type name>: {
   "events": int, "workflow_tasks_completed": int,
   "prior": bool,          # run began through Continue-As-New (continuedExecutionRunId set)
   "open": bool,           # last event is not a workflow close event (truncated/open trace)
   "end": "OPEN" | "COMPLETED" | "FAILED" | "CONTINUED_AS_NEW" | ...,
   "span_ms": float,       # last event offset
   "remote_activities": int,                       # ACTIVITY_TASK_SCHEDULED
   "timers": {"started": int, "fired": int, "canceled": int},
   "markers": {"version": int, "local_activity": int},   # core_patch / core_local_activity
   "workflow_tasks": [     # completed workflow tasks in event order
     {"offset_ms": float,  # WORKFLOW_TASK_COMPLETED time
      "commands": [        # events this task produced, in event order; each has "cmd" and "offset_ms":
        {"cmd": "start_timer", "timer": <timerId>, "duration_ms": float},
        {"cmd": "cancel_timer", "timer": <timerId>},
        {"cmd": "schedule_activity", "activity": <index into "activities">},
        {"cmd": "marker", "name": "Version", "id": "v1"},         # change id -> ordinal placeholder
        {"cmd": "marker", "name": "LocalActivity", "data_bytes": int, "result_bytes": int},
        {"cmd": "update_accepted"|"update_completed", "update": <index into "inbound">},
        {"cmd": "completed"|"failed"|"continued_as_new"|... (lower-case close kind)}]}],
   "inbound": [            # signals and updates in event order
     {"kind": "signal"|"update", "name": str, "offset_ms": float, "input_bytes": int,
      "accepted_ms": float, "completed_ms": float}],   # last two only for updates
   "timer_fires": [{"timer": <timerId>, "offset_ms": float}],
   "activities": [         # in scheduled order; the type name is dropped
     {"scheduled_ms": float, "started_ms": float|null, "closed_ms": float|null,
      "close": "completed"|"failed"|"timed_out"|"canceled"|null, "attempt": int,
      "retry_policy": {initial_interval_ms, backoff_coefficient, maximum_interval_ms, maximum_attempts},
      "timeouts_ms": {schedule_to_close, schedule_to_start, start_to_close, heartbeat},
      "input_bytes": int, "output_bytes": int}]}}}

Signal/update names are kept only when listed in KEEP_NAMES, else replaced by "s1","s2",...
(order of first appearance within the type).
"""

import argparse
import base64
import glob
import json
import math
import os
import random
import re
import sys


def load_manifest(path):
    """Return the parsed manifest JSON (a dict with "source", "window_seconds", "rows")."""
    with open(path) as f:
        return json.load(f)


def rates(row, seconds):
    """Return {"runs_s": row["runs"] / seconds,
               "activities_s": row["activities"] / seconds,
               "actions_s": row["actions"] / seconds}."""
    return {
        "runs_s": row["runs"] / seconds,
        "activities_s": row["activities"] / seconds,
        "actions_s": row["actions"] / seconds,
    }


def quotas(rows, n):
    """Split n iterations across rows in proportion to row["runs"].
    1. total = sum of row["runs"].
    2. For each row: base = (n * row["runs"]) // total and remainder = (n * row["runs"]) % total.
       Use integers only, never floats.
    3. left = n - sum of all base values.
    4. Sort rows by (-remainder, row["type"]) and add 1 to the base of the first `left` rows.
    5. Return a dict {type: count} with keys in the manifest's row order."""
    total = sum(row["runs"] for row in rows)
    base = {}
    remainders = []
    for row in rows:
        share = n * row["runs"]
        base[row["type"]] = share // total
        remainders.append((-(share % total), row["type"]))
    left = n - sum(base.values())
    remainders.sort()
    for _, name in remainders[:left]:
        base[name] += 1
    return {row["type"]: base[row["type"]] for row in rows}


def schedule(rows, n, seed):
    """Return a list of n type names: each type repeated quotas(rows, n)[type] times,
    in manifest row order, then shuffled with random.Random(seed).shuffle(list)."""
    counts = quotas(rows, n)
    names = []
    for row in rows:
        names += [row["type"]] * counts[row["type"]]
    random.Random(seed).shuffle(names)
    return names


TYPES = [
    "AutomationProcessor", "ChatGPTAutomationPaidWorkflow", "DotDreamerWorkflow", "DotAutomationWorkflow",
    "ChatGPTAutomationFreeWorkflow", "AutomationEmojiGenerationWorkflow", "OrbitVmOnDemandWorkflow",
    "FloraWorkspaceSnapshotWorkflow", "FloraWorkspaceSetupWorkflow", "OrbitRootRecoveryWorkflow",
]
KEEP_NAMES = {"schedule_snapshot", "prepare_turn", "track_child_turn"}
MARKERS = {"core_patch": "Version", "core_local_activity": "LocalActivity"}
COMMANDS = {
    "ACTIVITY_TASK_SCHEDULED", "TIMER_STARTED", "TIMER_CANCELED", "MARKER_RECORDED",
    "WORKFLOW_EXECUTION_UPDATE_ACCEPTED", "WORKFLOW_EXECUTION_UPDATE_COMPLETED",
    "WORKFLOW_EXECUTION_COMPLETED", "WORKFLOW_EXECUTION_FAILED", "WORKFLOW_EXECUTION_CANCELED",
    "WORKFLOW_EXECUTION_CONTINUED_AS_NEW",
}
CLOSE = {"COMPLETED", "FAILED", "CANCELED", "TERMINATED", "TIMED_OUT", "CONTINUED_AS_NEW"}
_TIME = re.compile(r"(\d+-\d+-\d+T\d+:\d+:\d+)(?:\.(\d+))?Z")


def _ns(ts):
    import calendar
    import time
    m = _TIME.fullmatch(ts)
    sec = calendar.timegm(time.strptime(m.group(1), "%Y-%m-%dT%H:%M:%S"))
    return sec * 10**9 + int((m.group(2) or "0").ljust(9, "0"))


def _dur(s):
    return round(float(s[:-1]) * 1000, 3) if s else None


def _bytes(payloads):
    return sum(len(base64.b64decode(p.get("data", ""))) for p in (payloads or {}).get("payloads", []))


def extract_type(events):
    """Return the per-type record described at the top of this file for one history."""
    t0 = _ns(events[0]["eventTime"])
    off = lambda e: round((_ns(e["eventTime"]) - t0) / 1e6, 3)
    start = events[0]["workflowExecutionStartedEventAttributes"]
    rec = {"events": len(events), "workflow_tasks_completed": 0, "prior": bool(start.get("continuedExecutionRunId")),
           "remote_activities": 0, "timers": {"started": 0, "fired": 0, "canceled": 0},
           "markers": {"version": 0, "local_activity": 0}, "workflow_tasks": [], "inbound": [],
           "timer_fires": [], "activities": []}
    names, patch_ids, act_by_sched, upd_by_id, cur = {}, {}, {}, {}, None
    for e in events:
        kind = e["eventType"].removeprefix("EVENT_TYPE_")
        cmd = None
        a = e.get(next((k for k in e if k.endswith("EventAttributes")), ""), {})
        if kind not in COMMANDS and kind != "WORKFLOW_TASK_COMPLETED":
            cur = None
        if kind == "WORKFLOW_TASK_COMPLETED":
            cur = {"offset_ms": off(e), "commands": []}
            rec["workflow_tasks"].append(cur)
        elif kind == "ACTIVITY_TASK_SCHEDULED":
            rec["remote_activities"] += 1
            rp = a.get("retryPolicy", {})
            act_by_sched[e["eventId"]] = len(rec["activities"])
            rec["activities"].append({
                "scheduled_ms": off(e), "started_ms": None, "closed_ms": None, "close": None, "attempt": 1,
                "retry_policy": {"initial_interval_ms": _dur(rp.get("initialInterval")),
                                 "backoff_coefficient": rp.get("backoffCoefficient"),
                                 "maximum_interval_ms": _dur(rp.get("maximumInterval")),
                                 "maximum_attempts": rp.get("maximumAttempts")},
                "timeouts_ms": {"schedule_to_close": _dur(a.get("scheduleToCloseTimeout")),
                                "schedule_to_start": _dur(a.get("scheduleToStartTimeout")),
                                "start_to_close": _dur(a.get("startToCloseTimeout")),
                                "heartbeat": _dur(a.get("heartbeatTimeout"))},
                "input_bytes": _bytes(a.get("input")), "output_bytes": 0})
            cmd = {"cmd": "schedule_activity", "activity": act_by_sched[e["eventId"]]}
        elif kind == "ACTIVITY_TASK_STARTED":
            act = rec["activities"][act_by_sched[a["scheduledEventId"]]]
            act["started_ms"], act["attempt"] = off(e), int(a.get("attempt", 1))
        elif kind.startswith("ACTIVITY_TASK_") and "scheduledEventId" in a:
            act = rec["activities"][act_by_sched[a["scheduledEventId"]]]
            act["closed_ms"], act["close"] = off(e), kind.removeprefix("ACTIVITY_TASK_").lower()
            act["output_bytes"] = _bytes(a.get("result"))
        elif kind == "TIMER_STARTED":
            rec["timers"]["started"] += 1
            cmd = {"cmd": "start_timer", "timer": a["timerId"], "duration_ms": _dur(a["startToFireTimeout"])}
        elif kind == "TIMER_FIRED":
            rec["timers"]["fired"] += 1
            rec["timer_fires"].append({"timer": a["timerId"], "offset_ms": off(e)})
        elif kind == "TIMER_CANCELED":
            rec["timers"]["canceled"] += 1
            cmd = {"cmd": "cancel_timer", "timer": a["timerId"]}
        elif kind == "MARKER_RECORDED":
            name = MARKERS.get(a["markerName"], "Other")
            if name == "Version":
                rec["markers"]["version"] += 1
                raw = json.dumps(a.get("details", {}).get("patch-data"), sort_keys=True)
                cmd = {"cmd": "marker", "name": name, "id": "v%d" % patch_ids.setdefault(raw, len(patch_ids) + 1)}
            elif name == "LocalActivity":
                rec["markers"]["local_activity"] += 1
                d = a.get("details", {})
                cmd = {"cmd": "marker", "name": name, "data_bytes": _bytes(d.get("data")), "result_bytes": _bytes(d.get("result"))}
            else:
                cmd = {"cmd": "marker", "name": name}
        elif kind in ("WORKFLOW_EXECUTION_SIGNALED", "WORKFLOW_EXECUTION_UPDATE_ACCEPTED"):
            upd = kind.endswith("ACCEPTED")
            req = a["acceptedRequest"]["input"] if upd else a
            raw = req["name"] if upd else a["signalName"]
            name = raw if raw in KEEP_NAMES else names.setdefault(raw, "s%d" % (len(names) + 1))
            item = {"kind": "update" if upd else "signal", "name": name, "offset_ms": off(e),
                    "input_bytes": _bytes(req.get("args" if upd else "input"))}
            if upd:
                item["accepted_ms"] = item["offset_ms"]
                upd_by_id[a["acceptedRequest"]["meta"]["updateId"]] = len(rec["inbound"])
                cmd = {"cmd": "update_accepted", "update": len(rec["inbound"])}
            rec["inbound"].append(item)
        elif kind == "WORKFLOW_EXECUTION_UPDATE_COMPLETED":
            i = upd_by_id[a["meta"]["updateId"]]
            rec["inbound"][i]["completed_ms"] = off(e)
            cmd = {"cmd": "update_completed", "update": i}
        elif kind.startswith("WORKFLOW_EXECUTION_") and kind.removeprefix("WORKFLOW_EXECUTION_") in CLOSE:
            cmd = {"cmd": kind.removeprefix("WORKFLOW_EXECUTION_").lower()}
        if cmd and cur is not None:
            cmd["offset_ms"] = off(e)
            cur["commands"].append(cmd)
    rec["workflow_tasks_completed"] = len(rec["workflow_tasks"])
    last = events[-1]["eventType"].removeprefix("EVENT_TYPE_WORKFLOW_EXECUTION_")
    rec["end"] = last if last in CLOSE else "OPEN"
    rec["open"] = rec["end"] == "OPEN"
    rec["span_ms"] = off(events[-1])
    return rec


def extract(history_dir):
    """Read DIR/*.json; return the extract document. Unrelated types are ignored;
    a duplicate or missing one of the ten types raises ValueError."""
    types = {}
    for path in sorted(glob.glob(os.path.join(history_dir, "*.json"))):
        with open(path) as f:
            doc = json.load(f)
        events = doc.get("events") if isinstance(doc, dict) else None
        events = sorted(events, key=lambda e: int(e["eventId"])) if events else None
        if not events or "workflowExecutionStartedEventAttributes" not in events[0]:
            continue
        name = events[0]["workflowExecutionStartedEventAttributes"]["workflowType"]["name"]
        if name not in TYPES:
            continue
        if name in types:
            raise ValueError("duplicate history for type " + name)
        types[name] = extract_type(events)
    missing = [t for t in TYPES if t not in types]
    if missing:
        raise ValueError("missing history for types: " + ", ".join(missing))
    return {"source_types": TYPES, "types": {t: types[t] for t in TYPES}}


ROOT = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
CONFIGS = os.path.join(ROOT, "workers", "go", "apps", "trafficprofile", "configs")
PROFILES = os.path.join(CONFIGS, "profiles")
WEIGHT_DENOM = 100000

# type -> (dashboard Activities/WF target, floor count parameter, ceiling count parameter or None).
# The count parameter is the length of "loads" (ChatGPT), "loads" (Dot*, Dreamer), "cycles" (Snapshot) or "polls" (Orbit).
CALIBRATION = {
    "AutomationProcessor": (3.66, 0, None),
    "ChatGPTAutomationPaidWorkflow": (4.27, 3, 4),
    "DotDreamerWorkflow": (3.33, 3, 4),
    "DotAutomationWorkflow": (4.17, 0, 1),
    "ChatGPTAutomationFreeWorkflow": (5.62, 4, 5),
    "OrbitVmOnDemandWorkflow": (97.93, [0, 1, 0, 0, 1], [50, 30, 30, 33, 30]),
    "FloraWorkspaceSnapshotWorkflow": (1.88, 1, 74),
}


def activities(profile):
    """Remote activities per run implied by a profile's params (mirrors the Go workflows)."""
    t, p = profile["type"], profile["params"]
    if t.startswith("ChatGPT"):
        return len(p["loads"]) + 1
    if t in ("AutomationProcessor", "DotAutomationWorkflow"):
        return 4 + p["loads"]
    if t == "DotDreamerWorkflow":
        return p["loads"]
    if t == "FloraWorkspaceSnapshotWorkflow":
        return p["cycles"]
    if t == "OrbitVmOnDemandWorkflow":
        return 27 + sum(p["polls"])
    return 1


def _with_count(sample, value, tag):
    prof = json.loads(json.dumps(sample))
    prof["variant"] = "synthetic-" + tag
    p = prof["params"]
    if prof["type"].startswith("ChatGPT"):
        p["loads"] = (p["loads"] + [p["loads"][0]] * value)[:value]
    elif prof["type"] == "OrbitVmOnDemandWorkflow":
        p["polls"] = value
    elif prof["type"] == "FloraWorkspaceSnapshotWorkflow":
        p["cycles"] = value
    else:
        p["loads"] = value
    return prof


def _profile_path(t, name):
    return os.path.join(PROFILES, "%s.%s.json" % (t, name))


def _load_profile(key):
    t, v = key.split(".", 1)
    return load_manifest(_profile_path(t, v.replace("synthetic-", "calibrated-")))


def calibrate():
    """Write configs/profiles/<Type>.calibrated-{floor,ceiling}.json from the sample profiles."""
    for t, (_, floor, ceil) in CALIBRATION.items():
        sample = load_manifest(_profile_path(t, "sample"))
        for tag, value in (("floor", floor), ("ceiling", ceil)):
            if value is not None:
                with open(_profile_path(t, "calibrated-" + tag), "w") as f:
                    json.dump(_with_count(sample, value, tag), f)
                    f.write("\n")


def calibrated_weights(t):
    """{profile key: int weight out of WEIGHT_DENOM} reproducing the dashboard mean for type t."""
    target, _, ceil = CALIBRATION[t]
    fl = load_manifest(_profile_path(t, "calibrated-floor"))
    if ceil is None:
        return {"%s.%s" % (t, fl["variant"]): WEIGHT_DENOM}
    ce = load_manifest(_profile_path(t, "calibrated-ceiling"))
    lo, hi = activities(fl), activities(ce)
    wc = round((target - lo) / (hi - lo) * WEIGHT_DENOM)
    return {"%s.%s" % (t, fl["variant"]): WEIGHT_DENOM - wc, "%s.%s" % (t, ce["variant"]): wc}


def baseline(source):
    m = load_manifest(os.path.join(CONFIGS, source + ".manifest.json"))
    total = sum(r["runs"] for r in m["rows"])
    out = []
    for scale in (1, 0.01, 0.001):
        out.append("scale %g" % scale)
        out.append("  %-36s %10s %7s %9s %12s %12s" % ("type", "runs/s", "mix%", "acts/run", "activities/s", "actions/s"))
        for r in m["rows"]:
            x = rates(r, m["window_seconds"])
            out.append("  %-36s %10.3f %7.2f %9.2f %12.3f %12.3f" % (
                r["type"], x["runs_s"] * scale, 100 * r["runs"] / total, r["activities"] / r["runs"],
                x["activities_s"] * scale, x["actions_s"] * scale))
    return "\n".join(out)


def _seconds(s):
    m = re.fullmatch(r"(\d+(?:\.\d+)?)([smh])", s)
    if not m:
        raise ValueError("bad duration %r (use e.g. 90s, 30m, 1h)" % s)
    return float(m.group(1)) * {"s": 1, "m": 60, "h": 3600}[m.group(2)]


# Flora needs 0.01: at 0.001 the 1 s timeout floors invert FloraWorkspaceSetupWorkflow's
# heartbeat-timeout/retry/schedule-to-close ordering, so attempt 2 never runs.
SMOKE_TIME_SCALE = {"automations-us-prod": 0.001, "flora-us-prod": 0.01}


def configure(source, mode, scale, chain_minutes, duration, seed, variants="sample", records_path=None,
              time_scale=None):
    """Return (config dict, info dict) for a project config; see the module docstring."""
    m = load_manifest(os.path.join(CONFIGS, source + ".manifest.json"))
    rows = m["rows"]
    profiles, split = {}, {}  # profile key -> profile; type -> {key: weight}
    for r in rows:
        t = r["type"]
        keys = calibrated_weights(t) if variants == "calibrated" and t in CALIBRATION else {t + ".sample": 1}
        for k in keys:
            profiles[k] = _load_profile(k)
        split[t] = keys
    runs_s = sum(r["runs"] for r in rows) / m["window_seconds"]
    longest_s = max(load_manifest(_profile_path(r["type"], "sample"))["span_ms"] for r in rows) / 1000
    if mode == "smoke":
        time_scale = SMOKE_TIME_SCALE[source]
        sched = [max(split[r["type"]], key=split[r["type"]].get) for r in rows]
        path = records_path or os.path.join(ROOT, "smoke-out", source + ".records.jsonl")
        rate, conc = None, None
    else:
        time_scale = time_scale or chain_minutes * 60 / (int(longest_s // 60) * 60)
        n = round(runs_s * scale * _seconds(duration))
        wrows = [{"type": k, "runs": r["runs"] * w} for r in rows for k, w in split[r["type"]].items()]
        sched = schedule(wrows, n, seed)
        path = records_path or os.path.join(ROOT, "smoke-out", source + ".measured.records.jsonl")
        rate = runs_s * scale
        life = sum(w["runs"] * profiles[w["type"]].get("span_ms", 0) for w in wrows) / sum(w["runs"] for w in wrows)
        # never more in flight than the run starts (real time: most chains outlive the run)
        conc = min(math.ceil(1.25 * rate * life / 1000 * time_scale), len(sched))
    cfg = {"source": source, "mode": mode if variants == "sample" else mode + "-" + variants, "seed": seed,
           "time_scale": time_scale, "records_path": path, "schedule": sched, "profiles": profiles}
    return cfg, {"iterations": len(sched), "max_iterations_per_second": rate, "max_concurrent": conc}


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    sub = ap.add_subparsers(dest="command", required=True)
    sub.add_parser("calibrate", help="regenerate the calibrated profile files")
    bl = sub.add_parser("baseline", help="print per-type rates, mix and activity counts")
    bl.add_argument("--source", required=True)
    cf = sub.add_parser("configure", help="build a project config")
    cf.add_argument("--source", required=True)
    cf.add_argument("--mode", choices=["smoke", "measured"], required=True)
    cf.add_argument("--scale", type=float, default=0.01)
    cf.add_argument("--chain-minutes", type=float, default=30)
    cf.add_argument("--duration", default="1h")
    cf.add_argument("--seed", type=int, default=1)
    cf.add_argument("--variants", choices=["sample", "calibrated"], default="sample")
    cf.add_argument("--records-path")
    cf.add_argument("--time-scale", type=float, help="measured mode: override D3 (1 = real time)")
    cf.add_argument("--out", required=True)
    ex = sub.add_parser("extract", help="extract structural timelines from history exports")
    ex.add_argument("--history-dir", required=True)
    ex.add_argument("--out", required=True)
    args = ap.parse_args(argv)
    if args.command == "calibrate":
        calibrate()
    elif args.command == "baseline":
        print(baseline(args.source))
    elif args.command == "configure":
        cfg, info = configure(args.source, args.mode, args.scale, args.chain_minutes, args.duration, args.seed,
                              args.variants, args.records_path, args.time_scale)
        with open(args.out, "w") as f:
            json.dump(cfg, f, indent=1)
            f.write("\n")
        print("time_scale %g" % cfg["time_scale"])
        print("iterations (schedule length) %d" % info["iterations"])
        if info["max_concurrent"] is not None:
            print("--max-iterations-per-second %g --max-concurrent %d" % (info["max_iterations_per_second"], info["max_concurrent"]))
    elif args.command == "extract":
        with open(args.out, "w") as f:
            json.dump(extract(args.history_dir), f, indent=1)


if __name__ == "__main__":
    sys.exit(main())
