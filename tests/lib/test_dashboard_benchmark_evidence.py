import hashlib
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

    @staticmethod
    def measured_pass(trial):
        result = trial["result"]
        return result["p95"] < 300 and result["centerCpuPercent"] < 50 and result["errors"] == {}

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

    def test_AC3_current_target_comparison_matches_runtime_blobs(self):
        current = self.data["currentComparison"]
        self.assertEqual(current["baseline"], "d9bccc9400866652cd31cb6fe1802e36bc47230a")
        self.assertEqual(current["measuredCandidate"], "ddfbe3a7e3451e00c4b24a93d647a13e07580919")
        self.assertEqual(current["host"], "vm-dev-workspaces-ex")
        self.assertEqual(self.data["archivedCurrentComparisons"][-1]["measuredCandidate"], "799825b16c07af115963b4fa6e56210dfc9ab9ce")
        self.assertEqual(current["order"], ["A", "B", "B", "A", "A", "B"])
        self.assertEqual(Path(current["rawReceiptFile"]).name, current["rawReceiptFile"])
        raw = (EVIDENCE.parent / current["rawReceiptFile"]).read_bytes()
        self.assertEqual(hashlib.sha256(raw).hexdigest(), current["sourceReceiptSha256"])
        receipt = json.loads(raw)
        for key in ("baseline", "candidate", "order"):
            expected = current["measuredCandidate"] if key == "candidate" else current[key]
            self.assertEqual(receipt[key], expected, key)
        self.assertEqual(receipt["trials"], current["trials"])
        self.assertRegex(current["benchmarkSha256"], r"^[0-9a-f]{64}$")
        self.assertEqual(len(current["trials"]), 6)
        for trial in current["trials"]:
            self.assertEqual(trial["host"], current["host"])
            self.assertEqual(trial["sha"], current["baseline"] if trial["arm"] == "A" else current["measuredCandidate"])
            self.assertEqual(trial["seededResults"], self.settings["results"])
            self.assertEqual(trial["secondsConfigured"], self.settings["seconds"])
            self.assertEqual(trial["result"]["users"], self.settings["users"])
            self.assertEqual(trial["meetsThresholds"], self.measured_pass(trial))
        candidates = [trial for trial in current["trials"] if trial["arm"] == "B"]
        self.assertEqual(len(candidates), 3)
        baselines = [trial for trial in current["trials"] if trial["arm"] == "A"]
        self.assertEqual(len(baselines), 3)
        summary = current["summary"]
        self.assertEqual(summary["baselineP95Ms"], [trial["result"]["p95"] for trial in baselines])
        self.assertEqual(summary["candidateP95Ms"], [trial["result"]["p95"] for trial in candidates])
        self.assertEqual(summary["baselineCpuPercent"], [trial["result"]["centerCpuPercent"] for trial in baselines])
        self.assertEqual(summary["candidateCpuPercent"], [trial["result"]["centerCpuPercent"] for trial in candidates])
        self.assertEqual(summary["baselinePassed"], sum(self.measured_pass(t) for t in baselines))
        self.assertEqual(summary["candidatePassed"], sum(self.measured_pass(t) for t in candidates))
        base_median = sorted(summary["baselineP95Ms"])[1]
        candidate_median = sorted(summary["candidateP95Ms"])[1]
        self.assertAlmostEqual(summary["medianP95DropPercent"], (base_median - candidate_median) / base_median * 100)
        for trial in candidates:
            self.assertEqual(trial["exit"], 0)
            self.assertLess(trial["result"]["p95"], 300)
            self.assertLess(trial["result"]["centerCpuPercent"], 50)
            self.assertEqual(trial["result"]["errors"], {})
        identity = current["measuredRuntimeIdentity"]
        self.assertEqual(identity["referenceCommit"], current["measuredCandidate"])
        self.assertEqual(set(identity["unchangedBlobIds"]), {"cmd", "migrations", "go.mod", "go.sum", "tests/perf", "ui"})
        for path, blob in identity["unchangedBlobIds"].items():
            self.assertRegex(blob, r"^[0-9a-f]{40}$", path)
        manifest = identity["internalProductionManifest"]
        self.assertEqual(manifest["excludedSuffix"], "_test.go")
        for arm in ("baseline", "candidate"):
            self.assertGreater(manifest[arm]["count"], 0)
            self.assertRegex(manifest[arm]["sha256"], r"^[0-9a-f]{64}$")


if __name__ == "__main__":
    unittest.main()
