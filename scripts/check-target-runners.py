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


# A "#" starts a comment only at the start of a word, so "test-added#suffix" and URL fragments stay.
WORD_BREAK = frozenset(" \t;&|()<>")
# The delimiter is one shell word: quoted, escaped and plain parts that touch are joined.
HEREDOC = re.compile(r"""<<(-?)[ \t]*((?:'[^']*'|"(?:[^"\\]|\\.)*"|\\.|[^\s;&|()<>'"\\])+)""")


def _heredoc_delimiter(word: str) -> str:
    """The delimiter text after the shell removes quotes and backslashes from ``word``."""
    return "".join(shlex.split(word))


def _arith_step(line: str, index: int, depth: int) -> tuple[int, int]:
    """Return the new parenthesis depth and the width consumed inside ``((...))`` arithmetic."""
    if not depth:
        return 2, 2
    char = line[index]
    return depth + (char == "(") - (char == ")"), 1


def _heredoc_operator(line: str, index: int, heredocs: list[tuple[bool, str]]) -> int:
    """Record the here-document at ``<<`` and return the width consumed; ``<<<`` is a here-string."""
    if line.startswith("<<<", index):
        return 3
    found = HEREDOC.match(line, index)
    if not found:
        return 1
    heredocs.append((bool(found.group(1)), _heredoc_delimiter(found.group(2))))
    return found.end() - index


def _scan_line(line: str, quote: str = "") -> tuple[str, str, list[tuple[bool, str]]]:
    """Return the line without its comment, the quote still open at its end and its heredocs."""
    kept: list[str] = []
    heredocs: list[tuple[bool, str]] = []
    index = 0
    arith = 0  # open parenthesis depth of $((...)) or ((...)), where << is a shift
    word_start = True  # the previous character was an unescaped word break
    while index < len(line):
        char = line[index]
        step = 1
        escaped = False
        if char == "\\" and quote != "'":
            step = 2
            escaped = True
        elif quote:
            quote = "" if char == quote else quote
        elif char in "'\"":
            quote = char
        elif arith or line.startswith("((", index):
            arith, step = _arith_step(line, index, arith)
        elif char == "#" and word_start:
            break
        elif line.startswith("<<", index):
            step = _heredoc_operator(line, index, heredocs)
        chunk = line[index:index + step]
        word_start = not escaped and chunk[-1] in WORD_BREAK
        kept.append(chunk)
        index += step
    return "".join(kept), quote, heredocs


def _skip_heredocs(lines: Iterator[str], heredocs: list[tuple[bool, str]]) -> None:
    """Consume each heredoc body up to its delimiter line."""
    for strip_tabs, delimiter in heredocs:
        for body in lines:
            if (body.lstrip("\t") if strip_tabs else body) == delimiter:
                break


def _continues(code: str) -> bool:
    """True when an odd run of backslashes ends the line; an even run is literal backslashes.

    The line is not trimmed first: a backslash before a space is an escaped space, not a continuation.
    """
    return (len(code) - len(code.rstrip("\\"))) % 2 == 1


def logical_lines(script: str) -> Iterator[str]:
    """Shell lines with comments, heredoc bodies and continuations removed, quoted newlines joined."""
    lines = iter(script.splitlines())
    pending = ""
    quote = ""
    heredocs: list[tuple[bool, str]] = []
    for raw in lines:
        code, quote, found = _scan_line(raw, quote)
        heredocs.extend(found)
        if quote == '"' and _continues(code):
            # Bash removes an escaped newline inside double quotes, so the word continues with no space.
            pending += code[:-1]
        elif quote:
            pending += code + " "
        elif _continues(code):
            pending += code[:-1]
        else:
            yield pending + code
            pending = ""
            _skip_heredocs(lines, heredocs)
            heredocs = []
    if pending:
        yield pending


# A separator ends make's own command, so what follows belongs to another program; a
# redirection takes its operand with it and make's goals continue after it.
COMMAND_SEPARATORS = frozenset({"&&", "||", ";", ";;", "|", "|&", "&", "(", ")"})
REDIRECTIONS = frozenset({">", ">>", "<", "<<", "<<-", "<<<", "<>", ">|", ">&", "<&"})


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
    for line in logical_lines(script):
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




STEP_RUN_PATH = ("jobs", None, "steps", "run")
# Each whitespace run is followed by a different class, so no two quantifiers compete for it.
KEY_LINE = re.compile(r"""^([ \t]*)(-[ \t]+)?("[^"]*"|'[^']*'|[\w.-]+)[ \t]*:(?:[ \t]+(\S.*)?)?$""")
BLOCK_HEADER = re.compile(r"[|>][-+0-9]*\s*(?:#.*)?$")
QUOTED = {"'": re.compile(r"'(?:[^']|'')*'", re.S), '"': re.compile(r'"(?:[^"\\]|\\.)*"', re.S)}


def _block_scalar(lines: list[str], index: int, column: int) -> tuple[list[str], int]:
    """Dedented body lines indented deeper than column, and the index after them."""
    body: list[str] = []
    while index < len(lines):
        current = lines[index]
        if current.strip() and len(current) - len(current.lstrip(" \t")) <= column:
            break
        body.append(current)
        index += 1
    indents = [len(line) - len(line.lstrip(" \t")) for line in body if line.strip()]
    cut = min(indents, default=0)
    return [line[cut:] if line.strip() else "" for line in body], index


def _decode_quoted(token: str) -> str:
    """The text of a closed YAML quoted scalar; a trailing comment is not part of ``token``."""
    if token[0] == "'":
        return token[1:-1].replace("''", "'")
    try:
        return json.loads(token, strict=False)
    except ValueError:
        return token[1:-1]


def _quoted_scalar(lines: list[str], index: int, value: str) -> tuple[str, int]:
    """Join a quoted scalar continued on later lines; an unclosed quote is left alone."""
    pattern = QUOTED[value[0]]
    joined, end = value, index
    while not pattern.match(joined) and end < len(lines):
        joined += " " + lines[end].strip()
        end += 1
    found = pattern.match(joined)
    return (_decode_quoted(found.group(0)), end) if found else (value, index)


def _fold(body: list[str]) -> str:
    """Fold a ``>`` scalar: blank and more-indented lines keep their line breaks."""
    text, previous, blanks = "", None, 0
    for line in body:
        if not line:
            blanks += 1
            continue
        if previous is None:
            text += "\n" * blanks
        elif line[0] in " \t" or previous[0] in " \t":
            text += "\n" * (blanks + 1)
        else:
            text += "\n" * blanks or " "
        text, previous, blanks = text + line, line, 0
    return text


def _is_step_run(path: list[tuple[int, str]]) -> bool:
    keys = tuple(key for _, key in path)
    return len(keys) == len(STEP_RUN_PATH) and all(want in (None, key) for want, key in zip(STEP_RUN_PATH, keys))


def _scalar_script(lines: list[str], index: int, column: int, value: str) -> tuple[str, int]:
    """The text of a key's scalar value and the index after it."""
    if BLOCK_HEADER.match(value):
        body, index = _block_scalar(lines, index, column)
        # A folded scalar (">") joins plain lines with a space, so "make" and its goal can sit on
        # separate lines and still be one command; a literal scalar ("|") keeps the line breaks.
        return (_fold(body) if value.startswith(">") else "\n".join(body)), index
    if value[:1] in QUOTED:
        return _quoted_scalar(lines, index, value)
    return value, index


def run_scripts(text: str) -> list[str]:
    """Shell text of every ``run`` key that a job step directly owns."""
    scripts: list[str] = []
    path: list[tuple[int, str]] = []  # (key column, key) from the document root to this line
    lines = text.splitlines()
    index = 0
    while index < len(lines):
        match = KEY_LINE.match(lines[index])
        index += 1
        if not match:
            continue
        indent, dash, key, value = match.groups()
        column = len(indent) + len(dash or "")
        while path and path[-1][0] >= column:
            path.pop()
        path.append((column, key.strip("'\"")))
        script, index = _scalar_script(lines, index, column, (value or "").strip())
        if _is_step_run(path):
            scripts.append(script)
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
