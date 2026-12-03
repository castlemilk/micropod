import Darwin
import Foundation
import XCTest

@testable import MicropodCore

/// The health gate judges a rig on what it ran before the upgrade: a service
/// the rig does not run never fails it, a rollback is gated on the releases
/// that ran before, and a service that ran and stops running still fails it.
final class RigUpgradeHealthGateTests: XCTestCase {
    private let dockerShim = RetainedServiceLaunchAgent.label("docker-shim")
    private let sharedFS = RetainedServiceLaunchAgent.label("shared-fs")

    // MARK: Services the rig does not run

    /// An hvf rig: the engine serves the Docker endpoint, and the docker-shim
    /// job a desktop app once retained stays disabled (not loaded).
    func testDockerShimTheRigDoesNotRunDoesNotGateTheUpgrade() async throws {
        let fixture = try RigFixture()
        fixture.unload("docker-shim")
        try await fixture.engine.prepare(fixture.staged, options: fixture.options)
        let prepared = try fixture.journal()
        XCTAssertEqual(
            fixture.engine.expectation(prepared, restoring: false).components.map(\.name), ["shared-fs"])
        XCTAssertTrue(
            prepared.notes.contains {
                $0.hasPrefix("docker-shim is not health-gated: its launchd job \(dockerShim) was not loaded")
            }, "\(prepared.notes)")

        let journal = try await fixture.engine.run()
        XCTAssertEqual(journal.phase, .completed, journal.reason ?? "")
        XCTAssertFalse(fixture.launch.calls.get().contains("bootstrap " + dockerShim), "an unused job is not started")
        XCTAssertNil(fixture.launch.loaded.get()[dockerShim])
        // Its record still moves, so it would start the new release if loaded later.
        let record = try RetainedServiceLaunchAgent.readRecord(
            RetainedServiceLaunchAgent.recordURL("docker-shim", servicesRoot: fixture.layout.servicesRoot))
        XCTAssertEqual(record.sourceVersion, "0.14.1")
        XCTAssertNotNil(fixture.launch.loaded.get()[sharedFS])
    }

    func testUnusedServiceWithARecordItCannotMoveDoesNotRefuseTheUpgrade() async throws {
        let fixture = try RigFixture()
        fixture.unload("docker-shim")
        let record = RetainedServiceLaunchAgent.recordURL("docker-shim", servicesRoot: fixture.layout.servicesRoot)
        try Data("{\"schema\": 0}".utf8).write(to: record)
        fixture.originals = fixture.snapshot()
        try await fixture.engine.prepare(fixture.staged, options: fixture.options)
        let prepared = try fixture.journal()
        XCTAssertFalse(prepared.services.contains { $0.id == "docker-shim" })
        XCTAssertFalse(prepared.files.contains { $0.installed == record.path })
        XCTAssertTrue(
            prepared.notes.contains { $0.hasPrefix("docker-shim was left as it is: its launchd job") },
            "\(prepared.notes)")
        let journal = try await fixture.engine.run()
        XCTAssertEqual(journal.phase, .completed, journal.reason ?? "")
        XCTAssertEqual(try Data(contentsOf: record), Data("{\"schema\": 0}".utf8))

        // A job that is loaded still refuses: its replacement is not optional.
        let loaded = try RigFixture()
        try Data("{\"schema\": 0}".utf8).write(
            to: RetainedServiceLaunchAgent.recordURL("docker-shim", servicesRoot: loaded.layout.servicesRoot))
        do {
            try await loaded.engine.prepare(loaded.staged, options: loaded.options)
            XCTFail("prepared over a running service's unreadable record")
        } catch {
            XCTAssertNil(try RigUpgradeStore(layout: loaded.layout).read())
        }
    }

    func testServiceThatWasNotRunningBeforeIsNotRequiredAfter() async throws {
        let fixture = try RigFixture()
        fixture.health.brokenServices.update { $0 = ["shared-fs 0.14.0", "shared-fs 0.14.1"] }
        try await fixture.engine.prepare(fixture.staged, options: fixture.options)
        let prepared = try fixture.journal()
        XCTAssertEqual(
            fixture.engine.expectation(prepared, restoring: false).components.map(\.name), ["docker-shim"])
        XCTAssertTrue(
            prepared.notes.contains {
                $0.contains("shared-fs is not health-gated") && $0.contains("Ping reported it stopped")
            }, "\(prepared.notes)")
        let journal = try await fixture.engine.run()
        XCTAssertEqual(journal.phase, .completed, journal.reason ?? "")
    }

    // MARK: Required services

    func testRequiredServiceThatStopsServingFailsTheGateAndRollsBack() async throws {
        let fixture = try RigFixture()
        fixture.health.brokenServices.update { $0 = ["shared-fs 0.14.1"] }
        try await fixture.engine.prepare(fixture.staged, options: fixture.options)
        let journal = try await fixture.engine.run()
        fixture.assertRestored(journal)
        let failure = journal.failure ?? ""
        XCTAssertTrue(failure.contains("shared-fs is stopped at 0.14.1, not running 0.14.1"), failure)
        let log = fixture.layout.servicesRoot.appendingPathComponent("shared-fs.log").path
        XCTAssertTrue(
            failure.contains("it ran before the upgrade from launchd job \(sharedFS); its log is \(log)"), failure)
        XCTAssertFalse(journal.reason?.contains("own health gate") == true, journal.reason ?? "")
    }

    // MARK: Rollback

    /// Gamma-128GB on 2026-12-03: the 0.14.2 app was installed without a rig
    /// upgrade, so shared-fs still ran its 0.13.0 record, and docker-shim's
    /// job was disabled when the engine took over the Docker endpoint.
    func testRollbackIsGatedOnTheReleasesThatRanBefore() async throws {
        let fixture = try RigFixture()
        try fixture.retain("docker-shim", onPayload: "0.13.0", loaded: false)
        try fixture.retain("shared-fs", onPayload: "0.13.0")
        fixture.health.connectDown.update { $0 = ["0.14.1"] }
        try await fixture.engine.prepare(fixture.staged, options: fixture.options)
        let prepared = try fixture.journal()
        XCTAssertEqual(
            prepared.baseline.observed?.first { $0.name == "shared-fs" },
            RigObservedComponent(name: "shared-fs", version: "0.13.0", state: "running"))
        XCTAssertEqual(
            fixture.engine.expectation(prepared, restoring: false).components,
            [
                RigComponentExpectation(
                    name: "shared-fs", version: "0.14.1",
                    remedy: "it ran before the upgrade from launchd job \(sharedFS); its log is "
                        + fixture.layout.servicesRoot.appendingPathComponent("shared-fs.log").path)
            ])
        XCTAssertEqual(
            fixture.engine.expectation(prepared, restoring: true).components.map(\.version), ["0.13.0"])

        let journal = try await fixture.engine.run()
        XCTAssertEqual(journal.phase, .rolledBack, journal.reason ?? "")
        XCTAssertEqual(fixture.snapshot(), fixture.originals, "every file is back as it was")
        let failure = journal.failure ?? ""
        XCTAssertTrue(failure.contains("The Connect API did not answer Ping"), failure)
        XCTAssertFalse(failure.contains("docker-shim"), failure)
        let reason = journal.reason ?? ""
        XCTAssertFalse(reason.contains("own health gate"), reason)
        XCTAssertNil(fixture.launch.loaded.get()[dockerShim])
        XCTAssertTrue(
            fixture.launch.loaded.get()[sharedFS]?.program.contains("/0.13.0-earlier/") == true,
            "shared-fs runs its 0.13.0 payload again")
        let rollbackGate = try XCTUnwrap(fixture.health.checks.get().last)
        XCTAssertEqual(rollbackGate.version, "0.14.0")
        XCTAssertEqual(rollbackGate.components.map { "\($0.name) \($0.version)" }, ["shared-fs 0.13.0"])
    }

    func testUpgradeMovesAServiceThatLaggedTheApp() async throws {
        let fixture = try RigFixture()
        try fixture.retain("docker-shim", onPayload: "0.13.0", loaded: false)
        try fixture.retain("shared-fs", onPayload: "0.13.0")
        try await fixture.engine.prepare(fixture.staged, options: fixture.options)
        let journal = try await fixture.engine.run()
        XCTAssertEqual(journal.phase, .completed, journal.reason ?? "")
        let record = try RetainedServiceLaunchAgent.readRecord(
            RetainedServiceLaunchAgent.recordURL("shared-fs", servicesRoot: fixture.layout.servicesRoot))
        XCTAssertEqual(record.executable, journal.targetPayload + "/Contents/MacOS/micropod-sharedfs")
        XCTAssertEqual(fixture.launch.loaded.get()[sharedFS]?.program, record.executable)
    }

    /// A journal written before `observed` was kept, resumed by this engine:
    /// only loaded services are gated, and a rollback falls back to the app's release.
    func testJournalWithoutObservedComponentsGatesOnlyLoadedServices() async throws {
        let fixture = try RigFixture()
        fixture.unload("docker-shim")
        try await fixture.engine.prepare(fixture.staged, options: fixture.options)
        var data = try Data(contentsOf: fixture.layout.journalURL)
        var object = try XCTUnwrap(JSONSerialization.jsonObject(with: data) as? [String: Any])
        var baseline = try XCTUnwrap(object["baseline"] as? [String: Any])
        XCTAssertNotNil(baseline.removeValue(forKey: "observed"))
        object["baseline"] = baseline
        data = try JSONSerialization.data(withJSONObject: object)
        let journal = try JSONDecoder().decode(RigUpgradeJournal.self, from: data)
        XCTAssertNil(journal.baseline.observed)
        XCTAssertEqual(journal.baseline.retainedComponents, ["docker-shim", "shared-fs"])
        XCTAssertEqual(
            fixture.engine.expectation(journal, restoring: false).components.map { "\($0.name) \($0.version)" },
            ["shared-fs 0.14.1"])
        XCTAssertEqual(
            fixture.engine.expectation(journal, restoring: true).components.map { "\($0.name) \($0.version)" },
            ["shared-fs 0.14.0"])
    }

    // MARK: The engine behind the Docker endpoint

    func testHVFMachineIsGatedAtThePayloadThisUpgradeInstalls() async throws {
        let hvf = FakeRigHVF(installed: true, running: "0.14.0")
        let fixture = try RigFixture(hvf: hvf)
        try await fixture.engine.prepare(fixture.staged, options: fixture.options)
        let prepared = try fixture.journal()
        XCTAssertEqual(
            fixture.engine.expectation(prepared, restoring: false).components.map { "\($0.name) \($0.version)" },
            ["docker-shim 0.14.1", "shared-fs 0.14.1", "hvf-machine 0.14.1"])
        XCTAssertEqual(
            fixture.engine.expectation(prepared, restoring: true).components.map { "\($0.name) \($0.version)" },
            ["docker-shim 0.14.0", "shared-fs 0.14.0", "hvf-machine 0.14.0"])
        try fixture.assertUpgraded(try await fixture.engine.run())
        XCTAssertEqual(hvf.running.get(), "0.14.1")

        // Activation that leaves the machine on its old payload fails the gate.
        let stale = FakeRigHVF(installed: true, running: "0.14.0")
        stale.activationKeepsPayload.update { $0 = true }
        let kept = try RigFixture(hvf: stale)
        try await kept.engine.prepare(kept.staged, options: kept.options)
        let journal = try await kept.engine.run()
        kept.assertRestored(journal)
        let failure = journal.failure ?? ""
        XCTAssertTrue(failure.contains("hvf-machine is running at 0.14.0, not running 0.14.1"), failure)
        XCTAssertTrue(failure.contains("`micropod machine status`"), failure)
        XCTAssertFalse(journal.reason?.contains("own health gate") == true, journal.reason ?? "")

        // A machine whose payload this upgrade does not install keeps its release.
        let untouched = try RigFixture(hvf: FakeRigHVF(installed: false, running: "0.13.5"))
        try await untouched.engine.prepare(untouched.staged, options: untouched.options)
        XCTAssertEqual(
            untouched.engine.expectation(try untouched.journal(), restoring: false).components.last,
            RigComponentExpectation(
                name: "hvf-machine", version: "0.13.5",
                remedy: "it ran before the upgrade; `micropod machine status` says why it does not now"))
        try untouched.assertUpgraded(try await untouched.engine.run())
    }

    /// `~/.micropod/docker.sock` linked to the engine's socket: the endpoint
    /// that answered before must answer after, through the link.
    func testDockerEndpointLinkedToTheEngineIsAcceptedAndChecked() async throws {
        let fixture = try RigFixture()
        // Short paths: a unix socket address holds 104 bytes.
        let tag = UUID().uuidString.prefix(8)
        let engineSocket = NSTemporaryDirectory() + "mp-engine-\(tag).sock"
        var listener: Int32? = try listen(at: engineSocket)
        var options = fixture.options
        options.dockerShimSocket = NSTemporaryDirectory() + "mp-docker-\(tag).sock"
        defer {
            if let listener { close(listener) }
            unlink(engineSocket)
            unlink(options.dockerShimSocket)
        }
        try FileManager.default.createSymbolicLink(
            atPath: options.dockerShimSocket, withDestinationPath: engineSocket)
        // Ping's docker-shim report is unchanged: the link is not the shim's socket.
        XCTAssertNotEqual(ComponentProbe.observeSocket(options.dockerShimSocket), .accepting)
        XCTAssertEqual(ComponentProbe.observeSocket(options.dockerShimSocket, followingLinks: true), .accepting)
        XCTAssertNil(RigHealthProbe.socketFailure(options.dockerShimSocket))

        options.smokeImage = nil
        try await fixture.engine.prepare(fixture.staged, options: options)
        XCTAssertEqual(try fixture.journal().baseline.sockets, [options.dockerShimSocket])

        if let fd = listener { close(fd) }
        listener = nil
        let failure = try XCTUnwrap(RigHealthProbe.socketFailure(options.dockerShimSocket))
        XCTAssertTrue(
            failure.hasPrefix("\(options.dockerShimSocket) links to \(engineSocket), which does not accept"), failure)
        XCTAssertTrue(failure.contains("`micropod machine status`"), failure)
    }

    // MARK: Failure text

    func testComponentFailuresNameWhatToLookAt() {
        let required = [
            RigComponentExpectation(name: "shared-fs", version: "0.14.3", remedy: "see its log"),
            RigComponentExpectation(name: "hvf-machine", version: "0.14.3", remedy: "run `micropod machine status`"),
            RigComponentExpectation(name: "docker-shim", version: "0.14.3", remedy: "see its job"),
        ]
        let reported = [
            RigObservedComponent(name: "shared-fs", version: "0.14.3", state: "running"),
            RigObservedComponent(name: "hvf-machine", version: "0.14.2", state: "running"),
        ]
        XCTAssertEqual(
            RigHealthProbe.componentFailures(required, reported: reported),
            [
                "hvf-machine is running at 0.14.2, not running 0.14.3: run `micropod machine status`",
                "docker-shim is unreported at no release, not running 0.14.3: see its job",
            ])
        XCTAssertEqual(RigHealthProbe.componentFailures([], reported: []), [])
    }

    private func listen(at path: String) throws -> Int32 {
        let fd = socket(AF_UNIX, SOCK_STREAM, 0)
        guard fd >= 0 else { throw POSIXError(.EIO) }
        var address = sockaddr_un()
        address.sun_family = sa_family_t(AF_UNIX)
        _ = withUnsafeMutablePointer(to: &address.sun_path) { pointer in
            path.withCString { strncpy(UnsafeMutableRawPointer(pointer).assumingMemoryBound(to: CChar.self), $0, 104) }
        }
        let bound = withUnsafePointer(to: &address) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                Darwin.bind(fd, $0, socklen_t(MemoryLayout<sockaddr_un>.size))
            }
        }
        guard bound == 0, Darwin.listen(fd, 4) == 0 else {
            close(fd)
            throw POSIXError(.EADDRINUSE)
        }
        return fd
    }
}
