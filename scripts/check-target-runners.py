#!/usr/bin/env python3
"""Fail when a Makefile check target has no CI job and no declared stage.

A check target's name starts with ``test-``, or is ``perf``, ``lint``, ``check``
or ``integration-e2e``. ``integration-e2e`` does not match that prefix rule.
JOOST-209 treats the composite as a check target, so putting it back with no
runner has to fail here.

A runner is a ``make`` goal in a workflow ``run`` script, or in a stage ``cmd``
or ``changedCmd`` in ``.ai/project.json``. A goal counts only as itself:
``make test-install-systemd`` does not run ``test-install``, and the word
``perf`` inside the commit-message regex is not a runner. A prerequisite of
another Makefile target is not a runner either.
"""

from __future__ import annotations

import json
import re
import shlex
import sys
from collections.abc import Iterator
from pathlib import Path


# integration-e2e is the composite JOOST-209 names alongside the prefix rule.
EXACT_CHECK_TARGETS = frozenset({"perf", "lint", "check", "integration-e2e"})
NO_RECIPE_OPTIONS = ("--dry-run", "--just-print", "--recon", "--question", "--touch", "--help", "--version")
LONG_WITH_VALUE = frozenset({
    "--eval", "--what-if",
    "--directory", "--file", "--makefile", "--include-dir", "--assume-new", "--new-file",
})


def is_check_target(name: str) -> bool:
    return name.startswith("test-") or name in EXACT_CHECK_TARGETS


def rule_header_lines(text: str) -> list[str]:
    """Makefile lines with every backslash-continued rule header joined into one.

    A header may be written over several lines (``test-one \\`` then ``\ttest-two:``).
    Only the first line of such a header can start a rule, so a continuation is joined
    onto it; a recipe line, which make requires to start with a tab, never starts a join.
    """
    lines: list[str] = []
    pending = ""
    for raw in text.splitlines():
        # GNU Make permits spaces before a rule. A leading tab starts a recipe.
        raw = raw.lstrip(" ")
        stripped = raw.rstrip()
        if pending:
            joined = pending + " " + stripped.strip()
            if joined.endswith("\\"):
                pending = joined[:-1].rstrip()
                continue
            lines.append(joined)
            pending = ""
            continue
        if raw[:1] not in ("", "\t", "#") and stripped.endswith("\\"):
            pending = stripped[:-1].rstrip()
            continue
        lines.append(raw)
    if pending:
        lines.append(pending)
    return lines


def makefile_targets(text: str) -> list[str]:
    """Target names in source order, skipping pattern rules and assignments."""
    names: list[str] = []
    seen: set[str] = set()
    for line in rule_header_lines(text):
        if not line or line[0] in " \t#":
            continue
        match = re.match(r"^([^:#=]+):(?!=)", line)
        if not match:
            continue
        for name in match.group(1).split():
            if name.startswith(".") or "%" in name or name in seen:
                continue
            seen.add(name)
            names.append(name)
    return names


def check_target_names(text: str) -> list[str]:
    return [name for name in makefile_targets(text) if is_check_target(name)]


def _strip_shell_comment(line: str) -> str:
    quote = ""
    for index, char in enumerate(line):
        if quote:
            if char == quote:
                quote = ""
            continue
        if char in {"'", '"'}:
            quote = char
            continue
        if char == "#":
            return line[:index]
    return line


def _join_continuations(script: str) -> str:
    lines: list[str] = []
    pending = ""
    for raw in script.splitlines():
        stripped = _strip_shell_comment(raw).rstrip()
        if stripped.endswith("\\"):
            pending += stripped[:-1] + " "
            continue
        lines.append(pending + stripped)
        pending = ""
    if pending:
        lines.append(pending)
    return "\n".join(lines)


# A separator ends make's own command, so what follows belongs to another program; a
# redirection takes its operand with it and make's goals continue after it.
COMMAND_SEPARATORS = frozenset({"&&", "||", ";", ";;", "|", "|&", "&", "(", ")"})
REDIRECTIONS = frozenset({">", ">>", "<", "<<", "<<<", "<>", ">|", ">&", "<&"})


# Match longer operators first, before shlex removes quotes. A quoted "&&"
# or escaped semicolon stays an argument.
OPERATORS = sorted(COMMAND_SEPARATORS | REDIRECTIONS, key=len, reverse=True)
SHELL_SYNTAX = re.compile(r"""\\.|'[^']*'|"(?:[^"\\]|\\.)*"|(""" + "|".join(map(re.escape, OPERATORS)) + ")")


def shell_tokens(line: str) -> list[tuple[str, bool]]:
    """Keep operators distinct from words, even if both have the same text."""
    tokens: list[tuple[str, bool]] = []
    start = 0
    for match in SHELL_SYNTAX.finditer(line):
        operator = match.group(1)
        if operator:
            tokens.extend((word, False) for word in shlex.split(line[start:match.start()]))
            tokens.append((operator, True))
            start = match.end()
    tokens.extend((word, False) for word in shlex.split(line[start:]))
    return tokens


def shell_commands(script: str) -> Iterator[list[str]]:
    """Split logical lines into commands before looking for make in command position."""
    for line in _join_continuations(script).splitlines():
        try:
            # Keep the Make variable together when the lexer splits parentheses.
            tokens = iter(shell_tokens(line.replace("$(MAKE)", "make")))
        except ValueError:
            continue
        words: list[str] = []
        for token, operator in tokens:
            if operator and token in COMMAND_SEPARATORS:
                if words:
                    yield words
                    words = []
            elif operator and token in REDIRECTIONS:
                next(tokens, None)
            else:
                words.append(token)
        if words:
            yield words


def excludes_execution(option: str, args: Iterator[str], suppressed: set[str]) -> bool:
    """Consume option operands and identify Make modes that cannot prove a recipe ran."""
    if option.startswith("--"):
        name, attached, value = option.partition("=")
        if ((name.startswith("--ol") and "--old-file".startswith(name)) or
                (name.startswith("--assume-o") and "--assume-old".startswith(name))):
            suppressed.add(value if attached else next(args, ""))
        elif option in LONG_WITH_VALUE:
            next(args, None)
        # GNU Make also accepts unambiguous abbreviations such as --dry.
        return any(name.startswith(option) for name in NO_RECIPE_OPTIONS)

    # Short flags can be grouped. The rest of -sIinclude is an include
    # directory, so the n inside it cannot put Make in dry-run mode.
    for index, flag in enumerate(option[1:], 2):
        if flag in "nqthv":
            return True
        if flag in "CEfoIW":
            value = option[index:] or next(args, "")
            if flag == "o":
                suppressed.add(value)
            break
        if flag in "jlO":  # optional attached jobs, load or output mode
            break
    return False


def command_goals(command: list[str]) -> set[str]:
    """A trailing -n suppresses even the goals preceding it in this invocation."""
    goals: set[str] = set()
    # -o can suppress an explicit goal without disabling other recipes.
    suppressed: set[str] = set()
    args = iter(command[1:])
    options = True
    for arg in args:
        if options and arg == "--":
            options = False
        elif options and arg.startswith("-"):
            if excludes_execution(arg, args, suppressed):
                return set()
        elif "=" not in arg:
            goals.add(arg)
    return goals - {str(Path(name)) for name in suppressed}


def make_goals(script: str) -> set[str]:
    """Goals passed to executing make or $(MAKE) commands in one shell script."""
    goals: set[str] = set()
    for command in shell_commands(script):
        if command[0] == "make":
            goals.update(command_goals(command))
    return goals


def _unquote(value: str) -> str:
    if len(value) >= 2 and value[0] == value[-1] and value[0] in {"'", '"'}:
        return value[1:-1]
    return value


def run_scripts(text: str) -> list[str]:
    """Shell text of every workflow ``run`` step."""
    scripts: list[str] = []
    lines = text.splitlines()
    index = 0
    while index < len(lines):
        match = re.match(r"^(\s*)(?:-\s+)?run:\s*(.*)$", lines[index])
        if not match:
            index += 1
            continue
        indent = len(match.group(1))
        rest = match.group(2).strip()
        index += 1
        if rest in {"|", ">", "|-", ">-", "|+", ">+"}:
            block: list[str] = []
            while index < len(lines):
                current = lines[index]
                if current.strip() == "":
                    block.append("")
                    index += 1
                    continue
                if len(current) - len(current.lstrip(" \t")) <= indent:
                    break
                block.append(current.strip())
                index += 1
            # A folded scalar (">") joins its lines with a space, so "make" and its goal can sit on
            # separate lines and still be one command; a literal scalar ("|") keeps the line breaks.
            scripts.append((" " if rest.startswith(">") else "\n").join(block))
            continue
        scripts.append(_unquote(rest))
    return scripts


def stage_scripts(project: object) -> list[str]:
    if not isinstance(project, dict):
        return []
    stages = project.get("stages", [])
    if not isinstance(stages, list):
        return []
    scripts: list[str] = []
    for stage in stages:
        if not isinstance(stage, dict):
            continue
        for key in ("cmd", "changedCmd"):
            value = stage.get(key)
            if isinstance(value, str):
                scripts.append(value)
    return scripts


def invoked_targets(workflow_texts: list[str], project: object) -> set[str]:
    scripts = [script for text in workflow_texts for script in run_scripts(text)]
    scripts.extend(stage_scripts(project))
    goals: set[str] = set()
    for script in scripts:
        goals.update(make_goals(script))
    return goals


def workflow_texts(root: Path) -> list[str]:
    directory = root / ".github" / "workflows"
    if not directory.is_dir():
        return []
    paths = sorted([*directory.glob("*.yml"), *directory.glob("*.yaml")])
    return [path.read_text(encoding="utf-8") for path in paths]


def load_project(root: Path) -> object:
    path = root / ".ai" / "project.json"
    if not path.is_file():
        return {}
    return json.loads(path.read_text(encoding="utf-8"))


def orphan_check_targets(root: Path) -> tuple[list[str], list[str]]:
    """Return (orphan names, every check target) for the repository at root."""
    makefile = root / "Makefile"
    if not makefile.is_file():
        raise FileNotFoundError(makefile)
    targets = check_target_names(makefile.read_text(encoding="utf-8"))
    invoked = invoked_targets(workflow_texts(root), load_project(root))
    missing = [name for name in targets if name not in invoked]
    return missing, targets


def report(missing: list[str], total: int) -> str:
    if missing:
        lines = [f"orphan check targets ({len(missing)}):", *(f"  {name}" for name in missing)]
        return "\n".join(lines) + "\n"
    return f"check targets: all {total} have a runner\n"


def main(argv: list[str] | None = None) -> int:
    args = sys.argv[1:] if argv is None else argv
    root = Path(args[0]) if args else Path(__file__).resolve().parents[1]
    try:
        missing, targets = orphan_check_targets(root)
    except (OSError, json.JSONDecodeError, UnicodeError, FileNotFoundError) as error:
        print(f"FAIL: {error}", file=sys.stderr)
        return 1
    sys.stdout.write(report(missing, len(targets)))
    return 1 if missing else 0


if __name__ == "__main__":
    raise SystemExit(main())
