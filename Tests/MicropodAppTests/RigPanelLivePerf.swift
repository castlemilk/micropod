import AppKit
import Darwin
import MicropodCore
import SwiftUI
import XCTest

@testable import MicropodApp

/// What the rig panel and the Rig tab cost on this Mac's live rig:
/// `MICROPOD_RIG_LIVE_PERF=1 swift test --filter RigPanelLivePerf`. It only
/// reads (the engine's watch routes, `/system/df`, the API's status,
/// capacity and update status, the state file and the Cuttlefish agent's
/// cache history) and prints timings. Skipped without the variable.
@MainActor
final class RigPanelLivePerf: XCTestCase {
    func testLivePanelCost() async throws {
        guard ProcessInfo.processInfo.environment["MICROPOD_RIG_LIVE_PERF"] == "1" else {
            throw XCTSkip("set MICROPOD_RIG_LIVE_PERF=1 to measure against the live rig")
        }
        let live = LiveRigReader()
        guard await live.engineReachable() else { throw XCTSkip("the hvf machine's engine is not serving") }
        let reader = TimedRigReader(live)
        let store = AppStore(
            dependencies: AppDependencies(client: AppTestCLI.makeFailing()), machineClient: LocalAPIMachineClient(),
            role: .rigMonitor, rigReader: reader)
        let monitor = store.rig
        var lines: [String] = []

        // The machine model's poll: four API calls in a row.
        var machineMs: [Double] = []
        for _ in 0..<5 { machineMs.append(await Self.ms { await store.hvfMachine.refresh() }) }
        lines.append("machine refresh (4 API calls): \(Self.summary(machineMs))")

        // Each source: the whole read (the main actor's share included) and
        // the reader's own fetch.
        let sources: [RigMonitor.Source] = [
            .record, .containers, .capacity, .version, .metrics, .caches, .update, .diskUsage, .cacheHistory,
            .engineStats,
        ]
        for source in sources {
            var total: [Double] = []
            var fetch: [Double] = []
            for _ in 0..<(source == .diskUsage ? 2 : 4) {
                reader.reset()
                total.append(await Self.ms { await monitor.read(source) })
                fetch.append(reader.total())
            }
            lines.append(
                "read \(source.rawValue): total \(Self.summary(total)) · fetch \(Self.summary(fetch)) · main≈\(Self.summary(zip(total, fetch).map { max(0, $0 - $1) }))"
            )
        }
        lines.append(
            "inventory: \(monitor.containers.value?.count ?? 0) containers, \(monitor.cacheHistory.value?.attempts.count ?? 0) attempts, \(monitor.resources.value?.containers.count ?? 0) series"
        )

        // Derivations the panel's body runs.
        let now = Date()
        let build = (0..<10).map { _ in
            Self.msSync { _ = RigCacheHealth.make(monitor.cacheHealthInput(now: now)) }
        }
        lines.append("cache health, built: \(Self.summary(build))")
        let reused = (0..<10).map { _ in Self.msSync { _ = monitor.cacheHealth(now: now) } }
        lines.append("cache health, from the monitor (built once, then reused): \(Self.summary(reused))")
        let groups = (0..<10).map { _ in
            Self.msSync {
                _ = RigContainerGrouping.groups(
                    monitor.containers.value ?? [], capacity: monitor.capacity.value, usage: monitor.usage,
                    defaultTrust: nil, now: now)
            }
        }
        lines.append("container groups: \(Self.summary(groups))")
        if let snapshot = monitor.resources.value {
            let top = (0..<10).map { _ in
                Self.msSync {
                    _ = RigMachineMetrics.make(snapshot)
                    _ = RigResourceGrouping.top(snapshot, by: .cpu)
                    _ = RigResourceGrouping.top(snapshot, by: .memory)
                }
            }
            lines.append("machine metrics + top: \(Self.summary(top))")
        }

        // The panel: first render, then a render after each kind of read.
        // A first hosting view pays SwiftUI's own start in this process, as
        // the menu-bar label does at the app's launch.
        let warm = Host(Text("warm"), width: 100)
        lines.append("first hosting view in the process (Text): \(Self.f(warm.coldMs)) ms")
        warm.close()
        let panel = Host(MenuBarPanelView(store: store, activateRuntimeObservation: false), width: 360)
        lines.append("panel first render: \(Self.f(panel.coldMs)) ms, \(panel.size)")
        let again = Host(MenuBarPanelView(store: store, activateRuntimeObservation: false), width: 360)
        lines.append("panel first render, a second hosting view: \(Self.f(again.coldMs)) ms")
        again.close()
        lines.append("panel render, nothing changed: \(Self.summary((0..<10).map { _ in panel.render() }))")
        for source in [RigMonitor.Source.containers, .record, .capacity, .engineStats, .caches, .metrics] {
            var renders: [Double] = []
            for _ in 0..<5 {
                await monitor.read(source)
                renders.append(panel.render())
            }
            lines.append("panel render after \(source.rawValue): \(Self.summary(renders))")
        }
        reader.perturbListing = true
        lines.append(
            "panel render after a changed listing: \(Self.summary(await Self.rendersAfterListing(monitor, panel)))")
        reader.perturbListing = false
        panel.close()

        // The Rig tab in the main window.
        let tab = Host(RigView(store: store), width: 1280, height: 820)
        lines.append("rig tab first render: \(Self.f(tab.coldMs)) ms")
        lines.append("rig tab render, nothing changed: \(Self.summary((0..<5).map { _ in tab.render() }))")
        for source in [RigMonitor.Source.containers, .engineStats, .caches] {
            var renders: [Double] = []
            for _ in 0..<5 {
                await monitor.read(source)
                renders.append(tab.render())
            }
            lines.append("rig tab render after \(source.rawValue): \(Self.summary(renders))")
        }
        reader.perturbListing = true
        lines.append(
            "rig tab render after a changed listing: \(Self.summary(await Self.rendersAfterListing(monitor, tab)))")
        reader.perturbListing = false
        tab.close()

        // The Rig tab's first render by part (each hosted alone, twice; the
        // second is reported).
        let health = monitor.cacheHealth(now: now)
        var parts: [(String, AnyView)] = [
            ("cache matrix", AnyView(RigCacheHealthSection(report: health, growth: monitor.cacheGrowth, now: now))),
            ("jobs by hour", AnyView(RigCacheTimelineSection(monitor: monitor, report: health, now: now))),
            ("budget", AnyView(RigCacheBudgetSection(budget: health.budget, now: now))),
            ("sealed", AnyView(RigSealedStoreSection(sealed: health.sealed, read: true, now: now))),
        ]
        if let snapshot = monitor.resources.value {
            parts.append(("machine resources", AnyView(RigMachineResourcesSection(snapshot: snapshot, now: now))))
            parts.append(
                (
                    "resource list",
                    AnyView(
                        RigResourceList(
                            snapshot: snapshot, now: now, selection: .constant(nil),
                            order: .constant(RigResourceOrder()), allStopped: .constant(false)))
                ))
        }
        for (name, view) in parts {
            var cold: [Double] = []
            for _ in 0..<2 {
                let host = Host(view, width: 1200)
                cold.append(host.coldMs)
                host.close()
            }
            lines.append("rig tab part \(name) first render: \(Self.f(cold[1])) ms")
        }

        // The whole main window on the Rig tab: the sidebar and its badges too.
        store.activeTab = .rig
        let window = Host(MainPanelView(store: store), width: 1280, height: 820)
        lines.append("main window (rig tab) first render: \(Self.f(window.coldMs)) ms")
        for source in [RigMonitor.Source.containers, .record, .engineStats] {
            var renders: [Double] = []
            for _ in 0..<5 {
                await monitor.read(source)
                renders.append(window.render())
            }
            lines.append("main window render after \(source.rawValue): \(Self.summary(renders))")
        }
        reader.perturbListing = true
        lines.append(
            "main window render after a changed listing: \(Self.summary(await Self.rendersAfterListing(monitor, window)))"
        )
        reader.perturbListing = false
        window.close()

        // Opening the panel with the live loop running: main-thread CPU, the
        // main thread's stalls and the reads, hidden for 3 s, open for 8 s,
        // closed for 4 s and open again for 6 s.
        let opened = Host(MenuBarPanelView(store: store, activateRuntimeObservation: false), width: 360)
        opened.window.orderOut(nil)
        // A busy rig: every listing differs from the last.
        reader.perturbListing = true
        store.hvfMachine.startPolling()
        monitor.start()
        await Self.idle(seconds: 1)
        let t0 = ContinuousClock.now
        reader.startLog(at: t0)
        let probe = MainStallProbe(t0)
        var phases: [(String, Double)] = []
        for (name, visible, seconds) in [
            ("hidden 3 s", nil, 3.0), ("open 8 s", true, 8), ("closed 4 s", false, 4), ("reopen 6 s", true, 6),
        ] as [(String, Bool?, Double)] {
            // As MenuBarExtra does: the panel's window leaves the screen.
            if let visible {
                if visible { opened.window.orderBack(nil) } else { opened.window.orderOut(nil) }
                store.setPanelVisible(visible)
            }
            let cpu0 = Self.mainThreadCPU()
            await Self.idle(seconds: seconds)
            phases.append((name, (Self.mainThreadCPU() - cpu0) * 1000))
        }
        let stalls = probe.stop()
        for (name, cpu) in phases { lines.append("\(name): main-thread CPU \(Self.f(cpu)) ms") }
        lines.append(
            "stalls >16 ms: \(stalls.map { "@\(Self.f($0.at / 1000))s \(Self.f($0.ms))ms" }.joined(separator: ", "))")
        lines.append(
            "reads: \(reader.log().map { "\($0.name)@\(Self.f($0.at / 1000))s+\(Self.f($0.ms))" }.joined(separator: " "))"
        )
        store.setPanelVisible(false)
        monitor.stop()
        store.hvfMachine.stopPolling()
        opened.close()

        print("== RigPanelLivePerf\n" + lines.joined(separator: "\n"))
    }

    // MARK: Measuring

    static func rendersAfterListing<Content: View>(_ monitor: RigMonitor, _ host: Host<Content>) async -> [Double] {
        var renders: [Double] = []
        for _ in 0..<5 {
            await monitor.read(.containers)
            renders.append(host.render())
        }
        return renders
    }

    static func ms(_ work: () async -> Void) async -> Double {
        let start = ContinuousClock.now
        await work()
        return Self.milliseconds(ContinuousClock.now - start)
    }

    nonisolated static func msSync(_ work: () -> Void) -> Double {
        let start = ContinuousClock.now
        work()
        return Self.milliseconds(ContinuousClock.now - start)
    }

    nonisolated static func milliseconds(_ duration: Duration) -> Double {
        Double(duration.components.seconds) * 1000 + Double(duration.components.attoseconds) / 1e15
    }

    static func f(_ value: Double) -> String { String(format: "%.1f", value) }

    static func summary(_ values: [Double]) -> String {
        guard !values.isEmpty else { return "—" }
        let sorted = values.sorted()
        return "median \(f(sorted[sorted.count / 2])) ms (min \(f(sorted[0])), max \(f(sorted[sorted.count - 1])))"
    }

    /// Lets the run loop serve the main queue for a while.
    static func idle(seconds: Double) async {
        let end = Date().addingTimeInterval(seconds)
        while Date() < end {
            try? await Task.sleep(for: .milliseconds(20))
        }
    }

    /// This thread's CPU time in seconds (user + system).
    static func mainThreadCPU() -> Double {
        var info = thread_basic_info()
        var count = mach_msg_type_number_t(MemoryLayout<thread_basic_info>.size / MemoryLayout<integer_t>.size)
        let thread = mach_thread_self()
        defer { mach_port_deallocate(mach_task_self_, thread) }
        let result = withUnsafeMutablePointer(to: &info) {
            $0.withMemoryRebound(to: integer_t.self, capacity: Int(count)) {
                thread_info(thread, thread_flavor_t(THREAD_BASIC_INFO), $0, &count)
            }
        }
        guard result == KERN_SUCCESS else { return 0 }
        return Double(info.user_time.seconds) + Double(info.user_time.microseconds) / 1e6
            + Double(info.system_time.seconds) + Double(info.system_time.microseconds) / 1e6
    }

    /// A view hosted in a window, rendered on demand.
    @MainActor final class Host<Content: View> {
        let hosting: NSHostingView<Content>
        let window: NSWindow
        private(set) var coldMs: Double = 0

        init(_ view: Content, width: CGFloat, height: CGFloat = 800) {
            let start = ContinuousClock.now
            hosting = NSHostingView(rootView: view)
            hosting.frame = NSRect(x: 0, y: 0, width: width, height: height)
            window = NSWindow(contentRect: hosting.frame, styleMask: [.borderless], backing: .buffered, defer: false)
            window.contentView = hosting
            window.orderBack(nil)
            hosting.layoutSubtreeIfNeeded()
            hosting.display()
            coldMs = RigPanelLivePerf.milliseconds(ContinuousClock.now - start)
        }

        var size: CGSize { hosting.fittingSize }

        func render() -> Double {
            RigPanelLivePerf.msSync {
                hosting.layoutSubtreeIfNeeded()
                hosting.display()
            }
        }

        func close() {
            window.orderOut(nil)
            window.contentView = nil
        }
    }
}

/// Waits for the main queue over 16 ms, sampled every 5 ms from another
/// thread, as (ms since `t0`, wait).
final class MainStallProbe: @unchecked Sendable {
    private let lock = NSLock()
    private var waits: [(at: Double, ms: Double)] = []
    private var running = true

    init(_ t0: ContinuousClock.Instant) {
        Thread.detachNewThread { [self] in
            while lock.withLock({ running }) {
                let sent = ContinuousClock.now
                let done = DispatchSemaphore(value: 0)
                DispatchQueue.main.async {
                    let waited = RigPanelLivePerf.milliseconds(ContinuousClock.now - sent)
                    if waited > 16 {
                        self.lock.withLock { self.waits.append((RigPanelLivePerf.milliseconds(sent - t0), waited)) }
                    }
                    done.signal()
                }
                done.wait()
                usleep(5000)
            }
        }
    }

    func stop() -> [(at: Double, ms: Double)] {
        lock.withLock {
            running = false
            return waits
        }
    }
}

/// The live reader, timed: what each call waited for the machine.
final class TimedRigReader: RigReading, @unchecked Sendable {
    let base: LiveRigReader
    private let lock = NSLock()
    private var spent: [Double] = []
    private var t0: ContinuousClock.Instant?
    private var events: [(name: String, at: Double, ms: Double)] = []

    init(_ base: LiveRigReader) { self.base = base }

    func reset() { lock.withLock { spent = [] } }
    func total() -> Double { lock.withLock { spent.reduce(0, +) } }
    func startLog(at t0: ContinuousClock.Instant) { lock.withLock { self.t0 = t0 } }
    func log() -> [(name: String, at: Double, ms: Double)] { lock.withLock { events } }

    private func timed<T>(_ name: String, _ work: () async throws -> T) async rethrows -> T {
        let start = ContinuousClock.now
        defer {
            let ms = RigPanelLivePerf.milliseconds(ContinuousClock.now - start)
            lock.withLock {
                spent.append(ms)
                if let t0 { events.append((name, RigPanelLivePerf.milliseconds(start - t0), ms)) }
            }
        }
        return try await work()
    }

    /// Changes the first container's status line on every listing, as the
    /// engine's "Up N minutes" does on a busy rig.
    var perturbListing: Bool {
        get { lock.withLock { perturb } }
        set { lock.withLock { perturb = newValue } }
    }
    private var perturb = false
    private var listings = 0

    func containers() async throws -> [RigContainer] {
        var listing = try await timed("containers") { try await base.containers() }
        let n: Int? = lock.withLock {
            guard perturb else { return nil }
            listings += 1
            return listings
        }
        if let n, !listing.isEmpty { listing[0].status += " (\(n))" }
        return listing
    }
    func capacity() async throws -> Micropod_V1_MachineCapacity {
        try await timed("capacity") { try await base.capacity() }
    }
    func updateStatus() async throws -> Micropod_V1_HVFUpdateStatus {
        try await timed("update") { try await base.updateStatus() }
    }
    func caches() async throws -> RigCacheReport { try await timed("caches") { try await base.caches() } }
    func metrics() async throws -> RigEngineMetrics { try await timed("metrics") { try await base.metrics() } }
    func version() async throws -> RigEngineVersion { try await timed("version") { try await base.version() } }
    func diskUsage() async throws -> RigDiskUsage { try await timed("df") { try await base.diskUsage() } }
    func stats(id: String) async throws -> RigStatsSample { try await timed("stats") { try await base.stats(id: id) } }
    func machineRecord() async throws -> RigMachineRecord {
        try await timed("record") { try await base.machineRecord() }
    }
    func engineReachable() async -> Bool { await base.engineReachable() }
    func logs(id: String, tail: Int) async throws -> String { try await base.logs(id: id, tail: tail) }
    func inspect(id: String) async throws -> Data { try await base.inspect(id: id) }
    func prune(_ request: Micropod_V1_PruneCachesRequest) async throws -> Micropod_V1_PruneCachesResponse {
        throw MicropodError.message("the perf harness never prunes")
    }
    func cacheHistory(after: UInt64) async throws -> RigCacheHistoryPage {
        try await timed("history") { try await base.cacheHistory(after: after) }
    }
    func engineStats(_ query: Micropod_V1_EngineStatsQuery) async throws -> Micropod_V1_EngineContainerStatsList {
        try await timed("engineStats") { try await base.engineStats(query) }
    }
    func engineContainerStats(id: String, _ query: Micropod_V1_EngineStatsQuery) async throws
        -> Micropod_V1_EngineContainerStatsReply
    {
        try await base.engineContainerStats(id: id, query)
    }
}
