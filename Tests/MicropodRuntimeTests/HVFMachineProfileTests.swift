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
        imageNames: "family", requiredHostPorts: [9090, 8080, 8080], hostReach: "refuse", dockerSocket: "any")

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
            HVFMachineProfile.Spec(hostReach: "allow"), layout: layout, status: { self.status() },
            hostReachSupport: { _ in .supported })
        let report = try HVFMachineProfile.apply(
            HVFMachineProfile.Spec(requiredHostPorts: [8080]), layout: layout, status: { self.status() },
            hostReachSupport: { _ in .supported })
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
            HVFMachineProfile.Spec(imageNames: "family", requiredHostPorts: [22]),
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
            HVFMachineProfile.Spec(requiredHostPorts: [8080], hostReach: "refuse"), layout: layout,
            status: { self.status(state) }, hostReachSupport: { _ in .supported })
        XCTAssertTrue(report.running)
        XCTAssertEqual(report.requiredHostPorts.applied, [7000])
        XCTAssertTrue(report.requiredHostPorts.restartNeeded)
        XCTAssertEqual(report.hostReach.applied, "refuse")
        XCTAssertFalse(report.hostReach.restartNeeded)
        XCTAssertTrue(report.restartNeeded)
    }

    func testARestartIsDeferredWhileTheMachineRunsWorkAndDoneWhenIdle() async throws {
        let state = running(ports: [7000], reach: "refuse")
        let report = try HVFMachineProfile.apply(
            HVFMachineProfile.Spec(requiredHostPorts: [8080]), layout: layout, status: { self.status(state) },
            hostReachSupport: { _ in .supported })
        var restarts = 0
        let deferred = try await HVFMachineProfile.restartIfNeeded(
            report, ifIdle: true, busy: { "draining (2 containers)" }, restart: { restarts += 1 }, reread: { report })
        XCTAssertEqual(restarts, 0)
        XCTAssertEqual(deferred.restart?.performed, false)
        XCTAssertTrue(deferred.restart?.deferred?.contains("draining (2 containers)") == true)

        let after = running(ports: [7000, 8080], reach: "refuse")
        let done = try await HVFMachineProfile.restartIfNeeded(
            report, ifIdle: true, busy: { nil }, restart: { restarts += 1 },
            reread: {
                HVFMachineProfile.report(
                    layout: self.layout, config: (try? HVFMachineConfig.load(from: self.layout.config)) ?? .init(),
                    status: self.status(after), hostReachSupport: { _ in .supported })
            })
        XCTAssertEqual(restarts, 1)
        XCTAssertEqual(done.restart?.performed, true)
        XCTAssertFalse(done.restartNeeded)
        XCTAssertEqual(done.requiredHostPorts.applied, [7000, 8080])
        XCTAssertTrue(done.requiredHostPorts.changed, "what this call wrote survives the re-read")
        XCTAssertEqual(done.requiredHostPorts.desired, [8080])

        let nothing = try await HVFMachineProfile.restartIfNeeded(
            done, ifIdle: false, busy: { "busy" }, restart: { restarts += 1 }, reread: { done })
        XCTAssertEqual(restarts, 1, "no restart when nothing waits for one")
        XCTAssertEqual(nothing.restart?.performed, false)
        XCTAssertNil(nothing.restart?.deferred)
    }

    func testAProfileDocumentIsReadStrictly() throws {
        let spec = try HVFMachineProfile.Spec.decode(
            Data(#"{"schemaVersion": 1, "imageNames": "family", "requiredHostPorts": [8080]}"#.utf8))
        XCTAssertEqual(spec, HVFMachineProfile.Spec(imageNames: "family", requiredHostPorts: [8080]))
        XCTAssertThrowsError(try HVFMachineProfile.Spec.decode(Data(#"{"imageName": "family"}"#.utf8)))
        XCTAssertThrowsError(try HVFMachineProfile.Spec.decode(Data(#"{"schemaVersion": 2}"#.utf8)))
        XCTAssertThrowsError(try HVFMachineProfile.Spec.decode(Data("[]".utf8)))
    }

    /// The report as RigService answers it.
    func testTheReportIsRigServicesMachineProfile() throws {
        let report = try HVFMachineProfile.apply(
            rig, layout: layout, status: { self.status(self.running(ports: [7000], reach: "refuse")) },
            hostReachSupport: { _ in .supported })
        let message = report.message
        XCTAssertEqual(message.schemaVersion, 1)
        XCTAssertEqual(message.imageNames.desired, "family")
        XCTAssertFalse(message.imageNames.hasApplied, "no supervisor lock in the test: nothing read")
        XCTAssertEqual(message.requiredHostPorts.configured, [7000, 8080, 9090])
        XCTAssertEqual(message.requiredHostPorts.applied, [7000])
        XCTAssertTrue(message.requiredHostPorts.appliedKnown)
        XCTAssertTrue(message.requiredHostPorts.restartNeeded)
        XCTAssertEqual(message.hostReach.applied, "refuse")
        XCTAssertTrue(message.restartNeeded)
        let spec = HVFMachineProfile.Spec(
            Micropod_V1_MachineProfileSpec.with {
                $0.imageNames = "family"
                $0.requiredHostPorts = [8080]
            })
        XCTAssertEqual(spec, HVFMachineProfile.Spec(imageNames: "family", requiredHostPorts: [8080]))
    }
}
