import importlib.util
import io
import json
import re
import unittest
from contextlib import redirect_stdout
from pathlib import Path
from tempfile import TemporaryDirectory


ROOT = Path(__file__).resolve().parents[2]
SCRIPT = ROOT / "scripts" / "check-target-runners.py"
SPEC = importlib.util.spec_from_file_location("check_target_runners", SCRIPT)
assert SPEC and SPEC.loader
check_target_runners = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(check_target_runners)


def write_repo(root: Path, makefile: str, workflows: dict[str, str] | None = None, project: dict | None = None) -> None:
    (root / "Makefile").write_text(makefile, encoding="utf-8")
    workflow_dir = root / ".github" / "workflows"
    workflow_dir.mkdir(parents=True)
    for name, text in (workflows or {}).items():
        (workflow_dir / name).write_text(text, encoding="utf-8")
    project_dir = root / ".ai"
    project_dir.mkdir()
    (project_dir / "project.json").write_text(json.dumps(project or {"stages": []}), encoding="utf-8")


class CheckTargetRunnerTests(unittest.TestCase):
    def test_AC2_the_five_unrun_targets_fail_and_are_named(self):
        makefile = "\n".join(
            [
                "test-install-systemd:",
                "\tbash tests/install-systemd/run.sh",
                "perf:",
                "\tnode tests/perf/dashboard.mjs",
                "test-timing:",
                "\tpython3 scripts/test-timing.py",
                "test-db:",
                "\tgo test ./internal/center/db",
                "integration-e2e:",
                "\tgo test -tags integration ./...",
                "",
            ]
        )
        with TemporaryDirectory() as directory:
            root = Path(directory)
            write_repo(root, makefile)
            missing, targets = check_target_runners.orphan_check_targets(root)

        self.assertEqual(
            targets,
            ["test-install-systemd", "perf", "test-timing", "test-db", "integration-e2e"],
        )
        self.assertEqual(missing, targets)

    def test_AC2_a_check_target_added_with_no_runner_is_named(self):
        makefile = "test-kept:\n\techo kept\n\ntest-added:\n\techo added\n"
        workflow = "jobs:\n  tests:\n    steps:\n      - name: Kept\n        run: make test-kept\n"
        with TemporaryDirectory() as directory:
            root = Path(directory)
            write_repo(root, makefile, {"tests.yml": workflow})
            missing, _ = check_target_runners.orphan_check_targets(root)
            stdout = io.StringIO()
            with redirect_stdout(stdout):
                code = check_target_runners.main([str(root)])

        self.assertEqual(missing, ["test-added"])
        self.assertEqual(code, 1)
        self.assertIn("test-added", stdout.getvalue())

    def test_a_longer_goal_does_not_run_the_shorter_target(self):
        makefile = "test-install:\n\techo short\n\ntest-install-systemd:\n\techo long\n"
        workflow = "jobs:\n  tests:\n    steps:\n      - run: make test-install-systemd\n"
        with TemporaryDirectory() as directory:
            root = Path(directory)
            write_repo(root, makefile, {"tests.yml": workflow})
            missing, _ = check_target_runners.orphan_check_targets(root)

        self.assertEqual(missing, ["test-install"])

    def test_perf_in_the_commit_regex_is_not_a_runner(self):
        makefile = "perf:\n\techo load\n\nlint:\n\techo lint\n"
        project = {
            "commitMessage": {"regex": "feat|perf|test"},
            "stages": [{"name": "lint", "cmd": "make lint", "changedCmd": "make lint"}],
        }
        with TemporaryDirectory() as directory:
            root = Path(directory)
            write_repo(root, makefile, project=project)
            missing, _ = check_target_runners.orphan_check_targets(root)

        self.assertEqual(missing, ["perf"])

    def test_a_makefile_dependency_is_not_a_runner(self):
        makefile = "ci: test-orphan\n\ntest-orphan:\n\techo no\n"
        workflow = "jobs:\n  tests:\n    steps:\n      - run: make ci\n"
        with TemporaryDirectory() as directory:
            root = Path(directory)
            write_repo(root, makefile, {"tests.yml": workflow})
            missing, _ = check_target_runners.orphan_check_targets(root)

        self.assertEqual(missing, ["test-orphan"])

    def test_a_multiline_run_and_a_stage_command_are_runners(self):
        makefile = "test-matrix:\n\techo matrix\n\ntest-timing:\n\techo timing\n"
        workflow = "jobs:\n  tests:\n    steps:\n      - run: |\n          make test-matrix\n          node scripts/e2e-scenarios.mjs\n"
        project = {"stages": [{"name": "timing", "cmd": "make test-timing"}]}
        with TemporaryDirectory() as directory:
            root = Path(directory)
            write_repo(root, makefile, {"tests.yml": workflow}, project)
            missing, targets = check_target_runners.orphan_check_targets(root)
            stdout = io.StringIO()
            with redirect_stdout(stdout):
                code = check_target_runners.main([str(root)])

        self.assertEqual(targets, ["test-matrix", "test-timing"])
        self.assertEqual(missing, [])
        self.assertEqual(code, 0)
        self.assertIn("all 2 have a runner", stdout.getvalue())

    def test_AC1_repository_check_targets_have_a_runner_or_do_not_exist(self):
        missing, targets = check_target_runners.orphan_check_targets(ROOT)
        self.assertEqual(missing, [])
        for name in ("test-db", "perf", "integration-e2e"):
            self.assertNotIn(name, targets)
        for name in ("test-install-systemd", "test-timing", "test-ui", "test-observability", "lint"):
            self.assertIn(name, targets)

    def test_AC1_systemd_installer_and_timing_run_where_their_cost_fits(self):
        workflows = "\n".join(check_target_runners.workflow_texts(ROOT))
        profile = json.loads((ROOT / ".ai" / "project.json").read_text(encoding="utf-8"))
        scripts = next(stage for stage in profile["stages"] if stage["name"] == "scripts")
        # The criterion asks that each target be run by a CI job OR a declared stage. The systemd installer
        # test runs as its own CI step rather than in the local stage, so the eight minutes of container work
        # stay off the final check every ticket pays for, and so the local stage keeps a command that matches
        # a CI step exactly, which tests/lib/test_ci_stages.py requires.
        self.assertEqual(scripts["cmd"], "make test-install test-docker-staging test-deploy-prod-fixtures")
        self.assertIn(scripts["cmd"], workflows)
        self.assertIn("make test-install-systemd", workflows)
        self.assertNotIn("test-install-systemd", scripts["cmd"])
        self.assertIn("make test-timing", workflows)
        self.assertIn("python3 scripts/check-target-runners.py", workflows)
        check_targets = next(stage for stage in profile["stages"] if stage["name"] == "check-targets")
        self.assertEqual(check_targets["cmd"], "python3 scripts/check-target-runners.py")

    def test_AC4_dashboard_load_is_a_dated_measurement(self):
        quality = (ROOT / "docs" / "quality.md").read_text(encoding="utf-8")
        operations = (ROOT / "docs" / "operations.md").read_text(encoding="utf-8")
        makefile = (ROOT / "Makefile").read_text(encoding="utf-8")
        self.assertIn("Measurement on staging, 2026-11-03", quality)
        self.assertIn("1,470 requests", quality)
        self.assertNotRegex(makefile, r"(?m)^perf:")
        self.assertNotIn("make perf", operations)
        self.assertNotIn("gate is p95 < 300 ms", operations)
        self.assertNotIn("CPU < 50%", operations)

    def test_AC1_makefile_changes_select_the_ui_runner_and_preserve_the_audit(self):
        profile = check_target_runners.load_project(ROOT)
        stage = next(s for s in profile["stages"] if s["name"] == "unit-ui")
        self.assertIn("Makefile", stage["when"])
        workflow = (ROOT / ".github/workflows/ui-tests.yml").read_text(encoding="utf-8")
        paths = workflow.split("pull_request:", 1)[1].split("concurrency:", 1)[0]
        self.assertIn("      - Makefile\n", paths)
        unit = workflow.split("  ui-unit:", 1)[1].split("  ui-smoke:", 1)[0]
        self.assertIn("id: install\n        run: npm ci", unit)
        self.assertIn("run: make test-ui", unit)
        self.assertIn("if: ${{ !cancelled() && steps.install.outcome == 'success' }}\n        run: npm audit", unit)
        self.assertNotIn("continue-on-error: true", unit)

    def test_AC2_an_orphan_cannot_prevent_the_history_scan(self):
        workflow = (ROOT / ".github/workflows/lint.yml").read_text(encoding="utf-8")
        scan = workflow.index("run: gitleaks git --no-banner --redact .")
        inventory = workflow.index("if: ${{ !cancelled() }}\n        run: python3 scripts/check-target-runners.py")
        self.assertLess(scan, inventory)

    def test_AC4_package_timing_budget_stays_and_ci_runs_it(self):
        quality = (ROOT / "docs" / "quality.md").read_text(encoding="utf-8")
        workflows = "\n".join(check_target_runners.workflow_texts(ROOT))
        self.assertIn("60-second", quality)
        self.assertIn("20-second", quality)
        self.assertIn("make test-timing", workflows)

    def test_AC2_space_indented_rules_count_but_recipe_lines_do_not(self):
        makefile = "  test-alone:\n\ttest-recipe:\n  test-first \\\n\ttest-second:\n"
        with TemporaryDirectory() as directory:
            root = Path(directory)
            write_repo(root, makefile)
            missing, targets = check_target_runners.orphan_check_targets(root)
        self.assertEqual(targets, ["test-alone", "test-first", "test-second"])
        self.assertEqual(missing, targets)

    def test_AC2_a_continued_rule_header_still_enters_the_inventory(self):
        # A header written over two lines defines both targets, and make's own continuation rule is
        # the only reason the second line is indented. Reading the lines separately found neither,
        # so both could be added later with no runner while the check reported success.
        makefile = "test-one \\\n\ttest-two:\n\techo both\n"
        self.assertEqual(check_target_runners.check_target_names(makefile), ["test-one", "test-two"])
        with TemporaryDirectory() as directory:
            root = Path(directory)
            write_repo(root, makefile, {"ci.yml": "jobs:\n  t:\n    steps:\n      - run: make test-one\n"})
            missing, targets = check_target_runners.orphan_check_targets(root)
        self.assertEqual(targets, ["test-one", "test-two"])
        self.assertEqual(missing, ["test-two"])

    def test_AC2_a_goal_of_another_command_is_not_a_runner(self):
        # Only the goals of make's own command count. A word after a separator belongs to the next
        # program, so a target named there is still an orphan.
        self.assertEqual(check_target_runners.make_goals("make lint && echo test-added"), {"lint"})
        self.assertEqual(check_target_runners.make_goals("make lint; echo ok"), {"lint"})
        self.assertEqual(check_target_runners.make_goals("make test-matrix | tee log"), {"test-matrix"})
        self.assertEqual(check_target_runners.make_goals("make lint test-added"), {"lint", "test-added"})
        makefile = "test-added:\n\techo added\n"
        workflow = "jobs:\n  t:\n    steps:\n      - run: make lint && echo test-added\n"
        with TemporaryDirectory() as directory:
            root = Path(directory)
            write_repo(root, makefile, {"ci.yml": workflow})
            missing, _ = check_target_runners.orphan_check_targets(root)
        self.assertEqual(missing, ["test-added"])

    def test_AC2_a_redirection_does_not_hide_the_goals_after_it(self):
        # The shell gives make everything but the redirection and its operand, so a target named
        # after one is run and must not be reported as an orphan.
        self.assertEqual(check_target_runners.make_goals("make > /tmp/check.log test-added"), {"test-added"})
        makefile = "test-added:\n\techo added\n"
        workflow = "jobs:\n  t:\n    steps:\n      - run: make > /tmp/check.log test-added\n"
        with TemporaryDirectory() as directory:
            root = Path(directory)
            write_repo(root, makefile, {"ci.yml": workflow})
            missing, _ = check_target_runners.orphan_check_targets(root)
        self.assertEqual(missing, [])

    def test_AC2_each_make_command_contributes_its_own_goals(self):
        workflow = "jobs:\n  ci:\n    steps:\n      - run: make lint&&(make test-one); echo test-orphan\n"
        project = {"stages": [{"cmd": "make test-two || echo 'make test-orphan' ; make > log test-three"}]}
        invoked = check_target_runners.invoked_targets([workflow], project)
        self.assertEqual(invoked, {"lint", "test-one", "test-two", "test-three"})

    def test_AC2_quoted_commands_are_not_runners(self):
        script = "echo 'x; make test-in-quote' && make test-real | tee log # make test-comment"
        self.assertEqual(check_target_runners.make_goals(script), {"test-real"})
        self.assertEqual(check_target_runners.make_goals('echo "&&" make test-hidden'), set())
        self.assertEqual(check_target_runners.make_goals('make "test-real" EXTRA="x; make test-hidden"'), {"test-real"})

    def test_AC2_preview_or_query_does_not_run_a_check(self):
        for option in ("-n", "-skn", "-nB", "-nj2", "--dry-run", "--dry", "--just-print", "--recon",
                       "-q", "-sq", "--question", "-t", "--touch", "-h", "--help", "-v", "--version"):
            with self.subTest(option=option):
                # Options also apply to goals that precede them, but only within this invocation.
                command = f"make lint && make test-first {option} test-last; make test-real"
                self.assertEqual(check_target_runners.make_goals(command), {"lint", "test-real"})

    def test_AC2_make_option_values_and_assignments_are_not_flags(self):
        for options in ("-sIinclude", "-finput.mk", "-Ctenant", "-Onone", "--quiet",
                        "--no-print-directory", "-sC test-other", "ARGS=-n", "-j2"):
            with self.subTest(options=options):
                self.assertEqual(check_target_runners.make_goals(f"make {options} test-real"), {"test-real"})
        self.assertIn("test-real", check_target_runners.make_goals("make -- -n test-real"))

    def test_AC2_assume_old_excludes_only_the_suppressed_goal_in_that_command(self):
        for option in ("-o test-off", "-sotest-off", "--assume-old=test-off", "--old-file test-off",
                       "--assume-o=test-off", "--old test-off", "-o ./test-off"):
            with self.subTest(option=option):
                command = f"make test-off {option} test-real"
                self.assertEqual(check_target_runners.make_goals(command), {"test-real"})
                self.assertEqual(check_target_runners.make_goals(command + "; make test-off"), {"test-off", "test-real"})

    def test_AC2_dry_run_alone_leaves_a_named_orphan(self):
        workflow = "jobs:\n  t:\n    steps:\n      - run: make -n test-orphan\n"
        project = {"stages": [{"cmd": "make --question test-orphan"}]}
        with TemporaryDirectory() as directory:
            root = Path(directory)
            write_repo(root, "test-orphan:\n\tfalse\n", {"ci.yml": workflow}, project)
            stdout = io.StringIO()
            with redirect_stdout(stdout):
                code = check_target_runners.main([str(root)])
        self.assertEqual(code, 1)
        self.assertIn("test-orphan", stdout.getvalue())

    def test_AC2_a_make_variable_after_a_separator_is_a_runner(self):
        script = "make lint || $(MAKE) -C build test-fallback"
        self.assertEqual(check_target_runners.make_goals(script), {"lint", "test-fallback"})

    def test_AC2_a_hash_comments_only_at_an_unquoted_unescaped_word_start(self):
        goals = check_target_runners.make_goals
        self.assertEqual(goals("make lint # make test-comment"), {"lint"})
        self.assertEqual(goals("make lint;# make test-comment"), {"lint"})
        self.assertEqual(goals("curl http://example.test/#frag && make test-real"), {"test-real"})
        self.assertEqual(goals("make test-added#suffix"), {"test-added#suffix"})
        self.assertEqual(goals(r"make \#test-escaped"), {"#test-escaped"})
        self.assertEqual(goals("make 'a #b' test-real"), {"a #b", "test-real"})
        workflow = "jobs:\n  t:\n    steps:\n      - run: make test-added#suffix\n"
        with TemporaryDirectory() as directory:
            root = Path(directory)
            write_repo(root, "test-added:\n\techo added\n", {"ci.yml": workflow})
            missing, _ = check_target_runners.orphan_check_targets(root)
        self.assertEqual(missing, ["test-added"])

    def test_AC2_an_escaped_space_keeps_a_following_hash_in_the_word(self):
        goals = check_target_runners.make_goals
        self.assertEqual(goals("echo escaped\\ #word; make test-ok"), {"test-ok"})
        self.assertEqual(goals("echo escaped\\ #word\nmake test-ok"), {"test-ok"})
        self.assertEqual(goals("make test-ok \\\n# comment\n"), {"test-ok"})
        self.assertEqual(goals("make lint # make test-comment"), {"lint"})

    def test_AC2_an_arithmetic_shift_is_not_a_heredoc(self):
        goals = check_target_runners.make_goals
        self.assertEqual(goals("echo $((1 << 2))\nmake test-ok"), {"test-ok"})
        self.assertEqual(goals("x=$(( (1 << 2) + 1 ))\nmake test-ok"), {"test-ok"})
        self.assertEqual(goals("((n = 1 << 2))\nmake test-ok"), {"test-ok"})
        self.assertEqual(goals("echo $((1 << 2)) <<EOF\nmake test-body\nEOF\nmake test-after"), {"test-after"})

    def test_AC2_yaml_key_lines_with_odd_whitespace(self):
        workflow = "jobs:\n  t:\n    steps:\n      -\t run :   \n      - run:\t make test-tab\n      - run:" + " " * 5000 + "x"
        self.assertEqual(check_target_runners.invoked_targets([workflow], {}), {"test-tab"})

    def test_AC2_heredoc_bodies_are_data_and_commands_resume_after_them(self):
        goals = check_target_runners.make_goals
        quoted = "cat <<'EOF'\nmake test-body\nEOF\nmake test-after"
        self.assertEqual(goals(quoted), {"test-after"})
        self.assertEqual(goals('cat <<"EOF" > f\nmake test-body\nEOF\nmake test-after'), {"test-after"})
        self.assertEqual(goals("cat <<-EOF\n\tmake test-body\n\tEOF\nmake test-after"), {"test-after"})
        self.assertEqual(goals("cat <<A <<B\nmake test-a\nA\nmake test-b\nB\nmake test-after"), {"test-after"})
        self.assertEqual(goals("make test-one <<EOF\nmake test-body\nEOF\nmake test-two"), {"test-one", "test-two"})
        self.assertEqual(goals("cat <<EOF\n  EOF\nmake test-body\nEOF\nmake test-after"), {"test-after"})
        self.assertEqual(goals("cat <<EOF # make test-comment\nmake test-body\nEOF\nmake test-after"), {"test-after"})

    def test_AC2_joined_heredoc_delimiter_words_are_decoded(self):
        goals = check_target_runners.make_goals
        self.assertEqual(goals("cat <<'E'OF\nmake test-body\nEOF\nmake test-x"), {"test-x"})
        self.assertEqual(goals('cat <<"E"\'O\'F\nmake test-body\nEOF\nmake test-x'), {"test-x"})
        self.assertEqual(goals("cat <<-'E'OF\n\tmake test-body\n\tEOF\nmake test-x"), {"test-x"})
        self.assertEqual(goals("cat <<'A'1 <<B\\2\nmake test-a\nA1\nmake test-b\nB2\nmake test-x"), {"test-x"})
        self.assertEqual(goals("cat <<'E O'F\nmake test-body\nE OF\nmake test-x"), {"test-x"})
        self.assertEqual(goals("cat <<E\\ OF\nmake test-body\nE OF\nmake test-x"), {"test-x"})
        self.assertEqual(goals("cat <<\\EOF\nmake test-body\nEOF\nmake test-x"), {"test-x"})
        # The raw text of the word is not the delimiter, so this body line does not end the document.
        self.assertEqual(goals("cat <<'E'OF\n'E'OF\nmake test-body\nEOF\nmake test-x"), {"test-x"})

    def test_AC2_an_escaped_newline_joins_words_without_a_space(self):
        goals = check_target_runners.make_goals
        self.assertEqual(goals("make test-\\\nreal"), {"test-real"})
        self.assertEqual(goals("make test-one \\\n  test-two"), {"test-one", "test-two"})
        self.assertEqual(goals("make test-one\\\n test-two"), {"test-one", "test-two"})
        self.assertEqual(goals("echo a\\\\\nmake test-real"), {"test-real"})
        self.assertEqual(goals("make 'a\\' test-real\\\n-more"), {"a\\", "test-real-more"})

    def test_AC2_a_backslash_then_space_before_newline_is_not_a_continuation(self):
        # The space is escaped, so the next line starts a new command and does not extend the goal.
        goals = check_target_runners.make_goals
        self.assertEqual(goals("make test-\\ \nreal"), {"test- "})
        self.assertNotIn("test-real", goals("make test-\\  \nreal"))

    def test_AC2_an_escaped_newline_inside_double_quotes_joins_the_word(self):
        goals = check_target_runners.make_goals
        # Bash removes backslash-newline inside double quotes; single quotes keep it literal.
        self.assertEqual(goals('make "test-\\\nreal"'), {"test-real"})
        self.assertEqual(goals("make 'test-\\\nreal'"), {"test-\\ real"})
        # An even run of backslashes is literal, so the line break is data and not a continuation.
        self.assertNotIn("test-real", goals('make "test-\\\\\nreal"'))

    def test_AC2_a_folded_run_keeps_blank_and_indented_line_breaks(self):
        def targets(*body: str, header: str = ">") -> set[str]:
            lines = ["jobs:", "  t:", "    steps:", f"      - run: {header}", *(f"          {b}" if b else "" for b in body)]
            return check_target_runners.invoked_targets(["\n".join(lines) + "\n"], {})

        self.assertEqual(targets("make test-a", "", "make test-b"), {"test-a", "test-b"})
        self.assertEqual(targets("make test-a", "  --flag", "make test-b"), {"test-a", "test-b"})
        self.assertEqual(targets("make test-a", "", "  make test-b"), {"test-a", "test-b"})
        self.assertEqual(targets("echo", "  make test-in-indent", "make test-b"), {"test-in-indent", "test-b"})
        self.assertEqual(targets("make", "test-folded"), {"test-folded"})
        self.assertEqual(targets("make", "test-folded", header=">- # fold"), {"test-folded"})
        self.assertEqual(targets("make test-a", "", "", "make test-b", header=">+ # keep"), {"test-a", "test-b"})
        self.assertEqual(check_target_runners._fold(["make", "test-a", "", "echo", "  x", "make"]), "make test-a\necho\n  x\nmake")

    def test_AC2_a_quoted_run_drops_the_yaml_comment_before_unquoting(self):
        def targets(value: str) -> set[str]:
            return check_target_runners.invoked_targets([f"jobs:\n  t:\n    steps:\n      - run: {value}\n"], {})

        self.assertEqual(targets('"make test-real" # CI check'), {"test-real"})
        self.assertEqual(targets("'make test-real' # CI check"), {"test-real"})
        self.assertEqual(targets("'make test-real'  #no-space"), {"test-real"})
        self.assertEqual(targets("'make test-real' # it's 'quoted'"), {"test-real"})
        self.assertEqual(targets('"make test-real" # "quoted"'), {"test-real"})
        self.assertEqual(targets('"make test-a#b"'), {"test-a#b"})
        self.assertEqual(targets("'make \"x #y\" test-real' # note"), {"x #y", "test-real"})
        self.assertEqual(targets('"make \\"a # b\\" test-real" # note'), {"a # b", "test-real"})
        self.assertEqual(targets("""'make "it\'\'s" test-real' # note"""), {"it's", "test-real"})

    def test_AC2_multiline_quoted_data_is_not_a_command(self):
        goals = check_target_runners.make_goals
        self.assertEqual(goals('echo "first\nmake test-quoted\nlast"\nmake test-after'), {"test-after"})
        self.assertEqual(goals("echo 'a\n# b\nmake test-quoted'; make test-after"), {"test-after"})

    def test_AC2_a_heredoc_in_a_workflow_run_block_is_skipped(self):
        workflow = (
            "jobs:\n  t:\n    steps:\n      - run: |\n          cat <<'EOF'\n          make test-body\n"
            "          EOF\n          make test-real\n"
        )
        self.assertEqual(check_target_runners.invoked_targets([workflow], {}), {"test-real"})

    def test_AC2_only_a_step_run_key_is_a_runner(self):
        workflow = "\n".join([
            "# run: make test-comment",
            "jobs:",
            "  t:",
            "    env:",
            "      run: make test-env",
            "    steps:",
            "      - name: Example",
            "        env:",
            "          run: make test-step-env",
            "        with:",
            "          run: make test-with",
            "          script: |",
            "            - run: make test-embedded",
            "            run: make test-embedded-too",
            "          note: 'text",
            "            run: make test-quoted'",
            "      - run: make test-real",
            "        shell: bash",
            "      - name: Folded",
            "        run: >-",
            "          make",
            "          test-folded",
            "        env:",
            "          run: make test-after-folded",
            "      - name: Literal",
            "        run: |",
            "          make test-literal && echo ok",
            "          make test-second",
            "  other:",
            "    steps:",
            "    - run: make test-same-indent",
            "",
        ])
        self.assertEqual(
            check_target_runners.invoked_targets([workflow], {}),
            {"test-real", "test-folded", "test-literal", "test-second", "test-same-indent"},
        )

    def test_AC2_the_real_ui_recipe_runs_unit_tests_and_coverage(self):
        # The workflow only names "make test-ui", so the recipe itself must run both commands.
        def recipe(makefile: str) -> list[str]:
            lines = makefile.splitlines()
            start = lines.index("test-ui:") + 1
            body = []
            for line in lines[start:]:
                if line and not line.startswith("\t"):
                    break
                body.append(line.strip())
            return body

        def runs_both(commands: list[str]) -> bool:
            return "npm test" in commands and "npm run test:coverage" in commands

        self.assertTrue(runs_both(recipe((ROOT / "Makefile").read_text(encoding="utf-8"))))
        for body in ("@true", "echo npm test\n\techo npm run test:coverage", "npm test", "npm run test:coverage",
                     "npm test || true\n\tnpm run test:coverage || true", "-npm test\n\t-npm run test:coverage"):
            with self.subTest(body=body):
                self.assertFalse(runs_both(recipe(f"test-ui:\n\t{body}\n\nlint:\n\tnpm test\n")))

    def test_AC1_every_documented_make_command_exists(self):
        # A document that names a retired target sends a developer to "No rule to make target".
        makefile = (ROOT / "Makefile").read_text(encoding="utf-8")
        defined = set(check_target_runners.makefile_targets(makefile))
        documented: dict[str, list[str]] = {}
        for relative in ("README.md", "docs/development.md", "docs/quality.md", "docs/operations.md",
                         "migrations/README.md", "tests/perf/dashboard.mjs"):
            text = (ROOT / relative).read_text(encoding="utf-8")
            for match in re.finditer(r"make ([a-z][a-z0-9-]*)", text):
                documented.setdefault(match.group(1), []).append(relative)
        unknown = {name: sorted(set(files)) for name, files in documented.items() if name not in defined}
        self.assertEqual(unknown, {})

    def test_AC3_quality_doc_names_the_docker_cli_failure(self):
        quality = (ROOT / "docs" / "quality.md").read_text(encoding="utf-8")
        self.assertIn("FAIL: Docker CLI is required for the systemd installer test", quality)
        self.assertNotIn("SKIP", quality)


if __name__ == "__main__":
    unittest.main()
