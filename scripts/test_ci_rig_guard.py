import json
import os
import subprocess
import sys
import tempfile
import unittest

import ci_rig_guard as guard

REPO = "castlemilk/micropod"
ENV = {"GITHUB_REPOSITORY": REPO}


def event(name, payload):
    return dict(ENV, GITHUB_EVENT_NAME=name), payload


def pull(head, number=7):
    return {"repository": {"full_name": REPO}, "number": number,
            "pull_request": {"number": number, "head": {"repo": head and {"full_name": head}}}}


class DecideTest(unittest.TestCase):
    def allowed(self, env, payload):
        return guard.decide(REPO, env, payload)[0]

    def test_pushes_and_dispatches_of_this_repository_run(self):
        for name in ("push", "workflow_dispatch"):
            self.assertTrue(self.allowed(*event(name, {"repository": {"full_name": REPO}})), name)

    def test_a_pull_request_from_a_branch_of_this_repository_runs(self):
        self.assertTrue(self.allowed(*event("pull_request", pull(REPO))))
        self.assertTrue(self.allowed(*event("pull_request", pull("CastleMilk/Micropod"))), "names compare without case")

    def test_a_fork_pull_request_never_runs(self):
        allowed, reason = guard.decide(REPO, *event("pull_request", pull("someone/micropod", 12)))
        self.assertFalse(allowed)
        self.assertIn("#12 comes from someone/micropod", reason)
        self.assertFalse(self.allowed(*event("pull_request", pull(None))), "a deleted fork")
        self.assertFalse(self.allowed(*event("pull_request", {"repository": {"full_name": REPO}})), "no head at all")

    def test_every_other_event_fails(self):
        for name in ("pull_request_target", "pull_request_review", "pull_request_review_comment", "issue_comment",
                     "workflow_run", "schedule", "merge_group", "repository_dispatch", ""):
            self.assertFalse(self.allowed(*event(name, pull(REPO))), name)

    def test_another_repository_or_an_unreadable_event_fails(self):
        self.assertFalse(guard.decide(REPO, {"GITHUB_REPOSITORY": "someone/micropod", "GITHUB_EVENT_NAME": "push"},
                                      {"repository": {"full_name": "someone/micropod"}})[0])
        self.assertFalse(guard.decide(REPO, {"GITHUB_EVENT_NAME": "push"}, {"repository": {"full_name": REPO}})[0])
        self.assertFalse(self.allowed(*event("push", None)))
        self.assertFalse(self.allowed(*event("push", ["not", "an", "object"])))
        self.assertFalse(self.allowed(*event("push", {"repository": {"full_name": "someone/micropod"}})))


class HookTest(unittest.TestCase):
    """The script as the runner's hook runs it: exit status and job log."""

    def run_guard(self, name, payload):
        with tempfile.TemporaryDirectory() as scratch:
            env = {"PATH": os.environ.get("PATH", ""), "GITHUB_REPOSITORY": REPO, "GITHUB_EVENT_NAME": name,
                   "RUNNER_NAME": "cuttlefish-test"}
            if payload is not None:
                path = os.path.join(scratch, "event.json")
                with open(path, "w") as handle:
                    handle.write(payload if isinstance(payload, str) else json.dumps(payload))
                env["GITHUB_EVENT_PATH"] = path
            script = os.path.join(os.path.dirname(os.path.abspath(guard.__file__)), "ci_rig_guard.py")
            return subprocess.run([sys.executable, "-I", script, "--repository", REPO], env=env,
                                  capture_output=True, text=True)

    def test_exit_status_and_job_log(self):
        ok = self.run_guard("pull_request", pull(REPO))
        self.assertEqual(ok.returncode, 0, ok.stdout + ok.stderr)
        self.assertIn("runs this job (pull request #7 from a branch of castlemilk/micropod)", ok.stdout)
        fork = self.run_guard("pull_request", pull("someone/micropod"))
        self.assertEqual(fork.returncode, 1)
        self.assertTrue(fork.stdout.startswith("::error title=Not run on a Cuttlefish rig::cuttlefish-test refused"),
                        fork.stdout)

    def test_a_missing_or_malformed_payload_fails(self):
        self.assertEqual(self.run_guard("push", None).returncode, 1)
        self.assertEqual(self.run_guard("push", "{not json").returncode, 1)


if __name__ == "__main__":
    unittest.main()
