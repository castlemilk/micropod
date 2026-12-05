#!/bin/bash
# Fail a release whose HVF runtime is absent, incomplete or unsigned.
#
#   scripts/verify_release_payload.sh [--developer-id] [--source SHA] [--summary FILE] TARGET...
#
# A TARGET is a Micropod.app bundle, a Micropod.dmg (attached read-only) or
# the standalone Micropod.<version>.tgz (extracted to a scratch directory:
# its flat HVF payload and the Micropod.app inside it are both checked, and
# must be byte-identical).
#
# Every target must carry the whole HVF runtime that the app and the
# standalone CLI boot from without a further download:
#   micropod-vmm         arm64 Mach-O, validly signed, with
#                        com.apple.security.hypervisor
#   vmlinux-hvf          ARM64 Linux Image ("ARMd" magic at offset 56)
#   mp-hvf-init.cpio     the guest init initramfs (cpio or compressed)
#   micropod-oci-tools/  the guest tool bundle: crun, containerd and its shim,
#                        runner/bin/job, runner/bin/buildkitd (Linux arm64),
#                        runner/start.sh, both configs and runner/manifest.json
#
# --developer-id  also require the VMM's signature to be a Developer ID one
#                 with the hardened runtime, from the app's own team, and the
#                 app's seal (which covers the kernel, initrd and tools) to
#                 verify.
# --source SHA    require the tool bundle's engine to be built from SHA in a
#                 clean tree (runner/manifest.json).
# --summary FILE  append a Markdown table of the assets and their sizes (for
#                 $GITHUB_STEP_SUMMARY).
#
# Every problem is reported; the exit status is 0 only when all targets pass.
set -euo pipefail

usage() { sed -n '2,/^set -euo/{/^set -euo/d;s/^# \{0,1\}//;p;}' "$0"; }

developer_id=false
source_revision=""
summary=""
targets=()
while [ $# -gt 0 ]; do
    case "$1" in
        --developer-id) developer_id=true; shift ;;
        --source) source_revision="${2:-}"; shift 2 || { echo "--source needs a commit" >&2; exit 2; } ;;
        --summary) summary="${2:-}"; shift 2 || { echo "--summary needs a file" >&2; exit 2; } ;;
        -h | --help) usage; exit 0 ;;
        -*) echo "unknown option: $1" >&2; exit 2 ;;
        *) targets+=("$1"); shift ;;
    esac
done
if [ ${#targets[@]} -eq 0 ]; then usage >&2; exit 2; fi
if [ -n "$source_revision" ] && ! [[ "$source_revision" =~ ^[0-9a-f]{40}$ ]]; then
    echo "--source must be a 40-character lowercase commit" >&2
    exit 2
fi
if [ -n "$summary" ] && ! : >>"$summary"; then
    echo "cannot append to the summary $summary" >&2
    exit 2
fi

failures=0
fail() {
    failures=$((failures + 1))
    if [ "${GITHUB_ACTIONS:-}" = true ]; then echo "::error::$*" >&2; else echo "!! $*" >&2; fi
}

note() {
    if [ "${GITHUB_ACTIONS:-}" = true ]; then echo "::warning::$*" >&2; else echo "-- $*" >&2; fi
}

# Each run attaches a DMG target at a mount point of its own, under its own
# scratch directory, and detaches it once checked; the EXIT trap detaches
# whatever is still there on any way out.
scratch=$(mktemp -d "${TMPDIR:-/tmp}/verify-release-payload.XXXXXX")
mounted=()
cleanup() {
    for point in ${mounted[@]+"${mounted[@]}"}; do detach "$point" || true; done
    rm -rf "$scratch"
}
trap cleanup EXIT

# image_device POINT: the device of the disk image whose volume is mounted
# at POINT: the image's own /dev/diskN, not its volume's (an APFS image's
# volume sits on a second, synthesized disk).
image_device() {
    local real
    real=$(cd "$1" 2>/dev/null && pwd -P) || return 0
    hdiutil info | awk -F '\t' -v point="$1" -v real="$real" '
        /^image-path/ { device = "" }
        device == "" && $1 ~ /^\/dev\/disk[0-9]+$/ { device = $1 }
        ($3 == point || $3 == real) && device != "" { print device; exit }'
}

# detach POINT: detach the disk image mounted at POINT, if there is one, by
# its device. Detaching by mount point left the image attached whenever
# hdiutil unmounted the volume but was refused the eject: the forced retry
# then named a directory that was no longer a mount point.
detach() {
    local device
    device=$(image_device "$1")
    [ -n "$device" ] || return 0
    hdiutil detach -quiet "$device" >/dev/null 2>&1 || hdiutil detach -force -quiet "$device" >/dev/null 2>&1
}

# attach LABEL IMAGE POINT: attach the disk image IMAGE read-only at POINT.
# hdiutil refuses an attach now and then for no fault of the image (another
# process still holding an image just written or detached: "Resource busy",
# "Resource temporarily unavailable"), so a refused attach is tried again,
# attach_attempts times in all, rather than failing a release on it; only
# an image hdiutil does not recognise is refused at once. An attach that
# never succeeds leaves hdiutil's reason in attach_error.
attach_attempts=5
attach_error=""
attach() {
    local label=$1 image=$2 point=$3 attempt=1
    while :; do
        # Not -quiet: it closes hdiutil's stderr too, and the reason with it.
        if attach_error=$(hdiutil attach -nobrowse -readonly -noautoopen -mountpoint "$point" "$image" 2>&1 >/dev/null); then
            return 0
        fi
        attach_error=$(printf '%s\n' "$attach_error" | sed '/^[[:space:]]*$/d' | tail -n 3 | paste -sd ' ' -)
        attach_error=${attach_error:-hdiutil gave no reason}
        detach "$point" || true # whatever the failed attach left there
        case "$attach_error" in *"not recogni"* | *"corrupt image"*) return 1 ;; esac
        if [ "$attempt" -ge "$attach_attempts" ]; then
            attach_error="$attach_error (attempt $attempt of $attach_attempts)"
            return 1
        fi
        note "$label: attach attempt $attempt of $attach_attempts failed ($attach_error); trying again in ${attempt}s"
        sleep "$attempt"
        attempt=$((attempt + 1))
    done
}

# Hex of COUNT bytes at OFFSET.
bytes_at() { od -An -tx1 -j "$1" -N "$2" "$3" 2>/dev/null | tr -d ' \n'; }
size_of() { stat -f %z "$1"; }
sha_of() { shasum -a 256 "$1" | cut -d' ' -f1; }

# asset_labeled TARGET LABEL PATH [exec]: a non-empty regular file inside the
# payload (a symlink could point anywhere at install time).
asset_labeled() {
    local target=$1 label=$2 path=$3 mode=${4:-}
    if [ -L "$path" ]; then
        fail "$target: $label is a symlink, not a bundled file ($path)"
    elif [ ! -e "$path" ]; then
        fail "$target: $label is missing ($path)"
    elif [ ! -f "$path" ]; then
        fail "$target: $label is not a regular file ($path)"
    elif [ ! -s "$path" ]; then
        fail "$target: $label is empty ($path)"
    elif [ "$mode" = exec ] && [ ! -x "$path" ]; then
        fail "$target: $label is not executable ($path)"
    else
        return 0
    fi
    return 1
}

# asset TARGET NAME PATH [exec]: an HVF runtime asset.
asset() {
    asset_labeled "$1" "HVF asset $2" "$3" "${4:-}"
}

linux_arm64_elf() {
    [ "$(bytes_at 0 6 "$1")" = 7f454c460201 ] && [ "$(bytes_at 18 2 "$1")" = b700 ]
}

# Check a boolean entitlement key on a signed Mach-O binary.
has_entitlement() {
    local binary=$1 key=$2
    codesign --display --entitlements - --xml "$binary" 2>/dev/null | /usr/bin/python3 -c '
import plistlib, sys
key = sys.argv[1]
data = sys.stdin.buffer.read()
try:
    entitled = bool(data) and plistlib.loads(data).get(key) is True
except Exception:
    entitled = False
sys.exit(0 if entitled else 1)
' "$key"
}

check_signed_host_binary() {
    local target=$1 label=$2 binary=$3 app=$4 required_entitlement=${5:-} info team app_team
    asset_labeled "$target" "$label" "$binary" exec || return 0
    if ! lipo -archs "$binary" 2>/dev/null | tr ' ' '\n' | grep -qx arm64; then
        fail "$target: $label is not an arm64 Mach-O executable ($binary)"
        return 0
    fi
    if ! codesign --verify --strict "$binary" 2>/dev/null; then
        fail "$target: $label is unsigned or its signature is invalid ($binary)"
        return 0
    fi
    if [ -n "$required_entitlement" ] && ! has_entitlement "$binary" "$required_entitlement"; then
        fail "$target: $label is not signed with $required_entitlement ($binary)"
    fi
    "$developer_id" || return 0
    info=$(codesign -dvv "$binary" 2>&1 || true)
    team=$(printf '%s\n' "$info" | sed -n 's/^TeamIdentifier=//p')
    app_team=$(codesign -dvv "$app" 2>&1 | sed -n 's/^TeamIdentifier=//p' || true)
    if ! printf '%s\n' "$info" | grep -q '^Authority=Developer ID Application: '; then
        fail "$target: $label is not signed with a Developer ID Application identity ($binary)"
    elif [ -z "$team" ] || [ "$team" = "not set" ] || [ "$team" != "$app_team" ]; then
        fail "$target: $label is signed by team '${team:-none}', not the app's '${app_team:-none}' ($binary)"
    fi
    if ! printf '%s\n' "$info" | grep -Eq '^CodeDirectory .*flags=0x[0-9a-f]+\([^)]*runtime'; then
        fail "$target: $label is not signed with the hardened runtime ($binary)"
    fi
}

check_vmm() {
    local target=$1 vmm=$2 app=$3
    check_signed_host_binary "$target" "HVF asset micropod-vmm" "$vmm" "$app" "com.apple.security.hypervisor"
}

check_kernel() {
    local target=$1 kernel=$2
    asset "$target" vmlinux-hvf "$kernel" || return 0
    if [ "$(bytes_at 56 4 "$kernel")" != 41524d64 ]; then
        fail "$target: HVF asset vmlinux-hvf is not an ARM64 Linux Image ($kernel)"
    fi
}

check_initrd() {
    local target=$1 initrd=$2
    asset "$target" mp-hvf-init.cpio "$initrd" || return 0
    case "$(bytes_at 0 6 "$initrd")" in
        303730373031 | 303730373032 | 1f8b* | 28b52ffd* | fd377a585a00) ;;
        *) fail "$target: HVF asset mp-hvf-init.cpio is not a cpio initramfs ($initrd)" ;;
    esac
}

tool_executables="crun-1.31-arm64 runner/bin/containerd runner/bin/containerd-shim-runc-v2 runner/bin/job runner/bin/buildkitd runner/emulators/qemu-x86_64 e2fsprogs/e2fsck e2fsprogs/resize2fs runner/cni/bridge runner/cni/macvlan runner/cni/host-local runner/cni/loopback"
tool_scripts="runner/start.sh runner/cni/micropod-bridge"
tool_files="runner/buildkitd.toml runner/containerd.toml runner/manifest.json"

check_tools() {
    local target=$1 tools=$2 name problem
    if [ -L "$tools" ] || [ ! -d "$tools" ]; then
        fail "$target: HVF asset micropod-oci-tools/ (guest tool bundle) is missing ($tools)"
        return 0
    fi
    for name in $tool_executables; do
        if asset "$target" "micropod-oci-tools/$name" "$tools/$name" exec && ! linux_arm64_elf "$tools/$name"; then
            fail "$target: HVF asset micropod-oci-tools/$name is not a Linux arm64 executable ($tools/$name)"
        fi
    done
    for name in $tool_scripts; do
        asset "$target" "micropod-oci-tools/$name" "$tools/$name" exec || true
    done
    for name in $tool_files; do asset "$target" "micropod-oci-tools/$name" "$tools/$name" || true; done
    [ -f "$tools/runner/manifest.json" ] && [ ! -L "$tools/runner/manifest.json" ] || return 0
    problem=$(/usr/bin/python3 - "$tools/runner/manifest.json" "$source_revision" <<'PY'
import json, sys
path, source = sys.argv[1:]
try:
    manifest = json.load(open(path))
except Exception as error:
    print(f"is not JSON ({error})")
    sys.exit()
commit = manifest.get("engineCommit") if isinstance(manifest, dict) else None
if not isinstance(commit, str) or not commit:
    print("names no engineCommit")
elif "buildkit" not in (manifest.get("capabilities") or []):
    print("does not declare the buildkit capability")
elif source and commit != source:
    print(f"was built from {commit}, not the release source {source}")
elif source and manifest.get("engineDirty") is not False:
    print("was built from a modified tree")
PY
    )
    if [ -n "$problem" ]; then
        fail "$target: HVF asset micropod-oci-tools/runner/manifest.json $problem"
    fi
}

check_release_manifest() {
    local target=$1 manifest=$2 problem
    asset_labeled "$target" release-manifest.json "$manifest" || return 0
    problem=$(/usr/bin/python3 - "$manifest" <<'PY'
import json, sys
try:
    data = json.load(open(sys.argv[1]))
except Exception as error:
    print(f"is not valid JSON ({error})")
    sys.exit()
if not isinstance(data, dict) or data.get("schema") != 1:
    print("does not declare schema 1")
elif not isinstance(data.get("version"), str) or not data["version"]:
    print("declares no version")
elif not isinstance(data.get("hvfPayload"), dict) or not data["hvfPayload"].get("digest"):
    print("declares no hvfPayload.digest")
PY
    )
    if [ -n "$problem" ]; then
        fail "$target: release-manifest.json $problem ($manifest)"
    fi
}

summary_row() {
    local target=$1 name=$2 path=$3 bytes digest
    [ -n "$summary" ] || return 0
    if [ -L "$path" ] || [ ! -e "$path" ]; then
        printf '| %s | %s | missing | |\n' "$target" "$name" >>"$summary"
    elif [ -d "$path" ]; then
        bytes=$(find "$path" -type f -exec stat -f %z {} + | awk '{ total += $1 } END { print total + 0 }')
        printf '| %s | %s | %s | %s files |\n' "$target" "$name" "$bytes" "$(find "$path" -type f | wc -l | tr -d ' ')" \
            >>"$summary"
    else
        bytes=$(size_of "$path")
        digest=$(sha_of "$path")
        printf '| %s | %s | %s | `%s` |\n' "$target" "$name" "$bytes" "$digest" >>"$summary"
    fi
}

# check_payload TARGET BIN RESOURCES APP: the four HVF assets in one layout.
check_payload() {
    local target=$1 bin=$2 resources=$3 app=$4
    check_vmm "$target" "$bin/micropod-vmm" "$app"
    check_kernel "$target" "$resources/vmlinux-hvf"
    check_initrd "$target" "$resources/mp-hvf-init.cpio"
    check_tools "$target" "$resources/micropod-oci-tools"
    summary_row "$target" micropod-vmm "$bin/micropod-vmm"
    summary_row "$target" vmlinux-hvf "$resources/vmlinux-hvf"
    summary_row "$target" mp-hvf-init.cpio "$resources/mp-hvf-init.cpio"
    summary_row "$target" micropod-oci-tools/ "$resources/micropod-oci-tools"
    summary_row "$target" micropod-oci-tools/runner/bin/job "$resources/micropod-oci-tools/runner/bin/job"
    summary_row "$target" micropod-oci-tools/runner/bin/buildkitd "$resources/micropod-oci-tools/runner/bin/buildkitd"
}

check_app() {
    local target=$1 app=$2
    if [ ! -d "$app/Contents" ]; then
        fail "$target: no app bundle at $app"
        return 0
    fi
    check_payload "$target" "$app/Contents/MacOS" "$app/Contents/Resources" "$app"
    # Verify host helper binaries, entitlements, and (with --developer-id) Developer ID + hardened runtime.
    check_signed_host_binary "$target" "MicropodAPI" "$app/Contents/MacOS/MicropodAPI" "$app" "com.apple.security.virtualization"
    check_signed_host_binary "$target" "micropod-cli" "$app/Contents/MacOS/micropod-cli" "$app" "com.apple.security.virtualization"
    check_signed_host_binary "$target" "MicropodMCP" "$app/Contents/MacOS/MicropodMCP" "$app" ""
    # Micropod's own docker command and the notice of what it links (docs/docker-cli.md).
    check_signed_host_binary "$target" "micropod-docker" "$app/Contents/MacOS/micropod-docker" "$app" ""
    asset_labeled "$target" micropod-docker-NOTICE.txt "$app/Contents/Resources/micropod-docker-NOTICE.txt" || true
    # Verify sandbox guest helper (Linux ARM64 ELF) and bundled release-manifest.json.
    if asset_labeled "$target" micropod-guest "$app/Contents/Resources/micropod-guest" && ! linux_arm64_elf "$app/Contents/Resources/micropod-guest"; then
        fail "$target: micropod-guest is not a Linux arm64 executable ($app/Contents/Resources/micropod-guest)"
    fi
    check_release_manifest "$target" "$app/Contents/Resources/release-manifest.json"
    if "$developer_id" && ! codesign --verify --deep --strict "$app" 2>/dev/null; then
        fail "$target: the app's signature does not seal its contents ($app)"
    fi
}

# Verify deduplicated tarball symlinks (`bin/micropod`, `bin/micropod-mcp`) and
# ensure no duplicate flat HVF assets are packed beside Micropod.app.
check_deduplicated_tarball() {
    local target=$1 root=$2 link expected actual
    for pair in "bin/micropod:../Micropod.app/Contents/MacOS/micropod-cli" "bin/micropod-mcp:../Micropod.app/Contents/MacOS/MicropodMCP"; do
        link="${pair%%:*}"
        expected="${pair#*:}"
        if [ ! -L "$root/$link" ]; then
            fail "$target: $link is missing or not a symlink ($root/$link)"
        else
            actual=$(readlink "$root/$link")
            if [ "$actual" != "$expected" ]; then
                fail "$target: $link points to '$actual', expected '$expected'"
            fi
        fi
    done
    for dup in micropod-vmm vmlinux-hvf mp-hvf-init.cpio micropod-oci-tools; do
        if [ -e "$root/$dup" ] || [ -L "$root/$dup" ]; then
            fail "$target: deduplicated tarball unexpectedly duplicates $dup at root"
        fi
    done
}

# The standalone tarball repeats the app's runtime beside the CLI; the two
# copies must be the same bytes.
check_flat_matches_app() {
    local target=$1 root=$2 app=$3 name
    [ -d "$app/Contents" ] || return 0
    for name in micropod-vmm vmlinux-hvf mp-hvf-init.cpio; do
        local bundled="$app/Contents/Resources/$name"
        if [ "$name" = micropod-vmm ]; then bundled="$app/Contents/MacOS/$name"; fi
        if [ -f "$root/$name" ] && [ -f "$bundled" ] && ! cmp -s "$root/$name" "$bundled"; then
            fail "$target: the standalone $name differs from the app's copy"
        fi
    done
    if [ -d "$root/micropod-oci-tools" ] && [ -d "$app/Contents/Resources/micropod-oci-tools" ] &&
        ! diff -rq "$root/micropod-oci-tools" "$app/Contents/Resources/micropod-oci-tools" >/dev/null 2>&1; then
        fail "$target: the standalone micropod-oci-tools/ differs from the app's copy"
    fi
}

if [ -n "$summary" ]; then
    {
        echo
        echo "### HVF runtime payload"
        echo
        echo "| Target | Asset | Bytes | SHA-256 |"
        echo "|---|---|---:|---|"
    } >>"$summary"
fi

index=0
for target in "${targets[@]}"; do
    index=$((index + 1))
    label=$(basename "$target")
    case "$target" in
        *.app | *.app/)
            check_app "$label" "${target%/}"
            ;;
        *.dmg)
            if [ ! -f "$target" ]; then
                fail "$label: no disk image at $target"
                continue
            fi
            point="$scratch/volume-$index"
            mkdir -p "$point"
            mounted+=("$point")
            if ! attach "$label" "$target" "$point"; then
                fail "$label: could not attach $target: $attach_error"
                continue
            fi
            check_app "$label" "$point/Micropod.app"
            detach "$point" || note "$label: could not detach $point yet; it is detached on exit"
            ;;
        *.tgz | *.tar.gz)
            if [ ! -f "$target" ]; then
                fail "$label: no tarball at $target"
                continue
            fi
            root="$scratch/tarball-$index"
            mkdir -p "$root"
            if ! tar -xzf "$target" -C "$root"; then
                fail "$label: could not extract $target"
                continue
            fi
            check_app "$label: Micropod.app" "$root/Micropod.app"
            if [ -d "$root/bin" ]; then
                check_deduplicated_tarball "$label" "$root"
            elif [ -e "$root/micropod-vmm" ] || [ -e "$root/vmlinux-hvf" ] || [ -e "$root/mp-hvf-init.cpio" ] || [ -d "$root/micropod-oci-tools" ]; then
                check_payload "$label" "$root" "$root" "$root/Micropod.app"
                check_flat_matches_app "$label" "$root" "$root/Micropod.app"
            else
                fail "$label: tarball carries neither bin/{micropod,micropod-mcp} symlinks nor a flat HVF payload"
            fi
            ;;
        *)
            fail "$label: not an .app, .dmg or .tgz release target"
            ;;
    esac
done

if [ "$failures" -gt 0 ]; then
    echo "Release HVF payload verification failed with $failures problem(s)" >&2
    exit 1
fi
echo "Release HVF payload verified: ${targets[*]}"
