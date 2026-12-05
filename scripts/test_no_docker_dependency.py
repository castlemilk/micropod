"""Micropod's docker command depends on nothing of Docker's at run time.

The owner's condition (docs/docker-cli.md, "No Docker dependency"): a Mac
with Micropod and nothing from Docker Inc. installed is fully served. This
checks, without a Go toolchain (it runs in the lint job), that

- the shipped program's sources (dockercli/, not its conformance suite,
  whose oracle is a test tool) import no package of Docker's client, engine,
  Compose or Buildx, start no program, and name no download location of
  Docker's or docker-credential-desktop;
- dockercli/go.mod requires none of those modules directly;
- what installs it (`micropod docker cli`) and what packages it fetch
  nothing.

dockercli/nodocker_test.go checks the linked package graph itself.
"""
import os
import re
import unittest

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
DOCKERCLI = os.path.join(ROOT, "dockercli")

FORBIDDEN_MODULES = (
    "github.com/docker/cli",
    "github.com/docker/docker",
    "github.com/docker/compose",
    "github.com/docker/buildx",
    "github.com/docker/docker-credential-helpers",
    "github.com/moby/moby",
)
FORBIDDEN_TEXT = (
    re.compile(r"download\.docker\.com"),
    re.compile(r"desktop\.docker\.com"),
    re.compile(r"github\.com/docker/[a-z-]+/releases"),
    re.compile(r"docker-credential-desktop"),
)
# Files of the program that may start a program, and why (none yet: a
# credential helper the user's configuration names, when login lands).
EXEC_ALLOWED = {}


def read(path):
    with open(path, encoding="utf-8") as f:
        return f.read()


def shipped_go_files():
    for base, dirs, files in os.walk(DOCKERCLI):
        rel = os.path.relpath(base, DOCKERCLI)
        if rel.split(os.sep)[0] in ("conformance", "testdata"):
            dirs[:] = []
            continue
        for name in files:
            if name.endswith(".go") and not name.endswith("_test.go"):
                yield os.path.join(base, name)


def imports(source):
    block = re.search(r"^import\s*\((.*?)^\)", source, re.S | re.M)
    found = re.findall(r'"([^"]+)"', block.group(1)) if block else []
    found += re.findall(r'^import\s+(?:\w+\s+)?"([^"]+)"', source, re.M)
    return found


class NoDockerDependency(unittest.TestCase):
    def test_the_program_imports_starts_and_fetches_nothing_of_dockers(self):
        files = list(shipped_go_files())
        self.assertGreater(len(files), 5, files)
        problems = []
        for path in files:
            rel = os.path.relpath(path, ROOT)
            source = read(path)
            for imp in imports(source):
                if any(imp == m or imp.startswith(m + "/") for m in FORBIDDEN_MODULES):
                    problems.append(f"{rel} imports {imp}")
                if imp == "os/exec" and rel not in EXEC_ALLOWED:
                    problems.append(f"{rel} imports os/exec: the program starts no program")
            for call in ("os.StartProcess(", "syscall.Exec(", "syscall.ForkExec("):
                if call in source:
                    problems.append(f"{rel} calls {call[:-1]}")
            for pattern in FORBIDDEN_TEXT:
                if pattern.search(source):
                    problems.append(f"{rel} names {pattern.pattern}")
        self.assertEqual(problems, [])

    def test_go_mod_requires_none_of_dockers_modules_directly(self):
        direct = []
        for line in read(os.path.join(DOCKERCLI, "go.mod")).splitlines():
            line = line.strip()
            if "// indirect" in line or not line or line.startswith(("module", "go ", "require (", ")")):
                continue
            direct.append(line.removeprefix("require ").split()[0])
        self.assertTrue(direct, "go.mod lists its direct requirements")
        bad = [m for m in direct if any(m == f or m.startswith(f + "/") for f in FORBIDDEN_MODULES)]
        self.assertEqual(bad, [])

    def test_installing_and_packaging_it_fetch_nothing(self):
        installer = [os.path.join(ROOT, "Sources/MicropodRuntime/Docker", n)
                     for n in os.listdir(os.path.join(ROOT, "Sources/MicropodRuntime/Docker"))]
        problems = []
        for path in installer:
            source = read(path)
            for needle in ("URLSession", "Process()", "http://", "https://"):
                if needle in source:
                    problems.append(f"{os.path.relpath(path, ROOT)} contains {needle}")
        package = read(os.path.join(ROOT, "scripts/package_app.sh"))
        section = package[package.index("Micropod's own docker command"):package.index("# The ARM Linux executables")]
        for pattern in FORBIDDEN_TEXT + (re.compile(r"curl|wget"),):
            if pattern.search(section):
                problems.append(f"scripts/package_app.sh's docker command section matches {pattern.pattern}")
        self.assertEqual(problems, [])

    def test_the_notice_ships_with_the_app(self):
        notice = read(os.path.join(DOCKERCLI, "NOTICE"))
        self.assertIn("contains no part of\nDocker's CLI", notice)
        package = read(os.path.join(ROOT, "scripts/package_app.sh"))
        self.assertIn("dockercli/NOTICE", package)
        self.assertIn("micropod-docker-NOTICE.txt", package)


if __name__ == "__main__":
    unittest.main()
