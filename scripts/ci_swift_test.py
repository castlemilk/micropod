#!/usr/bin/env python3
"""Run the built Swift package's tests, several test classes at a time.

`swift test --skip-build` loads every package manifest again before its first
test (about 17 s on CI) and runs every class in one serial process, and
`swift test --parallel` starts one xctest process per test case (2700 of
them). This runs what swift test runs on macOS, from the built .build: one
xctest process per XCTest class, JOBS at a time, largest first, and Swift
Testing's tests in one swiftpm-testing-helper process. A class that passes
prints one line; one that fails prints all its output.

    python3 scripts/ci_swift_test.py [--jobs N] [--only 'A|B' | --skip 'A|B']

--only runs the classes of those test targets and --skip every other one, so
a run with --only X and a run with --skip X together run the suite once. The
exit status is 1 if a class or Swift Testing failed, crashed or outlived
--timeout, or if --only names a target with no XCTest class.
"""
import argparse
import concurrent.futures
import glob
import json
import os
import re
import subprocess
import sys
import tempfile
import threading
import time

EXECUTED = re.compile(r"Executed (\d+) tests?, with (?:(\d+) tests? skipped and )?(\d+) failures?")
SWIFT_TESTING = "Swift Testing"
ANSI = re.compile(r"\x1b\[[0-9;]*m")
NO_TESTS = 69  # EX_UNAVAILABLE: swiftpm-testing-helper's filter matched no test, which swift test accepts


def select(classes: dict, only: list, skip: list) -> list:
    """The "Module.Class" names to run, largest (most tests) first."""
    chosen = [name for name in classes
              if (not only or name.split(".")[0] in only) and name.split(".")[0] not in skip]
    return sorted(chosen, key=lambda name: (-classes[name], name))


def swift_testing_filter(only: list, skip: list) -> list:
    """swiftpm-testing-helper's arguments for the same targets."""
    if only:
        return ["--filter", "^(" + "|".join(map(re.escape, only)) + r")\."]
    if skip:
        return ["--skip", "^(" + "|".join(map(re.escape, skip)) + r")\."]
    return []


def executed(output: str) -> tuple:
    """(cases, skipped, failures) from xctest's last summary line."""
    counts = (0, 0, 0)
    for match in EXECUTED.finditer(output):
        counts = (int(match.group(1)), int(match.group(2) or 0), int(match.group(3)))
    return counts


def swift_testing_summary(output: str) -> str:
    """Swift Testing's closing line ("Test run with 38 tests ... passed"), without colour."""
    lines = [ANSI.sub("", line).strip(" \u2714\u2718\u25c7") for line in output.splitlines() if "Test run with" in line]
    return lines[-1] if lines else "no tests"


def xcrun(*args: str) -> str:
    return subprocess.run(["xcrun", *args], check=True, capture_output=True, text=True).stdout.strip()


def tools():
    """xctest, SwiftPM's helpers directory and the environment swift test gives them."""
    developer = os.path.join(xcrun("--sdk", "macosx", "--show-sdk-platform-path"), "Developer")
    helpers = os.path.join(os.path.dirname(os.path.dirname(xcrun("--find", "swift-build"))), "libexec", "swift", "pm")
    env = dict(os.environ,
               DYLD_FRAMEWORK_PATH=f"{developer}/Library/Frameworks:{developer}/Library/PrivateFrameworks",
               DYLD_LIBRARY_PATH=f"{developer}/usr/lib")
    return xcrun("--find", "xctest"), helpers, env


def list_classes(helpers: str, bundle: str, env: dict) -> dict:
    """{"Module.Class": test count} for every XCTest class in the bundle."""
    with tempfile.TemporaryDirectory() as scratch:
        listing = os.path.join(scratch, "tests.json")
        subprocess.run([os.path.join(helpers, "swiftpm-xctest-helper"), bundle, listing], check=True, env=env)
        with open(listing) as handle:
            products = json.load(handle).get("tests", [])
    return {suite["name"]: len(suite.get("tests", [])) for product in products for suite in product.get("tests", [])}


def main(argv) -> int:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--jobs", type=int, default=os.cpu_count() or 1)
    parser.add_argument("--only", default="", help="'|'-separated test targets to run")
    parser.add_argument("--skip", default="", help="'|'-separated test targets not to run")
    parser.add_argument("--build-dir", default=".build")
    parser.add_argument("--timeout", type=float, default=900, help="seconds one class may take")
    args = parser.parse_args(argv)
    only = [t for t in args.only.split("|") if t]
    skip = [t for t in args.skip.split("|") if t]

    bundles = glob.glob(os.path.join(args.build_dir, "debug", "*PackageTests.xctest"))
    if len(bundles) != 1:
        print(f"::error::expected one test bundle in {args.build_dir}/debug, found {bundles}")
        return 1
    bundle = bundles[0]
    binary = os.path.join(bundle, "Contents", "MacOS", os.path.basename(bundle)[: -len(".xctest")])
    xctest, helpers, env = tools()
    classes = list_classes(helpers, bundle, env)
    missing = sorted(set(only) - {name.split(".")[0] for name in classes})
    if missing:
        print(f"::error::no XCTest class in {', '.join(missing)}: a renamed or removed test target?")
        return 1
    order = select(classes, only, skip)

    lock = threading.Lock()
    failed, took, totals = [], {}, [0, 0, 0]

    def run(item: str) -> None:
        if item == SWIFT_TESTING:
            command = [os.path.join(helpers, "swiftpm-testing-helper"), "--test-bundle-path", binary,
                       "--testing-library", "swift-testing", *swift_testing_filter(only, skip)]
            item_env = env
        else:
            command = [xctest, "-XCTest", item, bundle]
            item_env = dict(env, SWIFT_TESTING_ENABLED="0")
        started = time.monotonic()
        try:
            result = subprocess.run(command, env=item_env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                                    text=True, errors="replace", timeout=args.timeout)
            output, code = result.stdout, result.returncode
        except subprocess.TimeoutExpired as error:
            partial = error.stdout or ""
            output = (partial.decode(errors="replace") if isinstance(partial, bytes) else partial)
            output += f"\nkilled after {args.timeout:.0f} s\n"
            code = -9
        if item == SWIFT_TESTING and code == NO_TESTS:
            code = 0
        with lock:
            took[item] = time.monotonic() - started
            if item == SWIFT_TESTING:
                what = swift_testing_summary(output)
            else:
                counts = executed(output)
                totals[:] = [total + count for total, count in zip(totals, counts)]
                what = f"{counts[0]} tests, {counts[1]} skipped"
            if code == 0:
                print(f"{item} passed in {took[item]:.1f} s ({what})")
            else:
                failed.append(item)
                print(f"{output.rstrip()}\n::error::{item} failed (exit {code}) after {took[item]:.1f} s")
            sys.stdout.flush()

    started = time.monotonic()
    with concurrent.futures.ThreadPoolExecutor(max_workers=max(1, args.jobs)) as pool:
        list(pool.map(run, [*order, SWIFT_TESTING]))
    slowest = sorted(took.items(), key=lambda item: -item[1])[:10]
    print(f"{len(order)} classes, {totals[0]} XCTest cases ({totals[1]} skipped, {totals[2]} failures), "
          f"{args.jobs} at a time: {time.monotonic() - started:.1f} s, {sum(took.values()):.1f} s in processes")
    print("slowest: " + ", ".join(f"{name} {seconds:.1f} s" for name, seconds in slowest))
    if failed:
        print(f"::error::failed: {' '.join(failed)}")
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
