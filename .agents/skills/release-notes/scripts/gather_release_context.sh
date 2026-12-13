#!/usr/bin/env bash
# Gather verified git, PR, qualified-release, and benchmark context for drafting
# Micropod GitHub Release notes. Read-only: changes nothing in git or on GitHub.
#
# Usage:
#   bash .agents/skills/release-notes/scripts/gather_release_context.sh <version> [prev-tag]
set -euo pipefail

if [ $# -lt 1 ] || [ $# -gt 2 ]; then
  echo "usage: $0 <version> [prev-tag]" >&2
  exit 2
fi

VERSION="${1#v}"
TAG="v${VERSION}"
PREV_TAG="${2:-}"

ROOT="$(git rev-parse --show-toplevel)"
cd "$ROOT"

RECORD="docs/qualified-releases/${TAG}.json"
TARGET_REF="$TAG"
if ! git rev-parse -q --verify "refs/tags/${TAG}" >/dev/null 2>&1; then
  if [ -f "$RECORD" ] && command -v jq >/dev/null 2>&1; then
    TARGET_REF="$(jq -r .source "$RECORD")"
  else
    TARGET_REF="HEAD"
  fi
fi

if [ -z "$PREV_TAG" ]; then
  PREV_TAG="$(git tag --list 'v*' --sort=-v:refname | awk -v cur="$TAG" '
    seen { prev = $0; seen = 0 }
    $0 == cur { seen = 1; next }
    first == "" { first = $0 }
    END { if (prev != "") print prev; else if (first != "") print first }
  ')"
fi

echo "=== RELEASE IDENTITY ==="
echo "version:    ${VERSION}"
echo "tag:        ${TAG}"
echo "target_ref: ${TARGET_REF} ($(git rev-parse "$TARGET_REF"))"
echo "prev_tag:   ${PREV_TAG:-<none>}"
if [ -n "$PREV_TAG" ]; then
  echo "compare:    https://github.com/castlemilk/micropod/compare/${PREV_TAG}...${TAG}"
fi
echo ""

echo "=== COMMITS (${PREV_TAG:-root}..${TARGET_REF}) ==="
if [ -n "$PREV_TAG" ]; then
  git log --no-merges --format="%h %s" "${PREV_TAG}..${TARGET_REF}"
else
  git log --no-merges --format="%h %s" -n 30 "$TARGET_REF"
fi
echo ""

echo "=== CLOSED ISSUES & PR REFERENCES ==="
if [ -n "$PREV_TAG" ]; then
  git log --no-merges --format="%B" "${PREV_TAG}..${TARGET_REF}" \
    | grep -Eo '(Fixes|Closes|Resolves) #[0-9]+' | sort -u || true
fi
echo ""

echo "=== QUALIFIED RELEASE RECORD ==="
if [ -f "$RECORD" ] && command -v jq >/dev/null 2>&1; then
  jq -r '"policy:           \(.policy)\nsource:           \(.source)\nreleaseID:        \(.releaseID)\nqualificationRun: \(.qualificationRun)\nworkloadProtocol: \(.workloadProtocol)\nminUpdater:       \(.minimumUpdaterVersion)"' "$RECORD"
  echo ""
  echo "assets:"
  jq -r '
    def human:
      if . >= 1048576 then "\((. * 10 / 1048576 | round) / 10) MiB"
      elif . >= 1024 then "\((. * 10 / 1024 | round) / 10) KiB"
      else "\(.) B" end;
    .assets | to_entries[] | "  \(.key)\t\(.value.size | human) (\(.value.size) B)\t\(.value.sha256)"
  ' "$RECORD"
else
  echo "(no local record at ${RECORD})"
fi
echo ""

echo "=== RECENT BENCHMARK & BLOG ARTIFACTS ==="
if [ -d docs/benchmarks ]; then
  find docs/benchmarks -type f \( -name '*.json' -o -name '*.md' \) | sort -r | awk 'NR <= 10'
fi
if [ -d blog/posts ]; then
  echo "--- blog/posts (newest 5) ---"
  # shellcheck disable=SC2012
  ls -t blog/posts/*.mdx 2>/dev/null | awk 'NR <= 5' || true
fi
