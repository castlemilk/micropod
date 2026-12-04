#!/usr/bin/env bash
# Cut a Micropod release tag (vX.Y.Z) on master after verifying clean tree,
# origin/master sync, and a matching successful same-commit HVF runtime pin.
#
# A tag build publishes a GitHub Release (and makes it Latest) that NO update
# feed offers: neither appcast lists it, so Sparkle, `micropod update` and
# `cuttle micropod upgrade` without --version never see it, and the version can
# never be qualified afterwards (qualification refuses an existing release).
# Feed-reachable releases go through `task release:all` (qualify -> record ->
# publish). This script therefore requires --no-feed.
#
# Usage:
#   scripts/release_cut.sh [--repo <owner/repo>] [--no-watch] --no-feed <X.Y.Z>
set -euo pipefail

REPO="${MICROPOD_REPO:-castlemilk/micropod}"
WATCH=1
NO_FEED=0
VERSION=""

while [ $# -gt 0 ]; do
    case "$1" in
        --repo) REPO="$2"; shift 2 ;;
        --no-watch) WATCH=0; shift ;;
        --no-feed) NO_FEED=1; shift ;;
        -h | --help) sed -n '2,14p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
        -*) echo "!! unknown option: $1" >&2; exit 2 ;;
        *)
            [ -z "$VERSION" ] || { echo "!! provide one version only" >&2; exit 2; }
            VERSION="${1#v}"
            shift
            ;;
    esac
done

if ! [[ "$VERSION" =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]; then
    echo "!! version must be canonical semver X.Y.Z (got '${VERSION}')" >&2
    exit 2
fi
TAG="v${VERSION}"
if [ "$NO_FEED" -ne 1 ]; then
    echo "!! a tag build of $TAG would be on no update feed, and $TAG could never be qualified afterwards." >&2
    echo "!! Use 'task release:all VERSION=$VERSION' (qualify -> record -> publish), or pass --no-feed to cut it anyway." >&2
    exit 2
fi

for tool in git gh jq; do
    command -v "$tool" >/dev/null 2>&1 || { echo "!! missing required tool: $tool" >&2; exit 1; }
done

BRANCH="$(git branch --show-current)"
[ "$BRANCH" = "master" ] || { echo "!! releases must be cut from master (current branch: $BRANCH)" >&2; exit 1; }
[ -z "$(git status --porcelain)" ] || { echo "!! working tree is dirty; commit or clean changes first" >&2; exit 1; }

git fetch origin master --tags --quiet
LOCAL_SHA="$(git rev-parse HEAD)"
REMOTE_SHA="$(git rev-parse origin/master)"
[ "$LOCAL_SHA" = "$REMOTE_SHA" ] || { echo "!! local master ($LOCAL_SHA) != origin/master ($REMOTE_SHA)" >&2; exit 1; }

if git rev-parse -q --verify "refs/tags/$TAG" >/dev/null; then
    echo "!! tag $TAG already exists locally" >&2
    exit 1
fi
if git ls-remote --exit-code origin "refs/tags/$TAG" >/dev/null 2>&1; then
    echo "!! tag $TAG already exists on origin" >&2
    exit 1
fi

HVF_RUN_ID="$(gh variable get MICROPOD_HVF_RUN_ID -R "$REPO" 2>/dev/null || true)"
HVF_SHA="$(gh variable get MICROPOD_HVF_PAYLOAD_SHA256 -R "$REPO" 2>/dev/null || true)"
[ -n "$HVF_RUN_ID" ] && [ -n "$HVF_SHA" ] || {
    echo "!! MICROPOD_HVF_RUN_ID / MICROPOD_HVF_PAYLOAD_SHA256 not set; run 'task release:hvf' first" >&2
    exit 1
}

echo "==> Verifying pinned HVF runtime run $HVF_RUN_ID matches $LOCAL_SHA"
gh api "repos/$REPO/actions/runs/$HVF_RUN_ID" | jq -e --arg sha "$LOCAL_SHA" '
    .head_sha == $sha and .status == "completed" and .conclusion == "success"
' >/dev/null || {
    echo "!! MICROPOD_HVF_RUN_ID ($HVF_RUN_ID) is not a successful run for $LOCAL_SHA; run 'task release:hvf' first" >&2
    exit 1
}

echo "==> Tagging and pushing $TAG at $LOCAL_SHA"
PREV_ID="$(gh run list -R "$REPO" --workflow release.yml --limit 1 --json databaseId --jq '.[0].databaseId // 0')"
git tag -a "$TAG" -m "$TAG"
git push origin "$TAG"

if [ "$WATCH" -eq 0 ]; then
    echo "==> Pushed $TAG (not watching release.yml because --no-watch was passed)"
    exit 0
fi

RUN_ID=""
for _ in $(seq 1 30); do
    candidate="$(gh run list -R "$REPO" --workflow release.yml --limit 5 \
        --json databaseId,headBranch,event --jq "[.[] | select(.event == \"push\" and .headBranch == \"$TAG\" and .databaseId > $PREV_ID)][0].databaseId // empty")"
    if [ -n "$candidate" ]; then
        RUN_ID="$candidate"
        break
    fi
    sleep 2
done
[ -n "$RUN_ID" ] || { echo "!! could not locate release.yml run for $TAG" >&2; exit 1; }

echo "==> Watching release.yml run $RUN_ID for $TAG"
# shellcheck source=scripts/release_lib.sh
source "$(dirname "$0")/release_lib.sh"
release_wait_run "$REPO" "$RUN_ID"
echo "==> Release $TAG completed successfully"
