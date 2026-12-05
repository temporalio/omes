"""Generate the side-by-side Grafana dashboard: python3 make_dashboard_ab.py OUT."""
import json
import sys


DATASOURCE = {"type": "prometheus", "uid": "prom"}
ARM_COLORS = {"stock": "blue", "spec": "orange"}
SERVER = 'max by (arm) (up{job="temporal-server"} == 1)'
PROCSTAT = 'max by (arm) (up{job="procstat"} == 1)'
# The exporter can respond successfully even when its database query fails.
POSTGRES = (
    f'({PROCSTAT} and on (arm) count by (arm) (bench_pg_xact_commit_total{{job="procstat"}}))'
)
PG_ROWS = ("inserted", "updated", "deleted")
PERSISTENCE = "persistence_requests"
UPDATES = 'persistence_requests{operation="UpdateWorkflowExecution"}'
STARTS = (
    'service_requests{service_name="frontend",'
    'operation=~"StartWorkflowExecution|SignalWithStartWorkflowExecution"}'
)


def frontend(operation):
    return f'service_requests{{service_name="frontend",operation="{operation}"}}'


def with_idle(expression, healthy, by_operation=False):
    zero = f"(0 * {healthy})"
    if by_operation:
        zero = f'label_replace({zero}, "operation", "idle", "arm", ".+")'
    return f"(({expression}) and on (arm) {healthy}) or on (arm) {zero}"


def counter(selector, function, window, healthy):
    job = "temporal-server" if healthy == SERVER else "procstat"
    metric, separator, labels = selector.partition("{")
    matchers = f'job="{job}"' + (f',{labels[:-1]}' if separator else "")
    return with_idle(f"sum by (arm) ({function}({metric}{{{matchers}}}[{window}]))", healthy)


def rate(selector, healthy=SERVER):
    return counter(selector, "rate", "1m", healthy)


def total(selector, healthy=SERVER):
    return counter(selector, "increase", "$__range", healthy)


def target(expression, name=""):
    return expression, "{{arm}}" + (f" {name}" if name else "")


def name_override(pattern, *properties):
    return {
        "matcher": {"id": "byRegexp", "options": pattern},
        "properties": [{"id": key, "value": value} for key, value in properties],
    }


def make_dashboard():
    starts = total(STARTS)
    rows = " + on (arm) ".join(
        f"({total(f'bench_pg_tup_{kind}_total', POSTGRES)})" for kind in PG_ROWS
    )
    ratios = [
        ("Persistence requests per start", total(PERSISTENCE), "short"),
        ("UpdateWorkflowExecution per start", total(UPDATES), "short"),
        ("RespondWorkflowTaskCompleted per start", total(frontend("RespondWorkflowTaskCompleted")), "short"),
        ("Postgres rows written per start", rows, "short"),
        ("WAL bytes per start", total("bench_pg_wal_bytes_total", POSTGRES), "bytes"),
    ]
    stats = [("Starts", [target(starts)], "short")]
    no_starts = f"((0 / 0) * (({starts}) == 0))"
    stats.extend(
        (title, [target(f"({numerator}) / on (arm) (({starts}) > 0) or on (arm) {no_starts}")], unit)
        for title, numerator, unit in ratios
    )

    requests = 'persistence_requests{job="temporal-server"}'
    buckets = 'persistence_latency_bucket{job="temporal-server"}'
    operations = f'sum by (arm, operation) (rate({requests}[1m]))'
    ranked_operations = f'sum by (arm, operation) (increase({requests}[$__range] @ end()))'
    p95 = f"histogram_quantile(0.95, sum by (arm, operation, le) (rate({buckets}[1m]))) >= 0"
    ranked_p95 = (
        "histogram_quantile(0.95, sum by (arm, operation, le) "
        f"(rate({buckets}[$__range] @ end()))) >= 0"
    )
    server_rss = 'sum by (arm) (bench_process_resident_bytes{job="procstat",proc="temporal-server"})'
    server_cpu = 'sum by (arm) (rate(bench_process_cpu_seconds_total{job="procstat",proc="temporal-server"}[1m]))'
    timeseries = [
        ("Workflow starts and successful closes per second", [
            target(rate(STARTS), "starts"),
            target(rate("workflow_success"), "closes"),
        ], "ops"),
        ("Failed, timed-out and terminated closes per second", [
            target(rate("workflow_failed"), "failed"),
            target(rate("workflow_timeout"), "timed out"),
            target(rate("workflow_terminate"), "terminated"),
        ], "ops"),
        ("Persistence requests per second", [target(rate(PERSISTENCE))], "ops"),
        ("UpdateWorkflowExecution per second", [target(rate(UPDATES))], "ops"),
        ("Persistence requests per second by operation (top 8 per arm)", [
            target(with_idle(
                f"({operations}) and on (arm, operation) topk by (arm) (8, {ranked_operations})",
                SERVER, by_operation=True,
            ), "{{operation}}"),
        ], "ops"),
        ("Workflow tasks completed and failed per second", [
            target(rate(frontend("RespondWorkflowTaskCompleted")), "completed"),
            target(rate(frontend("RespondWorkflowTaskFailed")), "failed"),
        ], "ops"),
        ("Activity polls and eager dispatches per second", [
            target(rate('poll_success{service_name="matching",task_type="Activity"}'), "matching polls"),
            target(rate("activity_eager_execution"), "eager dispatches"),
        ], "ops"),
        ("Postgres commits and rows written per second", [
            target(rate("bench_pg_xact_commit_total", POSTGRES), "commits"),
            *(target(rate(f"bench_pg_tup_{kind}_total", POSTGRES), kind) for kind in PG_ROWS),
        ], "ops"),
        ("Executions table updates per second", [
            target(rate('bench_pg_table_writes_total{relname="executions",kind="upd"}', POSTGRES)),
        ], "ops"),
        ("Postgres WAL bytes per second", [target(rate("bench_pg_wal_bytes_total", POSTGRES))], "Bps"),
        ("Worker heartbeats per second", [target(rate(frontend("RecordWorkerHeartbeat")))], "ops"),
        ("Matching backlog by task type", [
            target(with_idle(
                'sum by (arm) (approximate_backlog_count{job="temporal-server",'
                f'service_name="matching",task_type="{task_type}"}})', SERVER
            ), task_type)
            for task_type in ("Activity", "Workflow", "Nexus")
        ], "short"),
        ("Persistence latency p95 by operation (top 5 per arm)", [
            target(with_idle(
                f"({p95}) and on (arm, operation) topk by (arm) (5, {ranked_p95})",
                SERVER, by_operation=True,
            ), "{{operation}}"),
        ], "s"),
        ("Server and worker CPU (cores) and resident memory", [
            target(f"({server_cpu}) and on (arm) ({server_rss}) and on (arm) {PROCSTAT}", "server CPU"),
            target(rate('bench_process_cpu_seconds_total{proc="worker"}', PROCSTAT), "worker CPU"),
            target(f"({server_rss}) and on (arm) {PROCSTAT}", "server RSS"),
            target(with_idle('sum by (arm) (bench_process_resident_bytes{job="procstat",proc="worker"})',
                             PROCSTAT), "worker RSS"),
        ], "short"),
    ]

    panels = []
    for i, (title, targets, unit) in enumerate(stats + timeseries):
        stat = i < len(stats)
        series_index = i - len(stats)
        defaults = {"unit": unit}
        overrides = [
            name_override(f"/^{arm}( |$)/", ("color", {"mode": "fixed", "fixedColor": color}))
            for arm, color in ARM_COLORS.items()
        ]
        panel = {
            "id": i + 1, "type": "stat" if stat else "timeseries", "title": title,
            "datasource": DATASOURCE,
            "gridPos": (
                {"h": 4, "w": 4, "x": i * 4, "y": 0} if stat else
                {"h": 8, "w": 12, "x": (series_index % 2) * 12, "y": 4 + (series_index // 2) * 8}
            ),
            "fieldConfig": {"defaults": defaults, "overrides": overrides},
            "targets": [
                {
                    "refId": chr(65 + j), "expr": expression, "legendFormat": legend,
                    "datasource": DATASOURCE, "instant": stat, "range": not stat,
                }
                for j, (expression, legend) in enumerate(targets)
            ],
        }
        if stat:
            panel["options"] = {
                "orientation": "vertical", "wideLayout": False,
                "textMode": "value_and_name", "colorMode": "value",
                "graphMode": "none", "reduceOptions": {"calcs": ["lastNotNull"], "values": False},
            }
            if i > 0:
                defaults["noValue"] = "N/A"
                panel["description"] = "Per-start values are unavailable for arms with zero starts in the selected range."
        else:
            panel["options"] = {
                "legend": {"displayMode": "list", "placement": "bottom"}, "tooltip": {"mode": "multi"},
            }
        panels.append(panel)

    panels[-2]["description"] = "The idle series marks a healthy arm with no latency observations in the last minute."
    process_fields = panels[-1]["fieldConfig"]
    process_fields["defaults"]["custom"] = {"axisPlacement": "left", "axisLabel": "CPU (cores)"}
    process_fields["overrides"].append(name_override(
        "/ RSS$/", ("unit", "bytes"), ("custom.axisPlacement", "right"), ("custom.axisLabel", "Resident memory")
    ))
    return {
        "uid": "trafficprofile-ab", "title": "Trafficprofile stock / spec", "refresh": "10s",
        "time": {"from": "now-1h", "to": "now"}, "schemaVersion": 39, "panels": panels, "tags": ["trafficprofile"],
    }


def _self_check(dashboard):
    panels = dashboard["panels"]
    assert len({panel["id"] for panel in panels}) == len(panels)
    stats = [panel for panel in panels if panel["type"] == "stat"]
    assert len(stats) == 6 and all(panel["gridPos"]["y"] == 0 for panel in stats)
    expressions = [target["expr"] for panel in panels for target in panel["targets"]]
    assert all("by (arm)" in expr or "by (arm," in expr for expr in expressions)
    assert any('operation="UpdateWorkflowExecution"' in expr for expr in expressions)
    assert any("RecordWorkerHeartbeat" in expr for expr in expressions)


if __name__ == "__main__":
    dashboard = make_dashboard()
    _self_check(dashboard)
    with open(sys.argv[1], "w") as out:
        json.dump(dashboard, out, indent=1)
        out.write("\n")
