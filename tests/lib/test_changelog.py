"""JOOST-233. Replay two independent writers in a disposable Git repository."""

import hashlib
import os
import runpy
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

SCRIPT = Path(__file__).resolve().parents[2] / "scripts" / "changelog.py"
HEADER = b"# Changelog\n\n## [Unreleased]\n\n"
HISTORY = b"## [1.1.0] - 2026-12-16\n\n### Fixed\n- Previous fix.\n\n## [1.0.0] - 2026-11-06\n"
FIRST = b"- JOOST-9: First fix.\n"
SECOND = b"- JOOST-10: Second fix.\n"
CHANGED = b"### Changed\n- JOOST-9: Same ticket, different category.\n\n"
FIXED = b"### Fixed\n"
BOTH = HEADER + CHANGED + FIXED + SECOND + FIRST + b"\n" + HISTORY
CHECK = ("--check", "JOOST-9", "JOOST-10")


class ChangelogTests(unittest.TestCase):
    def run_tool(self, *args, success=True):
        result = subprocess.run(args, cwd=self.root, env=self.env, capture_output=True, check=False, timeout=10)
        self.assertEqual(result.returncode == 0, success, result.stderr.decode())
        return result

    def git(self, *args, success=True):
        return self.run_tool("git", *args, success=success)

    def save(self, contents):
        self.file.write_bytes(contents)
        self.git("add", "CHANGELOG.md")
        self.git("commit", "-qm", "fixture")

    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name)
        self.file = self.root / "CHANGELOG.md"
        self.env = {key: value for key, value in os.environ.items() if not key.startswith("GIT_")}
        self.env.update(GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull)
        self.git("init", "-q", "-b", "base")
        self.git("config", "user.name", "Test")
        self.git("config", "user.email", "test@example.invalid")
        self.save(HEADER + HISTORY)
        self.git("switch", "-qc", "one")
        self.save(HEADER + FIXED + FIRST + b"\n" + CHANGED + HISTORY)
        self.git("switch", "-qc", "two", "base")
        self.save(HEADER + FIXED + SECOND + b"\n" + HISTORY)

    def changelog(self, *args, success=True):
        return self.run_tool(sys.executable, str(SCRIPT), "base", *args, success=success)

    def test_AC1_fresh_cycle_keeps_the_published_bytes(self):
        module = runpy.run_path(str(SCRIPT))
        header, body, history = module["sections"]((HEADER + HISTORY).decode())
        self.assertEqual(module["entries"](body), {})
        self.assertEqual((header + module["render"]({}) + history).encode(), HEADER + HISTORY)

    def test_AC1_AC2_reconcile_a_real_conflict_in_both_orders_and_keep_history(self):
        self.git("merge", "one", success=False)
        self.assertIn(b"<<<<<<<", self.file.read_bytes())
        self.assertEqual(self.changelog(":2", ":3", "--assemble").stdout, BOTH)
        self.git("merge", "--abort")
        for refs in (("one", "two"), ("two", "one"), ("one", "two", "one")):
            with self.subTest(refs=refs):
                actual = self.changelog(*refs, "--assemble").stdout
                self.assertEqual(actual, BOTH)
                self.assertEqual(actual.count(FIXED), 2)  # once in Unreleased, once in history
                tail = actual[actual.index(b"## [1.1.0]") :]
                self.assertEqual(hashlib.sha256(tail).digest(), hashlib.sha256(HISTORY).digest())
                self.file.write_bytes(actual)
                self.assertIn(b"matches 2 tickets", self.changelog(*refs, *CHECK).stdout)
                self.assertEqual(self.file.read_bytes(), BOTH)
        self.save(BOTH)
        self.assertEqual(self.changelog("HEAD", "--assemble").stdout, BOTH)

    def test_AC2_reject_dropped_entry_even_when_ticket_set_unchanged(self):
        for bad in (BOTH.replace(FIRST, b""), BOTH.replace(CHANGED, b""), BOTH.replace(FIXED, FIXED * 2, 1)):
            with self.subTest(bad=bad):
                self.file.write_bytes(bad)
                self.assertIn(b"differs", self.changelog("one", "two", *CHECK, success=False).stderr)
                self.assertEqual(self.file.read_bytes(), bad)

    def test_AC2_refuse_malformed_or_conflicting_sources(self):
        for bad, message in (
            (BOTH.replace(FIXED, FIXED * 2, 1), b"duplicate heading"),
            (BOTH.replace(FIRST, FIRST * 2), b"Duplicate entry"),
            (BOTH.replace(CHANGED + FIXED, b""), b"Expected a category"),
            (BOTH.replace(FIRST, b"- Invalid.\n"), b"Expected a category"),
            (BOTH.replace(HEADER, b""), b"Expected one"),
            (BOTH.replace(HEADER, HEADER * 2), b"Expected one"),
            (BOTH.replace(HISTORY, b""), b"Expected one"),
            (BOTH.replace(b"First fix", b"Different fix"), b"Conflicting entries"),
            (BOTH.replace(b"Previous fix", b"Modified"), b"history differs"),
        ):
            with self.subTest(message=message):
                self.save(bad)
                result = self.changelog("one", "HEAD", "--assemble", success=False)
                self.assertIn(message, result.stderr)
                self.assertEqual(result.stdout, b"")

    def test_AC3_reject_missing_snapshot_and_mismatched_roster(self):
        self.assertIn(b"cannot read", self.changelog("unknown", "--assemble", success=False).stderr)
        result = self.changelog("two", "--check", "JOOST-9", success=False)
        self.assertIn(b"Missing tickets: ['JOOST-9']. Unexpected tickets: ['JOOST-10']", result.stderr)
