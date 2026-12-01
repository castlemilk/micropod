#!/bin/bash
# Generate release-manifest.json (and optional Ed25519 signature release-manifest.json.sig)
# hashing all bundled Micropod host binaries, HVF payload assets (including every file under
# micropod-oci-tools/), sandbox assets, and optional DMG/tarball artifacts.
#
# Usage:
#   scripts/write_release_manifest.sh <Micropod.app>
#       [--output <path>]
#       [--channel <stable|qualification|local>]
#       [--dmg <path>] [--dmg-url <url>] [--dmg-signature <base64>]
#       [--tarball <path>] [--tarball-url <url>] [--tarball-signature <base64>]
#
# Signing:
#   If SPARKLE_SIGN_UPDATE and SPARKLE_ED_KEY_FILE are set, signs the manifest
#   with Sparkle's sign_update and writes <output>.sig (base64 Ed25519 signature).
#   Alternatively, if MICROPOD_ED25519_KEY_FILE (PEM or raw base64 seed) is set,
#   signs with openssl/python when available.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
APP="${1:?usage: write_release_manifest.sh <Micropod.app> [options]}"
shift

OUTPUT="$APP/Contents/Resources/release-manifest.json"
CHANNEL="${MICROPOD_RELEASE_CHANNEL:-stable}"
DMG_PATH=""
DMG_URL=""
DMG_SIG=""
TGZ_PATH=""
TGZ_URL=""
TGZ_SIG=""

while [ $# -gt 0 ]; do
    case "$1" in
        --output) OUTPUT="$2"; shift 2 ;;
        --channel) CHANNEL="$2"; shift 2 ;;
        --dmg) DMG_PATH="$2"; shift 2 ;;
        --dmg-url) DMG_URL="$2"; shift 2 ;;
        --dmg-signature) DMG_SIG="$2"; shift 2 ;;
        --tarball) TGZ_PATH="$2"; shift 2 ;;
        --tarball-url) TGZ_URL="$2"; shift 2 ;;
        --tarball-signature) TGZ_SIG="$2"; shift 2 ;;
        *) echo "!! unknown option: $1" >&2; exit 2 ;;
    esac
done

[ -d "$APP/Contents" ] || { echo "!! $APP is not a valid app bundle" >&2; exit 1; }
mkdir -p "$(dirname "$OUTPUT")"

VMINIT_DIGEST="${MICROPOD_SANDBOX_VMINIT_DIGEST:-}"
if [ -z "$VMINIT_DIGEST" ] && [ -f "$ROOT/Sources/MicropodRuntime/SandboxVM.swift" ]; then
    VMINIT_DIGEST=$(sed -n 's/.*digest: "\(sha256:[0-9a-f]\{64\}\)".*/\1/p' "$ROOT/Sources/MicropodRuntime/SandboxVM.swift" | head -1 || true)
fi

python3 - "$APP" "$OUTPUT" "$CHANNEL" "$ROOT/release/updater-policy.json" \
    "$DMG_PATH" "$DMG_URL" "$DMG_SIG" "$TGZ_PATH" "$TGZ_URL" "$TGZ_SIG" "$VMINIT_DIGEST" <<'PY'
import datetime
import hashlib
import json
import os
import pathlib
import plistlib
import sys

(
    app_arg,
    output_arg,
    channel,
    policy_arg,
    dmg_path,
    dmg_url,
    dmg_sig,
    tgz_path,
    tgz_url,
    tgz_sig,
    vminit_digest,
) = sys.argv[1:]

app = pathlib.Path(app_arg)
info_path = app / "Contents" / "Info.plist"
info = plistlib.loads(info_path.read_bytes()) if info_path.is_file() else {}
policy_path = pathlib.Path(policy_arg)
policy = json.loads(policy_path.read_text()) if policy_path.is_file() else {}

version = str(info.get("CFBundleShortVersionString") or "0.0.0")
source_revision = str(info.get("MicropodSourceRevision") or "0" * 40)
protocol_version = int(info.get("MicropodWorkloadProtocol") or policy.get("workloadProtocol") or 1)
minimum_update_version = str(
    info.get("MicropodMinimumUpdateVersion") or policy.get("minimumUpdateVersion") or "0.13.6"
)


def sha256_file(path: pathlib.Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        while True:
            chunk = f.read(1 << 20)
            if not chunk:
                break
            h.update(chunk)
    return h.hexdigest()


# Host binaries inside Contents/MacOS/
bundle_files = {}
macos_dir = app / "Contents" / "MacOS"
for name in [
    "Micropod",
    "micropod-cli",
    "MicropodAPI",
    "MicropodMCP",
    "micropod-docker-shim",
    "micropod-sharedfs",
    "MicropodRuntimeHost",
    "micropod-oci",
    "micropod-vmm",
]:
    candidate = macos_dir / name
    if candidate.is_file() and not candidate.is_symlink():
        bundle_files[f"Contents/MacOS/{name}"] = sha256_file(candidate)

# HVF payload files
resources_dir = app / "Contents" / "Resources"
hvf_files = {}
vmm_path = macos_dir / "micropod-vmm"
if vmm_path.is_file() and not vmm_path.is_symlink():
    hvf_files["micropod-vmm"] = sha256_file(vmm_path)

for res_name in [
    "vmlinux-hvf",
    "mp-hvf-init.cpio",
    "hvf-base-disk.ext4.zst",
    "hvf-base-disk.ext4",
]:
    candidate = resources_dir / res_name
    if candidate.is_file() and not candidate.is_symlink():
        hvf_files[res_name] = sha256_file(candidate)

tools_dir = resources_dir / "micropod-oci-tools"
if tools_dir.is_dir() and not tools_dir.is_symlink():
    for root, dirs, filenames in os.walk(tools_dir):
        dirs.sort()
        for filename in sorted(filenames):
            full = pathlib.Path(root) / filename
            if full.is_file() and not full.is_symlink():
                rel = full.relative_to(resources_dir).as_posix()
                hvf_files[rel] = sha256_file(full)

hvf_payload = None
if hvf_files:
    digest_hasher = hashlib.sha256()
    for key in sorted(hvf_files.keys()):
        digest_hasher.update(f"{key}={hvf_files[key]}\n".encode("utf-8"))
    hvf_payload = {
        "digest": digest_hasher.hexdigest(),
        "files": {k: hvf_files[k] for k in sorted(hvf_files.keys())},
    }

# Sandbox assets
sandbox = {}
guest_path = resources_dir / "micropod-guest"
if guest_path.is_file() and not guest_path.is_symlink():
    guest_sha = sha256_file(guest_path)
    sandbox["guestSha256"] = guest_sha
    bundle_files["Contents/Resources/micropod-guest"] = guest_sha
if vminit_digest:
    sandbox["vminitDigest"] = vminit_digest
for vminit_disk in ["sandbox-vminit.ext4.zst", "sandbox-vminit.ext4"]:
    candidate = resources_dir / vminit_disk
    if candidate.is_file() and not candidate.is_symlink():
        disk_sha = sha256_file(candidate)
        sandbox["vminitDiskSha256"] = disk_sha
        bundle_files[f"Contents/Resources/{vminit_disk}"] = disk_sha


def make_artifact(path_str: str, url_str: str, sig_str: str):
    if not path_str:
        return None
    p = pathlib.Path(path_str)
    if not p.is_file():
        raise SystemExit(f"artifact not found: {p}")
    entry = {
        "sha256": sha256_file(p),
        "size": p.stat().st_size,
    }
    if url_str:
        entry["url"] = url_str
    if sig_str:
        entry["edSignature"] = sig_str
    return entry


artifacts = {}
dmg_entry = make_artifact(dmg_path, dmg_url, dmg_sig)
if dmg_entry:
    artifacts["dmg"] = dmg_entry
tgz_entry = make_artifact(tgz_path, tgz_url, tgz_sig)
if tgz_entry:
    artifacts["tarball"] = tgz_entry

manifest = {
    "schema": 1,
    "version": version,
    "sourceRevision": source_revision,
    "channel": channel,
    "publishedAt": datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
    "protocolVersion": protocol_version,
    "minimumUpdateVersion": minimum_update_version,
}
if artifacts:
    manifest["artifacts"] = artifacts
if bundle_files:
    manifest["files"] = {k: bundle_files[k] for k in sorted(bundle_files.keys())}
if hvf_payload is not None:
    manifest["hvfPayload"] = hvf_payload
if sandbox:
    manifest["sandbox"] = sandbox

pathlib.Path(output_arg).write_text(
    json.dumps(manifest, indent=2, sort_keys=True) + "\n", encoding="utf-8"
)
PY

rm -f "$OUTPUT.sig"
if [ -n "${SPARKLE_SIGN_UPDATE:-}" ] && [ -n "${SPARKLE_ED_KEY_FILE:-}" ]; then
    signature=$("$SPARKLE_SIGN_UPDATE" --ed-key-file "$SPARKLE_ED_KEY_FILE" "$OUTPUT" \
        | sed -n 's/.*sparkle:edSignature="\([^"]*\)".*/\1/p')
    [ -n "$signature" ] || { echo "!! sign_update printed no signature for $OUTPUT" >&2; exit 1; }
    printf '%s\n' "$signature" > "$OUTPUT.sig"
    echo "==> Release manifest written and signed ($OUTPUT + .sig)"
elif [ -n "${MICROPOD_ED25519_KEY_FILE:-}" ]; then
    # Fallback signing using openssl (OpenSSL 3+) when a PEM Ed25519 key is supplied.
    sig_bin="$(mktemp)"
    trap 'rm -f "$sig_bin"' EXIT
    openssl pkeyutl -sign -inkey "$MICROPOD_ED25519_KEY_FILE" -rawin -in "$OUTPUT" -out "$sig_bin"
    base64 < "$sig_bin" | tr -d '\n' > "$OUTPUT.sig"
    printf '\n' >> "$OUTPUT.sig"
    echo "==> Release manifest written and signed ($OUTPUT + .sig)"
else
    echo "==> Release manifest written ($OUTPUT; unsigned — set SPARKLE_SIGN_UPDATE + SPARKLE_ED_KEY_FILE to sign)"
fi
