import subprocess
import tempfile
import unittest
from pathlib import Path

SCRIPT = Path(__file__).resolve().parents[2] / "deploy" / "restore.sh"
PASSWORD = "fake-password-do-not-log"
TOC = (
    "; Selected TOC Entries:\n"
    "2; 3079 16385 EXTENSION - vector \n"
    "3; 0 0 COMMENT - EXTENSION vector \n"
    "4; 3079 16390 EXTENSION - vector other \n"
    "5; 0 0 COMMENT - EXTENSION vector other \n"
    "6; 1259 16395 TABLE public speedtest_results speedtest\n"
)

PSQL = '#!/usr/bin/env bash\necho "psql $*" >> "$FAKE_LOG/calls"\ncat "$FAKE_LOG/ext"\n'
PG_RESTORE = r"""#!/usr/bin/env bash
echo "pg_restore $*" >> "$FAKE_LOG/calls"
case " $* " in *" --list "*)
  [ -z "${FAKE_CORRUPT:-}" ] || { echo "pg_restore: corrupt archive" >&2; exit 1; }
  cat "$FAKE_LOG/toc"; exit 0;; esac
for a; do case $a in --use-list=*) cp "${a#*=}" "$FAKE_LOG/used";; esac; done
exit "${FAKE_RC:-0}"
"""


class RestoreContract(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.d = Path(tmp.name)
        self.bin, self.log = self.d / "bin", self.d / "log"
        self.bin.mkdir()
        self.log.mkdir()
        for name, body in (("psql", PSQL), ("pg_restore", PG_RESTORE)):
            (self.bin / name).write_text(body)
            (self.bin / name).chmod(0o755)
        (self.log / "toc").write_text(TOC)
        self.dump = self.d / "speedtest backup.dump"
        self.dump.write_bytes(b"PGDMP-fake")

    def run_restore(self, ext="", confirm="speedtest", **extra):
        (self.log / "ext").write_text(ext)
        env = {"PATH": f"{self.bin}:/usr/bin:/bin", "TMPDIR": str(self.d),
               "FAKE_LOG": str(self.log), "SPEEDTEST_DB_NAME": "speedtest",
               "SPEEDTEST_DB_PASSWORD": PASSWORD, **extra}
        r = subprocess.run(["bash", str(SCRIPT), str(self.dump), confirm],
                           env=env, capture_output=True, text=True, timeout=10)
        self.assertNotIn(PASSWORD, r.stdout + r.stderr)
        self.assertNotIn(PASSWORD, self.calls_text())
        return r

    def calls_text(self):
        p = self.log / "calls"
        return p.read_text() if p.exists() else ""

    def calls(self):
        return self.calls_text().splitlines()

    def used(self):
        selected = self.log / "used"
        self.assertTrue(selected.is_file(), "pg_restore did not receive the filtered archive list")
        return selected.read_text().splitlines()

    def test_AC1_filters_only_admin_owned_extension_entries(self):
        r = self.run_restore(ext="vector\n")
        self.assertEqual(r.returncode, 0, r.stderr)
        drop = ("EXTENSION - vector ", "COMMENT - EXTENSION vector ")
        expected = [l for l in TOC.splitlines() if not l.endswith(drop)]
        self.assertEqual(len(expected), len(TOC.splitlines()) - 2)
        self.assertEqual(self.used(), expected)
        self.assertIn("EXTENSION - vector other ", self.used()[-3])
        self.assertTrue(any("COMMENT - EXTENSION vector other" in l for l in self.used()))
        self.assertIn("restore ok into speedtest", r.stdout)

    def test_AC2_wrong_confirmation_refuses_before_any_tool(self):
        r = self.run_restore(confirm="other")
        self.assertEqual(r.returncode, 2)
        self.assertIn("confirmation does not match", r.stderr)
        self.assertEqual(self.calls(), [])

    def test_AC2_corrupt_archive_refuses_before_psql_and_restore(self):
        r = self.run_restore(ext="vector\n", FAKE_CORRUPT="1")
        self.assertNotEqual(r.returncode, 0)
        calls = self.calls()
        self.assertEqual(calls, [f"pg_restore --list -- {self.dump}"])
        self.assertFalse((self.log / "used").exists())

    def test_AC2_single_transaction_and_failure_status(self):
        r = self.run_restore(ext="vector\n", FAKE_RC="3")
        self.assertEqual(r.returncode, 3)
        self.assertNotIn("restore ok", r.stdout)
        calls = self.calls()
        self.assertEqual(len(calls), 3)
        _, psql, restore = calls
        self.assertEqual(calls[0], f"pg_restore --list -- {self.dump}")
        conn = "-h 127.0.0.1 -p 5432 -U speedtest -d speedtest"
        self.assertEqual(psql.split(" -XAt", 1)[0], "psql " + conn)
        self.assertIn("-XAt -v ON_ERROR_STOP=1 -c SELECT extname FROM pg_extension", psql)
        self.assertTrue(restore.startswith(f"pg_restore {conn} --use-list="))
        self.assertTrue(restore.endswith(
            f"--clean --if-exists --no-owner --single-transaction -- {self.dump}"))

    def test_AC3_extension_outside_archive_and_empty_list_keep_archive(self):
        for ext in ("postgis\n", ""):
            with self.subTest(ext=ext):
                (self.log / "used").unlink(missing_ok=True)
                (self.log / "calls").unlink(missing_ok=True)
                r = self.run_restore(ext=ext)
                self.assertEqual(r.returncode, 0, r.stderr)
                self.assertEqual(self.used(), TOC.splitlines())
                self.assertEqual(len(self.calls()), 3)
                self.assertIn("--use-list=", self.calls()[2])


if __name__ == "__main__":
    unittest.main()
