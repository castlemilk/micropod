"""Check Testcontainers wave timing and cleanup polling without a Docker socket."""

import unittest
from unittest.mock import AsyncMock, Mock, call, patch

import bench_testcontainers_services as bench


class CleanupTimingTest(unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self):
        self.probe = Mock()
        self.report = {}
        self.ids = [f"service-{i}" for i in range(8)] + ["ryuk"]
        self.clock = Mock()
        self.sleep = AsyncMock()

    async def measure(self, codes, times):
        self.probe.request.side_effect = [(code, None) for code in codes]
        self.clock.monotonic_ns.side_effect = times
        with patch.object(bench, "time", self.clock), patch.object(bench, "asyncio", sleep=self.sleep):
            await bench.verify_cleanup(self.probe, self.ids, self.report, start=1_000_000_000,
                                       ready=2_000_000_000, checked=2_050_000_000, released=2_075_000_000)

    async def test_waits_for_reaper_and_separates_verification_and_exit(self):
        await self.measure([404] * 8 + [200] + [404] * 9, [12_075_000_000, 12_175_000_000])
        self.assertEqual(self.probe.request.call_args_list,
                         [call("GET", f"/containers/{i}/json") for i in self.ids] * 2)
        self.sleep.assert_awaited_once_with(0.1)
        self.assertEqual(self.report, {
            "last_ready_to_checked_ms": 50,
            "checked_to_clients_exited_ms": 25,
            "cleanup_polls": 2,
            "clients_exited_to_verified_cleanup_ms": 10100,
            "to_verified_cleanup_ms": 11175,
            "automatic_removal_status": [404] * 9,
        })

    async def test_lingering_service_at_deadline_is_a_failure(self):
        with self.assertRaisesRegex(RuntimeError, "left a service"):
            await self.measure([200] + [404] * 8, [30_075_000_000])
        self.sleep.assert_not_awaited()
        self.assertNotIn("to_verified_cleanup_ms", self.report)
        self.assertNotIn("automatic_removal_status", self.report)

    async def test_probe_error_never_counts_as_removal(self):
        with self.assertRaisesRegex(RuntimeError, "Unexpected cleanup response"):
            await self.measure([404] * 8 + [500], [])
        self.assertNotIn("clients_exited_to_verified_cleanup_ms", self.report)
        self.assertNotIn("to_verified_cleanup_ms", self.report)
