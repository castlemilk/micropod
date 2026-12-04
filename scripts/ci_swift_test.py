#!/usr/bin/env python3
"""Run the Swift package's tests from a built .build, several test classes at once.

`swift test --skip-build` loads every package manifest again before its first
test (about 17 s on CI) and runs all classes in one serial process;
`swift test --parallel` starts one xctest process per test case (about 0.2 s
each, for 2700 cases). This starts one xctest process per test class, JOBS at
a time, longest first, and Swift Testing's tests through swiftpm-testing-helper,
the way swift test does on macOS. A class's duration comes from the last run
that measured it (.build/ci-test-durations.json, which travels with the build
cache); a class it has not seen yet goes first.

    python3 scripts/ci_swift_test.py [--jobs N] [--targets A,B] [--build-dir .build]

--targets runs only those test targets (modules); without it every test runs.
The exit status is 1 if any class or Swift Testing test failed, or if a test
process crashed or outlived --timeout.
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

DURATIONS = "ci-test-durations.json"
EXECUTED = re.compile(r"Executed (\d+) tests?, with (?:(\d+) tests? skipped and )?(\d+) failures?")


def xcrun(*args: str) -> str:
    return subprocess.run(["xcrun", *args], check=True, capture_output=True, text=True).stdout.strip()


def tools():
    """xctest, SwiftPM's helpers and the environment swift test gives them."""
    developer = os.path.join(xcrun("--sdk", "macosx", "--show-sdk-platform-path"), "Developer")
    helpers = os.path.join(os.path.dirname(os.path.dirname(xcrun("--find", "swift-build"))), "libexec", "swift", "pm")
    env = dict(os.environ,
               DYLD_FRAMEWORK_PATH=f"{developer}/Library/Frameworks:{developer}/Library/PrivateFrameworks",
               DYLD_LIBRARY_PATH=f"{developer}/usr/lib")
    return xcrun("--find", "xctest"), helpers, env


def list_classes(helper: str, bundle: str, env: dict) -> dict:
    """{"Module.Class": test count} for every XCTest class in the bundle."""
    with tempfile.TemporaryDirectory() as scratch:
        out = os.path.join(scratch, "tests.json")
        subprocess.run([os.path.join(helper, "swiftpm-xctest-helper"), bundle, out], check=True, env=env)
        with open(out) as handle:
            listing = json.load(handle)
    classes = {}
    for product in listing.get("tests", []):
        for suite in product.get("tests", []):
            classes[suite["name"]] = len(suite.get("tests", []))
    return classes


def load_durations(path: str) -> dict:
    try:
        with open(path) as handle:
            data = json.load(handle)
        return {k: float(v) for k, v in data.items()} if isinstance(data, dict) else {}
    except (OSError, ValueError):
        return {}


def main(argv) -> int:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--jobs", type=int, default=os.cpu_count() or 1)
    parser.add_argument("--targets", default="", help="comma-separated test targets; empty runs all")
    parser.add_argument("--build-dir", default=".build")
    parser.add_argument("--timeout", type=float, default=900, help="seconds one class may take")
    args = parser.parse_args(argv)

    bundles = glob.glob(os.path.join(args.build_dir, "debug", "*PackageTests.xctest"))
    if len(bundles) != 1:
        print(f"::error::expected one test bundle under {args.build_dir}/debug, found {bundles}")
        return 1
    bundle = bundles[0]
    binary = os.path.join(bundle, "Contents", "MacOS", os.path.basename(bundle)[: -len(".xctest")])
    xctest, helpers, env = tools()

    targets = [t for t in args.targets.split(",") if t]
    classes = list_classes(helpers, bundle, env)
    selected = {name: count for name, count in classes.items() if not targets or name.split(".")[0] in targets}
    unknown = sorted(set(targets) - {name.split(".")[0] for name in classes})
    if unknown:
        # A selected target without XCTest classes may hold Swift Testing tests only.
        print(f"no XCTest classes in {', '.join(unknown)}")

    durations_path = os.path.join(args.build_dir, DURATIONS)
    durations = load_durations(durations_path)
    # Longest first; a class no run has measured yet goes before all of them.
    order = sorted(selected, key=lambda name: (name in durations, -durations.get(name, 0), -selected[name], name))

    lock = threading.Lock()
    failed, measured, totals = [], {}, [0, 0, 0]

    def run(item):
        if item == "swift-testing":
            module_filter = "^(" + "|".join(map(re.escape, targets)) + r")\." if targets else ".*"
            command = [os.path.join(helpers, "swiftpm-testing-helper"), "--test-bundle-path", binary,
                       "--testing-library", "swift-testing", "--filter", module_filter]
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
            output = (error.stdout or b"").decode(errors="replace") if isinstance(error.stdout, bytes) else (error.stdout or "")
            output += f"\n{item}: killed after {args.timeout:.0f} s\n"
            code = -9
        took = time.monotonic() - started
        if item == "swift-testing" and code == 69:  # EX_UNAVAILABLE: the filter matched no test, as swift test allows
            code = 0
        counts = [0, 0, 0]
        for match in EXECUTED.finditer(output):
            counts = [int(match.group(1)), int(match.group(2) or 0), int(match.group(3))]  # the last is the total
        ok = code == 0
        with lock:
            if item != "swift-testing":
                measured[item] = round(took, 2)
                totals[0] += counts[0]
                totals[1] += counts[1]
                totals[2] += counts[2]
            if ok:
                print(f"::group::{item} passed ({took:.1f} s)")
                print(output.rstrip())
                print("::endgroup::")
            else:
                failed.append(item)
                print(output.rstrip())
                print(f"::error::{item} failed (exit {code}) after {took:.1f} s")
            sys.stdout.flush()

    started = time.monotonic()
    with concurrent.futures.ThreadPoolExecutor(max_workers=max(1, args.jobs)) as pool:
        list(pool.map(run, order + ["swift-testing"]))
    wall = time.monotonic() - started

    durations.update(measured)
    try:
        with open(durations_path, "w") as handle:
            json.dump(dict(sorted(durations.items())), handle, indent=0)
    except OSError as error:
        print(f"could not record durations: {error}")
    slowest = sorted(measured.items(), key=lambda kv: -kv[1])[:15]
    print(f"{len(order)} classes, {totals[0]} XCTest cases ({totals[1]} skipped, {totals[2]} failures), "
          f"{args.jobs} at a time: {wall:.1f} s wall, {sum(measured.values()):.1f} s in classes")
    print("slowest: " + ", ".join(f"{name} {took:.1f}s" for name, took in slowest))
    if failed:
        print(f"::error::failed: {' '.join(failed)}")
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
