#!/bin/bash
# make_dmg.sh — package dist/Micropod.app into dist/Micropod.dmg.
#
#   scripts/make_dmg.sh [--sign "Developer ID Application: Name (TEAMID)"]
#                       [--notarize --key-profile PROFILE]
#
# Signing is opt-in so local builds still work unsigned. With --notarize,
# the signed DMG is submitted via `xcrun notarytool` (expects a stored
# keychain profile, e.g. created by CI with --key/--key-id/--issuer) and
# the ticket is stapled before shipping.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

APP="dist/Micropod.app"
DMG="dist/Micropod.dmg"
STAGING="dist/.dmg-staging"
IDENTITY=""
NOTARIZE=0
PROFILE=""

while [ $# -gt 0 ]; do
    case "$1" in
        --sign) IDENTITY="$2"; shift 2 ;;
        --notarize) NOTARIZE=1; shift ;;
        --key-profile) PROFILE="$2"; shift 2 ;;
        *) echo "unknown arg: $1" >&2; exit 2 ;;
    esac
done

[ -d "$APP" ] || { echo "!! $APP missing — run scripts/package_app.sh first" >&2; exit 1; }
# A DMG is a release: it carries the whole HVF runtime, checked again after
# signing. Fail here, before signing and notarization.
bash "$ROOT/scripts/verify_release_payload.sh" "$APP" ||
    { echo "!! $APP lacks the HVF runtime; it cannot be shipped as a DMG" >&2; exit 1; }

if [ -n "$IDENTITY" ]; then
    echo "==> Signing app bundle ($IDENTITY)"
    codesign_keychain_args=()
    if [ -n "${CODESIGN_KEYCHAIN:-}" ]; then
        codesign_keychain_args=(--keychain "$CODESIGN_KEYCHAIN")
    fi
    # Hardened runtime is required for notarization. Sign inside-out:
    # helper binaries first, then the bundle itself.
    for bin in "$APP"/Contents/MacOS/*; do
        entitlements=()
        case "$(basename "$bin")" in
            MicropodAPI | micropod-cli) entitlements=(--entitlements "$ROOT/signing/micropod-cli.entitlements") ;;
            micropod-vmm) entitlements=(--entitlements "$ROOT/signing/micropod-vmm.entitlements") ;;
        esac
        identifiers=()
        case "$(basename "$bin")" in
            MicropodRuntimeHost) identifiers=(--identifier com.skunkworq.micropod.runtime-authority) ;;
            MicropodAPI) identifiers=(--identifier com.skunkworq.micropod.api) ;;
            micropod-cli) identifiers=(--identifier com.skunkworq.micropod.cli) ;;
            micropod-vmm) identifiers=(--identifier com.skunkworq.micropod.vmm) ;;
            MicropodMCP) identifiers=(--identifier com.skunkworq.micropod.mcp) ;;
            micropod-docker-shim) identifiers=(--identifier com.skunkworq.micropod.docker-shim) ;;
            micropod-docker) identifiers=(--identifier com.skunkworq.micropod.docker) ;;
            micropod-sharedfs) identifiers=(--identifier com.skunkworq.micropod.sharedfs) ;;
        esac
        codesign --force --options runtime --timestamp ${codesign_keychain_args[@]+"${codesign_keychain_args[@]}"} ${identifiers[@]+"${identifiers[@]}"} ${entitlements[@]+"${entitlements[@]}"} \
            --sign "$IDENTITY" "$bin"
    done
    # Re-sign the setup app as the same release the desktop bundle declares.
    MICROPOD_RUNTIME_CONFIGURATION=release MICROPOD_RUNTIME_SIGN_IDENTITY="$IDENTITY" \
        MICROPOD_RUNTIME_SKIP_BUILD=1 \
        MICROPOD_RUNTIME_VERSION="$(/usr/libexec/PlistBuddy -c 'Print :CFBundleShortVersionString' "$APP/Contents/Info.plist")" \
        MICROPOD_RUNTIME_SOURCE_REVISION="$(/usr/libexec/PlistBuddy -c 'Print :MicropodSourceRevision' "$APP/Contents/Info.plist")" \
        MICROPOD_RUNTIME_OUTPUT="$ROOT/$APP/Contents/Helpers/Micropod Runtime Setup.app" \
        MICROPOD_RUNTIME_GUEST_TOOL="$ROOT/$APP/Contents/Resources/micropod-guest" \
        bash scripts/package_runtime_setup.sh
    # Sparkle.framework (SwiftPM artifact ships unsigned): XPC services and
    # helper apps first, then the framework dylib + bundle.
    FW="$APP/Contents/Frameworks/Sparkle.framework"
    if [ -d "$FW" ]; then
        for piece in "$FW"/Versions/B/XPCServices/*.xpc \
            "$FW"/Versions/B/Updater.app "$FW"/Versions/B/Autoupdate; do
            [ -e "$piece" ] && codesign --force --options runtime --timestamp ${codesign_keychain_args[@]+"${codesign_keychain_args[@]}"} \
                --sign "$IDENTITY" "$piece"
        done
        codesign --force --options runtime --timestamp ${codesign_keychain_args[@]+"${codesign_keychain_args[@]}"} --sign "$IDENTITY" "$FW"
    fi
    # The setup app's signature is final now: pin it in the signed runtime
    # component manifest and release manifest before the outer seal covers both.
    bash "$ROOT/scripts/write_runtime_components.sh" "$APP"
    bash "$ROOT/scripts/write_release_manifest.sh" "$APP"
    codesign --force --options runtime --timestamp ${codesign_keychain_args[@]+"${codesign_keychain_args[@]}"} --sign "$IDENTITY" "$APP"
    codesign --verify --deep --strict --verbose=2 "$APP"
    # The VMM and host helpers are now Developer ID signed with the hardened
    # runtime and their entitlements, by the app's team.
    bash "$ROOT/scripts/verify_release_payload.sh" --developer-id "$APP"
fi

if [ "$NOTARIZE" = "1" ]; then
    [ -n "$PROFILE" ] || { echo "!! --notarize needs --key-profile <profile>" >&2; exit 1; }
    notary_keychain_args=()
    if [ -n "${NOTARY_KEYCHAIN:-}" ]; then
        notary_keychain_args=(--keychain "$NOTARY_KEYCHAIN")
    fi
    echo "==> Notarizing app bundle before DMG creation (profile: $PROFILE)"
    APP_ZIP="$(mktemp "${TMPDIR:-/tmp}/Micropod-app-notarize.XXXXXX.zip")"
    rm -f "$APP_ZIP"
    /usr/bin/ditto -c -k --keepParent "$APP" "$APP_ZIP"
    xcrun notarytool submit "$APP_ZIP" --keychain-profile "$PROFILE" ${notary_keychain_args[@]+"${notary_keychain_args[@]}"} --wait
    rm -f "$APP_ZIP"
    xcrun stapler staple "$APP"
    xcrun stapler validate "$APP"
fi

echo "==> Staging DMG contents"
rm -rf "$STAGING"
mkdir -p "$STAGING"
cp -R "$APP" "$STAGING/"
ln -s /Applications "$STAGING/Applications"

echo "==> Building $DMG"
rm -f "$DMG"
hdiutil create -volname Micropod -srcfolder "$STAGING" -ov -format UDZO "$DMG"
rm -rf "$STAGING"

if [ -n "$IDENTITY" ]; then
    codesign --force --timestamp ${codesign_keychain_args[@]+"${codesign_keychain_args[@]}"} --sign "$IDENTITY" "$DMG"
fi

if [ "$NOTARIZE" = "1" ]; then
    echo "==> Notarizing DMG (profile: $PROFILE)"
    xcrun notarytool submit "$DMG" --keychain-profile "$PROFILE" ${notary_keychain_args[@]+"${notary_keychain_args[@]}"} --wait
    xcrun stapler staple "$DMG"
fi

# Bare filename in the sidecar so `shasum -c` works next to the downloaded DMG.
(cd "$(dirname "$DMG")" && shasum -a 256 "$(basename "$DMG")") | tee "$DMG.sha256"

# Write top-level release-manifest.json (+ .sig when signing env vars are set)
# covering the signed app bundle and the finalized DMG.
MANIFEST_ARGS=(--output "dist/release-manifest.json" --dmg "$DMG")
VERSION_STR="$(/usr/libexec/PlistBuddy -c 'Print :CFBundleShortVersionString' "$APP/Contents/Info.plist" 2>/dev/null || true)"
if [ -n "$VERSION_STR" ] && [ -f "dist/Micropod.$VERSION_STR.tgz" ]; then
    MANIFEST_ARGS+=(--tarball "dist/Micropod.$VERSION_STR.tgz")
fi
bash "$ROOT/scripts/write_release_manifest.sh" "$APP" "${MANIFEST_ARGS[@]}"

ls -lh "$DMG"
echo "Done."
