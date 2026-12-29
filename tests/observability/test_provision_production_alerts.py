"""Production alert provisioner exercised over a private loopback HTTP fixture."""
import contextlib
import copy
import json
import runpy
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

CLI = Path(__file__).resolve().parents[2] / "deploy/observability/provision_openobserve.py"
MODEL = runpy.run_path(str(CLI))
ORG = "speedtest-fixture"
URL = "https://receiver.invalid/approved"
REVISION = "a" * 40
INSTANCE = "b" * 32
TARGET = "https://probe.invalid"
PROBE_ID = "c" * 12
ROUTE = "speedtest-webhook"
ALERTS = f"/api/v2/{ORG}/alerts"
SEARCH = f"/api/{ORG}/_search"
DEPENDENCY = "speedtest_db_pool_max_connections"
SETTINGS = {"OPENOBSERVE_USER": "fixture", "OPENOBSERVE_PASSWORD": "fixture-pass",
            "OPENOBSERVE_ORG": ORG, "OPENOBSERVE_ENVIRONMENT": "production",
            "SPEEDTEST_ALERT_WEBHOOK_URL": URL}


class Installation:
    def __init__(self):
        self.alerts = {}
        self.writes = []
        self.organizations = [{"name": "speedtest", "identifier": ORG}]
        _, _, template = MODEL["_wanted_destinations"]({"webhook": URL, "bot": "", "chat": ""})[0]
        self.templates = [{"name": ROUTE, "type": "http", "body": template}]
        self.destinations = [{"name": ROUTE, "url": URL, "method": "post", "skip_tls_verify": False,
                              "template": ROUTE, "type": "http", "headers": {}}]
        self.streams = {rule["stream"] for rule in MODEL["ALERTS"]} | {DEPENDENCY, "speedtest_build_info"}
        self.search_overrides = {}
        self.mixed_stream = None
        self.isolation_override = None
        self.probe_fields = {}
        self.competing_build = None
        self.tied_build = False
        self.fail_write = None
        self.bad_status = None
        self.after_write = None
        self.lost_ack = None
        self.truncated_ack = None
        self.mode = "empty"
        self.serial = 0

    def put_fixture(self, rule, **overrides):
        self.serial += 1
        alert_id = f"alert-{self.serial}"
        alert = MODEL["alert_body"](rule, [ROUTE]) | overrides
        alert["row_template"] = alert["row_template"].strip()
        self.alerts[alert_id] = alert
        return alert_id

    def read(self, path):
        head = f"/api/{ORG}"
        if path == "/api/organizations":
            return {"data": self.organizations}
        if path == head + "/alerts/templates":
            return self.templates
        if path == head + "/alerts/destinations":
            return self.destinations
        if path == head + "/streams?type=logs":
            return {"list": [{"name": "speedtest_logs"}]}
        if path == head + "/streams?type=metrics":
            return {"list": [{"name": stream} for stream in sorted(self.streams - {"speedtest_logs"})]}
        if path.partition("?")[0] == ALERTS:
            rows = [{"alert_id": alert_id, "name": alert["name"]}
                    for alert_id, alert in self.alerts.items()]
            return {"list": rows, "total": len(rows) + int(self.mode == "truncated")}
        if path.startswith(ALERTS + "/"):
            alert_id = path.split("/")[-1]
            return self.alerts[alert_id] | {"id": alert_id}
        raise AssertionError(path)

    def sample(self, request):
        query = request["query"]
        sql = query["sql"]
        stream = sql.split('"')[1]
        if "environment IS NULL" in sql:
            if self.isolation_override is not None:
                return self.isolation_override
            return {"hits": [{"_timestamp": query["end_time"] - 1}], "total": 1} if self.mixed_stream == stream else {
                "hits": [], "total": 0, "is_partial": False,
            }
        if "build_revision IS NULL" in sql:
            hits = [{"_timestamp": query["start_time"]}] if self.tied_build else []
            return {"hits": hits, "total": len(hits), "is_partial": False}
        hit = {"_timestamp": query["end_time"] - 1, "environment": "production", "service": "center"}
        if stream == "speedtest_logs":
            hit.update({"service": "probe", "component": "probe", "target": TARGET, "probe_id": PROBE_ID,
                        "readyz": 200, "disk_free_pct": 40, "cert_days": -1, "outcome": "ready",
                        "stage": "response", "curl_family": "none", "level": "INFO"})
            hit.update(self.probe_fields)
        elif stream == "speedtest_build_info":
            pair = self.competing_build if self.competing_build and "build_revision = " not in sql else (REVISION, INSTANCE)
            hit.update({"build_revision": pair[0], "center_instance": pair[1]})
        return self.search_overrides.get(stream, {"hits": [hit], "total": 1, "is_partial": False})

    def mutate(self, method, path, body):
        self.writes.append((method, path))
        if self.fail_write == len(self.writes):
            return 500, {"error": "fixture-secret-from-server"}
        alert_id = self.apply_write(method, path, body)
        if self.after_write == len(self.writes):
            self.alerts[alert_id]["description"] = "unexpected stored value"
        if self.lost_ack == len(self.writes):
            return 500, {"error": "fixture-secret-from-server"}
        return 200, {"id": alert_id}


    def apply_write(self, method, path, body):
        if method == "POST" and path == ALERTS:
            self.serial += 1
            alert_id = f"alert-{self.serial}"
        else:
            assert path.startswith(ALERTS + "/"), (method, path)
            alert_id = path.split("/")[-1]
        if method == "DELETE":
            del self.alerts[alert_id]
        else:
            assert method in {"POST", "PUT"}, (method, path)
            body["row_template"] = body["row_template"].strip()
            self.alerts[alert_id] = body
        return alert_id


@contextlib.contextmanager
def server(installation):
    class Handler(BaseHTTPRequestHandler):
        def log_message(self, _format, *args):
            pass

        def respond(self):
            count = int(self.headers.get("Content-Length", "0"))
            body = json.loads(self.rfile.read(count)) if count else None
            if not self.headers.get("Authorization", "").startswith("Basic "):
                status, response = 401, {}
            elif self.path == installation.bad_status:
                status, response = 502, {"error": "fixture-secret-from-server"}
            elif self.command == "GET":
                status, response = 200, installation.read(self.path)
            elif self.command == "POST" and self.path.startswith(SEARCH + "?"):
                status, response = 200, installation.sample(body)
            else:
                status, response = installation.mutate(self.command, self.path, body)
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            encoded = json.dumps(response).encode()
            truncated = (self.command in {"POST", "PUT"} and self.path.startswith(ALERTS)
                         and installation.truncated_ack == len(installation.writes))
            self.send_header("Content-Length", str(len(encoded) + int(truncated)))
            self.end_headers()
            self.wfile.write(encoded)

        do_GET = do_POST = do_PUT = do_DELETE = respond

    with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as httpd:
        thread = threading.Thread(target=httpd.serve_forever, kwargs={"poll_interval": 0.02}, daemon=True)
        thread.start()
        try:
            yield f"http://127.0.0.1:{httpd.server_port}"
        finally:
            httpd.shutdown()
            thread.join()


class ProductionAlertsTest(unittest.TestCase):
    def invoke(self, installation, *args, overrides=None, safe_fixture_manifest=False):
        with server(installation) as url:
            env = SETTINGS | {"OPENOBSERVE_URL": url} | (overrides or {})
            if safe_fixture_manifest:
                command = [sys.executable, "-B", "-c", (
                    "import provision_openobserve as provision; "
                    "for_sql = [r for r in provision.ALERTS if r['kind'] == 'sql']; "
                    "[r.update(event_type='alerts') for r in for_sql]; "
                    "raise SystemExit(provision.main())"
                )]
            else:
                command = [sys.executable, "-B", str(CLI)]
            return subprocess.run(
                [*command, "--production-alerts", *args], cwd=CLI.parent,
                env=env, capture_output=True, text=True, check=False, timeout=15,
            )

    def test_AC3_verify_names_missing_rule_and_writes_nothing(self):
        installation = Installation()
        for rule in MODEL["ALERTS"][1:]:
            installation.put_fixture(rule)
        result = self.invoke(installation, "--verify")
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn(f'missing: {MODEL["ALERTS"][0]["name"]}', result.stdout)
        self.assertEqual(installation.writes, [])

    def test_preflight_rejects_unscheduled_sql_before_any_mutation(self):
        installation = Installation()
        if all(rule.get("event_type") == "alerts" for rule in MODEL["ALERTS"] if rule["kind"] == "sql"):
            self.skipTest("JOOST-301 has replaced the unsafe SQL manifest")
        with tempfile.TemporaryDirectory() as folder:
            backup = Path(folder) / "backup.json"
            result = self.invoke(installation, "--apply", "--backup", str(backup),
                                 "--center-revision", REVISION, "--center-instance", INSTANCE,
                                 "--expect", f"{TARGET}={PROBE_ID}")
            self.assertEqual(result.returncode, 1, result.stderr)
            self.assertIn("scheduled SQL", result.stderr)
            self.assertEqual(installation.writes, [])
            self.assertFalse(backup.exists())

    def with_inputs(self, installation, *args, **kwargs):
        return self.invoke(installation, *args, "--center-revision", REVISION, "--center-instance", INSTANCE,
                           "--expect", f"{TARGET}={PROBE_ID}", safe_fixture_manifest=True, **kwargs)

    def test_plan_is_read_only_and_requires_every_query_stream(self):
        installation = Installation()
        result = self.with_inputs(installation)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn(f"planned alert writes: {len(MODEL['ALERTS'])}", result.stdout)
        installation.streams.remove(DEPENDENCY)
        result = self.with_inputs(installation, "--apply")
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn(DEPENDENCY, result.stderr)
        self.assertEqual(installation.writes, [])

    def test_missing_probe_or_wrong_build_is_a_hard_gate(self):
        installation = Installation()
        other = f"{TARGET}={'d' * 12}"
        result = self.with_inputs(installation, "--apply", "--expect", other)
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn("fresh classified record", result.stderr)
        installation.search_overrides["speedtest_build_info"] = {
            "hits": [{"_timestamp": time.time_ns() // 1000, "build_revision": "d" * 40, "center_instance": INSTANCE,
                      "environment": "production", "service": "center"}],
            "total": 1,
            "is_partial": False,
        }
        result = self.with_inputs(installation, "--apply")
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn("approved build and process", result.stderr)
        self.assertEqual(installation.writes, [])

    def test_mixed_environment_is_blocked_in_org_wide_alert_streams(self):
        installation = Installation()
        installation.mixed_stream = "speedtest_logs"
        result = self.with_inputs(installation, "--apply")
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn("non-production input", result.stderr)
        self.assertEqual(installation.writes, [])

    def test_empty_error_envelope_cannot_clear_production_isolation(self):
        for response in ({"hits": [], "error": "fixture-secret-from-server"},
                         {"hits": [], "total": 0, "is_partial": False, "error": "diagnostic"},
                         {"hits": [], "total": 0}, {"hits": [], "is_partial": False}):
            with self.subTest(response=response):
                installation = Installation()
                installation.isolation_override = response
                result = self.with_inputs(installation)
                self.assertEqual(result.returncode, 1, result.stderr)
                self.assertIn("incomplete isolation readback", result.stderr)
                self.assertNotIn("fixture-secret", result.stderr)

    def test_freshest_center_build_must_be_the_approved_source(self):
        installation = Installation()
        installation.competing_build = ("d" * 40, "e" * 32)
        result = self.with_inputs(installation)
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn("approved build and process", result.stderr)
        self.assertEqual(installation.writes, [])

    def test_competing_center_source_at_approved_timestamp_is_ambiguous(self):
        installation = Installation()
        installation.tied_build = True
        result = self.with_inputs(installation)
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn("competing or unreadable production Center sources", result.stderr)

    def test_probe_labels_and_observation_values_must_be_valid(self):
        for bad in ({"outcome": " "}, {"stage": " "}, {"curl_family": " "}, {"level": ""},
                    {"disk_free_pct": float("nan")}, {"cert_days": float("inf")}):
            with self.subTest(probe_fields=bad):
                installation = Installation()
                installation.probe_fields = bad
                result = self.with_inputs(installation)
                self.assertEqual(result.returncode, 1, result.stderr)
                self.assertIn("fresh classified record", result.stderr)

    def test_runtime_workflows_outside_manifest_are_rejected(self):
        installation = Installation()
        installation.put_fixture(MODEL["ALERTS"][0], workflows=["fixture-workflow"])
        result = self.with_inputs(installation, "--apply")
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn("unsupported alert behavior", result.stderr)
        self.assertEqual(installation.writes, [])

    def test_partial_search_is_rejected_without_mutation(self):
        installation = Installation()
        installation.search_overrides["speedtest_logs"] = {"hits": [{"outcome": "ready"}], "is_partial": True}
        result = self.with_inputs(installation, "--apply")
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn("fresh classified record", result.stderr)
        self.assertEqual(installation.writes, [])

    def test_target_route_template_and_inventory_fail_closed(self):
        controls = [
            (lambda install: install.organizations.clear(), "could not be verified"),
            (lambda install: install.organizations.append({"name": "Speedtest", "identifier": "duplicate"}),
             "could not be verified"),
            (lambda install: install.organizations.append({"name": "unrelated", "identifier": 0}),
             "could not be verified"),
            (lambda install: install.destinations[0].update(url="https://not-approved.invalid/secret"),
             "installed destination differs"),
            (lambda install: install.destinations.append(copy.deepcopy(install.destinations[0])),
             "expected one approved name"),
            (lambda install: install.templates[0].update(body="{}"), "installed template differs"),
            (lambda install: setattr(install, "mode", "truncated"), "inventory is unreadable or incomplete"),
        ]
        for alter, diagnostic in controls:
            with self.subTest(diagnostic=diagnostic):
                installation = Installation()
                alter(installation)
                result = self.with_inputs(installation, "--apply")
                self.assertEqual(result.returncode, 1, result.stderr)
                self.assertIn(diagnostic, result.stderr)
                self.assertNotIn("secret", result.stderr)
                self.assertEqual(installation.writes, [])

    def test_route_requires_loopback_and_configured_nonplaceholder_destination(self):
        for override, diagnostic in [
            ({"OPENOBSERVE_ORG": "default"}, "dedicated Speedtest"),
            ({"OPENOBSERVE_URL": "https://example.invalid"}, "loopback origin"),
            ({"SPEEDTEST_ALERT_WEBHOOK_URL": "https://example.com/"}, "real HTTPS endpoint"),
            ({"SPEEDTEST_ALERT_WEBHOOK_URL": ""}, "exactly one approved"),
        ]:
            with self.subTest(diagnostic=diagnostic):
                installation = Installation()
                result = self.with_inputs(installation, "--apply", overrides=override)
                self.assertEqual(result.returncode, 1, result.stderr)
                self.assertIn(diagnostic, result.stderr)
                self.assertEqual(installation.writes, [])

    def test_duplicate_alert_and_legacy_collision_are_rejected(self):
        for legacy_name in (MODEL["ALERTS"][0]["name"], "speedtest-center-down"):
            with self.subTest(legacy_name=legacy_name):
                installation = Installation()
                installation.put_fixture(MODEL["ALERTS"][0])
                installation.put_fixture(MODEL["ALERTS"][0], name=legacy_name)
                result = self.with_inputs(installation, "--apply")
                self.assertEqual(result.returncode, 1, result.stderr)
                self.assertIn("both exist" if legacy_name == "speedtest-center-down" else "duplicate", result.stderr)
                self.assertEqual(installation.writes, [])

    def test_verify_reports_disabled_wrong_route_and_definition_drift(self):
        installation = Installation()
        for rule in MODEL["ALERTS"]:
            installation.put_fixture(rule)
        installation.alerts["alert-1"].update(enabled=False)
        installation.alerts["alert-2"]["destinations"] = [ROUTE, "unapproved"]
        installation.alerts["alert-3"]["trigger_condition"]["threshold"] += 1
        result = self.invoke(installation, "--verify")
        self.assertEqual(result.returncode, 1, result.stderr)
        for rule in MODEL["ALERTS"][:3]:
            self.assertIn(f"drift: {rule['name']}", result.stdout)
        self.assertEqual(installation.writes, [])

    def test_apply_preserves_legacy_id_and_second_run_performs_zero_writes(self):
        installation = Installation()
        legacy_id = installation.put_fixture(MODEL["ALERTS"][0], name="speedtest-center-down", enabled=False)
        with tempfile.TemporaryDirectory() as folder:
            backup = Path(folder) / "backup.jsonl"
            result = self.with_inputs(installation, "--apply", "--backup", str(backup))
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(len(installation.writes), len(MODEL["ALERTS"]))
            self.assertEqual(installation.alerts[legacy_id]["name"], MODEL["ALERTS"][0]["name"])
            self.assertEqual(backup.stat().st_mode & 0o777, 0o600)
            initial = json.loads(backup.read_text().splitlines()[0])
            self.assertEqual(initial["changes"][0]["original"]["name"], "speedtest-center-down")
            installation.writes.clear()
            result = self.with_inputs(installation, "--apply", "--backup", str(backup))
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn("alert writes: 0", result.stdout)
            self.assertEqual(installation.writes, [])

    def test_AC3_AC4_one_missing_rule_is_named_created_once_and_reapplied_without_writes(self):
        installation = Installation()
        missing, *installed = MODEL["ALERTS"]
        for rule in installed:
            normalized = rule | {"event_type": "alerts"} if rule["kind"] == "sql" else rule
            installation.put_fixture(normalized)
        destinations = copy.deepcopy(installation.destinations)
        verify = self.invoke(installation, "--verify", safe_fixture_manifest=True)
        self.assertEqual(verify.returncode, 1, verify.stderr)
        self.assertEqual([line for line in verify.stdout.splitlines() if line.startswith("missing: ")],
                         [f"missing: {missing['name']}"])
        self.assertEqual(installation.writes, [])

        with tempfile.TemporaryDirectory() as folder:
            backup = Path(folder) / "backup.jsonl"
            first = self.with_inputs(installation, "--apply", "--backup", str(backup))
            self.assertEqual(first.returncode, 0, first.stderr)
            self.assertEqual(installation.writes, [("POST", ALERTS)])
            ids = set(installation.alerts)
            self.assertEqual(len(ids), len(MODEL["ALERTS"]))
            installation.writes.clear()
            second = self.with_inputs(installation, "--apply", "--backup", str(backup))
            self.assertEqual(second.returncode, 0, second.stderr)
            self.assertIn("alert writes: 0", second.stdout)
            self.assertEqual(installation.writes, [])
            self.assertEqual(set(installation.alerts), ids)
            self.assertEqual(installation.destinations, destinations)

    def test_successful_writes_are_rolled_back_after_later_failure(self):
        installation = Installation()
        installation.put_fixture(MODEL["ALERTS"][0], name="speedtest-center-down", enabled=False)
        original = copy.deepcopy(installation.alerts)
        installation.fail_write = 3
        with tempfile.TemporaryDirectory() as folder:
            backup = Path(folder) / "backup.jsonl"
            result = self.with_inputs(installation, "--apply", "--backup", str(backup))
            self.assertEqual(result.returncode, 1, result.stderr)
            self.assertIn("attempted changes recovered", result.stderr)
            self.assertNotIn("fixture-secret", result.stderr)
            self.assertEqual([method for method, _ in installation.writes], ["PUT", "POST", "POST", "DELETE", "PUT"])
            self.assertEqual(installation.alerts, original)
            events = [json.loads(line) for line in backup.read_text().splitlines()[1:]]
            self.assertEqual(sum(event["action"] == "restored" for event in events), 3)

    def test_truncated_update_ack_rolls_back_the_committed_change(self):
        installation = Installation()
        installation.put_fixture(MODEL["ALERTS"][0], name="speedtest-center-down", enabled=False)
        before = copy.deepcopy(installation.alerts)
        installation.truncated_ack = 1
        with tempfile.TemporaryDirectory() as folder:
            backup = Path(folder) / "backup.jsonl"
            result = self.with_inputs(installation, "--apply", "--backup", str(backup))
            self.assertEqual(result.returncode, 1, result.stderr)
            self.assertNotIn("Traceback", result.stderr)
            self.assertIn("attempted changes recovered", result.stderr)
            self.assertEqual([method for method, _ in installation.writes], ["PUT", "PUT"])
            self.assertEqual(installation.alerts, before)
            self.assertIn("restored", backup.read_text())

    def test_lost_create_ack_does_not_delete_an_unconfirmed_id(self):
        installation = Installation()
        installation.lost_ack = 1
        with tempfile.TemporaryDirectory() as folder:
            backup = Path(folder) / "backup.jsonl"
            result = self.with_inputs(installation, "--apply", "--backup", str(backup))
            self.assertEqual(result.returncode, 1, result.stderr)
            self.assertIn("scoped recovery is incomplete", result.stderr)
            self.assertEqual(installation.writes, [("POST", ALERTS)])
            self.assertEqual(len(installation.alerts), 1)
            self.assertIn("requires-recovery", backup.read_text())

    def test_readback_drift_stops_later_writes_and_preserves_ambiguous_resource(self):
        installation = Installation()
        installation.after_write = 1
        with tempfile.TemporaryDirectory() as folder:
            backup = Path(folder) / "backup.jsonl"
            result = self.with_inputs(installation, "--apply", "--backup", str(backup))
            self.assertEqual(result.returncode, 1, result.stderr)
            self.assertIn("scoped recovery is incomplete", result.stderr)
            self.assertEqual(installation.writes, [("POST", ALERTS)])
            self.assertEqual(len(installation.alerts), 1)
            self.assertIn("requires-recovery", backup.read_text())

    def test_unreadable_detail_and_existing_backup_are_rejected_without_writes(self):
        installation = Installation()
        alert_id = installation.put_fixture(MODEL["ALERTS"][0])
        installation.bad_status = ALERTS + "/" + alert_id
        result = self.with_inputs(installation, "--apply")
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn("OpenObserve GET failed", result.stderr)
        self.assertNotIn("fixture-secret", result.stderr)
        installation.bad_status = None
        with tempfile.TemporaryDirectory() as folder:
            backup = Path(folder) / "backup.jsonl"
            backup.write_text("keep original")
            result = self.with_inputs(installation, "--apply", "--backup", str(backup))
            self.assertEqual(result.returncode, 1, result.stderr)
            self.assertEqual(backup.read_text(), "keep original")
            self.assertEqual(installation.writes, [])


if __name__ == "__main__":
    unittest.main()
