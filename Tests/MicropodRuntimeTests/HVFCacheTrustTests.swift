import Foundation
import MicropodCore
import XCTest

@testable import MicropodRuntime

/// The cache policy's trust tier for containers that name none
/// (`defaultTrust`), and what a rig gets told about it.
final class HVFCacheTrustTests: XCTestCase {
    private var home: URL!

    override func setUpWithError() throws {
        home = FileManager.default.temporaryDirectory.appendingPathComponent("hvf-trust-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: home, withIntermediateDirectories: true)
    }

    override func tearDownWithError() throws {
        try? FileManager.default.removeItem(at: home)
    }

    private func rendered(_ policy: HVFMachineCachePolicy) throws -> [String: Any] {
        try XCTUnwrap(JSONSerialization.jsonObject(with: policy.render()) as? [String: Any])
    }

    func testDefaultTrustIsAbsentUntilSetAndRenderedForTheGuest() throws {
        let shipped = HVFMachineCachePolicy()
        XCTAssertNil(shipped.defaultTrust)
        XCTAssertEqual(shipped.effectiveDefaultTrust, .trusted)
        XCTAssertNil(try rendered(shipped)["defaultTrust"], "the shipped default leaves the guest's default")
        XCTAssertNil(try rendered(shipped)["proxyUntrusted"])

        var rig = shipped
        rig.defaultTrust = .untrusted
        rig.proxyUntrusted = true
        let json = try rendered(rig)
        XCTAssertEqual(json["defaultTrust"] as? String, "untrusted")
        XCTAssertEqual(json["proxyUntrusted"] as? Bool, true)
        XCTAssertTrue(rig.summary.contains("untrusted by default"), rig.summary)

        // An explicit trusted is kept (and rendered), so the rig default
        // never replaces it.
        var explicit = shipped
        explicit.defaultTrust = .trusted
        let data = try JSONEncoder().encode(explicit)
        let decoded = try JSONDecoder().decode(HVFMachineCachePolicy.self, from: data)
        XCTAssertEqual(decoded.defaultTrust, .trusted)
        XCTAssertEqual(try rendered(explicit)["defaultTrust"] as? String, "trusted")
    }

    func testDockerSocketIsAbsentUntilSetRenderedForTheGuestAndNamedInTheSummary() throws {
        let shipped = HVFMachineCachePolicy()
        XCTAssertNil(shipped.dockerSocket)
        XCTAssertEqual(shipped.effectiveDockerSocket, .trusted)
        XCTAssertNil(try rendered(shipped)["dockerSocket"], "the shipped default leaves the guest's default")
        XCTAssertFalse(shipped.summary.contains("docker socket"), shipped.summary)

        var rig = shipped
        rig.defaultTrust = .untrusted
        rig.dockerSocket = .any
        XCTAssertEqual(try rendered(rig)["dockerSocket"] as? String, "any")
        XCTAssertEqual(try rendered(rig)["defaultTrust"] as? String, "untrusted", "cache trust is its own setting")
        XCTAssertTrue(rig.summary.contains("untrusted by default"), rig.summary)
        XCTAssertTrue(rig.summary.contains("docker socket for any container"), rig.summary)
        XCTAssertTrue(rig.summary.contains("still only read the dependency caches"), rig.summary)
        // The socket policy applies whatever the cache mode: it is said then too.
        rig.mode = .off
        XCTAssertTrue(rig.summary.hasPrefix("off; docker socket for any container"), rig.summary)

        let decoded = try JSONDecoder().decode(HVFMachineCachePolicy.self, from: JSONEncoder().encode(rig))
        XCTAssertEqual(decoded, rig)
        XCTAssertTrue(decoded.extra.isEmpty, "dockerSocket is a known key, not passed through as an unknown one")

        var explicit = shipped
        explicit.dockerSocket = .trusted
        XCTAssertEqual(try rendered(explicit)["dockerSocket"] as? String, "trusted")
        XCTAssertFalse(explicit.summary.contains("docker socket"), explicit.summary)
    }

    func testDefaultLimitsAreAbsentUntilSetRenderedForTheGuestAndNamedInTheSummary() throws {
        let shipped = HVFMachineCachePolicy()
        XCTAssertNil(shipped.defaultLimits)
        XCTAssertEqual(shipped.effectiveDefaultLimits, .job)
        XCTAssertNil(try rendered(shipped)["defaultLimits"], "the shipped default leaves the guest's default")
        XCTAssertFalse(shipped.summary.contains("limits"), shipped.summary)

        var rig = shipped
        rig.defaultLimits = HVFMachineCachePolicy.DefaultLimits.none
        XCTAssertEqual(try rendered(rig)["defaultLimits"] as? String, "none")
        XCTAssertNil(try rendered(rig)["dockerSocket"], "the socket policy is its own setting")
        XCTAssertTrue(rig.summary.contains("no default container limits"), rig.summary)
        rig.dockerSocket = .any
        XCTAssertTrue(rig.summary.contains("docker socket for any container"), rig.summary)
        XCTAssertTrue(rig.summary.contains("no default container limits"), rig.summary)

        let decoded = try JSONDecoder().decode(HVFMachineCachePolicy.self, from: JSONEncoder().encode(rig))
        XCTAssertEqual(decoded, rig)
        XCTAssertTrue(decoded.extra.isEmpty, "defaultLimits is a known key, not passed through as an unknown one")

        for raw in ["unlimited", "NONE", "docker", ""] {
            XCTAssertThrowsError(
                try JSONDecoder().decode(
                    HVFMachineCachePolicy.self, from: Data(#"{"defaultLimits":"\#(raw)"}"#.utf8)), raw
            ) { error in
                XCTAssertTrue("\(error)".contains("job or none"), "\(error)")
            }
        }
    }

    func testPrivilegedContainersAreOffUntilSetRenderedForTheGuestAndNamedInTheSummary() throws {
        let shipped = HVFMachineCachePolicy()
        XCTAssertNil(shipped.privilegedContainers)
        XCTAssertEqual(shipped.effectivePrivilegedContainers, .off)
        XCTAssertNil(try rendered(shipped)["privilegedContainers"], "the shipped default leaves the guest's default")
        let storedShipped = try XCTUnwrap(
            JSONSerialization.jsonObject(with: JSONEncoder().encode(shipped)) as? [String: Any])
        XCTAssertNil(storedShipped["privilegedContainers"], "unset is omitted from machine.json too")
        XCTAssertFalse(shipped.summary.contains("privileged"), shipped.summary)
        let absent = try JSONDecoder().decode(HVFMachineCachePolicy.self, from: Data(#"{"mode":"auto"}"#.utf8))
        XCTAssertNil(absent.privilegedContainers)
        XCTAssertEqual(absent.effectivePrivilegedContainers, .off)

        for setting in HVFMachineCachePolicy.PrivilegedContainers.allCases {
            var policy = shipped
            policy.privilegedContainers = setting
            XCTAssertEqual(policy.effectivePrivilegedContainers, setting)
            // machine.json and the guest's copy carry the same string.
            let stored = try XCTUnwrap(
                JSONSerialization.jsonObject(with: JSONEncoder().encode(policy)) as? [String: Any])
            XCTAssertEqual(stored["privilegedContainers"] as? String, setting.rawValue)
            XCTAssertEqual(try rendered(policy)["privilegedContainers"] as? String, setting.rawValue)
            XCTAssertNil(try rendered(policy)["dockerSocket"], "the socket policy is its own setting")

            let decoded = try JSONDecoder().decode(HVFMachineCachePolicy.self, from: JSONEncoder().encode(policy))
            XCTAssertEqual(decoded, policy)
            XCTAssertEqual(decoded.privilegedContainers, setting, "an explicit value is kept, off too")
            XCTAssertTrue(
                decoded.extra.isEmpty, "privilegedContainers is a known key, not passed through as an unknown one")
            let fromWire = try JSONDecoder().decode(
                HVFMachineCachePolicy.self, from: Data(#"{"privilegedContainers":"\#(setting.rawValue)"}"#.utf8))
            XCTAssertEqual(fromWire.privilegedContainers, setting)
        }

        var host = shipped
        host.privilegedContainers = .host
        XCTAssertTrue(
            host.summary.hasSuffix("; \(HVFMachineCachePolicy.privilegedContainersHostSummary)"), host.summary)
        XCTAssertTrue(host.summary.contains("own Docker socket only"), host.summary)
        XCTAssertFalse(host.summary.contains("trusted jobs"), host.summary)

        var trusted = shipped
        trusted.privilegedContainers = .trusted
        XCTAssertTrue(
            trusted.summary.hasSuffix("; \(HVFMachineCachePolicy.privilegedContainersTrustedSummary)"),
            trusted.summary)
        XCTAssertTrue(trusted.summary.contains("for trusted jobs"), trusted.summary)
        XCTAssertTrue(trusted.summary.contains("root on the machine's kernel"), trusted.summary)
        // Said whatever the cache mode, beside the other machine-wide settings.
        trusted.mode = .off
        trusted.dockerSocket = .any
        XCTAssertEqual(
            trusted.summary,
            "off; \(HVFMachineCachePolicy.dockerSocketAnySummary); "
                + HVFMachineCachePolicy.privilegedContainersTrustedSummary)

        var off = shipped
        off.privilegedContainers = .off
        XCTAssertEqual(off.summary, shipped.summary, "off says nothing, set or not")

        for raw in ["on", "true", "HOST", "any", "untrusted", ""] {
            XCTAssertThrowsError(
                try JSONDecoder().decode(
                    HVFMachineCachePolicy.self, from: Data(#"{"privilegedContainers":"\#(raw)"}"#.utf8)), raw
            ) { error in
                XCTAssertTrue("\(error)".contains("off, host or trusted"), "\(error)")
            }
        }
        // The earlier draft's boolean is not a value of this key.
        XCTAssertThrowsError(
            try JSONDecoder().decode(HVFMachineCachePolicy.self, from: Data(#"{"privilegedContainers":true}"#.utf8)))
    }

    func testPruneAnonymousVolumesIsOffUntilSetRenderedForTheGuestAndNamedInTheSummary() throws {
        let shipped = HVFMachineCachePolicy()
        XCTAssertNil(shipped.pruneAnonymousVolumesAfterSeconds, "off by default, as Docker removes no volume itself")
        XCTAssertNil(try rendered(shipped)["pruneAnonymousVolumesAfterSeconds"], "the guest's default is off too")
        let storedShipped = try XCTUnwrap(
            JSONSerialization.jsonObject(with: JSONEncoder().encode(shipped)) as? [String: Any])
        XCTAssertNil(storedShipped["pruneAnonymousVolumesAfterSeconds"], "unset is omitted from machine.json too")
        XCTAssertFalse(shipped.summary.contains("anonymous"), shipped.summary)
        for zeroOrLess in ["0", "-5", "null"] {
            let read = try JSONDecoder().decode(
                HVFMachineCachePolicy.self, from: Data(#"{"pruneAnonymousVolumesAfterSeconds":\#(zeroOrLess)}"#.utf8))
            XCTAssertNil(read.pruneAnonymousVolumesAfterSeconds, zeroOrLess)
        }

        var on = shipped
        on.pruneAnonymousVolumesAfterSeconds = HVFMachineCachePolicy.defaultPruneAnonymousVolumesAfterSeconds
        XCTAssertEqual(on.pruneAnonymousVolumesAfterSeconds, 3600)
        let stored = try XCTUnwrap(JSONSerialization.jsonObject(with: JSONEncoder().encode(on)) as? [String: Any])
        XCTAssertEqual(stored["pruneAnonymousVolumesAfterSeconds"] as? Int, 3600)
        XCTAssertEqual(try rendered(on)["pruneAnonymousVolumesAfterSeconds"] as? Int, 3600)
        let decoded = try JSONDecoder().decode(HVFMachineCachePolicy.self, from: JSONEncoder().encode(on))
        XCTAssertEqual(decoded, on)
        XCTAssertTrue(decoded.extra.isEmpty, "a known key, not passed through as an unknown one")
        XCTAssertTrue(
            on.summary.hasSuffix(
                "; anonymous volumes no container has referenced for 1h are removed (Docker keeps them until docker "
                    + "volume prune; named volumes are never removed)"), on.summary)

        // The guest's bounds: no shorter than its 5-minute sweep, at most a year.
        for seconds in [300, 86400, 31_536_000] {
            var policy = shipped
            policy.pruneAnonymousVolumesAfterSeconds = seconds
            XCTAssertNoThrow(try policy.render(), "\(seconds)")
        }
        for seconds in [1, 299, 31_536_001] {
            var policy = shipped
            policy.pruneAnonymousVolumesAfterSeconds = seconds
            XCTAssertThrowsError(try policy.render(), "\(seconds)") { error in
                XCTAssertTrue("\(error)".contains("pruneAnonymousVolumesAfterSeconds"), "\(error)")
            }
        }
    }

    func testEphemeralServiceTmpfsIsOffUntilSetRenderedForTheGuestAndNamedInTheSummary() throws {
        let shipped = HVFMachineCachePolicy()
        XCTAssertNil(shipped.ephemeralServiceTmpfsBytes, "off by default so personal Macs keep ext4 durability")
        XCTAssertNil(try rendered(shipped)["ephemeralServiceTmpfsBytes"])
        let storedShipped = try XCTUnwrap(
            JSONSerialization.jsonObject(with: JSONEncoder().encode(shipped)) as? [String: Any])
        XCTAssertNil(storedShipped["ephemeralServiceTmpfsBytes"])

        var on = shipped
        on.ephemeralServiceTmpfsBytes = HVFMachineCachePolicy.defaultEphemeralServiceTmpfsBytes
        XCTAssertEqual(on.ephemeralServiceTmpfsBytes, 4 << 30)
        XCTAssertEqual(try rendered(on)["ephemeralServiceTmpfsBytes"] as? UInt64, 4 << 30)
        let decoded = try JSONDecoder().decode(HVFMachineCachePolicy.self, from: JSONEncoder().encode(on))
        XCTAssertEqual(decoded, on)
        XCTAssertTrue(decoded.extra.isEmpty)
        XCTAssertTrue(on.summary.contains("tmpfs pool up to 4 GiB"), on.summary)

        for valid: UInt64 in [256 << 20, 4 << 30, 32 << 30] {
            var policy = shipped
            policy.ephemeralServiceTmpfsBytes = valid
            XCTAssertNoThrow(try policy.render(), "\(valid)")
        }
        for invalid: UInt64 in [1, (256 << 20) - 1, (32 << 30) + 1] {
            var policy = shipped
            policy.ephemeralServiceTmpfsBytes = invalid
            XCTAssertThrowsError(try policy.render(), "\(invalid)") { error in
                XCTAssertTrue("\(error)".contains("ephemeralServiceTmpfsBytes"), "\(error)")
            }
        }
    }

    func testAnUnknownDockerSocketIsRefused() {
        for raw in ["everyone", "ANY", "untrusted", ""] {
            XCTAssertThrowsError(
                try JSONDecoder().decode(
                    HVFMachineCachePolicy.self, from: Data(#"{"dockerSocket":"\#(raw)"}"#.utf8)), raw
            ) { error in
                XCTAssertTrue("\(error)".contains("trusted or any"), "\(error)")
            }
        }
    }

    func testAnUnknownDefaultTrustIsRefused() {
        XCTAssertThrowsError(
            try JSONDecoder().decode(HVFMachineCachePolicy.self, from: Data(#"{"defaultTrust":"semi"}"#.utf8))
        ) { error in
            XCTAssertTrue("\(error)".contains("trusted or untrusted"), "\(error)")
        }
    }

    private func install(_ layout: HVFMachineLayout, policy: HVFMachineCachePolicy? = nil) throws {
        try FileManager.default.createDirectory(at: layout.root, withIntermediateDirectories: true)
        var config = HVFMachineConfig()
        config.cache = policy
        try config.save(to: layout.config)
    }

    private func trust(_ layout: HVFMachineLayout) throws -> HVFMachineCachePolicy.Trust? {
        try HVFMachineConfig.load(from: layout.config).effectiveCachePolicy.defaultTrust
    }

    /// A rig is often its owner's development machine too, and Cuttlefish
    /// names the tier of every container it creates: nothing changes the
    /// standard machine's default by itself. `machine install` only hints.
    func testARigsStandardMachineKeepsTheShippedDefaultAndGetsAHint() throws {
        let layout = HVFMachineLayout(root: HVFMachineLayout.standardRoot(home: home))
        try install(layout)
        let before = try Data(contentsOf: layout.config)
        XCTAssertEqual(
            HVFMachineCachePolicy.rigDefaultTrustHint(layout: layout, home: home, isRig: { _ in true }),
            HVFMachineCachePolicy.rigDefaultTrustHint)
        XCTAssertNil(try trust(layout), "the hint never writes machine.json")
        XCTAssertEqual(try Data(contentsOf: layout.config), before)
        XCTAssertTrue(HVFMachineCachePolicy.rigDefaultTrustHint.contains("--default-trust untrusted"))
    }

    func testTheRigHintIsOnlyForAStandardRigMachineWithoutASetting() throws {
        let standard = HVFMachineLayout(root: HVFMachineLayout.standardRoot(home: home))
        var untrusted = HVFMachineCachePolicy()
        untrusted.defaultTrust = .untrusted
        try install(standard, policy: untrusted)
        XCTAssertNil(HVFMachineCachePolicy.rigDefaultTrustHint(layout: standard, home: home, isRig: { _ in true }))
        XCTAssertEqual(try trust(standard), .untrusted, "an explicit setting is the owner's")

        let throwaway = HVFMachineLayout(root: home.appendingPathComponent("throwaway"))
        try install(throwaway)
        XCTAssertNil(HVFMachineCachePolicy.rigDefaultTrustHint(layout: throwaway, home: home, isRig: { _ in true }))

        let devHome = home.appendingPathComponent("dev")
        let developer = HVFMachineLayout(root: HVFMachineLayout.standardRoot(home: devHome))
        try install(developer)
        XCTAssertNil(HVFMachineCachePolicy.rigDefaultTrustHint(layout: developer, home: devHome, isRig: { _ in false }))

        let absent = HVFMachineLayout(root: home.appendingPathComponent("never-installed"))
        XCTAssertNil(HVFMachineCachePolicy.rigDefaultTrustHint(layout: absent, home: home, isRig: { _ in true }))
        XCTAssertFalse(FileManager.default.fileExists(atPath: absent.config.path))
    }
}
