"""Tests for model.py against the trafficprofile manifests."""

import base64
import json
import os
import tempfile
import unittest

import model
from model import TYPES, extract, load_manifest, quotas, rates, schedule

CONFIGS = os.path.join(os.path.dirname(__file__), "..", "..", "workers", "go", "apps", "trafficprofile", "configs")
automations_rows = load_manifest(os.path.join(CONFIGS, "automations-us-prod.manifest.json"))["rows"]
flora_rows = load_manifest(os.path.join(CONFIGS, "flora-us-prod.manifest.json"))["rows"]


class ModelTest(unittest.TestCase):
    def test_rates(self):
        self.assertEqual(round(rates(automations_rows[0], 604800)["runs_s"], 2), 974.04)
        self.assertEqual(round(sum(rates(r, 604800)["runs_s"] for r in automations_rows) / 100, 2), 21.49)
        self.assertEqual(round(sum(rates(r, 604800)["activities_s"] for r in automations_rows) / 100, 2), 81.16)
        self.assertEqual(round(sum(rates(r, 604800)["actions_s"] for r in automations_rows) / 100, 2), 305.26)
        self.assertEqual(round(sum(rates(r, 604800)["runs_s"] for r in flora_rows) / 100, 2), 26.67)
        self.assertEqual(round(sum(rates(r, 604800)["activities_s"] for r in flora_rows) / 100, 2), 97.15)
        self.assertEqual(round(sum(rates(r, 604800)["actions_s"] for r in flora_rows) / 100, 2), 210.36)

    def test_quotas(self):
        self.assertEqual(quotas(automations_rows, 1), {
            "AutomationProcessor": 1, "ChatGPTAutomationPaidWorkflow": 0, "DotDreamerWorkflow": 0,
            "DotAutomationWorkflow": 0, "ChatGPTAutomationFreeWorkflow": 0, "AutomationEmojiGenerationWorkflow": 0})
        self.assertEqual(quotas(automations_rows, 10), {
            "AutomationProcessor": 5, "ChatGPTAutomationPaidWorkflow": 2, "DotDreamerWorkflow": 2,
            "DotAutomationWorkflow": 1, "ChatGPTAutomationFreeWorkflow": 0, "AutomationEmojiGenerationWorkflow": 0})
        self.assertEqual(quotas(automations_rows, 10000), {
            "AutomationProcessor": 4534, "ChatGPTAutomationPaidWorkflow": 2262, "DotDreamerWorkflow": 1927,
            "DotAutomationWorkflow": 678, "ChatGPTAutomationFreeWorkflow": 364, "AutomationEmojiGenerationWorkflow": 235})
        self.assertEqual(quotas(flora_rows, 1), {
            "OrbitVmOnDemandWorkflow": 0, "FloraWorkspaceSnapshotWorkflow": 1,
            "FloraWorkspaceSetupWorkflow": 0, "OrbitRootRecoveryWorkflow": 0})
        self.assertEqual(quotas(flora_rows, 10), {
            "OrbitVmOnDemandWorkflow": 0, "FloraWorkspaceSnapshotWorkflow": 4,
            "FloraWorkspaceSetupWorkflow": 3, "OrbitRootRecoveryWorkflow": 3})
        self.assertEqual(quotas(flora_rows, 10000), {
            "OrbitVmOnDemandWorkflow": 239, "FloraWorkspaceSnapshotWorkflow": 3651,
            "FloraWorkspaceSetupWorkflow": 3361, "OrbitRootRecoveryWorkflow": 2749})
        # Tie broken by name.
        self.assertEqual(quotas([{"type": "b", "runs": 1}, {"type": "a", "runs": 1}], 1), {"b": 0, "a": 1})

    def test_schedule(self):
        self.assertEqual(schedule(automations_rows, 10, 7), schedule(automations_rows, 10, 7))
        expected = sorted(name for name, count in quotas(automations_rows, 10).items() for _ in range(count))
        self.assertEqual(sorted(schedule(automations_rows, 10, 7)), expected)


def _pl(n):
    return {"payloads": [{"data": base64.b64encode(b"x" * n).decode()}]}


def history(name, open_=False, prior=False):
    """Tiny synthetic history: patch marker, 5s timer, activity (attempt 2), signal, close."""
    ts = lambda s: "2026-01-01T00:00:%06.3fZ" % s
    start = {"workflowType": {"name": name}}
    if prior:
        start["continuedExecutionRunId"] = "r"
    raw = [
        ("WORKFLOW_EXECUTION_STARTED", 0, start),
        ("WORKFLOW_TASK_SCHEDULED", 0, {}), ("WORKFLOW_TASK_STARTED", 0, {}),
        ("WORKFLOW_TASK_COMPLETED", 1, {}),
        ("MARKER_RECORDED", 1, {"markerName": "core_patch", "details": {"patch-data": _pl(3)}}),
        ("MARKER_RECORDED", 1, {"markerName": "core_local_activity", "details": {"data": _pl(4), "result": _pl(5)}}),
        ("TIMER_STARTED", 1, {"timerId": "1", "startToFireTimeout": "5s"}),
        ("ACTIVITY_TASK_SCHEDULED", 1, {"activityType": {"name": "secret"}, "input": _pl(7), "startToCloseTimeout": "10s",
                                        "retryPolicy": {"initialInterval": "1s", "maximumAttempts": 3}}),
        ("ACTIVITY_TASK_STARTED", 2, {"scheduledEventId": "8", "attempt": 2}),
        ("ACTIVITY_TASK_COMPLETED", 3, {"scheduledEventId": "8", "result": _pl(9)}),
        ("WORKFLOW_EXECUTION_SIGNALED", 3, {"signalName": "private_name", "input": _pl(2)}),
        ("WORKFLOW_TASK_SCHEDULED", 3, {}), ("WORKFLOW_TASK_STARTED", 3, {}),
    ]
    if not open_:
        raw += [("WORKFLOW_TASK_COMPLETED", 4, {}), ("WORKFLOW_EXECUTION_COMPLETED", 4, {})]
    return {"events": [{"eventId": str(i + 1), "eventTime": ts(t), "eventType": "EVENT_TYPE_" + k,
                        (("workflowExecutionStartedEventAttributes" if k == "WORKFLOW_EXECUTION_STARTED" else
                          "".join(w.capitalize() if i else w.lower() for i, w in enumerate(k.split("_"))) + "EventAttributes")): a}
                       for i, (k, t, a) in enumerate(raw)]}


class ExtractTest(unittest.TestCase):
    def run_dir(self, files):
        with tempfile.TemporaryDirectory() as d:
            for n, doc in files.items():
                with open(os.path.join(d, n), "w") as f:
                    json.dump(doc, f)
            return extract(d)

    def all_types(self, **over):
        files = {t + ".json": history(t) for t in TYPES}
        files.update(over)
        return files

    def test_timeline(self):
        r = self.run_dir(self.all_types())["types"][TYPES[0]]
        self.assertEqual(r["markers"], {"version": 1, "local_activity": 1})
        self.assertEqual(r["timers"], {"started": 1, "fired": 0, "canceled": 0})
        self.assertEqual(r["workflow_tasks_completed"], 2)
        self.assertEqual([c["cmd"] for c in r["workflow_tasks"][0]["commands"]],
                         ["marker", "marker", "start_timer", "schedule_activity"])
        self.assertEqual(r["workflow_tasks"][0]["commands"][0]["id"], "v1")
        self.assertEqual(r["workflow_tasks"][0]["commands"][2]["duration_ms"], 5000)
        self.assertEqual(r["workflow_tasks"][1]["commands"][0]["cmd"], "completed")
        self.assertEqual(r["inbound"][0]["name"], "s1")
        self.assertEqual(r["inbound"][0]["input_bytes"], 2)
        a = r["activities"][0]
        self.assertEqual((a["attempt"], a["input_bytes"], a["output_bytes"], a["close"]), (2, 7, 9, "completed"))
        self.assertNotIn("secret", json.dumps(r))
        self.assertEqual(r["span_ms"], 4000)

    def test_reordered_files_and_events(self):
        files = self.all_types()
        files["a.json"] = files.pop(TYPES[3] + ".json")
        files["z.json"] = {"events": list(reversed(history(TYPES[1])["events"]))}
        files.pop(TYPES[1] + ".json")
        self.assertEqual(list(self.run_dir(files)["types"]), TYPES)
        self.assertEqual(self.run_dir(files)["types"][TYPES[1]], self.run_dir(self.all_types())["types"][TYPES[1]])

    def test_unrelated_type_ignored(self):
        files = self.all_types(**{"other.json": history("Unrelated"), "page.json": {"x": 1}})
        self.assertEqual(list(self.run_dir(files)["types"]), TYPES)

    def test_missing_and_duplicate(self):
        files = self.all_types()
        del files[TYPES[0] + ".json"]
        with self.assertRaisesRegex(ValueError, "missing"):
            self.run_dir(files)
        with self.assertRaisesRegex(ValueError, "duplicate"):
            self.run_dir(self.all_types(**{"dup.json": history(TYPES[0])}))

    def test_truncated_open_trace(self):
        r = self.run_dir(self.all_types(**{TYPES[2] + ".json": history(TYPES[2], open_=True, prior=True)}))["types"][TYPES[2]]
        self.assertEqual((r["open"], r["end"], r["prior"], r["workflow_tasks_completed"]), (True, "OPEN", True, 1))


class ConfigureTest(unittest.TestCase):
    def cfg(self, source, mode, variants="sample"):
        return model.configure(source, mode, 0.01, 30, "1h", 7, variants)

    def test_smoke_schedules(self):
        c, _ = self.cfg("automations-us-prod", "smoke")
        self.assertEqual(len(c["schedule"]), 6)
        self.assertEqual(len(set(c["schedule"])), 6)
        self.assertEqual(len(self.cfg("flora-us-prod", "smoke")[0]["schedule"]), 4)
        self.assertEqual(c["time_scale"], 0.001)
        self.assertEqual(self.cfg("flora-us-prod", "smoke")[0]["time_scale"], 0.01)
        self.assertEqual(c["records_path"], os.path.join(model.ROOT, "smoke-out", "automations-us-prod.records.jsonl"))
        for key in c["schedule"]:
            self.assertIn(key, c["profiles"])

    def test_committed_smoke_configs_match(self):
        for src in ("automations-us-prod", "flora-us-prod"):
            with open(os.path.join(CONFIGS, src + ".smoke.json")) as f:
                self.assertEqual(json.load(f), json.loads(json.dumps(model.configure(src, "smoke", 0.01, 30, "1h", 1)[0])))

    def test_measured_time_scale(self):
        a, info = self.cfg("automations-us-prod", "measured")
        self.assertAlmostEqual(a["time_scale"], 0.0081, delta=0.0001)
        self.assertEqual(self.cfg("flora-us-prod", "measured")[0]["time_scale"], 0.05)
        self.assertEqual(len(a["schedule"]), 77347)
        self.assertAlmostEqual(info["max_iterations_per_second"], 21.49, places=2)
        self.assertGreaterEqual(info["max_concurrent"], 1)

    def test_real_time_override(self):
        cfg, info = model.configure("automations-us-prod", "measured", 0.001, 30, "90m", 1, time_scale=1)
        self.assertEqual(cfg["time_scale"], 1)
        self.assertEqual(info["max_concurrent"], len(cfg["schedule"]))

    def test_calibrated_files_are_current(self):
        for t, (_, floor, ceil) in model.CALIBRATION.items():
            for tag, v in (("floor", floor), ("ceiling", ceil)):
                if v is not None:
                    p = load_manifest(model._profile_path(t, "calibrated-" + tag))
                    self.assertEqual(p, model._with_count(load_manifest(model._profile_path(t, "sample")), v, tag))
                    self.assertIn("synthetic", p["variant"])

    def test_weighted_activity_means(self):
        # AutomationProcessor's mandatory 4 activities exceed the 3.66 target: short path, mean 4.00.
        targets = {t: v[0] for t, v in model.CALIBRATION.items()}
        targets["AutomationProcessor"] = 4.0
        for t, target in targets.items():
            w = model.calibrated_weights(t)
            self.assertEqual(sum(w.values()), model.WEIGHT_DENOM)
            mean = sum(model._load_profile(k) and model.activities(model._load_profile(k)) * v for k, v in w.items()) / model.WEIGHT_DENOM
            self.assertAlmostEqual(mean, target, delta=0.01, msg=t)
        for t in ("AutomationEmojiGenerationWorkflow", "FloraWorkspaceSetupWorkflow", "OrbitRootRecoveryWorkflow"):
            self.assertEqual(model.activities(load_manifest(model._profile_path(t, "sample"))), 1)

    def test_calibrated_schedule_split(self):
        c, _ = self.cfg("flora-us-prod", "measured", "calibrated")
        n = c["schedule"].count
        self.assertEqual(sum(n(k) for k in c["profiles"]), len(c["schedule"]))
        self.assertTrue(all("synthetic" in p["variant"] or p["variant"] == "sample" for p in c["profiles"].values()))
        self.assertGreater(n("FloraWorkspaceSnapshotWorkflow.synthetic-ceiling"), 0)


if __name__ == "__main__":
    unittest.main()
