#!/usr/bin/env python3
"""Set the mtimes of tracked files so a restored .build cache rebuilds
exactly what changed since the build that saved it.

actions/checkout gives every file the time of the checkout, so with a
restored .build every input looked changed and all 1219 build steps ran.
Two rules decide what the build reruns, and an mtime has to satisfy both:

- llbuild, and the Swift driver for a module's own sources, compare an
  input's mtime with the one they recorded for equality: any other value
  is a change.
- The Swift driver judges an external dependency (a C header such as
  Sources/CPublishedTCP/include/PublishedTCP.h, recorded in .swiftdeps) by
  order: it is unchanged if its mtime is older than the start of the build
  that recorded it. A changed header with an mtime in the past is missed,
  and the Swift files that import it keep objects compiled against the old
  declarations.

So the cache carries a manifest, .build/ci-source-mtimes.json, of the blob
ID and mtime this script gave every tracked file before the build that
saved it. Here a file whose blob is the one in the manifest gets its
recorded mtime back, and every other file, changed or new, gets the time
now, which is later than the start of any earlier build. A file in the
manifest that is gone (deleted or renamed) changes the module it belonged
to, so every remaining file under its first two path components (such as
Sources/CPublishedTCP) gets the time now too. Without a readable manifest
the cache's history is unknown, so .build is deleted and the build is
clean. A clean build takes content-derived mtimes (from blob IDs, in
2000-2008), which keeps checkouts of equal trees equal.

Mtimes cannot cover everything. SwiftPM does not rerun the compile of a
module that sees a C module only through another module (a test target
importing CPublishedTCP via MicropodRuntime) when a header changes, even in
a local build. So the C headers and module maps, with the inputs the build
graph does not track at all (Package.swift, Package.resolved, the linked
signing/micropod-cli-info.plist), are in the cache key
(scripts/ci_swift_env.sh): a change to any of them never restores a cache.

    python3 scripts/ci_source_mtimes.py [--build-dir .build] [repo]
"""
import json
import os
import shutil
import subprocess
import sys
import time

EPOCH = 946684800  # 2000-01-01T00:00:00Z; the largest offset lands in 2008
MANIFEST = "ci-source-mtimes.json"
VERSION = 1


def mtime_ns(blob: str) -> int:
    """A content-derived mtime: equal blobs get equal mtimes in 2000-2008."""
    seconds = EPOCH + int(blob[0:7], 16)
    nanos = int(blob[7:15], 16) % 1_000_000_000
    return seconds * 1_000_000_000 + nanos


def tracked(repo: str) -> dict:
    """{path: blob} for every tracked file (from the index; no blob is read)."""
    listing = subprocess.run(["git", "-C", repo, "ls-files", "-s", "-z"],
                             check=True, capture_output=True).stdout
    files = {}
    for entry in listing.split(b"\0"):
        if not entry:
            continue
        meta, path = entry.split(b"\t", 1)
        mode, blob, _stage = meta.split(b" ")
        if mode == b"160000":  # a submodule is a directory, not a blob
            continue
        files[path.decode()] = blob.decode()
    return files


def module_root(path: str):
    """The directory whose files a deleted file's removal may change."""
    parts = path.split("/")
    if len(parts) > 2:
        return "/".join(parts[:2])
    return parts[0] if len(parts) == 2 else None


def load_manifest(build: str):
    """The saving build's {path: [blob, mtime_ns]}, or None and a reason."""
    path = os.path.join(build, MANIFEST)
    try:
        with open(path) as handle:
            manifest = json.load(handle)
    except FileNotFoundError:
        return None, f"it has no {MANIFEST}"
    except (OSError, ValueError) as error:
        return None, f"its {MANIFEST} is unreadable ({error})"
    if not isinstance(manifest, dict) or manifest.get("version") != VERSION or not isinstance(manifest.get("files"), dict):
        return None, f"its {MANIFEST} is not version {VERSION}"
    return manifest["files"], None


def plan(files: dict, previous, now_ns: int):
    """{path: mtime_ns} for every tracked file, and counts for the log."""
    if previous is None:
        return {path: mtime_ns(blob) for path, blob in files.items()}, {"content-derived (clean build)": len(files)}
    mtimes, kept, changed = {}, 0, 0
    for path, blob in files.items():
        entry = previous.get(path)
        if isinstance(entry, list) and len(entry) == 2 and entry[0] == blob and isinstance(entry[1], int):
            mtimes[path] = entry[1]
            kept += 1
        else:
            mtimes[path] = now_ns
            changed += 1
    roots = {module_root(path) for path in previous if path not in files} - {None}
    touched = 0
    for path in mtimes:
        if mtimes[path] != now_ns and any(path.startswith(root + "/") for root in roots):
            mtimes[path] = now_ns
            touched += 1
    return mtimes, {"unchanged (recorded mtime)": kept, "changed or new (now)": changed,
                    f"beside a deleted file in {len(roots)} directories (now)": touched}


def main(argv) -> int:
    build, repo = ".build", "."
    args = list(argv)
    while args:
        arg = args.pop(0)
        if arg == "--build-dir":
            build = args.pop(0)
        else:
            repo = arg
    build = build if os.path.isabs(build) else os.path.join(repo, build)
    files = tracked(repo)
    previous = None
    if os.path.isdir(build):
        previous, reason = load_manifest(build)
        if previous is None:
            print(f"deleting the restored {build}: {reason}, so what it was built from is unknown")
            shutil.rmtree(build)
    mtimes, counts = plan(files, previous, time.time_ns())
    applied = {}
    for path, ns in mtimes.items():
        try:
            os.utime(os.path.join(repo, path), ns=(ns, ns), follow_symlinks=False)
        except FileNotFoundError:  # deleted in the worktree
            continue
        applied[path] = [files[path], ns]
    os.makedirs(build, exist_ok=True)
    head = subprocess.run(["git", "-C", repo, "rev-parse", "HEAD"], capture_output=True, text=True).stdout.strip()
    with open(os.path.join(build, MANIFEST), "w") as handle:
        json.dump({"version": VERSION, "commit": head, "files": applied}, handle, separators=(",", ":"))
    print("source mtimes: " + ", ".join(f"{count} {what}" for what, count in counts.items()))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
