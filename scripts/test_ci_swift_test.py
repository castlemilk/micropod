import unittest

import ci_swift_test as runner

CLASSES = {"ATests.Small": 1, "ATests.Big": 9, "BTests.Mid": 5, "CTests.One": 1}


class SelectionTest(unittest.TestCase):
    def test_only_and_skip_of_the_same_targets_run_every_class_once(self):
        part_1 = runner.select(CLASSES, ["ATests", "CTests"], [])
        part_2 = runner.select(CLASSES, [], ["ATests", "CTests"])
        self.assertEqual(sorted(part_1 + part_2), sorted(CLASSES))
        self.assertEqual(set(part_1) & set(part_2), set())

    def test_largest_class_first(self):
        self.assertEqual(runner.select(CLASSES, [], []), ["ATests.Big", "BTests.Mid", "ATests.Small", "CTests.One"])

    def test_swift_testing_follows_the_same_targets(self):
        self.assertEqual(runner.swift_testing_filter(["A", "B"], []), ["--filter", r"^(A|B)\."])
        self.assertEqual(runner.swift_testing_filter([], ["A"]), ["--skip", r"^(A)\."])
        self.assertEqual(runner.swift_testing_filter([], []), [])

    def test_counts_come_from_the_last_summary(self):
        output = ("\t Executed 2 tests, with 0 failures (0 unexpected) in 0.1 (0.1) seconds\n"
                  "\t Executed 7 tests, with 3 tests skipped and 1 failure (0 unexpected) in 1.0 (1.0) seconds\n")
        self.assertEqual(runner.executed(output), (7, 3, 1))
        self.assertEqual(runner.executed("crashed"), (0, 0, 0))


if __name__ == "__main__":
    unittest.main()
