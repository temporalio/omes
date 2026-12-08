"""Compare two snapshot windows from the stock and speculative benchmark arms."""

import argparse
import csv
import json
from datetime import datetime
from math import isclose, isfinite
from pathlib import Path
from typing import Optional

from spec_window import cpu_seconds, sums


ARMS = ("stock", "spec")
METRICS = {
    ("service_requests", "frontend", "StartWorkflowExecution"): "starts",
    ("service_requests", "frontend", "SignalWithStartWorkflowExecution"): "starts",
    ("service_requests", "frontend", "RespondWorkflowTaskCompleted"): "wft.completed",
    ("service_requests", "frontend", "RespondWorkflowTaskFailed"): "wft.failed",
    ("workflow_success", "history", ""): "closes.completed",
    ("workflow_failed", "history", ""): "closes.failed",
    ("workflow_timeout", "history", ""): "closes.timed_out",
    ("workflow_terminate", "history", ""): "closes.terminated",
    ("poll_success", "matching", "Workflow"): "wft.polls",
    ("poll_success", "matching", "Activity"): "activity.polls",
}
PG_FIELDS = (
    ("pg_db", "pg", ("datname",), ("xact_commit", "tup_inserted", "tup_updated", "tup_deleted", "bytes")),
    ("pg_wal", "pg", (), ("wal_records", "wal_bytes")),
    ("pg_tables", "pg.table", ("db", "relname"), ("n_tup_ins", "n_tup_upd", "n_tup_del")),
    ("pgss", "pgss", (), ("calls", "exec_ms", "wal_bytes")),
)
HEADLINE = (
    "persistence.total", "persistence.UpdateWorkflowExecution",
    "persistence.CreateWorkflowExecution", "persistence.AppendHistoryNodes",
    "wft.completed", "wft.polls", "activity.polls", "activity.eager",
    "pg.temporal.xact_commit", "pg.temporal.rows_written",
    "pg.table.temporal.executions.n_tup_upd", "pg.wal_bytes",
    "pg.temporal.bytes", "pg.temporal_visibility.bytes", "server_cpu_s",
)
INTERVAL_METRICS = {
    "persistence_per_start": "persistence.total",
    "wft_completed_per_start": "wft.completed",
}
INTERVAL_CHANGE_LIMIT = 0.10


def _difference(arm, key, before, after):
    change = after - before
    size_gauge = key.startswith("pg.") and key.endswith(".bytes")
    if change < 0 and not size_gauge:
        raise ValueError(f"{arm}: {key} went down")
    return change


def _postgres(snap_dir, label):
    counts = {}
    for file, prefix, identity, fields in PG_FIELDS:
        path = snap_dir / f"{file}.{label}.csv"
        required = set((*identity, *fields))
        with path.open(encoding="utf-8", newline="") as source:
            reader = csv.DictReader(source)
            missing = required.difference(reader.fieldnames or ())
            if missing:
                raise ValueError(f"{path.name} missing columns {', '.join(sorted(missing))}")
            for row in reader:
                absent = sorted(field for field in required if row[field] is None)
                if absent:
                    raise ValueError(f"{path.name} line {reader.line_num} missing values for {', '.join(absent)}")
                group = ".".join([prefix, *(row[field] for field in identity)])
                for field in fields:
                    value = row[field]
                    counts[f"{group}.{field}"] = float(value or 0) if field == "exec_ms" else int(value or 0)
    return counts


def load_arm(snap_dir: Path, start: str, end: str) -> dict[str, float]:
    """Read snapshot deltas, checking each tracked series before combining it."""
    arm = snap_dir.parent.name

    def read(file, label):
        return (snap_dir / f"{file}.{label}.txt").read_text(encoding="utf-8")

    before, after = (sums(read("metrics", label), per_series=True) for label in (start, end))
    counts = dict.fromkeys(METRICS.values(), 0.0)
    counts.update({"activity.eager": 0.0, "persistence.total": 0.0})
    for series_key in sorted(before.keys() | after.keys()):
        name, service, operation, task_type, _ = series_key
        if name == "persistence_requests":
            key = f"persistence.{operation}"
        elif name == "activity_eager_execution":
            key = "activity.eager"
        elif name == "service_requests":
            key = METRICS.get((name, service, operation))
        elif name == "poll_success":
            key = METRICS.get((name, service, task_type))
        else:
            key = METRICS.get((name, service, ""))
        if key is None:
            continue
        delta = _difference(arm, key, before.get(series_key, 0), after.get(series_key, 0))
        counts[key] = counts.get(key, 0) + delta
        if name == "persistence_requests":
            counts["persistence.total"] += delta

    pg_before, pg_after = (_postgres(snap_dir, label) for label in (start, end))
    for key in sorted(pg_before.keys() | pg_after.keys()):
        counts[key] = _difference(arm, key, pg_before.get(key, 0), pg_after.get(key, 0))

    cpu_before, cpu_after = (cpu_seconds(read("cpu", label)) for label in (start, end))
    counts["server_cpu_s"] = round(_difference(arm, "server_cpu_s", cpu_before, cpu_after), 2)
    time_before, time_after = (int(read("time", label)) for label in (start, end))
    counts["window_s"] = _difference(arm, "window_s", time_before, time_after)
    return counts


def gates(
    arms: dict[str, dict[str, float]], first_start: dict[str, Optional[float]],
) -> list[str]:
    """Validate window start counts and the skew between first recorded starts."""
    failed = []
    stock, spec = (arms[arm].get("starts", 0) for arm in ARMS)
    if stock <= 0 or spec <= 0:
        failed.append("window starts must be positive in both arms")
    elif abs(spec - stock) > stock * 0.005:
        failed.append("window starts differ by more than 0.5% of stock")

    times = {arm: first_start.get(arm) for arm in ARMS}
    missing = [arm for arm, ts in times.items() if ts is None or not isfinite(ts)]
    if missing:
        failed.extend(f"{arm}: missing first start timestamp" for arm in missing)
    else:
        skew = abs(times["spec"] - times["stock"])
        if skew > 10:
            failed.append(f"first start skew is {skew:.3f} s (limit 10 s)")
    return failed


def _per_start(counts, value):
    starts = counts.get("starts", 0)
    return value / starts if starts else float("nan")


def _format(value):
    if not isfinite(value):
        return "—"
    if value == int(value):
        return str(int(value))
    return f"{value:.6g}"


def _row(*cells):
    return "| " + " | ".join(c if isinstance(c, str) else _format(c) for c in cells) + " |"


def render(
    arms: dict[str, dict[str, float]], failed: list[str],
    *, first_start: Optional[dict[str, Optional[float]]] = None,
) -> str:
    """Render both arms and their validity checks as Markdown."""
    lines = ["# Stock vs spec", "", "## Validity", ""]
    lines.extend(["**Failed**", "", *(f"- {check}" for check in failed)] if failed else ["**Passed**"])
    if any(arm not in arms for arm in ARMS):
        return "\n".join([*lines, "", "Full-window comparison unavailable.", ""])

    stock, spec = (arms[arm] for arm in ARMS)
    first_start = first_start or {}
    timestamps = [ts for ts in first_start.values() if ts is not None and isfinite(ts)]
    earliest = min(timestamps, default=0)
    offsets = [
        ts - earliest if ts is not None and isfinite(ts) else float("nan")
        for ts in (first_start.get(arm) for arm in ARMS)
    ]
    lines.extend(["", "| Metric | Stock | Spec |", "| --- | ---: | ---: |"])
    for key in ("starts", "closes.completed", "closes.failed", "closes.timed_out", "closes.terminated"):
        lines.append(_row(key, stock.get(key, 0), spec.get(key, 0)))
    lines.append(_row("First-start offset (s)", *offsets))

    lines.extend([
        "", "## Headline per start", "",
        "| Metric | Stock | Spec | Spec vs stock (Δ%) |", "| --- | ---: | ---: | ---: |",
    ])
    for key in HEADLINE:
        values = []
        for counts in (stock, spec):
            if key == "pg.temporal.rows_written":
                value = sum(counts.get(f"pg.temporal.tup_{op}", 0) for op in ("inserted", "updated", "deleted"))
            else:
                value = counts.get(key, 0)
            values.append(_per_start(counts, value))
        a, b = values
        change = f"{(b - a) / a:+.1%}" if a and isfinite(a) and isfinite(b) else "—"
        lines.append(_row(key, a, b, change))

    lines.extend([
        "", "## All persistence operations", "",
        "| Operation | Stock | Spec | Stock per start | Spec per start |",
        "| --- | ---: | ---: | ---: | ---: |",
    ])
    operations = (key for key in stock.keys() | spec.keys()
                  if key.startswith("persistence.") and key != "persistence.total")
    for key in sorted(operations, key=lambda key: (-stock.get(key, 0), key)):
        a, b = stock.get(key, 0), spec.get(key, 0)
        lines.append(_row(key, a, b, _per_start(stock, a), _per_start(spec, b)))

    lines.extend([
        "", "## All table writes", "",
        "| Database | Table | Stock inserts | Spec inserts | Stock updates | Spec updates | Stock deletes | Spec deletes |",
        "| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |",
    ])
    tables = {key.rsplit(".", 1)[0] for counts in (stock, spec) for key, delta in counts.items()
              if key.startswith("pg.table.") and delta}
    for table in sorted(tables):
        db, relname = table.split(".", 3)[2:]
        writes = [counts.get(f"{table}.n_tup_{op}", 0)
                  for op in ("ins", "upd", "del") for counts in (stock, spec)]
        lines.append(_row(db, relname, *writes))
    return "\n".join(lines) + "\n"


def _interval_ratios(counts):
    return {ratio: _per_start(counts, counts[key]) for ratio, key in INTERVAL_METRICS.items()}


def series(snap_dir: Path, labels: list[str]) -> list[dict[str, float]]:
    """Return ratios for consecutive label pairs, using NaN for zero starts."""
    return [_interval_ratios(load_arm(snap_dir, start, end)) for start, end in zip(labels, labels[1:])]


def _check_intervals(out, labels, failed):
    arms = {}
    for arm in ARMS:
        ends = {}
        for start, end in zip(labels, labels[1:]):
            context = f"{arm}: snapshots {start}–{end}"
            try:
                counts = load_arm(out / arm / "snap", start, end)
            except (OSError, ValueError) as error:
                failed.append(f"{context}: {str(error).removeprefix(f'{arm}: ')}")
                continue
            if counts["window_s"] <= 0:
                failed.append(f"{context}: elapsed time must be positive")
                continue
            if not isfinite(counts["starts"]) or counts["starts"] <= 0:
                failed.append(f"{context}: starts must be positive and finite")
                continue

            ratios = _interval_ratios(counts)
            for ratio, value in ratios.items():
                if not isfinite(value):
                    failed.append(f"{context}: {INTERVAL_METRICS[ratio]} / starts is not finite")
                    ratios[ratio] = None
            if start == labels[0] or end == labels[-1]:
                ends[start] = ratios

        first = ends.get(labels[0], {})
        last = ends.get(labels[-2], {})
        trends = {}
        for ratio, key in INTERVAL_METRICS.items():
            a, b = first.get(ratio), last.get(ratio)
            change = None
            if a is not None and b is not None:
                if a == b:
                    change = 0.0
                elif a:
                    change = (b - a) / a
                if change is None or not isfinite(change):
                    change = None
                    failed.append(f"{arm}: {key} / starts has undefined relative change ({_format(a)} to {_format(b)})")
                elif abs(change) > INTERVAL_CHANGE_LIMIT and not isclose(abs(change), INTERVAL_CHANGE_LIMIT):
                    failed.append(f"{arm}: {key} / starts changed {change:+.1%} (limit ±{INTERVAL_CHANGE_LIMIT:.0%})")
            trends[ratio] = {"first": a, "last": b, "relative_change": change}
        arms[arm] = trends

    return {
        "first_labels": labels[:2],
        "last_labels": labels[-2:],
        "relative_change_limit": INTERVAL_CHANGE_LIMIT,
        "arms": arms,
    }


def _render_interval_check(check, stock):
    first = "–".join(check["first_labels"])
    last = "–".join(check["last_labels"])
    lines = [
        "", "## Interval validity", "",
        f"First and last five-minute slices. Relative change limit ±{check['relative_change_limit']:.0%}.",
        "",
        f"| Arm | Metric | First ({first}) | Last ({last}) | Relative change |",
        "| --- | --- | ---: | ---: | ---: |",
    ]
    for arm, trends in check["arms"].items():
        for ratio, row in trends.items():
            first = row["first"] if row["first"] is not None else "—"
            last = row["last"] if row["last"] is not None else "—"
            change = row["relative_change"]
            lines.append(_row(
                arm, f"{INTERVAL_METRICS[ratio]} / starts", first, last,
                f"{change:+.1%}" if change is not None else "—",
            ))
    if stock:
        lines.extend([
            "", "## Earlier solo baseline", "",
            "The earlier run used SDK 1.31.0 and default worker slots and cache.",
            "", "| Metric | Stock measured window | Earlier solo run |",
            "| --- | ---: | ---: |",
            _row("Persistence requests per start", _per_start(stock, stock["persistence.total"]), "37.0"),
            _row("Workflow tasks completed per start", _per_start(stock, stock["wft.completed"]), "3.09"),
        ])
    return "\n".join(lines) + "\n"


def _first_start(arm_dir, sources):
    times = []
    for source in sorted(sources):
        try:
            ts = None
            with (arm_dir / source / "records.jsonl").open(encoding="utf-8") as records:
                for line in records:
                    if not line.strip():
                        continue
                    record = json.loads(line)
                    if not isinstance(record, dict):
                        return None
                    if record.get("call") in ("start", "signal_with_start"):
                        ts = record.get("ts")
                        break
            if not isinstance(ts, str):
                return None
            time = datetime.fromisoformat(ts[:-1] + "+00:00" if ts.endswith("Z") else ts)
            if time.tzinfo is None:
                return None
        except (OSError, ValueError):
            return None
        times.append(time.timestamp())
    return min(times, default=None)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("out", type=Path)
    parser.add_argument("start", help="first snapshot label")
    parser.add_argument("end", help="last snapshot label")
    parser.add_argument(
        "--check-intervals", action="store_true",
        help="validate consecutive five-minute snapshots and the first-to-last change",
    )
    args = parser.parse_args()

    start, end = args.start, args.end
    if args.check_intervals:
        if not all(label.isascii() and label.isdecimal() for label in (start, end)):
            parser.error("--check-intervals requires numeric snapshot labels")
        first, last = int(start), int(end)
        if first >= last:
            parser.error("--check-intervals requires an end label greater than the start label")
        labels = [f"{index:02d}" for index in range(first, last + 1)]
        start, end = labels[0], labels[-1]

    arms = {}
    failed = []
    for arm in ARMS:
        try:
            arms[arm] = load_arm(args.out / arm / "snap", start, end)
        except (OSError, ValueError) as error:
            if not args.check_intervals:
                parser.exit(1, f"{parser.prog}: {error}\n")
            failed.append(f"{arm}: full window {start}–{end}: {str(error).removeprefix(f'{arm}: ')}")

    sources = {path.parent.name for arm in ARMS for name in ("records.jsonl", "config.json")
               for path in (args.out / arm).glob(f"*/{name}")}
    first_start = {arm: _first_start(args.out / arm, sources) for arm in ARMS}
    if len(arms) == len(ARMS):
        failed.extend(gates(arms, first_start))
    if args.check_intervals:
        check = _check_intervals(args.out, labels, failed)

    markdown = render(arms, failed, first_start=first_start)
    report = {"arms": arms, "first_start": first_start, "failed": failed}
    if args.check_intervals:
        markdown += _render_interval_check(check, arms.get("stock"))
        report["interval_check"] = check
    (args.out / "compare.md").write_text(markdown, encoding="utf-8")
    (args.out / "compare.json").write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
    return int(bool(failed))


if __name__ == "__main__":
    raise SystemExit(main())
