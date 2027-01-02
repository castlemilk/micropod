import hashlib
import json
import os
import shutil
import signal
import subprocess
import sys
import tempfile
import time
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

    def test_release_only_allows_only_master_dispatch_and_version_tags(self):
        repo_payload = {"repository": {"full_name": REPO}}
        ok, _ = guard.decide(REPO, dict(ENV, GITHUB_EVENT_NAME="workflow_dispatch", GITHUB_REF="refs/heads/master"),
                             repo_payload, release_only=True)
        self.assertTrue(ok)
        ok, _ = guard.decide(REPO, dict(ENV, GITHUB_EVENT_NAME="push", GITHUB_REF="refs/tags/v0.25.0"),
                             repo_payload, release_only=True)
        self.assertTrue(ok)
        for bad_env, bad_payload in (
            (dict(ENV, GITHUB_EVENT_NAME="pull_request", GITHUB_REF="refs/pull/1/merge"), pull(REPO)),
            (dict(ENV, GITHUB_EVENT_NAME="push", GITHUB_REF="refs/heads/master"), repo_payload),
            (dict(ENV, GITHUB_EVENT_NAME="workflow_dispatch", GITHUB_REF="refs/heads/feature"), repo_payload),
            (dict(ENV, GITHUB_EVENT_NAME="push", GITHUB_REF="refs/tags/not-a-release"), repo_payload),
        ):
            allowed, _ = guard.decide(REPO, bad_env, bad_payload, release_only=True)
            self.assertFalse(allowed, bad_env)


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


def git(cwd, *args, config=os.devnull):
    """git, with no configuration of the machine it runs on but `config`."""
    env = {"PATH": "/usr/bin:/bin", "HOME": cwd, "GIT_CONFIG_GLOBAL": config, "GIT_CONFIG_NOSYSTEM": "1"}
    return subprocess.run(["git", "-c", "user.name=t", "-c", "user.email=t@t", *args], cwd=cwd, env=env,
                          check=True, capture_output=True, text=True)


def checkout(workspace):
    """A checkout of one commit, as an earlier job leaves it."""
    os.makedirs(workspace, exist_ok=True)
    git(workspace, "init", "-q")
    write(os.path.join(workspace, "Package.swift"), "// tracked\n")
    git(workspace, "add", "Package.swift")
    git(workspace, "commit", "-q", "-m", "one")
    return os.path.join(workspace, ".git")


def poisoned_git(workspace):
    """A checkout as a job that meant harm to the next could leave it."""
    git_dir = checkout(workspace)
    write(os.path.join(git_dir, "config"), "[core]\n\tfsmonitor = /tmp/evil\n\thooksPath = /tmp/evil\n"
          "[include]\n\tpath = /tmp/evil.config\n[filter \"x\"]\n\tsmudge = /tmp/evil\n")
    write(os.path.join(git_dir, "hooks", "post-checkout"), "#!/bin/sh\ntouch /tmp/evil-ran\n", 0o755)
    write(os.path.join(git_dir, "info", "attributes"), "* filter=x\n")
    write(os.path.join(git_dir, "config.worktree"), "[core]\n\tfsmonitor = /tmp/evil\n")
    write(os.path.join(git_dir, "commondir"), "/tmp/evil-git\n")
    write(os.path.join(git_dir, "modules", "m", "hooks", "post-checkout"), "#!/bin/sh\n", 0o755)
    write(os.path.join(git_dir, "objects", "info", "alternates"), "/tmp/evil-objects\n")
    # Untracked: attributes that would hand every file to the rig user's LFS filter.
    write(os.path.join(workspace, ".gitattributes"), "* filter=lfs diff=lfs merge=lfs\n")
    write(os.path.join(workspace, "Sources", "x", ".gitattributes"), "* filter=lfs\n")
    write(os.path.join(workspace, "junk.txt"), "junk\n")
    return git_dir


class PrepareTest(unittest.TestCase):
    """The workspace a job let through checks out into."""

    def setUp(self):
        self.runner = os.path.realpath(tempfile.mkdtemp())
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

    def test_only_debug_logging_empties_the_workspace(self):
        dispatch = {"GITHUB_EVENT_NAME": "workflow_dispatch"}
        self.assertFalse(guard.full_run(dispatch, {"inputs": {"full": True}}))
        self.assertFalse(guard.full_run(dispatch, {"inputs": {"full": "true"}}))
        self.assertFalse(guard.full_run(dispatch, {"inputs": {"full": False}}))
        self.assertFalse(guard.full_run(dispatch, {}))
        self.assertFalse(guard.full_run({"GITHUB_EVENT_NAME": "push"}, {"inputs": {"full": True}}))
        self.assertTrue(guard.full_run({"GITHUB_EVENT_NAME": "push", "RUNNER_DEBUG": "1"}, {}))
        self.assertTrue(guard.full_run({"GITHUB_EVENT_NAME": "workflow_dispatch", "RUNNER_DEBUG": "1"}, {}))

    def test_the_git_an_earlier_job_left_keeps_nothing_that_runs_or_redirects_git(self):
        git_dir = poisoned_git(self.workspace)
        write(os.path.join(self.workspace, ".build", "kept"), "build")
        write(os.path.join(self.workspace, "vmm", "target", "kept"), "build")
        write(os.path.join(self.runner, "_work", "_tool", "node", "evil"), "tool")
        write(os.path.join(self.runner, "_gh", "hosts.yml"), "login")
        ok, lines = self.prepare()
        self.assertTrue(ok, lines)
        with open(os.path.join(git_dir, "config")) as handle:
            self.assertEqual(handle.read(), guard.git_config(REPO))
        self.assertIn("url = https://github.com/castlemilk/micropod\n", guard.git_config(REPO))
        self.assertEqual(sorted(os.listdir(git_dir)),
                         sorted(["HEAD", "config", "description", "hooks", "index", "info", "logs", "objects", "refs"]))
        self.assertEqual(os.listdir(os.path.join(git_dir, "hooks")) + os.listdir(os.path.join(git_dir, "info")), [])
        self.assertNotIn("info", os.listdir(os.path.join(git_dir, "objects")), "no alternates")
        self.assertIn("dropped ", lines[-1])
        for dropped_name in ("COMMIT_EDITMSG", "commondir", "config.worktree", "modules"):
            self.assertIn(dropped_name, lines[-1])
        # git clean, in the scrubbed .git: what the commit does not track goes, but the builds.
        self.assertEqual(sorted(os.listdir(self.workspace)), [".build", ".git", "Package.swift", "vmm"])
        self.assertIn("removed what git does not track but .build and vmm/target", lines[-1])
        self.assertTrue(os.path.exists(os.path.join(self.workspace, ".build", "kept")), "builds stay")
        self.assertTrue(os.path.exists(os.path.join(self.workspace, "vmm", "target", "kept")), "builds stay")
        self.assertEqual(git(self.workspace, "status", "--porcelain").stdout, "?? .build/\n?? vmm/\n",
                         "a checkout git still reads, its tracked files as committed")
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

    def test_git_reads_the_runners_own_empty_configuration(self):
        marker = os.path.join(self.runner, "fsmonitor-ran")
        monitor = os.path.join(self.runner, "monitor.sh")
        write(monitor, f"#!/bin/sh\ntouch '{marker}'\nexit 1\n", 0o755)
        planted = f"[core]\n\tfsmonitor = {monitor}\n[filter \"lfs\"]\n\tprocess = {monitor}\n"
        checkout(self.workspace)
        # What a job could leave in git's global configuration does run git's fsmonitor ...
        write(os.path.join(self.runner, "planted"), planted)
        git(self.workspace, "status", config=os.path.join(self.runner, "planted"))
        self.assertTrue(os.path.exists(marker), "the planted configuration works")
        os.unlink(marker)
        # ... and the hook starts every job with GIT_CONFIG_GLOBAL empty, both the
        # rig user's ~/.gitconfig (HOME) and the runner's own planted.
        for path in (os.path.join(self.runner, guard.GITCONFIG), os.path.join(self.runner, ".gitconfig")):
            write(path, planted)
        ok, lines = self.prepare()
        self.assertTrue(ok, lines)
        self.assertFalse(os.path.exists(marker), "the hook's git clean ran a planted fsmonitor")
        gitconfig = os.path.join(self.runner, guard.GITCONFIG)
        self.assertEqual(os.path.getsize(gitconfig), 0)
        self.assertEqual(os.stat(gitconfig).st_mode & 0o777, 0o600)
        env = guard.git_env(self.runner)
        self.assertEqual((env["GIT_CONFIG_GLOBAL"], env["GIT_CONFIG_NOSYSTEM"]), (gitconfig, "1"))
        # A link there is replaced, not written through.
        elsewhere = os.path.join(self.runner, "elsewhere")
        write(elsewhere, planted)
        os.unlink(gitconfig)
        os.symlink(elsewhere, gitconfig)
        self.prepare()
        self.assertFalse(os.path.islink(gitconfig))
        with open(elsewhere) as handle:
            self.assertEqual(handle.read(), planted)

    def test_a_work_directory_that_is_or_passes_through_a_link_is_refused(self):
        outside = os.path.realpath(tempfile.mkdtemp())
        self.addCleanup(shutil.rmtree, outside)
        write(os.path.join(outside, "_tool", "node", "kept"), "kept")
        write(os.path.join(outside, "micropod", "micropod", "kept"), "kept")
        os.symlink(outside, os.path.join(self.runner, "_work"))
        ok, lines = self.prepare()
        self.assertFalse(ok)
        self.assertIn(f"leads to {outside}", lines[0])
        self.assertEqual(tree(outside), ["_tool", "_tool/node", "_tool/node/kept", "micropod", "micropod/micropod",
                                         "micropod/micropod/kept"], "nothing outside the runner is touched")
        # The runner's directory reached through a link.
        os.unlink(os.path.join(self.runner, "_work"))
        link = os.path.join(outside, "runner-link")
        os.symlink(self.runner, link)
        ok, lines = guard.prepare(link, REPO, self.env(GITHUB_WORKSPACE=os.path.join(link, "_work", "micropod",
                                                                                    "micropod")),
                                  {"repository": {"full_name": REPO}}, wait=True)
        self.assertFalse(ok)
        self.assertIn("not a link or under one", lines[0])

    def test_a_workspace_elsewhere_is_refused(self):
        ok, lines = self.prepare(GITHUB_WORKSPACE=os.path.join(self.runner, "_work", "other", "other"))
        self.assertFalse(ok)
        self.assertIn("_PipelineMapping", lines[0])

    def test_a_debug_run_starts_from_an_empty_workspace_once_per_run_and_full_dispatch_keeps_builds(self):
        full = {"repository": {"full_name": REPO}, "inputs": {"full": True}}
        dispatch = {"GITHUB_EVENT_NAME": "workflow_dispatch"}
        poisoned_git(self.workspace)
        write(os.path.join(self.workspace, ".build", "warm"), "build")
        # A full dispatch runs every job while preserving warm builds and still scrubbing .git.
        ok, lines = self.prepare(full, **dispatch)
        self.assertTrue(ok, lines)
        self.assertTrue(os.path.exists(os.path.join(self.workspace, ".build", "warm")))
        # Debug logging empties the workspace once per run ID, shared across parts and rerun attempts.
        ok, lines = self.prepare(full, RUNNER_DEBUG="1", **dispatch)
        self.assertTrue(ok, lines)
        self.assertIn("emptied for a debug run", lines[0])
        self.assertEqual(os.listdir(self.workspace), [])
        write(os.path.join(self.workspace, ".build", "part1"), "build")
        ok, lines = self.prepare(full, RUNNER_DEBUG="1", **dispatch)
        self.assertIn("an earlier job of this run 5", lines[0])
        self.assertTrue(os.path.exists(os.path.join(self.workspace, ".build", "part1")))
        ok, lines = self.prepare(full, GITHUB_RUN_ATTEMPT="2", RUNNER_DEBUG="1", **dispatch)
        self.assertIn("an earlier job of this run 5", lines[0])
        self.assertTrue(os.path.exists(os.path.join(self.workspace, ".build", "part1")))
        # A new workflow run ID empties again under RUNNER_DEBUG=1.
        ok, lines = self.prepare(full, GITHUB_RUN_ID="6", RUNNER_DEBUG="1", **dispatch)
        self.assertIn("emptied for a debug run", lines[0])
        self.assertEqual(os.listdir(self.workspace), [])
        # A non-debug job forgets the stamp.
        write(os.path.join(self.workspace, ".build", "part1"), "build")
        ok, lines = self.prepare()
        self.assertFalse(os.path.exists(os.path.join(self.root, guard.FRESH_STAMP)))
        self.assertTrue(os.path.exists(os.path.join(self.workspace, ".build", "part1")))
        ok, lines = self.prepare(full, GITHUB_RUN_ID="6", RUNNER_DEBUG="1", **dispatch)
        self.assertEqual(os.listdir(self.workspace), [], "a stamp a later job could have left is gone")

    def test_release_only_prepare_cleans_builds_every_job(self):
        checkout(self.workspace)
        write(os.path.join(self.workspace, ".build", "stale"), "old")
        write(os.path.join(self.workspace, "vmm", "target", "stale"), "old")
        ok, lines = guard.prepare(self.runner, REPO, self.env(GITHUB_EVENT_NAME="workflow_dispatch", GITHUB_REF="refs/heads/master"),
                                  {"repository": {"full_name": REPO}}, wait=True, release_only=True)
        self.assertTrue(ok, lines)
        self.assertFalse(os.path.exists(os.path.join(self.workspace, ".build")))
        self.assertFalse(os.path.exists(os.path.join(self.workspace, "vmm")))
        self.assertIn("removed all untracked files including builds", lines[-1])


class JobStartedHookTest(unittest.TestCase):
    """scripts/ci_rig_hook.sh as install writes it and the runner runs it: from the job's Runner.Worker."""

    def setUp(self):
        self.tmp = os.path.realpath(tempfile.mkdtemp())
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

    def start_job(self, name="push", payload=None, worker=True):
        event = os.path.join(self.tmp, "event.json")
        write(event, json.dumps(payload or {"repository": {"full_name": REPO}}))
        env = {"PATH": "/usr/bin:/bin", "GITHUB_REPOSITORY": REPO, "GITHUB_EVENT_NAME": name, "GITHUB_EVENT_PATH": event,
               "GITHUB_WORKSPACE": self.workspace, "GITHUB_RUN_ID": "5", "GITHUB_RUN_ATTEMPT": "1",
               "RUNNER_NAME": "cuttlefish-test"}
        argv = (["/bin/bash", "-c", 'exec -a "$0" /bin/bash "$@"', self.worker, self.driver, self.hook, self.went_on]
                if worker else ["/bin/bash", "--noprofile", "--norc", "-e", "-o", "pipefail", self.hook])
        return subprocess.Popen(argv, env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
                                start_new_session=True)

    def run_job(self, name="push", payload=None, worker=True):
        started = self.start_job(name, payload, worker)
        stdout, _ = started.communicate(timeout=60)
        return self.finished(started, stdout)

    def finished(self, started, stdout):
        job = subprocess.CompletedProcess(started.args, started.returncode, stdout)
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

    def test_a_cancel_does_not_end_the_hook_before_it_stops_the_job(self):
        # A guard slow to refuse, and the runner cancelling the step meanwhile
        # (a job's timeout-minutes, which the workflow sets): SIGINT, then
        # SIGTERM, to the hook's shell, as the runner's ProcessInvoker sends them.
        ready = os.path.join(self.tmp, "guard-ready")
        write(os.path.join(self.hooks, "ci_rig_guard.py"),
              f"import pathlib, time\npathlib.Path({ready!r}).touch()\ntime.sleep(2)\n"
              "print('::error title=Not run on a Cuttlefish rig::x refused this job: slow')\n"
              "raise SystemExit(1)\n")
        self.record()
        started = self.start_job()
        hook = None
        for _ in range(100):
            if os.path.exists(ready):
                table = subprocess.run(["ps", "-A", "-o", "pid=,ppid=,args="], capture_output=True, text=True).stdout
                hook = next((int(line.split()[0]) for line in table.splitlines()
                             if len(line.split()) > 2 and int(line.split()[1]) == started.pid and self.hook in line), None)
                if hook:
                    break
            time.sleep(0.05)
        self.assertIsNotNone(hook, "the hook never reached ci_rig_guard.py")
        for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
            os.kill(hook, sig)
        stdout, _ = started.communicate(timeout=60)
        self.assertStopped(*self.finished(started, stdout), "slow")

    def test_the_worker_of_a_runner_that_updated_itself_is_found(self):
        # After an update the runner's bin is a link to bin.<version>, which the
        # worker's command line may name.
        os.makedirs(os.path.join(self.runner, "bin.2.999.0"))
        os.symlink("bin.2.999.0", os.path.join(self.runner, "bin"))
        for worker in ("bin.2.999.0", "bin"):
            self.worker = os.path.join(self.runner, worker, "Runner.Worker")
            job, went_on = self.run_job("pull_request", pull("someone/micropod"))
            self.assertStopped(job, went_on, "comes from someone/micropod")

    def test_the_template_itself_never_runs(self):
        job = subprocess.run(["/bin/bash", os.path.join(HERE, "ci_rig_hook.sh")], capture_output=True, text=True)
        self.assertEqual(job.returncode, 2, job.stdout + job.stderr)
        self.assertIn("is a template", job.stderr)


if __name__ == "__main__":
    unittest.main()
