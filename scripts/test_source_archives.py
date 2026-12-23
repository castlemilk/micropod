"""The lock of the released source, and the tool that packs it."""
import hashlib
import json
import re
import sys
import tarfile
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import source_archives as sa  # noqa: E402

ROOT = sa.ROOT


def read(*parts):
    return ROOT.joinpath(*parts).read_text(encoding="utf-8")


class Lock(unittest.TestCase):
    def setUp(self):
        self.lock = json.loads(sa.LOCK.read_text())
        self.parts = {c["id"]: c for c in self.lock["components"]}

    def test_every_source_is_pinned_and_named_once(self):
        for part in self.lock["components"]:
            files = part.get("files", []) + [f for p in (part.get("debian") or {}).get("packages") or [] for f in p["files"]]
            names = [f["name"] for f in files] + [g["name"] + ".tar" for g in part.get("git", [])]
            self.assertEqual(len(names), len(set(names)), part["id"])
            for f in files:
                self.assertTrue(f["url"].startswith("https://"), f)
                self.assertRegex(f["name"], sa.SAFE_NAME)
                self.assertTrue(any(re.fullmatch(p, f.get(a) or "") for a, p in
                                    (("sha256", r"[0-9a-f]{64}"), ("sha512", r"[0-9a-f]{128}"), ("sha1", r"[0-9a-f]{40}"))), f)
            for path in part.get("repo_files", []):
                self.assertTrue((ROOT / path).is_file(), path)

    def test_it_covers_the_pinned_builds(self):
        kernel = read("scripts", "release_hvf_runtime.sh")
        self.assertIn(f'KERNEL_SHA256:-{self.parts["linux"]["covers"]["vmlinux-hvf"]}', kernel)
        self.assertIn(self.parts["linux"]["files"][0]["sha256"], read("ci", "build-worker-kernel.sh"))
        self.assertIn(self.parts["crun"]["covers"]["micropod-oci-tools/crun-1.31-arm64"], read("ci", "fetch-crun.sh"))
        qemu = read("ci", "fetch-qemu-user.sh")
        self.assertIn(self.parts["qemu"]["covers"]["micropod-oci-tools/runner/emulators/qemu-x86_64"], qemu)
        self.assertIn(self.parts["qemu"]["debian"]["binary"]["sha256"], qemu)

    def test_debians_sources_are_recorded(self):
        packages = self.parts["qemu"]["debian"]["packages"]
        self.assertEqual([packages[0]["source"], packages[0]["version"]], self.parts["qemu"]["debian"]["source"])
        sources = read("guest", "SOURCES.md")
        for package in packages:
            self.assertIn(package["version"].split(":", 1)[-1], sources)
            for f in package["files"]:
                self.assertRegex(f["sha256"], r"^[0-9a-f]{64}$")

    def test_the_source_list_names_the_same_commits(self):
        sources = read("guest", "SOURCES.md")
        for recipe in self.parts["base-disk"]["git"]:
            self.assertIn(recipe["commit"], sources)
        commits = {g["commit"] for g in self.parts["base-disk"]["git"]}
        disk = self.parts["base-disk"]["disk"]["packages"]
        self.assertTrue(commits <= {commit for _, _, commit in disk.values()})


class Pack(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.tmp = Path(tmp.name)
        self.downloads = self.tmp / "downloads"
        self.downloads.mkdir()
        (self.downloads / "a-1.tar.gz").write_bytes(b"source")
        self.part = {"id": "a", "title": "A 1", "licences": "GPL-2.0", "note": "Plain.",
                     "files": [{"name": "a-1.tar.gz", "url": "https://invalid.invalid/a-1.tar.gz",
                                "sha256": hashlib.sha256(b"source").hexdigest()}]}

    def test_the_same_lock_gives_the_same_bytes(self):
        lock = {"components": [self.part]}
        first = sa.build(lock, self.tmp / "one", self.downloads)[0].read_bytes()
        self.assertEqual(first, sa.build(lock, self.tmp / "two", self.downloads)[0].read_bytes())
        with tarfile.open(self.tmp / "one" / "micropod-source-a.tar") as tar:
            self.assertEqual(tar.getnames(), ["micropod-source-a/README.txt", "micropod-source-a/a-1.tar.gz"])
        sums = (self.tmp / "one" / "micropod-source-SHA256SUMS").read_text()
        self.assertEqual(sums, f"{hashlib.sha256(first).hexdigest()}  micropod-source-a.tar\n")

    def test_a_missing_or_unpinned_source_stops_it(self):
        for change in ({"sha256": None}, {"name": "../a"}, {"url": "http://invalid.invalid/a"}):
            part = dict(self.part, files=[dict(self.part["files"][0], **change)])
            with self.assertRaises(sa.SourceError):
                sa.build({"components": [part]}, self.tmp / "out", self.downloads)
            self.assertFalse((self.tmp / "out" / "micropod-source-SHA256SUMS").exists())
        with self.assertRaisesRegex(sa.SourceError, "pin"):
            sa.pack(dict(self.part, debian={"packages": None}), self.tmp, self.downloads)

    def test_check_refuses_another_build(self):
        (self.tmp / "tool").write_bytes(b"built")
        part = dict(self.part, covers={"tool": hashlib.sha256(b"built").hexdigest()})
        sa.check({"components": [part]}, self.tmp)
        (self.tmp / "tool").write_bytes(b"rebuilt")
        with self.assertRaisesRegex(sa.SourceError, "tool isn't the build"):
            sa.check({"components": [part]}, self.tmp)

    def test_check_reads_the_disks_packages(self):
        commit = "a" * 40
        record = f"\nP:busybox\nV:1.37.0-r12\nA:aarch64\nL:GPL-2.0-only\no:busybox\nt:1\nc:{commit}\nD:so\n"
        # The record straddles two of the blocks the disk is read in.
        (self.tmp / "disk.ext4").write_bytes(b"\0" * ((1 << 24) - 40) + record.encode() + b"\0" * 4096)
        disk = {"file": "disk.ext4", "packages": {"busybox": ["1.37.0-r12", "busybox", commit]}}
        sa.check({"components": [dict(self.part, disk=disk)]}, self.tmp)
        disk["packages"]["busybox"][0] = "1.37.0-r11"
        with self.assertRaisesRegex(sa.SourceError, "has busybox 1.37.0-r12, the lock has 1.37.0-r11"):
            sa.check({"components": [dict(self.part, disk=disk)]}, self.tmp)


class Debian(unittest.TestCase):
    def test_built_using(self):
        control = ("Package: qemu-user\nStatic-Built-Using: glib2.0 (= 2.84.4-3~deb13u1), glibc (= 2.41-12),\n"
                   " zlib (= 1:1.3.dfsg+really1.3.1-1)\nBuilt-Using: glibc (= 2.41-12)\nDescription: x\n")
        self.assertEqual(sa.built_using(control), [("glib2.0", "2.84.4-3~deb13u1"), ("glibc", "2.41-12"),
                                                   ("zlib", "1:1.3.dfsg+really1.3.1-1")])
        with self.assertRaises(sa.SourceError):
            sa.built_using("Built-Using: glibc\n")

    def test_snapshot_package_and_dsc(self):
        # The tarball came unchanged from an older upload, so it has two names.
        answer = {"result": [{"hash": "1" * 40}, {"hash": "2" * 40}],
                  "fileinfo": {"1" * 40: [{"name": "a_1~x.dsc", "size": 3}],
                               "2" * 40: [{"name": "a_0.orig.tar.xz", "size": 4}, {"name": "a_1.orig.tar.xz", "size": 4}]}}
        asked = []
        files, dsc = sa.snapshot_package("a", "1:1~x", lambda url: asked.append(url) or answer)
        self.assertEqual(asked, ["https://snapshot.debian.org/mr/package/a/1%3A1~x/srcfiles?fileinfo=1"])
        self.assertEqual(dsc, "a_1~x.dsc")
        self.assertEqual(files["a_1.orig.tar.xz"]["url"], "https://snapshot.debian.org/file/" + "2" * 40)
        with self.assertRaisesRegex(sa.SourceError, "doesn't list a_2.dsc"):
            sa.snapshot_package("a", "2", lambda url: answer)
        sums = sa.dsc_sums(f"Checksums-Sha1:\n {'2' * 40} 4 a_1.tar.xz\nChecksums-Sha256:\n {'3' * 64} 4 a_1.tar.xz\nFiles:\n x 4 a\n")
        self.assertEqual(sums, {"a_1.tar.xz": "3" * 64})


if __name__ == "__main__":
    unittest.main()
