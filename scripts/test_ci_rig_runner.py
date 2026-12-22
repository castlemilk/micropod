"""scripts/ci_rig_runner.sh install, against stand-ins for gh, launchctl and the Mac's tools.

What matters here is the order and the way install changes a live runner's
files: the runner stops first, and every file is replaced whole, so no job
ever runs a hook that is half written, or none.
"""
import json
import os
import shutil
import subprocess
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
RUNNER = os.path.join(HERE, "ci_rig_runner.sh")
SLUG = "castlemilk_micropod"
OLD_HOOK = "#!/bin/bash\n# the hook an earlier install wrote\n"


def write(path, text, mode=0o644):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w") as handle:
        handle.write(text)
    os.chmod(path, mode)


@unittest.skipUnless(shutil.which("jq"), "the gh stand-in applies --jq with jq")
class InstallTest(unittest.TestCase):
    def setUp(self):
        self.home = os.path.realpath(tempfile.mkdtemp())
        self.addCleanup(shutil.rmtree, self.home)
        self.state = os.path.join(self.home, "state")
        self.stubs = os.path.join(self.home, "stubs")
        rig = os.path.join(self.home, ".cuttlefish")
        self.hook = os.path.join(rig, "runner-hooks", SLUG, "job-started.sh")
        self.runner = os.path.join(rig, "github-runners", SLUG)
        name = "cuttlefish-" + subprocess.run(["hostname", "-s"], capture_output=True, text=True).stdout.strip()
        labels = ["self-hosted", "macOS", "ARM64", "cuttlefish", "micropod-ci", "micropod-ci-swift"]
        self.runners = {"runners": [{"id": 1, "name": name, "status": "online", "busy": False,
                                     "labels": [{"name": label} for label in labels]}]}
        self.write_runners()
        # A rig with a runner installed before, running, with its old hook.
        write(os.path.join(rig, "bin", "cuttle-gha-runner-test"), "#!/bin/sh\necho '--watchdog-min-offline'\n", 0o755)
        write(os.path.join(rig, "bin", "runner-pre-job-hook.sh"), "#!/bin/sh\n", 0o755)
        for path in ("config.sh", "run.sh", "bin/Runner.Listener"):
            write(os.path.join(self.runner, path), "#!/bin/sh\n", 0o755)
        write(self.hook, OLD_HOOK, 0o755)
        write(os.path.join(self.state, "loaded"), "")
        # launchctl: bootout records what the hook was when the runner stopped.
        write(os.path.join(self.stubs, "launchctl"), f"""#!/bin/bash
state='{self.state}'
case "$1" in
bootout) [ -f "$state/loaded" ] || exit 3
    rm -f "$state/loaded"
    echo "bootout $(sed -n 2p '{self.hook}' 2>/dev/null || echo missing)" >>"$state/calls" ;;
bootstrap) touch "$state/loaded"; echo bootstrap >>"$state/calls" ;;
print) [ -f "$state/loaded" ] ;;
esac
""", 0o755)
        write(os.path.join(self.stubs, "gh"), f"""#!/bin/bash
filter="" path=""
while [ $# -gt 0 ]; do
    case "$1" in api) shift ;; --jq) filter="$2"; shift 2 ;; -X) shift 2 ;; *) path="$1"; shift ;; esac
done
case "$path" in
repos/castlemilk/micropod) json='{{"permissions":{{"admin":true}}}}' ;;
repos/castlemilk/micropod/actions/runners*) json="$(cat '{self.state}/runners.json')" ;;
*) echo "unexpected gh api $path" >&2; exit 1 ;;
esac
if [ -n "$filter" ]; then printf '%s' "$json" | jq -r "$filter"; else printf '%s' "$json"; fi
""", 0o755)
        write(os.path.join(self.stubs, "xcodebuild"), "#!/bin/sh\nprintf 'Xcode 26.6\\nBuild version 17F113\\n'\n", 0o755)
        write(os.path.join(self.stubs, "plutil"), "#!/bin/sh\n", 0o755)
        write(os.path.join(self.stubs, "sw_vers"), "#!/bin/sh\necho 26.5.1\n", 0o755)
        write(os.path.join(self.stubs, "uname"), "#!/bin/sh\necho Darwin\n", 0o755)

    def write_runners(self):
        write(os.path.join(self.state, "runners.json"), json.dumps(self.runners))

    def install(self, *args):
        env = {"HOME": self.home, "PATH": f"{self.stubs}:/usr/bin:/bin:/usr/sbin:/sbin", "CI_RIG_POLL_SECONDS": "0"}
        return subprocess.run(["/bin/bash", RUNNER, "install", "--swift", *args], env=env, capture_output=True,
                              text=True, timeout=120)

    def calls(self):
        try:
            with open(os.path.join(self.state, "calls")) as handle:
                return handle.read().splitlines()
        except FileNotFoundError:
            return []

    def test_the_runner_stops_before_its_hook_is_replaced_whole(self):
        held = open(self.hook)
        self.addCleanup(held.close)
        old_inode = os.fstat(held.fileno()).st_ino
        done = self.install()
        self.assertEqual(done.returncode, 0, done.stdout + done.stderr)
        self.assertEqual(self.calls()[0], "bootout # the hook an earlier install wrote",
                         "the runner was stopped before its hook changed")
        self.assertEqual(self.calls()[-1], "bootstrap")
        # Replaced by a rename: what a job had open stays whole, and the new
        # hook is another file.
        self.assertEqual(held.read(), OLD_HOOK)
        self.assertNotEqual(os.stat(self.hook).st_ino, old_inode)
        with open(self.hook) as handle:
            text = handle.read()
        self.assertIn(f"RUNNER_DIR='{self.runner}'", text)
        self.assertNotIn("@RUNNER_DIR@", text)
        hooks = os.path.dirname(self.hook)
        self.assertEqual(sorted(os.listdir(hooks)), ["checksums.sha256", "ci_rig_guard.py", "job-started.sh"],
                         "no temporary file is left")
        with open(os.path.join(self.runner, ".env")) as handle:
            env = handle.read().splitlines()
        self.assertIn(f"GIT_CONFIG_GLOBAL={self.runner}/_gitconfig", env)
        self.assertIn("GIT_CONFIG_NOSYSTEM=1", env)
        self.assertIn(f"ACTIONS_RUNNER_HOOK_JOB_STARTED={self.hook}", env)
        self.assertIn("CI_RIG_RELEASE_ONLY=0", env)
        self.assertEqual(os.path.getsize(os.path.join(self.runner, "_gitconfig")), 0)

    def test_release_signing_installs_isolated_release_only_runner(self):
        name = "cuttlefish-" + subprocess.run(["hostname", "-s"], capture_output=True, text=True).stdout.strip() + "-release"
        self.runners["runners"].append({
            "id": 2, "name": name, "status": "online", "busy": False,
            "labels": [{"name": l} for l in ("self-hosted", "macOS", "ARM64", "cuttlefish", "release-signing")],
        })
        self.write_runners()
        os.makedirs(os.path.join(self.runner, "externals"), exist_ok=True)
        write(os.path.join(self.runner, "config.sh"), "#!/bin/sh\nexit 0\n", 0o755)
        write(os.path.join(self.stubs, "gh"), f"""#!/bin/bash
filter="" path=""
while [ $# -gt 0 ]; do
    case "$1" in api) shift ;; --jq) filter="$2"; shift 2 ;; -X) shift 2 ;; *) path="$1"; shift ;; esac
done
case "$path" in
repos/castlemilk/micropod) json='{{"permissions":{{"admin":true}}}}' ;;
repos/castlemilk/micropod/actions/runners/registration-token) json='{{"token":"tok"}}' ;;
repos/castlemilk/micropod/actions/runners*) json="$(cat '{self.state}/runners.json')" ;;
*) echo "unexpected gh api $path" >&2; exit 1 ;;
esac
if [ -n "$filter" ]; then printf '%s' "$json" | jq -r "$filter"; else printf '%s' "$json"; fi
""", 0o755)
        env = {"HOME": self.home, "PATH": f"{self.stubs}:/usr/bin:/bin:/usr/sbin:/sbin", "CI_RIG_POLL_SECONDS": "0"}
        done = subprocess.run(["/bin/bash", RUNNER, "install", "--release-signing"], env=env, capture_output=True,
                              text=True, timeout=120)
        self.assertEqual(done.returncode, 0, done.stdout + done.stderr)
        rel_runner = os.path.join(self.home, ".cuttlefish", "github-runners", SLUG + "_release")
        with open(os.path.join(rel_runner, ".env")) as handle:
            rel_env = handle.read().splitlines()
        self.assertIn("CI_RIG_RELEASE_ONLY=1", rel_env)
        self.assertIn(f"ACTIONS_RUNNER_HOOK_JOB_STARTED={os.path.join(self.home, '.cuttlefish', 'runner-hooks', SLUG + '_release', 'job-started.sh')}", rel_env)

    def test_install_leaves_a_runner_that_runs_a_job_alone(self):
        self.runners["runners"][0]["busy"] = True
        self.write_runners()
        refused = self.install()
        self.assertNotEqual(refused.returncode, 0)
        self.assertIn("is running a job", refused.stderr)
        self.assertEqual(self.calls(), [], "the runner was not stopped")
        with open(self.hook) as handle:
            self.assertEqual(handle.read(), OLD_HOOK)
        forced = self.install("--force")
        self.assertEqual(forced.returncode, 0, forced.stdout + forced.stderr)
        self.assertEqual(self.calls()[0], "bootout # the hook an earlier install wrote")


class ReplaceTest(unittest.TestCase):
    def test_a_file_is_replaced_whole(self):
        tmp = os.path.realpath(tempfile.mkdtemp())
        self.addCleanup(shutil.rmtree, tmp)
        target = os.path.join(tmp, "file")
        write(target, "old\n")
        held = open(target)
        self.addCleanup(held.close)
        script = 'source "$1"; printf "new\\n" | replace "$2" 640; cat "$2"'
        done = subprocess.run(["/bin/bash", "-c", script, "test", RUNNER, target], capture_output=True, text=True,
                              env={"HOME": tmp, "PATH": "/usr/bin:/bin"})
        self.assertEqual(done.stdout, "new\n", done.stderr)
        self.assertEqual(os.stat(target).st_mode & 0o777, 0o640)
        self.assertEqual(held.read(), "old\n", "the old file was renamed over, not rewritten")
        self.assertEqual(sorted(os.listdir(tmp)), ["file"], "no temporary file is left")


if __name__ == "__main__":
    unittest.main()
