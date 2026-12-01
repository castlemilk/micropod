import Foundation
import MicropodCore
import SwiftUI
import XCTest

@testable import MicropodApp

/// Verifies the rootless HVF Sparkle update restart guard fix, `runtimeOwnership`
/// reporting, `MachineModel` capacity & HVF payload apply/rollback transitions,
/// and `HVFCacheModel` status/policy/prune workflows.
@MainActor
final class HVFDesktopUpgradeTests: XCTestCase {

    // MARK: - 1. Sparkle Rootless HVF Update Deadlock Fix

    func testRootlessHVFRestartIsSafeWhenIdleAndBlocksWhenBusy() async {
        let store = AppStore(
            dependencies: AppDependencies(client: AppTestCLI.makeFailing()),
            machineClient: FakeHVFControl(status: idleHVFStatus()),
            appleRuntimeEnabled: false)
        XCTAssertFalse(store.dependencies.client.usesIsolatedTransport, "Test fixture must exercise rootless path")

        await store.hvfMachine.refresh()
        XCTAssertEqual(store.hvfMachine.phase, .running)

        // Idle rootless HVF install MUST allow restart (fixes the Sparkle deadlock).
        let idleSafe = await store.isRestartSafeForUpdate(desktopClosed: true, hasActiveSandboxes: { false })
        XCTAssertTrue(idleSafe, "Idle rootless HVF install must be safe to restart for Sparkle update")

        // Desktop gate still open -> must block.
        let openBlocked = await store.isRestartSafeForUpdate(desktopClosed: false, hasActiveSandboxes: { false })
        XCTAssertFalse(openBlocked, "Open desktop activity gate must block restart")

        // Running local operation -> must block.
        let opID = store.operationRegistry.begin("Starting container", kind: .container)
        let opBlocked = await store.isRestartSafeForUpdate(desktopClosed: true, hasActiveSandboxes: { false })
        XCTAssertFalse(opBlocked, "Running desktop operation must block restart")
        store.operationRegistry.finish(opID, status: .succeeded)

        // In-process sandbox active -> must block.
        let sandboxBlocked = await store.isRestartSafeForUpdate(desktopClosed: true, hasActiveSandboxes: { true })
        XCTAssertFalse(sandboxBlocked, "Active in-process sandboxes must block rootless restart")

        // Active HVF containers reported on status -> must block.
        var busyStatus = idleHVFStatus()
        busyStatus.containersRunning = 2
        store.hvfMachine.applyForPreview(busyStatus)
        let busyHVFBlocked = await store.isRestartSafeForUpdate(desktopClosed: true, hasActiveSandboxes: { false })
        XCTAssertFalse(busyHVFBlocked, "Running HVF containers must block rootless restart")

        // Active HVF containers cleared -> safe again.
        store.hvfMachine.applyForPreview(idleHVFStatus())
        let recoveredSafe = await store.isRestartSafeForUpdate(desktopClosed: true, hasActiveSandboxes: { false })
        XCTAssertTrue(recoveredSafe)
    }

    func testUpdateControllerRuntimeOwnershipReportsHVFForRootless() {
        XCTAssertEqual(
            UpdateController.runtimeOwnership(
                feedConfigured: false, usesIsolatedTransport: false, usesRootlessAdmission: true,
                defaultRuntime: "hvf"),
            "unavailable")
        XCTAssertEqual(
            UpdateController.runtimeOwnership(
                feedConfigured: true, usesIsolatedTransport: true, usesRootlessAdmission: false,
                defaultRuntime: "apple"),
            "managed")
        XCTAssertEqual(
            UpdateController.runtimeOwnership(
                feedConfigured: true, usesIsolatedTransport: false, usesRootlessAdmission: true,
                defaultRuntime: "hvf"),
            "hvf")
        XCTAssertEqual(
            UpdateController.runtimeOwnership(
                feedConfigured: true, usesIsolatedTransport: false, usesRootlessAdmission: true,
                defaultRuntime: "sandbox"),
            "sandbox")
        XCTAssertEqual(
            UpdateController.runtimeOwnership(
                feedConfigured: true, usesIsolatedTransport: false, usesRootlessAdmission: false,
                defaultRuntime: "apple"),
            "existing")

        let controller = UpdateController(feedConfigured: false)
        controller.syncHVFPayloadUpdate(
            .init(pending: true, runningVersion: "0.14.0", stagedVersion: "0.14.1", lastFailure: nil))
        let report = controller.statusReport
        XCTAssertEqual(report["runtimeOwnership"] as? String, "unavailable")
        XCTAssertEqual(report["hvfUpdatePending"] as? Bool, true)
        XCTAssertEqual(report["hvfRunningVersion"] as? String, "0.14.0")
        XCTAssertEqual(report["hvfStagedVersion"] as? String, "0.14.1")
    }

    // MARK: - 2. MachineModel Capacity & HVF Update Apply / Rollback

    func testMachineModelLoadsCapacityAndHandlesDeferredApplyAndRollback() async {
        let client = FakeHVFControl(status: idleHVFStatus(stagedVersion: "0.15.0"))
        client.capacityResult = sampleCapacity()
        client.updateStatusResult = .with {
            $0.runningPath = "/payloads/0.14.0"
            $0.runningVersion = "0.14.0"
            $0.currentPath = "/payloads/0.14.0"
            $0.stagedPath = "/payloads/0.15.0"
            $0.staged = .with { $0.version = "0.15.0" }
            $0.knownGoodPath = "/payloads/0.13.9"
            $0.knownGood = .with { $0.version = "0.13.9" }
            $0.updatePending = true
        }
        client.deferApplyWithoutForce = true
        client.deferRollbackWithoutForce = true

        let model = MachineModel(client: client)
        await model.refresh()

        XCTAssertEqual(model.capacity?.cpus, 8)
        XCTAssertEqual(model.capacity?.headroom.containers, 12)
        XCTAssertEqual(model.runningPayloadVersion, "0.14.0")
        XCTAssertEqual(model.stagedPayloadVersion, "0.15.0")
        XCTAssertEqual(model.rollbackTargetVersion, "0.13.9")
        XCTAssertTrue(model.canApplyUpdate)
        XCTAssertTrue(model.canRollbackUpdate)

        // Apply deferred -> confirm -> forced apply succeeds and refreshes status.
        await model.applyUpdate()
        XCTAssertEqual(model.deferral?.request, .applyUpdate)
        XCTAssertEqual(model.deferral?.reason, "2 running container(s) on the machine")
        await model.confirmDeferral()
        XCTAssertNil(model.deferral)
        XCTAssertEqual(model.lastUpdateResult?.action, "activated")
        XCTAssertEqual(client.recordedCalls.filter { $0.hasPrefix("apply") }, ["apply false", "apply true"])
        XCTAssertFalse(model.updatePending)

        // Rollback deferred -> confirm -> forced rollback succeeds.
        await model.rollbackUpdate()
        XCTAssertEqual(model.deferral?.request, .rollbackUpdate)
        await model.confirmDeferral()
        XCTAssertNil(model.deferral)
        XCTAssertEqual(model.lastUpdateResult?.action, "rolled_back")
        XCTAssertEqual(client.recordedCalls.filter { $0.hasPrefix("rollback") }, ["rollback false", "rollback true"])
    }

    // MARK: - 3. HVFCacheModel Status, Fallback Policy, and Dry-Run -> Apply Prune

    func testHVFCacheModelStatusPolicyFallbackAndDryRunApplyPrune() async {
        let client = FakeHVFCacheControl()
        client.statusResult = .with {
            $0.root = "/var/lib/micropod/caches"
            $0.mountPoint = "/mnt/caches"
            $0.cacheDisk = .with {
                $0.mounted = true
                $0.sizeBytes = 32 << 30
                $0.freeBytes = 24 << 30
            }
            $0.totals = .with {
                $0.totalBytes = 4 << 30
                $0.l0Bytes = 1 << 30
                $0.l1Bytes = 3 << 30
                $0.scopeCount = 2
                $0.unitCount = 2
                $0.inUseCount = 1
                $0.dirtyCount = 1
            }
            $0.policy = .with {
                $0.mode = "auto"
                $0.sharedL0 = true
                $0.defaultTrust = "trusted"
                $0.dockerSocket = "trusted"
                $0.defaultLimits = "job"
                $0.tools = ["go", "npm"]
            }
            $0.units = [
                .with {
                    $0.scope = "repo-a"
                    $0.kind = "gomod"
                    $0.unit = "gomod"
                    $0.layer = "L0"
                    $0.bytes = 1 << 30
                    $0.files = 4200
                    $0.inUse = true
                },
                .with {
                    $0.scope = "repo-b"
                    $0.kind = "gobuild"
                    $0.unit = "gobuild"
                    $0.layer = "L1"
                    $0.bytes = 3 << 30
                    $0.files = 9100
                    $0.inUse = false
                    $0.dirty = true
                },
            ]
        }

        let model = HVFCacheModel(client: client)
        await model.refresh()

        XCTAssertTrue(model.isAvailable)
        XCTAssertEqual(model.l0Bytes, 1 << 30)
        XCTAssertEqual(model.l1Bytes, 3 << 30)
        XCTAssertEqual(model.diskUsedBytes, 8 << 30)
        XCTAssertEqual(model.inUseCount, 1)
        XCTAssertEqual(model.dirtyCount, 1)
        XCTAssertEqual(model.sortedUnits.first?.scope, "repo-b", "Largest unit should sort first")
        XCTAssertEqual(model.effectivePolicy?.mode, "auto")

        // Dry-run prune sets preview without applying.
        await model.previewPrune()
        XCTAssertEqual(model.prunePreview?.dryRun, true)
        XCTAssertEqual(model.prunePreview?.evictedUnits, 1)
        XCTAssertEqual(model.prunePreview?.freedBytes, 3 << 30)
        XCTAssertEqual(client.pruneRequests.last?.apply, false)
        XCTAssertEqual(client.pruneRequests.last?.all, true)

        // Apply prune applies, clears preview, stores result, and refreshes.
        await model.applyPrune()
        XCTAssertNil(model.prunePreview)
        XCTAssertEqual(model.lastPruneResult?.dryRun, false)
        XCTAssertEqual(model.lastPruneResult?.freedBytes, 3 << 30)
        XCTAssertEqual(client.pruneRequests.last?.apply, true)

        // When guest is stopped and GetCacheStatus fails, GetCachePolicy fallback still populates policy.
        let offlineClient = FakeHVFCacheControl()
        offlineClient.statusError = LocalAPI.RemoteError(code: "failed_precondition", message: "machine is stopped")
        offlineClient.policyResult = .with {
            $0.mode = "auto"
            $0.sharedL0 = true
            $0.dockerSocket = "any"
        }
        let offlineModel = HVFCacheModel(client: offlineClient)
        await offlineModel.refresh()
        XCTAssertFalse(offlineModel.isAvailable)
        XCTAssertEqual(offlineModel.error, "machine is stopped")
        XCTAssertEqual(offlineModel.effectivePolicy?.dockerSocket, "any")
    }

    func testHVFCacheModelDedupePolicyPresetsAndObservabilityMetrics() async {
        let client = FakeHVFCacheControl()
        client.statusResult = .with {
            $0.root = "/var/lib/micropod/caches"
            $0.mountPoint = "/micropod/cache"
            $0.scopes = [
                "global": .with { $0.units = ["gomod"] },
                "empty-scope-a": .with { $0.units = [] },
                "empty-scope-b": .with { $0.units = [] },
            ]
            $0.budget = .with {
                $0.maxBytes = 28 << 30
                $0.minFreeBytes = 0
                $0.utilizationPct = 37.5
            }
            $0.metrics = .with {
                $0.attach = ["gomod": 120, "gobuild": 80]
                $0.skip = ["not-installed": 999, "no-store-to-read": 14, "user-mount": 5]
            }
            $0.sealed = .with {
                $0.mode = "modules"
                $0.usedBytes = 1 << 30
                $0.maxBytes = 8 << 30
                $0.keys = [
                    .with {
                        $0.key = "abc"
                        $0.batches = [
                            .with {
                                $0.id = "b1"
                                $0.status = "published"
                                $0.errorCount = 2
                            }
                        ]
                    }
                ]
            }
            $0.units = [
                .with {
                    $0.scope = "global"
                    $0.unit = "gomod"
                    $0.bytes = 2 << 30
                },
                .with {
                    $0.scope = "repo-a"
                    $0.unit = "pip.u0"
                    $0.bytes = 0
                },
                .with {
                    $0.scope = "repo-a"
                    $0.unit = "uv"
                    $0.bytes = 0
                },
            ]
        }
        client.dedupeResult = .with {
            $0.scopesSampled = ["repo-a", "repo-b"]
            $0.bucketsSampled = 32
            $0.totalObjects = 1000
            $0.uniqueObjects = 850
            $0.duplicateObjects = 150
            $0.duplicateBytes = 32 << 20
            $0.estimatedFullDuplicateBytes = 256 << 20
        }

        let model = HVFCacheModel(client: client)
        await model.refresh()

        XCTAssertEqual(model.emptyUnitCount, 2)
        XCTAssertEqual(model.emptyScopeCount, 2)
        XCTAssertEqual(model.attachTotal, 200)
        XCTAssertEqual(model.actionableSkipCounts.map(\.reason), ["no-store-to-read", "user-mount"])
        XCTAssertEqual(model.sealedBatchErrorCount, 2)
        XCTAssertEqual(model.budgetMinFreeBytes, 0)

        await model.sampleDedupe(buckets: 32)
        XCTAssertEqual(model.dedupeSample?.duplicateObjects, 150)
        XCTAssertEqual(model.dedupeSample?.estimatedFullDuplicateBytes, 256 << 20)

        await model.updatePolicy(.with { $0.minFreeBytes = 6 << 30 })
        XCTAssertEqual(client.policyUpdates.last?.minFreeBytes, 6 << 30)

        // Preset request builds targeted age/partial prune without all=true.
        let preset = HVFPrunePreset.partialGoTrim
        let req = HVFCacheModel.pruneRequest(
            apply: false, scope: nil, tool: preset.tool, olderThanDays: preset.olderThanDays,
            partialGoBuild: preset.partialGoBuild, all: false)
        XCTAssertEqual(req.tool, "gobuild")
        XCTAssertEqual(req.olderThanSecs, 7 * 86_400)
        XCTAssertTrue(req.partialGoBuild)
        XCTAssertFalse(req.all)
    }

    // MARK: - Helpers

    private func idleHVFStatus(stagedVersion: String? = nil) -> Micropod_V1_HVFMachineStatus {
        .with {
            $0.installed = true
            $0.phase = "running"
            $0.readiness = "running"
            $0.engineVersion = "micropod"
            $0.engineApiVersion = "1.47"
            $0.engineMinApiVersion = "1.44"
            $0.containersTotal = 2
            $0.containersRunning = 0
            $0.payloadVersion = "0.14.0"
            if let stagedVersion {
                $0.updatePending = true
                $0.stagedVersion = stagedVersion
            }
        }
    }

    private func sampleCapacity() -> Micropod_V1_MachineCapacity {
        .with {
            $0.cpus = 8
            $0.memoryBytes = 16 << 30
            $0.maxContainers = 64
            $0.usage = .with {
                $0.cpuBusyCpus = 1.5
                $0.load1 = 0.75
                $0.runnable = 2
                $0.memoryUsedBytes = 4 << 30
                $0.memoryAvailableBytes = 12 << 30
            }
            $0.containers = .with {
                $0.running = 0
                $0.total = 2
            }
            $0.headroom = .with {
                $0.containers = 12
                $0.underPressure = false
                $0.limitedBy = "memory"
            }
            $0.osDisk = .with {
                $0.totalBytes = 64 << 30
                $0.freeBytes = 48 << 30
            }
            $0.cacheDisk = .with {
                $0.totalBytes = 32 << 30
                $0.freeBytes = 24 << 30
            }
        }
    }
}

private final class FakeHVFControl: MachineControlling, @unchecked Sendable {
    private let lock = NSLock()
    private var currentStatus: Micropod_V1_HVFMachineStatus
    private var calls: [String] = []
    var capacityResult: Micropod_V1_MachineCapacity?
    var updateStatusResult: Micropod_V1_HVFUpdateStatus?
    var deferApplyWithoutForce = false
    var deferRollbackWithoutForce = false

    init(status: Micropod_V1_HVFMachineStatus) { self.currentStatus = status }

    var recordedCalls: [String] { lock.withLock { calls } }
    private func record(_ entry: String) { lock.withLock { calls.append(entry) } }

    func status() async throws -> Micropod_V1_HVFMachineStatus {
        record("status")
        return lock.withLock { currentStatus }
    }

    func control(_ action: String, force: Bool) async throws -> Micropod_V1_HVFMachineStatus {
        record("control \(action) \(force)")
        return lock.withLock { currentStatus }
    }

    func setAutostart(_ enabled: Bool, force: Bool) async throws -> Micropod_V1_HVFMachineStatus {
        record("autostart \(enabled) \(force)")
        return lock.withLock { currentStatus }
    }

    func defaultRuntime() async throws -> String { "hvf" }

    func capacity() async throws -> Micropod_V1_MachineCapacity {
        record("capacity")
        if let cap = lock.withLock({ capacityResult }) { return cap }
        throw LocalAPI.RemoteError(code: "unavailable", message: "no capacity")
    }

    func hvfUpdateStatus() async throws -> Micropod_V1_HVFUpdateStatus {
        record("updateStatus")
        if let u = lock.withLock({ updateStatusResult }) { return u }
        throw LocalAPI.RemoteError(code: "unimplemented", message: "no update status")
    }

    func applyHVFUpdate(force: Bool) async throws -> Micropod_V1_HVFUpdateResult {
        record("apply \(force)")
        if deferApplyWithoutForce && !force {
            throw LocalAPI.RemoteError(
                code: "failed_precondition",
                message: "deferred: 2 running container(s) on the machine; nothing was stopped")
        }
        lock.withLock {
            currentStatus.updatePending = false
            currentStatus.payloadVersion = "0.15.0"
            updateStatusResult?.updatePending = false
            updateStatusResult?.runningVersion = "0.15.0"
            updateStatusResult?.runningPath = "/payloads/0.15.0"
        }
        return .with {
            $0.action = "activated"
            $0.fromVersion = "0.14.0"
            $0.toVersion = "0.15.0"
        }
    }

    func rollbackHVFUpdate(force: Bool) async throws -> Micropod_V1_HVFUpdateResult {
        record("rollback \(force)")
        if deferRollbackWithoutForce && !force {
            throw LocalAPI.RemoteError(
                code: "failed_precondition",
                message: "deferred: 2 running container(s) on the machine; nothing was stopped")
        }
        lock.withLock {
            currentStatus.payloadVersion = "0.13.9"
            updateStatusResult?.runningVersion = "0.13.9"
            updateStatusResult?.runningPath = "/payloads/0.13.9"
        }
        return .with {
            $0.action = "rolled_back"
            $0.fromVersion = "0.15.0"
            $0.toVersion = "0.13.9"
        }
    }
}

private final class FakeHVFCacheControl: HVFCacheControlling, @unchecked Sendable {
    private let lock = NSLock()
    var statusResult: Micropod_V1_CacheStatus?
    var statusError: Error?
    var policyResult: Micropod_V1_CachePolicy?
    var dedupeResult: Micropod_V1_CacheDedupeSample?
    private var requests: [Micropod_V1_PruneCachesRequest] = []
    private var updates: [Micropod_V1_SetCachePolicyRequest] = []

    var pruneRequests: [Micropod_V1_PruneCachesRequest] { lock.withLock { requests } }
    var policyUpdates: [Micropod_V1_SetCachePolicyRequest] { lock.withLock { updates } }

    func status(includeStats: Bool) async throws -> Micropod_V1_CacheStatus {
        if let error = lock.withLock({ statusError }) { throw error }
        return lock.withLock { statusResult ?? Micropod_V1_CacheStatus() }
    }

    func listUnits(scope: String, layer: String, tool: String) async throws -> Micropod_V1_ListCacheUnitsResponse {
        .with { $0.units = lock.withLock { statusResult?.units ?? [] } }
    }

    func policy() async throws -> Micropod_V1_CachePolicy {
        if let p = lock.withLock({ policyResult }) { return p }
        throw LocalAPI.RemoteError(code: "unavailable", message: "policy unavailable")
    }

    func dedupe(buckets: Int) async throws -> Micropod_V1_CacheDedupeSample {
        if let d = lock.withLock({ dedupeResult }) { return d }
        throw LocalAPI.RemoteError(code: "unavailable", message: "dedupe unavailable")
    }

    func updatePolicy(_ request: Micropod_V1_SetCachePolicyRequest) async throws -> Micropod_V1_SetCachePolicyResponse {
        lock.withLock { updates.append(request) }
        return .with {
            $0.policy = lock.withLock { policyResult } ?? Micropod_V1_CachePolicy()
        }
    }

    func prune(_ request: Micropod_V1_PruneCachesRequest) async throws -> Micropod_V1_PruneCachesResponse {
        lock.withLock { requests.append(request) }
        return .with {
            $0.dryRun = !request.apply
            $0.evictedUnits = 1
            $0.freedBytes = 3 << 30
            $0.freedFiles = 9100
            $0.skippedInUse = 1
            $0.beforeBytes = 4 << 30
            $0.afterBytes = 1 << 30
        }
    }
}
