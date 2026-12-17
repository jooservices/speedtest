#!/usr/bin/env python3
"""Five deliberate breakages the test suite must catch. Each is applied, the named
package tests run (integration tag, serial), the result is reported, and the file is
restored with git. Needs a configured worktree .env. Usage: scripts/mutation-check.py"""
import re, subprocess, sys, pathlib

ROOT = pathlib.Path(__file__).resolve().parent.parent


def perf_test() -> str:
    """The name of the statistics latency measurement, read from the one place that declares it.

    JOOST-176 moved that measurement into a serial stage of its own because its budget is a 300 ms median
    and a stage that shares the machine measures the machine rather than the query. This script runs the
    stats package twice more - once for the baseline and once per mutant - so without this skip the
    measurement runs under exactly the load the split was meant to spare it: on JOOST-192 it reported a
    median of 306.14 ms with all five samples between 303 and 308 ms and cost the whole final. The name
    lives in the Makefile, which `make test-integration` and `make test-perf-latency` both read, so it is
    taken from there instead of being written a second time.
    """
    makefile = (ROOT / "Makefile").read_text(encoding="utf-8")
    match = re.search(r"^PERF_TEST \?= (\S+)$", makefile, re.MULTILINE)
    if not match:
        raise SystemExit("the Makefile declares no PERF_TEST: the measurement cannot be skipped by name")
    return match.group(1)

def evidence_dir() -> pathlib.Path:
    """Where a failure's log must survive the stage that produced it.

    Since JOOST-172 the mutation stage runs in a temporary checkout that the final check removes when
    the stage ends, so a log written next to the sources is gone before anyone reads the message that
    points at it - measured on JOOST-198, whose baseline log had already been deleted with
    /tmp/aiflow-final-*/checkout. The git common directory belongs to the repository rather than to
    the temporary checkout, so evidence written beside it outlives the stage.
    """
    try:
        common = subprocess.run(["git", "rev-parse", "--git-common-dir"], cwd=ROOT, capture_output=True, text=True, check=True).stdout.strip()
    except (subprocess.CalledProcessError, OSError):
        return ROOT / ".tmp"
    directory = (ROOT / common).resolve().parent / ".tmp" if common else ROOT / ".tmp"
    return directory
MUTATIONS = [
    ("ingestion drops the jitter value", "internal/center/agentapi/postgres.go", "r.Ping, r.Jitter,", "r.Ping, nil,", "./internal/center/agentapi/... ./internal/center/server/..."),
    ("alert streak off by one", "internal/center/alerts/model.go", "opened := !active && count >= threshold", "opened := !active && count > threshold", "./internal/center/alerts/..."),
    ("stats average replaced by maximum", "internal/center/stats/stats.go", '"avg(" + column + ") FILTER', '"max(" + column + ") FILTER', "./internal/center/stats/..."),
    ("retention keeps one day too many", "internal/center/jobs/retention.go", "AddDate(0, 0, -days)", "AddDate(0, 0, -days-1)", "./internal/center/jobs/..."),
    ("owner same-origin check removed", "internal/center/server/auth_session.go", "if !s.sameOrigin(r) {\n\t\t\twriteForbidden(w, r)\n\t\t\treturn\n\t\t}\n\t\t_, session, ok := s.validSessionAndCSRF(w, r)", "if false && !s.sameOrigin(r) {\n\t\t\twriteForbidden(w, r)\n\t\t\treturn\n\t\t}\n\t\t_, session, ok := s.validSessionAndCSRF(w, r)", "./internal/center/server/..."),
]

def run_label() -> str:
    """A name for this run that is unique among the worktrees and the isolated checkouts.

    An isolated stage runs in <temporary dir>/checkout, so ROOT.name is "checkout" for every ticket;
    the temporary directory's own name is what tells two runs apart there. A ticket worktree uses its
    own directory name.
    """
    return ROOT.parent.name if ROOT.name == "checkout" else ROOT.name


def command(pkg: str) -> list[str]:
    """The test command for one package set, with the latency measurement skipped (see perf_test)."""
    return ["go", "test", "-count=1", "-p", "1", "-tags", "integration", "-skip", perf_test(), *pkg.split()]


def run(pkg, *, show_failure=False):
    result = subprocess.run(command(pkg), cwd=ROOT, capture_output=True, text=True)
    if show_failure and result.returncode != 0:
        output = result.stdout + result.stderr
        # The git common directory is SHARED by every worktree, so the file carries the worktree's own
        # name: otherwise a second worktree's failure would replace the first one's log and the path
        # printed by the first run would then name someone else's failure.
        path = evidence_dir() / f"mutation-baseline-failure-{run_label()}.log"
        try:
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(output)
        except OSError as error:  # a read-only or missing shared directory must not swallow the output
            print(f"could not write the baseline log to {path}: {error}", file=sys.stderr)
            path = None
        lines = output.splitlines()
        markers = [index for index, line in enumerate(lines) if line.lstrip().startswith(("--- FAIL:", "panic:", "fatal error:"))]
        if path is not None:
            print(f"Baseline failure log: {path}", file=sys.stderr)
        if markers:
            for index in markers[:5]:
                print("\n".join(lines[index:index + 12]), file=sys.stderr)
        else:
            print("\n".join(lines[-35:]), file=sys.stderr)
    return result.returncode

def main():
    # A mutant only counts as caught when the untouched code passes the same tests: otherwise a missing
    # fixture or database would make every mutant look caught.
    for pkg in sorted({m[4] for m in MUTATIONS}):
        if run(pkg, show_failure=True) != 0:
            print(f"BASELINE FAILS for {pkg}: fix the environment before trusting mutation results"); return 2
    caught = 0
    for name, rel, old, new, pkg in MUTATIONS:
        path = ROOT / rel
        original = path.read_text()
        if old not in original:
            print(f"SKIP  {name}: pattern not found in {rel} (update this script)"); continue
        try:
            path.write_text(original.replace(old, new, 1))
            built = subprocess.run(["go", "build", "./..."], cwd=ROOT, capture_output=True).returncode == 0
            if not built:
                print(f"SKIP  {name}: mutant does not compile (adjust the mutation)"); continue
            status = run(pkg)
        finally:
            path.write_text(original)
        if status != 0:
            caught += 1; print(f"CAUGHT   {name}")
        else:
            print(f"SURVIVED {name}  <-- the suite does not notice this breakage")
    subprocess.run(["git", "diff", "--quiet", "--", *[m[1] for m in MUTATIONS]], cwd=ROOT, check=True)
    print(f"{caught}/{len(MUTATIONS)} mutations caught")
    return 0 if caught == len(MUTATIONS) else 1

# Guarded so the module can be imported and its parts tested without running a single Go test:
# tests/lib/test_mutation_check.py does exactly that.
if __name__ == "__main__":
    sys.exit(main())
