"""Prometheus exporter for the local benchmark (standard library only), on port 9095 by default.

The source-built Temporal server exports no process metrics, and Postgres runs in Docker, so this
serves what the dashboard and window analysis need:
  bench_process_cpu_seconds_total{proc}   cumulative CPU of temporal-server, worker, driver, project-server
  bench_process_resident_bytes{proc}
  bench_pg_<counter>_total                pg_stat_database (temporal db) and pg_stat_wal counters
  bench_pg_table_writes_total{relname,kind}  inserts, updates and deletes in Temporal tables
Run: python3 procstat_exporter.py   (server.sh starts it with `exporter`).
"""

import http.server
import os
import re
import subprocess
import sys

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
    " FROM pg_stat_database WHERE datname = 'temporal';"
    " SELECT relname, n_tup_ins, n_tup_upd, n_tup_del FROM pg_stat_user_tables"
    " WHERE relname IN ('executions', 'current_executions', 'history_node', 'history_tree',"
    " 'transfer_tasks', 'timer_tasks', 'visibility_tasks', 'tasks', 'task_queues') ORDER BY relname"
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
    server_port = os.environ.get("PROCSTAT_SERVER_PORT")
    server_pids = set()
    if server_port:
        try:
            result = subprocess.run(
                ["lsof", f"-tiTCP:{server_port}", "-sTCP:LISTEN"],
                capture_output=True, text=True, timeout=2,
            )
            if result.returncode == 0:
                server_pids = set(result.stdout.split())
        except (subprocess.TimeoutExpired, OSError):
            pass
    program = os.environ.get("PROCSTAT_PROGRAM", "")
    out = subprocess.run(["ps", "-axww", "-o", "pid=,time=,rss=,command="],
                         capture_output=True, text=True).stdout
    cpu, rss = {}, {}
    for line in out.splitlines():
        fields = line.split(None, 3)
        if len(fields) < 4:
            continue
        pid, time, resident, command = fields
        for label, rx in PROCS:
            if label == "driver" and program:
                # The legacy driver pattern does not identify an arm.
                continue
            if label == "temporal-server" and server_port:
                if pid not in server_pids:
                    continue
            elif not rx.search(command):
                continue
            if label in ("worker", "project-server") and program not in command:
                continue
            cpu[label] = cpu.get(label, 0.0) + cpu_seconds(time)
            rss[label] = rss.get(label, 0) + int(resident) * 1024
            break
    lines = ["# TYPE bench_process_cpu_seconds_total counter"]
    lines += [f'bench_process_cpu_seconds_total{{proc="{k}"}} {v:.2f}' for k, v in sorted(cpu.items())]
    lines += ["# TYPE bench_process_resident_bytes gauge"]
    lines += [f'bench_process_resident_bytes{{proc="{k}"}} {v}' for k, v in sorted(rss.items())]
    return lines


def psql_argv(sql, env):
    compose = ["docker", "compose"]
    if project := env.get("PROCSTAT_COMPOSE_PROJECT"):
        compose += ["-p", project, "-f", os.path.join(HERE, "compose.arms.yml")]
    else:
        compose += ["-f", os.path.join(HERE, "compose.yml")]
    return compose + ["exec", "-T", "postgres", "psql", "-U", "temporal", "-d", "temporal",
                      "-At", "-F", ",", "-c", sql]


def pg_lines():
    env = os.environ.copy()
    if env.get("PROCSTAT_COMPOSE_PROJECT"):
        # Compose interpolates the port even for exec, which selects an existing container by project.
        env.setdefault("PG_PORT", "0")
    try:
        result = subprocess.run(psql_argv(PG_SQL, env), env=env, capture_output=True,
                                text=True, timeout=4)
    except (subprocess.TimeoutExpired, OSError):
        return []
    rows = result.stdout.splitlines()
    if result.returncode or not rows:
        return []
    values = rows[0].split(",")
    if len(values) != len(PG_NAMES):
        return []
    lines = [f"# TYPE bench_pg_{n}_total counter\nbench_pg_{n}_total {v}" for n, v in zip(PG_NAMES, values)]
    lines.append("# TYPE bench_pg_table_writes_total counter")
    for row in rows[1:]:
        relname, *counts = row.split(",")
        lines.extend(f'bench_pg_table_writes_total{{relname="{relname}",kind="{kind}"}} {n}'
                     for kind, n in zip(("ins", "upd", "del"), counts))
    return lines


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
    assert psql_argv(PG_SQL, {})[2:4] == ["-f", os.path.join(HERE, "compose.yml")]
    assert psql_argv(PG_SQL, {"PROCSTAT_COMPOSE_PROJECT": "tp-stock"})[2:6] == [
        "-p", "tp-stock", "-f", os.path.join(HERE, "compose.arms.yml")
    ]
    if sys.argv[1:] != ["--self-check"]:
        port = int(os.environ.get("PROCSTAT_PORT", "9095"))
        http.server.ThreadingHTTPServer(("0.0.0.0", port), Handler).serve_forever()
