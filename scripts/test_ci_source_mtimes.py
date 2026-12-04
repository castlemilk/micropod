"""Tests for scripts/ci_source_mtimes.py: equal content gets equal mtimes in
any checkout, changed content gets a different one, and symlinks and
deleted files are handled.

    python3 -m unittest discover -s scripts -p 'test_ci_source_mtimes.py' -v
"""
import importlib.util
import os
import subprocess
import tempfile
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
    for path, text in files.items():
        full = os.path.join(repo, path)
        os.makedirs(os.path.dirname(full), exist_ok=True)
        Path(full).write_text(text)
    for path, target in links:
        os.symlink(target, os.path.join(repo, path))
    git(repo, "add", "-A")
    return repo


def mtime(repo, path):
    return os.stat(os.path.join(repo, path), follow_symlinks=False).st_mtime_ns


class SourceMtimes(unittest.TestCase):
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
        mtimes.main(one)
        mtimes.main(two)
        for path in files:
            self.assertEqual(mtime(one, path), mtime(two, path))

    def test_changed_content_gets_another_mtime_even_at_equal_size(self):
        one = checkout(self.root, "one", {"a.c": "int f(void) { return 1; }\n"})
        two = checkout(self.root, "two", {"a.c": "int f(void) { return 7; }\n"})
        mtimes.main(one)
        mtimes.main(two)
        self.assertNotEqual(mtime(one, "a.c"), mtime(two, "a.c"))

    def test_mtimes_are_in_the_past_with_nanoseconds(self):
        self.assertEqual(mtimes.mtime_ns("0" * 40), mtimes.EPOCH * 10**9)
        latest = mtimes.mtime_ns("f" * 40)
        self.assertLess(latest // 10**9, 1262304000)  # before 2010
        self.assertEqual(mtimes.mtime_ns("0000000" + "3b9ac9ff" + "0" * 25) % 10**9, 999_999_999)

    def test_symlinks_are_not_followed_and_deleted_files_are_skipped(self):
        repo = checkout(self.root, "one", {"target.txt": "t\n", "gone.txt": "g\n"},
                        links=[("link", "target.txt")])
        os.remove(os.path.join(repo, "gone.txt"))
        mtimes.main(repo)
        blob = subprocess.run(["git", "-C", repo, "rev-parse", ":target.txt"],
                              check=True, capture_output=True, text=True).stdout.strip()
        self.assertEqual(mtime(repo, "target.txt"), mtimes.mtime_ns(blob))
        self.assertNotEqual(mtime(repo, "link"), mtime(repo, "target.txt"))


if __name__ == "__main__":
    unittest.main()
