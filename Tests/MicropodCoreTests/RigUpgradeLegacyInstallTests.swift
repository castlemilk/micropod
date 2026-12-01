import Foundation
import XCTest

@testable import MicropodCore

/// A rig whose installed app predates `MicropodSourceRevision` (0.12.x) is
/// upgraded and rolled back like any other: the revision is recorded as
/// unknown and the bundle is identified by version, build and executable.
final class RigUpgradeLegacyInstallTests: XCTestCase {
    /// Rewrites the installed app's Info.plist without the key, as 0.12.x
    /// shipped it, and reseals it; what the fixture snapshots is refreshed.
    private func stripSourceRevision(_ fixture: RigFixture) throws {
        let plist = fixture.layout.appPath.appendingPathComponent("Contents/Info.plist")
        var info = try XCTUnwrap(
            PropertyListSerialization.propertyList(from: Data(contentsOf: plist), format: nil) as? [String: Any])
        info["MicropodSourceRevision"] = nil
        try PropertyListSerialization.data(fromPropertyList: info, format: .xml, options: 0).write(to: plist)
        try FakeVerifier.seal(fixture.layout.appPath).write(
            to: fixture.layout.appPath.appendingPathComponent("Contents/_CodeSignature/seal"), atomically: true,
            encoding: .utf8)
        fixture.originals = fixture.snapshot()
    }

    func testIdentityOfABundleWithoutSourceRevision() throws {
        let fixture = try RigFixture()
        try stripSourceRevision(fixture)
        let app = fixture.layout.appPath
        XCTAssertThrowsError(try RigBundleIdentity.read(app)) { error in
            XCTAssertTrue("\(error)".contains("does not declare its source revision"), "\(error)")
        }
        let legacy = try RigBundleIdentity.read(app, requireRevision: false)
        XCTAssertEqual(legacy.version, "0.14.0")
        XCTAssertEqual(legacy.revision, RigBundleIdentity.unknownRevision)
        XCTAssertFalse(legacy.revisionIsKnown)
        XCTAssertEqual(legacy.key, "0.14.0-unknown")
        XCTAssertTrue(legacy.matches(app))
        // The staged release declares one: neither identity matches the other.
        XCTAssertFalse(legacy.matches(fixture.staged.bundle(in: fixture.layout)))
        XCTAssertFalse(fixture.staged.identity.matches(app))
        // Once the key is there, the legacy identity no longer matches.
        try RigFixture.makeBundle(app, version: "0.14.0", revision: RigFixture.sourceRevision)
        XCTAssertFalse(legacy.matches(app))
    }

    func testMalformedDeclaredRevisionIsStillRefused() throws {
        let fixture = try RigFixture()
        try RigFixture.makeBundle(fixture.layout.appPath, version: "0.14.0", revision: "not-a-revision")
        XCTAssertThrowsError(try RigBundleIdentity.read(fixture.layout.appPath, requireRevision: false))
    }

    func testUpgradesAnAppThatPredatesSourceRevision() async throws {
        let fixture = try RigFixture()
        try stripSourceRevision(fixture)
        let prepared = try await fixture.engine.prepare(fixture.staged, options: fixture.options)
        XCTAssertEqual(prepared.source.revision, RigBundleIdentity.unknownRevision)
        XCTAssertTrue(
            prepared.notes.contains { $0.contains("predates MicropodSourceRevision") }, prepared.notes.joined())
        let journal = try await fixture.engine.run()
        try fixture.assertUpgraded(journal)
        // The swapped-out app is kept, under its unknown-revision key.
        let previous = fixture.layout.releasesRoot.appendingPathComponent("0.14.0-unknown/Micropod.app")
        XCTAssertEqual(journal.previousBundle, previous.path)
        XCTAssertTrue(prepared.source.matches(previous))
    }

    func testRollsBackToTheAppThatPredatesSourceRevision() async throws {
        let fixture = try RigFixture()
        try stripSourceRevision(fixture)
        fixture.health.failVersions.update { $0 = ["0.14.1"] }
        try await fixture.engine.prepare(fixture.staged, options: fixture.options)
        let journal = try await fixture.engine.run()
        fixture.assertRestored(journal)
        XCTAssertTrue(journal.reason?.contains("Rolled back to 0.14.0") == true, journal.reason ?? "")
        XCTAssertTrue(journal.source.matches(fixture.layout.appPath), "the restored app is not the previous build")
    }

    func testRefusalIsRecordedOnlyOverAFinishedJournal() async throws {
        let fixture = try RigFixture()
        let source = try RigBundleIdentity.read(fixture.layout.appPath)
        let refused = try XCTUnwrap(
            fixture.engine.recordRefusal(
                source: source, target: .described(version: "0.14.1"), options: fixture.options,
                reason: "Downloading failed"))
        XCTAssertEqual(refused.phase, .refused)
        XCTAssertEqual(refused.reason, "Downloading failed. Nothing was changed.")
        XCTAssertEqual(try fixture.journal(), refused)
        XCTAssertTrue(fixture.launch.calls.get().isEmpty, "a refusal touched launchd")

        // A prepared upgrade is the record until it ends.
        let prepared = try await fixture.engine.prepare(fixture.staged, options: fixture.options)
        XCTAssertNil(
            fixture.engine.recordRefusal(
                source: source, target: .described(version: "0.14.1"), options: fixture.options, reason: "x"))
        XCTAssertEqual(try fixture.journal(), prepared)

        // So is any journal while an engine holds the lock.
        let lock = try RigUpgradeStore(layout: fixture.layout).lock()
        defer { lock.release() }
        XCTAssertNil(
            fixture.engine.recordRefusal(
                source: source, target: .described(version: "0.14.1"), options: fixture.options, reason: "x"))
    }
}
