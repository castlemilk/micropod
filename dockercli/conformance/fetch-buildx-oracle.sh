#!/bin/bash
# Fetch the upstream buildx plugin that `docker build` is compared with by
# hand (on a quiet Micropod-only engine, tiny builds, one at a time), into a
# scratch configuration directory as the oracle docker CLI's plugin,
# checked against its pinned SHA-256. A test oracle for development only:
# never shipped, never installed on a rig, never put on any PATH.
#
#   bash dockercli/conformance/fetch-buildx-oracle.sh <new-or-empty-dir>
#   DOCKER_CONFIG=<dir> <oracle docker> build --progress=plain …   # against DOCKER_HOST
set -euo pipefail

dir=${1:?a scratch directory for the oracle plugin}
version=v0.39.1
url="https://github.com/docker/buildx/releases/download/${version}/buildx-${version}.darwin-arm64"
sha256=7a7f10602f0826d36b046e8db012b4cbfaa4ba56f9d2a5d374fe5bb7ae864fc4

[ "$(uname -s)/$(uname -m)" = Darwin/arm64 ] || { echo "the oracle is the darwin/arm64 buildx" >&2; exit 1; }
mkdir -p "$dir/cli-plugins"
plugin="$dir/cli-plugins/docker-buildx"
curl -fsSL -o "$plugin" "$url"
echo "$sha256  $plugin" | shasum -a 256 -c - >/dev/null || { rm -f "$plugin"; echo "checksum mismatch for $url" >&2; exit 1; }
chmod +x "$plugin"
echo "DOCKER_CONFIG=$dir"
