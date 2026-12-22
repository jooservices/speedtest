#!/usr/bin/env python3
"""Prove the repository lint gate on isolated fixtures and keep docs/quality.md honest.

Go leaves a file starting with ``//go:build integration`` out of the default build,
so ``golangci-lint run`` never loads it and ``golangci-lint run --build-tags
integration`` does. Each fixture case writes a dependency-free Go module into a
temporary directory, copies ``.golangci.yml`` into it unchanged and runs the real
golangci-lint in both modes. GOPROXY=off keeps it offline.
"""

from __future__ import annotations

import os
import re
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
CONFIG = (ROOT / ".golangci.yml").read_text(encoding="utf-8")
DOCS = (ROOT / "docs" / "quality.md").read_text(encoding="utf-8")
TAGGED = ("--build-tags", "integration")
HEADER = "//go:build integration\n\n"
ENV = {**os.environ, "GOPROXY": "off", "GOFLAGS": "", "GOWORK": "off", "GOTOOLCHAIN": "local"}
SHARED = "lint-repo"
GATE = (
    "golangci-lint run",
    "golangci-lint run --build-tags integration",
    "python3 scripts/test_integration_lint.py",
)


def setting(linter: str, key: str) -> int:
    block = re.search(rf"^    {linter}:\n((?:      .*\n)+)", CONFIG, re.M)
    return int(re.search(rf"^\s+{key}: (\d+)$", block.group(1), re.M).group(1))


def enabled_linters() -> set[str]:
    block = re.search(r"^  enable:\n((?:    - .*\n)+)", CONFIG, re.M)
    return set(re.findall(r"- (\S+)", block.group(1)))


def exclusion_rules() -> list[tuple[list[str], str]]:
    section = CONFIG.split("  exclusions:\n", 1)[1].split("\nformatters:", 1)[0]
    rules = []
    for chunk in re.split(r"\n\s*- linters:\n", section)[1:]:
        head = chunk.split("path:", 1)[0]
        rules.append((re.findall(r"^\s+- (\S+)$", head, re.M), re.search(r"path: (\S+)", chunk).group(1)))
    return rules


def recipe(target: str) -> list[str]:
    text = (ROOT / "Makefile").read_text(encoding="utf-8")
    match = re.search(rf"^{re.escape(target)}:.*\n((?:\t.*\n)*)", text, re.M)
    return [line.strip() for line in match.group(1).splitlines()]


def go_test_file(header: str, funcs: list[tuple[str, list[str]]]) -> str:
    parts = [f'{header}package fixture\n\nimport "testing"\n']
    for name, lines in funcs:
        body = "".join(f"\t{line}\n" for line in lines)
        parts.append(f"\nfunc {name}(t *testing.T) {{\n{body}}}\n")
    return "".join(parts)


def counting(statements: int) -> list[str]:
    return ["n := 0", *["n++"] * statements, "t.Log(n)"]


def branching(branches: int) -> list[str]:
    lines = ["v := len(t.Name())"]
    for i in range(branches):
        lines += [f"if v == {i} {{", "\tv++", "}"]
    return [*lines, "t.Log(v)"]


def linters_reported(output: str) -> set[str]:
    return set(re.findall(r"^\S+:\d+:\d+: .*\((\w+)\)$", output, re.M))


class LintFixtures(unittest.TestCase):
    def module(self, files: dict[str, str]) -> Path:
        tmp = tempfile.TemporaryDirectory(prefix="lint-fixture-")
        self.addCleanup(tmp.cleanup)
        root = Path(tmp.name)
        shutil.copyfile(ROOT / ".golangci.yml", root / ".golangci.yml")
        self.write(root, {
            "go.mod": "module example.com/fixture\n\ngo 1.21\n",
            "doc.go": "// Package fixture holds lint fixtures.\npackage fixture\n",
            **files,
        })
        return root

    @staticmethod
    def write(root: Path, files: dict[str, str]) -> None:
        for name, text in files.items():
            (root / name).write_text(text, encoding="utf-8")

    @staticmethod
    def lint(root: Path, *flags: str) -> tuple[int, str]:
        done = subprocess.run(
            ["golangci-lint", "run", *flags, "./..."],
            cwd=root, env=ENV, capture_output=True, text=True, check=False,
        )
        return done.returncode, done.stdout + done.stderr

    def test_funlen_sees_tagged_flow_only_in_tagged_pass_and_clears_after_split(self):
        over = setting("funlen", "statements") + 1
        long_flow = go_test_file(HEADER, [("TestFlowIntegration", counting(over))])
        root = self.module({"flow_integration_test.go": long_flow})
        code, out = self.lint(root)
        self.assertEqual((code, linters_reported(out)), (0, set()), out)
        code, out = self.lint(root, *TAGGED)
        self.assertNotEqual(code, 0, out)
        self.assertEqual(linters_reported(out), {"funlen"}, out)
        self.assertRegex(out, r"(?m)^(?:\S*/)?flow_integration_test\.go:\d+:\d+: .*\(funlen\)$")
        half = counting(over // 2)
        split = go_test_file(HEADER, [("TestFlowIntegrationA", half), ("TestFlowIntegrationB", half)])
        self.write(root, {"flow_integration_test.go": split})
        code, out = self.lint(root, *TAGGED)
        self.assertEqual((code, linters_reported(out)), (0, set()), out)

    def test_gocyclo_relaxed_for_integration_flow_but_not_regular_file(self):
        flow = branching(setting("gocyclo", "min-complexity") + 1)
        tagged = self.module({"flow_integration_test.go": go_test_file(HEADER, [("TestFlowIntegration", flow)])})
        code, out = self.lint(tagged, *TAGGED)
        self.assertEqual((code, linters_reported(out)), (0, set()), out)
        regular = self.module({"flow_test.go": go_test_file("", [("TestFlow", flow)])})
        code, out = self.lint(regular)
        self.assertNotEqual(code, 0, out)
        self.assertEqual(linters_reported(out), {"gocyclo"}, out)


class PolicyMatchesConfig(unittest.TestCase):
    def test_documented_limits_are_the_configured_ones(self):
        self.assertLessEqual({"funlen", "gocyclo"}, enabled_linters())
        complexity = setting("gocyclo", "min-complexity")
        lines, statements = setting("funlen", "lines"), setting("funlen", "statements")
        self.assertIn(f"`gocyclo` has `min-complexity: {complexity}`, so no function outside the exclusion may exceed complexity {complexity}.", DOCS)
        self.assertIn(f"`funlen` has the limits of {lines} lines and {statements} statements.", DOCS)
        for check, limit in (
            ("`gocyclo` complexity, all gated files", f"{complexity}"),
            ("`funlen` lines", f"{lines} lines"),
            ("`funlen` statements", f"{statements} statements"),
        ):
            self.assertRegex(DOCS, rf"(?m)^\| {re.escape(check)} \|.*\| {re.escape(limit)} \|$")
        self.assertNotRegex(CONFIG, r"(?m)^\s*build-tags:")

    def test_integration_exclusion_is_gocyclo_only_with_reason(self):
        rules = [rule for rule in exclusion_rules() if "integration" in rule[1]]
        self.assertEqual([linters for linters, _ in rules], [["gocyclo"]])
        path = rules[0][1]
        for name in ("integration_test.go", "internal/x/flow_integration_test.go"):
            self.assertRegex(name, path)
        for name in ("internal/x/flow_test.go", "internal/x/myintegration_test.go"):
            self.assertNotRegex(name, path)
        self.assertRegex(CONFIG, r"#[^\n]*[Ii]ntegration[^\n]*\n\s*- linters:\n\s*- gocyclo\n\s*path:")
        self.assertIn("excluded from `gocyclo` only", DOCS)
        self.assertIn("`*_integration_test.go`", DOCS)

    def test_documented_commands_are_the_shared_gate(self):
        self.assertEqual(recipe(SHARED), list(GATE))
        self.assertIn(f"$(MAKE) {SHARED}", recipe("lint"))
        workflow = (ROOT / ".github" / "workflows" / "lint.yml").read_text(encoding="utf-8")
        self.assertRegex(workflow, rf"(?m)^\s+run: make {SHARED}$")
        self.assertRegex(workflow, r"(?m)^\s+install-only: true$")
        version = re.search(r"(?m)^\s+version: (v[\d.]+)$", workflow).group(1)
        for claim in (*GATE, f"make {SHARED}", version):
            self.assertIn(claim, DOCS)


if __name__ == "__main__":
    unittest.main()
