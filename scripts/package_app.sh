#!/bin/bash
# Assemble release .app bundles for Micropod (desktop) + MicropodMCP (STDIO server).
# Produces dist/Micropod.app, dist/micropod-mcp (wrapped), dist/Micropod.brew.tgz.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

APP_NAME="Micropod"
VERSION="${1:-0.1.0}"
BUNDLE_ID="com.skunkworq.micropod"
DIST="dist"

# A release carries the whole HVF runtime: the entitled micropod-vmm,
# vmlinux-hvf, mp-hvf-init.cpio and the micropod-oci-tools guest bundle.
# scripts/verify_release_payload.sh checks the app and the tarball at the end.
# CI builds none of them, so it must be handed the qualified distribution (or
# an explicit VMM tree); say so before the long release build.
if [[ "${GITHUB_ACTIONS:-false}" == true ]]; then
    if [[ "${MICROPOD_PACKAGE_WITHOUT_HVF:-0}" == 1 ]]; then
        echo "!! MICROPOD_PACKAGE_WITHOUT_HVF is for local development packages; CI packages a release" >&2
        exit 1
    fi
    if [[ -z "${MICROPOD_HVF_DISTRIBUTION:-}" && -z "${MICROPOD_VMM_DIR:-}" ]]; then
        echo "!! CI packaging needs MICROPOD_HVF_DISTRIBUTION (the qualified HVF runtime): a release without micropod-vmm, vmlinux-hvf, mp-hvf-init.cpio and micropod-oci-tools is refused" >&2
        exit 1
    fi
fi

# Stamp the version and source revision into the CLI, MCP and API binaries
# for this build only.
# (The backup lives outside the target: SwiftPM warns about stray files.)
BUILD_INFO="Sources/MicropodBuildInfo/BuildInfo.swift"
BUILD_INFO_ORIG="$(mktemp)"
cp "$BUILD_INFO" "$BUILD_INFO_ORIG"
trap 'cp "$BUILD_INFO_ORIG" "$BUILD_INFO" && rm -f "$BUILD_INFO_ORIG"' EXIT
SOURCE_REVISION="$(git rev-parse HEAD)"
sed -i '' "s/static let version = \"dev\"/static let version = \"$VERSION\"/" "$BUILD_INFO"
sed -i '' "s/static let sourceRevision = \"unknown\"/static let sourceRevision = \"$SOURCE_REVISION\"/" "$BUILD_INFO"
grep -q "\"$VERSION\"" "$BUILD_INFO" || { echo "!! failed to stamp $BUILD_INFO"; exit 1; }
grep -q "\"$SOURCE_REVISION\"" "$BUILD_INFO" || { echo "!! failed to stamp the revision into $BUILD_INFO"; exit 1; }

BUILD_DIR="${MICROPOD_SWIFTPM_BUILD_PATH:-.build}"
swift_build_args=(-c release)
if [[ -n "${MICROPOD_SWIFTPM_BUILD_PATH:-}" ]]; then
    swift_build_args+=(--scratch-path "$BUILD_DIR")
fi
echo "==> Building release (swift build ${swift_build_args[*]})"
if [[ "${MICROPOD_SWIFTPM_CLEAN_ENV:-0}" == 1 ]]; then
    build_user="${USER:-$(id -un)}"
    clean_env=(HOME="$HOME" PATH="$PATH" USER="$build_user" LOGNAME="${LOGNAME:-$build_user}" TMPDIR="${TMPDIR:-/tmp}")
    if [[ -n "${GIT_CONFIG_GLOBAL:-}" ]]; then clean_env+=(GIT_CONFIG_GLOBAL="$GIT_CONFIG_GLOBAL"); fi
    if [[ -n "${GIT_CONFIG_NOSYSTEM:-}" ]]; then clean_env+=(GIT_CONFIG_NOSYSTEM="$GIT_CONFIG_NOSYSTEM"); fi
    env -i "${clean_env[@]}" swift build "${swift_build_args[@]}"
else
    swift build "${swift_build_args[@]}"
fi

echo "==> Assembling $APP_NAME.app"
APP_BUNDLE="$DIST/$APP_NAME.app"
rm -rf "$APP_BUNDLE"
mkdir -p "$APP_BUNDLE/Contents/MacOS" "$APP_BUNDLE/Contents/Resources"

# App icon: use the uplift vector master/icon, retaining the previous icon as fallback.
if [ -f "$ROOT/assets/logo/Micropod-uplift.icns" ]; then
    cp "$ROOT/assets/logo/Micropod-uplift.icns" "$APP_BUNDLE/Contents/Resources/Micropod.icns"
    echo "==> Icon: Micropod uplift pod/terminal mark"
elif [ -f "$ROOT/assets/logo/Micropod.icns" ]; then
    cp "$ROOT/assets/logo/Micropod.icns" "$APP_BUNDLE/Contents/Resources/Micropod.icns"
    echo "==> Icon: BrandBrain brand mark (assets/logo/Micropod.icns)"
else
    ICON_ICNS="$(swift scripts/make_icon.swift "$DIST/icon-build" | tail -1)"
    cp "$ICON_ICNS" "$APP_BUNDLE/Contents/Resources/Micropod.icns"
    echo "==> Icon: fallback programmatic icon"
fi

# Write directly instead of a large heredoc: Bash versions that implement
# heredocs with a small pipe can block before the reader is executed.
# The updater floor and workload protocol come from the one release policy
# that the feed scripts also stamp into every workload item.
python3 -c '
import json, pathlib, plistlib, re, sys
path, name, version, identifier, source, policy_path = sys.argv[1:]
policy = json.loads(pathlib.Path(policy_path).read_text())
if policy.get("schema") != 1 or not re.fullmatch(r"(0|[1-9][0-9]*)[.](0|[1-9][0-9]*)[.](0|[1-9][0-9]*)", str(policy.get("minimumUpdateVersion"))) \
        or type(policy.get("workloadProtocol")) is not int or policy["workloadProtocol"] < 1:
    sys.exit("invalid updater policy: " + policy_path)
metadata = {
    "CFBundleName": name,
    "CFBundleDisplayName": name,
    "CFBundleExecutable": name,
    "CFBundleIdentifier": identifier,
    "CFBundlePackageType": "APPL",
    "CFBundleShortVersionString": version,
    "CFBundleVersion": version,
    "CFBundleInfoDictionaryVersion": "6.0",
    "CFBundleDevelopmentRegion": "en",
    "CFBundleAllowMixedLocalizations": True,
    "CFBundleIconFile": "Micropod",
    "LSMinimumSystemVersion": "26.0",
    "LSApplicationCategoryType": "public.app-category.developer-tools",
    "NSHighResolutionCapable": True,
    "LSUIElement": False,
    "NSSupportsAutomaticTermination": False,
    "NSSupportsSuddenTermination": False,
    "NSLocalNetworkUsageDescription": "Micropod connects to local container, sandbox, and runtime services over loopback and private virtual networks.",
    "SUFeedURL": "https://castlemilk.github.io/micropod/appcast.xml",
    "SUPublicEDKey": "nJEL+JijqhfC7zxPlqxifCqBM06A3DGki/JmBFTW/VM=",
    "SUEnableAutomaticChecks": True,
    "SUAllowsAutomaticUpdates": True,
    "MicropodWorkloadProtocol": policy["workloadProtocol"],
    "MicropodMinimumUpdateVersion": policy["minimumUpdateVersion"],
    "MicropodSourceRevision": source,
    # The app lets go of the launch log of a rig upgrade once its control
    # socket is up (LaunchOutput), so the launcher may keep what it writes
    # before.
    "MicropodLaunchOutputUntilReady": True,
    "SUScheduledCheckInterval": "3600",
    "NSHumanReadableCopyright": "© 2026 skunkworq",
}
pathlib.Path(path).write_bytes(plistlib.dumps(metadata, sort_keys=False))
' "$APP_BUNDLE/Contents/Info.plist" "$APP_NAME" "$VERSION" "$BUNDLE_ID" "$SOURCE_REVISION" \
    "$ROOT/release/updater-policy.json"

mkdir -p "$APP_BUNDLE/Contents/Library/LaunchDaemons"
cp "$BUILD_DIR/release/MicropodRuntimeHost" "$APP_BUNDLE/Contents/MacOS/MicropodRuntimeHost"
python3 - "$APP_BUNDLE/Contents/Library/LaunchDaemons/com.skunkworq.micropod.runtime.host.plist" <<'PYPLIST'
import pathlib,plistlib,sys
pathlib.Path(sys.argv[1]).write_bytes(plistlib.dumps({
    'Label':'com.skunkworq.micropod.runtime.host',
    'BundleProgram':'Contents/MacOS/MicropodRuntimeHost',
    'MachServices':{'com.skunkworq.micropod.runtime.host':True},
    'RunAtLoad':True,'ProcessType':'Background','ThrottleInterval':10,
    'KeepAlive':{'SuccessfulExit':False},'Umask':0o077,
}))
PYPLIST
cp "$BUILD_DIR/release/MicropodApp" "$APP_BUNDLE/Contents/MacOS/$APP_NAME"
chmod +x "$APP_BUNDLE/Contents/MacOS/$APP_NAME"

# Sparkle self-update framework: SwiftPM resolves it into the build dir at
# @loader_path; the .app layout puts it in Contents/Frameworks, so add that
# rpath. (update appcast signing: Sparkle EdDSA key, see docs/releasing.md)
SPARKLE_FW="$(find "$BUILD_DIR/release" -name "Sparkle.framework" -maxdepth 1 | head -1)"
if [ -z "$SPARKLE_FW" ]; then
    SPARKLE_FW="$(find "$BUILD_DIR" -name "Sparkle.framework" -path "*release*" | head -1)"
fi
if [ -n "$SPARKLE_FW" ]; then
    mkdir -p "$APP_BUNDLE/Contents/Frameworks"
    cp -R "$SPARKLE_FW" "$APP_BUNDLE/Contents/Frameworks/Sparkle.framework"
    install_name_tool -add_rpath "@executable_path/../Frameworks" \
        "$APP_BUNDLE/Contents/MacOS/$APP_NAME" 2>/dev/null || true
    echo "==> Sparkle.framework bundled (auto-update via appcast feed)"
else
    echo "!! Sparkle.framework not found — auto-update disabled in this build"
fi

# SwiftPM resource bundle (icons, brandbrain assets, Localizable.xcstrings):
# must live under Contents/Resources — anything at the .app root makes
# codesign fail with "unsealed contents". Bundle.micropodResources finds it.
if [ -d "$BUILD_DIR/release/Micropod_MicropodApp.bundle" ]; then
    cp -R "$BUILD_DIR/release/Micropod_MicropodApp.bundle" "$APP_BUNDLE/Contents/Resources/Micropod_MicropodApp.bundle"
    echo "==> Resource bundle: Micropod_MicropodApp.bundle (brandbrain + strings catalog)"
fi

codesign --force --sign - "$APP_BUNDLE" 2>/dev/null || true

echo "==> Wrapping MicropodMCP (STDIO server)"
cp "$BUILD_DIR/release/MicropodMCP" "$DIST/micropod-mcp-bin"
cat > "$DIST/micropod-mcp" <<'WRAP'
#!/bin/bash
# MCP STDIO server for Micropod.
DIR="$(cd "$(dirname "$0")" && pwd)"
exec "$DIR/micropod-mcp-bin" "$@"
WRAP
chmod +x "$DIST/micropod-mcp" "$DIST/micropod-mcp-bin"

# Bundle the Docker Engine API shim inside the .app so the app can auto-start
# it — external agents (cuttlefish runner, Testcontainers, docker CLI) speak
# Docker API over ~/.micropod/docker.sock.
if [ -f "$BUILD_DIR/release/micropod-docker-shim" ]; then
    cp "$BUILD_DIR/release/micropod-docker-shim" "$APP_BUNDLE/Contents/MacOS/micropod-docker-shim"
    chmod +x "$APP_BUNDLE/Contents/MacOS/micropod-docker-shim"
    cp "$BUILD_DIR/release/micropod-docker-shim" "$DIST/micropod-docker-shim-bin"
    chmod +x "$DIST/micropod-docker-shim-bin"
    echo "==> Docker shim bundled (micropod-docker-shim)"
else
    echo "!! micropod-docker-shim not found in $BUILD_DIR/release — shim auto-start disabled"
fi

# Bundle the local HTTP API server — the app supervises it as a managed
# agent (spawn on bootstrap, health-probe /health, restart on death,
# terminate on quit) so scripts/curl have 127.0.0.1:45454 whenever the app runs.
if [ -f "$BUILD_DIR/release/MicropodAPI" ]; then
    cp "$BUILD_DIR/release/MicropodAPI" "$APP_BUNDLE/Contents/MacOS/MicropodAPI"
    chmod +x "$APP_BUNDLE/Contents/MacOS/MicropodAPI"
    cp "$BUILD_DIR/release/MicropodAPI" "$DIST/micropod-api-bin"
    chmod +x "$DIST/micropod-api-bin"
    # The sandbox runtime boots micro-VMs inside the API process.
    for api in "$APP_BUNDLE/Contents/MacOS/MicropodAPI" "$DIST/micropod-api-bin"; do
        codesign --force --sign - --entitlements signing/micropod-cli.entitlements "$api"
    done
    echo "==> HTTP API server bundled (MicropodAPI)"
else
    echo "!! MicropodAPI not found in $BUILD_DIR/release — API agent disabled"
fi

# The CLI and MCP server ride in the bundle so Sparkle updates them with the
# app, which links ~/.local/bin/micropod and micropod-mcp to these at launch.
# `micropod-cli`, not `micropod`: a case-insensitive volume would make that the
# app's own `Micropod` executable.
cp "$BUILD_DIR/release/micropod" "$APP_BUNDLE/Contents/MacOS/micropod-cli"
cp "$BUILD_DIR/release/MicropodMCP" "$APP_BUNDLE/Contents/MacOS/MicropodMCP"
chmod +x "$APP_BUNDLE/Contents/MacOS/micropod-cli" "$APP_BUNDLE/Contents/MacOS/MicropodMCP"
# `micropod sandbox` drives Virtualization.framework in-process.
codesign --force --sign - --entitlements signing/micropod-cli.entitlements "$APP_BUNDLE/Contents/MacOS/micropod-cli"
codesign --force --sign - "$APP_BUNDLE/Contents/MacOS/MicropodMCP"
echo "==> CLI + MCP server bundled (micropod-cli, MicropodMCP)"

# The notices of the third-party code and icons inside the app.
install -m 644 THIRD-PARTY-NOTICES.txt "$APP_BUNDLE/Contents/Resources/THIRD-PARTY-NOTICES.txt"
# And those of the Linux machine it carries, with where their source is.
install -m 644 guest/NOTICE "$APP_BUNDLE/Contents/Resources/micropod-guest-NOTICE.txt"
install -m 644 guest/SOURCES.md "$APP_BUNDLE/Contents/Resources/micropod-guest-SOURCES.md"

# Micropod's own docker command (dockercli/, Go): `micropod docker cli install`
# links it as docker and docker-compose. Built here with the release's version;
# no part of it is Docker's (docs/docker-cli.md). A release must carry it.
if command -v go >/dev/null 2>&1; then
    docker_built="$(LC_ALL=C TZ=UTC date -u '+%a %b %e %H:%M:%S %Y')"
    (cd dockercli && CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath \
        -ldflags "-s -w -X 'github.com/castlemilk/micropod/dockercli/internal/buildinfo.MicropodVersion=$VERSION' -X 'github.com/castlemilk/micropod/dockercli/internal/buildinfo.Revision=$SOURCE_REVISION' -X 'github.com/castlemilk/micropod/dockercli/internal/buildinfo.BuildTime=$docker_built'" \
        -o "$ROOT/$APP_BUNDLE/Contents/MacOS/micropod-docker" .)
    codesign --force --sign - "$APP_BUNDLE/Contents/MacOS/micropod-docker"
    install -m 644 dockercli/NOTICE "$APP_BUNDLE/Contents/Resources/micropod-docker-NOTICE.txt"
    echo "==> Docker command bundled (micropod-docker, $("$APP_BUNDLE/Contents/MacOS/micropod-docker" --version))"
elif [[ "${GITHUB_ACTIONS:-false}" == true ]]; then
    echo "!! go not found: a release must carry micropod-docker (Micropod's docker command)" >&2
    exit 1
else
    echo "!! go not found — micropod-docker not bundled; \`micropod docker cli install\` will have nothing to link"
fi

# The ARM Linux executables are read-only VM resources. The Mac client stays beside the CLI.
# When MICROPOD_HVF_DISTRIBUTION supplies the qualified guest tools below, skip
# building the Linux guest bundle (containerd, nerdctl, qemu, runner) and build
# only the native macOS micropod-oci client.
oci_tools="$ROOT/.build/oci-tools"
oci_archive=()
if [[ -n "${MICROPOD_HVF_DISTRIBUTION:-}" ]]; then
    if command -v cargo >/dev/null; then
        bash ci/build-runner-tools.sh --client-only "$oci_tools"
    fi
    if [[ -x "$oci_tools/client" ]]; then
        for client in "$APP_BUNDLE/Contents/MacOS/micropod-oci" "$DIST/micropod-oci"; do
            install -m 755 "$oci_tools/client" "$client"
            codesign --force --sign - "$client"
        done
        oci_archive=(micropod-oci)
        echo "==> Native CI client bundled (micropod-oci; guest tools from MICROPOD_HVF_DISTRIBUTION)"
    fi
else
    if command -v rustup >/dev/null && command -v go >/dev/null && rustup target list --installed | grep -qx aarch64-unknown-linux-musl; then
        bash ci/build-runner-tools.sh "$oci_tools"
    fi
    if [[ -x "$oci_tools/client" && -x "$oci_tools/guest/service" && -x "$oci_tools/guest/runner/bin/job" ]]; then
        for dir in "$APP_BUNDLE/Contents/Resources/micropod-oci-tools" "$DIST/micropod-oci-tools"; do
            mkdir -p "$dir"
            install -m 755 "$oci_tools/guest/service" "$oci_tools/guest/executor" "$oci_tools/guest/crun-1.31-arm64" "$dir/"
            rm -rf "$dir/runner"
            mkdir -p "$dir/runner"
            cp -R "$oci_tools/guest/runner/." "$dir/runner/"
            if [ -d "$oci_tools/guest/e2fsprogs" ]; then
                rm -rf "$dir/e2fsprogs"
                mkdir -p "$dir/e2fsprogs"
                cp -R "$oci_tools/guest/e2fsprogs/." "$dir/e2fsprogs/"
            fi
        done
        for client in "$APP_BUNDLE/Contents/MacOS/micropod-oci" "$DIST/micropod-oci"; do
            install -m 755 "$oci_tools/client" "$client"
            codesign --force --sign - "$client"
        done
        oci_archive=(micropod-oci micropod-oci-tools)
        echo "==> Native CI guest service and client bundled"
    fi
fi

# Bundle the signed Rust Hypervisor.framework VMM and matching Linux initrd so
# MICROPOD_CI_VMM=hvf works out of the box from both Micropod.app and dist/micropod.
hvf_archive=()
if [[ -n "${MICROPOD_HVF_DISTRIBUTION:-}" ]]; then
    bash scripts/stage_hvf_assets.sh "$MICROPOD_HVF_DISTRIBUTION" "$MICROPOD_HVF_DISTRIBUTION" \
        "$APP_BUNDLE/Contents/MacOS" "$APP_BUNDLE/Contents/Resources"
    bash scripts/stage_hvf_assets.sh "$APP_BUNDLE/Contents/MacOS" "$APP_BUNDLE/Contents/Resources" "$DIST" "$DIST"
    # The qualified tools replace the locally built copy. Archive the Mac OCI client once.
    if (( ${#oci_archive[@]} )); then oci_archive=(micropod-oci); fi
    hvf_archive=(micropod-vmm mp-hvf-init.cpio vmlinux-hvf micropod-oci-tools)
elif [[ "${GITHUB_ACTIONS:-false}" != true || -n "${MICROPOD_VMM_DIR:-}" ]]; then
    VMM_DIR="${MICROPOD_VMM_DIR:-$ROOT/vmm}"
    if [[ -z "${MICROPOD_VMM_DIR:-}" && ! -d "$VMM_DIR" ]]; then
        for sibling in "$ROOT/../../vmm" "$ROOT/../vmm"; do
            if [[ -d "$sibling" ]]; then VMM_DIR="$sibling"; break; fi
        done
    fi
    if [ -d "$VMM_DIR" ] && [ "${MICROPOD_SKIP_VMM_BUILD:-0}" != "1" ] && command -v cargo >/dev/null && command -v go >/dev/null; then
        echo "==> Building HVF VMM (micropod-vmm + mp-hvf-init.cpio)"
        bash "$VMM_DIR/build.sh"
    fi
    if [ -x "$VMM_DIR/target/release/micropod-vmm" ] && [ -f "$VMM_DIR/target/mp-hvf-init.cpio" ]; then
        for vmm_dst in "$APP_BUNDLE/Contents/MacOS/micropod-vmm" "$DIST/micropod-vmm"; do
            install -m 755 "$VMM_DIR/target/release/micropod-vmm" "$vmm_dst"
            codesign --force --sign - --entitlements "$ROOT/signing/micropod-vmm.entitlements" "$vmm_dst"
            codesign --verify --strict "$vmm_dst"
        done
        install -m 644 "$VMM_DIR/target/mp-hvf-init.cpio" "$APP_BUNDLE/Contents/Resources/mp-hvf-init.cpio"
        install -m 644 "$VMM_DIR/target/mp-hvf-init.cpio" "$DIST/mp-hvf-init.cpio"
        hvf_archive=(micropod-vmm mp-hvf-init.cpio)
        if [ -n "${MICROPOD_HVF_KERNEL:-}" ]; then
            HVF_KERNEL="$MICROPOD_HVF_KERNEL"
        elif [ -f "$ROOT/.build/b8-kernel-out/Image" ]; then
            HVF_KERNEL="$ROOT/.build/b8-kernel-out/Image"
        else
            HVF_KERNEL="$ROOT/.build/local-kernel-pages/20261125-b5-16k/full-16k/Image"
        fi
        if [ -f "$HVF_KERNEL" ]; then
            install -m 644 "$HVF_KERNEL" "$APP_BUNDLE/Contents/Resources/vmlinux-hvf"
            install -m 644 "$HVF_KERNEL" "$DIST/vmlinux-hvf"
            hvf_archive+=(vmlinux-hvf)
            echo "==> HVF kernel bundled (vmlinux-hvf)"
        fi
        echo "==> HVF VMM bundled and signed (micropod-vmm + mp-hvf-init.cpio)"
    fi
fi

# An optional base disk for the hvf machine (raw .ext4 or zstd-compressed
# .ext4.zst), which `micropod setup` provisions a new machine's disk from
# without a network download.
if [[ -n "${MICROPOD_HVF_BASE_DISK:-}" ]]; then
    bash scripts/stage_hvf_base_disk.sh "$MICROPOD_HVF_BASE_DISK" "$APP_BUNDLE/Contents/Resources"
fi

# Optional offline sandbox vminit base disk (sandbox-vminit.ext4.zst or .ext4).
if [[ -n "${MICROPOD_SANDBOX_VMINIT_DISK:-}" ]]; then
    [ -f "$MICROPOD_SANDBOX_VMINIT_DISK" ] || { echo "!! MICROPOD_SANDBOX_VMINIT_DISK not found: $MICROPOD_SANDBOX_VMINIT_DISK" >&2; exit 1; }
    vminit_name="sandbox-vminit.ext4.zst"
    if [[ "$MICROPOD_SANDBOX_VMINIT_DISK" == *.ext4 ]]; then vminit_name="sandbox-vminit.ext4"; fi
    install -m 644 "$MICROPOD_SANDBOX_VMINIT_DISK" "$APP_BUNDLE/Contents/Resources/$vminit_name"
    echo "==> Sandbox vminit base disk bundled ($vminit_name)"
fi

# The in-VM helper for sandbox file operations, watches and idle sandboxes
# (a static linux/arm64 ELF — sealed as a resource, not signed as code).
# The API finds it at ../Resources relative to its executable.
if command -v go >/dev/null 2>&1; then
    bash scripts/build_guest.sh "$APP_BUNDLE/Contents/Resources/micropod-guest" >/dev/null
    echo "==> Sandbox guest helper bundled (micropod-guest)"
else
    echo "!! go not found — micropod-guest not bundled; sandbox file operations fall back to the image's shell"
fi

# Bundle the synchronized file-shares daemon — the shim auto-discovers it
# at ~/micropod/share-cache/socket and rewrites directory binds through it.
if [ -f "$BUILD_DIR/release/micropod-sharedfs" ]; then
    cp "$BUILD_DIR/release/micropod-sharedfs" "$APP_BUNDLE/Contents/MacOS/micropod-sharedfs"
    chmod +x "$APP_BUNDLE/Contents/MacOS/micropod-sharedfs"
    cp "$BUILD_DIR/release/micropod-sharedfs" "$DIST/micropod-sharedfs-bin"
    chmod +x "$DIST/micropod-sharedfs-bin"
    echo "==> Shared-fs daemon bundled (micropod-sharedfs)"
else
    echo "!! micropod-sharedfs not found in $BUILD_DIR/release — shared mounts will fall back to plain virtiofs"
fi

# Setup is copied outside this app before approval, so desktop replacement
# cannot replace the approved daemon or its future maintenance workers.
MICROPOD_RUNTIME_CONFIGURATION=release MICROPOD_RUNTIME_SIGN_IDENTITY=- \
    MICROPOD_RUNTIME_SKIP_BUILD=1 \
    MICROPOD_RUNTIME_VERSION="$VERSION" MICROPOD_RUNTIME_SOURCE_REVISION="$SOURCE_REVISION" \
    MICROPOD_RUNTIME_OUTPUT="$ROOT/$APP_BUNDLE/Contents/Helpers/Micropod Runtime Setup.app" \
    MICROPOD_RUNTIME_GUEST_TOOL="$ROOT/$APP_BUNDLE/Contents/Resources/micropod-guest" \
    bash scripts/package_runtime_setup.sh

# Generate Contents/Resources/release-manifest.json before the final bundle seal
# so codesign covers it alongside all bundled host, HVF and sandbox assets.
bash scripts/write_release_manifest.sh "$APP_BUNDLE"

# Re-seal: the helpers above were copied into Contents/MacOS after the
# first bundle signature, which left it invalid ("a sealed resource is
# missing or invalid") for unsigned/local installs. No --deep, so the
# helpers keep their own signatures (MicropodAPI's virtualization
# entitlement). make_dmg.sh re-signs everything for Developer ID builds.
codesign --force --sign - "$APP_BUNDLE"
codesign --verify --deep --strict "$APP_BUNDLE"

echo "==> Staging micropod CLI"
cp "$BUILD_DIR/release/micropod" "$DIST/micropod"
chmod +x "$DIST/micropod"
# `micropod sandbox` drives Virtualization.framework in-process.
codesign --force --sign - --entitlements signing/micropod-cli.entitlements "$DIST/micropod"

rm -rf "$DIST/bin"
mkdir -p "$DIST/bin"
ln -sfn "../$APP_NAME.app/Contents/MacOS/micropod-cli" "$DIST/bin/micropod"
ln -sfn "../$APP_NAME.app/Contents/MacOS/MicropodMCP" "$DIST/bin/micropod-mcp"
verify_targets=("$APP_BUNDLE")
if [[ "${MICROPOD_SKIP_TARBALL:-0}" == 1 ]]; then
    echo "==> Skipping pre-signing tarball (MICROPOD_SKIP_TARBALL=1)"
else
    echo "==> Staging deduplicated tarball (Micropod.app + bin/ symlinks)"
    if command -v pigz >/dev/null 2>&1; then
        tar -cf - -C "$DIST" "$APP_NAME.app" bin/micropod bin/micropod-mcp | pigz > "$DIST/Micropod.$VERSION.tgz"
    else
        tar -czf "$DIST/Micropod.$VERSION.tgz" -C "$DIST" "$APP_NAME.app" bin/micropod bin/micropod-mcp
    fi
    verify_targets+=("$DIST/Micropod.$VERSION.tgz")
fi

# Nothing above fails when a piece of the HVF runtime could not be built or
# found: this does, naming each one. MICROPOD_PACKAGE_WITHOUT_HVF=1 makes a
# local development package without it, which make_dmg.sh then refuses.
if [[ "${MICROPOD_PACKAGE_WITHOUT_HVF:-0}" == 1 ]]; then
    echo "!! MICROPOD_PACKAGE_WITHOUT_HVF=1: $APP_BUNDLE is a development package, not a release (no HVF runtime check)"
elif ! bash scripts/verify_release_payload.sh "${verify_targets[@]}"; then
    echo "!! The package lacks the HVF runtime. Point MICROPOD_HVF_DISTRIBUTION at a qualified payload (README), or build vmm/ with cargo, go, the aarch64-unknown-linux-musl target and MICROPOD_HVF_KERNEL. MICROPOD_PACKAGE_WITHOUT_HVF=1 packages a local development build without it." >&2
    exit 1
fi
ls -lh "$DIST"
echo "Done. Install: cp -R $APP_BUNDLE /Applications/"
