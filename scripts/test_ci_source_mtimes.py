"""Tests for scripts/ci_source_mtimes.py: a clean build gets content-derived
mtimes; after a restore, unchanged files get the mtime the saving build saw,
and changed, new and deleted-beside files get one later than that build's
start, which the Swift driver needs to see a changed C header.

    python3 -m unittest discover -s scripts -p 'test_ci_source_mtimes.py' -v
"""
import importlib.util
import json
import os
import subprocess
import tempfile
import time
import unittest
from pathlib import Path

SPEC = importlib.util.spec_from_file_location(
    "ci_source_mtimes", Path(__file__).with_name("ci_source_mtimes.py"))
mtimes = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(mtimes)


def git(repo, *args):
    subprocess.run(["git", "-C", repo, *args], check=True, capture_output=True)


def checkout(root, name, files, links=()):
    repo = os.path.join(root, name)
    os.makedirs(repo)
    git(repo, "init", "-q")
    write(repo, files)
    for path, target in links:
        os.symlink(target, os.path.join(repo, path))
    git(repo, "add", "-A")
    return repo


def write(repo, files):
    for path, text in files.items():
        full = os.path.join(repo, path)
        os.makedirs(os.path.dirname(full), exist_ok=True)
        Path(full).write_text(text)


def mtime(repo, path):
    return os.stat(os.path.join(repo, path), follow_symlinks=False).st_mtime_ns


def run(repo):
    mtimes.main([repo])


class CleanBuild(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.root = self.tmp.name

    def tearDown(self):
        self.tmp.cleanup()

    def test_equal_content_gets_equal_mtimes_in_any_checkout(self):
        files = {"Sources/A/a.swift": "let a = 1\n", "Package.swift": "// p\n"}
        one = checkout(self.root, "one", files)
        two = checkout(self.root, "two", files)
        os.utime(os.path.join(two, "Package.swift"), ns=(1, 1))
        run(one)
        run(two)
        for path in files:
            self.assertEqual(mtime(one, path), mtime(two, path))

    def test_changed_content_gets_another_mtime_even_at_equal_size(self):
        one = checkout(self.root, "one", {"a.c": "int f(void) { return 1; }\n"})
        two = checkout(self.root, "two", {"a.c": "int f(void) { return 7; }\n"})
        run(one)
        run(two)
        self.assertNotEqual(mtime(one, "a.c"), mtime(two, "a.c"))

    def test_content_derived_mtimes_are_in_the_past_with_nanoseconds(self):
        self.assertEqual(mtimes.mtime_ns("0" * 40), mtimes.EPOCH * 10**9)
        latest = mtimes.mtime_ns("f" * 40)
        self.assertLess(latest // 10**9, 1262304000)  # before 2010
        self.assertEqual(mtimes.mtime_ns("0000000" + "3b9ac9ff" + "0" * 25) % 10**9, 999_999_999)

    def test_symlinks_are_not_followed_and_deleted_files_are_skipped(self):
        repo = checkout(self.root, "one", {"target.txt": "t\n", "gone.txt": "g\n"},
                        links=[("link", "target.txt")])
        os.remove(os.path.join(repo, "gone.txt"))
        run(repo)
        blob = subprocess.run(["git", "-C", repo, "rev-parse", ":target.txt"],
                              check=True, capture_output=True, text=True).stdout.strip()
        self.assertEqual(mtime(repo, "target.txt"), mtimes.mtime_ns(blob))
        self.assertNotEqual(mtime(repo, "link"), mtime(repo, "target.txt"))

    def test_a_restored_build_without_a_manifest_is_deleted(self):
        repo = checkout(self.root, "one", {"a.swift": "let a = 1\n"})
        marker = os.path.join(repo, ".build", "debug", "stale.o")
        os.makedirs(os.path.dirname(marker))
        Path(marker).write_text("old")
        run(repo)
        self.assertFalse(os.path.exists(marker))
        manifest = json.loads(Path(repo, ".build", mtimes.MANIFEST).read_text())
        self.assertEqual(manifest["files"]["a.swift"][1], mtime(repo, "a.swift"))


class RestoredBuild(unittest.TestCase):
    """The cache flow: run, build (its start is `started`), change, run again."""

    FILES = {
        "Sources/CShim/include/shim.h": "typedef struct { long a; } shim_s;\n",
        "Sources/CShim/include/extra.h": "static inline int extra(void) { return 7; }\n",
        "Sources/CShim/shim.c": "#include \"shim.h\"\n",
        "Sources/App/main.swift": "import CShim\n",
        "Package.swift": "// p\n",
    }

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.repo = checkout(self.tmp.name, "one", self.FILES)
        run(self.repo)
        self.before = {path: mtime(self.repo, path) for path in self.FILES}
        time.sleep(0.01)
        self.started = time.time_ns()  # the build that saves the cache starts
        time.sleep(0.01)

    def tearDown(self):
        self.tmp.cleanup()

    def test_nothing_changed_restores_every_recorded_mtime(self):
        for path in self.FILES:
            os.utime(os.path.join(self.repo, path), ns=(5, 5))  # a fresh checkout's times
        run(self.repo)
        for path in self.FILES:
            self.assertEqual(mtime(self.repo, path), self.before[path], path)

    def test_a_header_changed_since_the_cached_build_is_newer_than_its_start(self):
        write(self.repo, {"Sources/CShim/include/shim.h": "typedef struct { long a, b; } shim_s;\n"})
        git(self.repo, "add", "-A")
        run(self.repo)
        self.assertGreater(mtime(self.repo, "Sources/CShim/include/shim.h"), self.started)
        self.assertEqual(mtime(self.repo, "Sources/App/main.swift"), self.before["Sources/App/main.swift"])
        self.assertLess(mtime(self.repo, "Sources/App/main.swift"), self.started)

    def test_a_new_file_is_newer_than_the_cached_build_start(self):
        write(self.repo, {"Sources/App/new.swift": "let n = 1\n"})
        git(self.repo, "add", "-A")
        run(self.repo)
        self.assertGreater(mtime(self.repo, "Sources/App/new.swift"), self.started)

    def test_a_deleted_header_makes_the_rest_of_its_module_newer(self):
        git(self.repo, "rm", "-q", "-f", "Sources/CShim/include/extra.h")
        run(self.repo)
        for path in ("Sources/CShim/include/shim.h", "Sources/CShim/shim.c"):
            self.assertGreater(mtime(self.repo, path), self.started, path)
        self.assertEqual(mtime(self.repo, "Sources/App/main.swift"), self.before["Sources/App/main.swift"])

    def test_the_next_restore_gives_a_changed_file_the_time_its_build_saw(self):
        write(self.repo, {"Sources/CShim/shim.c": "#include \"shim.h\"\nint f(void);\n"})
        git(self.repo, "add", "-A")
        run(self.repo)
        changed = mtime(self.repo, "Sources/CShim/shim.c")
        os.utime(os.path.join(self.repo, "Sources/CShim/shim.c"), ns=(5, 5))
        run(self.repo)
        self.assertEqual(mtime(self.repo, "Sources/CShim/shim.c"), changed)

    def test_an_unreadable_manifest_means_a_clean_build(self):
        Path(self.repo, ".build", mtimes.MANIFEST).write_text("{not json")
        Path(self.repo, ".build", "stale.o").write_text("old")
        run(self.repo)
        self.assertFalse(Path(self.repo, ".build", "stale.o").exists())
        self.assertLess(mtime(self.repo, "Sources/CShim/include/shim.h"), self.started)


if __name__ == "__main__":
    unittest.main()
