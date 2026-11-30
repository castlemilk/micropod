import Foundation
import MicropodCore
import MicropodRuntime
import SwiftProtobuf
import XCTest

@testable import MicropodApp

/// The resource views' model: the engine's stats answer decoded, merged
/// into the 10-minute grid, grouped, sorted and formatted.
@MainActor
final class RigResourceStatsTests: XCTestCase {
    // MARK: Decoding

    func testDecodesTheEngineAnswerWithNullsAndTheRuleState() throws {
        let list = try RigFixture.engineStats()
        XCTAssertEqual(list.schema, "micropod.stats.v1")
        XCTAssertEqual(list.containers.count, 7)
        let hot = try XCTUnwrap(list.containers.first { $0.name == "cf-attempt-gha9b0d41c2e" })
        XCTAssertEqual(hot.pressureGuard.state, "hot")
        XCTAssertEqual(hot.pressureGuard.hotSeconds, 34)
        XCTAssertTrue(hot.latest.hasMemPressureFullAvg10)
        XCTAssertEqual(hot.latest.memEventsMax, 412)
        XCTAssertEqual(hot.series.count, 41)
        XCTAssertEqual(hot.series.memPressureFullAvg10.count, 41)
        let web = try XCTUnwrap(list.containers.first { $0.name == "demo-web-1" })
        XCTAssertFalse(web.latest.hasMemMaxBytes, "null: no limit")
        let step = try XCTUnwrap(list.containers.first { $0.name == "cf-run-4242-migrate" })
        XCTAssertTrue(step.series.cpuCores.first?.isNaN == true, "a null bucket is NaN")
        XCTAssertEqual(list.machine.pressureGuard.action, "kill")
        XCTAssertEqual(list.machine.pressureGuard.hot, 1)
        XCTAssertEqual(list.sampler.retainExitedSeconds, 1800)
    }

    func testAnswerOfAnotherSchemaIsRefused() {
        let body = Data(#"{"schema":"micropod.stats.v2","containers":[]}"#.utf8)
        XCTAssertThrowsError(
            try HVFMachineClient.decodeEngineStats(body, as: Micropod_V1_EngineContainerStatsList.self))
    }

    func testStatusesMapToWhyThereIsNoAnswer() {
        XCTAssertEqual(
            RigEngineStatsError.from(status: 501, message: "operation is unavailable on the Micropod native engine"),
            .unsupported("HTTP 501: operation is unavailable on the Micropod native engine"))
        XCTAssertTrue(
            RigEngineStatsError.from(
                status: 400,
                message: "fields: unknown field \"mem_pressure_full_avg10\" (known: cpu_cores, …)"
            ).isUnknownField)
        XCTAssertFalse(
            RigEngineStatsError.from(status: 409, message: "ambiguous container ID prefix: ab").isUnknownField)
        XCTAssertEqual(RigEngineStatsError.from(status: 503, message: "off"), .off("off"))
        XCTAssertEqual(
            RigEngineStatsError.from(status: 404, message: "no stats for container: x"),
            .notFound("no stats for container: x"))
        XCTAssertEqual(
            RigEngineStatsError.from(status: 404, message: "page not found"), .unsupported("HTTP 404: page not found"))
    }

    func testListQueryIsTheContractsOneRequestForAUI() {
        let first = RigResourceQuery.parameters(RigResourceQuery.list(legacy: false, after: nil))
        XCTAssertEqual(first["since"], "600")
        XCTAssertEqual(first["step"], "15")
        XCTAssertNil(first["after"])
        XCTAssertEqual(first["fields"]?.split(separator: ",").contains("mem_pressure_full_avg10"), true)
        XCTAssertEqual(first["machine_fields"]?.contains("os_disk_write_bps"), true)
        let polled = RigResourceQuery.parameters(RigResourceQuery.list(legacy: true, after: 1_796_038_695_000))
        XCTAssertEqual(polled["after"], "1796038695000")
        XCTAssertEqual(polled["fields"]?.contains("avg10"), false, "an older engine is asked for what it knows")
        XCTAssertEqual(RigResourceWindow.day.query().stepSeconds, 300)
        XCTAssertLessThanOrEqual(RigResourceWindow.day.seconds / RigResourceWindow.day.stepSeconds, 720)
    }

    // MARK: Merge

    private func answer(start: Int64, count: Int, containers: [(String, [Double])])
        -> Micropod_V1_EngineContainerStatsList
    {
        .with { list in
            list.schema = "micropod.stats.v1"
            list.sampledUnixMs = start + Int64(count - 1) * 15_000 + 1
            list.intervalSeconds = 5
            list.containers = containers.map { id, values in
                .with {
                    $0.id = id
                    $0.name = id
                    $0.state = "running"
                    $0.series = .with {
                        $0.startUnixMs = start
                        $0.stepMs = 15_000
                        $0.count = UInt32(count)
                        $0.cpuCores = values
                    }
                }
            }
            list.machine = .with {
                $0.cpus = 4
                $0.series = .with {
                    $0.startUnixMs = start
                    $0.stepMs = 15_000
                    $0.count = UInt32(count)
                    $0.cpuCores = (0..<count).map { Double($0) }
                }
            }
        }
    }

    func testPolledBucketsAreMergedOntoTheTenMinuteGrid() throws {
        let start: Int64 = 1_000_000_005_000 - 1_000_000_005_000 % 15_000
        let first = RigResourceMerge.merge(
            previous: nil,
            answer: answer(start: start, count: 41, containers: [("a", (0..<41).map(Double.init)), ("gone", [1])]),
            legacy: false)
        XCTAssertEqual(first.grid.count, 40)
        XCTAssertEqual(first.grid.stepMs, 15_000)
        XCTAssertEqual(first.grid.startMs, start + 15_000, "the oldest of 41 buckets falls off")
        let a = try XCTUnwrap(first.containers.first { $0.id == "a" })
        XCTAssertEqual(a.series.cpuCores.first, 1)
        XCTAssertEqual(a.series.cpuCores.last, 40)
        XCTAssertTrue(a.series.memBytes.isEmpty, "a column not asked for stays empty")

        // The next poll asks after the last bucket: it re-sends that one
        // (grown) and adds two; a new container arrives, one went.
        let lastBucket = first.grid.lastBucketMs
        let polled = answer(
            start: lastBucket, count: 3, containers: [("a", [40.5, 41, 42]), ("new", [7, 8, 9])])
        let second = RigResourceMerge.merge(previous: first, answer: polled, legacy: false)
        XCTAssertEqual(second.grid.count, 40)
        XCTAssertEqual(second.grid.lastBucketMs, lastBucket + 30_000)
        let merged = try XCTUnwrap(second.containers.first { $0.id == "a" })
        XCTAssertEqual(merged.series.cpuCores.count, 40)
        XCTAssertEqual(Array(merged.series.cpuCores.suffix(4)), [39, 40.5, 41, 42])
        XCTAssertEqual(merged.series.cpuCores.first, 3, "the window slides by two buckets")
        let new = try XCTUnwrap(second.containers.first { $0.id == "new" })
        XCTAssertTrue(new.series.cpuCores.prefix(37).allSatisfy(\.isNaN))
        XCTAssertEqual(Array(new.series.cpuCores.suffix(3)), [7, 8, 9])
        XCTAssertNil(second.containers.first { $0.id == "gone" }, "the answer says who is listed")
        XCTAssertEqual(second.machine?.series.cpuCores.suffix(3), [0, 1, 2])
        XCTAssertEqual(second.machine?.series.cpuCores.dropLast(3).last, 39)

        // Another step is not merged: the grid starts again.
        var other = answer(start: lastBucket, count: 3, containers: [("a", [1, 2, 3])])
        other.machine.series.stepMs = 30_000
        other.containers[0].series.stepMs = 30_000
        let third = RigResourceMerge.merge(previous: second, answer: other, legacy: false)
        let restarted = try XCTUnwrap(third.containers.first)
        XCTAssertEqual(restarted.series.cpuCores.filter(\.isFinite), [1, 2, 3])
    }

    func testAGapLongerThanTheWindowLeavesOnlyTheNewBuckets() throws {
        let start: Int64 = 1_000_000_005_000 - 1_000_000_005_000 % 15_000
        let first = RigResourceMerge.merge(
            previous: nil, answer: answer(start: start, count: 41, containers: [("a", Array(repeating: 1, count: 41))]),
            legacy: false)
        let later = answer(start: start + 3_600_000, count: 41, containers: [("a", Array(repeating: 2, count: 41))])
        let merged = RigResourceMerge.merge(previous: first, answer: later, legacy: false)
        XCTAssertEqual(merged.containers.first?.series.cpuCores.filter(\.isFinite).allSatisfy { $0 == 2 }, true)
    }

    // MARK: Rows and groups

    func testGroupsByJobWithFactsReasonsAndRetention() throws {
        let snapshot = try RigFixture.resources()
        let now = RigFixture.statsSampledAt
        let groups = RigResourceGrouping.groups(snapshot, now: now, order: RigResourceOrder())
        XCTAssertEqual(
            Set(groups.map(\.title)),
            ["cf-attempt-gha7c1e2a40b", "cf-attempt-gha9b0d41c2e", "cf-attempt-ghae55a10f7b", "compose demo"])
        let busy = try XCTUnwrap(groups.first { $0.title == "cf-attempt-gha7c1e2a40b" })
        XCTAssertEqual(busy.rows.count, 3, "the step that exited 2 minutes ago stays")
        XCTAssertEqual(busy.running, 2)
        XCTAssertEqual(busy.facts, ["acme_api", "untrusted", "run 4242"], "the attempt's, whatever is listed first")
        XCTAssertEqual(busy.rows.last?.name, "cf-run-4242-migrate", "a stopped row sorts after running ones on CPU")
        XCTAssertNil(busy.rows.last?.endReason, "a clean exit needs no reason")

        let thrash = try XCTUnwrap(groups.first { $0.title == "cf-attempt-gha9b0d41c2e" })
        let holder = try XCTUnwrap(thrash.rows.first { $0.name == "cf-attempt-gha9b0d41c2e" })
        XCTAssertEqual(holder.guardState?.state, .hot)
        XCTAssertTrue(thrash.notable)
        XCTAssertEqual(holder.memoryLimit, 2 << 30)
        XCTAssertEqual(holder.pressureFull ?? 0, 78, accuracy: 0.01)
        let build = try XCTUnwrap(thrash.rows.first { $0.name == "cf-run-4243-go-build" })
        XCTAssertEqual(build.endReason, "OOM killed (137)")
        XCTAssertEqual(build.oomKillSeries.filter { $0 > 0 }.count, 1)

        let killed = try XCTUnwrap(groups.first { $0.title == "cf-attempt-ghae55a10f7b" }?.rows.first)
        XCTAssertEqual(killed.endReason, "killed: memory pressure")
        XCTAssertEqual(killed.guardState?.reason?.hasPrefix("killed: sustained memory pressure"), true)

        let web = try XCTUnwrap(groups.first { $0.title == "compose demo" }?.rows.first)
        XCTAssertNil(web.memoryLimit)
        XCTAssertEqual(web.disk, 4096)

        // Past the engine's 30 minutes, exits leave the list unless asked for.
        let later = now.addingTimeInterval(31 * 60)
        let trimmed = RigResourceGrouping.groups(snapshot, now: later, order: RigResourceOrder())
        XCTAssertEqual(trimmed.flatMap(\.rows).filter { !$0.isRunning }.count, 0)
        let all = RigResourceGrouping.groups(snapshot, now: later, order: RigResourceOrder(), allStopped: true)
        XCTAssertEqual(all.flatMap(\.rows).count, 7)
    }

    func testEveryColumnSortsBothWays() throws {
        let snapshot = try RigFixture.resources()
        let now = RigFixture.statsSampledAt
        for key in RigResourceSort.allCases {
            for ascending in [true, false] {
                let order = RigResourceOrder(key: key, ascending: ascending)
                let groups = RigResourceGrouping.groups(snapshot, now: now, order: order)
                XCTAssertEqual(groups.flatMap(\.rows).count, 7, "\(key) \(ascending)")
                for group in groups {
                    for (a, b) in zip(group.rows, group.rows.dropFirst()) {
                        XCTAssertFalse(
                            RigResourceGrouping.compare(b, a, order: order, now: now),
                            "\(key) \(ascending ? "ascending" : "descending"): \(b.name) before \(a.name)")
                    }
                }
            }
        }
        let byCPU = RigResourceGrouping.groups(snapshot, now: now, order: RigResourceOrder(key: .cpu, ascending: false))
        XCTAssertEqual(byCPU.first?.title, "cf-attempt-gha7c1e2a40b", "the busiest job first")
        let byName = RigResourceGrouping.groups(
            snapshot, now: now, order: RigResourceOrder(key: .name, ascending: true))
        XCTAssertEqual(
            byName.map(\.title), byName.map(\.title).sorted { $0.localizedStandardCompare($1) == .orderedAscending })
        var order = RigResourceOrder()
        order.select(.name)
        XCTAssertEqual(order, RigResourceOrder(key: .name, ascending: true))
        order.select(.name)
        XCTAssertFalse(order.ascending, "a second click reverses")
        order.select(.memory)
        XCTAssertEqual(order, RigResourceOrder(key: .memory, ascending: false), "figures start largest first")
    }

    func testGroupSumsAreItsRunningMembers() throws {
        let snapshot = try RigFixture.resources()
        let group = try XCTUnwrap(
            RigResourceGrouping.groups(snapshot, now: RigFixture.statsSampledAt, order: RigResourceOrder())
                .first { $0.title == "cf-attempt-gha7c1e2a40b" })
        let running = group.rows.filter(\.isRunning)
        XCTAssertEqual(group.cpu ?? 0, running.compactMap(\.cpu).reduce(0, +), accuracy: 1e-9)
        XCTAssertEqual(group.memory, running.compactMap(\.memory).reduce(0, +))
        XCTAssertEqual(group.cpuLimit, 5, "4 cores and 1 core")
        XCTAssertEqual(group.cpuSeries.count, 40)
        // The finished step's CPU is in the buckets it ran in.
        let stepRow = try XCTUnwrap(group.rows.first { $0.name == "cf-run-4242-migrate" })
        let busyBucket = try XCTUnwrap(stepRow.cpuSeries.firstIndex { $0.isFinite })
        XCTAssertGreaterThan(group.cpuSeries[busyBucket], 1)
    }

    func testTopContainersAreRunningOnesOnly() throws {
        let snapshot = try RigFixture.resources()
        let cpu = RigResourceGrouping.top(snapshot, by: .cpu)
        XCTAssertEqual(cpu.count, 3)
        XCTAssertTrue(cpu.allSatisfy(\.isRunning))
        XCTAssertEqual(cpu.map(\.cpu), cpu.map(\.cpu).sorted { ($0 ?? 0) > ($1 ?? 0) })
        let memory = RigResourceGrouping.top(snapshot, by: .memory)
        XCTAssertEqual(memory.first?.name, "cf-attempt-gha9b0d41c2e")
    }

    // MARK: Machine

    func testMachineFiguresWithUnitsAndTones() throws {
        let metrics = RigMachineMetrics.make(try RigFixture.resources())
        XCTAssertEqual(
            metrics.map(\.kind),
            [.cpu, .memory, .psiCPU, .psiMemory, .psiIO, .osDisk, .cacheDisk, .diskRead, .diskWrite, .running])
        let byKind = Dictionary(uniqueKeysWithValues: metrics.map { ($0.kind, $0) })
        XCTAssertTrue(byKind[.cpu]?.value.hasSuffix(" of 12") == true, byKind[.cpu]?.value ?? "")
        XCTAssertEqual(byKind[.cpu]?.scaleMax, 12)
        XCTAssertEqual(byKind[.memory]?.value, "9.40 GiB of 24.0 GiB")
        XCTAssertEqual(byKind[.psiMemory]?.value, "6.8%")
        XCTAssertEqual(byKind[.psiMemory]?.detail, "full 3.1%")
        XCTAssertEqual(byKind[.cacheDisk]?.value, "12.0 GiB")
        XCTAssertEqual(byKind[.cacheDisk]?.tone, .warning, "12 of 64 GiB free")
        XCTAssertEqual(byKind[.diskWrite]?.value, "17.5 MiB/s", "both disks")
        XCTAssertEqual(byKind[.running]?.value, "4")
        XCTAssertTrue(byKind[.diskRead]?.help.contains("does not account IO per container") == true)
        let line = try XCTUnwrap(RigMachineResourcesSection.guardLine(try RigFixture.resources()))
        XCTAssertTrue(line.text.contains("kills at 50% full stall for 60 s"), line.text)
        XCTAssertTrue(line.text.contains("1 thrashing now"), line.text)
        XCTAssertTrue(line.alert)
    }

    // MARK: Formatting

    func testFormattingCarriesUnits() {
        XCTAssertEqual(RigStatsFormat.cores(0.9876), "0.99")
        XCTAssertEqual(RigStatsFormat.cores(12.34), "12.3")
        XCTAssertEqual(RigStatsFormat.cores(nil), "—")
        XCTAssertEqual(RigStatsFormat.cores(0.5, limit: 4), "0.50 of 4 cores")
        XCTAssertEqual(RigStatsFormat.cores(0.5, limit: 1.5), "0.50 of 1.5 cores")
        XCTAssertEqual(RigStatsFormat.cores(0.5, limit: nil), "0.50 cores")
        XCTAssertEqual(RigStatsFormat.bytes(UInt64(512)), "512 B")
        XCTAssertEqual(RigStatsFormat.bytes(UInt64(512 << 20)), "512 MiB")
        XCTAssertEqual(RigStatsFormat.bytes(UInt64(3 << 29)), "1.50 GiB")
        XCTAssertEqual(RigStatsFormat.bytes(UInt64(24 << 30)), "24.0 GiB")
        XCTAssertEqual(RigStatsFormat.bytes(Double.nan), "—")
        XCTAssertEqual(RigStatsFormat.rate(0.2), "0 B/s")
        XCTAssertEqual(RigStatsFormat.rate(14.2 * 1_048_576), "14.2 MiB/s")
        XCTAssertEqual(RigStatsFormat.percent(0), "0%")
        XCTAssertEqual(RigStatsFormat.percent(4.12), "4.1%")
        XCTAssertEqual(RigStatsFormat.percent(62.4), "62%")
        XCTAssertEqual(RigStatsFormat.count(65_536), 65_536.formatted())
        XCTAssertEqual(RigStatsFormat.minutes(1800), "30 min")
        XCTAssertEqual(RigStatsFormat.minutes(86_400), "24 h")
    }

    func testStateLinesSayAgeAndExit() throws {
        let snapshot = try RigFixture.resources()
        let now = RigFixture.statsSampledAt
        let rows = RigResourceGrouping.groups(snapshot, now: now, order: RigResourceOrder()).flatMap(\.rows)
        let attempt = try XCTUnwrap(rows.first { $0.name == "cf-attempt-gha7c1e2a40b" })
        XCTAssertEqual(RigStatsFormat.state(attempt, now: now), "up 24 m")
        let build = try XCTUnwrap(rows.first { $0.name == "cf-run-4243-go-build" })
        XCTAssertEqual(RigStatsFormat.state(build, now: now), "exited 137 · 4 m ago")
        var removed = build
        removed.phase = .removed
        removed.finished = nil
        removed.oomKilled = false
        XCTAssertEqual(RigStatsFormat.state(removed, now: now), "removed")
        XCTAssertEqual(removed.endReason, "removed while running")
        XCTAssertEqual(RigStatsFormat.age(42), "42 s")
        XCTAssertEqual(RigStatsFormat.age(7_500), "2 h 5 m")
    }

    // MARK: Views' helpers

    func testSparklineScaleKeepsLimitsAndFloors() {
        XCTAssertEqual(
            RigSparkline.top(values: [0.2, .nan, 0.5], scaleMax: 4, minimumScale: 1, reference: nil, peak: nil), 4)
        XCTAssertEqual(
            RigSparkline.top(values: [0.2, 0.5], scaleMax: nil, minimumScale: 1, reference: nil, peak: nil), 1)
        XCTAssertEqual(RigSparkline.top(values: [3, 6], scaleMax: 4, minimumScale: 1, reference: nil, peak: nil), 6)
        XCTAssertEqual(RigSparkline.top(values: [.nan], scaleMax: nil, minimumScale: 0, reference: nil, peak: nil), 1)
        XCTAssertEqual(RigSparkline.top(values: [1], scaleMax: nil, minimumScale: 0, reference: 2, peak: 3), 3)
    }

    func testColumnsDropImageThenPIDsAsThePaneNarrows() {
        let wide = RigResourceColumns.compute(width: 1200)
        XCTAssertNotNil(wide.image)
        XCTAssertTrue(wide.pids)
        let medium = RigResourceColumns.compute(width: 900)
        XCTAssertNil(medium.image)
        let narrow = RigResourceColumns.compute(width: 700)
        XCTAssertNil(narrow.image)
        XCTAssertFalse(narrow.pids)
        for width in stride(from: CGFloat(560), through: 1400, by: 20) {
            XCTAssertGreaterThanOrEqual(RigResourceColumns.compute(width: width).name, 140, "\(width)")
        }
    }

    func testCacheMountsFromInspect() {
        let inspect = Data(
            #"""
            {"Mounts":[
              {"Type":"volume","Name":"cf-api-workspace","Destination":"/workspace","RW":true},
              {"Type":"volume","Name":"micropod-cache-cf-api-9926f7900283-gomod","Destination":"/root/go/pkg/mod","RW":true},
              {"Type":"volume","Name":"micropod-cache-cf-api-9926f7900283","Destination":"/cache","RW":false},
              {"Type":"bind","Source":"/var/lib/micropod/run/sock","Destination":"/var/run/docker.sock","RW":true}
            ]}
            """#.utf8)
        let mounts = RigMountFact.parse(inspect: inspect)
        XCTAssertEqual(mounts.map(\.cache), [true, true, false, false], "cache stores first")
        XCTAssertEqual(mounts.first?.destination, "/cache")
        XCTAssertEqual(mounts.first?.readOnly, true)
        XCTAssertEqual(mounts[1].title, "cache cf-api-9926f7900283-gomod")
        XCTAssertEqual(mounts[2].title, "bind sock", "then by destination")
        XCTAssertEqual(mounts.last?.title, "volume cf-api-workspace")
        XCTAssertEqual(RigMountFact.parse(inspect: Data("{}".utf8)), [])
    }

    // MARK: Monitor

    func testAnOlderEngineFallsBackToDockerStatsAndIsAskedAgainLater() async throws {
        let reader = FakeRigReader()
        reader.containersAnswers = [
            .success([RigContainer(id: "settled", name: "settled", created: Int64(Date().timeIntervalSince1970) - 60)])
        ]
        let monitor = RigMonitor(reader: reader)
        monitor.setVisible(true)
        _ = await monitor.pass()
        try await waitUntil { monitor.engineStatsSupport.isUnsupported }
        XCTAssertNil(monitor.resources.value)
        XCTAssertEqual(monitor.resources.failures, 0, "an older engine is not a failure")
        try await waitUntil { reader.calls.contains("containers") }
        _ = await monitor.pass()
        try await waitUntil { reader.calls.contains { $0.hasPrefix("stats ") } }
        let asked = reader.calls.count { $0 == "engineStats" }
        _ = await monitor.pass()
        try await Task.sleep(for: .milliseconds(50))
        XCTAssertEqual(reader.calls.count { $0 == "engineStats" }, asked, "asked again only after the reprobe wait")
    }

    func testAnEngineWithSeriesReplacesDockerStats() async throws {
        let reader = FakeRigReader()
        reader.containersAnswers = [.success(try RigFixture.containers())]
        reader.engineStatsAnswers = [.success(try RigFixture.engineStats())]
        let monitor = RigMonitor(reader: reader)
        await monitor.read(.containers)
        await monitor.read(.engineStats)
        XCTAssertEqual(monitor.engineStatsSupport, .supported)
        XCTAssertEqual(monitor.resources.value?.containers.count, 7)
        XCTAssertEqual(
            monitor.usage["a1b2c3d4e5f60718293a4b5c6d7e8f90112233445566778899aabbccddeeff00"]?.memoryBytes,
            UInt64(1.97 * Double(1 << 30)))
        monitor.setVisible(true)
        _ = await monitor.pass()
        _ = await monitor.pass()
        try await Task.sleep(for: .milliseconds(100))
        XCTAssertFalse(
            reader.calls.contains { $0.hasPrefix("stats ") }, "no docker stats while the engine keeps series")
        // The next read polls after the grid's last bucket.
        await monitor.read(.engineStats)
        let query = try XCTUnwrap(reader.engineStatsQueries.last)
        XCTAssertEqual(query.afterUnixMs, monitor.resources.value?.grid.lastBucketMs)
    }

    func testAnEngineWithoutTheAvg10ColumnsIsAskedForTheOlderOnes() async throws {
        let reader = FakeRigReader()
        reader.engineStatsAnswers = [
            .failure(RigEngineStatsError.refused("fields: unknown field \"mem_pressure_full_avg10\"")),
            .success(try RigFixture.engineStats()),
        ]
        let monitor = RigMonitor(reader: reader)
        await monitor.read(.engineStats)
        XCTAssertEqual(reader.engineStatsQueries.count, 2)
        XCTAssertTrue(reader.engineStatsQueries[1].fields.contains("mem_pressure_full_pct"))
        XCTAssertEqual(reader.engineStatsQueries[1].afterUnixMs, 0)
        XCTAssertEqual(monitor.resources.value?.legacy, true)
        await monitor.read(.engineStats)
        XCTAssertFalse(reader.engineStatsQueries[2].fields.contains("mem_pressure_full_avg10"), "and keeps to them")
    }
}
