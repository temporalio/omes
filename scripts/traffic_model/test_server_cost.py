"""Tests for server_cost.py."""

import json
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest

from server_cost import bucket_cpu, cost_table, counter_delta, to_markdown


class CounterDeltaTest(unittest.TestCase):
    def test_counter_delta(self):
        self.assertAlmostEqual(counter_delta([10, 15, 3, 8]), 13)  # 5, then a reset adds 3, then 5
        self.assertAlmostEqual(counter_delta([5]), 0)


class BucketCpuTest(unittest.TestCase):
    def test_no_background(self):
        result = bucket_cpu(600, {"timer": 120, "other": 80}, 0, {}, 600)
        self.assertAlmostEqual(result["timer"]["gross"], 360)
        self.assertAlmostEqual(result["timer"]["background"], 0)
        self.assertAlmostEqual(result["timer"]["net"], 360)
        self.assertAlmostEqual(result["other"]["gross"], 240)
        self.assertAlmostEqual(result["other"]["background"], 0)
        self.assertAlmostEqual(result["other"]["net"], 240)

    def test_with_background(self):
        result = bucket_cpu(600, {"timer": 120, "other": 80}, 0.1, {"timer": 50, "other": 50}, 600)
        self.assertAlmostEqual(result["timer"]["background"], 30)
        self.assertAlmostEqual(result["timer"]["net"], 330)
        self.assertAlmostEqual(result["other"]["background"], 30)
        self.assertAlmostEqual(result["other"]["net"], 210)

    def test_empty_quiet_samples_raises(self):
        with self.assertRaises(ValueError):
            bucket_cpu(600, {"timer": 1}, 0.1, {}, 600)


class CostTableTest(unittest.TestCase):
    def test_per_hour_share_and_per_op(self):
        rows = cost_table({"timer": 360, "other": 240}, {"timer": 40000, "other": None}, 600)
        self.assertEqual(rows[0]["bucket"], "timer")
        self.assertAlmostEqual(rows[0]["per_hour"], 2160)
        self.assertAlmostEqual(rows[0]["share"], 0.6)
        self.assertAlmostEqual(rows[0]["per_op"], 0.009)
        self.assertEqual(rows[1]["bucket"], "other")
        self.assertAlmostEqual(rows[1]["per_hour"], 1440)
        self.assertAlmostEqual(rows[1]["share"], 0.4)
        self.assertIsNone(rows[1]["per_op"])

    def test_sorted_by_per_hour_not_per_op(self):
        rows = cost_table({"cheap": 100, "rare": 10}, {"cheap": 1000000, "rare": 10}, 3600)
        self.assertEqual([r["bucket"] for r in rows], ["cheap", "rare"])
        self.assertAlmostEqual(rows[0]["per_op"], 0.0001)
        self.assertAlmostEqual(rows[1]["per_op"], 1.0)

    def test_shared_bucket_kept_whole(self):
        self.assertEqual(cost_table({"shared:timer+task": 50}, {"shared:timer+task": None}, 600)[0]["bucket"],
                         "shared:timer+task")

    def test_non_positive_total_raises(self):
        with self.assertRaises(ValueError):
            cost_table({"a": 0}, {"a": 1}, 600)


class ToMarkdownTest(unittest.TestCase):
    def test_table(self):
        rows = cost_table({"timer": 360, "other": 240}, {"timer": 40000, "other": None}, 600)
        self.assertEqual(
            to_markdown(rows, "CPU-s"),
            "| Operation | CPU-s/h | Share | CPU-s/op |\n|---|---:|---:|---:|\n"
            "| timer | 2160.0 | 60.0% | 0.009 |\n| other | 1440.0 | 40.0% | n/a |")


class ReportTest(unittest.TestCase):
    def setUp(self):
        here = Path(__file__).resolve().parent
        self.script = here / "server_cost.py"
        fixture = here / "testdata" / "cost-run-0.01-20260101T000000"
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.run_dir = Path(temp.name) / fixture.name
        shutil.copytree(fixture, self.run_dir)

    def run_report(self):
        out = self.run_dir / "report.md"
        result = subprocess.run(
            [sys.executable, str(self.script), str(self.run_dir),
             "--quiet", str(self.run_dir / "quiet"), "--out", str(out)],
            capture_output=True, text=True,
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(out.is_file(), "CLI did not write the report")
        return out.read_text()

    def test_reconciles_against_process_cpu_and_full_quiet_baseline(self):
        report = self.run_report()
        self.assertIn("**PASS**", report)
        self.assertIn("7.000 CPU-s bucket sum vs 7.000 CPU-s server total", report)
        self.assertIn("12.0 persistence API calls", report)
        self.assertIn("21.0 Postgres statement calls", report)
        self.assertIn("| Starts/s | 2 | 1.500 |", report)
        self.assertIn("| p95 | 0.03 s |", report)
        self.assertIn("| p99 | not measured |", report)

    def test_runtime_gc_and_transport_stay_shared(self):
        report = self.run_report()
        # Runtime: 2 gross CPU-s minus 2 quiet CPU-s. Timer: 5 CPU-s for 60 tasks.
        self.assertIn("| runtime | Shared | n/a | 0.0 | 0.0% | n/a |", report)
        self.assertIn("| gc | Shared | n/a | 60.0 | 14.3% | n/a |", report)
        self.assertIn("| rpc_transport | Shared | n/a | 90.0 | 21.4% | n/a |", report)
        self.assertIn("| timer_queue | History | 1.000 | 300.0 | 71.4% | 83.3333 |", report)
        self.assertIn("| membership | Shared | n/a | -60.0 | -14.3% | n/a |", report)
        self.assertIn("| other (unattributed) | Unattributed | n/a | 30.0 | 7.1% | n/a |", report)

    def test_fails_reconciliation_when_profile_attribution_is_missing(self):
        path = self.run_dir / "window" / "window-summary.json"
        summary = json.loads(path.read_text())
        summary["cpu"]["buckets"] = {}
        path.write_text(json.dumps(summary))
        report = self.run_report()
        self.assertIn("**FAIL**", report)
        self.assertIn("0.000 CPU-s bucket sum vs 7.000 CPU-s server total", report)


if __name__ == "__main__":
    unittest.main()
