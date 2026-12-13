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

# Single-process verifier for an app bundle or flat HVF payload. Checks all file
# presence/type/exec constraints, Linux ARM64 ELF / kernel / initrd headers,
# runner & release JSON manifests, summary sizing/SHA-256, and (in parallel)
# Mach-O arm64 architecture, codesign signatures, entitlements, and --developer-id
# sealing without spawning dozens of od/tr/stat/shasum/python3 subprocesses.
run_python_check() {
    local mode=$1 target=$2 bin=$3 resources=$4 app=$5 line
    while IFS= read -r line; do
        [ -n "$line" ] && fail "$line"
    done < <(/usr/bin/python3 - "$mode" "$target" "$bin" "$resources" "$app" "$developer_id" "$source_revision" "$summary" <<'PY'
import concurrent.futures
import hashlib
import json
import os
import plistlib
import re
import subprocess
import sys

mode, target, bin_dir, res_dir, app_dir, dev_id_s, source_rev, summary_path = sys.argv[1:9]
dev_id = dev_id_s == "true"

TOOL_EXECUTABLES = [
    "crun-1.31-arm64",
    "runner/bin/containerd",
    "runner/bin/containerd-shim-runc-v2",
    "runner/bin/job",
    "runner/bin/buildkitd",
    "runner/emulators/qemu-x86_64",
    "e2fsprogs/e2fsck",
    "e2fsprogs/resize2fs",
    "runner/cni/bridge",
    "runner/cni/macvlan",
    "runner/cni/host-local",
    "runner/cni/loopback",
]
TOOL_SCRIPTS = ["runner/start.sh", "runner/cni/micropod-bridge"]
TOOL_FILES = [
    "runner/buildkitd.toml",
    "runner/containerd.toml",
    "runner/manifest.json",
    "runner/emulators/qemu-x86_64.copyright",
    "runner/emulators/SOURCE",
]

errors = []


def check_asset(label, path, require_exec=False, out=errors):
    if os.path.islink(path):
        out.append(f"{target}: {label} is a symlink, not a bundled file ({path})")
        return False
    if not os.path.exists(path):
        out.append(f"{target}: {label} is missing ({path})")
        return False
    if not os.path.isfile(path):
        out.append(f"{target}: {label} is not a regular file ({path})")
        return False
    if os.path.getsize(path) <= 0:
        out.append(f"{target}: {label} is empty ({path})")
        return False
    if require_exec and not os.access(path, os.X_OK):
        out.append(f"{target}: {label} is not executable ({path})")
        return False
    return True


def is_linux_arm64_elf(path):
    try:
        with open(path, "rb") as f:
            head = f.read(20)
        return len(head) >= 20 and head[:6] == b"\x7fELF\x02\x01" and head[18:20] == b"\xb7\x00"
    except OSError:
        return False


def get_app_team(app_path):
    res = subprocess.run(["codesign", "-dvv", app_path], capture_output=True, text=True)
    for line in (res.stdout + "\n" + res.stderr).splitlines():
        if line.startswith("TeamIdentifier="):
            return line[len("TeamIdentifier="):]
    return ""


def check_signed_host_binary(label, binary, required_entitlement, app_team):
    local_errors = []
    if not check_asset(label, binary, require_exec=True, out=local_errors):
        return local_errors
    lipo = subprocess.run(["lipo", "-archs", binary], capture_output=True, text=True)
    archs = lipo.stdout.split() if lipo.returncode == 0 else []
    if "arm64" not in archs:
        local_errors.append(f"{target}: {label} is not an arm64 Mach-O executable ({binary})")
        return local_errors
    verify = subprocess.run(["codesign", "--verify", "--strict", binary], capture_output=True)
    if verify.returncode != 0:
        local_errors.append(f"{target}: {label} is unsigned or its signature is invalid ({binary})")
        return local_errors
    if required_entitlement:
        ent = subprocess.run(
            ["codesign", "--display", "--entitlements", "-", "--xml", binary],
            capture_output=True,
        )
        entitled = False
        if ent.returncode == 0 and ent.stdout:
            try:
                entitled = plistlib.loads(ent.stdout).get(required_entitlement) is True
            except Exception:
                entitled = False
        if not entitled:
            local_errors.append(f"{target}: {label} is not signed with {required_entitlement} ({binary})")
    if not dev_id:
        return local_errors
    info_res = subprocess.run(["codesign", "-dvv", binary], capture_output=True, text=True)
    info = info_res.stdout + "\n" + info_res.stderr
    team = ""
    for line in info.splitlines():
        if line.startswith("TeamIdentifier="):
            team = line[len("TeamIdentifier="):]
            break
    if not re.search(r"^Authority=Developer ID Application: ", info, re.M):
        local_errors.append(f"{target}: {label} is not signed with a Developer ID Application identity ({binary})")
    elif not team or team == "not set" or team != app_team:
        local_errors.append(
            f"{target}: {label} is signed by team '{team or 'none'}', not the app's '{app_team or 'none'}' ({binary})"
        )
    if not re.search(r"^CodeDirectory .*flags=0x[0-9a-f]+\([^)]*runtime", info, re.M):
        local_errors.append(f"{target}: {label} is not signed with the hardened runtime ({binary})")
    return local_errors


def check_kernel(path):
    if not check_asset("HVF asset vmlinux-hvf", path):
        return
    try:
        with open(path, "rb") as f:
            f.seek(56)
            magic = f.read(4)
    except OSError:
        magic = b""
    if magic != b"ARMd":
        errors.append(f"{target}: HVF asset vmlinux-hvf is not an ARM64 Linux Image ({path})")


def check_initrd(path):
    if not check_asset("HVF asset mp-hvf-init.cpio", path):
        return
    try:
        with open(path, "rb") as f:
            head = f.read(6)
    except OSError:
        head = b""
    ok = (
        head in (b"070701", b"070702", b"\xfd7zXZ\x00")
        or head.startswith(b"\x1f\x8b")
        or head.startswith(b"\x28\xb5\x2f\xfd")
    )
    if not ok:
        errors.append(f"{target}: HVF asset mp-hvf-init.cpio is not a cpio initramfs ({path})")


def check_tools(tools):
    if os.path.islink(tools) or not os.path.isdir(tools):
        errors.append(f"{target}: HVF asset micropod-oci-tools/ (guest tool bundle) is missing ({tools})")
        return
    for name in TOOL_EXECUTABLES:
        p = os.path.join(tools, name)
        if check_asset(f"HVF asset micropod-oci-tools/{name}", p, require_exec=True) and not is_linux_arm64_elf(p):
            errors.append(f"{target}: HVF asset micropod-oci-tools/{name} is not a Linux arm64 executable ({p})")
    for name in TOOL_SCRIPTS:
        check_asset(f"HVF asset micropod-oci-tools/{name}", os.path.join(tools, name), require_exec=True)
    for name in TOOL_FILES:
        check_asset(f"HVF asset micropod-oci-tools/{name}", os.path.join(tools, name))
    manifest_path = os.path.join(tools, "runner/manifest.json")
    if not os.path.isfile(manifest_path) or os.path.islink(manifest_path):
        return
    problem = ""
    try:
        with open(manifest_path, encoding="utf-8") as f:
            manifest = json.load(f)
    except Exception as error:
        problem = f"is not JSON ({error})"
        manifest = None
    if not problem:
        commit = manifest.get("engineCommit") if isinstance(manifest, dict) else None
        if not isinstance(commit, str) or not commit:
            problem = "names no engineCommit"
        elif "buildkit" not in (manifest.get("capabilities") or []):
            problem = "does not declare the buildkit capability"
        elif "platform-linux-amd64" not in (manifest.get("capabilities") or []):
            problem = "does not declare the platform-linux-amd64 capability"
        elif source_rev and commit != source_rev:
            problem = f"was built from {commit}, not the release source {source_rev}"
        elif source_rev and manifest.get("engineDirty") is not False:
            problem = "was built from a modified tree"
    if problem:
        errors.append(f"{target}: HVF asset micropod-oci-tools/runner/manifest.json {problem}")


def check_release_manifest(path):
    if not check_asset("release-manifest.json", path):
        return
    problem = ""
    try:
        with open(path, encoding="utf-8") as f:
            data = json.load(f)
    except Exception as error:
        problem = f"is not valid JSON ({error})"
        data = None
    if not problem:
        if not isinstance(data, dict) or data.get("schema") != 1:
            problem = "does not declare schema 1"
        elif not isinstance(data.get("version"), str) or not data["version"]:
            problem = "declares no version"
        elif not isinstance(data.get("hvfPayload"), dict) or not data["hvfPayload"].get("digest"):
            problem = "declares no hvfPayload.digest"
    if problem:
        errors.append(f"{target}: release-manifest.json {problem} ({path})")


def write_summary_rows():
    if not summary_path:
        return
    rows = [
        ("micropod-vmm", os.path.join(bin_dir, "micropod-vmm")),
        ("vmlinux-hvf", os.path.join(res_dir, "vmlinux-hvf")),
        ("mp-hvf-init.cpio", os.path.join(res_dir, "mp-hvf-init.cpio")),
        ("micropod-oci-tools/", os.path.join(res_dir, "micropod-oci-tools")),
        ("micropod-oci-tools/runner/bin/job", os.path.join(res_dir, "micropod-oci-tools/runner/bin/job")),
        ("micropod-oci-tools/runner/bin/buildkitd", os.path.join(res_dir, "micropod-oci-tools/runner/bin/buildkitd")),
    ]
    lines = []
    for name, path in rows:
        if os.path.islink(path) or not os.path.exists(path):
            lines.append(f"| {target} | {name} | missing | |\n")
        elif os.path.isdir(path):
            total_bytes = 0
            count = 0
            for root, _dirs, files in os.walk(path):
                for fn in files:
                    fp = os.path.join(root, fn)
                    if os.path.isfile(fp) and not os.path.islink(fp):
                        total_bytes += os.path.getsize(fp)
                        count += 1
            lines.append(f"| {target} | {name} | {total_bytes} | {count} files |\n")
        else:
            size = os.path.getsize(path)
            h = hashlib.sha256()
            with open(path, "rb") as f:
                while chunk := f.read(1 << 20):
                    h.update(chunk)
            lines.append(f"| {target} | {name} | {size} | `{h.hexdigest()}` |\n")
    with open(summary_path, "a", encoding="utf-8") as f:
        f.writelines(lines)


if mode == "app" and not os.path.isdir(os.path.join(app_dir, "Contents")):
    errors.append(f"{target}: no app bundle at {app_dir}")
else:
    app_team = get_app_team(app_dir) if dev_id else ""
    host_binaries = [("HVF asset micropod-vmm", os.path.join(bin_dir, "micropod-vmm"), "com.apple.security.hypervisor")]
    if mode == "app":
        host_binaries.extend([
            ("MicropodAPI", os.path.join(bin_dir, "MicropodAPI"), "com.apple.security.virtualization"),
            ("micropod-cli", os.path.join(bin_dir, "micropod-cli"), "com.apple.security.virtualization"),
            ("MicropodMCP", os.path.join(bin_dir, "MicropodMCP"), ""),
            ("micropod-docker", os.path.join(bin_dir, "micropod-docker"), ""),
        ])
    with concurrent.futures.ThreadPoolExecutor(max_workers=len(host_binaries)) as pool:
        bin_futures = [
            pool.submit(check_signed_host_binary, label, path, ent, app_team)
            for label, path, ent in host_binaries
        ]
        seal_future = (
            pool.submit(subprocess.run, ["codesign", "--verify", "--deep", "--strict", app_dir], capture_output=True)
            if (mode == "app" and dev_id)
            else None
        )
        # Run fast pure-Python payload/manifest checks concurrently with codesign!
        check_kernel(os.path.join(res_dir, "vmlinux-hvf"))
        check_initrd(os.path.join(res_dir, "mp-hvf-init.cpio"))
        check_tools(os.path.join(res_dir, "micropod-oci-tools"))
        write_summary_rows()
        if mode == "app":
            check_asset("micropod-docker-NOTICE.txt", os.path.join(res_dir, "micropod-docker-NOTICE.txt"))
            guest = os.path.join(res_dir, "micropod-guest")
            if check_asset("micropod-guest", guest) and not is_linux_arm64_elf(guest):
                errors.append(f"{target}: micropod-guest is not a Linux arm64 executable ({guest})")
            check_release_manifest(os.path.join(res_dir, "release-manifest.json"))
        for fut in bin_futures:
            errors.extend(fut.result())
        if seal_future is not None and seal_future.result().returncode != 0:
            errors.append(f"{target}: the app's signature does not seal its contents ({app_dir})")

for err in errors:
    print(err)
PY
)
}

# check_payload TARGET BIN RESOURCES APP: the four HVF assets in one layout.
check_payload() {
    run_python_check payload "$1" "$2" "$3" "$4"
}

check_app() {
    run_python_check app "$1" "$2/Contents/MacOS" "$2/Contents/Resources" "$2"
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
