import Foundation
import MicropodCore
import XCTest

@testable import MicropodRuntime

/// A rig's profile in one call: each setting set as its own command sets it,
/// in one machine.json write and only where it differs, reported per setting.
final class HVFMachineProfileTests: XCTestCase {
    private var root: URL!
    private var layout: HVFMachineLayout!

    override func setUpWithError() throws {
        root = URL(fileURLWithPath: "/tmp/mphvf-profile-\(UUID().uuidString.prefix(8))")
        layout = HVFMachineLayout(root: root)
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
        try HVFMachineConfig(allowHostPorts: [7000]).save(to: layout.config)
    }

    override func tearDown() {
        try? FileManager.default.removeItem(at: root)
    }

    private func status(_ state: HVFMachineState? = nil) -> HVFMachineStatus {
        HVFMachineStatus(
            root: root.path, socket: layout.dockerSocket.path, missing: [], problem: nil,
            supervisorAlive: state != nil, phase: state == nil ? .stopped : .running, state: state, stateError: nil)
    }

    private func running(ports: [UInt16], reach: String) -> HVFMachineState {
        var state = HVFMachineState(phase: .running, supervisorPID: 1, vmmPID: 2, allowHostPorts: ports)
        state.hostReach =
            HVFHostReachPlan(
                config: HVFMachineConfig(hostReach: reach), support: .supported, payload: "p"
            ).summary
        return state
    }

    private let rig = HVFMachineProfile.Spec(
        imageNames: "family", requiredHostPorts: [9090, 8080, 8080], hostReach: "refuse", dockerSocket: "any",
        allowLoosen: ["requiredHostPorts", "dockerSocket"])

    func testAProfileIsAppliedInOneWriteAndReportedPerSetting() throws {
        let report = try HVFMachineProfile.apply(
            rig, layout: layout, status: { self.status() }, hostReachSupport: { _ in .supported })
        let config = try HVFMachineConfig.load(from: layout.config)
        XCTAssertEqual(config.allowHostPorts, [7000, 8080, 9090], "added, never removed")
        XCTAssertEqual(config.hostReach, "refuse")
        XCTAssertEqual(config.effectiveCachePolicy.effectiveImageNames, .family)
        XCTAssertEqual(config.effectiveCachePolicy.effectiveDockerSocket, .any)

        XCTAssertEqual(report.schemaVersion, 1)
        XCTAssertFalse(report.running)
        XCTAssertTrue(report.changed)
        XCTAssertEqual(report.imageNames.desired, "family")
        XCTAssertEqual(report.imageNames.configured, "family")
        XCTAssertNil(report.imageNames.applied, "nothing runs")
        XCTAssertTrue(report.imageNames.changed)
        XCTAssertEqual(report.requiredHostPorts.desired, [8080, 9090])
        XCTAssertEqual(report.requiredHostPorts.configured, [7000, 8080, 9090])
        XCTAssertEqual(report.requiredHostPorts.added, [8080, 9090])
        XCTAssertTrue(report.requiredHostPorts.changed)
        XCTAssertEqual(report.hostReach.configured, "refuse")
        XCTAssertTrue(report.hostReach.changed, "refuse is written over an absent key")
        XCTAssertEqual(report.dockerSocket.configured, "any")
        XCTAssertTrue(report.dockerSocket.changed)
        XCTAssertFalse(report.restartNeeded, "a stopped machine applies it at its next start")
        XCTAssertTrue(report.warnings.contains(HVFMachineHostAccess.portExposure(8080)), "\(report.warnings)")
        XCTAssertEqual(report.loosened, ["requiredHostPorts", "dockerSocket"])

        // The same profile again changes nothing and writes nothing: the
        // file is not even replaced (a save writes a new one and renames it).
        let written = try Data(contentsOf: layout.config)
        let inode = try FileManager.default.attributesOfItem(atPath: layout.config.path)[.systemFileNumber] as? UInt64
        let again = try HVFMachineProfile.apply(
            rig, layout: layout, status: { self.status() }, hostReachSupport: { _ in .supported })
        XCTAssertFalse(again.changed)
        for setting in [again.imageNames, again.hostReach, again.dockerSocket] { XCTAssertFalse(setting.changed) }
        XCTAssertFalse(again.requiredHostPorts.changed)
        XCTAssertEqual(again.requiredHostPorts.added, [])
        XCTAssertEqual(again.warnings, [])
        XCTAssertEqual(try Data(contentsOf: layout.config), written)
        XCTAssertEqual(
            try FileManager.default.attributesOfItem(atPath: layout.config.path)[.systemFileNumber] as? UInt64, inode,
            "machine.json was written again")
    }

    func testASettingTheProfileLeavesOutIsLeftAsItIs() throws {
        _ = try HVFMachineProfile.apply(
            HVFMachineProfile.Spec(hostReach: "allow", allowLoosen: ["hostReach"]), layout: layout,
            status: { self.status() }, hostReachSupport: { _ in .supported })
        let report = try HVFMachineProfile.apply(
            HVFMachineProfile.Spec(requiredHostPorts: [8080], allowLoosen: ["requiredHostPorts"]), layout: layout,
            status: { self.status() }, hostReachSupport: { _ in .supported })
        XCTAssertNil(report.hostReach.desired)
        XCTAssertEqual(report.hostReach.configured, "allow")
        XCTAssertFalse(report.hostReach.changed)
        XCTAssertNil(report.imageNames.desired)
        XCTAssertEqual(report.imageNames.configured, "shared")
        XCTAssertEqual(try HVFMachineConfig.load(from: layout.config).allowHostPorts, [7000, 8080])
    }

    func testAValueNoSettingTakesWritesNothing() throws {
        let before = try Data(contentsOf: layout.config)
        for spec in [
            HVFMachineProfile.Spec(imageNames: "mine"), HVFMachineProfile.Spec(hostReach: "maybe"),
            HVFMachineProfile.Spec(dockerSocket: "everyone"),
            HVFMachineProfile.Spec(
                imageNames: "family", requiredHostPorts: [22], allowLoosen: ["requiredHostPorts"]),
            HVFMachineProfile.Spec(requiredHostPorts: [0], allowLoosen: ["requiredHostPorts"]),
            HVFMachineProfile.Spec(imageNames: "family", allowLoosen: ["everything"]),
        ] {
            XCTAssertThrowsError(try HVFMachineProfile.apply(spec, layout: layout, status: { self.status() }))
            XCTAssertEqual(try Data(contentsOf: layout.config), before, "\(spec) wrote machine.json")
        }
    }

    /// A running machine: host ports and host reach wait for a restart; the
    /// report says so per setting and in all.
    func testARunningMachineReportsWhatWaitsForARestart() throws {
        let state = running(ports: [7000], reach: "refuse")
        let report = try HVFMachineProfile.apply(
            HVFMachineProfile.Spec(requiredHostPorts: [8080], hostReach: "refuse", allowLoosen: ["requiredHostPorts"]),
            layout: layout, status: { self.status(state) }, hostReachSupport: { _ in .supported })
        XCTAssertTrue(report.running)
        XCTAssertEqual(report.requiredHostPorts.applied, [7000])
        XCTAssertTrue(report.requiredHostPorts.restartNeeded)
        XCTAssertEqual(report.hostReach.applied, "refuse")
        XCTAssertFalse(report.hostReach.restartNeeded)
        XCTAssertTrue(report.restartNeeded)
    }

    /// A loosening (a new host port, host reach allow, the Docker socket
    /// to any) is refused unless the profile names it in allowLoosen, naming
    /// what would loosen, and writes nothing; named, it is made and logged.
    /// A tightening, and a port already allowed, needs no opt-in.
    func testALooseningIsMadeOnlyWhenTheProfileNamesIt() throws {
        let before = try Data(contentsOf: layout.config)
        for (spec, named) in [
            (HVFMachineProfile.Spec(requiredHostPorts: [8080, 7000]), "host ports 8080 opened"),
            (HVFMachineProfile.Spec(hostReach: "allow"), "host reach refuse → allow"),
            (HVFMachineProfile.Spec(dockerSocket: "any"), "Docker socket trusted → any"),
            (
                HVFMachineProfile.Spec(
                    requiredHostPorts: [8080], dockerSocket: "any", allowLoosen: ["requiredHostPorts"]),
                "Docker socket trusted → any"
            ),
        ] {
            XCTAssertThrowsError(
                try HVFMachineProfile.apply(
                    spec, layout: layout, status: { self.status() }, hostReachSupport: { _ in .supported })
            ) { error in
                let message = error.localizedDescription
                XCTAssertTrue(message.hasPrefix("failedPrecondition: "), message)
                XCTAssertTrue(message.contains(named), message)
                XCTAssertTrue(message.contains("in allowLoosen"), message)
            }
            XCTAssertEqual(try Data(contentsOf: layout.config), before, "\(spec) wrote machine.json")
        }
        XCTAssertFalse(FileManager.default.fileExists(atPath: HVFMachineProfile.logURL(layout).path))

        // Not loosening: a port already allowed, refuse, trusted.
        let tight = try HVFMachineProfile.apply(
            HVFMachineProfile.Spec(requiredHostPorts: [7000], hostReach: "refuse", dockerSocket: "trusted"),
            layout: layout, status: { self.status() }, hostReachSupport: { _ in .supported })
        XCTAssertEqual(tight.loosened, [])

        let loose = try HVFMachineProfile.apply(
            HVFMachineProfile.Spec(
                requiredHostPorts: [8080], hostReach: "allow", dockerSocket: "any",
                allowLoosen: ["requiredHostPorts", "hostReach", "dockerSocket"]),
            layout: layout, status: { self.status() }, origin: "a test", hostReachSupport: { _ in .supported })
        XCTAssertEqual(loose.loosened, ["requiredHostPorts", "hostReach", "dockerSocket"])
        let config = try HVFMachineConfig.load(from: layout.config)
        XCTAssertEqual(config.allowHostPorts, [7000, 8080])
        XCTAssertEqual(config.hostReach, "allow")
        XCTAssertEqual(config.effectiveCachePolicy.effectiveDockerSocket, .any)
        let log = try String(contentsOf: HVFMachineProfile.logURL(layout), encoding: .utf8)
        for line in [
            "a test: loosened host ports 8080 opened", "a test: loosened host reach refuse → allow",
            "a test: loosened Docker socket trusted → any",
        ] {
            XCTAssertTrue(log.contains(line), log)
        }
    }

    /// Records what a restart's admission and restart did, in order.
    private final class Steps: @unchecked Sendable {
        private let lock = NSLock()
        private var list: [String] = []
        func append(_ step: String) { lock.withLock { list.append(step) } }
        var all: [String] { lock.withLock { list } }
    }

    private func admission(_ steps: Steps, busy: String?, closeFails: Bool = false) -> HVFMachineProfile.Admission {
        HVFMachineProfile.Admission(
            close: {
                steps.append("close")
                if closeFails { throw MicropodError.message("unavailable: drain.json could not be written") }
            },
            busy: {
                steps.append("check")
                return busy
            },
            release: { steps.append("release") })
    }

    /// With ifIdle, admission is closed before the machine is asked what
    /// runs, the restart happens only while nothing does, and admission
    /// opens again after: nothing created between the check and the restart
    /// is killed.
    func testARestartIfIdleClosesAdmissionChecksRestartsAndReleases() async throws {
        let state = running(ports: [7000], reach: "refuse")
        let report = try HVFMachineProfile.apply(
            HVFMachineProfile.Spec(requiredHostPorts: [8080], allowLoosen: ["requiredHostPorts"]), layout: layout,
            status: { self.status(state) }, hostReachSupport: { _ in .supported })

        let busySteps = Steps()
        let deferred = try await HVFMachineProfile.restartIfNeeded(
            report, ifIdle: true, admission: admission(busySteps, busy: "2 running container(s)"),
            restart: { busySteps.append("restart") }, reread: { report })
        XCTAssertEqual(busySteps.all, ["close", "check", "release"])
        XCTAssertEqual(deferred.restart?.performed, false)
        XCTAssertTrue(deferred.restart?.deferred?.contains("2 running container(s)") == true)

        let idleSteps = Steps()
        let after = running(ports: [7000, 8080], reach: "refuse")
        let done = try await HVFMachineProfile.restartIfNeeded(
            report, ifIdle: true, admission: admission(idleSteps, busy: nil),
            restart: { idleSteps.append("restart") },
            reread: {
                HVFMachineProfile.report(
                    layout: self.layout, config: (try? HVFMachineConfig.load(from: self.layout.config)) ?? .init(),
                    status: self.status(after), hostReachSupport: { _ in .supported })
            })
        XCTAssertEqual(idleSteps.all, ["close", "check", "restart", "release"])
        XCTAssertEqual(done.restart?.performed, true)
        XCTAssertFalse(done.restartNeeded)
        XCTAssertEqual(done.requiredHostPorts.applied, [7000, 8080])
        XCTAssertTrue(done.requiredHostPorts.changed, "what this call wrote survives the re-read")
        XCTAssertEqual(done.requiredHostPorts.desired, [8080])
        XCTAssertEqual(done.loosened, ["requiredHostPorts"])

        // Admission that cannot be closed: no restart.
        let failing = Steps()
        do {
            _ = try await HVFMachineProfile.restartIfNeeded(
                report, ifIdle: true, admission: admission(failing, busy: nil, closeFails: true),
                restart: { failing.append("restart") }, reread: { report })
            XCTFail("a restart without closed admission")
        } catch {}
        XCTAssertEqual(failing.all, ["close"])

        // A failed restart still opens admission again.
        let broken = Steps()
        do {
            _ = try await HVFMachineProfile.restartIfNeeded(
                report, ifIdle: true, admission: admission(broken, busy: nil),
                restart: {
                    broken.append("restart")
                    throw MicropodError.message("internal: the machine did not stop")
                }, reread: { report })
            XCTFail("the restart's error was swallowed")
        } catch {}
        XCTAssertEqual(broken.all, ["close", "check", "restart", "release"])

        let none = Steps()
        let nothing = try await HVFMachineProfile.restartIfNeeded(
            done, ifIdle: false, admission: admission(none, busy: "busy"), restart: { none.append("restart") },
            reread: { done })
        XCTAssertEqual(none.all, [], "no restart when nothing waits for one")
        XCTAssertEqual(nothing.restart?.performed, false)
        XCTAssertNil(nothing.restart?.deferred)
    }

    private struct Probe: HVFDrainCoordinating {
        var answer: Result<HVFWorkloads, any Error>
        func activeWorkloads() async throws -> HVFWorkloads { try answer.get() }
    }

    /// What runs is asked of the engine itself: any failure to answer is
    /// busy, and so is image work or a build with no container to show.
    func testBusyIsAskedOfTheEngineAndAnUnansweredProbeIsBusy() async throws {
        let client = HVFMachineClient(layout: layout)
        struct Stalled: LocalizedError { var errorDescription: String? { "timed out after 2s" } }
        let stopped = await HVFMachineProfile.busy(client: client, probe: Probe(answer: .failure(Stalled())))
        XCTAssertNil(stopped, "a machine that is not running runs nothing")

        let held = try XCTUnwrap(try HVFFileLock.acquire(layout.supervisorLock, wait: .zero))
        defer { held.release() }
        let unanswered = await HVFMachineProfile.busy(client: client, probe: Probe(answer: .failure(Stalled())))
        XCTAssertEqual(unanswered, "could not tell what runs: timed out after 2s")
        let idle = await HVFMachineProfile.busy(
            client: client, probe: Probe(answer: .success(HVFWorkloads(containers: 0, sessions: 0))))
        XCTAssertNil(idle)
        let pulling = await HVFMachineProfile.busy(
            client: client, probe: Probe(answer: .success(HVFWorkloads(containers: 0, imageOperations: 1))))
        XCTAssertNotNil(pulling, "an image pull in flight is work")
        let building = await HVFMachineProfile.busy(
            client: client, probe: Probe(answer: .success(HVFWorkloads(containers: 0, builds: 1))))
        XCTAssertNotNil(building, "a build is work")
    }

    /// A coordinator's drain (an upgrade's) set between the profile's check
    /// and its write is never replaced, and so never released by the
    /// profile: the set-if-absent is atomic under the drain lock, and the
    /// coordinator's drain lands after it.
    func testTheProfilesDrainNeverReplacesACoordinatorsDrain() async throws {
        let layout = layout!
        let idle = HVFMachineDrain.WorkloadsHook(
            isRunning: { false }, activeWorkloads: { HVFWorkloads(containers: 0, sessions: 0) })
        let coordinatorDone = DispatchSemaphore(value: 0)
        let owned = try HVFMachineDrain.setIfAbsent(
            layout: layout, reason: "machine profile", operationID: "machine-profile-1", ttl: .seconds(600),
            checked: {
                Task.detached {
                    _ = try? await HVFMachineDrain.drain(
                        layout: layout, reason: "upgrade", operationID: "upgrade-1", hook: idle)
                    coordinatorDone.signal()
                }
                Thread.sleep(forTimeInterval: 0.3)
            })
        XCTAssertTrue(owned)
        XCTAssertEqual(coordinatorDone.wait(timeout: .now() + 10), .success)
        HVFMachineDrain.releaseIfOwned(layout: layout, operationID: "machine-profile-1")
        XCTAssertTrue(HVFMachineDrain.isDraining(layout: layout), "the coordinator's drain was lifted")
        XCTAssertEqual(HVFMachineDrainState.load(from: layout.drainState)?.operationID, "upgrade-1")

        // A drain already in place: not set, so not the profile's to release.
        XCTAssertFalse(
            try HVFMachineDrain.setIfAbsent(
                layout: layout, reason: "machine profile", operationID: "machine-profile-2", ttl: .seconds(600)))
        HVFMachineDrain.releaseIfOwned(layout: layout, operationID: "machine-profile-2")
        XCTAssertEqual(HVFMachineDrainState.load(from: layout.drainState)?.operationID, "upgrade-1")
    }

    /// The release is compare-and-delete under the same lock: a coordinator's
    /// drain set between the compare and the delete stays.
    func testTheProfilesReleaseNeverDeletesADrainSetMeanwhile() async throws {
        let layout = layout!
        let idle = HVFMachineDrain.WorkloadsHook(
            isRunning: { false }, activeWorkloads: { HVFWorkloads(containers: 0, sessions: 0) })
        XCTAssertTrue(
            try HVFMachineDrain.setIfAbsent(
                layout: layout, reason: "machine profile", operationID: "machine-profile-1", ttl: .seconds(600)))
        let coordinatorDone = DispatchSemaphore(value: 0)
        HVFMachineDrain.releaseIfOwned(
            layout: layout, operationID: "machine-profile-1",
            checked: {
                Task.detached {
                    _ = try? await HVFMachineDrain.drain(
                        layout: layout, reason: "upgrade", operationID: "upgrade-1", hook: idle)
                    coordinatorDone.signal()
                }
                Thread.sleep(forTimeInterval: 0.3)
            })
        XCTAssertEqual(coordinatorDone.wait(timeout: .now() + 10), .success)
        XCTAssertTrue(HVFMachineDrain.isDraining(layout: layout), "the coordinator's drain was deleted")
        XCTAssertEqual(HVFMachineDrainState.load(from: layout.drainState)?.operationID, "upgrade-1")
    }

    private func socketAny() throws {
        var config = try HVFMachineConfig.load(from: layout.config)
        config.cache = HVFMachineCachePolicy(dockerSocket: .any)
        try config.save(to: layout.config)
    }

    private func applyTrusted(
        _ steps: Steps, busy: String?, ifIdle: Bool, running: Bool = true, restartIfNeeded: Bool = false,
        spec: HVFMachineProfile.Spec = HVFMachineProfile.Spec(dockerSocket: "trusted")
    ) async throws -> HVFMachineProfile.Report {
        let state = running ? self.running(ports: [7000], reach: "refuse") : nil
        return try await HVFMachineProfile.apply(
            spec, layout: layout, status: { self.status(state) }, origin: "a test", ifIdle: ifIdle,
            restartIfNeeded: restartIfNeeded, admission: admission(steps, busy: busy), enginePolicy: { nil },
            restart: { steps.append("restart") },
            reread: {
                HVFMachineProfile.report(
                    layout: self.layout, config: (try? HVFMachineConfig.load(from: self.layout.config)) ?? .init(),
                    status: self.status(self.running(ports: [7000, 8080], reach: "refuse")),
                    hostReachSupport: { _ in .supported })
            }, hostReachSupport: { _ in .supported })
    }

    /// dockerSocket any → trusted takes the family-scoped Docker API from
    /// running jobs: on a running machine it is made only while nothing runs.
    /// Without ifIdle a busy machine defers it (nothing written); with ifIdle
    /// it goes through the drain. It is reported as tightened.
    func testADockerSocketTighteningWaitsForAnIdleMachine() async throws {
        try socketAny()
        let busy = Steps()
        let deferred = try await applyTrusted(busy, busy: "2 running container(s)", ifIdle: false)
        XCTAssertEqual(busy.all, ["check"])
        XCTAssertEqual(try HVFMachineConfig.load(from: layout.config).effectiveCachePolicy.effectiveDockerSocket, .any)
        XCTAssertEqual(deferred.dockerSocket.desired, "trusted")
        XCTAssertFalse(deferred.dockerSocket.changed)
        XCTAssertTrue(deferred.dockerSocket.deferred?.contains("2 running container(s)") == true)
        XCTAssertTrue(deferred.dockerSocket.deferred?.contains("with ifIdle") == true)
        XCTAssertEqual(deferred.tightened, [])
        XCTAssertTrue(deferred.message.dockerSocket.hasDeferred)

        let drained = Steps()
        let stillBusy = try await applyTrusted(drained, busy: "1 build(s) running", ifIdle: true)
        XCTAssertEqual(drained.all, ["close", "check", "release"])
        XCTAssertNotNil(stillBusy.dockerSocket.deferred)
        XCTAssertEqual(try HVFMachineConfig.load(from: layout.config).effectiveCachePolicy.effectiveDockerSocket, .any)

        let idle = Steps()
        let made = try await applyTrusted(idle, busy: nil, ifIdle: true)
        XCTAssertEqual(idle.all, ["close", "check", "release"])
        XCTAssertNil(made.dockerSocket.deferred)
        XCTAssertTrue(made.dockerSocket.changed)
        XCTAssertEqual(made.tightened, ["dockerSocket"])
        XCTAssertEqual(made.message.tightened, ["dockerSocket"])
        XCTAssertEqual(
            try HVFMachineConfig.load(from: layout.config).effectiveCachePolicy.effectiveDockerSocket, .trusted)
        XCTAssertTrue(
            try String(contentsOf: HVFMachineProfile.logURL(layout), encoding: .utf8).contains(
                "a test: tightened Docker socket any → trusted"))

        // Idle without ifIdle: made at once after the check.
        try socketAny()
        let quick = Steps()
        let atOnce = try await applyTrusted(quick, busy: nil, ifIdle: false)
        XCTAssertEqual(quick.all, ["check"])
        XCTAssertEqual(atOnce.tightened, ["dockerSocket"])

        // A stopped machine runs no job: made, no check.
        try socketAny()
        let stopped = Steps()
        let next = try await applyTrusted(stopped, busy: "busy", ifIdle: false, running: false)
        XCTAssertEqual(stopped.all, [])
        XCTAssertEqual(next.tightened, ["dockerSocket"])
    }

    /// With ifIdle and a restart needed too, admission is closed once and
    /// released once, after the restart.
    func testATighteningAndARestartShareOneDrain() async throws {
        try socketAny()
        let steps = Steps()
        let report = try await applyTrusted(
            steps, busy: nil, ifIdle: true, restartIfNeeded: true,
            spec: HVFMachineProfile.Spec(
                requiredHostPorts: [8080], dockerSocket: "trusted", allowLoosen: ["requiredHostPorts"]))
        XCTAssertEqual(steps.all, ["close", "check", "check", "restart", "release"])
        XCTAssertEqual(report.restart?.performed, true)
        XCTAssertEqual(report.tightened, ["dockerSocket"], "kept across the re-read")
    }

    func testHostReachToRefuseIsATightening() throws {
        _ = try HVFMachineProfile.apply(
            HVFMachineProfile.Spec(hostReach: "allow", allowLoosen: ["hostReach"]), layout: layout,
            status: { self.status() }, hostReachSupport: { _ in .supported })
        let report = try HVFMachineProfile.apply(
            HVFMachineProfile.Spec(hostReach: "refuse"), layout: layout, status: { self.status() },
            hostReachSupport: { _ in .supported })
        XCTAssertEqual(report.tightened, ["hostReach"])
        XCTAssertEqual(report.loosened, [])
    }

    /// The profile's drain: one it sets is released after, and only it; a
    /// drain another caller set stays.
    func testTheProfilesDrainReleasesOnlyItsOwn() throws {
        try HVFMachineDrainState(draining: true, reason: "someone else's", operationID: "theirs", startedAt: Date())
            .save(to: layout.drainState)
        HVFMachineDrain.releaseIfOwned(layout: layout, operationID: "machine-profile-1")
        XCTAssertTrue(HVFMachineDrain.isDraining(layout: layout))
        HVFMachineDrain.releaseIfOwned(layout: layout, operationID: "theirs")
        XCTAssertFalse(HVFMachineDrain.isDraining(layout: layout))
    }

    /// imageNames and dockerSocket are reported applied as the running
    /// engine says it applies them, never from the host's copy of its
    /// policy file; without the engine's word they are unknown.
    func testAppliedIsWhatTheEngineReports() throws {
        let state = running(ports: [7000], reach: "refuse")
        var config = try HVFMachineConfig.load(from: layout.config)
        config.cache = HVFMachineCachePolicy(dockerSocket: .any, imageNames: .family)
        // The host's copy says family and any: the engine has not taken it.
        let held = try XCTUnwrap(try HVFFileLock.acquire(layout.supervisorLock, wait: .zero))
        defer { held.release() }
        try HVFMachineCachePolicy.write(config.effectiveCachePolicy, layout: layout)

        let unknown = HVFMachineProfile.report(
            layout: layout, config: config, status: status(state), hostReachSupport: { _ in .supported })
        XCTAssertNil(unknown.imageNames.applied)
        XCTAssertFalse(unknown.imageNames.appliedKnown)
        XCTAssertNil(unknown.dockerSocket.applied)
        XCTAssertFalse(unknown.dockerSocket.appliedKnown)
        XCTAssertFalse(unknown.message.dockerSocket.appliedKnown)
        XCTAssertTrue(unknown.hostReach.appliedKnown, "host reach is the VMM supervisor's record")

        let engine = HVFMachineCachePolicy(dockerSocket: .trusted, imageNames: .shared)
        let known = HVFMachineProfile.report(
            layout: layout, config: config, status: status(state), enginePolicy: engine,
            hostReachSupport: { _ in .supported })
        XCTAssertEqual(known.imageNames.configured, "family")
        XCTAssertEqual(known.imageNames.applied, "shared")
        XCTAssertTrue(known.imageNames.appliedKnown)
        XCTAssertEqual(known.dockerSocket.configured, "any")
        XCTAssertEqual(known.dockerSocket.applied, "trusted")
        XCTAssertTrue(known.message.dockerSocket.appliedKnown)
        XCTAssertEqual(HVFMachineProfile.withEngine(unknown, policy: engine), known)

        let stopped = HVFMachineProfile.report(
            layout: layout, config: config, status: status(), enginePolicy: engine,
            hostReachSupport: { _ in .supported })
        XCTAssertNil(stopped.dockerSocket.applied, "a stopped machine applies nothing")
        XCTAssertFalse(stopped.dockerSocket.appliedKnown)
    }

    func testAProfileDocumentIsReadStrictly() throws {
        let spec = try HVFMachineProfile.Spec.decode(
            Data(#"{"schemaVersion": 1, "imageNames": "family", "requiredHostPorts": [8080]}"#.utf8))
        XCTAssertEqual(spec, HVFMachineProfile.Spec(imageNames: "family", requiredHostPorts: [8080]))
        XCTAssertThrowsError(try HVFMachineProfile.Spec.decode(Data(#"{"imageName": "family"}"#.utf8)))
        XCTAssertThrowsError(try HVFMachineProfile.Spec.decode(Data(#"{"schemaVersion": 2}"#.utf8)))
        XCTAssertThrowsError(try HVFMachineProfile.Spec.decode(Data("[]".utf8)))
        XCTAssertEqual(
            try HVFMachineProfile.Spec.decode(Data(#"{"dockerSocket": "any", "allowLoosen": ["dockerSocket"]}"#.utf8)),
            HVFMachineProfile.Spec(dockerSocket: "any", allowLoosen: ["dockerSocket"]))
        // A port out of range is refused, never clamped into range.
        for ports in ["[70000]", "[65536]", "[0]", "[-1]", "[8080, 70000]"] {
            XCTAssertThrowsError(
                try HVFMachineProfile.Spec.decode(Data(#"{"requiredHostPorts": \#(ports)}"#.utf8)), ports
            ) { error in
                XCTAssertTrue(error.localizedDescription.contains("is not a TCP port"), "\(error)")
            }
        }
    }

    /// The report as RigService answers it.
    func testTheReportIsRigServicesMachineProfile() throws {
        let report = try HVFMachineProfile.apply(
            rig, layout: layout, status: { self.status(self.running(ports: [7000], reach: "refuse")) },
            hostReachSupport: { _ in .supported })
        let message = report.message
        XCTAssertEqual(message.schemaVersion, 1)
        XCTAssertEqual(message.imageNames.desired, "family")
        XCTAssertFalse(message.imageNames.hasApplied, "no engine asked: unknown")
        XCTAssertFalse(message.imageNames.appliedKnown)
        XCTAssertEqual(message.loosened, ["requiredHostPorts", "dockerSocket"])
        XCTAssertEqual(message.requiredHostPorts.configured, [7000, 8080, 9090])
        XCTAssertEqual(message.requiredHostPorts.applied, [7000])
        XCTAssertTrue(message.requiredHostPorts.appliedKnown)
        XCTAssertTrue(message.requiredHostPorts.restartNeeded)
        XCTAssertEqual(message.hostReach.applied, "refuse")
        XCTAssertTrue(message.restartNeeded)
        let spec = try HVFMachineProfile.Spec(
            Micropod_V1_MachineProfileSpec.with {
                $0.imageNames = "family"
                $0.requiredHostPorts = [8080]
                $0.allowLoosen = ["requiredHostPorts"]
            })
        XCTAssertEqual(
            spec,
            HVFMachineProfile.Spec(
                imageNames: "family", requiredHostPorts: [8080], allowLoosen: ["requiredHostPorts"]))
        // 70000 is not clamped to 65535: it is refused.
        for port: UInt32 in [70000, 65536, 0] {
            XCTAssertThrowsError(
                try HVFMachineProfile.Spec(
                    Micropod_V1_MachineProfileSpec.with { $0.requiredHostPorts = [8080, port] }),
                "\(port)")
        }
        XCTAssertEqual(
            try HVFMachineProfile.Spec(Micropod_V1_MachineProfileSpec.with { $0.requiredHostPorts = [65535, 1] })
                .requiredHostPorts, [65535, 1])
    }
}
