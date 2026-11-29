import Foundation
import XCTest

@testable import MicropodCore
@testable import MicropodRuntime

/// `cache.sealedGo` and `cache.goViewTrimStamp`: the host validates them
/// as the guest does (guest/runner caches_sealed_policy_linux.go) and renders
/// them into cache-policy.json.
final class HVFSealedGoPolicyTests: XCTestCase {
    let ref = "docker.io/library/golang@sha256:" + String(repeating: "ab", count: 32)

    func testSealedGoRoundTripsAndRenders() throws {
        let json = #"""
            {"version":1,"goViewTrimStamp":false,"sealedGo":{"mode":"modules","toolchains":["\#(ref)"],
             "configs":["cgo1","race"],"seedCPUs":2,"future":true}}
            """#
        let policy = try JSONDecoder().decode(HVFMachineCachePolicy.self, from: Data(json.utf8))
        XCTAssertEqual(policy.sealedGo?.mode, .modules)
        XCTAssertEqual(policy.sealedGo?.toolchains, [ref])
        XCTAssertEqual(policy.sealedGo?.seedCPUs, 2)
        XCTAssertEqual(policy.sealedGo?.extra["future"], .bool(true))
        XCTAssertEqual(policy.goViewTrimStamp, false)
        XCTAssertNil(policy.extra["sealedGo"])
        XCTAssertNoThrow(try policy.validate())
        let rendered = try JSONSerialization.jsonObject(with: try policy.render()) as? [String: Any]
        let sealed = rendered?["sealedGo"] as? [String: Any]
        XCTAssertEqual(sealed?["mode"] as? String, "modules")
        XCTAssertEqual(sealed?["toolchains"] as? [String], [ref])
        XCTAssertEqual(sealed?["future"] as? Bool, true)
        XCTAssertEqual(rendered?["goViewTrimStamp"] as? Bool, false)
        XCTAssertTrue(policy.summary.contains("sealed Go store modules"), policy.summary)
        // Absent, nothing is rendered and the summary says nothing.
        let plain = HVFMachineCachePolicy()
        let plainRendered = try JSONSerialization.jsonObject(with: try plain.render()) as? [String: Any]
        XCTAssertNil(plainRendered?["sealedGo"])
        XCTAssertNil(plainRendered?["goViewTrimStamp"])
        XCTAssertFalse(plain.summary.contains("sealed"))
    }

    func testSealedGoValidationRefusesWhatTheGuestRefuses() {
        let good = HVFMachineCachePolicy.SealedGo(mode: .std, toolchains: [ref])
        XCTAssertNoThrow(try good.validate())
        let bad: [HVFMachineCachePolicy.SealedGo] = [
            .init(mode: .std, toolchains: ["golang:1"]),
            .init(mode: .std, toolchains: ["docker.io/library/golang:1@sha256:" + String(repeating: "ab", count: 32)]),
            .init(mode: .std, toolchains: ["golang@sha256:abc"]),
            .init(mode: .std, toolchains: ["golang@sha256:" + String(repeating: "AB", count: 32)]),
            .init(mode: .std, toolchains: [ref, ref]),
            .init(mode: .std, toolchains: []),
            .init(mode: .std, toolchains: [ref], configs: ["msan"]),
            .init(mode: .std, toolchains: [ref], maxBytes: 1024),
            .init(mode: .std, toolchains: [ref], seedCPUs: 0),
            .init(mode: .std, toolchains: [ref], seedsPerScopeHour: 5000),
        ]
        for sealed in bad {
            XCTAssertThrowsError(try sealed.validate(), "\(sealed)")
        }
        XCTAssertThrowsError(
            try JSONDecoder().decode(
                HVFMachineCachePolicy.self, from: Data(#"{"version":1,"sealedGo":{"mode":"all"}}"#.utf8)))
        XCTAssertNoThrow(try HVFMachineCachePolicy.SealedGo(mode: .off).validate())
    }

    /// The guest's own answers (guest/runner TestSealedPolicyParsing reads the
    /// same table): a reference the host accepts is one the guest accepts, with
    /// the same normalized name, and one it refuses the host refuses, so a
    /// policy the host renders never fails closed in the guest. Two spellings
    /// of one toolchain are one toolchain named twice.
    func testToolchainReferencesMatchTheGuestsTable() throws {
        struct Table: Decodable {
            struct Row: Decodable {
                let ref: String
                let canonical: String?
            }
            let refs: [Row]
            let duplicates: [[String]]
        }
        let file = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("guest/runner/testdata/sealed_toolchain_refs.json")
        let table = try JSONDecoder().decode(Table.self, from: Data(contentsOf: file))
        XCTAssertGreaterThan(table.refs.count, 40)
        for row in table.refs {
            let canonical = HVFMachineCachePolicy.SealedGo.canonicalDigestReference(row.ref)
            XCTAssertEqual(canonical, row.canonical, "\(row.ref.debugDescription)")
            let sealed = HVFMachineCachePolicy.SealedGo(mode: .std, toolchains: [row.ref])
            if row.canonical == nil {
                XCTAssertThrowsError(try sealed.validate(), "\(row.ref.debugDescription)")
            } else {
                XCTAssertNoThrow(try sealed.validate(), "\(row.ref.debugDescription)")
            }
        }
        for pair in table.duplicates {
            XCTAssertThrowsError(try HVFMachineCachePolicy.SealedGo(mode: .std, toolchains: pair).validate(), "\(pair)")
        }
    }
}
