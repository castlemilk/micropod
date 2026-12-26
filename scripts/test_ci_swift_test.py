import json
import os
import tempfile
import time
import unittest
import xml.etree.ElementTree as ET

import ci_swift_test as runner

CLASSES = {"ATests.Small": 1, "ATests.Big": 9, "BTests.Mid": 5, "CTests.One": 1, "BTests.BaseCase": 0}
PASSED = "\t Executed 3 tests, with 1 test skipped and 0 failures (0 unexpected) in 0.1 (0.1) seconds\n"
FAILED = "\t Executed 3 tests, with 1 failure (0 unexpected) in 0.1 (0.1) seconds\n"
SWIFT_TESTING_PASSED = "\x1b[92m✔\x1b[0m Test run with 38 tests in 3 suites passed after 0.2 seconds.\n"


class SelectionTest(unittest.TestCase):
    def test_only_and_skip_of_the_same_targets_run_every_class_once(self):
        part_1 = runner.select(CLASSES, ["ATests", "CTests"], [])
        part_2 = runner.select(CLASSES, [], ["ATests", "CTests"])
        self.assertEqual(sorted(part_1 + part_2), sorted(name for name, count in CLASSES.items() if count))
        self.assertEqual(set(part_1) & set(part_2), set())

    def test_largest_class_first_and_a_class_listing_no_test_is_not_run(self):
        self.assertEqual(runner.select(CLASSES, [], []), ["ATests.Big", "BTests.Mid", "ATests.Small", "CTests.One"])

    def test_batch_keeps_large_classes_solo_and_packs_small_same_module_classes(self):
        many = {
            "ATests.Big": 12,
            "ATests.Small1": 3,
            "ATests.Small2": 4,
            "ATests.Small3": 5,
            "BTests.Mid": 7,
            "BTests.Tiny1": 2,
            "BTests.Tiny2": 1,
        }
        order = runner.select(many, [], [])
        batches = runner.batch(order, many, max_classes=2, max_tests=10, solo_above=6)
        self.assertEqual(batches[0], ["ATests.Big"])
        self.assertEqual(batches[1], ["BTests.Mid"])
        self.assertEqual(sorted(c for group in batches for c in group), sorted(order))
        # Every batched group stays within one module and within caps.
        for group in batches:
            self.assertEqual(len({c.split(".")[0] for c in group}), 1)
            if len(group) > 1:
                self.assertLessEqual(len(group), 2)
                self.assertLessEqual(sum(many[c] for c in group), 10)
        # Pinned slow classes always stay solo and precede normal solo/batched work even if small.
        pinned = runner.batch(
            order,
            many,
            max_classes=4,
            max_tests=20,
            solo_above=18,
            solo_classes=frozenset({"ATests.Small1", "BTests.Tiny1"}),
        )
        self.assertEqual(pinned[:2], [["ATests.Small1"], ["BTests.Tiny1"]])
        self.assertEqual(sorted(c for group in pinned for c in group), sorted(order))
        # max_classes=1 disables batching.
        self.assertEqual(runner.batch(order, many, max_classes=1), [[c] for c in order])

    def test_slow_mcp_batch_starts_after_pinned_classes_without_repacking(self):
        pinned = "MicropodIntegrationTests.MicropodAPITests"
        slow = "MicropodMCPTests.CacheToolsTests"
        wire = "MicropodMCPTests.MCPWireTests"
        classes = {pinned: 2, "A.Big": 20, "A.Other": 15, wire: 7, slow: 3}
        order = runner.select(classes, [], [])
        self.assertEqual(runner.batch(order, classes), [
            [pinned], [wire, slow], ["A.Big"], ["A.Other"],
        ])
        self.assertEqual(runner.batch(order, classes, max_classes=1), [[c] for c in order])
        # A filter that excludes the slow class must retain normal priority.
        filtered = [c for c in order if c != slow]
        self.assertEqual(runner.batch(filtered, classes), [
            [pinned], ["A.Big"], ["A.Other"], [wire],
        ])

    def test_swift_testing_follows_the_same_targets(self):
        self.assertEqual(runner.swift_testing_filter(["A", "B"], []), ["--filter", r"^(A|B)\."])
        self.assertEqual(runner.swift_testing_filter([], ["A"]), ["--skip", r"^(A)\."])
        self.assertEqual(runner.swift_testing_filter([], []), [])
        listed = ["ATests.Suite/one()", "ATests.two(path:)", "BTests.three()"]
        self.assertEqual(sum(runner.chosen(test, ["ATests"], []) for test in listed), 2)
        self.assertEqual(sum(runner.chosen(test, [], ["ATests"]) for test in listed), 1)

    def test_swift_testing_listing_keeps_only_test_ids(self):
        listing = "ToyTests.Grouped/inner()\nToyTests.nulArgument(path:)\n\nwarning: something\n"
        self.assertEqual(runner.swift_testing_ids(listing), ["ToyTests.Grouped/inner()", "ToyTests.nulArgument(path:)"])


class HomeTest(unittest.TestCase):
    def test_tests_get_the_throwaway_home_foundation_follows_too(self):
        env = runner.hermetic({"HOME": "/the/real/home", "PATH": "/usr/bin"}, "/private/tmp/mphome.x")
        self.assertEqual(env["HOME"], "/private/tmp/mphome.x")
        self.assertEqual(env["CFFIXED_USER_HOME"], "/private/tmp/mphome.x")
        self.assertEqual(env["PATH"], "/usr/bin")


class HomesTest(unittest.TestCase):
    def test_each_process_gets_its_own_home_and_a_stop_removes_every_one(self):
        homes = runner.Homes(real=False)
        env_a, a = homes.env({"HOME": "/the/real/home"})
        env_b, b = homes.env({"HOME": "/the/real/home"})
        self.assertNotEqual(a, b)
        self.assertEqual((env_a["HOME"], env_a["CFFIXED_USER_HOME"]), (a, a))
        self.assertTrue(os.path.isdir(a) and os.path.isdir(b))
        homes.done(a)
        self.assertFalse(os.path.exists(a))
        homes.remove_all()
        self.assertFalse(os.path.exists(b))

    def test_real_home_keeps_the_users_and_opt_ins_say_what_they_miss(self):
        env, home = runner.Homes(real=True).env({"HOME": "/the/real/home"})
        self.assertEqual((env["HOME"], home), ("/the/real/home", None))
        self.assertIn("MICROPOD_KEYCHAIN_TESTS", runner.opt_in_notice({"MICROPOD_KEYCHAIN_TESTS": "1"}, False))
        self.assertIn("--real-home", runner.opt_in_notice({"MICROPOD_RIG_LIVE_OUT": "/x"}, False))
        self.assertEqual(runner.opt_in_notice({"MICROPOD_KEYCHAIN_TESTS": "1"}, True), "")
        self.assertEqual(runner.opt_in_notice({}, False), "")


class CountTest(unittest.TestCase):
    def test_counts_come_from_the_last_summary(self):
        output = ("\t Executed 2 tests, with 0 failures (0 unexpected) in 0.1 (0.1) seconds\n"
                  "\t Executed 7 tests, with 3 tests skipped and 1 failure (0 unexpected) in 1.0 (1.0) seconds\n")
        self.assertEqual(runner.executed(output), (7, 3, 1))
        self.assertIsNone(runner.executed("crashed"))
        self.assertEqual(runner.swift_testing_ran(SWIFT_TESTING_PASSED), 38)
        self.assertIsNone(runner.swift_testing_ran("crashed"))

    def test_a_class_passes_only_when_it_runs_every_listed_test(self):
        self.assertEqual(runner.judge_xctest(0, PASSED, 3), (True, 3, ""))

    def test_a_class_that_runs_fewer_or_more_tests_than_listed_fails(self):
        self.assertEqual(runner.judge_xctest(0, PASSED, 4), (False, 3, "ran 3 tests where 4 are listed"))
        self.assertEqual(runner.judge_xctest(0, PASSED, 2), (False, 3, "ran 3 tests where 2 are listed"))

    def test_a_class_without_a_summary_fails_whatever_its_exit_status(self):
        passed, ran, why = runner.judge_xctest(0, "Test Suite 'Selected tests' started\n", 3)
        self.assertFalse(passed)
        self.assertEqual(ran, 0)
        self.assertIn("without an 'Executed N tests' summary", why)

    def test_exit_0_having_run_no_test_fails(self):
        output = "\t Executed 0 tests, with 0 failures (0 unexpected) in 0.0 (0.0) seconds\n"
        self.assertEqual(runner.judge_xctest(0, output, 0), (False, 0, "exit 0 having run no test"))

    def test_a_failing_class_fails(self):
        self.assertEqual(runner.judge_xctest(1, FAILED, 3), (False, 3, "exit 1"))

    def test_swift_testing_matching_no_test_passes_only_where_none_are_listed(self):
        self.assertEqual(runner.judge_swift_testing(runner.NO_TESTS, "", 0), (True, 0, ""))
        self.assertEqual(runner.judge_swift_testing(runner.NO_TESTS, "", 38),
                         (False, 0, "matched no test where 38 are listed"))

    def test_swift_testing_must_run_every_listed_test(self):
        self.assertEqual(runner.judge_swift_testing(0, SWIFT_TESTING_PASSED, 38), (True, 38, ""))
        self.assertEqual(runner.judge_swift_testing(0, SWIFT_TESTING_PASSED, 40),
                         (False, 38, "ran 38 tests where 40 are listed"))
        self.assertEqual(runner.judge_swift_testing(0, "", 38), (False, 0, "exit 0 without a 'Test run with N tests' summary"))
        self.assertEqual(runner.judge_swift_testing(0, SWIFT_TESTING_PASSED, 0),
                         (False, 38, "ran 38 tests where none are listed"))
        self.assertEqual(runner.judge_swift_testing(1, SWIFT_TESTING_PASSED, 38), (False, 38, "exit 1"))


class TimeoutTest(unittest.TestCase):
    def test_a_timeout_kills_the_process_and_its_children(self):
        started = time.monotonic()
        # The backgrounded sleep holds the output pipe: killing only the shell would leave it open for 30 s.
        code, output = runner.run_process(["/bin/sh", "-c", "sleep 30 & echo started; wait"], dict(os.environ), 1)
        self.assertLess(time.monotonic() - started, 10)
        self.assertEqual(code, -9)
        self.assertIn("started", output)
        self.assertIn("killed with its process group after 1 s", output)


class ReportTest(unittest.TestCase):
    def test_junit_xml_reconciles_counts_strips_control_chars_and_records_failures(self):
        records = [
            {
                "label": "ATests.Pass",
                "classes": ["ATests.Pass"],
                "listed": 3,
                "ran": 3,
                "skipped": 1,
                "failures": 0,
                "passed": True,
                "duration_seconds": 0.42,
                "why": "",
            },
            {
                "label": "BTests.Fail",
                "classes": ["BTests.Fail"],
                "listed": 2,
                "ran": 2,
                "skipped": 0,
                "failures": 1,
                "passed": False,
                "duration_seconds": 1.25,
                "why": "exit 1",
            },
        ]
        failure_outputs = {"BTests.Fail": "\x1b[31mboom\x00\x07\x1b[0m\nassertion failed\n"}
        with tempfile.TemporaryDirectory() as tmp:
            junit_path = os.path.join(tmp, "out", "junit.xml")
            summary_path = os.path.join(tmp, "out", "summary.json")
            logs_dir = os.path.join(tmp, "out", "failures")
            runner.write_junit_xml(junit_path, records, failure_outputs)
            runner.write_summary_json(summary_path, {"passed": False, "suites": records})
            written = runner.write_failure_logs(logs_dir, {"BTests.Fail": "x" * 512}, max_bytes=128)

            root = ET.parse(junit_path).getroot()
            self.assertEqual(root.attrib["tests"], "5")
            self.assertEqual(root.attrib["failures"], "1")
            self.assertEqual(root.attrib["skipped"], "1")
            suites = {suite.attrib["name"]: suite for suite in root.findall("testsuite")}
            self.assertEqual(sorted(suites), ["ATests.Pass", "BTests.Fail"])
            failure = suites["BTests.Fail"].find("./testcase/failure")
            self.assertIsNotNone(failure)
            self.assertEqual(failure.attrib["message"], "exit 1")
            self.assertIn("boom", failure.text)
            self.assertNotIn("\x00", failure.text)
            self.assertNotIn("\x1b", failure.text)

            with open(summary_path, encoding="utf-8") as handle:
                loaded = json.load(handle)
            self.assertEqual(loaded["passed"], False)
            self.assertEqual(len(loaded["suites"]), 2)

            self.assertEqual(len(written), 1)
            with open(written[0], encoding="utf-8") as handle:
                log_text = handle.read()
            self.assertIn("[truncated to last 128 bytes]", log_text)
            self.assertLessEqual(len(log_text.encode("utf-8")), 200)


if __name__ == "__main__":
    unittest.main()
