#!/usr/bin/env bash
# Deterministic minimal Alpine Linux ARM64 ext4 base disk builder for Micropod
# HVF microVMs (designed for ubuntu-24.04-arm GitHub runners or Linux arm64 hosts).
#
# Produces:
#   <output-dir>/hvf-base-disk.ext4.zst
#   <output-dir>/hvf-base-disk.ext4.zst.sha256
#
# Usage:
#   ci/build-base-disk.sh [--output-dir <dir>] [--size-mb <MB>]
set -euo pipefail

OUTPUT_DIR="${PWD}/dist/base-disk"
SIZE_MB=4096
ALPINE_BRANCH="v3.21"
ALPINE_VERSION="3.21.3"
ALPINE_MINIROOTFS_URL="https://dl-cdn.alpinelinux.org/alpine/${ALPINE_BRANCH}/releases/aarch64/alpine-minirootfs-${ALPINE_VERSION}-aarch64.tar.gz"
ALPINE_MINIROOTFS_SHA256="ead8a4b37867bd19e7417dd078748e2312c0aea364403d96758d63ea8ff261ea"
APK_TOOLS_STATIC_VER="${APK_TOOLS_STATIC_VER:-}"
FIXED_UUID="7c9f6240-7b6a-4f10-8f3c-1b2e3d4c5a60"
SOURCE_DATE_EPOCH="${SOURCE_DATE_EPOCH:-1735689600}"

while [ $# -gt 0 ]; do
    case "$1" in
        --output-dir) OUTPUT_DIR="$2"; shift 2 ;;
        --size-mb) SIZE_MB="$2"; shift 2 ;;
        -h | --help) sed -n '2,12p' "$0"; exit 0 ;;
        *) echo "!! unknown argument: $1" >&2; exit 2 ;;
    esac
done

for tool in curl tar mke2fs e2fsck zstd sha256sum; do
    command -v "$tool" >/dev/null 2>&1 || { echo "!! required tool missing: $tool" >&2; exit 1; }
done

WORK="$(mktemp -d "${TMPDIR:-/tmp}/micropod-base-disk.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

ROOTFS="$WORK/rootfs"
mkdir -p "$ROOTFS" "$OUTPUT_DIR"

echo "==> Fetching Alpine ${ALPINE_VERSION} aarch64 minirootfs"
curl -fsSL --retry 3 -o "$WORK/minirootfs.tar.gz" "$ALPINE_MINIROOTFS_URL"
actual_sha="$(sha256sum "$WORK/minirootfs.tar.gz" | awk '{print $1}')"
if [ "$actual_sha" != "$ALPINE_MINIROOTFS_SHA256" ]; then
    echo "!! minirootfs SHA-256 mismatch: got $actual_sha, expected $ALPINE_MINIROOTFS_SHA256" >&2
    exit 1
fi
tar -xzf "$WORK/minirootfs.tar.gz" -C "$ROOTFS"

echo "==> Installing deterministic base packages (iptables, nftables, iproute2, e2fsprogs, musl, ca-certificates)"
mkdir -p "$WORK/apk-static"
if [ -z "$APK_TOOLS_STATIC_VER" ]; then
    curl -fsSL --retry 3 -o "$WORK/APKINDEX.tar.gz" \
        "https://dl-cdn.alpinelinux.org/alpine/${ALPINE_BRANCH}/main/aarch64/APKINDEX.tar.gz"
    APK_TOOLS_STATIC_VER="$(tar -xzO -f "$WORK/APKINDEX.tar.gz" APKINDEX | awk '
        /^P:apk-tools-static$/ { found = 1; next }
        found && /^V:/ { print substr($0, 3); found = 0 }
        /^$/ { found = 0 }
    ')"
    [ -n "$APK_TOOLS_STATIC_VER" ] || { echo "!! could not resolve apk-tools-static version from ${ALPINE_BRANCH} APKINDEX" >&2; exit 1; }
fi
APK_TOOLS_STATIC_URL="https://dl-cdn.alpinelinux.org/alpine/${ALPINE_BRANCH}/main/aarch64/apk-tools-static-${APK_TOOLS_STATIC_VER}.apk"
echo "==> Fetching apk-tools-static ${APK_TOOLS_STATIC_VER}"
curl -fsSL --retry 3 -o "$WORK/apk-tools-static.apk" "$APK_TOOLS_STATIC_URL"
tar -xzf "$WORK/apk-tools-static.apk" -C "$WORK/apk-static" sbin/apk.static 2>/dev/null || \
    tar -xzf "$WORK/apk-tools-static.apk" -C "$WORK/apk-static"

APK_BIN="$WORK/apk-static/sbin/apk.static"
[ -x "$APK_BIN" ] || { echo "!! apk.static missing after extraction" >&2; exit 1; }

# Configure repositories pointing at the pinned Alpine branch.
mkdir -p "$ROOTFS/etc/apk"
cat > "$ROOTFS/etc/apk/repositories" <<EOF
https://dl-cdn.alpinelinux.org/alpine/${ALPINE_BRANCH}/main
https://dl-cdn.alpinelinux.org/alpine/${ALPINE_BRANCH}/community
EOF

"$APK_BIN" --root "$ROOTFS" --arch aarch64 --no-cache --initdb \
    --keys-dir "$ROOTFS/etc/apk/keys" \
    add alpine-baselayout alpine-keys busybox musl ca-certificates iptables nftables iproute2 e2fsprogs

# Prepare mount points expected by mp-hvf-init and micropod runner.
mkdir -p \
    "$ROOTFS/dev" "$ROOTFS/proc" "$ROOTFS/sys" "$ROOTFS/run" "$ROOTFS/tmp" \
    "$ROOTFS/var/lib/containerd" "$ROOTFS/var/lib/buildkit" "$ROOTFS/var/lib/micropod" \
    "$ROOTFS/mnt/tools" "$ROOTFS/mnt/caches" "$ROOTFS/etc/cni/net.d"
chmod 1777 "$ROOTFS/tmp"

# Remove nondeterministic caches/logs before imaging.
rm -rf "$ROOTFS/var/cache/apk/"* "$ROOTFS/tmp/"* "$ROOTFS/var/log/"*

# Normalize mtimes for reproducible ext4 image contents.
find "$ROOTFS" -exec touch -h -d "@${SOURCE_DATE_EPOCH}" {} + 2>/dev/null || true

IMG="$WORK/hvf-base-disk.ext4"
echo "==> Building ${SIZE_MB} MiB sparse ext4 image (UUID ${FIXED_UUID})"
truncate -s "${SIZE_MB}M" "$IMG"
E2FSPROGS_FAKE_TIME="$SOURCE_DATE_EPOCH" mke2fs \
    -t ext4 \
    -d "$ROOTFS" \
    -L micropod-root \
    -U "$FIXED_UUID" \
    -b 4096 \
    -O "^metadata_csum_seed,^sparse_super2,resize_inode" \
    -m 1 \
    -F "$IMG"

echo "==> Verifying ext4 filesystem integrity"
e2fsck -fn "$IMG"

OUT_ZST="$OUTPUT_DIR/hvf-base-disk.ext4.zst"
echo "==> Compressing to $OUT_ZST (zstd -19)"
zstd -19 --force --threads=0 -o "$OUT_ZST" "$IMG"
(cd "$OUTPUT_DIR" && sha256sum "hvf-base-disk.ext4.zst") > "${OUT_ZST}.sha256"

ls -lh "$OUT_ZST" "${OUT_ZST}.sha256"
cat "${OUT_ZST}.sha256"
