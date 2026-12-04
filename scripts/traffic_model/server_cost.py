"""Server-cost functions and a Markdown report for an archived local benchmark window."""

import argparse
from datetime import datetime
import json
import math
from pathlib import Path
import re
import subprocess
import sys


def counter_delta(values):
    """Increase of a monotonic counter sampled in order. For each consecutive pair (a, b):
    add b - a if b >= a, otherwise the counter was reset, so add b. Return the sum (0 for fewer than 2 values)."""
    total = 0
    for a, b in zip(values, values[1:]):
        total += b - a if b >= a else b
    return total


def bucket_cpu(loaded_cpu_s, loaded_samples, quiet_cpu_per_s, quiet_samples, window_s):
    """loaded_samples and quiet_samples map bucket name -> number of CPU profile samples.
    For every bucket in loaded_samples:
      gross = loaded_cpu_s * loaded_samples[b] / sum(loaded_samples.values())
      background = quiet_cpu_per_s * window_s * quiet_samples.get(b, 0) / sum(quiet_samples.values())
                   (background = 0 when quiet_cpu_per_s == 0)
      net = gross - background
    Raise ValueError if quiet_cpu_per_s > 0 and quiet_samples is empty.
    Return {bucket: {"gross": gross, "background": background, "net": net}}."""
    if quiet_cpu_per_s > 0 and not quiet_samples:
        raise ValueError("quiet_samples is empty but quiet_cpu_per_s > 0")
    loaded_total = sum(loaded_samples.values())
    quiet_total = sum(quiet_samples.values())
    result = {}
    for b, count in loaded_samples.items():
        gross = loaded_cpu_s * count / loaded_total
        background = 0
        if quiet_cpu_per_s > 0:
            background = quiet_cpu_per_s * window_s * quiet_samples.get(b, 0) / quiet_total
        result[b] = {"gross": gross, "background": background, "net": gross - background}
    return result


def cost_table(units, counts, window_s):
    """units maps bucket -> resource units used in the window (for example net CPU-seconds).
    counts maps bucket -> number of operations, or None when unknown.
    For each bucket return {"bucket", "per_hour": units * 3600 / window_s,
    "share": units / sum(units.values()), "per_op": units / count, or None when count is None or 0}.
    Raise ValueError if sum(units.values()) <= 0. Sort by per_hour, largest first."""
    total = sum(units.values())
    if total <= 0:
        raise ValueError("sum of units must be positive")
    rows = []
    for bucket, used in units.items():
        count = counts[bucket]
        rows.append({
            "bucket": bucket,
            "per_hour": used * 3600 / window_s,
            "share": used / total,
            "per_op": used / count if count else None,
        })
    return sorted(rows, key=lambda r: r["per_hour"], reverse=True)


def to_markdown(rows, unit):
    """Return a Markdown table:
    | Operation | <unit>/h | Share | <unit>/op |
    |---|---:|---:|---:|
    one line per row: bucket, per_hour with 1 decimal, share as a percent with 1 decimal and "%",
    per_op formatted with f"{v:.6g}" or "n/a" when None. Lines joined with "\\n", no trailing newline."""
    lines = [f"| Operation | {unit}/h | Share | {unit}/op |", "|---|---:|---:|---:|"]
    for row in rows:
        per_op = "n/a" if row["per_op"] is None else f"{row['per_op']:.6g}"
        lines.append(f"| {row['bucket']} | {row['per_hour']:.1f} | {row['share'] * 100:.1f}% | {per_op} |")
    return "\n".join(lines)


SHARED_BUCKETS = {
    "runtime", "gc", "rpc_transport", "membership", "telemetry_export",
    "serialization", "persistence", "history_queue_shared",
}
HISTORY_QUEUES = {"timer_queue", "transfer_queue"}
UNATTRIBUTED = "other"


def bucket_service(bucket):
    if bucket == UNATTRIBUTED:
        return "Unattributed"
    if bucket in SHARED_BUCKETS or bucket.startswith("shared:"):
        return "Shared"
    if bucket.startswith("history_") or bucket in HISTORY_QUEUES:
        return "History"
    return bucket.capitalize() if bucket in {"frontend", "matching"} else "n/a"


def cpu_total(summary):
    cpu = summary["cpu"]
    if cpu.get("process_cpu_s") is not None:
        return cpu["process_cpu_s"], cpu.get("process_cpu_source") or "process counter"
    return cpu.get("profile_estimate_cpu_s"), "profile estimate"


def cpu_attribution(summary, quiet):
    cpu = summary["cpu"]
    seconds = summary["window"]["seconds"]
    gross, source = cpu_total(summary)
    samples = cpu["buckets"]
    sample_count = sum(samples.values())
    quiet_samples, quiet_rate, quiet_source = {}, 0, "quiet window not supplied"
    if quiet is not None:
        quiet_cpu, quiet_source = cpu_total(quiet)
        if quiet_cpu is not None:
            quiet_rate = quiet_cpu / quiet["window"]["seconds"]
        else:
            quiet_rate = quiet["cpu"].get("cpu_per_s")
            if quiet_rate is None:
                raise ValueError("quiet window has no server CPU measurement")
        quiet_samples = quiet["cpu"]["buckets"]

    background = quiet_rate * seconds
    expected = None if gross is None else gross - background
    parts = dict.fromkeys(("exclusive", "shared", "unattributed"), 0.0)
    lines = [
        "| Bucket | Service | Count/s | CPU-s/h | Share | CPU-ms/op |",
        "|---|---|---:|---:|---:|---:|",
    ]
    if sample_count and gross is not None:
        # Include quiet-only buckets so the full background is subtracted.
        all_samples = {**dict.fromkeys(quiet_samples, 0), **samples}
        all_samples.setdefault(UNATTRIBUTED, 0)
        estimate = bucket_cpu(gross, all_samples, quiet_rate, quiet_samples, seconds)
        units = {bucket: values["net"] for bucket, values in estimate.items()}
        counts = {}
        for bucket, net in units.items():
            service = bucket_service(bucket)
            category = service.lower() if service in {"Shared", "Unattributed"} else "exclusive"
            parts[category] += net
            counts[bucket] = cpu["denominators"].get(bucket) if category == "exclusive" else None
        if sum(units.values()) > 0:
            for row in cost_table(units, counts, seconds):
                bucket = row["bucket"]
                label = "other (unattributed)" if bucket == UNATTRIBUTED else bucket
                per_op = row["per_op"]
                lines.append(
                    f"| {label} | {bucket_service(bucket)} | {number(counts[bucket], 1 / seconds)} | "
                    f"{row['per_hour']:.1f} | {row['share']:.1%} | "
                    f"{'n/a' if per_op is None else f'{per_op * 1000:.6g}'} |"
                )
        else:
            lines.append("| Net CPU total is nonpositive | n/a | n/a | n/a | n/a | n/a |")
    else:
        lines.append("| CPU attribution unavailable | n/a | n/a | n/a | n/a | n/a |")

    summed = sum(parts.values())
    passed = (
        sample_count > 0 and expected is not None
        and math.isclose(summed, expected, rel_tol=0.01, abs_tol=1e-9)
    )
    status = "PASS" if passed else "FAIL"
    reconciliation = [
        f"**{status}** — {number(summed)} CPU-s bucket sum vs {number(expected)} CPU-s server total.",
        f"Exclusive {parts['exclusive']:.3f} + shared {parts['shared']:.3f} + "
        f"unattributed {parts['unattributed']:.3f} CPU-s.",
        f"Server total uses {number(gross)} CPU-s gross ({source}) minus "
        f"{background:.3f} CPU-s background ({quiet_source}).",
    ]
    return lines, reconciliation, sample_count


def number(value, factor=1, precision=3):
    return "n/a" if value is None else f"{value * factor:,.{precision}f}"


def query_rows(queries, name):
    return [row for row in queries.get(name, {}).get("result", []) if row["value"] is not None]


def query_total(queries, name):
    rows = query_rows(queries, name)
    return sum(row["value"] for row in rows) if rows else None


def timer_fidelity(queries):
    lines = ["| Percentile | History timer task queue latency |", "|---|---:|"]
    for percentile in (50, 95, 99):
        # Also recognize archived PromQL when a caller used a different query key.
        name = f"timer_queue_latency_p{percentile}"
        if name not in queries:
            for key, query in queries.items():
                expr = query.get("expr", "")
                quantile = re.match(r"\s*histogram_quantile\(\s*(0\.\d+)\s*,", expr)
                if (quantile and float(quantile[1]) == percentile / 100
                        and "task_latency_queue_bucket" in expr and "Timer" in expr):
                    name = key
                    break
        rows = query_rows(queries, name)
        value = f"{rows[0]['value']:.6g} s" if len(rows) == 1 else "not measured"
        lines.append(f"| p{percentile} | {value} |")
    return lines


def persistence_kind(operation):
    if operation == "GetOrCreateShard":
        return None
    if operation.startswith(("Get", "List", "Read", "Count", "Scan")):
        return "read"
    if operation.startswith(("Create", "Update", "Delete", "Append", "Complete",
                             "RangeComplete", "Record", "Upsert", "Prune", "Initialize", "Set")):
        return "write"
    return None


def database_costs(queries, groups, seconds):
    per_hour = 3600 / seconds
    api = query_rows(queries, "persistence_requests_by_operation")
    visibility = query_rows(queries, "visibility_requests_by_operation")
    lines = [
        "### Persistence API requests",
        "",
        "Reads and writes count API calls classified by operation.",
        "",
        "| Operation | Service | Count/s | DB reads/h | DB writes/h |",
        "|---|---|---:|---:|---:|",
    ]
    for row in sorted(api + visibility, key=lambda r: -r["value"]):
        labels, count = row["labels"], row["value"]
        if count == 0:
            continue
        operation = labels["operation"]
        service = labels.get("service_name", "Visibility").capitalize()
        kind = persistence_kind(operation)
        reads = number(count if kind == "read" else None, per_hour, 1)
        writes = number(count if kind == "write" else None, per_hour, 1)
        lines.append(f"| {operation} | {service} | {number(count, 1 / seconds)} | {reads} | {writes} |")
    lines.extend([
        "",
        "### Postgres statements",
        "",
        "Counts are SQL statement calls. Mixed groups retain their total call rate.",
        "",
        "| Statement group | Service | Count/s | DB reads/h | DB writes/h | WAL bytes/h |",
        "|---|---|---:|---:|---:|---:|",
    ])
    server_groups = {
        group: data for group, data in groups.items()
        if group != "capture and schema (not server load)"
    }
    for group, data in server_groups.items():
        count = data["calls"]
        kind = group.rsplit(" ", 1)[-1]
        reads = number(count if kind in {"read", "read-lock"} else None, per_hour, 1)
        writes = number(count if kind in {"write", "append", "insert", "delete"} else None, per_hour, 1)
        wal = number(data.get("wal_bytes"), per_hour, 0)
        lines.append(f"| {group} | Postgres | {number(count, 1 / seconds)} | {reads} | {writes} | {wal} |")
    api_calls = sum(r["value"] for r in api) if api else None
    visibility_calls = sum(r["value"] for r in visibility) if visibility else None
    sql_calls = sum(group["calls"] for group in server_groups.values())
    reconciliation = (
        f"The window recorded {number(api_calls, precision=1)} persistence API calls, "
        f"{number(visibility_calls, precision=1)} visibility API calls, and "
        f"{number(sql_calls, precision=1)} Postgres statement calls "
        "(including transaction control, excluding capture and schema). "
        "One API call can issue multiple SQL statements."
    )
    return lines, reconciliation


def timeline_stamp(unix):
    return datetime.fromtimestamp(unix).astimezone().isoformat(sep=" ", timespec="seconds")


def build_revision():
    binary = Path(__file__).resolve().parents[2] / "workers/go/.devserver/temporal-server"
    if binary.is_file():
        try:
            info = subprocess.check_output(["go", "version", "-m", str(binary)], text=True)
        except (OSError, subprocess.CalledProcessError):
            return None
        match = re.search(r"\bvcs\.revision=(\w+)", info)
        if match:
            return match[1]
    return None


def report(run_dir, config, configure, summary, quiet):
    source, time_scale = config["source"], config["time_scale"]
    # model.py archives the source but run.sh only records the load scale in the directory name.
    run_name = re.fullmatch(rf"{re.escape(source)}-(.+)-\d{{8}}T\d{{6}}", run_dir.name)
    scale = config.get("scale", run_name[1] if run_name else "n/a")
    rate_flag = re.search(r"--max-iterations-per-second\s+(\S+)", configure)
    target = rate_flag[1] if rate_flag else "n/a"
    window = summary["window"]
    seconds = window["seconds"]
    if seconds <= 0 or time_scale <= 0:
        raise ValueError("window duration and time_scale must be positive")
    queries = (summary.get("prometheus") or {}).get("queries", {})
    cpu_lines, cpu_reconciliation, samples = cpu_attribution(summary, quiet)
    db_lines, db_reconciliation = database_costs(queries, summary["pg_statements"]["groups"], seconds)
    storage = summary["storage"]
    revision = build_revision() or "unavailable"
    lines = [
        f"# {source} local benchmark",
        "",
        f"- Load scale {scale}, `time_scale` {time_scale:.9g}.",
        f"- Window {timeline_stamp(window['start'])} to {timeline_stamp(window['end'])} "
        f"(Unix {window['start']}–{window['end']}, {seconds:g} s).",
        f"- Local single-process Temporal server, Postgres 16.8, 128 history shards, build `{revision}`.",
        "",
        "Time compression preserves operations per run and steady-state operation rates. "
        "It reduces open inventory and retained storage by `time_scale`.",
        "Timers and activities shorter than about a second become sub-second. "
        "Heartbeat counts and worker slot occupancy shrink.",
        "Workflows whose source traces were open end after their last observed command. "
        "Those closes are synthetic.",
        "",
        "## Achieved vs target load",
        "",
        "| Metric | Target | Achieved |",
        "|---|---:|---:|",
        f"| Starts/s | {target} | {number(query_total(queries, 'workflow_starts'), 1 / seconds)} |",
        f"| Actions/s | n/a | {number(query_total(queries, 'actions_by_type'), 1 / seconds)} |",
        f"| Closes/s | n/a | {number(query_total(queries, 'workflow_closes'), 1 / seconds)} |",
        "",
        "Starts count Frontend StartWorkflowExecution and SignalWithStartWorkflowExecution requests. "
        "Closes count successful workflows.",
        "",
        "## Timer fidelity",
        "",
        *timer_fidelity(queries),
        "",
        'Use `histogram_quantile(q, sum by (le) (rate(task_latency_queue_bucket'
        '{service_name="history",task_type=~"Timer.*"}[$range])))` with `q` set to 0.50, 0.95 or 0.99.',
        "",
        "**Step 5.2** — n/a (local run)",
        "",
        "## Per-operation cost",
        "",
        "CPU values subtract the quiet baseline when supplied. Shared buckets retain their own CPU.",
        "",
        *cpu_lines,
        "",
        *db_lines,
        "",
        "### History event and mutable state bytes",
        "",
        "| Operation | Service | Bytes/h |",
        "|---|---|---:|",
    ]
    for row in query_rows(queries, "history_event_bytes_by_operation"):
        labels = row["labels"]
        lines.append(f"| {labels['operation']} | {labels['service_name'].capitalize()} "
                     f"| {number(row['value'], 3600 / seconds, 0)} |")
    mutable = query_total(queries, "mutable_state_bytes_persisted")
    temporal_only = storage["tables"] and not any("." in table for table in storage["tables"])
    lines.extend([
        f"| Persisted mutable state | History | {number(mutable, 3600 / seconds, 0)} |",
        "",
        "## Reconciliation",
        "",
        *cpu_reconciliation,
        "",
        db_reconciliation,
        "",
        "## Storage",
        "",
        f"Observed {storage['bytes_delta']:+,} bytes and {storage['rows_delta']:+,} live rows "
        f"over {seconds:g} s.",
        f"Estimated growth without compression over the same observation period "
        f"(`1/time_scale`, {1 / time_scale:.3g}×) is {storage['bytes_delta'] / time_scale:+,.0f} bytes.",
        *(["This archive sizes the Temporal database only. Visibility storage is unavailable."] if temporal_only else []),
        "",
        "## Sampling",
        "",
        f"{samples:,} loaded CPU profile samples. Buckets under about 1% of samples are noise at this scale.",
    ])
    return "\n".join(lines) + "\n"


def load_summary(directory):
    path = directory / "window-summary.json"
    if not path.exists():
        subprocess.run([sys.executable, str(Path(__file__).with_name("window.py")), str(directory)],
                       check=True, stdout=subprocess.DEVNULL)
    return json.loads(path.read_text(encoding="utf-8"))


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("run_dir", type=Path)
    parser.add_argument("--quiet", type=Path, help="quiet window directory")
    parser.add_argument("--out", type=Path, help="report path (default: stdout)")
    args = parser.parse_args(argv)
    try:
        config = json.loads((args.run_dir / "config.json").read_text(encoding="utf-8"))
        configure = (args.run_dir / "configure.txt").read_text(encoding="utf-8")
        summary = load_summary(args.run_dir / "window")
        quiet = load_summary(args.quiet) if args.quiet is not None else None
        markdown = report(args.run_dir, config, configure, summary, quiet)
        if args.out is None:
            sys.stdout.write(markdown)
        else:
            args.out.write_text(markdown, encoding="utf-8")
    except (OSError, KeyError, ValueError, subprocess.CalledProcessError) as error:
        parser.exit(1, f"{parser.prog}: {error}\n")


if __name__ == "__main__":
    main()
