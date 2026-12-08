"""Tests for reconciling smoke records with Temporal workflow statuses."""

import contextlib
import io
import json
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch
import unittest

import reconcile


TESTDATA = Path(__file__).parent / "testdata" / "reconcile"
TYPES = (
    "AutomationEmojiGenerationWorkflow",
    "AutomationProcessor",
    "ChatGPTAutomationFreeWorkflow",
    "ChatGPTAutomationPaidWorkflow",
    "DotAutomationWorkflow",
    "DotDreamerWorkflow",
)


class ReconcileTest(unittest.TestCase):
    def setUp(self):
        self.records_path = TESTDATA / "records.jsonl"
        self.executions_path = TESTDATA / "list.json"
        self.records = reconcile.load_records(self.records_path)
        self.executions = json.loads(self.executions_path.read_text())

    def test_accepted_by_type(self):
        self.assertEqual(
            reconcile.accepted_by_type(self.records),
            {workflow_type: 1 for workflow_type in TYPES},
        )

    def test_for_execution_drops_other_runs(self):
        stale = {"workflow_id": "test-execution2-AutomationProcessor-0", "call": "start", "ok": True, "type": "AutomationProcessor"}
        self.assertEqual(reconcile.for_execution(self.records + [stale], "test-execution"), self.records)

    def test_status_by_type(self):
        self.assertEqual(
            reconcile.status_by_type(self.executions),
            {workflow_type: {"COMPLETED": 1} for workflow_type in TYPES},
        )

    def test_report_has_one_line_per_type(self):
        lines = reconcile.report(
            reconcile.accepted_by_type(self.records),
            reconcile.status_by_type(self.executions),
        ).splitlines()
        self.assertEqual(len(lines), len(TYPES) + 1)
        self.assertEqual([line.split("  ", 1)[0] for line in lines[1:]], sorted(TYPES))

    def test_main_uses_captured_executions(self):
        captured_list = self.executions_path.read_text()
        stdout = io.StringIO()
        with patch(
            "reconcile.subprocess.run",
            return_value=SimpleNamespace(stdout=captured_list),
        ) as run:
            with contextlib.redirect_stdout(stdout):
                result = reconcile.main(
                    ["--records", str(self.records_path), "--execution-id", "test-execution"]
                )

        self.assertEqual(result, 0)
        run.assert_called_once_with(
            [
                "temporal",
                "workflow",
                "list",
                "--query",
                "OmesExecutionID='test-execution'",
                "-o",
                "json",
            ],
            capture_output=True,
            check=True,
            text=True,
        )
        self.assertEqual(
            stdout.getvalue().strip(),
            reconcile.report(
                reconcile.accepted_by_type(self.records),
                reconcile.status_by_type(self.executions),
            ),
        )


if __name__ == "__main__":
    unittest.main()
