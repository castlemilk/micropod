#!/usr/bin/env bash
# The Swift build's environment, as KEY=value lines for $GITHUB_ENV; the
# versions behind them go to stderr for the log. ci.yml's build cache key and
# qualify-development-volume.yml's use them.
#
#   TOOLCHAIN  hash of swift --version, xcodebuild -version and the SDK build
#   INPUTS     hash of the build inputs a restored build must never have
#              changed under it: Package.swift, Package.resolved and the
#              linked signing/micropod-cli-info.plist, which the build graph
#              does not track, and the C headers and module maps. A module
#              that sees a C module through another one (MicropodRuntimeTests
#              importing CPublishedTCP via MicropodRuntime) is not recompiled
#              when a header changes, even in a local build with fresh mtimes:
#              SwiftPM does not rerun its compile. So a header change never
#              restores a cache.
#   IMAGE      the runner image version (its Xcode and SDK headers' mtimes)
#
#   bash scripts/ci_swift_env.sh >> "$GITHUB_ENV"
set -euo pipefail
cd "$(dirname "$0")/.."
versions="$(swift --version 2>&1; xcodebuild -version; xcrun --sdk macosx --show-sdk-build-version)"
printf '%s\nRunner image %s %s\n' "$versions" "${ImageOS:-unknown}" "${ImageVersion:-unknown}" >&2
echo "TOOLCHAIN=$(printf '%s' "$versions" | shasum | cut -c1-12)"
echo "INPUTS=$(git ls-files -s -- Package.swift Package.resolved signing/micropod-cli-info.plist \
    ':(glob)Sources/**/*.h' ':(glob)sdk/swift/**/*.h' ':(glob)**/*.modulemap' | shasum | cut -c1-12)"
echo "IMAGE=${ImageVersion:-unknown}"
