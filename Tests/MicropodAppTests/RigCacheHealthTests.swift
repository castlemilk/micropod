import Foundation
import MicropodCore
import XCTest

@testable import MicropodApp

/// Cache health by workload: the agent's history decode and window, the
/// cell classification, the matrix, attention, the budget's eviction order
/// and the hourly timeline, from the scrubbed live fixtures.
@MainActor
final class RigCacheHealthTests: XCTestCase {
    /// The fixtures' "now": an hour after the last recorded job.
    static let now = Date(timeIntervalSince1970: 1_796_010_000)

    private func history() throws -> RigCacheHistoryWindow {
        var window = RigCacheHistoryWindow()
        let page = try RigCacheHistoryPage.decode(RigFixture.data("cache_history"))
        window.reset(historyId: page.historyId, from: 0)
        _ = window.apply(page, now: Self.now)
        return window
    }

    private func input(
        history: RigCacheHistoryWindow? = nil, report: RigCacheReport? = nil, disk: RigDiskUsage? = nil,
        containers: [RigContainer]? = nil
    ) throws -> RigCacheHealthInput {
        RigCacheHealthInput(
            report: try report ?? RigFixture.caches(), disk: try disk ?? RigFixture.diskUsage(),
            containers: try containers ?? RigFixture.containers(), history: try history ?? self.history(),
            metrics: try RigFixture.metrics(), now: Self.now)
    }

    // MARK: History

    func testHistoryPageKeepsCuratedFactsAndDropsMalformedRecords() throws {
        let page = try RigCacheHistoryPage.decode(RigFixture.data("cache_history"))
        XCTAssertEqual(page.lastSequence, 106)
        XCTAssertEqual(page.records, 7)
        XCTAssertEqual(page.attempts.map(\.sequence), [101, 102, 103, 104, 106], "session start and no report dropped")
        let go = try XCTUnwrap(page.attempts.first { $0.sequence == 102 })
        XCTAssertEqual(go.project, "api")
        XCTAssertEqual(go.trust, "untrusted")
        XCTAssertEqual(go.scope, "cf-api-9926f7900283")
        let gobuild = try XCTUnwrap(go.tools.first { $0.kind == "gobuild" })
        XCTAssertEqual(gobuild.lowers, ["sealed:9bbd1b0ecc87/std@gen-000003", "sealed:9bbd1b0ecc87/mod@gen-000002"])
        XCTAssertEqual(gobuild.upperBytes, 1_337_163_776)
        XCTAssertEqual(gobuild.harvest, "not-pinned")
        XCTAssertEqual(go.proxy?.clients.first?.localHits, 751)
        let trusted = try XCTUnwrap(page.attempts.first { $0.sequence == 103 })
        XCTAssertEqual(trusted.trust, "trusted", "the report's tier when no plan names one")
        XCTAssertEqual(trusted.stores.map(\.golden), ["hit", "hit", "cold"])
        XCTAssertTrue(try XCTUnwrap(page.attempts.first { $0.sequence == 104 }).planUnreadable)
        XCTAssertThrowsError(try RigCacheHistoryPage.decode(Data(#"{"schemaVersion":"v0"}"#.utf8)))
    }

    func testWindowBackfillsTheNewestRecordsThenReadsOn() throws {
        var window = RigCacheHistoryWindow()
        let page = try RigCacheHistoryPage.decode(RigFixture.data("cache_history"))
        var big = page
        big.lastSequence = 5000
        big.oldestSequence = 3000
        XCTAssertEqual(window.jump(for: big), 5000 - RigCacheHistoryWindow.backfillRecords, "the newest records")
        big.lastSequence = 3100
        XCTAssertEqual(window.jump(for: big), 2999, "never before the oldest kept")

        window.reset(historyId: page.historyId, from: 99)
        XCTAssertFalse(window.apply(page, now: Self.now), "caught up")
        XCTAssertEqual(window.cursor, 106)
        XCTAssertEqual(window.attempts.count, 5)
        XCTAssertNil(window.jump(for: page), "the same history reads on from the cursor")
        XCTAssertEqual(
            window.coveredFrom(now: Self.now), Date(timeIntervalSince1970: 1_796_000_000),
            "a backfill is complete only from its first record")
        XCTAssertFalse(window.apply(page, now: Self.now))
        XCTAssertEqual(window.attempts.count, 5, "a page read twice adds nothing")

        var reset = page
        reset.historyId = "another"
        XCTAssertNotNil(window.jump(for: reset), "a new history starts over")

        window.prune(now: Self.now.addingTimeInterval(RigCacheHistoryWindow.span))
        XCTAssertTrue(window.attempts.isEmpty, "a day later every record left the window")
        XCTAssertNil(window.coveredFrom(now: Self.now.addingTimeInterval(RigCacheHistoryWindow.span)))
    }

    func testMonitorReadsTheHistoryIncrementally() async throws {
        let reader = HistoryReader()
        let now = Self.now
        let monitor = RigMonitor(reader: reader, clock: { now })
        await monitor.read(.cacheHistory)
        XCTAssertEqual(monitor.cacheHistory.value?.attempts.count, 5)
        XCTAssertEqual(reader.afters, [0], "a short history needs no jump")
        await monitor.read(.cacheHistory)
        XCTAssertEqual(reader.afters, [0, 106], "the next read starts at the cursor")
        XCTAssertNil(monitor.cacheHistory.error)
        monitor.readsCacheHistory = { false }
        XCTAssertEqual(monitor.cacheHealth(now: Self.now).history, .off)
    }

    // MARK: Names and kinds

    func testScopesNameTheirProjects() {
        XCTAssertEqual(RigCacheNames.parse("cf-shorted-9926f7900283").base, "shorted")
        XCTAssertEqual(RigCacheNames.parse("cf-sfh-next-02d5540b2b74").base, "sfh-next")
        XCTAssertTrue(RigCacheNames.parse("cf-gha-dorja-labs-sfh-next-19612a40717a").githubActions)
        XCTAssertEqual(RigCacheNames.parse("micropod-dev").base, "micropod-dev")
        var names = RigCacheNames()
        names.known = ["sfh-next", "next"]
        XCTAssertEqual(names.project("cf-gha-dorja-labs-sfh-next-19612a40717a"), "sfh-next", "the longest known")
        XCTAssertEqual(names.project("cf-gha-skunkworq-greenviel-bfe62a0a10cc"), "skunkworq-greenviel")
        names.byScope["cf-x-000000000000"] = "named"
        XCTAssertEqual(names.project("cf-x-000000000000"), "named", "the agent's record wins")
    }

    func testEveryToolAndGoldenHasAColumn() {
        XCTAssertEqual(RigCacheKind.engine("yarnberry"), .yarn)
        XCTAssertEqual(RigCacheKind.engine("uv"), .python)
        XCTAssertEqual(RigCacheKind.engine("sccache"), .rust)
        XCTAssertEqual(RigCacheKind.engine("swiftpm"), .swiftpm)
        XCTAssertNil(RigCacheKind.engine("other"))
        XCTAssertEqual(RigCacheKind.golden(ecosystem: "go-mod", path: nil), .goMod)
        XCTAssertEqual(RigCacheKind.golden(ecosystem: "go-build", path: nil), .goBuild)
        XCTAssertEqual(RigCacheKind.golden(ecosystem: nil, path: "/root/.cache/ms-playwright"), .playwright)
        XCTAssertEqual(RigCacheKind.golden(ecosystem: nil, path: "/root/.cache/org.swift.swiftpm"), .swiftpm)
        XCTAssertEqual(RigCacheKind.golden(ecosystem: nil, path: "/cache/git"), .git)
        XCTAssertEqual(RigCacheKind.golden(ecosystem: nil, path: "/opt/hostedtoolcache"), .toolcache)
        XCTAssertEqual(RigCacheKind.golden(ecosystem: nil, path: "/root/.cache/uv"), .python)
    }

    // MARK: Classification

    private func classified(
        stores: [RigCacheStoreRef], outcome: RigCacheAttachTally.Outcome? = nil, jobs: Int = 1,
        skipped: [String: Int] = [:], at: Date? = nil, sealedFailures: [String] = []
    ) -> RigCacheCell {
        var cell = RigCacheCell(workload: "untrusted:api", kind: .goBuild)
        cell.stores = stores
        cell.tally.jobs = jobs
        cell.tally.skipped = skipped
        cell.tally.lastOutcome = outcome
        cell.tally.lastAt = at
        if case .attached? = outcome { cell.tally.attached = jobs }
        cell.sealedFailures = sealedFailures
        RigCacheHealth.classify(&cell, now: Self.now, maxAgeDays: 30)
        return cell
    }

    private func store(_ bytes: UInt64?, daysAgo: Double = 0, source: RigCacheStoreRef.Source = .scope)
        -> RigCacheStoreRef
    {
        RigCacheStoreRef(
            id: "s\(bytes ?? 0)\(source)", source: source, title: "s", bytes: bytes,
            lastUsed: Self.now.addingTimeInterval(-daysAgo * 86_400))
    }

    func testCellStatesFromTheLatestJobAndTheStore() {
        let warm = classified(stores: [store(966_000_000)], outcome: .attached(shared: false), at: Self.now)
        XCTAssertEqual(warm.state, .warm)
        XCTAssertEqual(warm.headline, "966 MB")
        XCTAssertEqual(warm.agesOut, Self.now.addingTimeInterval(30 * 86_400))

        let empty = classified(stores: [store(0)], outcome: .attached(shared: false))
        XCTAssertEqual(empty.state, .empty)
        XCTAssertEqual(empty.headline, "0 B")

        let missed = classified(
            stores: [], outcome: .skipped("no-store-to-read"), jobs: 3, skipped: ["no-store-to-read": 2])
        XCTAssertEqual(missed.state, .missed)
        XCTAssertEqual(missed.headline, "2 jobs")
        XCTAssertTrue(missed.why.contains("2 of 3 jobs"), missed.why)

        let own = classified(stores: [store(10)], outcome: .skipped("user-env"))
        XCTAssertEqual(own.state, .bypassed)
        XCTAssertEqual(own.headline, "own")
        XCTAssertEqual(classified(stores: [], outcome: .skipped("label-off")).headline, "off")

        let notInstalled = classified(stores: [], outcome: .skipped("not-installed"), skipped: ["not-installed": 1])
        XCTAssertEqual(notInstalled.state, .unused, "a tool the image lacks is not a miss")
        let beside = classified(stores: [store(10)], outcome: .skipped("not-installed"))
        XCTAssertEqual(beside.state, .unused, "a store beside a job that lacks the tool is not its store")
        XCTAssertTrue(beside.why.contains("sits unused"), beside.why)
        XCTAssertEqual(classified(stores: [store(0)]).state, .empty, "no job record: the store alone")

        let idle = classified(stores: [store(286_000_000, daysAgo: 10)])
        XCTAssertEqual(idle.state, .idle)
        XCTAssertEqual(idle.headline, "10 d")

        let failing = classified(stores: [store(5)], sealedFailures: ["modules cgo1 seed failed: proxy"])
        XCTAssertEqual(failing.state, .failing)
        XCTAssertEqual(classified(stores: [], outcome: .skipped("store-failed")).state, .failing)

        XCTAssertEqual(classified(stores: [store(nil, source: .golden)]).state, .unknown, "df not read yet")
        let cold = classified(stores: [store(0, source: .golden)], outcome: .golden("cold"))
        XCTAssertEqual(cold.state, .empty)
        XCTAssertTrue(cold.why.contains("cold"))
    }

    func testTheLatestJobReadsTheStoreItAttached() {
        // An untrusted job attached the shared L0 store: the shared size
        // counts, not the scope's empty one.
        let shared = classified(
            stores: [store(0), store(595_697_664, source: .shared)], outcome: .attached(shared: true))
        XCTAssertEqual(shared.state, .warm)
        XCTAssertEqual(shared.bytes, 595_697_664)
        // A Go job's view stacks the sealed generations under its scope's
        // empty store.
        let sealed = classified(
            stores: [store(0), store(346_321_310, source: .sealed), store(82_925_501, source: .sealed)],
            outcome: .attached(shared: false))
        XCTAssertEqual(sealed.state, .warm)
        XCTAssertEqual(sealed.bytes, 346_321_310 + 82_925_501)
        XCTAssertNil(sealed.agesOut, "the janitor's age limit is not the sealed store's")
    }

    func testCompactSizesAndAges() {
        XCTAssertEqual(RigCacheHealth.compactBytes(0), "0 B")
        XCTAssertEqual(RigCacheHealth.compactBytes(595_697_664), "596 MB")
        XCTAssertEqual(RigCacheHealth.compactBytes(1_130_835_968), "1.1 GB")
        XCTAssertEqual(RigCacheHealth.compactBytes(2_000_000), "2 MB")
        XCTAssertEqual(RigCacheHealth.compactBytes(32_768), "33 KB")
        XCTAssertEqual(RigCacheHealth.shortAgo(Self.now.addingTimeInterval(-36_800), now: Self.now), "10 h ago")
        XCTAssertEqual(RigCacheHealth.shortAgo(Self.now.addingTimeInterval(-3 * 86_400 - 5), now: Self.now), "3 d ago")
    }

    func testSealedGenerationSizesStackTheirSeriesBatches() throws {
        let sizes = RigCacheHealth.sealedGenerationSizes(try RigFixture.caches().sealed)
        XCTAssertEqual(sizes["std@gen-000003"], 346_321_310, "every std batch up to gen 3: the series' size")
        XCTAssertEqual(sizes["std@gen-000001"], 158_004_606)
        XCTAssertEqual(sizes["mod@gen-000002"], 74_994_086 + 7_931_415)
    }

    // MARK: Matrix

    func testMatrixGroupsWorkloadsByTierAndFoldsQuietOnes() throws {
        let report = RigCacheHealth.make(try input())
        XCTAssertEqual(report.groups.map(\.tier), [.shared, .untrusted, .trusted, .unobserved])
        let untrusted = try XCTUnwrap(report.groups.first { $0.tier == .untrusted }).rows
        XCTAssertEqual(untrusted.map(\.project), ["web", "api"], "running first, then by jobs")
        let api = try XCTUnwrap(report.workload("untrusted:api"))
        XCTAssertEqual(api.jobs, 3)
        XCTAssertEqual(api.sources, [.cuttlefish])
        XCTAssertEqual(api.cell(.goBuild).state, .missed)
        XCTAssertEqual(api.cell(.goBuild).tally.missed, 2)
        XCTAssertEqual(api.cell(.goBuild).tally.lowers, ["std@gen-000003": 1, "mod@gen-000002": 1])
        XCTAssertEqual(api.cell(.goMod).state, .warm, "it read the shared L0 gomod store")
        XCTAssertEqual(api.cell(.goMod).tally.shared, 3)
        XCTAssertEqual(api.cell(.npm).state, .empty, "the shared npm store holds nothing")
        XCTAssertEqual(api.cell(.yarn).state, .bypassed, "the latest job set its own yarn cache")
        XCTAssertEqual(api.cell(.rust).state, .unused)
        XCTAssertEqual(api.cell(.goMod).proxy?.localHits, 751)
        XCTAssertEqual(api.proxy.requests, 188 + 976)

        let web = try XCTUnwrap(report.workload("untrusted:web"))
        XCTAssertEqual(web.running, 2)
        XCTAssertEqual(web.sources, [.githubActions])
        XCTAssertEqual(web.scopes, ["cf-web-02d5540b2b74"], "only the scope its jobs use")
        let older = try XCTUnwrap(report.workload("unobserved:web"))
        XCTAssertEqual(older.scopes, ["cf-gha-acme-web-19612a40717a"], "a scope no job of web was seen using")
        XCTAssertTrue(older.quiet, "nothing in it")

        let cuttlefish = try XCTUnwrap(report.workload("trusted:cuttlefish"))
        XCTAssertEqual(cuttlefish.cell(.goMod).state, .warm)
        XCTAssertEqual(cuttlefish.cell(.goMod).tally.goldenHits, 1)
        XCTAssertEqual(cuttlefish.cell(.goBuild).state, .warm, "its scope's gobuild store")
        XCTAssertEqual(cuttlefish.cell(.git).state, .empty, "a cold golden")
        XCTAssertEqual(cuttlefish.cell(.npm).tally.commits, ["queued": 1])

        let shared = try XCTUnwrap(report.workload("shared:global"))
        XCTAssertEqual(shared.cell(.goMod).state, .warm)
        XCTAssertEqual(shared.cell(.goMod).tally.shared, 3)
        XCTAssertEqual(shared.cell(.goMod).tally.copyOnWrite, 0, "not the readers' other attaches")
        XCTAssertEqual(shared.jobs, 3, "the jobs that read a shared store")

        XCTAssertFalse(report.columns.contains(.jvm), "no store and no job: no column")
        XCTAssertTrue(report.columns.contains(.goBuild))
        let cells = report.groups.reduce(0) { $0 + $1.rows.count } * report.columns.count
        XCTAssertEqual(report.counts.values.reduce(0, +), cells)
        XCTAssertEqual(report.unreadablePlans, 1)
        XCTAssertEqual(report.jobs, 4)
        XCTAssertTrue(report.quiet.allSatisfy { $0.jobs == 0 && $0.running == 0 })
        XCTAssertFalse(report.groups.flatMap(\.rows).contains { $0.quiet })
    }

    func testAFailedSeedMarksItsWorkloadsGoBuild() throws {
        let report = RigCacheHealth.make(try input())
        let failing = report.workloads.filter { $0.cell(.goBuild).state == .failing }
        XCTAssertEqual(failing.map(\.project), ["phasea-store-202611292354-p"])
        XCTAssertEqual(failing.first?.tier, .unobserved)
        XCTAssertFalse(failing.first?.quiet ?? true, "a failure is never folded away")
    }

    func testAttentionPutsFailuresFirstAndNamesMissedStores() throws {
        let report = RigCacheHealth.make(try input())
        let first = try XCTUnwrap(report.attention.first)
        XCTAssertEqual(first.severity, .danger)
        XCTAssertTrue(first.title.contains("Sealed Go seed failing"), first.title)
        let missed = try XCTUnwrap(report.attention.first { $0.id == "missed:untrusted:api" })
        XCTAssertEqual(missed.kind, .goBuild, "Go build leads the line")
        XCTAssertTrue(missed.title.contains("2 of 3 jobs found no Go build store"), missed.title)
        XCTAssertTrue(missed.detail.contains("Corepack") && missed.detail.contains("Python"), missed.detail)
        let upper = try XCTUnwrap(report.attention.first { $0.id == "upper:untrusted:api" })
        XCTAssertTrue(upper.detail.contains("not-pinned"), upper.detail)
        XCTAssertEqual(
            report.attention.map(\.severity), report.attention.map(\.severity).sorted(by: >), "worst first")
        for item in report.attention {
            XCTAssertFalse(item.title.lowercased().contains("hit rate"), "no hit rate claimed: \(item.title)")
        }
    }

    func testEngineSkipCountersSpeakForWorkloadsTheAgentDoesNotRecord() throws {
        var caches = try RigFixture.caches()
        caches.metrics = RigCacheReport.Counters(skipByScope: [
            "cf-web-02d5540b2b74": ["no-store-to-read": 9, "not-installed": 15]
        ])
        let report = RigCacheHealth.make(try input(report: caches))
        let web = try XCTUnwrap(report.workload("untrusted:web"))
        XCTAssertEqual(web.engineSkips["no-store-to-read"], 9)
        let item = try XCTUnwrap(report.attention.first { $0.id == "engine-missed:untrusted:web" })
        XCTAssertTrue(item.title.contains("9 cache attaches"), item.title)
    }

    // MARK: Budget

    func testBudgetListsTheJanitorsOrder() throws {
        var caches = try RigFixture.caches()
        let base = Self.now.timeIntervalSince1970
        caches.units = [
            unit("a", "gobuild", 500, lastUsed: base - 3600),
            unit("b", "gobuild", 400, lastUsed: base - 40 * 86_400),
            unit("c", "gobuild", 300, lastUsed: base - 50 * 86_400, inUse: true),
            unit("d", "gobuild", 200, lastUsed: base - 20 * 86_400, dirty: true),
            unit("e", "cargo", 0, lastUsed: base - 90 * 86_400),
        ]
        caches.totals?.totalBytes = 1400
        var growth = RigCacheGrowth()
        var earlier = caches
        earlier.totals?.totalBytes = 1000
        growth.record(earlier, at: Self.now.addingTimeInterval(-3600))
        var input = try input(report: caches)
        input.growth = growth
        let budget = RigCacheHealth.budget(input)
        XCTAssertEqual(budget.segments.map(\.scope), ["a", "d", "b", "c"], "most recently used first; empty units out")
        XCTAssertEqual(budget.next.map(\.scope), ["b", "a"], "least recently used first, held and dirty skipped")
        XCTAssertEqual(budget.dueByAge.map(\.scope), ["b"])
        XCTAssertEqual(budget.growth?.delta, 400)
        XCTAssertEqual(budget.maxAgeDays, 30)
    }

    private func unit(
        _ scope: String, _ kind: String, _ bytes: UInt64, lastUsed: TimeInterval, inUse: Bool = false,
        dirty: Bool = false
    ) -> RigCacheReport.Unit {
        RigCacheReport.Unit(
            scope: scope, kind: kind, unit: kind, layer: "L1", bytes: bytes, logicalBytes: nil, files: 1,
            lastUsedUnix: Int64(lastUsed), inUse: inUse, dirty: dirty, readers: nil)
    }

    func testGrowthKeepsOneSampleEveryFiveMinutes() throws {
        var growth = RigCacheGrowth()
        let caches = try RigFixture.caches()
        growth.record(caches, at: Self.now)
        growth.record(caches, at: Self.now.addingTimeInterval(60))
        XCTAssertEqual(growth.samples.count, 1)
        growth.record(caches, at: Self.now.addingTimeInterval(RigCacheGrowth.interval))
        XCTAssertEqual(growth.samples.count, 2)
        XCTAssertNil(growth.delta(keys: nil, current: 0, now: Self.now.addingTimeInterval(60)), "too short a span")
        let key = "global/gomod"
        XCTAssertEqual(
            growth.delta(keys: [key], current: 595_697_664 + 10, now: Self.now.addingTimeInterval(3600))?.delta, 10)
    }

    // MARK: Timeline

    func testTimelineCountsWantedAndFoundStoresByHour() throws {
        let input = try input()
        var utc = Calendar(identifier: .gregorian)
        utc.timeZone = TimeZone(identifier: "UTC")!
        let timeline = RigCacheTimeline.make(input, kind: nil, calendar: utc)
        XCTAssertEqual(timeline.hours, 24)
        let api = try XCTUnwrap(timeline.rows.first { $0.id == "untrusted:api" })
        XCTAssertEqual(api.jobs, 3)
        let busy = api.buckets.filter { $0.jobs > 0 }
        XCTAssertEqual(busy.count, 3)
        XCTAssertEqual(busy.map(\.state), [.some, .some, .some])

        let goBuild = RigCacheTimeline.make(input, kind: .goBuild, calendar: utc)
        let buckets = try XCTUnwrap(goBuild.rows.first { $0.id == "untrusted:api" }).buckets.filter { $0.jobs > 0 }
        XCTAssertEqual(buckets.map(\.state), [.noneFound, .all, .noneFound])

        let rust = RigCacheTimeline.make(input, kind: .rust, calendar: utc)
        XCTAssertEqual(
            try XCTUnwrap(rust.rows.first { $0.id == "untrusted:api" }).buckets.filter { $0.jobs > 0 }.map(\.state),
            [.nothingWanted, .nothingWanted, .nothingWanted], "not installed is not wanted")
        let trusted = try XCTUnwrap(timeline.rows.first { $0.id == "trusted:cuttlefish" })
        let hour = try XCTUnwrap(trusted.buckets.first { $0.jobs > 0 })
        XCTAssertEqual(hour.wanted, 3)
        XCTAssertEqual(hour.found, 2, "a cold golden was not found")
    }

    func testBucketStates() {
        typealias Bucket = RigCacheTimeline.Bucket
        XCTAssertEqual(Bucket().state, .none)
        XCTAssertEqual(Bucket(jobs: 2, wanted: 0, found: 0).state, .nothingWanted)
        XCTAssertEqual(Bucket(jobs: 2, wanted: 4, found: 4).state, .all)
        XCTAssertEqual(Bucket(jobs: 2, wanted: 4, found: 1).state, .some)
        XCTAssertEqual(Bucket(jobs: 2, wanted: 4, found: 0).state, .noneFound)
        XCTAssertEqual(Bucket(jobs: 2, wanted: 4, found: 1).share, 0.25)
    }
}

/// Serves the history fixture and notes where each read started.
private final class HistoryReader: RigReading, @unchecked Sendable {
    private let lock = NSLock()
    private var log: [UInt64] = []
    var afters: [UInt64] { lock.withLock { log } }

    func cacheHistory(after: UInt64) async throws -> RigCacheHistoryPage {
        lock.withLock { log.append(after) }
        var page = try RigCacheHistoryPage.decode(RigFixture.data("cache_history"))
        if after >= page.lastSequence {
            page.attempts = []
            page.records = 0
            page.nextAfter = after
        }
        return page
    }

    func containers() async throws -> [RigContainer] { [] }
    func capacity() async throws -> Micropod_V1_MachineCapacity { try RigFixture.capacity() }
    func updateStatus() async throws -> Micropod_V1_HVFUpdateStatus { try RigFixture.updateStatus() }
    func caches() async throws -> RigCacheReport { try RigFixture.caches() }
    func metrics() async throws -> RigEngineMetrics { try RigFixture.metrics() }
    func version() async throws -> RigEngineVersion { try RigFixture.version() }
    func diskUsage() async throws -> RigDiskUsage { try RigFixture.diskUsage() }
    func stats(id: String) async throws -> RigStatsSample { throw URLError(.badURL) }
    func machineRecord() async throws -> RigMachineRecord { try RigFixture.record() }
    func engineReachable() async -> Bool { true }
    func logs(id: String, tail: Int) async throws -> String { "" }
    func inspect(id: String) async throws -> Data { Data() }
    func prune(_ request: Micropod_V1_PruneCachesRequest) async throws -> Micropod_V1_PruneCachesResponse {
        Micropod_V1_PruneCachesResponse()
    }
}
