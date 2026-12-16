"""JOOST-203: the engineering policy forbids a suppression comment in production code.

AC1 reads the production sources and reports any that remains. AC3 reads the one exclusion that
replaced them and requires it to stay narrow: one linter, one file and one rule, with its reason
written beside it. The live probe behind AC3 - adding a weak primitive to that package makes
golangci-lint report one issue and removing it reports none - is recorded on the ticket, because
running the linter inside this stage would cost more than the stage's whole budget.
"""

from __future__ import annotations

import pathlib
import re
import unittest

ROOT = pathlib.Path(__file__).resolve().parents[2]
SUPPRESSIONS = re.compile(r"//\s*nolint|NOSONAR|phpcs:ignore|@phpstan-ignore|//\s*lint:ignore")
PRODUCTION = ("internal", "cmd")


def production_files() -> list[pathlib.Path]:
    files: list[pathlib.Path] = []
    for directory in PRODUCTION:
        for path in (ROOT / directory).rglob("*.go"):
            # The exclusions are judged on the path INSIDE the repository: this test also runs from a
            # worktree, whose own absolute path contains ".worktrees", and judging the absolute path
            # excluded every file and made the scan read nothing.
            relative = path.relative_to(ROOT).parts
            if path.name.endswith("_test.go") or ".worktrees" in relative or "testdata" in relative:
                continue
            files.append(path)
    if not files:
        raise AssertionError("no production Go file was read; the scan would pass having measured nothing")
    return files


class SuppressionTests(unittest.TestCase):
    def test_AC1_no_suppression_comment_in_production_sources(self):
        found = []
        for path in production_files():
            for number, line in enumerate(path.read_text(encoding="utf-8").splitlines(), start=1):
                if SUPPRESSIONS.search(line):
                    found.append(f"{path.relative_to(ROOT)}:{number}: {line.strip()}")
        self.assertEqual(found, [], "a suppression comment is not a solution; fix the finding or exclude it in the configuration with its reason")

    def test_AC3_the_replacement_exclusion_stays_narrow(self):
        config = (ROOT / ".golangci.yml").read_text(encoding="utf-8")
        block = re.search(
            r"#([^\n]*RFC 6238[^\n]*)\n\s*- linters:\n\s*- (\w+)\n\s*path: ([^\n]+)\n\s*text: (\w+)\n",
            config,
        )
        self.assertIsNotNone(block, "the gosec exclusion of internal/center/auth/totp.go moved or lost its reason")
        reason, linter, path_pattern, rule = block.group(1), block.group(2), block.group(3).strip(), block.group(4)
        self.assertIn("RFC 6238", reason)
        self.assertEqual(linter, "gosec")
        self.assertEqual(rule, "G505")
        # The path must select that one file and nothing beside it.
        matcher = re.compile(path_pattern)
        self.assertTrue(matcher.search("internal/center/auth/totp.go"))
        for neighbour in ("internal/center/auth/password.go", "internal/center/auth/service.go", "internal/center/server/auth_session.go"):
            self.assertIsNone(matcher.search(neighbour), f"the exclusion also covers {neighbour}")

    def test_AC3_the_configuration_excludes_no_other_rule_of_this_linter(self):
        config = (ROOT / ".golangci.yml").read_text(encoding="utf-8")
        gosec_blocks = re.findall(r"- linters:\n\s*- gosec\n((?:\s*\w+: [^\n]+\n)+)", config)
        self.assertEqual(len(gosec_blocks), 1, "there is exactly one gosec exclusion")
        self.assertIn("G505", gosec_blocks[0])


if __name__ == "__main__":
    unittest.main()
