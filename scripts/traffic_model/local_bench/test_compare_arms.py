"""Tests for the side-by-side comparison on synthetic snapshots."""

import json
import math
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

from compare_arms import gates, load_arm, render, series


SCRIPT = Path(__file__).with_name("compare_arms.py").resolve()


def snapshot(
    directory, label, *, metrics="", updates=0, wal_bytes=0, size=100,
    cpu="0:00.00", timestamp=0, pgss="0,0,0,0",
):
    directory.mkdir(parents=True, exist_ok=True)
    files = {
        f"metrics.{label}.txt": metrics,
        f"cpu.{label}.txt": cpu,
        f"time.{label}.txt": str(timestamp),
        f"pg_db.{label}.csv": (
            "datname,xact_commit,tup_inserted,tup_updated,tup_deleted,bytes\n"
            f"temporal,10,20,{updates},2,{size}\n"
            "temporal_visibility,5,10,0,1,100\n"
        ),
        f"pg_wal.{label}.csv": f"wal_records,wal_bytes\n0,{wal_bytes}\n",
        f"pg_tables.{label}.csv": (
            f"db,relname,n_tup_ins,n_tup_upd,n_tup_del\ntemporal,executions,0,{updates},0\n"
        ),
        f"pgss.{label}.csv": f"calls,rows,exec_ms,wal_bytes\n{pgss}\n",
    }
    for name, content in files.items():
        (directory / name).write_text(content, encoding="utf-8")


class CompareArmsTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.out = Path(tmp.name)
        self.snap = self.out / "stock" / "snap"

    def test_counter_deltas(self):
        op = 'persistence_requests{operation="UpdateWorkflowExecution",service_name="history"}'
        snapshot(self.snap, "00", metrics=f"{op} 10\n", cpu="0:01.25", timestamp=100)
        metrics = f"""{op} 25
poll_success{{service_name="matching",operation="TaskQueueMgr",task_type="Activity"}} 7
poll_success{{service_name="matching",operation="TaskQueueMgr",task_type="Workflow"}} 8
poll_success{{service_name="frontend",operation="TaskQueueMgr",task_type="Workflow"}} 99
activity_eager_execution{{service_name="history",operation="RespondWorkflowTaskCompleted",task_type="Activity"}} 9
workflow_success{{service_name="history",operation="CompletionStats"}} 10
workflow_failed{{service_name="history",operation="CompletionStats"}} 11
workflow_timeout{{service_name="history",operation="CompletionStats"}} 12
workflow_terminate{{service_name="history",operation="CompletionStats"}} 13
service_requests{{service_name="frontend",operation="RespondWorkflowTaskCompleted"}} 14
service_requests{{service_name="frontend",operation="RespondWorkflowTaskFailed"}} 15
"""
        snapshot(
            self.snap, "01", metrics=metrics, cpu="0:04.50", timestamp=400,
            pgss="12,30,6.25,800",
        )
        result = load_arm(self.snap, "00", "01")
        expected = {
            "persistence.UpdateWorkflowExecution": 15,
            "persistence.total": 15,
            "activity.polls": 7,
            "wft.polls": 8,
            "activity.eager": 9,
            "closes.completed": 10,
            "closes.failed": 11,
            "closes.timed_out": 12,
            "closes.terminated": 13,
            "wft.completed": 14,
            "wft.failed": 15,
            "server_cpu_s": 3.25,
            "window_s": 300,
            "pgss.calls": 12,
            "pgss.exec_ms": 6.25,
            "pgss.wal_bytes": 800,
        }
        self.assertEqual({key: result[key] for key in expected}, expected)

    def test_starts_include_signal_with_start(self):
        def metrics(start, signal, wft, persistence):
            return f"""
service_requests{{service_name="frontend",operation="StartWorkflowExecution"}} {start}
service_requests{{service_name="frontend",operation="SignalWithStartWorkflowExecution"}} {signal}
service_requests{{service_name="history",operation="StartWorkflowExecution"}} 100
service_requests{{service_name="frontend",operation="RespondWorkflowTaskCompleted"}} {wft}
persistence_requests{{service_name="history",operation="CreateWorkflowExecution"}} {persistence}
"""

        snapshot(self.snap, "00", metrics=metrics(4, 1, 2, 5))
        snapshot(self.snap, "01", metrics=metrics(10, 3, 6, 29))
        snapshot(self.snap, "02", metrics=metrics(10, 3, 7, 31))
        self.assertEqual(load_arm(self.snap, "00", "01")["starts"], 8)
        intervals = series(self.snap, ["00", "01", "02"])
        self.assertEqual(intervals[0], {"persistence_per_start": 3, "wft_completed_per_start": 0.5})
        self.assertTrue(math.isnan(intervals[1]["persistence_per_start"]))
        self.assertTrue(math.isnan(intervals[1]["wft_completed_per_start"]))

    def test_table_writes(self):
        snapshot(self.snap, "00", updates=100, size=200)
        snapshot(self.snap, "01", updates=160, size=120)
        result = load_arm(self.snap, "00", "01")
        self.assertEqual(result["pg.table.temporal.executions.n_tup_upd"], 60)
        self.assertEqual(result["pg.temporal.tup_updated"], 60)
        self.assertEqual(result["pg.temporal.bytes"], -80)
        report = render({"stock": {}, "spec": result}, [])
        self.assertIn("| temporal | executions | 0 | 0 | 0 | 60 | 0 | 0 |", report)

    def test_counter_reset_raises(self):
        snapshot(self.snap, "00", wal_bytes=500)
        snapshot(self.snap, "01", wal_bytes=100)
        with self.assertRaisesRegex(ValueError, r"stock: pg\.wal_bytes went down"):
            load_arm(self.snap, "00", "01")

        history = 'persistence_requests{operation="Foo",service_name="history"}'
        matching = 'persistence_requests{operation="Foo",service_name="matching"}'
        snapshot(self.snap, "00", metrics=f"{history} 20\n{matching} 0\n")
        snapshot(self.snap, "01", metrics=f"{history} 1\n{matching} 200\n")
        with self.assertRaisesRegex(ValueError, r"stock: persistence\.Foo went down"):
            load_arm(self.snap, "00", "01")

        first = 'persistence_requests{operation="Foo",service_name="history",namespace="first"}'
        second = 'persistence_requests{operation="Foo",service_name="history",namespace="second"}'
        snapshot(self.snap, "00", metrics=f"{first} 100\n{second} 100\n")
        snapshot(self.snap, "01", metrics=f"{first} 20\n{second} 200\n")
        with self.assertRaisesRegex(ValueError, r"stock: persistence\.Foo went down"):
            load_arm(self.snap, "00", "01")

    def test_missing_metric_renders_zero(self):
        arms = {"stock": {"starts": 10}, "spec": {"starts": 10, "persistence.Foo": 5}}
        self.assertIn("| persistence.Foo | 0 |", render(arms, []))

    def test_render_shows_change_vs_stock(self):
        arms = {
            "stock": {"starts": 10, "persistence.total": 200},
            "spec": {"starts": 10, "persistence.total": 100},
        }
        self.assertIn("| persistence.total | 20 | 10 | -50.0% |", render(arms, []))

    def test_gate_start_mismatch(self):
        first = {"stock": 0, "spec": 0}
        for spec, valid in [(990, False), (995, True), (0, False)]:
            with self.subTest(spec=spec):
                arms = {"stock": {"starts": 1000}, "spec": {"starts": spec}}
                failed = gates(arms, first)
                self.assertEqual(not failed, valid)
                if not valid:
                    self.assertTrue(any("starts" in reason for reason in failed))
        self.assertTrue(gates({"stock": {"starts": 0}, "spec": {"starts": 0}}, first))

    def test_gate_start_skew(self):
        same = {"stock": {"starts": 10}, "spec": {"starts": 10}}
        self.assertTrue(any("first start" in reason for reason in gates(same, {"stock": 0, "spec": 12})))
        self.assertEqual(gates(same, {"stock": 0, "spec": 10}), [])
        self.assertTrue(gates(same, {"stock": 0}))

        starts = 'service_requests{service_name="frontend",operation="StartWorkflowExecution"}'
        for arm, times in {
            "stock": ["2026-12-04T21:00:30Z", "2026-12-04T21:00:00Z"],
            "spec": ["2026-12-04T21:00:12Z", "2026-12-04T21:00:35Z"],
        }.items():
            snap = self.out / arm / "snap"
            snapshot(snap, "00", metrics=f"{starts} 0\n", timestamp=100)
            snapshot(snap, "01", metrics=f"{starts} 10\n", timestamp=400)
            for source, timestamp in zip(("automations-us-prod", "flora-us-prod"), times):
                records = self.out / arm / source / "records.jsonl"
                records.parent.mkdir()
                signal = {"ts": "2026-12-04T20:59:59Z", "call": "signal"}
                start = {"ts": timestamp, "call": "signal_with_start"}
                records.write_text(
                    json.dumps(signal) + "\n" + json.dumps(start) + "\n",
                    encoding="utf-8",
                )

        command = [sys.executable, "-B", str(SCRIPT), str(self.out), "00", "01"]
        result = subprocess.run(command, capture_output=True, text=True)
        self.assertEqual(result.returncode, 1, result.stderr)
        report = json.loads((self.out / "compare.json").read_text(encoding="utf-8"))
        self.assertTrue(any("first start" in reason for reason in report["failed"]))
        markdown = (self.out / "compare.md").read_text(encoding="utf-8")
        self.assertIn("| First-start offset (s) | 0 | 12 |", markdown)

        spec_records = self.out / "spec" / "automations-us-prod" / "records.jsonl"
        spec_records.write_text(
            '{"ts":"2026-12-04T21:00:10.000000Z","call":"start"}\n', encoding="utf-8"
        )
        result = subprocess.run(command, capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        spec_records.unlink()
        result = subprocess.run(command, capture_output=True, text=True)
        self.assertEqual(result.returncode, 1, result.stderr)
        report = json.loads((self.out / "compare.json").read_text(encoding="utf-8"))
        self.assertTrue(any("spec" in reason and "missing" in reason for reason in report["failed"]))

    def write_interval_run(self, start, end, *, stock_last_persistence=200, spec_last_wft=50):
        for arm in ("stock", "spec"):
            for index in range(start, end + 1):
                persistence = 200 * index
                wft = 50 * index
                if index == end:
                    if arm == "stock":
                        persistence += stock_last_persistence - 200
                    else:
                        wft += spec_last_wft - 50
                metrics = (
                    f'service_requests{{service_name="frontend",operation="StartWorkflowExecution"}} {10 * index}\n'
                    f'persistence_requests{{service_name="history",operation="CreateWorkflowExecution"}} {persistence}\n'
                    f'service_requests{{service_name="frontend",operation="RespondWorkflowTaskCompleted"}} {wft}\n'
                )
                snapshot(
                    self.out / arm / "snap", f"{index:02d}", metrics=metrics,
                    wal_bytes=100 * index, timestamp=300 * index,
                )
            records = self.out / arm / "automations-us-prod" / "records.jsonl"
            records.parent.mkdir()
            records.write_text('{"ts":"2026-12-04T21:00:00Z","call":"start"}\n', encoding="utf-8")

    def compare(self, start, end, *options):
        return subprocess.run(
            [sys.executable, "-B", str(SCRIPT), str(self.out), start, end, *options],
            capture_output=True, text=True,
        )

    def reports(self):
        markdown = (self.out / "compare.md").read_text(encoding="utf-8")
        report = json.loads((self.out / "compare.json").read_text(encoding="utf-8"))
        return markdown, report

    def test_interval_check_accepts_main_run_labels_and_limit_boundary(self):
        self.write_interval_run(6, 120, stock_last_persistence=220, spec_last_wft=45)
        result = self.compare("06", "120", "--check-intervals")
        self.assertEqual(result.returncode, 0, result.stderr)
        markdown, report = self.reports()
        self.assertEqual(report["failed"], [])
        check = report["interval_check"]
        self.assertEqual(check["first_labels"], ["06", "07"])
        self.assertEqual(check["last_labels"], ["119", "120"])
        stock = check["arms"]["stock"]["persistence_per_start"]
        spec = check["arms"]["spec"]["wft_completed_per_start"]
        self.assertEqual((stock["first"], stock["last"]), (20, 22))
        self.assertEqual((spec["first"], spec["last"]), (5, 4.5))
        self.assertAlmostEqual(stock["relative_change"], 0.10)
        self.assertAlmostEqual(spec["relative_change"], -0.10)
        self.assertIn("+10.0%", markdown)
        self.assertIn("-10.0%", markdown)
        self.assertIn("37.0", markdown)
        self.assertIn("3.09", markdown)

    def test_interval_check_reports_timestamps_and_malformed_postgres(self):
        self.write_interval_run(6, 10)
        duplicate = (self.snap / "time.06.txt").read_text(encoding="utf-8")
        (self.snap / "time.07.txt").write_text(duplicate, encoding="utf-8")
        wal = self.out / "spec" / "snap" / "pg_wal.08.csv"
        wal.write_text("wal_records\n80\n", encoding="utf-8")

        result = self.compare("06", "10", "--check-intervals")
        self.assertEqual(result.returncode, 1, result.stderr)
        markdown, report = self.reports()
        for expected in (
            ("stock", "06–07", "elapsed time must be positive"),
            ("spec", "07–08", "pg_wal.08.csv", "wal_bytes"),
        ):
            self.assertTrue(any(all(part in reason for part in expected) for reason in report["failed"]))
        for reason in report["failed"]:
            self.assertIn(reason, markdown)

    def test_interval_check_reports_counter_reset_missing_snapshot_and_zero_starts(self):
        self.write_interval_run(96, 103)
        (self.snap / "pg_wal.100.csv").write_text("wal_records,wal_bytes\n0,0\n", encoding="utf-8")
        (self.out / "spec" / "snap" / "cpu.98.txt").unlink()
        metrics = self.snap / "metrics.98.txt"
        previous_start = (self.snap / "metrics.97.txt").read_text(encoding="utf-8").splitlines()[0]
        _, *other_counters = metrics.read_text(encoding="utf-8").splitlines()
        metrics.write_text("\n".join([previous_start, *other_counters]) + "\n", encoding="utf-8")

        result = self.compare("96", "103")
        self.assertEqual(result.returncode, 0, result.stderr)
        markdown, report = self.reports()
        self.assertEqual(set(report), {"arms", "first_start", "failed"})
        self.assertNotIn("Interval validity", markdown)

        result = self.compare("96", "103", "--check-intervals")
        self.assertEqual(result.returncode, 1, result.stderr)
        markdown, report = self.reports()
        for expected in (
            ("stock", "99–100", "pg.wal_bytes went down"),
            ("spec", "97–98", "cpu.98.txt"),
            ("stock", "97–98", "starts must be positive"),
        ):
            self.assertTrue(any(all(part in reason for part in expected) for reason in report["failed"]))
        for reason in report["failed"]:
            self.assertIn(reason, markdown)
        self.assertEqual(report["interval_check"]["arms"]["stock"]["persistence_per_start"]["last"], 20)

    def test_interval_check_reports_trend_in_both_directions(self):
        self.write_interval_run(6, 10, stock_last_persistence=170, spec_last_wft=60)
        result = self.compare("06", "10", "--check-intervals")
        self.assertEqual(result.returncode, 1, result.stderr)
        markdown, report = self.reports()
        for arm, metric, first, last, change in (
            ("stock", "persistence_per_start", 20, 17, -0.15),
            ("spec", "wft_completed_per_start", 5, 6, 0.20),
        ):
            row = report["interval_check"]["arms"][arm][metric]
            self.assertEqual((row["first"], row["last"]), (first, last))
            self.assertAlmostEqual(row["relative_change"], change)
            message = f"{change:+.1%}"
            self.assertTrue(any(arm in reason and message in reason for reason in report["failed"]))
            self.assertIn(message, markdown)

    def test_interval_check_writes_reports_when_window_endpoint_is_missing(self):
        self.write_interval_run(6, 10)
        (self.snap / "metrics.06.txt").unlink()

        result = self.compare("06", "10", "--check-intervals")
        self.assertEqual(result.returncode, 1, result.stderr)
        markdown, report = self.reports()
        self.assertTrue(any("06–07" in reason and "metrics.06.txt" in reason for reason in report["failed"]))
        stock = report["interval_check"]["arms"]["stock"]["persistence_per_start"]
        self.assertIsNone(stock["first"])
        self.assertIsNone(stock["relative_change"])
        self.assertEqual(stock["last"], 20)
        self.assertIn("**Failed**", markdown)
