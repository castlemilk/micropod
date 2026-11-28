import Darwin
import Foundation
import MicropodCore
import XCTest

@testable import MicropodRuntime

/// The guest watchdog without a VM: its config, the round classes, the
/// state machine on an injected clock, the fixed cadence with a probe that
/// takes its full timeout, the live probe against Unix listeners that
/// accept and never answer, and the records the watchdog keeps.
final class HVFGuestWatchdogTests: XCTestCase {
    private var root: URL!

    override func setUp() {
        // Short on purpose: run/docker.sock must fit sockaddr_un.
        root = URL(fileURLWithPath: "/tmp/mpwd-t-\(UUID().uuidString.prefix(8))")
    }

    override func tearDown() {
        try? FileManager.default.removeItem(at: root)
    }

    private var layout: HVFMachineLayout { HVFMachineLayout(root: root) }

    // MARK: Config

    func testConfigDefaultsPartialKeysAndValidation() throws {
        let defaults = HVFGuestWatchdogConfig()
        XCTAssertEqual(defaults.mode, .report, "the shipped default never signals the VMM")
        XCTAssertEqual(defaults.intervalSeconds, 10)
        XCTAssertEqual(defaults.hungAfterSeconds, 60)
        XCTAssertEqual(defaults.maxRestartsPerHour, 4)
        XCTAssertEqual(defaults.deadRounds, 6)
        XCTAssertNoThrow(try defaults.validate())

        let partial = try JSONDecoder().decode(HVFGuestWatchdogConfig.self, from: Data(#"{"mode":"restart"}"#.utf8))
        XCTAssertEqual(partial, HVFGuestWatchdogConfig(mode: .restart))
        XCTAssertThrowsError(
            try JSONDecoder().decode(HVFGuestWatchdogConfig.self, from: Data(#"{"mode":"kill"}"#.utf8))
        ) { XCTAssertTrue("\($0)".contains("off, report or restart"), "\($0)") }

        for bad in [
            HVFGuestWatchdogConfig(intervalSeconds: 1), HVFGuestWatchdogConfig(intervalSeconds: 61),
            HVFGuestWatchdogConfig(intervalSeconds: 10, hungAfterSeconds: 20),
            HVFGuestWatchdogConfig(hungAfterSeconds: 3601), HVFGuestWatchdogConfig(maxRestartsPerHour: 0),
        ] {
            XCTAssertThrowsError(try bad.validate(), "\(bad)")
        }
        // An interval that does not divide the threshold rounds the count up,
        // so the rounds still cover it.
        XCTAssertEqual(HVFGuestWatchdogConfig(intervalSeconds: 7, hungAfterSeconds: 60).deadRounds, 9)
    }

    func testMachineJSONCarriesTheWatchdogKeyOnlyWhenSet() throws {
        let file = root.appendingPathComponent("machine.json")
        try HVFMachineConfig().save(to: file)
        XCTAssertFalse(try String(contentsOf: file, encoding: .utf8).contains("watchdog"))
        XCTAssertNil(try HVFMachineConfig.load(from: file).watchdog)

        try HVFMachineConfig(watchdog: HVFGuestWatchdogConfig(mode: .restart, maxRestartsPerHour: 2)).save(to: file)
        XCTAssertEqual(
            try HVFMachineConfig.load(from: file).watchdog,
            HVFGuestWatchdogConfig(mode: .restart, maxRestartsPerHour: 2))

        try HVFFiles.writeAtomically(Data(#"{"watchdog":{"intervalSeconds":1}}"#.utf8), to: file)
        XCTAssertThrowsError(try HVFMachineConfig.load(from: file)) {
            XCTAssertTrue("\($0)".contains("intervalSeconds must be 2...60"), "\($0)")
        }
    }

    // MARK: Classification

    /// A `/healthz` body in micropod-vmm's own field order
    /// (vmm-core/src/telemetry.rs `render_health_json`).
    static func healthz(pid: Int32, state: String = "running", mmio: UInt64 = 1018, blkWrites: UInt64 = 7) -> String {
        #"{"pid":\#(pid),"state":"\#(state)","uptime_ms":787259.0,"ipa_granule":"16KiB","num_vcpus":16,"#
            + #""vcpus_online":16,"memory_mib":49152,"guest_ctrl_connected":true,"clock_sync_count":14,"#
            + #""last_clock_sync_unix_secs":1795900000,"host_phys_footprint_mib":17238.50,"#
            + #""host_peak_footprint_mib":19361.70,"balloon_reclaimed_mib":7318.00,"blk_read_ops":5707692,"#
            + #""blk_write_ops":\#(blkWrites),"blk_read_bytes":24884310016,"blk_write_bytes":50162311168,"#
            + #""fs_requests":120,"fs_bytes_read":0,"fs_nodes":3,"fs_nodes_peak":9,"fs_open_handles":1,"#
            + #""fs_keep_cache_hits":0,"fs_ro_cache_hits":0,"fs_ro_cache_misses":0,"fs_notify_events":0,"#
            + #""fs_notify_epoch_resets":0,"fs_errors":0,"net_tx_packets":55,"net_tx_bytes":9000,"#
            + #""net_rx_packets":66,"net_rx_bytes":12000,"published_binds":0,"published_conns":0,"#
            + #""mmio_exits":\#(mmio),"wfi_exits":0,"tracing_enabled":false,"sampled_unix_secs":1795900000}"#
    }

    func testTheHealthzReaderIsLenientButNeedsThePidStateAndMMIOExits() throws {
        let reading = try XCTUnwrap(HVFVMMActivityReading.parse(Data(Self.healthz(pid: 27016).utf8)))
        XCTAssertEqual(reading.pid, 27016)
        XCTAssertEqual(reading.state, "running")
        XCTAssertEqual(reading.counters["mmio_exits"], 1018)
        XCTAssertEqual(reading.counters["blk_read_ops"], 5_707_692)
        XCTAssertEqual(reading.counters["net_rx_packets"], 66)
        XCTAssertEqual(reading.counters["fs_requests"], 120)

        let fewer = try XCTUnwrap(
            HVFVMMActivityReading.parse(Data(#"{"pid":5,"state":"running","mmio_exits":9,"extra":[1]}"#.utf8)))
        XCTAssertEqual(fewer.counters["blk_write_ops"], 0, "a missing counter counts as 0")
        XCTAssertEqual(fewer.counters["mmio_exits"], 9)

        for body in [
            #"{"state":"running","mmio_exits":1}"#, #"{"pid":5,"mmio_exits":1}"#,
            #"{"pid":5,"state":"running"}"#, #"{"pid":5,"state":"running","mmio_exits":1,"blk_read_ops":-1}"#,
            #"{"pid":0,"state":"running","mmio_exits":1}"#, "not json", "[1,2]",
        ] {
            XCTAssertNil(HVFVMMActivityReading.parse(Data(body.utf8)), body)
        }
    }

    func testRoundClasses() {
        func reading(_ pid: Int32 = 7, state: String = "running", mmio: UInt64 = 100, fs: UInt64 = 5)
            -> HVFVMMActivityReading
        {
            var counters = Dictionary(uniqueKeysWithValues: HVFVMMActivityReading.counterKeys.map { ($0, UInt64(3)) })
            counters["mmio_exits"] = mmio
            counters["fs_requests"] = fs
            return HVFVMMActivityReading(pid: pid, state: state, counters: counters)
        }
        let classify = HVFGuestObservation.classify
        XCTAssertEqual(classify(true, nil, nil, 7).kind, .ok, "an answered ping needs no telemetry")
        let dead = classify(false, reading(), reading(), 7)
        XCTAssertEqual(dead.kind, .dead)
        XCTAssertEqual(dead.activity, 0)
        XCTAssertEqual(dead.deltas.count, 6)
        let silent = classify(false, reading(), reading(mmio: 121), 7)
        XCTAssertEqual(silent.kind, .silent)
        XCTAssertEqual(silent.deltas["mmio_exits"], 21)
        XCTAssertEqual(classify(false, reading(), reading(fs: 6), 7).kind, .silent)
        XCTAssertEqual(classify(false, nil, reading(), 7).kind, .blind)
        XCTAssertEqual(classify(false, reading(), nil, 7).kind, .blind)
        let stale = classify(false, reading(8), reading(8), 7)
        XCTAssertEqual(stale.kind, .blind, "a telemetry socket left by another VMM")
        XCTAssertTrue(stale.detail?.contains("pid 8") ?? false, "\(stale)")
        XCTAssertEqual(classify(false, reading(state: "shutting_down"), reading(), 7).kind, .blind)
        XCTAssertEqual(classify(false, reading(mmio: 10), reading(mmio: 9), 7).kind, .blind)
    }

    // MARK: State machine

    private let base = ContinuousClock.now

    /// A round that started `at` seconds in and took `takes` seconds.
    private func round(_ at: Double, _ kind: HVFGuestRoundClass, takes: Double = 5) -> HVFGuestRound {
        let deltas =
            kind == .dead
            ? Dictionary(uniqueKeysWithValues: HVFVMMActivityReading.counterKeys.map { ($0, UInt64(0)) }) : [:]
        return HVFGuestRound(
            slot: base + .milliseconds(Int(at * 1000)), finished: base + .milliseconds(Int((at + takes) * 1000)),
            observation: HVFGuestObservation(kind: kind, deltas: deltas))
    }

    /// Feeds `kinds` one interval apart from `start`; the decisions by round index.
    private func feed(
        _ watchdog: inout HVFGuestWatchdog, _ kinds: [HVFGuestRoundClass], from start: Double = 10,
        every interval: Double = 10
    ) -> [Int: HVFGuestWatchdog.Decision] {
        var decisions: [Int: HVFGuestWatchdog.Decision] = [:]
        for (index, kind) in kinds.enumerated() {
            if let decision = watchdog.observe(round(start + Double(index) * interval, kind)).decision {
                decisions[index] = decision
            }
        }
        return decisions
    }

    func testSixDeadRoundsRestartOnTheSixth() {
        var watchdog = HVFGuestWatchdog(config: HVFGuestWatchdogConfig(mode: .restart))
        let decisions = feed(&watchdog, Array(repeating: .dead, count: 6))
        XCTAssertEqual(Array(decisions.keys), [5])
        let decision = try? XCTUnwrap(decisions[5])
        XCTAssertEqual(decision?.kind, .restart)
        XCTAssertEqual(decision?.rounds, 6)
        XCTAssertEqual(decision?.seconds, 55, "the first dead round's start to the sixth one's end")
        XCTAssertEqual(decision?.classes, ["dead": 6])
        XCTAssertEqual(decision?.deltas["mmio_exits"], 0)
        XCTAssertEqual(watchdog.health, .hung)
    }

    func testAnyOtherRoundBetweenDeadOnesStartsTheStreakOver() {
        for other: HVFGuestRoundClass in [.ok, .silent, .blind, .paused] {
            var watchdog = HVFGuestWatchdog(config: HVFGuestWatchdogConfig(mode: .restart))
            let kinds =
                Array(repeating: HVFGuestRoundClass.dead, count: 5) + [other]
                + Array(repeating: .dead, count: 6)
            XCTAssertEqual(Array(feed(&watchdog, kinds).keys), [11], "\(other) resets the streak")
        }
    }

    func testSilentAndBlindNeverRestartHoweverLong() {
        for kind: HVFGuestRoundClass in [.silent, .blind, .paused] {
            var watchdog = HVFGuestWatchdog(config: HVFGuestWatchdogConfig(mode: .restart))
            XCTAssertTrue(feed(&watchdog, Array(repeating: kind, count: 400)).isEmpty, "\(kind)")
            XCTAssertEqual(watchdog.health, kind == .paused ? .frozen : .unresponsive)
        }
    }

    func testAGapLongerThanThreeIntervalsStartsTheStreakOver() {
        var watchdog = HVFGuestWatchdog(config: HVFGuestWatchdogConfig(mode: .restart))
        XCTAssertTrue(feed(&watchdog, Array(repeating: .dead, count: 5), from: 10).isEmpty)
        // The Mac slept: the next round comes 31 s after the last.
        let after = feed(&watchdog, Array(repeating: .dead, count: 6), from: 50 + 31)
        XCTAssertEqual(Array(after.keys), [5], "the 5 rounds before the gap do not count")

        // A skipped slot (a round that overran) is no gap.
        var skipping = HVFGuestWatchdog(config: HVFGuestWatchdogConfig(mode: .restart))
        let decisions = feed(&skipping, Array(repeating: .dead, count: 6), every: 20)
        XCTAssertEqual(Array(decisions.keys), [5])
    }

    func testRoundsFasterThanTheCadenceDoNotDecideEarly() {
        var watchdog = HVFGuestWatchdog(config: HVFGuestWatchdogConfig(mode: .restart))
        let decisions = feed(&watchdog, Array(repeating: .dead, count: 12), every: 5)
        XCTAssertEqual(
            Array(decisions.keys), [10], "6 rounds 5 s apart cover 35 s of slots; it takes 11 to cover 60 s")
    }

    func testTheCapSuppressesTheFifthRestartUntilTheWindowSlides() {
        var watchdog = HVFGuestWatchdog(config: HVFGuestWatchdogConfig(mode: .restart))
        var start = 10.0
        for _ in 0..<4 {
            let decisions = feed(&watchdog, Array(repeating: .dead, count: 6), from: start)
            XCTAssertEqual(decisions[5]?.kind, .restart)
            watchdog.recordRestart(at: base + .seconds(Int(start) + 60))
            watchdog.rearm()  // the relaunched VMM
            start += 120
        }
        let capped = feed(&watchdog, Array(repeating: .dead, count: 6), from: start)
        XCTAssertEqual(capped[5]?.kind, .suppressed)
        XCTAssertEqual(capped[5]?.restartsInLastHour, 4)
        // An hour after the first restart (at 70 s), one slot is free again.
        let later = feed(&watchdog, Array(repeating: .dead, count: 6), from: 70 + 3600 - 55)
        XCTAssertEqual(later[5]?.kind, .restart)
        XCTAssertEqual(later[5]?.restartsInLastHour, 3)
    }

    func testReportModeOnlyEverWouldRestart() {
        var watchdog = HVFGuestWatchdog(config: HVFGuestWatchdogConfig(mode: .report, maxRestartsPerHour: 1))
        let decisions = feed(&watchdog, Array(repeating: .dead, count: 60))
        XCTAssertEqual(decisions.count, 10, "one decision per full streak")
        XCTAssertTrue(decisions.values.allSatisfy { $0.kind == .wouldRestart })
    }

    func testANewThresholdStartsTheStreakOverAndAModeChangeDoesNot() {
        var watchdog = HVFGuestWatchdog(config: HVFGuestWatchdogConfig(mode: .report))
        XCTAssertTrue(feed(&watchdog, Array(repeating: .dead, count: 5)).isEmpty)
        watchdog.reconfigure(HVFGuestWatchdogConfig(mode: .restart))
        XCTAssertEqual(watchdog.observe(round(60, .dead)).decision?.kind, .restart)

        XCTAssertTrue(feed(&watchdog, Array(repeating: .dead, count: 5), from: 70).isEmpty)
        watchdog.reconfigure(HVFGuestWatchdogConfig(mode: .restart, hungAfterSeconds: 90))
        XCTAssertTrue(feed(&watchdog, Array(repeating: .dead, count: 8), from: 120).isEmpty)
        XCTAssertNotNil(watchdog.observe(round(200, .dead)).decision, "9 new rounds for 90 s")
    }

    func testHealthAndTheNotesSupervisorLogGets() {
        var watchdog = HVFGuestWatchdog(config: HVFGuestWatchdogConfig(mode: .restart))
        var step = watchdog.observe(round(10, .ok))
        XCTAssertEqual(step.health, .ok)
        XCTAssertTrue(step.healthChanged)
        XCTAssertTrue(step.notes.isEmpty)
        XCTAssertFalse(watchdog.observe(round(20, .ok)).healthChanged, "state.json is written on a change only")

        step = watchdog.observe(round(30, .silent))
        XCTAssertEqual(step.health, .unresponsive)
        XCTAssertEqual(step.notes.count, 1)
        XCTAssertTrue(step.notes[0].hasPrefix("first failed round: silent"), "\(step.notes)")
        var notes: [String] = []
        for at in stride(from: 40.0, through: 100, by: 10) { notes += watchdog.observe(round(at, .blind)).notes }
        XCTAssertEqual(notes.count, 1, "one line a minute while failing: \(notes)")
        XCTAssertTrue(notes[0].contains("silent 1, blind"), notes[0])

        step = watchdog.observe(round(110, .ok))
        XCTAssertEqual(step.health, .ok)
        XCTAssertEqual(step.notes.count, 1)
        XCTAssertTrue(step.notes[0].contains("answered _ping again after 80 s"), step.notes[0])

        XCTAssertEqual(watchdog.observe(round(120, .paused)).health, .frozen)
    }

    // MARK: Cadence

    func testAProbeThatTakesItsFullTimeoutStillRunsOneRoundEveryInterval() async {
        // A failing round: /healthz 2 s, _ping 5 s, /healthz 2 s.
        let starts = await rounds(taking: .seconds(9), until: .seconds(60))
        XCTAssertEqual(starts, [10, 20, 30, 40, 50, 60], "6 rounds in 60 s, so 6 dead rounds decide at about 60 s")
    }

    func testARoundThatOverrunsSkipsToTheNextSlotAndNeverOverlaps() async {
        let starts = await rounds(taking: .seconds(15), until: .seconds(90))
        XCTAssertEqual(starts, [10, 30, 50, 70, 90])
    }

    func testANewIntervalStartsTheCadenceFromThatRound() async {
        let clock = VirtualWatchdogClock()
        let interval = Locked(10)
        let starts = Locked<[Int]>([])
        await HVFGuestProbeLoop.run(
            clock: clock, settings: { HVFGuestWatchdogConfig(intervalSeconds: interval.value) },
            round: { slot, config in
                let at = HVFGuestWatchdog.seconds(slot - clock.base)
                starts.mutate { $0.append(at) }
                XCTAssertEqual(config.intervalSeconds, interval.value)
                if at == 20 { interval.set(4) }
                clock.advance(.seconds(1))
                return at < 32
            })
        XCTAssertEqual(starts.value, [10, 20, 30, 34], "the old interval set the slot at 30 s; then every 4 s")
    }

    /// Round start times (seconds on a virtual clock) of a probe that takes `takes`.
    private func rounds(taking takes: Duration, until end: Duration) async -> [Int] {
        let clock = VirtualWatchdogClock()
        let starts = Locked<[Int]>([])
        let busy = Locked(false)
        await HVFGuestProbeLoop.run(
            clock: clock, settings: { HVFGuestWatchdogConfig() },
            round: { slot, _ in
                XCTAssertFalse(busy.value, "rounds never overlap")
                busy.set(true)
                starts.mutate { $0.append(HVFGuestWatchdog.seconds(slot - clock.base)) }
                XCTAssertEqual(clock.now, slot, "a round starts on its slot")
                clock.advance(takes)
                busy.set(false)
                return slot - clock.base < end
            })
        return starts.value
    }

    // MARK: Settings

    func testSettingsFollowMachineJSONAndKeepTheLastGoodValue() throws {
        let file = layout.config
        let log = LogRecorder()
        let settings = HVFGuestWatchdogSettings(
            file: file, initial: HVFGuestWatchdogConfig(), override: nil, log: { log.append($0) })
        XCTAssertEqual(
            settings.current(), HVFGuestWatchdogConfig(), "no machine.json: what the supervisor started with")

        try HVFMachineConfig(watchdog: HVFGuestWatchdogConfig(mode: .restart)).save(to: file)
        XCTAssertEqual(settings.current().mode, .restart)
        try HVFMachineConfig(watchdog: HVFGuestWatchdogConfig(mode: .off)).save(to: file)
        XCTAssertEqual(settings.current().mode, .off, "read again once the file changed")

        try HVFFiles.writeAtomically(Data(#"{"watchdog":{"mode":"sometimes"}}"#.utf8), to: file)
        XCTAssertEqual(settings.current().mode, .off, "a file that does not load keeps the last good value")
        XCTAssertEqual(settings.current().mode, .off)
        XCTAssertEqual(log.lines.filter { $0.contains("does not load") }.count, 1, "logged once: \(log.lines)")

        try HVFMachineConfig().save(to: file)
        XCTAssertEqual(settings.current(), HVFGuestWatchdogConfig(), "no key: the defaults")

        let pinned = HVFGuestWatchdogSettings(
            file: file, initial: HVFGuestWatchdogConfig(), override: .off, log: { _ in })
        try HVFMachineConfig(watchdog: HVFGuestWatchdogConfig(mode: .restart, intervalSeconds: 5)).save(to: file)
        XCTAssertEqual(pinned.current(), HVFGuestWatchdogConfig(mode: .off, intervalSeconds: 5), "the override wins")
    }

    // MARK: Live probe

    /// Live probe paths under a short directory (sockaddr_un).
    private func socketPaths() throws -> (docker: URL, telemetry: URL) {
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
        return (root.appendingPathComponent("d.sock"), root.appendingPathComponent("t.sock"))
    }

    private func liveProbe(_ docker: URL, _ telemetry: URL) -> HVFLiveGuestProbe {
        HVFLiveGuestProbe(
            dockerSocket: docker, telemetrySocket: telemetry, consoleLog: root.appendingPathComponent("console.log"),
            logsDirectory: root.appendingPathComponent("logs"), pingTimeout: .seconds(1),
            telemetryTimeout: .milliseconds(500))
    }

    func testTheLiveProbeAgainstAnEngineThatAcceptsAndNeverAnswers() async throws {
        let (docker, telemetry) = try socketPaths()
        let engine = try UnixStubServer(path: docker.path, behavior: .silent)
        defer { engine.stop() }
        let probe = liveProbe(docker, telemetry)

        // Frozen counters: the 28 Nov signature.
        var vmm = try UnixStubServer(path: telemetry.path, behavior: .http { _ in (200, Self.healthz(pid: 4321)) })
        var started = ContinuousClock.now
        let dead = await probe.round(vmmPID: 4321)
        XCTAssertEqual(dead.kind, .dead, "\(dead)")
        XCTAssertLessThan(ContinuousClock.now - started, .seconds(3), "the ping gives up at its 1 s timeout")
        XCTAssertEqual(vmm.requests.count, 2, "/healthz before and after the failed ping")
        XCTAssertTrue(vmm.requests.allSatisfy { $0.hasPrefix("GET /healthz HTTP/1.1") }, "\(vmm.requests)")
        vmm.stop()

        // Moving counters: a busy engine, not a dead guest.
        let count = Locked<UInt64>(1000)
        vmm = try UnixStubServer(
            path: telemetry.path,
            behavior: .http { _ in
                (200, Self.healthz(pid: 4321, mmio: count.mutate { $0 += 21 }))
            })
        let silent = await probe.round(vmmPID: 4321)
        XCTAssertEqual(silent.kind, .silent, "\(silent)")
        XCTAssertEqual(silent.deltas["mmio_exits"], 21)
        vmm.stop()

        // A stale socket from another VMM, a payload without a pid, nobody.
        vmm = try UnixStubServer(path: telemetry.path, behavior: .http { _ in (200, Self.healthz(pid: 999)) })
        let stale = await probe.round(vmmPID: 4321)
        XCTAssertEqual(stale.kind, .blind, "\(stale)")
        vmm.stop()
        vmm = try UnixStubServer(
            path: telemetry.path, behavior: .http { _ in (200, #"{"state":"running","mmio_exits":5}"#) })
        let pidless = await probe.round(vmmPID: 4321)
        XCTAssertEqual(pidless.kind, .blind, "\(pidless)")
        vmm.stop()
        let nobody = await probe.round(vmmPID: 4321)
        XCTAssertEqual(nobody.kind, .blind, "\(nobody)")
        XCTAssertTrue(nobody.detail?.contains("no valid /healthz") ?? false, "\(nobody)")

        // A telemetry listener that never answers either: each read stops at its deadline.
        vmm = try UnixStubServer(path: telemetry.path, behavior: .silent)
        started = ContinuousClock.now
        let unanswered = await probe.round(vmmPID: 4321)
        XCTAssertEqual(unanswered.kind, .blind, "\(unanswered)")
        XCTAssertLessThan(ContinuousClock.now - started, .milliseconds(3500), "0.5 s + 1 s + 0.5 s, and margin")
        vmm.stop()
        let answered = await probe.ping()
        XCTAssertFalse(answered)
    }

    func testTheLiveProbeSeesAnAnsweringEngine() async throws {
        let (docker, telemetry) = try socketPaths()
        let engine = try UnixStubServer(path: docker.path, behavior: .http { _ in (200, "OK") })
        defer { engine.stop() }
        let vmm = try UnixStubServer(path: telemetry.path, behavior: .http { _ in (200, Self.healthz(pid: 4321)) })
        defer { vmm.stop() }
        let probe = liveProbe(docker, telemetry)
        let observation = await probe.round(vmmPID: 4321)
        XCTAssertEqual(observation.kind, .ok)
        XCTAssertEqual(vmm.requests.count, 1, "no second reading after an answer")
        let answered = await probe.ping()
        XCTAssertTrue(answered)
        XCTAssertEqual(engine.requests.count, 2)
        XCTAssertTrue(engine.requests.allSatisfy { $0.contains("/_ping") }, "\(engine.requests)")
    }

    func testTheHTTPReaderReturnsOnlyAWhole200Answer() async throws {
        let (_, telemetry) = try socketPaths()
        let stub = try UnixStubServer(path: telemetry.path, behavior: .http { _ in (404, "not found\n") })
        defer { stub.stop() }
        let notFound = await HVFUnixHTTP.get(telemetry.path, "/healthz", timeout: .seconds(1))
        XCTAssertNil(notFound, "only a 200 has a body")
        let missing = await HVFUnixHTTP.get(
            root.appendingPathComponent("none.sock").path, "/healthz", timeout: .seconds(1))
        XCTAssertNil(missing)
        XCTAssertEqual(
            HVFUnixHTTP.body(of: Data("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nOKextra".utf8), complete: false),
            Data("OK".utf8))
        XCTAssertNil(HVFUnixHTTP.body(of: Data("HTTP/1.1 200 OK\r\nContent-Length: 9\r\n\r\nOK".utf8), complete: true))
    }

    // MARK: Records

    func testEvidenceIsPrivateAndOnlyTheNewestFiveAreKept() throws {
        let logs = root.appendingPathComponent("logs")
        let console = root.appendingPathComponent("console.log")
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
        try Data(repeating: UInt8(ascii: "x"), count: 30 << 10).write(to: console)
        var saved: [URL] = []
        for second in 0..<7 {
            let at = Date(timeIntervalSince1970: 1_795_900_000 + Double(second / 2))
            saved.append(
                try XCTUnwrap(
                    HVFGuestEvidence.save(
                        in: logs, at: at, note: "decision \(second)", metrics: Data("m 1\n".utf8), consoleLog: console))
            )
        }
        let left = try FileManager.default.contentsOfDirectory(atPath: logs.path).filter { $0.hasPrefix("hang-") }
            .sorted()
        XCTAssertEqual(left.count, 5)
        XCTAssertEqual(Set(left), Set(saved.suffix(5).map(\.lastPathComponent)), "the oldest two are gone")
        let newest = try XCTUnwrap(saved.last)
        var info = stat()
        XCTAssertEqual(stat(newest.path, &info), 0)
        XCTAssertEqual(info.st_mode & 0o777, 0o700)
        XCTAssertEqual(try Data(contentsOf: newest.appendingPathComponent("console-tail.log")).count, 20 << 10)
        XCTAssertEqual(try String(contentsOf: newest.appendingPathComponent("metrics.txt"), encoding: .utf8), "m 1\n")
        XCTAssertEqual(
            try String(contentsOf: newest.appendingPathComponent("decision.txt"), encoding: .utf8), "decision 6\n")
    }

    func testIncidentsAreOneJSONLineEach() throws {
        let file = root.appendingPathComponent("logs/incidents.log")
        XCTAssertTrue(HVFGuestIncidents.append(["event": "would-restart", "rounds": 6], to: file))
        XCTAssertTrue(HVFGuestIncidents.append(["event": "restart", "vmmPID": 9000], to: file))
        let lines = try String(contentsOf: file, encoding: .utf8).split(separator: "\n")
        XCTAssertEqual(lines, [#"{"event":"would-restart","rounds":6}"#, #"{"event":"restart","vmmPID":9000}"#])
    }

    func testTheStatusLine() {
        var state = HVFMachineState(phase: .running, supervisorPID: 1, vmmPID: 2)
        XCTAssertNil(HVFGuestWatchdog.statusLine(state: state, supervisorAlive: true), "an older supervisor")
        state.watchdogMode = "report"
        state.watchdogRestarts = 0
        state.health = "ok"
        state.healthSince = Date(timeIntervalSince1970: 1_795_900_000)
        XCTAssertEqual(
            HVFGuestWatchdog.statusLine(state: state, supervisorAlive: true),
            "report; guest ok since 2026-11-28T21:06:40Z; 0 watchdog restarts")
        state.watchdogMode = "restart"
        state.watchdogRestarts = 1
        state.lastWatchdogRestartAt = Date(timeIntervalSince1970: 1_795_900_060)
        XCTAssertEqual(
            HVFGuestWatchdog.statusLine(state: state, supervisorAlive: false),
            "restart; 1 watchdog restart, last 2026-11-28T21:07:40Z")
    }
}

// MARK: - Fakes

extension HVFGuestObservation {
    static let deadRound = HVFGuestObservation(
        kind: .dead, deltas: Dictionary(uniqueKeysWithValues: HVFVMMActivityReading.counterKeys.map { ($0, UInt64(0)) })
    )
}

final class Locked<Value: Sendable>: @unchecked Sendable {
    private let lock = NSLock()
    private var stored: Value
    init(_ value: Value) { stored = value }
    var value: Value { lock.withLock { stored } }
    func set(_ value: Value) { lock.withLock { stored = value } }
    @discardableResult
    func mutate(_ change: (inout Value) -> Void) -> Value {
        lock.withLock {
            change(&stored)
            return stored
        }
    }
}

/// Virtual time: a sleep moves the clock to its deadline at once (after
/// `realSleep` of real time, so a loop on it never spins).
final class VirtualWatchdogClock: HVFWatchdogClock, @unchecked Sendable {
    let base = ContinuousClock.now
    private let lock = NSLock()
    private var offset: Duration = .zero
    let realSleep: Duration

    init(realSleep: Duration = .zero) { self.realSleep = realSleep }

    var now: ContinuousClock.Instant { lock.withLock { base + offset } }
    func advance(_ duration: Duration) { lock.withLock { offset += duration } }

    func sleep(until deadline: ContinuousClock.Instant) async throws {
        try Task.checkCancellation()
        if realSleep > .zero { try await Task.sleep(for: realSleep) } else { await Task.yield() }
        lock.withLock { offset = max(offset, deadline - base) }
        try Task.checkCancellation()
    }
}

/// A Unix listener for the live probe: `.silent` accepts and never
/// answers (a hung guest behind the VMM's relay); `.http` answers each
/// request line with a status and body.
final class UnixStubServer: @unchecked Sendable {
    enum Behavior {
        case silent
        case http(@Sendable (String) -> (Int, String))
    }

    let path: String
    private let fd: Int32
    private let lock = NSLock()
    private var stopping = false
    private var held: [Int32] = []
    private var seen: [String] = []
    private let done = DispatchSemaphore(value: 0)

    init(path: String, behavior: Behavior) throws {
        self.path = path
        unlink(path)
        fd = socket(AF_UNIX, SOCK_STREAM, 0)
        guard fd >= 0 else { throw MicropodError.message("socket: \(errno)") }
        var addr = sockaddr_un()
        addr.sun_family = sa_family_t(AF_UNIX)
        withUnsafeMutableBytes(of: &addr.sun_path) { raw in
            raw.copyBytes(from: path.utf8)
            raw[path.utf8.count] = 0
        }
        let bound = withUnsafePointer(to: &addr) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                bind(fd, $0, socklen_t(MemoryLayout<sockaddr_un>.size))
            }
        }
        guard bound == 0, listen(fd, 16) == 0 else {
            close(fd)
            throw MicropodError.message("bind/listen \(path): \(errno)")
        }
        Thread.detachNewThread { [self] in serve(behavior) }
    }

    /// The request lines it read, in order.
    var requests: [String] { lock.withLock { seen } }

    func stop() {
        guard
            lock.withLock({ () -> Bool in
                defer { stopping = true }
                return !stopping
            })
        else { return }
        done.wait()
        for client in lock.withLock({ held }) { close(client) }
        close(fd)
        unlink(path)
    }

    private func serve(_ behavior: Behavior) {
        defer { done.signal() }
        while !lock.withLock({ stopping }) {
            var poller = pollfd(fd: fd, events: Int16(POLLIN), revents: 0)
            guard poll(&poller, 1, 10) > 0 else { continue }
            let client = accept(fd, nil, nil)
            guard client >= 0 else { continue }
            switch behavior {
            case .silent:
                lock.withLock { held.append(client) }
            case .http(let respond):
                var tv = timeval(tv_sec: 2, tv_usec: 0)
                setsockopt(client, SOL_SOCKET, SO_RCVTIMEO, &tv, socklen_t(MemoryLayout<timeval>.size))
                var one: Int32 = 1
                setsockopt(client, SOL_SOCKET, SO_NOSIGPIPE, &one, socklen_t(MemoryLayout<Int32>.size))
                var request = Data()
                var buffer = [UInt8](repeating: 0, count: 4096)
                while request.range(of: Data("\r\n\r\n".utf8)) == nil {
                    let n = read(client, &buffer, buffer.count)
                    guard n > 0 else { break }
                    request.append(contentsOf: buffer[0..<n])
                }
                let line = String(decoding: request, as: UTF8.self).components(separatedBy: "\r\n").first ?? ""
                lock.withLock { seen.append(line) }
                let (status, body) = respond(line)
                let answer =
                    "HTTP/1.1 \(status) \(status == 200 ? "OK" : "Not Found")\r\nContent-Type: application/json\r\n"
                    + "Content-Length: \(body.utf8.count)\r\nConnection: close\r\n\r\n\(body)"
                _ = HVFFiles.writeBestEffort(Data(answer.utf8), to: client)
                close(client)
            }
        }
    }
}
