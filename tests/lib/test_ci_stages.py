import json
import subprocess
import unittest
from pathlib import Path


ROOT = Path(__file__).resolve().parents[2]
PROFILE = ROOT / ".ai" / "project.json"
WORKFLOWS = ROOT / ".github" / "workflows"
INTEGRATION_WORKFLOW = WORKFLOWS / "integration-suite.yml"
# The static and unit stages of the project profile that pull requests must run.
STATIC_AND_UNIT = {"vet", "lint", "typecheck", "ui-syntax", "shell", "secrets",
                   "unit-go", "unit-ui", "python", "scripts", "test-matrix", "e2e-scenarios"}
# lint runs through golangci/golangci-lint-action, which is the CI form of `golangci-lint run`.
RUN_THROUGH_ACTION = {"lint"}


def workflow_text():
    """The text of every workflow: the CI is split by purpose into several files, and a stage may run in any of them."""
    return "\n".join(path.read_text(encoding="utf-8") for path in sorted(WORKFLOWS.glob("*.yml")))


def workflow_commands(text):
    commands = set()
    for line in text.splitlines():
        stripped = line.strip()
        if stripped.startswith("run: "):
            stripped = stripped[len("run: "):]
        commands.add(stripped)
    return commands


class CiStageTests(unittest.TestCase):
    def test_AC1_integration_suite_job_runs_for_pull_requests_and_pushes(self):
        workflow = INTEGRATION_WORKFLOW.read_text(encoding="utf-8") if INTEGRATION_WORKFLOW.exists() else ""
        self.assertIn("name: Integration suite", workflow)
        self.assertIn("integration:\n    name: Integration suite", workflow)
        self.assertIn("pull_request:", workflow)
        self.assertIn("branches: [develop, master]", workflow)
        self.assertIn("run: make test-integration", workflow)

    def test_AC2_local_profile_and_ci_use_the_shared_integration_target(self):
        stages = json.loads(PROFILE.read_text(encoding="utf-8"))["stages"]
        stage = next(stage for stage in stages if stage["name"] == "integration")
        makefile = (ROOT / "Makefile").read_text(encoding="utf-8")
        command = "$(GO) test -race -p 1 -tags integration -count=1 -skip '$(PERF_TEST)' ./..."
        self.assertEqual(stage["cmd"], "make test-integration")
        self.assertIn(stage["cmd"], workflow_commands(workflow_text()))
        recipe = makefile.split("test-integration:\n", 1)[1].split("\n\n", 1)[0]
        self.assertIn(command, recipe)
        self.assertEqual(makefile.count(command), 1)
        # The measurement the integration command skips must be run by something, in its own serial
        # stage, and both sides must read its name from one variable so they cannot drift apart.
        perf = next(s for s in stages if s["name"] == "perf-latency")
        self.assertEqual(perf["cmd"], "make test-perf-latency")
        self.assertEqual(perf["parallel"], "", "a measurement in milliseconds may not share the machine")
        self.assertEqual(stage["parallel"], "heavy")
        self.assertIn("PERF_TEST ?= TestStatisticsQueriesMeetLatencyTargetOnOneYearDataset", makefile)
        perf_recipe = makefile.split("test-perf-latency:\n", 1)[1].split("\n\n", 1)[0]
        self.assertIn("-run '$(PERF_TEST)'", perf_recipe)
        self.assertIn("-tags integration", perf_recipe)
        # Skipping it locally must not remove it from CI: the integration workflow runs it as its own
        # step of the same job, so nothing else of that workflow runs beside the measurement.
        integration_workflow = INTEGRATION_WORKFLOW.read_text(encoding="utf-8") if INTEGRATION_WORKFLOW.exists() else ""
        self.assertIn("run: make test-perf-latency", integration_workflow)
        self.assertLess(integration_workflow.index("run: make test-integration"), integration_workflow.index("run: make test-perf-latency"))

    def test_AC3_integration_job_requires_postgres_and_names_a_missing_ownership_marker(self):
        workflow = INTEGRATION_WORKFLOW.read_text(encoding="utf-8") if INTEGRATION_WORKFLOW.exists() else ""
        self.assertIn("image: postgres:16", workflow)
        self.assertIn("POSTGRES_DB: speedtest_test", workflow)
        self.assertIn("COMMENT ON DATABASE speedtest_test IS 'workspaces-project:speedtest'", workflow)
        self.assertIn('if [[ "${ownership_marker}" != "workspaces-project:speedtest" ]]', workflow)
        self.assertIn("Database ownership marker missing", workflow)
        self.assertIn("workspaces-project:speedtest", workflow)
        self.assertIn("exit 1", workflow)
        # The notification end-to-end test delivers a real message to the development Mailpit listener on
        # 11025, so the job has to provide one; without it the suite fails after a five-second wait, which
        # is how this job's first CI run found that the suite had never run there.
        self.assertIn("axllent/mailpit", workflow)
        self.assertIn("11025:1025", workflow)

    def test_AC4_quality_documentation_matches_pull_request_and_push_suites(self):
        quality = (ROOT / "docs" / "quality.md").read_text(encoding="utf-8")
        quality_lower = quality.lower()
        integration = INTEGRATION_WORKFLOW.read_text(encoding="utf-8") if INTEGRATION_WORKFLOW.exists() else ""
        go_tests = (WORKFLOWS / "go-tests.yml").read_text(encoding="utf-8")
        lint = (WORKFLOWS / "lint.yml").read_text(encoding="utf-8")
        scripts = (WORKFLOWS / "scripts-tests.yml").read_text(encoding="utf-8")
        ui = (WORKFLOWS / "ui-tests.yml").read_text(encoding="utf-8")
        pr_guard = (WORKFLOWS / "pr-guard.yml").read_text(encoding="utf-8")
        develop_gate = (WORKFLOWS / "develop-gate.yml").read_text(encoding="utf-8")
        staging = (WORKFLOWS / "deploy-staging.yml").read_text(encoding="utf-8")
        self.assertIn("Every pull request", quality)
        self.assertIn("| Integration suite | Every pull request | Pushes to `develop` and `master` |", quality)
        self.assertIn("pushes to `develop` and `master`", quality)
        self.assertIn("Develop gate", quality)
        self.assertIn("push to `develop` only", quality_lower)
        # The row that says the mutation check and the UI coverage gate never run on a pull request:
        # the criterion is that the statement matches the workflows, so the row itself is asserted
        # rather than a capitalised phrase that appears nowhere in the document.
        self.assertIn("| Develop gate: staging deploy tests, mutation check and UI coverage | Not run |", quality)
        self.assertIn("mutation check remains push-only", " ".join(quality_lower.split()))
        self.assertIn("pull_request:", integration)
        self.assertIn("branches: [develop, master]", integration)
        self.assertIn("paths:", go_tests)
        self.assertIn("pull_request:", go_tests)
        self.assertIn("branches: [develop, master]", go_tests)
        self.assertIn("pull_request:", lint)
        self.assertIn("branches: [develop, master]", lint)
        self.assertIn("paths:", scripts)
        self.assertIn("pull_request:", scripts)
        self.assertIn("branches: [develop, master]", scripts)
        self.assertIn("paths:", ui)
        self.assertIn("pull_request:", ui)
        self.assertIn("branches: [develop, master]", ui)
        self.assertIn("pull_request:", pr_guard)
        self.assertIn("branches: [develop]", develop_gate)
        self.assertIn("workflow_dispatch:", develop_gate)
        self.assertIn("workflow_run:", staging)
        self.assertIn("branches: [develop]", staging)

    def test_every_static_and_unit_stage_command_is_a_ci_step(self):
        stages = json.loads(PROFILE.read_text(encoding="utf-8"))["stages"]
        commands = workflow_commands(workflow_text())
        missing = [f'{stage["name"]}: {stage["cmd"]}' for stage in stages
                   if stage["name"] in STATIC_AND_UNIT - RUN_THROUGH_ACTION and stage["cmd"] not in commands]
        self.assertEqual(missing, [])

    def test_AC1_python_stage_covers_both_suites_without_repeating_them_in_other_jobs(self):
        def recipe(target):
            return subprocess.check_output(
                ["make", "--no-print-directory", "-n", target], cwd=ROOT, text=True, timeout=10
            ).splitlines()

        stages = json.loads(PROFILE.read_text(encoding="utf-8"))["stages"]
        stage = next(stage for stage in stages if stage["name"] == "python")
        self.assertEqual(stage["cmd"], "make python-tests")
        self.assertEqual(stage["changedCmd"], stage["cmd"])
        for path in ("Makefile", "deploy/observability/provision_openobserve.py", "tests/observability/**/*.py"):
            self.assertIn(path, stage["when"])
        self.assertEqual(recipe("python-tests"), [
            "python3 -m unittest discover -s tests/lib",
            "python3 -m unittest discover -s tests/observability",
        ])
        self.assertEqual(recipe("test-timing"), ["python3 scripts/test-timing.py"])
        vector = recipe("test-observability")
        self.assertEqual(len(vector), 1)
        self.assertIn(" test /etc/vector/vector.yaml", vector[0])
        workflow = (WORKFLOWS / "scripts-tests.yml").read_text(encoding="utf-8")
        scripts, observability = workflow.split("  observability:", 1)
        self.assertIn("run: make python-tests", scripts)
        self.assertIn("run: make test-observability", observability)

    def test_AC1_test_matrix_stage_runs_in_the_quick_round_with_its_full_command(self):
        stage = next(stage for stage in json.loads(PROFILE.read_text(encoding="utf-8"))["stages"] if stage["name"] == "test-matrix")
        self.assertEqual(stage.get("changedCmd"), "make test-matrix")
        self.assertEqual(stage["changedCmd"], stage["cmd"])

    def test_AC1_lint_stage_runs_make_lint_with_the_new_code_complexity_gate(self):
        stage = next(stage for stage in json.loads(PROFILE.read_text(encoding="utf-8"))["stages"] if stage["name"] == "lint")
        self.assertEqual(stage["cmd"], "make lint")
        self.assertEqual(stage["changedCmd"], "make lint")
        makefile = (ROOT / "Makefile").read_text(encoding="utf-8")
        self.assertIn("$(MAKE) lint-new-code", makefile.split("\nlint:", 1)[1].split("\n\n", 1)[0])

    def test_AC2_a_stage_runs_the_e2e_scenario_list_as_ci_does(self):
        stage = next(stage for stage in json.loads(PROFILE.read_text(encoding="utf-8"))["stages"] if stage["name"] == "e2e-scenarios")
        self.assertEqual(stage["cmd"], "node scripts/e2e-scenarios.mjs")
        self.assertIn("node scripts/e2e-scenarios.mjs", workflow_commands(workflow_text()))

    def test_lint_stage_runs_through_the_golangci_action(self):
        self.assertIn("golangci/golangci-lint-action", workflow_text())


if __name__ == "__main__":
    unittest.main()
