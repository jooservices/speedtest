#!/usr/bin/env python3
"""Create the Speedtest dashboard, alert destinations and alert rules in OpenObserve (idempotent).

  provision_openobserve.py                dry run: print what would be created
  provision_openobserve.py --apply        create or update everything
  provision_openobserve.py --verify       compare the defined alerts with the installation
  provision_openobserve.py --production-alerts [--verify | --apply]
                                           scoped production alert plan, verification or reconciliation

Settings (environment, or --env-file with KEY=VALUE lines such as deploy/observability/vector.env):
  OPENOBSERVE_URL        default http://127.0.0.1:15080
  OPENOBSERVE_ORG        default "default"
  OPENOBSERVE_USER / OPENOBSERVE_PASSWORD   required with --apply and --verify (never printed)
  SPEEDTEST_ALERT_WEBHOOK_URL               optional generic webhook destination (Slack-compatible JSON)
  TELEGRAM_BOT_TOKEN / TELEGRAM_CHAT_ID     optional; when both are set a Telegram destination is created and
                                            every alert uses it. Otherwise the alerts use the placeholder
                                            destination speedtest-unrouted (evaluated, not delivered) and the script says so.
"""
from __future__ import annotations

import argparse
import base64
import json
import os
import sys
import urllib.error
import urllib.request
from pathlib import Path

DASHBOARD_TITLE = "Speedtest overview"
FOLDER = "default"
UNROUTED_DESTINATION = "speedtest-unrouted"


def read_env_file(path: str | None) -> None:
    if not path:
        return
    p = Path(path)
    if p.is_symlink() or not p.is_file() or p.stat().st_mode & 0o077:
        sys.exit(f"Refusing {path}: it must be a regular file readable only by its owner.")
    for line in p.read_text().splitlines():
        line = line.strip()
        if line and not line.startswith("#") and "=" in line:
            key, value = line.split("=", 1)
            os.environ.setdefault(key.strip(), value.strip().strip('"').strip("'"))


# Fixed names for the kind of resource a route addresses. Only these values ever reach an error message.
_RESOURCES = {("alerts", "templates"): "templates", ("alerts", "destinations"): "destinations",
              ("alerts",): "alerts", ("dashboards",): "dashboards", ("streams",): "streams"}


def _resource(path: str) -> str:
    """The fixed category of the route after the org; nothing from the path itself is returned."""
    parts = [part for part in path.split("?", 1)[0].split("/") if part]
    rest = parts[3:] if parts[1:2] == ["v2"] else parts[2:]
    return _RESOURCES.get(tuple(rest[:2])) or _RESOURCES.get(tuple(rest[:1]), "resource")


class Client:
    def __init__(self, url: str, org: str, user: str, password: str):
        self.url, self.org = url.rstrip("/"), org
        self.auth = "Basic " + base64.b64encode(f"{user}:{password}".encode()).decode()
        self.open_request = None

    def call(self, method: str, path: str, body=None):
        data = json.dumps(body).encode() if body is not None else None
        req = urllib.request.Request(self.url + path, data=data, method=method,
                                     headers={"Authorization": self.auth, "Accept": "application/json", "Content-Type": "application/json"})
        try:
            open_request = self.open_request or urllib.request.urlopen
            with open_request(req, timeout=20) as res:
                raw = res.read()
        except urllib.error.HTTPError as error:
            status = error.code
            error.close()
            raise SystemExit(f"OpenObserve {method} failed: HTTP {status} ({_resource(path)})") from None
        except OSError:
            raise SystemExit(f"OpenObserve is not reachable ({method} request failed)") from None
        return json.loads(raw) if raw else None


def ensure(c: "Client", kind: str, name: str, body: dict) -> bool:
    """Create a template or destination, update it when it differs, and leave it alone when it already matches.
    False, with nothing written, when the list cannot be trusted."""
    base = f"/api/{c.org}/alerts/{kind}"
    listed = _named_rows(c.call("GET", base))
    if listed is None:
        print(f"{kind} kept: the {kind} list could not be read, so nothing was created or changed")
        return False
    rows = [row for row in listed if row["name"] == name]
    if not rows:
        c.call("POST", base, body)
    elif not _matches(body, rows[0]):
        c.call("PUT", f"{base}/{name}", body)
    return True


# ---------------------------------------------------------------- dashboard

def panel(n: int, title: str, kind: str, queries: list[tuple[str, str]], x: int, y: int, unit: str | None = None, description: str = "", columns: tuple[str, list[str]] | None = None) -> dict:
    """queries: (promql or sql, stream). SQL starts with SELECT."""
    built = []
    for text, stream in queries:
        is_sql = text.lstrip().upper().startswith("SELECT")
        # A custom SQL panel names the column for the horizontal axis and the columns to plot.
        axis = [{"label": columns[0], "alias": columns[0], "column": columns[0], "color": None, "isDerived": False, "havingConditions": [], "treatAsNonTimestamp": False, "aggregationFunction": None}] if columns and is_sql else []
        values = [{"label": c, "alias": c, "column": c, "color": None, "isDerived": False, "havingConditions": [], "aggregationFunction": None} for c in (columns[1] if columns and is_sql else [])]
        built.append({
            "query": text, "customQuery": True,
            "fields": {"stream": stream, "stream_type": "logs" if is_sql else "metrics", "x": axis, "y": values, "z": [], "filter": {"filterType": "group", "logicalOperator": "AND", "conditions": []}},
            "config": {"promql_legend": "", "layer_type": "scatter", "weight_fixed": 1, "limit": 0, "min": 0, "max": 100},
        })
    return {
        "id": f"Panel_ID{n}", "type": kind, "title": title, "description": description,
        "config": {"show_legends": True, "legends_position": "bottom", "unit": unit, "decimals": 2, "axis_border_show": False, "no_value_replacement": ""},
        "queryType": "sql" if built and built[0]["fields"]["stream_type"] == "logs" else "promql",
        "queries": built, "layout": {"x": x * 2, "y": y, "w": 24, "h": 7, "i": n}, "htmlContent": "", "markdownContent": "",
    }


# The only target labels probe.sh emits today: scheme://host[:port], host = ASCII lower-case DNS name/IPv4 exactly as requested (a-z 0-9 . _ -, <= 253 chars, no colon) or
# a bracketed lower-case IPv6, port = digits only. A colon is allowed only inside brackets or before a numeric port, so a raw legacy
# PROBE_URL with userinfo ("https://user:secret"), path, query, quote or newline is not a safe label. The literal "invalid" is handled apart. One pattern, shared by the alert SQL and dashboard panels 10 and 13.
SAFE_TARGET_PATTERN = r"^https?://([a-z0-9._-]{1,253}|\[[0-9a-f:.]{2,45}\])(:[0-9]{1,5})?$"
SAFE_TARGET_PREDICATE = f"re_match(target, '{SAFE_TARGET_PATTERN}')"
UNSAFE_TARGET_LABEL = "unsafe or legacy target (hidden)"
# target column for dashboard queries: the raw value only when safe (or the literal 'invalid', a visible operator cue), otherwise one constant label (grouped and counted, never shown).
DASHBOARD_TARGET_SQL = f"CASE WHEN target = 'invalid' OR {SAFE_TARGET_PREDICATE} THEN target ELSE '{UNSAFE_TARGET_LABEL}' END AS target"
# probe.sh adds `probe_id`: 12 lower-case hex digits computed on the host (observe.sh -> probe_id.py) as HMAC-SHA256 under a host-local key over the
# named probe's normalized configuration, so it is deterministic (a restart keeps the failure streak) and keyed (no path, host or credential can be
# recovered from it). It keeps two probes on one origin (same safe `target`, different base paths) and a reconfigured probe apart.
# probe.sh refuses to write a record without it, so NO new row can be unkeyed. Rows written before the field existed have no probe_id: they form the
# single explicit partition LEGACY_PROBE_ID (history only, it ages out with the retention). A value that is not exactly 12 lower-case hex digits
# (including the literal 'legacy') is excluded from the alert rows and shown as 'hidden' on the panels.
PROBE_ID_PATTERN = "^[0-9a-f]{12}$"
LEGACY_PROBE_ID = "legacy"
PROBE_ID_VALID_SQL = f"(probe_id IS NULL OR re_match(probe_id, '{PROBE_ID_PATTERN}'))"
PROBE_ID_KEY_SQL = f"COALESCE(probe_id, '{LEGACY_PROBE_ID}')"
# Panels 10 and 13 show "target [probe_id]" in their one existing display column, so two probes on one origin never merge into one row.
DASHBOARD_PROBE_SQL = f"CASE WHEN probe_id IS NULL THEN '{LEGACY_PROBE_ID}' WHEN re_match(probe_id, '{PROBE_ID_PATTERN}') THEN probe_id ELSE 'hidden' END AS probe_id"


def dashboard() -> dict:
    panels = [
        panel(1, "Requests per second by status class", "line", [("sum by (status_class) (rate(http_requests_total[5m]))", "http_requests_total")], 0, 0, "short",
              "Traffic and errors seen by the center."),
        panel(2, "Request latency p95 (seconds)", "line", [("histogram_quantile(0.95, sum by (le) (rate(http_request_duration_seconds_bucket[5m])))", "http_request_duration_seconds_bucket")], 12, 0, "seconds"),
        panel(3, "Nodes offline", "line", [("speedtest_nodes_offline", "speedtest_nodes_offline")], 0, 7, "short", "Enabled nodes without a heartbeat for 5 minutes."),
        panel(4, "Age of the newest result (seconds)", "line", [("speedtest_last_result_age_seconds", "speedtest_last_result_age_seconds")], 12, 7, "seconds", "Rises when no node reports."),
        panel(5, "Notification backlog", "line", [
            ("speedtest_notification_deliveries_pending", "speedtest_notification_deliveries_pending"),
            ("speedtest_notification_deliveries_overdue", "speedtest_notification_deliveries_overdue"),
            ("speedtest_notification_deliveries_failed", "speedtest_notification_deliveries_failed"),
            ("speedtest_notification_outbox_pending", "speedtest_notification_outbox_pending"),
            ("increase(speedtest_notification_delivery_failures_total[15m])", "speedtest_notification_delivery_failures_total"),
            ("increase(speedtest_notification_delivery_uncertain_total[15m])", "speedtest_notification_delivery_uncertain_total")], 0, 14, "short",
              "Pending includes held messages and scheduled retries; overdue counts only messages past their retry time plus the grace period."),
        panel(6, "Oldest pending and submitted notification (seconds)", "line", [
            ("speedtest_notification_oldest_pending_age_seconds", "speedtest_notification_oldest_pending_age_seconds"),
            ("speedtest_notification_oldest_submitted_age_seconds", "speedtest_notification_oldest_submitted_age_seconds")], 12, 14, "seconds",
              "Submitted age waits for a delivery receipt; for messages submitted before the upgrade it is a lower bound."),
        panel(7, "Database pool", "line", [("speedtest_db_pool_acquired_connections", "speedtest_db_pool_acquired_connections"), ("speedtest_db_pool_max_connections", "speedtest_db_pool_max_connections")], 0, 21, "short"),
        panel(8, "Seconds since each background job last succeeded", "line", [("time() - speedtest_job_last_success_timestamp_seconds", "speedtest_job_last_success_timestamp_seconds")], 12, 21, "seconds"),
        panel(9, "Errors in the logs", "bar", [("SELECT histogram(_timestamp, '5 minutes') AS ts, count(*) AS errors FROM \"speedtest_logs\" WHERE level = 'ERROR' GROUP BY ts ORDER BY ts", "speedtest_logs")], 0, 28, "short", columns=("ts", ["errors"])),
        panel(10, "Probe replies by target (observed)", "table", [("SELECT target || ' [' || probe_id || ']' AS target, "
              "SUM(CASE WHEN readyz = 200 THEN 1 ELSE 0 END) AS healthy, "
              "SUM(CASE WHEN readyz = 0 THEN 1 ELSE 0 END) AS no_reply, "
              "SUM(CASE WHEN readyz <> 0 AND readyz <> 200 THEN 1 ELSE 0 END) AS unhealthy "
              f"FROM (SELECT {DASHBOARD_TARGET_SQL}, {DASHBOARD_PROBE_SQL}, readyz FROM \"speedtest_logs\" WHERE component = 'probe' AND target IS NOT NULL) AS t "
              "GROUP BY target, probe_id ORDER BY target, probe_id", "speedtest_logs")], 12, 28, "short",
              "Observed HTTP 200, no-reply and non-200 counts for each target in the selected range. Missing scheduled probes require the separate paired ledger.", columns=("target", ["healthy", "no_reply", "unhealthy"])),
        panel(11, "Disk free (%) and certificate days left", "line", [("SELECT histogram(_timestamp, '5 minutes') AS ts, min(disk_free_pct) AS disk_free_pct, min(CASE WHEN cert_days >= 0 THEN cert_days END) AS cert_days FROM \"speedtest_logs\" WHERE component = 'probe' GROUP BY ts ORDER BY ts", "speedtest_logs")], 0, 35, "short",
              "Certificate days ignore cert_days = -1 (no certificate read, e.g. the internal HTTP probe); disk free is unchanged.", columns=("ts", ["disk_free_pct", "cert_days"])),
        panel(12, "Results accepted, duplicate and rejected per minute", "line", [("sum by (status) (rate(speedtest_results_ingested_total[5m])) * 60", "speedtest_results_ingested_total")], 12, 35, "short"),
        panel(13, "Probe outcomes per target (observed lines)", "table", [(f"SELECT target || ' [' || probe_id || ']' AS target, COALESCE(outcome, 'unknown (no outcome logged)') AS outcome, COUNT(*) AS probes FROM (SELECT {DASHBOARD_TARGET_SQL}, {DASHBOARD_PROBE_SQL}, outcome FROM \"speedtest_logs\" WHERE component = 'probe' AND target IS NOT NULL) AS t GROUP BY target, probe_id, outcome ORDER BY target, probe_id, outcome", "speedtest_logs")], 0, 42, "short",
              "Counts the probe log lines that were observed in the selected range, per target and outcome. Lines from before the outcome field show as unknown. "
              "Scheduled probes that logged nothing are not inferred, so a gap is invisible here; the separate 24h paired ledger is the complete record of scheduled probes.",
              columns=("target", ["outcome", "probes"])),
    ]
    return {"version": 5, "title": DASHBOARD_TITLE, "description": "Health of the Speedtest center: traffic, errors, latency, stale nodes, notifications, database pool and jobs.",
            "role": "", "owner": "", "tabs": [{"tabId": "default", "name": "Overview", "panels": panels}],
            "variables": {"list": [], "showDynamicFilters": False}, "defaultDatetimeDuration": {"type": "relative", "relativeTimePeriod": "6h", "startTime": None, "endTime": None}}


# ---------------------------------------------------------------- alerts

LOG_STREAM = "speedtest_logs"


def promql_alert(name: str, metric: str, query: str, operator: str, threshold: float, minutes: int, description: str, silence: int = 30) -> dict:
    return {"name": name, "stream": metric, "stream_type": "metrics", "kind": "promql", "promql": query, "operator": operator, "threshold": threshold,
            "period": minutes, "description": description, "silence": silence}


def sql_alert(name: str, sql: str, threshold: int, minutes: int, description: str, silence: int = 30, event_type: str = "ui") -> dict:
    return {"name": name, "stream": LOG_STREAM, "stream_type": "logs", "kind": "sql", "sql": sql, "operator": ">=", "threshold": threshold,
            "period": minutes, "description": description, "silence": silence, "event_type": event_type}


# One line per affected probe in the alert notification (OpenObserve row_template; the destination template renders them as {rows}).
# {target}, {probe_id} and {n} are the three columns _probe_sql selects. No quote, backslash or line break, so the rendered destination JSON stays valid.
PROBE_ROW_TEMPLATE = "[{target} probe={probe_id} failures={n}] "
PROBE_ROW_RULES = ("speedtest-probe-unreachable", "speedtest-readyz-failing")


def _probe_sql(failure: str, recovery: str) -> str:
    """One row per valid (target, probe_id) with two or more distinct failures after that probe's own latest recovery in the engine's time window."""
    return (f"SELECT target, probe_id, COUNT(DISTINCT _timestamp) AS n FROM (SELECT target, {PROBE_ID_KEY_SQL} AS probe_id, readyz, _timestamp, "
            f"MAX(CASE WHEN {recovery} THEN _timestamp END) OVER (PARTITION BY target, {PROBE_ID_KEY_SQL}) AS recovered "
            f"FROM \"{LOG_STREAM}\" WHERE component = 'probe' AND target IS NOT NULL AND target NOT IN ('', 'invalid') "
            f"AND {SAFE_TARGET_PREDICATE} AND {PROBE_ID_VALID_SQL} AND COALESCE(outcome, '') <> 'invalid_target') AS p "
            f"WHERE {failure} AND (recovered IS NULL OR _timestamp > recovered) "
            f"GROUP BY target, probe_id HAVING COUNT(DISTINCT _timestamp) >= 2")


# Scheduled configuration alert for a probe that cannot form its request (outcome invalid_target: unusable PROBE_URL, or curl exit 3).
# OpenObserve v1.1.2 compares the trigger threshold with the number of rows the query returns, so the query is deliberately
# NOT an aggregate: each qualifying probe line is one row and one row is enough (the fault is deterministic, not an outage).
# Only bounded enum fields are selected: never target, never a URL. Fixed name; it is the only rule that reads this outcome.
INVALID_TARGET_SQL = (f"SELECT outcome, stage, curl_family FROM \"{LOG_STREAM}\" "
                      f"WHERE component = 'probe' AND outcome = 'invalid_target'")


# New alert name -> the stored name it replaces; that alert is renamed in place under the same id.
LEGACY_NAMES = {"speedtest-probe-unreachable": "speedtest-center-down"}


ALERTS = [
    sql_alert("speedtest-probe-unreachable", _probe_sql("readyz = 0", "readyz > 0"), 1, 3, "Two probe attempts received no HTTP response from the same target within 3 minutes. Check the probe path and internal readiness. Runbook: docs/operations.md#probe-unreachable", 10, "alerts"),
    sql_alert("speedtest-readyz-failing", _probe_sql("readyz > 0 AND readyz <> 200", "readyz = 200"), 1, 5, "A target returned two non-200 readiness responses within 5 minutes since its last HTTP 200. Runbook: docs/operations.md#readyz-failing", event_type="alerts"),
    sql_alert("speedtest-probe-target-invalid", INVALID_TARGET_SQL, 1, 5, "The uptime probe cannot build its request from PROBE_URL, so it checks nothing. Fix the probe configuration. Runbook: docs/operations.md#probe-target-invalid", 60, "alerts"),
    promql_alert("speedtest-5xx-rate", "http_requests_total", "sum(rate(http_requests_total{status_class=\"5xx\"}[5m]))", ">", 0.05, 5, "The center answers server errors. Runbook: docs/operations.md#server-errors"),
    promql_alert("speedtest-latency-p95", "http_request_duration_seconds_bucket", "histogram_quantile(0.95, sum by (le) (rate(http_request_duration_seconds_bucket[5m])))", ">", 1.0, 10, "p95 request latency above one second. Runbook: docs/operations.md#slow-requests"),
    promql_alert("speedtest-no-results", "speedtest_last_result_age_seconds", "speedtest_last_result_age_seconds", ">", 7200, 5, "No result arrived for two hours (twice the default interval). Runbook: docs/operations.md#no-results"),
    promql_alert("speedtest-nodes-offline", "speedtest_nodes_offline", "speedtest_nodes_offline", ">=", 1, 10, "One or more nodes stopped reporting. Runbook: docs/operations.md#nodes-offline"),
    promql_alert("speedtest-notifications-failing", "speedtest_notification_delivery_failures_total", "increase(speedtest_notification_delivery_failures_total[15m])", ">", 0, 5, "A notification delivery failed in the last 15 minutes. Runbook: docs/operations.md#notifications-stuck"),
    promql_alert("speedtest-notifications-stuck", "speedtest_notification_deliveries_overdue", "speedtest_notification_deliveries_overdue", ">", 0, 5, "A pending notification is more than ten minutes past its retry time; held messages and scheduled retries do not count. Runbook: docs/operations.md#notifications-stuck"),
    promql_alert("speedtest-notifications-receipt-delayed", "speedtest_notification_oldest_submitted_age_seconds", "speedtest_notification_oldest_submitted_age_seconds", ">", 600, 5, "A submitted notification has had no delivery receipt for more than ten minutes. Runbook: docs/operations.md#notifications-receipt-delayed"),
    promql_alert("speedtest-notifications-uncertain", "speedtest_notification_delivery_uncertain_total", "increase(speedtest_notification_delivery_uncertain_total[15m])", ">", 0, 5, "A notification delivery outcome became uncertain in the last 15 minutes; do not resend it blindly. Runbook: docs/operations.md#notifications-uncertain"),
    promql_alert("speedtest-db-pool-exhausted", "speedtest_db_pool_acquired_connections", "speedtest_db_pool_acquired_connections / speedtest_db_pool_max_connections", ">=", 0.9, 5, "The database pool is almost fully used. Runbook: docs/operations.md#database-pool"),
    promql_alert("speedtest-job-stale", "speedtest_job_last_success_timestamp_seconds", "time() - (speedtest_job_last_success_timestamp_seconds{job=~\"alerts|notification\"} > 0)", ">", 900, 5, "A loop that runs continuously has not succeeded for 15 minutes. Runbook: docs/operations.md#background-jobs"),
    promql_alert("speedtest-daily-job-stale", "speedtest_job_last_success_timestamp_seconds", "time() - (speedtest_job_last_success_timestamp_seconds{job=~\"retention|geo_backfill\"} > 0)", ">", 93600, 5, "A loop that runs once a day has not succeeded for 26 hours. Runbook: docs/operations.md#background-jobs"),
    sql_alert("speedtest-disk-low", f"SELECT count(*) AS n FROM \"{LOG_STREAM}\" WHERE component = 'probe' AND disk_free_pct >= 0 AND disk_free_pct < 15", 1, 10, "Less than 15% disk space free. Runbook: docs/operations.md#disk-space"),
    sql_alert("speedtest-certificate-expiring", f"SELECT count(*) AS n FROM \"{LOG_STREAM}\" WHERE component = 'probe' AND cert_days >= 0 AND cert_days < 14", 1, 60, "The TLS certificate expires in less than 14 days. Runbook: docs/operations.md#certificate-expiry", 720),
    sql_alert("speedtest-error-burst", f"SELECT count(*) AS n FROM \"{LOG_STREAM}\" WHERE level = 'ERROR'", 20, 5, "Twenty or more error log lines in five minutes. Runbook: docs/operations.md#server-errors"),
]


def alert_body(a: dict, destinations: list[str]) -> dict:
    cond = {"type": a["kind"], "conditions": None, "search_event_type": a.get("event_type", "ui"), "multi_time_range": []}
    if a["kind"] == "sql":
        cond["sql"] = a["sql"]
    else:
        cond["promql"] = a["promql"]
        cond["promql_condition"] = {"column": "value", "operator": a["operator"], "value": a["threshold"]}
    return {"name": a["name"], "stream_type": a["stream_type"], "stream_name": a["stream"], "is_real_time": False, "enabled": True,
            "description": a["description"], "destinations": destinations, "context_attributes": {}, "row_template": PROBE_ROW_TEMPLATE if a["name"] in PROBE_ROW_RULES else "", "query_condition": cond,
            "trigger_condition": {"period": a["period"], "operator": a["operator"], "threshold": int(a["threshold"]) if a["kind"] == "sql" else 1,
                                  "frequency": 1, "cron": "", "frequency_type": "minutes", "silence": a["silence"]}}


def _listing(payload) -> list | None:
    """Alerts come back as {"list": [...]}; destinations come back as a list. Any other shape gives None."""
    rows = payload.get("list") if isinstance(payload, dict) else payload
    return [row for row in rows if isinstance(row, dict)] if isinstance(rows, list) else None


def _records(payload) -> list:
    """The rows of _listing, or [] for any other shape."""
    return _listing(payload) or []


def _named_rows(payload) -> list | None:
    """The rows of a list read before a write. None unless the shape is known and every row is an object with a name."""
    rows = payload.get("list") if isinstance(payload, dict) else payload
    if not isinstance(rows, list):
        return None
    if not all(isinstance(row, dict) and isinstance(row.get("name"), str) and row["name"] for row in rows):
        return None
    return rows


# Top-level fields the server assigns or maintains. A defined body never sets them, so they are not compared.
SERVER_MANAGED = frozenset({"alert_id", "id", "dashboardId", "dashboard_id", "owner", "created", "updated", "created_at",
                            "updated_at", "last_edited_by", "last_triggered_at", "last_satisfied_at", "hash"})


def _empty(value) -> bool:
    return value is None or (isinstance(value, (str, list, dict)) and not value)


def _same_map(want: dict, have) -> bool:
    """Nested maps match on their full key sets: a key on either side must match, and an omitted key equals an empty one."""
    return isinstance(have, dict) and all(_same(want.get(k), have.get(k)) for k in set(want) | set(have))


def _same(want, have) -> bool:
    """True when `have` equals `want`. Nested maps are strict (extra non-empty keys differ); omitted empty equals empty."""
    if _empty(want) and _empty(have):
        return True
    if isinstance(want, dict):
        return _same_map(want, have)
    if isinstance(want, list):
        return isinstance(have, list) and len(want) == len(have) and all(map(_same, want, have))
    if isinstance(want, bool) or isinstance(have, bool):
        return want is have
    return want == have


def _matches(want: dict, have) -> bool:
    return isinstance(have, dict) and all(_same(v, have.get(k)) for k, v in want.items() if k not in SERVER_MANAGED)


# Nested defaults OpenObserve 1.1.2 adds to every stored alert, as (path, key, value). Each is ignored only at that path,
# only with exactly that value and only when the defined body leaves it unset, so align_time 1 or false still differs.
ALERT_DEFAULTS = ((("trigger_condition",), "align_time", True),)
PROMQL_ALERT_DEFAULTS = ((("query_condition", "promql_condition"), "ignore_case", False),)


def _dig(d, path: tuple):
    for key in path:
        d = d.get(key) if isinstance(d, dict) else None
    return d


def _without(have: dict, path: tuple, key: str, value) -> dict:
    """A copy of `have` without the key at `path` when it holds exactly `value` (true is not 1). `have` is never changed."""
    inner = _dig(have, path)
    if not isinstance(inner, dict) or inner.get(key) is not value:
        return have
    copy = outer = dict(have)
    for step in path:
        outer[step] = dict(outer[step])
        outer = outer[step]
    del outer[key]
    return copy


def _stored_alert(want: dict, have: dict) -> dict:
    """`have` without the observed server defaults that `want` leaves unset; any other value still counts as drift."""
    promql = _dig(want, ("query_condition", "type")) == "promql"
    for path, key, value in ALERT_DEFAULTS + (PROMQL_ALERT_DEFAULTS if promql else ()):
        if _dig(want, (*path, key)) is None:
            have = _without(have, path, key, value)
    return have


def _read(c: "Client", path: str):
    """GET that returns None instead of exiting, so an incomplete read leads to an update or to no change, never a delete."""
    try:
        return c.call("GET", path)
    except (SystemExit, Exception):
        return None


def _dashboard_summary(d: dict) -> tuple:
    """(title, id) of one listed dashboard. The v5 list carries only a summary, flat or wrapped in \"v5\"."""
    v5 = d.get("v5") if isinstance(d.get("v5"), dict) else {}
    return d.get("title") or v5.get("title"), d.get("dashboard_id") or d.get("dashboardId") or v5.get("dashboardId")


def _listing_summaries(listing) -> list | None:
    """(title, id) of every listed dashboard, or None when the listing is malformed or any row has no title."""
    rows = listing.get("dashboards") if isinstance(listing, dict) else None
    if not isinstance(rows, list) or not all(isinstance(d, dict) for d in rows):
        return None
    summaries = [_dashboard_summary(d) for d in rows]
    return summaries if all(isinstance(title, str) and title for title, _ in summaries) else None


def _dashboard_ids(listing) -> list | None:
    """Unique ids, in listed order, of dashboards titled DASHBOARD_TITLE, or None when the listing is incomplete
    (malformed, a row without a title, or one of ours without an id). A duplicated id is read and deleted once."""
    summaries = _listing_summaries(listing)
    if summaries is None:
        return None
    ours = [did for title, did in summaries if title == DASHBOARD_TITLE]
    return list(dict.fromkeys(ours)) if all(isinstance(did, str) and did for did in ours) else None


def _dashboard_detail(c: "Client", did: str):
    """The body of one dashboard in its declared version (see _envelope_body), or None when unreadable."""
    return _dashboard_body(_read(c, f"/api/{c.org}/dashboards/{did}?folder={FOLDER}"), did)


def _envelope_body(full: dict):
    """The dashboard inside {"version": 5, "v1": null, ..., "v5": {...}, ..., "v8": null, "hash": ..., "updatedAt": ...}.
    An explicit "version" is authoritative: its slot or nothing, never another slot. Without "version" the newest vN
    is used, and without any vN the flat body itself."""
    slots = [k for k in full if k[:1] == "v" and k[1:].isdigit()]
    if not slots:
        return full
    if "version" not in full:
        return full[max(slots, key=lambda k: int(k[1:]))]
    version = full["version"]
    if isinstance(version, bool) or not isinstance(version, int):
        return None
    return full.get(f"v{version}")


def _dashboard_body(full, did: str):
    """The body from _envelope_body. None unless it is our titled dashboard with tabs and this id, so a bad declared
    slot is never replaced by another one."""
    if not isinstance(full, dict):
        return None
    body = _envelope_body(full)
    if not isinstance(body, dict) or body.get("title") != DASHBOARD_TITLE or not isinstance(body.get("tabs"), list):
        return None
    own = body.get("dashboardId") or body.get("dashboard_id")
    return body if own in (None, "", did) else None


def _read_dashboards(c: "Client", base: str) -> tuple:
    """Return (ids, details, reason); reason is non-empty when the listing or a same-titled dashboard was unreadable."""
    ids = _dashboard_ids(c.call("GET", f"{base}?folder={FOLDER}"))
    if ids is None:
        return None, None, "kept: the dashboard list could not be read, so nothing was deleted or replaced"
    details = {did: _dashboard_detail(c, did) for did in ids}
    if any(detail is None for detail in details.values()):
        return None, None, "kept: the existing dashboard could not be read, so nothing was deleted or replaced"
    return ids, details, ""


def _matching_id(want: dict, details: dict):
    """The id of the first dashboard that already matches ours, or None."""
    return next((did for did, detail in details.items() if _matches(want, detail)), None)


def _delete_others(c: "Client", base: str, ids: list, keep) -> None:
    for did in ids:
        if did != keep:
            c.call("DELETE", f"{base}/{did}?folder={FOLDER}")


def _dashboard_outcome(keep, ids: list) -> str:
    if keep is not None:
        return "unchanged"
    return "replaced" if ids else "created"


def reconcile_dashboard(c: "Client") -> str:
    """Keep a matching dashboard; otherwise create ours, then remove the old ones. Nothing changes unless the listing
    and every same-titled dashboard were read completely."""
    want, base = dashboard(), f"/api/{c.org}/dashboards"
    ids, details, reason = _read_dashboards(c, base)
    if reason:
        return reason
    keep = _matching_id(want, details)
    if keep is None:
        # Create first: a failed POST exits before any delete, so the old dashboard survives.
        c.call("POST", f"{base}?folder={FOLDER}", want)
    _delete_others(c, base, ids, keep)
    return _dashboard_outcome(keep, ids)


def reconcile_alert(c: "Client", a: dict, row: dict | None, destinations: list[str]) -> str:
    """Create, update in place, or leave one alert. Routing comes from the per-alert route; the list omits it."""
    body = alert_body(a, destinations)
    if row is None:
        c.call("POST", f"/api/v2/{c.org}/alerts", body)
        return "created"
    alert_id = row.get("alert_id") or row.get("id")
    if not alert_id:
        return "skipped: the alert list gave no id to update"
    have = _read(c, f"/api/v2/{c.org}/alerts/{alert_id}")
    stored = _stored_alert(body, have) if isinstance(have, dict) and "error" not in have else None
    if not isinstance(stored, dict) or stored.get("name") != row.get("name", a["name"]):
        return "kept: the alert could not be read or did not carry its name, so it was not changed"
    if stored.get("name") == a["name"] and _matches(body, stored):
        return "unchanged"
    c.call("PUT", f"/api/v2/{c.org}/alerts/{alert_id}", body)
    return "updated"


def _by_name(rows: list) -> tuple[dict, set]:
    """The first row per name, plus the names the list returns more than once."""
    current, twice = {}, set()
    for row in rows:
        name = row.get("name")
        if name in current:
            twice.add(name)
        current.setdefault(name, row)
    return current, twice


def _streams(c: "Client") -> dict | None:
    """Stream names per type. None, after saying which list failed, when a list cannot be trusted."""
    streams = {}
    for kind in ("logs", "metrics"):
        rows = _named_rows(c.call("GET", f"/api/{c.org}/streams?type={kind}"))
        if rows is None:
            print(f"alerts kept: the {kind} stream list could not be read, so no alert was created or changed")
            return None
        streams[kind] = {row["name"] for row in rows}
    return streams


def reconcile_alerts(c: "Client", destinations: list[str]) -> bool:
    """Reconcile every defined alert. False when one was kept or skipped; alerts waiting for a stream do not count."""
    rows = _named_rows(c.call("GET", f"/api/v2/{c.org}/alerts"))
    if rows is None:
        print("alerts kept: the alert list could not be read, so no alert was created or changed")
        return False
    current, twice = _by_name(rows)
    streams = _streams(c)
    if streams is None:
        return False
    pending, ok = [], True
    for a in ALERTS:
        legacy = LEGACY_NAMES.get(a["name"], "")
        if a["name"] in twice or legacy in twice:
            result = "kept: the alert list holds this name more than once, so nothing was changed or deleted"
        elif legacy in current and a["name"] in current:
            result = "kept: both the legacy and the new alert name exist, so nothing was changed or deleted"
        elif a["stream"] not in streams[a["stream_type"]]:
            # OpenObserve only accepts an alert on a stream that exists; it appears with the first data point.
            pending.append(a["name"])
            continue
        else:
            result = reconcile_alert(c, a, current.get(a["name"]) or current.get(legacy), destinations)
        print("alert", a["name"], result)
        ok &= not result.startswith(("kept:", "skipped:"))
    if pending:
        print("waiting for data before these alerts can be created (run this script again later):", ", ".join(pending))
    return ok


def verify_installation(c: "Client") -> int:
    """Compare ALERTS with the installation. Print each difference and return 1, or 0 when every rule matches.

    A match means each defined rule is present, enabled, and pointed only at destinations that exist and are
    not the placeholder. The comparison reads ALERTS at call time.
    """
    found = {}
    for row in _records(c.call("GET", f"/api/v2/{c.org}/alerts")):
        name = row.get("name")
        if name:
            found[name] = _with_routing(c, row)
    known = set()
    for row in _records(c.call("GET", f"/api/{c.org}/alerts/destinations")):
        name = row.get("name")
        if name:
            known.add(name)
    problems = 0
    for alert in ALERTS:
        problems += _report_rule(alert["name"], found.get(alert["name"]), known)
    for legacy in LEGACY_NAMES.values():
        if legacy in found:
            print(f"alert {legacy}: legacy name still present")
            problems += 1
    if problems:
        return 1
    print(f"alerts match ({len(ALERTS)})")
    return 0


def _with_routing(c: "Client", row: dict) -> dict:
    """Return the row with its destinations.

    Measured against the installation this script provisions: the alert list omits `destinations` entirely
    (its rows carry alert_id, enabled, stream_name and the trigger, and nothing about routing), while the
    per-alert route returns it. Reading routing from the list row therefore reports every rule as unrouted on
    a correct installation, so each alert is fetched by its id. A row without an id, or a fetch that fails,
    keeps whatever the list gave so the caller still reports the difference rather than crashing.
    """
    alert_id = row.get("alert_id") or row.get("id")
    if not alert_id:
        return row
    try:
        full = c.call("GET", f"/api/v2/{c.org}/alerts/{alert_id}")
    except (SystemExit, Exception):
        # Client.call raises SystemExit for an HTTP error or an unreachable host, which Exception alone does
        # not catch, so one failed detail read would stop the whole verification instead of reporting the
        # differences it had already found.
        return row
    return {**row, **full} if isinstance(full, dict) else row


def _report_rule(name: str, current: dict | None, known: set[str]) -> int:
    if current is None:
        print(f"missing: {name}")
        return 1
    problems = 0
    if current.get("enabled") is not True:
        print(f"disabled: {name}")
        problems += 1
    raw = current.get("destinations")
    if not isinstance(raw, list):
        print(f"destination does not exist: {name}")
        return problems + 1
    destinations = [item for item in raw if isinstance(item, str)]
    if not destinations:
        print(f"destination does not exist: {name}")
        return problems + 1
    if UNROUTED_DESTINATION in destinations:
        print(f"unrouted: {name}")
        problems += 1
    for dest in destinations:
        if dest not in known:
            print(f"destination does not exist: {name} -> {dest}")
            problems += 1
    return problems


def _settings() -> dict:
    """Connection and destination settings from the environment (secrets are never printed)."""
    bot, chat = os.environ.get("TELEGRAM_BOT_TOKEN", ""), os.environ.get("TELEGRAM_CHAT_ID", "")
    return {
        "url": os.environ.get("OPENOBSERVE_URL", "http://127.0.0.1:15080"),
        "org": os.environ.get("OPENOBSERVE_ORG", "default"),
        "webhook": os.environ.get("SPEEDTEST_ALERT_WEBHOOK_URL", ""),
        "bot": bot,
        "chat": chat,
    }


def _dry_run(cfg: dict) -> int:
    print(f"dry run against {cfg['url']} org {cfg['org']}")
    print(f"dashboard: {DASHBOARD_TITLE} ({len(dashboard()['tabs'][0]['panels'])} panels)")
    telegram = "yes" if cfg["bot"] and cfg["chat"] else "no (token not supplied)"
    print(f"destinations: webhook={'yes' if cfg['webhook'] else 'no'} telegram={telegram}")
    for a in ALERTS:
        print(f"alert: {a['name']} [{a['kind']}] period {a['period']} min")
    return 0


def _client(cfg: dict, verify: bool) -> "Client":
    user, password = os.environ.get("OPENOBSERVE_USER", ""), os.environ.get("OPENOBSERVE_PASSWORD", "")
    if not user or not password:
        mode = "--verify" if verify else "--apply"
        sys.exit(f"OPENOBSERVE_USER and OPENOBSERVE_PASSWORD are required with {mode} (they are never printed).")
    return Client(cfg["url"], cfg["org"], user, password)


def _organization_row(row) -> bool:
    return isinstance(row, dict) and all(
        isinstance(row.get(field), str) and bool(row[field]) for field in ("name", "identifier")
    )


def verify_org(c: "Client") -> None:
    """Require the authenticated API to bind this ID uniquely to the Speedtest display name."""
    response = _read(c, "/api/organizations")
    rows = response.get("data") if isinstance(response, dict) else None
    if not isinstance(rows, list) or not all(map(_organization_row, rows)):
        sys.exit("OpenObserve Speedtest organization could not be verified.")
    matches = [(row["name"], row["identifier"]) for row in rows
               if row["name"].casefold() == "speedtest" or row["identifier"] == c.org]
    if matches != [("speedtest", c.org)]:
        sys.exit("OpenObserve Speedtest organization could not be verified.")


def _destination(c: "Client", name: str, url: str, text: str) -> bool:
    """Reconcile the template and the destination called name; False when either failed."""
    return bool(ensure(c, "templates", name, {"name": name, "body": text, "type": "http", "title": ""})
                and ensure(c, "destinations", name, {"name": name, "url": url, "method": "post", "skip_tls_verify": False, "template": name, "headers": {}, "type": "http"}))


def _wanted_destinations(cfg: dict) -> list[tuple[str, str, str]]:
    """Telegram or a webhook when supplied, as (name, url, template body)."""
    wanted = []
    if cfg["webhook"]:
        wanted.append(("speedtest-webhook", cfg["webhook"], json.dumps({"text": "Speedtest alert {alert_name}: {alert_description} {rows}"})))
    if cfg["bot"] and cfg["chat"]:
        wanted.append(("speedtest-telegram", f"https://api.telegram.org/bot{cfg['bot']}/sendMessage",
                       json.dumps({"chat_id": cfg["chat"], "text": "Speedtest alert {alert_name}\n{alert_description}\n{rows}"})))
    return wanted


def _reconcile_destinations(c: "Client", cfg: dict) -> tuple[list[str], list[str]]:
    """Return (destination names, names that could not be reconciled)."""
    wanted = _wanted_destinations(cfg)
    unrouted = not wanted
    if unrouted:
        # OpenObserve refuses an alert without a destination. Until a real one is supplied the alerts point at a
        # destination that cannot deliver: they evaluate and show their state in OpenObserve, nothing reaches a person.
        # OpenObserve's SSRF guard rejects private and unresolvable hosts, so the placeholder is a public address that
        # ignores the call; the body carries no alert text.
        wanted = [(UNROUTED_DESTINATION, "https://example.com/", json.dumps({"alert": "unrouted"}))]
    broken = [name for name, url, text in wanted if not _destination(c, name, url, text)]
    if unrouted:
        print("WARNING: no real destination configured (set TELEGRAM_BOT_TOKEN and TELEGRAM_CHAT_ID, or SPEEDTEST_ALERT_WEBHOOK_URL, and run again): alerts are evaluated but delivered nowhere")
    return [name for name, _url, _text in wanted], broken


def _apply(c: "Client", cfg: dict, dashboard_only: bool) -> int:
    # Dashboard: leave a matching one alone, otherwise replace the one with our title.
    status = reconcile_dashboard(c)
    print("dashboard", status)
    settled = not status.startswith("kept:")
    if dashboard_only:
        return 0 if settled else 1
    destinations, broken = _reconcile_destinations(c, cfg)
    # Alerts.
    if broken:
        print("alerts kept: a destination could not be reconciled, so no alert was created or changed")
        return 1
    settled &= reconcile_alerts(c, destinations)
    return 0 if settled else 1


def _parse_args() -> argparse.Namespace:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--apply", action="store_true")
    ap.add_argument("--verify", action="store_true", help="compare the defined alerts with the installation and exit non-zero when they differ")
    ap.add_argument("--env-file")
    ap.add_argument("--dashboard-only", action="store_true", help="skip destinations and alerts (production alerts run in Prometheus/Alertmanager)")
    ap.add_argument("--production-alerts", action="store_true", help="plan or reconcile alerts in the dedicated production organization")
    ap.add_argument("--backup", help="new owner-only alert backup and recovery journal for production --apply")
    ap.add_argument("--center-revision", help="approved Center build from the protected ingestion proof")
    ap.add_argument("--center-instance", help="approved Center process from the protected ingestion proof")
    ap.add_argument("--expect", action="append", default=[], help="one safe target=probe_id pair per active production probe")
    return ap.parse_args()


def _validate_args(args: argparse.Namespace) -> None:
    if args.verify and (args.apply or args.dashboard_only):
        sys.exit("--verify only reads the installation; do not combine it with --apply or --dashboard-only.")
    if args.production_alerts:
        if args.dashboard_only or (args.backup and not args.apply):
            sys.exit("--production-alerts requires alert-only options; --backup is for --apply.")
    elif any((args.backup, args.center_revision, args.center_instance, args.expect)):
        sys.exit("production options require --production-alerts.")


def main() -> int:
    args = _parse_args()
    read_env_file(args.env_file)
    cfg = _settings()
    _validate_args(args)
    if args.production_alerts:
        from provision_openobserve_production import run

        return run(args, cfg)
    if args.apply and not args.dashboard_only and os.environ.get("OPENOBSERVE_ENVIRONMENT") not in {
        "development", "staging", "test"
    }:
        sys.exit("legacy alert --apply requires an explicit non-production environment; production alerts require --production-alerts --apply.")
    if not args.apply and not args.verify:
        return _dry_run(cfg)
    c = _client(cfg, args.verify)
    if args.verify:
        return verify_installation(c)
    return _apply(c, cfg, args.dashboard_only)


if __name__ == "__main__":
    raise SystemExit(main())
