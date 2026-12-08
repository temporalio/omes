"""Tests for window.py on the hand-made window in testdata/window."""

import json
import re
import unittest
from pathlib import Path

import window

HERE = Path(__file__).parent
TESTDATA = HERE / "testdata" / "window"
RAW = (TESTDATA / "cpu-1.raw").read_text()
BUCKETS = json.loads((HERE / "buckets.json").read_text())
QUERIES = json.loads((HERE / "queries.json").read_text())


class ParseTest(unittest.TestCase):
    def test_parse_raw(self):
        duration, period, stacks = window.parse_pprof_raw(RAW)
        self.assertEqual(duration, 30.0)
        self.assertEqual(period, 10000000)
        self.assertEqual([n for n, _, _ in stacks], [3, 2, 1, 4])  # the label line is skipped
        # location 1 expands to its inlined caller
        self.assertEqual(stacks[0][2][:2], ["database/sql.(*DB).QueryContext",
                                            "go.temporal.io/server/common/persistence/sql.(*sqlExecutionStore).getTimerTasks"])


class SummarizeTest(unittest.TestCase):
    def setUp(self):
        self.calls = []

        def query_fn(expr, at):
            self.calls.append((expr, at))
            if 'proc="temporal-server"' in expr:
                return [{"labels": {}, "value": 7.5}]
            return [{"labels": {}, "value": 40.0}] if 'task_type=~"Timer.*"' in expr else []

        self.summary = window.summarize(str(TESTDATA), BUCKETS, QUERIES, query_fn, lambda path: RAW)

    def test_cpu(self):
        cpu = self.summary["cpu"]
        # inlined getTimerTasks wins over the generic persistence and queue frames; GC before all;
        # a runtime-only stack is runtime; a stack with a non-runtime unknown frame is other
        self.assertEqual(cpu["buckets"], {"other": 4, "timer_queue": 3, "gc": 2, "runtime": 1})
        self.assertAlmostEqual(cpu["bucket_share"]["timer_queue"], 0.3)
        self.assertAlmostEqual(cpu["profiled_cpu_s"], 0.1)
        self.assertAlmostEqual(cpu["cpu_per_s"], 0.1 / 30)
        self.assertAlmostEqual(cpu["profile_estimate_cpu_s"], 2.0)
        self.assertAlmostEqual(cpu["process_cpu_s"], 7.5)  # Prometheus exporter wins over the file
        self.assertEqual(cpu["process_cpu_source"], "prometheus")
        self.assertEqual(cpu["other_top"][0]["samples"], 4)
        self.assertEqual(cpu["denominators"]["timer_queue"], 40.0)
        self.assertIsNone(cpu["denominators"]["transfer_queue"])  # query returned no series
        self.assertIsNone(cpu["denominators"]["gc"])

    def test_prometheus(self):
        prom = self.summary["prometheus"]
        self.assertEqual(prom["range"], "600s")
        self.assertEqual(len(self.calls), len(QUERIES["queries"]))
        self.assertTrue(all(at == 1600 and "$range" not in expr for expr, at in self.calls))
        self.assertIn("[600s]", prom["queries"]["ops_timer_tasks"]["expr"])

    def test_pg_statements(self):
        groups = self.summary["pg_statements"]["groups"]
        self.assertEqual(groups["executions write"]["calls"], 20)
        self.assertAlmostEqual(groups["executions write"]["total_exec_time_ms"], 10.0)
        self.assertEqual(groups["executions write"]["wal_bytes"], 4000)
        self.assertEqual(groups["timer_tasks read"]["calls"], 3)
        self.assertEqual(groups["timer_tasks insert"]["calls"], 4)  # new statement: start counts as 0
        self.assertEqual(groups["unmapped"]["calls"], 2)
        self.assertIn("capture and schema (not server load)", groups)
        self.assertEqual(list(groups)[0], "executions write")  # ordered by execution time
        self.assertEqual(self.summary["pg_statements"]["unmapped_top"][0]["query"], "SELECT 1 FROM mystery")

    def test_storage(self):
        storage = self.summary["storage"]
        self.assertEqual(storage["tables"]["executions"]["bytes_delta"], 16384)
        self.assertEqual(storage["tables"]["history_node"], {"bytes_start": 0, "bytes_end": 4096,
                                                             "bytes_delta": 4096, "rows_delta": 2})
        self.assertEqual(storage["bytes_delta"], 20480)
        self.assertEqual(storage["rows_delta"], 9)

    def test_storage_with_datname(self):
        rows = [{"datname": "temporal_visibility", "relname": "executions_visibility", "bytes": "10", "n_live_tup": "1"}]
        self.assertIn("temporal_visibility.executions_visibility", window.storage_deltas([], rows)["tables"])

    def test_without_prometheus(self):
        summary = window.summarize(str(TESTDATA), BUCKETS, QUERIES, None, lambda path: RAW)
        self.assertIsNone(summary["prometheus"])
        self.assertIsNone(summary["cpu"]["denominators"]["timer_queue"])
        self.assertAlmostEqual(summary["cpu"]["process_cpu_s"], 6.0)  # file samples outside [1000, 1600] ignored
        self.assertEqual(summary["cpu"]["process_cpu_source"], "process_cpu.csv")


class ConfigTest(unittest.TestCase):
    def test_buckets_and_queries_agree(self):
        rule_buckets = {r["bucket"] for r in BUCKETS["rules"]} | {BUCKETS["fallback"]}
        self.assertEqual(rule_buckets, set(BUCKETS["denominators"]))
        for names in BUCKETS["denominators"].values():
            for name in names or []:
                self.assertIn(name, QUERIES["queries"])
        for rule in BUCKETS["rules"]:
            re.compile(rule["pattern"])
        for q in QUERIES["queries"].values():
            self.assertIn("$range", q["expr"])
        for rule in QUERIES["pg_statements"]:
            re.compile(rule["pattern"])


if __name__ == "__main__":
    unittest.main()
