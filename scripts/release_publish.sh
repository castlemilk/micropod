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
# shellcheck source=scripts/release_lib.sh
source "$ROOT/scripts/release_lib.sh"
for tool in git gh jq; do
    command -v "$tool" >/dev/null 2>&1 || { echo "!! missing required tool: $tool" >&2; exit 1; }
done

git fetch origin master --quiet
HEAD_SHA="$(git rev-parse origin/master)"
git cat-file -e "origin/master:$RECORD" 2>/dev/null || {
    echo "!! $RECORD is not on origin/master; merge the reviewed record first, as scripts/release_record.sh $VERSION writes it" >&2
    exit 1
}
POLICY="$(git show "origin/master:$RECORD" | jq -r .policy)"
CHANNEL=stable
[ "$POLICY" = workload-preserving-candidate ] && CHANNEL=qualification
# A record-only commit passes ci.yml in about a minute (its record check;
# the code it does not change was tested on an ancestor). Wait for a run
# still going rather than failing.
release_ci_passed "$REPO" "$HEAD_SHA" || {
    echo "!! ci.yml has not passed on origin/master ($HEAD_SHA); publication requires it" >&2
    exit 1
}

# Resume: a publication of this version from this commit (so to this feed)
# that is still going, however long it has waited for its approval, is
# waited for rather than dispatched again; one that succeeded is verified.
# Only when every earlier one concluded otherwise, or there is none, is a
# run dispatched.
EXISTING="$(release_publication_run "$REPO" "$HEAD_SHA" "$TAG")" || {
    echo "!! could not tell whether a publication of $TAG from $HEAD_SHA is already going; nothing dispatched, rerun this command" >&2
    exit 1
}
if [ -n "$EXISTING" ]; then
    read -r RUN_ID RUN_STATUS _ <<<"$EXISTING"
    if [ "$RUN_STATUS" = completed ]; then
        echo "==> Publication run $RUN_ID of $TAG ($POLICY -> $CHANNEL feed) from master $HEAD_SHA already succeeded; verifying instead of dispatching"
    else
        echo "==> Publication run $RUN_ID of $TAG ($POLICY -> $CHANNEL feed) from master $HEAD_SHA is already $RUN_STATUS; waiting for it instead of dispatching"
    fi
    if [ "$WATCH" -eq 0 ]; then
        echo "==> Not watching. Rerun without --no-watch to wait for $(release_run_url "$REPO" "$RUN_ID") and verify, or: scripts/release_verify.sh --channel $CHANNEL $VERSION"
        exit 0
    fi
else
    echo "==> Dispatching publication of $TAG ($POLICY -> $CHANNEL feed) from master $HEAD_SHA"
    PREV_ID="$(release_latest_run_id "$REPO" release.yml)"
    DISPATCHED=1
    gh workflow run release.yml -R "$REPO" --ref master -f publication_version="$TAG" || {
        DISPATCHED=0
        echo "!! the dispatch call failed; looking for a run it may have started anyway" >&2
    }
    if [ "$WATCH" -eq 0 ]; then
        [ "$DISPATCHED" -eq 1 ] || exit 1
        echo "==> Dispatched (not watching). Rerun without --no-watch to wait for it and verify, or: scripts/release_verify.sh --channel $CHANNEL $VERSION"
        exit 0
    fi
    RUN_ID="$(release_find_new_run "$REPO" release.yml "$HEAD_SHA" workflow_dispatch "$PREV_ID")"
    [ -n "$RUN_ID" ] || { echo "!! could not locate the publication run for $TAG; rerun this command" >&2; exit 1; }
fi
echo "==> Publication run $RUN_ID (approve the release-publication deployment if it waits)"
# If this wait gives up, rerunning this command finds the run and waits again.
release_wait_run "$REPO" "$RUN_ID"
# Pages deploys after the feed commit; give it time.
bash "$ROOT/scripts/release_verify.sh" --repo "$REPO" --channel "$CHANNEL" --wait 900 "$VERSION"
