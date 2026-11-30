import Foundation
import XCTest

@testable import MicropodApp

/// One Micropod app per user: the per-user advisory lock every build takes,
/// and the verification mode that is its only bypass.
final class AppInstanceTests: XCTestCase {
    private var home: URL!

    override func setUpWithError() throws {
        home = FileManager.default.temporaryDirectory.appendingPathComponent("app-instance-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: home, withIntermediateDirectories: true)
    }

    override func tearDownWithError() throws {
        try? FileManager.default.removeItem(at: home)
    }

    func testEveryBuildAndCopyTakesTheSameLockUnlessVerifying() {
        let builds = ["com.skunkworq.micropod", "com.skunkworq.micropod.rig", "com.example.renamed-copy", nil]
        let urls = Set(
            builds.map { bundle -> URL in
                let mode = AppInstance.resolve(environment: [:], bundleIdentifier: bundle, home: home).mode
                XCTAssertEqual(mode, .normal, "\(bundle ?? "no bundle")")
                return AppInstance.lockURL(for: mode, home: home)
            })
        XCTAssertEqual(urls.count, 1, "a renamed copy, a rig build and a release share one lock")
        XCTAssertEqual(
            urls.first?.path, home.appendingPathComponent("Library/Application Support/micropod/app-instance.lock").path
        )
        // A throwaway root alone is not verification: the copy still meets the lock.
        let rootOnly = AppInstance.resolve(
            environment: ["MICROPOD_HVF_ROOT": "/tmp/throwaway/m"], bundleIdentifier: "com.example.copy", home: home)
        XCTAssertEqual(rootOnly.mode, .normal)
        XCTAssertNil(rootOnly.refusal)
    }

    func testVerificationNeedsTheVariableAThrowawayRootAndItsOwnBundle() {
        let throwaway = ["MICROPOD_APP_VERIFY": "1", "MICROPOD_HVF_ROOT": "/tmp/throwaway/m"]
        let ok = AppInstance.resolve(environment: throwaway, bundleIdentifier: "com.example.verify", home: home)
        guard case .verification(let root) = ok.mode else { return XCTFail("\(ok)") }
        XCTAssertTrue(root.hasSuffix("/throwaway/m"), root)
        XCTAssertNil(ok.refusal)

        let noRoot = AppInstance.resolve(
            environment: ["MICROPOD_APP_VERIFY": "1"], bundleIdentifier: "com.example.verify", home: home)
        XCTAssertEqual(noRoot.mode, .normal)
        XCTAssertNotNil(noRoot.refusal)

        let standard = AppInstance.resolve(
            environment: [
                "MICROPOD_APP_VERIFY": "1", "MICROPOD_HVF_ROOT": home.appendingPathComponent(".micropod/hvf").path,
            ],
            bundleIdentifier: "com.example.verify", home: home)
        XCTAssertEqual(standard.mode, .normal, "the standard machine is never a verification target")
        XCTAssertNotNil(standard.refusal)

        for release in AppInstance.releaseBundleIdentifiers {
            let refused = AppInstance.resolve(environment: throwaway, bundleIdentifier: release, home: home)
            XCTAssertEqual(refused.mode, .normal, "\(release): its preferences are the real app's")
            XCTAssertTrue(refused.refusal?.contains("CFBundleIdentifier") == true)
        }
        XCTAssertEqual(
            AppInstance.resolve(
                environment: ["MICROPOD_APP_VERIFY": "0", "MICROPOD_HVF_ROOT": "/tmp/throwaway/m"],
                bundleIdentifier: "com.example.verify", home: home
            ).mode, .normal)
    }

    func testVerificationLocksAreKeyedByMachineRoot() {
        let normal = AppInstance.lockURL(for: .normal, home: home)
        let a = AppInstance.lockURL(for: .verification(root: "/tmp/a/m"), home: home)
        let a2 = AppInstance.lockURL(for: .verification(root: "/tmp/a/m"), home: home)
        let b = AppInstance.lockURL(for: .verification(root: "/tmp/b/m"), home: home)
        XCTAssertNotEqual(normal, a)
        XCTAssertEqual(a, a2)
        XCTAssertNotEqual(a, b)
        XCTAssertNotEqual(
            AppInstance.notificationObject(for: .normal),
            AppInstance.notificationObject(for: .verification(root: "/tmp/a/m")))
    }

    func testASecondClaimIsRefusedUntilTheFirstIsReleased() throws {
        let url = AppInstance.lockURL(for: .normal, home: home)
        guard case .held(let first) = AppInstance.claim(at: url, pid: 4242) else { return XCTFail("first claim") }
        // flock locks belong to the open file: a second open in the same
        // process conflicts as another process's would.
        guard case .taken(let pid) = AppInstance.claim(at: url, pid: 1) else { return XCTFail("second claim") }
        XCTAssertEqual(pid, 4242, "the holder's PID is in the file")
        first.release()
        guard case .held(let again) = AppInstance.claim(at: url, pid: 7) else { return XCTFail("after release") }
        again.release()
        let mode = try FileManager.default.attributesOfItem(atPath: url.path)[.posixPermissions] as? NSNumber
        XCTAssertEqual(mode?.intValue, 0o600)
    }

    /// Another process holding the lock refuses this one, and its death
    /// (here SIGKILL, as a crash) releases it.
    func testAnotherProcessesLockAndItsCrash() throws {
        let url = AppInstance.lockURL(for: .normal, home: home)
        try FileManager.default.createDirectory(at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
        let holder = Process()
        holder.executableURL = URL(fileURLWithPath: "/usr/bin/perl")
        holder.arguments = [
            "-e",
            #"use Fcntl ":flock"; open(F, "+>>", $ARGV[0]) or exit 2; flock(F, LOCK_EX|LOCK_NB) or exit 3; $|=1; print "held\n"; sleep 60"#,
            url.path,
        ]
        let out = Pipe()
        holder.standardOutput = out
        try holder.run()
        defer { if holder.isRunning { holder.terminate() } }
        let line = out.fileHandleForReading.availableData
        XCTAssertEqual(String(decoding: line, as: UTF8.self), "held\n")
        guard case .taken = AppInstance.claim(at: url) else { return XCTFail("another process holds it") }
        kill(holder.processIdentifier, SIGKILL)
        holder.waitUntilExit()
        guard case .held(let lock) = AppInstance.claim(at: url) else { return XCTFail("a crash releases it") }
        lock.release()
    }

    func testAnUnwritableDirectoryRunsWithoutTheLock() throws {
        let blocked = home.appendingPathComponent("file")
        try Data().write(to: blocked)
        guard case .unavailable = AppInstance.claim(at: blocked.appendingPathComponent("micropod/app-instance.lock"))
        else { return XCTFail("a path that cannot be made is not a second instance") }
    }

    func testTheTitleAndMarkerAreTheRealAppsInTests() {
        XCTAssertEqual(AppInstance.current, .normal)
        XCTAssertNil(AppInstance.marker)
        XCTAssertEqual(AppInstance.windowTitle, "Micropod")
    }
}
