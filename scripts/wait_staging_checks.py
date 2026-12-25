#!/usr/bin/env python3
"""Wait until every required CI check of a commit is green (JOOST-287).

Only the GitHub check-runs read is retried, and only on allow-listed
transient connection failures. Exit code 0 permits exactly one deploy.
Any other outcome exits 1 (fail closed).
"""
import json
import os
import re
import subprocess
import sys
import time

REQUIRED = frozenset({
    "Develop gate",
    "Staging deploy tests",
    "UI coverage",
    "UI lint and type check",
    "Mutation check",
    "Go vet and lint",
    "Python, installer and staging scripts",
    "Observability tooling (dashboards, alerts, Vector config)",
    "Shell scripts and secrets",
    "UI browser smoke (demo and contract API)",
    "Every API operation has a test",
    "Build and unit tests",
    "Integration suite",
    "UI unit tests and Node coverage",
})
SELF_NAME = "Deploy and smoke test"
PROVENANCE = "github-actions"
ACCEPTED = frozenset({"success", "neutral", "skipped"})
REJECTED = frozenset({"failure", "cancelled", "timed_out", "action_required", "stale", "startup_failure"})
PENDING_STATUSES = frozenset({"queued", "in_progress", "waiting", "requested", "pending"})
TRANSIENT_MARKERS = (
    "error connecting to api.github.com",
    "connection reset by peer",
    "connection refused",
    "i/o timeout",
    "tls handshake timeout",
    "unexpected eof",
)
FATAL_RE = re.compile(r"\bhttp [0-9]{3}\b|auth|permission|credential|forbidden|denied|token")
BUDGET_SECONDS = 1140.0  # > slowest observed green CI set (1024s); 30 min job = 1140 + 60 checkouts + 600 deploy
POLL_SECONDS = 30.0
LAST_POLL_SECONDS = 10.0  # read window kept for a bounded last partial poll
CALL_TIMEOUT_SECONDS = 60.0
MAX_ATTEMPTS = 3
BACKOFF_SECONDS = (5.0, 15.0)
SHA_RE = re.compile(r"[0-9a-f]{40}")
REPO_RE = re.compile(r"[A-Za-z0-9_-][A-Za-z0-9_.-]*/[A-Za-z0-9_-][A-Za-z0-9_.-]*")


def log(sha, kind, attempt, elapsed):
    """Emit a safe diagnostic line: no bodies, errors or secrets."""
    tag = "" if attempt is None else f" attempt={attempt}"
    print(f"wait-checks sha={sha} class={kind}{tag} elapsed={elapsed:.0f}s", flush=True)


def classify_failure(stderr):
    """Return 'transient' only for connection errors without fatal signs."""
    text = stderr.lower() if isinstance(stderr, str) else ""
    if FATAL_RE.search(text):
        return "fatal"
    return "transient" if any(m in text for m in TRANSIENT_MARKERS) else "fatal"


def decode(raw, errors="strict"):
    """Decode subprocess bytes as UTF-8; pass other values through."""
    return raw.decode("utf-8", errors) if isinstance(raw, bytes) else raw


def merge_pages(pages):
    """Merge slurped pages into one response, or None if inconsistent."""
    if not isinstance(pages, list) or not pages:
        return None
    runs, totals = [], set()
    for page in pages:
        if not isinstance(page, dict) or not isinstance(page.get("check_runs"), list):
            return None
        if type(page.get("total_count")) is not int:
            return None
        totals.add(page["total_count"])
        runs.extend(page["check_runs"])
    if len(totals) != 1:
        return None
    return {"total_count": totals.pop(), "check_runs": runs}


def gh_read(repo, sha, timeout, run=subprocess.run):
    """Read all check-run pages once via the GitHub CLI; return (kind, data)."""
    path = f"repos/{repo}/commits/{sha}/check-runs?per_page=100"
    try:
        proc = run(["gh", "api", "--paginate", "--slurp", path], capture_output=True, timeout=timeout, check=False)
    except subprocess.TimeoutExpired:
        return "transient", None
    except (OSError, ValueError, subprocess.SubprocessError):
        return "fatal", None
    if proc.returncode != 0:
        return classify_failure(decode(proc.stderr, "replace")), None
    try:
        data = merge_pages(json.loads(decode(proc.stdout)))
    except (ValueError, TypeError):
        return "invalid", None
    return ("invalid", None) if data is None else ("ok", data)


def status_state(status, conclusion):
    """Classify status and conclusion: ok, pending, failed or malformed."""
    if not isinstance(status, str):
        return "malformed"
    if status in PENDING_STATUSES:
        return "pending" if conclusion is None else "malformed"
    if status != "completed" or not isinstance(conclusion, str):
        return "malformed"
    if conclusion in ACCEPTED:
        return "ok"
    return "failed" if conclusion in REJECTED else "malformed"


def record_state(rec, sha):
    """Classify one check run: self, ok, pending, failed or malformed."""
    if not isinstance(rec, dict):
        return "malformed"
    name, app = rec.get("name"), rec.get("app")
    if not isinstance(name, str) or not name.strip():
        return "malformed"
    slug = app.get("slug") if isinstance(app, dict) else None
    if rec.get("head_sha") != sha or not isinstance(slug, str) or not slug.strip():
        return "malformed"
    state = status_state(rec.get("status"), rec.get("conclusion"))
    if slug != PROVENANCE:
        # Other providers count for failure and pending only, never as a required or own check.
        bare = name.strip()
        return "malformed" if bare in REQUIRED or bare == SELF_NAME else state
    return "self" if name == SELF_NAME and state != "malformed" else state


def _is_complete_collection(runs, total):
    """True only for a non-empty list of runs whose count matches an int (not bool) total."""
    return isinstance(runs, list) and bool(runs) and type(total) is int and total == len(runs)


def _required_state(rec, state):
    """Downgrade a required check to failed unless it concluded success."""
    if state == "ok" and rec["name"] in REQUIRED and rec["conclusion"] != "success":
        return "failed"
    return state


def _has_unique_ids(runs):
    """True only if every run has a unique positive int (not bool) id."""
    ids = [rec.get("id") for rec in runs]
    return all(type(i) is int and i > 0 for i in ids) and len(set(ids)) == len(ids)


def evaluate(data, sha):
    """Return green, pending, failed or invalid for one complete response."""
    if not isinstance(data, dict):
        return "invalid"
    runs = data.get("check_runs")
    total = data.get("total_count")
    if not _is_complete_collection(runs, total):
        return "invalid"  # empty, truncated or partial
    states, seen = set(), set()
    for rec in runs:
        state = record_state(rec, sha)
        if state == "malformed":
            return "invalid"
        if state != "self":
            states.add(_required_state(rec, state))
            seen.add(rec["name"])
    if not _has_unique_ids(runs):
        return "invalid"  # missing, non-positive or duplicated check-run ids
    if "failed" in states:
        return "failed"
    if "pending" in states or not REQUIRED <= seen:
        return "pending"  # includes checks not yet registered
    return "green"


def read_with_retry(read, sha, start, deadline, clock, sleep):
    """Read once, retrying only transient failures within the budget."""
    for attempt in range(1, MAX_ATTEMPTS + 1):
        remaining = deadline - clock()
        if remaining <= 0:
            return "deadline", None
        kind, data = read(min(CALL_TIMEOUT_SECONDS, remaining))
        late = clock() >= deadline
        log(sha, "deadline" if late else kind, attempt, clock() - start)
        if late:
            return "deadline", None  # never trust a late response
        if kind != "transient":
            return kind, data
        if attempt < MAX_ATTEMPTS:
            sleep(max(0.0, min(BACKOFF_SECONDS[attempt - 1], deadline - clock())))
    return "persistent", None


def wait(read, sha, clock=time.monotonic, sleep=time.sleep, budget=BUDGET_SECONDS):
    """Poll until green (0) or any failure, invalid data or deadline (1)."""
    start = clock()
    deadline = start + budget
    while True:
        kind, data = read_with_retry(read, sha, start, deadline, clock, sleep)
        verdict = evaluate(data, sha) if kind == "ok" else kind
        if clock() >= deadline:
            verdict = "deadline"  # validation crossed the deadline
        log(sha, verdict, None, clock() - start)
        if verdict == "green":
            return 0
        pause = min(POLL_SECONDS, deadline - clock() - LAST_POLL_SECONDS)
        if verdict != "pending" or pause <= 0:
            return 1
        sleep(pause)  # a shorter last poll still uses the whole budget


def main(environ=os.environ, reader=gh_read):
    """Validate inputs from the workflow environment and run the wait."""
    repo = environ.get("GITHUB_REPOSITORY", "")
    sha = environ.get("SHA", "")
    valid = isinstance(repo, str) and isinstance(sha, str)
    if not (valid and REPO_RE.fullmatch(repo) and SHA_RE.fullmatch(sha)):
        print("wait-checks class=invalid-input", flush=True)
        return 1
    return wait(lambda timeout: reader(repo, sha, timeout), sha)


if __name__ == "__main__":
    sys.exit(main())
