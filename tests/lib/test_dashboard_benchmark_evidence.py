import json
import unittest
from datetime import datetime
from pathlib import Path

EVIDENCE = Path(__file__).resolve().parents[2] / "docs" / "benchmark-evidence" / "joost-272.json"
DOMINANT_GROUP = "statistics_summary"
REQUIRED_NUMBERS = ("requests", "p50", "p95", "max", "centerCpuPercent")


class DashboardBenchmarkEvidenceTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.data = json.loads(EVIDENCE.read_text(encoding="utf-8"))
        cls.settings = cls.data["settings"]
        cls.comparison = cls.data["comparison"]
        cls.trials = cls.comparison["trials"]
        cls.baselines = [t for t in cls.trials if t["arm"] == "baseline"]
        cls.candidates = [t for t in cls.trials if t["arm"] == "candidate"]

    def assert_populated(self, trial):
        for key in REQUIRED_NUMBERS:
            self.assertIsInstance(trial[key], (int, float), key)
            self.assertGreater(trial[key], 0, key)
        self.assertIsInstance(trial["errors"], dict)
        self.assertTrue(trial["perPathP95"])
        for path, value in trial["perPathP95"].items():
            self.assertTrue(path.startswith("/api/"), path)
            self.assertGreater(value, 0, path)

    def assert_matched(self, trial):
        self.assertEqual(trial["users"], self.settings["users"])
        self.assertEqual(trial["results"], self.settings["results"])

    def test_AC1_matched_runs_are_serial_and_workload_is_unchanged(self):
        self.assertEqual(self.settings, {"users": 10, "seconds": 30, "nodes": 50, "results": 70050})
        self.assertEqual(len(self.trials), 6)
        pairs = {(trial["pair"], trial["arm"]) for trial in self.trials}
        self.assertEqual(pairs, {(pair, arm) for pair in range(1, 4) for arm in ("baseline", "candidate")})
        spans = [
            (datetime.fromisoformat(trial["startedUtc"]), datetime.fromisoformat(trial["endedUtc"]))
            for trial in self.trials
        ]
        for start, end in spans:
            self.assertLess(start, end)
        for (_, prior_end), (next_start, _) in zip(spans, spans[1:]):
            self.assertLessEqual(prior_end, next_start)
        digests = self.comparison["benchmarkSHA256"]
        self.assertRegex(digests["baseline"], r"^[0-9a-f]{64}$")
        self.assertEqual(digests["baseline"], digests["candidate"])
        self.assertEqual(self.comparison["observedLauncherExit"], 0)

    def test_AC1_baseline_runs_record_actual_latency_and_errors(self):
        self.assertEqual(len(self.baselines), 3)
        paths = set(self.baselines[0]["perPathP95"])
        for trial in self.baselines:
            self.assert_populated(trial)
            self.assert_matched(trial)
            self.assertEqual(trial["processExit"], 1)
            self.assertEqual(set(trial["perPathP95"]), paths)

    def test_AC2_dominant_sql_group_comes_from_separate_baseline_profile(self):
        profile = self.data["baselineQueryProfile"]
        self.assertEqual(profile["base"], self.comparison["base"])
        self.assertEqual(profile["kind"], "sql-attribution")
        queries = profile["queries"]
        for name, stats in queries.items():
            self.assertGreater(stats["queries"], 0, name)
            self.assertLessEqual(stats["medianMs"], stats["p95Ms"], name)
            self.assertLessEqual(stats["p95Ms"], stats["totalMs"], name)
        dominant = max(queries, key=lambda name: queries[name]["totalMs"])
        self.assertEqual(dominant, DOMINANT_GROUP)
        others = [s["totalMs"] for n, s in queries.items() if n != dominant]
        self.assertGreater(queries[dominant]["totalMs"], max(others))

    def test_AC3_candidate_runs_are_matched_and_within_budget(self):
        self.assertEqual(len(self.candidates), 3)
        for trial in self.candidates:
            self.assert_populated(trial)
            self.assert_matched(trial)
            self.assertEqual(set(trial["perPathP95"]), set(self.baselines[0]["perPathP95"]))
            self.assertEqual(trial["processExit"], 0)
            self.assertLess(trial["p95"], 300)
            self.assertLess(trial["centerCpuPercent"], 50)
            self.assertEqual(trial["errors"], {})


if __name__ == "__main__":
    unittest.main()
