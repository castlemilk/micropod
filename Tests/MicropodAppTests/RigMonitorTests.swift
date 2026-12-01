import Foundation
import MicropodCore
import MicropodRuntime
import Observation
import SwiftProtobuf
import XCTest

@testable import MicropodApp

// The rig panel's model mapping against what the live routes answered on a
// rig (Fixtures/Rig: GET /containers/json, /version, /micropod/caches,
// /micropod/metrics, /system/df, two /containers/{id}/stats samples, the
// machine's state.json, and the API's GetMachineStatus, GetMachineCapacity
// and GetHVFUpdateStatus as JSON), scrubbed of home paths, host and project
// names.

enum RigFixture {
    static func data(_ name: String) throws -> Data {
        let url = try XCTUnwrap(
            Bundle.module.url(forResource: name, withExtension: "json", subdirectory: "Fixtures/Rig"),
            "missing fixture \(name).json")
        return try Data(contentsOf: url)
    }

    static func proto<M: SwiftProtobuf.Message>(_ type: M.Type, _ name: String) throws -> M {
        var options = JSONDecodingOptions()
        options.ignoreUnknownFields = true
        return try M(jsonUTF8Data: try data(name), options: options)
    }

    static func containers() throws -> [RigContainer] {
        try JSONDecoder().decode([RigContainer].self, from: data("containers"))
    }
    static func capacity() throws -> Micropod_V1_MachineCapacity {
        try proto(Micropod_V1_MachineCapacity.self, "api_capacity")
    }
    static func machineStatus() throws -> Micropod_V1_HVFMachineStatus {
        try proto(Micropod_V1_HVFMachineStatus.self, "api_machine_status")
    }
    static func updateStatus() throws -> Micropod_V1_HVFUpdateStatus {
        try proto(Micropod_V1_HVFUpdateStatus.self, "api_update_status")
    }
    static func caches() throws -> RigCacheReport { try RigCacheReport.decode(data("caches")) }
    /// GET /micropod/stats/containers?since=10m&step=15s with the list's
    /// fields, decoded as the reader decodes it.
    static func engineStats() throws -> Micropod_V1_EngineContainerStatsList {
        try HVFMachineClient.decodeEngineStats(data("stats_containers"))
    }
    static func resources() throws -> RigResourceSnapshot {
        RigResourceMerge.merge(previous: nil, answer: try engineStats(), legacy: false)
    }
    /// The fixture's latest sample time.
    static let statsSampledAt = Date(timeIntervalSince1970: 1_796_038_700.001)
    static func metrics() throws -> RigEngineMetrics { try RigEngineMetrics.decode(data("metrics")) }
    static func version() throws -> RigEngineVersion {
        try JSONDecoder().decode(RigEngineVersion.self, from: data("version"))
    }
    static func diskUsage() throws -> RigDiskUsage {
        try JSONDecoder().decode(RigDiskUsage.self, from: data("system_df"))
    }
    static func state() throws -> HVFMachineState {
        let decoder = JSONDecoder()
        decoder.dateDecodingStrategy = .iso8601
        return try decoder.decode(HVFMachineState.self, from: data("state"))
    }
    static func record() throws -> RigMachineRecord { RigMachineRecord(state: try state(), lastIncident: nil) }
}

final class RigModelMappingTests: XCTestCase {
    // MARK: Role

    func testRigMonitorRoleWinsFromEitherSourceAndCannotBeUndone() {
        XCTAssertEqual(AppRole.resolve(info: nil, environment: [:]), .desktop)
        XCTAssertEqual(AppRole.resolve(info: ["MicropodAppRole": "rig-monitor"], environment: [:]), .rigMonitor)
        XCTAssertEqual(AppRole.resolve(info: nil, environment: ["MICROPOD_APP_ROLE": "rig-monitor"]), .rigMonitor)
        XCTAssertEqual(
            AppRole.resolve(info: ["MicropodAppRole": "rig-monitor"], environment: ["MICROPOD_APP_ROLE": "desktop"]),
            .rigMonitor, "the environment cannot turn a rig build back into one that relinks the CLI")
        XCTAssertEqual(AppRole.resolve(info: ["MicropodAppRole": "something"], environment: [:]), .desktop)
        XCTAssertFalse(AppRole.rigMonitor.managesDesktop)
    }

    // MARK: Containers

    func testLiveListingDecodesLabelsWithoutPaths() throws {
        let containers = try RigFixture.containers()
        XCTAssertEqual(containers.count, 2)
        let attempt = try XCTUnwrap(containers.first { $0.name == "cf-attempt-gha3f8dd7a4f" })
        XCTAssertTrue(attempt.isRunning)
        XCTAssertEqual(attempt.kind, "attempt")
        XCTAssertEqual(attempt.trustLabel, "untrusted")
        XCTAssertEqual(attempt.cacheScope, "cf-web-02d5540b2b74")
        XCTAssertEqual(attempt.owner, "acme_web", "the pool's last path component, never its path")
        XCTAssertEqual(attempt.shortImage, "cuttlefish/gha-job:0.1.15")
        XCTAssertEqual(RigFormat.shortImage("docker.io/library/golang:1"), "golang:1")
        XCTAssertEqual(RigFormat.shortImage("node:22@sha256:abc"), "node:22")
        XCTAssertEqual(
            RigContainer(id: "x", name: "x", state: "exited", status: "Exited (137) 3 minutes ago").exitCode, 137)
    }

    /// `io.micropod.source.url` and `.title`: an https page and its name,
    /// from any creator; nothing else is linked.
    func testSourceLinkLabelsLinkOnlyHTTPS() throws {
        let url = "https://github.com/acme/api/actions/runs/123/job/456"
        let link = try XCTUnwrap(
            RigSourceLink(labels: [
                RigSourceLink.urlLabel: " \(url) ", RigSourceLink.titleLabel: "  api · test (ubuntu)\n#123 ",
            ]))
        XCTAssertEqual(link.url.absoluteString, url)
        XCTAssertEqual(link.title, "api · test (ubuntu) #123", "trimmed, control characters as spaces")
        XCTAssertEqual(link.label, "api · test (ubuntu) #123")
        XCTAssertEqual(
            RigSourceLink(labels: [RigSourceLink.urlLabel: url])?.label, "github.com/acme/api/actions/runs/123/job/456",
            "no title: host and path")
        XCTAssertEqual(RigSourceLink(labels: [RigSourceLink.urlLabel: "https://ci.example"])?.label, "ci.example")
        for refused in [
            "http://github.com/acme/api", "javascript:alert(1)", "file:///etc/passwd", "https://", "github.com/acme",
            "https://user:token@github.com/acme", "", "https://example.com/" + String(repeating: "a", count: 2048),
        ] {
            XCTAssertNil(RigSourceLink(labels: [RigSourceLink.urlLabel: refused]), refused)
        }
        XCTAssertNil(RigSourceLink(labels: [RigSourceLink.titleLabel: "a name alone"]))
        let long = try XCTUnwrap(
            RigSourceLink(labels: [
                RigSourceLink.urlLabel: url, RigSourceLink.titleLabel: String(repeating: "x", count: 500),
            ]))
        XCTAssertEqual(long.title?.count, RigSourceLink.maxTitle)
        // The rig's own rows read it from the engine's labels.
        let row = RigResourceRow.make(
            .with {
                $0.id = "c1"
                $0.name = "cf-attempt-1"
                $0.labels = [RigSourceLink.urlLabel: url, "cuttle.kind": "attempt"]
            }, machineCPUs: nil, machineMemory: nil)
        XCTAssertEqual(row.sourceLink?.url.absoluteString, url)
    }

    func testContainersGroupByJobFamilyWithTheEngineCounts() throws {
        var containers = try RigFixture.containers()
        let capacity = try RigFixture.capacity()
        // A service the job started through its socket, labelled with its family.
        containers.append(
            RigContainer(
                id: "c1", name: "postgres-for-job", image: "docker.io/library/postgres:17", created: 1_796_003_500,
                labels: ["io.micropod.family": "cf-attempt-gha06c972a58"]))
        containers.append(
            RigContainer(
                id: "r1", name: "gha-runner-acme-web-1", image: "registry.example/cuttlefish/runner:2",
                labels: ["cuttle.kind": "runner", "cuttle.owner": "rig.local:~/.cuttlefish/gha-runner-pool/acme_web"]))
        containers.append(RigContainer(id: "n1", name: "loose", image: "alpine"))
        containers.append(RigContainer(id: "e1", name: "done", state: "exited", status: "Exited (1) 1 minute ago"))
        let now = Date(timeIntervalSince1970: 1_796_004_000)
        let usage = [
            "c1": RigContainerUsage(cores: 0.5, memoryBytes: 100, sampledAt: now),
            "999b533e2ce56a6816e1a9c94c90aaf2e4f8142344cdb09339c1816b94cc924b": RigContainerUsage(
                cores: 1.25, memoryBytes: 2_000, sampledAt: now),
        ]
        let groups = RigContainerGrouping.groups(
            containers, capacity: capacity, usage: usage, defaultTrust: "untrusted", now: now)
        XCTAssertEqual(groups.map(\.title).first, "cf-attempt-gha06c972a58", "two running, the most CPU")
        let job = try XCTUnwrap(groups.first)
        XCTAssertEqual(job.rows.map(\.name), ["cf-attempt-gha06c972a58", "postgres-for-job"])
        XCTAssertEqual(job.familyRunning, 1, "the engine's own count rides along")
        XCTAssertEqual(job.requestedMemoryBytes, 17_179_869_184)
        XCTAssertEqual(try XCTUnwrap(job.cores), 1.75, accuracy: 1e-9)
        XCTAssertEqual(job.memoryBytes, 2_100)
        XCTAssertEqual(job.rows[1].trust, "untrusted")
        XCTAssertFalse(job.rows[1].trustFromLabel, "no label: the policy default")
        XCTAssertTrue(groups.contains { $0.title == "acme_web · runner" })
        XCTAssertTrue(groups.contains { $0.title == "Not attributed" })
        XCTAssertFalse(groups.flatMap(\.rows).contains { $0.name == "done" }, "running only by default")
        let all = RigContainerGrouping.groups(
            containers, capacity: capacity, usage: [:], defaultTrust: nil, now: now, includeStopped: true)
        XCTAssertEqual(all.flatMap(\.rows).first { $0.name == "done" }?.exitCode, 1)
    }

    func testCountsAgainstTheMachineLimits() throws {
        var containers = try RigFixture.containers()
        containers.append(RigContainer(id: "e1", name: "done", state: "exited", status: "Exited (2) now"))
        containers.append(RigContainer(id: "e2", name: "ok", state: "exited", status: "Exited (0) now"))
        let counts = RigContainerGrouping.counts(containers, capacity: try RigFixture.capacity())
        XCTAssertEqual(counts.running, 2)
        XCTAssertEqual(counts.exited, 2)
        XCTAssertEqual(counts.exitedNonZero, 1)
        XCTAssertEqual(counts.maxContainers, 1024)
        XCTAssertEqual(counts.familyMax, 256)
        XCTAssertEqual(counts.headroom, 57)
        XCTAssertEqual(counts.limitedBy, "cpu")
        XCTAssertEqual(counts.summary, "2 running · 2 exited (1 failed)")
        XCTAssertEqual(counts.limits, "limit 1024 · 256 per job socket · room for 57 more (by cpu)")
    }

    func testStatsPairsGiveCoresAndTheWorkingSet() throws {
        let first = try RigStatsSample.decode(RigFixture.data("stats_a"))
        let second = try RigStatsSample.decode(RigFixture.data("stats_b"))
        XCTAssertEqual(first.onlineCPUs, 16)
        XCTAssertEqual(first.workingSetBytes, 997_289_984 - 942_321_664)
        XCTAssertEqual(try XCTUnwrap(RigStatsSample.cores(previous: first, current: second)), 0, accuracy: 1e-9)
        XCTAssertNil(RigStatsSample.cores(previous: first, current: first), "one sample spans no time")
        var busy = second
        busy.cpuTotal = first.cpuTotal + 2_000_000_000  // 2 CPU-seconds over the 2.04 s between them
        XCTAssertEqual(try XCTUnwrap(RigStatsSample.cores(previous: first, current: busy)), 0.98, accuracy: 0.01)
    }

    // MARK: Machine

    func testMachineFactsFromTheLiveRoutes() throws {
        let now = Date(timeIntervalSince1970: 1_796_004_000)
        let facts = RigMachineFacts.make(
            status: try RigFixture.machineStatus(), record: try RigFixture.record(),
            update: try RigFixture.updateStatus(), version: try RigFixture.version(),
            capacity: try RigFixture.capacity(), now: now)
        func fact(_ label: String) throws -> RigFact { try XCTUnwrap(facts.first { $0.label == label }, label) }
        XCTAssertEqual(try fact("Payload").value, "master · 13852615")
        XCTAssertEqual(try fact("Engine").value, "138526152373 · matches payload")
        XCTAssertEqual(try fact("Docker API").value, "1.44–1.47")
        XCTAssertEqual(try fact("Engine").tone, .normal)
        let uptime = try fact("Uptime").value
        XCTAssertTrue(uptime.hasPrefix("2 h 16 m"), uptime)
        XCTAssertEqual(try fact("Restarts").value, "0 VMM restarts · 0 by the watchdog")
        XCTAssertTrue(try fact("Watchdog").value.hasPrefix("report · guest ok since"))
        XCTAssertEqual(try fact("Watchdog").tone, .good)
        XCTAssertEqual(try fact("Host reach").value, "refused")
        XCTAssertEqual(try fact("Host reach").tone, .good)
        XCTAssertEqual(try fact("Last decision").value, "none recorded")
        XCTAssertTrue(try fact("Compute").value.hasPrefix("16 vCPU · "))
        XCTAssertTrue(try fact("Cache disk").value.contains("free of"))
        XCTAssertEqual(try fact("Autostart").value, "on · loaded")

        // An engine that is not the payload's, a hung guest, a watchdog restart.
        var state = try RigFixture.state()
        state.health = "hung"
        state.restartCount = 2
        state.watchdogRestarts = 1
        let incident = RigWatchdogIncident.last(
            in: Data(
                """
                {"at":"2026-11-30T01:00:00Z","event":"report","mode":"report","seconds":30}
                {"at":"2026-11-30T01:05:00Z","event":"restart","mode":"restart","seconds":60,"evidence":"hang-x"}
                not json

                """.utf8))
        let worse = RigMachineFacts.make(
            status: try RigFixture.machineStatus(), record: RigMachineRecord(state: state, lastIncident: incident),
            update: nil, version: RigEngineVersion(gitCommit: "aaaaaaaaaaaaaaaa", apiVersion: "1.47"),
            capacity: nil, now: now)
        XCTAssertEqual(worse.first { $0.label == "Engine" }?.tone, .warning)
        XCTAssertEqual(worse.first { $0.label == "Watchdog" }?.tone, .danger)
        XCTAssertEqual(worse.first { $0.label == "Restarts" }?.value, "2 VMM restarts · 1 by the watchdog")
        XCTAssertTrue(worse.first { $0.label == "Last decision" }?.value.hasPrefix("restart ") == true)
        XCTAssertEqual(worse.first { $0.label == "Last decision" }?.detail, "hang-x")
    }

    func testIndicatorFollowsTheMachineWatchdogEngineAndLoad() throws {
        let capacity = try RigFixture.capacity()
        func indicator(
            _ phase: MachineModel.Phase, health: String? = "ok", failures: Int = 0, running: Int = 2,
            capacity: Micropod_V1_MachineCapacity? = nil
        ) -> RigIndicator {
            RigHealth.derive(
                phase: phase, watchdogHealth: health, engineFailures: failures, engineError: nil, running: running,
                capacity: capacity
            ).indicator
        }
        XCTAssertEqual(indicator(.running, capacity: capacity), .running)
        XCTAssertEqual(indicator(.running, running: 0, capacity: capacity), .idle)
        XCTAssertEqual(indicator(.running, health: "hung"), .unhealthy)
        XCTAssertEqual(indicator(.running, failures: 1), .running, "one miss under load is not an outage")
        XCTAssertEqual(indicator(.running, failures: 2), .unhealthy)
        XCTAssertEqual(indicator(.failed), .unhealthy)
        XCTAssertEqual(indicator(.notReady), .unhealthy)
        XCTAssertEqual(indicator(.unavailable), .unhealthy)
        XCTAssertEqual(indicator(.stopped), .stopped)
        XCTAssertEqual(indicator(.starting), .busy)
        var pressed = capacity
        pressed.headroom.underPressure = true
        pressed.headroom.reasons = ["memory"]
        XCTAssertEqual(indicator(.running, capacity: pressed), .busy)
        var full = capacity
        full.headroom.containers = 0
        XCTAssertEqual(indicator(.running, capacity: full), .busy)
        var hot = capacity
        hot.usage.cpuBusyFraction = 0.9
        XCTAssertEqual(indicator(.running, capacity: hot), .busy)
        XCTAssertEqual(
            MenuBarLabel.rigAccessibilityLabel(
                health: RigHealth(indicator: .running, reasons: ["2 running"]), running: 2),
            "Micropod rig running (2 running), 2 containers running")
    }

    // MARK: Starts

    func testStartsFromTheEngineWindowAndHistograms() throws {
        let facts = RigStartFacts.make(capacity: try RigFixture.capacity(), metrics: try RigFixture.metrics())
        XCTAssertEqual(facts.p50Ms, 177)
        XCTAssertEqual(facts.p95Ms, 481)
        XCTAssertEqual(facts.sampled, 256)
        XCTAssertEqual(facts.startLine, "p50 177 ms · p95 481 ms over 256")
        XCTAssertEqual(facts.total, 733)
        XCTAssertEqual(facts.maxMs, 1059)
        XCTAssertEqual(facts.teardownP50, "≤ 50 ms")
        XCTAssertEqual(facts.teardownP95, "≤ 500 ms")
        XCTAssertEqual(facts.runtimeFailures, 0)
        XCTAssertEqual(facts.serverErrors, 58)
        XCTAssertTrue(facts.recentErrors.isEmpty, "404s and 409s from cleanup are not failures")
        // Without the capacity route: the histogram's bucket bounds.
        let fallback = RigStartFacts.make(capacity: nil, metrics: try RigFixture.metrics())
        XCTAssertEqual(fallback.p50Ms, 100)
        XCTAssertEqual(fallback.p95Ms, 500)
        var metrics = try RigFixture.metrics()
        metrics.recentIssues?.append(
            .init(
                tsUnixNs: 1_796_004_200_000_000_000, kind: "error", source: "docker_api", method: "POST",
                route: "/containers/{id}/start", status: 500, message: "crun: exec failed"))
        XCTAssertEqual(
            RigStartFacts.make(capacity: nil, metrics: metrics).recentErrors,
            ["POST /containers/{id}/start: crun: exec failed"])
    }

    // MARK: Caches

    func testCacheFactsFromTheLiveInventory() throws {
        let now = Date(timeIntervalSince1970: 1_796_004_200)
        let facts = RigCacheFacts.make(try RigFixture.caches(), now: now)
        XCTAssertEqual(facts.totalBytes, 2_723_557_376)
        XCTAssertEqual(facts.budgetBytes, 30_064_771_072)
        XCTAssertEqual(try XCTUnwrap(facts.utilization), 0.0906, accuracy: 0.001)
        XCTAssertEqual(facts.l0Bytes, 595_697_664)
        XCTAssertEqual(facts.inUse, 3)
        let global = try XCTUnwrap(facts.scopes.first { $0.scope == "global" })
        XCTAssertTrue(global.shared)
        XCTAssertEqual(global.inUse, 3)
        XCTAssertEqual(facts.scopes.first?.scope, "cf-cuttlefish-a85d555e38e6", "the largest scope first")
        XCTAssertEqual(facts.tools.first?.kind, "gobuild")
        XCTAssertEqual(facts.l0Units.first?.kind, "gomod")
        let sealed = try XCTUnwrap(facts.sealed)
        XCTAssertEqual(sealed.mode, "modules")
        XCTAssertEqual(sealed.toolchains.map(\.goVersion), ["go1.27.4"])
        XCTAssertEqual(sealed.toolchains.first?.pinned, true)
        XCTAssertTrue(sealed.toolchains.first?.reference.hasPrefix("golang") == true)
        XCTAssertEqual(sealed.generations.map(\.series), ["mod", "std"])
        XCTAssertEqual(sealed.usedBytes, 459_239_424)
        XCTAssertEqual(sealed.maxBytes, 8_589_934_592)
        XCTAssertEqual(sealed.queued, 1)
        XCTAssertEqual(sealed.published, 5)
        XCTAssertEqual(sealed.failed.count, 1)
        XCTAssertTrue(sealed.failed.first?.reason.hasPrefix("proxy:") == true)
        XCTAssertNotNil(sealed.failed.first?.retryAt)
        XCTAssertEqual(sealed.lastPublish, Date(timeIntervalSince1970: 1_795_996_791))
        XCTAssertEqual(facts.evictions, "0 evictions · no sweep since the engine started")
        XCTAssertEqual(
            RigActivityDiff.countersLine(metrics: try RigFixture.metrics()),
            "Seeds 5 published · 5 failed (proxy 5) · evictions 0")
    }

    func testStorageFromDiskUsage() throws {
        let storage = RigStorageFacts.make(try RigFixture.diskUsage())
        XCTAssertEqual(storage.images, 3)
        XCTAssertEqual(storage.layersBytes, 9_408_971_004)
        XCTAssertEqual(storage.volumes, 3)
        XCTAssertEqual(storage.buildRecords, 4)
        XCTAssertEqual(storage.buildInUse, 0)
        XCTAssertNotNil(storage.buildBytes)
    }

    // MARK: Activity

    func testActivityComesFromChangesNotTheFirstPoll() throws {
        let at = Date(timeIntervalSince1970: 1_796_004_300)
        let containers = try RigFixture.containers()
        let caches = try RigFixture.caches()
        let record = try RigFixture.record()
        let first = RigObservation.make(containers: containers, caches: caches, record: record, metrics: nil)
        XCTAssertTrue(
            RigActivityDiff.entries(from: RigObservation(), to: first, metrics: nil, caches: caches, at: at).isEmpty,
            "the first poll is the starting state")
        var later = containers
        later[0].state = "exited"
        later[0].status = "Exited (1) now"
        later.remove(at: 1)
        later.append(RigContainer(id: "new", name: "cf-attempt-new"))
        var laterCaches = caches
        laterCaches.sealed?.keys?[0].batches?[0].status = "failed"
        laterCaches.sealed?.keys?[0].batches?[0].reason = "seed: out of disk"
        laterCaches.evictions?.evictedUnits = 3
        var laterRecord = record
        laterRecord.state?.restartCount = 1
        laterRecord.state?.health = "unresponsive"
        let second = RigObservation.make(containers: later, caches: laterCaches, record: laterRecord, metrics: nil)
        let entries = RigActivityDiff.entries(from: first, to: second, metrics: nil, caches: laterCaches, at: at)
        let messages = entries.map(\.message)
        XCTAssertTrue(messages.contains("cf-attempt-gha3f8dd7a4f exited (1)"), "\(messages)")
        XCTAssertTrue(messages.contains("Started cf-attempt-new"))
        XCTAssertTrue(messages.contains("Removed cf-attempt-gha06c972a58"))
        XCTAssertTrue(messages.contains { $0.hasPrefix("Seed failed:") && $0.hasSuffix("seed: out of disk") })
        XCTAssertTrue(messages.contains("Evicted 3 cache unit(s)"))
        XCTAssertTrue(messages.contains("The VMM restarted (1 this boot)"))
        XCTAssertTrue(messages.contains("Guest unresponsive (was ok)"))
        XCTAssertEqual(entries.first { $0.message.hasSuffix("exited (1)") }?.level, .error)
    }
}

// MARK: - Control guards

final class RigControlGuardTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_796_004_000)

    private func running(_ names: [String]) -> [RigContainer] {
        names.map { RigContainer(id: "id-\($0)", name: $0) }
    }

    func testStartAsksOnlyForAStoppedMachineAndNeverForces() {
        guard
            case .refuse = RigMachineGuard.plan(
                .start, phase: .running, containers: [], listedAt: now, apiRunning: 0, now: now)
        else { return XCTFail("a running machine has nothing to start") }
        guard
            case .confirm(let plan) = RigMachineGuard.plan(
                .start, phase: .stopped, containers: nil, listedAt: nil, apiRunning: nil, now: now)
        else { return XCTFail("a stopped machine starts after a confirmation") }
        XCTAssertEqual(plan.title, "Start the machine?")
        XCTAssertEqual(RigMachineGuard.execute(confirmed: plan, current: nil, phase: .stopped), .send(force: false))
        guard case .refuse = RigMachineGuard.execute(confirmed: plan, current: nil, phase: .running) else {
            return XCTFail("started meanwhile: nothing is sent")
        }
    }

    func testStopNamesEveryRunningContainer() {
        let listing = running((1...10).map { "job-\($0)" }) + [RigContainer(id: "x", name: "old", state: "exited")]
        guard
            case .confirm(let plan) = RigMachineGuard.plan(
                .stop, phase: .running, containers: listing, listedAt: now.addingTimeInterval(-5), apiRunning: 10,
                now: now)
        else { return XCTFail() }
        XCTAssertEqual(plan.running?.count, 10)
        XCTAssertTrue(plan.message.contains("stops 10 running containers"))
        XCTAssertTrue(plan.message.contains("• job-1\n"))
        XCTAssertTrue(plan.message.contains("• and 2 more"), plan.message)
        XCTAssertFalse(plan.message.contains("old"), "an exited container is not interrupted")
        XCTAssertEqual(plan.confirmLabel, "Stop 10 containers")
    }

    func testAStaleOrMissingListingIsNeverForced() {
        guard
            case .confirm(let plan) = RigMachineGuard.plan(
                .restart, phase: .running, containers: running(["a"]), listedAt: now.addingTimeInterval(-120),
                apiRunning: 3, now: now)
        else { return XCTFail() }
        XCTAssertNil(plan.running, "a listing older than 30 s names nothing")
        XCTAssertTrue(plan.message.contains("the API reports 3 running"))
        XCTAssertEqual(
            RigMachineGuard.execute(confirmed: plan, current: running(["a"]), phase: .running), .send(force: false),
            "nothing was named, so the API decides and defers")
    }

    func testANewContainerSinceTheQuestionAsksAgain() {
        guard
            case .confirm(let plan) = RigMachineGuard.plan(
                .stop, phase: .running, containers: running(["a", "b"]), listedAt: now, apiRunning: 2, now: now)
        else { return XCTFail() }
        XCTAssertEqual(
            RigMachineGuard.execute(confirmed: plan, current: running(["a", "b"]), phase: .running), .send(force: true))
        XCTAssertEqual(
            RigMachineGuard.execute(confirmed: plan, current: running(["a"]), phase: .running), .send(force: true),
            "one finished meanwhile: still only named containers")
        XCTAssertEqual(RigMachineGuard.execute(confirmed: plan, current: [], phase: .running), .send(force: false))
        guard
            case .reconfirm(let again) = RigMachineGuard.execute(
                confirmed: plan, current: running(["a", "b", "c"]), phase: .running)
        else { return XCTFail("c started after the question") }
        XCTAssertTrue(again.changed)
        XCTAssertEqual(again.running?.map(\.name), ["a", "b", "c"])
        XCTAssertTrue(again.message.hasPrefix("The running containers changed"))
        guard case .refuse = RigMachineGuard.execute(confirmed: plan, current: nil, phase: .running) else {
            return XCTFail("cannot list again: nothing is sent")
        }
        guard case .refuse = RigMachineGuard.execute(confirmed: plan, current: [], phase: .stopped) else {
            return XCTFail("already stopped")
        }
    }

    func testStopAndRestartFitTheirStates() {
        for (action, phase) in [
            (MachineModel.Action.stop, MachineModel.Phase.stopped), (.restart, .notReady), (.restart, .failed),
        ] {
            guard
                case .refuse = RigMachineGuard.plan(
                    action, phase: phase, containers: [], listedAt: now, apiRunning: 0, now: now)
            else { return XCTFail("\(action) in \(phase)") }
        }
        guard
            case .confirm(let plan) = RigMachineGuard.plan(
                .stop, phase: .running, containers: [], listedAt: now, apiRunning: 0, now: now)
        else { return XCTFail() }
        XCTAssertTrue(plan.message.contains("interrupts nothing"))
    }

    // MARK: Prune

    private func report(_ units: [RigCacheReport.Unit], unavailable: String? = nil) -> RigCacheReport {
        RigCacheReport(units: units, unavailable: unavailable)
    }

    private func unit(
        _ scope: String, _ name: String, last: Int64, bytes: UInt64 = 10, inUse: Bool = false, dirty: Bool = false
    )
        -> RigCacheReport.Unit
    {
        RigCacheReport.Unit(
            scope: scope, kind: name, unit: name, layer: "L1", bytes: bytes, logicalBytes: nil, files: 1,
            lastUsedUnix: last, inUse: inUse, dirty: dirty, readers: nil)
    }

    func testPrunePreviewReplaysTheEngineSelection() throws {
        let live = try RigFixture.caches()
        guard case .success(let preview) = RigPruneGuard.preview(scope: "global", report: live, readAt: now) else {
            return XCTFail()
        }
        XCTAssertTrue(preview.shared)
        XCTAssertEqual(preview.skippedInUse.count, 3, "the units jobs hold are kept")
        XCTAssertFalse(preview.evict.contains { ["gomod", "npm", "pnpm"].contains($0.kind) })

        let many = report((0..<55).map { unit("cf-x", String(format: "u%02d", $0), last: Int64(100 - $0)) })
        guard case .success(let bounded) = RigPruneGuard.preview(scope: "cf-x", report: many, readAt: now) else {
            return XCTFail()
        }
        XCTAssertEqual(bounded.evict.count, 50)
        XCTAssertEqual(bounded.beyondLimit, 5)
        XCTAssertEqual(bounded.evict.first?.unit, "u54", "least recently used first")
        XCTAssertFalse(bounded.shared)

        XCTAssertEqual(
            RigPruneGuard.preview(scope: "../etc", report: many, readAt: now), .failure(.invalidScope("../etc")))
        XCTAssertEqual(RigPruneGuard.preview(scope: "cf-y", report: many, readAt: now), .failure(.unknownScope("cf-y")))
        XCTAssertEqual(
            RigPruneGuard.preview(scope: "cf-x", report: report([], unavailable: "no cache disk"), readAt: now),
            .failure(.cachesUnavailable("no cache disk")))
    }

    func testPruneSendsOnlyAFreshMatchingPreview() throws {
        let before = report([unit("cf-x", "gobuild", last: 1), unit("cf-x", "npm", last: 2, inUse: true)])
        guard case .success(let preview) = RigPruneGuard.preview(scope: "cf-x", report: before, readAt: now) else {
            return XCTFail()
        }
        XCTAssertEqual(preview.evict.map(\.unit), ["gobuild"])
        let request = try RigPruneGuard.request(
            confirming: preview, current: before, readAt: now.addingTimeInterval(5), now: now.addingTimeInterval(5)
        ).get()
        XCTAssertTrue(request.apply)
        XCTAssertFalse(request.all)
        XCTAssertEqual(request.scope, "cf-x")
        XCTAssertEqual(request.maxUnits, 50)
        XCTAssertEqual(request.reason, "micropod-app")
        XCTAssertFalse(request.hasTool || request.hasMaxBytes || request.hasOlderThanSecs, "a whole-scope prune")

        XCTAssertEqual(
            RigPruneGuard.request(confirming: preview, current: before, readAt: now, now: now.addingTimeInterval(121)),
            .failure(.stale))
        let taken = report([unit("cf-x", "gobuild", last: 3, inUse: true), unit("cf-x", "npm", last: 2, inUse: true)])
        XCTAssertEqual(
            RigPruneGuard.request(confirming: preview, current: taken, readAt: now, now: now), .failure(.changed),
            "a unit shown as removable came into use")
        let grown = report(before.units! + [unit("cf-x", "pip", last: 4)])
        XCTAssertEqual(
            RigPruneGuard.request(confirming: preview, current: grown, readAt: now, now: now), .failure(.changed))
        guard case .success(let nothing) = RigPruneGuard.preview(scope: "cf-x", report: taken, readAt: now) else {
            return XCTFail()
        }
        XCTAssertFalse(nothing.canPrune)
        XCTAssertEqual(
            RigPruneGuard.request(confirming: nothing, current: taken, readAt: now, now: now), .failure(.nothingToPrune)
        )
    }

    // MARK: Read-only helpers

    func testStatusCommandIsTheReadOnlyCLIStatus() {
        let command = RigStatusCommand.make(
            binDirectory: URL(fileURLWithPath: "/opt/bin"), environment: ["PATH": "/usr/bin"])
        XCTAssertEqual(command.executable.path, "/opt/bin/micropod")
        XCTAssertEqual(command.arguments, ["machine", "status"])
        XCTAssertEqual(command.environment["MICROPOD_NO_UPDATE_NOTIFIER"], "1")
        XCTAssertEqual(command.environment["PATH"], "/usr/bin")
        XCTAssertEqual(RigStatusCommand.make().executable.path, NSHomeDirectory() + "/.local/bin/micropod")
    }

    func testLogsLiveUnderTheMachineRoot() {
        let layout = HVFMachineLayout(root: URL(fileURLWithPath: "/tmp/rig-root"))
        XCTAssertEqual(RigLogs.url(.console, layout: layout).path, "/tmp/rig-root/logs/console.log")
        XCTAssertEqual(RigLogs.url(.supervisor, layout: layout).path, "/tmp/rig-root/logs/supervisor.log")
        XCTAssertEqual(RigLogs.url(.incidents, layout: layout).path, "/tmp/rig-root/logs/incidents.log")
    }

    func testContainerReferencesAreOnePathSegment() {
        XCTAssertTrue(RigContainerReference.isValid("f0d358c9b210e045477b8c5a004ed40c45a1ad07cab80463116e68343cad2504"))
        XCTAssertTrue(RigContainerReference.isValid("cf-attempt-gha3f8dd7a4f"))
        for bad in ["", "../version", "a/b", "a?b", "-x"] { XCTAssertFalse(RigContainerReference.isValid(bad), bad) }
    }

    func testInspectHidesEnvironmentValues() throws {
        let raw = Data(
            #"{"Id":"x","Config":{"Env":["GITHUB_TOKEN=ghs_secret","PATH=/usr/bin","FLAG"],"Image":"a"}}"#.utf8)
        let text = RigInspectRedaction.redact(raw)
        XCTAssertFalse(text.contains("ghs_secret"))
        XCTAssertFalse(text.contains("/usr/bin"))
        XCTAssertTrue(text.contains("GITHUB_TOKEN=<hidden>"))
        XCTAssertTrue(text.contains("\"FLAG\""))
        XCTAssertEqual(RigInspectRedaction.redact(Data("plain".utf8)), "plain")
    }
}

// MARK: - Monitor and controls with a scripted rig

final class FakeRigReader: RigReading, @unchecked Sendable {
    private let lock = NSLock()
    private var log: [String] = []
    var containersAnswers: [Result<[RigContainer], Error>] = []
    var cachesAnswers: [Result<RigCacheReport, Error>] = []
    var reachable = true
    var pruneResult = Micropod_V1_PruneCachesResponse()
    private(set) var pruneRequests: [Micropod_V1_PruneCachesRequest] = []

    var calls: [String] { lock.withLock { log } }
    private func note(_ call: String) { lock.withLock { log.append(call) } }

    func containers() async throws -> [RigContainer] {
        note("containers")
        return try lock.withLock { () -> Result<[RigContainer], Error> in
            containersAnswers.count > 1 ? containersAnswers.removeFirst() : containersAnswers.first ?? .success([])
        }.get()
    }
    func capacity() async throws -> Micropod_V1_MachineCapacity {
        note("capacity")
        return try RigFixture.capacity()
    }
    func updateStatus() async throws -> Micropod_V1_HVFUpdateStatus {
        note("update")
        return try RigFixture.updateStatus()
    }
    func caches() async throws -> RigCacheReport {
        note("caches")
        return try lock.withLock { () -> Result<RigCacheReport, Error> in
            cachesAnswers.count > 1 ? cachesAnswers.removeFirst() : cachesAnswers.first ?? .success(RigCacheReport())
        }.get()
    }
    func metrics() async throws -> RigEngineMetrics {
        note("metrics")
        return try RigFixture.metrics()
    }
    func version() async throws -> RigEngineVersion {
        note("version")
        return try RigFixture.version()
    }
    func diskUsage() async throws -> RigDiskUsage {
        note("diskUsage")
        return try RigFixture.diskUsage()
    }
    func stats(id: String) async throws -> RigStatsSample {
        note("stats \(id)")
        return try RigStatsSample.decode(RigFixture.data("stats_a"))
    }
    func machineRecord() async throws -> RigMachineRecord {
        note("record")
        return try RigFixture.record()
    }
    func engineReachable() async -> Bool { lock.withLock { reachable } }
    func logs(id: String, tail: Int) async throws -> String {
        note("logs \(id)")
        return "line"
    }
    func inspect(id: String) async throws -> Data {
        note("inspect \(id)")
        return Data("{}".utf8)
    }
    func prune(_ request: Micropod_V1_PruneCachesRequest) async throws -> Micropod_V1_PruneCachesResponse {
        note("prune \(request.scope)")
        lock.withLock { pruneRequests.append(request) }
        return pruneResult
    }

    /// GetMachineResources' answer (nil: an API without it) and how
    /// SetMachineResources answers each request.
    var sizingAnswer: Micropod_V1_MachineResources?
    var setResourcesAnswer:
        @Sendable (Micropod_V1_SetMachineResourcesRequest) throws -> Micropod_V1_SetMachineResourcesResult = { _ in
            .with { $0.changes = ["vCPUs 16 → 12 at the next restart"] }
        }
    private var setResources: [Micropod_V1_SetMachineResourcesRequest] = []
    var setResourcesRequests: [Micropod_V1_SetMachineResourcesRequest] { lock.withLock { setResources } }

    func machineResources() async throws -> Micropod_V1_MachineResources {
        note("sizing")
        guard let sizingAnswer else {
            throw LocalAPI.RemoteError(code: "unimplemented", message: "machine resources are not available")
        }
        return sizingAnswer
    }

    func setMachineResources(_ request: Micropod_V1_SetMachineResourcesRequest) async throws
        -> Micropod_V1_SetMachineResourcesResult
    {
        note(request.dryRun ? "setResources dry" : "setResources")
        lock.withLock { setResources.append(request) }
        return try setResourcesAnswer(request)
    }

    /// The engine's stats answers, in order (the last repeats); none: an
    /// engine without the routes.
    var engineStatsAnswers: [Result<Micropod_V1_EngineContainerStatsList, Error>] = []
    private(set) var engineStatsQueries: [Micropod_V1_EngineStatsQuery] = []

    func engineStats(_ query: Micropod_V1_EngineStatsQuery) async throws -> Micropod_V1_EngineContainerStatsList {
        note("engineStats")
        return try lock.withLock { () -> Result<Micropod_V1_EngineContainerStatsList, Error> in
            engineStatsQueries.append(query)
            return engineStatsAnswers.count > 1
                ? engineStatsAnswers.removeFirst()
                : engineStatsAnswers.first ?? .failure(RigEngineStatsError.unsupported("HTTP 501: unavailable"))
        }.get()
    }

    func engineContainerStats(id: String, _ query: Micropod_V1_EngineStatsQuery) async throws
        -> Micropod_V1_EngineContainerStatsReply
    {
        note("engineContainerStats \(id)")
        let list = try RigFixture.engineStats()
        guard let container = list.containers.first(where: { $0.id == id || $0.name == id }) else {
            throw RigEngineStatsError.notFound("no stats for container: \(id)")
        }
        return .with {
            $0.schema = list.schema
            $0.sampledUnixMs = list.sampledUnixMs
            $0.intervalSeconds = list.intervalSeconds
            $0.container = container
        }
    }
}

@MainActor
final class RigMonitorTests: XCTestCase {
    func testBackoffDoublesToTwoMinutes() {
        XCTAssertEqual(RigMonitor.backoff(interval: 5, failures: 0), 5)
        XCTAssertEqual(RigMonitor.backoff(interval: 5, failures: 1), 10)
        XCTAssertEqual(RigMonitor.backoff(interval: 5, failures: 3), 40)
        XCTAssertEqual(RigMonitor.backoff(interval: 5, failures: 30), 120)
    }

    func testAFailedReadKeepsTheLastAnswerAndCountsFailures() async throws {
        let reader = FakeRigReader()
        let listing = try RigFixture.containers()
        reader.containersAnswers = [.success(listing), .failure(URLError(.timedOut)), .failure(URLError(.timedOut))]
        let monitor = RigMonitor(reader: reader)
        await monitor.read(.containers)
        XCTAssertEqual(monitor.containers.value?.count, 2)
        await monitor.read(.containers)
        await monitor.read(.containers)
        XCTAssertEqual(monitor.containers.value?.count, 2, "stale numbers, not none")
        XCTAssertEqual(monitor.containers.failures, 2)
        XCTAssertNotNil(monitor.containers.error)
        let machine = MachineModel(client: FakeMachineControl())
        machine.applyForPreview(
            .with {
                $0.installed = true
                $0.readiness = "running"
                $0.containersRunning = 2
                $0.containersTotal = 2
            })
        XCTAssertEqual(monitor.health(machine: machine).indicator, .unhealthy, "the engine stopped answering")
        XCTAssertEqual(monitor.runningCount(machine: machine), 2, "the API's count while the listing fails")
    }

    func testHiddenPollsReadOnlyWhatTheIconNeeds() async throws {
        let reader = FakeRigReader()
        reader.containersAnswers = [.success(try RigFixture.containers())]
        let monitor = RigMonitor(reader: reader)
        _ = await monitor.pass()
        try await waitUntil { Set(reader.calls).isSuperset(of: ["record", "containers", "capacity", "version"]) }
        XCTAssertFalse(reader.calls.contains("caches"), "hidden: no cache walk")
        XCTAssertFalse(reader.calls.contains("diskUsage"))
        XCTAssertFalse(reader.calls.contains { $0.hasPrefix("stats") })
        monitor.setVisible(true)
        _ = await monitor.pass()
        try await waitUntil { reader.calls.contains("caches") && reader.calls.contains("diskUsage") }
        _ = await monitor.pass()
        try await waitUntil { reader.calls.contains { $0.hasPrefix("stats") } }
    }

    /// Stats are a counted engine route: a fresh listing first, only
    /// containers running 10 s or more, and none once switched off.
    func testStatsFollowAFreshListingAndSkipNewContainers() async throws {
        let reader = FakeRigReader()
        let now = Int64(Date().timeIntervalSince1970)
        reader.containersAnswers = [
            .success([
                RigContainer(id: "settled", name: "settled", created: now - 60),
                RigContainer(id: "new", name: "new", created: now - 2),
            ])
        ]
        let monitor = RigMonitor(reader: reader)
        await monitor.read(.stats)
        XCTAssertEqual(reader.calls, ["containers", "stats settled"])
        XCTAssertEqual(monitor.usage["settled"]?.memoryBytes, 997_289_984 - 942_321_664)
        XCTAssertNil(monitor.usage["new"])
        monitor.samplesStats = { false }
        monitor.setVisible(true)
        _ = await monitor.pass()
        try await waitUntil { reader.calls.contains("caches") }
        try await Task.sleep(for: .milliseconds(50))
        XCTAssertEqual(reader.calls.count { $0.hasPrefix("stats") }, 1, "switched off: no more samples")
    }

    /// A read that only confirms the answer moves its time and tells no
    /// view; a changed answer, or a failure, tells them.
    func testAConfirmedAnswerMovesItsTimeWithoutWakingTheViews() async throws {
        let clock = LockedBox(Date(timeIntervalSince1970: 1_796_000_000))
        let reader = FakeRigReader()
        let listing = try RigFixture.containers()
        var changed = listing
        changed[0].status = "Up 4 minutes"
        reader.containersAnswers = [
            .success(listing), .success(listing), .success(changed), .failure(URLError(.timedOut)),
        ]
        let monitor = RigMonitor(reader: reader, clock: { clock.get() })
        await monitor.read(.containers)

        func notifies(_ read: () async -> Void) async -> Bool {
            let fired = LockedBox(false)
            withObservationTracking {
                _ = monitor.containers
            } onChange: {
                fired.set(true)
            }
            await read()
            return fired.get()
        }
        clock.set(clock.get().addingTimeInterval(5))
        let unchanged = await notifies { await monitor.read(.containers) }
        XCTAssertFalse(unchanged, "the same listing: no view re-renders")
        XCTAssertEqual(monitor.containers.updatedAt, clock.get(), "but the read is recorded")
        let changedListing = await notifies { await monitor.read(.containers) }
        XCTAssertTrue(changedListing)
        XCTAssertEqual(monitor.containers.value, changed)
        let failure = await notifies { await monitor.read(.containers) }
        XCTAssertTrue(failure, "a failure is shown")
        XCTAssertEqual(monitor.containers.failures, 1)
    }

    /// Opening the panel reads at once only what is older than its visible
    /// cadence: the walks read a minute ago keep their turn.
    func testOpeningReadsOnlyWhatIsStale() {
        let now = Date(timeIntervalSince1970: 1_796_000_000)
        let readAt: [RigMonitor.Source: Date] = [
            .containers: now.addingTimeInterval(-2), .record: now.addingTimeInterval(-20),
            .diskUsage: now.addingTimeInterval(-60), .caches: now.addingTimeInterval(-10),
            .metrics: now.addingTimeInterval(-10),
        ]
        let due: [RigMonitor.Source: Date] = [
            .containers: now.addingTimeInterval(28), .record: now.addingTimeInterval(10),
            .diskUsage: now.addingTimeInterval(60), .caches: now.addingTimeInterval(-1),
            // Backing off after failures since its last good read.
            .metrics: now.addingTimeInterval(100),
        ]
        let next = RigMonitor.dueOnOpen(due: due, readAt: { readAt[$0] }, now: now)
        XCTAssertEqual(next[.containers], now.addingTimeInterval(3), "read 2 s ago: its turn in 3 s")
        XCTAssertEqual(next[.record], now.addingTimeInterval(-15), "20 s old: now")
        XCTAssertEqual(next[.diskUsage], now.addingTimeInterval(60), "/system/df a minute ago: not walked again")
        XCTAssertEqual(next[.caches], now.addingTimeInterval(-1), "already due stays due")
        XCTAssertEqual(next[.metrics], now.addingTimeInterval(5), "a backoff does not outlast the visible cadence")
        XCTAssertEqual(next[.version], now, "never read: now")
        XCTAssertEqual(next[.stats], now)
    }

    /// Hidden, the sources only the panel shows that cost the engine no walk
    /// are read once, so its first open draws whole; the cache inventory,
    /// `/system/df` and the agent's records wait for it.
    func testHiddenReadsThePanelsMemoryAnswersOnceAndNeverWalks() async throws {
        let reader = FakeRigReader()
        reader.containersAnswers = [.success(try RigFixture.containers())]
        reader.engineStatsAnswers = [.success(try RigFixture.engineStats())]
        let monitor = RigMonitor(reader: reader)
        _ = await monitor.pass()
        try await waitUntil { Set(reader.calls).isSuperset(of: ["metrics", "update", "engineStats", "containers"]) }
        try await waitUntil { monitor.resources.value != nil }
        _ = await monitor.pass()
        try await Task.sleep(for: .milliseconds(50))
        for source in ["metrics", "update", "engineStats"] {
            XCTAssertEqual(reader.calls.count { $0 == source }, 1, "\(source) once while hidden: \(reader.calls)")
        }
        XCTAssertFalse(reader.calls.contains("caches"), "no cache walk while hidden")
        XCTAssertFalse(reader.calls.contains("diskUsage"), "no /system/df while hidden")
    }

    /// The cache health is built again only when what it reads changed (a
    /// status line is not read) or it is `cacheHealthReuse` old.
    func testCacheHealthIsReusedUntilItsInputsChange() throws {
        let now = Date(timeIntervalSince1970: 1_796_010_000)
        let monitor = RigMonitor(reader: FakeRigReader(), clock: { now })
        monitor.readsCacheHistory = { true }
        let listing = try RigFixture.containers()
        monitor.applyForPreview(containers: listing, caches: try RigFixture.caches())
        let first = monitor.cacheHealthBuilt(now: now)
        XCTAssertEqual(first.at, now)
        XCTAssertEqual(monitor.cacheHealthBuilt(now: now.addingTimeInterval(5)).at, now, "nothing changed")

        var aged = listing
        aged[0].status = "Up 9 minutes"
        monitor.applyForPreview(containers: aged, caches: try RigFixture.caches())
        XCTAssertEqual(
            monitor.cacheHealthBuilt(now: now.addingTimeInterval(6)).at, now, "a status line is not an input")
        XCTAssertEqual(
            monitor.cacheHealthBuilt(now: now.addingTimeInterval(RigMonitor.cacheHealthReuse + 1)).at,
            now.addingTimeInterval(RigMonitor.cacheHealthReuse + 1), "too old: built again")

        var stopped = listing
        stopped[0].state = "exited"
        monitor.applyForPreview(containers: stopped, caches: try RigFixture.caches())
        let rebuilt = monitor.cacheHealthBuilt(now: now.addingTimeInterval(12))
        XCTAssertEqual(rebuilt.at, now.addingTimeInterval(12), "a running job stopped: built again")
        XCTAssertEqual(rebuilt.report, RigCacheHealth.make(monitor.cacheHealthInput(now: rebuilt.at)))
        XCTAssertEqual(
            monitor.cacheHealthBuilt(now: now).at, now, "an earlier clock is never served a later report")
    }

    func testAMachineThatDoesNotServeIsNotAsked() async throws {
        let reader = FakeRigReader()
        reader.reachable = false
        let monitor = RigMonitor(reader: reader)
        monitor.setVisible(true)
        _ = await monitor.pass()
        try await waitUntil { reader.calls.contains("record") && reader.calls.contains("update") }
        try await Task.sleep(for: .milliseconds(50))
        // The machine's size is the API's (files on the Mac): a stopped
        // machine still has one.
        XCTAssertEqual(
            Set(reader.calls), ["record", "update", "sizing"], "the engine routes wait for a serving machine")
    }

    // MARK: Controls

    private func controls(reader: FakeRigReader, client: FakeMachineControl, phase: String = "running")
        -> (RigControls, MachineModel, RigMonitor)
    {
        let monitor = RigMonitor(reader: reader)
        let machine = MachineModel(client: client)
        machine.applyForPreview(
            .with {
                $0.installed = true
                $0.readiness = phase
                $0.containersRunning = 2
            })
        let controls = RigControls(
            monitor: monitor, machine: machine, layout: HVFMachineLayout(root: URL(fileURLWithPath: "/tmp/no-rig")))
        controls.copy = { _ in }
        controls.open = { _ in }
        return (controls, machine, monitor)
    }

    func testAStopIsSentOnlyAfterTheConfirmationAndAsksAgainForANewContainer() async throws {
        let reader = FakeRigReader()
        let two = [RigContainer(id: "a", name: "job-a"), RigContainer(id: "b", name: "job-b")]
        reader.containersAnswers = [
            .success(two), .success(two + [RigContainer(id: "c", name: "job-c")]), .success(two),
        ]
        let client = FakeMachineControl()
        let (controls, _, _) = controls(reader: reader, client: client)
        await controls.requestMachine(.stop)
        let plan = try XCTUnwrap(controls.machinePlan)
        XCTAssertEqual(plan.running?.map(\.name), ["job-a", "job-b"])
        XCTAssertFalse(client.calls.contains { $0.hasPrefix("control") }, "asking sends nothing")
        await controls.confirmMachine(plan)
        XCTAssertFalse(client.calls.contains { $0.hasPrefix("control") }, "job-c started: ask again")
        let again = try XCTUnwrap(controls.machinePlan)
        XCTAssertEqual(again.running?.map(\.name), ["job-a", "job-b", "job-c"])
        controls.cancelMachine()
        XCTAssertNil(controls.machinePlan)
        XCTAssertFalse(client.calls.contains { $0.hasPrefix("control") }, "cancel sends nothing")
        await controls.requestMachine(.stop)
        await controls.confirmMachine(try XCTUnwrap(controls.machinePlan))
        XCTAssertEqual(client.calls.filter { $0.hasPrefix("control") }, ["control stop force"])
    }

    func testADeferralIsReportedNeverForced() async throws {
        let reader = FakeRigReader()
        reader.containersAnswers = [.failure(URLError(.timedOut))]
        let client = FakeMachineControl()
        client.controlError = { _, force in
            force
                ? nil
                : LocalAPI.RemoteError(
                    code: "failed_precondition", message: "deferred: 2 running container(s) on the machine")
        }
        let (controls, machine, _) = controls(reader: reader, client: client)
        await controls.requestMachine(.restart)
        let plan = try XCTUnwrap(controls.machinePlan)
        XCTAssertNil(plan.running, "the listing failed: nothing is named")
        await controls.confirmMachine(plan)
        XCTAssertEqual(client.calls.filter { $0.hasPrefix("control") }, ["control restart"])
        XCTAssertNil(machine.deferral, "the API's deferral is not turned into a forced retry")
        XCTAssertTrue(controls.messageIsError)
        XCTAssertTrue(controls.message?.contains("deferred") == true, controls.message ?? "")
    }

    func testAPruneIsSentOnlyForAConfirmedPreviewThatStillMatches() async throws {
        let reader = FakeRigReader()
        let units = [
            RigCacheReport.Unit(
                scope: "cf-x", kind: "gobuild", unit: "gobuild", layer: "L1", bytes: 1_000, logicalBytes: nil, files: 3,
                lastUsedUnix: 1, inUse: false, dirty: false, readers: nil)
        ]
        var taken = units
        taken[0].inUse = true
        reader.cachesAnswers = [
            .success(RigCacheReport(units: units)), .success(RigCacheReport(units: taken)),
            .success(RigCacheReport(units: units)),
        ]
        reader.pruneResult = .with {
            $0.evictedUnits = 1
            $0.freedBytes = 1_000
        }
        let (controls, _, monitor) = controls(reader: reader, client: FakeMachineControl())
        await monitor.read(.caches)
        controls.previewPrune(scope: "cf-x")
        let preview = try XCTUnwrap(controls.prunePreview)
        XCTAssertTrue(reader.pruneRequests.isEmpty, "a preview asks the engine nothing")
        await controls.confirmPrune(preview)
        XCTAssertTrue(reader.pruneRequests.isEmpty, "the unit came into use: nothing is pruned")
        XCTAssertTrue(controls.message?.contains("changed") == true)
        await controls.confirmPrune(preview)
        XCTAssertEqual(reader.pruneRequests.map(\.scope), ["cf-x"])
        XCTAssertEqual(reader.pruneRequests.first?.apply, true)
        XCTAssertTrue(controls.message?.hasPrefix("Pruned cf-x") == true, controls.message ?? "")
    }

    func testCopyStatusRunsTheReadOnlyCommand() async throws {
        let (controls, _, _) = controls(reader: FakeRigReader(), client: FakeMachineControl())
        let ran = LockedBox<RigStatusCommand?>(nil)
        var copied: String?
        controls.runStatus = { command in
            ran.set(command)
            return "machine:    running\nroot:       ~/.micropod/hvf\n"
        }
        controls.copy = { copied = $0 }
        await controls.copyMachineStatus()
        XCTAssertEqual(ran.get()?.arguments, ["machine", "status"])
        XCTAssertEqual(copied, "machine:    running\nroot:       ~/.micropod/hvf\n")
        XCTAssertEqual(controls.message, "Copied `micropod machine status` (2 lines).")
    }
}

final class LockedBox<T: Sendable>: @unchecked Sendable {
    private let lock = NSLock()
    private var value: T
    init(_ value: T) { self.value = value }
    func set(_ value: T) { lock.withLock { self.value = value } }
    func get() -> T { lock.withLock { value } }
}
