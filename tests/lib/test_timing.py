import importlib.util
import io
import json
import unittest
from contextlib import redirect_stderr, redirect_stdout
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest.mock import patch


SCRIPT = Path(__file__).resolve().parents[2] / "scripts" / "test-timing.py"
SPEC = importlib.util.spec_from_file_location("test_timing", SCRIPT)
assert SPEC and SPEC.loader
test_timing = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(test_timing)


class ParseTestOutputTests(unittest.TestCase):
    def test_package_timings_ignore_individual_test_events(self):
        output = "\n".join(
            [
                json.dumps({"Action": "pass", "Package": "example/auth", "Test": "TestLogin", "Elapsed": 0.3}),
                json.dumps({"Action": "pass", "Package": "example/auth", "Elapsed": 8.74}),
                json.dumps({"Action": "fail", "Package": "example/api", "Elapsed": 1.25}),
            ]
        )

        timings, failures = test_timing.parse_test_output(output)

        self.assertEqual(timings, {"example/auth": 8.74, "example/api": 1.25})
        self.assertEqual(failures, ["example/api"])

    def test_invalid_json_is_rejected(self):
        with self.assertRaisesRegex(ValueError, "line 1"):
            test_timing.parse_test_output("not-json")


class TimingDiagnosticsTests(unittest.TestCase):
    def invoke(self, events, code=1):
        stdout, stderr = io.StringIO(), io.StringIO()
        with patch.object(test_timing.subprocess, "run") as run, redirect_stdout(stdout), redirect_stderr(stderr):
            run.return_value.returncode = code
            run.return_value.stdout = "\n".join(json.dumps(event) for event in events)
            run.return_value.stderr = "PRIVATE_STDERR"
            self.assertEqual(test_timing.main(), code)
            self.assertEqual(run.call_args.args[0], ["go", "test", "-count=1", "-json", "./..."])
        self.assertNotIn("PRIVATE", stdout.getvalue() + stderr.getvalue())
        return stdout.getvalue(), stderr.getvalue()

    def test_only_unique_top_level_failing_functions_are_reported(self):
        package = "example.org/cmd/agent"
        events = [
            {"Action": "output", "Package": package, "Output": "PRIVATE_OUTPUT"},
            {"Action": "pass", "Package": package, "Test": "TestPassing"},
            {"Action": "fail", "Package": package, "Test": "TestZ/PRIVATE_CASE/nested"},
            {"Action": "fail", "Package": package, "Test": "TestZ"},
            {"Action": "fail", "Package": package, "Test": "TestA/PRIVATE_CASE"},
            {"Action": "fail", "Package": package, "Test": "TestBad\nPRIVATE_INJECTION"},
            {"Action": "fail", "Package": package, "Test": "PRIVATE_TEXT"},
            {"Action": "fail", "Package": package, "Elapsed": 1.25},
        ]
        out, err = self.invoke(events, code=2)
        self.assertEqual(out, "")
        self.assertEqual(err, f"FAIL: go test -json ./... exited 2: {package} (TestA, TestZ)\n")

    def test_compile_failure_requires_no_test_or_timing(self):
        events = [
            {"Action": "build-output", "ImportPath": "example/agent", "Output": "PRIVATE_COMPILER"},
            {"Action": "build-fail", "ImportPath": "example/agent [example/agent.test]"},
            {"Action": "fail", "Package": "example/agent", "FailedBuild": "PRIVATE_DETAIL"},
        ]
        _, err = self.invoke(events)
        self.assertEqual(err, "FAIL: go test -json ./... exited 1: example/agent (build failed)\n")
        self.assertEqual(self.invoke(events[:2])[1], err)
        self.assertEqual(self.invoke(events[2:])[1], err)
        self.assertEqual(self.invoke(events[:2] + [{"Action": "fail", "Package": "example/agent"}])[1], err)

    def test_package_failure_keeps_timing_and_does_not_borrow_another_packages_tests(self):
        events = [
            {"Action": "fail", "Package": "example/b", "Test": "TestB", "Elapsed": 0.1},
            {"Action": "fail", "Package": "example/a", "Elapsed": 2.5},
            {"Action": "fail", "Package": "example/b", "Elapsed": 0.3},
        ]
        self.assertEqual(test_timing.parse_test_output("\n".join(map(json.dumps, events))), (
            {"example/a": 2.5, "example/b": 0.3}, ["example/a", "example/b (TestB)"],
        ))

    def test_fallback_ignores_unsafe_package_and_test_fields(self):
        _, err = self.invoke([{"Action": "fail", "Package": "bad\nPRIVATE", "Elapsed": 2}])
        self.assertIn("unknown package", err)
        _, err = self.invoke([{"Action": "fail", "Package": "example/agent", "Test": "TestX: PRIVATE"}])
        self.assertTrue(err.endswith(": example/agent\n"))

    def test_an_invalid_package_cannot_disappear_from_a_successful_run(self):
        events = [
            {"Action": "pass", "Package": "example/normal", "Elapsed": 2},
            {"Action": "pass", "Package": "bad\nPRIVATE", "Elapsed": 600},
        ]
        with self.assertRaisesRegex(ValueError, "invalid package name"):
            test_timing.parse_test_output("\n".join(map(json.dumps, events)))

    def test_success_counts_only_package_timings(self):
        out, err = self.invoke([
            {"Action": "pass", "Package": "example/p", "Test": "TestA/PRIVATE", "Elapsed": 1000},
            {"Action": "pass", "Package": "example/p", "Elapsed": 0.3},
        ], code=0)
        self.assertIn("PASS: test timing budgets for 1 packages", out)
        self.assertEqual(err, "")


class BudgetTests(unittest.TestCase):
    def test_override_and_default_budgets_are_applied(self):
        violations = test_timing.find_over_budget(
            {"example/auth": 20.01, "example/quick": 60, "example/slow": 60.01},
            60,
            {"example/auth": 20},
        )

        self.assertEqual(
            violations,
            [("example/auth", 20.01, 20), ("example/slow", 60.01, 60)],
        )

    def test_budget_file_is_validated(self):
        with TemporaryDirectory() as directory:
            path = Path(directory) / "budget.json"
            path.write_text('{"default_seconds": 60, "overrides": {"example/auth": 20}}', encoding="utf-8")

            self.assertEqual(
                test_timing.load_budget(path),
                (60.0, {"example/auth": 20.0}),
            )

            path.write_text('{"default_seconds": 0}', encoding="utf-8")
            with self.assertRaisesRegex(ValueError, "positive number"):
                test_timing.load_budget(path)


if __name__ == "__main__":
    unittest.main()
