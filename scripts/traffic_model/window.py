"""Summarize one archived measurement window into window-summary.json (step 6.1).

Usage: python3 window.py WINDOW_DIR [--prometheus URL | --no-prometheus] [--out FILE]
         [--buckets buckets.json] [--queries queries.json]

WINDOW_DIR is the folder capture.sh writes: window.json ({"start", "end"} unix seconds),
cpu-<n>.pb.gz (CPU profiles), pg_stat_statements.{start,end}.csv, pg_sizes.{start,end}.csv and,
optionally, process_cpu.csv (header unix,cpu_seconds[,pid]: cumulative server process CPU samples).
Profiles are read with `go tool pprof -raw`; Prometheus is queried over its HTTP API.

Output (default WINDOW_DIR/window-summary.json), one JSON object:
{
  "window": {"dir", "start", "end", "seconds"},
  "cpu": {
    "profiles": [{"file", "duration_s", "samples", "cpu_s", "buckets": {bucket: samples}}],
    "profiled_s":   sum of profile durations,
    "profiled_cpu_s": CPU-seconds in all profiles (samples x sampling period),
    "cpu_per_s":    profiled_cpu_s / profiled_s (mean cores busy while profiled),
    "profile_estimate_cpu_s": cpu_per_s * window seconds,
    "process_cpu_s": server process CPU-seconds over the window, or null: Prometheus query
                    server_process_cpu_seconds if it has data, else process_cpu.csv,
    "process_cpu_source": "prometheus", "process_cpu.csv" or null,
    "buckets": {bucket: samples summed over profiles},        # bucket_cpu's loaded/quiet samples
    "bucket_share": {bucket: samples / total samples},
    "denominators": {bucket: operation count over the window, or null},
    "other_top": [{"stack": "leaf < caller < ...", "samples"}]  # largest unattributed stacks
  },
  "prometheus": {"url", "time": end, "range": "<seconds>s",
                 "queries": {name: {"resource", "expr", "result": [{"labels": {}, "value": float}]}
                                   or {..., "error": str}}},
  "pg_statements": {"groups": {group: {"operations", "statements", "calls", "rows",
                                       "total_exec_time_ms", "shared_blks_hit", "shared_blks_read",
                                       "shared_blks_written", "wal_bytes"}},
                    "unmapped_top": [{"query", "calls", "total_exec_time_ms"}]},
  "storage": {"tables": {table: {"bytes_start", "bytes_end", "bytes_delta", "rows_delta"}},
              "bytes_delta": total, "rows_delta": total}
}
Counter deltas use server_cost.counter_delta, so a reset between start and end counts the end value.
"""

import argparse
import csv
import glob
import json
import os
import re
import subprocess
import urllib.parse
import urllib.request

from server_cost import counter_delta

HERE = os.path.dirname(os.path.abspath(__file__))
PG_COLUMNS = ("calls", "rows", "total_exec_time", "shared_blks_hit", "shared_blks_read",
              "shared_blks_written", "wal_bytes")


def parse_pprof_raw(text):
    """Parse `go tool pprof -raw` output of a CPU profile.
    Return (duration_s, period_ns, [(sample_count, cpu_ns, [function names, leaf first])])."""
    duration, period, samples, locations = 0.0, 0, [], {}
    section, current = None, None
    for line in text.splitlines():
        if line.startswith("Duration:"):
            duration = float(line.split()[1])
        elif line.startswith("Period:"):
            period = int(line.split()[1])
        elif line.startswith(("Samples:", "Locations", "Mappings")):
            section = line.split()[0].rstrip(":")
        elif section == "Samples":
            m = re.match(r"\s*(\d+)\s+(\d+): ([\d ]+?)\s*$", line)
            if m:  # label lines and the column header do not match
                samples.append((int(m[1]), int(m[2]), m[3].split()))
        elif section == "Locations":
            m = re.match(r"\s*(\d+): 0x[0-9a-f]+ M=\d+ (\S+)", line)
            if m:
                current = m[1]
                locations[current] = [m[2]]
            elif current and line.startswith(" "):
                m = re.match(r"\s+(\S+) \S+:\d+", line)  # inlined caller of the line above
                if m:
                    locations[current].append(m[1])
    stacks = [(n, ns, [f for loc in ids for f in locations.get(loc, ["?"])]) for n, ns, ids in samples]
    return duration, period, stacks


def classify(frames, rules, fallback):
    """Return the bucket of the first rule whose compiled pattern matches the stack text."""
    stack = "\n".join(frames)
    for bucket, pattern in rules:
        if pattern.search(stack):
            return bucket
    return fallback


def compile_rules(buckets):
    return [(r["bucket"], re.compile(r["pattern"])) for r in buckets["rules"]]


def summarize_profiles(paths, buckets, pprof_raw):
    rules, fallback = compile_rules(buckets), buckets["fallback"]
    profiles, totals, other = [], {}, {}
    for path in paths:
        duration, _, stacks = parse_pprof_raw(pprof_raw(path))
        counts, cpu_ns = {}, 0
        for n, ns, frames in stacks:
            bucket = classify(frames, rules, fallback)
            counts[bucket] = counts.get(bucket, 0) + n
            cpu_ns += ns
            if bucket == fallback:
                key = " < ".join(frames[:8])
                other[key] = other.get(key, 0) + n
        for bucket, n in counts.items():
            totals[bucket] = totals.get(bucket, 0) + n
        profiles.append({"file": os.path.basename(path), "duration_s": duration,
                         "samples": sum(counts.values()), "cpu_s": cpu_ns / 1e9, "buckets": counts})
    profiled_s = sum(p["duration_s"] for p in profiles)
    profiled_cpu_s = sum(p["cpu_s"] for p in profiles)
    total = sum(totals.values())
    return {
        "profiles": profiles,
        "profiled_s": profiled_s,
        "profiled_cpu_s": profiled_cpu_s,
        "cpu_per_s": profiled_cpu_s / profiled_s if profiled_s else None,
        "buckets": dict(sorted(totals.items(), key=lambda kv: -kv[1])),
        "bucket_share": {b: n / total for b, n in sorted(totals.items(), key=lambda kv: -kv[1])},
        "other_top": [{"stack": s, "samples": n} for s, n in sorted(other.items(), key=lambda kv: -kv[1])[:15]],
    }


def process_cpu_seconds(path, start, end):
    """CPU-seconds over [start, end] from cumulative process CPU samples, scaled to the window
    from the first and last sample inside it. None if fewer than two samples fall inside."""
    if not os.path.exists(path):
        return None
    with open(path) as f:
        rows = [(float(r["unix"]), float(r["cpu_seconds"])) for r in csv.DictReader(f)
                if start <= float(r["unix"]) <= end]
    if len(rows) < 2 or rows[-1][0] == rows[0][0]:
        return None
    return counter_delta([cpu for _, cpu in rows]) * (end - start) / (rows[-1][0] - rows[0][0])


def prometheus_query(url, expr, at):
    query = urllib.parse.urlencode({"query": expr, "time": at})
    with urllib.request.urlopen(f"{url}/api/v1/query?{query}", timeout=60) as resp:
        body = json.load(resp)
    if body.get("status") != "success":
        raise RuntimeError(body.get("error", "query failed"))
    values = [(r["metric"], float(r["value"][1])) for r in body["data"]["result"]]
    return [{"labels": m, "value": None if v != v else v} for m, v in values]  # NaN (empty histogram) -> null


def run_queries(queries, start, end, query_fn):
    rng = f"{int(end - start)}s"
    out = {}
    for name, q in queries["queries"].items():
        expr = q["expr"].replace("$range", rng)
        entry = {"resource": q["resource"], "expr": expr}
        try:
            entry["result"] = query_fn(expr, end)
        except Exception as e:  # keep the other queries; the report shows which one failed
            entry["error"] = str(e)
        out[name] = entry
    return rng, out


def denominators(buckets, query_results):
    out = {}
    for bucket, names in buckets["denominators"].items():
        values = [r["value"] for n in names or [] for r in query_results.get(n, {}).get("result", [])
                  if r["value"] is not None]
        out[bucket] = sum(values) if values else None
    return out


def read_csv(path):
    with open(path, newline="") as f:
        return list(csv.DictReader(f))


def pg_statement_deltas(start_rows, end_rows, rules):
    """Group per-statement counter deltas by the first matching rule."""
    def by_key(rows):
        keyed = {}
        for r in rows:
            k = (r["datname"], r["queryid"])
            acc = keyed.setdefault(k, {"query": r["query"], **{c: 0.0 for c in PG_COLUMNS}})
            for c in PG_COLUMNS:
                acc[c] += float(r[c] or 0)
        return keyed

    compiled = [(re.compile(r["pattern"], re.I), r["group"], r["operations"]) for r in rules]
    before, after = by_key(start_rows), by_key(end_rows)
    groups, unmapped = {}, []
    for k, row in after.items():
        prev = before.get(k, {})
        delta = {c: counter_delta([prev.get(c, 0.0), row[c]]) for c in PG_COLUMNS}
        if not delta["calls"]:
            continue
        query = row["query"].strip()
        group, operations = "unmapped", None
        for pattern, name, ops in compiled:
            m = pattern.search(query)
            if m:
                group, operations = m.expand(name), ops
                break
        g = groups.setdefault(group, {"operations": operations, "statements": 0,
                                      **{c: 0.0 for c in PG_COLUMNS}})
        g["statements"] += 1
        for c in PG_COLUMNS:
            g[c] += delta[c]
        if group == "unmapped":
            unmapped.append({"query": query, "calls": delta["calls"], "total_exec_time_ms": delta["total_exec_time"]})
    for g in groups.values():
        g["total_exec_time_ms"] = g.pop("total_exec_time")
    ordered = dict(sorted(groups.items(), key=lambda kv: -kv[1]["total_exec_time_ms"]))
    unmapped.sort(key=lambda u: -u["total_exec_time_ms"])
    return {"groups": ordered, "unmapped_top": unmapped[:10]}


def storage_deltas(start_rows, end_rows):
    def by_table(rows):  # datname column is optional (older captures sized only the temporal DB)
        return {(f"{r['datname']}." if r.get("datname") else "") + r["relname"]:
                (int(r["bytes"]), int(r["n_live_tup"])) for r in rows}

    before, after = by_table(start_rows), by_table(end_rows)
    tables = {}
    for t in sorted(set(before) | set(after)):
        b0, r0 = before.get(t, (0, 0))
        b1, r1 = after.get(t, (0, 0))
        tables[t] = {"bytes_start": b0, "bytes_end": b1, "bytes_delta": b1 - b0, "rows_delta": r1 - r0}
    tables = dict(sorted(tables.items(), key=lambda kv: -kv[1]["bytes_delta"]))
    return {"tables": tables,
            "bytes_delta": sum(t["bytes_delta"] for t in tables.values()),
            "rows_delta": sum(t["rows_delta"] for t in tables.values())}


def go_pprof_raw(path):
    return subprocess.run(["go", "tool", "pprof", "-raw", "-symbolize=none", path],
                          check=True, capture_output=True, text=True).stdout


def summarize(window_dir, buckets, queries, query_fn=None, pprof_raw=go_pprof_raw):
    """Build the window summary. query_fn(expr, at) -> [{"labels", "value"}], or None to skip Prometheus."""
    with open(os.path.join(window_dir, "window.json")) as f:
        win = json.load(f)
    start, end = win["start"], win["end"]
    seconds = end - start
    profiles = sorted(glob.glob(os.path.join(window_dir, "cpu-*.pb.gz")),
                      key=lambda p: int(re.search(r"cpu-(\d+)", p)[1]))
    cpu = summarize_profiles(profiles, buckets, pprof_raw)
    cpu["profile_estimate_cpu_s"] = cpu["cpu_per_s"] * seconds if cpu["cpu_per_s"] is not None else None
    cpu["process_cpu_s"] = process_cpu_seconds(os.path.join(window_dir, "process_cpu.csv"), start, end)
    cpu["process_cpu_source"] = "process_cpu.csv" if cpu["process_cpu_s"] is not None else None

    prom = None
    if query_fn is not None:
        rng, results = run_queries(queries, start, end, query_fn)
        prom = {"time": end, "range": rng, "queries": results}
        series = results.get("server_process_cpu_seconds", {}).get("result") or []
        if series and series[0]["value"] is not None:  # exporter beats the file sampler
            cpu["process_cpu_s"], cpu["process_cpu_source"] = series[0]["value"], "prometheus"
    cpu["denominators"] = denominators(buckets, prom["queries"] if prom else {})

    path = lambda name: os.path.join(window_dir, name)
    return {
        "window": {"dir": os.path.abspath(window_dir), "start": start, "end": end, "seconds": seconds},
        "cpu": cpu,
        "prometheus": prom,
        "pg_statements": pg_statement_deltas(read_csv(path("pg_stat_statements.start.csv")),
                                             read_csv(path("pg_stat_statements.end.csv")),
                                             queries["pg_statements"]),
        "storage": storage_deltas(read_csv(path("pg_sizes.start.csv")), read_csv(path("pg_sizes.end.csv"))),
    }


def main():
    ap = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    ap.add_argument("window_dir")
    ap.add_argument("--prometheus", default="http://localhost:9090")
    ap.add_argument("--no-prometheus", action="store_true")
    ap.add_argument("--buckets", default=os.path.join(HERE, "buckets.json"))
    ap.add_argument("--queries", default=os.path.join(HERE, "queries.json"))
    ap.add_argument("--out")
    args = ap.parse_args()
    with open(args.buckets) as f:
        buckets = json.load(f)
    with open(args.queries) as f:
        queries = json.load(f)
    query_fn = None if args.no_prometheus else (lambda e, t: prometheus_query(args.prometheus, e, t))
    summary = summarize(args.window_dir, buckets, queries, query_fn)
    if summary["prometheus"]:
        summary["prometheus"]["url"] = args.prometheus
    out = args.out or os.path.join(args.window_dir, "window-summary.json")
    with open(out, "w") as f:
        json.dump(summary, f, indent=1)
    print(out)


if __name__ == "__main__":
    main()
