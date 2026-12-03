import Foundation
import MicropodCore
import MicropodRuntime
import Testing

@Suite("HVFMachineVolumePolicy")
struct HVFMachineVolumePolicyTests {
    @Test("Config round-trip preserves shares and volume grants")
    func configRoundTrip() throws {
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("mp-vol-test-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: dir) }

        let shareDir = dir.appendingPathComponent("gamma-1")
        try FileManager.default.createDirectory(at: shareDir, withIntermediateDirectories: true)

        var cfg = HVFMachineConfig()
        cfg.shares = [
            HVFMachineShare(
                name: "gamma-1",
                hostPath: shareDir.path,
                readOnly: false,
                defaultAccess: .deny,
                required: false
            )
        ]
        cfg.volumes = HVFMachineVolumePolicy(grants: [
            HVFVolumeGrant(
                id: "sfh-datasets",
                source: "share:gamma-1/sfh-next",
                target: "/datasets",
                autoMount: true,
                readOnly: false,
                untrustedReadOnly: true,
                trust: .any,
                match: HVFVolumeMatcher(
                    runners: ["dorja-labs/sfh-next"],
                    projects: ["sfh-next"]
                ),
                env: ["SFH_DATASETS_DIR": "/datasets"]
            )
        ])

        let cfgURL = dir.appendingPathComponent("machine.json")
        try cfg.save(to: cfgURL)
        let loaded = try HVFMachineConfig.load(from: cfgURL)
        #expect(loaded.shares == cfg.shares)
        #expect(loaded.volumes == cfg.volumes)
    }

    @Test("Validation rejects reserved guest paths, machine root overlap, and unknown shares")
    func validationRejectsUnsafeConfigs() throws {
        let machineRoot = URL(fileURLWithPath: "/Users/test/.micropod/hvf")

        let overlap = HVFMachineShare(name: "bad", hostPath: "/Users/test/.micropod/hvf/run")
        #expect(throws: Error.self) { try overlap.validate(machineRoot: machineRoot) }

        let reserved = HVFMachineShare(name: "etc", hostPath: "/Volumes/a", guestPath: "/etc/data")
        #expect(throws: Error.self) { try reserved.validate(machineRoot: machineRoot) }

        let badGrant = HVFVolumeGrant(
            id: "g1",
            source: "share:missing/sub",
            target: "/data",
            autoMount: true,
            match: HVFVolumeMatcher(runners: ["org/repo"])
        )
        let policy = HVFMachineVolumePolicy(grants: [badGrant])
        #expect(throws: Error.self) { try policy.validate(shares: [], machineRoot: machineRoot) }

        let emptyMatch = HVFVolumeGrant(
            id: "g2",
            source: "volume:shared",
            target: "/data",
            autoMount: true,
            match: HVFVolumeMatcher()
        )
        #expect(throws: Error.self) {
            try HVFMachineVolumePolicy(grants: [emptyMatch]).validate(shares: [], machineRoot: machineRoot)
        }
    }

    @Test("HVFVMMCommand emits --share for present shares, skips missing optional, throws on missing required")
    func vmmCommandShareEmission() throws {
        let tmp = URL(fileURLWithPath: "/tmp/mpv-\(UUID().uuidString.prefix(8))")
        try FileManager.default.createDirectory(at: tmp, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: tmp) }

        let layout = HVFMachineLayout(root: tmp.appendingPathComponent("machine"))
        try FileManager.default.createDirectory(at: layout.guestConfigDirectory, withIntermediateDirectories: true)

        let presentDir = tmp.appendingPathComponent("present-vol")
        try FileManager.default.createDirectory(at: presentDir, withIntermediateDirectories: true)
        let missingDir = tmp.appendingPathComponent("unplugged-vol")

        var cfg = HVFMachineConfig(workspace: tmp.appendingPathComponent("ws").path)
        try FileManager.default.createDirectory(at: tmp.appendingPathComponent("ws"), withIntermediateDirectories: true)
        cfg.shares = [
            HVFMachineShare(name: "present", hostPath: presentDir.path, required: false),
            HVFMachineShare(name: "optional-unplugged", hostPath: missingDir.path, required: false),
        ]

        let args = try HVFVMMCommand.arguments(layout: layout, config: cfg, parentPID: 42)
        #expect(args.contains("mp-vol-present:\(presentDir.path)"))
        #expect(!args.contains("mp-vol-optional-unplugged:\(missingDir.path)"))

        // Required missing share must throw before VMM launch.
        cfg.shares[1].required = true
        #expect(throws: Error.self) {
            _ = try HVFVMMCommand.arguments(layout: layout, config: cfg, parentPID: 42)
        }
    }

    @Test("Local evaluate matcher mirrors Go runner, project, and untrustedReadOnly behavior")
    func evaluateMatcherParity() throws {
        var cfg = HVFMachineConfig()
        cfg.shares = [
            HVFMachineShare(name: "gamma-1", hostPath: "/Volumes/gamma-systems-1")
        ]
        cfg.volumes = HVFMachineVolumePolicy(grants: [
            HVFVolumeGrant(
                id: "sfh-datasets",
                source: "share:gamma-1/sfh-next",
                target: "/datasets",
                autoMount: true,
                readOnly: false,
                untrustedReadOnly: true,
                trust: .any,
                match: HVFVolumeMatcher(runners: ["dorja-labs/sfh-next"]),
                env: ["SFH_DATASETS_DIR": "/datasets"]
            ),
            HVFVolumeGrant(
                id: "cf-trusted",
                source: "volume:cf-scratch",
                target: "/scratch",
                autoMount: true,
                readOnly: false,
                untrustedReadOnly: true,
                trust: .trusted,
                match: HVFVolumeMatcher(projects: ["cuttlefish"])
            ),
        ])

        // Untrusted GHA runner matched via cuttle.owner trailing directory (dorja-labs_sfh-next).
        let untrusted = HVFMachineVolumePolicy.evaluate(
            config: cfg,
            input: .init(
                labels: [
                    "cuttle.owner":
                        "Gamma-128GB.local:/Users/benebsworth/.cuttlefish/gha-runner-pool/dorja-labs_sfh-next"
                ],
                trusted: false
            )
        )
        #expect(untrusted.count == 1)
        #expect(untrusted[0].id == "sfh-datasets")
        #expect(untrusted[0].resolvedSource == "/Volumes/gamma-systems-1/sfh-next")
        #expect(untrusted[0].effectiveReadOnly == true)

        // Trusted runner gets rw.
        let trusted = HVFMachineVolumePolicy.evaluate(
            config: cfg,
            input: .init(
                labels: ["io.micropod.runner": "dorja-labs/sfh-next"],
                trusted: true
            )
        )
        #expect(trusted.count == 1)
        #expect(trusted[0].effectiveReadOnly == false)

        // Cuttlefish project via scope cf-cuttlefish-* requires trusted tier.
        let cfUntrusted = HVFMachineVolumePolicy.evaluate(
            config: cfg,
            input: .init(scope: "cf-cuttlefish-abcdef123456", trusted: false)
        )
        #expect(cfUntrusted.isEmpty)

        let cfTrusted = HVFMachineVolumePolicy.evaluate(
            config: cfg,
            input: .init(scope: "cf-cuttlefish-abcdef123456", trusted: true)
        )
        #expect(cfTrusted.count == 1)
        #expect(cfTrusted[0].id == "cf-trusted")
        #expect(cfTrusted[0].effectiveReadOnly == false)
    }

    @Test("Rendered volumes-policy.json writes atomically to guest-config")
    func writeGuestFileAtomic() throws {
        let tmp = FileManager.default.temporaryDirectory.appendingPathComponent("mp-vol-render-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: tmp, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: tmp) }

        let layout = HVFMachineLayout(root: tmp)
        var cfg = HVFMachineConfig()
        cfg.shares = [HVFMachineShare(name: "gamma-1", hostPath: "/Volumes/gamma-systems-1")]
        try cfg.save(to: layout.config)

        let rendered = try HVFMachineVolumePolicy.writeGuestFile(layout: layout)
        #expect(rendered.shares.count == 1)
        #expect(rendered.shares[0].tag == "mp-vol-gamma-1")
        #expect(FileManager.default.fileExists(atPath: layout.volumePolicyFile.path))
    }
}
