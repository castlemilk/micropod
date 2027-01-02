import Darwin
import Foundation
import MicropodCore
import XCTest

@testable import MicropodRuntime

/// The guest watchdog without a VM: its config, the round classes, the
/// state machine on an injected clock, the fixed cadence with a probe that
/// takes its full timeout, the live probe against Unix listeners that
/// accept and never answer, and the supervisor over a scripted probe and
/// the fake VMM of `HVFMachineTests`.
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

    func testStalledEngineLockRoundsEscalateToHungAndLiveProbeDetects503() async throws {
        var watchdog = HVFGuestWatchdog(config: HVFGuestWatchdogConfig(mode: .restart))
        let decisions = feed(&watchdog, Array(repeating: .stalled, count: 6))
        XCTAssertEqual(decisions.count, 1)
        let decision = try XCTUnwrap(decisions.values.first)
        XCTAssertEqual(decision.kind, .restart)
        XCTAssertEqual(watchdog.health, .hung)
        XCTAssertTrue(decision.summary.contains("engine state lock stalled"), decision.summary)

        let dir = URL(fileURLWithPath: "/tmp/mp-wd-\(UUID().uuidString.prefix(8))")
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: dir) }
        let docker = dir.appendingPathComponent("d.sock")
        let telemetry = dir.appendingPathComponent("t.sock")
        let engine = try UnixStubServer(
            path: docker.path,
            behavior: .http { _ in (503, #"{"message":"engine state lock stalled"}"#) })
        defer { engine.stop() }
        let vmm = try UnixStubServer(
            path: telemetry.path,
            behavior: .http { _ in (200, #"{"pid":42,"state":"running","mmio_exits":999}"#) })
        defer { vmm.stop() }

        let probe = HVFLiveGuestProbe(
            dockerSocket: docker, telemetrySocket: telemetry,
            consoleLog: dir.appendingPathComponent("console.log"), logsDirectory: dir,
            pingTimeout: .seconds(5), telemetryTimeout: .seconds(2))
        let observation = await probe.round(vmmPID: 42)
        XCTAssertEqual(observation.kind, .stalled)
        XCTAssertEqual(observation.detail, "engine state lock stalled")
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

    func testARoundAfterALateWakeStartsOnItsOwnSlotAndTheGapStartsTheStreakOver() async {
        // The Mac slept through the sixth slot: that sleep comes back an hour late.
        let clock = VirtualWatchdogClock()
        clock.oversleep(call: 6, by: .seconds(3600))
        let watchdog = Locked(HVFGuestWatchdog(config: HVFGuestWatchdogConfig(mode: .restart)))
        let rounds = Locked<[[Int]]>([])
        let decisions = Locked<[Int: HVFGuestWatchdog.Decision]>([:])
        let notes = Locked<[String]>([])
        await HVFGuestProbeLoop.run(
            clock: clock, settings: { HVFGuestWatchdogConfig(mode: .restart) },
            round: { slot, _ in
                let start = clock.now
                var step: HVFGuestWatchdog.Step?
                watchdog.mutate {
                    step = $0.observe(HVFGuestRound(slot: slot, finished: start, observation: .deadRound))
                }
                let index =
                    rounds.mutate {
                        $0.append([
                            HVFGuestWatchdog.seconds(slot - clock.base), HVFGuestWatchdog.seconds(start - clock.base),
                        ])
                    }.count - 1
                if let decision = step?.decision { decisions.mutate { $0[index] = decision } }
                notes.mutate { $0 += step?.notes ?? [] }
                return index < 10
            })
        XCTAssertEqual(
            rounds.value,
            [[10, 10], [20, 20], [30, 30], [40, 40], [50, 50]]
                + stride(from: 3660, through: 3710, by: 10).map { [$0, $0] },
            "the round after the wake waits for the next slot, so its slot is when it started")
        XCTAssertEqual(Array(decisions.value.keys), [10], "5 dead rounds, an hour asleep and 1 more are no hang")
        XCTAssertEqual(decisions.value[10]?.rounds, 6)
        XCTAssertEqual(decisions.value[10]?.seconds, 50)
        XCTAssertTrue(
            notes.value.contains { $0.hasPrefix("3610 s between two rounds") && $0.contains("the 5 dead rounds") },
            "\(notes.value)")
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

    /// A probe whose reads expect an answer: their timeouts are failure
    /// bounds that end as soon as the stub answers. Pass short ones only
    /// where nothing answers and the timeout is what ends the read.
    private func liveProbe(
        _ docker: URL, _ telemetry: URL, pingTimeout: Duration = .seconds(30),
        telemetryTimeout: Duration = .seconds(30)
    ) -> HVFLiveGuestProbe {
        HVFLiveGuestProbe(
            dockerSocket: docker, telemetrySocket: telemetry, consoleLog: root.appendingPathComponent("console.log"),
            logsDirectory: root.appendingPathComponent("logs"), pingTimeout: pingTimeout,
            telemetryTimeout: telemetryTimeout)
    }

    func testTheLiveProbeAgainstAnEngineThatAcceptsAndNeverAnswers() async throws {
        let (docker, telemetry) = try socketPaths()
        let engine = try UnixStubServer(path: docker.path, behavior: .silent)
        defer { engine.stop() }
        // The ping never answers here, so its 1 s timeout is what ends it;
        // the telemetry stub answers, so its reads get failure bounds.
        let probe = liveProbe(docker, telemetry, pingTimeout: .seconds(1))

        // Frozen counters: the 28 Nov signature.
        var vmm = try UnixStubServer(path: telemetry.path, behavior: .http { _ in (200, Self.healthz(pid: 4321)) })
        var started = ContinuousClock.now
        let dead = await probe.round(vmmPID: 4321)
        XCTAssertEqual(dead.kind, .dead, "\(dead)")
        // A ping without its deadline would hold on the silent engine until
        // the test stops it.
        XCTAssertLessThan(ContinuousClock.now - started, .seconds(30), "the ping gives up at its 1 s timeout")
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

        // A telemetry listener that never answers either: each read stops at
        // its deadline (0.5 s + 1 s + 0.5 s). A read without one would hold
        // on the silent listener until the test stops it.
        let short = liveProbe(docker, telemetry, pingTimeout: .seconds(1), telemetryTimeout: .milliseconds(500))
        vmm = try UnixStubServer(path: telemetry.path, behavior: .silent)
        started = ContinuousClock.now
        let unanswered = await short.round(vmmPID: 4321)
        XCTAssertEqual(unanswered.kind, .blind, "\(unanswered)")
        XCTAssertLessThan(ContinuousClock.now - started, .seconds(30), "each read stops at its deadline")
        vmm.stop()
        let answered = await short.ping()
        XCTAssertFalse(answered)
    }

    func testAPingThatFailsAtOnceIsBlindNotDead() async throws {
        let (docker, telemetry) = try socketPaths()
        // A busy guest at the rig's lowest rate under load, 15 MMIO exits a
        // second: two readings a millisecond apart still show no change.
        let begun = ContinuousClock.now
        let vmm = try UnixStubServer(
            path: telemetry.path,
            behavior: .http { _ in
                (200, Self.healthz(pid: 4321, mmio: 1000 + UInt64(15 * ((ContinuousClock.now - begun) / .seconds(1)))))
            })
        defer { vmm.stop() }
        // `.blind` needs the failing ping back before half its timeout: 20 s
        // leaves a busy machine 10 s for a failure that takes microseconds.
        let probe = liveProbe(docker, telemetry, pingTimeout: .seconds(20))

        // No docker.sock: the ping fails before it connects.
        var started = ContinuousClock.now
        let missing = await probe.round(vmmPID: 4321)
        XCTAssertLessThan(ContinuousClock.now - started, .seconds(10), "nothing waits on a missing socket")
        XCTAssertEqual(missing.kind, .blind, "\(missing)")
        XCTAssertTrue(missing.detail?.contains("before half its") ?? false, "\(missing)")

        // A socket file nobody listens on: the connect is refused.
        let fd = Darwin.socket(AF_UNIX, SOCK_STREAM, 0)
        defer { Darwin.close(fd) }
        var addr = sockaddr_un()
        addr.sun_family = sa_family_t(AF_UNIX)
        withUnsafeMutableBytes(of: &addr.sun_path) { raw in
            raw.copyBytes(from: docker.path.utf8)
            raw[docker.path.utf8.count] = 0
        }
        let bound = withUnsafePointer(to: &addr) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                Darwin.bind(fd, $0, socklen_t(MemoryLayout<sockaddr_un>.size))
            }
        }
        XCTAssertEqual(bound, 0)
        started = ContinuousClock.now
        let refused = await probe.round(vmmPID: 4321)
        XCTAssertLessThan(ContinuousClock.now - started, .seconds(10))
        XCTAssertEqual(refused.kind, .blind, "\(refused)")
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
        // Failure bounds: the 404 and the missing socket both answer at once.
        let notFound = await HVFUnixHTTP.get(telemetry.path, "/healthz", timeout: .seconds(30))
        XCTAssertNil(notFound, "only a 200 has a body")
        let missing = await HVFUnixHTTP.get(
            root.appendingPathComponent("none.sock").path, "/healthz", timeout: .seconds(30))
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

    // MARK: Supervisor

    private func supervisor(
        _ launcher: FakeLauncher, probe: ScriptedGuestProbe, override: HVFGuestWatchdogMode? = nil,
        watchdog: HVFGuestWatchdogConfig? = nil, policy: HVFSupervisorPolicy = .fast,
        log: LogRecorder = LogRecorder()
    ) -> HVFMachineSupervisor {
        HVFMachineSupervisor(
            layout: layout, config: HVFMachineConfig(watchdog: watchdog), policy: policy, launcher: launcher,
            inspector: FakeInspector(), readiness: { _ in launcher.currentIsReady }, log: { log.append($0) },
            pid: 4242, guestProbe: probe, watchdogClock: VirtualWatchdogClock(realSleep: .milliseconds(1)),
            watchdogOverride: override)
    }

    private func state() throws -> HVFMachineState { try XCTUnwrap(try HVFMachineState.load(from: layout.state)) }

    private func incidents() -> [[String: Any]] {
        guard let text = try? String(contentsOf: layout.incidentsLog, encoding: .utf8) else { return [] }
        return text.split(separator: "\n").compactMap {
            try? JSONSerialization.jsonObject(with: Data($0.utf8)) as? [String: Any]
        }
    }

    private func incidentEvents() -> [String] { incidents().compactMap { $0["event"] as? String } }

    /// Polls until `condition` holds. `timeout` is a failure bound only.
    private func waitFor(_ what: String, timeout: Duration = .seconds(60), _ condition: () throws -> Bool) async throws
    {
        let deadline = ContinuousClock.now + timeout
        while !(try condition()) {
            guard ContinuousClock.now < deadline else { return XCTFail("timed out waiting for \(what)") }
            try await Task.sleep(for: .milliseconds(5))
        }
    }

    func testADeadGuestIsRestartedOnceAndTheRelaunchRuns() async throws {
        let launcher = FakeLauncher([.healthy, .healthy])
        let probe = ScriptedGuestProbe { $0 == 9000 ? .deadRound : .ok }
        let log = LogRecorder()
        let supervisor = supervisor(launcher, probe: probe, override: .restart, log: log)
        let run = Task { try await supervisor.run() }
        try await waitFor("the relaunch to run") {
            launcher.launchCount == 2 && (try? HVFMachineState.load(from: layout.state))?.phase == .running
        }
        XCTAssertEqual(launcher.processes.first?.signals, [SIGTERM], "one SIGTERM; the VMM powers off on it")
        let restarted = try state()
        XCTAssertTrue(
            restarted.lastExitReason?.hasPrefix("guest watchdog: no _ping and no guest activity for") ?? false,
            "\(restarted)")
        XCTAssertEqual(restarted.restartCount, 1)
        XCTAssertEqual(restarted.watchdogRestarts, 1)
        XCTAssertNotNil(restarted.lastWatchdogRestartAt)
        XCTAssertEqual(restarted.watchdogMode, "restart")
        XCTAssertEqual(probe.pings, 1, "one more _ping before the kill")
        XCTAssertEqual(probe.evidenceCalls, 1)
        XCTAssertEqual(incidentEvents(), ["restart"])
        XCTAssertEqual(incidents().first?["vmmPID"] as? Int, 9000)
        XCTAssertTrue(log.lines.contains { $0.contains("first failed round: dead") }, "\(log.lines)")
        try await waitFor("the new VMM's first round") {
            (try? HVFMachineState.load(from: layout.state))?.health == "ok"
        }

        supervisor.requestStop()
        let outcome = try await run.value
        XCTAssertEqual(outcome, .stopped)
        XCTAssertEqual(launcher.processes.last?.signals, [SIGTERM])
        XCTAssertEqual(launcher.launchCount, 2)
    }

    func testReportModeNeverSignalsTheVMM() async throws {
        let launcher = FakeLauncher([.healthy])
        let probe = ScriptedGuestProbe { _ in .deadRound }
        let supervisor = supervisor(launcher, probe: probe)  // the shipped default
        let run = Task { try await supervisor.run() }
        try await waitFor("two would-restart lines") { incidentEvents().count >= 2 }
        XCTAssertEqual(Set(incidentEvents()), ["would-restart"])
        XCTAssertEqual(launcher.processes.first?.signals, [])
        XCTAssertEqual(launcher.launchCount, 1)
        let reported = try state()
        XCTAssertEqual(reported.watchdogMode, "report")
        XCTAssertEqual(reported.health, "hung")
        XCTAssertEqual(reported.watchdogRestarts ?? 0, 0)
        XCTAssertNil(reported.lastExitReason)
        supervisor.requestStop()
        _ = try await run.value
        XCTAssertEqual(launcher.processes.first?.signals, [SIGTERM], "only the requested stop")
    }

    func testAnAnswerOnTheFinalPingCancelsTheRestart() async throws {
        let launcher = FakeLauncher([.healthy])
        let probe = ScriptedGuestProbe { _ in .deadRound }
        probe.finalPingAnswers = true
        let log = LogRecorder()
        let supervisor = supervisor(launcher, probe: probe, override: .restart, log: log)
        let run = Task { try await supervisor.run() }
        try await waitFor("two final checks") { probe.pings >= 2 && incidentEvents().count >= 2 }
        XCTAssertEqual(launcher.processes.first?.signals, [])
        XCTAssertEqual(launcher.launchCount, 1)
        XCTAssertEqual(Set(incidentEvents()), ["recovered-before-restart"])
        XCTAssertTrue(log.lines.contains { $0.contains("recovered before restart") }, "\(log.lines)")
        supervisor.requestStop()
        _ = try await run.value
    }

    func testAStopRequestedDuringTheHangCheckSendsNoSecondSIGTERM() async throws {
        let launcher = FakeLauncher([.healthy])
        let probe = ScriptedGuestProbe { _ in .deadRound }
        probe.holdEvidence = true
        defer { probe.releaseEvidence() }
        var policy = HVFSupervisorPolicy.fast
        policy.watchdogEvidenceLimit = .seconds(60)
        let supervisor = supervisor(launcher, probe: probe, override: .restart, policy: policy)
        let run = Task { try await supervisor.run() }
        try await waitFor("the evidence step") { probe.evidenceCalls == 1 }
        supervisor.requestStop()
        let outcome = try await run.value
        XCTAssertEqual(outcome, .stopped)
        XCTAssertEqual(launcher.processes.first?.signals, [SIGTERM])
        let stopped = try state()
        XCTAssertEqual(stopped.phase, .stopped)
        XCTAssertTrue(stopped.lastExitReason?.hasPrefix("stopped on request") ?? false, "\(stopped)")
        XCTAssertEqual(stopped.watchdogRestarts ?? 0, 0)
        XCTAssertEqual(launcher.launchCount, 1)
    }

    func testAVMMExitDuringTheHangCheckIsAnOrdinaryExitAndTheStaleCheckIsIgnored() async throws {
        let launcher = FakeLauncher([.healthy, .healthy])
        let probe = ScriptedGuestProbe { $0 == 9000 ? .deadRound : .ok }
        // The first VMM's final _ping and its seventh round are still under
        // way when it dies, ignore the cancellation, and come back only once
        // the relaunched VMM is ready.
        probe.holdPing = true
        probe.holdRounds(of: 9000, after: 6)
        defer { probe.releaseHeld() }
        let log = LogRecorder()
        let supervisor = supervisor(launcher, probe: probe, override: .restart, log: log)
        let run = Task { try await supervisor.run() }
        try await waitFor("the final ping and the seventh round to hang") { probe.parkedCalls == 2 }
        launcher.processes.first?.finish(HVFVMMExit(signal: SIGKILL))
        try await waitFor("the relaunch to run") {
            launcher.launchCount == 2 && (try? HVFMachineState.load(from: layout.state))?.phase == .running
        }
        try await waitFor("the new VMM's first rounds") { probe.rounds(of: 9001) >= 2 }
        let mark = log.lines.count
        probe.releaseHeld()
        try await waitFor("the stale ping and round to come back") { probe.returnedFromHold == 2 }
        let rounds = probe.rounds(of: 9001)
        try await waitFor("a few more rounds of the new VMM") { probe.rounds(of: 9001) >= rounds + 3 }
        XCTAssertEqual(launcher.processes.first?.signals, [])
        XCTAssertEqual(launcher.processes.last?.signals, [], "the stale check never reaches the new VMM")
        let relaunched = try state()
        XCTAssertTrue(relaunched.lastExitReason?.contains("killed by signal 9") ?? false, "\(relaunched)")
        XCTAssertFalse(relaunched.lastExitReason?.contains("guest watchdog") ?? true)
        XCTAssertEqual(relaunched.watchdogRestarts ?? 0, 0)
        XCTAssertEqual(relaunched.health, "ok", "the stale dead round is not the new guest's")
        supervisor.requestStop()
        _ = try await run.value
        XCTAssertEqual(launcher.launchCount, 2)
        XCTAssertEqual(launcher.processes.last?.signals, [SIGTERM], "only the requested stop")
        XCTAssertEqual(probe.pings, 1)
        XCTAssertEqual(try state().watchdogRestarts ?? 0, 0)
        XCTAssertTrue(incidentEvents().isEmpty, "\(incidentEvents())")
        let after = Array(log.lines.dropFirst(mark)).filter { $0.contains("guest watchdog") }
        XCTAssertEqual(after, [], "neither stale event was taken for the new VMM's")
    }

    /// Mode restart from machine.json; a decision; machine.json switched to
    /// `mode` while the check saves evidence. Returns once the check is over.
    private func switchMode(duringTheFinalCheckTo mode: HVFGuestWatchdogMode) async throws -> LogRecorder {
        try HVFMachineConfig(watchdog: HVFGuestWatchdogConfig(mode: .restart)).save(to: layout.config)
        let launcher = FakeLauncher([.healthy, .healthy])
        let probe = ScriptedGuestProbe { _ in .deadRound }
        probe.holdEvidence = true
        defer { probe.releaseEvidence() }
        var policy = HVFSupervisorPolicy.fast
        policy.watchdogEvidenceLimit = .seconds(60)
        let log = LogRecorder()
        let supervisor = supervisor(
            launcher, probe: probe, watchdog: HVFGuestWatchdogConfig(mode: .restart), policy: policy, log: log)
        let run = Task { try await supervisor.run() }
        try await waitFor("the evidence step") { probe.evidenceCalls == 1 }
        XCTAssertEqual(try state().watchdogMode, "restart")
        try HVFMachineConfig(watchdog: HVFGuestWatchdogConfig(mode: mode)).save(to: layout.config)
        probe.releaseEvidence()
        try await waitFor("the check's outcome") {
            log.lines.contains { $0.contains("switched off during the final check") } || !incidentEvents().isEmpty
                || !(launcher.processes.first?.signals.isEmpty ?? true)
        }
        // In report the rounds go on, and a later decision may ping again.
        XCTAssertGreaterThanOrEqual(probe.pings, 1)
        XCTAssertEqual(launcher.processes.first?.signals, [], "mode \(mode.rawValue) holds the restart back")
        XCTAssertEqual(launcher.launchCount, 1)
        XCTAssertEqual(try state().watchdogRestarts ?? 0, 0)
        supervisor.requestStop()
        _ = try await run.value
        XCTAssertEqual(launcher.launchCount, 1)
        return log
    }

    func testSwitchingToOffDuringTheFinalCheckHoldsTheRestartBack() async throws {
        let log = try await switchMode(duringTheFinalCheckTo: .off)
        XCTAssertTrue(log.lines.contains { $0.contains("switched off during the final check") }, "\(log.lines)")
        XCTAssertTrue(incidentEvents().isEmpty, "\(incidentEvents())")
    }

    func testSwitchingToReportDuringTheFinalCheckOnlyReports() async throws {
        _ = try await switchMode(duringTheFinalCheckTo: .report)
        XCTAssertEqual(incidentEvents().first, "would-restart")
        XCTAssertEqual(incidents().first?["mode"] as? String, "report")
        XCTAssertFalse(incidentEvents().contains("restart"), "\(incidentEvents())")
    }

    func testEvidenceThatNeverReturnsIsCutOffAndTheRestartGoesAhead() async throws {
        let launcher = FakeLauncher([.healthy, .healthy])
        let probe = ScriptedGuestProbe { $0 == 9000 ? .deadRound : .ok }
        probe.holdEvidence = true
        probe.evidenceIgnoresCancellation = true
        defer { probe.releaseEvidence() }
        var policy = HVFSupervisorPolicy.fast
        policy.watchdogEvidenceLimit = .milliseconds(50)
        let supervisor = supervisor(launcher, probe: probe, override: .restart, policy: policy)
        let run = Task { try await supervisor.run() }
        try await waitFor("the relaunch to run") {
            launcher.launchCount == 2 && (try? HVFMachineState.load(from: layout.state))?.phase == .running
        }
        XCTAssertEqual(launcher.processes.first?.signals, [SIGTERM])
        XCTAssertEqual(probe.evidenceCalls, 1)
        XCTAssertEqual(incidentEvents(), ["restart"])
        XCTAssertNil(incidents().first?["evidence"], "no evidence directory to name")
        supervisor.requestStop()
        _ = try await run.value
    }

    func testAtTheCapTheWatchdogOnlyReports() async throws {
        let launcher = FakeLauncher([.healthy, .healthy, .healthy])
        let probe = ScriptedGuestProbe { _ in .deadRound }
        let supervisor = supervisor(
            launcher, probe: probe, watchdog: HVFGuestWatchdogConfig(mode: .restart, maxRestartsPerHour: 1))
        let run = Task { try await supervisor.run() }
        try await waitFor("a suppressed decision") { incidentEvents().contains("suppressed") }
        XCTAssertEqual(launcher.launchCount, 2)
        XCTAssertEqual(launcher.processes.first?.signals, [SIGTERM])
        XCTAssertEqual(launcher.processes.last?.signals, [], "the second hang in the hour is left running")
        XCTAssertEqual(incidentEvents().first, "restart")
        XCTAssertEqual(try state().watchdogRestarts, 1)
        XCTAssertEqual(try state().phase, .running)
        supervisor.requestStop()
        _ = try await run.value
    }

    func testSwitchingMachineJSONToOffStopsDecisionsWithoutARelaunch() async throws {
        try HVFMachineConfig(watchdog: HVFGuestWatchdogConfig(mode: .report)).save(to: layout.config)
        let launcher = FakeLauncher([.healthy])
        let probe = ScriptedGuestProbe { _ in .deadRound }
        let supervisor = supervisor(launcher, probe: probe, watchdog: HVFGuestWatchdogConfig(mode: .report))
        let run = Task { try await supervisor.run() }
        try await waitFor("a would-restart line") { incidentEvents().contains("would-restart") }

        try HVFMachineConfig(watchdog: HVFGuestWatchdogConfig(mode: .off)).save(to: layout.config)
        try await waitFor("mode off") { (try? HVFMachineState.load(from: layout.state))?.watchdogMode == "off" }
        let (rounds, decisions) = (probe.totalRounds, incidentEvents().count)
        try await Task.sleep(for: .milliseconds(100))  // about 100 slots of the virtual clock
        XCTAssertLessThanOrEqual(probe.totalRounds, rounds + 1, "at most the round already under way")
        XCTAssertEqual(incidentEvents().count, decisions)
        XCTAssertNil(try state().health)
        XCTAssertEqual(launcher.launchCount, 1)
        XCTAssertEqual(launcher.processes.first?.signals, [])

        try HVFMachineConfig(watchdog: HVFGuestWatchdogConfig(mode: .report)).save(to: layout.config)
        try await waitFor("rounds again") { probe.totalRounds > rounds + 6 }
        supervisor.requestStop()
        _ = try await run.value
    }

    func testTheEnvironmentOverrideOffNeverProbes() async throws {
        let launcher = FakeLauncher([.healthy])
        let probe = ScriptedGuestProbe { _ in .deadRound }
        let supervisor = supervisor(
            launcher, probe: probe, override: .off, watchdog: HVFGuestWatchdogConfig(mode: .restart))
        let run = Task { try await supervisor.run() }
        try await waitFor("running") { (try? HVFMachineState.load(from: layout.state))?.phase == .running }
        XCTAssertEqual(try state().watchdogMode, "off")
        try await Task.sleep(for: .milliseconds(50))
        XCTAssertEqual(probe.totalRounds, 0)
        supervisor.requestStop()
        _ = try await run.value
        XCTAssertEqual(launcher.processes.first?.signals, [SIGTERM])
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
    private var sleeps = 0
    private var late: [Int: Duration] = [:]
    let realSleep: Duration

    init(realSleep: Duration = .zero) { self.realSleep = realSleep }

    var now: ContinuousClock.Instant { lock.withLock { base + offset } }
    func advance(_ duration: Duration) { lock.withLock { offset += duration } }
    /// The `call`th sleep (from 1) comes back `by` past its deadline.
    func oversleep(call: Int, by: Duration) { lock.withLock { late[call] = by } }

    func sleep(until deadline: ContinuousClock.Instant) async throws {
        try Task.checkCancellation()
        if realSleep > .zero { try await Task.sleep(for: realSleep) } else { await Task.yield() }
        lock.withLock {
            sleeps += 1
            offset = max(offset, deadline - base + (late[sleeps] ?? .zero))
        }
        try Task.checkCancellation()
    }
}

/// A probe whose rounds and final ping are scripted per VMM pid.
final class ScriptedGuestProbe: HVFGuestProbing, @unchecked Sendable {
    private let lock = NSLock()
    private let script: @Sendable (Int32) -> HVFGuestObservation
    private var roundsByPID: [Int32: Int] = [:]
    private var pinged = 0
    private var evidence = 0
    private var answers = false
    private var hold = false
    private var ignoreCancellation = false
    private var held: [CheckedContinuation<Void, Never>] = []
    private var pingHeld = false
    private var roundHolds: [Int32: Int] = [:]
    private var parked: [CheckedContinuation<Void, Never>] = []
    private var parkedCount = 0
    private var unparked = 0
    private var parkingOver = false

    init(_ script: @escaping @Sendable (Int32) -> HVFGuestObservation) { self.script = script }

    /// Every `ping()` waits until `releaseHeld`, whatever its cancellation.
    var holdPing: Bool {
        get { lock.withLock { pingHeld } }
        set { lock.withLock { pingHeld = newValue } }
    }
    /// The rounds of `pid` after its first `count` wait until `releaseHeld`,
    /// whatever their cancellation.
    func holdRounds(of pid: Int32, after count: Int) { lock.withLock { roundHolds[pid] = count } }
    /// Calls that waited in a hold, and those that came back from one.
    var parkedCalls: Int { lock.withLock { parkedCount } }
    var returnedFromHold: Int { lock.withLock { unparked } }

    /// Lets every held ping and round go; nothing is held after it.
    func releaseHeld() {
        let waiting = lock.withLock { () -> [CheckedContinuation<Void, Never>] in
            parkingOver = true
            defer { parked = [] }
            return parked
        }
        for continuation in waiting { continuation.resume() }
    }

    private func park() async {
        await withCheckedContinuation { (continuation: CheckedContinuation<Void, Never>) in
            let wait = lock.withLock { () -> Bool in
                guard !parkingOver else { return false }
                parked.append(continuation)
                parkedCount += 1
                return true
            }
            if !wait { continuation.resume() }
        }
        lock.withLock { unparked += 1 }
    }

    var finalPingAnswers: Bool {
        get { lock.withLock { answers } }
        set { lock.withLock { answers = newValue } }
    }
    /// The evidence step waits until `releaseEvidence`, or its cancellation.
    var holdEvidence: Bool {
        get { lock.withLock { hold } }
        set { lock.withLock { hold = newValue } }
    }
    var evidenceIgnoresCancellation: Bool {
        get { lock.withLock { ignoreCancellation } }
        set { lock.withLock { ignoreCancellation = newValue } }
    }
    var pings: Int { lock.withLock { pinged } }
    var evidenceCalls: Int { lock.withLock { evidence } }
    var totalRounds: Int { lock.withLock { roundsByPID.values.reduce(0, +) } }
    func rounds(of pid: Int32) -> Int { lock.withLock { roundsByPID[pid] ?? 0 } }

    func releaseEvidence() {
        let waiting = lock.withLock { () -> [CheckedContinuation<Void, Never>] in
            hold = false
            defer { held = [] }
            return held
        }
        for continuation in waiting { continuation.resume() }
    }

    func round(vmmPID: Int32) async -> HVFGuestObservation {
        let hold = lock.withLock { () -> Bool in
            roundsByPID[vmmPID, default: 0] += 1
            return roundHolds[vmmPID].map { roundsByPID[vmmPID, default: 0] > $0 } ?? false
        }
        if hold { await park() }
        return script(vmmPID)
    }

    func ping() async -> Bool {
        let (answer, hold) = lock.withLock { () -> (Bool, Bool) in
            pinged += 1
            return (answers, pingHeld)
        }
        if hold { await park() }
        return answer
    }

    func saveEvidence(at date: Date, note: String) async -> URL? {
        let (holding, ignoring) = lock.withLock { () -> (Bool, Bool) in
            evidence += 1
            return (hold, ignoreCancellation)
        }
        guard holding else { return nil }
        if ignoring {
            await withCheckedContinuation { continuation in
                let release = lock.withLock { () -> Bool in
                    guard hold else { return true }
                    held.append(continuation)
                    return false
                }
                if release { continuation.resume() }
            }
            return nil
        }
        while holdEvidence, !Task.isCancelled { try? await Task.sleep(for: .milliseconds(2)) }
        return nil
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
                // A failure bound: the read returns as soon as the request is in.
                var tv = timeval(tv_sec: 30, tv_usec: 0)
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
