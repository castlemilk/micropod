#!/usr/bin/env bash
# Read-only verification of a published Micropod release (vX.Y.Z):
#   1. GitHub Release exists, is public, and carries all required assets
#      (a qualified release carries qualification-*; a tag build, the SDK tgz).
#   2. release-manifest.json verifies against Micropod's embedded Ed25519 key
#      and lists the bundled HVF runtime + base disk.
#   3. Go SDK module tag sdk/go/vX.Y.Z exists on origin.
#   4. Live GitHub Pages routes + Sparkle appcasts return HTTP 200.
#   5. An update feed offers this release: an installable item must be this
#      build (DMG URL, EdDSA signature, length and source revision from the
#      signed manifest). Fails when no feed lists it, as with a tag build.
#   6. Optional --check-dmg downloads Micropod.dmg, checks SHA-256, and runs spctl.
#
# Usage:
#   scripts/release_verify.sh [--repo <owner/repo>] [--channel auto|stable|qualification]
#                             [--wait SECONDS] [--check-dmg] <X.Y.Z>
#   --channel  the feed that must offer it (default auto: either feed)
#   --wait     poll the feeds this long for the Pages deploy (default 0)
set -euo pipefail

REPO="${MICROPOD_REPO:-castlemilk/micropod}"
SITE_BASE="${MICROPOD_SITE_BASE:-https://castlemilk.github.io/micropod}"
CHECK_DMG=0
CHANNEL=auto
WAIT=0
VERSION=""

while [ $# -gt 0 ]; do
    case "$1" in
        --repo) REPO="$2"; shift 2 ;;
        --site-base) SITE_BASE="$2"; shift 2 ;;
        --check-dmg) CHECK_DMG=1; shift ;;
        --channel) CHANNEL="$2"; shift 2 ;;
        --wait) WAIT="$2"; shift 2 ;;
        -h | --help) sed -n '2,19p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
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
case "$CHANNEL" in auto | stable | qualification) ;; *) echo "!! --channel is auto, stable or qualification" >&2; exit 2 ;; esac
[[ "$WAIT" =~ ^[0-9]+$ ]] || { echo "!! --wait takes whole seconds" >&2; exit 2; }
TAG="v${VERSION}"
ROOT="$(cd "$(dirname "$0")/.." && pwd)"

for tool in gh curl jq openssl python3 git; do
    command -v "$tool" >/dev/null 2>&1 || { echo "!! missing required tool: $tool" >&2; exit 1; }
done
WORK="$(mktemp -d "${TMPDIR:-/tmp}/micropod-release-verify.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

echo "==> Checking GitHub Release $TAG on $REPO"
REL_JSON="$(gh release view "$TAG" -R "$REPO" --json tagName,isDraft,url,assets)"
IS_DRAFT="$(printf '%s' "$REL_JSON" | jq -r '.isDraft')"
[ "$IS_DRAFT" = "false" ] || { echo "!! release $TAG is still a draft" >&2; exit 1; }

QUALIFIED=0
printf '%s' "$REL_JSON" | jq -e 'any(.assets[]; .name == "qualification-source.txt")' >/dev/null && QUALIFIED=1
required=(
    "Micropod.dmg"
    "Micropod.dmg.sha256"
    "Micropod.${VERSION}.tgz"
    "Micropod.${VERSION}.tgz.sha256"
    "release-manifest.json"
    "release-manifest.json.sig"
)
if [ "$QUALIFIED" -eq 1 ]; then
    # Published from a frozen qualified draft (release.yml publication_version).
    required+=("qualification-source.txt" "qualification-appcast.xml")
else
    # A tag build: it also uploads the SDK tarball, but never reaches a feed.
    required+=("micropod-sdk-${VERSION}.tgz")
fi
for asset in "${required[@]}"; do
    printf '%s' "$REL_JSON" | jq -e --arg name "$asset" 'any(.assets[]; .name == $name and .size > 0)' >/dev/null || {
        echo "!! missing or empty release asset: $asset" >&2
        exit 1
    }
    echo "  ok  asset: $asset"
done

echo "==> Verifying Ed25519 signature and contents of release-manifest.json"
curl -fsSL -o "$WORK/release-manifest.json" "https://github.com/${REPO}/releases/download/${TAG}/release-manifest.json"
curl -fsSL -o "$WORK/release-manifest.json.sig" "https://github.com/${REPO}/releases/download/${TAG}/release-manifest.json.sig"
python3 - "$ROOT" "$WORK" "$VERSION" <<'PY'
import base64, json, pathlib, re, subprocess, sys, tempfile

root, work, version = sys.argv[1:]
pub_b64 = None
for p in pathlib.Path(root, "Sources", "MicropodCore").rglob("*.swift"):
    m = re.search(r'publicKey\s*=\s*"([A-Za-z0-9+/=]{40,50})"', p.read_text())
    if m:
        pub_b64 = m.group(1)
        break
if not pub_b64:
    raise SystemExit("!! could not locate embedded MicropodReleaseSigning.publicKey")

manifest_bytes = pathlib.Path(work, "release-manifest.json").read_bytes()
sig_b64 = pathlib.Path(work, "release-manifest.json.sig").read_text().strip()

raw_pub = base64.b64decode(pub_b64)
spki_der = bytes.fromhex("302a300506032b6570032100") + raw_pub
pub_pem = "-----BEGIN PUBLIC KEY-----\n" + base64.b64encode(spki_der).decode() + "\n-----END PUBLIC KEY-----\n"

with tempfile.TemporaryDirectory() as td:
    td = pathlib.Path(td)
    (td / "manifest.sig").write_bytes(base64.b64decode(sig_b64))
    (td / "pub.pem").write_text(pub_pem)
    subprocess.run(
        ["openssl", "pkeyutl", "-verify", "-pubin", "-inkey", str(td / "pub.pem"),
         "-rawin", "-in", str(pathlib.Path(work, "release-manifest.json")), "-sigfile", str(td / "manifest.sig")],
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
for route in "" "benchmarks/" "docs/" "api/" "blog/" "appcast.xml" "qualification-appcast.xml"; do
    code="$(curl -fsSL -o /dev/null -w '%{http_code}' "${SITE_BASE}/${route}")"
    [ "$code" = "200" ] || { echo "!! ${SITE_BASE}/${route} returned HTTP $code" >&2; exit 1; }
    echo "  ok  200 ${SITE_BASE}/${route}"
done

echo "==> Checking that an update feed offers $TAG (channel: $CHANNEL)"
feeds=(stable qualification)
[ "$CHANNEL" = auto ] || feeds=("$CHANNEL")
deadline=$(($(date +%s) + WAIT))
OFFER=""
OFFER_CHANNEL=""
while :; do
    for channel in "${feeds[@]}"; do
        file=appcast.xml
        [ "$channel" = qualification ] && file=qualification-appcast.xml
        # A query string defeats a stale Pages cache.
        curl -fsSL -o "$WORK/$file" "${SITE_BASE}/${file}?verify=$(date +%s)" || {
            echo "!! could not fetch ${SITE_BASE}/${file}" >&2
            exit 1
        }
        status=0
        offer="$(python3 "$ROOT/scripts/appcast_policy.py" --offers "$VERSION" <"$WORK/$file")" || status=$?
        if [ "$status" -eq 0 ]; then
            OFFER="$offer"
            OFFER_CHANNEL="$channel"
            break 2
        fi
        [ "$status" -eq 3 ] || { echo "!! ${SITE_BASE}/${file} is not a valid appcast" >&2; exit 1; }
    done
    [ "$(date +%s)" -lt "$deadline" ] || break
    sleep 15
done
if [ -z "$OFFER" ]; then
    echo "!! no update feed offers $TAG (checked: ${feeds[*]})." >&2
    if [ "$QUALIFIED" -eq 0 ]; then
        echo "!! $TAG is a tag build (no qualification-source.txt): tag builds publish no feed entry, and a version" >&2
        echo "!! that already has a release cannot be qualified. Release the next version with 'task release:all'." >&2
    else
        echo "!! Publish it with 'task release:publish VERSION=$VERSION' once its record is on master." >&2
    fi
    exit 1
fi
kind="$(printf '%s' "$OFFER" | jq -r .kind)"
if [ "$kind" = installable ]; then
    # The feed must offer exactly the build the signed manifest describes.
    jq -e --argjson offer "$OFFER" --arg url "https://github.com/${REPO}/releases/download/${TAG}/Micropod.dmg" '
        $offer.url == $url and $offer.url == .artifacts.dmg.url
        and $offer.signature == .artifacts.dmg.edSignature and $offer.length == .artifacts.dmg.size
        and $offer.source == .sourceRevision' "$WORK/release-manifest.json" >/dev/null || {
        echo "!! the $OFFER_CHANNEL feed's $TAG item is not this release's signed DMG: $OFFER" >&2
        exit 1
    }
    echo "  ok  $OFFER_CHANNEL feed installs $TAG (signature and length match the signed manifest)"
else
    [ "$(printf '%s' "$OFFER" | jq -r .link)" = "https://github.com/${REPO}/releases/tag/${TAG}" ] || {
        echo "!! the $OFFER_CHANNEL feed's $TAG announcement links elsewhere: $OFFER" >&2
        exit 1
    }
    echo "  ok  $OFFER_CHANNEL feed announces $TAG (informational: no installation from the feed)"
fi

if [ "$CHECK_DMG" -eq 1 ]; then
    echo "==> Downloading Micropod.dmg and verifying SHA-256 + Gatekeeper"
    curl -fsSL -o "$WORK/Micropod.dmg" "https://github.com/${REPO}/releases/download/${TAG}/Micropod.dmg"
    curl -fsSL -o "$WORK/Micropod.dmg.sha256" "https://github.com/${REPO}/releases/download/${TAG}/Micropod.dmg.sha256"
    (cd "$WORK" && shasum -a 256 -c Micropod.dmg.sha256)
    if [ "$(uname -s)" = "Darwin" ]; then
        spctl --assess --type open --context context:primary-signature "$WORK/Micropod.dmg"
        echo "  ok  Gatekeeper accepted Micropod.dmg"
    fi
fi

echo "==> Micropod $TAG verified cleanly"
