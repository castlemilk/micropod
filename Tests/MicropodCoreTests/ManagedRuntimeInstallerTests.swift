import Foundation
import XCTest

@testable import MicropodCore

@MainActor
final class ManagedRuntimeInstallerTests: XCTestCase {
    func testCorruptPackageCannotStageOrSelectARuntime() async throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: root) }
        let package = root.appendingPathComponent("corrupt.pkg")
        try Data("not a signed package".utf8).write(to: package)
        do {
            _ = try await ManagedRuntimeInstaller(root: root).prepare(package: package)
            XCTFail("Corrupt package accepted")
        } catch { XCTAssertTrue(error.localizedDescription.contains("integrity")) }
        XCTAssertNil(try ManagedRuntimeLocation.selection(at: root))
        XCTAssertFalse(FileManager.default.fileExists(atPath: root.appendingPathComponent("versions").path))
    }

    func testOfficialSignedPackageStagesWithoutChangingSelectedRuntime() async throws {
        guard let path = ProcessInfo.processInfo.environment["MICROPOD_APPLE_PACKAGE_TEST_PATH"] else {
            throw XCTSkip(
                "Set MICROPOD_APPLE_PACKAGE_TEST_PATH to exercise the official signed package without starting a runtime"
            )
        }
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: root) }
        let installer = ManagedRuntimeInstaller(root: root)
        let receipt = try await installer.prepare(package: URL(fileURLWithPath: path))
        XCTAssertEqual(receipt.files, AppleRuntimeRelease.payloadSHA256)
        try await installer.verify(receipt)
        XCTAssertNil(try ManagedRuntimeLocation.selection(at: root))
        let executable = root.appendingPathComponent("versions/" + receipt.selection.directoryName + "/bin/container")
        let version = try await ContainerCLIClient(executableURL: executable).run(.init(arguments: ["--version"]))
        XCTAssertTrue(version.contains("1.5.0"), version)
        let offline = ManagedRuntimeInstaller(root: root, download: { _ in throw URLError(.notConnectedToInternet) })
        let repaired = try await offline.prepare()
        XCTAssertNotEqual(receipt.selection.directoryName, repaired.selection.directoryName)
        try await offline.verify(repaired)
        XCTAssertNil(try ManagedRuntimeLocation.selection(at: root))
        // A component update restarts onto the copy that still verifies.
        let reused = try await offline.prepare(reusing: [receipt.selection, repaired.selection])
        XCTAssertEqual(reused.selection, receipt.selection)
        if ProcessInfo.processInfo.environment["MICROPOD_MANAGED_ISOLATED_WORKLOAD"] == "1" {
            let id = "mp-accept-" + UUID().uuidString.lowercased()
            let output = try await ContainerCLIClient(executableURL: executable).run(
                .init(arguments: [
                    "run", "--rm", "--name", id, "--cpus", "1", "--memory", "256M",
                    "docker.io/library/alpine:3.19", "/bin/echo", "micropod-managed-package-ok",
                ]), timeout: .seconds(90))
            XCTAssertTrue(output.contains("micropod-managed-package-ok"), output)
            let containers = try await ContainerService(client: ContainerCLIClient(executableURL: executable)).list()
            XCTAssertFalse(containers.contains { $0.id == id }, "Acceptance container must remove itself")
        }
        try Data("tampered".utf8).write(to: executable)
        do {
            try await installer.verify(receipt)
            XCTFail("Tampered runtime accepted")
        } catch {}
    }

    func testCancellationBeforeStagingCannotSelectRuntime() async throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: root) }
        let task = Task {
            try Task.checkCancellation()
            return try await ManagedRuntimeInstaller(root: root).prepare()
        }
        task.cancel()
        do {
            _ = try await task.value
            XCTFail("Cancelled preparation succeeded")
        } catch is CancellationError {} catch { XCTFail("Unexpected error: \(error)") }
        XCTAssertNil(try ManagedRuntimeLocation.selection(at: root))
    }

    func testOfflineDownloadWithoutCacheCannotSelectOrPartiallyInstallRuntime() async throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: root) }
        let installer = ManagedRuntimeInstaller(root: root, download: { _ in throw URLError(.notConnectedToInternet) })
        do {
            _ = try await installer.prepare()
            XCTFail("Offline download succeeded")
        } catch let error as URLError { XCTAssertEqual(error.code, .notConnectedToInternet) }
        XCTAssertNil(try ManagedRuntimeLocation.selection(at: root))
        XCTAssertFalse(FileManager.default.fileExists(atPath: root.appendingPathComponent("versions").path))
        let staging = try FileManager.default.contentsOfDirectory(atPath: root.appendingPathComponent("staging").path)
        XCTAssertTrue(staging.isEmpty)
    }

    func testPermissionDenialDoesNotInvokeDownloadOrChangeSelection() async throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        try FileManager.default.createDirectory(
            at: root, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o500])
        defer {
            try? FileManager.default.setAttributes([.posixPermissions: 0o700], ofItemAtPath: root.path)
            try? FileManager.default.removeItem(at: root)
        }
        let installer = ManagedRuntimeInstaller(
            root: root,
            download: { _ in
                XCTFail("Download began without a private staging directory")
                throw URLError(.unknown)
            })
        do {
            _ = try await installer.prepare()
            XCTFail("Read-only destination accepted")
        } catch {}
        XCTAssertNil(try ManagedRuntimeLocation.selection(at: root))
    }

    // MARK: Reusing a verified copy (component updates)

    /// A small stand-in payload: the installer verifies it exactly as it
    /// verifies Apple's, against this table instead of the compiled-in one.
    private struct Payload {
        let root: URL
        let files: [String: String]

        init() throws {
            root = FileManager.default.temporaryDirectory.appendingPathComponent("mri-" + UUID().uuidString)
            try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
            let source = root.appendingPathComponent("source")
            var files: [String: String] = [:]
            for (path, text) in [
                ("bin/container", "container"), ("bin/container-apiserver", "apiserver"),
                ("libexec/container/plugins/core/config.toml", "config"),
            ] {
                let url = source.appendingPathComponent(path)
                try FileManager.default.createDirectory(
                    at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
                try Data(text.utf8).write(to: url)
                files[path] = try ManagedRuntimeInstaller.sha256(url)
            }
            self.files = files
        }

        var selection: ManagedRuntimeLocation.Selection {
            .init(
                version: AppleRuntimeRelease.supported.version,
                packageSHA256: AppleRuntimeRelease.supported.packageSHA256, incarnation: UUID())
        }

        /// A staged copy at `versions/<selection>`, as `stage` leaves one.
        @discardableResult
        func install(_ selection: ManagedRuntimeLocation.Selection) throws -> URL {
            let target = root.appendingPathComponent("host/versions/" + selection.directoryName)
            try FileManager.default.createDirectory(
                at: target.deletingLastPathComponent(), withIntermediateDirectories: true)
            try FileManager.default.copyItem(at: root.appendingPathComponent("source"), to: target)
            return target
        }

        /// Any download means a fresh copy was being staged.
        func installer(downloads: DownloadCounter) -> ManagedRuntimeInstaller {
            let table = files
            return ManagedRuntimeInstaller(
                root: root.appendingPathComponent("host"),
                download: { _ in
                    downloads.increment()
                    throw URLError(.notConnectedToInternet)
                }, payloads: { AppleRuntimeRelease.release(for: $0) == nil ? nil : table })
        }
    }

    final class DownloadCounter: @unchecked Sendable {
        private let lock = NSLock()
        private var count = 0
        func increment() { lock.withLock { count += 1 } }
        var value: Int { lock.withLock { count } }
    }

    func testComponentStagingReusesTheServingCopyInsteadOfStagingAnother() async throws {
        let payload = try Payload()
        defer { try? FileManager.default.removeItem(at: payload.root) }
        let serving = payload.selection
        let pending = payload.selection
        let directory = try payload.install(serving)
        try payload.install(pending)
        let downloads = DownloadCounter()
        let installer = payload.installer(downloads: downloads)

        let receipt = try await installer.prepare(reusing: [serving, pending])
        XCTAssertEqual(receipt.selection, serving, "The serving copy comes first")
        XCTAssertEqual(receipt.files, payload.files)
        XCTAssertEqual(downloads.value, 0, "No package was fetched or expanded")
        let versions = try FileManager.default.contentsOfDirectory(
            atPath: payload.root.appendingPathComponent("host/versions").path)
        XCTAssertEqual(Set(versions), [serving.directoryName, pending.directoryName], "No new copy was made")
        XCTAssertFalse(
            FileManager.default.fileExists(atPath: payload.root.appendingPathComponent("host/staging").path))
        let recorded = try JSONDecoder().decode(
            ManagedRuntimeReceipt.self,
            from: Data(contentsOf: directory.appendingPathComponent("micropod-receipt.json")))
        XCTAssertEqual(recorded, receipt)
        try await installer.verify(receipt)

        // Again: the same copy, and its receipt is not rewritten.
        let modified =
            try FileManager.default.attributesOfItem(
                atPath: directory.appendingPathComponent("micropod-receipt.json").path)[.modificationDate] as? Date
        let again = try await installer.prepare(reusing: [serving])
        XCTAssertEqual(again.selection, serving)
        XCTAssertEqual(
            try FileManager.default.attributesOfItem(
                atPath: directory.appendingPathComponent("micropod-receipt.json").path)[.modificationDate] as? Date,
            modified)
    }

    func testReuseSkipsACopyWhoseBytesChangedAndStagesAFreshOneWhenNoneVerifies() async throws {
        let payload = try Payload()
        defer { try? FileManager.default.removeItem(at: payload.root) }
        let serving = payload.selection
        let pending = payload.selection
        try Data("tampered".utf8).write(
            to: payload.install(serving).appendingPathComponent("bin/container-apiserver"))
        try payload.install(pending)
        let downloads = DownloadCounter()
        let installer = payload.installer(downloads: downloads)

        let receipt = try await installer.prepare(reusing: [serving, pending])
        XCTAssertEqual(receipt.selection, pending, "A changed copy is never restarted onto")
        XCTAssertEqual(downloads.value, 0)

        do {
            _ = try await installer.prepare(reusing: [serving])
            XCTFail("A changed copy was reused")
        } catch let error as URLError {
            XCTAssertEqual(error.code, .notConnectedToInternet)
        }
        XCTAssertEqual(downloads.value, 1, "With nothing reusable a fresh copy is staged")
    }

    func testReuseRefusesACopyAnotherAccountCouldChange() async throws {
        let payload = try Payload()
        defer { try? FileManager.default.removeItem(at: payload.root) }
        let downloads = DownloadCounter()
        let installer = payload.installer(downloads: downloads)

        let writable = payload.selection
        let file = try payload.install(writable).appendingPathComponent("bin/container")
        try FileManager.default.setAttributes([.posixPermissions: 0o666], ofItemAtPath: file.path)
        let extra = payload.selection
        try Data("x".utf8).write(to: payload.install(extra).appendingPathComponent("bin/extra"))
        let linked = payload.selection
        try FileManager.default.createSymbolicLink(
            atPath: payload.install(linked).appendingPathComponent("bin/link").path, withDestinationPath: "/etc/hosts")
        let openDirectory = payload.selection
        try FileManager.default.setAttributes(
            [.posixPermissions: 0o777],
            ofItemAtPath: payload.install(openDirectory).appendingPathComponent("libexec").path)

        for candidate in [writable, extra, linked, openDirectory] {
            let before = downloads.value
            do {
                _ = try await installer.prepare(reusing: [candidate])
                XCTFail("\(candidate.directoryName) was reused")
            } catch is URLError {}
            XCTAssertEqual(downloads.value, before + 1)
        }
    }

    func testReuseConsidersOnlyNamedCopiesOfTheReleaseItStages() async throws {
        let payload = try Payload()
        defer { try? FileManager.default.removeItem(at: payload.root) }
        let downloads = DownloadCounter()
        let installer = payload.installer(downloads: downloads)
        // A verified copy nobody named is not picked up behind a record's back.
        try payload.install(payload.selection)
        let other = ManagedRuntimeLocation.Selection(
            version: AppleRuntimeRelease.supported.version, packageSHA256: String(repeating: "0", count: 64),
            incarnation: UUID())
        try payload.install(other)
        for candidates in [[], [other]] {
            do {
                _ = try await installer.prepare(reusing: candidates)
                XCTFail("Reused a copy that was not named or is another release")
            } catch is URLError {}
        }
        // Repair (`install`) always stages a fresh copy.
        let serving = payload.selection
        try payload.install(serving)
        do {
            _ = try await installer.prepare()
            XCTFail("Repair reused a copy")
        } catch is URLError {}
        XCTAssertEqual(downloads.value, 3)
    }

    func testOfficialPinnedNetworkDownloadStagesAndCachesRuntime() async throws {
        guard ProcessInfo.processInfo.environment["MICROPOD_APPLE_NETWORK_TEST"] == "1" else {
            throw XCTSkip("Set MICROPOD_APPLE_NETWORK_TEST=1 for the pinned production downloader")
        }
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: root) }
        let installer = ManagedRuntimeInstaller(root: root)
        let receipt = try await installer.prepare()
        try await installer.verify(receipt)
        XCTAssertTrue(
            FileManager.default.fileExists(
                atPath: root.appendingPathComponent("packages/" + AppleRuntimeRelease.supported.packageSHA256 + ".pkg")
                    .path))
        XCTAssertNil(try ManagedRuntimeLocation.selection(at: root))
    }
}
