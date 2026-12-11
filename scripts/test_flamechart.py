#!/usr/bin/env python3
"""Unit tests for scripts/flamechart.py."""

import unittest
from pathlib import Path
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent))
import flamechart as fc


SAMPLE_FIXTURE = """\
Sampling process 1234 for 1 seconds with 1 millisecond of run time between samples
Call graph:
    100 Thread_1111: vmm-net-tx-0
      100 thread_start  (in libsystem_pthread.dylib) + 8  [0x1900]
        90 vmm_net::egress::run_egress_tx_loop::h1234567890abcdef  (in micropod-vmm) + 120  [0x1004]
        + 60 libc::writev  (in libsystem_kernel.dylib) + 8  [0x1902]
        + 25 vmm_net::egress::handle_tx_chain::habcdef1234567890  (in micropod-vmm) + 44  [0x1008]
        10 __psynch_cvwait  (in libsystem_kernel.dylib) + 8  [0x1904]

Total number in stack (recursive counted multiple, when >=5):
"""

PPROF_RAW_FIXTURE = """\
PeriodType: cpu nanoseconds
Samples:
samples/count cpu/nanoseconds
      3   30000000: 1 2
      2   20000000: 3 2

Locations
     1: 0x100 M=1 main.evictPartialGoBuild /src/caches.go:10 s=0
     2: 0x200 M=1 main.pruneCaches /src/caches.go:2 s=0
     3: 0x300 M=1 syscall.Syscall6 /usr/go/syscall.go:1 s=0
"""


class FlamechartTests(unittest.TestCase):
    def test_parse_macos_sample_inclusive_to_self(self):
        folded = fc.parse_macos_sample(SAMPLE_FIXTURE)
        self.assertEqual(sum(folded.values()), 100)
        self.assertEqual(
            folded["thread:vmm-net-tx-0;thread_start;vmm_net::egress::run_egress_tx_loop;libc::writev"],
            60,
        )
        self.assertEqual(
            folded["thread:vmm-net-tx-0;thread_start;vmm_net::egress::run_egress_tx_loop;vmm_net::egress::handle_tx_chain"],
            25,
        )
        # Self time on run_egress_tx_loop = 90 - (60 + 25) = 5
        self.assertEqual(
            folded["thread:vmm-net-tx-0;thread_start;vmm_net::egress::run_egress_tx_loop"],
            5,
        )
        # drop_idle removes __psynch_cvwait (10)
        active = fc.parse_macos_sample(SAMPLE_FIXTURE, drop_idle=True)
        self.assertEqual(sum(active.values()), 90)

    def test_parse_go_pprof_raw_and_tree_and_diff(self):
        folded = fc.parse_go_pprof_raw(PPROF_RAW_FIXTURE)
        self.assertEqual(folded["main.pruneCaches;main.evictPartialGoBuild"], 30000000)
        self.assertEqual(folded["main.pruneCaches;syscall.Syscall6"], 20000000)
        tree = fc.build_flame_tree(folded, root_name="runner")
        self.assertEqual(tree["value"], 50000000)
        self.assertEqual(tree["children"][0]["name"], "main.pruneCaches")

        after = {"main.pruneCaches;main.evictPartialGoBuild": 10000000, "main.pruneCaches;syscall.Syscall6": 5000000}
        diff = fc.diff_folded(folded, after)
        self.assertEqual(diff["delta_total_pct"], -70.0)
        self.assertEqual(diff["top_deltas"][0]["frame"], "main.evictPartialGoBuild")

    def test_render_html_contains_root_data(self):
        folded = fc.parse_macos_sample(SAMPLE_FIXTURE, drop_idle=True)
        tree = fc.build_flame_tree(folded, root_name="vmm")
        doc = fc.render_html_flamechart(tree, "Test VMM")
        self.assertIn("vmm_net::egress::run_egress_tx_loop", doc)
        self.assertIn("<!DOCTYPE html>", doc)


if __name__ == "__main__":
    unittest.main()
