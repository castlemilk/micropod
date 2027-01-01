"""Exercise the Mac guest build driver with a recording Go stub."""
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


DRIVER = Path(__file__).with_name("ci_guest_build.sh")
COMMANDS = (
    "guest-init vet ./...",
    "guest-init test -c -o OUT/guest-init.test .",
    "guest vet ./...",
    "guest build -o /dev/null .",
    "runner vet ./...",
    "runner test -c -o OUT/ . ./cmd/dontcache ./cmd/porttrace",
)


class GuestBuildTest(unittest.TestCase):
    def run_driver(self, fail=""):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            for module in ("vmm/guest-init", "guest/runner"):
                (root / module).mkdir(parents=True)
            stub = root / "go"
            stub.write_text("""#!/bin/bash
set -eu
[[ "$GOOS/$GOARCH/$CGO_ENABLED" == linux/arm64/0 ]] || exit 2
[[ -d "$RUNNER_TEMP/guest-tests" ]] || exit 3
command="${PWD##*/} $*"
echo "$command" >> "$RUNNER_TEMP/commands"
if [[ "$command" == "$FAIL" ]]; then exit 17; fi
""")
            stub.chmod(0o755)
            out = root / "guest-tests"
            env = dict(os.environ, RUNNER_TEMP=str(root), PATH=f"{root}:{os.environ['PATH']}",
                       FAIL=fail.replace("OUT", str(out)))
            result = subprocess.run(["bash", str(DRIVER.resolve())], cwd=root, env=env,
                                    capture_output=True, text=True, timeout=15)
            commands = (root / "commands").read_text().replace(str(out), "OUT").splitlines()
            return result, commands

    def test_all_modules_vetted_and_test_packages_built_together(self):
        result, commands = self.run_driver()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertCountEqual(commands, COMMANDS)

    def test_each_failure_reaches_ci_and_other_modules_finish(self):
        for index, command in enumerate(COMMANDS):
            with self.subTest(command=command):
                result, commands = self.run_driver(fail=command)
                self.assertEqual(result.returncode, 17, result.stderr)
                expected = list(COMMANDS)
                if index % 2 == 0:  # A failed vet stops only its own module.
                    del expected[index + 1]
                self.assertCountEqual(commands, expected)
