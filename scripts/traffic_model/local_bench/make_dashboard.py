"""Generates grafana/dashboards/bench.json: python3 make_dashboard.py grafana/dashboards/bench.json"""
import json, sys

R = "[1m]"
panels = [
    ("Actions per second (billable-style, server `action` counter)", [
        (f"sum(rate(action{R}))", "total"),
        (f"sum by (action_type) (rate(action{R}))", "{{action_type}}")], "ops"),
    ("Workflow starts and completions per second", [
        (f'sum(rate(service_requests{{service_name="frontend",operation=~"StartWorkflowExecution|SignalWithStartWorkflowExecution"}}{R}))', "starts"),
        (f'sum(rate(workflow_success{R}))', "closes")], "ops"),
    ("Process CPU (cores)", [
        (f"rate(bench_process_cpu_seconds_total{R})", "{{proc}}")], "short"),
    ("Persistence requests per second by operation (top 12)", [
        (f"topk(12, sum by (operation) (rate(persistence_requests{R})))", "{{operation}}")], "ops"),
    ("Persistence write requests per second", [
        (f'sum(rate(persistence_requests{{operation=~"(Create|Update|Delete|Complete|RangeComplete|Append|Set|Upsert|Conflict|Put).*"}}{R}))', "writes"),
        (f'sum(rate(persistence_requests{R}))', "all")], "ops"),
    ("Postgres rows and commits per second", [
        (f"rate(bench_pg_xact_commit_total{R})", "commits"),
        (f"rate(bench_pg_tup_inserted_total{R})", "inserted"),
        (f"rate(bench_pg_tup_updated_total{R})", "updated"),
        (f"rate(bench_pg_tup_deleted_total{R})", "deleted")], "ops"),
    ("Postgres WAL bytes per second", [
        (f"rate(bench_pg_wal_bytes_total{R})", "WAL")], "Bps"),
    ("History tasks per second by type", [
        (f'sum by (task_type) (rate(task_requests{{service_name="history"}}{R}))', "{{task_type}}")], "ops"),
    ("History task queue latency p95 (timer lateness shows here)", [
        (f'histogram_quantile(0.95, sum by (le, task_type) (rate(task_latency_queue_bucket{{service_name="history"}}{R})))', "{{task_type}}")], "s"),
    ("Persistence latency p95 by operation (top 10)", [
        (f"topk(10, histogram_quantile(0.95, sum by (le, operation) (rate(persistence_latency_bucket{R}))))", "{{operation}}")], "s"),
    ("Matching backlog (tasks)", [
        ('sum by (task_type) (approximate_backlog_count{service_name="matching"})', "{{task_type}}")], "short"),
    ("Frontend requests per second by operation (top 10)", [
        (f'topk(10, sum by (operation) (rate(service_requests{{service_name="frontend"}}{R})))', "{{operation}}")], "ops"),
]
out = []
for i, (title, targets, unit) in enumerate(panels):
    out.append({
        "id": i + 1, "type": "timeseries", "title": title,
        "datasource": {"type": "prometheus", "uid": "prom"},
        "gridPos": {"h": 8, "w": 12, "x": (i % 2) * 12, "y": (i // 2) * 8},
        "fieldConfig": {"defaults": {"unit": unit}, "overrides": []},
        "options": {"legend": {"displayMode": "list", "placement": "bottom"}, "tooltip": {"mode": "multi"}},
        "targets": [{"refId": chr(65 + j), "expr": e, "legendFormat": l, "datasource": {"type": "prometheus", "uid": "prom"}}
                    for j, (e, l) in enumerate(targets)],
    })
dash = {"uid": "trafficprofile-bench", "title": "Trafficprofile local benchmark", "refresh": "10s",
        "time": {"from": "now-1h", "to": "now"}, "schemaVersion": 39, "panels": out, "tags": ["trafficprofile"]}
json.dump(dash, open(sys.argv[1], "w"), indent=1)
