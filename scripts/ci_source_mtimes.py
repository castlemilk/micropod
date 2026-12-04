#!/usr/bin/env python3
"""Give every tracked file an mtime derived from its content.

actions/checkout writes every file with the time of the checkout. SwiftPM's
build system and the Swift driver decide what to rebuild by comparing each
input's mtime with the one recorded by the last build, so a restored .build
cache was useless: every source looked changed and all 1219 build steps ran
again.

Here a file's mtime is a function of its git blob ID (from the index, so no
blob is read): an unchanged file gets the mtime the cached build recorded,
and a changed file gets a different one. llbuild and the Swift driver test
mtimes for equality, not order, so a value earlier than the cached one is
still a change. Two contents collide only if 58 bits of their blob IDs do.

    python3 scripts/ci_source_mtimes.py [repo]
"""
import os
import subprocess
import sys

EPOCH = 946684800  # 2000-01-01T00:00:00Z; the largest offset lands in 2008


def mtime_ns(blob: str) -> int:
    seconds = EPOCH + int(blob[0:7], 16)
    nanos = int(blob[7:15], 16) % 1_000_000_000
    return seconds * 1_000_000_000 + nanos


def main(repo: str) -> int:
    listing = subprocess.run(["git", "-C", repo, "ls-files", "-s", "-z"],
                             check=True, capture_output=True).stdout
    count = 0
    for entry in listing.split(b"\0"):
        if not entry:
            continue
        meta, path = entry.split(b"\t", 1)
        mode, blob, _stage = meta.split(b" ")
        if mode == b"160000":  # a submodule is a directory, not a blob
            continue
        full = os.path.join(repo.encode(), path)
        ns = mtime_ns(blob.decode())
        try:
            os.utime(full, ns=(ns, ns), follow_symlinks=False)
        except FileNotFoundError:  # deleted in the worktree
            continue
        count += 1
    print(f"set content-derived mtimes on {count} tracked files")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1] if len(sys.argv) > 1 else "."))
