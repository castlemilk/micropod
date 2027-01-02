import Darwin
import Foundation
import MicropodCore

// The guest watchdog: after the machine is ready, the supervisor probes the
// guest every 10 s and restarts the VMM only on the signature of the
// 28 Nov 2026 hang (all vCPUs spinning in Hv::Vcpu::run, Docker `_ping`
// unanswered, 0 MMIO exits and 0 disk, network and virtio-fs requests over
// 3 s, the console silent). Nothing noticed that hang for 10 min 13 s.
//
// One round reads the VMM's `/healthz`, asks the guest engine for `_ping`
// (5 s), and only when that fails reads `/healthz` again. A failed ping with
// zero device activity between two valid reads is `dead`: every disk,
// network, virtio-fs and vsock request reaches the VMM as an MMIO access, and
// the ping's own vsock connect queues one, so a live guest shows activity
// around a ping it does not answer in time. Only `dead` rounds lead to a
// restart; every other failure is reported and left alone.

// MARK: - Configuration

/// What the guest watchdog does with a guest that stops answering.
public enum HVFGuestWatchdogMode: String, Codable, Sendable, CaseIterable {
    /// No rounds.
    case off
    /// Rounds, records and "would restart" lines; never signals the VMM.
    case report
    /// As `report`, and the VMM of a `dead` guest is stopped and relaunched.
    case restart
}

/// machine.json `watchdog`. Missing keys take their defaults.
public struct HVFGuestWatchdogConfig: Codable, Sendable, Equatable {
    public var mode: HVFGuestWatchdogMode
    /// Round n starts n × this after the machine became ready.
    public var intervalSeconds: Int
    /// How long a guest must be `dead` before its VMM is restarted. 60 s is
    /// the Cuttlefish agent's OutageAfter; the agent stops leasing within
    /// seconds of a hang on its own, so this only guards against false
    /// positives.
    public var hungAfterSeconds: Int
    /// Watchdog restarts in any hour; a decision past it is only reported.
    /// Counted in the supervisor's memory: a new supervisor starts at 0.
    public var maxRestartsPerHour: Int

    public init(
        mode: HVFGuestWatchdogMode = .report, intervalSeconds: Int = 10, hungAfterSeconds: Int = 60,
        maxRestartsPerHour: Int = 4
    ) {
        self.mode = mode
        self.intervalSeconds = intervalSeconds
        self.hungAfterSeconds = hungAfterSeconds
        self.maxRestartsPerHour = maxRestartsPerHour
    }

    enum CodingKeys: String, CodingKey {
        case mode, intervalSeconds, hungAfterSeconds, maxRestartsPerHour
    }

    public init(from decoder: any Decoder) throws {
        let defaults = HVFGuestWatchdogConfig()
        let c = try decoder.container(keyedBy: CodingKeys.self)
        if let raw = try c.decodeIfPresent(String.self, forKey: .mode) {
            guard let mode = HVFGuestWatchdogMode(rawValue: raw) else {
                throw DecodingError.dataCorruptedError(
                    forKey: .mode, in: c, debugDescription: "watchdog mode must be off, report or restart, got '\(raw)'"
                )
            }
            self.mode = mode
        } else {
            mode = defaults.mode
        }
        intervalSeconds = try c.decodeIfPresent(Int.self, forKey: .intervalSeconds) ?? defaults.intervalSeconds
        hungAfterSeconds = try c.decodeIfPresent(Int.self, forKey: .hungAfterSeconds) ?? defaults.hungAfterSeconds
        maxRestartsPerHour =
            try c.decodeIfPresent(Int.self, forKey: .maxRestartsPerHour) ?? defaults.maxRestartsPerHour
    }

    public func validate() throws {
        guard (2...60).contains(intervalSeconds) else {
            throw MicropodError.message(
                "invalidArgument: hvf watchdog intervalSeconds must be 2...60, got \(intervalSeconds)")
        }
        guard hungAfterSeconds >= 3 * intervalSeconds, hungAfterSeconds <= 3600 else {
            throw MicropodError.message(
                "invalidArgument: hvf watchdog hungAfterSeconds must be at least 3 × intervalSeconds "
                    + "(\(3 * intervalSeconds)) and at most 3600, got \(hungAfterSeconds)")
        }
        guard (1...60).contains(maxRestartsPerHour) else {
            throw MicropodError.message(
                "invalidArgument: hvf watchdog maxRestartsPerHour must be 1...60, got \(maxRestartsPerHour)")
        }
    }

    public var interval: Duration { .seconds(intervalSeconds) }
    public var hungAfter: Duration { .seconds(hungAfterSeconds) }
    /// Consecutive `dead` rounds a restart needs: enough rounds at the
    /// cadence to cover `hungAfter` (6 for the defaults).
    public var deadRounds: Int { (hungAfterSeconds + intervalSeconds - 1) / intervalSeconds }
    /// A longer gap between two round starts (the Mac slept, the supervisor
    /// was starved) says nothing about the time between: the streak restarts.
    public var maxGap: Duration { interval * 3 }

    public var summary: String {
        "mode \(mode.rawValue), a round every \(intervalSeconds) s, restart after \(hungAfterSeconds) s dead, "
            + "at most \(maxRestartsPerHour) restarts an hour"
    }
}

/// The guest as the watchdog last saw it (`HVFMachineState.health`).
public enum HVFGuestHealth: String, Sendable, Equatable {
    /// `_ping` answered.
    case ok
    /// `_ping` failed: silent, blind, or dead for less than the threshold.
    case unresponsive
    /// Dead for the threshold: a restart was decided (or would be).
    case hung
    /// The VMM process is stopped (SIGSTOP, a debugger).
    case frozen
}

// MARK: - One round

/// The part of micropod-vmm's `/healthz` the watchdog reads.
public struct HVFVMMActivityReading: Sendable, Equatable {
    /// Every guest device request reaches the VMM through one of these.
    /// `mmio_exits` counts each virtio-mmio notify and interrupt-status
    /// access, so it moves with every disk, network, virtio-fs and vsock
    /// request; the other five name which device did.
    public static let counterKeys = [
        "mmio_exits", "blk_read_ops", "blk_write_ops", "net_tx_packets", "net_rx_packets", "fs_requests",
    ]

    public var pid: Int32
    public var state: String
    public var counters: [String: UInt64]

    public init(pid: Int32, state: String, counters: [String: UInt64]) {
        self.pid = pid
        self.state = state
        self.counters = counters
    }

    /// A lenient read of a `/healthz` body: any JSON object with a `pid`, a
    /// `state` and `mmio_exits`; the other counters count as 0 when absent,
    /// and keys it does not know are ignored. nil otherwise. Without
    /// `mmio_exits` a reading could never show activity and every failed
    /// ping would look dead, so such a payload only ever reports.
    public static func parse(_ body: Data) -> HVFVMMActivityReading? {
        guard let object = try? JSONSerialization.jsonObject(with: body) as? [String: Any],
            let pidNumber = object["pid"] as? NSNumber, let pid = Int32(exactly: pidNumber.int64Value), pid > 0,
            let state = object["state"] as? String, object["mmio_exits"] is NSNumber
        else { return nil }
        var counters: [String: UInt64] = [:]
        for key in counterKeys {
            guard let value = object[key] else {
                counters[key] = 0
                continue
            }
            guard let number = value as? NSNumber, number.doubleValue >= 0 else { return nil }
            counters[key] = number.uint64Value
        }
        return HVFVMMActivityReading(pid: pid, state: state, counters: counters)
    }
}

/// How a round went.
public enum HVFGuestRoundClass: String, Sendable, CaseIterable {
    /// `_ping` answered.
    case ok
    /// `_ping` failed, and no device activity between two valid readings
    /// from the VMM this supervisor launched. The live probe counts only a
    /// ping left unanswered for at least half its timeout; one that fails
    /// sooner is `blind`.
    case dead
    /// `_ping` explicitly answered HTTP 503 reporting a stalled/deadlocked
    /// guest engine lock. Even while the Linux kernel still emits MMIO exits,
    /// sustained `stalled` rounds escalate to `.hung` just like `dead`.
    case stalled
    /// `_ping` failed, with device activity: a busy or starved engine.
    case silent
    /// `_ping` failed, and a reading is missing or not this VMM's (a stale
    /// telemetry socket, another `--telemetry-socket`, a VMM not running).
    case blind
    /// The VMM process is stopped.
    case paused
}

public struct HVFGuestObservation: Sendable, Equatable {
    public var kind: HVFGuestRoundClass
    /// Each counter's change between the round's two readings (dead and
    /// silent rounds; empty otherwise).
    public var deltas: [String: UInt64]
    /// Why a blind round could not count activity.
    public var detail: String?

    public init(kind: HVFGuestRoundClass, deltas: [String: UInt64] = [:], detail: String? = nil) {
        self.kind = kind
        self.deltas = deltas
        self.detail = detail
    }

    public static let ok = HVFGuestObservation(kind: .ok)
    public static let paused = HVFGuestObservation(kind: .paused, detail: "the micropod-vmm process is stopped")

    public var activity: UInt64 { deltas.values.reduce(0, &+) }

    /// One round's class from its ping and its two `/healthz` readings.
    public static func classify(
        pingAnswered: Bool, before: HVFVMMActivityReading?, after: HVFVMMActivityReading?, vmmPID: Int32
    ) -> HVFGuestObservation {
        if pingAnswered { return .ok }
        for (reading, when) in [(before, "before"), (after, "after")] {
            guard let reading else {
                return HVFGuestObservation(kind: .blind, detail: "no valid /healthz reading \(when) the ping")
            }
            guard reading.pid == vmmPID else {
                return HVFGuestObservation(
                    kind: .blind, detail: "/healthz is from pid \(reading.pid), not micropod-vmm pid \(vmmPID)")
            }
            guard reading.state == "running" else {
                return HVFGuestObservation(kind: .blind, detail: "micropod-vmm reports state \(reading.state)")
            }
        }
        guard let before, let after else { return HVFGuestObservation(kind: .blind) }
        var deltas: [String: UInt64] = [:]
        for key in HVFVMMActivityReading.counterKeys {
            let first = before.counters[key] ?? 0
            let second = after.counters[key] ?? 0
            guard second >= first else {
                return HVFGuestObservation(kind: .blind, detail: "\(key) went backwards (\(first) to \(second))")
            }
            deltas[key] = second - first
        }
        return HVFGuestObservation(kind: deltas.values.contains { $0 > 0 } ? .silent : .dead, deltas: deltas)
    }

    var description: String {
        switch kind {
        case .ok: return "ok"
        case .dead: return "dead (no _ping answer, no device activity)"
        case .stalled: return "stalled (\(detail ?? "engine state lock stalled"))"
        case .silent: return "silent (no _ping answer, \(HVFGuestWatchdog.describe(deltas)))"
        case .blind, .paused: return "\(kind.rawValue)\(detail.map { " (\($0))" } ?? "")"
        }
    }
}

/// One round, with when it ran.
public struct HVFGuestRound: Sendable, Equatable {
    /// The cadence slot it started in.
    public var slot: ContinuousClock.Instant
    /// When its last call came back.
    public var finished: ContinuousClock.Instant
    public var observation: HVFGuestObservation

    public init(slot: ContinuousClock.Instant, finished: ContinuousClock.Instant, observation: HVFGuestObservation) {
        self.slot = slot
        self.finished = finished
        self.observation = observation
    }
}

// MARK: - State machine

/// The watchdog's decisions over a stream of rounds. Pure: every time comes
/// with the round. The supervisor keeps one for its lifetime, so the hourly
/// cap spans VMM relaunches; `rearm` starts each new VMM's rounds afresh.
public struct HVFGuestWatchdog: Sendable {
    public enum DecisionKind: String, Sendable {
        case restart
        /// Mode `report`: everything but the signal.
        case wouldRestart = "would-restart"
        /// Mode `restart`, at the hourly cap: reported only.
        case suppressed
    }

    public struct Decision: Sendable, Equatable {
        public var kind: DecisionKind
        /// Consecutive dead rounds.
        public var rounds: Int
        /// From the first dead round's start to the last one's end.
        public var seconds: Int
        /// The counters' change summed over the dead rounds (all 0 by the rule).
        public var deltas: [String: UInt64]
        /// Every failed round since the guest last answered, by class.
        public var classes: [String: Int]
        public var restartsInLastHour: Int

        public var summary: String {
            let reason =
                (classes[HVFGuestRoundClass.stalled.rawValue] ?? 0) > 0 && deltas.isEmpty
                ? "engine state lock stalled on _ping"
                : "no _ping answer and \(HVFGuestWatchdog.describe(deltas))"
            return "\(rounds) hung rounds over \(seconds) s, \(reason); "
                + "failed rounds since the guest last answered: \(HVFGuestWatchdog.describe(classes))"
        }
    }

    /// What one round changed.
    public struct Step: Sendable, Equatable {
        public var health: HVFGuestHealth
        public var healthChanged: Bool
        /// Lines for supervisor.log.
        public var notes: [String]
        public var decision: Decision?
    }

    private struct DeadStreak {
        var count = 0
        var firstSlot: ContinuousClock.Instant
        var lastSlot: ContinuousClock.Instant
        var deltas: [String: UInt64] = [:]
    }

    private struct FailingRun {
        var since: ContinuousClock.Instant
        var lastNote: ContinuousClock.Instant
        var counts: [String: Int] = [:]
    }

    public private(set) var config: HVFGuestWatchdogConfig
    public private(set) var health: HVFGuestHealth?
    private var lastSlot: ContinuousClock.Instant?
    private var streak: DeadStreak?
    private var failing: FailingRun?
    private var restarts: [ContinuousClock.Instant] = []

    public init(config: HVFGuestWatchdogConfig) {
        self.config = config
    }

    /// A new config. A changed interval or threshold starts the streak over;
    /// a changed mode does not (dead rounds are dead in every mode).
    public mutating func reconfigure(_ config: HVFGuestWatchdogConfig) {
        if config.intervalSeconds != self.config.intervalSeconds
            || config.hungAfterSeconds != self.config.hungAfterSeconds
        {
            streak = nil
            lastSlot = nil
        }
        self.config = config
    }

    /// A new VMM, or the watchdog switched off: nothing carries over but the
    /// restarts the cap counts.
    public mutating func rearm() {
        lastSlot = nil
        streak = nil
        failing = nil
        health = nil
    }

    public mutating func recordRestart(at now: ContinuousClock.Instant) {
        restarts.append(now)
    }

    public func restarts(inHourBefore now: ContinuousClock.Instant) -> Int {
        restarts.filter { now - $0 < .seconds(3600) }.count
    }

    public mutating func observe(_ round: HVFGuestRound) -> Step {
        var notes: [String] = []
        let observation = round.observation
        if let lastSlot, round.slot - lastSlot > config.maxGap, let streak, streak.count > 0 {
            notes.append(
                "\(Self.seconds(round.slot - lastSlot)) s between two rounds, more than \(config.intervalSeconds * 3) s: "
                    + "the \(streak.count) dead rounds before it no longer count")
            self.streak = nil
        }
        lastSlot = round.slot
        restarts.removeAll { round.finished - $0 >= .seconds(3600) }

        if observation.kind == .ok {
            if let failing {
                notes.append(
                    "the guest answered _ping again after \(Self.seconds(round.slot - failing.since)) s of failed "
                        + "rounds (\(Self.describe(failing.counts)))")
            }
            failing = nil
        } else if var run = failing {
            run.counts[observation.kind.rawValue, default: 0] += 1
            if round.finished - run.lastNote >= .seconds(60) {
                notes.append(
                    "still failing after \(Self.seconds(round.finished - run.since)) s (\(Self.describe(run.counts))); "
                        + "last round \(observation.description)")
                run.lastNote = round.finished
            }
            failing = run
        } else {
            failing = FailingRun(
                since: round.slot, lastNote: round.finished, counts: [observation.kind.rawValue: 1])
            notes.append("first failed round: \(observation.description)")
        }

        var next: HVFGuestHealth
        var decision: Decision?
        switch observation.kind {
        case .ok:
            streak = nil
            next = .ok
        case .paused:
            streak = nil
            next = .frozen
        case .silent, .blind:
            streak = nil
            next = .unresponsive
        case .dead, .stalled:
            var run = streak ?? DeadStreak(firstSlot: round.slot, lastSlot: round.slot)
            run.count += 1
            run.lastSlot = round.slot
            for (key, value) in observation.deltas { run.deltas[key, default: 0] += value }
            next = health == .hung ? .hung : .unresponsive
            // Each round stands for one slot of the cadence: 6 rounds 10 s
            // apart cover 60 s. Rounds that came faster than the cadence
            // cover less and do not decide yet.
            let covered = run.lastSlot + config.interval - run.firstSlot
            if run.count >= config.deadRounds, covered >= config.hungAfter {
                let inHour = restarts(inHourBefore: round.finished)
                let kind: DecisionKind =
                    config.mode == .report
                    ? .wouldRestart : (inHour >= config.maxRestartsPerHour ? .suppressed : .restart)
                decision = Decision(
                    kind: kind, rounds: run.count, seconds: Self.seconds(round.finished - run.firstSlot),
                    deltas: run.deltas, classes: failing?.counts ?? [:], restartsInLastHour: inHour)
                next = .hung
                streak = nil
            } else {
                streak = run
            }
        }
        let changed = next != health
        health = next
        return Step(health: next, healthChanged: changed, notes: notes, decision: decision)
    }

    static func seconds(_ duration: Duration) -> Int {
        Int((Double(duration.components.seconds) + Double(duration.components.attoseconds) / 1e18).rounded())
    }

    /// `mmio_exits +0, blk_read_ops +3, …` in the fixed counter order.
    static func describe(_ deltas: [String: UInt64]) -> String {
        let keys = HVFVMMActivityReading.counterKeys.filter { deltas[$0] != nil }
        guard !keys.isEmpty else { return "no counter changes read" }
        return keys.map { "\($0) +\(deltas[$0]!)" }.joined(separator: ", ")
    }

    /// `dead 6, silent 1` in class order.
    static func describe(_ counts: [String: Int]) -> String {
        let parts = HVFGuestRoundClass.allCases.compactMap { kind in
            counts[kind.rawValue].map { "\(kind.rawValue) \($0)" }
        }
        return parts.isEmpty ? "none" : parts.joined(separator: ", ")
    }

    /// The `watchdog:` line of `micropod machine status`, from state.json;
    /// nil when the supervisor recorded no watchdog (it predates one).
    public static func statusLine(state: HVFMachineState, supervisorAlive: Bool) -> String? {
        guard let mode = state.watchdogMode else { return nil }
        var parts = [mode]
        if supervisorAlive, let health = state.health {
            let since = state.healthSince.map { " since \(ISO8601DateFormatter().string(from: $0))" } ?? ""
            parts.append("guest \(health)\(since)")
        }
        let restarts = state.watchdogRestarts ?? 0
        var counted = "\(restarts) watchdog restart\(restarts == 1 ? "" : "s")"
        if let last = state.lastWatchdogRestartAt {
            counted += ", last \(ISO8601DateFormatter().string(from: last))"
        }
        parts.append(counted)
        return parts.joined(separator: "; ")
    }
}

// MARK: - Cadence

/// The watchdog's clock: real time in the supervisor, virtual in tests.
public protocol HVFWatchdogClock: Sendable {
    var now: ContinuousClock.Instant { get }
    func sleep(until deadline: ContinuousClock.Instant) async throws
}

public struct HVFContinuousWatchdogClock: HVFWatchdogClock {
    public init() {}
    public var now: ContinuousClock.Instant { .now }
    public func sleep(until deadline: ContinuousClock.Instant) async throws {
        try await Task.sleep(until: deadline, clock: .continuous)
    }
}

public enum HVFGuestProbeLoop {
    /// Runs rounds until cancelled or `round` returns false. Round n starts
    /// at `armedAt + n × interval`, on a fixed cadence: a round that runs
    /// past the next slot skips to the first slot after it ends, so rounds
    /// never overlap and never drift. A failing round can take 2 + 5 + 2 s;
    /// sleeping the interval after each one, as the readiness loop does,
    /// would stretch 6 failing rounds over about 114 s instead of 60 s.
    /// `settings` is asked before every round; a new interval starts the
    /// cadence again from that round.
    public static func run(
        clock: any HVFWatchdogClock, settings: @Sendable () -> HVFGuestWatchdogConfig,
        round: @Sendable (_ slot: ContinuousClock.Instant, _ config: HVFGuestWatchdogConfig) async -> Bool
    ) async {
        var anchor = clock.now
        var interval = settings().interval
        var n = 1
        while !Task.isCancelled {
            let slot = anchor + interval * n
            do {
                try await clock.sleep(until: slot)
            } catch {
                return
            }
            // A sleep that came back an interval or more late (the Mac
            // slept, the supervisor was starved) skips to the next slot, as
            // an overrun does: the round's slot is then when it started, and
            // the gap rule sees the time that went by.
            let late = clock.now - slot
            if late >= interval {
                n += Int((late / interval).rounded(.up))
                continue
            }
            let config = settings()
            guard await round(slot, config) else { return }
            if config.interval != interval {
                anchor = slot
                interval = config.interval
                n = 0
            }
            // The next slot at or after the moment this round ended.
            n += 1
            let behind = clock.now - (anchor + interval * n)
            if behind > .zero { n += Int((behind / interval).rounded(.up)) }
        }
    }
}

// MARK: - The live probe

/// What the supervisor asks of the guest. Injected, so the supervisor's
/// watchdog runs under test without a VM.
public protocol HVFGuestProbing: Sendable {
    /// One round against micropod-vmm `vmmPID`.
    func round(vmmPID: Int32) async -> HVFGuestObservation
    /// The last `_ping` before a restart.
    func ping() async -> Bool
    /// Saves what a later look at the hang needs; the directory, or nil.
    func saveEvidence(at date: Date, note: String) async -> URL?
}

public struct HVFLiveGuestProbe: HVFGuestProbing {
    public let dockerSocket: URL
    public let telemetrySocket: URL
    public let consoleLog: URL
    public let logsDirectory: URL
    /// 5 s by default: on the one day of rig data the longest failure
    /// streak outside the hang was 2.6 s.
    public let pingTimeout: Duration
    public let telemetryTimeout: Duration
    let pinger: @Sendable (URL, Duration) async -> HVFMachineClient.PingOutcome

    public init(
        layout: HVFMachineLayout, pingTimeout: Duration = .seconds(5), telemetryTimeout: Duration = .seconds(2),
        ping: (@Sendable (URL, Duration) async -> Bool)? = nil
    ) {
        self.init(
            dockerSocket: layout.dockerSocket, telemetrySocket: layout.vmmTelemetrySocket,
            consoleLog: layout.consoleLog, logsDirectory: layout.logsDirectory, pingTimeout: pingTimeout,
            telemetryTimeout: telemetryTimeout, ping: ping)
    }

    public init(
        dockerSocket: URL, telemetrySocket: URL, consoleLog: URL, logsDirectory: URL,
        pingTimeout: Duration = .seconds(5), telemetryTimeout: Duration = .seconds(2),
        ping: (@Sendable (URL, Duration) async -> Bool)? = nil
    ) {
        self.dockerSocket = dockerSocket
        self.telemetrySocket = telemetrySocket
        self.consoleLog = consoleLog
        self.logsDirectory = logsDirectory
        self.pingTimeout = pingTimeout
        self.telemetryTimeout = telemetryTimeout
        if let ping {
            pinger = { socket, timeout in await ping(socket, timeout) ? .ok : .failed }
        } else {
            pinger = { socket, timeout in await HVFMachineClient.pingOutcome(socket, timeout: timeout) }
        }
    }

    public func round(vmmPID: Int32) async -> HVFGuestObservation {
        let before = await reading()
        let asked = ContinuousClock.now
        switch await pingOutcome() {
        case .ok:
            return .ok
        case .stalled(let detail):
            // An explicit HTTP 503 engine-lock stall proves the request reached
            // the guest Docker server and its core mutex is wedged.
            return HVFGuestObservation(kind: .stalled, detail: detail)
        case .failed:
            break
        }
        // The rule rests on a ping the VMM accepted and the guest left
        // unanswered: its vsock connect wakes a live guest, and the readings
        // are seconds apart. A ping that fails sooner (no docker.sock, a
        // refused connect, a dropped connection) may never have reached the
        // guest, and its readings are milliseconds apart, so no change
        // between them says nothing. Half the timeout, not all of it: the
        // client's read timeout is whole seconds, and the VMM drops a
        // connect the guest never takes after 5 s.
        let waited = ContinuousClock.now - asked
        guard waited >= pingTimeout / 2 else {
            return HVFGuestObservation(
                kind: .blind,
                detail: "_ping failed after \(Int((waited / .milliseconds(1)).rounded())) ms, before half its "
                    + "\(HVFGuestWatchdog.seconds(pingTimeout)) s timeout: it may never have reached the guest")
        }
        let after = await reading()
        return .classify(pingAnswered: false, before: before, after: after, vmmPID: vmmPID)
    }

    /// `_ping` with a hard deadline: the client's read timeout restarts with
    /// every byte, so a peer that dribbles could hold it longer.
    public func ping() async -> Bool {
        await pingOutcome() == .ok
    }

    func pingOutcome() async -> HVFMachineClient.PingOutcome {
        let (socket, timeout, pinger) = (dockerSocket, pingTimeout, self.pinger)
        return await HVFDeadline.first(within: timeout + .seconds(1)) { await pinger(socket, timeout) } ?? .failed
    }

    func reading() async -> HVFVMMActivityReading? {
        guard let body = await HVFUnixHTTP.get(telemetrySocket.path, "/healthz", timeout: telemetryTimeout) else {
            return nil
        }
        return HVFVMMActivityReading.parse(body)
    }

    public func saveEvidence(at date: Date, note: String) async -> URL? {
        let metrics = await HVFUnixHTTP.get(telemetrySocket.path, "/metrics", timeout: telemetryTimeout)
        return HVFGuestEvidence.save(in: logsDirectory, at: date, note: note, metrics: metrics, consoleLog: consoleLog)
    }
}

// MARK: - Deadlines

enum HVFDeadline {
    /// `operation`'s value, or nil once `limit` has passed or the caller is
    /// cancelled. The operation is then cancelled and not waited for, so one
    /// that ignores cancellation cannot hold the caller; a caller cancelled
    /// before it starts never starts it.
    static func first<T: Sendable>(within limit: Duration, _ operation: @escaping @Sendable () async -> T) async -> T? {
        let race = Race<T>()
        return await withTaskCancellationHandler {
            await withCheckedContinuation { continuation in
                guard race.arm(continuation) else { return }
                race.add(Task { race.finish(await operation()) })
                race.add(
                    Task {
                        do {
                            try await Task.sleep(for: limit)
                        } catch {
                            return
                        }
                        race.finish(nil)
                    })
            }
        } onCancel: {
            race.finish(nil)
        }
    }

    private final class Race<T: Sendable>: @unchecked Sendable {
        private let lock = NSLock()
        private var continuation: CheckedContinuation<T?, Never>?
        private var tasks: [Task<Void, Never>] = []
        private var done = false
        private var early: T??

        /// False when the race is already over: `continuation` has its answer.
        func arm(_ continuation: CheckedContinuation<T?, Never>) -> Bool {
            let result: T?? = lock.withLock {
                if done { return early }
                self.continuation = continuation
                return nil
            }
            guard let result else { return true }
            continuation.resume(returning: result)
            return false
        }

        func add(_ task: Task<Void, Never>) {
            let finished = lock.withLock { () -> Bool in
                if done { return true }
                tasks.append(task)
                return false
            }
            if finished { task.cancel() }
        }

        func finish(_ value: T?) {
            let (waiting, running) = lock.withLock { () -> (CheckedContinuation<T?, Never>?, [Task<Void, Never>]) in
                guard !done else { return (nil, []) }
                done = true
                if continuation == nil { early = .some(value) }
                defer {
                    continuation = nil
                    tasks = []
                }
                return (continuation, tasks)
            }
            for task in running { task.cancel() }
            waiting?.resume(returning: value)
        }
    }
}

/// A plain HTTP/1.1 GET over a Unix socket, with one deadline for the
/// whole exchange (connect, request, answer).
enum HVFUnixHTTP {
    static let maxResponseBytes = 4 << 20

    /// The body of a 200 answer, or nil. Runs on a GCD thread, so no Swift
    /// concurrency thread blocks, and returns by `timeout` whatever the peer
    /// does: every wait is a poll against the deadline.
    static func get(_ socketPath: String, _ path: String, timeout: Duration) async -> Data? {
        await request(method: "GET", socketPath: socketPath, path: path, timeout: timeout)
    }

    static func post(_ socketPath: String, _ path: String, timeout: Duration) async -> Data? {
        await request(method: "POST", socketPath: socketPath, path: path, timeout: timeout)
    }

    static func request(method: String, socketPath: String, path: String, timeout: Duration) async -> Data? {
        await withCheckedContinuation { continuation in
            DispatchQueue.global(qos: .utility).async {
                continuation.resume(
                    returning: requestBlocking(
                        method: method, socketPath: socketPath, path: path, deadline: .now + timeout))
            }
        }
    }

    static func requestBlocking(
        method: String, socketPath: String, path: String, deadline: ContinuousClock.Instant
    ) -> Data? {
        let fd = Darwin.socket(AF_UNIX, SOCK_STREAM, 0)
        guard fd >= 0 else { return nil }
        defer { Darwin.close(fd) }
        _ = fcntl(fd, F_SETFD, FD_CLOEXEC)
        _ = fcntl(fd, F_SETFL, fcntl(fd, F_GETFL) | O_NONBLOCK)
        var one: Int32 = 1
        setsockopt(fd, SOL_SOCKET, SO_NOSIGPIPE, &one, socklen_t(MemoryLayout<Int32>.size))
        var addr = sockaddr_un()
        addr.sun_family = sa_family_t(AF_UNIX)
        let capacity = MemoryLayout.size(ofValue: addr.sun_path)
        guard socketPath.utf8.count < capacity else { return nil }
        withUnsafeMutableBytes(of: &addr.sun_path) { raw in
            raw.copyBytes(from: socketPath.utf8)
            raw[socketPath.utf8.count] = 0
        }
        let rc = withUnsafePointer(to: &addr) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                Darwin.connect(fd, $0, socklen_t(MemoryLayout<sockaddr_un>.size))
            }
        }
        if rc != 0 {
            guard errno == EINPROGRESS || errno == EAGAIN, wait(fd, for: Int16(POLLOUT), until: deadline) else {
                return nil
            }
            var error: Int32 = 0
            var length = socklen_t(MemoryLayout<Int32>.size)
            guard getsockopt(fd, SOL_SOCKET, SO_ERROR, &error, &length) == 0, error == 0 else { return nil }
        }
        let contentLen = method == "POST" ? "Content-Length: 0\r\n" : ""
        let request = Array(
            "\(method) \(path) HTTP/1.1\r\nHost: localhost\r\n\(contentLen)Connection: close\r\n\r\n".utf8)
        var sent = 0
        while sent < request.count {
            let n = request.withUnsafeBytes { Darwin.write(fd, $0.baseAddress! + sent, request.count - sent) }
            if n > 0 {
                sent += n
                continue
            }
            guard n < 0, errno == EINTR || errno == EAGAIN else { return nil }
            if errno == EAGAIN, !wait(fd, for: Int16(POLLOUT), until: deadline) { return nil }
        }
        var response = Data()
        var buffer = [UInt8](repeating: 0, count: 16384)
        while true {
            if let body = body(of: response, complete: false) { return body }
            guard wait(fd, for: Int16(POLLIN), until: deadline) else { return nil }
            let n = buffer.withUnsafeMutableBytes { Darwin.read(fd, $0.baseAddress, $0.count) }
            if n > 0 {
                response.append(contentsOf: buffer[0..<n])
                guard response.count <= maxResponseBytes else { return nil }
            } else if n == 0 {
                return body(of: response, complete: true)
            } else if errno != EINTR && errno != EAGAIN {
                return nil
            }
        }
    }

    /// The body once the answer is whole: its Content-Length has arrived,
    /// or the peer closed (`complete`). nil for a status other than 200.
    static func body(of response: Data, complete: Bool) -> Data? {
        guard let end = response.range(of: Data("\r\n\r\n".utf8)) else { return nil }
        let head = String(decoding: response[..<end.lowerBound], as: UTF8.self)
        let lines = head.components(separatedBy: "\r\n")
        let status = lines.first?.split(separator: " ", maxSplits: 2)
        guard let status, status.count >= 2, status[0].hasPrefix("HTTP/1."), status[1] == "200" else { return nil }
        let body = response[end.upperBound...]
        let length = lines.dropFirst().lazy.compactMap { line -> Int? in
            let parts = line.split(separator: ":", maxSplits: 1)
            guard parts.count == 2, parts[0].trimmingCharacters(in: .whitespaces).lowercased() == "content-length"
            else { return nil }
            return Int(parts[1].trimmingCharacters(in: .whitespaces))
        }.first
        if let length { return body.count >= length ? Data(body.prefix(length)) : nil }
        return complete ? Data(body) : nil
    }

    /// Waits for `events` on `fd` until `deadline`; false at the deadline or
    /// on an error.
    static func wait(_ fd: Int32, for events: Int16, until deadline: ContinuousClock.Instant) -> Bool {
        while true {
            let remaining = deadline - .now
            guard remaining > .zero else { return false }
            let ms = Int32(
                min(
                    Double(Int32.max),
                    (Double(remaining.components.seconds) * 1000
                        + Double(remaining.components.attoseconds) / 1e15).rounded(.up)))
            var poller = pollfd(fd: fd, events: events, revents: 0)
            let n = poll(&poller, 1, max(ms, 1))
            if n > 0 { return true }
            if n < 0, errno != EINTR { return false }
        }
    }
}

// MARK: - Records

/// `<root>/logs/hang-<UTC>/`: what the watchdog saved at a decision.
public enum HVFGuestEvidence {
    public static let keep = 5
    public static let consoleTailBytes = 20 << 10

    /// Writes `decision.txt`, `metrics.txt` (when the VMM answered) and
    /// `console-tail.log` into a new directory (0700) and keeps the newest
    /// `keep`. nil when the directory cannot be made.
    public static func save(in logs: URL, at date: Date, note: String, metrics: Data?, consoleLog: URL) -> URL? {
        let formatter = DateFormatter()
        formatter.locale = Locale(identifier: "en_US_POSIX")
        formatter.timeZone = TimeZone(identifier: "UTC")
        formatter.dateFormat = "yyyyMMdd'T'HHmmss'Z'"
        let stamp = formatter.string(from: date)
        do {
            try FileManager.default.createDirectory(at: logs, withIntermediateDirectories: true)
        } catch {
            return nil
        }
        var directory = logs.appendingPathComponent("hang-\(stamp)")
        var suffix = 2
        while mkdir(directory.path, 0o700) != 0 {
            guard errno == EEXIST, suffix < 100 else { return nil }
            directory = logs.appendingPathComponent("hang-\(stamp)-\(suffix)")
            suffix += 1
        }
        try? HVFFiles.writeAtomically(Data((note + "\n").utf8), to: directory.appendingPathComponent("decision.txt"))
        if let metrics {
            try? HVFFiles.writeAtomically(metrics, to: directory.appendingPathComponent("metrics.txt"))
        }
        if let tail = tail(of: consoleLog, bytes: consoleTailBytes) {
            try? HVFFiles.writeAtomically(tail, to: directory.appendingPathComponent("console-tail.log"))
        }
        prune(logs)
        return directory
    }

    /// Removes all but the newest `keep` `hang-*` directories (their names
    /// sort by time).
    static func prune(_ logs: URL) {
        let names = (try? FileManager.default.contentsOfDirectory(atPath: logs.path)) ?? []
        let hangs = names.filter { $0.hasPrefix("hang-") }.sorted(by: newerLast)
        for name in hangs.dropLast(keep) {
            try? FileManager.default.removeItem(at: logs.appendingPathComponent(name))
        }
    }

    /// `hang-<stamp>` before `hang-<stamp>-2` before `hang-<stamp>-10`.
    static func newerLast(_ a: String, _ b: String) -> Bool {
        func key(_ name: String) -> (String, Int) {
            let parts = name.split(separator: "-")
            guard parts.count == 3, let n = Int(parts[2]) else { return (name, 1) }
            return ("\(parts[0])-\(parts[1])", n)
        }
        return key(a) < key(b)
    }

    static func tail(of url: URL, bytes: Int) -> Data? {
        guard let handle = try? FileHandle(forReadingFrom: url) else { return nil }
        defer { try? handle.close() }
        guard let size = try? handle.seekToEnd() else { return nil }
        try? handle.seek(toOffset: size > UInt64(bytes) ? size - UInt64(bytes) : 0)
        return try? handle.readToEnd()
    }
}

/// `<root>/logs/incidents.log`: one JSON line per decision, so report-mode
/// data can be read back over days.
public enum HVFGuestIncidents {
    @discardableResult
    public static func append(_ fields: [String: any Sendable], to url: URL) -> Bool {
        guard JSONSerialization.isValidJSONObject(fields),
            var line = try? JSONSerialization.data(withJSONObject: fields, options: [.sortedKeys])
        else { return false }
        line.append(0x0A)
        try? FileManager.default.createDirectory(
            at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
        let fd = open(url.path, O_WRONLY | O_APPEND | O_CREAT | O_CLOEXEC, 0o644)
        guard fd >= 0 else { return false }
        defer { close(fd) }
        return HVFFiles.writeBestEffort(line, to: fd)
    }
}

// MARK: - Settings

/// The watchdog config a running supervisor goes by: machine.json's
/// `watchdog`, read again whenever the file changes (device, inode, size or
/// modification time), so `off` takes effect within one round and needs no
/// restart. A file that does not load keeps the last good value and is
/// logged once. `override` (`MICROPOD_HVF_WATCHDOG`) replaces the mode for
/// the supervisor's life.
public final class HVFGuestWatchdogSettings: @unchecked Sendable {
    public let file: URL
    public let override: HVFGuestWatchdogMode?
    private let log: @Sendable (String) -> Void
    private let lock = NSLock()
    private var identity: HVFMachineConfig.FileIdentity?
    private var config: HVFGuestWatchdogConfig

    public init(
        file: URL, initial: HVFGuestWatchdogConfig, override: HVFGuestWatchdogMode?,
        log: @escaping @Sendable (String) -> Void
    ) {
        self.file = file
        self.override = override
        self.log = log
        config = initial
    }

    public func current() -> HVFGuestWatchdogConfig {
        var info = stat()
        let seen = stat(file.path, &info) == 0 ? HVFMachineConfig.FileIdentity(info) : nil
        let config = lock.withLock { () -> HVFGuestWatchdogConfig in
            // A file that is gone keeps what was last read from it.
            guard let seen, seen != identity else { return self.config }
            identity = seen
            do {
                self.config = try HVFMachineConfig.load(from: file).watchdog ?? HVFGuestWatchdogConfig()
            } catch {
                log(
                    "guest watchdog: \(file.path) does not load (\(error.localizedDescription)); keeping "
                        + self.config.summary)
            }
            return self.config
        }
        guard let override else { return config }
        var overridden = config
        overridden.mode = override
        return overridden
    }
}
