#!/usr/bin/env bash
# Read-only verification of a published Micropod release (vX.Y.Z):
#   1. GitHub Release exists, is public, and carries all required assets.
#   2. release-manifest.json verifies against Micropod's embedded Ed25519 key
#      and lists the bundled HVF runtime + base disk.
#   3. Go SDK module tag sdk/go/vX.Y.Z exists on origin.
#   4. Live GitHub Pages routes + Sparkle appcast return HTTP 200.
#   5. Optional --check-dmg downloads Micropod.dmg, checks SHA-256, and runs spctl.
#
# Usage:
#   scripts/release_verify.sh [--repo <owner/repo>] [--check-dmg] <X.Y.Z>
set -euo pipefail

REPO="${MICROPOD_REPO:-castlemilk/micropod}"
SITE_BASE="${MICROPOD_SITE_BASE:-https://castlemilk.github.io/micropod}"
CHECK_DMG=0
VERSION=""

while [ $# -gt 0 ]; do
    case "$1" in
        --repo) REPO="$2"; shift 2 ;;
        --site-base) SITE_BASE="$2"; shift 2 ;;
        --check-dmg) CHECK_DMG=1; shift ;;
        -h | --help) sed -n '2,12p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
        -*) echo "!! unknown option: $1" >&2; exit 2 ;;
        *)
            [ -z "$VERSION" ] || { echo "!! provide one version only" >&2; exit 2; }
            VERSION="${1#v}"
            shift
            ;;
    esac
done

if ! [[ "$VERSION" =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]; then
    echo "!! version must be canonical semver X.Y.Z (got '${VERSION}')" >&2
    exit 2
fi
TAG="v${VERSION}"
ROOT="$(cd "$(dirname "$0")/.." && pwd)"

for tool in gh curl jq openssl python3 git; do
    command -v "$tool" >/dev/null 2>&1 || { echo "!! missing required tool: $tool" >&2; exit 1; }
done

echo "==> Checking GitHub Release $TAG on $REPO"
REL_JSON="$(gh release view "$TAG" -R "$REPO" --json tagName,isDraft,url,assets)"
IS_DRAFT="$(printf '%s' "$REL_JSON" | jq -r '.isDraft')"
[ "$IS_DRAFT" = "false" ] || { echo "!! release $TAG is still a draft" >&2; exit 1; }

for asset in \
    "Micropod.dmg" \
    "Micropod.dmg.sha256" \
    "Micropod.${VERSION}.tgz" \
    "Micropod.${VERSION}.tgz.sha256" \
    "release-manifest.json" \
    "release-manifest.json.sig" \
    "micropod-sdk-${VERSION}.tgz"; do
    printf '%s' "$REL_JSON" | jq -e --arg name "$asset" 'any(.assets[]; .name == $name and .size > 0)' >/dev/null || {
        echo "!! missing or empty release asset: $asset" >&2
        exit 1
    }
    echo "  ok  asset: $asset"
done

echo "==> Verifying Ed25519 signature and contents of release-manifest.json"
python3 - "$ROOT" "$REPO" "$TAG" "$VERSION" <<'PY'
import base64, json, pathlib, re, subprocess, sys, tempfile, urllib.request

root, repo, tag, version = sys.argv[1:]
pub_b64 = None
for p in pathlib.Path(root, "Sources", "MicropodCore").rglob("*.swift"):
    m = re.search(r'publicKey\s*=\s*"([A-Za-z0-9+/=]{40,50})"', p.read_text())
    if m:
        pub_b64 = m.group(1)
        break
if not pub_b64:
    raise SystemExit("!! could not locate embedded MicropodReleaseSigning.publicKey")

base = f"https://github.com/{repo}/releases/download/{tag}"
manifest_bytes = urllib.request.urlopen(f"{base}/release-manifest.json").read()
sig_b64 = urllib.request.urlopen(f"{base}/release-manifest.json.sig").read().decode().strip()

raw_pub = base64.b64decode(pub_b64)
spki_der = bytes.fromhex("302a300506032b6570032100") + raw_pub
pub_pem = "-----BEGIN PUBLIC KEY-----\n" + base64.b64encode(spki_der).decode() + "\n-----END PUBLIC KEY-----\n"

with tempfile.TemporaryDirectory() as td:
    td = pathlib.Path(td)
    (td / "manifest.json").write_bytes(manifest_bytes)
    (td / "manifest.sig").write_bytes(base64.b64decode(sig_b64))
    (td / "pub.pem").write_text(pub_pem)
    subprocess.run(
        ["openssl", "pkeyutl", "-verify", "-pubin", "-inkey", str(td / "pub.pem"),
         "-rawin", "-in", str(td / "manifest.json"), "-sigfile", str(td / "manifest.sig")],
        check=True, stdout=subprocess.DEVNULL,
    )

doc = json.loads(manifest_bytes)
assert doc.get("schema") == 1, f"unexpected schema: {doc.get('schema')}"
assert doc.get("version") == version, f"manifest version {doc.get('version')} != {version}"
hvf_files = (doc.get("hvfPayload") or {}).get("files") or {}
for req in ("micropod-vmm", "vmlinux-hvf", "mp-hvf-init.cpio"):
    assert req in hvf_files, f"missing {req} in hvfPayload.files"
has_disk = ("hvf-base-disk.ext4.zst" in hvf_files) or ("hvf-base-disk.ext4" in hvf_files)
assert has_disk, "missing bundled base disk in hvfPayload.files"
print(f"  ok  Ed25519 signature valid (schema 1, {len(hvf_files)} HVF files, digest {doc['hvfPayload']['digest'][:16]}...)")
PY

echo "==> Checking Go SDK module tag sdk/go/$TAG"
git ls-remote --exit-code "https://github.com/${REPO}.git" "refs/tags/sdk/go/${TAG}" >/dev/null || {
    echo "!! missing Go module tag sdk/go/${TAG}" >&2
    exit 1
}
echo "  ok  tag sdk/go/${TAG} present"

echo "==> Checking live website routes on $SITE_BASE"
for route in "" "benchmarks/" "docs/" "api/" "blog/" "appcast.xml"; do
    code="$(curl -fsSL -o /dev/null -w '%{http_code}' "${SITE_BASE}/${route}")"
    [ "$code" = "200" ] || { echo "!! ${SITE_BASE}/${route} returned HTTP $code" >&2; exit 1; }
    echo "  ok  200 ${SITE_BASE}/${route}"
done

if [ "$CHECK_DMG" -eq 1 ]; then
    TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/micropod-dmg-verify.XXXXXX")"
    trap 'rm -rf "$TMP_DIR"' EXIT
    echo "==> Downloading Micropod.dmg and verifying SHA-256 + Gatekeeper"
    curl -fsSL -o "$TMP_DIR/Micropod.dmg" "https://github.com/${REPO}/releases/download/${TAG}/Micropod.dmg"
    curl -fsSL -o "$TMP_DIR/Micropod.dmg.sha256" "https://github.com/${REPO}/releases/download/${TAG}/Micropod.dmg.sha256"
    (cd "$TMP_DIR" && shasum -a 256 -c Micropod.dmg.sha256)
    if [ "$(uname -s)" = "Darwin" ]; then
        spctl --assess --type open --context context:primary-signature "$TMP_DIR/Micropod.dmg"
        echo "  ok  Gatekeeper accepted Micropod.dmg"
    fi
fi

echo "==> Micropod $TAG verified cleanly"
