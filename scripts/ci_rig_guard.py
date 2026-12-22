#!/usr/bin/env python3
"""Decide, on a Cuttlefish rig runner, whether a job runs, and prepare its workspace.

ci.yml sends its macOS jobs to the owner's rigs (self-hosted runners
labelled micropod-ci) only for a push, a workflow_dispatch, or a pull
request from a branch of this repository, and to GitHub's hosted runners
otherwise. That routing lives in the workflow, and a fork's pull request
runs the workflow as the fork wrote it: it can name the rig's labels
itself. So the rig runner's job-started hook (scripts/ci_rig_hook.sh,
which scripts/ci_rig_runner.sh installs with this outside any checkout)
runs this before the job's first step. It lets a job through only when the
event GitHub sent the runner is

- a push or a workflow_dispatch of this repository, or
- a pull_request whose head is a branch of this repository.

Everything else is refused: a fork's pull request, every other event, a job
of another repository, and an event it cannot read. A refusal exits 1, and
the hook then kills the job's Runner.Worker. The exit alone would not stop
the job: the runner fails a job whose hook fails, but still runs its
`if: always()` steps and its actions' pre steps.

    python3 -I scripts/ci_rig_guard.py --repository castlemilk/micropod [--runner-dir DIR]

With --runner-dir (the hook passes it), a job let through gets the runner's
persistent workspace prepared before its checkout runs git there. The
runner keeps one work directory, and checkout (clean: false) runs git in
the .git an earlier job left, with git's global configuration, which
would run that .git's hooks and any core.fsmonitor, filter or include an
earlier job configured, and apply the attributes of a .gitattributes it
left untracked, before scripts/ci_rig_workspace.sh cleans anything. So:

- <runner>/_work must be the runner's own directory, not a link or under
  one, and this job's workspace must be <runner>/_work/<name>/<name>:
  nothing here deletes outside the runner;
- the workspace's .git keeps only HEAD, refs, objects (not objects/info,
  where alternates point at other object stores), the index, logs and
  shallow; hooks and info start empty and config is rewritten to what
  checkout writes. A .git that is a file or a link, or holds a link, goes
  with the whole checkout;
- git's global configuration is <runner>/_gitconfig, which starts empty
  (the runner's .env sets GIT_CONFIG_GLOBAL to it, and GIT_CONFIG_NOSYSTEM),
  so no job's git reads the rig user's ~/.gitconfig, which any job can
  write, or the system's;
- then git clean -ffdx (keeping .build and vmm/target), with that
  configuration, removes what the commit does not track: an untracked
  .gitattributes among it;
- _work/_tool (the tool cache: macos-scripts' setup-node downloads node
  into it again each time) and the gh configuration (GH_CONFIG_DIR,
  <runner>/_gh) start empty. Keeping the tool cache would need a check that
  nothing in it changed, and setup-node keeps no record of what it
  unpacked to check against: only downloading it again would tell;
- a re-run with debug logging gets an empty workspace: a fresh clone, no
  builds. Once per workflow run: build-test's second part or a failed-job
  rerun on the same runner keeps what an earlier job of that run checked out
  and built. A workflow_dispatch with full=true runs every job while keeping
  the incremental .build and vmm/target caches (ci_rig_workspace.sh still
  invalidates .build on any TOOLCHAIN or INPUTS change, and release.yml builds
  the shipping binary from scratch on macos-26).

What goes is moved aside at once and deleted in the background (sweep).

That keeps checkout's git from running what an earlier job left in the
workspace or in git's configuration. It keeps nothing else: an earlier
job could have changed what runs from the rig user's home, the tools on
the runner's PATH included, and what the checkout holds (its objects and
index, .build and vmm/target, which reach later jobs by design, except
through a full run) is no more trustworthy than that job was.
"""
import argparse
import json
import os
import shutil
import subprocess
import sys
import time

TRUSTED_EVENTS = ("push", "workflow_dispatch")
MAX_PAYLOAD = 16 << 20
# What of a .git survives from one job to the next. Everything else goes:
# config, hooks, info, config.worktree, commondir, modules, worktrees, ...
GIT_KEEP = ("HEAD", "objects", "refs", "packed-refs", "index", "logs", "shallow",
            "FETCH_HEAD", "ORIG_HEAD", "description")
FRESH_STAMP = ".ci-rig-fresh-clone"
# git's global configuration for the runner's jobs (GIT_CONFIG_GLOBAL).
GITCONFIG = "_gitconfig"
# What discard moves aside in _work, for sweep to delete.
DISCARDED = ".ci-rig-discarded-"


def same(a, b) -> bool:
    """GitHub repository names compare without case."""
    return isinstance(a, str) and isinstance(b, str) and a.lower() == b.lower()


def decide(repository: str, env: dict, payload, release_only: bool = False) -> tuple:
    """(allowed, reason) for the job `env` (its GITHUB_* variables) describes."""
    repo = env.get("GITHUB_REPOSITORY", "")
    if not same(repo, repository):
        return False, f"this runner serves {repository}, not {repo or 'a job without GITHUB_REPOSITORY'}"
    event = env.get("GITHUB_EVENT_NAME", "")
    if not isinstance(payload, dict):
        return False, f"the {event or 'unnamed'} event's payload could not be read"
    named = (payload.get("repository") or {}).get("full_name")
    if not same(named, repository):
        return False, f"the {event or 'unnamed'} event names repository {named or 'none'}"
    if release_only:
        ref = env.get("GITHUB_REF", "")
        if event == "workflow_dispatch" and ref == "refs/heads/master":
            return True, f"release workflow_dispatch of {repository} on {ref}"
        if event == "push" and ref.startswith("refs/tags/v"):
            return True, f"release tag push {ref} of {repository}"
        return False, (f"a {event or 'unnamed'} event on {ref or 'unknown ref'} never runs on a release-signing rig "
                       f"(only master workflow_dispatch or v* tag push)")
    if event in TRUSTED_EVENTS:
        return True, f"{event} of {repository}"
    if event == "pull_request":
        pull = payload.get("pull_request") or {}
        head = ((pull.get("head") or {}).get("repo") or {}).get("full_name")
        number = pull.get("number", "?")
        if same(head, repository):
            return True, f"pull request #{number} from a branch of {repository}"
        return False, (f"pull request #{number} comes from {head or 'a deleted repository'}, "
                       f"and code from a fork never runs on a rig")
    return False, f"a {event or 'unnamed'} event never runs on a rig"


def full_run(env: dict, payload) -> bool:
    """ci.yml's CLEAN_BUILD: a re-run with debug logging empties the workspace."""
    return env.get("RUNNER_DEBUG") == "1"


def git_config(repository: str) -> str:
    """The .git/config actions/checkout writes (persist-credentials: false)."""
    return ("[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = false\n"
            "\tlogallrefupdates = true\n\tignorecase = true\n\tprecomposeunicode = true\n"
            f"[remote \"origin\"]\n\turl = https://github.com/{repository}\n"
            "\tfetch = +refs/heads/*:refs/remotes/origin/*\n[gc]\n\tauto = 0\n")


def remove(path: str) -> None:
    """Delete a file, link or directory tree, following no link."""
    if os.path.islink(path) or (os.path.lexists(path) and not os.path.isdir(path)):
        os.unlink(path)
    elif os.path.isdir(path):
        shutil.rmtree(path)


def fresh_dir(path: str, mode: int = 0o755) -> None:
    remove(path)
    os.makedirs(path, mode=mode)
    os.chmod(path, mode)


def discard(path: str) -> None:
    """Empty a directory at once: move it aside (sweep deletes it) and leave an empty one."""
    if os.path.islink(path) or (os.path.lexists(path) and not os.path.isdir(path)):
        os.unlink(path)
    elif os.path.isdir(path) and os.listdir(path):
        os.rename(path, f"{path}{DISCARDED}{os.getpid()}-{time.time_ns()}")
    os.makedirs(path, exist_ok=True)


def sweep(work: str, wait: bool = False):
    """Delete what discard moved aside, in a process of its own: a tool cache or a
    checkout with its builds takes a loaded rig tens of seconds to delete, and
    the job need not wait. Without the runner's RUNNER_TRACKING_ID, the runner
    leaves it running when the job ends; what it leaves, the next job's sweep
    deletes."""
    old = sorted(os.path.join(work, name) for name in os.listdir(work) if DISCARDED in name)
    if not old:
        return None
    rm = subprocess.Popen(["/bin/rm", "-rf", "--", *old], cwd="/", env={"PATH": "/usr/bin:/bin"},
                          stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                          start_new_session=True)
    if wait:
        rm.wait()
    return rm


def scrub_git(workspace: str, repository: str) -> str:
    """Leave the workspace's .git nothing that runs code or points git elsewhere; say what was done."""
    git = os.path.join(workspace, ".git")
    if not os.path.lexists(git):
        return "no checkout yet"
    linked = [name for name in GIT_KEEP if os.path.islink(os.path.join(git, name))]
    if os.path.islink(git) or not os.path.isdir(git) or linked:
        fresh_dir(workspace)
        why = f"holds links ({', '.join(linked)})" if linked else "is not a directory"
        return f"deleted the checkout, whose .git {why}"
    dropped = sorted(name for name in os.listdir(git) if name not in GIT_KEEP)
    for name in dropped:
        remove(os.path.join(git, name))
    remove(os.path.join(git, "objects", "info"))
    os.mkdir(os.path.join(git, "hooks"))
    os.mkdir(os.path.join(git, "info"))
    with open(os.path.join(git, "config"), "w", encoding="utf-8") as handle:
        handle.write(git_config(repository))
    unknown = [name for name in dropped if name not in ("config", "hooks", "info")]
    return "reset .git's config, hooks and info" + (f", dropped {', '.join(unknown)}" if unknown else "")


def git_env(runner_dir: str) -> dict:
    """The git configuration the runner's jobs get (its .env): an empty global one, no system one."""
    return {"PATH": "/usr/bin:/bin:/usr/sbin:/sbin", "HOME": runner_dir,
            "GIT_CONFIG_GLOBAL": os.path.join(runner_dir, GITCONFIG), "GIT_CONFIG_NOSYSTEM": "1",
            "GIT_TERMINAL_PROMPT": "0", "LC_ALL": "C"}


def clean_untracked(workspace: str, runner_dir: str, keep_builds: bool = True) -> str:
    """git clean -ffdx (optionally keeping .build and vmm/target), in the scrubbed .git; say what was done."""
    if not os.path.isdir(os.path.join(workspace, ".git")):
        return ""
    cmd = ["git", "-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null", "clean", "-ffdxq"]
    if keep_builds:
        cmd.extend(["-e", "/.build", "-e", "/vmm/target"])
    try:
        subprocess.run(cmd,
                       cwd=workspace, env=git_env(runner_dir), check=True, timeout=600,
                       stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
    except (OSError, subprocess.SubprocessError) as error:
        detail = getattr(error, "stderr", b"") or b""
        fresh_dir(workspace)
        return f"; deleted the checkout: git clean failed ({detail.decode(errors='replace').strip() or error})"
    if keep_builds:
        return "; removed what git does not track but .build and vmm/target"
    return "; removed all untracked files including builds"


def read(path: str) -> str:
    try:
        with open(path, encoding="utf-8") as handle:
            return handle.read().strip()
    except OSError:
        return ""


def prepare(runner_dir: str, repository: str, env: dict, payload, wait: bool = False, release_only: bool = False) -> tuple:
    """(ok, lines): the runner's workspace made ready for this job's checkout."""
    name = repository.split("/")[-1]
    work = os.path.join(runner_dir, "_work")
    root = os.path.join(work, name)
    workspace = os.path.join(root, name)
    real = os.path.realpath(work)
    if os.path.islink(work) or real != os.path.normpath(work):
        return False, [f"{work} leads to {real}: the runner's work directory must be its own, not a link "
                       f"or under one (delete it to reset it)"]
    given = env.get("GITHUB_WORKSPACE", "")
    if os.path.normpath(given or "/") != os.path.normpath(workspace):
        return False, [f"this job's workspace is {given or 'unset'}, not {workspace} "
                       f"(the runner's _work/_PipelineMapping decides it; delete {work} to reset it)"]
    fresh_dir(os.path.join(runner_dir, "_gh"), 0o700)
    gitconfig = os.path.join(runner_dir, GITCONFIG)
    remove(gitconfig)
    os.close(os.open(gitconfig, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600))
    discard(os.path.join(work, "_tool"))
    for path in (root, workspace):
        if os.path.islink(path) or (os.path.lexists(path) and not os.path.isdir(path)):
            remove(path)
    lines = []
    stamp = os.path.join(root, FRESH_STAMP)
    run_key = f"run {env['GITHUB_RUN_ID']}" if env.get("GITHUB_RUN_ID") else ""
    if full_run(env, payload):
        if run_key and read(stamp) == run_key:
            lines.append(f"workspace: the fresh clone an earlier job of this {run_key} made")
        else:
            discard(root)
            os.makedirs(workspace, exist_ok=True)
            if run_key:
                with open(stamp, "w", encoding="utf-8") as handle:
                    handle.write(run_key + "\n")
            lines.append("workspace: emptied for a debug run (a fresh clone, no builds)")
    else:
        remove(stamp)
    os.makedirs(workspace, exist_ok=True)
    scrubbed = scrub_git(workspace, repository)
    cleaned = clean_untracked(workspace, runner_dir, keep_builds=not release_only)
    lines.append(f"workspace: {scrubbed}{cleaned}; _work/_tool and gh's and git's configuration emptied")
    sweep(work, wait)
    return True, lines


def load(path: str):
    if not path:
        return None
    try:
        if os.path.getsize(path) > MAX_PAYLOAD:
            return None
        with open(path, encoding="utf-8") as handle:
            return json.load(handle)
    except (OSError, ValueError):
        return None


def main(argv) -> int:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--repository", required=True, help="owner/name this runner serves")
    parser.add_argument("--runner-dir", help="the runner's directory: prepare its workspace for a job let through")
    parser.add_argument("--release-only", action="store_true",
                        help="allow only master workflow_dispatch and v* tag pushes, and always clean builds")
    args = parser.parse_args(argv)
    release_only = args.release_only or os.environ.get("CI_RIG_RELEASE_ONLY") == "1"
    payload = load(os.environ.get("GITHUB_EVENT_PATH", ""))
    allowed, reason = decide(args.repository, os.environ, payload, release_only=release_only)
    runner = os.environ.get("RUNNER_NAME", "this rig runner")
    if not allowed:
        print(f"::error title=Not run on a Cuttlefish rig::{runner} refused this job: {reason}. "
              "Only pushes, dispatches and pull requests from branches of this repository run on the rigs; "
              "anything else runs on GitHub's hosted runners (ci.yml's changes job).")
        return 1
    print(f"cuttlefish rig {runner}: runs this job ({reason})")
    if args.runner_dir:
        try:
            ok, lines = prepare(args.runner_dir, args.repository, os.environ, payload, release_only=release_only)
        except OSError as error:
            ok, lines = False, [f"its workspace could not be prepared: {error}"]
        if not ok:
            print(f"::error title=Not run on a Cuttlefish rig::{runner} refused this job: {'; '.join(lines)}")
            return 1
        print("\n".join(lines))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
