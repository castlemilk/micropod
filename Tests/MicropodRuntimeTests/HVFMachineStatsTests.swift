import Foundation
import MicropodCore
import XCTest

@testable import MicropodRuntime

/// The guest engine's stats answers decode into the typed messages as they
/// are: null is an unset value, or NaN in a series; fields this build does
/// not know are skipped; another schema version is refused.
final class HVFMachineStatsTests: XCTestCase {
    /// GET /micropod/stats/containers?since=40s&step=10s&fields=cpu_cores,mem_working_set_bytes,
    /// as guest/runner/stats_routes_linux.go writes it (trimmed to one running
    /// and one removed container), plus a field and a key from a later engine.
    static let guestList = #"""
        {"schema":"micropod.stats.v1","sampled_unix_ms":1796037375005,"interval_seconds":5,"containers":[
        {"id":"7eecc8317e8d413285efa9fc186e9c9e8e8a4ebf7b01ca51b2db53358499353c","name":"burn","image":"alpine:3.20",
         "image_id":"sha256:ab3fe4defd2911ab3fe4defd2911ab3fe4defd2911ab3fe4defd2911ab3fe4","family":"verify-cpu","owner_id":"",
         "trust":"untrusted","cache_scope":"default","labels":{"io.micropod.family":"verify-cpu","cuttle.owner":"agent-1"},
         "limits":{"cpus":3,"memory_bytes":8397287424,"pids":65536},"state":"running","created_unix_ms":1796037140000,
         "started_unix_ms":1796037140500,"finished_unix_ms":0,"exit_code":0,"oom_killed":false,"restarts":0,
         "latest":{"t_unix_ms":1796037375005,"cpu_cores":2.001,"cpu_throttled_cores":0,"mem_bytes":1048576,
          "mem_working_set_bytes":1048576,"mem_pressure_some_pct":0,"mem_pressure_full_pct":0,"cpu_pressure_some_pct":0.4,
          "io_pressure_some_pct":0,"io_read_bps":null,"io_write_bps":null,"pids":3,"rootfs_bytes":8192,"volumes_bytes":0,
          "mem_peak_bytes":1310720,"mem_max_bytes":null,"oom_kills":0,"disk_unix_ms":1796037357762,"gpu_cores":0.5},
         "series":{"start_unix_ms":1796037340000,"step_ms":10000,"count":4,"cpu_cores":[null,1.998,2.002,2.001],
          "mem_working_set_bytes":[null,1048576,1048576,1048576]}},
        {"id":"a9516a5520c67d33237dfb3178038c3451661cccd70e5eb1aaeaa442c680a287","name":"exiter","image":"alpine:3.20",
         "image_id":"","family":"verify-exit","owner_id":"cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
         "trust":"","cache_scope":"","limits":{"cpus":0,"memory_bytes":8397287424,"pids":65536},"state":"removed",
         "created_unix_ms":1796037300000,"started_unix_ms":1796037300400,"finished_unix_ms":1796037315400,"exit_code":3,
         "oom_killed":false,"restarts":0,"latest":null,
         "series":{"start_unix_ms":1796037340000,"step_ms":10000,"count":4,"cpu_cores":[null,null,null,null],
          "mem_working_set_bytes":[null,null,null,null]}}],
        "families":[{"name":"verify-cpu","containers":1,"running":1,"latest":{"t_unix_ms":1796037375005,"cpu_cores":2.001,
         "mem_bytes":1048576},"series":{"start_unix_ms":1796037340000,"step_ms":10000,"count":4,"cpu_cores":[null,1.998,2.002,2.001]}},
         {"name":"verify-exit","containers":1,"running":0,"latest":null}],
        "machine":{"cpus":6,"memory_bytes":8397287424,"os_disk_total_bytes":33818648576,"cache_disk_total_bytes":0,
         "latest":{"t_unix_ms":1796037375005,"cpu_cores":2.054,"mem_used_bytes":728530944,"mem_available_bytes":7668756480,
          "os_disk_free_bytes":22471716864,"cache_disk_free_bytes":null,"containers_running":3,"os_disk_write_bps":15104994,
          "load1":2.12},
         "series":{"start_unix_ms":1796037340000,"step_ms":10000,"count":4,"cpu_cores":[2.1,2.05,null,2.054]}},
        "sampler":{"interval_seconds":5,"disk_interval_seconds":60,"retain_exited_seconds":1800,"max_memory_bytes":33554432,
         "memory_bytes":73394,"series":5,"points":679,"passes":560,"containers_sampled":3,"last_pass_unix_ms":1796037375005,
         "last_pass_ms":0.182,"last_pass_cpu_ms":0.05,"cpu_seconds_total":0.12,"disk_passes":6,"last_disk_pass_ms":1.38,
         "disk_cpu_seconds_total":0.046,"evicted_points":0},
        "alerts":[{"from":"a later engine"}]}
        """#

    func testTheEngineListDecodesAsItIs() throws {
        let list = try HVFMachineClient.decodeEngineStats(
            Data(Self.guestList.utf8), as: Micropod_V1_EngineContainerStatsList.self)
        XCTAssertEqual(list.schema, "micropod.stats.v1")
        XCTAssertEqual(list.sampledUnixMs, 1_796_037_375_005)
        XCTAssertEqual(list.intervalSeconds, 5)
        XCTAssertEqual(list.containers.map(\.name), ["burn", "exiter"])

        let burn = list.containers[0]
        XCTAssertEqual(burn.family, "verify-cpu")
        XCTAssertEqual(burn.trust, "untrusted")
        XCTAssertEqual(burn.labels["cuttle.owner"], "agent-1")
        XCTAssertEqual(burn.limits.cpus, 3)
        XCTAssertEqual(burn.limits.memoryBytes, 8_397_287_424)
        XCTAssertEqual(burn.startedUnixMs, 1_796_037_140_500)
        XCTAssertTrue(burn.hasLatest)
        XCTAssertEqual(burn.latest.cpuCores, 2.001)
        XCTAssertTrue(burn.latest.hasCpuThrottledCores, "0 is a value")
        XCTAssertEqual(burn.latest.cpuThrottledCores, 0)
        XCTAssertFalse(burn.latest.hasIoReadBps, "null is unset: the guest's cgroups have no io controller")
        XCTAssertFalse(burn.latest.hasMemMaxBytes, "no memory.max limit")
        XCTAssertEqual(burn.latest.memPeakBytes, 1_310_720)
        XCTAssertEqual(burn.latest.diskUnixMs, 1_796_037_357_762, "a Unix time stays exact")
        XCTAssertEqual(burn.latest.rootfsBytes, 8192)
        XCTAssertEqual(burn.series.count, 4)
        XCTAssertEqual(burn.series.stepMs, 10_000)
        XCTAssertEqual(burn.series.cpuCores.count, 4)
        XCTAssertTrue(burn.series.cpuCores[0].isNaN, "a bucket with no sample")
        XCTAssertEqual(Array(burn.series.cpuCores.dropFirst()), [1.998, 2.002, 2.001])
        XCTAssertTrue(burn.series.ioWriteBps.isEmpty, "a column the call did not ask for")

        let exiter = list.containers[1]
        XCTAssertEqual(exiter.state, "removed")
        XCTAssertEqual(exiter.exitCode, 3)
        XCTAssertEqual(exiter.ownerID.count, 64)
        XCTAssertFalse(exiter.hasLatest)
        XCTAssertTrue(exiter.series.cpuCores.allSatisfy(\.isNaN))

        XCTAssertEqual(list.families.map(\.name), ["verify-cpu", "verify-exit"])
        XCTAssertEqual(list.families[0].latest.cpuCores, 2.001)
        XCTAssertFalse(list.families[1].hasLatest)
        XCTAssertEqual(list.machine.cpus, 6)
        XCTAssertFalse(list.machine.latest.hasCacheDiskFreeBytes, "no cache disk")
        XCTAssertEqual(list.machine.latest.osDiskWriteBps, 15_104_994)
        XCTAssertEqual(list.machine.latest.containersRunning, 3)
        XCTAssertTrue(list.machine.series.cpuCores[2].isNaN)
        XCTAssertEqual(list.sampler.passes, 560)
        XCTAssertEqual(list.sampler.lastPassMs, 0.182)
        XCTAssertEqual(list.sampler.maxMemoryBytes, 32 << 20)
    }

    func testTheOtherAnswersDecode() throws {
        let one = try HVFMachineClient.decodeEngineStats(
            Data(
                #"{"schema":"micropod.stats.v1","sampled_unix_ms":5,"interval_seconds":2,"container":{"id":"abc","name":"x","state":"exited","oom_killed":true,"exit_code":137,"latest":null}}"#
                    .utf8), as: Micropod_V1_EngineContainerStatsReply.self)
        XCTAssertEqual(one.container.exitCode, 137)
        XCTAssertTrue(one.container.oomKilled)
        XCTAssertEqual(one.intervalSeconds, 2)
        let machine = try HVFMachineClient.decodeEngineStats(
            Data(
                #"{"schema":"micropod.stats.v1","sampled_unix_ms":5,"interval_seconds":5,"machine":{"cpus":16,"latest":{"t_unix_ms":5,"cpu_cores":null,"load1":1.5}},"sampler":{"passes":3}}"#
                    .utf8), as: Micropod_V1_EngineMachineStatsReply.self)
        XCTAssertFalse(machine.machine.latest.hasCpuCores, "the first sample has no rate")
        XCTAssertEqual(machine.machine.latest.load1, 1.5)
        XCTAssertEqual(machine.sampler.passes, 3)
        let families = try HVFMachineClient.decodeEngineStats(
            Data(#"{"schema":"micropod.stats.v1","families":[{"name":"","containers":2,"running":1}]}"#.utf8),
            as: Micropod_V1_EngineFamilyStatsList.self)
        XCTAssertEqual(families.families.first?.containers, 2)
    }

    /// The memory-pressure rule's reads and state, as the engine writes them
    /// (guest/runner/stats_routes_linux.go): avg10 shares (null before a
    /// read), memory.events counts since the sample before (null in the first
    /// sample), a container's pressure_guard (null when the rule never read
    /// it) and the machine's.
    func testTheMemoryPressureRuleFieldsDecode() throws {
        let body = #"""
            {"schema":"micropod.stats.v1","sampled_unix_ms":1796037375005,"interval_seconds":5,"containers":[
            {"id":"aaaa","name":"thrasher","state":"running","limits":{"cpus":0,"memory_bytes":536870912,"pids":0},
             "latest":{"t_unix_ms":1796037375005,"mem_bytes":536870912,"mem_pressure_some_avg10":95.5,
              "mem_pressure_full_avg10":92.1,"mem_events_max":1200,"mem_events_oom":0,"mem_events_oom_kill":null},
             "series":{"start_unix_ms":1796037360000,"step_ms":5000,"count":3,"mem_pressure_full_avg10":[null,88.2,92.1],
              "mem_events_max":[null,600,1200]},
             "pressure_guard":{"state":"would_kill","hot_since_unix_ms":1796037300000,"hot_seconds":75.5,
              "peak_full_avg10":94.3,"reason":"killed: sustained memory pressure at its 512 MiB limit (…)",
              "updated_unix_ms":1796037374001}},
            {"id":"bbbb","name":"never-read","state":"created","latest":null,"pressure_guard":null}],
            "families":[],
            "machine":{"cpus":4,"memory_bytes":8589934592,"latest":null,
             "pressure_guard":{"action":"report","full_avg10":50,"seconds":60,"watched":3,"hot":1,"kills_total":0,
              "kill_failures_total":0,"reports_total":2,"runs_total":5,"eased_total":2}}}
            """#
        let list = try HVFMachineClient.decodeEngineStats(
            Data(body.utf8), as: Micropod_V1_EngineContainerStatsList.self)
        let thrasher = list.containers[0]
        XCTAssertEqual(thrasher.latest.memPressureSomeAvg10, 95.5)
        XCTAssertEqual(thrasher.latest.memPressureFullAvg10, 92.1)
        XCTAssertEqual(thrasher.latest.memEventsMax, 1200)
        XCTAssertTrue(thrasher.latest.hasMemEventsOom, "0 is a count")
        XCTAssertFalse(thrasher.latest.hasMemEventsOomKill, "null: the first sample of a start")
        XCTAssertTrue(thrasher.series.memPressureFullAvg10[0].isNaN)
        XCTAssertEqual(Array(thrasher.series.memEventsMax.dropFirst()), [600, 1200])
        XCTAssertTrue(thrasher.hasPressureGuard)
        XCTAssertEqual(thrasher.pressureGuard.state, "would_kill")
        XCTAssertEqual(thrasher.pressureGuard.hotSinceUnixMs, 1_796_037_300_000)
        XCTAssertEqual(thrasher.pressureGuard.hotSeconds, 75.5)
        XCTAssertEqual(thrasher.pressureGuard.peakFullAvg10, 94.3)
        XCTAssertTrue(thrasher.pressureGuard.reason.hasPrefix("killed: sustained memory pressure"))
        XCTAssertEqual(thrasher.pressureGuard.updatedUnixMs, 1_796_037_374_001)
        XCTAssertFalse(list.containers[1].hasPressureGuard, "null: the rule never read it")
        let rule = list.machine.pressureGuard
        XCTAssertTrue(list.machine.hasPressureGuard)
        XCTAssertEqual(rule.action, "report")
        XCTAssertEqual(rule.fullAvg10, 50)
        XCTAssertEqual(rule.seconds, 60)
        XCTAssertEqual(rule.watched, 3)
        XCTAssertEqual(rule.hot, 1)
        XCTAssertEqual(rule.reportsTotal, 2)
        XCTAssertEqual(rule.runsTotal, 5)
        XCTAssertEqual(rule.easedTotal, 2)
        // An older engine's answer has none of them: unset, not zero.
        let older = try HVFMachineClient.decodeEngineStats(
            Data(Self.guestList.utf8), as: Micropod_V1_EngineContainerStatsList.self)
        XCTAssertFalse(older.containers[0].latest.hasMemPressureFullAvg10)
        XCTAssertFalse(older.containers[0].hasPressureGuard)
        XCTAssertFalse(older.machine.hasPressureGuard)
    }

    func testAnotherSchemaIsRefusedNotMisread() {
        XCTAssertThrowsError(
            try HVFMachineClient.decodeEngineStats(
                Data(#"{"schema":"micropod.stats.v2","containers":[]}"#.utf8),
                as: Micropod_V1_EngineContainerStatsList.self)
        ) { error in
            XCTAssertEqual((error as? HVFMachineClient.StatsUnavailable)?.code, .unavailable)
            XCTAssertTrue("\(error)".contains("micropod.stats.v2"), "\(error)")
        }
    }

    func testQueryFromTheRoutesSpelling() throws {
        let query = try Micropod_V1_EngineStatsQuery.parse([
            "since": "10m", "step": "30", "after": "1796037375005", "fields": "cpu_cores, mem_bytes",
            "machine_fields": "cpu_cores", "state": "running", "family": "run-1", "labels": "all",
        ])
        XCTAssertEqual(query.sinceSeconds, 600)
        XCTAssertEqual(query.stepSeconds, 30)
        XCTAssertEqual(query.afterUnixMs, 1_796_037_375_005)
        XCTAssertEqual(query.fields, ["cpu_cores", "mem_bytes"])
        XCTAssertEqual(query.machineFields, ["cpu_cores"])
        XCTAssertEqual(query.state, "running")
        XCTAssertEqual(query.family, "run-1")
        XCTAssertEqual(query.labels, "all")
        XCTAssertEqual(
            HVFMachineClient.engineStatsParameters(query),
            [
                "since": "600", "step": "30", "after": "1796037375005", "fields": "cpu_cores,mem_bytes",
                "machine_fields": "cpu_cores", "state": "running", "family": "run-1", "labels": "all",
            ])
        XCTAssertEqual(HVFMachineClient.engineStatsParameters(.init()), [:], "nothing asked, nothing sent")
        XCTAssertEqual(try Micropod_V1_EngineStatsQuery.parse(["since": "1.5h"]).sinceSeconds, 5400)
        XCTAssertEqual(try Micropod_V1_EngineStatsQuery.parse(["step": "1d"]).stepSeconds, 86_400)
        for bad in [
            ["since": "2d"], ["since": "0"], ["since": "soon"], ["step": "-5s"], ["after": "x"], ["state": "dead"],
        ] {
            XCTAssertThrowsError(try Micropod_V1_EngineStatsQuery.parse(bad), "\(bad)")
        }
    }

    func testContainerKeys() {
        for good in ["burn", "7eecc8317e8d", "job-a_1.postgres"] {
            XCTAssertTrue(HVFMachineClient.validContainerKey(good), good)
        }
        for bad in ["", "../machine", "a/b", "-x", "a?b", String(repeating: "a", count: 256)] {
            XCTAssertFalse(HVFMachineClient.validContainerKey(bad), bad)
        }
    }
}
