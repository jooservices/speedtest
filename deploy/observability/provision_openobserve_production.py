"""Plan, verify and reconcile the approved alert manifest through OpenObserve loopback."""
from __future__ import annotations

import json
import math
import os
import re
import sys
import time
from datetime import UTC, datetime
from http.client import HTTPException
from pathlib import Path
from typing import NamedTuple
from urllib.parse import urlsplit
from urllib.request import HTTPRedirectHandler, ProxyHandler, build_opener

import provision_openobserve as manifest
from check_probe_rows import ORG, parse_expect

ALERT_ID = re.compile(r"[A-Za-z0-9_-]{1,100}")
BUILD_REVISION = re.compile(r"[0-9a-f]{40}")
CENTER_INSTANCE = re.compile(r"[0-9a-f]{32}")
WINDOW_US = 5 * 60 * 1_000_000
MAX_ALERTS = 1000
BUILD_STREAM = "speedtest_build_info"
CENTER_FILTER = "service = 'center' AND environment = 'production'"
# The DB pool expression reads a second metric in addition to its primary stream.
QUERY_STREAMS = {"speedtest_db_pool_max_connections"}
PROBE_FIELDS = ("target", "probe_id", "readyz", "outcome", "stage", "curl_family", "disk_free_pct", "cert_days", "level")
# Classifications emitted by probe.sh. Include its explicit unknown values.
PROBE_LABELS = {
    "outcome": ("ready", "unready", "http_other", "dns_failure", "dns_timeout", "connect_failed",
                "connect_timeout", "post_connect_timeout", "tls_failure", "response_timeout", "transfer_timeout",
                "invalid_target", "unknown"),
    "stage": ("dns", "connect", "post_connect", "tls", "first_byte", "response", "unknown"),
    "curl_family": ("none", "url", "dns", "connect", "tls", "timeout", "transfer", "other"),
}
REQUIRED = {"stream_type", "stream_name", "is_real_time", "enabled", "destinations", "query_condition", "trigger_condition"}
# v1.1.2 persists these options outside the manifest fields. Nondefault values change the alert's behavior.
ALERT_OPTIONS = {"row_template_type": "String", "tz_offset": 0, "pending_period_sec": 0,
                 "keep_firing_for": 0, "creates_incident": False, "notify_on_recovery": False,
                 "recovery_destinations": [], "workflows": []}


class PreflightError(Exception):
    """Messages contain fixed diagnostics and manifest names only."""


def require(condition, reason):
    if not condition:
        raise PreflightError(reason)


def openobserve_call(client, method, path, body=None):
    # Client.call redacts the route, credential and HTTP response body from failures.
    try:
        return client.call(method, path, body)
    except SystemExit as error:
        raise PreflightError(str(error)) from None
    except (HTTPException, ValueError, RecursionError):
        raise PreflightError(f"OpenObserve {method} failed ({manifest._resource(path)})") from None


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *_args, **_kwargs):
        return None


def split_url(value):
    try:
        parts = urlsplit(value)
        valid = value.isascii() and all(32 < ord(char) < 127 for char in value)
        if valid and parts.hostname and "@" not in parts.netloc and parts.port != 0:
            return parts
    except ValueError:
        pass
    raise PreflightError("invalid configured origin or destination URL") from None


def connect(cfg):
    origin = split_url(cfg["url"])
    require(origin.scheme in {"http", "https"} and origin.hostname in {"127.0.0.1", "::1"}
            and origin.path in {"", "/"} and not any(char in cfg["url"] for char in "?#"),
            "use the explicit OpenObserve loopback origin through the authorized administration path")
    require(os.environ.get("OPENOBSERVE_URL") and os.environ.get("OPENOBSERVE_ENVIRONMENT") == "production",
            "explicit OPENOBSERVE_URL and OPENOBSERVE_ENVIRONMENT=production are required")
    require(ORG.fullmatch(cfg["org"]) and cfg["org"].casefold() != "default",
            "OPENOBSERVE_ORG must identify the dedicated Speedtest organization")
    client = manifest._client(cfg, verify=True)
    client.open_request = build_opener(ProxyHandler({}), NoRedirect()).open
    return client


def matching_route(client, kind, name):
    listed = openobserve_call(client, "GET", f"/api/{client.org}/alerts/{kind}")
    rows = manifest._named_rows(listed)
    require(rows is not None, f"{kind} inventory is unreadable")
    matches = [row for row in rows if row["name"].casefold() == name]
    require(len(matches) == 1, f"expected one approved name in the {kind} inventory")
    return matches[0]


def unique_fields(pairs):
    fields = dict(pairs)
    if len(fields) != len(pairs):
        raise ValueError("duplicate template field")
    return fields


def check_route(client, cfg):
    routes = manifest._wanted_destinations(cfg)
    require(len(routes) == 1 and bool(cfg["bot"]) == bool(cfg["chat"]),
            "configure exactly one approved webhook or complete Telegram route")
    name, url, template_body = routes[0]
    endpoint = split_url(url)
    require(endpoint.scheme == "https" and "#" not in url
            and endpoint.hostname.rstrip(".") not in {"example.com", "www.example.com"},
            "approved destination must use a real HTTPS endpoint")
    destination = matching_route(client, "destinations", name)
    expected = {"name": name, "url": url, "method": "post", "skip_tls_verify": False,
                "template": name, "type": "http", "headers": {}, "metadata": {}, "emails": []}
    require(manifest._matches(expected, destination), "installed destination differs from approved route")
    template = matching_route(client, "templates", name)
    try:
        body = json.loads(template.get("body", ""), object_pairs_hook=unique_fields)
    except (TypeError, ValueError):
        body = None
    require(template["name"] == name and template.get("type") == "http" and body == json.loads(template_body),
            "installed template differs from approved route")
    return [name]


def check_streams(client):
    required = {kind: {rule["stream"] for rule in manifest.ALERTS if rule["stream_type"] == kind}
                for kind in ("logs", "metrics")}
    required["metrics"].update(QUERY_STREAMS | {BUILD_STREAM})
    for kind, names in required.items():
        payload = openobserve_call(client, "GET", f"/api/{client.org}/streams?type={kind}")
        rows = manifest._named_rows(payload)
        require(rows is not None, f"{kind} stream inventory is unreadable")
        missing = names - {row["name"] for row in rows}
        require(not missing, "missing production streams: " + ", ".join(sorted(missing)))
    return required["metrics"]


def search(client, kind, sql, start, end):
    query = {"sql": sql, "start_time": start, "end_time": end, "from": 0, "size": 1}
    body = openobserve_call(client, "POST", f"/api/{client.org}/_search?type={kind}", {"query": query})
    return search_hits(body)


def latest(client, kind, sql, end, service):
    hits = search(client, kind, sql, end - WINDOW_US, end)
    if hits is None or len(hits) != 1:
        return {}
    sample = hits[0]
    stamp = sample.get("_timestamp")
    if (type(stamp) is int and end - WINDOW_US <= stamp <= end
            and sample.get("environment") == "production" and sample.get("service") == service):
        return sample
    return {}


def search_hits(body):
    if not isinstance(body, dict) or body.get("is_partial") is not False:
        return None
    if "error" in body or "error_detail" in body:
        return None
    hits = body.get("hits")
    if not isinstance(hits, list) or not all(isinstance(hit, dict) for hit in hits):
        return None
    total = body.get("total")
    return hits if type(total) is int and total == len(hits) else None


def check_metrics(client, metrics, end, revision, instance):
    check_center_source(client, end, revision, instance)
    for stream in sorted(metrics - {BUILD_STREAM}):
        sql = (f'SELECT _timestamp, service, environment FROM "{stream}" WHERE {CENTER_FILTER} '
               "ORDER BY _timestamp DESC LIMIT 1")
        require(latest(client, "metrics", sql, end, "center"), "no fresh production metric sample: " + stream)


def check_center_source(client, end, revision, instance):
    # Read across all production Center series first. Filtering by the approved identity would hide a newer build.
    fields = "_timestamp, service, environment, build_revision, center_instance"
    sql = f'SELECT {fields} FROM "{BUILD_STREAM}" WHERE {CENTER_FILTER} ORDER BY _timestamp DESC LIMIT 1'
    build = latest(client, "metrics", sql, end, "center")
    require((build.get("build_revision"), build.get("center_instance")) == (revision, instance),
            "no fresh production Center metric for the approved build and process")
    # OpenObserve can order tied timestamps arbitrarily. A competing series at that time is ambiguous.
    stamp = build["_timestamp"]
    sql = (f'SELECT _timestamp FROM "{BUILD_STREAM}" WHERE {CENTER_FILTER} AND _timestamp >= {stamp} '
           f"AND (build_revision IS NULL OR build_revision <> '{revision}' OR center_instance IS NULL "
           f"OR center_instance <> '{instance}') LIMIT 1")
    require(search(client, "metrics", sql, stamp, end) == [],
            "competing or unreadable production Center sources at the latest build timestamp")


def check_isolation(client, metrics, end):
    # Alert expressions use their whole organization. Reject mixed or untagged inputs during the longest rule window.
    start = end - max(rule["period"] for rule in manifest.ALERTS) * 60 * 1_000_000
    for kind, streams in (("logs", {manifest.LOG_STREAM}), ("metrics", metrics)):
        for stream in sorted(streams):
            sql = (f'SELECT _timestamp FROM "{stream}" '
                   "WHERE environment IS NULL OR environment <> 'production' LIMIT 1")
            require(search(client, kind, sql, start, end) == [],
                    "non-production input or incomplete isolation readback: " + stream)


def check_probes(client, probes, end):
    fields = ", ".join(("_timestamp", "service", "environment", "component", *PROBE_FIELDS))
    for index, (target, probe_id) in enumerate(probes, 1):
        sql = (f'SELECT {fields} FROM "{manifest.LOG_STREAM}" WHERE service = \'probe\' '
               "AND environment = 'production' AND component = 'probe' "
               f"AND target = '{target}' AND probe_id = '{probe_id}' ORDER BY _timestamp DESC LIMIT 1")
        row = latest(client, "logs", sql, end, "probe")
        require((row.get("target"), row.get("probe_id")) == (target, probe_id) and valid_probe(row),
                f"no complete fresh classified record for expected production probe {index}")


def valid_probe(row):
    level = row.get("level")
    return (row.get("component") == "probe" and isinstance(level, str) and bool(level.strip())
            and all(row.get(key) in labels for key, labels in PROBE_LABELS.items())
            and valid_probe_observations(row))


def valid_probe_observations(row):
    status = row.get("readyz")
    observations = (row.get("disk_free_pct"), row.get("cert_days"))
    return (type(status) is int and (status == 0 or status in range(100, 600))
            and all(type(value) is int or (type(value) is float and math.isfinite(value)) for value in observations))


def check_inputs(client, args):
    unsafe = [rule["name"] for rule in manifest.ALERTS if rule["kind"] == "sql" and rule.get("event_type") != "alerts"]
    require(not unsafe, "scheduled SQL validation is required for: " + ", ".join(unsafe))
    require(BUILD_REVISION.fullmatch(args.center_revision or "") and CENTER_INSTANCE.fullmatch(args.center_instance or ""),
            "approved Center revision and instance from protected ingestion verification are required")
    try:
        probes = parse_expect(args.expect)
    except ValueError as error:
        raise PreflightError(str(error)) from None
    streams = check_streams(client)
    end = time.time_ns() // 1000
    check_metrics(client, streams, end, args.center_revision, args.center_instance)
    check_probes(client, probes, end)
    check_isolation(client, streams, end)


class Change(NamedTuple):
    desired: dict
    alert_id: str | None = None
    original: dict | None = None


class AlertInventory:
    def __init__(self, client):
        self.client = client
        self.base = f"/api/v2/{client.org}/alerts"

    def rows(self):
        reply = openobserve_call(self.client, "GET", f"{self.base}?page_size={MAX_ALERTS}")
        rows = manifest._named_rows(reply)
        require(rows is not None and len(rows) < MAX_ALERTS, "alert inventory is unreadable or incomplete")
        total = reply.get("total", len(rows)) if isinstance(reply, dict) else len(rows)
        require(type(total) is int and total == len(rows), "alert inventory is unreadable or incomplete")
        return rows

    def detail(self, alert_id, name):
        row = openobserve_call(self.client, "GET", f"{self.base}/{alert_id}")
        require(isinstance(row, dict) and row.get("name") == name and not row.get("error")
                and all(row.get(key) in (None, alert_id) for key in ("id", "alert_id")),
                "unreadable alert detail: " + name)
        require(REQUIRED <= row.keys() and valid_definition(row), "invalid alert detail: " + name)
        require(row.get("org_id", self.client.org) == self.client.org, "alert belongs to a different organization: " + name)
        require(manifest._matches(ALERT_OPTIONS, ALERT_OPTIONS | row), "unsupported alert behavior: " + name)
        return {key: value for key, value in row.items() if key != "org_id" and key not in manifest.SERVER_MANAGED}

    def snapshot(self, desired):
        names = {rule["name"] for rule in manifest.ALERTS}
        allowed = names | set(manifest.LEGACY_NAMES.values())
        rows = self.rows()
        by_name, duplicates = manifest._by_name(rows)
        require(not (duplicates & allowed), "duplicate manifest rule: " + ", ".join(sorted(duplicates & allowed)))
        require(not any(name.casefold().startswith("speedtest-") and name not in allowed for name in by_name),
                "unexpected Speedtest alert name in dedicated organization")
        ids = [item.get("alert_id") or item.get("id") for item in rows]
        return [self.inspect(body, by_name, ids) for body in desired]

    def inspect(self, wanted, by_name, ids):
        name = wanted["name"]
        legacy = manifest.LEGACY_NAMES.get(name)
        require(not (name in by_name and legacy in by_name), "legacy and exact rules both exist: " + name)
        row = by_name.get(name) or by_name.get(legacy)
        if row is None:
            return Change(wanted)
        alert_id = row.get("alert_id") or row.get("id")
        require(isinstance(alert_id, str) and ALERT_ID.fullmatch(alert_id) and ids.count(alert_id) == 1,
                "unverified alert ID: " + name)
        return Change(wanted, alert_id, self.detail(alert_id, row["name"]))

    def write(self, method, alert_id, body=None):
        path = self.base if alert_id is None else f"{self.base}/{alert_id}"
        return openobserve_call(self.client, method, path, body)


def valid_definition(row):
    return (type(row["enabled"]) is bool and type(row["is_real_time"]) is bool
            and isinstance(row["query_condition"], dict) and isinstance(row["trigger_condition"], dict)
            and isinstance(row["destinations"], list) and all(isinstance(item, str) for item in row["destinations"]))


def matches(desired, installed):
    if installed is None:
        return False
    # v1.1.2 trims the row template on save, including the probe template's trailing separator.
    canonical = desired | {"row_template": desired["row_template"].strip()}
    return manifest._matches(canonical, manifest._stored_alert(canonical, installed))


def changes_in(snapshot):
    return [change for change in snapshot if not matches(change.desired, change.original)]


class ApplyJournal:
    """A private, exclusive file written and read back before changing the installation."""

    def __init__(self, path, org, changes):
        self.path = Path(path)
        content = {"organization": org, "changes": [change._asdict() for change in changes]}
        fd = os.open(self.path, os.O_CREAT | os.O_EXCL | os.O_RDWR, 0o600)
        with os.fdopen(fd, "w+", encoding="utf-8") as stream:
            self._write(stream, content)
            stream.seek(0)
            require(json.loads(stream.readline()) == content, "could not read back alert backup")
        parent_fd = os.open(self.path.parent, os.O_DIRECTORY)
        try:
            os.fsync(parent_fd)
        finally:
            os.close(parent_fd)

    @staticmethod
    def _write(stream, body):
        stream.write(json.dumps(body, sort_keys=True) + "\n")
        stream.flush()
        os.fsync(stream.fileno())

    def record(self, action, name, alert_id):
        with self.path.open("a", encoding="utf-8") as stream:
            self._write(stream, {"action": action, "name": name, "id": alert_id})


def apply_one(inventory, change, attempted):
    desired, known_id, original = change
    name = desired["name"]
    current = inventory.snapshot([desired])[0]
    require((current.alert_id, current.original) == (known_id, original), "alert changed after preflight: " + name)
    # Track attempted updates before the request. A failed create without an ID cannot be proven as ours.
    attempted.append((change, known_id))
    response = inventory.write("PUT" if known_id else "POST", known_id, {**(original or {}), **desired})
    if known_id:
        return known_id
    created_id = (response.get("id") or response.get("alert_id")) if isinstance(response, dict) else None
    require(isinstance(created_id, str) and ALERT_ID.fullmatch(created_id),
            "creation acknowledgement has no trustworthy alert ID: " + name)
    attempted[-1] = (change, created_id)
    return created_id


def restore_one(inventory, change, alert_id):
    current = inventory.snapshot([change.desired])[0]
    # An unsuccessful or unacknowledged creation can still have committed. Never delete an unknown ID.
    if alert_id is None:
        return current.original is None
    if change.original is not None and current.alert_id == alert_id and current.original == change.original:
        return True
    if current.alert_id != alert_id or not matches(change.desired, current.original):
        return False
    if change.original is None:
        inventory.write("DELETE", alert_id)
        return inventory.snapshot([change.desired])[0].original is None
    inventory.write("PUT", alert_id, change.original)
    return inventory.detail(alert_id, change.original["name"]) == change.original


def rollback(inventory, attempted, journal):
    restored = True
    for change, alert_id in reversed(attempted):
        try:
            recovered = restore_one(inventory, change, alert_id)
            journal.record("restored" if recovered else "requires-recovery", change.desired["name"], alert_id)
        except (PreflightError, OSError):
            recovered = False
        restored &= recovered
    return restored


def report(snapshot):
    print(f"alert readback UTC: {datetime.now(UTC).isoformat(timespec='seconds')}")
    for change in snapshot:
        name = change.desired["name"]
        if change.original is None:
            print(f"missing: {name}")
        elif not matches(change.desired, change.original):
            print(f"drift: {name} ({change.alert_id})")
        else:
            print(f"match: {name} ({change.alert_id})")


def apply(inventory, snapshot, cfg, args):
    desired = [change.desired for change in snapshot]
    require(inventory.snapshot(desired) == snapshot, "alert inventory changed after preflight")
    changes = changes_in(snapshot)
    if not changes:
        report(snapshot)
        print("alert writes: 0")
        return 0
    require(args.backup, "a new private --backup path is required before alert writes")
    journal = ApplyJournal(args.backup, inventory.client.org, changes)
    attempted = []
    try:
        for change in changes:
            journal.record("attempt", change.desired["name"], change.alert_id)
            alert_id = apply_one(inventory, change, attempted)
            journal.record("acknowledged", change.desired["name"], alert_id)
            detail = inventory.detail(alert_id, change.desired["name"])
            require(matches(change.desired, detail), "alert write readback differs: " + change.desired["name"])
        check_route(inventory.client, cfg)
        result = inventory.snapshot(desired)
        require(not changes_in(result), "final alert readback differs from manifest")
        expected_ids = {row.desired["name"]: row.alert_id for row in snapshot}
        expected_ids.update((change.desired["name"], alert_id) for change, alert_id in attempted)
        require(all(row.alert_id == expected_ids[row.desired["name"]] for row in result),
                "alert IDs changed before final readback")
    except (PreflightError, OSError, KeyboardInterrupt) as error:
        if not rollback(inventory, attempted, journal):
            raise PreflightError("apply failed; scoped recovery is incomplete, inspect the private backup") from None
        reason = str(error) if isinstance(error, PreflightError) else "interrupted or unable to write backup"
        raise PreflightError("apply failed; attempted changes recovered: " + reason) from None
    report(result)
    print(f"alert writes: {len(changes)}")
    return 0


def run(args, cfg):
    try:
        client = connect(cfg)
        manifest.verify_org(client)
        route = check_route(client, cfg)
        desired = [manifest.alert_body(rule, route) for rule in manifest.ALERTS]
        inventory = AlertInventory(client)
        snapshot = inventory.snapshot(desired)
        if args.verify:
            report(snapshot)
            return int(bool(changes_in(snapshot)))
        check_inputs(client, args)
        if args.apply:
            require(check_route(client, cfg) == route, "approved route changed after preflight")
            return apply(inventory, snapshot, cfg, args)
        report(snapshot)
        print(f"planned alert writes: {len(changes_in(snapshot))}")
        return 0
    except PreflightError as error:
        print(f"production alerts: {error}", file=sys.stderr)
    except OSError:
        print("production alerts: could not persist or read the private backup", file=sys.stderr)
    return 1
