"""observe.sh probe: separate public and internal probe containers (JOOST-245 review 3), run against a fake docker."""
import base64
import importlib.util
import json
import os
import pathlib
import re
import subprocess
import tempfile
import unittest
from unittest import mock

ROOT = pathlib.Path(__file__).resolve().parents[2]
SCRIPT = ROOT / "deploy" / "observability" / "observe.sh"
FAKE_DOCKER = """#!/bin/sh
printf '%s\\n' "$*" >> "$FAKE_DOCKER_LOG"
# Ownership reads (observe.sh require_owned_or_absent): the container is "present" only when the test says so.
[ "$1" = ps ] && case "$*" in *"{{.Names}}"*) [ -n "${FAKE_PRESENT:-}" ] && echo "$FAKE_PRESENT" ;; esac
[ "$1" = inspect ] && printf '%s\\n' "${FAKE_INSPECT:-}"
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
        self.key = self.dir / "state" / "speedtest" / "probe-id.key"  # outside the repository, as the default is

    def run_observe(self, *args, **env):
        e = {k: v for k, v in os.environ.items() if not k.startswith(("PROBE_", "OBSERVE_"))}
        e.update({"PATH": f"{self.dir}:{e['PATH']}", "FAKE_DOCKER_LOG": str(self.log), "OBSERVE_PROBE_KEY_FILE": str(self.key)}, **env)
        r = subprocess.run(["bash", str(SCRIPT), *args], capture_output=True, text=True, env=e, timeout=30, cwd=ROOT)
        calls = self.log.read_text().splitlines() if self.log.exists() else []
        self.reads = [c for c in calls if c.startswith("inspect ") or "{{.Names}}" in c]
        return r, [c for c in calls if c not in self.reads]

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

    URL = "https://user:hunter2@speedtest.example.test/secret-base-path"

    def key_text(self):
        return self.key.read_text().strip()

    def test_probe_passes_only_the_opaque_id_no_key_no_user_change_no_mount(self):
        r, calls = self.run_observe("probe", PROBE_URL=self.URL)
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(oct(self.key.stat().st_mode & 0o777), "0o600")
        self.assertEqual(oct(self.key.parent.stat().st_mode & 0o777), "0o700")
        self.assertRegex(self.key_text(), r"^[0-9a-f]{64}$")
        run = calls[1]
        self.assertRegex(run, r"-e PROBE_ID=[0-9a-f]{12} ")
        # The old revision added `--user UID:GID`, a key mount and PROBE_ID_KEY_FILE/PROBE_NAME: none of them may come back.
        for gone in ("--user", "probe-id.key", "PROBE_ID_KEY_FILE", "PROBE_NAME", ":/probe-id", self.key_text()):
            self.assertNotIn(gone, " ".join(calls))
        self.assertEqual(run.count(" -v "), 1)  # only probe.sh itself
        # The existing PROBE_URL is the one argv carrying the URL; the path and the credentials appear nowhere else.
        for text in (r.stdout, r.stderr, *calls):
            self.assertNotIn(self.key_text(), text)
        self.assertEqual(run.count("secret-base-path"), 1)
        self.assertEqual(run.count("hunter2"), 1)

    def test_the_id_is_stable_across_restart_and_a_one_shot_run_and_matches_the_documented_hmac(self):
        import hashlib, hmac
        r1, c1 = self.run_observe("probe", PROBE_URL=self.URL)
        self.log.unlink()
        r2, c2 = self.run_observe("probe", PROBE_URL=self.URL)  # restart
        one = self.run_observe("probe-id", PROBE_URL=self.URL)[0]  # one-shot: the id an operator hands to probe.sh
        pid = re.search(r"-e PROBE_ID=([0-9a-f]{12}) ", c1[1]).group(1)
        self.assertIn(f"-e PROBE_ID={pid} ", c2[1])
        self.assertEqual(one.stdout.strip(), pid)
        fields = ["speedtest-probe-id-v1", "speedtest-probe", "https://speedtest.example.test", "/secret-base-path", "5000", "60", "/"]
        msg = "".join(f"{len(f)}:{f}\n" for f in fields).encode()
        self.assertEqual(hmac.new(bytes.fromhex(self.key_text()), msg, hashlib.sha256).hexdigest()[:12], pid)
        self.assertNotIn("created", r2.stderr)

    def test_host_timeout_and_data_dir_do_not_change_the_id_because_the_container_never_gets_them(self):
        base = self.run_observe("probe-id", PROBE_URL=self.URL)[0].stdout
        other = self.run_observe("probe-id", PROBE_URL=self.URL, PROBE_TIMEOUT="2", PROBE_DATA_DIR="/tmp", PROBE_ID="ffffffffffff")[0].stdout
        self.assertEqual(base, other)

    def test_two_paths_on_one_origin_changed_config_name_and_rotation_give_distinct_ids(self):
        ids = {}
        for label, kw in {"a": dict(PROBE_URL="http://h.example.test/a"), "b": dict(PROBE_URL="http://h.example.test/b"), "root": dict(PROBE_URL="http://h.example.test"),
                          "port": dict(PROBE_URL="http://h.example.test:81/a"), "public": dict(PROBE_URL="http://h.example.test/a", PROBE_CONTAINER="speedtest-probe-public")}.items():
            r = self.run_observe("probe-id", **kw)[0]
            self.assertEqual(r.returncode, 0, r.stderr)
            ids[label] = r.stdout.strip()
        self.assertEqual(len(set(ids.values())), len(ids), ids)
        self.key.unlink()  # rotation: a new key is created and every probe gets a new identity
        rotated = self.run_observe("probe-id", PROBE_URL="http://h.example.test/a")[0]
        self.assertEqual(rotated.returncode, 0, rotated.stderr)
        self.assertNotEqual(rotated.stdout.strip(), ids["a"])

    def test_usage_prints_the_header_only_without_the_set_line(self):
        r, calls = self.run_observe("bogus")
        self.assertNotEqual(r.returncode, 0)
        self.assertIn("observe.sh down", r.stdout)
        self.assertIn("credentials are never printed", r.stdout)
        self.assertNotIn("set -euo", r.stdout)
        self.assertEqual(calls, [])

    def test_an_explicit_key_path_is_stable_when_home_changes(self):
        ids = []
        for name in ("home1", "home2"):
            home = self.dir / name
            home.mkdir()
            r, _ = self.run_observe("probe-id", HOME=str(home), PROBE_URL=self.URL)
            self.assertEqual(r.returncode, 0, r.stderr)
            ids.append(r.stdout.strip())
            self.assertFalse((home / ".local").exists())
        self.assertEqual(ids[0], ids[1])
        self.assertTrue(self.key.is_file())

    def test_the_default_key_lives_under_home_outside_the_repository(self):
        home = self.dir / "home"
        home.mkdir()
        env = {k: v for k, v in os.environ.items() if not k.startswith(("PROBE_", "OBSERVE_", "XDG_"))}
        env.update(PATH=f"{self.dir}:{env['PATH']}", FAKE_DOCKER_LOG=str(self.log), HOME=str(home))
        r = subprocess.run(["bash", str(SCRIPT), "probe-id"], capture_output=True, text=True, env=env, timeout=30, cwd=ROOT)
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertTrue((home / ".local" / "state" / "speedtest" / "probe-id.key").is_file())
        env.pop("HOME")
        r = subprocess.run(["bash", str(SCRIPT), "probe"], capture_output=True, text=True, env=env, timeout=30, cwd=ROOT)
        self.assertNotEqual(r.returncode, 0)
        self.assertFalse(self.log.exists())  # fail closed before any docker action

    def test_a_key_inside_the_repository_is_refused_and_never_created(self):
        for inside in (ROOT / "deploy" / "observability" / "probe-id.key", ROOT / "probe-id.key.test"):
            r, calls = self.run_observe("probe", OBSERVE_PROBE_KEY_FILE=str(inside))
            self.assertNotEqual(r.returncode, 0)
            self.assertEqual(calls, [])
            self.assertFalse(inside.exists(), inside)
            self.assertIn("outside the repository", r.stderr)
        link = self.dir / "link"
        link.symlink_to(ROOT / "deploy")  # a link into the repository does not hide it
        r, calls = self.run_observe("probe", OBSERVE_PROBE_KEY_FILE=str(link / "probe-id.key"))
        self.assertNotEqual(r.returncode, 0)
        self.assertEqual(calls, [])
        self.assertFalse((ROOT / "deploy" / "probe-id.key").exists())

    def test_every_key_or_computation_failure_stops_before_the_running_probe_is_removed(self):
        secret = "SYNTHETIC-NOT-A-KEY-" + "z" * 44
        self.key.parent.mkdir(parents=True, mode=0o700)
        cases = {"short": (secret + "\n", 0o600), "uppercase": ("A" * 64 + "\n", 0o600), "open mode": ("0" * 64 + "\n", 0o644), "two lines": ("0" * 64 + "\n" + "1" * 64 + "\n", 0o600)}
        for label, (text, mode) in cases.items():
            self.key.write_text(text)
            self.key.chmod(mode)
            self.log.unlink(missing_ok=True)
            r, calls = self.run_observe("probe")
            self.assertNotEqual(r.returncode, 0, label)
            self.assertEqual(calls, [], label)
            self.assertNotIn(secret, r.stdout + r.stderr)
            self.assertIn("probe_id:", r.stderr)
        self.key.unlink()
        real = self.dir / "real.key"
        real.write_text("0" * 64 + "\n")
        real.chmod(0o600)
        self.key.symlink_to(real)
        r, calls = self.run_observe("probe")
        self.assertNotEqual(r.returncode, 0)
        self.assertEqual(calls, [])
        self.key.unlink()
        self.key.parent.chmod(0o777)  # a directory anyone can write to could swap the key
        r, calls = self.run_observe("probe")
        self.assertNotEqual(r.returncode, 0)
        self.assertEqual(calls, [])
        self.key.parent.chmod(0o700)
        # No python3 / an unreadable key directory path: an invalid name never reaches the computation either.
        r, calls = self.run_observe("probe", PROBE_CONTAINER="speedtest-probe-other")
        self.assertEqual((r.returncode, calls), (2, []))

    def test_an_unusable_probe_name_for_the_configuration_cannot_start_a_probe(self):
        r, calls = self.run_observe("probe", PROBE_URL="not a url")  # invalid target: still a keyed, stable identity, never a missing one
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertRegex(calls[1], r"-e PROBE_ID=[0-9a-f]{12} ")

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
        # The rejected values are never printed; their field names are, in invalid_fields only (a closed, non-sensitive set).
        for bad_value in ("NaN", "Infinity", "xxxx", "1.5", str(10 ** 40)):
            self.assertNotIn(bad_value, out)
        shown = [json.loads(l) for l in out.splitlines() if l.startswith("{")]
        self.assertEqual([l.get("invalid_fields") for l in shown], [None, None, ["readyz_ms", "dns_ms", "connect_ms"], ["tls_ms"], None])
        for line in shown:
            self.assertFalse({"readyz_ms", "dns_ms", "connect_ms", "tls_ms"} & set(line))
        last = out.strip().splitlines()[-1]
        self.assertEqual(json.loads(last), {"target": "https://speedtest.example.test", "readyz": 200, "outcome": "ready",
                                            "first_byte_ms": 12, "total_ms": 34, "cert_days": -1})

    LEGACY = '|["/bin/sh"]|["/probe.sh","-loop"]|/srv/speedtest/deploy/observability/probe.sh>/probe.sh>false>bind;'
    CANARY = "user:hunter2@raw.example/secret-path"

    def test_a_foreign_or_vector_container_in_a_reserved_slot_survives_probe_and_probe_down(self):
        foreign = {"vector": '|["/usr/local/bin/vector"]|["--config","/etc/vector/vector.yaml"]|/x/vector.yaml>/etc/vector/vector.yaml>false>bind;',
                   "labelled but another command": "speedtest-probe-public" + '|["/usr/local/bin/vector"]|["--config"]|',
                   "wrong mount rw": '|["/bin/sh"]|["/probe.sh","-loop"]|/srv/deploy/observability/probe.sh>/probe.sh>true>bind;',
                   "extra mount": self.LEGACY + "/etc>/etc>false>bind;",
                   "another owner label": "someone-else" + self.LEGACY,
                   "unreadable": ""}
        for name in ("speedtest-probe", "speedtest-probe-public", "speedtest-probe-internal"):
            for label, inspect in foreign.items():
                for cmd in ("probe", "probe-down"):
                    self.log.unlink(missing_ok=True)
                    r, calls = self.run_observe(cmd, PROBE_CONTAINER=name, FAKE_PRESENT=name, FAKE_INSPECT=inspect + self.CANARY)
                    ctx = (name, label, cmd)
                    self.assertNotEqual(r.returncode, 0, ctx)
                    self.assertEqual(calls, [], ctx)  # no `rm`, no `run`
                    self.assertIn("refusing to remove", r.stderr, ctx)
                    self.assertNotIn("hunter2", r.stdout + r.stderr)
                    self.assertTrue(self.reads and not any(("Env" in c or "{{json .Config}}" in c) for c in self.reads), self.reads)

    def test_an_owned_probe_and_the_legacy_default_probe_are_still_replaced_and_new_ones_are_marked(self):
        for name, label in (("speedtest-probe", ""), ("speedtest-probe", "speedtest-probe"), ("speedtest-probe-public", "speedtest-probe-public"), ("speedtest-probe-internal", "speedtest-probe-internal")):
            self.log.unlink(missing_ok=True)
            r, calls = self.run_observe("probe", PROBE_CONTAINER=name, FAKE_PRESENT=name, FAKE_INSPECT=label + self.LEGACY)
            self.assertEqual(r.returncode, 0, (name, label, r.stderr))
            self.assertEqual(calls[0], f"rm -f {name}")
            self.assertIn(f"--label io.joos.speedtest.probe={name} ", calls[1])
            self.log.unlink()
            r, calls = self.run_observe("probe-down", PROBE_CONTAINER=name, FAKE_PRESENT=name, FAKE_INSPECT=label + self.LEGACY)
            self.assertEqual((r.returncode, calls), (0, [f"rm -f {name}"]), (name, label))
        # A legacy container without a label is only the default slot's: the public/internal slots never existed before the label.
        self.log.unlink(missing_ok=True)
        r, calls = self.run_observe("probe-down", PROBE_CONTAINER="speedtest-probe-public", FAKE_PRESENT="speedtest-probe-public", FAKE_INSPECT=self.LEGACY)
        self.assertNotEqual(r.returncode, 0)
        self.assertEqual(calls, [])

    DATA = "speedtest_data>/var/lib/speedtest>true>volume;"  # the data volume of the existing development default probe (Docker image VOLUME)

    def test_the_legacy_default_probe_with_its_data_volume_is_replaced_in_either_mount_order(self):
        bind = "/srv/speedtest/deploy/observability/probe.sh>/probe.sh>false>bind;"
        for order, mounts in (("bind first", bind + self.DATA), ("volume first", self.DATA + bind)):
            for cmd, want in (("probe", "rm -f speedtest-probe"), ("probe-down", "rm -f speedtest-probe")):
                self.log.unlink(missing_ok=True)
                r, calls = self.run_observe(cmd, FAKE_PRESENT="speedtest-probe", FAKE_INSPECT='|["/bin/sh"]|["/probe.sh","-loop"]|' + mounts)
                self.assertEqual(r.returncode, 0, (order, cmd, r.stderr))
                self.assertEqual(calls[0], want, (order, cmd))

    def test_a_labelled_probe_holding_the_image_data_volume_is_replaced_and_removed_in_every_slot_and_order(self):
        # deploy/docker/Dockerfile declares VOLUME /var/lib/speedtest, so a probe this script started carries that volume too.
        bind = "/srv/speedtest/deploy/observability/probe.sh>/probe.sh>false>bind;"
        ok = '|["/bin/sh"]|["/probe.sh","-loop"]|'
        for name in ("speedtest-probe", "speedtest-probe-public", "speedtest-probe-internal"):
            for order, mounts in (("bind first", bind + self.DATA), ("volume first", self.DATA + bind), ("bind only", bind)):
                for cmd in ("probe", "probe-down", "probe"):  # the second probe is the restart of the container the first one created
                    self.log.unlink(missing_ok=True)
                    r, calls = self.run_observe(cmd, PROBE_CONTAINER=name, FAKE_PRESENT=name, FAKE_INSPECT=name + ok + mounts)
                    self.assertEqual(r.returncode, 0, (name, order, cmd, r.stderr))
                    self.assertEqual(calls[0], f"rm -f {name}", (name, order, cmd))
                    self.assertNotIn("hunter2", r.stdout + r.stderr)

    def test_nothing_else_with_a_data_volume_is_touched(self):
        bind = "/srv/speedtest/deploy/observability/probe.sh>/probe.sh>false>bind;"
        ok = '|["/bin/sh"]|["/probe.sh","-loop"]|'
        cases = {
            "third mount": ("speedtest-probe", ok + bind + self.DATA + "/etc>/etc>false>bind;"),
            "third mount first": ("speedtest-probe", ok + "/etc>/etc>false>bind;" + bind + self.DATA),
            "extra mount before the bind": ("speedtest-probe", ok + "/etc>/etc>false>bind;" + bind),
            "extra mount before the labelled bind": ("speedtest-probe-public", "speedtest-probe-public" + ok + "/etc>/etc>false>bind;" + bind),
            "volume read-only": ("speedtest-probe", ok + bind + "v>/var/lib/speedtest>false>volume;"),
            "volume elsewhere": ("speedtest-probe", ok + bind + "v>/data>true>volume;"),
            "a bind instead of a volume": ("speedtest-probe", ok + bind + "/h>/var/lib/speedtest>true>bind;"),
            "two volumes no bind": ("speedtest-probe", ok + self.DATA + "w>/var/lib/speedtest>true>volume;"),
            "volume only": ("speedtest-probe", ok + self.DATA),
            "probe.sh bind is writable": ("speedtest-probe", ok + "/s/deploy/observability/probe.sh>/probe.sh>true>bind;" + self.DATA),
            "wrong entrypoint": ("speedtest-probe", '|["/bin/bash"]|["/probe.sh","-loop"]|' + bind + self.DATA),
            "wrong cmd": ("speedtest-probe", '|["/bin/sh"]|["/probe.sh","-once"]|' + bind + self.DATA),
            "foreign label": ("speedtest-probe", "someone-else" + ok + bind + self.DATA),
            "vector label": ("speedtest-probe", "vector" + ok + bind + self.DATA),
            "labelled public with a third mount": ("speedtest-probe-public", "speedtest-probe-public" + ok + bind + self.DATA + "/etc>/etc>false>bind;"),
            "labelled internal with a third mount first": ("speedtest-probe-internal", "speedtest-probe-internal" + ok + "/etc>/etc>false>bind;" + bind + self.DATA),
            "labelled default with a read-only volume": ("speedtest-probe", "speedtest-probe" + ok + bind + "v>/var/lib/speedtest>false>volume;"),
            "labelled public with a bind instead of a volume": ("speedtest-probe-public", "speedtest-probe-public" + ok + bind + "/h>/var/lib/speedtest>true>bind;"),
            "labelled internal with the volume elsewhere": ("speedtest-probe-internal", "speedtest-probe-internal" + ok + bind + "v>/data>true>volume;"),
            "labelled internal volume only": ("speedtest-probe-internal", "speedtest-probe-internal" + ok + self.DATA),
            "labelled public another slot's label": ("speedtest-probe-public", "speedtest-probe-internal" + ok + bind + self.DATA),
            "labelled public wrong cmd": ("speedtest-probe-public", "speedtest-probe-public" + '|["/bin/sh"]|["/probe.sh","-once"]|' + bind + self.DATA),
            "labelled internal wrong entrypoint": ("speedtest-probe-internal", "speedtest-probe-internal" + '|["/bin/bash"]|["/probe.sh","-loop"]|' + bind + self.DATA),
            "labelled vector with a volume": ("speedtest-probe-public", "speedtest-probe-public" + '|["/usr/local/bin/vector"]|["--config"]|' + bind + self.DATA),
            "unlabelled public slot": ("speedtest-probe-public", ok + bind + self.DATA),
            "unlabelled internal slot": ("speedtest-probe-internal", ok + bind + self.DATA),
        }
        for label, (name, inspect) in cases.items():
            for cmd in ("probe", "probe-down"):
                self.log.unlink(missing_ok=True)
                r, calls = self.run_observe(cmd, PROBE_CONTAINER=name, FAKE_PRESENT=name, FAKE_INSPECT=inspect + self.CANARY)
                self.assertNotEqual(r.returncode, 0, (label, cmd))
                self.assertEqual(calls, [], (label, cmd))
                self.assertIn("refusing to remove", r.stderr, (label, cmd))
                self.assertNotIn("hunter2", r.stdout + r.stderr)

    def test_vector_status_and_down_cannot_target_a_probe_container(self):
        for cmd in ("status", "down", "up"):
            r, calls = self.run_observe(cmd, OBSERVE_CONTAINER="speedtest-probe-public")
            self.assertNotEqual(r.returncode, 0, cmd)
            self.assertEqual(calls, [], cmd)

    def test_vector_down_default_is_unchanged(self):
        r, calls = self.run_observe("down")
        self.assertEqual(calls, ["rm -f speedtest-vector"])

class ProbeStatusValidationTests(unittest.TestCase):
    """probe-status must validate bounded integers and closed enums, not just a safe-string shape (JOOST-245 review)."""
    GOOD = {"time": "2026-12-28T00:30:20Z", "level": "INFO", "msg": "probe", "component": "probe", "target": "https://speedtest.example.test",
            "readyz": 200, "readyz_ms": 12, "cert_days": 80, "cert_status": "observed", "disk_free_pct": 40, "outcome": "ready", "stage": "response",
            "curl_family": "none", "dns_ms": 1, "connect_ms": 2, "tls_ms": 3, "first_byte_ms": 11, "total_ms": 12, "probe_id": "a1b2c3d4e5f6"}

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.dir = pathlib.Path(tmp.name)
        self.log = self.dir / "docker.log"
        (self.dir / "docker").write_text("#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$FAKE_DOCKER_LOG\"\n[ \"$1\" = logs ] && cat \"$FAKE_LOGS\"\nexit 0\n")
        (self.dir / "docker").chmod(0o755)

    def status(self, *records):
        logs = self.dir / "logs.txt"
        logs.write_text("".join(json.dumps(r) + "\n" for r in records))
        e = {k: v for k, v in os.environ.items() if not k.startswith(("PROBE_", "OBSERVE_"))}
        e.update({"PATH": f"{self.dir}:{e['PATH']}", "FAKE_DOCKER_LOG": str(self.log), "FAKE_LOGS": str(logs)})
        r = subprocess.run(["bash", str(SCRIPT), "probe-status"], capture_output=True, text=True, env=e, timeout=30)
        self.assertEqual(r.returncode, 0, r.stderr)
        return [json.loads(line) for line in r.stdout.splitlines() if line.startswith("{")], r.stdout

    def test_invalid_types_and_enums_cannot_be_mistaken_for_a_valid_line(self):
        bad = dict(self.GOOD, readyz="200", total_ms="abc", outcome="made_up")
        (out,), text = self.status(bad)
        for shown in ('"200"', "abc", "made_up"):
            self.assertNotIn(shown, text)
        for key in ("readyz", "total_ms", "outcome"):
            self.assertNotIn(key, {k: v for k, v in out.items() if k != "invalid_fields"})
        self.assertEqual(out["invalid_fields"], ["readyz", "outcome", "total_ms"])
        # the fields that were valid are still shown
        self.assertEqual((out["readyz_ms"], out["stage"], out["probe_id"]), (12, "response", "a1b2c3d4e5f6"))

    def test_a_valid_line_and_explicit_unavailable_values_are_unchanged(self):
        unavailable = dict(self.GOOD, readyz=0, readyz_ms=0, outcome="dns_failure", stage="dns", curl_family="dns", cert_days=-1,
                           cert_status="not_applicable", dns_ms=None, connect_ms=None, tls_ms=None, first_byte_ms=None, total_ms=None, probe_id=None)
        (valid, unavail), _ = self.status(self.GOOD, unavailable)
        expected = {k: v for k, v in self.GOOD.items() if k not in ("level", "msg", "component")}
        self.assertEqual(valid, expected)
        self.assertNotIn("invalid_fields", valid)
        self.assertNotIn("invalid_fields", unavail)
        for key in ("dns_ms", "connect_ms", "tls_ms", "first_byte_ms", "total_ms", "probe_id"):
            self.assertIn(key, unavail)
            self.assertIsNone(unavail[key])

    def test_numeric_fields_are_bounded_integers(self):
        cases = {"readyz": ["200", True, 99, 600, -1, 200.0, 10 ** 20], "readyz_ms": ["12", None, -1, True, 1.5, 10 ** 9],
                 "dns_ms": ["1", -1, True, 2.5, 10 ** 9], "connect_ms": ["1", -2], "tls_ms": ["x"], "first_byte_ms": [False], "total_ms": ["abc", -1, 10 ** 9],
                 "cert_days": ["30", None, True, 10 ** 9, -10 ** 9], "disk_free_pct": ["40", -2, 101, None, True]}
        for key, values in cases.items():
            for value in values:
                (out,), text = self.status(dict(self.GOOD, **{key: value}))
                self.assertEqual(out.get("invalid_fields"), [key], (key, value, text))
                self.assertNotIn(key, {k: v for k, v in out.items() if k != "invalid_fields"}, (key, value))

    def test_closed_enums_accept_every_value_the_probe_can_emit_and_nothing_else(self):
        probe = (ROOT / "deploy" / "observability" / "probe.sh").read_text()
        emitted = {"outcome": set(re.findall(r"\bOUTCOME=([a-z_]+)", probe)),
                   "stage": set(re.findall(r"\b(?:P?STAGE)=([a-z_]+)", probe)),
                   "curl_family": set(re.findall(r"\bFAMILY=([a-z_]+)", probe)),
                   "cert_status": set(re.findall(r"\b(?:CSTAT)=([a-z_]+)", probe))}
        self.assertEqual(emitted["outcome"], {"ready", "unready", "http_other", "dns_failure", "dns_timeout", "connect_failed", "connect_timeout", "post_connect_timeout",
                                              "tls_failure", "response_timeout", "transfer_timeout", "invalid_target", "unknown"})
        self.assertEqual(emitted["stage"], {"dns", "connect", "post_connect", "tls", "first_byte", "response", "unknown"})
        self.assertEqual(emitted["curl_family"], {"none", "url", "dns", "connect", "tls", "timeout", "transfer", "other"})
        self.assertEqual(emitted["cert_status"], {"not_applicable", "observed", "not_verifiable", "unavailable"})
        for key, values in emitted.items():
            lines, _ = self.status(*(dict(self.GOOD, **{key: v}) for v in sorted(values)))
            self.assertEqual([l.get(key) for l in lines], sorted(values), key)
            self.assertFalse([l for l in lines if "invalid_fields" in l], key)
            for bad in ("made_up", "READY", "ready ", "", None, 5, ["ready"], "a" * 41):
                (out,), _ = self.status(dict(self.GOOD, **{key: bad}))
                self.assertEqual(out.get("invalid_fields"), [key], (key, bad))

    def test_time_and_probe_id_shapes(self):
        for key, bad in (("time", "yesterday"), ("time", "2026-12-28T00:30:20Z\n"), ("time", 5), ("probe_id", "A1B2C3D4E5F6"), ("probe_id", "a1b2c3d4e5f"), ("probe_id", "https://h/secret"), ("probe_id", 12)):
            (out,), _ = self.status(dict(self.GOOD, **{key: bad}))
            self.assertEqual(out.get("invalid_fields"), [key], (key, bad))

class CutoverGuideAcceptanceTests(unittest.TestCase):
    """JOOST-245 review: after replacing a probe, a sanitized `invalid_target` line is not proof of monitoring (a URL that worked before can be
    rejected, e.g. '@' in its path, and the probe-target-invalid alert may not be installed yet). Real probe.sh (stub curl, no network) feeds probe-status."""
    ROOT_PROBE = ROOT / "deploy" / "observability" / "probe.sh"
    DOC = (ROOT / "docs" / "observability.md").read_text()

    def produce(self, url, curl_out, rc):
        with tempfile.TemporaryDirectory() as tmp:
            bin_dir = pathlib.Path(tmp, "bin")
            bin_dir.mkdir()
            (bin_dir / "curl").write_text(f"#!/bin/sh\nprintf '%s' '{curl_out}'\nexit {rc}\n")
            (bin_dir / "curl").chmod(0o755)
            env = {"PATH": f"{bin_dir}:{os.environ['PATH']}", "PROBE_URL": url, "PROBE_DATA_DIR": tmp, "PROBE_ID": "0123456789ab"}  # the id observe.sh computes on the host
            r = subprocess.run(["sh", str(self.ROOT_PROBE)], capture_output=True, text=True, env=env, timeout=30)
        self.assertEqual(r.returncode, 0, r.stderr)
        return json.loads(r.stdout)

    def probe_status(self, records):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        d = pathlib.Path(tmp.name)
        (d / "docker").write_text("#!/bin/sh\n[ \"$1\" = logs ] && cat \"$FAKE_LOGS\"\nexit 0\n")
        (d / "docker").chmod(0o755)
        (d / "logs.txt").write_text("".join(json.dumps(r) + "\n" for r in records))
        e = {k: v for k, v in os.environ.items() if not k.startswith(("PROBE_", "OBSERVE_"))}
        e.update({"PATH": f"{d}:{e['PATH']}", "FAKE_LOGS": str(d / "logs.txt")})
        r = subprocess.run(["bash", str(SCRIPT), "probe-status"], capture_output=True, text=True, env=e, timeout=30)
        self.assertEqual(r.returncode, 0, r.stderr)
        return [json.loads(l) for l in r.stdout.splitlines() if l.startswith("{")]

    @staticmethod
    def valid_observed_result(line):
        """The guide's acceptance rule for one printed probe-status line."""
        return (re.fullmatch(r"https?://[^/\s]+", line.get("target", "")) is not None and line.get("outcome") not in (None, "invalid_target")
                and re.fullmatch(r"[0-9a-f]{12}", line.get("probe_id") or "") is not None and "invalid_fields" not in line and "unparsed" not in line)

    def test_only_a_valid_observed_result_lets_the_cutover_continue(self):
        ok_wire = "200|0.001000|0.002000|0.000000|0.003000|0.004000|1"
        records = {
            "ready": self.produce("http://speedtest.example.test:18090", ok_wire, 0),
            "observed failure still proves monitoring": self.produce("http://speedtest.example.test:18090", "", 7),
            "formerly working url with @ in its path": self.produce("https://speedtest.example.test/app@v2", ok_wire, 0),
            "unusable url": self.produce("not a url", "", 0),
        }
        shown = dict(zip(records, self.probe_status(list(records.values()))))
        self.assertEqual({k: self.valid_observed_result(v) for k, v in shown.items()},
                         {"ready": True, "observed failure still proves monitoring": True,
                          "formerly working url with @ in its path": False, "unusable url": False})
        self.assertEqual((shown["formerly working url with @ in its path"]["target"], shown["formerly working url with @ in its path"]["outcome"]), ("invalid", "invalid_target"))
        self.assertTrue(self.valid_observed_result(shown["observed failure still proves monitoring"]))
        self.assertEqual(shown["observed failure still proves monitoring"]["outcome"], "connect_failed")

    def test_the_guide_requires_it_for_every_active_probe_and_stops_on_a_sanitized_invalid_row(self):
        i = self.DOC.index("**Rollout order.**")
        step2 = self.DOC[self.DOC.index("(2) Run", i):self.DOC.index("(3) Only then", i)]
        for needle in ("fresh valid observed result", "every active named probe", "`probe_id`", "`invalid_fields`", "`outcome` is not `invalid_target`",
                       "stop-and-fix", "`probe-target-invalid`", "not guaranteed", "coverage"):
            self.assertIn(needle, step2, needle)
        self.assertNotIn("is a safe label or `invalid`", step2)
        self.assertNotRegex(step2, r"(?i)acceptable|sufficient proof")
        self.assertIn("A sanitized `invalid` row is not accepted", step2)



class ProbeKeyCreationTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.d = pathlib.Path(tmp.name) / "state"
        self.key = str(self.d / "probe-id.key")
        spec = importlib.util.spec_from_file_location("probe_id", ROOT / "deploy" / "observability" / "probe_id.py")
        self.m = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(self.m)
        self.m.check_location(self.key, str(ROOT))

    def leftovers(self):
        return sorted(p.name for p in self.d.iterdir())

    def test_two_concurrent_first_callers_share_one_valid_key(self):
        import threading
        barrier = threading.Barrier(2)
        real_link = os.link
        results = []

        def racing_link(src, dst):
            barrier.wait(timeout=10)  # both temporaries are complete before either publishes
            return real_link(src, dst)

        def caller():
            results.append(self.m.create_key(self.key))

        with mock.patch.object(self.m.os, "link", racing_link):
            threads = [threading.Thread(target=caller) for _ in range(2)]
            [t.start() for t in threads]
            [t.join(15) for t in threads]
        self.assertEqual(sorted(results), [False, True])  # exactly one created it
        self.assertEqual(self.leftovers(), ["probe-id.key"])
        k = self.m.read_key(self.key)
        self.assertEqual(len(k), 32)
        self.assertEqual(self.m.read_key(self.key), k)  # both callers derive the same id

    def test_a_restrictive_umask_still_creates_a_usable_0600_key(self):
        old = os.umask(0o277)  # would mask the open() mode 0600 down to 0400
        try:
            self.assertTrue(self.m.create_key(self.key))
            self.assertEqual(os.stat(self.key).st_mode & 0o777, 0o600)
            k = self.m.read_key(self.key)
            self.assertFalse(self.m.create_key(self.key))
            self.assertEqual(self.m.read_key(self.key), k)  # same id on the second call
        finally:
            os.umask(old)

    def test_a_failed_write_leaves_no_final_key_and_no_temporary(self):
        with mock.patch.object(self.m.os, "fsync", side_effect=OSError(28, "no space")):
            with self.assertRaises(OSError):
                self.m.create_key(self.key)
        self.assertEqual(self.leftovers(), [])

    def test_an_existing_malformed_key_is_never_overwritten(self):
        pathlib.Path(self.key).write_text("junk\n")
        os.chmod(self.key, 0o600)
        self.assertFalse(self.m.create_key(self.key))
        self.assertEqual(pathlib.Path(self.key).read_text(), "junk\n")
        self.assertEqual(self.leftovers(), ["probe-id.key"])
        with self.assertRaises(self.m.Refused):
            self.m.read_key(self.key)

    def test_the_documented_one_shot_run_unsets_the_variables_the_hash_assumes_are_default(self):
        doc = (ROOT / "docs" / "observability.md").read_text()
        self.assertIn("env -u PROBE_TIMEOUT -u PROBE_DATA_DIR PROBE_ID=$(deploy/observability/observe.sh probe-id) sh deploy/observability/probe.sh", doc)
        self.assertIn("two different executed configurations would share one `probe_id`", doc)

    def test_a_fifo_at_the_key_path_is_refused_without_blocking(self):
        os.mkfifo(self.key, 0o600)
        # A child process with a hard timeout: a regression blocks in open() and must not hang the test runner.
        code = ("import importlib.util,sys\n"
                "s=importlib.util.spec_from_file_location('p',sys.argv[1]);m=importlib.util.module_from_spec(s);s.loader.exec_module(m)\n"
                "try: m.read_key(sys.argv[2])\n"
                "except m.Refused: sys.exit(3)\n")
        try:
            r = subprocess.run(["python3", "-I", "-c", code, str(ROOT / "deploy" / "observability" / "probe_id.py"), self.key], timeout=10, capture_output=True)
        except subprocess.TimeoutExpired:
            self.fail("read_key blocked on a FIFO")
        self.assertEqual(r.returncode, 3, r.stderr)


class CheckProbeRowsTests(unittest.TestCase):
    """Cutover: a fresh OpenObserve row is required for EACH active (target, probe_id), not one row globally (JOOST-245)."""
    CHECK = ROOT / "deploy" / "observability" / "check_probe_rows.py"
    PUBLIC = ("https://speedtest.example.test", "a1b2c3d4e5f6")
    INTERNAL = ("http://127.0.0.1:18090", "0123456789ab")

    def run_check(self, hits, *expect, status=200, extra_env=None):
        import http.server
        import threading
        seen = []

        class H(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                seen.append((self.path, self.headers.get("Authorization"), self.rfile.read(int(self.headers["Content-Length"]))))
                self.send_response(status)
                self.end_headers()
                self.wfile.write(json.dumps({"hits": hits}).encode())

            def log_message(self, *a):
                pass

        srv = http.server.HTTPServer(("127.0.0.1", 0), H)
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        self.addCleanup(srv.server_close)
        self.addCleanup(srv.shutdown)
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        env_file = pathlib.Path(tmp.name, "vector.env")
        env_file.write_text(f"OPENOBSERVE_URL=http://127.0.0.1:{srv.server_port}\nOPENOBSERVE_ORG=default\nOPENOBSERVE_USER=ingest\nOPENOBSERVE_PASSWORD=pw-canary-9\n")
        env_file.chmod(0o600)
        argv = ["python3", "-I", str(self.CHECK), "--env-file", str(env_file)]
        for target, pid in expect:
            argv += ["--expect", f"{target}={pid}"]
        r = subprocess.run(argv, capture_output=True, text=True, timeout=30, env={"PATH": os.environ["PATH"], **(extra_env or {})})
        self.assertNotIn("pw-canary-9", r.stdout + r.stderr + " ".join(argv))
        return r, seen

    def rows(self, *pairs):
        return [{"target": t, "probe_id": p, "n": 3} for t, p in pairs]

    def test_every_active_probe_needs_its_own_fresh_row(self):
        both = self.run_check(self.rows(self.PUBLIC, self.INTERNAL), self.PUBLIC, self.INTERNAL)[0]
        self.assertEqual((both.returncode, both.stdout.count("ok "), "MISSING" in both.stdout), (0, 2, False), both.stderr)

    def test_one_missing_probe_blocks_even_though_the_stream_has_fresh_rows(self):
        r, seen = self.run_check(self.rows(self.PUBLIC), self.PUBLIC, self.INTERNAL)
        self.assertEqual(r.returncode, 1)
        self.assertIn("ok https://speedtest.example.test probe_id=a1b2c3d4e5f6", r.stdout)
        self.assertIn("MISSING http://127.0.0.1:18090 probe_id=0123456789ab", r.stdout)
        # The same target with another probe_id (a changed configuration) or the same id on another target does not stand in for it.
        r, _ = self.run_check(self.rows((self.INTERNAL[0], "ffffffffffff"), (self.PUBLIC[0], self.INTERNAL[1])), self.INTERNAL)
        self.assertEqual((r.returncode, "MISSING" in r.stdout), (1, True))
        # Bounded and read-only: one search of the probe stream, a limited window and group count, credentials only in the header.
        path, auth, body = seen[0]
        self.assertTrue(path.startswith("/api/default/_search"))
        self.assertTrue(auth.startswith("Basic "))
        q = json.loads(body)["query"]
        self.assertIn("LIMIT 100", q["sql"])
        self.assertEqual(q["end_time"] - q["start_time"], 5 * 60 * 1_000_000)

    def test_an_unreachable_or_failing_openobserve_blocks_and_bad_input_is_refused_early(self):
        r, _ = self.run_check([], self.PUBLIC, status=500)
        self.assertNotEqual(r.returncode, 0)
        self.assertNotIn("ok ", r.stdout)
        for bad in (("https://u:p@h.example=a1b2c3d4e5f6",), ("https://h.example=A1B2C3D4E5F6",), ("https://h.example/path=a1b2c3d4e5f6",), ()):
            argv = ["python3", "-I", str(self.CHECK), "--env-file", "/nonexistent"] + [x for b in bad for x in ("--expect", b)]
            self.assertEqual(subprocess.run(argv, capture_output=True, text=True, timeout=30).returncode, 2, bad)

    def _serve(self, handler):
        import http.server
        import threading
        srv = http.server.HTTPServer(("127.0.0.1", 0), handler)
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        self.addCleanup(srv.server_close)
        self.addCleanup(srv.shutdown)
        return srv

    def _env_file(self, text):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        f = pathlib.Path(tmp.name, "vector.env")
        f.write_text(text)
        f.chmod(0o600)
        return f

    def test_a_redirect_is_refused_and_the_credential_never_reaches_the_other_origin(self):
        import http.server
        second = []

        class Target(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                second.append(self.headers.get("Authorization"))
                self.send_response(200)
                self.end_headers()
                self.wfile.write(b'{"hits": []}')
            do_GET = do_POST

            def log_message(self, *a):
                pass

        dest = self._serve(Target)

        class Redirect(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                self.rfile.read(int(self.headers["Content-Length"]))
                self.send_response(302)
                self.send_header("Location", f"http://127.0.0.1:{dest.server_port}/api/default/_search")
                self.end_headers()

            def log_message(self, *a):
                pass

        first = self._serve(Redirect)
        env_file = self._env_file(f"OPENOBSERVE_URL=http://127.0.0.1:{first.server_port}\nOPENOBSERVE_ORG=default\nOPENOBSERVE_USER=ingest\nOPENOBSERVE_PASSWORD=pw-canary-9\n")
        r = subprocess.run(["python3", "-I", str(self.CHECK), "--env-file", str(env_file), "--expect", "%s=%s" % self.PUBLIC],
                           capture_output=True, text=True, timeout=30, env={"PATH": os.environ["PATH"]})
        self.assertNotEqual(r.returncode, 0)
        self.assertEqual(second, [])
        out = r.stdout + r.stderr
        for secret in ("pw-canary-9", "ingest", "Basic", base64.b64encode(b"ingest:pw-canary-9").decode()):
            self.assertNotIn(secret, out)

    def test_an_inherited_http_proxy_never_receives_the_request_or_credential(self):
        import http.server
        proxied = []

        class Proxy(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                proxied.append((self.path, self.headers.get("Authorization")))
                self.rfile.read(int(self.headers.get("Content-Length") or 0))
                self.send_response(200)
                self.end_headers()
                self.wfile.write(b'{"hits": []}')
            do_GET = do_POST

            def log_message(self, *a):
                pass

        proxy = self._serve(Proxy)
        origin_seen = []

        class Origin(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                origin_seen.append((self.path, self.headers.get("Authorization"), self.rfile.read(int(self.headers["Content-Length"]))))
                self.send_response(200)
                self.end_headers()
                self.wfile.write(json.dumps({"hits": self.server.hits}).encode())

            def log_message(self, *a):
                pass

        origin = self._serve(Origin)
        origin.hits = self.rows(self.PUBLIC)
        env_file = self._env_file(f"OPENOBSERVE_URL=http://127.0.0.1:{origin.server_port}\nOPENOBSERVE_ORG=default\nOPENOBSERVE_USER=ingest\nOPENOBSERVE_PASSWORD=pw-canary-9\n")
        proxy_url = f"http://127.0.0.1:{proxy.server_port}"
        r = subprocess.run(["python3", "-I", str(self.CHECK), "--env-file", str(env_file), "--expect", "%s=%s" % self.PUBLIC],
                           capture_output=True, text=True, timeout=30,
                           env={"PATH": os.environ["PATH"], "HTTP_PROXY": proxy_url, "http_proxy": proxy_url, "NO_PROXY": "", "no_proxy": ""})
        self.assertEqual(proxied, [])
        self.assertEqual(len(origin_seen), 1)
        self.assertTrue(origin_seen[0][0].startswith("/api/default/_search"))
        self.assertEqual((r.returncode, r.stdout.count("ok "), "MISSING" in r.stdout), (0, 1, False), r.stderr)
        out = r.stdout + r.stderr
        for secret in ("pw-canary-9", "Basic", base64.b64encode(b"ingest:pw-canary-9").decode()):
            self.assertNotIn(secret, out)

    def test_an_unsafe_openobserve_url_is_refused_before_any_request(self):
        for url in ("ftp://127.0.0.1:1", "http://u:p@127.0.0.1:1", "http://127.0.0.1:1/x", "http://127.0.0.1:1?a=b", "http://127.0.0.1:1#f", "http://"):
            env_file = self._env_file(f"OPENOBSERVE_URL={url}\nOPENOBSERVE_ORG=default\nOPENOBSERVE_USER=ingest\nOPENOBSERVE_PASSWORD=pw-canary-9\n")
            r = subprocess.run(["python3", "-I", str(self.CHECK), "--env-file", str(env_file), "--expect", "%s=%s" % self.PUBLIC],
                               capture_output=True, text=True, timeout=30, env={"PATH": os.environ["PATH"]})
            self.assertEqual(r.returncode, 2, url)
            self.assertNotIn("pw-canary-9", r.stdout + r.stderr)

    def test_only_the_env_file_chooses_the_endpoint_and_credentials(self):
        r, seen = self.run_check(self.rows(self.PUBLIC), self.PUBLIC, extra_env={
            "OPENOBSERVE_URL": "http://127.0.0.1:1", "OPENOBSERVE_ORG": "ambient-org",
            "OPENOBSERVE_USER": "ambient-user", "OPENOBSERVE_PASSWORD": "ambient-pw-canary"})
        self.assertEqual(r.returncode, 0, r.stderr)
        path, auth, _ = seen[0]
        self.assertTrue(path.startswith("/api/default/_search"))
        self.assertEqual(auth, "Basic " + base64.b64encode(b"ingest:pw-canary-9").decode())
        self.assertNotIn("ambient", r.stdout + r.stderr)

    def test_more_than_a_hundred_old_probe_ids_cannot_crowd_out_an_active_pair(self):
        r, seen = self.run_check(self.rows(self.PUBLIC), self.PUBLIC, self.INTERNAL)
        sql = json.loads(seen[0][2])["query"]["sql"]
        self.assertIn("LIMIT 100", sql)
        for target, pid in (self.PUBLIC, self.INTERNAL):
            self.assertIn(f"target = '{target}' AND probe_id = '{pid}'", sql)
        # A fake store holding 150 old ids for the target answers only to the filtered query.
        old = [{"target": self.PUBLIC[0], "probe_id": "%012x" % i, "n": 1} for i in range(150)]
        flat = self.run_check(old[:100], self.PUBLIC)[0]
        self.assertEqual(flat.returncode, 1)
        self.assertEqual(self.run_check(self.rows(self.PUBLIC), self.PUBLIC)[0].returncode, 0)

    def test_a_malformed_reply_fails_closed(self):
        for hits in ("nope", None, {"a": 1}):
            r, _ = self.run_check(hits, self.PUBLIC)
            self.assertNotEqual(r.returncode, 0)
            self.assertNotIn("ok ", r.stdout)
        r, _ = self.run_check(["x", 3, None], self.PUBLIC)
        self.assertEqual((r.returncode, "MISSING" in r.stdout), (1, True))

    def test_the_sql_selects_only_probe_component_rows_and_a_wrong_component_never_satisfies_it(self):
        import http.server
        store = [
            {"component": "other", "msg": "probe", "target": self.PUBLIC[0], "probe_id": self.PUBLIC[1]},
            {"component": "probe", "msg": "probe", "target": self.INTERNAL[0], "probe_id": self.INTERNAL[1]},
        ]

        class Executing(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                sql = json.loads(self.rfile.read(int(self.headers["Content-Length"])))["query"]["sql"]
                where = sql.split(" WHERE ", 1)[1].split(" GROUP BY ", 1)[0]
                expr = where.replace(" IS NOT NULL", " is not None").replace(" = ", " == ").replace(" AND ", " and ").replace(" OR ", " or ")
                hits = [{"target": r["target"], "probe_id": r["probe_id"], "n": 1} for r in store if eval(expr, {"__builtins__": {}}, dict(r))]
                self.send_response(200)
                self.end_headers()
                self.wfile.write(json.dumps({"hits": hits}).encode())

            def log_message(self, *a):
                pass

        srv = self._serve(Executing)
        env_file = self._env_file(f"OPENOBSERVE_URL=http://127.0.0.1:{srv.server_port}\nOPENOBSERVE_ORG=default\nOPENOBSERVE_USER=ingest\nOPENOBSERVE_PASSWORD=pw-canary-9\n")

        def run(*pairs):
            argv = ["python3", "-I", str(self.CHECK), "--env-file", str(env_file)] + [a for t, p in pairs for a in ("--expect", f"{t}={p}")]
            return subprocess.run(argv, capture_output=True, text=True, timeout=30, env={"PATH": os.environ["PATH"]})

        self.assertIn("component = 'probe' AND msg = 'probe'", self.CHECK.read_text())
        wrong = run(self.PUBLIC)
        self.assertEqual((wrong.returncode, "MISSING" in wrong.stdout), (1, True), wrong.stdout + wrong.stderr)
        right = run(self.INTERNAL)
        self.assertEqual((right.returncode, "ok " in right.stdout), (0, True), right.stdout + right.stderr)
        mixed = run(self.PUBLIC, self.INTERNAL)
        self.assertEqual(mixed.returncode, 1)

    def test_a_missing_url_or_org_in_the_env_file_sends_nothing_even_with_ambient_values(self):
        for text in ("OPENOBSERVE_ORG=default\nOPENOBSERVE_USER=ingest\nOPENOBSERVE_PASSWORD=pw-canary-9\n",
                     "OPENOBSERVE_URL=http://127.0.0.1:{port}\nOPENOBSERVE_USER=ingest\nOPENOBSERVE_PASSWORD=pw-canary-9\n"):
            import http.server
            seen = []

            class Count(http.server.BaseHTTPRequestHandler):
                def do_POST(self):
                    seen.append(self.path)
                    self.send_response(200)
                    self.end_headers()
                    self.wfile.write(b'{"hits": []}')
                do_GET = do_POST

                def log_message(self, *a):
                    pass

            srv = self._serve(Count)
            env_file = self._env_file(text.replace("{port}", str(srv.server_port)))
            ambient = {"OPENOBSERVE_URL": f"http://127.0.0.1:{srv.server_port}", "OPENOBSERVE_ORG": "ambient-org",
                       "OPENOBSERVE_USER": "ambient-user", "OPENOBSERVE_PASSWORD": "ambient-pw-canary"}
            r = subprocess.run(["python3", "-I", str(self.CHECK), "--env-file", str(env_file), "--expect", "%s=%s" % self.PUBLIC],
                               capture_output=True, text=True, timeout=30, env={"PATH": os.environ["PATH"], **ambient})
            self.assertEqual(r.returncode, 2, text)
            self.assertEqual(seen, [])
            self.assertNotIn("pw-canary-9", r.stdout + r.stderr)
            self.assertNotIn("ambient", r.stdout + r.stderr)

    def test_the_guide_requires_a_row_for_each_active_probe_before_the_per_probe_rules(self):
        doc = (ROOT / "docs" / "observability.md").read_text()
        step = doc[doc.index("(2b)"):doc.index("(3) Only then")]
        for needle in ("**each** active probe", "`(target, probe_id)`", "check_probe_rows.py", "`MISSING`", "blocks the cutover", "Do not provoke a failure in production"):
            self.assertIn(needle, step, needle)


if __name__ == "__main__":
    unittest.main()
