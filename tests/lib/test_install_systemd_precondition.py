import os
import shutil
import subprocess
import unittest
from pathlib import Path
from tempfile import TemporaryDirectory


ROOT = Path(__file__).resolve().parents[2]
SCRIPT = ROOT / "tests" / "install-systemd" / "run.sh"


class SystemdInstallerPreconditionTests(unittest.TestCase):
    def test_AC3_missing_docker_cli_exits_nonzero_and_names_it(self):
        dirname = shutil.which("dirname")
        bash = shutil.which("bash")
        self.assertIsNotNone(dirname)
        self.assertIsNotNone(bash)
        with TemporaryDirectory() as directory:
            bindir = Path(directory)
            os.symlink(dirname, bindir / "dirname")
            env = os.environ.copy()
            env["PATH"] = str(bindir)
            result = subprocess.run(
                [bash, str(SCRIPT)],
                cwd=ROOT,
                env=env,
                capture_output=True,
                text=True,
                check=False,
                timeout=15,
            )

        self.assertNotEqual(result.returncode, 0)
        self.assertIn("FAIL: Docker CLI is required for the systemd installer test", result.stderr)
        self.assertNotIn("SKIP", result.stderr)
        self.assertEqual(result.stdout, "")


if __name__ == "__main__":
    unittest.main()
