#!/usr/bin/env python3
"""Run `go test` with only -json added and end the log with a bounded failure summary.

Usage: python3 scripts/integration-report.py GO test [flags] [packages]

Test output, malformed lines and stderr are discarded by default. Only the summary is written.
The summary holds only valid Go import paths, root test identifiers, fixed phase labels and
counts. It never holds raw output, subtest names or stderr. An explicit
SPEEDTEST_GEO_TEST_JSON_PATH under the local temp directory captures only geo-package
JSON events to a new mode-0600 file for private diagnosis; it is never echoed in the summary.
"""
import json
import os
from pathlib import Path
import re
import signal
import subprocess
import sys
import time

SUMMARY_LIMIT = 8192
MAX_LINE = 1 << 20
MAX_DETAILS = 300
MAX_TEST_REASONS_PER_PACKAGE = 2
MAX_NAME = 160
HEADER = "=== integration report ==="
FOOTER = "=== end integration report ==="
UNSAFE = re.compile(r"[^A-Za-z0-9 _./#=+:,@()\[\]-]")
RACE_MARK = "WARNING: DATA RACE"
BUILD_MARKS = ("[build failed]", "[setup failed]")
RACE_LINE = RACE_MARK + "\n"
RACE_TEST = re.compile(r" +testing\.go:[0-9]+: race detected during execution of test\n")
BUILD_LINE = re.compile(r"FAIL\t(\S+) \[(?:build|setup) failed\]\n")
RESULTS = ("pass", "fail", "skip")
TEXT_FIELDS = ("Package", "Test", "Output", "ImportPath", "FailedBuild")
ACTIONS = RESULTS + ("start", "run", "pause", "cont", "output", "bench", "build-output", "build-fail")
IMPORT_PATH = re.compile(r"[A-Za-z0-9_.~+-]+(?:/[A-Za-z0-9_.~+-]+)*")
IDENTIFIER = re.compile(r"[A-Za-z_][A-Za-z0-9_]*")
# Only this exact package and root test emit a phase marker; only these static labels are reported.
PHASE_PACKAGE = "github.com/jooservices/speedtest/cmd/center"
PHASE_TEST = "TestAC2ConfiguredSignInAfterFirstReadinessIntegration"
PHASES = ("seed", "readiness", "bootstrap", "default-rejection", "configured-signin", "shutdown",
          "shutdown-timeout", "shutdown-error", "output-check", "cleanup")
PHASE_LINE = re.compile(r" {4}staging_seed_integration_test\.go:[0-9]{1,6}: integration-phase failed=("
                        + "|".join(map(re.escape, PHASES)) + r")\n")

# Exact Go lines map to fixed category names. Event text is never reported.
KILLED_LINE = "signal: killed\n"
TIMEOUT_LINE = re.compile(
    r"panic: test timed out after (?:[0-9]{1,19}(?:\.[0-9]{1,9})?(?:ms|µs|ns)"
    r"|(?:[0-9]{1,19}h)?(?:[0-9]{1,19}m)?[0-9]{1,19}(?:\.[0-9]{1,9})?s)\n"
)

# Second scope: only this exact package and root test emit an ipwatch marker.
IPWATCH_PACKAGE = "github.com/jooservices/speedtest/internal/center/ipwatch"
IPWATCH_TEST = "TestAC1NeverSeenAddressLockIsNotHeldDuringLookupIntegration"
IPWATCH_PHASES = ("open-transaction", "node-lock-unavailable", "waiter-missing")
IPWATCH_LINE = re.compile(r" {4}outside_tx_integration_test\.go:[0-9]{1,6}: ipwatch-phase failed=("
                        + "|".join(map(re.escape, IPWATCH_PHASES)) + r")\n")

GEO_PACKAGES = frozenset({"github.com/jooservices/speedtest/internal/center/geo",
                          "github.com/jooservices/speedtest/internal/center/geo/budget"})
GEO_RAW_ENV = "SPEEDTEST_GEO_TEST_JSON_PATH"
GEO_RAW_LIMIT = 16 * 1024 * 1024
GEO_RAW_CAP_MESSAGE = "integration-report: private geo capture exceeded its 16 MiB limit\n"
GEO_RAW_IO_MESSAGE = "integration-report: private geo capture I/O failed\n"
# With an owned process group, cancellation waits this long for the leader before killing the group.
# It stays well under a caller's 0.5 s TERM-to-KILL escalation.
CANCEL_GRACE = 0.2


class CaptureLimitExceeded(Exception):
    """The private geo capture reached its size cap. It carries no event text or path."""


class CaptureIOError(Exception):
    """A private geo capture write or close failed. It carries no event text, path or errno."""


def sanitize(name):
    clean = UNSAFE.sub("?", name)
    return clean if len(clean) <= MAX_NAME else clean[:MAX_NAME] + "..."


def package_path(path):
    """Return a valid Go import path, without a ` [x.test]` suffix, or a fixed fallback."""
    head = path.split(" ", 1)[0]
    valid = len(head) <= MAX_NAME and IMPORT_PATH.fullmatch(head)
    return head if valid else "<invalid package>"


def root_test(test):
    """Return the top-level Go test identifier. Subtest names are user-controlled."""
    root = test.split("/", 1)[0]
    valid = len(root) <= MAX_NAME and IDENTIFIER.fullmatch(root)
    return root if valid else "<invalid test>"


def label(package, test):
    return package_path(package) + (" " + root_test(test) if test else "")


def classify(text):
    """Return a fixed category for one package-owned output line, or None. Never returns event text."""
    if text == KILLED_LINE:
        return "killed"
    if TIMEOUT_LINE.fullmatch(text):
        return "timeout"
    return None


def go_command(argv):
    """Return the Go command with only -json added, or None if it is not `GO test`."""
    if len(argv) < 2 or argv[1] != "test":
        return None
    return argv[:2] + ["-json"] + argv[2:]


def parse(raw):
    """Decode one test2json event. Return None when the line is not a well-formed event."""
    try:
        event = json.loads(raw)
    except (ValueError, RecursionError):
        return None
    if not isinstance(event, dict) or not isinstance(event.get("Action"), str):
        return None
    if any(not isinstance(event.get(field, ""), str) for field in TEXT_FIELDS):
        return None
    return event


class Report:
    """Bounded state for one run. Nothing is read from or written to disk."""

    def __init__(self):
        self.counts = {kind: dict.fromkeys(RESULTS, 0) for kind in ("packages", "tests")}
        self.decisive = {}
        self.failures = {}
        self.inferred = {}
        self.reported = {}
        self.package_fails = {}
        self.races = set()
        self.race_packages = set()
        self.named_races = set()
        self.build_packages = set()
        self.dropped = 0
        self.malformed = 0
        self.open = set()
        self.phase = None
        self.reasons = {}
        self.failed_tests = set()
        self.ipwatch_running = False
        self.ipwatch_phase = None

    def add(self, bucket, line):
        """Count one event for line. Repeats share an entry. Overflow is counted as dropped."""
        if line not in bucket and len(bucket) >= MAX_DETAILS:
            self.dropped += 1
            return
        bucket[line] = bucket.get(line, 0) + 1

    def diagnose(self, line):
        """Record a decisive cause once, because one cause may be reported several ways."""
        if line not in self.decisive:
            self.add(self.decisive, line)

    def infer(self, line):
        """Record a package-only inferred label or reason once, in its own bounded, lower-priority bucket."""
        if line not in self.inferred:
            self.add(self.inferred, line)

    def note_reported(self, line):
        """Record a raw race/build signature once, in its own bounded bucket above inferred reasons."""
        if line not in self.reported:
            self.add(self.reported, line)

    def feed(self, raw):
        event = parse(raw) if raw.endswith(b"\n") else None
        if event is None:
            self.malformed += 1
            return None
        self.handle(event)
        return event

    def handle(self, event):
        action = event["Action"]
        package = event.get("Package", "")
        test = event.get("Test", "")
        if action not in ACTIONS or (action in RESULTS and not package):
            self.malformed += 1
            return
        if action in RESULTS:
            self.result(action, package, test, event.get("FailedBuild", ""))
            return
        if package:
            self.open.add(package)
        if action == "build-fail":
            self.diagnose("build-fail " + package_path(event.get("ImportPath", "")))
        elif action == "run":
            if package == IPWATCH_PACKAGE and test == IPWATCH_TEST:
                self.ipwatch_running = True
                self.ipwatch_phase = None
        elif action == "output":
            self.output(package, test, event.get("Output", ""))

    def result(self, action, package, test, failed_build):
        self.counts["tests" if test else "packages"][action] += 1
        if not test and failed_build:
            self.diagnose("build-fail " + package_path(failed_build))
        if action == "fail":
            self.fail(package, test)
        if test:
            if action in ("pass", "skip"):
                reasons = self.reasons.get(package)
                if reasons is not None:
                    reasons.pop(test, None)
                    if not reasons:
                        del self.reasons[package]
            self.settle_phase(action, package, test)
            return
        self.open.discard(package)
        if package == IPWATCH_PACKAGE:
            self.ipwatch_running = False
            self.ipwatch_phase = None
        self.finish(package, action, failed_build)

    def finish(self, package, action, failed_build):
        """Report a fixed reason for a failed package without a named failure, then forget its state."""
        path = package_path(package)
        explained = (package in self.failed_tests or failed_build or path in self.build_packages
                     or path in self.race_packages)
        reasons = self.reasons.pop(package, {})
        if action == "fail" and not explained:
            reason = reasons.get("") or next(iter(reasons.values()), "unknown")
            self.infer(f"reported reason {reason} {path}")
        self.failed_tests.discard(package)

    def fail(self, package, test):
        """Count one failure. Race and build markers only become decisive once their scope fails."""
        name = label(package, test)
        path = package_path(package)
        if test:
            self.remember(self.failed_tests, package)
        if test and name in self.races:
            self.diagnose("race " + name)
            self.remember(self.named_races, path)
        elif not test:
            # Package-only signatures come from raw tool output, so they are labelled "reported".
            # Structured build evidence was already diagnosed as an authoritative "build-fail".
            if path in self.build_packages and "build-fail " + path not in self.decisive:
                self.note_reported("reported build-fail " + path)
            if path in self.race_packages and path not in self.named_races:
                self.note_reported("reported race " + path)
        self.add(self.failures if test else self.package_fails,
                 "fail " + name + ("" if test else " (package)"))

    def test_output(self, package, test, text):
        """Note a race line, or the whole-line phase marker of an instrumented root test.

        Subtests, other tests and other packages never match. The stored label is taken from
        PHASES / IPWATCH_PHASES, so no event text reaches the summary. The ipwatch marker also
        needs a run event for its scope since the last result.
        """
        if RACE_TEST.fullmatch(text):
            self.note_race(label(package, test))
            return
        if TIMEOUT_LINE.fullmatch(text):
            # Go attributes the timeout panic to the running test. Only the fixed timeout category
            # is kept; test-owned output is never classified as killed.
            self.note_reason(package, text, test)
            return
        match = PHASE_LINE.fullmatch(text)
        if match and package == PHASE_PACKAGE and test == PHASE_TEST and self.phase is None:
            self.phase = PHASES[PHASES.index(match.group(1))]
            return
        match = IPWATCH_LINE.fullmatch(text)
        if (match and package == IPWATCH_PACKAGE and test == IPWATCH_TEST
                and self.ipwatch_running and self.ipwatch_phase is None):
            self.ipwatch_phase = IPWATCH_PHASES[IPWATCH_PHASES.index(match.group(1))]

    def settle_phase(self, action, package, test):
        """Pair a marker with its own root test result, then forget it. A pass never shows a phase."""
        if package == IPWATCH_PACKAGE and test == IPWATCH_TEST:
            if action == "fail" and self.ipwatch_phase:
                self.diagnose(f"phase {self.ipwatch_phase} {IPWATCH_PACKAGE} {IPWATCH_TEST}")
            self.ipwatch_phase = None
            self.ipwatch_running = False
            return
        if package != PHASE_PACKAGE or test != PHASE_TEST:
            return
        if action == "fail" and self.phase:
            self.diagnose(f"phase {self.phase} {PHASE_PACKAGE} {PHASE_TEST}")
        self.phase = None

    def remember(self, bucket, name):
        if len(bucket) < MAX_DETAILS:
            bucket.add(name)

    def note_race(self, name):
        self.remember(self.races, name)

    def note_reason(self, package, text, test=""):
        """Keep the first fixed category per scope and reserve each package's own slot."""
        category = classify(text)
        if not category:
            return
        reasons = self.reasons.get(package)
        if reasons is None:
            if len(self.reasons) >= MAX_DETAILS:
                self.dropped += 1
                return
            reasons = self.reasons[package] = {}
        if test in reasons:
            return
        if test and len(reasons.keys() - {""}) >= MAX_TEST_REASONS_PER_PACKAGE:
            self.dropped += 1
            return
        reasons[test] = category

    def output(self, package, test, text):
        """Match exact Go lines only. test2json may attribute a race report to another test."""
        if text == RACE_LINE:
            self.remember(self.race_packages, package_path(package))
        elif test:
            self.test_output(package, test, text)
        else:
            self.note_reason(package, text)
            match = BUILD_LINE.fullmatch(text)
            if match and match.group(1) == package:
                self.remember(self.build_packages, package_path(package))


def verdict(report, returncode, signum):
    if signum or returncode < 0:
        number = signum or -returncode
        return f"INTERRUPTED (signal {number})", 128 + number
    if returncode:
        return "FAIL", returncode
    if report.malformed or report.open:
        return "FAIL: malformed or truncated event stream", 1
    if not sum(report.counts["packages"].values()):
        return "FAIL: no package results", 1
    if (report.decisive or report.counts["packages"]["fail"] or report.counts["tests"]["fail"]):
        return "FAIL: failures reported despite exit 0", 1
    return "PASS", 0


def size(lines):
    return sum(len(line) + 1 for line in lines)


def tail(report, status, code, omitted):
    lines = [f"{kind}: {c['pass']} passed, {c['fail']} failed, {c['skip']} skipped"
             for kind, c in report.counts.items()]
    return lines + [
        f"malformed events: {report.malformed}, unfinished packages: {len(report.open)}",
        f"omitted: {omitted}",
        f"result: {status} (exit {code})",
        FOOTER,
    ]


def entries(bucket):
    """Return (line, events) pairs. A repeated line carries its repeat count."""
    return [(line if count == 1 else f"{line} (x{count})", count) for line, count in bucket.items()]


def render(report, status, code):
    """Return the summary. It is at most SUMMARY_LIMIT bytes, with totals and the omitted count last."""
    # Priority order is display order: decisive, named tests, raw race/build signatures, inferred
    # package reasons, package failures.
    details = [item for bucket in (report.decisive, report.failures, report.reported, report.inferred,
                                   report.package_fails)
               for item in entries(bucket)]
    omitted = report.dropped + sum(count for _, count in details)
    head = ["", HEADER]
    room = SUMMARY_LIMIT - size(head) - size(tail(report, status, code, omitted))
    shown = []
    for line, count in details:
        room -= len(line) + 1
        if room < 0:
            break
        shown.append(line)
        omitted -= count
    return "\n".join(head + shown + tail(report, status, code, omitted)) + "\n"


def wait_unreaped(child):
    """Block until the child exits without reaping it, so its pid cannot be reused yet."""
    if hasattr(os, "waitid"):
        os.waitid(os.P_PID, child.pid, os.WEXITED | os.WNOWAIT)


def leader_exited(child):
    """Report, without reaping, whether the child has exited."""
    if not hasattr(os, "waitid"):
        return False
    return os.waitid(os.P_PID, child.pid, os.WEXITED | os.WNOHANG | os.WNOWAIT) is not None


def signal_child(child, signum, own_group):
    """Signal the child, or its whole process group when it leads a session this reporter created."""
    if own_group:
        try:
            os.killpg(child.pid, signum)
        except ProcessLookupError:
            pass
    else:
        os.kill(child.pid, signum)


class Signals:
    """Own SIGINT/SIGTERM handling from before the child exists until its group is reaped.

    Without an owned group a signal is forwarded to the child. With one, the signal is sent to the
    group, given CANCEL_GRACE to end the leader, and then the whole group is killed. That bounds the
    abort below a caller's own TERM-to-KILL escalation even when a descendant ignores the signal or
    keeps stdout open. Every group signal is sent while the leader is still unreaped, so the group id
    cannot belong to anyone else. Once retire() is called nothing is signalled again.
    """

    def __init__(self):
        self.caught = []
        self.child = None
        self.own_group = False
        self.retired = False
        self.stopping = False
        self.previous = {}

    def install(self):
        self.previous = {sig: signal.signal(sig, self.handle) for sig in (signal.SIGINT, signal.SIGTERM)}

    def restore(self):
        for sig, handler in self.previous.items():
            signal.signal(sig, handler)
        self.previous = {}

    def attach(self, child, own_group):
        """Register the running child, and act at once on a signal that arrived before it existed."""
        self.child = child
        self.own_group = own_group
        if self.caught:
            self.deliver(self.caught[0])

    def retire(self):
        """Stop signalling. Call before the leader is reaped."""
        self.retired = True

    def handle(self, signum, _frame):
        self.caught.append(signum)
        self.deliver(signum)

    def deliver(self, signum):
        if self.child is None or self.retired:
            return
        if not self.own_group:
            signal_child(self.child, signum, False)
            return
        if self.stopping:
            return
        self.stopping = True
        signal_child(self.child, signum, True)
        deadline = time.monotonic() + CANCEL_GRACE
        while time.monotonic() < deadline and not leader_exited(self.child):
            time.sleep(0.01)
        signal_child(self.child, signal.SIGKILL, True)


def write_exactly(sink, data):
    """Write data in one call. A failed, refused or short write is an I/O failure, never a success."""
    try:
        written = sink.write(data)
    except OSError:
        raise CaptureIOError() from None
    if written != len(data):
        raise CaptureIOError()


def supervise(child, report, geo_raw=None, own_group=False, signals=None):
    """Pump the event stream. Return (returncode, caught signal).

    With own_group the child was started as the leader of its own session, so its pid is also its
    process group id. The leader stays unreaped until it is waited for here, so that group id cannot
    be reused while a signal or an abort kill is sent to it. Any failure, including a capture write
    or the final sink close, kills the group before the leader is reaped. An interrupted run keeps its
    interrupted result: capture errors after the signal are ignored. The sink is closed here on
    success and by the caller on every other path.
    """
    geo_bytes = 0
    owner = signals is None
    if owner:
        signals = Signals()
        signals.install()
    try:
        signals.attach(child, own_group)
        with child.stdout:
            for raw in iter(lambda: child.stdout.readline(MAX_LINE), b""):
                event = report.feed(raw)
                if signals.caught:
                    geo_raw = None  # interrupted: collect no more capture bytes
                if geo_raw is not None and event is not None and event.get("Package") in GEO_PACKAGES:
                    geo_bytes += len(raw)
                    if geo_bytes > GEO_RAW_LIMIT:
                        # A cap reached before any signal stays primary; afterwards the run is interrupted.
                        if not signals.caught:
                            raise CaptureLimitExceeded()
                        geo_raw = None
                    else:
                        try:
                            write_exactly(geo_raw, raw)
                        except CaptureIOError:
                            if not signals.caught:
                                raise
                            geo_raw = None
        wait_unreaped(child)
        if geo_raw is not None:
            try:
                geo_raw.close()
            except OSError:
                if not signals.caught:
                    raise CaptureIOError() from None
        signals.retire()
        returncode = child.wait()
    except BaseException:
        if own_group and not signals.retired:
            signal_child(child, signal.SIGKILL, True)
            # Disarm signalling before the wait reaps the leader, so a queued signal cannot reach a
            # reused process group.
            signals.retire()
            child.wait()
        raise
    finally:
        if owner:
            signals.restore()
    return returncode, signals.caught[0] if signals.caught else 0


def close_quietly(sink):
    """Close the private capture. A secondary failure never replaces the primary result."""
    if sink is not None:
        try:
            sink.close()
        except (OSError, ValueError):
            pass


def main(argv):
    command = go_command(argv)
    if command is None:
        sys.stderr.write("usage: integration-report.py GO test [flags] [packages]\n")
        return 2
    report = Report()
    raw_path = os.environ.get(GEO_RAW_ENV)
    sink = None
    if raw_path:
        path = Path(raw_path)
        temp_root = Path("/tmp")
        if (not path.is_absolute() or not path.name.startswith("speedtest-geo-")
                or not path.parent.resolve().is_relative_to(temp_root)):
            sys.stderr.write("integration-report: private geo capture must be under the local temp directory\n")
            return 2
        try:
            raw_fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
        except OSError:
            sys.stderr.write("integration-report: cannot create private geo capture\n")
            return 2
        try:
            sink = os.fdopen(raw_fd, "wb", buffering=0)
        except OSError:
            os.close(raw_fd)
            sys.stderr.write(GEO_RAW_IO_MESSAGE)
            return 127
    # Opt-in capture installs handling before the spawn; otherwise supervise registers it as before.
    signals = Signals() if sink is not None else None
    if signals is not None:
        signals.install()
    try:
        # Only raw capture owns a session, so its whole tree can be stopped on failure or cancellation.
        child = subprocess.Popen(command, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                                 start_new_session=sink is not None)
        returncode, signum = supervise(child, report, sink, own_group=sink is not None, signals=signals)
    except CaptureLimitExceeded:
        sys.stderr.write(GEO_RAW_CAP_MESSAGE)
        return 127
    except CaptureIOError:
        sys.stderr.write(GEO_RAW_IO_MESSAGE)
        return 127
    except OSError as error:
        if "child" in locals() and child.poll() is None:
            child.terminate()
            try:
                child.wait(timeout=5)
            except subprocess.TimeoutExpired:
                child.kill()
                child.wait()
        sys.stderr.write(f"integration-report: cannot run {sanitize(command[0])}: {error.strerror}\n")
        return 127
    finally:
        if signals is not None:
            signals.restore()
        close_quietly(sink)
    status, code = verdict(report, returncode, signum)
    sys.stdout.buffer.write(render(report, status, code).encode("ascii"))
    sys.stdout.buffer.flush()
    return code


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
