"""Run the Capture example from the distributed Verification Reference."""

import os
import re
import subprocess
import tempfile
import unittest
from pathlib import Path

REFERENCE = Path(__file__).resolve().parents[1] / "skills/mdf/references/verification.md"


def examples():
    commands = {}
    for block in re.findall(r"^```sh\n(.*?)^```$", REFERENCE.read_text(encoding="utf-8"), re.M | re.S):
        label = re.match(r"# cmd: ([\w-]+)\n", block)
        if not label or label[1] in commands:
            raise ValueError(f"Missing or duplicate command ID: {block}")
        commands[label[1]] = block
    return {name: block for name, block in commands.items() if "\ngh " not in block}


class Capture(unittest.TestCase):
    commands = examples()

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        root = Path(tmp.name).resolve()
        self.repo = root / "local project"
        self.logs = root / "log files"
        self.repo.mkdir()
        self.logs.mkdir()
        self.env = dict(
            PATH=os.environ["PATH"], HOME=str(root), XDG_CONFIG_HOME=str(root),
            GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull, GIT_ATTR_NOSYSTEM="1",
            GIT_TERMINAL_PROMPT="0", GIT_EDITOR="false", GIT_ALLOW_PROTOCOL="file", LC_ALL="C",
            PYTHONDONTWRITEBYTECODE="1",
        )
        self.assertEqual(self.commands.keys(), {"capture"}, "Unexpected local examples")

    def execute(self, *args, **env):
        return subprocess.run(args, cwd=self.repo, env=self.env | env, capture_output=True, timeout=10)

    def example(self, cmd, root=None):
        return self.execute("sh", "-c", self.commands["capture"], CMD=cmd, LOG_ROOT=str(root or self.logs))

    def capture(self, cmd, expected=0):
        result = self.example(cmd)
        run = Path(os.fsdecode(result.stdout.rstrip(b"\n")))
        self.assertEqual(run.parent, self.logs, result.stderr)
        self.assertEqual((run / "exit").read_bytes(), f"{result.returncode}\n".encode())
        if expected is not None:
            self.assertEqual(result.returncode, expected, (run / "stderr").read_bytes())
        return run

    def test_a01_streams(self):
        (self.repo / "check.sh").write_text("echo first\necho detail >&2\necho last\n")
        run = self.capture("sh check.sh")
        self.assertEqual((run / "stdout").read_bytes(), b"first\nlast\n")
        self.assertEqual((run / "stderr").read_bytes(), b"detail\n")

    def test_a02_runner_failure(self):
        (self.repo / "test_case.py").write_text(
            "import unittest\nclass Case(unittest.TestCase):\n"
            "    def test_total(self):\n        self.assertEqual(1, 2)\n"
        )
        result = self.execute("python3", "-m", "unittest")
        self.assertNotEqual(result.returncode, 0)
        run = self.capture("python3 -m unittest", result.returncode)
        self.assertIn(b"AssertionError: 1 != 2", (run / "stderr").read_bytes())

    def test_a03_long_output(self):
        (self.repo / "check.sh").write_text(
            "echo 'DeprecationWarning: old option' >&2\n"
            "awk 'BEGIN {for (i=1; i<=20000; i++) print i}' >&2\necho OK >&2\n"
        )
        run = self.capture("sh check.sh")
        lines = b"".join(f"{i}\n".encode() for i in range(1, 20001))
        self.assertEqual((run / "stderr").read_bytes(), b"DeprecationWarning: old option\n" + lines + b"OK\n")

    def test_a04_pipeline(self):
        (self.repo / "check.sh").write_text("echo failure\necho a\necho b\necho c\nexit 7\n")
        masked = self.execute("sh", "-c", "sh check.sh | tail -n 3")
        self.assertEqual(masked.returncode, 0)
        self.assertEqual(masked.stdout, b"a\nb\nc\n")
        run = self.capture("sh check.sh", 7)
        self.assertEqual((run / "stdout").read_bytes(), b"failure\na\nb\nc\n")
        self.assertEqual(self.execute("tail", "-n", "3", run / "stdout").stdout, masked.stdout)
        self.assertEqual((run / "exit").read_bytes(), b"7\n")

    def test_a05_retry(self):
        (self.repo / "check.sh").write_text("if test -f tried; then echo ok; else touch tried; echo bad; exit 8; fi\n")
        first = self.capture("sh check.sh", 8)
        second = self.capture("sh check.sh")
        self.assertNotEqual(first, second)
        self.assertEqual((first / "stdout").read_bytes(), b"bad\n")
        self.assertEqual((first / "exit").read_bytes(), b"8\n")
        self.assertEqual((second / "stdout").read_bytes(), b"ok\n")

    def test_a06_shell(self):
        sub = self.repo / "sub dir"
        sub.mkdir()
        run = self.capture('cd "sub dir" && pwd')
        self.assertEqual((run / "stdout").read_bytes(), os.fsencode(sub) + b"\n")
        run = self.capture("printf partial; exit 5", 5)
        self.assertEqual((run / "stdout").read_bytes(), b"partial")

    def test_a07_missing_and_terminated(self):
        run = self.capture("./absent", 127)
        self.assertTrue((run / "stderr").read_bytes())
        run = self.capture("echo started; kill -TERM $$", None)
        self.assertGreater(int((run / "exit").read_bytes()), 128)
        self.assertEqual((run / "stdout").read_bytes(), b"started\n")

    def test_a08_invalid_inputs(self):
        self.assertNotEqual(self.example("").returncode, 0)
        self.assertNotEqual(self.example("touch marker", self.logs / "absent").returncode, 0)
        self.assertFalse((self.repo / "marker").exists())
        self.assertEqual(list(self.logs.iterdir()), [])

    def test_a09_in_progress(self):
        self.capture('set -- "$LOG_ROOT"/run.*; test -d "$1" && test ! -e "$1/exit"')

    def test_a10_clean_repository(self):
        self.execute("git", "init", "-b", "trunk").check_returncode()
        self.capture("git status --short")
        status = self.execute("git", "status", "--porcelain", "--untracked-files=all", "--ignored")
        status.check_returncode()
        self.assertEqual(status.stdout, b"")


if __name__ == "__main__":
    unittest.main(verbosity=2)
