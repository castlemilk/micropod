#!/bin/bash
# Fetch the upstream docker compose plugin that `docker compose` is compared
# with (the compose conformance cases' oracle, and by hand on a quiet
# Micropod-only engine), into a scratch configuration directory as the
# oracle docker CLI's plugin, checked against its pinned SHA-256. A test
# oracle for development only: never shipped, never installed on a rig,
# never put on any PATH. Docker's Compose v2 line is released as v5 now;
# v5.8.1 loads Compose files with compose-go v2.17.0, as Micropod's does.
#
#   bash dockercli/conformance/fetch-compose-oracle.sh <new-or-empty-dir>
#   DOCKER_CONFIG=<dir> <oracle docker> compose …   # against DOCKER_HOST
set -euo pipefail

dir=${1:?a scratch directory for the oracle plugin}
version=v5.8.1
url="https://github.com/docker/compose/releases/download/${version}/docker-compose-darwin-aarch64"
sha256=775ddf9cfad37b21a29dd83707481d3806c2a83ed2139bc5f19543857d341d81

[ "$(uname -s)/$(uname -m)" = Darwin/arm64 ] || { echo "the oracle is the darwin/arm64 docker compose" >&2; exit 1; }
mkdir -p "$dir/cli-plugins"
plugin="$dir/cli-plugins/docker-compose"
curl -fsSL -o "$plugin" "$url"
echo "$sha256  $plugin" | shasum -a 256 -c - >/dev/null || { rm -f "$plugin"; echo "checksum mismatch for $url" >&2; exit 1; }
chmod +x "$plugin"
echo "DOCKER_CONFIG=$dir"
