import Foundation

/// Topology-aware Apple Silicon VM vCPU sizing, relay-worker headroom planning,
/// and paired scaling qualification (#237).
///
/// Explicit CPU requests remain strictly deterministic. Automatic sizing
/// inventories all Apple Silicon performance tiers (e.g., Super / Performance /
/// Efficiency) while enforcing host headroom and hypervisor bounds across
/// absent, asymmetric, and clamped topologies.
public enum TopologyAwareVMSizing {
    public struct PerformanceLevel: Codable, Equatable, Sendable {
        public let index: Int
        public let name: String?
        public let physicalCPUs: Int
        public let cpusPerL2: Int?

        public init(index: Int, name: String?, physicalCPUs: Int, cpusPerL2: Int? = nil) {
            self.index = index
            self.name = name
            self.physicalCPUs = physicalCPUs
            self.cpusPerL2 = cpusPerL2
        }
    }

    public struct HostTopologyInventory: Codable, Equatable, Sendable {
        public let activeCPUs: Int
        public let vmMinimumCPUs: Int
        public let vmMaximumCPUs: Int
        public let levels: [PerformanceLevel]

        public init(
            activeCPUs: Int,
            vmMinimumCPUs: Int,
            vmMaximumCPUs: Int,
            levels: [PerformanceLevel]
        ) {
            self.activeCPUs = activeCPUs
            self.vmMinimumCPUs = vmMinimumCPUs
            self.vmMaximumCPUs = vmMaximumCPUs
            self.levels = levels
        }

        public var fastestTierCPUs: Int? {
            levels.first(where: { $0.index == 0 && $0.physicalCPUs > 0 })?.physicalCPUs
        }

        public var totalInventoryCPUs: Int {
            levels.reduce(0) { $0 + max(0, $1.physicalCPUs) }
        }

        public var isAsymmetric: Bool {
            levels.filter { $0.physicalCPUs > 0 }.count >= 2
        }
    }

    public enum SizingPolicy: Equatable, Sendable {
        case explicit(Int)
        case autoHeadroom(reservedHostCPUs: Int = 2, maxAutoVCPUs: Int = 8)
    }

    public struct SizingPlan: Codable, Equatable, Sendable {
        public enum ResolutionSource: String, Codable, Sendable {
            case explicit
            case fastestTierHeadroom
            case activeCPUFallback
        }

        public let vCPUCount: Int
        public let relayWorkerCount: Int
        public let reservedHostCPUs: Int
        public let serviceCPURange: [Int]
        public let source: ResolutionSource
        public let clampedToBounds: Bool
        public let topologySummary: String
    }

    public struct ScalingBenchmarkSample: Codable, Equatable, Sendable {
        public let vCPUCount: Int
        public let relayWorkerCount: Int
        public let peerMatchedVCPUCount: Int
        public let mixedThroughputMiBps: Double
        public let freshP95Ms: Double
        public let freshP99Ms: Double
        public let hostRunnableWaitMs: Double
        public let cpuMillisPerGiB: Double
        public let freshLosses: Int
        public let bulkReopens: Int

        public init(
            vCPUCount: Int,
            relayWorkerCount: Int,
            peerMatchedVCPUCount: Int,
            mixedThroughputMiBps: Double,
            freshP95Ms: Double,
            freshP99Ms: Double,
            hostRunnableWaitMs: Double,
            cpuMillisPerGiB: Double,
            freshLosses: Int,
            bulkReopens: Int
        ) {
            self.vCPUCount = vCPUCount
            self.relayWorkerCount = relayWorkerCount
            self.peerMatchedVCPUCount = peerMatchedVCPUCount
            self.mixedThroughputMiBps = mixedThroughputMiBps
            self.freshP95Ms = freshP95Ms
            self.freshP99Ms = freshP99Ms
            self.hostRunnableWaitMs = hostRunnableWaitMs
            self.cpuMillisPerGiB = cpuMillisPerGiB
            self.freshLosses = freshLosses
            self.bulkReopens = bulkReopens
        }
    }

    public struct ScalingVerdict: Codable, Equatable, Sendable {
        public enum Outcome: String, Codable, Sendable {
            case advance
            case retainBaseline
            case rejectedUnmatchedPeer
            case rejectedHeadroomOrLatency
        }

        public let outcome: Outcome
        public let throughputRatio: Double
        public let cpuEfficiencyRatio: Double
        public let reasons: [String]
    }

    public enum SizingError: Error, Equatable, Sendable {
        case invalidBounds(minimum: Int, maximum: Int)
        case explicitOutOfBounds(requested: Int, minimum: Int, maximum: Int)
    }

    /// Resolves a VM vCPU allocation, relay worker budget, and guest service CPU
    /// affinity set while keeping explicit requests deterministic and preserving
    /// host responsiveness headroom for auto policies.
    public static func plan(
        policy: SizingPolicy,
        topology: HostTopologyInventory
    ) throws -> SizingPlan {
        let lower = max(1, topology.vmMinimumCPUs)
        let upper = min(64, topology.vmMaximumCPUs)
        guard lower <= upper else {
            throw SizingError.invalidBounds(minimum: lower, maximum: upper)
        }
        let active = max(1, topology.activeCPUs)
        let summary = describe(topology: topology)

        switch policy {
        case .explicit(let requested):
            guard (lower...upper).contains(requested) else {
                throw SizingError.explicitOutOfBounds(requested: requested, minimum: lower, maximum: upper)
            }
            let relayWorkers = recommendedRelayWorkers(vCPUs: requested, hostActiveCPUs: active)
            let reserved = max(0, active - requested)
            return SizingPlan(
                vCPUCount: requested,
                relayWorkerCount: relayWorkers,
                reservedHostCPUs: reserved,
                serviceCPURange: Array(0..<min(4, requested)),
                source: .explicit,
                clampedToBounds: false,
                topologySummary: summary
            )

        case .autoHeadroom(let reservedHostCPUs, let maxAutoVCPUs):
            let effectiveReserve = max(0, reservedHostCPUs)
            let headroomBudget = max(lower, active - effectiveReserve)
            let cap = min(upper, max(lower, maxAutoVCPUs), headroomBudget)

            let rawDesired: Int
            let source: SizingPlan.ResolutionSource
            if let fastest = topology.fastestTierCPUs, fastest > 0 {
                // On asymmetric Apple Silicon (e.g. 6 Super + 12 Performance on M5 Max),
                // target the fastest tier up to host headroom and auto cap.
                rawDesired = fastest
                source = .fastestTierHeadroom
            } else {
                rawDesired = min(4, active)
                source = .activeCPUFallback
            }

            let resolved = max(lower, min(rawDesired, cap))
            let clamped = resolved != rawDesired
            let relayWorkers = recommendedRelayWorkers(vCPUs: resolved, hostActiveCPUs: active)
            return SizingPlan(
                vCPUCount: resolved,
                relayWorkerCount: relayWorkers,
                reservedHostCPUs: max(0, active - resolved),
                serviceCPURange: Array(0..<min(4, resolved)),
                source: source,
                clampedToBounds: clamped,
                topologySummary: summary
            )
        }
    }

    /// Compares a candidate vCPU/relay sizing (e.g. 6 vCPUs) against a matched
    /// baseline (e.g. 4 vCPUs, 2 relay workers, service CPUs 0..3) under #227/#237 gates.
    public static func evaluateScaling(
        baseline: ScalingBenchmarkSample,
        candidate: ScalingBenchmarkSample,
        maxFreshP95Ms: Double = 75.0,
        maxHostRunnableWaitMs: Double = 4.0
    ) -> ScalingVerdict {
        if candidate.vCPUCount != candidate.peerMatchedVCPUCount {
            return ScalingVerdict(
                outcome: .rejectedUnmatchedPeer,
                throughputRatio: 0,
                cpuEfficiencyRatio: 0,
                reasons: [
                    "candidate \(candidate.vCPUCount) vCPUs must be compared against an equally sized peer (peer=\(candidate.peerMatchedVCPUCount))"
                ]
            )
        }

        if candidate.freshLosses > 0 || candidate.bulkReopens > 0 {
            return ScalingVerdict(
                outcome: .rejectedHeadroomOrLatency,
                throughputRatio: 0,
                cpuEfficiencyRatio: 0,
                reasons: [
                    "reliability gate failed: freshLosses=\(candidate.freshLosses) bulkReopens=\(candidate.bulkReopens)"
                ]
            )
        }

        if candidate.freshP95Ms > maxFreshP95Ms || candidate.hostRunnableWaitMs > maxHostRunnableWaitMs {
            return ScalingVerdict(
                outcome: .rejectedHeadroomOrLatency,
                throughputRatio: baseline.mixedThroughputMiBps > 0
                    ? candidate.mixedThroughputMiBps / baseline.mixedThroughputMiBps : 0,
                cpuEfficiencyRatio: baseline.cpuMillisPerGiB > 0
                    ? candidate.cpuMillisPerGiB / baseline.cpuMillisPerGiB : 0,
                reasons: [
                    String(
                        format:
                            "fresh p95 %.2fms (limit %.2fms) or host runnable wait %.2fms (limit %.2fms) exceeded headroom budget",
                        candidate.freshP95Ms, maxFreshP95Ms, candidate.hostRunnableWaitMs, maxHostRunnableWaitMs
                    )
                ]
            )
        }

        let tpRatio =
            baseline.mixedThroughputMiBps > 0
            ? candidate.mixedThroughputMiBps / baseline.mixedThroughputMiBps : 0
        let cpuRatio =
            baseline.cpuMillisPerGiB > 0
            ? candidate.cpuMillisPerGiB / baseline.cpuMillisPerGiB : 0

        if tpRatio >= 1.05 && cpuRatio <= 1.15 {
            return ScalingVerdict(
                outcome: .advance,
                throughputRatio: tpRatio,
                cpuEfficiencyRatio: cpuRatio,
                reasons: [
                    String(
                        format:
                            "%d vCPUs gained %.1f%% throughput within host runnable-wait (%.2fms) and CPU/GiB (%.2fx) budgets",
                        candidate.vCPUCount, (tpRatio - 1.0) * 100.0, candidate.hostRunnableWaitMs, cpuRatio
                    )
                ]
            )
        }

        return ScalingVerdict(
            outcome: .retainBaseline,
            throughputRatio: tpRatio,
            cpuEfficiencyRatio: cpuRatio,
            reasons: [
                String(
                    format: "retain %d-vCPU baseline (candidate %d vCPUs ratio=%.3fx, cpu/GiB=%.3fx)",
                    baseline.vCPUCount, candidate.vCPUCount, tpRatio, cpuRatio
                )
            ]
        )
    }

    private static func recommendedRelayWorkers(vCPUs: Int, hostActiveCPUs: Int) -> Int {
        // #237 baseline uses 2 relay workers on 4-6 vCPU guests and caps at 4
        // so host responsiveness stays bounded on smaller Macs.
        let halfHost = max(1, hostActiveCPUs / 4)
        return max(2, min(4, min(vCPUs / 2, max(2, halfHost))))
    }

    private static func describe(topology: HostTopologyInventory) -> String {
        if topology.levels.isEmpty {
            return "absent-perflevels(active=\(topology.activeCPUs))"
        }
        let parts = topology.levels.sorted(by: { $0.index < $1.index }).map { level in
            let label = level.name ?? "L\(level.index)"
            return "\(label):\(level.physicalCPUs)"
        }
        return parts.joined(separator: "+")
    }
}
