#!/bin/bash
# Install or uninstall Micropod (supports both remote signed releases via
# `curl -fsSL ... | bash` and local repository checkouts).
#
# Usage:
#   curl -fsSL https://raw.githubusercontent.com/castlemilk/micropod/master/scripts/install.sh | bash
#   curl -fsSL .../install.sh | bash -s -- [--headless] [--version X.Y.Z] [--no-setup] [--no-open]
#   ./scripts/install.sh [--headless] [--remote] [--version X.Y.Z] [--manifest-url URL] [--no-setup] [--no-open]
#   ./scripts/install.sh --uninstall
set -euo pipefail

APP_NAME="Micropod"
INSTALL_APP="/Applications/$APP_NAME.app"
BIN_DIR="$HOME/.local/bin"
CLI_BIN="$BIN_DIR/micropod"
MCP_BIN="$BIN_DIR/micropod-mcp"
SHAREDFS_BIN="$BIN_DIR/micropod-sharedfs"
DOCKER_SHIM_BIN="$BIN_DIR/micropod-docker-shim"
HEADLESS_CURRENT="$HOME/.micropod/current"
HEADLESS_RELEASES="$HOME/.micropod/releases"
REPO_SLUG="castlemilk/micropod"
RELEASE_PUBLIC_KEY="nJEL+JijqhfC7zxPlqxifCqBM06A3DGki/JmBFTW/VM="

UNINSTALL=0
HEADLESS=0
FORCE_REMOTE=0
FORCE_REPLACE=0
NO_SETUP=0
NO_OPEN=0
TARGET_VERSION=""
MANIFEST_URL=""

while [ $# -gt 0 ]; do
    case "$1" in
        --uninstall) UNINSTALL=1; shift ;;
        --headless) HEADLESS=1; shift ;;
        --remote) FORCE_REMOTE=1; shift ;;
        --force) FORCE_REPLACE=1; shift ;;
        --no-setup) NO_SETUP=1; shift ;;
        --no-open) NO_OPEN=1; shift ;;
        --version) TARGET_VERSION="${2:?--version requires X.Y.Z}"; shift 2 ;;
        --manifest-url) MANIFEST_URL="${2:?--manifest-url requires a URL}"; FORCE_REMOTE=1; shift 2 ;;
        -h | --help)
            sed -n '2,10p' "$0"
            exit 0
            ;;
        *) echo "!! unknown option: $1" >&2; exit 2 ;;
    esac
done

uninstall() {
    local uid plist label
    uid="$(id -u)"

    echo "==> Stopping $APP_NAME"
    pkill -x "$APP_NAME" 2>/dev/null || true
    sleep 1

    echo "==> Unloading and removing Micropod LaunchAgents"
    for label in \
        com.skunkworq.micropod.machine \
        com.skunkworq.micropod.api \
        com.skunkworq.micropod.rig-upgrade \
        com.skunkworq.micropod-sharedfs \
        dev.micropod.api; do
        launchctl bootout "gui/$uid/$label" 2>/dev/null || true
        rm -f "$HOME/Library/LaunchAgents/$label.plist"
    done
    for plist in "$HOME"/Library/LaunchAgents/com.skunkworq.micropod.service.*.plist; do
        [ -e "$plist" ] || continue
        label="$(basename "$plist" .plist)"
        launchctl bootout "gui/$uid/$label" 2>/dev/null || true
        rm -f "$plist"
    done

    pkill -x "micropod-sharedfs" 2>/dev/null || true
    pkill -x "micropod-docker-shim" 2>/dev/null || true
    pkill -x "MicropodAPI" 2>/dev/null || true

    if [ -e "$INSTALL_APP" ]; then
        echo "==> Removing $INSTALL_APP"
        rm -rf "$INSTALL_APP"
        /System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister \
            -u "$INSTALL_APP" 2>/dev/null || true
    fi
    if [ -L "$HEADLESS_CURRENT" ] || [ -e "$HEADLESS_CURRENT" ]; then
        echo "==> Removing $HEADLESS_CURRENT"
        rm -rf "$HEADLESS_CURRENT"
    fi

    echo "==> Removing CLI, MCP, and helper symlinks/binaries in $BIN_DIR"
    rm -f "$CLI_BIN" "$MCP_BIN" "${MCP_BIN}-bin" "$BIN_DIR/micropod-api-bin" \
        "$DOCKER_SHIM_BIN" "$SHAREDFS_BIN"

    echo "Uninstalled. (Micropod data in ~/.micropod, ~/Library/Application Support/Micropod, and"
    echo "preferences com.skunkworq.micropod were left in place.)"
    exit 0
}

[[ $UNINSTALL -eq 1 ]] && uninstall

# Fail closed before fetching manifests or arm64 artifacts on unsupported hosts.
check_host_platform() {
    [ "${MICROPOD_INSTALL_SKIP_HOST_CHECK:-0}" = "1" ] && return 0
    local os_name arch_name macos_ver macos_major
    os_name="${MICROPOD_INSTALL_UNAME_S:-$(uname -s)}"
    arch_name="${MICROPOD_INSTALL_UNAME_M:-$(uname -m)}"
    if [ "$os_name" != "Darwin" ]; then
        echo "!! Micropod requires macOS on Apple Silicon (arm64); detected OS '$os_name' ($arch_name)." >&2
        exit 1
    fi
    if [ "$arch_name" != "arm64" ]; then
        echo "!! Micropod requires Apple Silicon (arm64); Intel Macs ($arch_name) are unsupported for the native HVF, Apple Containerization, and Sandbox engines (refusing to download arm64 artifacts)." >&2
        exit 1
    fi
    macos_ver="${MICROPOD_INSTALL_MACOS_VERSION:-$(sw_vers -productVersion 2>/dev/null || echo 0)}"
    macos_major="${macos_ver%%.*}"
    if ! [[ "$macos_major" =~ ^[0-9]+$ ]] || [ "$macos_major" -lt 26 ]; then
        echo "!! Micropod requires macOS 26 or later (APFS); detected macOS '$macos_ver'." >&2
        exit 1
    fi
}

check_host_platform

# Pure-Python3 RFC 8032 Ed25519 signature verifier (zero external dependencies;
# uses stock /usr/bin/python3 stdlib so signed installs work on any macOS host).
verify_ed25519() {
    local message_file="$1" sig_file="$2" pubkey_b64="${3:-$RELEASE_PUBLIC_KEY}"
    /usr/bin/python3 - "$message_file" "$sig_file" "$pubkey_b64" <<'PY'
import base64, hashlib, sys

msg_path, sig_path, pk_b64 = sys.argv[1:4]
msg = open(msg_path, "rb").read()
raw_sig = open(sig_path, "rb").read()
if len(raw_sig) == 64:
    sig = raw_sig
else:
    sig = base64.b64decode(raw_sig.decode("utf-8").strip())
pk = base64.b64decode(pk_b64.strip())
if len(sig) != 64 or len(pk) != 32:
    sys.exit("invalid Ed25519 key or signature length")

p = 2**255 - 19
L = 2**252 + 27742317777372353535851937790883648493
d = (-121665 * pow(121666, p - 2, p)) % p
I = pow(2, (p - 1) // 4, p)

def xrecover(y):
    xx = (y * y - 1) * pow(d * y * y + 1, p - 2, p) % p
    x = pow(xx, (p + 3) // 8, p)
    if (x * x - xx) % p != 0:
        x = (x * I) % p
    if (x * x - xx) % p != 0:
        return None
    if x % 2 != 0:
        x = p - x
    return x

def decode_point(b):
    y = int.from_bytes(b, "little") & ((1 << 255) - 1)
    sign = b[31] >> 7
    if y >= p:
        return None
    x = xrecover(y)
    if x is None:
        return None
    if x == 0 and sign == 1:
        return None
    if (x & 1) != sign:
        x = p - x
    return (x, y, 1, (x * y) % p)

def point_add(P, Q):
    x1, y1, z1, t1 = P
    x2, y2, z2, t2 = Q
    A = ((y1 - x1) * (y2 - x2)) % p
    B = ((y1 + x1) * (y2 + x2)) % p
    C = (2 * d * t1 * t2) % p
    D = (2 * z1 * z2) % p
    E = (B - A) % p
    F = (D - C) % p
    G = (D + C) % p
    H = (B + A) % p
    return ((E * F) % p, (G * H) % p, (F * G) % p, (E * H) % p)

def scalar_mul(P, e):
    Q = (0, 1, 1, 0)
    while e > 0:
        if e & 1:
            Q = point_add(Q, P)
        P = point_add(P, P)
        e >>= 1
    return Q

def point_eq(P, Q):
    x1, y1, z1, _ = P
    x2, y2, z2, _ = Q
    return (x1 * z2 - x2 * z1) % p == 0 and (y1 * z2 - y2 * z1) % p == 0

By = (4 * pow(5, p - 2, p)) % p
Bx = xrecover(By)
B = (Bx, By, 1, (Bx * By) % p)

A = decode_point(pk)
R = decode_point(sig[:32])
S = int.from_bytes(sig[32:], "little")
if A is None or R is None or S >= L:
    sys.exit("malformed Ed25519 signature or public key")

k = int.from_bytes(hashlib.sha512(sig[:32] + pk + msg).digest(), "little") % L
if not point_eq(scalar_mul(B, S), point_add(R, scalar_mul(A, k))):
    sys.exit("Ed25519 signature verification failed")
PY
}

atomic_symlink() {
    local target="$1" link="$2" tmp
    mkdir -p "$(dirname "$link")"
    tmp="$(dirname "$link")/.$(basename "$link").tmp.$$"
    rm -f "$tmp"
    ln -s "$target" "$tmp"
    mv -f "$tmp" "$link"
}

retire_legacy_agents() {
    local uid
    uid="$(id -u)"
    for label in com.skunkworq.micropod-sharedfs dev.micropod.api; do
        if [ -f "$HOME/Library/LaunchAgents/$label.plist" ]; then
            launchctl bootout "gui/$uid/$label" 2>/dev/null || true
            rm -f "$HOME/Library/LaunchAgents/$label.plist"
            echo "==> Retired legacy LaunchAgent ($label)"
        fi
    done
}

install_bundle() {
    local source_app="$1" version_id="$2" target_root cli_target mcp_target

    retire_legacy_agents

    if [ "$HEADLESS" -eq 1 ]; then
        local release_dir="$HEADLESS_RELEASES/$version_id"
        local installed_app="$release_dir/$APP_NAME.app"
        echo "==> Installing headless bundle to $installed_app"
        mkdir -p "$release_dir"
        rm -rf "$installed_app"
        /usr/bin/ditto "$source_app" "$installed_app"
        atomic_symlink "$installed_app" "$HEADLESS_CURRENT"
        target_root="$HEADLESS_CURRENT"
    else
        echo "==> Stopping any running instance"
        pkill -x "$APP_NAME" 2>/dev/null || true
        sleep 1
        echo "==> Installing $INSTALL_APP"
        rm -rf "$INSTALL_APP"
        /usr/bin/ditto "$source_app" "$INSTALL_APP"
        touch "$INSTALL_APP"
        target_root="$INSTALL_APP"
    fi

    cli_target="$target_root/Contents/MacOS/micropod-cli"
    mcp_target="$target_root/Contents/MacOS/MicropodMCP"
    echo "==> Linking CLI + MCP server into $target_root"
    mkdir -p "$BIN_DIR"
    ln -sfn "$cli_target" "$CLI_BIN"
    ln -sfn "$mcp_target" "$MCP_BIN"
    rm -f "${MCP_BIN}-bin"

    if [ "$HEADLESS" -eq 1 ]; then
        if [ "$NO_SETUP" -eq 0 ]; then
            if [ -e "$HOME/.micropod/hvf/disk.ext4" ] || [ -e "$HOME/.micropod/hvf/micropod-vmm" ] || [ -d "$HOME/.micropod/hvf/versions" ]; then
                echo "==> Updating existing HVF runtime payload"
                "$CLI_BIN" update hvf stage --from "$target_root" --version "${version_id%%-*}" || true
                "$CLI_BIN" update hvf apply --force || true
            fi
            echo "==> Running headless setup (HVF machine, autostart, Docker shim, MicropodAPI LaunchAgent)"
            if [ "$FORCE_REPLACE" -eq 1 ]; then
                "$CLI_BIN" setup --headless --force
            else
                "$CLI_BIN" setup --headless
            fi
        fi
        echo
        echo "Installed (headless):"
        echo "  Bundle   $HEADLESS_CURRENT -> $(readlink "$HEADLESS_CURRENT")"
        echo "  CLI      $CLI_BIN"
        echo "  MCP      $MCP_BIN"
    else
        echo "==> Refreshing Launch Services registration"
        /System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister \
            -f "$INSTALL_APP" 2>/dev/null || true
        if [ "$NO_SETUP" -eq 0 ] && [ "$FORCE_REMOTE" -eq 1 ]; then
            echo "==> Running micropod setup"
            "$CLI_BIN" setup || true
        fi
        if [ "$NO_OPEN" -eq 0 ]; then
            echo "==> Starting $APP_NAME"
            open "$INSTALL_APP"
        fi
        echo
        echo "Installed:"
        echo "  App      $INSTALL_APP (Dock app + menu-bar item)"
        echo "  CLI      $CLI_BIN"
        echo "  MCP      $MCP_BIN"
    fi

    if [[ ":$PATH:" != *":$BIN_DIR:"* ]]; then
        echo "           (add $BIN_DIR to PATH to use micropod anywhere)"
    fi
    echo
    echo "MCP registration (~/Library/Application Support/Claude/claude_desktop_config.json):"
    echo '  "mcpServers": { "micropod": { "command": "'"$MCP_BIN"'" } }'
}

install_remote() {
    local work manifest_file sig_file artifact_url artifact_sha artifact_size artifact_kind version revision short_rev
    work="$(mktemp -d "${TMPDIR:-/tmp}/micropod-install.XXXXXX")"
    trap 'rm -rf "$work"' EXIT

    if [ -z "$MANIFEST_URL" ]; then
        if [ -z "$TARGET_VERSION" ]; then
            MANIFEST_URL="https://github.com/$REPO_SLUG/releases/latest/download/release-manifest.json"
        else
            TARGET_VERSION="${TARGET_VERSION#v}"
            MANIFEST_URL="https://github.com/$REPO_SLUG/releases/download/v${TARGET_VERSION}/release-manifest.json"
        fi
    fi

    manifest_file="$work/release-manifest.json"
    sig_file="$work/release-manifest.json.sig"
    echo "==> Fetching signed release manifest ($MANIFEST_URL)"
    curl -fsSL --retry 3 -o "$manifest_file" "$MANIFEST_URL"
    curl -fsSL --retry 3 -o "$sig_file" "${MANIFEST_URL}.sig"

    echo "==> Verifying release-manifest.json Ed25519 signature"
    verify_ed25519 "$manifest_file" "$sig_file" "$RELEASE_PUBLIC_KEY"

    read -r version revision artifact_kind artifact_url artifact_sha artifact_size < <(
        /usr/bin/python3 - "$manifest_file" <<'PY'
import json, sys
m = json.load(open(sys.argv[1]))
if m.get("schema") != 1:
    sys.exit("unsupported release-manifest schema")
arts = m.get("artifacts") or {}
kind, art = ("tarball", arts.get("tarball")) if (arts.get("tarball") or {}).get("url") else ("dmg", arts.get("dmg"))
if not art or not art.get("url") or not art.get("sha256") or not art.get("size"):
    sys.exit("release manifest contains no downloadable artifact")
print(m["version"], m["sourceRevision"], kind, art["url"], art["sha256"], art["size"])
PY
    )

    local archive="$work/Micropod.${artifact_kind}"
    echo "==> Downloading Micropod $version ($artifact_kind, $artifact_size bytes)"
    curl -fsSL --retry 3 -o "$archive" "$artifact_url"

    local actual_size actual_sha
    actual_size="$(stat -f %z "$archive")"
    actual_sha="$(shasum -a 256 "$archive" | awk '{print $1}')"
    [ "$actual_size" = "$artifact_size" ] || { echo "!! size mismatch: got $actual_size, expected $artifact_size" >&2; exit 1; }
    [ "$actual_sha" = "$artifact_sha" ] || { echo "!! SHA-256 mismatch: got $actual_sha, expected $artifact_sha" >&2; exit 1; }
    echo "==> Artifact SHA-256 verified ($actual_sha)"

    local extracted_app="$work/Micropod.app"
    if [ "$artifact_kind" = "tarball" ]; then
        mkdir -p "$work/unpack"
        tar -xzf "$archive" -C "$work/unpack"
        [ -d "$work/unpack/Micropod.app" ] || { echo "!! tarball does not contain Micropod.app" >&2; exit 1; }
        extracted_app="$work/unpack/Micropod.app"
    else
        mkdir -p "$work/mount"
        hdiutil attach -quiet -nobrowse -readonly -noautoopen -mountpoint "$work/mount" "$archive"
        trap 'hdiutil detach -quiet -force "$work/mount" 2>/dev/null || true; rm -rf "$work"' EXIT
        /usr/bin/ditto "$work/mount/Micropod.app" "$extracted_app"
        hdiutil detach -quiet "$work/mount" || hdiutil detach -quiet -force "$work/mount" || true
    fi

    short_rev="${revision:0:12}"
    install_bundle "$extracted_app" "${version}-${short_rev}"
}

# Detect whether we are running from a local Micropod repository checkout or
# piped/remote (`curl ... | bash` or `--remote`).
SCRIPT_SOURCE="${BASH_SOURCE[0]:-}"
LOCAL_ROOT=""
if [ "$FORCE_REMOTE" -eq 0 ] && [ -n "$SCRIPT_SOURCE" ] && [ -f "$SCRIPT_SOURCE" ]; then
    CANDIDATE_ROOT="$(cd "$(dirname "$SCRIPT_SOURCE")/.." && pwd)"
    if [ -f "$CANDIDATE_ROOT/Package.swift" ] && [ -f "$CANDIDATE_ROOT/scripts/package_app.sh" ]; then
        LOCAL_ROOT="$CANDIDATE_ROOT"
    fi
fi

if [ -z "$LOCAL_ROOT" ] || [ -n "$TARGET_VERSION" ] || [ -n "$MANIFEST_URL" ]; then
    FORCE_REMOTE=1
    install_remote
    exit 0
fi

APP_BUNDLE="$LOCAL_ROOT/dist/$APP_NAME.app"
if [ ! -d "$APP_BUNDLE" ]; then
    echo "==> $APP_BUNDLE not found — building it first"
    (cd "$LOCAL_ROOT" && ./scripts/package_app.sh)
fi

LOCAL_VER="$(/usr/libexec/PlistBuddy -c 'Print :CFBundleShortVersionString' "$APP_BUNDLE/Contents/Info.plist" 2>/dev/null || echo dev)"
LOCAL_REV="$(/usr/libexec/PlistBuddy -c 'Print :MicropodSourceRevision' "$APP_BUNDLE/Contents/Info.plist" 2>/dev/null || echo local)"

# Keep optional debug copies in ~/.local/bin when built locally.
if [ -f "$LOCAL_ROOT/dist/micropod-docker-shim-bin" ]; then
    mkdir -p "$BIN_DIR"
    cp "$LOCAL_ROOT/dist/micropod-docker-shim-bin" "$DOCKER_SHIM_BIN"
    chmod +x "$DOCKER_SHIM_BIN"
    echo "==> Installed Docker API shim to $DOCKER_SHIM_BIN"
fi
if [ -f "$LOCAL_ROOT/dist/micropod-sharedfs-bin" ]; then
    mkdir -p "$BIN_DIR"
    cp "$LOCAL_ROOT/dist/micropod-sharedfs-bin" "$SHAREDFS_BIN"
    chmod +x "$SHAREDFS_BIN"
    echo "==> Installed shared-fs daemon to $SHAREDFS_BIN"
fi
if [ -f "$LOCAL_ROOT/plugins/micropod/skills/micropod/SKILL.md" ]; then
    mkdir -p "$HOME/.claude/skills"
    rm -rf "$HOME/.claude/skills/micropod"
    cp -R "$LOCAL_ROOT/plugins/micropod/skills/micropod" "$HOME/.claude/skills/micropod"
    echo "==> Installed agent skill to ~/.claude/skills/micropod"
fi

install_bundle "$APP_BUNDLE" "${LOCAL_VER}-${LOCAL_REV:0:12}"
