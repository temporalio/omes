import json
import unittest
from pathlib import Path

from apps.trafficprofile.api import Input, SingleActivityParams, decode_params
from apps.trafficprofile.config import parse_config, parse_profile

GO_CONFIGS = Path(__file__).resolve().parents[4] / "go/apps/trafficprofile/configs"
EMOJI_TYPE = "AutomationEmojiGenerationWorkflow"
EMOJI_SAMPLE = GO_CONFIGS / "profiles" / f"{EMOJI_TYPE}.sample.json"


class ConfigTests(unittest.TestCase):
    def test_real_profile_and_activity_spec(self) -> None:
        profile = parse_profile(EMOJI_SAMPLE.read_bytes())
        self.assertEqual(profile.type, EMOJI_TYPE)
        self.assertEqual(profile.variant, "sample")
        self.assertEqual(profile.span_ms, 1611)
        self.assertEqual(profile.input_bytes, 144)
        self.assertEqual(profile.run_timeout_ms, 900000)
        self.assertEqual(profile.external, [])
        spec = decode_params(Input(1, profile.params), SingleActivityParams).activity
        self.assertEqual(spec.duration_ms, 1453)
        self.assertEqual(spec.output_bytes, 104)
        self.assertEqual(spec.fail_attempts, 0)
        self.assertEqual(spec.retry_max_attempts, 2)

    def test_project_config_with_registered_profile(self) -> None:
        config = json.loads(
            (GO_CONFIGS / "automations-us-prod.smoke.json").read_bytes()
        )
        # This step only ports Emoji. Go validates the workflow types on the schedule.
        key = f"{EMOJI_TYPE}.sample"
        config["schedule"] = [key]
        parsed = parse_config(json.dumps(config))
        self.assertEqual(parsed.schedule, [key])
        self.assertEqual(parsed.profiles[key], parse_profile(EMOJI_SAMPLE.read_bytes()))
        self.assertEqual(parsed.time_scale, 0.001)

    def test_project_validation(self) -> None:
        profile = json.loads(EMOJI_SAMPLE.read_bytes())
        config = {
            "time_scale": 1,
            "records_path": "records.jsonl",
            "schedule": ["emoji"],
            "profiles": {"emoji": profile},
        }
        for changes, message in (
            ({"time_scale": 0}, "time_scale"),
            ({"records_path": ""}, "records_path"),
            ({"schedule": []}, "schedule is empty"),
            ({"schedule": ["missing"]}, "has no profile"),
            ({"profiles": {"emoji": {**profile, "type": "unknown"}}}, "not registered"),
            (
                {"profiles": {"emoji": {**profile, "external": [{"kind": "wrong"}]}}},
                "unknown external kind",
            ),
            (
                {
                    "profiles": {
                        "emoji": {
                            **profile,
                            "external": [{"kind": "signal_with_start", "offset_ms": 1}],
                        }
                    }
                },
                "must have offset_ms 0",
            ),
        ):
            with self.subTest(message=message), self.assertRaisesRegex(
                ValueError, message
            ):
                parse_config(json.dumps({**config, **changes}))
