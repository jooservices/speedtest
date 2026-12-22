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


class RepositoryChangelogTests(unittest.TestCase):
    def test_real_unreleased_section_is_valid(self):
        tool = runpy.run_path(str(SCRIPT))
        text = (SCRIPT.parents[1] / "CHANGELOG.md").read_bytes().decode("utf-8")
        try:
            _, body, _ = tool["sections"](text)
            self.assertIsInstance(tool["entries"](body), dict)
        except ValueError as error:
            self.fail(f"CHANGELOG.md Unreleased section is invalid: {error}")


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

    def changelog(self, *args, base="base", success=True):
        return self.run_tool(sys.executable, str(SCRIPT), base, *args, success=success)

    def test_AC1_fresh_cycle_keeps_the_published_bytes(self):
        module = runpy.run_path(str(SCRIPT))
        header, body, history = module["sections"]((HEADER + HISTORY).decode())
        self.assertEqual(module["entries"](body), {})
        self.assertEqual((header + module["render"]({}) + history).encode(), HEADER + HISTORY)

    def test_AC1_AC2_reconcile_a_real_conflict_in_both_orders_and_keep_history(self):
        self.git("merge", "one", success=False)
        self.assertIn(b"<<<<<<<", self.file.read_bytes())
        self.assertEqual(self.changelog(":2", ":3", "--assemble").stdout, BOTH)
        self.file.write_bytes(BOTH)
        checked = self.changelog(":2", ":3", "--working-tree", *CHECK, base=":1")
        self.assertIn(b"working tree", checked.stdout)
        self.git("merge", "--abort")
        for refs in (("one", "two"), ("two", "one"), ("one", "two", "one")):
            with self.subTest(refs=refs):
                actual = self.changelog(*refs, "--assemble").stdout
                self.assertEqual(actual, BOTH)
                self.assertEqual(actual.count(FIXED), 2)  # once in Unreleased, once in history
                tail = actual[actual.index(b"## [1.1.0]") :]
                self.assertEqual(hashlib.sha256(tail).digest(), hashlib.sha256(HISTORY).digest())
                self.file.write_bytes(actual)
                self.assertIn(b"matches 2 tickets", self.changelog(*refs, "--working-tree", *CHECK).stdout)
                self.assertEqual(self.file.read_bytes(), BOTH)
        self.save(BOTH)
        self.assertEqual(self.changelog("HEAD", "--assemble").stdout, BOTH)

    def test_AC2_reject_dropped_entry_even_when_ticket_set_unchanged(self):
        for bad in (BOTH.replace(FIRST, b""), BOTH.replace(CHANGED, b""), BOTH.replace(FIXED, FIXED * 2, 1)):
            with self.subTest(bad=bad):
                self.file.write_bytes(bad)
                result = self.changelog("one", "two", "--working-tree", *CHECK, success=False)
                self.assertIn(b"differs", result.stderr)
                self.assertEqual(self.file.read_bytes(), bad)

    def test_AC2_each_source_must_keep_every_base_entry_in_its_category(self):
        self.save(BOTH)
        self.git("branch", "reviewed")
        for bad, category in (
            (BOTH.replace(FIRST, b""), b"Fixed"),
            (BOTH.replace(CHANGED, b""), b"Changed"),
            (BOTH.replace(b"### Changed", b"### Added"), b"Changed"),
        ):
            with self.subTest(bad=bad):
                self.save(bad)
                result = self.changelog("reviewed", "HEAD", "--assemble", base="reviewed", success=False)
                self.assertIn(b"HEAD: missing base entry for JOOST-9 under " + category, result.stderr)
                self.assertEqual(result.stdout, b"")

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
            (BOTH.replace(FIRST, FIRST.replace(b"\n", b"\r\n")), b"LF line endings"),
            (BOTH.replace(b"First fix", "First\u2028fix".encode()), b"LF line endings"),
        ):
            with self.subTest(message=message):
                self.save(bad)
                result = self.changelog("one", "HEAD", "--assemble", success=False)
                self.assertIn(message, result.stderr)
                self.assertEqual(result.stdout, b"")

    def test_AC3_reject_missing_snapshot_and_mismatched_roster(self):
        self.assertIn(b"cannot read", self.changelog("unknown", "--assemble", success=False).stderr)
        result = self.changelog("two", "--candidate", "HEAD", "--check", "JOOST-9", success=False)
        self.assertIn(b"Missing tickets: ['JOOST-9']. Unexpected tickets: ['JOOST-10']", result.stderr)

    def test_AC3_verify_the_commit_even_when_the_working_tree_disagrees(self):
        self.file.write_bytes(BOTH)
        args = ("one", "two", "--candidate")
        self.assertIn(b"differs", self.changelog(*args, "HEAD", *CHECK, success=False).stderr)
        self.git("switch", "-qc", "candidate")
        self.save(BOTH)
        sha = self.git("rev-parse", "HEAD").stdout.strip()
        self.file.write_bytes(HEADER + HISTORY)
        result = self.changelog(*args, "candidate", *CHECK)
        self.assertIn(sha, result.stdout)
        self.assertEqual(result.stdout, self.changelog(*args, sha.decode(), *CHECK).stdout)
        self.assertEqual(self.file.read_bytes(), HEADER + HISTORY)

    def test_AC3_require_a_verification_target_and_roster(self):
        self.changelog("two", *CHECK, success=False)
        self.changelog("two", "--assemble", *CHECK, success=False)
        self.changelog("two", "--candidate", "HEAD", success=False)
        result = self.changelog("one", "two", "--candidate", ":0", *CHECK, success=False)
        self.assertIn(b"expected a committed candidate", result.stderr)
