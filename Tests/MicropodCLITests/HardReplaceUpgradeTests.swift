import Foundation
import MicropodCore
import MicropodRuntime
import XCTest

@testable import MicropodCLI

final class HardReplaceUpgradeTests: XCTestCase {
    private var root: URL!

    override func setUpWithError() throws {
        root = URL(fileURLWithPath: "/tmp").appendingPathComponent("mphr-\(UUID().uuidString.prefix(8))")
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
    }

    override func tearDown() {
        try? FileManager.default.removeItem(at: root)
    }

    private func makeFakeBundle(at url: URL, version: String, revision: String) throws {
        let fm = FileManager.default
        let macOS = url.appendingPathComponent("Contents/MacOS")
        let res = url.appendingPathComponent("Contents/Resources")
        try fm.createDirectory(at: macOS, withIntermediateDirectories: true)
        try fm.createDirectory(at: res, withIntermediateDirectories: true)
        let info: [String: Any] = [
            "CFBundleShortVersionString": version,
            "CFBundleVersion": version,
            "CFBundleExecutable": "Micropod",
            "MicropodSourceRevision": revision,
        ]
        try PropertyListSerialization.data(fromPropertyList: info, format: .xml, options: 0).write(
            to: url.appendingPathComponent("Contents/Info.plist"))
        for name in ["Micropod", "micropod-cli", "MicropodMCP"] {
            let bin = macOS.appendingPathComponent(name)
            try Data("#!/bin/sh\necho \(name)-\(version)\n".utf8).write(to: bin)
            chmod(bin.path, 0o755)
        }
    }

    func testHardReplaceAppBundleFromLocalSourceWithoutDrainOrOldAppChecks() async throws {
        let home = root.appendingPathComponent("home")
        let apps = root.appendingPathComponent("Apps")
        let installedApp = apps.appendingPathComponent("Micropod.app")
        let binDir = home.appendingPathComponent(".local/bin")
        let sourceApp = root.appendingPathComponent("src/Micropod.app")
        try FileManager.default.createDirectory(at: home, withIntermediateDirectories: true)
        try FileManager.default.createDirectory(at: apps, withIntermediateDirectories: true)

        // Pre-existing "old" app with corrupt/unsigned binaries (no valid Developer ID signature!).
        try makeFakeBundle(at: installedApp, version: "0.13.0", revision: "111111111111")
        try makeFakeBundle(at: sourceApp, version: "0.14.4", revision: "222222222222")

        final class Flag: @unchecked Sendable {
            var stopped = false
            var launched = false
        }
        let flag = Flag()

        var opts = HardReplaceUpgrade.Options()
        opts.fromPath = sourceApp
        opts.appPath = installedApp
        opts.noVerify = true

        let res = try await HardReplaceUpgrade.execute(
            opts,
            home: home,
            hvfLayout: HVFMachineLayout(root: home.appendingPathComponent(".micropod/hvf")),
            binDirectory: binDir,
            stopDesktopApp: { _ in
                flag.stopped = true
                return true
            },
            launchDesktopApp: { _ in
                flag.launched = true
            })

        XCTAssertTrue(res.ok)
        XCTAssertEqual(res.previousVersion, "0.13.0")
        XCTAssertEqual(res.targetVersion, "0.14.4")
        XCTAssertEqual(res.mode, "app")
        XCTAssertTrue(flag.stopped)
        XCTAssertTrue(flag.launched)
        XCTAssertEqual(HardReplaceUpgrade.readBundleInfo(installedApp).version, "0.14.4")
        let linkedCLI = try FileManager.default.destinationOfSymbolicLink(
            atPath: binDir.appendingPathComponent("micropod").path)
        XCTAssertEqual(linkedCLI, installedApp.appendingPathComponent("Contents/MacOS/micropod-cli").path)
    }

    func testHardReplaceHeadlessModeSwapsCurrentSymlinkCleanly() async throws {
        let home = root.appendingPathComponent("home")
        let binDir = home.appendingPathComponent(".local/bin")
        let sourceApp = root.appendingPathComponent("src/Micropod.app")
        try FileManager.default.createDirectory(at: home, withIntermediateDirectories: true)
        try makeFakeBundle(at: sourceApp, version: "0.14.5", revision: "abcdef123456")

        var opts = HardReplaceUpgrade.Options()
        opts.fromPath = sourceApp
        opts.headless = true
        opts.noVerify = true

        let res = try await HardReplaceUpgrade.execute(
            opts,
            home: home,
            hvfLayout: HVFMachineLayout(root: home.appendingPathComponent(".micropod/hvf")),
            binDirectory: binDir)

        XCTAssertTrue(res.ok)
        XCTAssertEqual(res.mode, "headless")
        XCTAssertEqual(res.targetVersion, "0.14.5")
        let current = home.appendingPathComponent(".micropod/current")
        XCTAssertEqual(HardReplaceUpgrade.readBundleInfo(current).version, "0.14.5")
        let linkedCLI = try FileManager.default.destinationOfSymbolicLink(
            atPath: binDir.appendingPathComponent("micropod").path)
        XCTAssertTrue(linkedCLI.hasSuffix("/.micropod/current/Contents/MacOS/micropod-cli"), linkedCLI)
    }
}
