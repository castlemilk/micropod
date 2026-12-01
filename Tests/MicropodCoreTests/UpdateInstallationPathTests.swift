import Foundation
import XCTest

@testable import MicropodCore

/// `micropod update status` must not call automatic installation "on" where
/// the app can never install, and must name the command that updates the host.
final class UpdateInstallationPathTests: XCTestCase {
    /// What a 0.13.9 app on a desktop Apple-runtime host (no dedicated
    /// runtime) reports: the preference is on, the guard is unavailable.
    private let desktopAppleRuntime: [String: Any] = [
        "state": "upToDate", "feedConfigured": true, "currentVersion": "0.13.9", "automaticInstallation": true,
        "restartGuard": "unavailable", "runtimeOwnership": "existing", "channel": "stable",
        "restartBlockedReason":
            "Safe update installation is unavailable: workload admission is not coordinated across Micropod relaunch.",
    ]

    func testDesktopAppleRuntimeIsNeverAutomatic() {
        let path = UpdateInstallationPath.resolve(report: desktopAppleRuntime, policy: .guarded)
        XCTAssertEqual(path.hostKind, .desktopAppleRuntime)
        XCTAssertFalse(path.guardedAvailable)
        XCTAssertFalse(path.automatic, "the preference is on, but nothing can install")
        XCTAssertEqual(path.command, "micropod update apply --disruptive")
        let lines = path.lines(channel: "stable")
        XCTAssertEqual(lines.count, 2)
        XCTAssertTrue(
            lines[0].hasPrefix("Automatic installation: not on this host — the app runs on the Apple runtime"), lines[0]
        )
        XCTAssertFalse(lines[0].contains(": on"), lines[0])
        XCTAssertTrue(lines[1].hasPrefix("Update this host with: micropod update apply --disruptive"), lines[1])
    }

    func testNewerAppsReportAvailabilityExplicitly() {
        var report = desktopAppleRuntime
        report["restartGuard"] = "idle"
        report["installationAvailable"] = false
        XCTAssertFalse(UpdateInstallationPath.resolve(report: report, policy: .guarded).guardedAvailable)
        report["installationAvailable"] = true
        report["runtimeOwnership"] = "hvf"
        let path = UpdateInstallationPath.resolve(report: report, policy: .guarded)
        XCTAssertEqual(path.hostKind, .hvfMachine)
        XCTAssertTrue(path.automatic)
        XCTAssertEqual(path.command, "micropod update apply")
        XCTAssertEqual(path.lines(channel: "qualification"), ["Automatic installation: on; channel: qualification"])
    }

    func testPreferenceOffWhereInstallationRuns() {
        let path = UpdateInstallationPath.resolve(
            report: [
                "feedConfigured": true, "automaticInstallation": false, "installationAvailable": true,
                "runtimeOwnership": "managed",
            ], policy: .guarded)
        XCTAssertEqual(path.hostKind, .dedicatedRuntime)
        XCTAssertFalse(path.automatic)
        XCTAssertEqual(path.lines(channel: "stable"), ["Automatic installation: off; channel: stable"])
    }

    func testDisruptivePolicyIsNeverAutomatic() {
        let path = UpdateInstallationPath.resolve(
            report: ["feedConfigured": true, "automaticInstallation": true, "installationAvailable": true],
            policy: .disruptive)
        XCTAssertFalse(path.automatic)
        XCTAssertEqual(path.command, "micropod update apply")
        XCTAssertTrue(path.lines(channel: "stable")[0].contains("update policy is disruptive"))
    }

    func testOtherUnavailableHostsQuoteTheAppsReason() {
        let path = UpdateInstallationPath.resolve(
            report: [
                "feedConfigured": true, "installationAvailable": false, "runtimeOwnership": "hvf",
                "restartBlockedReason": "A rootless update needs evidence that no root-managed runtime is installed.",
            ], policy: .guarded)
        XCTAssertEqual(
            path.reason, "A rootless update needs evidence that no root-managed runtime is installed")
        XCTAssertEqual(path.command, UpdateInstallationPath.disruptiveCommand)
    }

    func testDevelopmentBuild() {
        let path = UpdateInstallationPath.resolve(
            report: ["feedConfigured": false, "runtimeOwnership": "unavailable"], policy: .guarded)
        XCTAssertEqual(path.hostKind, .development)
        XCTAssertFalse(path.automatic)
        XCTAssertEqual(path.dictionary["hostKind"] as? String, "development")
    }
}
