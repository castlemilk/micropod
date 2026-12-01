#!/usr/bin/env bash
# Qualify Micropod vX.Y.Z on master's head: dispatches release.yml with
# qualification_version, which reserves tag vX.Y.Z, builds, signs, notarizes
# and verifies the payload, and leaves a draft "vX.Y.Z — qualification only"
# carrying qualification-source.txt and qualification-appcast.xml. Nothing
# becomes public and no feed changes until the draft's reviewed record is
# published (scripts/release_record.sh, then scripts/release_publish.sh).
#
# Usage:
#   scripts/release_qualify.sh [--repo <owner/repo>] [--no-watch] <X.Y.Z>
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

for tool in git gh jq; do
    command -v "$tool" >/dev/null 2>&1 || { echo "!! missing required tool: $tool" >&2; exit 1; }
done

BRANCH="$(git branch --show-current)"
[ "$BRANCH" = "master" ] || { echo "!! qualify from master (current branch: $BRANCH)" >&2; exit 1; }
[ -z "$(git status --porcelain)" ] || { echo "!! working tree is dirty; commit or clean changes first" >&2; exit 1; }
git fetch origin master --tags --quiet
LOCAL_SHA="$(git rev-parse HEAD)"
[ "$LOCAL_SHA" = "$(git rev-parse origin/master)" ] || { echo "!! local master is not origin/master" >&2; exit 1; }

# release.yml refuses all of these too, but only after a macOS runner starts.
RELEASE_TAGS="$(gh api --paginate "repos/$REPO/releases?per_page=100" --jq '.[].tag_name')"
if printf '%s\n' "$RELEASE_TAGS" | grep -qx "$TAG"; then
    echo "!! $TAG already has a release; a version is qualified once. Choose the next version." >&2
    exit 1
fi
if TAG_LINE="$(git ls-remote --exit-code origin "refs/tags/$TAG" "refs/tags/$TAG^{}")"; then
    TAG_SHA="$(printf '%s\n' "$TAG_LINE" | awk 'NR==1 { direct=$1 } /\^\{\}$/ { peeled=$1 } END { print peeled ? peeled : direct }')"
    [ "$TAG_SHA" = "$LOCAL_SHA" ] || { echo "!! $TAG is already tagged at $TAG_SHA" >&2; exit 1; }
fi
gh run list -R "$REPO" --workflow ci.yml --commit "$LOCAL_SHA" --event push --json headSha,status,conclusion --limit 20 |
    jq -e --arg sha "$LOCAL_SHA" 'any(.[]; .headSha == $sha and .status == "completed" and .conclusion == "success")' >/dev/null || {
    echo "!! ci.yml has not passed on $LOCAL_SHA yet; qualification requires it" >&2
    exit 1
}

HVF_RUN_ID="$(gh variable get MICROPOD_HVF_RUN_ID -R "$REPO" 2>/dev/null || true)"
HVF_SHA="$(gh variable get MICROPOD_HVF_PAYLOAD_SHA256 -R "$REPO" 2>/dev/null || true)"
[ -n "$HVF_RUN_ID" ] && [ -n "$HVF_SHA" ] || {
    echo "!! MICROPOD_HVF_RUN_ID / MICROPOD_HVF_PAYLOAD_SHA256 not set; run 'task release:hvf' first" >&2
    exit 1
}
gh api "repos/$REPO/actions/runs/$HVF_RUN_ID" | jq -e --arg sha "$LOCAL_SHA" '
    .head_sha == $sha and .status == "completed" and .conclusion == "success"' >/dev/null || {
    echo "!! MICROPOD_HVF_RUN_ID ($HVF_RUN_ID) is not a successful run for $LOCAL_SHA; run 'task release:hvf' first" >&2
    exit 1
}

echo "==> Dispatching qualification of $TAG at $LOCAL_SHA"
PREV_ID="$(gh run list -R "$REPO" --workflow release.yml --limit 1 --json databaseId --jq '.[0].databaseId // 0')"
gh workflow run release.yml -R "$REPO" --ref master -f qualification_version="$TAG" \
    -f hvf_run_id="$HVF_RUN_ID" -f hvf_payload_sha256="$HVF_SHA"
if [ "$WATCH" -eq 0 ]; then
    echo "==> Dispatched (not watching). Then: scripts/release_record.sh $VERSION"
    exit 0
fi
RUN_ID=""
for _ in $(seq 1 30); do
    RUN_ID="$(gh run list -R "$REPO" --workflow release.yml --event workflow_dispatch --limit 5 \
        --json databaseId,headSha --jq "[.[] | select(.headSha == \"$LOCAL_SHA\" and .databaseId > $PREV_ID)][0].databaseId // empty")"
    [ -n "$RUN_ID" ] && break
    sleep 2
done
[ -n "$RUN_ID" ] || { echo "!! could not locate the qualification run for $TAG" >&2; exit 1; }
echo "==> Watching release.yml run $RUN_ID"
gh run watch "$RUN_ID" -R "$REPO" --exit-status

gh api --paginate "repos/$REPO/releases?per_page=100" | jq -es --arg tag "$TAG" --arg sha "$LOCAL_SHA" '
    add | map(select(.tag_name == $tag)) | length == 1 and (.[0].draft == true) and (.[0].target_commitish == $sha)
    and any(.[0].assets[]; .name == "qualification-source.txt")' >/dev/null || {
    echo "!! run $RUN_ID passed but left no qualified draft $TAG at $LOCAL_SHA" >&2
    exit 1
}
echo "==> $TAG is qualified as a draft (run $RUN_ID). Next: scripts/release_record.sh $VERSION"
