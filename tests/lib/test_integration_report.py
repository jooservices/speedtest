import io
import json
import os
import re
import runpy
import signal
import subprocess
import sys
import tempfile
import time
import unittest
from unittest import mock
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


# A fake `go` for the cap abort. It starts a descendant that would write a sentinel file after a
# short delay, waits until that descendant runs, then floods geo events beyond the test's tiny cap.
FLOOD_GO = '''import json
import os
import subprocess
import sys
import time

CHILD = (
    "import os,time\\n"
    "open(os.environ['FAKE_GO_READY'], 'w').close()\\n"
    "time.sleep(1.5)\\n"
    "open(os.environ['FAKE_GO_SENTINEL'], 'w').close()\\n"
)
subprocess.Popen([sys.executable, "-c", CHILD], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
while not os.path.exists(os.environ["FAKE_GO_READY"]):
    time.sleep(0.02)
package = "github.com/jooservices/speedtest/internal/center/geo"
for index in range(200):
    line = {"Action": "output", "Package": package, "Test": "TestGeo", "Output": "%s %d\\n" % ("SENTINEL-6f1d2c-secret", index)}
    sys.stdout.write(json.dumps(line) + "\\n")
    sys.stdout.flush()
time.sleep(60)
'''


# A fake `go` for capture failures and cancellation. It starts a delayed descendant in the owned
# group (optionally ignoring SIGTERM, optionally keeping stdout), waits for it, emits one geo event,
# then stays alive until it is stopped.
HOLD_GO = '''import json
import os
import subprocess
import sys
import time

CHILD = (
    "import os,signal,time\\n"
    "if os.environ.get('FAKE_GO_IGNORE_TERM'): signal.signal(signal.SIGTERM, signal.SIG_IGN)\\n"
    "open(os.environ['FAKE_GO_READY'], 'w').close()\\n"
    "time.sleep(1.5)\\n"
    "open(os.environ['FAKE_GO_SENTINEL'], 'w').close()\\n"
)
keep = None if os.environ.get("FAKE_GO_HOLD_STDOUT") else subprocess.DEVNULL
subprocess.Popen([sys.executable, "-c", CHILD], stdout=keep, stderr=subprocess.DEVNULL)
while not os.path.exists(os.environ["FAKE_GO_READY"]):
    time.sleep(0.02)
if os.environ.get("FAKE_GO_IGNORE_TERM"):
    import signal
    signal.signal(signal.SIGTERM, signal.SIG_IGN)
package = "github.com/jooservices/speedtest/internal/center/geo"
sys.stdout.write(json.dumps({"Action": "output", "Package": package, "Test": "TestGeo",
                             "Output": "SENTINEL-6f1d2c-secret\\n"}) + "\\n")
sys.stdout.flush()
if os.environ.get("FAKE_GO_EXIT_NOW"):
    sys.exit(0)
time.sleep(60)
'''

# Runs main() in-process with an injected failing sink or an injected signal right after Popen.
HARNESS = '''import errno, os, runpy, signal, subprocess, sys

module = runpy.run_path(sys.argv[1])
mode = os.environ["HARNESS_MODE"]
real_fdopen = os.fdopen


class Sink:
    def __init__(self, inner):
        self.inner = inner

    def write(self, data):
        if mode == "short":
            return self.inner.write(data[:-1]) if data[:-1] else 0
        if mode == "noprogress":
            return 0
        if mode == "enospc":
            raise OSError(errno.ENOSPC, "no space left at /private/secret")
        return self.inner.write(data)

    def close(self):
        self.inner.close()
        if mode in ("eio", "eio-cap", "feedsig", "feedsig-eio"):
            raise OSError(errno.EIO, "close failed at /private/secret")


if mode in ("short", "noprogress", "enospc", "eio", "eio-cap", "feedsig", "feedsig-eio"):
    os.fdopen = lambda fd, *a, **k: Sink(real_fdopen(fd, *a, **k))
if mode in ("eio-cap", "feedsig", "feedsig-eio"):
    module["main"].__globals__["GEO_RAW_LIMIT"] = 1
if mode in ("feedsig", "feedsig-eio"):
    # SIGTERM lands right after the geo event is parsed and before the cap check.
    real_feed = module["Report"].feed

    def feed(self, raw):
        event = real_feed(self, raw)
        if event is not None and event.get("Package", "").endswith("/geo"):
            os.kill(os.getpid(), signal.SIGTERM)
        return event

    module["Report"].feed = feed
if mode == "startup":
    real_popen = subprocess.Popen

    def popen(*a, **k):
        child = real_popen(*a, **k)
        os.kill(os.getpid(), signal.SIGTERM)
        return child

    subprocess.Popen = popen
sys.exit(module["main"](sys.argv[2:]))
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


PHASE_PACKAGE = "github.com/jooservices/speedtest/cmd/center"
PHASE_TEST = "TestAC2ConfiguredSignInAfterFirstReadinessIntegration"
PHASES = ("seed", "readiness", "bootstrap", "default-rejection", "configured-signin", "shutdown",
          "shutdown-timeout", "shutdown-error", "output-check", "cleanup")


def phase_line(phase, line=42):
    return f"    staging_seed_integration_test.go:{line}: integration-phase failed={phase}\n"


def phase_entry(phase):
    return f"{phase} {PHASE_PACKAGE} {PHASE_TEST}"


def attempt(test, outputs=(), result="fail", package=PHASE_PACKAGE):
    """One run of one test: its run event, its output lines and its result."""
    parts = [event("run", package, test)] + [event("output", package, test, Output=text) for text in outputs]
    return "".join(parts + [event(result, package, test)])


def phase_stream(*attempts, package=PHASE_PACKAGE, result="fail"):
    return event("start", package) + "".join(attempts) + event(result, package)


IPWATCH_PACKAGE = "github.com/jooservices/speedtest/internal/center/ipwatch"
IPWATCH_TEST = "TestAC1NeverSeenAddressLockIsNotHeldDuringLookupIntegration"
IPWATCH_PHASES = ("open-transaction", "node-lock-unavailable", "waiter-missing")


def watch_line(label, line=77):
    return f"    outside_tx_integration_test.go:{line}: ipwatch-phase failed={label}\n"


def watch_entry(label):
    return f"{label} {IPWATCH_PACKAGE} {IPWATCH_TEST}"


def watch_attempt(outputs=(), result="fail", test=IPWATCH_TEST, package=IPWATCH_PACKAGE):
    return attempt(test, outputs, result, package)


def watch_stream(*attempts, package=IPWATCH_PACKAGE):
    return phase_stream(*attempts, package=package)


class IntegrationReportTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory(dir="/tmp")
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
        # A full gate can opt into private geo capture. Unit cases must not
        # share that path across subprocesses unless a case sets it itself.
        env.pop("SPEEDTEST_GEO_TEST_JSON_PATH", None)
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

    def test_explicit_geo_capture_is_private_filtered_and_not_echoed(self):
        package = "github.com/jooservices/speedtest/internal/center/geo/budget"
        capture = self.dir / "speedtest-geo-capture.jsonl"
        stream = "".join([
            event("start", package),
            event("run", package, "TestGeo"),
            event("output", package, "TestGeo", Output=SENTINEL + "\n"),
            event("fail", package, "TestGeo"),
            event("fail", package),
            event("start", "example.com/unrelated"),
            event("output", "example.com/unrelated", Output="unrelated-private-output\n"),
            event("pass", "example.com/unrelated"),
        ])
        code, out, err = self.run_report(stream, exit_code=1, SPEEDTEST_GEO_TEST_JSON_PATH=str(capture))
        self.assertEqual(code, 1)
        self.assertEqual(capture.stat().st_mode & 0o777, 0o600)
        raw = capture.read_text(encoding="utf-8")
        self.assertIn(SENTINEL, raw)
        self.assertNotIn("unrelated-private-output", raw)
        self.assert_private(out, err, SENTINEL, "unrelated-private-output")

    def test_geo_capture_rejects_unsafe_or_existing_path_before_launch(self):
        bad = self.dir / "raw.jsonl"
        code, _, _ = self.run_report(PASSING, SPEEDTEST_GEO_TEST_JSON_PATH=str(bad))
        self.assertEqual(code, 2)
        self.assertFalse(bad.exists())
        existing = self.dir / "speedtest-geo-existing.jsonl"
        existing.write_text("must stay intact", encoding="utf-8")
        code, _, _ = self.run_report(PASSING, SPEEDTEST_GEO_TEST_JSON_PATH=str(existing))
        self.assertEqual(code, 2)
        self.assertEqual(existing.read_text(encoding="utf-8"), "must stay intact")

    def test_inherited_geo_capture_path_does_not_leak_into_unit_cases(self):
        inherited = self.dir / "speedtest-geo-inherited.jsonl"
        with mock.patch.dict(os.environ, SPEEDTEST_GEO_TEST_JSON_PATH=str(inherited)):
            code, out, _ = self.run_report(PASSING)
        self.assertEqual(code, 0)
        self.assertIn("result: PASS (exit 0)", out)
        self.assertFalse(inherited.exists())

    def test_geo_capture_size_limit_stops_before_writing_oversized_event(self):
        module = runpy.run_path(str(SCRIPT))
        first = event("start", "github.com/jooservices/speedtest/internal/center/geo").encode()
        second = event("output", "github.com/jooservices/speedtest/internal/center/geo",
                       "TestGeo", Output=SENTINEL + "\n").encode()
        module["supervise"].__globals__["GEO_RAW_LIMIT"] = len(first)
        child = type("Child", (), {"stdout": io.BytesIO(first + second)})()
        capture = io.BytesIO()
        with self.assertRaises(module["CaptureLimitExceeded"]):
            module["supervise"](child, module["Report"](), capture)
        self.assertEqual(capture.getvalue(), first)

    def test_geo_capture_cap_abort_reports_constant_message_and_stops_owned_tree(self):
        # The fake go starts a delayed descendant in its own process tree, then floods geo events.
        go = self.dir / "go-flood"
        go.write_text(f"#!{sys.executable}\n" + FLOOD_GO, encoding="utf-8")
        go.chmod(0o755)
        capture = self.dir / "speedtest-geo-cap.jsonl"
        sentinel = self.dir / "descendant-ran"
        ready = self.dir / "descendant-ready"
        script = (
            "import runpy,sys\n"
            "module = runpy.run_path(sys.argv[1])\n"
            "module['main'].__globals__['GEO_RAW_LIMIT'] = 2048\n"
            "sys.exit(module['main'](sys.argv[2:]))\n")
        env = self.env("", FAKE_GO_SENTINEL=str(sentinel), FAKE_GO_READY=str(ready),
                       SPEEDTEST_GEO_TEST_JSON_PATH=str(capture))
        done = subprocess.run([sys.executable, "-c", script, str(SCRIPT), str(go), *GO_ARGS],
                              env=env, capture_output=True, timeout=60)
        out, err = done.stdout.decode("utf-8"), done.stderr.decode("utf-8")
        self.assertEqual(done.returncode, 127)
        self.assertEqual(err, "integration-report: private geo capture exceeded its 16 MiB limit\n")
        self.assertEqual(out, "")
        self.assert_private(out, err, SENTINEL, str(go), str(self.dir), "None")
        self.assertTrue(ready.exists(), "the descendant must have started before the cap")
        self.assertEqual(capture.stat().st_mode & 0o777, 0o600)
        self.assertLessEqual(capture.stat().st_size, 2048)
        self.assertIn(SENTINEL, capture.read_text(encoding="utf-8"))
        time.sleep(2.5)  # longer than the descendant's delay
        self.assertFalse(sentinel.exists(), "the owned descendant survived the reporter")

    def hold(self, mode, popen_kwargs=None, **extra):
        """Start the reporter under the harness with a capture path and a fake go that holds a descendant."""
        go = self.dir / "go-hold"
        go.write_text(f"#!{sys.executable}\n" + HOLD_GO, encoding="utf-8")
        go.chmod(0o755)
        harness = self.dir / "harness.py"
        harness.write_text(HARNESS, encoding="utf-8")
        self.capture = self.dir / "speedtest-geo-hold.jsonl"
        self.sentinel = self.dir / "descendant-ran"
        self.ready = self.dir / "descendant-ready"
        env = self.env("", FAKE_GO_SENTINEL=str(self.sentinel), FAKE_GO_READY=str(self.ready),
                       SPEEDTEST_GEO_TEST_JSON_PATH=str(self.capture), HARNESS_MODE=mode, **extra)
        return subprocess.Popen([sys.executable, str(harness), str(SCRIPT), str(go), *GO_ARGS], env=env,
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE, **(popen_kwargs or {}))

    def assert_descendant_stopped(self, started=True):
        # A startup interruption may end the tree before the descendant has run at all.
        self.assertTrue(self.ready.exists() or not started, "the descendant must have started")
        time.sleep(2.2)  # longer than the descendant's delay
        self.assertFalse(self.sentinel.exists(), "the owned descendant survived the reporter")

    def test_capture_sink_failures_report_constant_message_and_stop_owned_tree(self):
        for mode in ("short", "noprogress", "enospc", "eio"):
            with self.subTest(mode):
                for name in ("descendant-ran", "descendant-ready"):
                    (self.dir / name).unlink(missing_ok=True)
                (self.dir / "speedtest-geo-hold.jsonl").unlink(missing_ok=True)
                run = self.hold(mode, FAKE_GO_EXIT_NOW="1" if mode == "eio" else "")
                out, err = run.communicate(timeout=60)
                self.assertEqual(run.returncode, 127)
                self.assertEqual(err.decode(), "integration-report: private geo capture I/O failed\n")
                self.assertEqual(out, b"")
                self.assertNotIn(b"/private/secret", err)
                self.assertNotIn(SENTINEL.encode(), out + err)
                self.assertEqual(self.capture.stat().st_mode & 0o777, 0o600)
                self.assert_descendant_stopped()

    def test_capture_close_failure_never_replaces_cap_diagnostic(self):
        run = self.hold("eio-cap")
        out, err = run.communicate(timeout=60)
        self.assertEqual(run.returncode, 127)
        self.assertEqual(err.decode(), "integration-report: private geo capture exceeded its 16 MiB limit\n")
        self.assertEqual(out, b"")
        self.assert_descendant_stopped()

    def test_capture_close_failure_never_replaces_interrupted_result(self):
        run = self.hold("eio")
        deadline = time.monotonic() + 30
        while not self.capture.exists() or not self.capture.stat().st_size:
            self.assertLess(time.monotonic(), deadline)
            time.sleep(0.02)
        run.send_signal(signal.SIGINT)
        out, err = run.communicate(timeout=30)
        self.assertEqual(run.returncode, 130)
        self.assertIn("result: INTERRUPTED (signal 2) (exit 130)", self.summary(out.decode()))
        self.assertEqual(err, b"")
        self.assert_descendant_stopped()

    def test_signal_during_startup_stops_owned_tree_and_keeps_143(self):
        run = self.hold("startup", FAKE_GO_IGNORE_TERM="1")
        out, err = run.communicate(timeout=30)
        self.assertEqual(run.returncode, 128 + signal.SIGTERM)
        self.assertIn("result: INTERRUPTED (signal 15) (exit 143)", self.summary(out.decode()))
        self.assertEqual(err, b"")
        self.assert_descendant_stopped(started=False)

    def test_signal_after_parse_before_cap_check_keeps_interrupted_result(self):
        for mode in ("feedsig", "feedsig-eio"):
            with self.subTest(mode):
                for name in ("descendant-ran", "descendant-ready", "speedtest-geo-hold.jsonl"):
                    (self.dir / name).unlink(missing_ok=True)
                run = self.hold(mode)
                out, err = run.communicate(timeout=60)
                self.assertEqual(run.returncode, 128 + signal.SIGTERM)
                self.assertIn("result: INTERRUPTED (signal 15) (exit 143)", self.summary(out.decode()))
                self.assertEqual(err, b"")
                self.assertEqual(self.capture.read_bytes(), b"", "no capture byte after the signal")
                self.assert_descendant_stopped()

    def test_default_mode_registers_handlers_only_in_supervise(self):
        module = runpy.run_path(str(SCRIPT))
        seen = []
        real = signal.signal
        main = module["main"]

        def spy(sig, handler):
            seen.append(sig)
            return real(sig, handler)

        with mock.patch.object(signal, "signal", spy), \
                mock.patch.object(module["subprocess"], "Popen", side_effect=lambda *a, **k: seen.append("popen") or (_ for _ in ()).throw(FileNotFoundError(2, "x"))):
            with mock.patch.dict(os.environ, {}, clear=False):
                os.environ.pop("SPEEDTEST_GEO_TEST_JSON_PATH", None)
                self.assertEqual(main(["go", "test"]), 127)
        self.assertEqual(seen, ["popen"], "no handler before spawn without capture")

    def test_term_ignoring_descendant_holding_stdout_is_stopped_within_runner_grace(self):
        run = self.hold("plain", {"start_new_session": True}, FAKE_GO_IGNORE_TERM="1", FAKE_GO_HOLD_STDOUT="1")
        deadline = time.monotonic() + 30
        while not self.capture.exists() or not self.capture.stat().st_size:
            self.assertLess(time.monotonic(), deadline)
            time.sleep(0.02)
        started = time.monotonic()
        os.killpg(run.pid, signal.SIGTERM)  # the runner reaches only the reporter's own group
        try:
            run.wait(timeout=0.5)
        except subprocess.TimeoutExpired:
            os.killpg(run.pid, signal.SIGKILL)
            run.wait()
        elapsed = time.monotonic() - started
        out = run.stdout.read().decode()
        run.stdout.close()
        run.stderr.close()
        self.assertEqual(run.returncode, 128 + signal.SIGTERM, "the reporter needed the runner's KILL")
        self.assertLess(elapsed, 0.5)
        self.assertIn("result: INTERRUPTED (signal 15) (exit 143)", self.summary(out))
        self.assert_descendant_stopped()

    def test_supervise_rejects_short_and_refused_writes_without_a_success_result(self):
        module = runpy.run_path(str(SCRIPT))
        package = "github.com/jooservices/speedtest/internal/center/geo"
        raw = event("output", package, "TestGeo", Output=SENTINEL + "\n").encode()

        class Sink:
            def __init__(self, result):
                self.result = result

            def write(self, data):
                return len(data) - 1 if self.result == "short" else self.result

            def close(self):
                pass

        for result in ("short", 0, None):
            with self.subTest(result):
                child = type("Child", (), {"stdout": io.BytesIO(raw)})()
                with self.assertRaises(module["CaptureIOError"]):
                    module["supervise"](child, module["Report"](), Sink(result))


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

    def test_AC2_interruption_is_forwarded_and_propagated(self):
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
        self.assertNotIn("reported build-fail", summary)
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

    def test_AC3_sentinel_and_unsafe_identifiers_never_reach_the_summary(self):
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

    def test_AC2_invalid_streams_fail_even_when_child_succeeds(self):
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
        self.assertEqual(summary.count("reported race example.com/a"), 1)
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
        self.assertRegex(summary, re.compile(r"^reported build-fail example\.com/s$", re.M))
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

    def reasons(self, summary):
        return re.findall(r"^reported reason (.+)$", summary, re.M)

    def test_raw_package_only_race_and_build_are_labelled_reported_once(self):
        cases = {
            "race": (["WARNING: DATA RACE\n", "Write by goroutine 7: " + SENTINEL + "\n"],
                     "reported race example.com/a", "race example.com/a"),
            "build failed": (["# example.com/a\n", "FAIL\texample.com/a [build failed]\n"],
                             "reported build-fail example.com/a", "build-fail example.com/a"),
            "setup failed": (["FAIL\texample.com/a [setup failed]\n"],
                             "reported build-fail example.com/a", "build-fail example.com/a"),
        }
        for name, (outputs, expected, signature) in cases.items():
            with self.subTest(name):
                events = self.package_only("example.com/a", *outputs, "signal: killed\n")
                code, out, err = self.run_report(events, exit_code=1)
                self.assertEqual(code, 1)
                summary = self.summary(out)
                self.assertRegex(summary, re.compile("^" + re.escape(expected) + "$", re.M))
                self.assertEqual(summary.count(signature), 1)
                self.assertEqual(self.reasons(summary), [])
                self.assertLess(summary.index("\n" + expected + "\n"),
                                summary.index("\nfail example.com/a (package)\n"))
                self.assertNotIn("(package)\nreported", summary)
                self.assertIn("packages: 0 passed, 1 failed, 0 skipped", summary)
                self.assertIn("result: FAIL (exit 1)", summary)
                self.assert_private(out, err, SENTINEL, "DATA RACE", "[build failed]", "[setup failed]")

    def test_structured_build_fail_keeps_authoritative_label_without_duplicate(self):
        target = "example.com/b [example.com/b.test]"
        cases = {
            "event only": (event("build-fail", ImportPath=target), {}),
            "failed build only": ("", {"FailedBuild": target}),
            "event and failed build": (event("build-fail", ImportPath=target), {"FailedBuild": target}),
        }
        for name, (structured, fields) in cases.items():
            with self.subTest(name):
                events = structured + self.package_only("example.com/b", "FAIL\texample.com/b [build failed]\n",
                                                        **fields)
                code, out, err = self.run_report(events, exit_code=1)
                self.assertEqual(code, 1)
                summary = self.summary(out)
                self.assertRegex(summary, re.compile(r"^build-fail example\.com/b$", re.M))
                self.assertEqual(summary.count("build-fail example.com/b"), 1)
                self.assertNotIn("reported", summary)
                self.assertIn("result: FAIL (exit 1)", summary)
                self.assert_private(out, err, "[build failed]", "example.com/b.test")

    def test_named_race_keeps_existing_label_and_raw_package_race_is_not_added(self):
        events = "".join([
            event("start", "example.com/a"),
            event("run", "example.com/a", "TestRace"),
            event("output", "example.com/a", "TestRace", Output="WARNING: DATA RACE\n"),
            event("output", "example.com/a", Output="WARNING: DATA RACE\n"),
            event("output", "example.com/a", "TestRace", Output="    testing.go:1490: race detected during execution of test\n"),
            event("fail", "example.com/a", "TestRace"),
            event("fail", "example.com/a"),
        ])
        code, out, err = self.run_report(events, exit_code=1)
        self.assertEqual(code, 1)
        summary = self.summary(out)
        self.assertRegex(summary, re.compile(r"^race example\.com/a TestRace$", re.M))
        self.assertNotIn("reported", summary)
        self.assertIn("tests: 0 passed, 1 failed, 0 skipped", summary)
        self.assert_private(out, err, "DATA RACE", "testing.go:1490")

    def package_only(self, package, *outputs, **fields):
        """One package that starts, prints package-owned lines and fails with no named test failure."""
        lines = [event("output", package, Output=text) for text in outputs]
        return event("start", package) + "".join(lines) + event("fail", package, **fields)

    def test_package_only_failure_reports_one_fixed_reason(self):
        # "killed control" is the synthetic fake-Go exit 1 stream: start, "signal: killed\n", package fail.
        cases = {
            "killed control": (["signal: killed\n"], "killed"),
            "timeout": (["panic: test timed out after 10m0s\n"], "timeout"),
            "no category": (["FAIL\n"], "unknown"),
            "killed with sentinel suffix": (["signal: killed " + SENTINEL + "\n"], "unknown"),
            "timeout with sentinel": (["panic: test timed out after " + SENTINEL + "\n"], "unknown"),
            "first category wins": (["signal: killed\n", "panic: test timed out after 1s\n"], "killed"),
        }
        for name, (outputs, expected) in cases.items():
            with self.subTest(name):
                events = self.package_only("example.com/a", *outputs)
                code, out, err = self.run_report(events, exit_code=1, FAKE_GO_STDERR=SENTINEL + "\n")
                self.assertEqual(code, 1)
                summary = self.summary(out)
                self.assertEqual(self.reasons(summary), [expected + " example.com/a"])
                self.assertLess(summary.index("\nreported reason "), summary.index("\nfail example.com/a (package)\n"))
                self.assertIn("packages: 0 passed, 1 failed, 0 skipped", summary)
                self.assertIn("result: FAIL (exit 1)", summary)
                self.assert_private(out, err, SENTINEL, "signal: killed", "timed out")

    def test_reason_is_hidden_when_a_failure_is_already_named_or_decisive(self):
        killed = "signal: killed\n"
        named = (event("start", "example.com/a") + event("run", "example.com/a", "TestBroken")
                 + event("fail", "example.com/a", "TestBroken")
                 + event("output", "example.com/a", Output=killed) + event("fail", "example.com/a"))
        cases = {
            "named test": (named, "fail example.com/a TestBroken"),
            "build failure": (self.package_only("example.com/a", "FAIL\texample.com/a [build failed]\n", killed,
                                                FailedBuild="example.com/a"), "build-fail example.com/a"),
            "race report": (self.package_only("example.com/a", "WARNING: DATA RACE\n", killed),
                            "reported race example.com/a"),
        }
        for name, (events, expected) in cases.items():
            with self.subTest(name):
                code, out, err = self.run_report(events, exit_code=1)
                self.assertEqual(code, 1)
                summary = self.summary(out)
                self.assertEqual(self.reasons(summary), [])
                self.assertIn(expected, summary)
                self.assert_private(out, err, "signal: killed")

    def test_reason_state_does_not_leak_across_packages_or_scopes(self):
        events = "".join([
            event("start", "example.com/a"),
            event("output", "example.com/a", Output="signal: killed\n"),
            event("pass", "example.com/a"),
            self.package_only("example.com/b"),
            self.package_only("example.com/a"),
            event("start", "example.com/c"),
            event("run", "example.com/c", "TestX"),
            event("output", "example.com/c", "TestX", Output="signal: killed\n"),
            event("pass", "example.com/c", "TestX"),
            event("fail", "example.com/c"),
        ])
        code, out, err = self.run_report(events, exit_code=1)
        self.assertEqual(code, 1)
        summary = self.summary(out)
        self.assertEqual(self.reasons(summary),
                         ["unknown example.com/b", "unknown example.com/a", "unknown example.com/c"])
        self.assertIn("packages: 1 passed, 3 failed, 0 skipped", summary)
        self.assertIn("tests: 1 passed, 0 failed, 0 skipped", summary)
        self.assert_private(out, err, "signal: killed")

    def test_reason_keeps_child_status_and_summary_bound(self):
        killed = self.package_only("example.com/a", "signal: killed\n")
        for exit_code, status, expected in ((1, "FAIL", 1), (3, "FAIL", 3),
                                            (0, "FAIL: failures reported despite exit 0", 1)):
            with self.subTest(exit_code=exit_code):
                code, out, _ = self.run_report(killed, exit_code=exit_code)
                self.assertEqual(code, expected)
                summary = self.summary(out)
                self.assertIn(f"result: {status} (exit {expected})", summary)
                self.assertEqual(self.reasons(summary), ["killed example.com/a"])
        count = 5000
        events = "".join(self.package_only(f"example.com/p{index:05d}", "signal: killed\n")
                         for index in range(count))
        code, out, _ = self.run_report(events, exit_code=1)
        self.assertEqual(code, 1)
        self.assertLessEqual(len(out.encode("utf-8")), 8192)
        summary = self.summary(out)
        shown = len(re.findall(r"^(?:reported reason|fail) ", summary, re.M))
        omitted = int(re.search(r"^omitted: (\d+)$", summary, re.M).group(1))
        self.assertGreater(omitted, 0)
        self.assertEqual(shown + omitted, 2 * count)
        self.assertIn(f"packages: 0 passed, {count} failed, 0 skipped", summary)

    def flood(self, count):
        """Failed packages whose only evidence is a low-value package-only reason."""
        outputs = ["signal: killed " + SENTINEL + "\n", "signal: killed\n"]
        return "".join(self.package_only(f"example.com/p{index:03d}", outputs[index % 2])
                       for index in range(count))

    def test_AC1_package_only_flood_keeps_named_test_and_structured_build(self):
        target = "example.com/b [example.com/b.test]"
        named = (event("start", "example.com/a") + event("run", "example.com/a", "TestBroken")
                 + event("fail", "example.com/a", "TestBroken") + event("fail", "example.com/a"))
        structured = event("build-fail", ImportPath=target) + self.package_only("example.com/b", FailedBuild=target)
        cases = {
            250: (named, "fail example.com/a TestBroken", "tests: 0 passed, 1 failed, 0 skipped"),
            300: (structured, "build-fail example.com/b", "tests: 0 passed, 0 failed, 0 skipped"),
        }
        for flood, (evidence, expected, tests) in cases.items():
            with self.subTest(flood=flood):
                code, out, err = self.run_report(self.flood(flood) + evidence, exit_code=1)
                self.assertEqual(code, 1)
                self.assertLessEqual(len(out.encode("utf-8")), 8192)
                summary = self.summary(out)
                self.assertRegex(summary, re.compile("^" + re.escape(expected) + "$", re.M))
                shown = len(re.findall(r"^(?:reported reason|build-fail|fail) ", summary, re.M))
                omitted = int(re.search(r"^omitted: (\d+)$", summary, re.M).group(1))
                self.assertGreater(omitted, 0)
                self.assertEqual(shown + omitted, 2 * flood + 2)
                self.assertIn(f"packages: 0 passed, {flood + 1} failed, 0 skipped", summary)
                self.assertIn(tests, summary)
                self.assertIn("result: FAIL (exit 1)", summary)
                self.assert_private(out, err, SENTINEL, "signal: killed")

    def test_package_only_reason_survives_generic_log_noise(self):
        http = 'level=INFO msg="http request" method=GET path=/api/v1/results status=200 duration_ms=3\n'
        outputs = [http, "x" * 199 + "\n"] * 200 + ["signal: killed\n"] + [http] * 50
        code, out, err = self.run_report(self.package_only("example.com/a", *outputs), exit_code=1)
        self.assertEqual(code, 1)
        summary = self.summary(out)
        self.assertEqual(self.reasons(summary), ["killed example.com/a"])
        self.assertIn("result: FAIL (exit 1)", summary)
        self.assert_private(out, err, "http request", "x" * 199, "signal: killed")

    def test_AC1_raw_race_and_build_survive_package_reason_flood(self):
        late = (self.package_only("example.com/race", "WARNING: DATA RACE\n")
                + self.package_only("example.com/bf", "FAIL\texample.com/bf [build failed]\n"))
        code, out, err = self.run_report(self.flood(300) + late, exit_code=1)
        self.assertEqual(code, 1)
        self.assertLessEqual(len(out.encode("utf-8")), 8192)
        summary = self.summary(out)
        self.assertRegex(summary, re.compile(r"^reported race example\.com/race$", re.M))
        self.assertRegex(summary, re.compile(r"^reported build-fail example\.com/bf$", re.M))
        shown = len(re.findall(r"^(?:reported reason|reported race|reported build-fail|fail) ", summary, re.M))
        omitted = int(re.search(r"^omitted: (\d+)$", summary, re.M).group(1))
        self.assertGreater(omitted, 0)
        self.assertEqual(shown + omitted, 2 * 302)
        self.assertIn("packages: 0 passed, 302 failed, 0 skipped", summary)
        self.assertIn("result: FAIL (exit 1)", summary)
        self.assert_private(out, err, "DATA RACE", "[build failed]", "signal: killed")

    def test_timeout_attributed_to_test_without_named_fail_is_reported(self):
        test = "TestControlledDeadline"

        def stream(*lines):
            return (event("start", "example.com/a") + event("run", "example.com/a", test)
                    + "".join(event("output", "example.com/a", test, Output=text) for text in lines)
                    + event("fail", "example.com/a"))

        cases = {
            "exact timeout": (["panic: test timed out after 100ms\n", "goroutine 1 [running]:\n"], "timeout"),
            "exact microsecond timeout": (["panic: test timed out after 500µs\n"], "timeout"),
            "word in place of duration": (["panic: test timed out after text\n"], "unknown"),
            "test-owned killed is not inferred": (["signal: killed\n"], "unknown"),
            "unexact duration": (["panic: test timed out after " + SENTINEL + "\n"], "unknown"),
            "suffix": (["panic: test timed out after 100ms " + SENTINEL + "\n"], "unknown"),
        }
        for name, (lines, expected) in cases.items():
            with self.subTest(name):
                code, out, err = self.run_report(stream(*lines), exit_code=1)
                self.assertEqual(code, 1)
                summary = self.summary(out)
                self.assertEqual(self.reasons(summary), [expected + " example.com/a"])
                self.assertIn("packages: 0 passed, 1 failed, 0 skipped", summary)
                self.assertIn("tests: 0 passed, 0 failed, 0 skipped", summary)
                self.assert_private(out, err, SENTINEL, "signal: killed", "timed out")

    def test_passed_test_clears_its_own_timeout_so_package_kill_is_reported(self):
        test = "TestTimesOutThenPasses"
        stream = "".join([
            event("start", "example.com/a"),
            event("run", "example.com/a", test),
            event("output", "example.com/a", test, Output="panic: test timed out after 100ms\n"),
            event("pass", "example.com/a", test),
            event("output", "example.com/a", Output="signal: killed\n"),
            event("fail", "example.com/a"),
        ])
        code, out, err = self.run_report(stream, exit_code=1)
        self.assertEqual(code, 1)
        summary = self.summary(out)
        self.assertEqual(self.reasons(summary), ["killed example.com/a"])
        self.assert_private(out, err, "signal: killed", "timed out")

    def test_unrelated_and_genuine_timeouts_survive_another_tests_pass(self):
        stream = "".join([
            event("start", "example.com/a"),
            event("start", "example.com/b"),
            event("start", "example.com/c"),
            event("run", "example.com/a", "TestSlow"),
            event("run", "example.com/a", "TestFine"),
            event("run", "example.com/b", "TestOther"),
            event("run", "example.com/c", "TestParent"),
            event("run", "example.com/c", "TestParent/child"),
            event("output", "example.com/a", "TestSlow", Output="panic: test timed out after 100ms\n"),
            event("output", "example.com/b", "TestOther", Output="panic: test timed out after 1s\n"),
            event("output", "example.com/c", "TestParent", Output="panic: test timed out after 2s\n"),
            event("pass", "example.com/a", "TestFine"),
            event("pass", "example.com/c", "TestParent/child"),
            event("fail", "example.com/a"),
            event("fail", "example.com/b"),
            event("fail", "example.com/c"),
        ])
        code, out, err = self.run_report(stream, exit_code=1)
        self.assertEqual(code, 1)
        summary = self.summary(out)
        self.assertEqual(sorted(self.reasons(summary)),
                         ["timeout example.com/a", "timeout example.com/b", "timeout example.com/c"])
        self.assert_private(out, err, "timed out")

    def test_package_owned_reason_survives_a_test_pass(self):
        stream = "".join([
            event("start", "example.com/a"),
            event("output", "example.com/a", Output="signal: killed\n"),
            event("run", "example.com/a", "TestFine"),
            event("pass", "example.com/a", "TestFine"),
            event("fail", "example.com/a"),
        ])
        code, out, err = self.run_report(stream, exit_code=1)
        self.assertEqual(code, 1)
        summary = self.summary(out)
        self.assertEqual(self.reasons(summary), ["killed example.com/a"])
        self.assert_private(out, err, "signal: killed")

    def test_passed_test_leaves_package_reason_recorded_before_its_pass(self):
        test = "TestTimesOutThenPasses"
        stream = "".join([
            event("start", "example.com/a"),
            event("run", "example.com/a", test),
            event("output", "example.com/a", test, Output="panic: test timed out after 100ms\n"),
            event("output", "example.com/a", Output="signal: killed\n"),
            event("pass", "example.com/a", test),
            event("fail", "example.com/a"),
        ])
        code, out, err = self.run_report(stream, exit_code=1)
        self.assertEqual(code, 1)
        summary = self.summary(out)
        self.assertEqual(self.reasons(summary), ["killed example.com/a"])
        self.assert_private(out, err, "signal: killed", "timed out")

    def test_other_timeout_survives_owner_pass_when_both_reasons_are_observed_first(self):
        package = "example.com/a"
        stream = "".join([
            event("start", package),
            event("run", package, "TestEarlier"),
            event("run", package, "TestLater"),
            event("output", package, "TestEarlier", Output="panic: test timed out after 100ms\n"),
            event("output", package, "TestLater", Output="panic: test timed out after 1s\n"),
            event("pass", package, "TestEarlier"),
            event("fail", package),
        ])
        code, out, err = self.run_report(stream, exit_code=1)
        self.assertEqual(code, 1)
        self.assertEqual(self.reasons(self.summary(out)), ["timeout example.com/a"])
        self.assert_private(out, err, "timed out")

    def test_many_test_owned_timeouts_cannot_hide_another_package_reason(self):
        noisy = "example.com/noisy"
        affected = "example.com/affected"
        events = [event("start", noisy), event("start", affected)]
        for i in range(302):
            events.append(event("output", noisy, f"TestTimeout{i}", Output="panic: test timed out after 100ms\n"))
        events.extend([
            event("output", affected, Output="signal: killed\n"),
            event("fail", affected),
            event("fail", noisy),
        ])
        code, out, err = self.run_report("".join(events), exit_code=1)
        self.assertEqual(code, 1)
        self.assertEqual(sorted(self.reasons(self.summary(out))),
                         ["killed example.com/affected", "timeout example.com/noisy"])
        self.assert_private(out, err, "timed out", "signal: killed")

    def test_package_kill_outranks_skipped_or_active_test_timeout(self):
        package = "example.com/a"
        name = "TestTimeoutMarker"
        for terminal in ("skip", None):
            with self.subTest(terminal=terminal):
                events = [
                    event("start", package),
                    event("run", package, name),
                    event("output", package, name, Output="panic: test timed out after 100ms\n"),
                ]
                if terminal:
                    events.append(event(terminal, package, name))
                events.extend([
                    event("output", package, Output="signal: killed\n"),
                    event("fail", package),
                ])
                code, out, err = self.run_report("".join(events), exit_code=1)
                self.assertEqual(code, 1)
                summary = self.summary(out)
                self.assertEqual(self.reasons(summary), ["killed example.com/a"])
                self.assertIn(f"tests: 0 passed, 0 failed, {int(terminal == 'skip')} skipped", summary)
                self.assert_private(out, err, "signal: killed", "timed out")

    def test_capped_test_reason_adds_omission_without_inventing_reason(self):
        package = "example.com/a"
        names = ["TestFirst", "TestSecond", "TestThird"]
        events = [event("start", package)]
        for name in names:
            events.extend([
                event("run", package, name),
                event("output", package, name, Output="panic: test timed out after 100ms\n"),
            ])
        events.extend([
            event("output", package, names[0], Output="panic: test timed out after 100ms\n"),
            event("pass", package, names[0]),
            event("pass", package, names[1]),
            event("fail", package),
        ])
        code, out, err = self.run_report("".join(events), exit_code=1)
        self.assertEqual(code, 1)
        summary = self.summary(out)
        self.assertEqual(self.reasons(summary), ["unknown example.com/a"])
        self.assertIn("omitted: 1", summary)
        self.assert_private(out, err, "timed out")

    def test_clean_stream_with_raw_markers_still_passes(self):
        events = "".join([
            event("start", "example.com/a"),
            event("run", "example.com/a", "TestOk"),
            event("output", "example.com/a", "TestOk", Output="panic: test timed out after 100ms\n"),
            event("output", "example.com/a", Output="WARNING: DATA RACE\n"),
            event("output", "example.com/a", Output="FAIL\texample.com/a [build failed]\n"),
            event("pass", "example.com/a", "TestOk"),
            event("pass", "example.com/a"),
        ])
        code, out, err = self.run_report(events, exit_code=0)
        self.assertEqual(code, 0)
        summary = self.summary(out)
        self.assertIn("result: PASS (exit 0)", summary)
        self.assertNotIn("reported", summary)

    def test_exit_zero_with_failed_counts_is_rejected(self):
        code, out, _ = self.run_report(FAILING, exit_code=0)
        self.assertEqual(code, 1)
        self.assertIn("result: FAIL: failures reported despite exit 0 (exit 1)", self.summary(out))

    def phases(self, summary):
        return re.findall(r"^phase (.+)$", summary, re.M)

    def test_AC1_each_ipwatch_label_is_reported_once_without_leaking_output(self):
        for label in IPWATCH_PHASES:
            with self.subTest(label):
                outputs = [SENTINEL + "\n", watch_line(label), watch_line(label), SENTINEL + "\n"]
                code, out, err = self.run_report(watch_stream(watch_attempt(outputs)), exit_code=1,
                                                 FAKE_GO_STDERR=SENTINEL + "\n")
                self.assertEqual(code, 1)
                summary = self.summary(out)
                self.assertEqual(self.phases(summary), [watch_entry(label)])
                self.assertLess(summary.index("\nphase "), summary.index(f"\nfail {IPWATCH_PACKAGE} {IPWATCH_TEST}\n"))
                self.assertIn("result: FAIL (exit 1)", summary)
                self.assert_private(out, err, SENTINEL, "ipwatch-phase", "outside_tx_integration_test.go")

    def test_AC2_ipwatch_marker_is_dropped_unless_current_exact_failed_run(self):
        marker = [watch_line("waiter-missing")]
        pkg = IPWATCH_PACKAGE
        sub = IPWATCH_TEST + "/sub"
        no_run = (event("start", pkg) + event("output", pkg, IPWATCH_TEST, Output=marker[0])
                  + event("fail", pkg, IPWATCH_TEST) + event("fail", pkg))
        subtest = (event("start", pkg) + event("run", pkg, IPWATCH_TEST) + event("run", pkg, sub)
                   + event("output", pkg, sub, Output=marker[0]) + event("fail", pkg, sub)
                   + event("fail", pkg, IPWATCH_TEST) + event("fail", pkg))
        other = "github.com/jooservices/speedtest/internal/other"
        cases = {
            "stale-pass": watch_stream(watch_attempt(marker, "pass"), watch_attempt()),
            "no-run-event": no_run,
            "subtest-marker": subtest,
            "wrong-package": watch_stream(watch_attempt(marker, package=other), package=other),
            "sentinel-label": watch_stream(watch_attempt([watch_line("waiter-missing-" + SENTINEL)])),
            "unknown-label": watch_stream(watch_attempt([watch_line(SENTINEL)])),
        }
        for name, stream in cases.items():
            with self.subTest(name):
                code, out, err = self.run_report(stream, exit_code=1, FAKE_GO_STDERR=SENTINEL + "\n")
                self.assertEqual(code, 1)
                self.assertEqual(self.phases(self.summary(out)), [])
                self.assert_private(out, err, SENTINEL, "ipwatch-phase", "outside_tx_integration_test.go")
        with self.subTest("old-attempt"):
            stream = watch_stream(watch_attempt(marker), watch_attempt())
            code, out, err = self.run_report(stream, exit_code=1)
            self.assertEqual(self.phases(self.summary(out)), [watch_entry("waiter-missing")])
        many = [attempt(f"TestOther{index:04d}", package=IPWATCH_PACKAGE) for index in range(400)]
        stream = watch_stream(watch_attempt(marker), *many)
        code, out, err = self.run_report(stream, exit_code=1, FAKE_GO_STDERR=SENTINEL + "\n")
        self.assertEqual(code, 1)
        self.assertLessEqual(len(out.encode("utf-8")), 8192)
        self.assertEqual(self.phases(self.summary(out)), [watch_entry("waiter-missing")])
        self.assertIn("tests: 0 passed, 401 failed, 0 skipped", out)
        self.assert_private(out, err, SENTINEL, "ipwatch-phase")

    def test_each_failed_phase_is_reported_once_without_leaking_output(self):
        seen = set()
        for phase in PHASES:
            with self.subTest(phase):
                outputs = [SENTINEL + "\n", phase_line(phase), SENTINEL + "\n"]
                code, out, err = self.run_report(phase_stream(attempt(PHASE_TEST, outputs)), exit_code=1,
                                                 FAKE_GO_STDERR=SENTINEL + "\n")
                self.assertEqual(code, 1)
                summary = self.summary(out)
                self.assertEqual(self.phases(summary), [phase_entry(phase)])
                self.assertLess(summary.index("\nphase "), summary.index(f"\nfail {PHASE_PACKAGE} {PHASE_TEST}\n"))
                self.assertIn("tests: 0 passed, 1 failed, 0 skipped", summary)
                self.assertIn("result: FAIL (exit 1)", summary)
                self.assert_private(out, err, SENTINEL, "integration-phase", "staging_seed_integration_test.go")
                seen.update(self.phases(summary))
        self.assertEqual(len(seen), len(PHASES))

    def test_phase_marker_outside_instrumented_root_test_is_ignored(self):
        marker = [phase_line("bootstrap")]
        unmarked = phase_stream(attempt(PHASE_TEST))
        cases = {f"package {other}": phase_stream(attempt(PHASE_TEST, marker, package=other), package=other) + unmarked
                 for other in ("example.com/center", PHASE_PACKAGE + "/sub", PHASE_PACKAGE + "x")}
        cases.update({
            "other test": phase_stream(attempt("TestOther", marker), attempt(PHASE_TEST)),
            "test prefix": phase_stream(attempt(PHASE_TEST + "Extra", marker), attempt(PHASE_TEST)),
            "subtest": phase_stream(event("run", PHASE_PACKAGE, PHASE_TEST) + attempt(PHASE_TEST + "/" + SENTINEL, marker)
                                    + event("fail", PHASE_PACKAGE, PHASE_TEST)),
            "package output": phase_stream(event("output", PHASE_PACKAGE, Output=marker[0]), attempt(PHASE_TEST)),
        })
        for name, events in cases.items():
            with self.subTest(name):
                code, out, err = self.run_report(events, exit_code=1)
                self.assertEqual(code, 1)
                summary = self.summary(out)
                self.assertEqual(self.phases(summary), [])
                self.assertIn(f"fail {PHASE_PACKAGE} {PHASE_TEST}", summary)
                self.assertIn("result: FAIL (exit 1)", summary)
                self.assert_private(out, err, SENTINEL, "integration-phase")

    def test_invalid_phase_markers_are_ignored(self):
        valid = phase_line("seed")
        cases = {
            "unknown label": phase_line("teardown"),
            "label suffix": phase_line("seed-" + SENTINEL),
            **{f"{label} suffix": phase_line(label + "-" + SENTINEL)
               for label in ("shutdown-timeout", "shutdown-error", "output-check", "cleanup")},
            "label case": phase_line("SEED"),
            "empty label": phase_line(""),
            "trailing text": valid[:-1] + " " + SENTINEL + "\n",
            "leading text": SENTINEL + valid,
            "wrong file": valid.replace("staging_seed_integration_test.go", "other_test.go"),
            "short indent": valid[1:],
            "tab indent": "\t" + valid.lstrip(" "),
            "long line number": phase_line("seed", 1234567),
            "no line number": valid.replace(":42:", "::"),
            "missing newline": valid[:-1],
            "carriage return": valid[:-1] + "\r\n",
            "two markers": valid + valid,
            "other verb": valid.replace("failed=", "passed="),
        }
        for name, text in cases.items():
            with self.subTest(name):
                code, out, err = self.run_report(phase_stream(attempt(PHASE_TEST, [text])), exit_code=1)
                self.assertEqual(code, 1)
                summary = self.summary(out)
                self.assertEqual(self.phases(summary), [])
                self.assertIn(f"fail {PHASE_PACKAGE} {PHASE_TEST}", summary)
                self.assertIn("result: FAIL (exit 1)", summary)
                self.assert_private(out, err, SENTINEL, "integration-phase")

    def test_phase_is_scoped_to_one_attempt_and_one_run(self):
        seed, shutdown = phase_line("seed"), phase_line("shutdown")
        cases = {
            "pass then unmarked fail": ([attempt(PHASE_TEST, [seed], "pass"), attempt(PHASE_TEST)], [], "1 passed, 1 failed, 0 skipped"),
            "pass then marked fail": ([attempt(PHASE_TEST, [seed], "pass"), attempt(PHASE_TEST, [shutdown])],
                                      ["shutdown"], "1 passed, 1 failed, 0 skipped"),
            "skip then unmarked fail": ([attempt(PHASE_TEST, [seed], "skip"), attempt(PHASE_TEST)], [], "0 passed, 1 failed, 1 skipped"),
            "fail then marked fail": ([attempt(PHASE_TEST, [seed]), attempt(PHASE_TEST, [shutdown])],
                                      ["seed", "shutdown"], "0 passed, 2 failed, 0 skipped"),
            "first marker wins": ([attempt(PHASE_TEST, [phase_line("readiness"), phase_line("bootstrap")])],
                                  ["readiness"], "0 passed, 1 failed, 0 skipped"),
        }
        for name, (attempts, expected, counts) in cases.items():
            with self.subTest(name):
                code, out, err = self.run_report(phase_stream(*attempts), exit_code=1)
                self.assertEqual(code, 1)
                summary = self.summary(out)
                self.assertEqual(self.phases(summary), [phase_entry(phase) for phase in expected])
                self.assertIn("tests: " + counts, summary)
                self.assertIn("result: FAIL (exit 1)", summary)
                self.assert_private(out, err, "integration-phase")
        code, out, _ = self.run_report(phase_stream(attempt(PHASE_TEST, [seed], "pass"), result="pass"))
        self.assertEqual(code, 0)
        summary = self.summary(out)
        self.assertEqual(self.phases(summary), [])
        self.assertIn("result: PASS (exit 0)", summary)

    def test_phase_keeps_child_status_and_summary_bound(self):
        marked = phase_stream(attempt(PHASE_TEST, [phase_line("configured-signin")]))
        for exit_code, status, expected in ((1, "FAIL", 1), (3, "FAIL", 3), (0, "FAIL: failures reported despite exit 0", 1)):
            with self.subTest(exit_code=exit_code):
                code, out, _ = self.run_report(marked, exit_code=exit_code)
                self.assertEqual(code, expected)
                summary = self.summary(out)
                self.assertIn(f"result: {status} (exit {expected})", summary)
                self.assertEqual(self.phases(summary), [phase_entry("configured-signin")])
        count = 5000
        many = [attempt(f"TestCase{index:05d}") for index in range(count)]
        events = phase_stream(attempt(PHASE_TEST, [phase_line("default-rejection")]), *many)
        code, out, _ = self.run_report(events, exit_code=1)
        self.assertEqual(code, 1)
        self.assertLessEqual(len(out.encode("utf-8")), 8192)
        summary = self.summary(out)
        self.assertEqual(self.phases(summary), [phase_entry("default-rejection")])
        shown = len(re.findall(r"^(?:phase|fail) ", summary, re.M))
        omitted = int(re.search(r"^omitted: (\d+)$", summary, re.M).group(1))
        self.assertGreater(omitted, 0)
        self.assertEqual(shown + omitted, count + 3)
        self.assertIn(f"tests: 0 passed, {count + 1} failed, 0 skipped", summary)
        self.assertIn("result: FAIL (exit 1)", summary)


if __name__ == "__main__":
    unittest.main()
