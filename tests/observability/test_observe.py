"""observe.sh probe: separate public and internal probe containers (JOOST-245 review 3), run against a fake docker."""
import os
import pathlib
import subprocess
import tempfile
import unittest

ROOT = pathlib.Path(__file__).resolve().parents[2]
SCRIPT = ROOT / "deploy" / "observability" / "observe.sh"
FAKE_DOCKER = """#!/bin/sh
printf '%s\\n' "$*" >> "$FAKE_DOCKER_LOG"
exit 0
"""


class ObserveProbeTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.dir = pathlib.Path(tmp.name)
        (self.dir / "docker").write_text(FAKE_DOCKER)
        (self.dir / "docker").chmod(0o755)
        self.log = self.dir / "docker.log"

    def run_observe(self, *args, **env):
        e = {k: v for k, v in os.environ.items() if not k.startswith(("PROBE_", "OBSERVE_"))}
        e.update({"PATH": f"{self.dir}:{e['PATH']}", "FAKE_DOCKER_LOG": str(self.log)}, **env)
        r = subprocess.run(["bash", str(SCRIPT), *args], capture_output=True, text=True, env=e, timeout=30)
        calls = self.log.read_text().splitlines() if self.log.exists() else []
        return r, calls

    def test_default_keeps_the_existing_container_name(self):
        r, calls = self.run_observe("probe")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(calls[0], "rm -f speedtest-probe")
        self.assertIn("--name speedtest-probe ", calls[1])
        self.assertIn("PROBE_URL=http://127.0.0.1:18090", calls[1])

    def test_public_and_internal_coexist_and_never_remove_each_other(self):
        pub, c1 = self.run_observe("probe", PROBE_CONTAINER="speedtest-probe-public", PROBE_URL="https://speedtest.example.test")
        self.log.unlink()
        internal, c2 = self.run_observe("probe", PROBE_CONTAINER="speedtest-probe-internal", PROBE_URL="http://127.0.0.1:18090")
        self.assertEqual((pub.returncode, internal.returncode), (0, 0))
        self.assertEqual(c1[0], "rm -f speedtest-probe-public")
        self.assertIn("--name speedtest-probe-public ", c1[1])
        self.assertIn("PROBE_URL=https://speedtest.example.test", c1[1])
        self.assertEqual(c2[0], "rm -f speedtest-probe-internal")
        self.assertIn("--name speedtest-probe-internal ", c2[1])
        self.assertIn("PROBE_URL=http://127.0.0.1:18090", c2[1])
        for call in c1 + c2:
            self.assertNotIn("speedtest-probe ", call + " ")

    def test_invalid_names_fail_before_any_docker_action(self):
        for bad in ("speedtest-vector", "speedtest-probe-other", "x; docker rm -f y", "", "speedtest-probe-public ", "../x", "SPEEDTEST-PROBE", "*", "speedtest-probe-*", "speedtest-probe speedtest-probe-public", "?"):
            for cmd in ("probe", "probe-status", "probe-down"):
                r, calls = self.run_observe(cmd, PROBE_CONTAINER=bad)
                self.assertNotEqual(r.returncode, 0, (cmd, bad))
                self.assertEqual(calls, [], (cmd, bad))
                self.assertIn("PROBE_CONTAINER", r.stderr)

    def test_probe_status_and_down_touch_only_the_named_probe(self):
        r, calls = self.run_observe("probe-status", PROBE_CONTAINER="speedtest-probe-internal")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertTrue(calls)
        for call in calls:
            self.assertIn("speedtest-probe-internal", call)
            self.assertNotIn("speedtest-vector", call)
        self.log.unlink()
        r, calls = self.run_observe("probe-down", PROBE_CONTAINER="speedtest-probe-public")
        self.assertEqual(calls, ["rm -f speedtest-probe-public"])

    def test_probe_status_shows_diagnostic_fields_and_never_a_legacy_target(self):
        import json
        new = {"level": "INFO", "msg": "probe", "component": "probe", "target": "https://speedtest.example.test",
               "readyz": 0, "readyz_ms": 5001, "outcome": "dns_failure", "stage": "dns", "curl_family": "dns",
               "dns_ms": 5000, "connect_ms": None, "tls_ms": None, "first_byte_ms": 4999, "total_ms": 5001, "cert_days": -1, "disk_free_pct": 40,
               "ttfb_ms": 918273, "padding": "x" * 300}
        legacy = dict(new, target="https://admin:s3cr3t-pw@legacy.example/path?token=tok-9", outcome="ready", readyz=200)
        newline = dict(new, target="https://nl-legacy.example\n", outcome="ready")
        # fake docker prints logs for "logs" calls, one malformed line and one non-JSON line
        (self.dir / "docker").write_text(
            "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$FAKE_DOCKER_LOG\"\n"
            "[ \"$1\" = logs ] && cat \"$FAKE_LOGS\"\nexit 0\n")
        logs = self.dir / "logs.txt"
        logs.write_text("\n".join([json.dumps(legacy), json.dumps(newline), "not json s3cr3t-pw", '{"target": "http://u:s3cr3t-pw@h", "outcome":', json.dumps(dict(new, outcome="newline-canary\n")), json.dumps(new)]) + "\n")
        r, _ = self.run_observe("probe-status", PROBE_CONTAINER="speedtest-probe-public", FAKE_LOGS=str(logs))
        self.assertEqual(r.returncode, 0, r.stderr)
        out = r.stdout + r.stderr
        for needle in ("dns_failure", '"stage"', '"curl_family"', "dns_ms", "5000", "readyz_ms", "first_byte_ms", "4999", "total_ms", "5001"):
            self.assertIn(needle, out)
        for secret in ("s3cr3t", "tok-9", "admin", "legacy.example", "nl-legacy", "/path", "newline-canary"):
            self.assertNotIn(secret, out)
        self.assertNotIn("x" * 50, out)
        self.assertNotIn("ttfb_ms", out)
        self.assertNotIn("918273", out)
        self.assertIn('"target": "hidden"', out)
        self.assertIn('"target": "https://speedtest.example.test"', out)

    def test_probe_status_survives_nested_oversized_and_non_finite_lines(self):
        import json
        good = {"msg": "probe", "target": "https://speedtest.example.test", "outcome": "ready", "readyz": 200,
                "first_byte_ms": 12, "total_ms": 34, "cert_days": -1}
        (self.dir / "docker").write_text(
            "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$FAKE_DOCKER_LOG\"\n"
            "[ \"$1\" = logs ] && cat \"$FAKE_LOGS\"\nexit 0\n")
        logs = self.dir / "logs.txt"
        bad = dict(good, readyz_ms=10 ** 40, dns_ms=float("nan"), connect_ms=1.5)
        logs.write_text("\n".join(["[" * 3000, '{"msg": "probe", "padding": "' + "x" * 5000 + '"}',
                                   json.dumps(bad), '{"msg": "probe", "tls_ms": Infinity}', json.dumps(good)]) + "\n")
        r, _ = self.run_observe("probe-status", PROBE_CONTAINER="speedtest-probe-public", FAKE_LOGS=str(logs))
        self.assertEqual(r.returncode, 0, r.stderr)
        out = r.stdout + r.stderr
        self.assertNotIn("Traceback", out)
        self.assertEqual(out.count('"unparsed"'), 2)
        for bad_field in ("readyz_ms", "dns_ms", "connect_ms", "tls_ms", "NaN", "Infinity", "xxxx"):
            self.assertNotIn(bad_field, out)
        last = out.strip().splitlines()[-1]
        self.assertEqual(json.loads(last), {"target": "https://speedtest.example.test", "readyz": 200, "outcome": "ready",
                                            "first_byte_ms": 12, "total_ms": 34, "cert_days": -1})

    def test_vector_status_and_down_cannot_target_a_probe_container(self):
        for cmd in ("status", "down", "up"):
            r, calls = self.run_observe(cmd, OBSERVE_CONTAINER="speedtest-probe-public")
            self.assertNotEqual(r.returncode, 0, cmd)
            self.assertEqual(calls, [], cmd)

    def test_vector_down_default_is_unchanged(self):
        r, calls = self.run_observe("down")
        self.assertEqual(calls, ["rm -f speedtest-vector"])


if __name__ == "__main__":
    unittest.main()
