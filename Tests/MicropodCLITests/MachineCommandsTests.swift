import MicropodCore
import XCTest

@testable import MicropodCLI
@testable import MicropodRuntime

/// `micropod machine …` argument handling: routing past the global flags,
/// and sizes and counts that must be usage errors rather than traps.
final class MachineCommandsTests: XCTestCase {
    func testGlobalFlagsAnywhereStillRouteToTheHVFMachine() throws {
        func route(_ argv: [String]) -> [String]? { MachineCommands.route(argv)?.args }
        XCTAssertEqual(route(["machine", "status"]), ["status"])
        XCTAssertEqual(route(["--no-color", "machine", "status"]), ["status"])
        XCTAssertEqual(
            route(["--cli", "/x/container", "machine", "install", "--cpus", "2"]), ["install", "--cpus", "2"])
        XCTAssertEqual(route(["machine", "stop", "--no-color"]), ["stop"], "not Apple's `machine stop <name>`")
        XCTAssertEqual(route(["machine", "logs", "-n", "5", "--no-color"]), ["logs", "-n", "5"])
        XCTAssertEqual(MachineCommands.route(["--json", "machine", "status"])?.json, true)
        XCTAssertEqual(MachineCommands.route(["machine", "status"])?.json, false)
        XCTAssertEqual(route(["machine", "buildkit-endpoint"]), ["buildkit-endpoint"])
        XCTAssertNil(route(["--no-color", "machine", "stop", "web"]), "a named machine is Apple's")
        XCTAssertNil(route(["machines", "logs", "web"]))
        XCTAssertNil(route(["ps", "--no-color"]))
        XCTAssertNil(route(["--cli"]))
        XCTAssertEqual(route(["machine", "cache", "policy", "--mode", "off"]), ["cache", "policy", "--mode", "off"])
        XCTAssertEqual(route(["--json", "machine", "builder", "status"]), ["builder", "status"])
    }

    /// `machine resize` names sizes as the rest of the CLI does, and `off`
    /// turns a cache setting off; `machine resources` prints one row each.
    func testResizeFlagsAndTheResourcesTable() throws {
        XCTAssertEqual(MachineCommands.route(["machine", "resize", "--cpus", "2"])?.args, ["resize", "--cpus", "2"])
        XCTAssertEqual(MachineCommands.route(["machine", "resources", "--json"])?.json, true)
        func change(_ args: [String]) throws -> HVFMachineResources.Change {
            try MachineCommands.resizeChange(
                try parseArgs(
                    args, boolFlags: ["--restart", "--force", "--dry-run", "--revert"],
                    valueFlags: MachineCommands.resizeValueFlags, commandName: "machine resize"))
        }
        XCTAssertEqual(
            try change([
                "--cpus", "12", "--memory", "64g", "--disk", "128g", "--cache-disk", "131072m", "--cache-budget", "off",
                "--cache-max-age", "30d", "--cache-min-free", "6g",
            ]),
            HVFMachineResources.Change(
                cpus: 12, memoryBytes: 64 << 30, osDiskBytes: 128 << 30, cacheDiskBytes: 128 << 30, cacheBudgetBytes: 0,
                cacheMaxAgeDays: 30, cacheMinFreeBytes: 6 << 30))
        XCTAssertThrowsError(try change(["--cpus", "two"])) { XCTAssertTrue($0 is UsageError) }
        XCTAssertThrowsError(try change(["--cpus", "0"])) { XCTAssertTrue($0 is UsageError) }
        XCTAssertThrowsError(try change(["--memory", "lots"])) { XCTAssertTrue($0 is UsageError) }
        XCTAssertThrowsError(try change(["--cache-max-age", "-1"])) { XCTAssertTrue($0 is UsageError) }
        XCTAssertTrue(MachineCommands.helpText.contains("micropod machine resize [--cpus N]"))

        let report = HVFMachineResources.report(
            HVFMachineResources.Inputs(
                config: HVFMachineConfig(cpus: 12, memoryMiB: 49152), phase: .running, running: true,
                runningSize: .init(cpus: 16, memoryMiB: 49152),
                disks: [.os: .init(imageBytes: 96 << 30, filesystemBytes: 96 << 30, allocatedBytes: 90 << 30)],
                record: .init(),
                host: .init(cpus: 18, memoryBytes: 128 << 30, volumeFreeBytes: 200 << 30, volumeTotalBytes: 1 << 40),
                capacity: nil))
        let lines = MachineCommands.resourceLines(report)
        XCTAssertEqual(lines.first, "machine:  running · 16 vCPU and 48 GiB")
        let cpus = try XCTUnwrap(lines.first { $0.hasPrefix("vCPUs") })
        XCTAssertTrue(cpus.contains("12 (waits)"), cpus)
        XCTAssertTrue(cpus.contains("1–18"), cpus)
        XCTAssertTrue(lines.contains { $0.hasPrefix("memory") && $0.contains("2–96 GiB") }, "\(lines)")
        XCTAssertTrue(
            lines.contains { $0.hasPrefix("cache disk") && $0.contains("unavailable: this machine has no cache disk") })
        XCTAssertTrue(lines.contains { $0.hasPrefix("cache budget") && $0.contains("off") && $0.contains("at once") })
        XCTAssertTrue(lines.contains { $0.contains("a restart applies what waits") }, "\(lines)")
    }

    func testANewDiskDefaultsTo64GiB() throws {
        XCTAssertEqual(MachineCommands.defaultDiskSize, "64g")
        XCTAssertEqual(try MachineCommands.diskBytes(MachineCommands.defaultDiskSize), 64 << 30)
        XCTAssertEqual(HVFInstallRequest().diskBytes, 64 << 30)
        XCTAssertTrue(MachineCommands.helpText.contains("--disk-size 64g"))
    }

    private func policy(_ args: [String], from original: HVFMachineCachePolicy = HVFMachineCachePolicy()) throws
        -> HVFMachineCachePolicy
    {
        let parsed = try parseArgs(
            args, boolFlags: [], valueFlags: MachineCommands.policyValueFlags, commandName: "machine cache policy")
        return try MachineCommands.applyPolicyFlags(parsed, to: original)
    }

    func testCachePolicyFlagsEditThePolicy() throws {
        XCTAssertEqual(try policy([]), HVFMachineCachePolicy(), "no flags, no change")
        XCTAssertEqual(try policy(["--mode", "off"]).mode, .off)
        XCTAssertEqual(try policy(["--mode=AUTO"], from: HVFMachineCachePolicy(mode: .off)).mode, .auto)
        XCTAssertEqual(try policy(["--default-scope", "none"]).defaultScope, "")
        XCTAssertEqual(try policy(["--default-scope", "proj-a"]).defaultScope, "proj-a")
        XCTAssertEqual(
            try policy(["--allow-scopes", "ci-*, main", "--default-scope", "main"]).allowedScopes, ["ci-*", "main"])
        XCTAssertEqual(try policy(["--tools", "go,npm"]).tools, ["gomod", "gobuild", "npm"])
        XCTAssertEqual(
            try policy(["--tools", "all"], from: HVFMachineCachePolicy(tools: ["npm"])).tools,
            HVFMachineCachePolicy.toolKinds)
        let toggled = try policy(["--go-trimpath", "off", "--pnpm-legacy-env", "false", "--register-buildx", "on"])
        XCTAssertFalse(toggled.goTrimpath)
        XCTAssertFalse(toggled.pnpmLegacyEnv)
        XCTAssertTrue(toggled.buildkit.registerBuildx)
        let extra = HVFMachineCachePolicy(extra: ["later": .bool(true)])
        XCTAssertEqual(
            try policy(["--mode", "off"], from: extra).extra, ["later": .bool(true)], "unknown keys survive")

        for (bad, message) in [
            (["--mode", "sometimes"], "--mode wants auto or off"),
            (["--default-scope", "Proj"], "--default-scope 'Proj' must match"),
            (["--allow-scopes", "a*b"], "--allow-scopes entry 'a*b'"),
            (["--allow-scopes", "ci-*"], "default scope 'default' is not in the allowed scopes"),
            (["--tools", "go,bogus-tool"], "unknown tool 'bogus-tool'"),
            (["--go-trimpath", "maybe"], "--go-trimpath wants on or off"),
        ] {
            XCTAssertThrowsError(try policy(bad), "\(bad)") { error in
                XCTAssertTrue(error is UsageError, "\(bad): \(error)")
                XCTAssertTrue("\(error)".contains(message), "\(message): \(error)")
                XCTAssertFalse("\(error)".contains("invalidArgument"), "no error-code prefix in a usage line: \(error)")
            }
        }
    }

    func testRunCacheFlagsReachTheRequestAndAreCheckedUpFront() throws {
        let parsed = try parseArgs(
            ["--runtime", "hvf", "--cache", "go", "--cache-scope", "proja", "golang:alpine", "go", "version"],
            boolFlags: [], valueFlags: ["--runtime", "--cache", "--cache-scope"], commandName: "run")
        let request = ContainerCommands.buildRunRequest(parsed, image: "golang:alpine")
        XCTAssertEqual(request.cache, "go")
        XCTAssertEqual(request.cacheScope, "proja")
        XCTAssertEqual(request.arguments, ["go", "version"])
        XCTAssertNoThrow(try ContainerCommands.validateCacheFlags(request))
        for (cache, scope, runtime) in [("bogus-tool", nil, "hvf"), (nil, "Bad", "hvf"), ("go", nil, "apple")]
            as [(String?, String?, String)]
        {
            let bad = ContainerRunRequest(image: "x", runtime: runtime, cache: cache, cacheScope: scope)
            XCTAssertThrowsError(try ContainerCommands.validateCacheFlags(bad)) { error in
                XCTAssertTrue(error is UsageError, "\(error)")
            }
        }
        let viaDefault = ContainerRunRequest(image: "x", cache: "go")
        XCTAssertNoThrow(try ContainerCommands.validateCacheFlags(viaDefault, defaultRuntime: "hvf"))
        XCTAssertThrowsError(try ContainerCommands.validateCacheFlags(viaDefault, defaultRuntime: "apple"))
        XCTAssertNoThrow(try ContainerCommands.validateCacheFlags(ContainerRunRequest(image: "x", cache: "off")))
    }

    func testDiskSizeOverflowIsAUsageError() throws {
        XCTAssertEqual(try MachineCommands.diskBytes("32g"), 32 << 30)
        XCTAssertEqual(try MachineCommands.diskBytes("40960M"), 40960 << 20)
        for bad in ["20000000000g", "18446744073709551615m", "0g", "-1g", "12", "g", "1.5g"] {
            XCTAssertThrowsError(try MachineCommands.diskBytes(bad), bad) { error in
                XCTAssertTrue(error is UsageError, "\(bad): \(error)")
            }
        }
    }

    func testLogsTailMustBeANonNegativeCount() throws {
        XCTAssertEqual(try MachineCommands.tailLines(try MachineCommands.parseLogs([])), 100)
        XCTAssertEqual(try MachineCommands.tailLines(try MachineCommands.parseLogs(["-n", "0"])), 0)
        XCTAssertEqual(try MachineCommands.tailLines(try MachineCommands.parseLogs(["--tail", "7"])), 7)
        for bad in [["-n", "-1"], ["--tail=-5"], ["-n", "lots"]] {
            XCTAssertThrowsError(try MachineCommands.tailLines(try MachineCommands.parseLogs(bad)), "\(bad)") { error in
                XCTAssertTrue(error is UsageError, "\(bad): \(error)")
            }
        }
    }

    func testDefaultLimitsFlag() throws {
        let rig = try policy(["--default-limits", "none"])
        XCTAssertEqual(rig.defaultLimits, HVFMachineCachePolicy.DefaultLimits.none)
        XCTAssertNil(rig.dockerSocket, "the limits leave the socket policy alone")
        XCTAssertEqual(try policy(["--default-limits", "JOB"], from: rig).defaultLimits, .job)
        XCTAssertEqual(
            try policy(["--share-l0", "on"], from: rig).defaultLimits, HVFMachineCachePolicy.DefaultLimits.none,
            "other flags keep it")
        XCTAssertNil(try policy(["--share-l0", "on"]).defaultLimits, "other flags leave it unset")
        for bad in ["unlimited", "off", "0"] {
            XCTAssertThrowsError(try policy(["--default-limits", bad]), bad) { error in
                XCTAssertTrue(error is UsageError, "\(bad): \(error)")
            }
        }
    }

    func testPrivilegedFlag() throws {
        let trusted = try policy(["--privileged", "trusted"])
        XCTAssertEqual(trusted.privilegedContainers, .trusted)
        XCTAssertNil(trusted.dockerSocket, "privileged containers leave the socket policy alone")
        XCTAssertNil(trusted.defaultLimits)
        XCTAssertEqual(try policy(["--privileged", "HOST"]).privilegedContainers, .host)
        // off is kept as a value, as --default-limits job is.
        let off = try policy(["--privileged", "off"], from: trusted)
        XCTAssertEqual(off.privilegedContainers, .off)
        XCTAssertEqual(off.effectivePrivilegedContainers, .off)
        XCTAssertEqual(
            try policy(["--share-l0", "on"], from: trusted).privilegedContainers, .trusted, "other flags keep it")
        XCTAssertNil(try policy(["--share-l0", "on"]).privilegedContainers, "other flags leave it unset")
        for bad in ["on", "true", "1", "any", "untrusted", ""] {
            XCTAssertThrowsError(try policy(["--privileged", bad]), bad) { error in
                XCTAssertTrue(error is UsageError, "\(bad): \(error)")
                XCTAssertTrue(
                    "\(error)".contains("--privileged wants off, host or trusted, got '\(bad)'"), "\(bad): \(error)")
            }
        }
    }

    func testPruneAnonymousVolumesFlag() throws {
        XCTAssertNil(HVFMachineCachePolicy().pruneAnonymousVolumesAfterSeconds, "off unless the owner turns it on")
        let on = try policy(["--prune-anonymous-volumes", "on"])
        XCTAssertEqual(on.pruneAnonymousVolumesAfterSeconds, 3600, "on is an hour")
        XCTAssertNil(on.privilegedContainers, "the removal leaves the other settings alone")
        XCTAssertEqual(try policy(["--prune-anonymous-volumes", "6h"]).pruneAnonymousVolumesAfterSeconds, 21600)
        XCTAssertEqual(try policy(["--prune-anonymous-volumes", "30m"]).pruneAnonymousVolumesAfterSeconds, 1800)
        XCTAssertEqual(try policy(["--prune-anonymous-volumes", "7d"]).pruneAnonymousVolumesAfterSeconds, 604_800)
        XCTAssertEqual(try policy(["--prune-anonymous-volumes", "900"]).pruneAnonymousVolumesAfterSeconds, 900)
        for off in ["off", "OFF", "0", "none"] {
            XCTAssertNil(
                try policy(["--prune-anonymous-volumes", off], from: on).pruneAnonymousVolumesAfterSeconds, off)
        }
        XCTAssertEqual(
            try policy(["--share-l0", "on"], from: on).pruneAnonymousVolumesAfterSeconds, 3600, "other flags keep it")
        XCTAssertNil(try policy(["--share-l0", "on"]).pruneAnonymousVolumesAfterSeconds, "other flags leave it unset")
        for bad in ["4m", "299", "366d", "soon", "1.5h", "-1h", ""] {
            XCTAssertThrowsError(try policy(["--prune-anonymous-volumes", bad]), bad) { error in
                XCTAssertTrue(error is UsageError, "\(bad): \(error)")
                XCTAssertTrue("\(error)".contains("--prune-anonymous-volumes"), "\(bad): \(error)")
            }
        }

        XCTAssertEqual(
            MachineCommands.pruneAnonymousVolumesLine(HVFMachineCachePolicy()),
            "anon volumes:    kept (not set) (an anonymous volume no container references stays until docker volume "
                + "prune, as on Docker)")
        XCTAssertEqual(
            MachineCommands.pruneAnonymousVolumesLine(on),
            "anon volumes:    removed after 1h unreferenced (an anonymous volume no container has referenced for 1h "
                + "is removed; named volumes never are)")
    }

    func testEphemeralServiceTmpfsFlag() throws {
        XCTAssertNil(HVFMachineCachePolicy().ephemeralServiceTmpfsBytes)
        let on = try policy(["--ephemeral-service-tmpfs", "on"])
        XCTAssertEqual(on.ephemeralServiceTmpfsBytes, 4 << 30)
        XCTAssertEqual(try policy(["--ephemeral-service-tmpfs", "8g"]).ephemeralServiceTmpfsBytes, 8 << 30)
        XCTAssertEqual(try policy(["--ephemeral-service-tmpfs", "512m"]).ephemeralServiceTmpfsBytes, 512 << 20)
        for off in ["off", "OFF", "0", "none"] {
            XCTAssertNil(try policy(["--ephemeral-service-tmpfs", off], from: on).ephemeralServiceTmpfsBytes, off)
        }
        XCTAssertEqual(
            try policy(["--share-l0", "on"], from: on).ephemeralServiceTmpfsBytes, 4 << 30, "other flags keep it")
        for bad in ["128m", "64g", "fast", ""] {
            XCTAssertThrowsError(try policy(["--ephemeral-service-tmpfs", bad]), bad) { error in
                XCTAssertTrue(error is UsageError, "\(bad): \(error)")
            }
        }
        XCTAssertTrue(MachineCommands.ephemeralServiceTmpfsLine(HVFMachineCachePolicy()).contains("off (not set)"))
        XCTAssertTrue(MachineCommands.ephemeralServiceTmpfsLine(on).contains("pool up to 4 GiB"))
    }

    func testSealedGoPolicyFlagsAndRecommendationsFormatting() throws {
        let digest1 = "sha256:" + String(repeating: "a", count: 64)
        let digest2 = "sha256:" + String(repeating: "b", count: 64)

        let added = try policy(["--sealed-go-add", "golang@\(digest1)"])
        XCTAssertEqual(added.sealedGo?.mode, .modules)
        XCTAssertEqual(added.sealedGo?.toolchains, ["docker.io/library/golang@\(digest1)"])

        // Adding a duplicate normalized reference is idempotent; adding a second appends cleanly.
        let addedTwo = try policy(
            ["--sealed-go-add", "docker.io/library/golang@\(digest1),golang@\(digest2)"], from: added)
        XCTAssertEqual(
            addedTwo.sealedGo?.toolchains,
            ["docker.io/library/golang@\(digest1)", "docker.io/library/golang@\(digest2)"])

        let stdOnly = try policy(["--sealed-go-mode", "std"], from: addedTwo)
        XCTAssertEqual(stdOnly.sealedGo?.mode, .std)
        XCTAssertTrue(MachineCommands.sealedGoLine(stdOnly).contains("std (2 pinned toolchains)"))

        // Removing both toolchains automatically disables sealedGo mode so validation passes.
        let removed = try policy(["--sealed-go-rm", "golang@\(digest1),golang@\(digest2)"], from: stdOnly)
        XCTAssertEqual(removed.sealedGo?.mode, .off)
        XCTAssertEqual(removed.sealedGo?.toolchains, [])

        for bad in ["golang:1.27.5", "not-a-digest", ""] {
            XCTAssertThrowsError(try policy(["--sealed-go-add", bad]), bad) { error in
                XCTAssertTrue(error is UsageError, "\(bad): \(error)")
            }
        }

        let report = HVFRecommendationsReport(
            generatedAt: "2026-12-17T00:00:00Z",
            score: 73,
            activeAccelerators: [
                .init(id: "sealed-go", title: "Sealed Go Build Store", status: "active", detail: "modules mode")
            ],
            recommendations: [
                .init(
                    id: "align-versions-postgres",
                    category: "toolchains",
                    impact: "medium",
                    title: "Standardize PostgreSQL builds on 16-alpine",
                    summary: "2 versions active.",
                    current: "2 versions (16-alpine, 17-alpine)",
                    recommended: "Align on postgres:16-alpine",
                    evidence: ["16-alpine (3)", "17-alpine (1)"],
                    command: nil,
                    affected: ["16-alpine", "17-alpine"])
            ],
            versionGroups: [
                .init(
                    ecosystem: "postgres",
                    dominantVersion: "16-alpine",
                    versions: [.init(version: "16-alpine", count: 3), .init(version: "17-alpine", count: 1)],
                    fragmented: true)
            ])
        let lines = CacheCommands.recommendationLines(report).joined(separator: "\n")
        XCTAssertTrue(lines.contains("ACCELERATION SCORE: 73/100"))
        XCTAssertTrue(lines.contains("CONSOLIDATE -> 16-alpine"))
        XCTAssertTrue(lines.contains("[MEDIUM/toolchains] Standardize PostgreSQL builds on 16-alpine"))
    }

    func testPrivilegedLineSaysWhatEachSettingMeans() {
        var policy = HVFMachineCachePolicy()
        XCTAssertEqual(
            MachineCommands.privilegedLine(policy),
            "privileged:      off (not set) (privileged containers are refused on every socket)")
        policy.privilegedContainers = .off
        XCTAssertEqual(
            MachineCommands.privilegedLine(policy),
            "privileged:      off (privileged containers are refused on every socket)")
        policy.privilegedContainers = .host
        XCTAssertEqual(
            MachineCommands.privilegedLine(policy),
            "privileged:      host (privileged containers (kind, docker-in-docker) may be created only on the "
                + "machine's own Docker socket; a privileged container is root on the machine's kernel, which "
                + "every job shares)")
        policy.privilegedContainers = .trusted
        XCTAssertEqual(
            MachineCommands.privilegedLine(policy),
            "privileged:      trusted (privileged containers (kind, docker-in-docker) may be created on the "
                + "machine's own Docker socket and by trusted jobs on theirs; a privileged container is root on "
                + "the machine's kernel, which every job shares)")
        for setting in HVFMachineCachePolicy.PrivilegedContainers.allCases {
            policy.privilegedContainers = setting
            XCTAssertFalse(MachineCommands.privilegedLine(policy).contains("\n"), "one line: \(setting)")
        }
    }

    func testCapacityLines() {
        var report = Micropod_V1_MachineCapacity.with {
            $0.cpus = 16
            $0.memoryBytes = 48 << 30
            $0.pidMax = 4_194_304
            $0.usage.cpuBusyCpus = 3.5
            $0.usage.tasks = 900
            $0.usage.memoryAvailableBytes = 40 << 30
            $0.usage.memoryUsedBytes = 8 << 30
            $0.containers.running = 12
            $0.containers.families = [
                .with {
                    $0.name = "gha-runner-1"
                    $0.running = 5
                    $0.total = 6
                },
                .with {
                    $0.running = 7
                    $0.total = 9
                },
                .with {
                    $0.name = "idle"
                    $0.total = 2
                },
            ]
            $0.pressure.available = true
            $0.pressure.memory.some.avg10 = 1.25
            $0.osDisk.totalBytes = 64 << 30
            $0.osDisk.freeBytes = 30 << 30
            $0.host.memoryPressure = "normal"
            $0.headroom.containers = 21
            $0.headroom.limitedBy = "cpu"
            $0.headroom.unitCpu = 0.5
            $0.headroom.unitMemoryBytes = 512 << 20
        }
        var text = MachineCommands.capacityLines(report).joined(separator: "\n")
        XCTAssertTrue(text.contains("machine:    16 CPUs, 48.0 GiB"), text)
        XCTAssertTrue(text.contains("3.5 of 16 busy"), text)
        XCTAssertTrue(text.contains("  gha-runner-1: 5 running of 6"), text)
        XCTAssertTrue(text.contains("  (host): 7 running of 9"), text)
        XCTAssertFalse(text.contains("idle:"), "a family with nothing running is not listed: \(text)")
        XCTAssertTrue(text.contains("memory 1.2/0.0") || text.contains("memory 1.3/0.0"), text)
        XCTAssertFalse(text.contains("cache "), "no cache disk, no cache figures: \(text)")
        XCTAssertTrue(text.contains("headroom:   21 more containers of 0.5 CPU, 0.5 GiB each (limited by cpu"), text)

        report.pressure.available = false
        report.cacheDisk = .with {
            $0.totalBytes = 32 << 30
            $0.freeBytes = 1 << 30
        }
        report.headroom.underPressure = true
        report.headroom.containers = 0
        report.headroom.reasons = ["the cache disk is nearly full"]
        text = MachineCommands.capacityLines(report).joined(separator: "\n")
        XCTAssertTrue(text.contains("the guest kernel reports none"), text)
        XCTAssertTrue(text.contains("cache 1.0 GiB free of 32.0 GiB"), text)
        XCTAssertTrue(text.contains("headroom:   0 — under pressure: the cache disk is nearly full"), text)
    }

    /// `machine top`: one sparkline character a bucket, a space where the
    /// engine had no sample; the table names what each container is.
    func testMachineTopRendersTheEngineSeries() {
        XCTAssertEqual(MachineTopCommand.sparkline([0, 1, 2, .nan, 4], ceiling: 4), "▁▃▅ █")
        XCTAssertEqual(MachineTopCommand.sparkline([3, 3]), "██", "scaled to the largest without a ceiling")
        XCTAssertEqual(MachineTopCommand.sparkline([0, 0]), "▁▁")
        XCTAssertEqual(MachineTopCommand.sparkline([9], ceiling: 2), "█", "held to the ceiling")
        let list = Micropod_V1_EngineContainerStatsList.with {
            $0.intervalSeconds = 5
            $0.containers = [
                .with {
                    $0.id = String(repeating: "a", count: 64)
                    $0.name = "burn"
                    $0.family = "run-1"
                    $0.state = "running"
                    $0.limits = .with {
                        $0.cpus = 2
                        $0.memoryBytes = 1 << 30
                    }
                    $0.latest = .with {
                        $0.cpuCores = 1.98
                        $0.memWorkingSetBytes = 500 << 20
                        $0.pids = 3
                    }
                    $0.series = .with {
                        $0.count = 3
                        $0.cpuCores = [.nan, 1, 2]
                    }
                },
                .with {
                    $0.id = String(repeating: "b", count: 64)
                    $0.name = "oomer"
                    $0.state = "exited"
                    $0.exitCode = 137
                    $0.oomKilled = true
                },
                .with {
                    $0.id = String(repeating: "c", count: 64)
                    $0.name = "thrasher"
                    $0.state = "running"
                    $0.pressureGuard = .with {
                        $0.state = "hot"
                        $0.hotSeconds = 24
                        $0.peakFullAvg10 = 91.5
                    }
                },
                .with {
                    $0.id = String(repeating: "d", count: 64)
                    $0.name = "calm"
                    $0.state = "running"
                    $0.pressureGuard = .with { $0.state = "cool" }
                },
            ]
            $0.machine = .with {
                $0.cpus = 6
                $0.memoryBytes = 8 << 30
                $0.latest = .with { $0.cpuCores = 2.05 }
                $0.pressureGuard = .with {
                    $0.action = "kill"
                    $0.fullAvg10 = 50
                    $0.seconds = 60
                    $0.watched = 2
                    $0.hot = 1
                    $0.runsTotal = 3
                    $0.easedTotal = 2
                }
            }
            $0.sampler = .with {
                $0.intervalSeconds = 5
                $0.lastPassMs = 0.4
                $0.passes = 12
            }
        }
        let text = MachineTopCommand.listLines(list).joined(separator: "\n")
        XCTAssertTrue(text.contains("machine: 6 CPUs, cpu 2.05"), text)
        XCTAssertTrue(text.contains("burn"), text)
        XCTAssertTrue(text.contains("run-1"), text)
        XCTAssertTrue(text.contains("1.98"), text)
        XCTAssertTrue(text.contains(" ▅█"), "the CPU sparkline against its 2-CPU limit: \(text)")
        XCTAssertTrue(text.contains("exited (oom)"), text)
        XCTAssertTrue(text.contains("running, hot 24 s"), "the memory-pressure rule's run: \(text)")
        XCTAssertFalse(text.contains("running, cool"), "cool says nothing: \(text)")
        XCTAssertTrue(
            text.contains("memory-pressure rule: kill at full avg10 50% for 60 s; 2 watched, 1 hot; 0 killed"), text)
        XCTAssertTrue(text.contains("sampler: every 5 s; last pass 0.40 ms"), text)
        let killed = MachineTopCommand.containerLines(
            .with {
                $0.name = "gosec"
                $0.state = "exited"
                $0.exitCode = 137
                $0.oomKilled = true
                $0.latest = .with {
                    $0.memPressureFullAvg10 = 90
                    $0.memEventsMax = 1200
                }
                $0.pressureGuard = .with {
                    $0.state = "killed"
                    $0.hotSinceUnixMs = 1_796_037_000_000
                    $0.hotSeconds = 60
                    $0.peakFullAvg10 = 93.4
                    $0.reason = "killed: sustained memory pressure at its 8 GiB limit (…)"
                }
            }
        ).joined(separator: "\n")
        XCTAssertTrue(killed.contains("full 90.0%; events since the sample before: max 1200, oom -"), killed)
        XCTAssertTrue(
            killed.contains(
                "pressure:   killed, hot 60 s (peak full avg10 93.4%); killed: sustained memory pressure at its 8 GiB limit"
            ),
            killed)
        XCTAssertTrue(MachineCommands.handles(["top"]))
    }

    func testDockerSocketFlag() throws {
        let rig = try policy(["--docker-socket", "any", "--default-trust", "untrusted"])
        XCTAssertEqual(rig.dockerSocket, .any)
        XCTAssertEqual(rig.defaultTrust, .untrusted, "the socket policy leaves cache trust alone")
        XCTAssertEqual(try policy(["--docker-socket", "TRUSTED"], from: rig).dockerSocket, .trusted)
        XCTAssertEqual(try policy(["--share-l0", "on"], from: rig).dockerSocket, .any, "other flags keep it")
        XCTAssertNil(try policy(["--share-l0", "on"]).dockerSocket, "other flags leave it unset")
        for bad in ["untrusted", "everyone", "on"] {
            XCTAssertThrowsError(try policy(["--docker-socket", bad]), bad) { error in
                XCTAssertTrue(error is UsageError, "\(bad): \(error)")
            }
        }
    }

    func testImageNamesFlag() throws {
        let rig = try policy(["--image-names", "family", "--docker-socket", "any"])
        XCTAssertEqual(rig.imageNames, .family)
        XCTAssertEqual(rig.dockerSocket, .any, "the names leave the socket policy alone")
        XCTAssertEqual(try policy(["--image-names", "SHARED"], from: rig).imageNames, .shared, "shared is kept as set")
        XCTAssertEqual(try policy(["--share-l0", "on"], from: rig).imageNames, .family, "other flags keep it")
        XCTAssertNil(try policy(["--share-l0", "on"]).imageNames, "other flags leave it unset")
        for bad in ["own", "on", "true", "families", ""] {
            XCTAssertThrowsError(try policy(["--image-names", bad]), bad) { error in
                XCTAssertTrue(error is UsageError, "\(bad): \(error)")
                XCTAssertTrue(
                    "\(error)".contains("--image-names wants shared or family, got '\(bad)'"), "\(bad): \(error)")
            }
        }
    }

    /// Turning image names back to shared says what it exposes; turning them
    /// to family says what it leaves as it was; anything else says nothing.
    func testImageNamesChangesSayWhatTheyExpose() {
        let shared = HVFMachineCachePolicy()
        let family = HVFMachineCachePolicy(imageNames: .family)
        let loosened = HVFMachineCachePolicy.changeNotices(from: family, to: shared)
        XCTAssertEqual(loosened.warnings, [HVFMachineCachePolicy.imageNamesSharedExposure])
        XCTAssertTrue(loosened.warnings[0].contains("a job put there"), loosened.warnings[0])
        XCTAssertEqual(loosened.notes.count, 1)
        let tightened = HVFMachineCachePolicy.changeNotices(from: shared, to: family)
        XCTAssertEqual(tightened.warnings, [])
        XCTAssertTrue(tightened.notes.first?.contains("the machine's own tags stay as they are") == true)
        var other = shared
        other.sharedL0 = true
        for (from, to) in [(family, family), (shared, other)] {
            let none = HVFMachineCachePolicy.changeNotices(from: from, to: to)
            XCTAssertEqual(none.warnings, [])
            XCTAssertEqual(none.notes, [])
        }

        XCTAssertEqual(
            MachineCommands.imageNamesLine(shared),
            "image names:     shared (not set) (one set of names: a job's tag, build, load or pull writes the names "
                + "every job and this Mac's owner run by)")
        XCTAssertEqual(
            MachineCommands.imageNamesLine(family),
            "image names:     family (a job family's tag, build, load and pull write names of its own, never the "
                + "machine's)")
    }

    func testDefaultTrustAndProxyUntrustedFlags() throws {
        let rig = try policy(["--default-trust", "untrusted", "--proxy-untrusted", "on"])
        XCTAssertEqual(rig.defaultTrust, .untrusted)
        XCTAssertTrue(rig.proxyUntrusted)
        let developer = try policy(["--default-trust", "TRUSTED", "--proxy-untrusted", "off"], from: rig)
        XCTAssertEqual(developer.defaultTrust, .trusted, "an explicit trusted is recorded")
        XCTAssertFalse(developer.proxyUntrusted)
        XCTAssertNil(try policy(["--share-l0", "on"]).defaultTrust, "other flags leave it unset")
        for bad in [["--default-trust", "semi"], ["--proxy-untrusted", "maybe"]] {
            XCTAssertThrowsError(try policy(bad), "\(bad)") { error in
                XCTAssertTrue(error is UsageError, "\(bad): \(error)")
            }
        }
    }

    func testCacheCommandRoutingAndFleetPolicyFlags() throws {
        XCTAssertEqual(CacheCommands.route(["cache", "status"])?.args, ["status"])
        XCTAssertEqual(
            CacheCommands.route(["--json", "cache", "ls", "--scope", "proj"])?.args, ["ls", "--scope", "proj"])
        XCTAssertEqual(CacheCommands.route(["--json", "cache", "ls"])?.json, true)
        XCTAssertEqual(CacheCommands.route(["cache", "prune", "--dry-run", "--json"])?.json, true)
        XCTAssertNil(CacheCommands.route(["machine", "cache", "policy"]))

        XCTAssertEqual(try CacheCommands.parseDurationSeconds("14d"), 14 * 86400)
        XCTAssertEqual(try CacheCommands.parseDurationSeconds("6h"), 6 * 3600)
        XCTAssertEqual(try CacheCommands.parseDurationSeconds("30m"), 1800)
        XCTAssertEqual(try MachineCommands.parseCacheSizeBytes("20g", flag: "--max-bytes"), 20 << 30)
        XCTAssertEqual(try MachineCommands.parseCacheSizeBytes("512mib", flag: "--max-bytes"), 512 << 20)

        let fleet = try policy([
            "--share-l0", "on",
            "--go-proxy", "http://10.43.0.1:5555/go,direct",
            "--npm-registry", "http://10.43.0.1:5555/npm",
            "--max-bytes", "20g",
            "--min-free-bytes", "4g",
            "--max-age-days", "14",
        ])
        XCTAssertTrue(fleet.sharedL0)
        XCTAssertEqual(fleet.goProxy, "http://10.43.0.1:5555/go,direct")
        XCTAssertEqual(fleet.npmRegistry, "http://10.43.0.1:5555/npm")
        XCTAssertEqual(fleet.maxBytes, 20 << 30)
        XCTAssertEqual(fleet.minFreeBytes, 4 << 30)
        XCTAssertEqual(fleet.maxAgeDays, 14)

        let cleared = try policy(
            [
                "--share-l0", "off", "--go-proxy", "off", "--npm-registry", "none", "--max-bytes", "off",
                "--max-age-days", "off",
            ],
            from: fleet)
        XCTAssertFalse(cleared.sharedL0)
        XCTAssertNil(cleared.goProxy)
        XCTAssertNil(cleared.npmRegistry)
        XCTAssertNil(cleared.maxBytes)
        XCTAssertNil(cleared.maxAgeDays)

        for bad in [
            ["--go-proxy", "ftp://bad"],
            ["--npm-registry", "not-a-url"],
            ["--max-bytes", "0g"],
            ["--max-age-days", "-1"],
        ] {
            XCTAssertThrowsError(try policy(bad), "\(bad)") { error in
                XCTAssertTrue(error is UsageError, "\(bad): \(error)")
            }
        }
    }

    /// The guest reports the crash fence's state next to the janitor's: dirty
    /// units, the units recovery discarded or kept, and prunes that left
    /// dirty units alone. Older guests omit those keys.
    func testCacheInventoryDecodesTheCrashFenceState() throws {
        let inventory = Data(
            """
            {"root":"/var/lib/micropod/caches","mountPoint":"/micropod/cache","mountL0Point":"/micropod/cache-l0",
             "policyDigest":"d","scopes":{"default":["gomod","npm"]},
             "units":[
              {"scope":"default","kind":"gomod","unit":"gomod","layer":"L0","path":"scopes/default/gomod","bytes":4096,
               "logicalBytes":10,"files":1,"lastUsedUnix":1,"inUse":false,"dirty":true},
              {"scope":"default","kind":"npm","unit":"npm","layer":"L0","path":"scopes/default/npm","bytes":0,
               "logicalBytes":0,"files":0,"lastUsedUnix":1,"inUse":true,"dirty":true}],
             "totals":{"totalBytes":4096,"logicalBytes":10,"totalFiles":1,"scopeCount":1,"unitCount":2,"inUseCount":1,
               "dirtyCount":2,"l0Bytes":4096,"l1Bytes":0},
             "discardedAtStart":["q5/gomod","q5/pnpm"],"keptAtStart":["default/npm"]}
            """.utf8)
        let decoded = try JSONDecoder().decode(HVFCacheInspection.self, from: inventory)
        XCTAssertEqual(decoded.totals?.dirtyCount, 2)
        XCTAssertEqual(decoded.units?.map(CacheCommands.unitState), ["dirty", "in-use,dirty"])
        XCTAssertEqual(
            CacheCommands.recoveryLine(decoded),
            "discarded after an unclean stop: q5/gomod, q5/pnpm; kept after a clean stop: default/npm")

        let older = Data(
            """
            {"root":"/r","mountPoint":"/micropod/cache","policyDigest":"d","scopes":{},
             "units":[{"scope":"s","kind":"uv","unit":"uv","layer":"L0","path":"scopes/s/uv","bytes":0,"logicalBytes":0,
               "files":0,"lastUsedUnix":0,"inUse":false}]}
            """.utf8)
        let old = try JSONDecoder().decode(HVFCacheInspection.self, from: older)
        XCTAssertNil(old.units?.first?.dirty)
        XCTAssertEqual(old.units?.map(CacheCommands.unitState), ["idle"])
        XCTAssertNil(CacheCommands.recoveryLine(old))

        let prune = try JSONDecoder().decode(
            HVFCachePruneResult.self,
            from: Data(
                """
                {"dryRun":false,"reason":"cli-prune","freedBytes":0,"freedFiles":0,"evictedUnits":0,"skippedInUse":0,
                 "skippedDirty":1,"beforeBytes":1,"afterBytes":1,
                 "actions":[{"scope":"default","unit":"gomod","action":"skipped-dirty","bytes":1}]}
                """.utf8))
        XCTAssertEqual(prune.skippedDirty, 1)
        XCTAssertEqual(prune.actions.first?.action, "skipped-dirty")
    }

    /// A cache disk that did not mount turns shared caches off for the boot;
    /// `cache status`, `cache ls` and `cache explain` say so instead of showing
    /// an empty inventory or a raw reason. The guest reports the disk as one
    /// object (guest init's outcome plus what its mountinfo shows); an engine
    /// that sent guest init's word alone still decodes.
    func testCacheInventoryShowsSharedCachesOffWithoutTheCacheDisk() throws {
        func inventory(_ cacheDisk: String, unavailable: String? = nil) throws -> HVFCacheInspection {
            let off = unavailable.map { #","unavailable":"\#($0)""# } ?? ""
            let json =
                #"{"root":"/var/lib/micropod/caches","mountPoint":"/micropod/cache","policyDigest":"d","#
                + #""scopes":{},"units":[],"cacheDisk":\#(cacheDisk)\#(off)}"#
            return try JSONDecoder().decode(HVFCacheInspection.self, from: Data(json.utf8))
        }
        let why = "guest init found the cache disk missing or unmountable"
        let offLine = "UNAVAILABLE — shared caches are off this boot, every container runs uncached: \(why)"

        let off = try inventory(#"{"state":"unavailable","device":"/dev/vdb","mounted":false}"#, unavailable: why)
        XCTAssertEqual(off.cacheDisk, HVFCacheDiskState(state: "unavailable", device: "/dev/vdb", mounted: false))
        XCTAssertEqual(off.sharedCachesOffReason, why)
        XCTAssertEqual(CacheCommands.cacheDiskLine(off), offLine)
        let legacyOff = try inventory(#""unavailable""#, unavailable: why)
        XCTAssertEqual(legacyOff.cacheDisk, HVFCacheDiskState(state: "unavailable", mounted: false))
        XCTAssertEqual(CacheCommands.cacheDiskLine(legacyOff), offLine)

        let mounted = try inventory(
            #"{"state":"mounted","device":"/dev/vdb","mounted":true,"sizeBytes":10737418240,"freeBytes":5368709120}"#)
        XCTAssertNil(mounted.sharedCachesOffReason)
        XCTAssertEqual(
            CacheCommands.cacheDiskLine(mounted), "mounted (caches.ext4 on /dev/vdb, 5.0 GiB free of 10.0 GiB)")
        XCTAssertEqual(CacheCommands.cacheDiskLine(try inventory(#""mounted""#)), "mounted (caches.ext4)")

        // Attached, yet mountinfo does not show it: never presented as mounted.
        let unmounted = try inventory(#"{"state":"none","device":"/dev/vdb","mounted":false}"#)
        XCTAssertTrue(CacheCommands.cacheDiskLine(unmounted)?.hasPrefix("NOT MOUNTED — /dev/vdb") ?? false)
        let unknown = try inventory(
            #"{"state":"mounted","device":"/dev/vdb","mounted":false,"mountInfoError":"permission denied"}"#)
        XCTAssertEqual(
            CacheCommands.cacheDiskLine(unknown), "unknown — the guest cannot read its mountinfo: permission denied")

        let none = try inventory(#"{"state":"none","mounted":false}"#)
        XCTAssertEqual(CacheCommands.cacheDiskLine(none), "none (the stores live on the OS disk)")
        let older = try JSONDecoder().decode(
            HVFCacheInspection.self,
            from: Data(#"{"root":"/r","mountPoint":"/micropod/cache","policyDigest":"d","scopes":{}}"#.utf8))
        XCTAssertNil(older.cacheDisk)
        XCTAssertNil(CacheCommands.cacheDiskLine(older))

        let hint = CacheCommands.skipHint("cache-disk-unavailable")
        XCTAssertNotEqual(hint, "cache-disk-unavailable")
        XCTAssertTrue(hint.contains("caches.ext4"), hint)
    }

    /// `cache status` shows the sealed Go build store: its mode and budget,
    /// then one line per toolchain key with its current generations.
    func testCacheStatusShowsTheSealedGoStore() throws {
        let json = #"""
            {"root":"/r","mountPoint":"/micropod/cache","policyDigest":"d","scopes":{},
             "sealed":{"mode":"modules","maxBytes":8589934592,"usedBytes":441450496,"heldBytes":0,"queueDepth":1,
              "overlay":{"metacopy":"Y","index":"Y"},
              "keys":[{"key":"9bbd1b0ecc87070a73e69b6f23f2857b","pinned":true,"goVersion":"go1.27.4",
               "series":{"std":{"current":"gen-000003","files":6722,"bytes":345320000,"held":["gen-000002"]},
                         "mod":{"current":"gen-000001","files":1236,"bytes":74994086}},
               "batches":[{"id":"a","kind":"std","config":"cgo1","status":"published"},
                          {"id":"b","kind":"modules","config":"cgo1","status":"failed","reason":"no-package-selected"}]}]}}
            """#
        let inspection = try JSONDecoder().decode(HVFCacheInspection.self, from: Data(json.utf8))
        let lines = CacheCommands.sealedLines(inspection.sealed)
        XCTAssertEqual(lines.count, 2)
        XCTAssertTrue(lines[0].hasPrefix("modules, "), lines[0])
        XCTAssertTrue(lines[0].contains("queue 1"), lines[0])
        XCTAssertTrue(lines[0].contains("overlay metacopy=Y"), lines[0])
        XCTAssertTrue(lines[1].hasPrefix("9bbd1b0ecc87; go1.27.4; std gen-000003 (6722 files"), lines[1])
        XCTAssertTrue(lines[1].contains("+ held gen-000002"), lines[1])
        XCTAssertTrue(lines[1].contains("mod gen-000001 (1236 files"), lines[1])
        XCTAssertTrue(lines[1].hasSuffix("2 batch(es): 1 published, 1 failed"), lines[1])
        let older = try JSONDecoder().decode(
            HVFCacheInspection.self,
            from: Data(#"{"root":"/r","mountPoint":"/micropod/cache","policyDigest":"d","scopes":{}}"#.utf8))
        XCTAssertEqual(CacheCommands.sealedLines(older.sealed), [])
    }
}
