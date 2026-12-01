#!/usr/bin/env bash
# Dispatch and watch Micropod's HVF runtime + base-disk workflow on master,
# compute the exact micropod-hvf-runtime.tgz SHA-256, and pin the repository
# variables MICROPOD_HVF_RUN_ID and MICROPOD_HVF_PAYLOAD_SHA256 for release.yml.
#
# Usage:
#   scripts/release_hvf_runtime.sh [--repo <owner/repo>] [--ref <branch>]
#       [--kernel-url <https-url>] [--kernel-sha256 <sha256>] [--no-pin]
set -euo pipefail

REPO="${MICROPOD_REPO:-castlemilk/micropod}"
REF="${MICROPOD_RELEASE_REF:-master}"
KERNEL_URL="${KERNEL_URL:-https://storage.googleapis.com/cuttlefish-downloads/micropod/kernels/7.3.5-micropod-cc-5a3cb6b86c7b/vmlinux-hvf}"
KERNEL_SHA256="${KERNEL_SHA256:-5a3cb6b86c7bdf12edf034a6fcacf54e02fca88d21d0eff42b1870413a757735}"
PIN_VARS=1

while [ $# -gt 0 ]; do
    case "$1" in
        --repo) REPO="$2"; shift 2 ;;
        --ref) REF="$2"; shift 2 ;;
        --kernel-url) KERNEL_URL="$2"; shift 2 ;;
        --kernel-sha256) KERNEL_SHA256="$2"; shift 2 ;;
        --no-pin) PIN_VARS=0; shift ;;
        -h | --help) sed -n '2,9p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
        *) echo "!! unknown option: $1" >&2; exit 2 ;;
    esac
done

for tool in git gh jq shasum; do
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

echo "==> Dispatching hvf-runtime.yml on $REPO@$REF ($LOCAL_SHA)"
echo "    kernel: $KERNEL_URL"
echo "    sha256: $KERNEL_SHA256"

# Record the latest run ID before dispatch so we unambiguously pick the new run.
PREV_ID="$(gh run list -R "$REPO" --workflow hvf-runtime.yml --limit 1 --json databaseId --jq '.[0].databaseId // 0')"

gh workflow run hvf-runtime.yml -R "$REPO" --ref "$REF" \
    -f "kernel_url=$KERNEL_URL" \
    -f "kernel_sha256=$KERNEL_SHA256"

RUN_ID=""
for _ in $(seq 1 30); do
    candidate="$(gh run list -R "$REPO" --workflow hvf-runtime.yml --commit "$LOCAL_SHA" --limit 5 \
        --json databaseId,event --jq "[.[] | select(.event == \"workflow_dispatch\" and .databaseId > $PREV_ID)][0].databaseId // empty")"
    if [ -n "$candidate" ]; then
        RUN_ID="$candidate"
        break
    fi
    sleep 2
done
[ -n "$RUN_ID" ] || { echo "!! could not locate newly dispatched hvf-runtime.yml run" >&2; exit 1; }

echo "==> Watching hvf-runtime.yml run $RUN_ID"
gh run watch "$RUN_ID" -R "$REPO" --exit-status

TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/micropod-hvf-pin.XXXXXX")"
trap 'rm -rf "$TMP_DIR"' EXIT

echo "==> Downloading micropod-hvf-runtime artifact from run $RUN_ID to verify SHA-256"
gh run download "$RUN_ID" -R "$REPO" -n micropod-hvf-runtime -D "$TMP_DIR"
ARCHIVE="$TMP_DIR/micropod-hvf-runtime.tgz"
[ -f "$ARCHIVE" ] || { echo "!! micropod-hvf-runtime.tgz missing in artifact" >&2; exit 1; }

PAYLOAD_SHA256="$(shasum -a 256 "$ARCHIVE" | awk '{print $1}')"
echo "==> Verified HVF runtime payload:"
echo "    MICROPOD_HVF_RUN_ID=$RUN_ID"
echo "    MICROPOD_HVF_PAYLOAD_SHA256=$PAYLOAD_SHA256"

if [ "$PIN_VARS" -eq 1 ]; then
    gh variable set MICROPOD_HVF_RUN_ID -R "$REPO" --body "$RUN_ID"
    gh variable set MICROPOD_HVF_PAYLOAD_SHA256 -R "$REPO" --body "$PAYLOAD_SHA256"
    echo "==> Pinned repository variables on $REPO for commit $LOCAL_SHA"
fi
