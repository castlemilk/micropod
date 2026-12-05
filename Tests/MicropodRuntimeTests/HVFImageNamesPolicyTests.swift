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

    func testAnUnknownValueIsRefusedNamingTheChoices() {
        for raw in ["Family", "families", "own", "", "true"] {
            XCTAssertThrowsError(
                try JSONDecoder().decode(
                    HVFMachineCachePolicy.self, from: Data(#"{"imageNames":"\#(raw)"}"#.utf8)), raw
            ) { error in
                XCTAssertTrue("\(error)".contains("shared or family"), "\(error)")
            }
        }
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
