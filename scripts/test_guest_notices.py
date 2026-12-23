"""The licence notices and source list of the Linux side name the versions that ship."""

import os
import re
import unittest

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))


def read(*path):
    with open(os.path.join(ROOT, *path), encoding="utf-8") as handle:
        return handle.read()


def pin(pattern, *path):
    found = re.search(pattern, read(*path), re.MULTILINE)
    if not found:
        raise AssertionError(f"no {pattern} in {os.path.join(*path)}")
    return found[1]


class GuestNoticesTests(unittest.TestCase):
    def setUp(self):
        self.notice = read("guest", "NOTICE")
        self.sources = read("guest", "SOURCES.md")

    def test_the_kernel_is_the_one_that_ships(self):
        self.assertIn(pin(r"KERNEL_SHA256:-([0-9a-f]{64})", "scripts", "release_hvf_runtime.sh"), self.sources)
        self.assertIn(pin(r"^digest=([0-9a-f]{64})", "ci", "build-worker-kernel.sh"), self.sources)
        config = pin(r"\.\./(ci/kernel/\S+?\.config)", "guest", "SOURCES.md")
        self.assertIn("CONFIG_LOCALVERSION=", read(*config.split("/")))

    def test_the_copyleft_tools_are_the_pinned_ones(self):
        self.assertIn(pin(r"^\s+([0-9a-f]{64})", "ci", "fetch-crun.sh"), self.sources)
        self.assertIn(pin(r"^version=(\S+)", "ci", "fetch-qemu-user.sh"), self.sources)
        for package in ("e2fsprogs", "libblkid"):
            version = pin(rf'"{package}-(\d[^ ]*) ', "ci", "fetch-e2fsprogs.sh")
            self.assertIn(version, self.sources)
            self.assertIn(version.split("-")[0], self.notice)

    def test_the_other_tools_are_in_the_notice(self):
        self.assertIn(f"containerd {pin(r'^version=(v[0-9.]+)', 'ci', 'build-containerd.sh')} ", self.notice)
        self.assertIn(f"Alpine Linux {pin(r'^ALPINE_VERSION=.([0-9.]+)', 'ci', 'build-base-disk.sh')}", self.notice)

    def test_both_files_ship_with_the_app(self):
        package = read("scripts", "package_app.sh")
        self.assertIn("guest/NOTICE", package)
        self.assertIn("guest/SOURCES.md", package)


if __name__ == "__main__":
    unittest.main()
