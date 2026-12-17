"""Assemble or verify Speedtest's Unreleased entries from reviewed Git snapshots."""

from __future__ import annotations

import argparse
import re
import subprocess
import sys
from pathlib import Path

FILE = Path("CHANGELOG.md")
CATEGORIES = ("Added", "Changed", "Fixed", "Removed", "Security")
ENTRY = re.compile(r"- (JOOST-[1-9][0-9]*): \S.*")
NOTES = re.compile(r"^## \[Unreleased\]\n(.*?)(?=^## \[)", re.MULTILINE | re.DOTALL)


def snapshot(ref: str) -> str:
    result = subprocess.run(["git", "cat-file", "blob", "--", f"{ref}:{FILE}"], capture_output=True, check=False)
    if result.returncode:
        raise ValueError(f"{ref}: cannot read {FILE}")
    return result.stdout.decode("utf-8")


def resolve_commit(ref: str) -> str:
    result = subprocess.run(
        ["git", "rev-parse", "--verify", "--end-of-options", f"{ref}^{{commit}}"], capture_output=True, check=False
    )
    if result.returncode:
        raise ValueError(f"{ref}: expected a committed candidate")
    return result.stdout.decode("ascii").strip()


def sections(text: str) -> tuple[str, str, str]:
    match = NOTES.search(text)
    if not match or text.count("## [Unreleased]\n") != 1:
        raise ValueError("Expected one Unreleased heading followed by release history")
    start, end = match.span(1)
    return text[:start], text[start:end], text[end:]


def entries(body: str) -> dict[tuple[str, str], str]:
    if re.search(r"[\x00-\x08\x0b-\x1f\x7f-\x9f\u2028\u2029]", body):
        raise ValueError("Use LF line endings and no control characters in Unreleased entries")
    headings: set[str] = set()
    category = ""
    result = {}
    for line in body.split("\n"):
        if not line:
            continue
        if line.startswith("### "):
            category = line[4:]
            if category not in CATEGORIES or category in headings:
                raise ValueError(f"Unknown or duplicate heading: {category}")
            headings.add(category)
            continue
        match = ENTRY.fullmatch(line)
        if not category or not match:
            raise ValueError("Expected a category followed by '- JOOST-N: explanation'")
        key = category, match[1]
        if key in result:
            raise ValueError(f"Duplicate entry for {match[1]} under {category}")
        result[key] = line
    return result


def assemble(refs: list[str]) -> tuple[str, set[str]]:
    header, body, history = sections(snapshot(refs[0]))
    notes = entries(body)
    base_keys = set(notes)
    for ref in refs[1:]:
        prefix, body, suffix = sections(snapshot(ref))
        if (prefix, suffix) != (header, history):
            raise ValueError(f"{ref}: introduction or release history differs from {refs[0]}")
        source = entries(body)
        missing = base_keys - source.keys()
        if missing:
            category, ticket = min(missing)
            raise ValueError(f"{ref}: missing base entry for {ticket} under {category}")
        for key, line in source.items():
            if notes.setdefault(key, line) != line:
                raise ValueError(f"Conflicting entries for {key[1]} under {key[0]}")
    return header + render(notes) + history, {ticket for _, ticket in notes}


def render(notes: dict[tuple[str, str], str]) -> str:
    blocks = []
    for category in CATEGORIES:
        group = [
            (int(ticket.removeprefix("JOOST-")), line) for (name, ticket), line in notes.items() if name == category
        ]
        if group:
            blocks.append(f"### {category}\n" + "\n".join(line for _, line in sorted(group, reverse=True)))
    return "\n" + "".join(block + "\n\n" for block in blocks)


def verify(expected: str, tickets: set[str], included: list[str], candidate: str | None) -> None:
    missing = sorted(set(included) - tickets)
    unexpected = sorted(tickets - set(included))
    if missing or unexpected:
        raise ValueError(f"Missing tickets: {missing}. Unexpected tickets: {unexpected}.")
    if candidate is None:
        target = "working tree"
        actual = FILE.read_bytes().decode("utf-8")
    else:
        target = resolve_commit(candidate)
        actual = snapshot(target)
    if actual != expected:
        raise ValueError(f"{target}: {FILE} differs from the reviewed inputs. Compare with --assemble output.")
    print(f"{target}: {FILE} matches {len(tickets)} tickets and the reviewed release history.")


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("base", help="reviewed base commit")
    parser.add_argument("refs", nargs="+", metavar="REF", help="ticket and integration commits")
    modes = parser.add_mutually_exclusive_group(required=True)
    modes.add_argument("--assemble", action="store_true", help="write the assembled candidate to stdout")
    modes.add_argument("--working-tree", action="store_true", help="verify the file before staging")
    modes.add_argument("--candidate", metavar="REF", help="verify the changelog committed at this revision")
    parser.add_argument("--check", nargs="*", metavar="KEY", help="supply the approved JOOST ticket set")
    args = parser.parse_args()
    if args.assemble and args.check is not None:
        parser.error("--assemble cannot be combined with --check")
    if not args.assemble and args.check is None:
        parser.error("Supply the approved ticket list with --check")
    try:
        expected, tickets = assemble([args.base, *args.refs])
        if args.assemble:
            sys.stdout.buffer.write(expected.encode("utf-8"))
        else:
            verify(expected, tickets, args.check, args.candidate)
    except (OSError, ValueError) as error:
        parser.error(str(error))


if __name__ == "__main__":
    main()
