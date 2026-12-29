import contextlib
import importlib.util
import io
import json
import os
import pathlib
import re
import sys
import runpy
import sqlite3
import tempfile
import threading
import unittest
import urllib.error
import urllib.parse
from unittest import mock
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


_CANARY = "synthetic-canary-7f3e9a"
_SCRIPT = pathlib.Path(SPEC.origin)


def register_re_match(conn):
    """OpenObserve's re_match(field, pattern) for SQLite. Python re is only a stand-in: the green control is the real OpenObserve v1.1.2 run."""
    conn.create_function("re_match", 2, lambda value, pattern: int(value is not None and re.search(pattern, value) is not None))


class _RecordingClient:
    """A client that records every call and fails the test if one is made."""
    org = "org"

    def __init__(self):
        self.calls = []

    def call(self, method, path, body=None):
        self.calls.append((method, path))
        raise AssertionError(f"unexpected {method} {path}")


class ClientAndGuardTests(unittest.TestCase):
    def client(self):
        return provision.Client(f"http://{_CANARY}.invalid", "org", "synthetic-user", f"{_CANARY}-password")

    def assert_masked(self, caught, expected):
        message = str(caught.exception.code)
        self.assertEqual(message, expected)
        self.assertNotIn(_CANARY, message)
        self.assertNotIn("/api/", message)
        self.assertIsNone(caught.exception.__cause__)
        self.assertTrue(caught.exception.__suppress_context__)

    def test_http_400_reports_method_status_and_category_only_and_closes_the_error(self):
        body = io.BytesIO(json.dumps({"error": _CANARY, "key": _CANARY}).encode())
        error = urllib.error.HTTPError(f"http://{_CANARY}.invalid/api/{_CANARY}", 400, "Bad Request", {}, body)
        with mock.patch("urllib.request.urlopen", side_effect=error):
            with self.assertRaises(SystemExit) as caught:
                self.client().call("POST", f"/api/{_CANARY}/alerts", {"key": _CANARY})
        self.assert_masked(caught, "OpenObserve POST failed: HTTP 400 (alerts)")
        self.assertTrue(body.closed)

    def test_http_error_names_only_a_fixed_resource_category(self):
        cases = [("POST", f"/api/{_CANARY}/alerts/templates", "templates"),
                 ("PUT", f"/api/{_CANARY}/alerts/templates/{_CANARY}", "templates"),
                 ("PUT", f"/api/{_CANARY}/alerts/destinations/{_CANARY}", "destinations"),
                 ("GET", f"/api/v2/{_CANARY}/alerts", "alerts"),
                 ("PUT", f"/api/v2/{_CANARY}/alerts/{_CANARY}", "alerts"),
                 ("DELETE", f"/api/{_CANARY}/dashboards/{_CANARY}?folder={_CANARY}", "dashboards"),
                 ("GET", f"/api/{_CANARY}/streams?type={_CANARY}", "streams"),
                 ("GET", "/api/streams/dashboards", "dashboards"),
                 ("GET", f"/api/alerts/{_CANARY}", "resource"),
                 ("GET", f"/api/{_CANARY}/{_CANARY}/alerts", "resource"),
                 ("GET", "/", "resource")]
        for method, path, category in cases:
            with self.subTest(path=path):
                body = io.BytesIO(json.dumps({"error": _CANARY}).encode())
                error = urllib.error.HTTPError(f"http://{_CANARY}.invalid{path}", 404, _CANARY, {}, body)
                with mock.patch("urllib.request.urlopen", side_effect=error):
                    with self.assertRaises(SystemExit) as caught:
                        self.client().call(method, path, {"key": _CANARY})
                self.assert_masked(caught, f"OpenObserve {method} failed: HTTP 404 ({category})")
                self.assertTrue(body.closed)

    def test_transport_error_hides_url_path_and_exception(self):
        error = OSError(f"connection refused for {_CANARY}")
        with mock.patch("urllib.request.urlopen", side_effect=error):
            with self.assertRaises(SystemExit) as caught:
                self.client().call("GET", f"/api/{_CANARY}/alerts")
        self.assert_masked(caught, "OpenObserve is not reachable (GET request failed)")

    def test_an_empty_stream_response_keeps_every_alert(self):
        for responses, kind in (({"logs": None, "metrics": []}, "logs"), ({"logs": [], "metrics": None}, "metrics")):
            with self.subTest(kind=kind):
                client = mock.Mock(org="org")
                client.call.side_effect = lambda method, path, body=None, r=responses: (
                    {"list": []} if path == "/api/v2/org/alerts" else r[path.rsplit("=", 1)[1]])
                out = io.StringIO()
                with contextlib.redirect_stdout(out):
                    self.assertFalse(provision.reconcile_alerts(client, ["destination"]))
                self.assertEqual({call.args[0] for call in client.call.call_args_list}, {"GET"})
                self.assertIn(f"the {kind} stream list could not be read, so no alert was created", out.getvalue())
                self.assertNotIn("waiting for data", out.getvalue())

    def test_env_file_readable_by_others_is_refused(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = pathlib.Path(tmp, "provision.env")
            path.write_text("SYNTHETIC_PROVISION_KEY=synthetic\n")
            path.chmod(0o640)
            with mock.patch.dict(os.environ, {}):
                os.environ.pop("SYNTHETIC_PROVISION_KEY", None)
                with self.assertRaises(SystemExit) as caught:
                    provision.read_env_file(str(path))
                self.assertNotIn("SYNTHETIC_PROVISION_KEY", os.environ)
        self.assertEqual(caught.exception.code, f"Refusing {path}: it must be a regular file readable only by its owner.")

    def test_env_file_symlink_is_refused(self):
        with tempfile.TemporaryDirectory() as tmp:
            target = pathlib.Path(tmp, "target.env")
            target.write_text("SYNTHETIC_PROVISION_KEY=synthetic\n")
            target.chmod(0o600)
            link = pathlib.Path(tmp, "link.env")
            link.symlink_to(target)
            with mock.patch.dict(os.environ, {}):
                os.environ.pop("SYNTHETIC_PROVISION_KEY", None)
                with self.assertRaises(SystemExit) as caught:
                    provision.read_env_file(str(link))
                self.assertNotIn("SYNTHETIC_PROVISION_KEY", os.environ)
        self.assertEqual(caught.exception.code, f"Refusing {link}: it must be a regular file readable only by its owner.")

    def test_dashboard_body_rejects_a_non_dict_detail(self):
        for full in ([], "dashboard", None, 5):
            with self.subTest(full=full):
                self.assertIsNone(provision._dashboard_body(full, "d1"))

    def test_apply_skips_an_alert_row_without_id(self):
        client = _RecordingClient()
        alert = provision.ALERTS[0]
        result = provision.reconcile_alert(client, alert, {"name": alert["name"]}, [provision.UNROUTED_DESTINATION])
        self.assertEqual(result, "skipped: the alert list gave no id to update")
        self.assertEqual(client.calls, [])

    def test_verify_keeps_an_alert_row_without_id(self):
        client = _RecordingClient()
        row = {"name": provision.ALERTS[0]["name"], "enabled": True}
        self.assertIs(provision._with_routing(client, row), row)
        self.assertEqual(client.calls, [])

    def test_main_module_runs_a_dry_run_in_process(self):
        before = dict(os.environ)
        out, err = io.StringIO(), io.StringIO()
        with mock.patch.dict(os.environ, {"PATH": os.environ.get("PATH", "")}, clear=True), \
                mock.patch.object(sys, "argv", [str(_SCRIPT)]), \
                mock.patch("urllib.request.urlopen", side_effect=AssertionError("network used")), \
                contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            with self.assertRaises(SystemExit) as caught:
                runpy.run_path(str(_SCRIPT), run_name="__main__")
        self.assertEqual(caught.exception.code, 0)
        self.assertTrue(out.getvalue().strip())
        self.assertEqual(err.getvalue(), "")
        self.assertEqual(dict(os.environ), before)


class DashboardTests(unittest.TestCase):
    def test_every_panel_has_a_unique_id_a_query_and_a_place(self):
        panels = provision.dashboard()["tabs"][0]["panels"]
        ids = [p["id"] for p in panels]
        self.assertEqual(len(ids), len(set(ids)))
        self.assertEqual(len(panels), 13)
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
    def test_the_four_notification_rules_exist_and_the_total_is_seventeen(self):
        self.assertEqual(len(provision.ALERTS), 17)  # sixteen before the probe-target-invalid configuration rule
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


class ReadinessRuleTests(unittest.TestCase):
    public = "https://speedtest.example.test"
    internal = "http://127.0.0.1:18090"

    def rows(self, name, samples, at=180):
        rule = next(a for a in provision.ALERTS if a["name"] == name)
        body = provision.alert_body(rule, ["fake-receiver"])
        self.assertEqual(body["query_condition"]["search_event_type"], "alerts")
        self.assertEqual(body["trigger_condition"]["threshold"], 1)
        self.assertEqual(body["trigger_condition"]["operator"], ">=")
        self.assertEqual(body["trigger_condition"]["period"], 3 if name.endswith("unreachable") else 5)
        with contextlib.closing(sqlite3.connect(":memory:")) as conn:
            register_re_match(conn)
            conn.execute("CREATE TABLE speedtest_logs (_timestamp INTEGER, component TEXT, target TEXT, readyz INTEGER, outcome TEXT, probe_id TEXT)")
            cutoff = at - body["trigger_condition"]["period"] * 60
            # A sample is (timestamp, target, readyz) or (timestamp, target, readyz, outcome); no outcome = a line from before the field existed.
            # These samples carry no probe_id: historical rows (the identity field did not exist yet).
            conn.executemany("INSERT INTO speedtest_logs (_timestamp, component, target, readyz, outcome) VALUES (?, 'probe', ?, ?, ?)",
                             ((s[0], s[1], s[2], s[3] if len(s) > 3 else None) for s in samples if cutoff <= s[0] <= at))
            return {r[0]: r[-1] for r in conn.execute(body["query_condition"]["sql"])}

    def test_no_reply_is_specific_to_the_target_and_stops_at_http_recovery(self):
        name = "speedtest-probe-unreachable"
        no_reply = [(60, self.public, 0), (120, self.public, 0)]
        healthy_internal = [(60, self.internal, 200), (120, self.internal, 200)]
        self.assertEqual(self.rows(name, healthy_internal), {})
        self.assertEqual(self.rows(name, no_reply[:1] + healthy_internal), {})
        self.assertEqual(self.rows(name, no_reply + healthy_internal), {self.public: 2})
        self.assertEqual(self.rows(name, no_reply + healthy_internal + [(150, self.public, 503)]), {})
        self.assertEqual(self.rows(name, no_reply + healthy_internal + [(150, self.public, 200)]), {})
        self.assertEqual(self.rows(name, no_reply + [(90, self.public, 200)]), {})
        self.assertEqual(self.rows(name, no_reply, at=251), {})

    def test_replayed_rows_invalid_target_and_other_targets_do_not_inflate_a_breach(self):
        name = "speedtest-probe-unreachable"
        failure = (60, self.public, 0)
        self.assertEqual(self.rows(name, [failure, failure, (120, self.internal, 0)]), {})
        self.assertEqual(self.rows(name, [(60, "invalid", 0), (120, "invalid", 0)]), {})
        with_two_attempts = [failure, failure, (120, self.public, 0), (120, self.internal, 0)]
        self.assertEqual(self.rows(name, with_two_attempts), {self.public: 2})

    LEGACY = "https://user:synthetic@legacy.example.invalid/path?q=\"x\""
    IPV6 = "http://[2001:db8::1]:18090"
    LONGEST = "https://" + ".".join(["a" * 63] * 3 + ["b" * 61]) + ":65535"

    def test_the_longest_current_target_and_bracketed_ipv6_are_admitted(self):
        self.assertEqual(len(self.LONGEST), 8 + 253 + 6)
        for name in ("speedtest-probe-unreachable",):
            both = [(60, self.LONGEST, 0), (120, self.LONGEST, 0), (60, self.IPV6, 0), (120, self.IPV6, 0)]
            self.assertEqual(self.rows(name, both), {self.LONGEST: 2, self.IPV6: 2})

    def test_a_raw_legacy_target_never_reaches_the_rows_of_either_probe_rule(self):
        legacy = [(60, self.LEGACY, 0), (120, self.LEGACY, 0), (60, self.LEGACY, 503), (120, self.LEGACY, 503),
                  (60, "HTTPS://Upper.example", 0), (120, "HTTPS://Upper.example", 0), (60, "https://h/p", 0), (120, "https://h/p", 0)]
        for name in ("speedtest-probe-unreachable", "speedtest-readyz-failing"):
            self.assertEqual(self.rows(name, legacy + [(60, self.public, 503), (120, self.public, 503)]),
                             {self.public: 2} if name.endswith("failing") else {})
        self.assertEqual(self.rows("speedtest-probe-unreachable", legacy + [(60, self.public, 0), (120, self.public, 0)]), {self.public: 2})

    def test_colon_followed_by_text_is_not_a_safe_target(self):
        colon = "https://user:synthetic"
        pairs = [(60, colon, 0), (120, colon, 0), (60, colon, 503), (120, colon, 503)]
        for name in ("speedtest-probe-unreachable", "speedtest-readyz-failing"):
            self.assertEqual(self.rows(name, pairs), {})
        for bad in ("https://user@h", "https://h/p", "https://h?q", 'https://h"', "https://h:80a", "https://user:synthetic", "https://h:80a", "https://h:", "https://a:b:c", "https://[::1", "https://h\n"):
            self.assertIsNone(re.fullmatch(provision.SAFE_TARGET_PATTERN, bad), bad)
        for good in ("https://h.example:1", "http://[2001:db8::1]:65535", "https://10.0.0.1", "http://my_host", "http://my_host.int_ernal:8080"):
            self.assertIsNotNone(re.fullmatch(provision.SAFE_TARGET_PATTERN, good), good)

    def test_one_shared_pattern_is_used_by_the_alert_and_both_panels(self):
        pattern = provision.SAFE_TARGET_PATTERN
        self.assertIn(pattern, provision._probe_sql("readyz = 0", "readyz > 0"))
        for n in (10, 13):
            self.assertIn(pattern, next(p for p in provision.dashboard()["tabs"][0]["panels"] if p["id"] == f"Panel_ID{n}")["queries"][0]["query"])

    def test_http_failures_stay_separate_and_end_on_200(self):
        name = "speedtest-readyz-failing"
        self.assertEqual(self.rows(name, [(60, self.public, 503), (120, self.internal, 503)]), {})
        two_errors = [(60, self.public, 503), (120, self.public, 503)]
        self.assertEqual(self.rows(name, two_errors + [(150, self.public, 0)]), {self.public: 2})
        self.assertEqual(self.rows(name, two_errors + [(150, self.public, 200)]), {})

    def test_a_curl_url_error_on_a_valid_target_stays_out_of_the_outage_alerts(self):
        """curl exit 3 logs readyz 0 and a real target label with outcome invalid_target: a configuration fault, not an outage."""
        bad = [(60, self.public, 0, "invalid_target"), (120, self.public, 0, "invalid_target")]
        self.assertEqual(self.rows("speedtest-probe-unreachable", bad), {})
        self.assertEqual(self.rows("speedtest-readyz-failing", bad), {})
        # Rows written before the outcome field existed (NULL) still count, and real outages still count beside the fault.
        self.assertEqual(self.rows("speedtest-probe-unreachable", [(60, self.public, 0), (120, self.public, 0)]), {self.public: 2})
        self.assertEqual(self.rows("speedtest-probe-unreachable", bad + [(60, self.public, 0, "connect_failed"), (120, self.public, 0, "connect_failed")]), {self.public: 2})


class ProbeIdentityRuleTests(unittest.TestCase):
    """Two managed probes on one origin but under different base paths share the safe `target` label (probe.sh never logs the path).
    The opaque `probe_id` (host-computed keyed HMAC of the named probe's configuration; the URL and key never reach the row) keeps their state apart in the rules, rows and panels."""
    PUB = "https://speedtest.example.test"
    A, B, C = "a1b2c3d4e5f6", "0123456789ab", "ffffffffffff"
    RULES = {"speedtest-probe-unreachable": 0, "speedtest-readyz-failing": 503}

    def rows(self, name, samples, at=180):
        """samples: (ts, target, probe_id, readyz[, outcome]); probe_id None = a historical row written before the field existed."""
        rule = next(a for a in provision.ALERTS if a["name"] == name)
        body = provision.alert_body(rule, ["fake-receiver"])
        cutoff = at - body["trigger_condition"]["period"] * 60
        with contextlib.closing(sqlite3.connect(":memory:")) as conn:
            register_re_match(conn)
            conn.execute("CREATE TABLE speedtest_logs (_timestamp INTEGER, component TEXT, target TEXT, readyz INTEGER, outcome TEXT, probe_id TEXT)")
            conn.executemany("INSERT INTO speedtest_logs VALUES (?, 'probe', ?, ?, ?, ?)",
                             ((s[0], s[1], s[3], s[4] if len(s) > 4 else None, s[2]) for s in samples if cutoff <= s[0] <= at))
            return sorted(conn.execute(body["query_condition"]["sql"]).fetchall())

    def test_red_control_a_200_from_another_path_does_not_clear_the_failing_one(self):
        for name, bad in self.RULES.items():
            a_down = [(60, self.PUB, self.A, bad), (120, self.PUB, self.A, bad)]
            self.assertEqual(self.rows(name, a_down + [(150, self.PUB, self.B, 200)]), [(self.PUB, self.A, 2)], name)

    def test_the_reverse_probe_failing_is_kept_and_a_own_recovery_still_clears(self):
        for name, bad in self.RULES.items():
            b_down = [(60, self.PUB, self.B, bad), (120, self.PUB, self.B, bad)]
            self.assertEqual(self.rows(name, b_down + [(150, self.PUB, self.A, 200)]), [(self.PUB, self.B, 2)], name)
            self.assertEqual(self.rows(name, b_down + [(150, self.PUB, self.B, 200)]), [], name)
            self.assertEqual(self.rows(name, b_down[:1] + [(150, self.PUB, self.A, 200)]), [], name)

    def test_both_probes_failing_give_two_distinct_rows(self):
        for name, bad in self.RULES.items():
            both = [(60, self.PUB, self.A, bad), (120, self.PUB, self.A, bad), (70, self.PUB, self.B, bad), (130, self.PUB, self.B, bad), (140, self.PUB, self.B, bad)]
            self.assertEqual(self.rows(name, both), sorted([(self.PUB, self.A, 2), (self.PUB, self.B, 3)]), name)

    def test_a_changed_configuration_is_a_new_identity_so_the_old_failure_is_not_cleared(self):
        """Same named container, path changed from /a to /c: the restart is a new probe_id, so a 200 of the new configuration cannot clear the old one's failures."""
        for name, bad in self.RULES.items():
            old_down = [(60, self.PUB, self.A, bad), (120, self.PUB, self.A, bad)]
            self.assertEqual(self.rows(name, old_down + [(150, self.PUB, self.C, 200)]), [(self.PUB, self.A, 2)], name)
            self.assertEqual(self.rows(name, old_down + [(150, self.PUB, self.C, 200)], at=420), [], name)

    def test_historical_rows_without_an_identity_are_one_explicit_legacy_partition(self):
        for name, bad in self.RULES.items():
            legacy_down = [(60, self.PUB, None, bad), (120, self.PUB, None, bad)]
            self.assertEqual(self.rows(name, legacy_down), [(self.PUB, "legacy", 2)], name)
            self.assertEqual(self.rows(name, legacy_down + [(150, self.PUB, self.A, 200)]), [(self.PUB, "legacy", 2)], name)
            self.assertEqual(self.rows(name, [(60, self.PUB, self.A, bad), (120, self.PUB, self.A, bad), (150, self.PUB, None, 200)]), [(self.PUB, self.A, 2)], name)
            self.assertEqual(self.rows(name, legacy_down + [(150, self.PUB, None, 200)]), [], name)
            self.assertEqual(self.rows(name, [(60, self.PUB, None, bad), (120, self.PUB, self.A, bad)]), [], name)

    def test_a_malformed_or_spoofed_identity_never_reaches_a_row(self):
        for name, bad in self.RULES.items():
            for pid in ("A1B2C3D4E5F6", "a1b2c3d4e5f", "a1b2c3d4e5f67", "legacy", "a1b2c3d4e5f\"", "https://h/secret", "a1b2c3d4e5f\n", ""):
                self.assertEqual(self.rows(name, [(60, self.PUB, pid, bad), (120, self.PUB, pid, bad)]), [], (name, pid))

    def test_rows_and_template_show_the_target_and_the_opaque_id_only(self):
        rendered = provision.PROBE_ROW_TEMPLATE.format(target=self.PUB, probe_id=self.A, n=2)
        self.assertEqual(rendered, f"[{self.PUB} probe={self.A} failures=2] ")
        self.assertNotRegex(provision.PROBE_ROW_TEMPLATE, r"[\r\n\"\\]")
        for name in self.RULES:
            sql = provision.alert_body(next(a for a in provision.ALERTS if a["name"] == name), ["d"])["query_condition"]["sql"]
            self.assertIn(provision.PROBE_ID_PATTERN, sql)
            self.assertEqual(sql[len("SELECT "):sql.index(" FROM ")], "target, probe_id, COUNT(DISTINCT _timestamp) AS n")


class ProbeRestartAlertTests(unittest.TestCase):
    """JOOST-245 regression: the real probe.sh (stub curl, fake key, no network) feeds the real alert SQL. A restart of an unchanged
    named probe keeps its identity, so two no-response results across the restart still reach the alert; other paths and changed settings
    do not share that state; historical rows stay in their own partitions."""
    SCRIPT = pathlib.Path(__file__).resolve().parents[2] / "deploy/observability/probe.sh"
    KEY = "".join(('0011223344556677', '8899aabbccddeeff', '0011223344556677', '8899aabbccddeeff'))
    NO_REPLY = ("000|0|0|0|0|0.010000|", 7)
    HTTP_503 = ("503|0.001|0.002|0|0.003|0.004|1", 0)
    HTTP_200 = ("200|0.001|0.002|0|0.003|0.004|1", 0)
    ORIGIN = "http://speedtest.example.test:18090"
    RULES = {"speedtest-probe-unreachable": NO_REPLY, "speedtest-readyz-failing": HTTP_503}
    rows = ProbeIdentityRuleTests.rows

    def line(self, path="/a", name="speedtest-probe-public", curl=NO_REPLY, **env):
        """One real probe.sh process (one container start) -> (target, probe_id)."""
        import subprocess
        with tempfile.TemporaryDirectory() as tmp:
            bin_dir = pathlib.Path(tmp, "bin")
            bin_dir.mkdir()
            (bin_dir / "curl").write_text(f"#!/bin/sh\nprintf '%s' '{curl[0]}'\nexit {curl[1]}\n")
            (bin_dir / "curl").chmod(0o755)
            key = pathlib.Path(tmp, "state", "probe-id.key")
            key.parent.mkdir(mode=0o700)
            key.write_text(self.KEY + "\n")
            key.chmod(0o600)
            e = {"PATH": f"{bin_dir}:{os.environ['PATH']}", "PROBE_URL": self.ORIGIN + path, "PROBE_NAME": name, "PROBE_DATA_DIR": "/"}
            e.update(env)
            # The identity is computed on the host exactly as observe.sh does (probe.sh -config | probe_id.py), then only the 12 digits reach probe.sh.
            cfg = subprocess.run(["sh", str(self.SCRIPT), "-config"], env=e, capture_output=True, text=True, timeout=30, check=True).stdout
            helper = self.SCRIPT.parent / "probe_id.py"
            pid = subprocess.run([sys.executable, "-I", str(helper), "--key-file", str(key), "--repo-root", str(self.SCRIPT.parents[2])], input=cfg, capture_output=True, text=True, timeout=30, check=True).stdout.strip()
            out = subprocess.run(["sh", str(self.SCRIPT)], env={**e, "PROBE_ID": pid}, capture_output=True, text=True, timeout=30, check=True).stdout
        rec = json.loads(out)
        self.assertRegex(rec["probe_id"], r"^[0-9a-f]{12}$")
        for leaked in ("/a", "/b", "secret"):
            self.assertNotIn(leaked, rec["target"] + rec["probe_id"])
        return rec["target"], rec["probe_id"]

    def test_two_no_response_results_across_a_same_configuration_restart_still_alert(self):
        for name, curl in self.RULES.items():
            before, after = self.line(curl=curl), self.line(curl=curl)  # two processes: a restart between the results
            self.assertEqual(before, after, name)
            target, pid = before
            self.assertEqual(self.rows(name, [(60, target, pid, 0 if curl is self.NO_REPLY else 503), (120, target, pid, 0 if curl is self.NO_REPLY else 503)]),
                             [(target, pid, 2)], name)

    def test_paths_on_one_host_and_port_keep_separate_streaks(self):
        for name, curl in self.RULES.items():
            bad = 0 if curl is self.NO_REPLY else 503
            (ta, a), (tb, b) = self.line("/a", curl=curl), self.line("/b", curl=curl)
            self.assertEqual(ta, tb)
            self.assertNotEqual(a, b)
            self.assertEqual(self.rows(name, [(60, ta, a, bad), (120, ta, a, bad), (150, tb, b, 200)]), [(ta, a, 2)], name)
            self.assertEqual(self.rows(name, [(60, ta, a, bad), (120, tb, b, bad)]), [], name)

    def test_a_changed_configuration_does_not_continue_the_old_streak(self):
        for name, curl in self.RULES.items():
            bad = 0 if curl is self.NO_REPLY else 503
            (t, old), (_, new) = self.line(curl=curl), self.line(curl=curl, PROBE_TIMEOUT="3")
            self.assertNotEqual(old, new)
            self.assertEqual(self.rows(name, [(60, t, old, bad), (120, t, new, bad)]), [], name)
            self.assertEqual(self.rows(name, [(60, t, old, bad), (120, t, old, bad), (150, t, new, 200)]), [(t, old, 2)], name)

    def test_historical_rows_stay_in_their_own_partitions_next_to_keyed_ones(self):
        for name, curl in self.RULES.items():
            bad = 0 if curl is self.NO_REPLY else 503
            t, pid = self.line(curl=curl)
            old_random = "a1b2c3d4e5f6"  # a valid id written by the previous random-per-process revision
            history = [(30, t, None, bad), (40, t, old_random, bad), (50, t, old_random, bad)]
            self.assertEqual(self.rows(name, history + [(60, t, pid, bad), (120, t, pid, bad)]), sorted([(t, old_random, 2), (t, pid, 2)]), name)
            self.assertEqual(self.rows(name, history + [(60, t, pid, bad)]), [(t, old_random, 2)], name)
            self.assertEqual(self.rows(name, [(60, t, None, bad), (120, t, None, bad), (150, t, pid, 200)]), [(t, "legacy", 2)], name)

    def test_new_unkeyed_direct_one_shot_producers_are_rejected_so_the_legacy_partition_only_holds_history(self):
        """Old behaviour: two direct one-shot runs of different paths emitted probe_id null and were conflated into `legacy` (a 200 of one cleared the other).
        Now a run without a host-computed id writes no record at all, so nothing new can reach `legacy`; only rows written before the field existed do."""
        import subprocess
        for name, curl in self.RULES.items():
            bad = 0 if curl is self.NO_REPLY else 503
            with tempfile.TemporaryDirectory() as tmp:
                bin_dir = pathlib.Path(tmp, "bin")
                bin_dir.mkdir()
                (bin_dir / "curl").write_text(f"#!/bin/sh\nprintf '%s' '{curl[0]}'\nexit {curl[1]}\n")
                (bin_dir / "curl").chmod(0o755)
                for path in ("/a", "/b"):
                    e = {"PATH": f"{bin_dir}:{os.environ['PATH']}", "PROBE_URL": self.ORIGIN + path, "PROBE_DATA_DIR": "/"}
                    r = subprocess.run(["sh", str(self.SCRIPT)], env=e, capture_output=True, text=True, timeout=30)
                    self.assertEqual((r.returncode, r.stdout), (2, ""), (name, path))
            # What the rejected records would have done: both paths conflate in `legacy`, and one path's 200 hides the other's outage.
            t = self.ORIGIN
            conflated = [(60, t, None, bad), (120, t, None, bad)]
            self.assertEqual(self.rows(name, conflated + [(150, t, None, 200)]), [], name)
            # Historical rows keep that behaviour explicitly, and stay apart from every keyed probe.
            self.assertEqual(self.rows(name, conflated), [(t, "legacy", 2)], name)


class ProbeNotificationRowTests(unittest.TestCase):
    """JOOST-245 review 1: the notification names the affected target and its failure count (OpenObserve alert row_template + destination {rows})."""
    PROBE_RULES = ("speedtest-probe-unreachable", "speedtest-readyz-failing")
    CFG = {"webhook": "https://hooks.example.test/x", "bot": "123:abc", "chat": "42"}

    def body(self, name):
        return provision.alert_body(next(a for a in provision.ALERTS if a["name"] == name), ["d"])

    def test_only_the_per_target_probe_rules_carry_a_row_template(self):
        for a in provision.ALERTS:
            want = provision.PROBE_ROW_TEMPLATE if a["name"] in self.PROBE_RULES else ""
            self.assertEqual(provision.alert_body(a, ["d"])["row_template"], want, a["name"])
        self.assertEqual(provision.PROBE_ROW_TEMPLATE.count("{"), 3)
        self.assertIn("{target}", provision.PROBE_ROW_TEMPLATE)
        self.assertIn("{probe_id}", provision.PROBE_ROW_TEMPLATE)
        self.assertIn("{n}", provision.PROBE_ROW_TEMPLATE)

    def test_row_template_uses_only_columns_the_query_selects_and_has_no_line_break(self):
        for name in self.PROBE_RULES:
            sql = self.body(name)["query_condition"]["sql"]
            selected = sql[len("SELECT "):sql.index(" FROM ")]
            self.assertEqual(selected, "target, probe_id, COUNT(DISTINCT _timestamp) AS n")
        self.assertNotRegex(provision.PROBE_ROW_TEMPLATE, r"[\r\n\"\\]")

    def test_every_real_destination_template_renders_rows_and_stays_valid_json(self):
        wanted = provision._wanted_destinations(self.CFG)
        self.assertEqual([w[0] for w in wanted], ["speedtest-webhook", "speedtest-telegram"])
        rows = "".join(provision.PROBE_ROW_TEMPLATE.format(target=t, probe_id="a1b2c3d4e5f6", n=n) for t, n in (("https://speedtest.example.test", 2), ("http://127.0.0.1:18090", 3)))
        for name, _url, text in wanted:
            self.assertIn("{rows}", text, name)
            rendered = json.loads(text.replace("{alert_name}", "speedtest-probe-unreachable").replace("{alert_description}", "d").replace("{rows}", rows))
            body = rendered["text"]
            self.assertIn("https://speedtest.example.test", body)
            self.assertIn("2", body)
            self.assertIn("http://127.0.0.1:18090", body)

    def test_unrouted_placeholder_stays_unchanged(self):
        self.assertEqual(provision._wanted_destinations({"webhook": "", "bot": "", "chat": ""}), [])


class DashboardProbeViewTests(unittest.TestCase):
    """JOOST-245 review 2: per-target observed outcomes, honest unknowns, and certificate days that ignore the internal HTTP probe."""

    def panel(self, n):
        return next(p for p in provision.dashboard()["tabs"][0]["panels"] if p["id"] == f"Panel_ID{n}")

    def run_sql(self, n, lines):
        sql = self.panel(n)["queries"][0]["query"]
        with contextlib.closing(sqlite3.connect(":memory:")) as conn:
            conn.create_function("histogram", 2, lambda ts, _i: ts // 300 * 300)
            register_re_match(conn)
            conn.execute("CREATE TABLE speedtest_logs (_timestamp INTEGER, component TEXT, target TEXT, readyz INTEGER, outcome TEXT, cert_days INTEGER, disk_free_pct INTEGER, probe_id TEXT)")
            # A line is (ts, component, target, readyz, outcome, cert_days, disk[, probe_id]); no probe_id = a historical row.
            conn.executemany("INSERT INTO speedtest_logs VALUES (?, ?, ?, ?, ?, ?, ?, ?)", (tuple(x) + (None,) * (8 - len(x)) for x in lines))
            return conn.execute(sql).fetchall()

    PUB, INT = "https://speedtest.example.test", "http://127.0.0.1:18090"

    def test_panel_10_shows_each_target_without_healthy_target_masking_failure(self):
        p = self.panel(10)
        self.assertEqual(p["type"], "table")
        self.assertEqual([c["column"] for c in p["queries"][0]["fields"]["y"]], ["healthy", "no_reply", "unhealthy"])
        rows = self.run_sql(10, [(10, "probe", self.PUB, 0, "connect_failed", -1, 50),
                                 (20, "probe", self.PUB, 503, "http_unhealthy", 20, 50),
                                 (30, "probe", self.INT, 200, "ready", -1, 50),
                                 (40, "probe", self.INT, 200, "ready", -1, 50)])
        self.assertEqual(rows, [(f"{self.INT} [legacy]", 2, 0, 0), (f"{self.PUB} [legacy]", 0, 1, 1)])
        self.assertIn("separate paired ledger", p["description"].lower())

    def test_per_target_panel_counts_observed_outcomes_and_marks_missing_unknown(self):
        p = self.panel(13)
        self.assertEqual(p["type"], "table")
        rows = self.run_sql(13, [(10, "probe", self.PUB, 0, "connect_failed", -1, 50), (20, "probe", self.PUB, 0, "connect_failed", -1, 50),
                                 (30, "probe", self.PUB, 200, "ready", 30, 50), (40, "probe", self.INT, 200, "ready", -1, 50),
                                 (50, "probe", self.INT, 0, None, -1, 50), (60, "center", "x", 0, "ready", -1, 1)])
        self.assertEqual(sorted(rows), sorted([(f"{self.INT} [legacy]", "ready", 1), (f"{self.INT} [legacy]", "unknown (no outcome logged)", 1),
                                                (f"{self.PUB} [legacy]", "connect_failed", 2), (f"{self.PUB} [legacy]", "ready", 1)]))
        text = p["description"].lower()
        self.assertIn("scheduled", text)
        self.assertIn("24h", text)
        self.assertIn("ledger", text)
        self.assertEqual([c["column"] for c in p["queries"][0]["fields"]["y"]], ["outcome", "probes"])

    def test_panels_group_unsafe_legacy_targets_under_a_constant_label_and_never_show_them(self):
        legacy = "https://user:synthetic@legacy.example.invalid/path?q=\"x\""
        colon = "https://user:synthetic"
        ipv6 = "https://[2001:db8::1]:8443"
        longest = "https://" + ".".join(["a" * 63] * 3 + ["b" * 61]) + ":65535"
        hidden = provision.UNSAFE_TARGET_LABEL
        lines = [(10, "probe", legacy, 0, None, -1, 50), (20, "probe", legacy, 200, "ready", -1, 50), (30, "probe", "invalid", 0, "invalid_target", -1, 50), (35, "probe", colon, 0, None, -1, 50),
                 (40, "probe", ipv6, 200, "ready", -1, 50), (50, "probe", longest, 0, "connect_failed", -1, 50)]
        rows10 = self.run_sql(10, lines)
        self.assertEqual(sorted(rows10), sorted([(f"{hidden} [legacy]", 1, 2, 0), ("invalid [legacy]", 0, 1, 0), (f"{ipv6} [legacy]", 1, 0, 0), (f"{longest} [legacy]", 0, 1, 0)]))
        rows13 = self.run_sql(13, lines)
        self.assertEqual(sorted(rows13), sorted([(f"{hidden} [legacy]", "ready", 1), (f"{hidden} [legacy]", "unknown (no outcome logged)", 2), ("invalid [legacy]", "invalid_target", 1),
                                                 (f"{ipv6} [legacy]", "ready", 1), (f"{longest} [legacy]", "connect_failed", 1)]))
        for row in rows10 + rows13:
            self.assertNotIn("synthetic", repr(row))
            self.assertNotIn("legacy.example", repr(row))

    def test_panels_keep_two_probes_on_one_origin_apart_and_never_show_a_malformed_identity(self):
        a, b = "a1b2c3d4e5f6", "0123456789ab"
        lines = [(10, "probe", self.PUB, 0, "connect_failed", -1, 50, a), (20, "probe", self.PUB, 0, "connect_failed", -1, 50, a),
                 (30, "probe", self.PUB, 200, "ready", 30, 50, b), (40, "probe", self.PUB, 0, "connect_failed", -1, 50, "https://h/secret?token=x"),
                 (50, "probe", self.PUB, 0, "connect_failed", -1, 50)]
        rows10 = self.run_sql(10, lines)
        self.assertEqual(sorted(rows10), sorted([(f"{self.PUB} [{a}]", 0, 2, 0), (f"{self.PUB} [{b}]", 1, 0, 0),
                                                 (f"{self.PUB} [hidden]", 0, 1, 0), (f"{self.PUB} [legacy]", 0, 1, 0)]))
        rows13 = self.run_sql(13, lines)
        self.assertEqual(sorted(rows13), sorted([(f"{self.PUB} [{a}]", "connect_failed", 2), (f"{self.PUB} [{b}]", "ready", 1),
                                                 (f"{self.PUB} [hidden]", "connect_failed", 1), (f"{self.PUB} [legacy]", "connect_failed", 1)]))
        for row in rows10 + rows13:
            self.assertNotIn("secret", repr(row))

    def test_per_target_query_does_not_infer_missing_samples(self):
        sql = self.panel(13)["queries"][0]["query"].upper()
        for banned in ("LAG(", "LEAD(", "GENERATE_SERIES", "SEQUENCE", "HISTOGRAM"):
            self.assertNotIn(banned, sql)

    def test_certificate_days_ignore_minus_one_but_disk_is_preserved(self):
        rows = self.run_sql(11, [(10, "probe", self.INT, 200, "ready", -1, 40), (20, "probe", self.PUB, 200, "ready", 30, 55), (30, "probe", self.PUB, 200, "ready", 12, 60)])
        self.assertEqual(rows, [(0, 40, 12)])
        only_internal = self.run_sql(11, [(10, "probe", self.INT, 200, "ready", -1, 40)])
        self.assertEqual(only_internal, [(0, 40, None)])
        expired = self.run_sql(11, [(10, "probe", self.PUB, 200, "ready", 0, 40), (20, "probe", self.INT, 200, "ready", -1, 70)])
        self.assertEqual(expired, [(0, 40, 0)])


class InvalidTargetRuleTests(unittest.TestCase):
    """The separate scheduled configuration alert for outcome invalid_target (JOOST-245 finding 2)."""
    name = "speedtest-probe-target-invalid"
    public = "https://speedtest.example.test"

    def rule(self):
        return next(a for a in provision.ALERTS if a["name"] == self.name)

    def body(self):
        return provision.alert_body(self.rule(), ["fake-receiver"])

    def fired(self, samples, at=300):
        """Evaluate like OpenObserve v1.1.2 does: run the SQL over the period and compare the number of ROWS returned with
        the threshold (the observed behaviour; the value of a column is not read). samples: (ts, target, readyz, outcome, stage, family)."""
        body = self.body()
        trigger = body["trigger_condition"]
        with contextlib.closing(sqlite3.connect(":memory:")) as conn:
            conn.execute("CREATE TABLE speedtest_logs (_timestamp INTEGER, component TEXT, target TEXT, readyz INTEGER, outcome TEXT, stage TEXT, curl_family TEXT)")
            cutoff = at - trigger["period"] * 60
            conn.executemany("INSERT INTO speedtest_logs VALUES (?, 'probe', ?, ?, ?, ?, ?)", (s for s in samples if cutoff <= s[0] <= at))
            conn.execute("INSERT INTO speedtest_logs VALUES (?, 'center', 'x', 0, 'invalid_target', 'unknown', 'none')", (at,))  # not a probe line
            rows = conn.execute(body["query_condition"]["sql"]).fetchall()
        self.assertEqual(trigger["operator"], ">=")
        return rows, len(rows) >= trigger["threshold"]

    HEALTHY = [(60, "http://127.0.0.1:18090", 200, "ready", "response", "none"), (120, "http://127.0.0.1:18090", 503, "unready", "response", "none")]
    DNS = [(60, "https://speedtest.example.test", 0, "dns_failure", "dns", "dns"), (120, "https://speedtest.example.test", 0, "dns_timeout", "dns", "timeout")]
    CONNECT = [(60, "http://127.0.0.1:1", 0, "connect_failed", "connect", "connect"), (120, "http://127.0.0.1:1", 0, "connect_timeout", "connect", "timeout")]
    LEGACY = [(60, "http://127.0.0.1:18090", 0, None, None, None)]  # a line from before the outcome field existed
    INVALID = [(240, "invalid", 0, "invalid_target", "unknown", "none")]

    def test_definition_is_new_fixed_and_scheduled_on_the_alerts_event_type(self):
        body = self.body()
        self.assertEqual(sum(a["name"] == self.name for a in provision.ALERTS), 1)
        self.assertFalse(body["is_real_time"])
        self.assertEqual(body["query_condition"]["type"], "sql")
        self.assertEqual(body["query_condition"]["search_event_type"], "alerts")
        self.assertEqual((body["trigger_condition"]["operator"], body["trigger_condition"]["threshold"], body["trigger_condition"]["period"],
                          body["trigger_condition"]["frequency"], body["trigger_condition"]["frequency_type"]), (">=", 1, 5, 1, "minutes"))
        self.assertEqual((body["stream_name"], body["stream_type"], body["enabled"]), ("speedtest_logs", "logs", True))
        self.assertIn("docs/operations.md#probe-target-invalid", body["description"])
        self.assertNotIn("http", body["description"].replace("https://", "").lower().split("runbook")[0])

    def test_query_is_non_aggregate_and_selects_only_bounded_fields(self):
        sql = self.rule()["sql"]
        self.assertEqual(sql, provision.INVALID_TARGET_SQL)
        upper = sql.upper()
        for aggregate in ("COUNT", "SUM(", "MAX(", "MIN(", "AVG(", "GROUP BY", "HAVING", "OVER", "DISTINCT", "*"):
            self.assertNotIn(aggregate, upper, f"v1.1.2 compares the row count with the threshold, so the query must not aggregate ({aggregate})")
        selected = sql[len("SELECT "):sql.index(" FROM ")]
        self.assertEqual([c.strip() for c in selected.split(",")], ["outcome", "stage", "curl_family"])
        for raw in ("target", "url", "path", "message", "msg"):
            self.assertNotIn(raw, [c.strip().lower() for c in selected.split(",")])

    def test_healthy_dns_and_connect_rows_do_not_fire(self):
        for label, samples in (("healthy", self.HEALTHY), ("dns", self.DNS), ("connect", self.CONNECT), ("pre-outcome", self.LEGACY),
                               ("all of them", self.HEALTHY + self.DNS + self.CONNECT + self.LEGACY)):
            with self.subTest(label):
                self.assertEqual(self.fired(samples), ([], False))
        self.assertEqual(self.fired([]), ([], False))

    def test_positive_control_an_invalid_probe_fires_with_bounded_fields_only(self):
        rows, fires = self.fired(self.INVALID)
        self.assertTrue(fires)
        self.assertEqual(rows, [("invalid_target", "unknown", "none")])
        # The same fault from curl exit 3 on a well-formed target (family url) fires too, beside healthy and failing rows.
        curl_three = [(250, self.public, 0, "invalid_target", "unknown", "url")]
        rows, fires = self.fired(self.HEALTHY + self.DNS + self.CONNECT + curl_three)
        self.assertTrue(fires)
        self.assertEqual(rows, [("invalid_target", "unknown", "url")])
        self.assertNotIn(self.public, repr(rows))

    def test_the_condition_follows_the_period(self):
        self.assertEqual(self.fired(self.INVALID, at=240 + 5 * 60 + 1)[1], False)  # cleared once the probe stops reporting it
        self.assertEqual(self.fired(self.INVALID, at=240 + 5 * 60)[1], True)

    def test_the_outage_alerts_do_not_read_the_outcome_beyond_excluding_it(self):
        for name in ("speedtest-probe-unreachable", "speedtest-readyz-failing"):
            sql = next(a for a in provision.ALERTS if a["name"] == name)["sql"]
            self.assertIn("target NOT IN ('', 'invalid')", sql)
            self.assertIn("COALESCE(outcome, '') <> 'invalid_target'", sql)

    def test_existing_alert_ids_names_thresholds_and_the_rename_are_preserved(self):
        by_name = {a["name"]: a for a in provision.ALERTS}
        pinned = {"speedtest-probe-unreachable": (1, 3, 10, "alerts"), "speedtest-readyz-failing": (1, 5, 30, "alerts")}
        for name, (threshold, period, silence, event) in pinned.items():
            body = provision.alert_body(by_name[name], ["d"])
            self.assertEqual((body["trigger_condition"]["threshold"], body["trigger_condition"]["period"], body["trigger_condition"]["silence"],
                              body["query_condition"]["search_event_type"]), (threshold, period, silence, event))
        self.assertEqual(provision.LEGACY_NAMES, {"speedtest-probe-unreachable": "speedtest-center-down"})
        for old in ("speedtest-5xx-rate", "speedtest-error-burst", "speedtest-disk-low", "speedtest-certificate-expiring", "speedtest-no-results"):
            self.assertIn(old, by_name)
        self.assertNotIn(self.name, provision.LEGACY_NAMES)
        self.assertNotIn(self.name, provision.LEGACY_NAMES.values())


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
        self.assertIn("alert: speedtest-probe-unreachable", out.getvalue())


_GENERATED = object()
_ENV_KEYS = (
    "OPENOBSERVE_URL", "OPENOBSERVE_ORG", "OPENOBSERVE_USER", "OPENOBSERVE_PASSWORD",
    "SPEEDTEST_ALERT_WEBHOOK_URL", "TELEGRAM_BOT_TOKEN", "TELEGRAM_CHAT_ID", "OPENOBSERVE_ENVIRONMENT",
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
        self.detail_bodies = {}
        self.dashboards = []
        self.streams = {"logs": [], "metrics": []}
        self.streams_bodies = {}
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

            def do_PATCH(self):
                self._dispatch("PATCH")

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
            if kind in self.streams_bodies:
                return 200, self.streams_bodies[kind]
            return 200, {"list": [{"name": name} for name in self.streams.get(kind, [])]}
        return 404, {"error": "not found", "rest": rest, "method": method}

    def _destinations(self, method, extra, body):
        if method == "GET" and not extra:
            if self.destinations_body is _GENERATED:
                return 200, [dict(item) if isinstance(item, dict) else item for item in self.destinations]
            return 200, self.destinations_body
        return self._named(self.destinations, method, extra, body)

    def _named(self, collection, method, extra, body):
        if not extra:
            return self._named_collection(collection, method, body)
        if len(extra) == 1:
            return self._named_item(collection, method, urllib.parse.unquote(extra[0]), body)
        return 404, {"error": "bad route", "method": method}

    @staticmethod
    def _named_collection(collection, method, body):
        if method == "GET":
            return 200, [dict(item) if isinstance(item, dict) else item for item in collection]
        if method == "POST":
            collection.append(dict(body))
            return 200, collection[-1]
        return 404, {"error": "bad route", "method": method}

    @staticmethod
    def _named_item(collection, method, name, body):
        if method not in ("GET", "PUT"):
            return 404, {"error": "bad route", "method": method}
        found = next((item for item in collection if item.get("name") == name), None)
        if found is None:
            return 404, {"error": "missing", "name": name}
        if method == "GET":
            return 200, dict(found)
        found.clear()
        found.update(body)
        return 200, found

    def _alerts_route(self, method, rest, body):
        if rest[:1] != ["alerts"]:
            return 404, {"error": "not alerts"}
        extra = rest[1:]
        if not extra:
            return self._alerts_collection(method, body)
        if len(extra) == 1:
            return self._alert_item(method, urllib.parse.unquote(extra[0]), body)
        return 404, {"error": "bad alert route", "method": method}

    def _alerts_collection(self, method, body):
        if method == "GET":
            return self._alerts_list()
        if method == "POST":
            self._alert_seq += 1
            item = dict(body)
            item["alert_id"] = f"a{self._alert_seq}"
            self.alerts.append(item)
            return 200, item
        return 404, {"error": "bad alert route", "method": method}

    def _alerts_list(self):
        if self.alerts_body is not _GENERATED:
            return 200, self.alerts_body
        # Measured against the real installation on 2026-12-16: the alert list omits "destinations"
        # entirely and only the per-alert route carries it. The fake has to do the same, or a
        # verification that reads routing from the list row passes here and fails on every real
        # installation.
        return 200, {"list": [self._alert_row(item) for item in self.alerts]}

    @staticmethod
    def _alert_row(item):
        if not isinstance(item, dict):
            return item
        return {k: v for k, v in item.items() if k != "destinations"}

    def _alert_item(self, method, alert_id, body):
        if method == "GET":
            return self._alert_detail(alert_id)
        if method == "PUT":
            return self._alert_replace(alert_id, body)
        return 404, {"error": "bad alert route", "method": method}

    def _alert_detail(self, alert_id):
        if alert_id in self.detail_failures:
            return 500, {"error": "detail read failed", "alert_id": alert_id}
        if alert_id in self.detail_bodies:
            return 200, self.detail_bodies[alert_id]
        for item in self.alerts:
            if isinstance(item, dict) and item.get("alert_id") == alert_id:
                return 200, dict(item)
        return 404, {"error": "missing alert", "alert_id": alert_id}

    def _alert_replace(self, alert_id, body):
        for item in self.alerts:
            if item.get("alert_id") == alert_id:
                item.clear()
                item.update(body)
                item["alert_id"] = alert_id
                return 200, item
        return 404, {"error": "missing alert", "alert_id": alert_id}

    def _dashboards(self, method, extra, body):
        if not extra:
            return self._dashboards_collection(method, body)
        if len(extra) == 1:
            return self._dashboard_item(method, urllib.parse.unquote(extra[0]), body)
        return 404, {"error": "bad dashboard route", "method": method}

    def _dashboards_collection(self, method, body):
        if method == "GET":
            listed = [{"title": item.get("title"), "dashboard_id": item["dashboard_id"]} for item in self.dashboards]
            return 200, {"dashboards": listed}
        if method == "POST":
            self._dashboard_seq += 1
            item = dict(body)
            item["dashboard_id"] = f"d{self._dashboard_seq}"
            self.dashboards.append(item)
            return 200, {"dashboard_id": item["dashboard_id"]}
        return 404, {"error": "bad dashboard route", "method": method}

    def _dashboard_item(self, method, dash_id, body):
        if method == "DELETE":
            return self._dashboard_delete(dash_id)
        if method not in ("GET", "PUT"):
            return 404, {"error": "bad dashboard route", "method": method}
        item = next((item for item in self.dashboards if item.get("dashboard_id") == dash_id), None)
        if item is None:
            return 404, {"error": "missing dashboard", "dashboard_id": dash_id}
        if method == "PUT":
            item.clear()
            item.update(body)
            item["dashboard_id"] = dash_id
        return 200, self._dashboard_envelope(item, dash_id)

    @staticmethod
    def _dashboard_envelope(item, dash_id):
        # As on v5 installations: the list carries only a summary, the detail wraps the dashboard in "v5".
        stored = {k: v for k, v in item.items() if k != "dashboard_id"}
        # Observed on OpenObserve 1.1.2: every slot v1..v8 is present, unused ones null, plus envelope metadata.
        return {"version": 5, **dict.fromkeys(_SLOTS), "v5": {**stored, "dashboardId": dash_id},
                "hash": f"h-{dash_id}", "updatedAt": 1766448000000000}

    def _dashboard_delete(self, dash_id):
        kept = [item for item in self.dashboards if item.get("dashboard_id") != dash_id]
        if len(kept) == len(self.dashboards):
            return 404, {"error": "missing dashboard", "dashboard_id": dash_id}
        self.dashboards = kept
        return 200, {}


def _missing_lines():
    return "".join(f"missing: {alert['name']}\n" for alert in provision.ALERTS)


class FakeDashboardClient:
    """Pure in-memory client for reconcile_dashboard: canned GET bodies by id, every call recorded, optional POST failure."""
    org = "default"

    def __init__(self, listing, details=None, fail_post=False):
        self.listing, self.details, self.fail_post, self.calls = listing, details or {}, fail_post, []

    def call(self, method, path, body=None):
        self.calls.append((method, urllib.parse.urlsplit(path).path))
        if method == "GET":
            tail = self.calls[-1][1].rsplit("/", 1)[-1]
            return self.listing if tail == "dashboards" else self.details.get(tail)
        if method == "POST" and self.fail_post:
            raise SystemExit("POST failed")
        return {}


_LIST = "/api/default/dashboards"
_OURS = {"dashboards": [{"title": provision.DASHBOARD_TITLE, "dashboard_id": "d1"}]}
_SLOTS = [f"v{n}" for n in range(1, 9)]


def _envelope(body, **extra):
    """A dashboard detail shaped as OpenObserve 1.1.2 returns it: version 5, slots v1..v8, hash and updatedAt."""
    return {"version": 5, **dict.fromkeys(_SLOTS), "v5": body, "hash": "h1", "updatedAt": 1766448000000000, **extra}


def _current(**changes):
    return {**provision.dashboard(), "dashboardId": "d1", **changes}


class AlertDefaultTests(unittest.TestCase):
    """The nested defaults OpenObserve 1.1.2 adds to stored alerts match; any other value at those paths is drift."""

    def stored(self, kind):
        want = provision.alert_body(next(a for a in provision.ALERTS if a["kind"] == kind), ["speedtest-x"])
        have = json.loads(json.dumps(want))
        have.update({"org_id": "default", "creates_incident": False, "tz_offset": 0, "workflows": []})
        have["trigger_condition"]["align_time"] = True
        if kind == "promql":
            have["query_condition"]["promql_condition"]["ignore_case"] = False
        return want, have

    def matches(self, want, have):
        before = json.loads(json.dumps(have))
        result = provision._matches(want, provision._stored_alert(want, have))
        self.assertEqual(have, before)
        return result

    def test_observed_defaults_match_without_mutation(self):
        for kind in ("sql", "promql"):
            with self.subTest(kind=kind):
                self.assertTrue(self.matches(*self.stored(kind)))

    def test_other_values_at_default_paths_are_drift(self):
        drifts = [("sql", ("trigger_condition", "align_time"), 1), ("sql", ("trigger_condition", "align_time"), False),
                  ("promql", ("trigger_condition", "align_time"), "true"),
                  ("promql", ("query_condition", "promql_condition", "ignore_case"), 0),
                  ("promql", ("query_condition", "promql_condition", "ignore_case"), True)]
        for kind, path, value in drifts:
            with self.subTest(kind=kind, path=path, value=value):
                want, have = self.stored(kind)
                provision._dig(have, path[:-1])[path[-1]] = value
                self.assertFalse(self.matches(want, have))

    def test_ignore_case_is_drift_on_a_sql_alert(self):
        want, have = self.stored("sql")
        have["query_condition"]["promql_condition"] = {"ignore_case": False}
        self.assertFalse(self.matches(want, have))

    def test_a_defined_value_is_compared_not_dropped(self):
        want, have = self.stored("sql")
        want["trigger_condition"]["align_time"] = False
        self.assertFalse(self.matches(want, have))


class DashboardReconcileTests(unittest.TestCase):
    def reconcile(self, listing, details=None, fail_post=False):
        client = FakeDashboardClient(listing, details, fail_post)
        return client, provision.reconcile_dashboard(client)

    def assert_kept(self, listing, details=None, read=()):
        """Only the listing (and the named details) were read; nothing was written."""
        client, result = self.reconcile(listing, details)
        self.assertTrue(result.startswith("kept"), result)
        self.assertEqual(client.calls, [("GET", _LIST), *(("GET", f"{_LIST}/{did}") for did in read)])

    def test_unusable_dashboard_detail_mutates_no_dashboard(self):
        stored = provision.dashboard()
        key = next(k for k, v in stored.items() if k != "title" and v not in (None, "", [], {}))
        drifted = {**stored, key: "drifted"}
        cases = [{}, {"v5": {}}, {"v5": None}, {"title": provision.DASHBOARD_TITLE}, {"v5": {"title": "unrelated"}}, {"error": "test"},
                 {"version": 5, "v5": {**drifted, "dashboardId": "d-other"}},
                 {"version": 8, "v5": {**stored, "dashboardId": "d1"}, "v8": {"title": "unrelated"}},
                 {"version": 8, "v5": {**stored, "dashboardId": "d1"}, "v8": None}]
        for detail in cases:
            with self.subTest(detail=detail):
                self.assert_kept(_OURS, {"d1": detail}, ("d1",))

    def test_malformed_dashboard_list_mutates_no_dashboard(self):
        cases = [{"dashboards": "oops"}, ["not", "a", "listing"], {"error": "test"}, None, {"dashboards": [None]},
                 {"dashboards": [{"title": provision.DASHBOARD_TITLE}]}]
        for listing in cases:
            with self.subTest(listing=listing):
                self.assert_kept(listing)

    def test_untitled_listing_row_mutates_no_dashboard(self):
        for row in ({"dashboard_id": "d1"}, {"title": "", "dashboard_id": "d1"}, {"title": None, "dashboard_id": "d2"}):
            with self.subTest(row=row):
                self.assert_kept({"dashboards": [*_OURS["dashboards"], row]})
                self.assert_kept({"dashboards": [row]})

    def test_duplicate_listing_id_is_read_and_deleted_once(self):
        listing = {"dashboards": _OURS["dashboards"] * 2}
        client, result = self.reconcile(listing, {"d1": _envelope(_current())})
        self.assertEqual(result, "unchanged")
        self.assertEqual(client.calls, [("GET", _LIST), ("GET", f"{_LIST}/d1")])
        client, result = self.reconcile(listing, {"d1": _envelope(_current(tabs=[]))})
        self.assertEqual(result, "replaced")
        self.assertEqual(client.calls, [("GET", _LIST), ("GET", f"{_LIST}/d1"), ("POST", _LIST), ("DELETE", f"{_LIST}/d1")])

    def test_observed_envelope_reads_the_declared_slot(self):
        client, result = self.reconcile(_OURS, {"d1": _envelope(_current())})
        self.assertEqual(result, "unchanged")
        self.assertEqual(client.calls, [("GET", _LIST), ("GET", f"{_LIST}/d1")])

    def test_observed_envelope_drift_is_replaced(self):
        client, result = self.reconcile(_OURS, {"d1": _envelope(_current(tabs=[]))})
        self.assertEqual(result, "replaced")
        self.assertEqual(client.calls, [("GET", _LIST), ("GET", f"{_LIST}/d1"), ("POST", _LIST), ("DELETE", f"{_LIST}/d1")])

    def test_bad_declared_slot_mutates_no_dashboard(self):
        valid = _current()
        cases = [_envelope(None, v8=valid), _envelope({"title": "unrelated"}, v8=valid), _envelope(valid, version=6),
                 _envelope(valid, version="5"), _envelope(valid, version=True), _envelope(valid, version=None)]
        for detail in cases:
            with self.subTest(detail=detail):
                self.assert_kept(_OURS, {"d1": detail}, ("d1",))

    def test_flat_and_unversioned_details_still_match(self):
        for detail in (_current(), {"v4": {"title": "older"}, "v5": _current()}):
            with self.subTest(detail=detail):
                client, result = self.reconcile(_OURS, {"d1": detail})
                self.assertEqual(result, "unchanged")
                self.assertEqual(client.calls, [("GET", _LIST), ("GET", f"{_LIST}/d1")])

    def test_failed_post_leaves_the_previous_dashboard(self):
        stale = {"d1": {**provision.dashboard(), "dashboardId": "d1", "tabs": []}}
        self.assertEqual(self.reconcile(_OURS, stale)[0].calls[-1], ("DELETE", f"{_LIST}/d1"))
        client = FakeDashboardClient(_OURS, stale, fail_post=True)
        with self.assertRaises(SystemExit):
            provision.reconcile_dashboard(client)
        self.assertEqual(client.calls, [("GET", _LIST), ("GET", f"{_LIST}/d1"), ("POST", _LIST)])


class DashboardFolderTests(unittest.TestCase):
    def test_dashboard_listing_is_scoped_to_our_folder(self):
        client = FakeDashboardClient({"dashboards": []})
        seen, call = [], client.call
        client.call = lambda method, path, body=None: seen.append((method, path)) or call(method, path, body)
        provision.reconcile_dashboard(client)
        self.assertEqual(seen[0], ("GET", f"{_LIST}?folder={provision.FOLDER}"))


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
        os.environ["OPENOBSERVE_ENVIRONMENT"] = "staging"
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

    def writes(self):
        """Every request that is not a read, with its actual method, so a PATCH or DELETE counts as much as a POST."""
        return [(method, path) for method, path, _ in self.fake.requests if method != "GET"]

    def state(self):
        return ([(item["name"], item["alert_id"]) for item in self.fake.alerts], [item["dashboard_id"] for item in self.fake.dashboards],
                [item["name"] for item in self.fake.destinations], [item["name"] for item in self.fake.templates])

    def assert_reapply_is_quiet(self):
        """Another --apply against an installation that already matches writes nothing and keeps every ID."""
        before = self.state()
        self.assertEqual([name for name, _ in before[0]], [alert["name"] for alert in provision.ALERTS])
        self.assertEqual(len(before[1]), 1)
        self.fake.requests.clear()
        code, out = self.cli("--apply")
        self.assertEqual(code, 0)
        self.assertEqual(self.writes(), [])
        self.assertEqual(self.state(), before)
        return out

    def test_dry_run_does_not_call_the_server(self):
        self.env()
        code, out = self.cli()
        self.assertEqual(code, 0)
        self.assertIn("dry run", out)
        self.assertIn("alert: speedtest-probe-unreachable", out)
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

    def test_legacy_alert_apply_requires_explicit_nonproduction_environment(self):
        for environment in (None, "", "production", "typo"):
            with self.subTest(environment=environment):
                self.env()
                if environment is None:
                    os.environ.pop("OPENOBSERVE_ENVIRONMENT")
                else:
                    os.environ["OPENOBSERVE_ENVIRONMENT"] = environment
                with self.assertRaises(SystemExit) as caught:
                    self.cli("--apply")
                self.assertIn("non-production environment", str(caught.exception.code))
                self.assertEqual(self.fake.requests, [])

        self.env(OPENOBSERVE_ENVIRONMENT="production")
        code, _ = self.cli("--apply", "--dashboard-only")
        self.assertEqual(code, 0)
        self.assertEqual(self.fake.alerts, [])
        self.assertEqual(self.fake.destinations, [])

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
        self.assert_reapply_is_quiet()

    def test_reapply_with_telegram_writes_nothing_and_never_exposes_the_token(self):
        token = "123456:synthetic-bot-token"
        self.env(TELEGRAM_BOT_TOKEN=token, TELEGRAM_CHAT_ID="-1001")
        self.seed_streams()
        code, out = self.cli("--apply")
        self.assertEqual(code, 0)
        self.assertNotIn("WARNING:", out)
        self.assertEqual([item["name"] for item in self.fake.destinations], [_REAL_DESTINATION])
        self.assertEqual([item["name"] for item in self.fake.templates], [_REAL_DESTINATION])
        paths = [path for _, path, _ in self.fake.requests]
        out += self.assert_reapply_is_quiet()
        paths += [path for _, path, _ in self.fake.requests]
        self.assertNotIn(token, out)
        self.assertEqual([path for path in paths if token in path], [])

    def test_reapply_after_one_alert_drifts_puts_only_that_alert(self):
        self.env()
        self.seed_streams()
        self.assertEqual(self.cli("--apply")[0], 0)
        drifted = self.fake.alerts[0]
        # The list omits destinations, so this drift is only visible through the alert's own detail route.
        drifted["destinations"] = ["speedtest-drifted"]
        self.fake.requests.clear()
        code, _ = self.cli("--apply")
        self.assertEqual(code, 0)
        self.assertEqual(self.writes(), [("PUT", f"/api/v2/default/alerts/{drifted['alert_id']}")])
        self.assertEqual(drifted["destinations"], [_UNROUTED])
        self.assert_reapply_is_quiet()

    def _installed(self):
        """One completed --apply against the fake from setUp."""
        self.env()
        self.seed_streams()
        self.assertEqual(self.cli("--apply")[0], 0)
        self.assertEqual(len(self.fake.dashboards), 1)

    def _assert_nested_drift_repaired(self, find, drift, path):
        self._installed()
        expected = json.loads(json.dumps(find()))
        drift(find())
        self.fake.requests.clear()
        self.assertEqual(self.cli("--apply")[0], 0)
        self.assertEqual(self.writes(), [("PUT", path)])
        self.assertEqual(find(), expected)
        self.assert_reapply_is_quiet()

    def _unrouted_destination(self):
        return next(item for item in self.fake.destinations if item.get("name") == _UNROUTED)

    def test_reapply_repairs_an_extra_destination_header(self):
        self._assert_nested_drift_repaired(self._unrouted_destination,
                                           lambda item: item.__setitem__("headers", {"X-Override": "1"}),
                                           f"/api/default/alerts/destinations/{_UNROUTED}")

    def test_reapply_repairs_alert_context_attributes(self):
        self._assert_nested_drift_repaired(lambda: self.fake.alerts[0],
                                           lambda item: item.__setitem__("context_attributes", {"route": "elsewhere"}),
                                           "/api/v2/default/alerts/a1")

    def _add_server_defaults(self):
        """What OpenObserve 1.1.2 returns for alerts it stored: top-level extras plus two nested defaults."""
        for item in self.fake.alerts:
            item.update({"creates_incident": False, "keep_firing_for": 0, "notify_on_recovery": False, "org_id": "default",
                         "pending_period_sec": 0, "recovery_destinations": [], "row_template_type": "String",
                         "tz_offset": 0, "workflows": []})
            item["trigger_condition"]["align_time"] = True
            if item["query_condition"]["type"] == "promql":
                item["query_condition"]["promql_condition"]["ignore_case"] = False

    def test_apply_writes_nothing_from_a_malformed_alert_list_row(self):
        self._installed()
        for body in ({"list": [None]}, {"list": [{}]}, [None], {"list": [{"name": ""}]}):
            with self.subTest(body=body):
                self.fake.alerts_body = body
                self.fake.requests.clear()
                code, out = self.cli("--apply")
                self.assertEqual((code, self.writes()), (1, []))
                self.assertIn("the alert list could not be read", out)

    def test_apply_keeps_an_alert_whose_detail_is_malformed(self):
        self._installed()
        name = provision.ALERTS[0]["name"]
        for body in ({}, {"error": "fixture"}, [], {**self.fake.alerts[0], "name": "other"}):
            with self.subTest(body=body):
                self.fake.detail_bodies["a1"] = body
                self.fake.requests.clear()
                code, out = self.cli("--apply")
                self.assertEqual((code, self.writes()), (1, []))
                self.assertIn(f"alert {name} kept: the alert could not be read", out)

    def test_apply_writes_nothing_from_a_malformed_template_or_destination_list(self):
        self._installed()
        cases = [("destinations_body", body) for body in ({"error": "fixture"}, [None], [{}], [{"name": ""}])]
        cases.append(("templates", [None]))
        for attr, value in cases:
            with self.subTest(attr=attr, value=value):
                original = getattr(self.fake, attr)
                setattr(self.fake, attr, value)
                self.fake.requests.clear()
                code, out = self.cli("--apply")
                setattr(self.fake, attr, original)
                self.assertEqual((code, self.writes()), (1, []))
                self.assertIn("list could not be read", out)

    def test_apply_keeps_an_alert_whose_detail_read_fails(self):
        self._installed()
        self.fake.detail_failures.add("a1")
        self.fake.requests.clear()
        code, out = self.cli("--apply")
        self.assertEqual(code, 1)
        self.assertIn(f"alert {provision.ALERTS[0]['name']} kept: the alert could not be read", out)
        self.assertEqual(self.writes(), [])

    def test_apply_creates_nothing_from_a_malformed_alert_list(self):
        self._installed()
        self.fake.alerts_body = {"error": "unexpected"}
        self.fake.requests.clear()
        code, out = self.cli("--apply")
        self.assertEqual(code, 1)
        self.assertIn("the alert list could not be read", out)
        self.assertEqual(self.writes(), [])

    def test_apply_writes_no_alert_from_a_malformed_stream_list(self):
        self._installed()
        self.fake.alerts.clear()
        bodies = ({"error": "fixture"}, {"list": None}, {"list": {}}, "fixture", [None], [{}], [{"name": ""}], [{"name": 7}],
                  {"list": [{"type": "logs"}]})
        for kind in ("logs", "metrics"):
            for body in bodies:
                with self.subTest(kind=kind, body=body):
                    self.fake.streams_bodies = {kind: body}
                    self.fake.requests.clear()
                    code, out = self.cli("--apply")
                    self.fake.streams_bodies = {}
                    self.assertEqual((code, self.writes()), (1, []))
                    self.assertIn(f"alerts kept: the {kind} stream list could not be read", out)
                    self.assertNotIn("waiting for data", out)
                    self.assertEqual(self.fake.alerts, [])

    def test_apply_waits_on_valid_empty_stream_lists_in_both_shapes(self):
        self._installed()
        self.fake.alerts.clear()
        for body in ([], {"list": []}):
            with self.subTest(body=body):
                self.fake.streams_bodies = {"logs": body, "metrics": body}
                self.fake.requests.clear()
                code, out = self.cli("--apply")
                self.fake.streams_bodies = {}
                self.assertEqual((code, self.writes()), (0, []))
                self.assertNotIn("stream list could not be read", out)
                self.assertIn("waiting for data", out)
                for alert in provision.ALERTS:
                    self.assertIn(alert["name"], out)
                self.assertEqual(self.fake.alerts, [])

    def test_apply_accepts_an_empty_alert_list_in_both_shapes(self):
        self.env()
        self.seed_streams()
        for body in ([], {"list": []}):
            with self.subTest(body=body):
                self.fake.alerts_body = body
                self.fake.requests.clear()
                code, _ = self.cli("--apply")
                self.assertEqual(code, 0)
                created = [w for w in self.writes() if w == ("POST", "/api/v2/default/alerts")]
                self.assertEqual(len(created), len(provision.ALERTS))

    def test_apply_renames_legacy_probe_rule_in_place_and_then_is_quiet(self):
        self._installed()
        previous = self.fake.alerts[0]
        self.assertEqual(previous["name"], "speedtest-probe-unreachable")
        previous["name"] = "speedtest-center-down"
        alert_id = previous["alert_id"]
        self.fake.requests.clear()
        code, out = self.cli("--apply")
        self.assertEqual(code, 0)
        self.assertIn("alert speedtest-probe-unreachable updated", out)
        self.assertEqual(self.writes(), [("PUT", f"/api/v2/default/alerts/{alert_id}")])
        self.assertEqual(self.fake.alerts[0]["alert_id"], alert_id)
        self.assertEqual(self.fake.alerts[0]["name"], "speedtest-probe-unreachable")
        self.assert_reapply_is_quiet()

    def test_apply_and_verify_report_conflicting_legacy_probe_without_writes(self):
        self._installed()
        self.fake.alerts.append({**self.fake.alerts[0], "name": "speedtest-center-down", "alert_id": "legacy-probe"})
        stored = self.state()
        for flag in ("--apply", "--verify"):
            self.fake.requests.clear()
            code, out = self.cli(flag)
            self.assertEqual(code, 1)
            self.assertIn("legacy", out)
            self.assertEqual(self.writes(), [])
            self.assertEqual(self.state(), stored)

    def test_apply_keeps_duplicate_managed_alerts(self):
        self._installed()
        self.fake.alerts.append({**self.fake.alerts[0], "alert_id": "dup"})
        stored = json.loads(json.dumps(self.fake.alerts))
        self.fake.requests.clear()
        code, out = self.cli("--apply")
        self.assertEqual(code, 1)
        self.assertIn(f"alert {provision.ALERTS[0]['name']} kept: the alert list holds this name more than once", out)
        self.assertEqual(self.writes(), [])
        self.assertEqual(self.fake.alerts, stored)

    def test_apply_fails_when_the_dashboard_is_kept(self):
        self.env()
        self.seed_streams()
        original = provision.reconcile_dashboard
        provision.reconcile_dashboard = lambda c: "kept: the existing dashboard could not be read, so nothing was deleted or replaced"
        self.addCleanup(setattr, provision, "reconcile_dashboard", original)
        for args in (("--apply", "--dashboard-only"), ("--apply",)):
            with self.subTest(args=args):
                code, out = self.cli(*args)
                self.assertEqual(code, 1)
                self.assertIn("dashboard kept:", out)

    def test_reapply_over_observed_server_defaults_writes_nothing(self):
        self._installed()
        self._add_server_defaults()
        stored = json.loads(json.dumps(self.fake.alerts))
        self.assert_reapply_is_quiet()
        self.assert_reapply_is_quiet()
        self.assertEqual(self.fake.alerts, stored)

    def test_reapply_repairs_align_time_one(self):
        def drift(item):
            self._add_server_defaults()
            item["trigger_condition"]["align_time"] = 1
        self._assert_nested_drift_repaired(lambda: self.fake.alerts[0], drift, "/api/v2/default/alerts/a1")

    def test_reapply_repairs_promql_ignore_case_zero(self):
        index = next(i for i, a in enumerate(provision.ALERTS) if a["kind"] == "promql")

        def drift(item):
            self._add_server_defaults()
            item["query_condition"]["promql_condition"]["ignore_case"] = 0
        self._assert_nested_drift_repaired(lambda: self.fake.alerts[index], drift, f"/api/v2/default/alerts/a{index + 1}")

    def test_reapply_repairs_an_added_query_condition_field(self):
        self._assert_nested_drift_repaired(lambda: self.fake.alerts[0],
                                           lambda item: item["query_condition"].__setitem__("vrl_function", "abc"),
                                           "/api/v2/default/alerts/a1")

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
