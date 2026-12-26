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
a run with --only X and a run with --skip X together run the suite once.

Every test process gets a throwaway home of its own (HOME and
CFFIXED_USER_HOME, which Foundation's home directory follows), removed when
it ends, or when this script is stopped: a test that reads ~/.micropod or
~/Library sees an empty home, never the developer's, so a run on a Mac with
a machine, a sandbox or settings tests the same as CI. --real-home keeps the
user's own, for the opt-in live tests that read this Mac's rig, keychain or
runtime (REAL_HOME_OPT_INS); with one of their variables set and no
--real-home, the run says that those tests see a throwaway home.

Every test the bundle lists must run: the exit status is 1 if a class or
Swift Testing failed, crashed or outlived --timeout (which kills the
process's whole group); if a class ran a different number of tests than
swiftpm-xctest-helper listed for it, ran none or printed no summary; if
Swift Testing ran a different number than its --list-tests found for these
targets, or matched none where it found some; or if --only names a target
with no XCTest class.
"""
import argparse
import concurrent.futures
import glob
import json
import os
import re
import shutil
import signal
import subprocess
import sys
import tempfile
import threading
import time
import xml.etree.ElementTree as ET

EXECUTED = re.compile(r"Executed (\d+) tests?, with (?:(\d+) tests? skipped and )?(\d+) failures?")
RAN = re.compile(r"Test run with (\d+) tests?")
TEST_ID = re.compile(r"^[A-Za-z_][A-Za-z0-9_]*\.\S")
SWIFT_TESTING = "Swift Testing"
ANSI = re.compile(r"\x1b\[[0-9;]*m")
XML_ILLEGAL = re.compile(r"[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]")
NO_TESTS = 69  # EX_UNAVAILABLE: swiftpm-testing-helper's filter matched no test
MAX_FAILURE_LOG_BYTES = 256 * 1024


def chosen(name: str, only: list, skip: list) -> bool:
    """Whether a "Module.Name" belongs to these targets."""
    module = name.split(".")[0]
    return (not only or module in only) and module not in skip


def select(classes: dict, only: list, skip: list) -> list:
    """The "Module.Class" names to run, largest (most tests) first. A class
    that lists no test (a base class such as HTTP2TestCase) has nothing to run."""
    picked = [name for name, count in classes.items() if count and chosen(name, only, skip)]
    return sorted(picked, key=lambda name: (-classes[name], name))


# Known long-running suites that always run solo and first (longest-processing-time-first)
# so they never hide behind smaller classes or get packed into a multi-class batch.
SOLO_CLASSES = frozenset({
    "MicropodIntegrationTests.MicropodAPITests",
    "MicropodCoreTests.StorageLocationTests",
    "MicropodCoreTests.RigUpgradeEngineTests",
    "MicropodCoreTests.ImagePullFailureTests",
    "MicropodAPITests.HTTP2LimitsTests",
    "MicropodAPITests.ControlPlaneServiceTests",
    "MicropodRuntimeTests.HVFMachineRoutingTests",
})


def batch(
    order: list,
    classes: dict,
    max_classes: int = 12,
    max_tests: int = 48,
    solo_above: int = 18,
    solo_classes=SOLO_CLASSES,
) -> list:
    """Group small XCTest classes (<= solo_above tests) from the same module
    into comma-separated xctest invocations to cut repeated 220 MB bundle loads.
    Pinned slow classes run first. Start the slow MCP batch next, keeping
    the same class groups and isolation for larger classes."""
    if max_classes <= 1:
        return [[name] for name in order]
    pinned = []
    solo = []
    by_module = {}
    for name in order:
        if name in solo_classes:
            pinned.append([name])
        elif classes[name] > solo_above:
            solo.append([name])
        else:
            module = name.split(".")[0]
            by_module.setdefault(module, []).append(name)
    batched = []
    for module in sorted(by_module):
        group, total = [], 0
        for name in by_module[module]:
            count = classes[name]
            if group and (len(group) >= max_classes or total + count > max_tests):
                batched.append(group)
                group, total = [], 0
            group.append(name)
            total += count
        if group:
            batched.append(group)
    batched.sort(key=lambda items: (-sum(classes[n] for n in items), items[0]))
    # The batch containing CacheToolsTests often finishes last on CI.
    # Promote the intact batch after packing so no class changes process.
    remaining = solo + batched
    remaining.sort(key=lambda group: "MicropodMCPTests.CacheToolsTests" not in group)
    return pinned + remaining


def swift_testing_filter(only: list, skip: list) -> list:
    """swiftpm-testing-helper's arguments for the same targets."""
    if only:
        return ["--filter", "^(" + "|".join(map(re.escape, only)) + r")\."]
    if skip:
        return ["--skip", "^(" + "|".join(map(re.escape, skip)) + r")\."]
    return []


def executed(output: str):
    """(cases, skipped, failures) from xctest's last summary line, or None without one."""
    counts = None
    for match in EXECUTED.finditer(output):
        counts = (int(match.group(1)), int(match.group(2) or 0), int(match.group(3)))
    return counts


def swift_testing_ran(output: str):
    """How many tests Swift Testing's closing line says ran, or None without one."""
    counts = [int(match.group(1)) for match in RAN.finditer(ANSI.sub("", output))]
    return counts[-1] if counts else None


def judge_xctest(code: int, output: str, listed: int) -> tuple:
    """(passed, tests run, why not) for one class's xctest process."""
    counts = executed(output)
    if counts is None:
        return False, 0, f"exit {code} without an 'Executed N tests' summary"
    if code != 0:
        return False, counts[0], f"exit {code}"
    if counts[0] == 0:
        return False, 0, "exit 0 having run no test"
    if counts[0] != listed:
        return False, counts[0], f"ran {counts[0]} tests where {listed} are listed"
    return True, counts[0], ""


def judge_swift_testing(code: int, output: str, listed: int) -> tuple:
    """(passed, tests run, why not) for Swift Testing. Matching no test (exit
    69) passes only where --list-tests found none for these targets."""
    ran = swift_testing_ran(output)
    if listed == 0:
        if code == NO_TESTS or (code == 0 and not ran):
            return True, 0, ""
        return False, ran or 0, f"exit {code}" if code else f"ran {ran} tests where none are listed"
    if code == NO_TESTS:
        return False, 0, f"matched no test where {listed} are listed"
    if code != 0:
        return False, ran or 0, f"exit {code}"
    if ran is None:
        return False, 0, "exit 0 without a 'Test run with N tests' summary"
    if ran != listed:
        return False, ran, f"ran {ran} tests where {listed} are listed"
    return True, ran, ""


def swift_testing_ids(text: str) -> list:
    """Test IDs ("Module.name(...)") from swiftpm-testing-helper --list-tests."""
    return [line.strip() for line in text.splitlines() if TEST_ID.match(line.strip())]


def run_process(command: list, env: dict, timeout: float) -> tuple:
    """(exit status, output). The process leads its own session, so on
    timeout its whole group (the test's own children too) is killed."""
    process = subprocess.Popen(command, env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                               text=True, errors="replace", start_new_session=True)
    try:
        output, _ = process.communicate(timeout=timeout)
        return process.returncode, output
    except subprocess.TimeoutExpired:
        os.killpg(process.pid, signal.SIGKILL)
        try:
            output, _ = process.communicate(timeout=30)
        except subprocess.TimeoutExpired:  # a descendant that left the group still holds the pipe
            process.kill()
            output = ""
        return -signal.SIGKILL, f"{output}\nkilled with its process group after {timeout:.0f} s\n"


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


# Opt-in tests that read this Mac's own state through the home (the live
# rig's views, the login keychain, the real runtime).
REAL_HOME_OPT_INS = ("MICROPOD_RIG_LIVE_OUT", "MICROPOD_RIG_LIVE_PERF", "MICROPOD_KEYCHAIN_TESTS", "MICROPOD_REAL_E2E")


def hermetic(env: dict, home: str) -> dict:
    """env with home as the user's home directory, for Foundation too."""
    return dict(env, HOME=home, CFFIXED_USER_HOME=home)


class Homes:
    """The throwaway homes of the run's test processes: one per process,
    removed when it ends, and every one left when the run is stopped."""

    def __init__(self, real: bool):
        self.real = real
        self.lock = threading.Lock()
        self.live = set()

    def env(self, env: dict) -> tuple:
        """(env for one test process, its home or None)."""
        if self.real:
            return env, None
        # /private/tmp, not TMPDIR (a rig's is deep in its runner's tree).
        home = tempfile.mkdtemp(prefix="mphome.", dir="/private/tmp" if os.path.isdir("/private/tmp") else None)
        with self.lock:
            self.live.add(home)
        return hermetic(env, home), home

    def done(self, home) -> None:
        if home is None:
            return
        shutil.rmtree(home, ignore_errors=True)
        with self.lock:
            self.live.discard(home)

    def remove_all(self) -> None:
        with self.lock:
            homes, self.live = list(self.live), set()
        for home in homes:
            shutil.rmtree(home, ignore_errors=True)


def opt_in_notice(environ: dict, real_home: bool) -> str:
    """The line a run prints when opt-in live tests will not see this Mac."""
    wanted = [name for name in REAL_HOME_OPT_INS if environ.get(name)]
    if not wanted or real_home:
        return ""
    return (f"::warning::{', '.join(wanted)} set, but every test gets a throwaway home, so the tests that read "
            "this Mac's rig, keychain or runtime through it see none: pass --real-home to give them yours")


def list_classes(helpers: str, bundle: str, env: dict) -> dict:
    """{"Module.Class": test count} for every XCTest class in the bundle."""
    with tempfile.TemporaryDirectory() as scratch:
        listing = os.path.join(scratch, "tests.json")
        subprocess.run([os.path.join(helpers, "swiftpm-xctest-helper"), bundle, listing], check=True, env=env)
        with open(listing) as handle:
            products = json.load(handle).get("tests", [])
    return {suite["name"]: len(suite.get("tests", [])) for product in products for suite in product.get("tests", [])}


def list_swift_testing(helpers: str, binary: str, env: dict) -> list:
    """Every Swift Testing test ID in the bundle."""
    result = subprocess.run([os.path.join(helpers, "swiftpm-testing-helper"), "--test-bundle-path", binary,
                             "--testing-library", "swift-testing", "--list-tests"],
                            env=env, capture_output=True, text=True, errors="replace")
    if result.returncode not in (0, NO_TESTS):
        raise RuntimeError(f"swiftpm-testing-helper --list-tests: exit {result.returncode}\n{result.stdout}{result.stderr}")
    return swift_testing_ids(result.stdout)


def sanitize_xml_text(text: str) -> str:
    """Strip ANSI escapes and XML 1.0 illegal control bytes."""
    return XML_ILLEGAL.sub("", ANSI.sub("", text))


def tail_bytes(text: str, max_bytes: int = MAX_FAILURE_LOG_BYTES) -> str:
    """Return the trailing slice of text bounded to max_bytes UTF-8 bytes."""
    encoded = text.encode("utf-8", errors="replace")
    if len(encoded) <= max_bytes:
        return text
    clipped = encoded[-max_bytes:].decode("utf-8", errors="ignore")
    return f"[truncated to last {max_bytes} bytes]\n{clipped}"


def write_junit_xml(path: str, records: list, failure_outputs: dict) -> None:
    """Emit a JUnit XML report reconciling suite counts, timings, and failures."""
    os.makedirs(os.path.dirname(os.path.abspath(path)), exist_ok=True)
    root = ET.Element("testsuites", {
        "tests": str(sum(r["ran"] for r in records)),
        "failures": str(sum(r["failures"] for r in records)),
        "skipped": str(sum(r["skipped"] for r in records)),
        "time": f"{sum(r['duration_seconds'] for r in records):.3f}",
    })
    for record in sorted(records, key=lambda r: r["label"]):
        suite_attrs = {
            "name": sanitize_xml_text(record["label"]),
            "tests": str(record["ran"]),
            "failures": str(record["failures"]),
            "skipped": str(record["skipped"]),
            "time": f"{record['duration_seconds']:.3f}",
        }
        suite = ET.SubElement(root, "testsuite", suite_attrs)
        case = ET.SubElement(suite, "testcase", {
            "classname": sanitize_xml_text(record["label"]),
            "name": sanitize_xml_text(record["label"]),
            "time": f"{record['duration_seconds']:.3f}",
        })
        if not record["passed"]:
            failure = ET.SubElement(case, "failure", {
                "message": sanitize_xml_text(record["why"] or "failed"),
            })
            output = failure_outputs.get(record["label"], "")
            if output:
                failure.text = sanitize_xml_text(tail_bytes(output, max_bytes=64 * 1024))
    tree = ET.ElementTree(root)
    ET.indent(tree, space="  ")
    tree.write(path, encoding="utf-8", xml_declaration=True)


def write_summary_json(path: str, summary: dict) -> None:
    os.makedirs(os.path.dirname(os.path.abspath(path)), exist_ok=True)
    with open(path, "w", encoding="utf-8") as handle:
        json.dump(summary, handle, indent=2, sort_keys=True)
        handle.write("\n")


def write_failure_logs(directory: str, failure_outputs: dict, max_bytes: int = MAX_FAILURE_LOG_BYTES) -> list:
    """Persist bounded failure tails for failed suites, returning written file paths."""
    if not failure_outputs:
        return []
    os.makedirs(directory, exist_ok=True)
    written = []
    for index, (label, output) in enumerate(sorted(failure_outputs.items()), start=1):
        safe = re.sub(r"[^A-Za-z0-9._-]+", "_", label).strip("._") or f"suite-{index}"
        file_path = os.path.join(directory, f"{safe[:120]}.log")
        with open(file_path, "w", encoding="utf-8") as handle:
            handle.write(tail_bytes(ANSI.sub("", output), max_bytes=max_bytes))
        written.append(file_path)
    return written


def main(argv) -> int:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--jobs", type=int, default=os.cpu_count() or 1)
    parser.add_argument("--only", default="", help="'|'-separated test targets to run")
    parser.add_argument("--skip", default="", help="'|'-separated test targets not to run")
    parser.add_argument("--build-dir", default=".build")
    parser.add_argument("--timeout", type=float, default=900, help="seconds one class or batch may take")
    parser.add_argument("--batch-max-classes", type=int, default=12,
                        help="max small classes (<=18 tests) per xctest process (1 disables batching)")
    parser.add_argument("--batch-max-tests", type=int, default=48,
                        help="max combined tests per small-class xctest batch")
    parser.add_argument("--junit-xml", default="", help="write JUnit XML test report to this path")
    parser.add_argument("--summary-json", default="", help="write structured JSON summary to this path")
    parser.add_argument("--failure-logs-dir", default="", help="write bounded failure logs to this directory")
    parser.add_argument("--real-home", action="store_true",
                        help="keep the user's home (opt-in live tests that read this Mac's own state)")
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
    notice = opt_in_notice(os.environ, args.real_home)
    if notice:
        print(notice)
    homes = Homes(args.real_home)

    def stopped(signum, _frame):
        homes.remove_all()
        sys.exit(128 + signum)

    for signum in (signal.SIGTERM, signal.SIGHUP, signal.SIGINT):
        signal.signal(signum, stopped)
    try:
        return run_all(args, only, skip, bundle, binary, xctest, helpers, env, homes)
    finally:
        homes.remove_all()


def run_all(args, only: list, skip: list, bundle: str, binary: str, xctest: str, helpers: str, env: dict,
            homes: "Homes") -> int:
    listing_env, listing_home = homes.env(env)
    try:
        classes = list_classes(helpers, bundle, listing_env)
    finally:
        homes.done(listing_home)
    missing = sorted(set(only) - {name.split(".")[0] for name in classes})
    if missing:
        print(f"::error::no XCTest class in {', '.join(missing)}: a renamed or removed test target?")
        return 1
    order = select(classes, only, skip)
    batches = batch(order, classes, max_classes=args.batch_max_classes, max_tests=args.batch_max_tests)
    listed_xctest = sum(classes[name] for name in order)
    listing_env, listing_home = homes.env(env)
    try:
        listed_swift_testing = sum(chosen(test, only, skip) for test in list_swift_testing(helpers, binary, listing_env))
    finally:
        homes.done(listing_home)

    lock = threading.Lock()
    failed, took, ran, skipped = [], {}, {}, [0]
    records, failure_outputs = [], {}

    def run(item) -> None:
        if item == SWIFT_TESTING:
            label = SWIFT_TESTING
            command = [os.path.join(helpers, "swiftpm-testing-helper"), "--test-bundle-path", binary,
                       "--testing-library", "swift-testing", *swift_testing_filter(only, skip)]
            item_env = env
            expected = listed_swift_testing
        else:
            label = item[0] if len(item) == 1 else f"{item[0].split('.')[0]} ({len(item)} classes: {item[0].split('.')[1]}…)"
            command = [xctest, "-XCTest", ",".join(item), bundle]
            item_env = dict(env, SWIFT_TESTING_ENABLED="0")
            expected = sum(classes[name] for name in item)
        started = time.monotonic()
        item_env, home = homes.env(item_env)
        try:
            code, output = run_process(command, item_env, args.timeout)
        finally:
            homes.done(home)
        if item == SWIFT_TESTING:
            passed, count, why = judge_swift_testing(code, output, expected)
            suite_skipped, suite_failures = 0, (0 if passed else 1)
        else:
            passed, count, why = judge_xctest(code, output, expected)
            counts = executed(output) or (0, 0, 0)
            suite_skipped = counts[1]
            suite_failures = counts[2] if passed else max(1, counts[2])
        elapsed = time.monotonic() - started
        with lock:
            took[label] = elapsed
            ran[label] = count
            if item != SWIFT_TESTING:
                skipped[0] += suite_skipped
            records.append({
                "label": label,
                "classes": [SWIFT_TESTING] if item == SWIFT_TESTING else list(item),
                "listed": expected,
                "ran": count,
                "skipped": suite_skipped,
                "failures": suite_failures,
                "passed": passed,
                "duration_seconds": round(elapsed, 3),
                "why": why,
            })
            if passed:
                print(f"{label} passed in {took[label]:.1f} s ({count} tests)")
            else:
                failed.append(label)
                failure_outputs[label] = output
                print(f"{output.rstrip()}\n::error::{label} failed after {took[label]:.1f} s: {why}")
            sys.stdout.flush()

    started = time.monotonic()
    work = ([SWIFT_TESTING] if listed_swift_testing > 0 else []) + list(batches)
    with concurrent.futures.ThreadPoolExecutor(max_workers=max(1, args.jobs)) as pool:
        list(pool.map(run, work))
    wall_seconds = time.monotonic() - started
    process_seconds = sum(took.values())
    slowest = sorted(took.items(), key=lambda item: -item[1])[:10]
    ran_xctest = sum(count for item, count in ran.items() if item != SWIFT_TESTING)
    ran_swift_testing = ran.get(SWIFT_TESTING, 0)
    print(f"{len(order)} classes in {len(batches)} processes, {args.jobs} at a time: {wall_seconds:.1f} s, "
          f"{process_seconds:.1f} s in processes")
    print(f"XCTest: {listed_xctest} listed, {ran_xctest} ran ({skipped[0]} skipped); "
          f"Swift Testing: {listed_swift_testing} listed, {ran_swift_testing} ran")
    print("slowest: " + ", ".join(f"{name} {seconds:.1f} s" for name, seconds in slowest))
    mismatch = (ran_xctest, ran_swift_testing) != (listed_xctest, listed_swift_testing)
    if args.junit_xml:
        write_junit_xml(args.junit_xml, records, failure_outputs)
    if args.failure_logs_dir:
        write_failure_logs(args.failure_logs_dir, failure_outputs)
    if args.summary_json:
        write_summary_json(args.summary_json, {
            "only": only,
            "skip": skip,
            "jobs": args.jobs,
            "classes": len(order),
            "processes": len(batches),
            "wall_seconds": round(wall_seconds, 3),
            "process_seconds": round(process_seconds, 3),
            "listed_xctest": listed_xctest,
            "ran_xctest": ran_xctest,
            "skipped_xctest": skipped[0],
            "listed_swift_testing": listed_swift_testing,
            "ran_swift_testing": ran_swift_testing,
            "count_mismatch": mismatch,
            "failed": sorted(failed),
            "passed": (not mismatch) and (not failed),
            "suites": sorted(records, key=lambda r: -r["duration_seconds"]),
        })
    if mismatch:
        print("::error::the tests that ran are not the tests listed")
        return 1
    if failed:
        print(f"::error::failed: {' '.join(failed)}")
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
