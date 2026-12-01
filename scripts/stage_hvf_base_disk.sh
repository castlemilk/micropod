#!/bin/bash
# Copy an optional HVF base disk into a package: an ext4 image (raw .ext4 or
# zstd-compressed .ext4.zst) that `micropod setup` (and `micropod machine
# install`) provisions a new machine's disk from when no disk is named. It
# lands in the app's Contents/Resources (and optional dist directory) as
# hvf-base-disk.ext4 or hvf-base-disk.ext4.zst.
#
#   scripts/stage_hvf_base_disk.sh <ext4-or-ext4.zst> <app-resources-dir> [dist-dir]
#
# Copies are clones on APFS (cp -c), so the sparse image costs nothing extra.
set -euo pipefail

disk=${1:?base disk ext4 or ext4.zst image}
resources=${2:?app Contents/Resources directory}
dist=${3:-}

[[ -f "$disk" && ! -L "$disk" ]] || { echo "MICROPOD_HVF_BASE_DISK: $disk is not a regular file" >&2; exit 1; }

# Detect zstd frame magic (28b52ffd at byte 0) vs raw ext4 superblock magic
# (0xEF53 little-endian at byte 1024 + 0x38 = 1080).
head_magic=$(dd if="$disk" bs=1 count=4 2>/dev/null | od -An -tx1 | tr -d ' \n')
if [[ "$head_magic" == "28b52ffd" ]]; then
    name=hvf-base-disk.ext4.zst
    other=hvf-base-disk.ext4
    if command -v zstd >/dev/null 2>&1; then
        ext4_magic=$((zstd -dc "$disk" 2>/dev/null || true) | dd bs=1 skip=1080 count=2 2>/dev/null | od -An -tx1 | tr -d ' \n')
        [[ "$ext4_magic" == "53ef" ]] || { echo "MICROPOD_HVF_BASE_DISK: $disk does not decompress to an ext4 image" >&2; exit 1; }
    fi
else
    magic=$(dd if="$disk" bs=1 skip=1080 count=2 2>/dev/null | od -An -tx1 | tr -d ' \n')
    [[ "$magic" == "53ef" ]] || { echo "MICROPOD_HVF_BASE_DISK: $disk is not an ext4 image or zstd-compressed ext4 image" >&2; exit 1; }
    name=hvf-base-disk.ext4
    other=hvf-base-disk.ext4.zst
fi

targets=("$resources")
if [[ -n "$dist" ]]; then targets+=("$dist"); fi

for dir in "${targets[@]}"; do
    mkdir -p "$dir"
    rm -f "$dir/$other"
    staged=$(mktemp "$dir/.$name.XXXXXX")
    rm -f "$staged"
    cp -c "$disk" "$staged" 2>/dev/null || cp "$disk" "$staged"
    chmod 644 "$staged"
    mv -f "$staged" "$dir/$name"
done
echo "==> HVF base disk bundled ($name, $(du -h "$disk" | cut -f1) on disk)"
