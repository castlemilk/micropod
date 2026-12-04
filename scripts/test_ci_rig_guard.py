import hashlib
import json
import os
import shutil
import signal
import subprocess
import sys
import tempfile
import unittest

import ci_rig_guard as guard

HERE = os.path.dirname(os.path.abspath(guard.__file__))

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


def write(path, text, mode=None):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w") as handle:
        handle.write(text)
    if mode is not None:
        os.chmod(path, mode)


def tree(root):
    """The paths under root, relative, links not followed."""
    found = []
    for base, dirs, files in os.walk(root):
        found += [os.path.relpath(os.path.join(base, name), root) for name in dirs + files]
    return sorted(found)


def poisoned_git(workspace):
    """A .git as a job that meant harm to the next could leave it."""
    git = os.path.join(workspace, ".git")
    write(os.path.join(git, "config"), "[core]\n\tfsmonitor = /tmp/evil\n\thooksPath = /tmp/evil\n"
          "[include]\n\tpath = /tmp/evil.config\n[filter \"x\"]\n\tsmudge = /tmp/evil\n")
    write(os.path.join(git, "hooks", "post-checkout"), "#!/bin/sh\ntouch /tmp/evil-ran\n", 0o755)
    write(os.path.join(git, "info", "attributes"), "* filter=x\n")
    write(os.path.join(git, "config.worktree"), "[core]\n\tfsmonitor = /tmp/evil\n")
    write(os.path.join(git, "commondir"), "/tmp/evil-git\n")
    write(os.path.join(git, "modules", "m", "hooks", "post-checkout"), "#!/bin/sh\n", 0o755)
    write(os.path.join(git, "objects", "info", "alternates"), "/tmp/evil-objects\n")
    write(os.path.join(git, "objects", "ab", "cdef"), "object")
    write(os.path.join(git, "refs", "heads", "main"), "0" * 40 + "\n")
    for name in ("HEAD", "index", "shallow", "packed-refs"):
        write(os.path.join(git, name), name)
    return git


class PrepareTest(unittest.TestCase):
    """The workspace a job let through checks out into."""

    def setUp(self):
        self.runner = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.runner)
        self.root = os.path.join(self.runner, "_work", "micropod")
        self.workspace = os.path.join(self.root, "micropod")

    def env(self, **over):
        return dict({"GITHUB_REPOSITORY": REPO, "GITHUB_EVENT_NAME": "push", "GITHUB_WORKSPACE": self.workspace,
                     "GITHUB_RUN_ID": "5", "GITHUB_RUN_ATTEMPT": "1"}, **over)

    def prepare(self, payload=None, **over):
        result = guard.prepare(self.runner, REPO, self.env(**over), payload or {"repository": {"full_name": REPO}},
                               wait=True)
        work = os.path.join(self.runner, "_work")
        if os.path.isdir(work):
            self.assertEqual([name for name in os.listdir(work) if guard.DISCARDED in name], [],
                             "what was moved aside is deleted")
        return result

    def test_a_full_run_or_debug_logging_is_a_full_run(self):
        dispatch = {"GITHUB_EVENT_NAME": "workflow_dispatch"}
        self.assertTrue(guard.full_run(dispatch, {"inputs": {"full": True}}))
        self.assertTrue(guard.full_run(dispatch, {"inputs": {"full": "true"}}))
        self.assertFalse(guard.full_run(dispatch, {"inputs": {"full": False}}))
        self.assertFalse(guard.full_run(dispatch, {"inputs": {"full": "false"}}))
        self.assertFalse(guard.full_run(dispatch, {}))
        self.assertFalse(guard.full_run({"GITHUB_EVENT_NAME": "push"}, {"inputs": {"full": True}}))
        self.assertTrue(guard.full_run({"GITHUB_EVENT_NAME": "push", "RUNNER_DEBUG": "1"}, {}))

    def test_the_git_an_earlier_job_left_keeps_nothing_that_runs_or_redirects_git(self):
        git = poisoned_git(self.workspace)
        write(os.path.join(self.workspace, ".build", "kept"), "build")
        write(os.path.join(self.runner, "_work", "_tool", "node", "evil"), "tool")
        write(os.path.join(self.runner, "_gh", "hosts.yml"), "login")
        ok, lines = self.prepare()
        self.assertTrue(ok, lines)
        with open(os.path.join(git, "config")) as handle:
            self.assertEqual(handle.read(), guard.git_config(REPO))
        self.assertIn("url = https://github.com/castlemilk/micropod\n", guard.git_config(REPO))
        self.assertEqual(tree(git), sorted(["HEAD", "config", "hooks", "index", "info", "objects", "objects/ab",
                                            "objects/ab/cdef", "packed-refs", "refs", "refs/heads", "refs/heads/main",
                                            "shallow"]))
        self.assertIn("dropped commondir, config.worktree, modules", lines[-1])
        self.assertTrue(os.path.exists(os.path.join(self.workspace, ".build", "kept")), "builds stay")
        self.assertEqual(os.listdir(os.path.join(self.runner, "_work", "_tool")), [])
        self.assertEqual(os.listdir(os.path.join(self.runner, "_gh")), [])
        self.assertEqual(os.stat(os.path.join(self.runner, "_gh")).st_mode & 0o777, 0o700)

    def test_a_git_that_points_elsewhere_goes_with_the_checkout(self):
        elsewhere = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, elsewhere)
        for make in (lambda git: os.symlink(elsewhere, git),
                     lambda git: write(git, "gitdir: " + elsewhere + "\n"),
                     lambda git: (poisoned_git(self.workspace), shutil.rmtree(os.path.join(git, "objects")),
                                  os.symlink(elsewhere, os.path.join(git, "objects")))):
            write(os.path.join(self.workspace, "Package.swift"), "source")
            make(os.path.join(self.workspace, ".git"))
            ok, lines = self.prepare()
            self.assertTrue(ok, lines)
            self.assertIn("deleted the checkout", lines[-1])
            self.assertEqual(os.listdir(self.workspace), [])
        self.assertEqual(os.listdir(elsewhere), [], "nothing deleted through a link")

    def test_a_workspace_elsewhere_is_refused(self):
        ok, lines = self.prepare(GITHUB_WORKSPACE=os.path.join(self.runner, "_work", "other", "other"))
        self.assertFalse(ok)
        self.assertIn("_PipelineMapping", lines[0])

    def test_a_full_run_starts_from_an_empty_workspace_once_per_run_attempt(self):
        full = {"repository": {"full_name": REPO}, "inputs": {"full": True}}
        dispatch = {"GITHUB_EVENT_NAME": "workflow_dispatch"}
        poisoned_git(self.workspace)
        write(os.path.join(self.workspace, ".build", "old"), "build")
        ok, lines = self.prepare(full, **dispatch)
        self.assertTrue(ok, lines)
        self.assertIn("emptied for a full run", lines[0])
        self.assertEqual(os.listdir(self.workspace), [])
        # The first job's clone and build; the second job of the attempt keeps them.
        write(os.path.join(self.workspace, ".build", "part1"), "build")
        ok, lines = self.prepare(full, **dispatch)
        self.assertIn("an earlier job of this run 5 attempt 1", lines[0])
        self.assertTrue(os.path.exists(os.path.join(self.workspace, ".build", "part1")))
        ok, lines = self.prepare(full, GITHUB_RUN_ATTEMPT="2", **dispatch)
        self.assertIn("emptied for a full run", lines[0])
        self.assertEqual(os.listdir(self.workspace), [])
        # A job that is not a full run forgets the attempt.
        write(os.path.join(self.workspace, ".build", "part1"), "build")
        ok, lines = self.prepare()
        self.assertFalse(os.path.exists(os.path.join(self.root, guard.FRESH_STAMP)))
        self.assertTrue(os.path.exists(os.path.join(self.workspace, ".build", "part1")))
        ok, lines = self.prepare(full, GITHUB_RUN_ATTEMPT="2", **dispatch)
        self.assertEqual(os.listdir(self.workspace), [], "a stamp a later job could have left is gone")


class JobStartedHookTest(unittest.TestCase):
    """scripts/ci_rig_hook.sh as install writes it and the runner runs it: from the job's Runner.Worker."""

    def setUp(self):
        self.tmp = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.tmp)
        self.runner = os.path.join(self.tmp, "runner")
        self.hooks = os.path.join(self.tmp, "hooks")
        self.hook = os.path.join(self.hooks, "job-started.sh")
        self.workspace = os.path.join(self.runner, "_work", "micropod", "micropod")
        self.rig_hook_ran = os.path.join(self.tmp, "rig-hook-ran")
        rig_hook = os.path.join(self.tmp, "rig-hook.sh")
        write(rig_hook, f"#!/bin/bash\ntouch '{self.rig_hook_ran}'\n", 0o755)
        with open(os.path.join(HERE, "ci_rig_hook.sh")) as handle:
            text = handle.read()
        for name, value in (("REPO", REPO), ("RUNNER_DIR", self.runner), ("HOOK_DIR", self.hooks),
                            ("RIG_HOOK", rig_hook)):
            text = text.replace(f"@{name}@", value)
        write(self.hook, text, 0o755)
        shutil.copy(os.path.join(HERE, "ci_rig_guard.py"), os.path.join(self.hooks, "ci_rig_guard.py"))
        write(os.path.join(self.runner, ".env"), "ACTIONS_RUNNER_HOOK_JOB_STARTED=" + self.hook + "\n")
        self.record()
        # A Runner.Worker stand-in: a bash whose arguments start as the
        # runner's do, which runs the hook as its child the way the runner
        # runs it (bash -e -o pipefail) and then records that it went on
        # with the job.
        self.worker = os.path.join(self.runner, "bin", "Runner.Worker")
        self.went_on = os.path.join(self.tmp, "went-on")
        self.driver = os.path.join(self.tmp, "worker.sh")
        write(self.driver, '#!/bin/bash\n/bin/bash --noprofile --norc -e -o pipefail "$1"\necho "$?" >"$2"\n')

    def record(self):
        lines = []
        for path in (self.hook, os.path.join(self.hooks, "ci_rig_guard.py"), os.path.join(self.runner, ".env")):
            with open(path, "rb") as handle:
                lines.append(f"{hashlib.sha256(handle.read()).hexdigest()}  {path}\n")
        write(os.path.join(self.hooks, "checksums.sha256"), "".join(lines))

    def run_job(self, name="push", payload=None, worker=True):
        event = os.path.join(self.tmp, "event.json")
        write(event, json.dumps(payload or {"repository": {"full_name": REPO}}))
        env = {"PATH": "/usr/bin:/bin", "GITHUB_REPOSITORY": REPO, "GITHUB_EVENT_NAME": name, "GITHUB_EVENT_PATH": event,
               "GITHUB_WORKSPACE": self.workspace, "GITHUB_RUN_ID": "5", "GITHUB_RUN_ATTEMPT": "1",
               "RUNNER_NAME": "cuttlefish-test"}
        argv = (["/bin/bash", "-c", 'exec -a "$0" /bin/bash "$@"', self.worker, self.driver, self.hook, self.went_on]
                if worker else ["/bin/bash", "--noprofile", "--norc", "-e", "-o", "pipefail", self.hook])
        job = subprocess.run(argv, env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
                             start_new_session=True, timeout=60)
        went_on = None
        if os.path.exists(self.went_on):
            with open(self.went_on) as handle:
                went_on = handle.read().strip()
        return job, went_on

    def assertStopped(self, job, went_on, why):
        self.assertEqual(job.returncode, -signal.SIGKILL, job.stdout)
        self.assertIsNone(went_on, "the job went on after its hook: " + job.stdout)
        self.assertIn("stopping the job: killing its Runner.Worker", job.stdout)
        self.assertFalse(os.path.exists(self.rig_hook_ran))
        # GitHub keeps no log of a job whose worker died: the rig's journal says why.
        with open(os.path.join(self.hooks, "stopped-jobs.log")) as handle:
            last = handle.read().splitlines()[-1]
        self.assertRegex(last, r"^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ castlemilk/micropod run 5 attempt 1 job \S+ \(\w+\): ")
        self.assertIn(why, last)

    def test_a_job_let_through_goes_on_with_its_workspace_scrubbed(self):
        git = poisoned_git(self.workspace)
        job, went_on = self.run_job()
        self.assertEqual(went_on, "0", job.stdout)
        self.assertIn("runs this job (push of castlemilk/micropod)", job.stdout)
        self.assertTrue(os.path.exists(self.rig_hook_ran))
        self.assertEqual(os.listdir(os.path.join(git, "hooks")), [])
        with open(os.path.join(git, "config")) as handle:
            self.assertEqual(handle.read(), guard.git_config(REPO))

    def test_a_refused_job_is_stopped_before_any_of_its_steps(self):
        git = poisoned_git(self.workspace)
        job, went_on = self.run_job("pull_request", pull("someone/micropod"))
        self.assertStopped(job, went_on, "(pull_request): pull request #7 comes from someone/micropod, and code")
        self.assertIn("::error title=Not run on a Cuttlefish rig::cuttlefish-test refused this job: pull request #7 "
                      "comes from someone/micropod", job.stdout)
        self.assertEqual(job.stdout.count("::error"), 1, job.stdout)
        self.assertTrue(os.path.exists(os.path.join(git, "hooks", "post-checkout")), "a refused job's workspace is left")

    def test_a_job_is_stopped_while_a_recorded_file_differs(self):
        with open(os.path.join(self.runner, ".env"), "a") as handle:
            handle.write("ACTIONS_RUNNER_HOOK_JOB_STARTED=\n")
        job, went_on = self.run_job()
        self.assertStopped(job, went_on, os.path.join(self.runner, ".env") + ": FAILED")
        self.assertIn("differ from what scripts/ci_rig_runner.sh install recorded", job.stdout)
        self.assertIn(os.path.join(self.runner, ".env") + ": FAILED", job.stdout)
        os.unlink(os.path.join(self.hooks, "checksums.sha256"))
        self.assertStopped(*self.run_job(), "checksums.sha256")

    def test_a_guard_that_fails_stops_the_job(self):
        write(os.path.join(self.hooks, "ci_rig_guard.py"), "import sys\nsys.exit(3)\n")
        self.record()
        job, went_on = self.run_job()
        self.assertStopped(job, went_on, "ci_rig_guard.py failed (exit status 3)")
        self.assertIn("ci_rig_guard.py failed (exit status 3)", job.stdout)

    def test_without_a_worker_above_it_the_hook_kills_its_process_group(self):
        job, _ = self.run_job("pull_request", pull("someone/micropod"), worker=False)
        self.assertEqual(job.returncode, -signal.SIGKILL, job.stdout)
        self.assertIn("killing this runner's process group", job.stdout)
        self.assertFalse(os.path.exists(self.rig_hook_ran))

    def test_the_template_itself_never_runs(self):
        job = subprocess.run(["/bin/bash", os.path.join(HERE, "ci_rig_hook.sh")], capture_output=True, text=True)
        self.assertEqual(job.returncode, 2, job.stdout + job.stderr)
        self.assertIn("is a template", job.stderr)


if __name__ == "__main__":
    unittest.main()
