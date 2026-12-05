import Foundation
import MicropodCore
import XCTest

@testable import MicropodRuntime

/// The cache policy's `imageNames` (whose image names a job writes): a key
/// the host knows, validates and keeps, rendered for the guest unchanged,
/// and read the same from a machine.json an older host wrote it into as a
/// key it did not know.
final class HVFImageNamesPolicyTests: XCTestCase {
    private func rendered(_ policy: HVFMachineCachePolicy) throws -> [String: Any] {
        try XCTUnwrap(JSONSerialization.jsonObject(with: policy.render()) as? [String: Any])
    }

    func testImageNamesAreSharedUntilSetAndRenderedForTheGuest() throws {
        let shipped = HVFMachineCachePolicy()
        XCTAssertNil(shipped.imageNames)
        XCTAssertEqual(shipped.effectiveImageNames, .shared)
        XCTAssertNil(try rendered(shipped)["imageNames"], "the shipped default leaves the guest's default")
        XCTAssertFalse(shipped.summary.contains("image names"), shipped.summary)

        for setting in HVFMachineCachePolicy.ImageNames.allCases {
            var policy = shipped
            policy.imageNames = setting
            // machine.json and the guest's copy carry the same string, which
            // is the one guest/runner caches_linux.go reads.
            let stored = try XCTUnwrap(
                JSONSerialization.jsonObject(with: JSONEncoder().encode(policy)) as? [String: Any])
            XCTAssertEqual(stored["imageNames"] as? String, setting.rawValue)
            XCTAssertEqual(try rendered(policy)["imageNames"] as? String, setting.rawValue)
            let decoded = try JSONDecoder().decode(HVFMachineCachePolicy.self, from: JSONEncoder().encode(policy))
            XCTAssertEqual(decoded, policy)
            XCTAssertTrue(decoded.extra.isEmpty, "imageNames is a known key, not passed through as an unknown one")
        }
    }

    /// 0.14.6 and earlier kept the key in `extra`: the same machine.json now
    /// reads as the typed setting, and a save writes it back the same.
    func testAMachineConfigAnOlderHostWroteReadsTheSame() throws {
        let file = FileManager.default.temporaryDirectory.appendingPathComponent("hvf-names-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: file) }
        try Data(#"{"schema": 1, "cache": {"imageNames": "family", "dockerSocket": "any"}}"#.utf8).write(to: file)
        let config = try HVFMachineConfig.load(from: file)
        let policy = config.effectiveCachePolicy
        XCTAssertEqual(policy.imageNames, .family)
        XCTAssertEqual(policy.dockerSocket, .any)
        XCTAssertTrue(policy.extra.isEmpty, "\(policy.extra)")
        try config.save(to: file)
        let saved = try XCTUnwrap(
            JSONSerialization.jsonObject(with: Data(contentsOf: file)) as? [String: Any])
        XCTAssertEqual((saved["cache"] as? [String: Any])?["imageNames"] as? String, "family")
    }

    /// machine.json is read as the guest reads it, so a file that ran under
    /// 0.14.6 (which passed any value through) still loads: empty or null is
    /// not set, any other value is family and named in `loadWarnings`, and
    /// the next save writes the value as it was read.
    func testAnyValueLoadsAsTheGuestReadsItAndTheNextSaveNormalisesIt() throws {
        let file = FileManager.default.temporaryDirectory.appendingPathComponent("hvf-names-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: file) }
        let cases: [(String, HVFMachineCachePolicy.ImageNames?, String?)] = [
            (#""""#, nil, nil), ("null", nil, nil), (#""shared""#, .shared, nil), (#""family""#, .family, nil),
            (#""Family""#, .family, #""Family""#), (#""own""#, .family, #""own""#), ("true", .family, "true"),
            (#"["family"]"#, .family, #"["family"]"#), (#"{"a":"b"}"#, .family, #"{"a":"b"}"#),
        ]
        for (raw, names, asRead) in cases {
            try Data(#"{"schema": 1, "cache": {"imageNames": \#(raw), "mode": "auto"}}"#.utf8).write(to: file)
            let config = try HVFMachineConfig.load(from: file)
            let policy = config.effectiveCachePolicy
            XCTAssertEqual(policy.imageNames, names, raw)
            XCTAssertEqual(policy.imageNamesAsRead, asRead, raw)
            XCTAssertTrue(policy.extra.isEmpty, "\(raw): \(policy.extra)")
            if let asRead {
                XCTAssertEqual(policy.loadWarnings.count, 1, raw)
                XCTAssertTrue(policy.loadWarnings[0].contains("is \(asRead), which is neither"), policy.loadWarnings[0])
                XCTAssertTrue(policy.loadWarnings[0].contains("--image-names family"), policy.loadWarnings[0])
            } else {
                XCTAssertEqual(policy.loadWarnings, [], raw)
            }
            // The guest's copy says what the host read.
            let rendered = try XCTUnwrap(JSONSerialization.jsonObject(with: policy.render()) as? [String: Any])
            XCTAssertEqual(rendered["imageNames"] as? String, names?.rawValue, raw)

            try config.save(to: file)
            let stored = try XCTUnwrap(JSONSerialization.jsonObject(with: Data(contentsOf: file)) as? [String: Any])
            XCTAssertEqual((stored["cache"] as? [String: Any])?["imageNames"] as? String, names?.rawValue, raw)
            let reread = try HVFMachineConfig.load(from: file).effectiveCachePolicy
            XCTAssertEqual(reread.imageNames, names, raw)
            XCTAssertNil(reread.imageNamesAsRead, "\(raw): normalised by the save")
        }
    }

    /// What the running guest applies, read from the copy it reads: nothing
    /// while no supervisor holds the machine.
    func testTheAppliedImageNamesComeFromTheGuestsCopyWhileAMachineRuns() throws {
        let root = URL(fileURLWithPath: "/tmp/mphvf-in-\(UUID().uuidString.prefix(8))")
        defer { try? FileManager.default.removeItem(at: root) }
        let layout = HVFMachineLayout(root: root)
        try FileManager.default.createDirectory(at: layout.runDirectory, withIntermediateDirectories: true)
        try HVFMachineCachePolicy.write(HVFMachineCachePolicy(imageNames: .family), layout: layout)
        XCTAssertNil(HVFMachineCachePolicy.appliedImageNames(layout: layout), "no supervisor: nothing applies it")

        let lock = try XCTUnwrap(try HVFFileLock.acquire(layout.supervisorLock, wait: .seconds(1)))
        defer { lock.release() }
        XCTAssertEqual(HVFMachineCachePolicy.appliedImageNames(layout: layout), .family)
        try HVFMachineCachePolicy.write(HVFMachineCachePolicy(), layout: layout)
        XCTAssertEqual(HVFMachineCachePolicy.appliedImageNames(layout: layout), .shared)
        for (text, expected) in [
            (#"{"imageNames": "shared"}"#, HVFMachineCachePolicy.ImageNames.shared), (#"{"imageNames": ""}"#, .shared),
            (#"{"imageNames": "x"}"#, .family), (#"{"imageNames": 1}"#, .family), ("{", .family),
        ] {
            try Data(text.utf8).write(to: layout.cachePolicyFile)
            XCTAssertEqual(HVFMachineCachePolicy.appliedImageNames(layout: layout), expected, text)
        }
        try FileManager.default.removeItem(at: layout.cachePolicyFile)
        XCTAssertEqual(HVFMachineCachePolicy.appliedImageNames(layout: layout), .family, "a missing copy fails closed")
    }

    /// Writers of machine.json take one lock: a second waits, and gives up
    /// with nothing written when the first holds it too long.
    func testMachineJSONWritersTakeOneLock() throws {
        let root = URL(fileURLWithPath: "/tmp/mphvf-lk-\(UUID().uuidString.prefix(8))")
        defer { try? FileManager.default.removeItem(at: root) }
        let layout = HVFMachineLayout(root: root)
        XCTAssertEqual(try HVFMachineConfig.withConfigLock(layout) { 7 }, 7)
        let held = try XCTUnwrap(try HVFFileLock.acquire(layout.configLock, wait: .seconds(1)))
        XCTAssertThrowsError(try HVFMachineConfig.withConfigLock(layout, wait: .milliseconds(50)) { 1 }) { error in
            XCTAssertTrue(error.localizedDescription.contains("being saved; nothing was written"), "\(error)")
        }
        held.release()
        XCTAssertEqual(try HVFMachineConfig.withConfigLock(layout) { 8 }, 8)
    }

    func testTheSummaryNamesFamilyBesideTheSocketPolicy() {
        var policy = HVFMachineCachePolicy()
        policy.imageNames = .shared
        XCTAssertEqual(policy.summary, HVFMachineCachePolicy().summary, "shared, set or not, says nothing")
        policy.imageNames = .family
        XCTAssertEqual(policy.summary, "auto, scope default; \(HVFMachineCachePolicy.imageNamesFamilySummary)")
        policy.dockerSocket = .any
        policy.mode = .off
        XCTAssertEqual(
            policy.summary,
            "off; \(HVFMachineCachePolicy.dockerSocketAnySummary); \(HVFMachineCachePolicy.imageNamesFamilySummary)")
    }
}
