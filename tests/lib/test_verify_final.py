"""Check the Speedtest delivery command without starting the real full suite."""
import fcntl
import os
import subprocess
import tempfile
import unittest
from pathlib import Path

GATE = Path(__file__).resolve().parents[2] / "scripts" / "verify-final.sh"

RECORDER = """#!/usr/bin/env bash
set -eu
echo "$*" >> "$WORKSPACES_ROOT/calls"
case "$*" in
    quick)
        for stage in lint test-matrix; do
            case "$CASE" in
                fail-"$stage") echo "$stage: FAILED (0.1s)"; exit 6 ;;
                skip-"$stage") echo "$stage: SKIPPED (0.0s)" ;;
                *) echo "$stage: OK (0.1s)" ;;
            esac
        done
        if [[ $CASE == change ]]; then git commit -qm changed --allow-empty; fi
        if [[ $CASE == dirty-after ]]; then touch changed; fi ;;
    "run lint --all"|"run test-matrix --all") exit "$FALLBACK" ;;
    final) exit "$FINAL" ;;
    *) exit 91 ;;
esac
"""


class VerifyFinalTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.repo = self.root / "project"
        self.repo.mkdir()
        self.env = {
            key: value for key, value in os.environ.items()
            if not key.startswith("GIT_")
        }
        self.env.update(WORKSPACES_ROOT=str(self.root), HOME=str(self.root))
        check = self.root / "scripts/dev/check"
        check.parent.mkdir(parents=True)
        check.write_text(RECORDER)
        check.chmod(0o700)
        for args in (["init", "-q"], ["config", "user.name", "Fixture"],
                     ["config", "user.email", "fixture@example.invalid"],
                     ["commit", "-qm", "start", "--allow-empty"]):
            subprocess.run(["git", *args], cwd=self.repo, env=self.env, check=True)

    def verify(self, case, code, calls, *args, fallback=0, final=0):
        log = self.root / "calls"
        log.write_text("")
        env = dict(self.env, CASE=case, FALLBACK=str(fallback), FINAL=str(final))
        run = subprocess.run(["bash", str(GATE), *args], env=env, cwd=self.repo,
                             text=True, capture_output=True, timeout=10)
        self.assertEqual(run.returncode, code, run.stdout + run.stderr)
        self.assertEqual(log.read_text().splitlines(), calls)

    def test_AC1_failed_quick_stage_stops_before_final(self):
        for stage in ("lint", "test-matrix"):
            with self.subTest(stage=stage):
                self.verify("fail-" + stage, 6, ["quick"])

    def test_AC2_filtered_stages_must_pass_in_full(self):
        for stage in ("lint", "test-matrix"):
            with self.subTest(stage=stage):
                calls = ["quick", f"run {stage} --all"]
                self.verify("skip-" + stage, 9, calls, fallback=9)
                self.verify("skip-" + stage, 0, [*calls, "final"])

    def test_AC2_occupied_slot_does_not_start_a_second_round(self):
        with (self.repo / ".git" / "speedtest-final.lock").open("w") as held:
            fcntl.flock(held, fcntl.LOCK_EX)
            self.verify("normal", 1, [])

    def test_AC2_dirty_at_entry_never_starts(self):
        (self.repo / "changed").touch()
        self.verify("normal", 1, [])

    def test_AC2_dirty_after_quick_never_starts_final(self):
        self.verify("dirty-after", 1, ["quick"])

    def test_AC2_revision_change_never_starts_final(self):
        self.verify("change", 1, ["quick"])

    def test_AC3_clean_candidate_runs_final_once_and_propagates_failure(self):
        self.verify("normal", 0, ["quick", "final"])
        self.verify("normal", 6, ["quick", "final"], final=6)

    def test_AC3_preflight_alone_never_runs_final(self):
        self.verify("normal", 0, ["quick"], "--preflight-only")
