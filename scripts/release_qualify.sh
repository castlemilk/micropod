#!/usr/bin/env bash
# Qualify Micropod vX.Y.Z on master's head: dispatches release.yml with
# qualification_version, which reserves tag vX.Y.Z, builds, signs, notarizes
# and verifies the payload, and leaves a draft "vX.Y.Z — qualification only"
# carrying qualification-source.txt and qualification-appcast.xml. Nothing
# becomes public and no feed changes until the draft's reviewed record is
# published (scripts/release_record.sh, then scripts/release_publish.sh).
#
# Resumable: if this commit's draft already exists it only finds the run that
# built it; if a qualification run of this commit is still going it waits for
# that run instead of dispatching another. The run ID is handed on to
# scripts/release_record.sh.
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
        -h | --help) sed -n '2,15p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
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

# shellcheck source=scripts/release_lib.sh
source "$(dirname "$0")/release_lib.sh"

for tool in git gh jq; do
    command -v "$tool" >/dev/null 2>&1 || { echo "!! missing required tool: $tool" >&2; exit 1; }
done

BRANCH="$(git branch --show-current)"
[ "$BRANCH" = "master" ] || { echo "!! qualify from master (current branch: $BRANCH)" >&2; exit 1; }
[ -z "$(git status --porcelain)" ] || { echo "!! working tree is dirty; commit or clean changes first" >&2; exit 1; }
git fetch origin master --tags --quiet
LOCAL_SHA="$(git rev-parse HEAD)"
[ "$LOCAL_SHA" = "$(git rev-parse origin/master)" ] || { echo "!! local master is not origin/master" >&2; exit 1; }
STATE="$(release_state_file "$TAG" qualification-run)"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/micropod-qualify.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

# is_qualified_draft <release-listing.json>: one release named TAG, a draft of
# LOCAL_SHA carrying qualification-source.txt.
is_qualified_draft() {
    jq -es --arg tag "$TAG" --arg sha "$LOCAL_SHA" '
        add | map(select(.tag_name == $tag)) | length == 1 and (.[0].draft == true) and (.[0].target_commitish == $sha)
        and any(.[0].assets[]; .name == "qualification-source.txt")' "$1" >/dev/null
}

# hand_on <run-id>: leave the qualification run for scripts/release_record.sh.
hand_on() {
    printf '%s\n' "$1" >"$STATE"
    echo "==> $TAG is qualified as a draft (run $1). Next: scripts/release_record.sh $VERSION"
}

# release.yml refuses all of these too, but only after a macOS runner starts.
gh_retry api --paginate "repos/$REPO/releases?per_page=100" >"$WORK/releases.json"
if jq -es --arg tag "$TAG" 'add | any(.[]; .tag_name == $tag)' "$WORK/releases.json" >/dev/null; then
    if is_qualified_draft "$WORK/releases.json"; then
        # Resume: the qualification already finished; find the run that built it.
        jq -s --arg tag "$TAG" 'add | map(select(.tag_name == $tag))[0]' "$WORK/releases.json" >"$WORK/release.json"
        gh_retry api "repos/$REPO/actions/workflows/release.yml/runs?event=workflow_dispatch&head_sha=$LOCAL_SHA&per_page=50" >"$WORK/runs.json"
        RUN_ID="$(release_pick_qualification_run "$WORK/runs.json" "$LOCAL_SHA" "$(release_drafted_at "$WORK/release.json")")"
        [ -n "$RUN_ID" ] || { echo "!! $TAG is qualified, but its run could not be told apart; pass --run <id> to release_record.sh" >&2; exit 1; }
        echo "==> $TAG is already a qualified draft of $LOCAL_SHA; nothing to dispatch"
        hand_on "$RUN_ID"
        exit 0
    fi
    echo "!! $TAG already has a release; a version is qualified once. Choose the next version." >&2
    exit 1
fi
TAG_RESERVED=0
if TAG_LINE="$(git ls-remote --exit-code origin "refs/tags/$TAG" "refs/tags/$TAG^{}")"; then
    TAG_SHA="$(printf '%s\n' "$TAG_LINE" | awk 'NR==1 { direct=$1 } /\^\{\}$/ { peeled=$1 } END { print peeled ? peeled : direct }')"
    [ "$TAG_SHA" = "$LOCAL_SHA" ] || { echo "!! $TAG is already tagged at $TAG_SHA" >&2; exit 1; }
    TAG_RESERVED=1
fi
release_ci_passed "$REPO" "$LOCAL_SHA" || {
    echo "!! ci.yml has not passed on $LOCAL_SHA; qualification requires it" >&2
    exit 1
}

HVF_RUN_ID="$(gh variable get MICROPOD_HVF_RUN_ID -R "$REPO" 2>/dev/null || true)"
HVF_SHA="$(gh variable get MICROPOD_HVF_PAYLOAD_SHA256 -R "$REPO" 2>/dev/null || true)"
[ -n "$HVF_RUN_ID" ] && [ -n "$HVF_SHA" ] || {
    echo "!! MICROPOD_HVF_RUN_ID / MICROPOD_HVF_PAYLOAD_SHA256 not set; run 'task release:hvf' first" >&2
    exit 1
}
gh_retry api "repos/$REPO/actions/runs/$HVF_RUN_ID" | jq -e --arg sha "$LOCAL_SHA" '
    .head_sha == $sha and .status == "completed" and .conclusion == "success"' >/dev/null || {
    echo "!! MICROPOD_HVF_RUN_ID ($HVF_RUN_ID) is not a successful run for $LOCAL_SHA; run 'task release:hvf' first" >&2
    exit 1
}

# Resume: a release.yml dispatch of this commit that is still going and runs
# the build job (a publication run skips it) is this qualification, once the
# tag it reserves names this commit. Wait for it rather than dispatching again.
RUN_ID=""
gh_retry api "repos/$REPO/actions/workflows/release.yml/runs?event=workflow_dispatch&head_sha=$LOCAL_SHA&per_page=20" \
    --jq '.workflow_runs[] | select(.status != "completed") | .id' >"$WORK/active.txt"
while read -r run; do
    [ -n "$run" ] || continue
    build="$(gh_retry run view "$run" -R "$REPO" --json jobs --jq '[.jobs[] | select(.name == "release")][0] | .conclusion // .status // "pending"')"
    [ "$build" != skipped ] || continue
    if [ "$TAG_RESERVED" -ne 1 ]; then
        echo "!! release.yml run $(release_run_url "$REPO" "$run") is building $LOCAL_SHA, but $TAG is not reserved there (yet): it may qualify another version. Rerun in a minute, or once it finishes." >&2
        exit 1
    fi
    RUN_ID="$run"
    echo "==> Qualification run $RUN_ID of $LOCAL_SHA is already going; waiting for it instead of dispatching"
    break
done <"$WORK/active.txt"

if [ -z "$RUN_ID" ]; then
    echo "==> Dispatching qualification of $TAG at $LOCAL_SHA"
    PREV_ID="$(release_latest_run_id "$REPO" release.yml)"
    DISPATCHED=1
    gh workflow run release.yml -R "$REPO" --ref master -f qualification_version="$TAG" \
        -f hvf_run_id="$HVF_RUN_ID" -f hvf_payload_sha256="$HVF_SHA" || {
        DISPATCHED=0
        echo "!! the dispatch call failed; looking for a run it may have started anyway" >&2
    }
    if [ "$WATCH" -eq 0 ]; then
        [ "$DISPATCHED" -eq 1 ] || exit 1
        echo "==> Dispatched (not watching). Rerun this command to wait for it, then: scripts/release_record.sh $VERSION"
        exit 0
    fi
    RUN_ID="$(release_find_new_run "$REPO" release.yml "$LOCAL_SHA" workflow_dispatch "$PREV_ID")"
    [ -n "$RUN_ID" ] || { echo "!! could not locate the qualification run for $TAG; rerun this command" >&2; exit 1; }
elif [ "$WATCH" -eq 0 ]; then
    echo "==> Not watching. Rerun this command to wait for $(release_run_url "$REPO" "$RUN_ID")"
    exit 0
fi
release_wait_run "$REPO" "$RUN_ID"

gh_retry api --paginate "repos/$REPO/releases?per_page=100" >"$WORK/releases.json"
is_qualified_draft "$WORK/releases.json" || {
    echo "!! run $RUN_ID passed but left no qualified draft $TAG at $LOCAL_SHA" >&2
    exit 1
}
hand_on "$RUN_ID"
