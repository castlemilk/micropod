#!/bin/bash
# Assemble a rig monitor build of the menu-bar app: .build/app/Micropod.app,
# ad-hoc signed, for a Mac whose workloads run in the hvf machine.
#
# It carries the app and nothing else: no micropod-cli or MicropodMCP (so it
# can never relink ~/.local/bin), no MicropodAPI, docker shim, VMM, guest
# tools or runtime setup helper, no LaunchDaemons. Its Info.plist names the
# rig-monitor role (AppRole) and has no Sparkle feed, so it never checks for,
# downloads or installs an update: a release would replace this build and
# lose the rig's line. It uses its own bundle identifier,
# com.skunkworq.micropod.rig, so it shares no preferences, login item or
# Launch Services identity with a release copy of Micropod.app.
#
# Nothing is installed: copy the bundle yourself (see the operator steps).
#
#   scripts/package_rig_app.sh            # build + assemble + sign + zip
#   MICROPOD_RIG_SKIP_BUILD=1 scripts/package_rig_app.sh
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

OUT="$ROOT/.build/app"
APP="$OUT/Micropod.app"
BUNDLE_ID="com.skunkworq.micropod.rig"
REVISION="$(git rev-parse HEAD)"
SHORT="$(git rev-parse --short=8 HEAD)"
BUILD_NUMBER="$(git rev-list --count HEAD)"
DIRTY=""
git diff --quiet HEAD -- Sources Package.swift Package.resolved || DIRTY="-dirty"
VERSION="rig-$SHORT$DIRTY"

if [[ "${MICROPOD_RIG_SKIP_BUILD:-0}" != 1 ]]; then
    echo "==> swift build -c release --product MicropodApp"
    swift build -c release --product MicropodApp
fi
BIN="$(swift build -c release --show-bin-path)"
[[ -x "$BIN/MicropodApp" ]] || { echo "!! $BIN/MicropodApp is missing" >&2; exit 1; }

echo "==> Assembling $APP ($VERSION)"
rm -rf "$APP"
mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources" "$APP/Contents/Frameworks"
install -m 755 "$BIN/MicropodApp" "$APP/Contents/MacOS/Micropod"

if [[ -f "$ROOT/assets/logo/Micropod-uplift.icns" ]]; then
    cp "$ROOT/assets/logo/Micropod-uplift.icns" "$APP/Contents/Resources/Micropod.icns"
elif [[ -f "$ROOT/assets/logo/Micropod.icns" ]]; then
    cp "$ROOT/assets/logo/Micropod.icns" "$APP/Contents/Resources/Micropod.icns"
fi

# The app links Sparkle, so the framework must be there for dyld; with no
# SUFeedURL the updater never starts (UpdateController: status unavailable).
SPARKLE="$(find "$BIN" -maxdepth 1 -name Sparkle.framework | head -1)"
[[ -n "$SPARKLE" ]] || { echo "!! Sparkle.framework not found in $BIN" >&2; exit 1; }
cp -R "$SPARKLE" "$APP/Contents/Frameworks/Sparkle.framework"
install_name_tool -add_rpath "@executable_path/../Frameworks" "$APP/Contents/MacOS/Micropod" 2>/dev/null || true

# Icons, BrandBrain art and the strings catalog (Bundle.micropodResources).
[[ -d "$BIN/Micropod_MicropodApp.bundle" ]] || { echo "!! resource bundle missing" >&2; exit 1; }
cp -R "$BIN/Micropod_MicropodApp.bundle" "$APP/Contents/Resources/Micropod_MicropodApp.bundle"

python3 -I - "$APP/Contents/Info.plist" "$VERSION" "$BUILD_NUMBER" "$BUNDLE_ID" "$REVISION" <<'PY'
import pathlib, plistlib, sys
path, version, build, identifier, revision = sys.argv[1:]
plist = {
    "CFBundleName": "Micropod",
    "CFBundleDisplayName": "Micropod",
    "CFBundleExecutable": "Micropod",
    "CFBundleIdentifier": identifier,
    "CFBundlePackageType": "APPL",
    "CFBundleShortVersionString": version,
    "CFBundleVersion": build,
    "CFBundleInfoDictionaryVersion": "6.0",
    "CFBundleDevelopmentRegion": "en",
    "CFBundleAllowMixedLocalizations": True,
    "CFBundleIconFile": "Micropod",
    "LSMinimumSystemVersion": "26.0",
    "LSApplicationCategoryType": "public.app-category.developer-tools",
    # A menu-bar utility: no Dock icon; its window opens from the menu bar.
    "LSUIElement": True,
    "NSHighResolutionCapable": True,
    "NSSupportsAutomaticTermination": False,
    "NSSupportsSuddenTermination": False,
    "NSHumanReadableCopyright": "© 2026 skunkworq",
    "MicropodSourceRevision": revision,
    # AppRole: writes nothing outside its own preferences.
    "MicropodAppRole": "rig-monitor",
    # Updates off: no feed, no key, no checks.
    "SUEnableAutomaticChecks": False,
    "SUAllowsAutomaticUpdates": False,
    "SUAutomaticallyUpdate": False,
}
pathlib.Path(path).write_bytes(plistlib.dumps(plist, sort_keys=True))
PY

# Ad-hoc signatures, as the rig's CLI has: the framework (its helpers
# included) first, then the app. No hardened runtime: library validation
# would refuse an ad-hoc framework.
codesign --force --deep --sign - "$APP/Contents/Frameworks/Sparkle.framework"
codesign --force --sign - --identifier "$BUNDLE_ID" "$APP"
codesign --verify --deep --strict "$APP"

# What must not be in it.
for forbidden in micropod-cli MicropodMCP MicropodAPI micropod-docker-shim micropod-vmm MicropodRuntimeHost; do
    [[ ! -e "$APP/Contents/MacOS/$forbidden" ]] || { echo "!! $forbidden is in the bundle" >&2; exit 1; }
done
[[ ! -e "$APP/Contents/Library" && ! -e "$APP/Contents/Helpers" ]] || { echo "!! helpers in the bundle" >&2; exit 1; }
for key in SUFeedURL SUPublicEDKey; do
    if /usr/libexec/PlistBuddy -c "Print :$key" "$APP/Contents/Info.plist" >/dev/null 2>&1; then
        echo "!! $key is set" >&2
        exit 1
    fi
done

ZIP="$OUT/Micropod-$VERSION.zip"
rm -f "$OUT"/Micropod-rig-*.zip
ditto -c -k --sequesterRsrc --keepParent "$APP" "$ZIP"

echo "==> $APP"
echo "    version     $VERSION (build $BUILD_NUMBER, $REVISION)"
echo "    identifier  $BUNDLE_ID"
echo "    executable  $(shasum -a 256 "$APP/Contents/MacOS/Micropod" | cut -d' ' -f1)"
echo "    zip         $(shasum -a 256 "$ZIP" | cut -d' ' -f1)  $ZIP"
codesign -dv "$APP" 2>&1 | grep -E '^(Identifier|Signature|CDHash)' | sed 's/^/    /'
