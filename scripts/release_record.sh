#!/usr/bin/env bash
# Write docs/qualified-releases/vX.Y.Z.json for a qualified draft: downloads
# the draft's assets and metadata (read-only), finds the qualification run
# that built it, and runs scripts/write_qualified_record.mjs, which pins every
# asset ID, size and SHA-256, the DMG's Sparkle signature, the updater policy
# and the runtime security floor, and checks the result as publication will.
# The record is then reviewed and merged to master like any change.
#
# Policies (the feed each publishes to):
#   workload-preserving-candidate  qualification feed (default)
#   informational                  stable feed, release-page link only; that
#                                  version can never become installable there
#   hvf-v1 | workload-preserving-v1  stable feed, installable; needs --evidence
#
# The qualification run is --run, else the one scripts/release_qualify.sh
# handed on, else the successful release.yml dispatch of the draft's source
# that qualified this version. Whichever it is, it must be a successful
# dispatch whose qualification_version is this version (release_run_dispatch):
# a publication run of the same commit is never taken for it.
#
# Usage:
#   scripts/release_record.sh [--repo <owner/repo>] [--policy P] [--evidence PATH] [--run ID] <X.Y.Z>
set -euo pipefail

REPO="${MICROPOD_REPO:-castlemilk/micropod}"
POLICY=workload-preserving-candidate
EVIDENCE=""
RUN_ID=""
VERSION=""

while [ $# -gt 0 ]; do
    case "$1" in
        --repo) REPO="$2"; shift 2 ;;
        --policy) POLICY="$2"; shift 2 ;;
        --evidence) EVIDENCE="$2"; shift 2 ;;
        --run) RUN_ID="$2"; shift 2 ;;
        -h | --help) sed -n '2,21p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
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
# shellcheck source=scripts/release_lib.sh
source "$ROOT/scripts/release_lib.sh"
for tool in gh jq node shasum; do
    command -v "$tool" >/dev/null 2>&1 || { echo "!! missing required tool: $tool" >&2; exit 1; }
done
WORK="$(mktemp -d "${TMPDIR:-/tmp}/micropod-release-record.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

# Drafts are not served by releases/tags/<tag>: read the listing.
gh_retry api --paginate "repos/$REPO/releases?per_page=100" | jq -es --arg tag "$TAG" 'add | map(select(.tag_name == $tag))' >"$WORK/matches.json"
[ "$(jq length "$WORK/matches.json")" = 1 ] || { echo "!! expected one release named $TAG" >&2; exit 1; }
jq '.[0]' "$WORK/matches.json" >"$WORK/release.json"
jq -e 'any(.assets[]; .name == "qualification-source.txt")' "$WORK/release.json" >/dev/null || {
    echo "!! $TAG is not a qualified draft: a tag build cannot be published to a feed. Qualify the next version." >&2
    exit 1
}
SOURCE="$(jq -r .target_commitish "$WORK/release.json")"

# qualifies <run-id>: whether the run is a successful release.yml dispatch of
# SOURCE whose qualification_version is TAG; leaves it in $WORK/api-run.json.
qualifies() {
    gh_retry api "repos/$REPO/actions/runs/$1" >"$WORK/api-run.json" 2>/dev/null || return 1
    jq -e --arg source "$SOURCE" '.head_sha == $source and .event == "workflow_dispatch"
        and .path == ".github/workflows/release.yml" and .status == "completed" and .conclusion == "success"' \
        "$WORK/api-run.json" >/dev/null || return 1
    [ "$(release_run_dispatch "$REPO" "$1" "$(jq -r '.display_title // ""' "$WORK/api-run.json")")" = "qualification $TAG" ]
}

if [ -n "$RUN_ID" ]; then
    qualifies "$RUN_ID" || { echo "!! run $RUN_ID is not the successful qualification of $TAG at $SOURCE" >&2; exit 1; }
else
    STATE="$(release_state_file "$TAG" qualification-run)"
    if [ -s "$STATE" ]; then
        handed="$(tr -d '[:space:]' <"$STATE")"
        if qualifies "$handed"; then
            RUN_ID="$handed"
            echo "==> Using qualification run $RUN_ID handed on by release_qualify.sh"
        else
            echo "    (ignoring stale hand-off $STATE: run $handed is not the successful qualification of $TAG at $SOURCE)" >&2
        fi
    fi
fi
if [ -z "$RUN_ID" ]; then
    release_qualification_runs "$REPO" "$SOURCE" "$TAG" | awk '$2 == "completed" && $3 == "success" { print $1 }' >"$WORK/runs.txt"
    [ "$(grep -c . "$WORK/runs.txt")" = 1 ] || {
        echo "!! expected one successful qualification of $TAG at $SOURCE, found $(grep -c . "$WORK/runs.txt"): $(tr '\n' ' ' <"$WORK/runs.txt")" >&2
        echo "!! pass --run <id>" >&2
        exit 1
    }
    RUN_ID="$(cat "$WORK/runs.txt")"
    qualifies "$RUN_ID" || { echo "!! run $RUN_ID is not the successful qualification of $TAG at $SOURCE" >&2; exit 1; }
fi
# write_qualified_record.mjs checks the run again, with what it was dispatched for.
jq --arg tag "$TAG" '. + {dispatch: {mode: "qualification", version: $tag}}' "$WORK/api-run.json" >"$WORK/run.json"

mkdir -p "$WORK/assets"
RELEASE_ID="$(jq -r .id "$WORK/release.json")"
ASSET_CACHE="${MICROPOD_RELEASE_ASSET_CACHE:-${XDG_CACHE_HOME:-$HOME/.cache}/micropod-release-assets}/$RELEASE_ID"
mkdir -p "$ASSET_CACHE"
echo "==> Downloading $TAG's assets"
while IFS=$'\t' read -r name asset_id size; do
    cached="$ASSET_CACHE/${asset_id}-${name}"
    if [ -f "$cached" ] && [ "$(wc -c <"$cached" | tr -d ' ')" = "$size" ]; then
        ln -sf "$cached" "$WORK/assets/$name"
        echo "  cached $name"
    else
        part="$cached.part.$$"
        gh_retry api -H "Accept: application/octet-stream" "repos/$REPO/releases/assets/$asset_id" >"$part"
        mv "$part" "$cached"
        ln -sf "$cached" "$WORK/assets/$name"
        echo "  got $name"
    fi
done < <(jq -r '.assets[] | [.name, .id, .size] | @tsv' "$WORK/release.json")

args=(--release "$WORK/release.json" --run "$WORK/run.json" --assets "$WORK/assets" --policy "$POLICY")
[ -z "$EVIDENCE" ] || args+=(--evidence "$EVIDENCE")
node "$ROOT/scripts/write_qualified_record.mjs" "${args[@]}"
cat <<EOF
==> Review docs/qualified-releases/$TAG.json, then merge it to master through a pull request.
    Once ci.yml has passed on that master commit: scripts/release_publish.sh $VERSION
EOF
