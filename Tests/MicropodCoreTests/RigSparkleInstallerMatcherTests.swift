import Foundation
import XCTest

@testable import MicropodCore

/// A Sparkle helper counts as installing Micropod only when Sparkle tied it to
/// Micropod's app; another app's helpers, signed by the same team, never do.
final class RigSparkleInstallerMatcherTests: XCTestCase {
    private let matcher = RigSparkleInstallerMatcher(
        appPaths: ["/Applications/Micropod.app"], bundleIdentifiers: ["com.skunkworq.micropod"],
        homes: ["/Users/me"])
    private let framework = "/Applications/Micropod.app/Contents/Frameworks/Sparkle.framework/Versions/B"
    private let cache = "/Users/me/Library/Caches/com.skunkworq.micropod/org.sparkle-project.Sparkle"

    func testMicropodsAutoupdateMatchesByTheBundleIdentifierItWasGiven() {
        // In place in the app, and anywhere else Sparkle may launch it from.
        for path in [framework + "/Autoupdate", "/private/var/folders/xy/T/Launcher/Autoupdate"] {
            XCTAssertTrue(
                matcher.matches(
                    path: path, arguments: [path, "com.skunkworq.micropod", "/Users/me", "me"],
                    signingIdentifier: "Autoupdate"), path)
        }
    }

    func testMicropodsUpdaterMatchesByTheAppPathItWasGiven() {
        let path = "/private/var/folders/xy/T/Launcher/Updater.app/Contents/MacOS/Updater"
        for app in ["/Applications/Micropod.app", "/Applications/Micropod.app/"] {
            XCTAssertTrue(
                matcher.matches(
                    path: path, arguments: [path, app, "0"], signingIdentifier: "org.sparkle-project.Sparkle.Updater"),
                app)
        }
    }

    func testMicropodsHelpersMatchWhereSparklePutsThemWithoutArguments() {
        let launcher = cache + "/Launcher/5d0iDZ4vA/Updater.app/Contents/MacOS/Updater"
        XCTAssertTrue(
            matcher.matches(path: launcher, arguments: [], signingIdentifier: "org.sparkle-project.Sparkle.Updater"))
        let installer = framework + "/XPCServices/Installer.xpc/Contents/MacOS/Installer"
        XCTAssertTrue(
            matcher.matches(path: installer, arguments: [], signingIdentifier: "org.sparkle-project.InstallerLauncher"))
    }

    /// The processes that blocked a 0.14.3 to 0.14.4 rig upgrade: another
    /// app's Sparkle installer, signed by Micropod's team.
    func testAnotherAppsInstallerSignedByTheSameTeamNeverMatches() {
        let autoupdate = "/Applications/BrandBrainAgent.app/Contents/Frameworks/Sparkle.framework/Versions/B/Autoupdate"
        let updater =
            "/Users/me/Library/Caches/com.brandbrain.desktop.agent.swiftui/org.sparkle-project.Sparkle/Launcher/"
            + "5d0iDZ4vA/Updater.app/Contents/MacOS/Updater"
        let processes: [(path: String, arguments: [String], identifier: String)] = [
            (autoupdate, [autoupdate, "com.brandbrain.desktop.agent.swiftui", "/Users/me", "me"], "Autoupdate"),
            (updater, [updater, "/Applications/BrandBrainAgent.app", "0"], "org.sparkle-project.Sparkle.Updater"),
        ]
        for process in processes {
            for identifier in [process.identifier, nil] {
                XCTAssertFalse(
                    matcher.matches(path: process.path, arguments: process.arguments, signingIdentifier: identifier),
                    "\(process.path) signed \(identifier ?? "unreadable")")
            }
        }
    }

    func testAnUnreadableSignatureMatchesByPathAlone() {
        let launcher = cache + "/Launcher/AbC123/Updater.app/Contents/MacOS/Updater"
        XCTAssertTrue(matcher.matches(path: launcher, arguments: [launcher], signingIdentifier: nil))
        XCTAssertTrue(matcher.matches(path: framework + "/Autoupdate", arguments: [], signingIdentifier: nil))
        // Without a signature, arguments naming Micropod do not tie it.
        let elsewhere = "/private/tmp/Autoupdate"
        XCTAssertFalse(
            matcher.matches(
                path: elsewhere, arguments: [elsewhere, "com.skunkworq.micropod", "/Users/me", "me"],
                signingIdentifier: nil))
    }

    func testAnUnrelatedUpdaterNeverMatches() {
        let path = "/Applications/Other.app/Contents/MacOS/Updater"
        XCTAssertFalse(
            matcher.matches(path: path, arguments: [path, "/Applications/Other.app"], signingIdentifier: nil))
        XCTAssertFalse(
            matcher.matches(
                path: path, arguments: [path, "/Applications/Other.app"],
                signingIdentifier: "org.sparkle-project.Sparkle.Updater"))
        // Micropod's own executables are not Sparkle's, wherever they are.
        let own = "/Applications/Micropod.app/Contents/MacOS/Updater"
        XCTAssertFalse(matcher.matches(path: own, arguments: [own], signingIdentifier: "com.skunkworq.micropod"))
        XCTAssertFalse(matcher.matches(path: own, arguments: [own], signingIdentifier: nil))
    }

    /// The bundle identifier comes from the installed app, so a rig build's
    /// Sparkle cache counts, and a cache whose name merely starts with it
    /// does not.
    func testTheInstalledAppsBundleIdentifierNamesSparklesCache() throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: root) }
        let app = root.appendingPathComponent("Micropod.app")
        try FileManager.default.createDirectory(
            at: app.appendingPathComponent("Contents"), withIntermediateDirectories: true)
        try PropertyListSerialization.data(
            fromPropertyList: ["CFBundleIdentifier": "com.skunkworq.micropod.rig"], format: .xml, options: 0
        ).write(to: app.appendingPathComponent("Contents/Info.plist"))
        let matcher = RigSparkleInstallerMatcher(layout: RigUpgradeLayout(home: root, appPath: app))
        XCTAssertEqual(matcher.bundleIdentifiers, ["com.skunkworq.micropod.rig", RigUpgradeLayout.appBundleIdentifier])
        let home = RigAppProcesses.real(root).path
        let rig = home + "/Library/Caches/com.skunkworq.micropod.rig/org.sparkle-project.Sparkle/Launcher/x/Updater"
        XCTAssertTrue(matcher.matches(path: rig, arguments: [], signingIdentifier: nil))
        let lookalike = home + "/Library/Caches/com.skunkworq.micropod.rigx/org.sparkle-project.Sparkle/Updater"
        XCTAssertFalse(matcher.matches(path: lookalike, arguments: [], signingIdentifier: nil))
        // The app as the process table reports it (realpath) and as installed.
        let updater = RigAppProcesses.real(app).path + "/Contents/Frameworks/Sparkle.framework/Updater"
        XCTAssertTrue(matcher.matches(path: updater, arguments: [], signingIdentifier: nil))
        XCTAssertTrue(
            matcher.matches(
                path: "/private/tmp/Updater", arguments: ["/private/tmp/Updater", app.path, "0"],
                signingIdentifier: "org.sparkle-project.Sparkle.Updater"))
    }

    func testArgumentsReadsThisProcesssArgv() {
        XCTAssertEqual(RigProcessTable.arguments(getpid())?.dropFirst(), CommandLine.arguments.dropFirst())
    }
}
