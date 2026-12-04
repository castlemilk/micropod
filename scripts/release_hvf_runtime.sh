#!/usr/bin/env bash
# Dispatch and watch Micropod's HVF runtime + base-disk workflow on master,
# compute the exact micropod-hvf-runtime.tgz SHA-256, and pin the repository
# variables MICROPOD_HVF_RUN_ID and MICROPOD_HVF_PAYLOAD_SHA256 for release.yml.
#
# Resumable: a successful hvf-runtime.yml run of this commit whose artifact
# carries the requested kernel is reused (the pinned one first), and one
# still going is waited for, instead of dispatching another. --fresh always
# dispatches.
#
# Usage:
#   scripts/release_hvf_runtime.sh [--repo <owner/repo>] [--ref <branch>]
#       [--kernel-url <https-url>] [--kernel-sha256 <sha256>] [--no-pin] [--fresh]
set -euo pipefail

REPO="${MICROPOD_REPO:-castlemilk/micropod}"
REF="${MICROPOD_RELEASE_REF:-master}"
KERNEL_URL="${KERNEL_URL:-https://storage.googleapis.com/cuttlefish-downloads/micropod/kernels/7.3.5-micropod-cc-5a3cb6b86c7b/vmlinux-hvf}"
KERNEL_SHA256="${KERNEL_SHA256:-5a3cb6b86c7bdf12edf034a6fcacf54e02fca88d21d0eff42b1870413a757735}"
PIN_VARS=1
FRESH=0

while [ $# -gt 0 ]; do
    case "$1" in
        --repo) REPO="$2"; shift 2 ;;
        --ref) REF="$2"; shift 2 ;;
        --kernel-url) KERNEL_URL="$2"; shift 2 ;;
        --kernel-sha256) KERNEL_SHA256="$2"; shift 2 ;;
        --no-pin) PIN_VARS=0; shift ;;
        --fresh) FRESH=1; shift ;;
        -h | --help) sed -n '2,13p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
        *) echo "!! unknown option: $1" >&2; exit 2 ;;
    esac
done

# shellcheck source=scripts/release_lib.sh
source "$(dirname "$0")/release_lib.sh"

for tool in git gh jq shasum tar; do
    command -v "$tool" >/dev/null 2>&1 || { echo "!! missing required tool: $tool" >&2; exit 1; }
done

[[ "$KERNEL_URL" == https://* ]] || { echo "!! kernel URL must use https: $KERNEL_URL" >&2; exit 1; }
[[ "$KERNEL_SHA256" =~ ^[0-9a-f]{64}$ ]] || { echo "!! kernel SHA-256 must be 64 lowercase hex chars" >&2; exit 1; }

git fetch origin "$REF" --quiet
LOCAL_SHA="$(git rev-parse HEAD)"
REMOTE_SHA="$(git rev-parse "origin/$REF")"
if [ "$LOCAL_SHA" != "$REMOTE_SHA" ]; then
    echo "!! local HEAD ($LOCAL_SHA) != origin/$REF ($REMOTE_SHA); push master first" >&2
    exit 1
fi

TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/micropod-hvf-pin.XXXXXX")"
trap 'rm -rf "$TMP_DIR"' EXIT
PAYLOAD_SHA256=""

# verify_run <run-id>: downloads the run's micropod-hvf-runtime artifact and
# sets PAYLOAD_SHA256; fails unless its vmlinux-hvf is the requested kernel.
verify_run() {
    local run="$1" dir="$TMP_DIR/$1" archive kernel attempt
    for attempt in 1 2 3; do
        rm -rf "$dir"
        mkdir -p "$dir"
        gh run download "$run" -R "$REPO" -n micropod-hvf-runtime -D "$dir" && break
        [ "$attempt" -lt 3 ] || { echo "!! could not download micropod-hvf-runtime from run $run" >&2; return 1; }
        sleep 5
    done
    archive="$dir/micropod-hvf-runtime.tgz"
    [ -f "$archive" ] || { echo "!! micropod-hvf-runtime.tgz missing in run $run's artifact" >&2; return 1; }
    kernel="$(tar -xzOf "$archive" vmlinux-hvf | shasum -a 256 | awk '{print $1}')"
    if [ "$kernel" != "$KERNEL_SHA256" ]; then
        echo "    run $run ships kernel $kernel, not the requested $KERNEL_SHA256" >&2
        return 1
    fi
    PAYLOAD_SHA256="$(shasum -a 256 "$archive" | awk '{print $1}')"
}

pin() {
    local run="$1"
    echo "==> Verified HVF runtime payload:"
    echo "    MICROPOD_HVF_RUN_ID=$run"
    echo "    MICROPOD_HVF_PAYLOAD_SHA256=$PAYLOAD_SHA256"
    [ "$PIN_VARS" -eq 1 ] || return 0
    if [ "$(gh variable get MICROPOD_HVF_RUN_ID -R "$REPO" 2>/dev/null || true)" = "$run" ] &&
        [ "$(gh variable get MICROPOD_HVF_PAYLOAD_SHA256 -R "$REPO" 2>/dev/null || true)" = "$PAYLOAD_SHA256" ]; then
        echo "==> Already pinned on $REPO for commit $LOCAL_SHA"
        return 0
    fi
    gh variable set MICROPOD_HVF_RUN_ID -R "$REPO" --body "$run"
    gh variable set MICROPOD_HVF_PAYLOAD_SHA256 -R "$REPO" --body "$PAYLOAD_SHA256"
    echo "==> Pinned repository variables on $REPO for commit $LOCAL_SHA"
}

# Resume: the pinned run, then this commit's other dispatched runs, newest
# first. One still going is waited for; a finished one is reused only if it
# succeeded and carries the requested kernel.
if [ "$FRESH" -eq 0 ]; then
    candidates="$(gh_retry api "repos/$REPO/actions/workflows/hvf-runtime.yml/runs?head_sha=$LOCAL_SHA&event=workflow_dispatch&per_page=20" \
        --jq '.workflow_runs | sort_by(-.id)[] | select(.status != "completed" or .conclusion == "success") | .id')"
    pinned="$(gh variable get MICROPOD_HVF_RUN_ID -R "$REPO" 2>/dev/null || true)"
    if [ -n "$pinned" ] && printf '%s\n' "$candidates" | grep -qx "$pinned"; then
        candidates="$(printf '%s\n' "$pinned"; printf '%s\n' "$candidates" | grep -vx "$pinned" || true)"
    fi
    for run in $candidates; do
        echo "==> Found hvf-runtime.yml run $run for $LOCAL_SHA; reusing it if it carries the requested kernel"
        status=0
        release_wait_run "$REPO" "$run" || status=$?
        [ "$status" -ne 2 ] || exit 2
        if [ "$status" -eq 0 ] && verify_run "$run"; then
            pin "$run"
            exit 0
        fi
    done
fi

echo "==> Dispatching hvf-runtime.yml on $REPO@$REF ($LOCAL_SHA)"
echo "    kernel: $KERNEL_URL"
echo "    sha256: $KERNEL_SHA256"

# Record the latest run ID before dispatch so we unambiguously pick the new run.
PREV_ID="$(release_latest_run_id "$REPO" hvf-runtime.yml)"

gh workflow run hvf-runtime.yml -R "$REPO" --ref "$REF" \
    -f "kernel_url=$KERNEL_URL" \
    -f "kernel_sha256=$KERNEL_SHA256" ||
    echo "!! the dispatch call failed; looking for a run it may have started anyway" >&2

RUN_ID="$(release_find_new_run "$REPO" hvf-runtime.yml "$LOCAL_SHA" workflow_dispatch "$PREV_ID")"
[ -n "$RUN_ID" ] || { echo "!! could not locate a newly dispatched hvf-runtime.yml run; rerun this command" >&2; exit 1; }

release_wait_run "$REPO" "$RUN_ID"
verify_run "$RUN_ID"
pin "$RUN_ID"
