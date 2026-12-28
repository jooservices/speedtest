"""Tests for deploy/observability/probe.sh (JOOST-245).

Real local servers cover HTTP 200/503/500, loopback connection refused and a delayed response.
Deterministic stub `curl`/`openssl` executables on PATH cover DNS, TLS, malformed write-out and certificate
behaviour, so no test touches an external network or a live service.
"""
import datetime
import json
import os
import shutil
import signal
import socket
import ssl
import subprocess
import tempfile
import threading
import time
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

SCRIPT = Path(__file__).resolve().parents[2] / "deploy" / "observability" / "probe.sh"
KEYS = {
    "time", "level", "msg", "component", "target", "readyz", "readyz_ms", "cert_days", "cert_status", "disk_free_pct",
    "outcome", "stage", "curl_family", "dns_ms", "connect_ms", "tls_ms", "first_byte_ms", "total_ms", "probe_id",
}
PHASE_KEYS = ("dns_ms", "connect_ms", "tls_ms", "first_byte_ms", "total_ms")
CERT_STATUSES = {"not_applicable", "observed", "not_verifiable", "unavailable"}

CURL_STUB = """#!/bin/sh
echo --call-- >> "$STUB_ARGS"
printf '%s\\n' "$@" >> "$STUB_ARGS"
printf '%s' "$STUB_OUT"
exit "$STUB_RC"
"""
OPENSSL_FAIL = "#!/bin/sh\nexit 1\n"
OPENSSL_OK = """#!/bin/sh
case "$1" in
  s_client) echo CERT ;;
  x509) echo 'notAfter=Jan  1 00:00:00 2099 GMT' ;;
esac
"""
OPENSSL_HANG = "#!/bin/sh\nexec sleep 10\n"
# Fake slow helper that marks itself when invoked: the probe must never call openssl any more.
OPENSSL_FORBIDDEN = '#!/bin/sh\n: > "$STUB_MARK"\nsleep 10\nexit 99\n'


def date_d_works():
    r = subprocess.run(["date", "-d", "Jan  1 00:00:00 2099 GMT", "+%s"], capture_output=True, text=True)
    return r.returncode == 0 and r.stdout.strip().isdigit()


def write_stub(path, text):
    path.write_text(text)
    path.chmod(0o755)


def make_env(tmp, url, curl=None, openssl=None, timeout=None, env=None):
    bin_dir = Path(tmp, "bin")
    bin_dir.mkdir(exist_ok=True)
    e = {k: v for k, v in os.environ.items() if not k.startswith(("PROBE_", "STUB_"))}
    e.update(PROBE_URL=url, PROBE_DATA_DIR=tmp, PROBE_ID="a1b2c3d4e5f6")  # the id observe.sh computes on the host; probe.sh only validates it
    args_file = Path(tmp, "curl.args")
    e["STUB_MARK"] = str(Path(tmp, "openssl.called"))
    if curl is not None:
        write_stub(bin_dir / "curl", CURL_STUB)
        e.update(STUB_OUT=curl[0], STUB_RC=str(curl[1]), STUB_ARGS=str(args_file))
    if openssl is None and url.startswith("https://"):
        openssl = OPENSSL_FAIL  # never let a test reach a real TLS endpoint
    if openssl is not None:
        write_stub(bin_dir / "openssl", openssl)
    e["PATH"] = f"{bin_dir}{os.pathsep}{e.get('PATH', '/usr/bin:/bin')}"
    if timeout is not None:
        e["PROBE_TIMEOUT"] = str(timeout)
    e.update(env or {})
    return e, args_file


class Run:
    def __init__(self, proc, elapsed, calls, args):
        self.proc, self.elapsed, self.calls, self.args = proc, elapsed, calls, args
        self.record = json.loads(proc.stdout)
        # The random probe_id may contain any two hex digits (e.g. "99", "77") that the leak checks look for as secret substrings:
        # compare the rest of the line. That the id is hex only and never derived from the URL is asserted by ProbeIdentityTests.
        if isinstance(self.record.get("probe_id"), str):
            proc.stdout = proc.stdout.replace(self.record["probe_id"], "ID")


class ProbeCase(unittest.TestCase):
    def probe(self, url, *, shell=("sh",), limit=15, **kw):
        with tempfile.TemporaryDirectory() as tmp:
            env, args_file = make_env(tmp, url, **kw)
            start = time.monotonic()
            proc = subprocess.run([*shell, str(SCRIPT)], env=env, capture_output=True, text=True,
                                  timeout=limit, stdin=subprocess.DEVNULL)
            elapsed = time.monotonic() - start
            lines = args_file.read_text().splitlines() if args_file.exists() else []
            called = Path(tmp, "openssl.called").exists()
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertTrue(proc.stdout.endswith("\n") and proc.stdout.count("\n") == 1, proc.stdout)
        run = Run(proc, elapsed, lines.count("--call--"), [x for x in lines if x != "--call--"])
        run.openssl_called = called
        self.assertEqual(set(run.record), KEYS)
        self.assertEqual(run.record["level"], "INFO")
        self.assertEqual(run.record["msg"], "probe")
        self.assertEqual(run.record["component"], "probe")
        self.assertIsInstance(run.record["readyz"], int)
        self.assertIsInstance(run.record["readyz_ms"], int)
        self.assertIsInstance(run.record["cert_days"], int)
        self.assertIn(run.record["cert_status"], CERT_STATUSES)
        self.assertIsInstance(run.record["disk_free_pct"], int)
        return run

    def assert_phases(self, record, **expected):
        for key in PHASE_KEYS:
            self.assertEqual(record[key], expected.get(key), key)


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        self.server.requests.append((self.path, dict(self.headers)))
        body = b"BODY-SECRET-DO-NOT-LEAK"
        self.send_response(self.server.status)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


@unittest.skipUnless(shutil.which("curl"), "curl is required")
class RealLocalTests(ProbeCase):
    @classmethod
    def setUpClass(cls):
        cls.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        cls.server.daemon_threads = True
        cls.server.requests = []
        cls.server.status = 200
        cls.url = f"http://127.0.0.1:{cls.server.server_address[1]}"
        threading.Thread(target=cls.server.serve_forever, daemon=True).start()

    @classmethod
    def tearDownClass(cls):
        cls.server.shutdown()
        cls.server.server_close()

    def setUp(self):
        self.server.status = 200
        self.server.requests.clear()

    def check_http(self, status, outcome):
        self.server.status = status
        r = self.probe(self.url, timeout=3)
        rec = r.record
        self.assertEqual((rec["readyz"], rec["outcome"], rec["stage"], rec["curl_family"]), (status, outcome, "response", "none"))
        self.assertEqual(rec["target"], self.url)
        self.assertIsNone(rec["dns_ms"])  # IPv4 literal: no DNS phase
        self.assertIsNone(rec["tls_ms"])  # http: no TLS phase
        for key in ("connect_ms", "first_byte_ms", "total_ms"):
            self.assertIsInstance(rec[key], int, key)
        self.assertLessEqual(rec["connect_ms"], rec["first_byte_ms"])  # cumulative, not per phase
        self.assertLessEqual(rec["first_byte_ms"], rec["total_ms"])
        self.assertEqual(rec["readyz_ms"], rec["total_ms"])
        self.assertEqual(self.server.requests[-1][0], "/readyz")
        self.assertNotIn("BODY-SECRET", r.proc.stdout + r.proc.stderr)

    def test_200_is_ready(self):
        self.check_http(200, "ready")

    def test_503_is_unready_and_distinct_from_200(self):
        self.check_http(503, "unready")

    def test_other_status(self):
        self.check_http(500, "http_other")

    def test_credentials_query_and_fragment_never_reach_server_or_output(self):
        url = self.url.replace("http://", "http://probe-user:probe-pass-9f3@") + "/ignored?token=tok-123#frag-9"
        r = self.probe(url, timeout=3)
        self.assertEqual(r.record["readyz"], 200)
        self.assertEqual(r.record["target"], self.url)
        path, headers = self.server.requests[-1]
        self.assertEqual(path, "/ignored/readyz")  # base path is kept, query/fragment/userinfo are not
        self.assertNotIn("Authorization", headers)
        for secret in ("probe-user", "probe-pass-9f3", "tok-123", "frag-9", "ignored"):
            self.assertNotIn(secret, r.proc.stdout + r.proc.stderr)

    def test_connection_refused(self):
        s = socket.socket()
        s.bind(("127.0.0.1", 0))
        port = s.getsockname()[1]
        s.close()
        rec = self.probe(f"http://127.0.0.1:{port}", timeout=3).record
        self.assertEqual(rec["readyz"], 0)
        # curl exit 7 carries no portable OS errno, so a refused connection is exactly connect_failed (no finer outcome exists).
        self.assertEqual((rec["outcome"], rec["stage"], rec["curl_family"]), ("connect_failed", "connect", "connect"))
        self.assert_phases(rec, total_ms=rec["total_ms"])
        self.assertEqual(rec["readyz_ms"], rec["total_ms"])

    def test_delayed_response_times_out_after_connect(self):
        listener = socket.socket()
        listener.bind(("127.0.0.1", 0))
        listener.listen(1)  # the kernel completes the handshake, nobody ever answers
        self.addCleanup(listener.close)
        r = self.probe(f"http://127.0.0.1:{listener.getsockname()[1]}", timeout=1, limit=10)
        rec = r.record
        self.assertEqual(rec["readyz"], 0)
        self.assertEqual((rec["outcome"], rec["stage"], rec["curl_family"]), ("response_timeout", "first_byte", "timeout"))
        self.assertIsNotNone(rec["connect_ms"])
        self.assertIsNone(rec["first_byte_ms"])
        self.assertIsNone(rec["tls_ms"])
        self.assertGreaterEqual(rec["total_ms"], 900)
        self.assertLess(r.elapsed, 8)


class StallServer:
    """Real loopback TCP listener. Mode 'hold' accepts and never writes (no TLS server hello, no HTTP reply);
    mode 'headers' answers with a 200 status line and a Content-Length it never fulfils."""

    def __init__(self, mode):
        self.mode = mode
        self.sock = socket.socket()
        self.sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        self.sock.bind(("127.0.0.1", 0))
        self.sock.listen(5)
        self.sock.settimeout(0.2)
        self.port = self.sock.getsockname()[1]
        self.conns = []
        self.stop = threading.Event()
        self.thread = threading.Thread(target=self.serve, daemon=True)
        self.thread.start()

    def serve(self):
        while not self.stop.is_set():
            try:
                conn, _ = self.sock.accept()
            except socket.timeout:
                continue
            except OSError:
                return
            self.conns.append(conn)
            if self.mode == "headers":
                threading.Thread(target=self.send_headers, args=(conn,), daemon=True).start()

    def send_headers(self, conn):
        try:
            conn.settimeout(2)
            conn.recv(4096)
            conn.sendall(b"HTTP/1.1 200 OK\r\nContent-Length: 1000\r\n\r\npartial")
        except OSError:
            pass

    def close(self):
        self.stop.set()
        self.thread.join(2)
        for conn in self.conns:
            conn.close()
        self.sock.close()


@unittest.skipUnless(shutil.which("curl"), "curl is required")
class RealStallTests(ProbeCase):
    OVERHEAD = 3.0  # tolerant host overhead (process start, df, date) on top of curl's own time

    def stall(self, mode):
        server = StallServer(mode)
        self.addCleanup(server.close)
        return server

    def check_curl_bound(self, r, configured_ms):
        rec = r.record
        self.assertEqual(rec["curl_family"], "timeout")  # curl exit 28
        self.assertIsNotNone(rec["total_ms"])
        self.assertGreaterEqual(rec["total_ms"], configured_ms - 100)
        self.assertLess(rec["total_ms"], configured_ms + 1500)
        self.assertEqual(rec["readyz_ms"], rec["total_ms"])
        self.assertLess(r.elapsed, configured_ms / 1000 + self.OVERHEAD)
        self.assertEqual(r.proc.stderr, "")

    def test_tls_handshake_withheld_is_not_a_connect_timeout(self):
        server = self.stall("hold")
        r = self.probe(f"https://127.0.0.1:{server.port}", timeout=0.5, limit=10)
        rec = r.record
        self.check_curl_bound(r, 500)
        self.assertEqual(rec["readyz"], 0)
        # The transport is established, so never connect_timeout. Depending on curl's reported timings the probe
        # either proves the TLS phase or can only say post_connect.
        self.assertIn((rec["outcome"], rec["stage"]), (("post_connect_timeout", "post_connect"), ("tls_failure", "tls")))
        self.assertNotEqual(rec["outcome"], "connect_timeout")
        self.assertNotEqual(rec["stage"], "connect")
        self.assertIsNone(rec["tls_ms"])
        self.assertIsNone(rec["first_byte_ms"])
        self.assertEqual(rec["cert_days"], -1)
        self.assertNotIn("CERTIFICATE", r.proc.stdout)

    def test_http_pre_header_timeout(self):
        server = self.stall("hold")
        r = self.probe(f"http://127.0.0.1:{server.port}", timeout=0.5, limit=10)
        rec = r.record
        self.check_curl_bound(r, 500)
        self.assertEqual(rec["readyz"], 0)
        self.assertEqual((rec["outcome"], rec["stage"]), ("response_timeout", "first_byte"))
        self.assertIsNotNone(rec["connect_ms"])
        self.assertIsNone(rec["first_byte_ms"])
        self.assertIsNone(rec["tls_ms"])

    def test_timeout_after_response_headers_keeps_status(self):
        server = self.stall("headers")
        r = self.probe(f"http://127.0.0.1:{server.port}", timeout=0.5, limit=10)
        rec = r.record
        self.check_curl_bound(r, 500)
        self.assertEqual(rec["readyz"], 200)  # status retained
        self.assertEqual((rec["outcome"], rec["stage"]), ("transfer_timeout", "response"))
        self.assertIsNotNone(rec["first_byte_ms"])


class QuietTLSServer(ThreadingHTTPServer):
    """Real loopback HTTPS server on the standard library's ssl module. The handshake runs in the request thread."""
    daemon_threads = True

    def handle_error(self, request, client_address):
        pass  # a client that rejects the certificate aborts the handshake; that is the expected path


def make_certificate(directory, name, san, days=30):
    """Self-signed certificate that doubles as its own trust anchor. Uses the openssl CLI the probe's host already has;
    a missing CLI fails the test class loudly instead of skipping the TLS control."""
    key, cert = Path(directory, f"{name}.key"), Path(directory, f"{name}.pem")
    subprocess.run(["openssl", "req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:prime256v1", "-nodes",
                    "-keyout", str(key), "-out", str(cert), "-days", str(days), "-subj", f"/CN={name}",
                    "-addext", f"subjectAltName={san}"], check=True, capture_output=True, timeout=30)
    return key, cert


@unittest.skipUnless(shutil.which("curl") and date_d_works(), "curl and date -d are required")
class RealTLSTests(ProbeCase):
    """Real curl against a real local TLS server: the success path (finding 4) and strict verification failures.
    Trust is given to curl only through CURL_CA_BUNDLE (a trust anchor); verification is never disabled."""

    @classmethod
    def setUpClass(cls):
        cls.dir = tempfile.TemporaryDirectory()
        cls.good_key, cls.good = make_certificate(cls.dir.name, "probe-good", "IP:127.0.0.1", days=30)
        cls.other_key, cls.other = make_certificate(cls.dir.name, "probe-other", "IP:127.0.0.1", days=30)
        cls.wrongname_key, cls.wrongname = make_certificate(cls.dir.name, "probe-wrongname", "DNS:other.example.test", days=30)

    @classmethod
    def tearDownClass(cls):
        cls.dir.cleanup()

    def serve(self, key, cert):
        context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        context.load_cert_chain(str(cert), str(key))
        server = QuietTLSServer(("127.0.0.1", 0), Handler)
        server.socket = context.wrap_socket(server.socket, server_side=True, do_handshake_on_connect=False)
        server.requests, server.status = [], 200
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        return server, f"https://127.0.0.1:{server.server_address[1]}"

    def run_probe(self, url, trust):
        r = self.probe(url, timeout=3, limit=15, env={"CURL_CA_BUNDLE": str(trust)})
        self.assertEqual(r.record["target"], url)
        self.assertEqual(r.proc.stderr, "")
        for leak in ("BEGIN CERTIFICATE", "CN=probe", "CN = probe", "BODY-SECRET"):
            self.assertNotIn(leak, r.proc.stdout)
        return r.record

    def test_trusted_certificate_is_ready_and_expiry_is_observed_from_real_curl(self):
        server, url = self.serve(self.good_key, self.good)
        rec = self.run_probe(url, self.good)
        self.assertEqual((rec["readyz"], rec["outcome"], rec["stage"], rec["curl_family"]), (200, "ready", "response", "none"))
        self.assertEqual(rec["cert_status"], "observed")
        self.assertIn(rec["cert_days"], (29, 30))  # a 30-day leaf, read from the same single request
        self.assertIsNone(rec["dns_ms"])  # IPv4 literal
        for key in ("connect_ms", "tls_ms", "first_byte_ms", "total_ms"):
            self.assertIsInstance(rec[key], int, key)
        self.assertLessEqual(rec["connect_ms"], rec["tls_ms"])
        self.assertLessEqual(rec["tls_ms"], rec["first_byte_ms"])
        self.assertEqual([path for path, _ in server.requests], ["/readyz"])  # exactly one request reached the server

    def test_untrusted_certificate_fails_strict_verification_before_any_request(self):
        server, url = self.serve(self.good_key, self.good)
        rec = self.run_probe(url, self.other)  # trust anchor that did not sign the server certificate
        self.assertEqual((rec["readyz"], rec["outcome"], rec["stage"], rec["curl_family"]), (0, "tls_failure", "tls", "tls"))
        self.assertEqual((rec["cert_days"], rec["cert_status"]), (-1, "not_verifiable"))
        self.assertIsNone(rec["tls_ms"])
        self.assertEqual(server.requests, [])  # verification stayed strict: no HTTP request was sent

    def test_certificate_for_another_name_fails_strict_verification(self):
        server, url = self.serve(self.wrongname_key, self.wrongname)
        rec = self.run_probe(url, self.wrongname)  # trusted, but its SAN does not cover 127.0.0.1
        self.assertEqual((rec["readyz"], rec["outcome"], rec["stage"], rec["curl_family"]), (0, "tls_failure", "tls", "tls"))
        self.assertEqual((rec["cert_days"], rec["cert_status"]), (-1, "not_verifiable"))
        self.assertEqual(server.requests, [])


class Server6(ThreadingHTTPServer):
    address_family = socket.AF_INET6


def ipv6_loopback_available():
    try:
        with socket.socket(socket.AF_INET6) as s:
            s.bind(("::1", 0))
        return True
    except OSError:
        return False


@unittest.skipUnless(shutil.which("curl") and ipv6_loopback_available(), "curl and IPv6 loopback are required")
class RealIPv6Tests(ProbeCase):
    def test_ipv6_loopback_is_ready(self):
        server = Server6(("::1", 0), Handler)
        server.daemon_threads = True
        server.requests = []
        server.status = 200
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        url = f"http://[::1]:{server.server_address[1]}"
        rec = self.probe(url, timeout=3).record
        self.assertEqual((rec["readyz"], rec["outcome"], rec["stage"], rec["curl_family"]), (200, "ready", "response", "none"))
        self.assertEqual(rec["target"], url)
        self.assertIsNone(rec["dns_ms"])
        self.assertIsNone(rec["tls_ms"])
        self.assertEqual(server.requests[-1][0], "/readyz")


class DoubleTests(ProbeCase):
    """curl/openssl stubs: deterministic, no network."""

    def test_cumulative_timing_https(self):
        rec = self.probe("https://probe.example.test", curl=("200|0.001234|0.002999|0.010000|0.012000|0.123999|", 0)).record
        self.assertEqual((rec["readyz"], rec["outcome"], rec["stage"], rec["curl_family"]), (200, "ready", "response", "none"))
        self.assertEqual(rec["target"], "https://probe.example.test")
        self.assert_phases(rec, dns_ms=1, connect_ms=2, tls_ms=10, first_byte_ms=12, total_ms=123)
        self.assertEqual(rec["readyz_ms"], 123)
        self.assertEqual(rec["cert_days"], -1)
        self.assertEqual(rec["cert_status"], "unavailable")  # TLS response without certificate info

    def test_http_has_null_tls_and_leading_zeros_are_not_octal(self):
        rec = self.probe("http://probe.example.test:8080", curl=("200|0.008500|0.009999|0.000000|0.010001|0.018000|", 0)).record
        self.assert_phases(rec, dns_ms=8, connect_ms=9, first_byte_ms=10, total_ms=18)
        self.assertEqual(rec["target"], "http://probe.example.test:8080")

    def test_zero_phases_are_null(self):
        rec = self.probe("http://probe.example.test", curl=("200|0.000000|0.000000|0.000000|0.000500|0.001000|", 0)).record
        self.assert_phases(rec, first_byte_ms=0, total_ms=1)

    def test_dns_failure(self):
        rec = self.probe("http://nx.example.test:18090", curl=("000|0.000000|0.000000|0.000000|0.000000|0.020000|", 6)).record
        self.assertEqual((rec["readyz"], rec["outcome"], rec["stage"], rec["curl_family"]), (0, "dns_failure", "dns", "dns"))
        self.assert_phases(rec, total_ms=20)
        self.assertEqual(rec["readyz_ms"], 20)

    def test_dns_timeout_only_with_phase_evidence(self):
        rec = self.probe("http://nx.example.test", timeout=1, curl=("000|0.000000|0.000000|0.000000|0.000000|1.000500|", 28)).record
        self.assertEqual((rec["outcome"], rec["stage"], rec["curl_family"]), ("dns_timeout", "dns", "timeout"))
        self.assertEqual(rec["total_ms"], 1000)
        rec = self.probe("http://nx.example.test", timeout=1, curl=("garbage", 28)).record
        self.assertEqual((rec["outcome"], rec["stage"], rec["curl_family"]), ("unknown", "unknown", "timeout"))
        self.assert_phases(rec)

    def test_connect_timeout(self):
        rec = self.probe("http://slow.example.test", curl=("000|0.002000|0.000000|0.000000|0.000000|1.000000|", 28)).record
        self.assertEqual((rec["outcome"], rec["stage"]), ("connect_timeout", "connect"))
        self.assert_phases(rec, dns_ms=2, total_ms=1000)

    def test_tls_failure(self):
        rec = self.probe("https://tls.example.test", curl=("000|0.001000|0.020000|0.000000|0.000000|0.030000|", 35)).record
        self.assertEqual((rec["readyz"], rec["outcome"], rec["stage"], rec["curl_family"]), (0, "tls_failure", "tls", "tls"))
        self.assert_phases(rec, dns_ms=1, connect_ms=20, total_ms=30)

    def test_tls_handshake_timeout(self):
        rec = self.probe("https://tls.example.test", curl=("000|0.001000|0.020000|0.000000|0.000000|1.000000|", 28)).record
        self.assertEqual((rec["outcome"], rec["stage"], rec["curl_family"]), ("tls_failure", "tls", "timeout"))

    def test_https_response_timeout(self):
        rec = self.probe("https://tls.example.test", curl=("000|0.001000|0.020000|0.040000|0.000000|1.000000|", 28)).record
        self.assertEqual((rec["outcome"], rec["stage"]), ("response_timeout", "first_byte"))
        self.assert_phases(rec, dns_ms=1, connect_ms=20, tls_ms=40, total_ms=1000)

    def test_established_transport_without_tls_completion_is_post_connect_timeout(self):
        # Shape captured from real curl 8.5 against a TCP listener that never sends a TLS server hello.
        out = "000|0.000037|0.000000|0.000000|0.000000|0.502719|Connection timed out after 503 milliseconds|1"
        r = self.probe("https://tls.example.test", curl=(out, 28), timeout=0.5)
        rec = r.record
        self.assertEqual((rec["readyz"], rec["outcome"], rec["stage"], rec["curl_family"]), (0, "post_connect_timeout", "post_connect", "timeout"))
        self.assert_phases(rec, dns_ms=0, total_ms=502)
        self.assertEqual(rec["readyz_ms"], 502)
        self.assertNotIn("Connection timed out", r.proc.stdout + r.proc.stderr)

    def test_zero_or_unvalidated_num_connects_keeps_connect_timeout(self):
        base = "000|0.000037|0.000000|0.000000|0.000000|0.502719|Connection timed out after 503 milliseconds|"
        for nc in ("0", "-1", "abc", "9999", ""):
            with self.subTest(nc=nc):
                rec = self.probe("https://tls.example.test", curl=(base + nc, 28)).record
                self.assertEqual((rec["outcome"], rec["stage"]), ("connect_timeout", "connect"))

    def test_established_transport_with_tls_evidence_reports_tls(self):
        out = "000|0.001000|0.020000|0.000000|0.000000|1.000000|Operation timed out|1"
        rec = self.probe("https://tls.example.test", curl=(out, 28)).record
        self.assertEqual((rec["outcome"], rec["stage"], rec["curl_family"]), ("tls_failure", "tls", "timeout"))

    def test_established_http_transport_without_connect_timing_is_post_connect(self):
        out = "000|0.001000|0.000000|0.000000|0.000000|1.000000|Operation timed out|1"
        rec = self.probe("http://probe.example.test", curl=(out, 28)).record
        self.assertEqual((rec["outcome"], rec["stage"]), ("post_connect_timeout", "post_connect"))

    def test_timeout_after_headers_keeps_status_and_is_a_transfer_timeout(self):
        for status in (200, 503, 500):
            with self.subTest(status=status):
                out = f"{status}|0.001000|0.002000|0.000000|0.003000|1.000000|Operation timed out after 1000 milliseconds with 7 out of 1000 bytes received|1"
                rec = self.probe("http://probe.example.test", curl=(out, 28), timeout=1).record
                self.assertEqual((rec["readyz"], rec["outcome"], rec["stage"], rec["curl_family"]), (status, "transfer_timeout", "response", "timeout"))
                self.assert_phases(rec, dns_ms=1, connect_ms=2, first_byte_ms=3, total_ms=1000)

    def test_status_without_timeout_is_not_reinterpreted(self):
        out = "200|0.001000|0.002000|0.000000|0.003000|0.004000||1"
        rec = self.probe("http://probe.example.test", curl=(out, 0)).record
        self.assertEqual((rec["readyz"], rec["outcome"], rec["stage"], rec["curl_family"]), (200, "ready", "response", "none"))
        out = "503|0.001000|0.002000|0.000000|0.003000|0.004000||1"
        self.assertEqual(self.probe("http://probe.example.test", curl=(out, 0)).record["outcome"], "unready")

    def test_transfer_error_without_status_is_unknown_but_staged(self):
        rec = self.probe("http://probe.example.test", curl=("000|0.001000|0.002000|0.000000|0.000000|0.003000|", 52)).record
        self.assertEqual((rec["outcome"], rec["stage"], rec["curl_family"]), ("unknown", "first_byte", "transfer"))

    def test_curl_exit_7_is_always_connect_failed_whatever_the_message(self):
        # Neither the error text (not portable) nor its absence may change the outcome; no connect_refused distinction exists.
        base = "000|0.001000|0.000000|0.000000|0.000000|0.002000|"
        messages = ("Failed to connect to 127.0.0.1 port 1 after 0 ms: Couldn't connect to server",
                    "Failed to connect: Connection refused", "Connection refused", "refused", "Network is unreachable", "")
        for url in ("http://probe.example.test", "https://probe.example.test"):
            for msg in messages:
                with self.subTest(url=url, msg=msg):
                    r = self.probe(url, curl=(base + msg, 7))
                    rec = r.record
                    self.assertEqual(r.calls, 1)  # classification adds no request
                    self.assertEqual((rec["readyz"], rec["outcome"], rec["stage"], rec["curl_family"]), (0, "connect_failed", "connect", "connect"))
                    self.assertEqual((rec["cert_days"], rec["cert_status"]), (-1, "not_applicable"))
                    self.assertNotIn("refused", r.proc.stdout.lower())
        self.assertNotIn("connect_refused", SCRIPT.read_text())

    def test_curl_url_error_is_invalid_target(self):
        for url in ("http://probe.example.test", "https://probe.example.test"):
            with self.subTest(url=url):
                r = self.probe(url, curl=("000|0|0|0|0|0|", 3))
                rec = r.record
                self.assertEqual(r.calls, 1)
                self.assertEqual((rec["readyz"], rec["outcome"], rec["stage"], rec["curl_family"]), (0, "invalid_target", "unknown", "url"))
                self.assertEqual((rec["cert_days"], rec["cert_status"]), (-1, "not_applicable"))
                self.assert_phases(rec)

    def test_missing_status_never_claims_the_response_stage(self):
        out = "000|0.001000|0.002000|0.000000|0.003000|0.004000|"
        for rc in (28, 52, 56):
            with self.subTest(rc=rc):
                rec = self.probe("http://probe.example.test", curl=(out, rc)).record
                self.assertEqual((rec["readyz"], rec["outcome"], rec["stage"]), (0, "unknown", "first_byte"))

    def test_out_of_range_port_is_invalid_target_without_a_request(self):
        urls = ("http://127.0.0.1:99999", "https://probe.example.test:65536", "http://[::1]:99999",
                "http://probe.example.test:0", "http://probe.example.test:00000")
        for url in urls:
            with self.subTest(url=url):
                r = self.probe(url, curl=("200|0|0|0|0|0|", 0))
                self.assertEqual(r.calls, 0)
                rec = r.record
                self.assertEqual(
                    (rec["target"], rec["readyz"], rec["outcome"], rec["stage"], rec["curl_family"], rec["cert_days"], rec["cert_status"]),
                    ("invalid", 0, "invalid_target", "unknown", "none", -1, "not_applicable"))
                self.assert_phases(rec)

    def test_port_boundaries_are_still_accepted(self):
        ok = ("200|0.001000|0.002000|0.000000|0.003000|0.004000|", 0)
        for port in ("1", "65535"):
            with self.subTest(port=port):
                r = self.probe(f"http://probe.example.test:{port}", curl=ok)
                self.assertEqual((r.calls, r.record["target"], r.record["outcome"]),
                                 (1, f"http://probe.example.test:{port}", "ready"))

    def test_malformed_writeout(self):
        cases = [
            (("garbage", 0), 0, "unknown"),
            (("", 127), 0, "unknown"),
            (("000|0,001|0,002|0|0|0,003|", 6), 0, "dns_failure"),  # comma decimals are rejected
            (("200|abc|-1|1e3|0,5||", 0), 200, "ready"),  # status still trusted, phases dropped
            (('000|0|0|0|0|0|"} {"evil":"\\x\n{', 6), 0, "dns_failure"),
        ]
        for curl, readyz, outcome in cases:
            with self.subTest(curl=curl):
                rec = self.probe("http://probe.example.test", curl=curl).record
                self.assertEqual((rec["readyz"], rec["outcome"]), (readyz, outcome))
                self.assert_phases(rec)
                self.assertEqual(rec["readyz_ms"], 0)
                self.assertNotIn("evil", rec)

    def test_target_sanitizing(self):
        dns_fail = ("000|0|0|0|0|0.010000|", 6)
        url = "http://probe-user:probe-pass-9f3@Ex_ample.COM:8080/ignored/path?token=tok-123#frag-9"
        r = self.probe(url, curl=dns_fail)
        self.assertEqual(r.record["target"], "http://ex_ample.com:8080")
        self.assertEqual(r.calls, 1)
        self.assertEqual(r.args[-1], "http://Ex_ample.COM:8080/ignored/path/readyz")
        for secret in ("probe-user", "probe-pass-9f3", "tok-123", "frag-9"):
            self.assertNotIn(secret, r.proc.stdout + r.proc.stderr + "".join(r.args))
        r = self.probe('http://exa"mple;.test/x', curl=dns_fail)  # invalid authority: rejected, never stripped and sent
        self.assertEqual((r.calls, r.record["target"], r.record["outcome"]), (0, "invalid", "invalid_target"))

    def test_distinct_hosts_get_distinct_targets_and_match_the_request(self):
        dns_fail = ("000|0|0|0|0|0.010000|", 6)
        seen = {}
        for host in ("my_host", "myhost", "my-host", "My_Host.Example"):
            r = self.probe(f"http://{host}:8080", curl=dns_fail)
            self.assertEqual((r.calls, r.args[-1]), (1, f"http://{host}:8080/readyz"))
            self.assertEqual(r.record["target"], f"http://{host.lower()}:8080")
            seen[r.record["target"]] = host
        self.assertEqual(len(seen), 4)  # all four distinct request hosts keep distinct labels

    def test_malformed_or_oversized_hosts_are_invalid_without_a_request(self):
        urls = ("http://a..b", "http://.a.b", "http://a.b.", "http://.", "http://a..b:80",
                "http://" + "a" * 64 + ".example.test", "http://" + "a" * 70 + ".example.test",
                "http://" + ".".join(["abcdefghi"] * 26),
                "http://" + "a" * 64)
        for url in urls:
            with self.subTest(url=url[:40]):
                r = self.probe(url, curl=("200|0|0|0|0|0|", 0))
                self.assertEqual((r.calls, r.record["target"], r.record["outcome"]), (0, "invalid", "invalid_target"))

    def test_label_and_host_limits_are_still_accepted(self):
        ok = ("200|0|0|0|0|0|", 0)
        longest = ".".join(["a" * 63] * 3 + ["b" * 61])
        self.assertEqual(len(longest), 253)
        for host in ("a" * 63, longest):
            r = self.probe("http://" + host, curl=ok)
            self.assertEqual((r.calls, r.record["target"], r.args[-1]), (1, "http://" + host, f"http://{host}/readyz"))

    def test_zero_padded_port_is_the_same_target_and_destination(self):
        ok = ("200|0|0|0|0|0|", 0)
        runs = [self.probe(f"http://probe.example.test:{port}", curl=ok) for port in ("80", "00080")]
        for r in runs:
            self.assertEqual((r.calls, r.record["target"], r.args[-1]), (1, "http://probe.example.test:80", "http://probe.example.test:80/readyz"))
        r = self.probe("http://[::1]:01809", curl=ok)
        self.assertEqual((r.record["target"], r.args[-1]), ("http://[::1]:1809", "http://[::1]:1809/readyz"))

    def test_invalid_targets_do_not_run_curl(self):
        for url in ("ftp://example.test", "example.test", "http://", "http://host:port", "http://u@:80"):
            with self.subTest(url=url):
                r = self.probe(url, curl=("200|0|0|0|0|0|", 0))
                self.assertEqual(r.calls, 0)
                rec = r.record
                self.assertEqual((rec["target"], rec["readyz"], rec["outcome"], rec["stage"], rec["curl_family"]),
                                 ("invalid", 0, "invalid_target", "unknown", "none"))
                self.assert_phases(rec)

    def test_local_and_public_targets_stay_distinct(self):
        ok = ("200|0.001000|0.002000|0.000000|0.003000|0.004000|", 0)
        local = self.probe("http://127.0.0.1:18090", curl=ok).record["target"]
        public = self.probe("https://speedtest.example.test", curl=ok).record["target"]
        self.assertEqual((local, public), ("http://127.0.0.1:18090", "https://speedtest.example.test"))

    def test_timeout_is_capped_to_five_seconds(self):
        ok = ("200|0|0|0|0|0|", 0)
        for given, expected in ((None, "5"), ("30", "5"), ("abc", "5"), ("0", "5"), ("2", "2")):
            with self.subTest(timeout=given):
                r = self.probe("http://probe.example.test", curl=ok, timeout=given)
                self.assertEqual(r.calls, 1)
                self.assertEqual(r.args[r.args.index("-m") + 1], expected)

    def test_fractional_timeout_is_kept_and_capped(self):
        ok = ("200|0|0|0|0|0|", 0)
        for given, expected in (("0.5", "0.500"), (".5", "0.500"), ("2.25", "2.250"), ("1.", "1"), ("5.5", "5"), ("0.0", "5"), ("1.2.3", "5")):
            with self.subTest(timeout=given):
                r = self.probe("http://probe.example.test", curl=ok, timeout=given)
                self.assertEqual(r.args[r.args.index("-m") + 1], expected)

    def test_base_path_is_requested_but_never_logged(self):
        dns_fail = ("000|0|0|0|0|0.010000|", 6)
        r = self.probe("https://u:pw-77@probe.example.test:8443/base/path/?q=s3cret#f-1", curl=dns_fail)
        self.assertEqual(r.record["target"], "https://probe.example.test:8443")
        self.assertEqual(r.args[-1], "https://probe.example.test:8443/base/path/readyz")
        for secret in ("pw-77", "s3cret", "f-1"):
            self.assertNotIn(secret, r.proc.stdout + r.proc.stderr + "".join(r.args))
        for word in ("base", "path"):
            self.assertNotIn(word, r.proc.stdout + r.proc.stderr)

    def test_bracketed_ipv6_literal_is_accepted(self):
        ok = ("200|0.000000|0.001000|0.000000|0.002000|0.003000|", 0)
        cases = (
            ("http://[::1]", "http://[::1]", "http://[::1]/readyz"),
            ("http://[::1]:18090/base/", "http://[::1]:18090", "http://[::1]:18090/base/readyz"),
            ("https://u:pw@[2001:DB8::1]:8443?x=1", "https://[2001:db8::1]:8443", "https://[2001:DB8::1]:8443/readyz"),
        )
        for url, target, request in cases:
            with self.subTest(url=url):
                r = self.probe(url, curl=ok)
                self.assertEqual(r.calls, 1)
                self.assertEqual(r.args[-1], request)
                self.assertIn("-g", r.args)
                self.assertEqual((r.record["target"], r.record["outcome"], r.record["readyz"]), (target, "ready", 200))
                self.assertIsNone(r.record["dns_ms"])  # an IP literal has no DNS phase
                self.assertNotIn("pw", r.proc.stdout)

    def test_malformed_authority_or_path_is_rejected_without_a_request(self):
        urls = ("http://[::1", "http://[::1]x", "http://[::1]:80x", "http://[zz::1]", "http://[]", "http://[1]",
                "http://[::1]x]:80", "http://[::1%25eth0]", "http://[:::1]", 'http://exa"mple.test',
                "http://probe.example.test/a b", "http://probe.example.test/a;b")
        for url in urls:
            with self.subTest(url=url):
                r = self.probe(url, curl=("200|0|0|0|0|0|", 0))
                self.assertEqual(r.calls, 0)
                self.assertEqual((r.record["target"], r.record["readyz"], r.record["outcome"]), ("invalid", 0, "invalid_target"))

    def test_at_sign_after_authority_split_is_rejected_without_a_request(self):
        urls = ("https://user:12/x@127.0.0.1:1", "https://user:99?q@127.0.0.1:1", "https://user:77#f@127.0.0.1:1",
                "http://user:sec-12/x@127.0.0.1:1", "http://127.0.0.1:1/p@x", "http://127.0.0.1:1/?a=b@c", "http://127.0.0.1:1/#f@")
        for url in urls:
            with self.subTest(url=url):
                r = self.probe(url, curl=("200|0|0|0|0|0|", 0))
                self.assertEqual(r.calls, 0)
                self.assertEqual((r.record["target"], r.record["readyz"], r.record["outcome"]), ("invalid", 0, "invalid_target"))
                for secret in ("user", "sec-12", "99", "77"):
                    self.assertNotIn(secret, r.proc.stdout + r.proc.stderr)

    def test_malformed_userinfo_is_rejected_without_a_request(self):
        urls = ("http://u@@127.0.0.1:1", "http://u:s3cr3t@@127.0.0.1:1", "http://u:s3 cr3t@127.0.0.1:1",
                "http://u:s3cr3t\t@127.0.0.1:1", "http://:s3cr3t@127.0.0.1:1", "http://@127.0.0.1:1",
                "http://u:s3cr3t@x@127.0.0.1:1", "http://u:s3[cr3t@127.0.0.1:1", 'http://u:s3"cr3t@127.0.0.1:1',
                "http://u:s3%GG@127.0.0.1:1", "http://u:s3%2@127.0.0.1:1", "http://u:s3%@127.0.0.1:1",
                "http://u:s3%G2@127.0.0.1:1", "http://u:s3%2G@127.0.0.1:1")
        for url in urls:
            with self.subTest(url=url):
                r = self.probe(url, curl=("200|0|0|0|0|0|", 0))
                self.assertEqual(r.calls, 0)
                self.assertEqual((r.record["target"], r.record["readyz"], r.record["outcome"]), ("invalid", 0, "invalid_target"))
                self.assertNotIn("s3", r.proc.stdout + r.proc.stderr)
        r = self.probe("http://u%3a:s3%00%2F%aF%Fa@127.0.0.1:1", curl=("200|0|0|0|0|0|", 0))
        self.assertEqual((r.calls, r.record["target"], r.record["outcome"]), (1, "http://127.0.0.1:1", "ready"))
        self.assertEqual(r.args[-1], "http://127.0.0.1:1/readyz")
        self.assertNotIn("s3", r.proc.stdout + r.proc.stderr)

    def test_malformed_percent_escapes_in_the_base_path_are_rejected_without_a_request(self):
        for url in ("http://127.0.0.1:1/a%GG/b", "http://127.0.0.1:1/a%2", "http://127.0.0.1:1/a%", "http://127.0.0.1:1/%", "http://127.0.0.1:1/a%2/b", "http://127.0.0.1:1/a%G2", "http://127.0.0.1:1/a%2G"):
            with self.subTest(url=url):
                r = self.probe(url, curl=("200|0|0|0|0|0|", 0))
                self.assertEqual(r.calls, 0)
                self.assertEqual((r.record["target"], r.record["readyz"], r.record["outcome"]), ("invalid", 0, "invalid_target"))
                self.assertNotIn("%", r.proc.stdout + r.proc.stderr)
        r = self.probe("http://127.0.0.1:1/base%2F%aFx", curl=("200|0|0|0|0|0|", 0))
        self.assertEqual((r.calls, r.record["target"], r.record["outcome"]), (1, "http://127.0.0.1:1", "ready"))
        self.assertEqual(r.args[-1], "http://127.0.0.1:1/base%2F%aFx/readyz")
        self.assertNotIn("base", r.proc.stdout)  # the raw path never becomes a label

    def test_percent_encoded_userinfo_is_still_accepted(self):
        r = self.probe("http://u%40x:p%20w-5@127.0.0.1:1", curl=("200|0|0|0|0|0|", 0))
        self.assertEqual((r.calls, r.record["target"], r.record["outcome"]), (1, "http://127.0.0.1:1", "ready"))
        self.assertNotIn("p%20w", r.proc.stdout + "".join(r.args))

    def test_well_formed_userinfo_and_plain_path_still_work(self):
        ok = ("200|0|0|0|0|0|", 0)
        r = self.probe("http://u:pw-5@127.0.0.1:1/base/p?q=1#f", curl=ok)
        self.assertEqual((r.calls, r.record["target"], r.record["outcome"]), (1, "http://127.0.0.1:1", "ready"))
        self.assertEqual(r.args[-1], "http://127.0.0.1:1/base/p/readyz")
        self.assertNotIn("pw-5", r.proc.stdout + r.proc.stderr + "".join(r.args))

    def test_disk_metric(self):
        self.assertTrue(0 <= self.probe("http://probe.example.test", curl=("200|0|0|0|0|0|", 0)).record["disk_free_pct"] <= 100)
        rec = self.probe("http://probe.example.test", curl=("200|0|0|0|0|0|", 0), env={"PROBE_DATA_DIR": "/nonexistent-probe-dir"}).record
        self.assertEqual(rec["disk_free_pct"], -1)

    def test_script_is_valid_posix_sh_and_runs_in_available_shells(self):
        self.assertEqual(subprocess.run(["sh", "-n", str(SCRIPT)]).returncode, 0)
        shells = [s for s in (("sh",), ("dash",), ("busybox", "sh")) if shutil.which(s[0])]
        for shell in shells:
            with self.subTest(shell=shell):
                rec = self.probe("http://probe.example.test", shell=shell, curl=("200|0.001000|0.002000|0.000000|0.003000|0.004000|", 0)).record
                self.assertEqual(rec["outcome"], "ready")


class CertTests(ProbeCase):
    OK = ("200|0.001000|0.002000|0.010000|0.020000|0.030000|", 0)
    TLS_FAIL = ("000|0.001000|0.020000|0.000000|0.000000|0.030000|", 35)
    HEAD = "200|0.000000|0.002000|0.010000|0.020000|0.030000|"

    @staticmethod
    def stamp(days):
        when = datetime.datetime.now(datetime.timezone.utc) + datetime.timedelta(days=days, hours=1)
        return when.strftime("%b %d %H:%M:%S %Y GMT")

    def certs(self, leaf):
        # Shape of curl's write-out: status line, then %{certs} (leaf first, then the chain).
        return (self.HEAD + "\nCert:-----BEGIN CERTIFICATE-----\nPEM-BODY-SECRET\n-----END CERTIFICATE-----\n"
                f"Subject:CN=leaf\nExpire date:{leaf}\nSubject:CN=ca\nExpire date:Jan  1 00:00:00 2099 GMT\n", 0)

    @unittest.skipUnless(date_d_works(), "date -d is required")
    def test_leaf_expiry_comes_from_the_single_curl_request(self):
        for days in (30, 2, -3):
            with self.subTest(days=days):
                r = self.probe("https://probe.example.test", curl=self.certs(self.stamp(days)), openssl=OPENSSL_FORBIDDEN)
                self.assertEqual((r.calls, r.openssl_called), (1, False))
                self.assertEqual(r.record["outcome"], "ready")
                self.assertAlmostEqual(r.record["cert_days"], days, delta=1)
                for leak in ("PEM-BODY-SECRET", "BEGIN CERTIFICATE", "CN=leaf"):
                    self.assertNotIn(leak, r.proc.stdout + r.proc.stderr)

    @unittest.skipUnless(date_d_works(), "date -d is required")
    def test_ipv6_https_target_and_certificate_from_one_request(self):
        r = self.probe("https://[::1]:8443/base", curl=self.certs(self.stamp(10)), openssl=OPENSSL_FORBIDDEN)
        self.assertEqual((r.calls, r.openssl_called), (1, False))
        self.assertEqual(r.args[-1], "https://[::1]:8443/base/readyz")
        self.assertEqual(r.record["target"], "https://[::1]:8443")
        self.assertIsNone(r.record["dns_ms"])
        self.assertAlmostEqual(r.record["cert_days"], 10, delta=1)

    def test_absent_or_invalid_expiry_reports_minus_one(self):
        tails = ("", "\nCert:x\n", "\nExpire date:\n", "\nExpire date:tomorrow\n", "\nExpire date:@1 GMT\n",
                 "\nExpire date:Dec 31 12:06:04 2026 GMT; echo hi\n", "\nExpire date:" + "A" * 500 + " GMT\n")
        for tail in tails:
            with self.subTest(tail=tail[:30]):
                rec = self.probe("https://probe.example.test", curl=(self.HEAD + tail, 0)).record
                self.assertEqual(rec["cert_days"], -1)

    def test_unreadable_certificate_and_http_report_minus_one(self):
        self.assertEqual(self.probe("https://probe.example.test", curl=self.OK).record["cert_days"], -1)
        self.assertEqual(self.probe("http://probe.example.test", curl=self.OK, openssl=OPENSSL_OK).record["cert_days"], -1)

    def test_untrusted_certificate_is_not_verifiable_and_stays_strict(self):
        head = "000|0.001000|0.020000|0.000000|0.000000|0.030000|"
        leaked = head + "\nCert:-----BEGIN CERTIFICATE-----\nPEM-BODY-SECRET\n-----END CERTIFICATE-----\nExpire date:Jan  1 00:00:00 2099 GMT\n"
        for out in (head, leaked):
            with self.subTest(out=out[:12] + str(len(out))):
                r = self.probe("https://probe.example.test", curl=(out, 60), openssl=OPENSSL_FORBIDDEN)
                rec = r.record
                self.assertEqual((r.calls, r.openssl_called), (1, False))
                self.assertEqual((rec["readyz"], rec["outcome"], rec["stage"], rec["curl_family"]), (0, "tls_failure", "tls", "tls"))
                self.assertEqual((rec["cert_days"], rec["cert_status"]), (-1, "not_verifiable"))
                self.assertIsNone(rec["tls_ms"])
                for weakening in ("-k", "--insecure", "--proxy-insecure"):
                    self.assertNotIn(weakening, r.args)
                for leak in ("PEM-BODY-SECRET", "BEGIN CERTIFICATE"):
                    self.assertNotIn(leak, r.proc.stdout + r.proc.stderr)

    @unittest.skipUnless(date_d_works(), "date -d is required")
    def test_observed_status_includes_an_expired_certificate(self):
        for days in (30, -3):
            with self.subTest(days=days):
                rec = self.probe("https://probe.example.test", curl=self.certs(self.stamp(days))).record
                self.assertEqual(rec["cert_status"], "observed")
                self.assertAlmostEqual(rec["cert_days"], days, delta=1)

    def test_successful_tls_without_usable_expiry_is_unavailable(self):
        for tail in ("", "\nCert:x\n", "\nExpire date:tomorrow\n"):
            with self.subTest(tail=tail[:20]):
                rec = self.probe("https://probe.example.test", curl=(self.HEAD + tail, 0)).record
                self.assertEqual((rec["readyz"], rec["cert_days"], rec["cert_status"]), (200, -1, "unavailable"))
        # An HTTP status proves the TLS session completed even when the -m limit expired afterwards.
        rec = self.probe("https://probe.example.test", curl=(self.HEAD, 28), timeout=1).record
        self.assertEqual((rec["outcome"], rec["cert_days"], rec["cert_status"]), ("transfer_timeout", -1, "unavailable"))

    def test_cert_status_not_applicable_without_a_completed_tls_session(self):
        cases = (
            ("http://probe.example.test", self.OK),
            ("ftp://probe.example.test", self.OK),
            ("https://nx.example.test", ("000|0|0|0|0|0.010000|", 6)),
            ("https://tls.example.test", self.TLS_FAIL),
        )
        for url, curl in cases:
            with self.subTest(url=url):
                rec = self.probe(url, curl=curl).record
                self.assertEqual((rec["cert_days"], rec["cert_status"]), (-1, "not_applicable"))

    def test_https_timeout_never_invokes_a_slow_certificate_helper(self):
        timeout_out = ("000|0.001000|0.020000|0.000000|0.000000|1.000000|", 28)
        r = self.probe("https://tls.example.test", curl=timeout_out, openssl=OPENSSL_FORBIDDEN, timeout=1, limit=15)
        self.assertFalse(r.openssl_called)
        self.assertEqual(r.calls, 1)
        self.assertLess(r.elapsed, 3)  # the old helper added ~1s per openssl step
        rec = r.record
        self.assertEqual((rec["readyz"], rec["outcome"], rec["stage"], rec["curl_family"]), (0, "tls_failure", "tls", "timeout"))
        self.assertEqual((rec["cert_days"], rec["readyz_ms"]), (-1, 1000))


class LoopTests(ProbeCase):
    def test_loop_mode_emits_one_record_per_interval(self):
        with tempfile.TemporaryDirectory() as tmp:
            env, _ = make_env(tmp, "http://127.0.0.1:18090", env={"PROBE_INTERVAL": "1"},
                              curl=("200|0.000100|0.000200|0.000000|0.000300|0.000400|", 0))
            proc = subprocess.Popen(["sh", str(SCRIPT), "-loop"], env=env, stdout=subprocess.PIPE,
                                    stderr=subprocess.DEVNULL, text=True, start_new_session=True)
            guard = threading.Timer(15, lambda: os.killpg(proc.pid, signal.SIGKILL))
            guard.start()
            try:
                records = [json.loads(proc.stdout.readline()) for _ in range(2)]
            finally:
                guard.cancel()
                try:
                    os.killpg(proc.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
                proc.wait()
                proc.stdout.close()
        for rec in records:
            self.assertEqual(set(rec), KEYS)
            self.assertEqual(rec["readyz"], 200)


class ProbeIdentityTests(ProbeCase):
    """probe.sh holds no key: it prints the canonical configuration (-config), and refuses to run without a host-computed PROBE_ID (JOOST-245)."""
    SECRET_URL = "https://user:hunter2@Speedtest.Example.test:8443/secret-base-path/?q=1#frag"

    def stub(self):
        return ("200|0.000100|0.000200|0.000300|0.000400|0.000500|1", 0)

    def run_probe(self, url, args=(), env=None, drop_id=False):
        with tempfile.TemporaryDirectory() as tmp:
            e, _ = make_env(tmp, url, curl=self.stub(), env={"PROBE_DATA_DIR": "/", **(env or {})})
            if drop_id:
                e.pop("PROBE_ID", None)
            return subprocess.run(["sh", str(SCRIPT), *args], env=e, capture_output=True, text=True, timeout=15, stdin=subprocess.DEVNULL)

    def config(self, url, shell="sh", **env):
        with tempfile.TemporaryDirectory() as tmp:
            e, _ = make_env(tmp, url, env={"PROBE_DATA_DIR": "/", **env})
            r = subprocess.run([shell, str(SCRIPT), "-config"], env=e, capture_output=True, text=True, timeout=15, stdin=subprocess.DEVNULL)
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(r.stderr, "")
        return r.stdout

    def test_the_line_carries_exactly_the_given_id_and_nothing_from_the_url(self):
        r = self.run_probe(self.SECRET_URL, env={"PROBE_ID": "0123456789ab"})
        self.assertEqual(r.returncode, 0, r.stderr)
        rec = json.loads(r.stdout)
        self.assertEqual(rec["probe_id"], "0123456789ab")
        for secret in ("hunter2", "secret-base-path", "user", "Speedtest"):
            self.assertNotIn(secret, r.stdout + r.stderr)

    def test_a_missing_or_malformed_id_is_refused_and_no_record_is_written(self):
        # Old behaviour (previous revision): probe_id null -> the record joined the shared `legacy` partition. Now nothing is written.
        for bad in ("", "A1B2C3D4E5F6", "a1b2c3d4e5f", "a1b2c3d4e5f67", "legacy", "a1b2c3d4e5f\"", "a1b2c3d4e5f6\n", "https://h/secret"):
            r = self.run_probe(self.SECRET_URL, env={"PROBE_ID": bad})
            self.assertEqual((r.returncode, r.stdout), (2, ""), repr(bad))
            self.assertIn("PROBE_ID", r.stderr)
            self.assertNotIn("secret-base-path", r.stderr)
        r = self.run_probe(self.SECRET_URL, drop_id=True)
        self.assertEqual((r.returncode, r.stdout), (2, ""))
        r = self.run_probe(self.SECRET_URL, args=("-loop",), drop_id=True)  # the loop refuses at once instead of writing a line a minute
        self.assertEqual((r.returncode, r.stdout), (2, ""))

    def test_the_config_message_is_length_prefixed_normalized_and_identical_in_dash_and_bash(self):
        want = "".join(f"{len(f)}:{f}\n" for f in ("speedtest-probe-id-v1", "speedtest-probe-public", "https://speedtest.example.test:8443", "/secret-base-path", "5000", "60", "/"))
        for shell in ("dash", "bash"):
            self.assertEqual(self.config(self.SECRET_URL, shell=shell, PROBE_NAME="speedtest-probe-public"), want, shell)

    def test_equivalent_spellings_share_one_message_and_every_change_differs(self):
        base = self.config("https://speedtest.example.test:8443/a")
        for url in ("https://SPEEDTEST.example.test:08443/a/", "https://u:p%41@speedtest.example.test:8443/a?x=1#y", "https://speedtest.example.test:8443/a//"):
            self.assertEqual(self.config(url), base, url)
        changed = [self.config("https://speedtest.example.test:8443/b"), self.config("https://speedtest.example.test:8443"), self.config("https://speedtest.example.test:8443/A"),
                   self.config("http://speedtest.example.test:8443/a"), self.config("https://speedtest.example.test:8444/a"), self.config("https://other.example.test:8443/a"),
                   self.config("https://speedtest.example.test:8443/a", PROBE_NAME="speedtest-probe-internal"), self.config("https://speedtest.example.test:8443/a", PROBE_TIMEOUT="3"),
                   self.config("https://speedtest.example.test:8443/a", PROBE_INTERVAL="30"), self.config("https://speedtest.example.test:8443/a", PROBE_DATA_DIR="/tmp")]
        self.assertNotIn(base, changed)
        self.assertEqual(len(set(changed)), len(changed))

    def test_default_name_is_probe_and_an_invalid_target_has_a_stable_message(self):
        self.assertEqual(self.config("http://127.0.0.1:18090"), self.config("http://127.0.0.1:18090", PROBE_NAME="probe"))
        self.assertEqual(self.config("not a url"), self.config("not a url"))
        self.assertIn("7:invalid\n", self.config("not a url"))

    def test_an_unusable_name_is_refused_by_config(self):
        for name in ("a b", "a/b", "x" * 65, "na\nme"):
            with tempfile.TemporaryDirectory() as tmp:
                e, _ = make_env(tmp, "http://127.0.0.1:18090", env={"PROBE_NAME": name})
                r = subprocess.run(["sh", str(SCRIPT), "-config"], env=e, capture_output=True, text=True, timeout=15)
            self.assertEqual((r.returncode, r.stdout), (2, ""), repr(name))

    def test_the_script_holds_no_key_logic(self):
        text = SCRIPT.read_text()
        for gone in ("sha256sum", "hmac", "PROBE_ID_KEY_FILE", "/dev/urandom", "xor_pad"):
            self.assertNotIn(gone, text.replace("HMAC-SHA256 under", ""), gone)


if __name__ == "__main__":
    unittest.main()
