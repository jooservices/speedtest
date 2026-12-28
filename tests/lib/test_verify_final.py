"""Check the Speedtest delivery command without starting the real full suite."""
import fcntl
import os
import shutil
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
        case "$CASE" in
            skip-lint-fail-matrix)
                printf '%s\n' 'test-matrix: FAILED (0.1s)' 'lint: SKIPPED (0.0s)'; exit 6 ;;
            skip-matrix-fail-lint)
                printf '%s\n' 'lint: FAILED (0.1s)' 'test-matrix: SKIPPED (0.0s)'; exit 6 ;;
        esac
        quick_status=0
        for stage in lint test-matrix; do
            case "$CASE" in
                fail-"$stage") echo "$stage: FAILED (0.1s)"; quick_status=6 ;;
                skip-"$stage"|skip-both) echo "$stage: SKIPPED (0.0s)" ;;
                *) echo "$stage: OK (0.1s)" ;;
            esac
        done
        if (( quick_status != 0 )); then exit "$quick_status"; fi
        if [[ $CASE == change ]]; then git commit -qm changed --allow-empty; fi
        if [[ $CASE == change-during-status ]]; then
            git commit-tree 'HEAD^{tree}' -p HEAD -m changed > "$WORKSPACES_ROOT/next-head"
        fi
        if [[ $CASE == dirty-after ]]; then touch changed; fi ;;
    "run lint --all"|"run test-matrix --all") exit "$FALLBACK" ;;
    final) printf '%s\n' "${E2E_EVIDENCE_ROOT:-}" > "$WORKSPACES_ROOT/evidence-root"; exit "$FINAL" ;;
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

    def test_AC2_failed_quick_still_runs_the_skipped_mandatory_stage(self):
        for skipped, failed in (("lint", "matrix"), ("test-matrix", "lint")):
            with self.subTest(skipped=skipped):
                short_name = skipped.removeprefix("test-")
                case = f"skip-{short_name}-fail-{failed}"
                calls = ["quick", f"run {skipped} --all"]
                self.verify(case, 6, calls)
                self.verify(case, 6, calls, fallback=9)

    def test_AC2_first_fallback_failure_still_runs_the_other_mandatory_stage(self):
        self.verify("skip-both", 9, ["quick", "run lint --all", "run test-matrix --all"], fallback=9)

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

    def test_AC2_revision_change_during_status_never_starts_final(self):
        git = self.root / "git"
        git.write_text("""#!/usr/bin/env bash
set -eu
next="$WORKSPACES_ROOT/next-head"
if [[ $1 == status && -f $next ]]; then
    "$REAL_GIT" update-ref HEAD "$(cat "$next")"
    rm "$next"
fi
exec "$REAL_GIT" "$@"
""")
        git.chmod(0o700)
        self.env.update(REAL_GIT=shutil.which("git"), PATH=f"{self.root}:{self.env['PATH']}")
        self.verify("change-during-status", 1, ["quick"])

    def test_AC3_clean_candidate_runs_final_once_and_propagates_failure(self):
        self.verify("normal", 0, ["quick", "final"])
        self.verify("normal", 6, ["quick", "final"], final=6)

    def test_JOOST_216_failed_final_retains_its_external_evidence_root(self):
        self.verify("normal", 6, ["quick", "final"], final=6)
        evidence_root = Path((self.root / "evidence-root").read_text().strip())
        self.assertTrue(evidence_root.is_absolute())
        self.assertTrue(evidence_root.is_relative_to(self.repo / ".git" / "ai-gates"))
        self.assertTrue(evidence_root.is_dir())

    def test_JOOST_216_successful_final_removes_its_owned_evidence_root(self):
        self.verify("normal", 0, ["quick", "final"])
        evidence_root = Path((self.root / "evidence-root").read_text().strip())
        self.assertTrue(evidence_root.is_relative_to(self.repo / ".git" / "ai-gates"))
        self.assertFalse(evidence_root.exists())

    def test_JOOST_216_empty_retained_root_allows_the_next_final(self):
        self.verify("normal", 6, ["quick", "final"], final=6)
        prior = Path((self.root / "evidence-root").read_text().strip())
        self.assertTrue(prior.is_dir())
        self.assertEqual(list(prior.iterdir()), [])

        self.verify("normal", 0, ["quick", "final"])
        current = Path((self.root / "evidence-root").read_text().strip())
        self.assertTrue(prior.is_dir())
        self.assertFalse(current.exists())

    def test_JOOST_216_missing_retention_directory_stops_before_final(self):
        (self.repo / ".git" / "ai-gates").write_text("occupied")
        self.verify("normal", 1, ["quick"])

    def test_JOOST_216_aggregate_run_count_refuses_new_final_until_reviewed_cleanup(self):
        parent = self.repo / ".git" / "ai-gates"
        for index in range(4):
            old = parent / f"speedtest-final.prior{index}"
            old.mkdir(parents=True)
            (old / "manifest.jsonl").write_text("review first")
        self.verify("normal", 1, ["quick"])
        self.assertEqual(len(list(parent.glob("speedtest-final.*"))), 4)
        shutil.rmtree(parent / "speedtest-final.prior0")
        self.verify("normal", 0, ["quick", "final"])
        self.assertEqual(len(list(parent.glob("speedtest-final.*"))), 3)

    def test_JOOST_216_aggregate_bytes_refuses_new_final_without_deleting_evidence(self):
        old = self.repo / ".git" / "ai-gates" / "speedtest-final.large"
        old.mkdir(parents=True)
        with (old / "image.png").open("wb") as stream:
            stream.truncate(256 * 1024 * 1024 + 1)
        self.verify("normal", 1, ["quick"])
        self.assertTrue((old / "image.png").is_file())

    def test_JOOST_216_aggregate_refuses_symlinked_root(self):
        parent = self.repo / ".git" / "ai-gates"
        parent.mkdir()
        outside = self.root / "outside"
        outside.mkdir()
        (parent / "speedtest-final.link").symlink_to(outside, target_is_directory=True)
        self.verify("normal", 1, ["quick"])
        self.assertTrue(outside.is_dir())

    def test_AC3_preflight_alone_never_runs_final(self):
        self.verify("normal", 0, ["quick"], "--preflight-only")
