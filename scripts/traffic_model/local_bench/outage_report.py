#!/usr/bin/env python3
"""outage_report.py RUN_DIR [--prom http://127.0.0.1:9290] [--baseline DIR]

Writes RUN_DIR/outage_report.md and outage_report.json for a side_by_side.sh run with worker outages (stock vs spec).
Stdlib only. Self-check: python3 -m pytest -q outage_report.py
"""
from __future__ import annotations

import argparse
import csv
import io
import json
import math
import os
import random
import re
import statistics
import subprocess
import urllib.parse
import urllib.request
from collections import Counter, defaultdict
from concurrent.futures import ThreadPoolExecutor
from dataclasses import asdict, dataclass
from datetime import datetime, timezone
from pathlib import Path

ARMS = ("stock", "spec")
SOURCES = ("automations-us-prod", "flora-us-prod")
STATUS = {1: "running", 2: "completed", 3: "failed", 4: "canceled", 5: "terminated", 6: "continued", 7: "timed_out"}
DOWN = re.compile(r"trafficprofile outage: (killed|stopped) pid=(\d+) at=([\d.]+) down_s=([\d.]+)(.*)")
UP = re.compile(r"trafficprofile outage: (restarted|resumed) pid=(\d+) at=([\d.]+)(.*)")
HEX_PREFIX = re.compile(r"^[0-9a-fA-F]+-")
FRONTEND = {"stock": "127.0.0.1:7433", "spec": "127.0.0.1:7533"}
HERE = Path(__file__).resolve().parent
PROM = "http://127.0.0.1:9290"
BUCKETS = ("completed", "failed", "timed_out", "terminated", "open_at_end", "canceled", "continued")
COSTS = ("persistence.total", "wft.completed", "server_cpu_s")
NORMAL_CLOSES = {"completed", "failed", "timed_out", "canceled"}
SETTINGS = ("SPEC_WFT_LEASE", "MIN_ATTEMPTS", "OUTAGE_MODE", "OUTAGE_DOWNTIMES_S",
            "OUTAGE_AVAILABILITY", "OUTAGE_SEED", "WORKERS_PER_SOURCE")
SAMPLE = re.compile(r"^([A-Za-z_:][\w:]*)(?:\{(.*)\})? (\S+)$")
LABEL = re.compile(r'(\w+)="((?:[^"\\]|\\.)*)"')


@dataclass
class Outage:
    source: str
    instance: str
    pid: int
    start: float
    downtime: float
    mode: str
    recovered: float | None = None
    recovery_pid: int | None = None


def outage_events(log_text, source, default_instance=None):
    """Keep every down event, including an outage unfinished at shutdown."""
    events, pending = [], {}
    for line in log_text.splitlines():
        if match := DOWN.search(line):
            action, pid, at, down_s, extras = match.groups()
            fields = dict(re.findall(r"(\w+)=(\S+)", extras))
            instance = fields.get("instance", default_instance or source)
            event = Outage(source, instance, int(pid), float(at), float(down_s),
                           fields.get("mode", "stop" if action == "stopped" else "kill"))
            events.append(event)
            pending[instance] = event
        elif match := UP.search(line):
            action, pid, at, extras = match.groups()
            fields = dict(re.findall(r"(\w+)=(\S+)", extras))
            instance = fields.get("instance", default_instance or source)
            event = pending.get(instance)
            if event and action == {"stop": "resumed", "kill": "restarted"}.get(event.mode):
                event.recovered, event.recovery_pid = float(at), int(pid)
                del pending[instance]
    return events


def read_text(path):
    return path.read_text(errors="replace") if path.is_file() else ""


def worker_data(run, arm):
    events, errors, instances = {}, [], {}
    files, snapshots_seen, malformed = 0, 0, 0
    counts = defaultdict(Counter)
    for source in SOURCES:
        directory = run / arm / source
        for path in [directory / "omes.log", *sorted(directory.glob("worker-w*.log"))]:
            instance = f"{source}-{path.stem.removeprefix('worker-')}" if path.stem.startswith("worker-") else source
            log = read_text(path)
            for event in outage_events(log, source, instance):
                key = (event.instance, event.pid, event.start)
                if key not in events or events[key].recovered is None:
                    events[key] = event
            for match in re.finditer(r"^.*(?:non[- ]?determin(?:ism|istic)|NondeterminismError).*$", log, re.I | re.M):
                line = re.sub(r"\x1b\[[0-9;]*m", "", match[0])
                errors.append({"log": str(path.relative_to(run)), "line": line[:500]})
        for path in sorted(directory.glob("activity_counts-*.jsonl")):
            files += 1
            for line in read_text(path).splitlines():
                try:
                    row = json.loads(line)
                    key = (row["instance"], int(row["pid"]))
                    totals = {kind: {field: int(values[field]) for field in ("attempts", "speculative")}
                              for kind, values in row["counts"].items()}
                    at = float(row["t"])
                except (ValueError, KeyError, TypeError, AttributeError):
                    malformed += 1
                    continue
                if key not in instances or at >= instances[key][0]:
                    instances[key] = (at, totals)
                snapshots_seen += 1
    for _, totals in instances.values():
        for kind, values in totals.items():
            counts[kind].update(values)
    return sorted(events.values(), key=lambda event: event.start), {
        "nondeterminism_matches": len(errors), "nondeterminism_examples": errors[:8],
        "activity_counts_files": files, "activity_count_pids": len(instances),
        "activity_count_snapshots": snapshots_seen, "malformed_activity_count_lines": malformed,
        "worker_attempts": dict(counts) if instances else None,
    }


def parse_metrics(text):
    out = []
    for line in text.splitlines():
        if line.startswith("#") or not (m := SAMPLE.match(line.strip())):
            continue
        try:
            out.append((m[1], dict(LABEL.findall(m[2] or "")), float(m[3])))
        except ValueError:
            pass
    return out


def delta(first, last, name, keep=lambda labels: True, by=()):
    """Sum of (last - first) per series of `name`, grouped by label names in `by`."""
    def totals(samples):
        t = defaultdict(float)
        for n, labels, value in samples:
            if n == name and keep(labels):
                t[tuple(labels.get(b, "") for b in by)] += value
        return t
    a, b = totals(first), totals(last)
    return {k: b[k] - a.get(k, 0.0) for k in b}


def prom_range(base, query, start, end, step=5):
    qs = urllib.parse.urlencode({"query": query, "start": start, "end": end, "step": step})
    local = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    with local.open(f"{base}/api/v1/query_range?{qs}", timeout=15) as response:
        payload = json.load(response)
    if payload["status"] != "success":
        raise ValueError(payload.get("error", "Prometheus query failed"))
    return [(row["metric"], {float(t): float(value) for t, value in row["values"]})
            for row in payload["data"]["result"]]


def table(header, rows):
    def line(cells):
        return "| " + " | ".join(str(cell).replace("|", "&#124;").replace("\n", " ") for cell in cells) + " |"

    return "\n".join([line(header), "|" + "---|" * len(header), *(line(row) for row in rows)]) + "\n"


def fmt(x, digits=3):
    if x is None:
        return "–"
    return f"{x:.{digits}g}" if isinstance(x, float) else str(x)


def snap_files(arm_dir, kind):
    # Numeric order: snapshot 100 must sort after 99.
    return sorted((arm_dir / "snap").glob(f"{kind}.*.txt"), key=lambda path: int(path.name.split(".")[1]))


def snapshots(arm_dir):
    paths = snap_files(arm_dir, "metrics")
    return parse_metrics(paths[0].read_text()), parse_metrics(paths[-1].read_text()), paths[0].name, paths[-1].name


def per_start(counts, key):
    return counts[key] / counts["starts"] if counts.get("starts") and key in counts else None


def legacy_sections(run, compare, snaps, queues, baseline):
    tq = {(arm, source): queue.replace("-", "_") for (arm, source), queue in queues.items()}
    md = []
    # --- Workflow outcomes
    arms = compare["arms"]
    md.append("## Workflow outcomes (measured window)\n")
    keys = ("starts", "closes.completed", "closes.failed", "closes.timed_out", "closes.terminated")
    md.append(table(["metric", "stock", "spec"], [(k, *(fmt(arms[a].get(k), 8) for a in ARMS)) for k in keys]))
    if compare.get("failed"):
        md.append("Launcher validity: **failed**: " + "; ".join(compare["failed"]) + "\n")

    # --- Per type
    md.append("## Per type\n")
    agg = defaultdict(lambda: [0, 0.0])
    for a in ARMS:
        for r in csv.DictReader(io.StringIO(read_text(run / a / "per_type.csv"))):
            n, secs = int(r["n"]), float(r["seconds"] or 0)
            k = (r["workflow_type_name"], STATUS.get(int(r["status"]), r["status"]), a)
            agg[k][0] += n
            agg[k][1] += n * secs
    keys = sorted({k[:2] for k in agg})
    md.append(table(["type", "status", "stock n", "spec n", "stock mean s", "spec mean s"], [
        (t, s, *(agg[t, s, a][0] for a in ARMS),
         *(fmt(agg[t, s, a][1] / agg[t, s, a][0]) if agg[t, s, a][0] and s != "running" else "–" for a in ARMS))
        for t, s in keys]))

    # --- Updates
    md.append("## Workflow updates (server counters, first→last snapshot)\n")
    rows = []
    for a in ARMS:
        f, l, _, _ = snaps[a]
        fe = lambda labels: labels.get("operation") == "UpdateWorkflowExecution" and labels.get("service_name") == "frontend"
        req = sum(delta(f, l, "service_requests", fe).values())
        errs = delta(f, l, "service_error_with_type", fe, by=("error_type",))
        lat_s, lat_n = (sum(delta(f, l, f"service_latency_{x}", fe).values()) for x in ("sum", "count"))
        rows.append((a, fmt(req, 8), ", ".join(f"{k[0]}={v:g}" for k, v in errs.items() if v) or "none",
                     fmt(lat_s / lat_n * 1000 if lat_n else None) + " ms"))
    md.append(table(["arm", "UpdateWorkflowExecution requests", "errors by type", "mean latency"], rows))
    rows = []
    for a in ARMS:
        ok = bad = 0
        errs = defaultdict(int)
        for s in SOURCES:
            p = run / a / s / "records.jsonl"
            for line in p.read_text().splitlines() if p.exists() else []:
                r = json.loads(line)
                if r["call"] == "update":
                    ok += r["ok"]
                    bad += not r["ok"]
                    errs[r["err"][:60]] += not r["ok"]
        rows.append((a, ok, bad, ", ".join(f"{k}={v}" for k, v in errs.items() if v) or "none"))
    md.append(table(["arm", "driver updates ok", "driver updates failed", "driver errors"], rows))

    # --- Fault tolerance
    md.append("## Fault tolerance (this run's counters)\n")
    for a in ARMS:
        f, l, _, _ = snaps[a]
        mine = lambda labels, a=a: labels.get("taskqueue") in {tq[a, s] for s in SOURCES}
        at = delta(f, l, "activity_timeout", mine, by=("timeout_type", "workflowType"))
        md.append(f"**{a}: activity_timeout by timeout_type / workflowType**\n")
        md.append(table(["timeout_type", "workflowType", "count"], [(*k, f"{v:g}") for k, v in sorted(at.items()) if v]
                        or [("none", "", 0)]))
    rows = []
    for name in ("start_to_close_timeout", "schedule_to_start_timeout"):
        for op, label in (("TimerActiveTaskActivityTimeout", "activity"), ("TimerActiveTaskWorkflowTaskTimeout", "workflow task")):
            rows.append((name, label, *(f"{sum(delta(snaps[a][0], snaps[a][1], name, lambda lb, op=op: lb.get('operation') == op).values()):g}"
                                         for a in ARMS)))
    rows.append(("RespondWorkflowTaskFailed", "frontend", *(
        f"{sum(delta(snaps[a][0], snaps[a][1], 'service_requests', lambda lb: lb.get('operation') == 'RespondWorkflowTaskFailed' and lb.get('service_name') == 'frontend').values()):g}"
        for a in ARMS)))
    rows.append(("TimerActiveTaskActivityRetryTimer", "task_requests", *(
        f"{sum(delta(snaps[a][0], snaps[a][1], 'task_requests', lambda lb: lb.get('operation') == 'TimerActiveTaskActivityRetryTimer').values()):g}"
        for a in ARMS)))
    md.append(table(["counter", "operation", "stock", "spec"], rows))
    md.append("Timeout and failure counters without a task-queue label cover the whole server for the run's first→last snapshot.\n")

    # --- Cost
    md.append("## Cost per start (measured window) vs baseline run\n")
    base_arms = None
    if baseline and (Path(baseline) / "compare.json").exists():
        base_arms = json.loads((Path(baseline) / "compare.json").read_text())["arms"]
    rows = []
    for k in COSTS:
        rows.append((k, *(fmt(per_start(arms[a], k)) for a in ARMS),
                     *((fmt(per_start(base_arms[a], k)) for a in ARMS) if base_arms else ("–", "–"))))
    md.append(table(["per start", "stock", "spec", f"baseline stock ({Path(baseline).name if baseline else '–'})", "baseline spec"], rows))
    return md



def run_metadata(run, launcher, worker):
    settings = {}
    for key in SETTINGS:
        pattern = rf'\b{key}=(?:"([^"]*)"|\x27([^\x27]*)\x27|(\S+))'
        if matches := re.findall(pattern, launcher):
            settings[key] = next((value for value in matches[-1] if value), "")
    outage_line = re.search(
        r"Worker outages from \d+: availability (\S+) per worker, "
        r"(?:(\S+)s each, .*seed (\S+)|downtimes_s=(\S+) mode=(\S+) seed=(\S+))",
        launcher,
    )
    if outage_line:
        availability, old_downtime, old_seed, downtimes, mode, seed = outage_line.groups()
        settings.setdefault("OUTAGE_AVAILABILITY", availability)
        settings.setdefault("OUTAGE_DOWNTIMES_S", downtimes or old_downtime)
        settings.setdefault("OUTAGE_SEED", seed or old_seed)
        settings.setdefault("OUTAGE_MODE", mode or "kill")
    modes = {e.mode for events, _ in worker.values() for e in events}
    if len(modes) == 1:
        settings.setdefault("OUTAGE_MODE", next(iter(modes)))
    match = re.search(r"^T0=(\d+), launched (.+)$", launcher, re.M)
    launched = match[2].split() if match else []
    queues = {}
    end = {}
    dashboard = re.search(r"[?&]to=(\d{13})", launcher)
    for arm in ARMS:
        for source in SOURCES:
            run_id = read_text(run / arm / source / "run_id").strip()
            prefix = source.split("-")[0]
            inferred = f"omes-ab-{arm}-{prefix}-{run.name.rsplit('T', 1)[-1]}"
            actual = next((queue for queue in launched if f"-{arm}-{prefix}-" in queue), inferred)
            queues[arm, source] = f"omes-{run_id}" if run_id else actual
        times = snap_files(run / arm, "time")
        end[arm] = float(times[-1].read_text()) if times else (int(dashboard[1]) / 1000 if dashboard else None)
    return settings, queues, end, int(match[1]) if match else None


@dataclass
class Workflow:
    id: str
    run_id: str
    kind: str
    queue: str
    source: str
    status: str
    start: float
    close: float | None

    @property
    def key(self):
        return self.source, HEX_PREFIX.sub("", self.id, count=1)


def read_visibility(run, arm, queues, end):
    sources = {queues[arm, source]: source for source in SOURCES}
    if any(not re.fullmatch(r"[\w-]+", queue, re.ASCII) for queue in sources):
        raise ValueError("invalid benchmark queue name")
    where = ", ".join(f"'{queue}'" for queue in sources)
    query = f"""
        SELECT workflow_id, run_id::text, workflow_type_name, task_queue, status,
               extract(epoch FROM start_time) AS start, extract(epoch FROM close_time) AS close
        FROM executions_visibility
        WHERE task_queue IN ({where})
    """
    output = subprocess.check_output(
        [str(HERE / "arm_server.sh"), arm, "psql", "temporal_visibility", query],
        env={k: v for k, v in os.environ.items() if k not in {"DOCKER_HOST", "DOCKER_CONTEXT"}},
        text=True, stderr=subprocess.PIPE, timeout=60,
    )
    rows, late = [], 0
    for row in csv.DictReader(io.StringIO(output)):
        start, close = float(row["start"]), float(row["close"]) if row["close"] else None
        if end is not None and start > end:
            late += 1
            continue
        status = STATUS.get(int(row["status"]), row["status"])
        if status == "running" or (close is not None and end is not None and close > end):
            status = "open_at_end"
        rows.append(Workflow(row["workflow_id"], row["run_id"], row["workflow_type_name"],
                             row["task_queue"], sources[row["task_queue"]], status, start, close))
    expected = sum(int(row["n"]) for row in csv.DictReader(io.StringIO(read_text(run / arm / "per_type.csv"))))
    notes = []
    if not rows and not late:
        notes.append("No visibility rows for these queues. Retention or an empty run can cause this.")
    elif len(rows) + late < expected:
        notes.append(f"Visibility returned {len(rows) + late} rows, below the saved per-type count of {expected}. Coverage may be partial.")
    if late:
        notes.append(f"Excluded {late} executions started after the final snapshot.")
    if end is None:
        notes.append("End timestamp unavailable. Visibility close statuses are used as recorded.")
    return rows, " ".join(notes) or None


def pair_workflows(workflows):
    groups = {}
    unmatched = {}
    duplicates = {}
    for arm in ARMS:
        buckets = defaultdict(list)
        for row in workflows[arm]:
            buckets[row.key].append(row)
        groups[arm] = {key: rows[0] for key, rows in buckets.items() if len(rows) == 1}
        duplicates[arm] = sum(len(rows) for rows in buckets.values() if len(rows) > 1)
    grid, stuck = defaultdict(lambda: defaultdict(Counter)), []
    off = dict.fromkeys(ARMS, 0)
    for key in sorted(groups["stock"].keys() & groups["spec"].keys()):
        stock, spec = (groups[arm][key] for arm in ARMS)
        grid[stock.kind][stock.status][spec.status] += 1
        for arm, own, other in (("stock", stock, spec), ("spec", spec, stock)):
            if own.status == "completed" and other.status != "completed":
                off[arm] += 1
            if len(stuck) < 10 and own.status in NORMAL_CLOSES and other.status == "open_at_end":
                stuck.append({"closed_arm": arm, "closed_status": own.status,
                              "stock_id": stock.id, "spec_id": spec.id, "source": own.source})
    for arm, other in (("stock", "spec"), ("spec", "stock")):
        unmatched[arm] = len(groups[arm].keys() - groups[other].keys())
    return groups, {"by_type": dict(grid), "completed_only": off, "possibly_stuck_examples": stuck,
                    "unmatched": unmatched, "ambiguous_rows": duplicates}


def candidate_outages(workflow, events, end):
    close = end if workflow.status == "open_at_end" else workflow.close
    return [event for event in events if event.source == workflow.source
            and workflow.start <= (event.recovered or event.start + event.downtime)
            and (close is None or event.start <= close)]


FORCE_CLOSE = "WORKFLOW_TASK_FAILED_CAUSE_FORCE_CLOSE_COMMAND"


def history_time(event):
    timestamp = re.sub(r"(\.\d{6})\d+", r"\1", event["eventTime"])
    return datetime.fromisoformat(timestamp.replace("Z", "+00:00")).timestamp()


def history_summary(events, outages, workflow, end):
    exposed = False
    causes, after_cutoff = Counter(), Counter()
    cleanup_force_closes = 0
    for index, event in enumerate(events):
        kind = event["eventType"].removeprefix("EVENT_TYPE_")
        if kind == "WORKFLOW_TASK_STARTED":
            attrs = event["workflowTaskStartedEventAttributes"]
        elif kind == "ACTIVITY_TASK_STARTED":
            attrs = event["activityTaskStartedEventAttributes"]
        else:
            if kind == "WORKFLOW_TASK_FAILED":
                cause = event["workflowTaskFailedEventAttributes"].get("cause", "unknown")
                if end is not None and history_time(event) >= end:
                    after_cutoff[cause] += 1
                    if cause == FORCE_CLOSE and index + 1 < len(events):
                        termination = events[index + 1].get("workflowExecutionTerminatedEventAttributes", {})
                        cleanup_force_closes += termination.get("reason", "").startswith("side_by_side.sh stopped ")
                else:
                    causes[cause] += 1
            continue
        identity = re.fullmatch(r"(\d+)@.+", attrs.get("identity", ""))
        if identity and outages:
            time = history_time(event)
            exposed |= any(int(identity[1]) == outage.pid and workflow.start <= time <= outage.start
                           and (workflow.close is None or outage.start <= workflow.close) for outage in outages)
    return exposed, causes, after_cutoff, cleanup_force_closes


def fetch_history(run, arm, row, outages, end):
    # Reuse per_type.sh's exactly named histories where available.
    from urllib.parse import quote
    directory = run / arm / "hist" / quote(row.kind, safe="")
    full = directory / f"{quote(row.id, safe='')}--{row.run_id}.json"
    cached = directory / f"{quote(row.id, safe='')}.json"
    try:
        data = None
        for path in (full, cached):
            if path.is_file():
                candidate = json.loads(path.read_text())["events"]
                attrs = candidate[0].get("workflowExecutionStartedEventAttributes", {})
                if path == full or attrs.get("originalExecutionRunId") == row.run_id:
                    data = candidate
                    break
        if data is None:
            command = [
                "temporal", "--disable-config-env", "--disable-config-file",
                "--address", FRONTEND[arm], "--namespace", "default", "--command-timeout", "10s",
                "workflow", "show", "-w", row.id, "-r", row.run_id, "--output", "json",
            ]
            result = subprocess.check_output(command, text=True, stderr=subprocess.PIPE, timeout=15,
                                             env={key: os.environ[key] for key in ("PATH", "HOME", "TMPDIR")
                                                  if key in os.environ})
            data = json.loads(result)["events"]
        return history_summary(data, outages, row, end), None
    except (OSError, subprocess.SubprocessError, ValueError, KeyError, IndexError) as error:
        detail = getattr(error, "stderr", None) or str(error)
        return None, detail.strip().splitlines()[-1][:240] if detail.strip() else type(error).__name__


def quantiles(values):
    values = sorted(values)
    result = {"n": len(values), "mean_s": statistics.mean(values) if values else None}
    for p in (50, 90, 99):
        value = None
        if values:
            index, remainder = divmod((len(values) - 1) * p, 100)
            value = values[index]
            if remainder:
                value += (values[index + 1] - value) * remainder / 100
        result[f"p{p}_s"] = value
    return result


def workflow_latency(workflows):
    results = {}
    for arm in ARMS:
        normal, failures = defaultdict(list), defaultdict(lambda: defaultdict(list))
        for row in workflows[arm]:
            if row.status in NORMAL_CLOSES and row.close is not None:
                duration = row.close - row.start
                normal[row.kind].append(duration)
                if row.status in ("failed", "timed_out"):
                    failures[row.status][row.kind].append(duration)
        results[arm] = {
            "all_types": quantiles([value for values in normal.values() for value in values]),
            "by_type": {kind: quantiles(values) for kind, values in normal.items()},
            "failed_and_timed_out": {
                status: {"all_types": quantiles([value for values in kinds.values() for value in values]),
                         "by_type": {kind: quantiles(values) for kind, values in kinds.items()}}
                for status, kinds in failures.items()
            },
        }
    return results


TIMING_LABELS = {"e2e": "Schedule to final completion", "execution": "Attempt execution",
                 "schedule_to_start": "Attempt schedule to start"}


def activity_latency(run, arm, snap, queues):
    paths = sorted(path for source in SOURCES for path in (run / arm / source).glob("activity_times-*.jsonl"))
    by_activity = defaultdict(list)
    values = defaultdict(lambda: defaultdict(lambda: defaultdict(list)))
    malformed = 0
    for path in paths:
        with path.open(errors="replace") as source:
            for line in source:
                try:
                    row = json.loads(line)
                    at = {key: float(row[key]) for key in ("scheduled", "attempt_scheduled", "started", "ended")}
                    if (not all(math.isfinite(time) for time in at.values())
                        or not at["scheduled"] <= at["attempt_scheduled"] <= at["started"] <= at["ended"]
                        or row["outcome"] not in {"completed", "failed", "cancelled"}
                        or row["speculative"] is not None and type(row["speculative"]) is not bool
                        or int(row["attempt"]) < 1
                        or not all(isinstance(row[key], str) and row[key]
                                   for key in ("type", "workflow_id", "activity_id"))):
                        raise ValueError("invalid attempt")
                    row.update(at)
                except (ValueError, KeyError, TypeError):
                    malformed += 1
                    continue
                by_activity[row["workflow_id"], row["activity_id"]].append(row)

    def add(kind, metric, value, speculative):
        values[kind][metric]["all"].append(value)
        if arm == "spec":
            group = {True: "speculative", False: "non_speculative", None: "unknown"}[speculative]
            values[kind][metric][group].append(value)

    retry_counts = defaultdict(Counter)
    outcomes = defaultdict(Counter)
    for attempts in by_activity.values():
        final = max(attempts, key=lambda row: (row["ended"], int(row["attempt"])))
        kind = final["type"]
        retry_counts[kind][len(attempts)] += 1
        for row in attempts:
            outcomes[kind][row["outcome"]] += 1
            add(kind, "execution", row["ended"] - row["started"], row["speculative"])
            add(kind, "schedule_to_start", row["started"] - row["attempt_scheduled"], row["speculative"])
        if final["outcome"] == "completed":
            add(kind, "e2e", final["ended"] - min(row["scheduled"] for row in attempts), final["speculative"])

    first, last, _, _ = snap
    timeouts = delta(first, last, "activity_timeout", lambda labels: labels.get("taskqueue") in queues,
                     by=("activityType", "timeout_type"))
    by_timeout = defaultdict(dict)
    for (kind, timeout_type), n in sorted(timeouts.items()):
        if n:
            by_timeout[kind][timeout_type] = n
    return {
        "files": len(paths), "malformed_lines": malformed, "server_timeouts": dict(by_timeout),
        "all_types_e2e": quantiles([value for timing in values.values() for value in timing["e2e"]["all"]]),
        "by_type": {
            kind: {"timing": {metric: {group: quantiles(times) for group, times in groups.items()}
                              for metric, groups in timing.items()},
                   "finished_attempts_by_outcome": dict(outcomes[kind]),
                   "activities_by_finished_attempt_count": dict(sorted(retry_counts[kind].items())),
                   "finished_retries": sum((n - 1) * count for n, count in retry_counts[kind].items())}
            for kind, timing in values.items()
        },
    }


LATENCY_HEADER = ("n", "mean (s)", "p50 (s)", "p90 (s)", "p99 (s)")


def latency_cells(stats):
    return stats["n"], *(fmt(stats[key], 5) for key in ("mean_s", "p50_s", "p90_s", "p99_s"))


def render_activity_latency(results):
    md = ["## Activity latency\n",
          "Worker timing files record finished attempts. Activity end-to-end time spans first schedule to the last "
          "recorded attempt's end for activities with a completed last attempt. The speculative split for end-to-end "
          "time uses the final attempt's flag. Attempt timing and retry counts use all recorded outcomes.\n"]
    timing, retries, timeouts = [], [], []
    for arm, data in results.items():
        if not data["files"]:
            md.append(f"- {arm}: activity timing not recorded.")
        else:
            md.append(f"- {arm}: {data['files']} timing files, {data['malformed_lines']} malformed lines excluded.")
        if data["all_types_e2e"]["n"]:
            timing.append((arm, "All types", TIMING_LABELS["e2e"], "all", *latency_cells(data["all_types_e2e"])))
        for kind, stats in sorted(data["by_type"].items()):
            for metric, groups in stats["timing"].items():
                has_flag = "speculative" in groups or "non_speculative" in groups
                for group, distribution in groups.items():
                    if group == "all" or has_flag:
                        timing.append((arm, kind, TIMING_LABELS[metric], group.replace("_", " "),
                                       *latency_cells(distribution)))
            attempt_counts = stats["activities_by_finished_attempt_count"]
            retries.append((arm, kind, sum(attempt_counts.values()), stats["finished_retries"],
                            fmt_counts(attempt_counts), fmt_counts(stats["finished_attempts_by_outcome"])))
        for kind, counts in data["server_timeouts"].items():
            timeouts.append((arm, kind, fmt_counts(counts)))
    md.append("")
    if timing:
        md.append(table(["arm", "activity type", "duration", "group", *LATENCY_HEADER], timing))
        md.append(table(["arm", "activity type", "activities with finished attempts", "finished retries",
                         "attempts per activity = activities", "finished attempts by outcome"], retries))
    md.append("Worker durations exclude attempts that never started or never wrote a finished record. "
              "Server activity timeout counters by type cover the snapshot window. They include schedule-to-start "
              "timeouts and can also include started attempts, such as heartbeat timeouts. An attempt lost during "
              "SIGKILL has no worker duration and can appear in server counters if it times out.\n")
    md.append(table(["arm", "activity type", "server timeouts by kind"], timeouts or [("–", "–", "No recorded increments")]))
    return md


def sampled_histories(run, groups, events, ends, cap, seed):
    candidates = {arm: {key: overlapping for key, row in groups[arm].items()
                        if (overlapping := candidate_outages(row, events[arm], ends[arm]))}
                  for arm in ARMS}
    paired = groups["stock"].keys() & groups["spec"].keys()
    eligible = sorted(paired & (candidates["stock"].keys() | candidates["spec"].keys()))
    selected = random.Random(seed).sample(eligible, min(cap, len(eligible)))
    results = {}
    for arm in ARMS:
        selected_rows = [groups[arm][key] for key in selected]
        with ThreadPoolExecutor(max_workers=6) as pool:
            fetched = pool.map(lambda row: fetch_history(run, arm, row, candidates[arm].get(row.key, []), ends[arm]),
                               selected_rows)
            histories, errors = {}, Counter()
            causes, after_cutoff = Counter(), Counter()
            cleanup_force_closes = 0
            for row, (history, error) in zip(selected_rows, fetched):
                if history is None:
                    errors[error] += 1
                    continue
                histories[row.key], failure_counts, late_counts, confirmed_cleanup = history
                causes.update(failure_counts)
                after_cutoff.update(late_counts)
                cleanup_force_closes += confirmed_cleanup
        values = defaultdict(lambda: {"exposed": [], "not_exposed": []})
        for key, row in groups[arm].items():
            if row.status not in NORMAL_CLOSES or row.close is None:
                continue
            if key in candidates[arm] and key not in histories:
                continue
            label = "exposed" if histories.get(key) else "not_exposed"
            values[row.kind][label].append(row.close - row.start)
        results[arm] = {
            "candidates": len(candidates[arm]), "attempted": len(selected), "fetched": len(histories),
            "history_errors": dict(errors), "exposed_histories": sum(histories.values()),
            "by_type": {kind: {label: quantiles(times) for label, times in labels.items()}
                        for kind, labels in values.items()},
            "exposed": quantiles([value for labels in values.values() for value in labels["exposed"]]),
            "wft_failure_causes": dict(causes), "wft_failure_causes_after_cutoff": dict(after_cutoff),
            "cleanup_force_closes": cleanup_force_closes,
        }
    return {"seed": seed, "cap_per_arm": cap, "eligible_pairs": len(eligible), "arms": results}


def counter_window(series, start, end, group):
    """Sum observed increments per series, allowing series to start or end inside the window."""
    counts = Counter()
    for labels, points in series:
        values = [(t, value) for t, value in sorted(points.items()) if start <= t <= end]
        if not values:
            continue
        # Count the first value of a newly observed series. Existing series with
        # a missing boundary use their first in-window value as the baseline.
        previous = values[0][1] if values[0][0] == start or min(points) < start else 0
        for _, value in values:
            counts[group(labels)] += value - previous if value >= previous else value
            previous = value
    return dict(counts)


def grid_time(time):
    return int(time // 5) * 5


SCRAPE_STEP = 5
MAX_SCRAPE_GAP = 30


def healthy_scrapes(up, start, end):
    return sorted({t for _, points in up for t, value in points.items() if start <= t <= end and value == 1})


def scrape_coverage(up, start, end):
    if end <= start:
        return False
    good = healthy_scrapes(up, start, end)
    expected = (end - start) // SCRAPE_STEP + 1
    return (len(good) >= math.ceil(0.95 * expected)
            and all(b - a <= MAX_SCRAPE_GAP for a, b in zip([start, *good], [*good, end])))


def poll_rate_recovery(series, up, event, kind, cutoff):
    """Estimate recovery to 90% of the 20 s poll rate in the minute before the outage."""
    window_end = grid_time(event.start)
    kind_series = [(labels, points) for labels, points in series if labels.get("task_type") == kind]

    def rate(end):
        good = healthy_scrapes(up, end - 20, end)
        if len(good) < 3:
            return None
        values = counter_window(kind_series, good[0], good[-1], lambda _: "total")
        return values.get("total", 0) / (good[-1] - good[0])

    rates = [value for end in range(window_end - 55, window_end + 1, SCRAPE_STEP)
             if (value := rate(end)) is not None]
    baseline = statistics.mean(rates) if len(rates) >= 9 else None
    seconds = None
    if baseline is not None and baseline >= 0.05 and event.recovered is not None:
        first = grid_time(event.recovered) + SCRAPE_STEP
        last = min(event.recovered + 300, cutoff) if cutoff is not None else event.recovered + 300
        for end in range(first, grid_time(last) + 1, SCRAPE_STEP):
            value = rate(end)
            if value is not None and value >= 0.9 * baseline:
                seconds = end - event.recovered
                break
    return {"baseline_per_s": baseline, "seconds": seconds}


def impact_for_arm(prom, arm, queues, events, cutoff):
    if not events:
        return [], {}
    start = grid_time(events[0].start - 600 - MAX_SCRAPE_GAP)
    end = max(max(event.start + 600, (event.recovered or event.start) + 300) for event in events)
    end = grid_time(min(end, cutoff) if cutoff is not None else end)
    queue_pattern = "|".join(re.escape(queues[arm, source].replace("-", "_")) for source in SOURCES)
    scope = f'job="temporal-server",arm="{arm}"'
    common = f'{scope},namespace="default"'
    queue = f'taskqueue=~"{queue_pattern}"'
    selectors = {
        "wft_timeouts": f'start_to_close_timeout{{{common},operation="TimerActiveTaskWorkflowTaskTimeout"}}',
        "activity_timeouts": f'activity_timeout{{{common},{queue}}}',
        "completed": f'workflow_success{{{common},{queue},service_name="history"}}',
        "failed": f'workflow_failed{{{common},{queue},service_name="history"}}',
        "wft_failed": f'service_requests{{{common},operation="RespondWorkflowTaskFailed",service_name="frontend"}}',
        "poll": f'poll_success{{{common},{queue},service_name="matching"}}',
        "up": f'up{{{scope}}}',
    }
    metrics, errors = {}, {}
    for name, selector in selectors.items():
        # Filter out the Prometheus lookback copies of stale scrapes.
        query = f'{selector} and (time() - timestamp({selector}) < 12)'
        try:
            metrics[name] = prom_range(prom, query, start, end)
        except (OSError, ValueError, KeyError) as error:
            metrics[name] = None
            errors[name] = str(error)
            if name == "up":
                break
    up = metrics.get("up") or []
    if not up:
        errors.setdefault("up", "No scrape samples for this arm and time range.")
    rows = []
    for event in events:
        row = asdict(event)
        row["windows"] = {}
        for phase, boundary in (("before", event.start - 600), ("after", event.start)):
            requested_end = boundary + 600
            window_end = min(requested_end, cutoff) if cutoff is not None else requested_end
            a, b = grid_time(boundary), grid_time(window_end)
            covered = scrape_coverage(up, a, b)
            row["windows"][phase] = {"start": boundary, "end": window_end, "partial": window_end < requested_end,
                                      "covered": covered}
            phase_counts = {}
            for name in ("wft_timeouts", "activity_timeouts", "completed", "failed", "wft_failed"):
                points = metrics.get(name)
                counts = None
                if points is not None and covered:
                    def label(labels):
                        return " / ".join(labels.get(key, "(unknown)") for key in ("activityType", "timeout_type", "workflowType"))

                    counts = counter_window(points, a, b, label if name == "activity_timeouts" else lambda _: "total")
                phase_counts[name] = counts if name == "activity_timeouts" or counts is None else counts.get("total", 0)
            row[phase] = phase_counts
        recovery = None
        row["poll_rate_recovery"] = {}
        if metrics.get("poll") is not None and up:
            target = queues[arm, event.source].replace("-", "_")
            series = [(labels, points) for labels, points in metrics["poll"] if labels.get("taskqueue") == target]
            if event.recovered is not None:
                a = grid_time(event.recovered)
                last = min(event.recovered + 120, cutoff) if cutoff is not None else event.recovered + 120
                good = healthy_scrapes(up, a - MAX_SCRAPE_GAP, grid_time(last))
                for before, after in zip(good, good[1:]):
                    if after <= event.recovered:
                        continue
                    if after - before > MAX_SCRAPE_GAP:
                        break
                    if counter_window(series, before, after, lambda _: "total").get("total", 0) > 0:
                        recovery = after - event.recovered
                        break
            row["poll_rate_recovery"] = {kind: poll_rate_recovery(series, up, event, kind, cutoff)
                                         for kind in ("Workflow", "Activity")}
        row["recovery_s"] = recovery
        rows.append(row)
    return rows, errors


def impact_totals(rows):
    totals = {"outages": len(rows)}
    for phase in ("before", "after"):
        sums = {}
        for name in ("wft_timeouts", "activity_timeouts", "completed", "failed", "wft_failed"):
            available = [row[phase][name] for row in rows if row[phase][name] is not None]
            total = None
            if name == "activity_timeouts":
                if available:
                    combined = Counter()
                    for counts in available:
                        combined.update(counts)
                    total = dict(combined)
            elif available:
                total = sum(available)
            partial = sum(row["windows"][phase]["partial"] and row[phase][name] is not None for row in rows)
            sums[name] = {"count": total, "windows": len(available), "partial_windows": partial}
        totals[phase] = sums
    recoveries = [row["recovery_s"] for row in rows if row["recovery_s"] is not None]
    totals["recovery_s"] = quantiles(recoveries)
    return totals


def metric_delta(snap, name, **select):
    first, last, _, _ = snap
    return sum(delta(first, last, name, lambda labels: all(labels.get(k) == v for k, v in select.items())).values())


def correctness(snap, worker, sampled, queues):
    first, last, _, _ = snap

    def in_run_queue(labels):
        return labels.get("namespace") == "default" and labels.get("taskqueue") in queues

    polls = delta(first, last, "poll_success", lambda labels: in_run_queue(labels)
                  and labels.get("task_type") == "Activity" and labels.get("service_name") == "matching")
    eager = delta(first, last, "activity_eager_execution", in_run_queue)
    completed = delta(first, last, "activity_success", in_run_queue, by=("activityType",))
    matching_starts, eager_starts = sum(polls.values()), sum(eager.values())
    attempts = worker["worker_attempts"]
    return {
        **worker,
        "respond_workflow_task_failed": metric_delta(snap, "service_requests", operation="RespondWorkflowTaskFailed",
                                                    service_name="frontend", namespace="default"),
        "sampled_wft_failure_causes": sampled["wft_failure_causes"],
        "sampled_wft_failure_causes_after_cutoff": sampled["wft_failure_causes_after_cutoff"],
        "sampled_force_closes_at_launcher_cleanup": sampled["cleanup_force_closes"],
        "server_dispatches": {
            "matching_polls": matching_starts, "eager": eager_starts, "remote_starts": matching_starts + eager_starts,
            "remote_completions": {kind: count for (kind,), count in completed.items()},
            "namespace_schedule_commands": metric_delta(snap, "event_blob_size_count", operation="ScheduleActivityTask",
                                                       service_name="history", namespace="default"),
        },
        "activities": {
            kind: {"worker_attempts": counts["attempts"], "worker_speculative": counts["speculative"],
                   "worker_non_speculative": counts["attempts"] - counts["speculative"],
                   "server_remote_completions": completed.get((kind,), 0)}
            for kind, counts in sorted((attempts or {}).items())
        },
    }


def fmt_counts(counts):
    if counts is None:
        return "–"
    return "<br>".join(f"{key} = {fmt(value, 8)}" for key, value in sorted(counts.items()) if value) or "0"


def render_analysis(report, t0):
    md = ["## Outage check\n"]
    settings = report["settings"]
    if settings:
        md.append(table(["launcher setting", "value"], sorted(settings.items())))
    rows = []
    for arm in ARMS:
        outages = report["impact"][arm]["outages"]
        overlap = any(previous["recovered"] is None or previous["recovered"] > following["start"]
                      for previous, following in zip(outages, outages[1:]))
        md.append(f"- {arm}: {len(outages)} outages, {sum(row['recovered'] is not None for row in outages)} recoveries. "
                  f"Overlapping outages observed: {'yes' if overlap else 'no'}.")
        for row in outages:
            actual = row["recovered"] - row["start"] if row["recovered"] is not None else None
            when = f"{(row['start'] - t0) / 60:.1f} min" if t0 is not None else utc(row["start"])
            rows.append((arm, row["instance"], row["mode"], when, fmt(row["downtime"]),
                         fmt(actual, 5), fmt(row["recovery_s"])))
    md.extend(["", table(["arm", "instance", "mode", "down start", "planned down (s)", "actual down (s)",
                          "resume/restart → queue poll (s)"], rows)])
    matched = {}
    for arm in ARMS:
        by_instance = defaultdict(list)
        for row in report["impact"][arm]["outages"]:
            by_instance[row["instance"]].append(row)
        matched[arm] = by_instance
    gaps, recovery_gaps = [], []
    for instance in matched["stock"].keys() & matched["spec"].keys():
        for stock, spec in zip(matched["stock"][instance], matched["spec"][instance]):
            gaps.append(abs(stock["start"] - spec["start"]))
            if stock["recovered"] is not None and spec["recovered"] is not None:
                recovery_gaps.append(abs(stock["recovered"] - spec["recovered"]))
    if gaps:
        md.append(f"Maximum stock/spec gap by instance and outage order was {max(gaps):.3f} s at down start "
                  f"and {fmt(max(recovery_gaps, default=None))} s at restart or resume.\n")

    md.append("## Paired workflow outcomes\n")
    md.append("Pairs use the workflow-ID suffix within each source. Open at end includes workflows closed "
              "after the final server snapshot, including launcher cleanup terminations.  "
              "End-of-run cutoffs: " + ", ".join(f"{arm} {utc(report['visibility'][arm]['end'])}" for arm in ARMS) + ".\n")
    for arm in ARMS:
        status = report["visibility"][arm]
        md.append(f"- {arm}: {fmt(status['rows'])} visibility rows, {report['paired']['unmatched'][arm]} unpaired suffixes, "
                  f"{report['paired']['ambiguous_rows'][arm]} rows with repeated suffixes. {status['note'] or ''}")
    md.append("")
    paired = report["paired"]
    for kind, stock_statuses in sorted(paired["by_type"].items()):
        status = (*BUCKETS, *sorted({*stock_statuses, *(s for counts in stock_statuses.values() for s in counts)} - set(BUCKETS)))
        md.append(f"### {kind}\n")
        md.append(table(["stock ↓ / spec →", *status], [
            [stock, *(stock_statuses.get(stock, {}).get(spec, 0) for spec in status)] for stock in status
        ]))
        stock_only = sum(n for spec, n in stock_statuses.get("completed", {}).items() if spec != "completed")
        spec_only = sum(counts.get("completed", 0) for stock, counts in stock_statuses.items() if stock != "completed")
        md.append(f"Completed only in stock: {stock_only}. Completed only in spec: {spec_only}.\n")
    md.append("Completed only across paired types. " + ", ".join(
        f"{arm} {fmt(paired['completed_only'][arm])}" for arm in ARMS) + ".\n")
    if paired["possibly_stuck_examples"]:
        md.append("Examples possibly stuck at the cutoff, with one arm closed normally and the other open.\n")
        md.append(table(["closed arm", "outcome", "stock workflow ID", "spec workflow ID"],
                        [(row["closed_arm"], row["closed_status"], row["stock_id"], row["spec_id"])
                         for row in paired["possibly_stuck_examples"]]))

    md.append("## Workflow latency\n")
    md.append("Start-to-close latency from visibility for workflows closed normally by the final snapshot. "
              "This includes completed, failed, timed-out and canceled workflows.\n")
    rows, failure_rows = [], []
    for arm, data in report["workflow_latency"].items():
        for kind, stats in [("All types", data["all_types"]), *sorted(data["by_type"].items())]:
            rows.append((arm, kind, *latency_cells(stats)))
        for status, kinds in sorted(data["failed_and_timed_out"].items()):
            for kind, stats in [("All types", kinds["all_types"]), *sorted(kinds["by_type"].items())]:
                failure_rows.append((arm, status, kind, *latency_cells(stats)))
    md.append(table(["arm", "workflow type", *LATENCY_HEADER], rows))
    md.append("Failed and timed-out workflows. These durations run until failure or timeout.\n")
    md.append(table(["arm", "outcome", "workflow type", *LATENCY_HEADER], failure_rows))

    md.append("## Workflow latency by outage exposure\n")
    sample = report["history_sample"]
    md.append(f"<!-- shortcut: fetch at most {sample['cap_per_arm']} histories per arm using the same seeded "
              "suffix sample drawn from matched workflows open during an outage in either arm. -->\n")
    md.append("Start-to-close time in seconds for workflows closed normally by the cutoff. Exposure requires a history "
              "task-start event from the affected PID before the outage, with the outage inside the workflow lifetime. "
              "The unexposed group includes workflows outside every outage and inspected workflows with no match. "
              "Candidate histories that could not be inspected are excluded from both groups.\n")
    md.append(f"Eligible pairs: {sample['eligible_pairs']}. Sample seed: {sample['seed']}.\n")
    rows = []
    for arm, stats in sample["arms"].items():
        md.append(f"- {arm}: {stats['candidates']} candidates, {stats['attempted']} selected, "
                  f"{stats['fetched']} histories read, {stats['exposed_histories']} exposed histories.")
        if stats["history_errors"]:
            md.append(f"  - History read errors: {fmt_counts(stats['history_errors'])}")
        for kind, labels in sorted(stats["by_type"].items()):
            for label, values in labels.items():
                rows.append((arm, kind, label.replace("_", " "), *latency_cells(values)))
    md.extend(["", table(["arm", "type", "exposure", *LATENCY_HEADER], rows)])
    md.extend(render_activity_latency(report["activity_latency"]))

    md.append("## Outage impact windows\n")
    md.append(f"Prometheus at `{report['prometheus']}` provides 5 s counter samples. Each outage compares "
              "the 10 min before its start with up to 10 min after. The final run snapshot caps the after window. "
              "Coverage requires at least 95% of scrape points and no gap over 30 s. "
              "Workflow outcomes and activity timeouts cover this "
              "arm's benchmark queues. Workflow-task timeouts and failure requests cover the arm's default namespace. "
              "Totals sum per-outage windows, so overlapping windows can count the same event twice. "
              "The first successful poll can come from any worker on the queue. A dash marks missing window coverage "
              "or no observed poll in the 120 s after recovery.\n")
    impact_names = {"wft_timeouts": "WFT start-to-close timeouts", "activity_timeouts": "Activity timeouts by activity / timeout / workflow",
                    "completed": "Workflow completions", "failed": "Workflow failures",
                    "wft_failed": "RespondWorkflowTaskFailed requests"}
    for arm in ARMS:
        impact = report["impact"][arm]
        for row in impact["outages"]:
            md.append(f"### {arm} · {row['instance']} · {row['mode']} · {utc(row['start'])}\n")
            after = row["windows"]["after"]
            after_label = "after"
            if after["partial"]:
                seconds = max(0, after["end"] - after["start"])
                after_label = f"after (partial, {seconds:.0f} s)"
            md.append(table(["counter", "before", after_label], [
                (label, *(fmt_counts(row[phase][name]) if name == "activity_timeouts" else fmt(row[phase][name], 8)
                          for phase in ("before", "after"))) for name, label in impact_names.items()
            ]))
            md.append(f"Restart or resume to first successful queue poll: {fmt(row['recovery_s'])} s.\n")
        for name, error in impact["prometheus_errors"].items():
            md.append(f"- {arm} {name}: {error}")
    md.append("")
    rows = []
    for arm in ARMS:
        impact = report["impact"][arm]
        for group, totals in [("All", impact["totals"]), *sorted(impact["by_mode_downtime"].items())]:
            for name, label in impact_names.items():
                cells = []
                for phase in ("before", "after"):
                    data = totals[phase][name]
                    val = fmt_counts(data["count"]) if name == "activity_timeouts" else fmt(data["count"], 8)
                    partial = f", {data['partial_windows']} partial" if data["partial_windows"] else ""
                    cells.append(f"{val} ({data['windows']}/{totals['outages']}{partial})")
                rows.append((arm, group, label, *cells))
            recovery = totals["recovery_s"]
            rows.append((arm, group, f"Queue poll recovery mean / p50 (s), n={recovery['n']}", "–",
                         f"{fmt(recovery['mean_s'])} / {fmt(recovery['p50_s'])}"))
    md.append(table(["arm", "mode / planned downtime", "counter", "before (covered / total)", "after (covered / total)"], rows))

    md.append("## Poll rate recovery\n")
    md.append("The baseline is the mean successful poll rate over the minute before each outage, using 20 s "
              "counter windows. Recovery is the time after restart or resume for the queue to reach 90% of that rate. "
              "A dash marks an idle baseline, unavailable data, or no recovery observed within 300 s.\n")
    rows = []
    for arm in ARMS:
        for row in report["impact"][arm]["outages"]:
            rate_recovery = row["poll_rate_recovery"]
            rates = [fmt(rate_recovery.get(kind, {}).get(key)) for kind in ("Workflow", "Activity")
                     for key in ("baseline_per_s", "seconds")]
            rows.append((arm, row["instance"], utc(row["start"]), *rates))
    md.append(table(["arm", "instance", "down start", "WFT baseline /s", "WFT recovery (s)",
                     "activity baseline /s", "activity recovery (s)"], rows))

    md.append("## Correctness\n")
    md.append("RespondWorkflowTaskFailed counts are frontend requests between the first and final snapshots. "
              "Sampled history causes can include server-side failures. Events at or after the final snapshot "
              "are counted separately. A force close is attributed to launcher cleanup when the next history event "
              "is a workflow termination with the launcher's cleanup reason.\n")
    rows, activity_rows, server_rows = [], [], []
    for arm, data in report["correctness"].items():
        rows.append((arm, fmt(data["respond_workflow_task_failed"], 8), fmt_counts(data["sampled_wft_failure_causes"]),
                     fmt_counts(data["sampled_wft_failure_causes_after_cutoff"]),
                     data["sampled_force_closes_at_launcher_cleanup"],
                     data["nondeterminism_matches"], data["activity_counts_files"], data["activity_count_pids"],
                     data["malformed_activity_count_lines"]))
        for kind, counts in data["activities"].items():
            fields = ("worker_attempts", "worker_speculative", "worker_non_speculative", "server_remote_completions")
            activity_rows.append((arm, kind, *(fmt(counts[field], 8) for field in fields)))
        server = data["server_dispatches"]
        fields = ("namespace_schedule_commands", "matching_polls", "eager", "remote_starts")
        server_rows.append((arm, *(fmt(server[field], 8) for field in fields),
                            fmt_counts(server["remote_completions"])))
    md.append(table(["arm", "failure requests", "sampled in-run causes", "sampled causes at/after cutoff",
                     "force closes confirmed at cleanup", "nondeterminism log lines", "worker count files",
                     "worker PID snapshots used", "malformed count lines"], rows))
    md.append("Server counters cover the first to final snapshots. Remote starts use successful activity polls plus "
              "eager activity dispatches on the benchmark queues. Schedule commands cover the default namespace "
              "because that counter has no queue label. Remote completions use the queue-scoped activity_success "
              "counter by activity type.\n")
    md.append(table(["arm", "namespace schedule commands", "queue polls", "eager dispatches", "remote starts",
                     "remote completions by type"], server_rows))
    md.append("Worker counts use the last cumulative snapshot per instance/PID. Speculative precommit attempts "
              "bypass remote dispatch. The non-speculative worker count includes SDK local activities under the same "
              "activity type, as well as remote work. The telemetry does not distinguish local from remote attempts. "
              "Starts and completions also differ when work is retried, canceled, or still running at the cutoff.\n")
    md.append(table(["arm", "activity type", "worker attempts", "worker speculative", "worker non-speculative",
                     "server remote completions"], activity_rows))
    for arm, data in report["correctness"].items():
        for row in data["nondeterminism_examples"]:
            md.append(f"- {arm} `{row['log']}`: {row['line']}")

    return md


def utc(value):
    return datetime.fromtimestamp(value, timezone.utc).isoformat(timespec="seconds") if value is not None else "unknown"


def build(run, prom, baseline, cap=2000, seed=None):
    run = Path(run)
    compare = json.loads((run / "compare.json").read_text())
    launcher = read_text(run / "launcher.log")
    snaps = {arm: snapshots(run / arm) for arm in ARMS}
    worker = {arm: worker_data(run, arm) for arm in ARMS}
    settings, queues, ends, t0 = run_metadata(run, launcher, worker)
    events = {arm: worker[arm][0] for arm in ARMS}
    workflows, visibility, impact = {}, {}, {}
    for arm in ARMS:
        try:
            workflows[arm], note = read_visibility(run, arm, queues, ends[arm])
            rows = len(workflows[arm])
        except (OSError, subprocess.SubprocessError, ValueError, KeyError) as error:
            workflows[arm], rows = [], None
            detail = getattr(error, "stderr", None) or str(error)
            note = f"Visibility query unavailable: {detail.strip()[:300]}"
        visibility[arm] = {"rows": rows, "note": note, "end": ends[arm],
                           "queues": {source: queues[arm, source] for source in SOURCES}}
        outages, errors = impact_for_arm(prom, arm, queues, events[arm], ends[arm])
        groups = defaultdict(list)
        for row in outages:
            groups[f"{row['mode']} / {row['downtime']:g} s"].append(row)
        impact[arm] = {"outages": outages, "totals": impact_totals(outages), "prometheus_errors": errors,
                       "by_mode_downtime": {key: impact_totals(value) for key, value in groups.items()}}
    unique, paired = pair_workflows(workflows)
    if not paired["by_type"]:
        paired["completed_only"] = dict.fromkeys(ARMS)
    sampled = sampled_histories(run, unique, events, ends, cap,
                                settings.get("OUTAGE_SEED", "1") if seed is None else seed)
    report = {
        "run": str(run.absolute()), "settings": settings, "prometheus": prom,
        "launcher_failures": compare.get("failed", []), "measured_window": compare["arms"],
        "visibility": visibility, "paired": paired, "history_sample": sampled, "impact": impact,
        "workflow_latency": workflow_latency(workflows),
        "activity_latency": {
            arm: activity_latency(run, arm, snaps[arm], {queues[arm, source].replace("-", "_") for source in SOURCES})
            for arm in ARMS
        },
        "correctness": {
            arm: correctness(snaps[arm], worker[arm][1], sampled["arms"][arm],
                             {queues[arm, source].replace("-", "_") for source in SOURCES})
            for arm in ARMS
        },
        "cost_per_start": {arm: {key: per_start(compare["arms"][arm], key) for key in COSTS} for arm in ARMS},
        "wft_timeouts": {arm: metric_delta(snaps[arm], "start_to_close_timeout",
                                          operation="TimerActiveTaskWorkflowTaskTimeout", namespace="default") for arm in ARMS},
    }
    md = [f"# Outage report: {run.name}\n", *render_analysis(report, t0),
          *legacy_sections(run, compare, snaps, queues, baseline)]
    return "\n".join(md), report


DRIFT = re.compile(r"(stock|spec): (persistence\.total|wft\.completed) / starts changed [+-]\d+\.\d+% \(limit ±\d+%\)")


def drift_only(run):
    try:
        failures = json.loads((run / "compare.json").read_text())["failed"]
    except (OSError, ValueError, KeyError):
        return False
    if not failures or not all(isinstance(reason, str) and DRIFT.fullmatch(reason) for reason in failures):
        return False
    if any(not (run / arm / name).is_file() for arm in ARMS for name in ("per_type.csv", "per_type_wft.md")):
        return False
    lines = read_text(run / "launcher.log").splitlines()
    errors = [line for line in lines if line.startswith("ERROR:")]
    warnings = [line for line in lines if line.startswith("WARNING:")]
    return bool(lines and lines[-1] == f"INVALID run (exit 1). Artifacts: {run.resolve()}"
                and len(errors) == 1 and errors[0].startswith("ERROR: comparison failed, see ") and not warnings)


SWEEP_COLUMNS = ("outages", "completed", "failed", "timed out", "completed only", "mean exposed (s)",
                 "p99 exposed (s)", "workflow mean (s)", "workflow p50 (s)", "workflow p99 (s)",
                 "activity e2e mean (s)", "activity e2e p99 (s)",
                 "WFT timeouts", "persistence/start", "WFT/start", "server CPU s/start")


def sweep_values(report, arm):
    measured = report["measured_window"][arm]
    return (
        report["impact"][arm]["totals"]["outages"],
        *(measured.get(f"closes.{key}") for key in ("completed", "failed", "timed_out")),
        report["paired"]["completed_only"][arm],
        *(report["history_sample"]["arms"][arm]["exposed"][key] for key in ("mean_s", "p99_s")),
        *(report["workflow_latency"][arm]["all_types"][key] for key in ("mean_s", "p50_s", "p99_s")),
        *(report["activity_latency"][arm]["all_types_e2e"][key] for key in ("mean_s", "p99_s")),
        report["wft_timeouts"][arm],
        *(report["cost_per_start"][arm][key] for key in COSTS),
    )


def write_sweep(directory):
    rows, groups = [], defaultdict(list)
    with (directory / "runs.tsv").open(newline="") as manifest:
        for lease, availability, seed, status, run in csv.reader(manifest, delimiter="\t"):
            path = Path(run)
            report = json.loads((path / "outage_report.json").read_text())
            values = tuple(zip(*(sweep_values(report, arm) for arm in ARMS)))
            groups[lease, availability].append(values)
            rows.append([path.name, lease, availability, seed, report["settings"].get("OUTAGE_MODE", "–"), status,
                         *(" / ".join(fmt(value, 7) for value in pair) for pair in values)])
    header = "Cells show stock / spec. Workflow outcomes and cost use the measured window. WFT timeouts use the full snapshot window."
    md = ["# Outage sweep\n", header + "\n",
          table(["run", "lease", "availability", "seed", "mode", "validity", *SWEEP_COLUMNS], rows),
          "## Mean and spread across seeds\n",
          "Spread is sample standard deviation. The count in parentheses is the number of seeds with data. "
          "Rows include drift-gate failures that have complete run artifacts.\n"]

    def mean_spread(values):
        used = [value for value in values if value is not None]
        if not used:
            return "– (0)"
        spread = statistics.stdev(used) if len(used) > 1 else None
        return f"{fmt(statistics.mean(used), 6)} ± {fmt(spread, 5)} ({len(used)})"

    summaries = []
    for (lease, availability), runs in sorted(groups.items()):
        summaries.append([lease, availability, len(runs), *(
            " / ".join(mean_spread(arm_values) for arm_values in zip(*pairs)) for pairs in zip(*runs)
        )])
    md.append(table(["lease", "availability", "runs", *SWEEP_COLUMNS], summaries))
    (directory / "sweep.md").write_text("\n".join(md))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("path", type=Path)
    parser.add_argument("--baseline", type=Path)
    parser.add_argument("--prom", default=PROM)
    parser.add_argument("--history-cap", type=int, default=2000)
    parser.add_argument("--history-seed")
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--sweep", action="store_true")
    mode.add_argument("--drift-only", action="store_true")
    args = parser.parse_args()
    if args.drift_only:
        return int(not drift_only(args.path))
    if args.sweep:
        write_sweep(args.path)
        print(args.path / "sweep.md")
        return 0
    if args.history_cap < 0:
        parser.error("--history-cap must be nonnegative")
    baseline = args.baseline
    if baseline is None:
        candidate = args.path.parent / "side-by-side-0.001-20261205T142702"
        if candidate.is_dir():
            baseline = candidate
    md, report = build(args.path, args.prom, baseline, args.history_cap, args.history_seed)
    (args.path / "outage_report.json").write_text(json.dumps(report, indent=2, allow_nan=False) + "\n")
    (args.path / "outage_report.md").write_text(md)
    print(args.path / "outage_report.md")
    return 0


def test_snap_files_numeric(tmp_path):
    (tmp_path / "snap").mkdir()
    for index in ("06", "99", "100", "132"):
        (tmp_path / "snap" / f"time.{index}.txt").write_text(index)
    assert [path.name for path in snap_files(tmp_path, "time")][-1] == "time.132.txt"


def test_pieces():
    events = outage_events(
        "x trafficprofile outage: killed pid=7 at=100.5 down_s=30.0\n"
        "trafficprofile outage: restarted pid=9 at=130.6\n", "flora-us-prod",
    )
    assert events == [Outage("flora-us-prod", "flora-us-prod", 7, 100.5, 30, "kill", 130.6, 9)]
    first = parse_metrics('m{a="x",b="y"} 5\nm{a="x",b="z"} 1\n# c\n')
    last = parse_metrics('m{a="x",b="y"} 9\nm{a="x",b="z"} 4\n')
    assert delta(first, last, "m", by=("b",)) == {("y",): 4.0, ("z",): 3.0}
    series = [({}, {0: 8, 5: 10, 10: 1, 15: 4}), ({}, {10: 2, 15: 4})]
    assert counter_window(series, 0, 15, lambda _: "total") == {"total": 10}
    assert counter_window(series, 5, 20, lambda _: "total") == {"total": 8}
    assert counter_window([({}, {0: 100, 10: 102, 15: 105})], 5, 20, lambda _: "total") == {"total": 3}
    short_gap = [({}, {t: 1 for t in range(0, 601, 5) if t not in {250, 255}})]
    long_gap = [({}, {t: 1 for t in range(0, 601, 5) if not 250 <= t <= 275})]
    assert scrape_coverage(short_gap, 0, 600)
    assert not scrape_coverage(long_gap, 0, 600)
    assert quantiles([0, 100]) == {"n": 2, "mean_s": 50, "p50_s": 50, "p90_s": 90, "p99_s": 99}


def test_impact_window_cutoff(monkeypatch):
    def sample(_base, query, start, end):
        assert end == 675
        points = {t: 1 if query.startswith("up") else t for t in range(start, end + 1, 5)
                  if t not in {300, 305}}
        return [({}, points)]

    monkeypatch.setitem(globals(), "prom_range", sample)
    queues = {("stock", source): f"queue_{i}" for i, source in enumerate(SOURCES)}
    event = Outage(SOURCES[0], "worker", 7, 605, 300, "stop")
    rows, errors = impact_for_arm(PROM, "stock", queues, [event], 675)
    assert not errors
    assert rows[0]["before"]["completed"] == 600
    assert rows[0]["after"]["completed"] == 70
    assert rows[0]["windows"]["after"] == {"start": 605, "end": 675, "partial": True, "covered": True}
    assert impact_totals(rows)["after"]["completed"] == {"count": 70, "windows": 1, "partial_windows": 1}


def test_whole_run_activity_counts():
    matching = 'namespace="default",task_type="Activity",service_name="matching"'
    run_poll = f'poll_success{{{matching},taskqueue="queue"}}'
    other_poll = f'poll_success{{{matching},taskqueue="other"}}'
    first = parse_metrics(f'{run_poll} 10\n{other_poll} 20')
    last = parse_metrics(f'{run_poll} 13\n{other_poll} 50\n'
                         'activity_eager_execution{namespace="default",taskqueue="queue"} 2\n'
                         'activity_success{namespace="default",taskqueue="queue",activityType="act"} 4\n'
                         'event_blob_size_count{namespace="default",service_name="history",operation="ScheduleActivityTask"} 6')
    worker = {"worker_attempts": {"act": {"attempts": 14, "speculative": 6}}}
    sampled = {"wft_failure_causes": {}, "wft_failure_causes_after_cutoff": {}, "cleanup_force_closes": 0}
    data = correctness((first, last, "", ""), worker, sampled, {"queue"})
    assert data["server_dispatches"] == {
        "matching_polls": 3, "eager": 2, "remote_starts": 5,
        "remote_completions": {"act": 4}, "namespace_schedule_commands": 6,
    }
    assert data["activities"]["act"] == {
        "worker_attempts": 14, "worker_speculative": 6, "worker_non_speculative": 8,
        "server_remote_completions": 4,
    }


def test_multi_worker_and_pairing(tmp_path):
    source = "flora-us-prod"
    directory = tmp_path / "spec" / source
    directory.mkdir(parents=True)
    for worker, pid in ((0, 7), (1, 8)):
        instance = f"{source}-w{worker}"
        path = directory / ("omes.log" if worker == 0 else f"worker-w{worker}.log")
        path.write_text(
            f"trafficprofile outage: stopped pid={pid} at={100+worker*300} down_s=180 mode=stop instance={instance}\n"
            f"trafficprofile outage: resumed pid={pid} at={280+worker*300} instance={instance}\n"
            "NondeterminismError: something differed\n"
        )
        snapshots = [{"t": n, "pid": pid, "instance": instance,
                      "counts": {"act": {"attempts": n, "speculative": 1}}} for n in (3, 5)]
        (directory / f"activity_counts-{instance}.jsonl").write_text(
            "\n".join(map(json.dumps, snapshots)) + "\n{"
        )
    events, worker = worker_data(tmp_path, "spec")
    assert [(event.pid, event.mode, event.recovered, event.downtime) for event in events] == [
        (7, "stop", 280, 180), (8, "stop", 580, 180),
    ]
    assert worker["worker_attempts"] == {"act": {"attempts": 10, "speculative": 2}}
    assert worker["malformed_activity_count_lines"] == worker["nondeterminism_matches"] == 2
    stock = Workflow("abc-A-1", "run-1", "A", "queue", source, "open_at_end", 0, 900)
    spec = Workflow("def-A-1", "run-2", "A", "other", source, "completed", 0, 315)
    groups, paired = pair_workflows({"stock": [stock], "spec": [spec]})
    assert groups["stock"].keys() == groups["spec"].keys()
    assert paired["completed_only"] == {"stock": 0, "spec": 1}
    assert paired["possibly_stuck_examples"][0]["stock_id"] == stock.id
    overlaps = candidate_outages(spec, events, 500)
    assert [event.pid for event in overlaps] == [7]
    history = [
        {"eventType": "EVENT_TYPE_ACTIVITY_TASK_SCHEDULED", "eventId": "1",
         "activityTaskScheduledEventAttributes": {"activityType": {"name": "act"}}},
        {"eventType": "EVENT_TYPE_ACTIVITY_TASK_STARTED", "eventTime": "1970-01-01T00:01:30Z",
         "activityTaskStartedEventAttributes": {"scheduledEventId": "1", "identity": "7@worker"}},
        {"eventType": "EVENT_TYPE_WORKFLOW_TASK_FAILED", "eventTime": "1970-01-01T00:02:59Z",
         "workflowTaskFailedEventAttributes": {"cause": "NON_DETERMINISTIC_ERROR"}},
        {"eventType": "EVENT_TYPE_WORKFLOW_TASK_FAILED", "eventTime": "1970-01-01T00:03:00Z",
         "workflowTaskFailedEventAttributes": {"cause": FORCE_CLOSE}},
        {"eventType": "EVENT_TYPE_WORKFLOW_EXECUTION_TERMINATED",
         "workflowExecutionTerminatedEventAttributes": {"reason": "side_by_side.sh stopped 'q'"}},
    ]
    assert history_summary(history, overlaps, spec, 180) == (
        True, {"NON_DETERMINISTIC_ERROR": 1}, {FORCE_CLOSE: 1}, 1,
    )


def test_activity_timing_and_workflow_latency(tmp_path):
    directory = tmp_path / "spec" / "flora-us-prod"
    directory.mkdir(parents=True)

    def write_worker(worker, rows):
        (directory / f"activity_times-flora-us-prod-w{worker}.jsonl").write_text(
            "\n".join(json.dumps(row) for row in rows) + "\n"
        )

    first = {"type": "act", "workflow_id": "wf", "activity_id": "one", "attempt": 1,
             "scheduled": 100, "attempt_scheduled": 100, "started": 101, "ended": 105,
             "outcome": "failed", "speculative": True, "pid": 7}
    last = dict(first, attempt=2, attempt_scheduled=120, started=123, ended=130,
                outcome="completed", speculative=False, pid=8)
    uncompleted = dict(first, activity_id="two", outcome="cancelled", speculative=None)
    write_worker(0, [first, uncompleted])
    write_worker(1, [last, {"started": 12}])
    snap = ([], parse_metrics('activity_timeout{activityType="act",timeout_type="ScheduleToStart",taskqueue="q"} 2'), "", "")
    report = activity_latency(tmp_path, "spec", snap, {"q"})
    act = report["by_type"]["act"]
    assert report["files"] == 2 and report["malformed_lines"] == 1
    assert report["server_timeouts"] == {"act": {"ScheduleToStart": 2}}
    assert report["all_types_e2e"]["n"] == 1
    assert act["timing"]["e2e"]["non_speculative"]["p99_s"] == 30
    assert act["timing"]["execution"]["all"]["mean_s"] == 5
    assert act["timing"]["schedule_to_start"]["speculative"]["mean_s"] == 1
    assert act["timing"]["schedule_to_start"]["non_speculative"]["mean_s"] == 3
    assert act["timing"]["execution"]["unknown"]["mean_s"] == 4
    assert act["activities_by_finished_attempt_count"] == {1: 1, 2: 1}
    assert act["finished_retries"] == 1
    assert "activity timing not recorded" in "\n".join(
        render_activity_latency({"stock": activity_latency(tmp_path, "stock", snap, {"q"})})
    )

    stock = [
        Workflow("a-A-1", "r1", "A", "q", "flora-us-prod", "completed", 10, 20),
        Workflow("b-A-2", "r2", "A", "q", "flora-us-prod", "failed", 10, 40),
        Workflow("c-B-1", "r3", "B", "q", "flora-us-prod", "timed_out", 10, 60),
        Workflow("d-B-2", "r4", "B", "q", "flora-us-prod", "open_at_end", 10, 100),
    ]
    result = workflow_latency({"stock": stock, "spec": []})["stock"]
    assert result["all_types"]["n"] == 3 and result["all_types"]["mean_s"] == 30
    assert result["by_type"]["A"]["p50_s"] == 20
    assert result["failed_and_timed_out"]["timed_out"]["all_types"]["mean_s"] == 50


def test_new_launcher_settings_and_drift(tmp_path):
    log = ("T0=100, launched omes-ab-stock-automations-test omes-ab-stock-flora-test "
           "omes-ab-spec-automations-test omes-ab-spec-flora-test "
           "with WORKERS_PER_SOURCE=2 MIN_ATTEMPTS=3 SPEC_WFT_LEASE=0\n"
           "Worker outages from 220: availability 0.98 per worker, "
           "downtimes_s=30,180,300 mode=stop seed=9 fleet=a,b\n")
    settings, queues, _, t0 = run_metadata(tmp_path, log, {})
    assert settings == {"OUTAGE_AVAILABILITY": "0.98", "OUTAGE_DOWNTIMES_S": "30,180,300",
                        "OUTAGE_MODE": "stop", "OUTAGE_SEED": "9", "WORKERS_PER_SOURCE": "2",
                        "SPEC_WFT_LEASE": "0", "MIN_ATTEMPTS": "3"}
    assert queues["spec", "flora-us-prod"] == "omes-ab-spec-flora-test"
    assert t0 == 100
    failure = "spec: wft.completed / starts changed +11.0% (limit ±10%)"
    (tmp_path / "compare.json").write_text(json.dumps({"failed": [failure]}))
    for arm in ARMS:
        (tmp_path / arm).mkdir()
        for name in ("per_type.csv", "per_type_wft.md"):
            (tmp_path / arm / name).touch()
    launcher = tmp_path / "launcher.log"
    end = f"ERROR: comparison failed, see {tmp_path}/compare.md if available\nINVALID run (exit 1). Artifacts: {tmp_path}\n"
    launcher.write_text(log + end)
    assert drift_only(tmp_path)
    launcher.write_text(log + "WARNING: batch cleanup incomplete on spec\n" + end)
    assert not drift_only(tmp_path)


if __name__ == "__main__":
    raise SystemExit(main())
