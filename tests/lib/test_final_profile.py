import json
import subprocess
import unittest
from pathlib import Path


ROOT = Path(__file__).resolve().parents[2]
PROFILE = ROOT / ".ai" / "project.json"
BROWSER_SUITE = "node tests/e2e/main.mjs"
COVERAGE_GATE = "node scripts/ui-coverage.mjs --min 85"


def stages():
    """The stages of the project profile by name: the final round is built from them."""
    return {stage["name"]: stage for stage in json.loads(PROFILE.read_text(encoding="utf-8"))["stages"]}


class FinalProfileTests(unittest.TestCase):
    def test_AC1_four_heavy_final_stages_share_one_batch(self):
        by_name = stages()
        heavy = ("integration", "ui-coverage", "mutation", "sonar")
        self.assertEqual({name: by_name[name]["parallel"] for name in heavy}, dict.fromkeys(heavy, "heavy"))
        for name in ("integration", "ui-coverage", "mutation"):
            self.assertEqual(by_name[name]["requiresServices"], ["postgres"])
            self.assertIn("geo-fixtures", by_name[name]["isolatedSetup"])

    def test_AC1_e2e_is_covered_by_ui_coverage_and_ui_coverage_runs_in_final(self):
        by_name = stages()
        self.assertEqual(by_name["e2e"].get("coveredBy"), "ui-coverage")
        self.assertNotIn("coveredBy", by_name["ui-coverage"])
        self.assertEqual(by_name["e2e"]["cmd"], "make e2e")

    def test_AC1_ui_coverage_triggers_include_every_former_e2e_input(self):
        by_name = stages()
        self.assertLessEqual(set(by_name["e2e"]["when"]), set(by_name["ui-coverage"]["when"]))

    def test_AC1_ui_coverage_runs_the_browser_suite_exactly_once(self):
        self.assertEqual(stages()["ui-coverage"]["cmd"], "make ui-coverage")
        plan = subprocess.run(["make", "--no-print-directory", "-n", "ui-coverage"], cwd=ROOT, capture_output=True, text=True, check=True).stdout
        commands = [line.strip() for line in plan.splitlines() if line.strip()]
        self.assertEqual(commands.count(BROWSER_SUITE), 1)
        self.assertEqual(commands[-1], COVERAGE_GATE)


if __name__ == "__main__":
    unittest.main()
