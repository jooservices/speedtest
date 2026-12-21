"""The mutation check's own logic: where a failure's evidence lands, how a run is named, and which test
it refuses to run. None of these cases runs a Go test or writes inside the repository (JOOST-217 AC4):
the git lookup, the filesystem root and the subprocess are all injected.
"""
import importlib.util
import pathlib
import re
import subprocess
import tempfile
import unittest
from unittest import mock

ROOT = pathlib.Path(__file__).resolve().parents[2]
SCRIPT = ROOT / "scripts" / "mutation-check.py"


def load():
    """Import the script as a module. It is importable only because its entry point is guarded."""
    spec = importlib.util.spec_from_file_location("mutation_check", SCRIPT)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


class CompletedStub:
    def __init__(self, stdout="", stderr="", returncode=0):
        self.stdout, self.stderr, self.returncode = stdout, stderr, returncode


class EvidenceDirectoryTests(unittest.TestCase):
    def test_AC1_relative_git_common_directory_lands_beside_the_repository(self):
        module = load()
        with tempfile.TemporaryDirectory() as tmp:
            module.ROOT = pathlib.Path(tmp) / "checkout"
            module.ROOT.mkdir()
            with mock.patch.object(module.subprocess, "run", return_value=CompletedStub(stdout=".git\n")):
                self.assertEqual(module.evidence_dir(), module.ROOT / ".tmp")

    def test_AC1_absolute_git_common_directory_lands_beside_that_repository(self):
        module = load()
        with tempfile.TemporaryDirectory() as tmp:
            repository = pathlib.Path(tmp) / "speedtest"
            (repository / ".git").mkdir(parents=True)
            module.ROOT = pathlib.Path(tmp) / "aiflow-final-abc" / "checkout"
            module.ROOT.mkdir(parents=True)
            with mock.patch.object(module.subprocess, "run", return_value=CompletedStub(stdout=str(repository / ".git") + "\n")):
                self.assertEqual(module.evidence_dir(), repository / ".tmp")

    def test_AC1_a_failed_git_lookup_falls_back_to_the_checkout(self):
        module = load()
        with tempfile.TemporaryDirectory() as tmp:
            module.ROOT = pathlib.Path(tmp)
            for error in (subprocess.CalledProcessError(128, "git"), OSError("no git")):
                with mock.patch.object(module.subprocess, "run", side_effect=error):
                    self.assertEqual(module.evidence_dir(), module.ROOT / ".tmp")


class RunLabelTests(unittest.TestCase):
    def test_AC2_an_isolated_checkout_is_named_after_its_temporary_directory(self):
        module = load()
        module.ROOT = pathlib.Path("/tmp/aiflow-final-swcax43d/checkout")
        self.assertEqual(module.run_label(), "aiflow-final-swcax43d")

    def test_AC2_a_worktree_is_named_after_itself(self):
        module = load()
        module.ROOT = pathlib.Path("/home/someone/.worktrees/JOOST-217-example")
        self.assertEqual(module.run_label(), "JOOST-217-example")


class EvidenceWriteFailureTests(unittest.TestCase):
    def failing_run(self, module, tmp, *, unwritable):
        """One baseline run that fails, with the evidence directory pointed somewhere unwritable."""
        module.ROOT = pathlib.Path(tmp)
        output = "--- FAIL: TestSomething (1.00s)\n    thing_test.go:12: the measured reason\n"
        with mock.patch.object(module.subprocess, "run", return_value=CompletedStub(stdout=output, returncode=6)), \
             mock.patch.object(module, "evidence_dir", return_value=unwritable), \
             mock.patch.object(module, "perf_test", return_value="TestPerf"):
            with mock.patch("sys.stderr") as stderr:
                code = module.run("./internal/center/stats/...", show_failure=True)
        printed = "".join(str(call.args[0]) for call in stderr.write.call_args_list if call.args)
        return code, printed

    def test_AC3_a_write_failure_keeps_the_captured_output_and_claims_no_log_location(self):
        module = load()
        with tempfile.TemporaryDirectory() as tmp:
            blocked = pathlib.Path(tmp) / "blocked"
            blocked.write_text("not a directory")  # mkdir and write both fail against a file
            code, printed = self.failing_run(module, tmp, unwritable=blocked / "evidence")
            self.assertEqual(code, 6, "the test's own exit code must survive the failed write")
            self.assertIn("the measured reason", printed, "the captured failure output must stay visible")
            self.assertIn("could not write the baseline log", printed)
            self.assertNotIn("Baseline failure log:", printed, "no message may claim a log that was not written")

    def test_AC3_a_successful_write_reports_where_the_log_went(self):
        module = load()
        with tempfile.TemporaryDirectory() as tmp:
            target = pathlib.Path(tmp) / "evidence"
            code, printed = self.failing_run(module, tmp, unwritable=target)
            self.assertEqual(code, 6)
            self.assertIn("Baseline failure log:", printed)
            self.assertTrue(any(path.read_text().startswith("--- FAIL") for path in target.glob("*.log")))


class SkippedMeasurementTests(unittest.TestCase):
    def test_AC5_the_command_skips_the_measurement_named_by_the_makefile(self):
        module = load()
        declared = re.search(r"^PERF_TEST := (\S+)$", (ROOT / "Makefile").read_text(encoding="utf-8"), re.MULTILINE)
        self.assertIsNotNone(declared, "the Makefile must declare PERF_TEST")
        name = declared.group(1)
        self.assertEqual(module.perf_test(), name)
        command = module.command("./internal/center/stats/...")
        self.assertIn("-skip", command)
        self.assertEqual(command[command.index("-skip") + 1], f"^({name})$")
        self.assertEqual(command[-1], "./internal/center/stats/...")

    def test_only_the_two_timed_measurements_leave_the_mutation_run(self):
        module = load()
        declared = set(module.perf_test().split("|"))
        self.assertEqual(declared, {"TestStatisticsQueriesMeetLatencyTargetOnOneYearDataset", "TestAgentIngestionLoad1000PerMinuteIntegration"})
        for package in ("stats", "server"):
            command = module.command(f"./internal/center/{package}/...")
            pattern = re.compile(command[command.index("-skip") + 1])
            directory = ROOT / "internal" / "center" / package
            tests = {name for path in directory.glob("*_test.go")
                     for name in re.findall(r"^func (Test\w+)\(", path.read_text(encoding="utf-8"), re.MULTILINE)}
            self.assertEqual(len(tests & declared), 1)
            self.assertEqual({name for name in tests if pattern.search(name)}, tests & declared)
            self.assertFalse(any(pattern.search(name + "Control") for name in declared))

    def test_AC5_the_measurement_name_is_written_in_no_second_place(self):
        module = load()
        name = module.perf_test()
        places = []
        for path in [ROOT / "scripts" / "mutation-check.py", ROOT / "Makefile"]:
            if name in path.read_text(encoding="utf-8"):
                places.append(path.name)
        self.assertEqual(places, ["Makefile"], "only the Makefile may spell the measurement's name")

    def test_AC5_a_makefile_without_the_variable_is_refused(self):
        module = load()
        with tempfile.TemporaryDirectory() as tmp:
            module.ROOT = pathlib.Path(tmp)
            (module.ROOT / "Makefile").write_text("all:\n\techo nothing\n")
            with self.assertRaises(SystemExit) as refused:
                module.perf_test()
            self.assertIn("PERF_TEST", str(refused.exception))

    def test_AC5_a_malformed_list_is_refused_with_a_specific_message(self):
        module = load()
        for declaration in ("PERF_TEST := TestOnlyOne", "PERF_TEST := TestA|TestB|TestC", "PERF_TEST := Test A|TestB"):
            with tempfile.TemporaryDirectory() as tmp:
                module.ROOT = pathlib.Path(tmp)
                (module.ROOT / "Makefile").write_text(declaration + "\n")
                with self.assertRaises(SystemExit) as refused:
                    module.perf_test()
                message = str(refused.exception)
                self.assertIn("malformed", message)
                self.assertIn("PERF_TEST := TestA|TestB", message)
                self.assertIn(declaration.split(":= ")[1], message)

    def test_AC5_an_empty_or_wrongly_assigned_list_is_refused_without_reading_later_lines(self):
        module = load()
        for makefile, found in (("PERF_TEST :=\nall:\n\techo nothing\n", "''"), ("PERF_TEST:=   \n\nTestA|TestB\n", "''"), ("PERF_TEST = TestA|TestB\n", "'TestA|TestB'")):
            with tempfile.TemporaryDirectory() as tmp:
                module.ROOT = pathlib.Path(tmp)
                (module.ROOT / "Makefile").write_text(makefile)
                with self.assertRaises(SystemExit) as refused:
                    module.perf_test()
                message = str(refused.exception)
                self.assertIn("malformed", message)
                self.assertIn("PERF_TEST := TestA|TestB", message)
                self.assertIn(f"found {found},", message)


class NoSideEffectTests(unittest.TestCase):
    def test_AC4_importing_the_script_runs_no_go_test_and_writes_nothing(self):
        with mock.patch.object(subprocess, "run", side_effect=AssertionError("no process may be started on import")):
            module = load()
        self.assertTrue(callable(module.main), "the entry point stays available, it is only guarded")
        self.assertIn('if __name__ == "__main__":', SCRIPT.read_text(encoding="utf-8"))


if __name__ == "__main__":
    unittest.main()
