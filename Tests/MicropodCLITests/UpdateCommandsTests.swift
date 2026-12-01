import XCTest

@testable import MicropodCLI

final class UpdateCommandsTests: XCTestCase {
    func testBlockedStagedUpdateDoesNotInviteUnsafeApply() {
        let line = UpdateCommands.appLine([
            "state": "readyToInstall", "currentVersion": "test-old", "downloadedVersion": "test-new",
            "restartBlockedReason": "admission unavailable",
        ])
        XCTAssertTrue(line.contains("test-new is downloaded"))
        XCTAssertTrue(line.contains("installation blocked: admission unavailable"))
        XCTAssertFalse(line.contains("micropod update apply"))
    }

    func testInformationCheckDoesNotClaimDownloadAndKeepsCheckFailure() {
        let available = UpdateCommands.appLine(["state": "updateAvailable", "availableVersion": "test-new"])
        XCTAssertTrue(available.contains("test-new is available"))
        XCTAssertFalse(available.contains("downloading"))
        let failed = UpdateCommands.appLine([
            "state": "error", "error": "feed unavailable", "restartBlockedReason": "admission unavailable",
        ])
        XCTAssertTrue(failed.contains("feed unavailable"))
        XCTAssertTrue(failed.contains("admission unavailable"))
        let recovery = UpdateCommands.appLine([
            "state": "error", "restartGuard": "recoveryRequired", "restartBlockedReason": "outcome unknown",
        ])
        XCTAssertTrue(recovery.contains("update recovery required"))
        XCTAssertFalse(recovery.contains("last check failed"))
    }

    /// Gamma-64GB on 0.13.9: the desktop app on the Apple runtime said
    /// "installation blocked … Automatic installation: on". It now says
    /// installation is not automatic there and which command updates it.
    func testStatusOnADesktopAppleRuntimeHostNamesTheCommandThatUpdatesIt() {
        let lines = UpdateCommands.statusLines(
            app: [
                "state": "upToDate", "currentVersion": "0.13.9", "feedConfigured": true,
                "automaticInstallation": true, "restartGuard": "unavailable", "runtimeOwnership": "existing",
                "channel": "stable",
                "restartBlockedReason":
                    "Safe update installation is unavailable: workload admission is not coordinated across Micropod relaunch.",
            ], policy: .guarded)
        XCTAssertEqual(lines[0], "Micropod app 0.13.9 — up to date")
        XCTAssertFalse(lines.joined().contains("Automatic installation: on"), lines.joined(separator: "\n"))
        XCTAssertTrue(lines[1].contains("not on this host"), lines[1])
        XCTAssertTrue(lines[2].contains("micropod update apply --disruptive"), lines[2])
    }

    func testStatusWhereGuardedInstallationRunsKeepsTheBlockReason() {
        let lines = UpdateCommands.statusLines(
            app: [
                "state": "updateAvailable", "currentVersion": "0.14.0", "availableVersion": "0.14.1",
                "feedConfigured": true, "automaticInstallation": true, "installationAvailable": true,
                "runtimeOwnership": "hvf", "restartBlockedReason": "Workload state is busy or unknown",
            ], policy: .guarded)
        XCTAssertEqual(
            lines,
            [
                "Micropod app 0.14.0 — 0.14.1 is available — installation blocked: Workload state is busy or unknown",
                "Automatic installation: on; channel: stable",
            ])
    }
}
