#!/usr/bin/env python3
"""Cutover check (JOOST-245): is there a fresh OpenObserve row for EACH active probe, matched by (target, probe_id)?

    python3 -I check_probe_rows.py --env-file deploy/observability/vector.env --expect https://speedtest.example.test=a1b2c3d4e5f6 \\
        --expect http://127.0.0.1:18090=0123456789ab [--window-minutes 5]

Every --expect is the `target` and `probe_id` that `observe.sh probe-status` printed for one active probe. One row of any other probe never
satisfies it. Prints one `ok` / `MISSING` line per expected pair (only the validated pair itself, never a row, a credential or a URL path) and
exits 1 when any pair is missing or the query fails, 0 only when all are present. It reads the stream; it injects no fault and writes nothing.
The credentials come from the 0600 env file (never argv); the query is bounded to 100 groups and a 1-60 minute window.
"""
import argparse
import base64
import json
import pathlib
import re
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

TARGET = re.compile(r"^https?://(\[[0-9a-f:.]{2,45}\]|[a-z0-9._-]{1,253})(:[0-9]{1,5})?$")
PROBE_ID = re.compile(r"^[0-9a-f]{12}$")
HOST = re.compile(r"^(\[[0-9a-f:.]{2,45}\]|[A-Za-z0-9._-]{1,253})$")
MAX_PAIRS = 50
ORG = re.compile(r"^[A-Za-z0-9_-]{1,64}$")
FIELDS = ("OPENOBSERVE_URL", "OPENOBSERVE_ORG", "OPENOBSERVE_USER", "OPENOBSERVE_PASSWORD")


def build_sql(expected):
    """Only the validated expected pairs are selected (the regexes admit no quote), so old partitions cannot crowd an active pair out."""
    pairs = " OR ".join(f"(target = '{t}' AND probe_id = '{p}')" for t, p in expected)
    return ("SELECT target, probe_id, count(*) AS n FROM speedtest_logs WHERE component = 'probe' AND msg = 'probe' AND probe_id IS NOT NULL AND target IS NOT NULL "
            f"AND ({pairs}) GROUP BY target, probe_id ORDER BY target, probe_id LIMIT 100")


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *a, **k):
        return None


def read_settings(path):
    """The four OpenObserve fields come ONLY from the explicit 0600 env file; the inherited environment is never consulted."""
    p = pathlib.Path(path)
    if p.is_symlink() or not p.is_file() or p.stat().st_mode & 0o077:
        raise ValueError("the env file must be a regular file readable only by its owner")
    found = {}
    for line in p.read_text().splitlines():
        line = line.strip()
        if line and not line.startswith("#") and "=" in line:
            key, value = line.split("=", 1)
            key = key.strip()
            if key in FIELDS:
                found.setdefault(key, value.strip().strip('"').strip("'"))
    return found


def validate_url(url):
    try:
        parts = urllib.parse.urlsplit(url)
        host, _ = parts.hostname, parts.port
    except ValueError:
        raise ValueError("OPENOBSERVE_URL is not a valid origin") from None
    if (parts.scheme not in ("http", "https") or not host or parts.username is not None or parts.password is not None
            or parts.path not in ("", "/") or parts.query or parts.fragment or "@" in parts.netloc or not HOST.fullmatch(host.lower() if ":" not in host else f"[{host}]")):
        raise ValueError("OPENOBSERVE_URL must be http(s)://host[:port] with no userinfo, path, query or fragment")
    return f"{parts.scheme}://{parts.netloc}"


def parse_expect(values):
    pairs = []
    for v in values:
        target, sep, pid = v.rpartition("=")
        if not sep or not TARGET.fullmatch(target) or not PROBE_ID.fullmatch(pid):
            raise ValueError("--expect must be <safe scheme://host[:port] target>=<12 lower-case hex probe_id>")
        pairs.append((target, pid))
    if not pairs:
        raise ValueError("give one --expect per active probe")
    pairs = list(dict.fromkeys(pairs))
    if len(pairs) > MAX_PAIRS:
        raise ValueError(f"at most {MAX_PAIRS} --expect pairs")
    return pairs


def missing(expected, rows):
    """The expected (target, probe_id) pairs that no fresh row carries. rows: dicts with target and probe_id."""
    seen = {(r.get("target"), r.get("probe_id")) for r in rows if isinstance(r, dict)}
    return [pair for pair in expected if pair not in seen]


def fetch_rows(origin, org, auth, expected, window_minutes):
    now = int(time.time() * 1_000_000)
    body = {"query": {"sql": build_sql(expected), "start_time": now - window_minutes * 60 * 1_000_000, "end_time": now, "from": 0, "size": 100}}
    req = urllib.request.Request(f"{origin}/api/{org}/_search?type=logs", data=json.dumps(body).encode(), method="POST",
                                 headers={"Authorization": auth, "Accept": "application/json", "Content-Type": "application/json"})
    try:
        with urllib.request.build_opener(urllib.request.ProxyHandler({}), _NoRedirect).open(req, timeout=20) as res:
            reply = json.loads(res.read())
    except urllib.error.HTTPError as error:
        status = error.code
        error.close()
        raise SystemExit(f"OpenObserve search failed: HTTP {status}") from None
    except (OSError, ValueError):
        raise SystemExit("OpenObserve is not reachable or returned an unreadable reply") from None
    hits = reply.get("hits") if isinstance(reply, dict) else None
    if not isinstance(hits, list):
        raise SystemExit("OpenObserve returned an unexpected search reply")
    return hits


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--env-file", required=True)
    ap.add_argument("--expect", action="append", default=[])
    ap.add_argument("--window-minutes", type=int, default=5)
    args = ap.parse_args(argv)
    try:
        expected = parse_expect(args.expect)
    except ValueError as e:
        print(f"check_probe_rows: {e}", file=sys.stderr)
        return 2
    if not 1 <= args.window_minutes <= 60:
        print("check_probe_rows: --window-minutes must be 1-60", file=sys.stderr)
        return 2
    try:
        cfg = read_settings(args.env_file)
        if not cfg.get("OPENOBSERVE_URL"):
            raise ValueError("OPENOBSERVE_URL is required in the env file")
        origin = validate_url(cfg["OPENOBSERVE_URL"])
    except (ValueError, OSError):
        print("check_probe_rows: the env file is unusable or lacks a valid explicit OPENOBSERVE_URL", file=sys.stderr)
        return 2
    user, password = cfg.get("OPENOBSERVE_USER", ""), cfg.get("OPENOBSERVE_PASSWORD", "")
    org = cfg.get("OPENOBSERVE_ORG", "")
    if not user or not password or not ORG.fullmatch(org):
        print("check_probe_rows: OPENOBSERVE_USER, OPENOBSERVE_PASSWORD and OPENOBSERVE_ORG are required in the env file and the org must be a plain name (never printed)", file=sys.stderr)
        return 2
    auth = "Basic " + base64.b64encode(f"{user}:{password}".encode()).decode()
    gone = missing(expected, fetch_rows(origin, org, auth, expected, args.window_minutes))
    for pair in expected:
        print(f"{'MISSING' if pair in gone else 'ok'} {pair[0]} probe_id={pair[1]}")
    return 1 if gone else 0


if __name__ == "__main__":
    sys.exit(main())
