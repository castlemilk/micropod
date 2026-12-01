#!/usr/bin/env bash
# Publish qualified Micropod vX.Y.Z: dispatches release.yml with
# publication_version on master, whose publish-qualified job verifies the
# frozen draft against docs/qualified-releases/vX.Y.Z.json, makes it public,
# creates sdk/go/vX.Y.Z and commits the feed entry its policy names. Then
# verifies the release, and that the feed offers it (scripts/release_verify.sh).
# The release-publication environment may wait for a reviewer's approval.
#
# Usage:
#   scripts/release_publish.sh [--repo <owner/repo>] [--no-watch] <X.Y.Z>
set -euo pipefail

REPO="${MICROPOD_REPO:-castlemilk/micropod}"
WATCH=1
VERSION=""

while [ $# -gt 0 ]; do
    case "$1" in
        --repo) REPO="$2"; shift 2 ;;
        --no-watch) WATCH=0; shift ;;
        -h | --help) sed -n '2,10p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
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
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
RECORD="docs/qualified-releases/$TAG.json"
for tool in git gh jq; do
    command -v "$tool" >/dev/null 2>&1 || { echo "!! missing required tool: $tool" >&2; exit 1; }
done

git fetch origin master --quiet
HEAD_SHA="$(git rev-parse origin/master)"
git cat-file -e "origin/master:$RECORD" 2>/dev/null || {
    echo "!! $RECORD is not on origin/master; merge the reviewed record first (scripts/release_record.sh $VERSION)" >&2
    exit 1
}
POLICY="$(git show "origin/master:$RECORD" | jq -r .policy)"
CHANNEL=stable
[ "$POLICY" = workload-preserving-candidate ] && CHANNEL=qualification
gh run list -R "$REPO" --workflow ci.yml --commit "$HEAD_SHA" --event push --json headSha,status,conclusion --limit 20 |
    jq -e --arg sha "$HEAD_SHA" 'any(.[]; .headSha == $sha and .status == "completed" and .conclusion == "success")' >/dev/null || {
    echo "!! ci.yml has not passed on origin/master ($HEAD_SHA); publication requires it" >&2
    exit 1
}

echo "==> Dispatching publication of $TAG ($POLICY -> $CHANNEL feed) from master $HEAD_SHA"
PREV_ID="$(gh run list -R "$REPO" --workflow release.yml --limit 1 --json databaseId --jq '.[0].databaseId // 0')"
gh workflow run release.yml -R "$REPO" --ref master -f publication_version="$TAG"
if [ "$WATCH" -eq 0 ]; then
    echo "==> Dispatched (not watching). Then: scripts/release_verify.sh --channel $CHANNEL $VERSION"
    exit 0
fi
RUN_ID=""
for _ in $(seq 1 30); do
    RUN_ID="$(gh run list -R "$REPO" --workflow release.yml --event workflow_dispatch --limit 5 \
        --json databaseId,headSha --jq "[.[] | select(.headSha == \"$HEAD_SHA\" and .databaseId > $PREV_ID)][0].databaseId // empty")"
    [ -n "$RUN_ID" ] && break
    sleep 2
done
[ -n "$RUN_ID" ] || { echo "!! could not locate the publication run for $TAG" >&2; exit 1; }
echo "==> Watching release.yml run $RUN_ID (approve the release-publication deployment if it waits)"
gh run watch "$RUN_ID" -R "$REPO" --exit-status
# Pages deploys after the feed commit; give it time.
bash "$ROOT/scripts/release_verify.sh" --repo "$REPO" --channel "$CHANNEL" --wait 900 "$VERSION"
