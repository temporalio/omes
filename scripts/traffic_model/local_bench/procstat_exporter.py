"""Prometheus exporter for the local benchmark (standard library only), on 127.0.0.1:9095.

The source-built Temporal server exports no process metrics, and Postgres runs in Docker, so this
serves what the dashboard and window analysis need:
  bench_process_cpu_seconds_total{proc}   cumulative CPU of temporal-server, worker, driver, project-server
  bench_process_resident_bytes{proc}
  bench_pg_<counter>_total                pg_stat_database (temporal db) and pg_stat_wal counters
Run: python3 procstat_exporter.py   (server.sh starts it with `exporter`).
"""

import http.server
import os
import re
import subprocess

HERE = os.path.dirname(os.path.abspath(__file__))
PROCS = [  # (label, regex on the command line); first match wins
    ("temporal-server", re.compile(r"temporal-server .*start")),
    ("worker", re.compile(r"--app trafficprofile worker")),
    ("project-server", re.compile(r"--app trafficprofile project-server")),
    ("driver", re.compile(r"omes run-scenario-with-worker")),
]
PG_SQL = (
    "SELECT xact_commit, xact_rollback, tup_inserted, tup_updated, tup_deleted, tup_fetched, blks_read, blks_hit,"
    " (SELECT wal_records FROM pg_stat_wal), (SELECT wal_bytes FROM pg_stat_wal)"
    " FROM pg_stat_database WHERE datname = 'temporal'"
)
PG_NAMES = ["xact_commit", "xact_rollback", "tup_inserted", "tup_updated", "tup_deleted", "tup_fetched",
            "blks_read", "blks_hit", "wal_records", "wal_bytes"]


def cpu_seconds(text):
    """Parse ps TIME: [DD-]HH:MM:SS(.ss) or MM:SS(.ss)."""
    days, _, rest = text.rpartition("-")
    parts = [float(p) for p in rest.split(":")]
    while len(parts) < 3:
        parts.insert(0, 0.0)
    h, m, s = parts
    return (int(days) if days else 0) * 86400 + h * 3600 + m * 60 + s


def process_lines():
    out = subprocess.run(["ps", "-axo", "time=,rss=,command="], capture_output=True, text=True).stdout
    cpu, rss = {}, {}
    for line in out.splitlines():
        fields = line.split(None, 2)
        if len(fields) < 3:
            continue
        for label, rx in PROCS:
            if rx.search(fields[2]):
                cpu[label] = cpu.get(label, 0.0) + cpu_seconds(fields[0])
                rss[label] = rss.get(label, 0) + int(fields[1]) * 1024
                break
    lines = ["# TYPE bench_process_cpu_seconds_total counter"]
    lines += [f'bench_process_cpu_seconds_total{{proc="{k}"}} {v:.2f}' for k, v in sorted(cpu.items())]
    lines += ["# TYPE bench_process_resident_bytes gauge"]
    lines += [f'bench_process_resident_bytes{{proc="{k}"}} {v}' for k, v in sorted(rss.items())]
    return lines


def pg_lines():
    try:
        out = subprocess.run(
            ["docker", "compose", "-f", os.path.join(HERE, "compose.yml"), "exec", "-T", "postgres",
             "psql", "-U", "temporal", "-d", "temporal", "-At", "-F", ",", "-c", PG_SQL],
            capture_output=True, text=True, timeout=4).stdout.strip()
        values = out.split(",")
    except (subprocess.TimeoutExpired, OSError):
        return []
    if len(values) != len(PG_NAMES):
        return []
    return [f"# TYPE bench_pg_{n}_total counter\nbench_pg_{n}_total {v}" for n, v in zip(PG_NAMES, values)]


class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        body = ("\n".join(process_lines() + pg_lines()) + "\n").encode()
        self.send_response(200)
        self.send_header("Content-Type", "text/plain; version=0.0.4")
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


if __name__ == "__main__":
    assert cpu_seconds("1-02:03:04.5") == 93784.5 and cpu_seconds("03:04.50") == 184.5
    http.server.ThreadingHTTPServer(("0.0.0.0", 9095), Handler).serve_forever()
