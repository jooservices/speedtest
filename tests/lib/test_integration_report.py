import json
import os
import re
import signal
import subprocess
import sys
import tempfile
import time
import unittest
from pathlib import Path


ROOT = Path(__file__).resolve().parents[2]
SCRIPT = ROOT / "scripts" / "integration-report.py"
HEADER = "=== integration report ==="
FOOTER = "=== end integration report ==="
GO_ARGS = ["test", "-race", "-p", "1", "-tags", "integration", "-count=1", "-skip", "^(TestPerf)$", "./..."]
SENTINEL = "SENTINEL-6f1d2c-secret"

# A fake `go`. It records its argv, replays a fixture event stream, and writes optional stderr.
# It can also block until it receives a signal.
FAKE_GO = '''import json
import os
import sys
import time

with open(os.environ["FAKE_GO_ARGV"], "w", encoding="utf-8") as handle:
    json.dump(sys.argv[1:], handle)
with open(os.environ["FAKE_GO_EVENTS"], "rb") as handle:
    sys.stdout.buffer.write(handle.read())
sys.stdout.flush()
sys.stderr.write(os.environ.get("FAKE_GO_STDERR", ""))
sys.stderr.flush()
if os.environ.get("FAKE_GO_READY"):
    open(os.environ["FAKE_GO_READY"], "w").close()
    time.sleep(60)
sys.exit(int(os.environ.get("FAKE_GO_EXIT", "0")))
'''


def event(action, package="", test="", **fields):
    record = {"Action": action}
    if package:
        record["Package"] = package
    if test:
        record["Test"] = test
    record.update(fields)
    return json.dumps(record) + "\n"


PASSING = "".join([
    event("start", "example.com/a"),
    event("run", "example.com/a", "TestParent"),
    event("run", "example.com/a", "TestParent/child"),
    event("pause", "example.com/a", "TestParent/child"),
    event("cont", "example.com/a", "TestParent/child"),
    event("output", "example.com/a", "TestParent/child", Output="=== RUN   TestParent/child\n"),
    event("pass", "example.com/a", "TestParent/child", Elapsed=0.01),
    event("pass", "example.com/a", "TestParent", Elapsed=0.02),
    event("skip", "example.com/a", "TestOptional"),
    event("output", "example.com/a", Output="ok  \texample.com/a\t(cached)\n"),
    event("pass", "example.com/a", Elapsed=0.1),
    event("start", "example.com/empty"),
    event("output", "example.com/empty", Output="?   \texample.com/empty\t[no test files]\n"),
    event("skip", "example.com/empty", Elapsed=0),
])

FAILING = "".join([
    event("start", "example.com/a"),
    event("run", "example.com/a", "TestBroken"),
    event("fail", "example.com/a", "TestBroken"),
    event("run", "example.com/a", "TestFine"),
    event("pass", "example.com/a", "TestFine"),
    event("fail", "example.com/a"),
])


class IntegrationReportTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.dir = Path(tmp.name)
        self.go = self.dir / "go"
        self.go.write_text(f"#!{sys.executable}\n" + FAKE_GO, encoding="utf-8")
        self.go.chmod(0o755)

    def env(self, events, exit_code=0, **extra):
        path = self.dir / "events.jsonl"
        path.write_text(events, encoding="utf-8")
        env = dict(os.environ, FAKE_GO_EVENTS=str(path), FAKE_GO_ARGV=str(self.dir / "argv.json"),
                   FAKE_GO_EXIT=str(exit_code))
        env.update(extra)
        return env

    def command(self, args=GO_ARGS):
        return [sys.executable, str(SCRIPT), str(self.go), *args]

    def run_report(self, events, exit_code=0, **extra):
        done = subprocess.run(self.command(), env=self.env(events, exit_code, **extra),
                              capture_output=True, timeout=120)
        return done.returncode, done.stdout.decode("utf-8"), done.stderr.decode("utf-8")

    def summary(self, stdout):
        self.assertTrue(stdout.endswith(FOOTER + "\n"), "the summary must end the log")
        return stdout[stdout.rindex(HEADER):]

    def assert_private(self, out, err, *raw):
        for stream in (out, err):
            for text in raw:
                self.assertNotIn(text, stream)

    def test_pass_preserves_argv_adds_only_json_and_reports_totals(self):
        code, out, err = self.run_report(PASSING)
        self.assertEqual(code, 0)
        argv = json.loads((self.dir / "argv.json").read_text(encoding="utf-8"))
        self.assertEqual(argv, GO_ARGS[:1] + ["-json"] + GO_ARGS[1:])
        summary = self.summary(out)
        self.assertIn("packages: 1 passed, 0 failed, 1 skipped", summary)
        self.assertIn("tests: 2 passed, 0 failed, 1 skipped", summary)
        self.assertIn("omitted: 0", summary)
        self.assertIn("result: PASS (exit 0)", summary)
        self.assert_private(out, err, "=== RUN   TestParent/child", "(cached)", "[no test files]")

    def test_child_exit_status_is_preserved(self):
        code, out, _ = self.run_report(PASSING, exit_code=3)
        self.assertEqual(code, 3)
        self.assertIn("result: FAIL (exit 3)", self.summary(out))

    def test_refuses_commands_other_than_go_test(self):
        done = subprocess.run(self.command(["vet", "./..."]), capture_output=True, timeout=60)
        self.assertEqual(done.returncode, 2)
        self.assertFalse((self.dir / "argv.json").exists())

    def test_failure_then_later_pass_keeps_failure_and_next_run_is_clean(self):
        code, out, _ = self.run_report(FAILING, exit_code=1)
        self.assertEqual(code, 1)
        summary = self.summary(out)
        self.assertIn("fail example.com/a TestBroken", summary)
        self.assertIn("fail example.com/a (package)", summary)
        self.assertIn("tests: 1 passed, 1 failed, 0 skipped", summary)
        self.assertIn("result: FAIL (exit 1)", summary)
        code, out, _ = self.run_report(PASSING)
        self.assertEqual(code, 0)
        self.assertNotIn("TestBroken", out)

    def test_malformed_or_truncated_stream_fails_closed(self):
        cases = {
            "garbage": PASSING + "not json\n",
            "wrong type": PASSING + json.dumps({"Action": "pass", "Test": 7}) + "\n",
            "unfinished package": PASSING + event("start", "example.com/late") + event("run", "example.com/late", "TestCut"),
            "cut line": PASSING + event("pass", "example.com/x")[:-5],
            "control bytes": PASSING + "\x00\x1b[31m" + SENTINEL + "\n",
        }
        for name, events in cases.items():
            with self.subTest(name):
                code, out, err = self.run_report(events)
                self.assertEqual(code, 1)
                self.assert_private(out, err, "not json", SENTINEL, "\x1b", "\x00")
                self.assertIn("result: FAIL: malformed or truncated event stream (exit 1)", self.summary(out))

    def test_interruption_is_forwarded_and_propagated(self):
        ready = self.dir / "ready"
        events = event("start", "example.com/a") + event("run", "example.com/a", "TestSlow")
        child = subprocess.Popen(self.command(), env=self.env(events, FAKE_GO_READY=str(ready)),
                                 stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        deadline = time.monotonic() + 30
        while not ready.exists() and time.monotonic() < deadline:
            time.sleep(0.05)
        child.send_signal(signal.SIGTERM)
        out, _ = child.communicate(timeout=30)
        self.assertEqual(child.returncode, 128 + signal.SIGTERM)
        summary = self.summary(out.decode("utf-8"))
        self.assertIn("result: INTERRUPTED", summary)
        self.assertIn("unfinished packages: 1", summary)

    def test_race_is_decisive_and_raw_output_stays_out_of_summary(self):
        events = "".join([
            event("start", "example.com/a"),
            event("run", "example.com/a", "TestRace"),
            event("output", "example.com/a", "TestRace", Output="==================\n"),
            event("output", "example.com/a", "TestRace", Output="WARNING: DATA RACE\n"),
            event("output", "example.com/a", "TestRace", Output="Write by goroutine 7: " + SENTINEL + "\n"),
            event("output", "example.com/a", "TestRace", Output="    testing.go:1490: race detected during execution of test\n"),
            event("fail", "example.com/a", "TestRace"),
            event("fail", "example.com/a"),
        ])
        code, out, err = self.run_report(events, exit_code=1)
        self.assertEqual(code, 1)
        summary = self.summary(out)
        self.assertIn("race example.com/a TestRace", summary)
        self.assertLess(summary.index("race example.com/a TestRace"), summary.index("fail example.com/a TestRace"))
        self.assertNotIn("DATA RACE", summary)
        self.assertNotIn(SENTINEL, summary)
        self.assert_private(out, err, SENTINEL, "DATA RACE", "==================", "testing.go:1490")

    def test_build_only_failure_is_decisive(self):
        target = "example.com/b [example.com/b.test]"
        events = "".join([
            event("build-output", ImportPath=target, Output="# example.com/b\n"),
            event("build-output", ImportPath=target, Output="b.go:3:1: syntax error " + SENTINEL + "\n"),
            event("build-fail", ImportPath=target),
            event("start", "example.com/b"),
            event("output", "example.com/b", Output="FAIL\texample.com/b [build failed]\n"),
            event("fail", "example.com/b", FailedBuild=target),
        ])
        code, out, err = self.run_report(events, exit_code=1)
        self.assertEqual(code, 1)
        summary = self.summary(out)
        self.assertRegex(summary, re.compile(r"^build-fail example\.com/b$", re.M))
        self.assertIn("packages: 0 passed, 1 failed, 0 skipped", summary)
        self.assertIn("result: FAIL (exit 1)", summary)
        self.assert_private(out, err, SENTINEL, "syntax error", "[build failed]", "example.com/b.test")

    def test_build_failure_drops_user_controlled_import_path_suffix(self):
        target = "example.com/c [" + SENTINEL + "]\nbuild-fail example.com/injected"
        events = "".join([
            event("build-output", ImportPath=target, Output="# example.com/c\n"),
            event("build-fail", ImportPath=target),
            event("start", "example.com/c"),
            event("output", "example.com/c", Output="FAIL\texample.com/c [build failed]\n"),
            event("fail", "example.com/c", FailedBuild=target),
        ])
        code, out, err = self.run_report(events, exit_code=1)
        self.assertEqual(code, 1)
        summary = self.summary(out)
        self.assertRegex(summary, re.compile(r"^build-fail example\.com/c$", re.M))
        self.assertIn("packages: 0 passed, 1 failed, 0 skipped", summary)
        self.assertIn("result: FAIL (exit 1)", summary)
        self.assert_private(out, err, SENTINEL, "example.com/injected", "[build failed]")

    def test_failures_survive_huge_output_and_http_records_in_last_16000_bytes(self):
        noise = "x" * 199 + "\n"
        http = 'level=INFO msg="http request" method=GET path=/api/v1/results status=200 duration_ms=3\n'
        parts = [event("start", "example.com/a"), event("run", "example.com/a", "TestEarly"),
                 event("fail", "example.com/a", "TestEarly"), event("run", "example.com/a", "TestNoisy")]
        parts += [event("output", "example.com/a", "TestNoisy", Output=noise)] * 2100
        parts += [event("output", "example.com/a", "TestNoisy", Output=http)] * 80
        parts += [event("pass", "example.com/a", "TestNoisy"), event("fail", "example.com/a")]
        code, out, err = self.run_report("".join(parts), exit_code=1)
        self.assertEqual(code, 1)
        fed = (self.dir / "events.jsonl").read_bytes()
        self.assertGreater(len(fed), 400000)
        self.assertGreaterEqual(fed.count(b"http request"), 79)
        self.assertLess(len(out.encode("utf-8")), 16000)
        self.assertLess(len(err.encode("utf-8")), 16000)
        summary = self.summary(out)
        self.assertIn("fail example.com/a TestEarly", summary)
        self.assertIn("tests: 1 passed, 1 failed, 0 skipped", summary)
        self.assertIn("result: FAIL (exit 1)", summary)
        self.assert_private(out, err, "http request", "x" * 199)

    def test_many_failures_are_bounded_with_explicit_omitted_count(self):
        count = 5000
        parts = [event("start", "example.com/a")]
        parts += [event("fail", "example.com/a", f"TestCase{index:05d}") for index in range(count)]
        parts.append(event("fail", "example.com/a"))
        code, out, _ = self.run_report("".join(parts), exit_code=1)
        self.assertEqual(code, 1)
        summary = self.summary(out)
        self.assertLessEqual(len(summary.encode("utf-8")), 8192)
        shown = summary.count("\nfail ")
        omitted = int(re.search(r"^omitted: (\d+)$", summary, re.M).group(1))
        self.assertGreater(shown, 0)
        self.assertGreater(omitted, 0)
        self.assertEqual(shown + omitted, count + 1)
        self.assertIn("tests: 0 passed, 5000 failed, 0 skipped", summary)

    def test_sentinel_and_unsafe_identifiers_never_reach_the_summary(self):
        name = "TestLeak/\x1b[31mtoken=$SECRET\n" + "y" * 400
        events = "".join([
            event("start", "example.com/a"),
            event("output", "example.com/a", name, Output=SENTINEL + "\n"),
            event("fail", "example.com/a", name),
            event("fail", "example.com/a"),
        ])
        code, out, err = self.run_report(events, exit_code=1, FAKE_GO_STDERR=SENTINEL + "\n")
        self.assertEqual(code, 1)
        self.assert_private(out, err, SENTINEL)
        summary = self.summary(out)
        self.assertNotIn(SENTINEL, summary)
        self.assertNotIn("\x1b", summary)
        self.assertNotIn("$SECRET", summary)
        line = next(line for line in summary.splitlines() if line.startswith("fail example.com/a TestLeak"))
        self.assertLessEqual(len(line), 200)

    def test_invalid_streams_fail_even_when_child_succeeds(self):
        cases = {
            "empty stream": "",
            "pass without package": PASSING + json.dumps({"Action": "pass", "Test": "TestOrphan"}) + "\n",
            "unknown action without package": PASSING + event("bogus"),
        }
        for name, events in cases.items():
            with self.subTest(name):
                code, out, _ = self.run_report(events)
                self.assertNotEqual(code, 0)
                self.assertNotIn("result: PASS", out)

    def test_benign_race_marker_in_passing_test_is_success(self):
        events = "".join([
            event("start", "example.com/a"),
            event("run", "example.com/a", "TestQuoted"),
            event("output", "example.com/a", "TestQuoted", Output="WARNING: DATA RACE\n"),
            event("output", "example.com/a", "TestQuoted", Output=SENTINEL + "\n"),
            event("pass", "example.com/a", "TestQuoted", Elapsed=0.01),
            event("pass", "example.com/a", Elapsed=0.1),
        ])
        code, out, err = self.run_report(events)
        self.assertEqual(code, 0)
        summary = self.summary(out)
        self.assertIn("tests: 1 passed, 0 failed, 0 skipped", summary)
        self.assertIn("result: PASS (exit 0)", summary)
        self.assertNotIn("race example.com/a", summary)
        self.assert_private(out, err, SENTINEL, "DATA RACE")

    def test_race_reported_under_other_parallel_test_blames_failing_test(self):
        events = "".join([
            event("start", "example.com/a"),
            event("run", "example.com/a", "TestA"),
            event("output", "example.com/a", "TestA", Output="=== RUN   TestA\n"),
            event("output", "example.com/a", "TestA", Output="=== PAUSE TestA\n"),
            event("pause", "example.com/a", "TestA"),
            event("run", "example.com/a", "TestB"),
            event("output", "example.com/a", "TestB", Output="=== RUN   TestB\n"),
            event("output", "example.com/a", "TestB", Output="=== PAUSE TestB\n"),
            event("pause", "example.com/a", "TestB"),
            event("cont", "example.com/a", "TestA"),
            event("cont", "example.com/a", "TestB"),
            event("output", "example.com/a", "TestB", Output="==================\n"),
            event("output", "example.com/a", "TestB", Output="WARNING: DATA RACE\n"),
            event("output", "example.com/a", "TestB", Output="Read at 0x00c by goroutine 8: " + SENTINEL + "\n"),
            event("output", "example.com/a", "TestB", Output="--- PASS: TestB (0.00s)\n"),
            event("pass", "example.com/a", "TestB"),
            event("output", "example.com/a", "TestA", Output="    testing.go:1490: race detected during execution of test\n"),
            event("output", "example.com/a", "TestA", Output="--- FAIL: TestA (0.00s)\n"),
            event("fail", "example.com/a", "TestA"),
            event("output", "example.com/a", Output="FAIL\n"),
            event("fail", "example.com/a"),
            event("start", "example.com/c"),
            event("run", "example.com/c", "TestC"),
            event("pass", "example.com/c", "TestC"),
            event("pass", "example.com/c"),
        ])
        code, out, err = self.run_report(events, exit_code=1)
        self.assertEqual(code, 1)
        summary = self.summary(out)
        self.assertIn("race example.com/a TestA", summary)
        self.assertLess(summary.index("race example.com/a TestA"), summary.index("fail example.com/a TestA"))
        self.assertNotIn("race example.com/a TestB", summary)
        self.assertNotIn("race example.com/a (package)", summary)
        self.assertNotIn("race example.com/c", summary)
        self.assertIn("tests: 2 passed, 1 failed, 0 skipped", summary)
        self.assert_private(out, err, SENTINEL, "DATA RACE", "testing.go:1490")

    def test_unattributed_race_falls_back_to_failing_package_only(self):
        events = "".join([
            event("start", "example.com/a"),
            event("run", "example.com/a", "TestB"),
            event("output", "example.com/a", "TestB", Output="WARNING: DATA RACE\n"),
            event("output", "example.com/a", "TestB", Output=SENTINEL + "\n"),
            event("pass", "example.com/a", "TestB"),
            event("run", "example.com/a", "TestC"),
            event("output", "example.com/a", "TestC", Output="    c_test.go:9: boom\n"),
            event("fail", "example.com/a", "TestC"),
            event("fail", "example.com/a"),
            event("start", "example.com/e"),
            event("run", "example.com/e", "TestE"),
            event("output", "example.com/e", "TestE", Output="log: WARNING: DATA RACE quoted\n"),
            event("fail", "example.com/e", "TestE"),
            event("fail", "example.com/e"),
            event("start", "example.com/d"),
            event("output", "example.com/d", Output="WARNING: DATA RACE\n"),
            event("pass", "example.com/d"),
        ])
        code, out, err = self.run_report(events, exit_code=1)
        self.assertEqual(code, 1)
        summary = self.summary(out)
        self.assertEqual(summary.count("race example.com/a (package)"), 1)
        self.assertNotIn("race example.com/a TestB", summary)
        self.assertNotIn("race example.com/a TestC", summary)
        self.assertNotIn("race example.com/e", summary)
        self.assertNotIn("race example.com/d", summary)
        self.assert_private(out, err, SENTINEL, "DATA RACE")

    def test_setup_failed_substring_in_passing_package_is_success(self):
        events = "".join([
            event("start", "example.com/a"),
            event("output", "example.com/a", Output="cache [setup failed] retrying\n"),
            event("output", "example.com/a", Output="FAIL\texample.com/other [build failed]\n"),
            event("pass", "example.com/a", Elapsed=0.1),
        ])
        code, out, err = self.run_report(events)
        self.assertEqual(code, 0)
        summary = self.summary(out)
        self.assertIn("result: PASS (exit 0)", summary)
        self.assertNotIn("build-fail", summary)

    def test_exact_setup_failed_line_is_decisive(self):
        events = "".join([
            event("start", "example.com/s"),
            event("output", "example.com/s", Output="# example.com/s " + SENTINEL + "\n"),
            event("output", "example.com/s", Output="FAIL\texample.com/s [setup failed]\n"),
            event("fail", "example.com/s"),
        ])
        code, out, err = self.run_report(events, exit_code=1)
        self.assertEqual(code, 1)
        summary = self.summary(out)
        self.assertRegex(summary, re.compile(r"^build-fail example\.com/s$", re.M))
        self.assertEqual(summary.count("build-fail example.com/s"), 1)
        self.assertIn("result: FAIL (exit 1)", summary)
        self.assert_private(out, err, SENTINEL, "[setup failed]")

    def test_nested_failed_subtests_redact_labels_keep_root_and_counts(self):
        root = "TestNested"
        first = root + "/" + SENTINEL
        middle = root + "/case_" + SENTINEL
        deep = middle + "/deep"
        events = "".join([
            event("start", "example.com/a"),
            event("run", "example.com/a", root),
            event("run", "example.com/a", first),
            event("output", "example.com/a", first, Output=SENTINEL + "\n"),
            event("fail", "example.com/a", first),
            event("run", "example.com/a", middle),
            event("run", "example.com/a", deep),
            event("output", "example.com/a", deep, Output=SENTINEL + "\n"),
            event("fail", "example.com/a", deep),
            event("fail", "example.com/a", middle),
            event("run", "example.com/a", root + "/ok"),
            event("pass", "example.com/a", root + "/ok"),
            event("fail", "example.com/a", root),
            event("fail", "example.com/a"),
        ])
        code, out, err = self.run_report(events, exit_code=1)
        self.assertEqual(code, 1)
        summary = self.summary(out)
        self.assertIn("fail example.com/a " + root, summary)
        self.assertIn("packages: 0 passed, 1 failed, 0 skipped", summary)
        self.assertIn("tests: 1 passed, 4 failed, 0 skipped", summary)
        self.assertIn("result: FAIL (exit 1)", summary)
        self.assert_private(out, err, SENTINEL, "case_", "/deep")


if __name__ == "__main__":
    unittest.main()
