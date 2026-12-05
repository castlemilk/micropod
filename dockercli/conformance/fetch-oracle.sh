#!/bin/bash
# Fetch the upstream docker CLI that the conformance suite compares
# Micropod's docker command with, into a scratch directory, checked against
# its pinned SHA-256. A test oracle for development and CI only: it is never
# shipped, never installed on a rig, and never put on any PATH.
#
#   bash dockercli/conformance/fetch-oracle.sh <new-or-empty-dir>
#   MICROPOD_DOCKER_ORACLE=<dir>/docker go test ./conformance -update   # in dockercli/
set -euo pipefail

dir=${1:?a scratch directory for the oracle}
version=29.10.1
url="https://download.docker.com/mac/static/stable/aarch64/docker-cli_${version}.tgz"
sha256=16bb7878c5bf13dd8c25575bcb0328aec7781200e3442e15ddaa20c14f276be9

[ "$(uname -s)/$(uname -m)" = Darwin/arm64 ] || { echo "the oracle is the darwin/arm64 docker CLI" >&2; exit 1; }
mkdir -p "$dir"
archive="$dir/docker-cli_${version}.tgz"
curl -fsSL -o "$archive" "$url"
echo "$sha256  $archive" | shasum -a 256 -c - >/dev/null || { echo "checksum mismatch for $url" >&2; exit 1; }
tar -xzf "$archive" -C "$dir" bin/docker
mv "$dir/bin/docker" "$dir/docker"
rmdir "$dir/bin"
rm -f "$archive"
echo "$dir/docker"
