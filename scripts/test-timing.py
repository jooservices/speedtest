#!/usr/bin/env python3
"""Run unit tests and enforce the per-package timing budget."""

from __future__ import annotations

import json
import re
import subprocess
import sys
from collections.abc import Iterator
from pathlib import Path
from typing import Any

ROOT = Path(__file__).resolve().parents[1]
DEFAULT_BUDGET = ROOT / "docs" / "test-budget.json"
BUILD_FAILED = "build failed"
PACKAGE = re.compile(r"[A-Za-z0-9_][A-Za-z0-9_.-]*(?:/[A-Za-z0-9_][A-Za-z0-9_.-]*)*")
TEST = re.compile(r"(?:Test|Fuzz|Example|Benchmark)(?:[A-Z0-9_][A-Za-z0-9_]*)?")


def load_budget(path: Path) -> tuple[float, dict[str, float]]:
    data = json.loads(path.read_text(encoding="utf-8"))
    if not isinstance(data, dict):
        raise ValueError("budget must be a JSON object")

    default = data.get("default_seconds")
    if isinstance(default, bool) or not isinstance(default, (int, float)) or default <= 0:
        raise ValueError("default_seconds must be a positive number")

    overrides = data.get("overrides", {})
    if not isinstance(overrides, dict):
        raise ValueError("overrides must be a JSON object")
    for package, seconds in overrides.items():
        if not isinstance(package, str) or not package:
            raise ValueError("override package names must be non-empty strings")
        if isinstance(seconds, bool) or not isinstance(seconds, (int, float)) or seconds <= 0:
            raise ValueError(f"override for {package} must be a positive number")
    return float(default), {key: float(value) for key, value in overrides.items()}


def package_name(event: dict[str, Any]) -> str:
    # Go build events can identify a test variant as "pkg [pkg.test]".
    value = event.get("ImportPath") if event.get("Action") == "build-fail" else event.get("Package")
    if not isinstance(value, str):
        return ""
    name = value.partition(" [")[0]
    return name if PACKAGE.fullmatch(name) else ""


def record_failure(event: dict[str, Any], details: set[str]) -> None:
    # Never copy Go Output, compiler diagnostics, FailedBuild values or
    # user-controlled subtest labels into CI logs.
    if event["Action"] == "build-fail" or event.get("FailedBuild"):
        details.add(BUILD_FAILED)
    elif isinstance(event.get("Test"), str):
        name = event["Test"].partition("/")[0]
        if TEST.fullmatch(name):
            details.add(name)


def terminal_events(output: str) -> Iterator[dict[str, Any]]:
    for line_number, line in enumerate(output.splitlines(), start=1):
        try:
            event = json.loads(line)
        except json.JSONDecodeError as error:
            raise ValueError(f"go test emitted invalid JSON on line {line_number}") from error
        if not isinstance(event, dict):
            raise ValueError(f"go test emitted an invalid event on line {line_number}")

        if event.get("Action") in ("pass", "fail", "build-fail"):
            yield event


def parse_test_output(output: str) -> tuple[dict[str, float], list[str]]:
    timings: dict[str, float] = {}
    failures: dict[str, set[str]] = {}
    for event in terminal_events(output):
        action = event["Action"]
        package = package_name(event)
        if not package:
            if action == "pass" and event.get("Test") is None:
                raise ValueError("go test emitted an invalid package name")
            continue
        if action != "pass":
            record_failure(event, failures.setdefault(package, set()))
        if action == "build-fail" or event.get("Test") is not None:
            continue
        elapsed = event.get("Elapsed")
        if elapsed is None and BUILD_FAILED in failures.get(package, set()):
            continue
        if isinstance(elapsed, bool) or not isinstance(elapsed, (int, float)):
            raise ValueError(f"go test omitted package elapsed time for {package}")
        timings[package] = float(elapsed)
    labels = [
        f"{package} ({', '.join(sorted(details))})" if details else package
        for package, details in sorted(failures.items())
    ]
    return timings, labels


def find_over_budget(
    timings: dict[str, float], default: float, overrides: dict[str, float]
) -> list[tuple[str, float, float]]:
    return [
        (package, elapsed, overrides.get(package, default))
        for package, elapsed in sorted(timings.items())
        if elapsed > overrides.get(package, default)
    ]


def main() -> int:
    try:
        default, overrides = load_budget(DEFAULT_BUDGET)
    except (OSError, json.JSONDecodeError, ValueError) as error:
        print(f"FAIL: could not load test budget: {error}", file=sys.stderr)
        return 1

    result = subprocess.run(
        # -count=1 disables the test cache: a cached package reports a near-zero elapsed time, so without it
        # the budget passes on every run after the first and measures nothing.
        ["go", "test", "-count=1", "-json", "./..."],
        cwd=ROOT,
        capture_output=True,
        text=True,
        check=False,
    )
    try:
        timings, failures = parse_test_output(result.stdout)
    except ValueError as error:
        print(f"FAIL: could not read Go test timings: {error}", file=sys.stderr)
        return 1

    if result.returncode:
        packages = ", ".join(failures) or "unknown package"
        print(f"FAIL: go test -json ./... exited {result.returncode}: {packages}", file=sys.stderr)
        return result.returncode
    if not timings:
        print("FAIL: go test -json ./... returned no package timings", file=sys.stderr)
        return 1

    violations = find_over_budget(timings, default, overrides)
    if violations:
        print("FAIL: packages exceeded their test timing budgets:", file=sys.stderr)
        for package, elapsed, budget in violations:
            print(f"  {package}: {elapsed:.2f}s > {budget:.2f}s", file=sys.stderr)
        return 1

    print(f"PASS: test timing budgets for {len(timings)} packages (default {default:g}s)")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
