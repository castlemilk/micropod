#!/usr/bin/env bash
# A Cuttlefish rig runner's checkout before a ci.yml job: the self-hosted
# runners of scripts/ci_rig_runner.sh keep one work directory each, so the
# checkout persists from job to job with the builds in it. ci.yml checks out
# without clean (its git clean -ffdx would delete the builds) and this
# removes what earlier jobs left instead, keeping .build (build-test) and
# vmm/target (vmm-rust).
#
#   bash scripts/ci_rig_workspace.sh            the checkout only
#   bash scripts/ci_rig_workspace.sh swift      and decide on .build
#   bash scripts/ci_rig_workspace.sh vmm        and decide on vmm/target
#
# swift keeps .build only when it was built with this job's toolchain and
# untracked build inputs (TOOLCHAIN and INPUTS from scripts/ci_swift_env.sh,
# recorded in .build/ci-rig-build): a header, Package.swift or
# Package.resolved change, or a new Xcode, builds from scratch, as it
# restores no cache on a hosted runner. CLEAN_BUILD=true (a full dispatch,
# the release gate, or a re-run with debug logging) deletes the build in
# either mode. What was decided goes to $GITHUB_ENV as RIG_BUILD.
#
# It fails first when this job's processes tag the files they create with
# com.apple.provenance (macOS provenance tracking, which a hosted runner
# never has): the Swift tests that check a copy's extended attributes or run
# a copied executable fail there. The runner's PATH decides which bash, git
# and python3 a job runs (scripts/ci_rig_runner.sh).
set -euo pipefail
cd "$(dirname "$0")/.."
mode="${1:-}"

probe="$(mktemp "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/ci-rig-provenance.XXXXXX")"
if xattr -p com.apple.provenance "$probe" >/dev/null 2>&1; then
    rm -f "$probe"
    echo "::error title=Rig runner tags files with com.apple.provenance::This job's processes (its shell is ${BASH:-bash}) tag what they create, which no hosted runner does and some tests fail on. Reinstall the runner (scripts/ci_rig_runner.sh install puts macOS's own tools first on its PATH) and delete its work directory, whose files carry the tag."
    exit 1
fi
rm -f "$probe"

git clean -ffdx -q -e /.build -e /vmm/target

note() {
    echo "$1"
    [ -z "${GITHUB_ENV:-}" ] || echo "RIG_BUILD=$1" >>"$GITHUB_ENV"
}

case "$mode" in
'') ;;
swift)
    : "${TOOLCHAIN:?run scripts/ci_swift_env.sh first}" "${INPUTS:?run scripts/ci_swift_env.sh first}"
    key="toolchain $TOOLCHAIN inputs $INPUTS"
    stamp=.build/ci-rig-build
    reason=""
    if [ "${CLEAN_BUILD:-false}" = true ]; then
        reason="a full run or a re-run with debug logging builds from scratch"
    elif [ ! -d .build ]; then
        reason="no build on this runner yet"
    elif [ ! -f "$stamp" ]; then
        reason="the build on this runner has no record of its inputs"
    elif [ "$(cat "$stamp")" != "$key" ]; then
        reason="the toolchain or the untracked build inputs changed (was: $(cat "$stamp"))"
    fi
    if [ -n "$reason" ]; then
        # The record first: a job cancelled while deleting leaves no record,
        # so the next one deletes the rest.
        rm -f "$stamp"
        rm -rf .build
        mkdir .build
        echo "$key" >"$stamp"
        note "clean build: $reason"
    else
        note "incremental build on the runner's .build ($key)"
    fi
    ;;
vmm)
    if [ "${CLEAN_BUILD:-false}" = true ]; then
        rm -rf vmm/target
        note "clean build: a full run or a re-run with debug logging builds from scratch"
    elif [ -d vmm/target ]; then
        note "incremental build on the runner's vmm/target"
    else
        note "clean build: no build on this runner yet"
    fi
    ;;
*)
    echo "usage: $0 [swift|vmm]" >&2
    exit 2
    ;;
esac
