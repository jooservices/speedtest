import contextlib
import importlib.util
import io
import json
import os
import pathlib
import re
import sys
import threading
import unittest
import urllib.parse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

SPEC = importlib.util.spec_from_file_location("provision", pathlib.Path(__file__).resolve().parents[2] / "deploy/observability/provision_openobserve.py")
provision = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(provision)


def stale_rules() -> list[dict]:
    """The rules that watch a background loop's last success."""
    return [alert for alert in provision.ALERTS if alert["name"].endswith("job-stale")]


def rule_jobs(rule: dict) -> set[str]:
    """The job names a rule's own selector covers."""
    return set(re.search(r'job=~"([^"]+)"', rule["promql"]).group(1).split("|"))


def evaluate_stale_rule(rule: dict, samples: dict[str, float], now: float) -> dict[str, float]:
    """The age each sample reports to the rule, for the samples the rule holds on.

    This follows the rule's own selector, its "> 0" filter and its operator and threshold, which is
    what "the rule holds" means for this expression; it is not a PromQL engine. The expressions
    themselves were evaluated against the installation through its PromQL endpoint and the result is
    recorded on JOOST-213.
    """
    operators = {">": lambda left, right: left > right, ">=": lambda left, right: left >= right}
    held = {}
    for job, timestamp in samples.items():
        if job not in rule_jobs(rule):
            continue
        if "> 0" in rule["promql"] and timestamp <= 0:
            continue
        age = now - timestamp
        if operators[rule["operator"]](age, rule["threshold"]):
            held[job] = age
    return held


class DashboardTests(unittest.TestCase):
    def test_every_panel_has_a_unique_id_a_query_and_a_place(self):
        panels = provision.dashboard()["tabs"][0]["panels"]
        ids = [p["id"] for p in panels]
        self.assertEqual(len(ids), len(set(ids)))
        self.assertEqual(len(panels), 12)
        for p in panels:
            self.assertTrue(p["queries"][0]["query"])
            self.assertIn(p["queryType"], ("promql", "sql"))
            self.assertLessEqual(p["layout"]["x"] + p["layout"]["w"], 48, "panels stay inside the 48-column grid")

    def test_sql_panels_name_their_axis_columns(self):
        for p in provision.dashboard()["tabs"][0]["panels"]:
            if p["queryType"] == "sql":
                fields = p["queries"][0]["fields"]
                self.assertTrue(fields["x"] and fields["y"], p["title"])

    def test_dashboard_is_json(self):
        json.dumps(provision.dashboard())


NOTIFICATION_RULES = ("speedtest-notifications-failing", "speedtest-notifications-stuck",
                      "speedtest-notifications-receipt-delayed", "speedtest-notifications-uncertain")


def alert_named(name: str) -> dict:
    return next(alert for alert in provision.ALERTS if alert["name"] == name)


def rule_holds(rule: dict, value: float) -> bool:
    """Whether the rule's operator and threshold hold for the value its query returns."""
    operators = {">": lambda left, right: left > right, ">=": lambda left, right: left >= right}
    return operators[rule["operator"]](value, rule["threshold"])


class NotificationRuleTests(unittest.TestCase):
    def test_the_four_notification_rules_exist_and_the_total_is_sixteen(self):
        self.assertEqual(len(provision.ALERTS), 16)
        for name in NOTIFICATION_RULES:
            self.assertEqual(alert_named(name)["stream_type"], "metrics", name)

    def test_AC1_held_and_scheduled_deliveries_do_not_make_the_stuck_rule_hold(self):
        rule = alert_named("speedtest-notifications-stuck")
        self.assertEqual(rule["promql"], "speedtest_notification_deliveries_overdue")
        self.assertEqual(rule["stream"], "speedtest_notification_deliveries_overdue")
        self.assertNotIn("pending", rule["promql"])
        self.assertEqual((rule["operator"], rule["threshold"]), (">", 0))
        # Five pending messages, all held by quiet hours or waiting for a future retry: none is overdue.
        self.assertFalse(rule_holds(rule, 0))
        self.assertTrue(rule_holds(rule, 1))

    def test_AC2_a_delayed_receipt_fires_on_its_own_rule_and_a_repeated_terminal_state_counts_once(self):
        delayed = alert_named("speedtest-notifications-receipt-delayed")
        stuck = alert_named("speedtest-notifications-stuck")
        self.assertEqual(delayed["promql"], "speedtest_notification_oldest_submitted_age_seconds")
        self.assertEqual((delayed["operator"], delayed["threshold"]), (">", 600))
        # Nothing pending or overdue, one message submitted 601 s ago without a receipt.
        self.assertTrue(rule_holds(delayed, 601))
        self.assertFalse(rule_holds(stuck, 0))
        self.assertFalse(rule_holds(delayed, 600))
        self.assertFalse(rule_holds(delayed, 0))
        self.assertEqual(delayed["stream"], "speedtest_notification_oldest_submitted_age_seconds")
        uncertain = alert_named("speedtest-notifications-uncertain")
        self.assertEqual(uncertain["promql"], "increase(speedtest_notification_delivery_uncertain_total[15m])")
        self.assertEqual(uncertain["stream"], "speedtest_notification_delivery_uncertain_total")
        self.assertEqual((uncertain["operator"], uncertain["threshold"]), (">", 0))
        # The Go integration tests show that a duplicate or out-of-order terminal state leaves the counter unchanged.
        # Here only the rule's comparison is checked. An increase() result of 0 does not fire and a positive result does.
        self.assertFalse(rule_holds(uncertain, 0))
        self.assertTrue(rule_holds(uncertain, 1))

    def test_AC3_the_failing_rule_follows_the_durable_counter_not_the_failed_rows(self):
        rule = alert_named("speedtest-notifications-failing")
        self.assertEqual(rule["promql"], "increase(speedtest_notification_delivery_failures_total[15m])")
        self.assertEqual(rule["stream"], "speedtest_notification_delivery_failures_total")
        self.assertNotIn("deliveries_failed", rule["promql"])
        self.assertEqual((rule["operator"], rule["threshold"]), (">", 0))
        # The Go integration tests show that deleting an old failed row leaves the durable counter unchanged.
        # Here only the rule's comparison is checked. Any positive increase() result fires and 0 does not.
        self.assertTrue(rule_holds(rule, 1))
        self.assertFalse(rule_holds(rule, 0))

    def test_the_backlog_panel_shows_pending_and_overdue_and_keeps_the_old_series(self):
        panels = provision.dashboard()["tabs"][0]["panels"]
        queries = [q["query"] for p in panels for q in p["queries"]]
        for metric in ("speedtest_notification_deliveries_pending", "speedtest_notification_deliveries_failed",
                       "speedtest_notification_outbox_pending", "speedtest_notification_oldest_pending_age_seconds",
                       "speedtest_notification_deliveries_overdue", "speedtest_notification_oldest_submitted_age_seconds",
                       "speedtest_notification_delivery_failures_total", "speedtest_notification_delivery_uncertain_total"):
            self.assertTrue(any(metric in query for query in queries), metric)
        by_id = {p["id"]: [q["query"] for q in p["queries"]] for p in panels}
        for query in ("speedtest_notification_deliveries_pending", "speedtest_notification_deliveries_overdue",
                      "speedtest_notification_deliveries_failed", "speedtest_notification_outbox_pending",
                      "increase(speedtest_notification_delivery_failures_total[15m])",
                      "increase(speedtest_notification_delivery_uncertain_total[15m])"):
            self.assertIn(query, by_id["Panel_ID5"])
        for query in ("speedtest_notification_oldest_pending_age_seconds", "speedtest_notification_oldest_submitted_age_seconds"):
            self.assertIn(query, by_id["Panel_ID6"])


class AlertTests(unittest.TestCase):
    def test_names_are_unique_and_every_alert_has_a_runbook_entry(self):
        names = [a["name"] for a in provision.ALERTS]
        self.assertEqual(len(names), len(set(names)))
        runbook = (pathlib.Path(__file__).resolve().parents[2] / "docs/operations.md").read_text()
        for a in provision.ALERTS:
            anchor = a["description"].split("docs/operations.md#")[1].split()[0].rstrip(".")
            self.assertIn(f"### {anchor}", runbook, f"{a['name']} points at a missing runbook entry")

    def test_AC3_every_reported_job_has_exactly_one_stale_rule_and_none_is_excluded(self):
        """The job list is read from the product, so a loop added there without a rule fails here.

        Measured on the installation on 2026-12-16 through its PromQL endpoint: one 900-second threshold over
        every loop reported geo_backfill stale by 12394 seconds, because it runs once a day, while retention
        was quiet only because the rule excluded it by name. Splitting the rule by cadence leaves both quiet
        on a healthy installation and needs no exclusion.
        """
        source = pathlib.Path(__file__).resolve().parents[2] / "internal/center/telemetry/telemetry.go"
        listed = re.search(r'for _, job := range \[\]string\{([^}]*)\}', source.read_text(encoding="utf-8"))
        self.assertIsNotNone(listed, "the telemetry job list moved; this test reads it from the product")
        jobs = {name.strip().strip('"') for name in listed.group(1).split(",") if name.strip()}
        self.assertTrue(jobs, "no loop names were read from the product")
        covered = {}
        for alert in provision.ALERTS:
            if not alert["name"].endswith("job-stale"):
                continue
            self.assertNotIn("!=", alert["promql"], f"{alert['name']} excludes a loop by name")
            # telemetry.go sets every loop's timestamp to 0 at startup and a daily loop does not run until its
            # hour, so an unfiltered subtraction reports time since the epoch for up to a day after a restart.
            self.assertIn("> 0", alert["promql"], f"{alert['name']} does not exclude an unset timestamp")
            for job in jobs:
                if re.search(rf'\b{re.escape(job)}\b', alert["promql"]):
                    covered.setdefault(job, []).append(alert["name"])
        self.assertEqual(sorted(covered), sorted(jobs), f"loops with no stale rule: {sorted(jobs - set(covered))}")
        for job, rules in covered.items():
            self.assertEqual(len(rules), 1, f"{job} is watched by more than one rule: {rules}")

    def test_AC1_a_job_whose_last_success_is_zero_does_not_hold(self):
        """A loop reads zero until it first succeeds, and telemetry.go resets it to zero at startup.

        The filter is what makes the rule quiet there, so the same samples are evaluated against the
        rule as written and against the rule with its filter removed: the first must hold nothing, the
        second must hold both jobs, which is this criterion's before-and-after in one test.
        """
        now = 1797386400
        samples = {"alerts": 0, "notification": 0, "retention": 0, "geo_backfill": 0}
        for rule in stale_rules():
            self.assertEqual(evaluate_stale_rule(rule, samples, now), {}, f"{rule['name']} held on an unset timestamp")
            unfiltered = dict(rule, promql=rule["promql"].replace(" > 0", ""))
            held = evaluate_stale_rule(unfiltered, samples, now)
            self.assertEqual(sorted(held), sorted(rule_jobs(rule)), f"{rule['name']} without the filter must hold every job")
            for age in held.values():
                self.assertGreater(age, 1_000_000_000, "an unfiltered subtraction reports the time since the epoch")

    def test_AC2_a_job_older_than_the_threshold_holds_and_names_the_job(self):
        now = 1797386400
        for rule in stale_rules():
            for job in rule_jobs(rule):
                late = {job: now - rule["threshold"] - 60}
                self.assertEqual(sorted(evaluate_stale_rule(rule, late, now)), [job])
                fresh = {job: now - rule["threshold"] + 60}
                self.assertEqual(evaluate_stale_rule(rule, fresh, now), {}, f"{rule['name']} held inside its threshold")

    def test_AC2_a_daily_loop_measured_at_its_own_cadence_is_quiet(self):
        """Measured on the installation on 2026-12-16: geo_backfill last succeeded 12394 seconds ago,
        which a 900-second threshold calls stale and its own 26-hour threshold does not."""
        now, age = 1797386400, 12394
        daily = next(r for r in stale_rules() if r["name"] == "speedtest-daily-job-stale")
        continuous = next(r for r in stale_rules() if r["name"] == "speedtest-job-stale")
        samples = {"geo_backfill": now - age}
        self.assertEqual(evaluate_stale_rule(daily, samples, now), {})
        at_continuous_threshold = dict(daily, threshold=continuous["threshold"])
        self.assertEqual(sorted(evaluate_stale_rule(at_continuous_threshold, samples, now)), ["geo_backfill"])

    def test_AC4_every_rule_is_provisioned_with_the_destination_that_reaches_the_owner(self):
        """AC4's first half: a provisioned rule carries the owner's destination and not the placeholder.
        The hour of silence after provisioning is operational and is recorded on the ticket."""
        bodies = [provision.alert_body(alert, ["speedtest-telegram"]) for alert in provision.ALERTS]
        # The count is read from the script, not pinned here: splitting the stale rule by cadence made
        # it fourteen, the JOOST-222 notification rules made it sixteen, and the documentation states the
        # same number (asserted below).
        self.assertEqual(len(bodies), len(provision.ALERTS))
        self.assertGreaterEqual(len(bodies), 16)
        documentation = (pathlib.Path(__file__).resolve().parents[2] / "docs/observability.md").read_text(encoding="utf-8")
        self.assertIn(f"{len(provision.ALERTS)} alert rules", documentation, "the documented rule count differs from the script")
        for body in bodies:
            self.assertEqual(body["destinations"], ["speedtest-telegram"])
            self.assertNotIn("speedtest-unrouted", body["destinations"])
            self.assertTrue(body["enabled"])

    def test_promql_and_sql_bodies(self):
        promql = next(a for a in provision.ALERTS if a["kind"] == "promql")
        body = provision.alert_body(promql, ["speedtest-telegram"])
        self.assertEqual(body["query_condition"]["type"], "promql")
        self.assertEqual(body["query_condition"]["promql_condition"]["operator"], promql["operator"])
        self.assertEqual(body["destinations"], ["speedtest-telegram"])
        sql = next(a for a in provision.ALERTS if a["kind"] == "sql")
        body = provision.alert_body(sql, ["d"])
        self.assertEqual(body["query_condition"]["type"], "sql")
        self.assertEqual(body["stream_type"], "logs")
        self.assertEqual(body["trigger_condition"]["threshold"], int(sql["threshold"]))

    def test_the_metrics_the_alerts_read_are_documented(self):
        doc = (pathlib.Path(__file__).resolve().parents[2] / "docs/observability.md").read_text()
        for a in provision.ALERTS:
            self.assertIn(a["name"], doc)


class DryRunTests(unittest.TestCase):
    def test_dry_run_needs_no_credentials_and_writes_nothing(self):
        import io, contextlib, sys
        out = io.StringIO()
        argv, sys.argv = sys.argv, ["provision"]
        try:
            with contextlib.redirect_stdout(out):
                self.assertEqual(provision.main(), 0)
        finally:
            sys.argv = argv
        self.assertIn("dry run", out.getvalue())
        self.assertIn("alert: speedtest-center-down", out.getvalue())


_GENERATED = object()
_ENV_KEYS = (
    "OPENOBSERVE_URL", "OPENOBSERVE_ORG", "OPENOBSERVE_USER", "OPENOBSERVE_PASSWORD",
    "SPEEDTEST_ALERT_WEBHOOK_URL", "TELEGRAM_BOT_TOKEN", "TELEGRAM_CHAT_ID",
)
_REAL_DESTINATION = "speedtest-telegram"
_UNROUTED = "speedtest-unrouted"
_PASSWORD = "test-password"


class FakeOpenObserve:
    """In-process OpenObserve. A second POST of the same name is kept, so a duplicate shows up."""

    def __init__(self):
        self.templates = []
        self.destinations = []
        self.alerts = []
        self.detail_failures = set()
        self.dashboards = []
        self.streams = {"logs": [], "metrics": []}
        self.requests = []
        self.alerts_body = _GENERATED
        self.destinations_body = _GENERATED
        self._alert_seq = 0
        self._dashboard_seq = 0
        self._httpd = None
        self._thread = None

    def start(self):
        fake = self

        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, fmt, *args):
                return

            def do_GET(self):
                self._dispatch("GET")

            def do_POST(self):
                self._dispatch("POST")

            def do_PUT(self):
                self._dispatch("PUT")

            def do_DELETE(self):
                self._dispatch("DELETE")

            def _dispatch(self, method):
                length = int(self.headers.get("Content-Length", "0") or 0)
                raw = self.rfile.read(length) if length else b""
                body = json.loads(raw.decode()) if raw else None
                parsed = urllib.parse.urlsplit(self.path)
                fake.requests.append((method, parsed.path, body))
                status, payload = fake.route(method, parsed.path, urllib.parse.parse_qs(parsed.query), body)
                data = json.dumps(payload).encode()
                self.send_response(status)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

        self._httpd = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self._thread = threading.Thread(target=self._httpd.serve_forever, daemon=True)
        self._thread.start()
        host, port = self._httpd.server_address
        self.url = f"http://{host}:{port}"
        return self

    def stop(self):
        if self._httpd is not None:
            self._httpd.shutdown()
            self._httpd.server_close()
            self._thread.join(timeout=5)
            self._httpd = None

    def route(self, method, path, query, body):
        parts = [part for part in path.split("/") if part]
        if len(parts) >= 4 and parts[0] == "api" and parts[1] == "v2":
            return self._alerts_route(method, parts[3:], body)
        if len(parts) >= 3 and parts[0] == "api":
            return self._org_route(method, parts[2:], query, body)
        return 404, {"error": "not found", "method": method, "path": path}

    def _org_route(self, method, rest, query, body):
        if rest[:1] == ["dashboards"]:
            return self._dashboards(method, rest[1:], body)
        if rest[:2] == ["alerts", "templates"]:
            return self._named(self.templates, method, rest[2:], body)
        if rest[:2] == ["alerts", "destinations"]:
            return self._destinations(method, rest[2:], body)
        if rest == ["streams"] and method == "GET":
            kind = (query.get("type") or ["logs"])[0]
            return 200, {"list": [{"name": name} for name in self.streams.get(kind, [])]}
        return 404, {"error": "not found", "rest": rest, "method": method}

    def _destinations(self, method, extra, body):
        if method == "GET" and not extra:
            if self.destinations_body is _GENERATED:
                return 200, [dict(item) if isinstance(item, dict) else item for item in self.destinations]
            return 200, self.destinations_body
        return self._named(self.destinations, method, extra, body)

    def _named(self, collection, method, extra, body):
        if method == "GET" and not extra:
            return 200, [dict(item) if isinstance(item, dict) else item for item in collection]
        if method == "POST" and not extra:
            collection.append(dict(body))
            return 200, collection[-1]
        if method == "PUT" and len(extra) == 1:
            name = urllib.parse.unquote(extra[0])
            for item in collection:
                if item.get("name") == name:
                    item.clear()
                    item.update(body)
                    return 200, item
            return 404, {"error": "missing", "name": name}
        return 404, {"error": "bad route", "method": method}

    def _alerts_route(self, method, rest, body):
        if rest[:1] != ["alerts"]:
            return 404, {"error": "not alerts"}
        extra = rest[1:]
        if method == "GET" and not extra:
            if self.alerts_body is _GENERATED:
                # Measured against the real installation on 2026-12-16: the alert list omits "destinations"
                # entirely and only the per-alert route carries it. The fake has to do the same, or a
                # verification that reads routing from the list row passes here and fails on every real
                # installation.
                rows = []
                for item in self.alerts:
                    if not isinstance(item, dict):
                        rows.append(item)
                        continue
                    rows.append({k: v for k, v in item.items() if k != "destinations"})
                return 200, {"list": rows}
            return 200, self.alerts_body
        if method == "GET" and len(extra) == 1:
            alert_id = urllib.parse.unquote(extra[0])
            if alert_id in self.detail_failures:
                return 500, {"error": "detail read failed", "alert_id": alert_id}
            for item in self.alerts:
                if isinstance(item, dict) and item.get("alert_id") == alert_id:
                    return 200, dict(item)
            return 404, {"error": "missing alert", "alert_id": alert_id}
        if method == "POST" and not extra:
            self._alert_seq += 1
            item = dict(body)
            item["alert_id"] = f"a{self._alert_seq}"
            self.alerts.append(item)
            return 200, item
        if method == "PUT" and len(extra) == 1:
            alert_id = urllib.parse.unquote(extra[0])
            for item in self.alerts:
                if item.get("alert_id") == alert_id:
                    item.clear()
                    item.update(body)
                    item["alert_id"] = alert_id
                    return 200, item
            return 404, {"error": "missing alert", "alert_id": alert_id}
        return 404, {"error": "bad alert route", "method": method}

    def _dashboards(self, method, extra, body):
        if method == "GET" and not extra:
            listed = [{"title": item.get("title"), "dashboard_id": item["dashboard_id"]} for item in self.dashboards]
            return 200, {"dashboards": listed}
        if method == "POST" and not extra:
            self._dashboard_seq += 1
            item = dict(body)
            item["dashboard_id"] = f"d{self._dashboard_seq}"
            self.dashboards.append(item)
            return 200, {"dashboard_id": item["dashboard_id"]}
        if method == "DELETE" and len(extra) == 1:
            dash_id = urllib.parse.unquote(extra[0])
            kept = [item for item in self.dashboards if item.get("dashboard_id") != dash_id]
            if len(kept) == len(self.dashboards):
                return 404, {"error": "missing dashboard", "dashboard_id": dash_id}
            self.dashboards = kept
            return 200, {}
        return 404, {"error": "bad dashboard route", "method": method}


def _missing_lines():
    return "".join(f"missing: {alert['name']}\n" for alert in provision.ALERTS)


class InstallationTests(unittest.TestCase):
    def setUp(self):
        self.fake = FakeOpenObserve().start()
        self.addCleanup(self.fake.stop)
        self._env = {key: os.environ.get(key) for key in _ENV_KEYS}
        self._argv = sys.argv
        self.addCleanup(self._restore)

    def _restore(self):
        sys.argv = self._argv
        for key, value in self._env.items():
            if value is None:
                os.environ.pop(key, None)
            else:
                os.environ[key] = value

    def env(self, user="oo-user", password=_PASSWORD, **extra):
        for key in _ENV_KEYS:
            os.environ.pop(key, None)
        os.environ["OPENOBSERVE_URL"] = self.fake.url
        os.environ["OPENOBSERVE_ORG"] = "default"
        if user is not None:
            os.environ["OPENOBSERVE_USER"] = user
        if password is not None:
            os.environ["OPENOBSERVE_PASSWORD"] = password
        for key, value in extra.items():
            os.environ[key] = value

    def cli(self, *args):
        sys.argv = ["provision", *args]
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            code = provision.main()
        text = out.getvalue()
        self.assertNotIn(_PASSWORD, text)
        self.assertNotIn("file-password", text)
        return code, text

    def seed_destination(self, name=_REAL_DESTINATION):
        self.fake.destinations.append({"name": name, "url": "https://hooks.example/speedtest", "method": "post", "template": name, "type": "http"})

    def seed_alerts(self, *, skip=(), disabled=(), destinations=None, destination_for=None, omit_enabled=()):
        for alert in provision.ALERTS:
            name = alert["name"]
            if name in skip:
                continue
            if destination_for is not None:
                dests = destination_for(name)
            elif destinations is not None:
                dests = list(destinations)
            else:
                dests = [_REAL_DESTINATION]
            item = {"name": name, "alert_id": f"id-{name}", "destinations": dests}
            if name not in omit_enabled:
                item["enabled"] = name not in disabled
            self.fake.alerts.append(item)

    def seed_streams(self):
        for alert in provision.ALERTS:
            bucket = self.fake.streams[alert["stream_type"]]
            if alert["stream"] not in bucket:
                bucket.append(alert["stream"])

    def test_dry_run_does_not_call_the_server(self):
        self.env()
        code, out = self.cli()
        self.assertEqual(code, 0)
        self.assertIn("dry run", out)
        self.assertIn("alert: speedtest-center-down", out)
        self.assertEqual(self.fake.requests, [])

    def test_apply_dashboard_only_skips_alerts(self):
        self.env()
        code, out = self.cli("--apply", "--dashboard-only")
        self.assertEqual(code, 0)
        self.assertIn("dashboard created", out)
        self.assertEqual(self.fake.alerts, [])
        self.assertEqual(self.fake.destinations, [])
        self.assertEqual(self.fake.templates, [])
        posted = [path for method, path, _ in self.fake.requests if method == "POST"]
        self.assertEqual(posted, ["/api/default/dashboards"])

    def test_apply_requires_credentials(self):
        self.env(user="oo-user", password="")
        with self.assertRaises(SystemExit) as caught:
            self.cli("--apply")
        self.assertEqual(caught.exception.code, "OPENOBSERVE_USER and OPENOBSERVE_PASSWORD are required with --apply (they are never printed).")
        self.assertEqual(self.fake.requests, [])

    def test_apply_twice_creates_no_duplicate_rule_destination_or_template(self):
        self.env()
        self.seed_streams()
        first, first_out = self.cli("--apply")
        self.assertEqual(first, 0)
        self.assertIn("WARNING:", first_out)
        self.assertEqual([item["name"] for item in self.fake.alerts], [alert["name"] for alert in provision.ALERTS])
        self.assertEqual([item["name"] for item in self.fake.destinations], [_UNROUTED])
        self.assertEqual([item["name"] for item in self.fake.templates], [_UNROUTED])
        self.fake.requests.clear()
        second, _ = self.cli("--apply")
        self.assertEqual(second, 0)
        self.assertEqual([item["name"] for item in self.fake.alerts], [alert["name"] for alert in provision.ALERTS])
        self.assertEqual([item["name"] for item in self.fake.destinations], [_UNROUTED])
        self.assertEqual([item["name"] for item in self.fake.templates], [_UNROUTED])
        posts = [path for method, path, _ in self.fake.requests if method == "POST" and path != "/api/default/dashboards"]
        puts = [path for method, path, _ in self.fake.requests if method == "PUT"]
        self.assertEqual(posts, [])
        self.assertEqual(sorted(puts), sorted(
            [f"/api/v2/default/alerts/{item['alert_id']}" for item in self.fake.alerts]
            + [f"/api/default/alerts/destinations/{_UNROUTED}", f"/api/default/alerts/templates/{_UNROUTED}"]
        ))

    def test_apply_updates_a_changed_rule_in_place(self):
        self.env()
        self.seed_streams()
        target = provision.ALERTS[0]
        original = target["description"]
        try:
            self.assertEqual(self.cli("--apply")[0], 0)
            kept = next(item for item in self.fake.alerts if item["name"] == target["name"])
            alert_id = kept["alert_id"]
            target["description"] = original + " revised"
            self.fake.requests.clear()
            code, _ = self.cli("--apply")
        finally:
            target["description"] = original
        self.assertEqual(code, 0)
        same = [item for item in self.fake.alerts if item["name"] == target["name"]]
        self.assertEqual(len(same), 1)
        self.assertEqual(same[0]["alert_id"], alert_id)
        self.assertEqual(same[0]["description"], original + " revised")
        self.assertEqual(len(self.fake.alerts), len(provision.ALERTS))
        alert_posts = [path for method, path, _ in self.fake.requests if method == "POST" and path == "/api/v2/default/alerts"]
        alert_puts = [(path, body) for method, path, body in self.fake.requests if method == "PUT" and path.startswith("/api/v2/default/alerts/")]
        self.assertEqual(alert_posts, [])
        self.assertIn((f"/api/v2/default/alerts/{alert_id}", same[0]["description"]), [(path, body["description"]) for path, body in alert_puts])

    def test_apply_updates_a_changed_destination_in_place(self):
        self.env(SPEEDTEST_ALERT_WEBHOOK_URL="https://example.test/hooks/one")
        self.seed_streams()
        self.assertEqual(self.cli("--apply")[0], 0)
        self.env(SPEEDTEST_ALERT_WEBHOOK_URL="https://example.test/hooks/two")
        self.fake.requests.clear()
        code, out = self.cli("--apply")
        self.assertEqual(code, 0)
        self.assertNotIn("WARNING:", out)
        self.assertEqual([item["name"] for item in self.fake.destinations], ["speedtest-webhook"])
        self.assertEqual(self.fake.destinations[0]["url"], "https://example.test/hooks/two")
        self.assertEqual([item["name"] for item in self.fake.templates], ["speedtest-webhook"])
        self.assertEqual([item["destinations"] for item in self.fake.alerts], [["speedtest-webhook"]] * len(provision.ALERTS))
        posts = [path for method, path, _ in self.fake.requests if method == "POST" and path != "/api/default/dashboards"]
        self.assertEqual(posts, [])

    def test_apply_creates_rules_once_streams_exist_and_does_not_duplicate_them(self):
        self.env()
        first, first_out = self.cli("--apply")
        self.assertEqual(first, 0)
        self.assertEqual(self.fake.alerts, [])
        self.assertEqual([item["name"] for item in self.fake.destinations], [_UNROUTED])
        self.assertEqual([item["name"] for item in self.fake.templates], [_UNROUTED])
        pending = ", ".join(alert["name"] for alert in provision.ALERTS)
        self.assertIn(pending, first_out)
        self.seed_streams()
        second, second_out = self.cli("--apply")
        self.assertEqual(second, 0)
        self.assertNotIn("waiting for data", second_out)
        self.assertEqual([item["name"] for item in self.fake.alerts], [alert["name"] for alert in provision.ALERTS])
        self.assertEqual(len(self.fake.destinations), 1)
        self.assertEqual(len(self.fake.templates), 1)
        self.fake.requests.clear()
        third, _ = self.cli("--apply")
        self.assertEqual(third, 0)
        self.assertEqual(len(self.fake.alerts), len(provision.ALERTS))
        self.assertEqual(len(self.fake.destinations), 1)
        self.assertEqual(len(self.fake.templates), 1)
        alert_posts = [path for method, path, _ in self.fake.requests if method == "POST" and path == "/api/v2/default/alerts"]
        self.assertEqual(alert_posts, [])

    def test_verify_names_the_missing_rule_and_exits_nonzero(self):
        missing = provision.ALERTS[-1]["name"]
        self.env()
        self.seed_destination()
        self.seed_alerts(skip={missing})
        code, out = self.cli("--verify")
        self.assertEqual(code, 1)
        self.assertEqual(out, f"missing: {missing}\n")

    def test_verify_continues_when_a_detail_read_fails(self):
        """Client.call raises SystemExit, which Exception alone does not catch, so one failed detail read
        used to stop the whole verification instead of falling back to the list row."""
        missing = provision.ALERTS[-1]["name"]
        broken = provision.ALERTS[0]["name"]
        self.env()
        self.seed_destination()
        self.seed_alerts(skip={missing})
        self.fake.detail_failures.add(f"id-{broken}")
        code, out = self.cli("--verify")
        self.assertEqual(code, 1)
        # The rule whose detail read failed falls back to its list row, which carries no routing.
        self.assertIn(f"destination does not exist: {broken}", out)
        # And the verification still reaches and reports the genuinely missing rule after it.
        self.assertIn(f"missing: {missing}", out)

    def test_verify_reports_a_disabled_rule(self):
        disabled = provision.ALERTS[1]["name"]
        self.env()
        self.seed_destination()
        self.seed_alerts(disabled={disabled})
        code, out = self.cli("--verify")
        self.assertEqual(code, 1)
        self.assertEqual(out, f"disabled: {disabled}\n")

    def test_verify_reports_a_missing_enabled_field_as_disabled(self):
        name = provision.ALERTS[2]["name"]
        self.env()
        self.seed_destination()
        self.seed_alerts(omit_enabled={name})
        code, out = self.cli("--verify")
        self.assertEqual(code, 1)
        self.assertEqual(out, f"disabled: {name}\n")

    def test_verify_reports_a_destination_that_does_not_exist(self):
        self.env()
        self.seed_destination("speedtest-webhook")
        self.seed_alerts(destinations=[_REAL_DESTINATION])
        code, out = self.cli("--verify")
        self.assertEqual(code, 1)
        expected = "".join(f"destination does not exist: {alert['name']} -> {_REAL_DESTINATION}\n" for alert in provision.ALERTS)
        self.assertEqual(out, expected)

    def test_verify_reports_an_empty_destination_list(self):
        name = provision.ALERTS[4]["name"]
        self.env()
        self.seed_destination()
        self.seed_alerts(destination_for=lambda rule: [] if rule == name else [_REAL_DESTINATION])
        code, out = self.cli("--verify")
        self.assertEqual(code, 1)
        self.assertEqual(out, f"destination does not exist: {name}\n")

    def test_verify_reports_the_placeholder_destination(self):
        self.env()
        self.seed_destination(_UNROUTED)
        self.seed_alerts(destinations=[_UNROUTED])
        code, out = self.cli("--verify")
        self.assertEqual(code, 1)
        self.assertEqual(out, "".join(f"unrouted: {alert['name']}\n" for alert in provision.ALERTS))

    def test_verify_reports_placeholder_even_when_another_destination_exists(self):
        name = provision.ALERTS[5]["name"]
        self.env()
        self.seed_destination(_REAL_DESTINATION)
        self.seed_destination(_UNROUTED)
        self.seed_alerts(destination_for=lambda rule: [_REAL_DESTINATION, _UNROUTED] if rule == name else [_REAL_DESTINATION])
        code, out = self.cli("--verify")
        self.assertEqual(code, 1)
        self.assertEqual(out, f"unrouted: {name}\n")

    def test_verify_reports_placeholder_that_is_not_installed(self):
        name = provision.ALERTS[6]["name"]
        self.env()
        self.seed_destination(_REAL_DESTINATION)
        self.seed_alerts(destination_for=lambda rule: [_UNROUTED] if rule == name else [_REAL_DESTINATION])
        code, out = self.cli("--verify")
        self.assertEqual(code, 1)
        self.assertEqual(out, f"unrouted: {name}\ndestination does not exist: {name} -> {_UNROUTED}\n")

    def test_verify_exits_zero_when_every_rule_matches(self):
        self.env()
        self.seed_destination()
        self.seed_alerts()
        code, out = self.cli("--verify")
        self.assertEqual(code, 0)
        self.assertEqual(out, f"alerts match ({len(provision.ALERTS)})\n")
        methods = {method for method, _, _ in self.fake.requests}
        self.assertEqual(methods, {"GET"})

    def test_verify_reports_every_difference_together(self):
        missing, disabled, absent, unrouted = (alert["name"] for alert in provision.ALERTS[:4])
        self.env()
        self.seed_destination(_REAL_DESTINATION)
        self.seed_alerts(
            skip={missing},
            disabled={disabled},
            destination_for=lambda rule: (
                ["missing-hook"] if rule == absent else [_UNROUTED] if rule == unrouted else [_REAL_DESTINATION]
            ),
        )
        code, out = self.cli("--verify")
        self.assertEqual(code, 1)
        self.assertEqual(out, (
            f"missing: {missing}\n"
            f"disabled: {disabled}\n"
            f"destination does not exist: {absent} -> missing-hook\n"
            f"unrouted: {unrouted}\n"
            f"destination does not exist: {unrouted} -> {_UNROUTED}\n"
        ))

    def test_verify_empty_installation_lists_every_defined_rule(self):
        self.env()
        code, out = self.cli("--verify")
        self.assertEqual(code, 1)
        self.assertEqual(out, _missing_lines())
        self.assertEqual(sorted(path for _, path, _ in self.fake.requests), ["/api/default/alerts/destinations", "/api/v2/default/alerts"])

    def test_verify_reports_a_rule_added_to_alerts(self):
        self.env()
        self.seed_destination()
        self.seed_alerts()
        extra = dict(provision.ALERTS[0])
        extra["name"] = "speedtest-extra-from-alerts"
        provision.ALERTS.append(extra)
        try:
            code, out = self.cli("--verify")
        finally:
            provision.ALERTS.pop()
        self.assertEqual(code, 1)
        self.assertEqual(out, "missing: speedtest-extra-from-alerts\n")

    def test_verify_count_follows_alerts(self):
        extra = dict(provision.ALERTS[0])
        extra["name"] = "speedtest-extra-from-alerts"
        provision.ALERTS.append(extra)
        try:
            self.env()
            self.seed_destination()
            self.seed_alerts()
            code, out = self.cli("--verify")
            expected = len(provision.ALERTS)
        finally:
            provision.ALERTS.pop()
        self.assertEqual(code, 0)
        self.assertEqual(out, f"alerts match ({expected})\n")

    def test_verify_ignores_rules_the_script_does_not_define(self):
        self.env()
        self.seed_destination()
        self.seed_alerts()
        self.fake.alerts.append({"name": "someone-elses-rule", "alert_id": "other", "enabled": False, "destinations": [_UNROUTED]})
        code, out = self.cli("--verify")
        self.assertEqual(code, 0)
        self.assertEqual(out, f"alerts match ({len(provision.ALERTS)})\n")

    def test_verify_requires_a_user(self):
        self.env(user="", password=_PASSWORD)
        with self.assertRaises(SystemExit) as caught:
            self.cli("--verify")
        self.assertEqual(caught.exception.code, "OPENOBSERVE_USER and OPENOBSERVE_PASSWORD are required with --verify (they are never printed).")
        self.assertNotIn(_PASSWORD, str(caught.exception.code))
        self.assertEqual(self.fake.requests, [])

    def test_verify_requires_a_password(self):
        self.env(user="oo-user", password="")
        with self.assertRaises(SystemExit) as caught:
            self.cli("--verify")
        self.assertEqual(caught.exception.code, "OPENOBSERVE_USER and OPENOBSERVE_PASSWORD are required with --verify (they are never printed).")
        self.assertEqual(self.fake.requests, [])

    def test_verify_rejects_apply(self):
        self.env()
        with self.assertRaises(SystemExit) as caught:
            self.cli("--verify", "--apply")
        self.assertEqual(caught.exception.code, "--verify only reads the installation; do not combine it with --apply or --dashboard-only.")
        self.assertEqual(self.fake.requests, [])

    def test_verify_rejects_dashboard_only(self):
        self.env()
        with self.assertRaises(SystemExit) as caught:
            self.cli("--verify", "--dashboard-only")
        self.assertEqual(caught.exception.code, "--verify only reads the installation; do not combine it with --apply or --dashboard-only.")
        self.assertEqual(self.fake.requests, [])

    def test_verify_reads_env_file(self):
        for key in _ENV_KEYS:
            os.environ.pop(key, None)
        env_path = pathlib.Path(os.environ.get("TMPDIR", "/tmp")) / f"openobserve-verify-{threading.get_ident()}.env"
        # The URL is known only after the stub binds. Keep the file owner-only, as the script demands.
        env_path.write_text(
            "\n".join([
                f"OPENOBSERVE_URL={self.fake.url}",
                "OPENOBSERVE_ORG=default",
                "OPENOBSERVE_USER=file-user",
                "OPENOBSERVE_PASSWORD=file-password",
                "# comment",
                "NOT_A_PAIR",
                "",
            ])
        )
        os.chmod(env_path, 0o600)
        self.addCleanup(env_path.unlink)
        self.seed_destination()
        self.seed_alerts()
        code, out = self.cli("--env-file", str(env_path), "--verify")
        self.assertEqual(code, 0)
        self.assertEqual(out, f"alerts match ({len(provision.ALERTS)})\n")

    def test_verify_accepts_destinations_wrapped_in_a_list_field(self):
        self.env()
        self.seed_alerts()
        self.fake.destinations_body = {"list": [{"name": _REAL_DESTINATION}]}
        code, out = self.cli("--verify")
        self.assertEqual(code, 0)
        self.assertEqual(out, f"alerts match ({len(provision.ALERTS)})\n")

    def test_verify_treats_unreadable_alert_payloads_as_no_rules(self):
        expected = _missing_lines()
        cases = {"null": None, "list field null": {"list": None}, "list field not a list": {"list": "nope"}, "number": 1}
        for label, payload in cases.items():
            with self.subTest(payload=label):
                self.fake.alerts_body = payload
                self.env()
                code, out = self.cli("--verify")
                self.assertEqual(code, 1)
                self.assertEqual(out, expected)

    def test_verify_ignores_blank_names_and_non_dict_rows(self):
        self.env()
        self.seed_alerts(destinations=[_REAL_DESTINATION, None])
        self.fake.alerts.append("noise")
        self.fake.alerts.append({"enabled": True})
        self.fake.destinations_body = [{}, {"name": ""}, {"name": _REAL_DESTINATION}, "noise"]
        code, out = self.cli("--verify")
        self.assertEqual(code, 0)
        self.assertEqual(out, f"alerts match ({len(provision.ALERTS)})\n")

    def test_verify_treats_a_non_list_destination_field_as_absent(self):
        name = provision.ALERTS[7]["name"]
        self.env()
        self.seed_destination()
        self.seed_alerts(destination_for=lambda rule: _UNROUTED if rule == name else [_REAL_DESTINATION])
        code, out = self.cli("--verify")
        self.assertEqual(code, 1)
        self.assertEqual(out, f"destination does not exist: {name}\n")

    def test_docs_describe_verify_and_the_second_run(self):
        doc = (pathlib.Path(__file__).resolve().parents[2] / "docs/observability.md").read_text()
        if "--verify" not in doc:
            self.fail("docs/observability.md does not document --verify")
        if "Run the provisioning again once the streams exist." not in doc:
            self.fail("docs/observability.md does not say to run provisioning again once the streams exist")


if __name__ == "__main__":
    unittest.main()
