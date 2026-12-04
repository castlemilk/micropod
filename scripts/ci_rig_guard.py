#!/usr/bin/env python3
"""Fail, on a Cuttlefish rig runner, every job that a fork could have written.

ci.yml sends its macOS jobs to the owner's rigs (self-hosted runners
labelled micropod-ci) only for a push, a workflow_dispatch, or a pull
request from a branch of this repository, and to GitHub's hosted runners
otherwise. That routing lives in the workflow, and a fork's pull request
runs the workflow as the fork wrote it: it can name the rig's labels
itself. So this runs on the rig, as the runner's job-started hook
(ACTIONS_RUNNER_HOOK_JOB_STARTED, installed by scripts/ci_rig_runner.sh
outside any checkout, before the job's first step) and lets a job through
only when the event GitHub sent the runner is

- a push or a workflow_dispatch of this repository, or
- a pull_request whose head is a branch of this repository.

Everything else fails: a fork's pull request, every other event, a job of
another repository, and an event it cannot read. A hook that exits non-zero
fails the job at "Set up runner", before checkout.

    python3 -I scripts/ci_rig_guard.py --repository castlemilk/micropod
"""
import argparse
import json
import os
import sys

TRUSTED_EVENTS = ("push", "workflow_dispatch")
MAX_PAYLOAD = 16 << 20


def same(a, b) -> bool:
    """GitHub repository names compare without case."""
    return isinstance(a, str) and isinstance(b, str) and a.lower() == b.lower()


def decide(repository: str, env: dict, payload) -> tuple:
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
    args = parser.parse_args(argv)
    allowed, reason = decide(args.repository, os.environ, load(os.environ.get("GITHUB_EVENT_PATH", "")))
    runner = os.environ.get("RUNNER_NAME", "this rig runner")
    if allowed:
        print(f"cuttlefish rig {runner}: runs this job ({reason})")
        return 0
    print(f"::error title=Not run on a Cuttlefish rig::{runner} refused this job: {reason}. "
          "Only pushes, dispatches and pull requests from branches of this repository run on the rigs; "
          "anything else runs on GitHub's hosted runners (ci.yml's changes job).")
    return 1


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
