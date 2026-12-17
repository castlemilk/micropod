import Foundation
import MicropodCore
import MicropodRuntime
import SwiftProtobuf

/// CacheService, and the code the REST routes under `/v1/caches` share with
/// it: one guest read, one validation path. An RPC request is turned into the
/// JSON body its REST twin takes and checked by the same function, so a
/// request one refuses the other refuses with the same words.
extension APIHandlers {
    /// Dispatches a CacheService method; nil for any other name.
    func cacheRPC(_ method: String, _ body: Data, binary: Bool) async throws -> HTTPResponse? {
        do {
            switch method {
            case "GetCacheStatus":
                let req = try decode(Micropod_V1_GetCacheStatusRequest.self, body, binary: binary)
                let inspection = try await cacheInspection(includeStats: req.hasIncludeStats ? req.includeStats : true)
                return unary(CacheProto.status(inspection), binary: binary)

            case "ListCacheUnits":
                let req = try decode(Micropod_V1_ListCacheUnitsRequest.self, body, binary: binary)
                let filter = try CacheUnitFilter(scope: req.scope, layer: req.layer, tool: req.tool)
                let inspection = try await cacheInspection(includeStats: true)
                return unary(
                    Micropod_V1_ListCacheUnitsResponse.with {
                        $0.units = (inspection.units ?? []).filter(filter.matches).map(CacheProto.unit)
                        $0.policyDigest = inspection.policyDigest
                    }, binary: binary)

            case "ExplainContainerCache":
                let req = try decode(Micropod_V1_ContainerRef.self, body, binary: binary)
                return unary(CacheProto.explain(try await explainCache(req.id)), binary: binary)

            case "SampleCacheDedupe":
                let req = try decode(Micropod_V1_SampleCacheDedupeRequest.self, body, binary: binary)
                guard req.buckets <= 256 else {
                    throw ConnectDecodeError(code: .invalidArgument, message: "buckets must be at most 256")
                }
                let sample = try await cacheDedupe(buckets: req.buckets == 0 ? 16 : Int(req.buckets))
                return unary(CacheProto.dedupe(sample), binary: binary)

            case "PruneCaches":
                let req = try decode(Micropod_V1_PruneCachesRequest.self, body, binary: binary)
                return unary(CacheProto.prune(try await pruneCaches(body: Self.pruneBody(req))), binary: binary)

            case "GetCachePolicy":
                let read = try cachePolicyRead()
                var policy = CacheProto.policy(read.policy)
                if let applied = read.imageNamesApplied { policy.imageNamesApplied = applied.rawValue }
                policy.evictionSettings = read.policy.evictionSettings.map(CacheProto.setting)
                return unary(policy, binary: binary)

            case "GetCachePressure":
                let req = try decode(Micropod_V1_GetCachePressureRequest.self, body, binary: binary)
                return unary(CacheProto.pressure(try await cachePressure(measure: req.measure)), binary: binary)

            case "TrimCaches":
                let req = try decode(Micropod_V1_TrimCachesRequest.self, body, binary: binary)
                return unary(CacheProto.prune(try await trimCaches(body: Self.trimBody(req))), binary: binary)

            case "ReclaimCacheDisks":
                let req = try decode(Micropod_V1_ReclaimCacheDisksRequest.self, body, binary: binary)
                return unary(
                    CacheProto.reclaim(try await reclaimCacheDisks(body: Self.reclaimBody(req))), binary: binary)

            case "ExplainCacheUnit":
                let req = try decode(Micropod_V1_ExplainCacheUnitRequest.self, body, binary: binary)
                return unary(
                    CacheProto.unitExplain(try await explainCacheUnit(scope: req.scope, unit: req.unit)),
                    binary: binary)

            case "SetCachePolicy":
                let req = try decode(Micropod_V1_SetCachePolicyRequest.self, body, binary: binary)
                let saved = try setCachePolicy(body: Self.policyPatchBody(req))
                return unary(
                    Micropod_V1_SetCachePolicyResponse.with {
                        $0.policy = CacheProto.policy(saved.policy)
                        $0.warnings = saved.warnings
                    }, binary: binary)

            case "GetCacheRecommendations":
                let req = try decode(Micropod_V1_GetCacheRecommendationsRequest.self, body, binary: binary)
                let report = try await cacheRecommendations(
                    category: req.hasCategory ? req.category : nil,
                    impact: req.hasImpact ? req.impact : nil)
                return unary(CacheProto.recommendations(report), binary: binary)

            case "GetStaleVolumes":
                let req = try decode(Micropod_V1_GetStaleVolumesRequest.self, body, binary: binary)
                let report = try await staleVolumes(
                    unusedFor: req.hasUnusedFor ? req.unusedFor : nil, measure: req.measure)
                return unary(CacheProto.staleVolumes(report), binary: binary)

            case "PruneStaleVolumes":
                let req = try decode(Micropod_V1_PruneStaleVolumesRequest.self, body, binary: binary)
                let result = try await pruneStaleVolumes(
                    unusedFor: req.hasUnusedFor ? req.unusedFor : nil,
                    keepCaches: req.hasKeepCaches ? req.keepCaches : true,
                    apply: req.apply)
                return unary(CacheProto.pruneStaleVolumes(result), binary: binary)

            default:
                return nil
            }
        } catch let error as BadRequest {
            throw ConnectDecodeError(code: .invalidArgument, message: error.message)
        } catch let error as OwnerSocketOnly {
            throw ConnectDecodeError(code: .permissionDenied, message: error.message)
        }
    }

    // MARK: Shared with REST

    func cacheInspection(includeStats: Bool) async throws -> HVFCacheInspection {
        try await hvfMachineClient().cacheInspection(includeStats: includeStats)
    }

    func cacheDedupe(buckets: Int) async throws -> HVFCacheDedupeSample {
        try await hvfMachineClient().cacheDedupe(buckets: max(1, min(256, buckets)))
    }

    /// `POST /v1/caches/prune`'s body, validated (`cachePruneRequest`), then
    /// sent to the guest, waited for as long as a pass may run.
    func pruneCaches(body: Data) async throws -> HVFCachePruneResult {
        let request = try Self.cachePruneRequest(body)
        return try await hvfMachineClient().cachePrune(request, timeout: passWait())
    }

    /// `POST /v1/caches/trim`'s body, validated (`cacheTrimRequest`), then
    /// sent to a guest that names the `cache-trim` feature (`cacheTrim` refuses
    /// otherwise, sending nothing).
    func trimCaches(body: Data) async throws -> HVFCachePruneResult {
        let request = try Self.cacheTrimRequest(body)
        // A guest without the feature is failedPrecondition (its message's
        // prefix), with nothing sent.
        return try await hvfMachineClient().cacheTrim(request, timeout: passWait())
    }

    /// `POST /v1/caches/reclaim`'s body, validated (`cacheReclaimRequest`),
    /// then sent to a guest that names the `cache-reclaim` feature
    /// (`reclaimCacheDisks` refuses otherwise, sending nothing), waited for
    /// as long as a pass may run.
    ///
    /// Only on the owner's private socket: a reclaim sends discards to the
    /// machine's disks (the OS disk's too, with `system`), which the Mac's
    /// one block worker serves before other I/O.
    func reclaimCacheDisks(body: Data) async throws -> HVFCacheReclaimResult {
        guard RequestOrigin.ownerSocket else {
            throw OwnerSocketOnly(
                message: "cache reclaim: only on the owner's private API socket "
                    + "(or `micropod cache reclaim`); nothing was sent")
        }
        let request = try Self.cacheReclaimRequest(body)
        // A guest without the feature is failedPrecondition (its message's
        // prefix), with nothing sent.
        return try await hvfMachineClient().reclaimCacheDisks(
            system: request.system, budgetSeconds: request.budgetSeconds, minExtentBytes: request.minExtentBytes,
            timeout: passWait())
    }

    static let recommendationCategories: Set<String> = ["toolchains", "caches", "storage", "runtime"]
    static let recommendationImpacts: Set<String> = ["high", "medium", "low"]

    /// `GET /v1/caches/recommendations`: zero-walk acceleration recommendations
    /// and version fragmentation analysis from the live guest engine.
    func cacheRecommendations(category: String?, impact: String?) async throws -> HVFRecommendationsReport {
        let cat = category?.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() ?? ""
        let imp = impact?.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() ?? ""
        if !cat.isEmpty, !Self.recommendationCategories.contains(cat) {
            throw BadRequest(
                message: "cache recommendations: category must be toolchains, caches, storage or runtime, got '\(cat)'")
        }
        if !imp.isEmpty, !Self.recommendationImpacts.contains(imp) {
            throw BadRequest(message: "cache recommendations: impact must be high, medium or low, got '\(imp)'")
        }
        let report = try await hvfMachineClient().recommendations()
        return report.filtered(category: cat.isEmpty ? nil : cat, impact: imp.isEmpty ? nil : imp)
    }

    /// `GET /v1/volumes/stale`: reuse-aware unreferenced named volume analysis.
    func staleVolumes(unusedFor: String?, measure: Bool) async throws -> HVFStaleVolumesReport {
        try await hvfMachineClient().staleVolumes(
            unusedFor: unusedFor, measure: measure, timeout: measure ? .seconds(120) : .seconds(30))
    }

    /// `POST /v1/volumes/prune`: reuse-aware stale volume prune (dry run unless
    /// `apply` is true; real prune requires the owner's private API socket).
    func pruneStaleVolumes(unusedFor: String?, keepCaches: Bool, apply: Bool) async throws
        -> HVFStaleVolumesPruneResult
    {
        if apply, !RequestOrigin.ownerSocket {
            throw OwnerSocketOnly(
                message: "volume prune: applying stale volume deletion is allowed only on the owner's private API "
                    + "socket; nothing was pruned")
        }
        return try await hvfMachineClient().pruneStaleVolumes(
            unusedFor: unusedFor, keepCaches: keepCaches, apply: apply, timeout: passWait())
    }

    /// How long a prune, trim or reclaim may take: the policy's pass budget
    /// (the guest stops there and answers) and a margin.
    func passWait() -> Duration {
        let budget =
            (try? cachePolicyInForce())?.effectiveEviction.effectivePassBudgetSeconds
            ?? HVFMachineCachePolicy.Eviction.defaultPassBudgetSeconds
        return .seconds(budget + 30)
    }

    /// A machine.json that does not load is an error, never the defaults
    /// presented as the policy in force.
    func cachePolicyInForce() throws -> HVFMachineCachePolicy {
        // Decoded again only when machine.json changed.
        try HVFMachineConfig.loadKept(from: hvfMachineClient().layout.config).effectiveCachePolicy
    }

    /// `GET /v1/caches/policy`: the policy in force, and what the running
    /// guest applies of `imageNames`.
    func cachePolicyRead() throws -> HVFCachePolicyReadResponse {
        let layout = hvfMachineClient().layout
        return HVFCachePolicyReadResponse(
            policy: try cachePolicyInForce(),
            imageNamesApplied: HVFMachineCachePolicy.appliedImageNames(layout: layout))
    }

    /// The fields only the machine's owner changes, with the CLI flag that
    /// changes each: who may be given a Docker socket, what a container that
    /// names no limit may use, whose image names a job writes, the trust
    /// tier of a container that names none, and where dependencies come
    /// from (the proxies, which containers get them, and which scopes a
    /// container may name or gets). Loopback TCP is open to every local
    /// process (other macOS accounts, sandboxed apps that cannot open
    /// api.sock, and through an allowed host port a container); the owner's
    /// 0600 socket is not. Every writer of these fields uses that socket:
    /// the CLI writes machine.json itself, Cuttlefish's policy wiring and the
    /// app and MCP server go through `~/.micropod/api.sock`. The rest (mode,
    /// tools, budgets, sharedL0, goTrimpath, pnpmLegacyEnv) change no tier
    /// and no source: sharedL0 shares only stores whose tools verify every
    /// read by content hash.
    static let ownerOnlyPolicyFields: [(field: String, flag: String)] = [
        ("dockerSocket", "--docker-socket trusted|any"), ("defaultLimits", "--default-limits job|none"),
        ("imageNames", "--image-names shared|family"), ("defaultTrust", "--default-trust trusted|untrusted"),
        ("proxyUntrusted", "--proxy-untrusted on|off"), ("goProxy", "--go-proxy URL|off"),
        ("npmRegistry", "--npm-registry URL|off"), ("allowedScopes", "--allow-scopes a,b*"),
        ("defaultScope", "--default-scope S|none"), ("sealedGo", "--sealed-go-mode off|std|modules"),
    ]

    /// `PUT /v1/caches/policy`'s body: checked before machine.json is read,
    /// and machine.json must read cleanly (a config that fails to load is an
    /// error, never replaced by the defaults). Renders the guest's copy,
    /// which a running guest picks up live, then saves machine.json, under
    /// machine.json's writer lock: a failed save puts the guest's copy back,
    /// so the two never disagree.
    func setCachePolicy(body: Data) throws -> HVFCachePolicyUpdateResponse {
        let patch = try RequestFields(body, allowed: Self.cachePolicyFields, what: "cache policy")
        guard !patch.namesNothing(clearable: Self.cachePolicyClearableFields) else {
            throw BadRequest(
                message: "cache policy: name at least one field to change "
                    + "(\(Self.cachePolicyFields.sorted().joined(separator: ", "))); nothing was written")
        }
        for (field, flag) in Self.ownerOnlyPolicyFields where patch.contains(field) && !RequestOrigin.ownerSocket {
            throw OwnerSocketOnly(
                message: "cache policy: \(field) is changed only on the owner's private API socket "
                    + "(or with `micropod cache policy \(flag)`); nothing was written")
        }
        let client = hvfMachineClient()
        let layout = client.layout
        if layout.installInProgress { throw layout.installInProgressError() }
        let (saved, before) = try HVFMachineConfig.withConfigLock(layout) {
            var cfg = try HVFMachineConfig.load(from: layout.config)
            let before = cfg.effectiveCachePolicy
            let policy = try Self.cachePolicy(before, patchedWith: patch)
            if !RequestOrigin.ownerSocket,
                let (field, flag) = Self.ownerOnlyEvictionChange(
                    from: before.effectiveEviction, to: policy.effectiveEviction)
            {
                throw OwnerSocketOnly(
                    message: "cache policy: \(field) is changed only on the owner's private API socket (or with "
                        + "`micropod cache policy \(flag)`); nothing was written")
            }
            cfg.cache = policy
            try cfg.validate()
            try HVFMachineCachePolicy.write(policy, layout: layout)
            do {
                try cfg.save(to: layout.config)
            } catch {
                try? HVFMachineCachePolicy.write(before, layout: layout)
                throw error
            }
            return (cfg, before)
        }
        // The saved policy, plus `warnings`: what the change exposes, and a
        // policy URL that opens no host port or names one the running
        // machine has not opened.
        return HVFCachePolicyUpdateResponse(
            saved: saved, client: client,
            exposures: HVFMachineCachePolicy.changeNotices(from: before, to: saved.effectiveCachePolicy).warnings)
    }

    /// `GET /v1/caches/pressure`: the cache disk's state now and the stores
    /// as last measured (or now, with `measure`).
    func cachePressure(measure: Bool) async throws -> HVFCachePressure {
        try await hvfMachineClient().cachePressure(measure: measure, timeout: measure ? .seconds(120) : .seconds(10))
    }

    /// `GET /v1/caches/explain?scope=S&unit=U`: why one unit is or is not
    /// evictable now. `unit` may also be `scope/unit`.
    func explainCacheUnit(scope: String, unit: String) async throws -> HVFCacheUnitExplain {
        var scope = scope
        var unit = unit
        if scope.isEmpty, let slash = unit.firstIndex(of: "/") {
            scope = String(unit[..<slash])
            unit = String(unit[unit.index(after: slash)...])
        }
        guard HVFMachineCachePolicy.isValidScope(scope) else {
            throw BadRequest(message: "cache explain: scope '\(scope)' must match ^[a-z0-9][a-z0-9_-]{0,62}$")
        }
        guard Self.isCacheUnit(unit) else {
            throw BadRequest(
                message: "cache explain: unit '\(unit)' must be a cache kind (gobuild) or kind.u<uid> (pip.u1000)")
        }
        return try await hvfMachineClient().explainCacheUnit(scope: scope, unit: unit)
    }

    /// A unit name as the guest writes them: a kind, or kind.u<uid>.
    static func isCacheUnit(_ unit: String) -> Bool {
        let parts = unit.split(separator: ".", maxSplits: 1, omittingEmptySubsequences: false)
        guard let kind = parts.first, HVFMachineCachePolicy.toolKinds.contains(String(kind)) else { return false }
        guard parts.count == 2 else { return true }
        let uid = parts[1]
        return uid.hasPrefix("u") && UInt32(uid.dropFirst()) != nil
    }

    func explainCache(_ container: String) async throws -> HVFContainerCacheExplain {
        guard container.range(of: HVFMachineClient.containerReference, options: .regularExpression) != nil else {
            throw BadRequest(message: "cache explain: '\(container)' is not a container id or name")
        }
        return try await hvfMachineClient().explainContainerCache(container)
    }

    // MARK: RPC requests as REST bodies

    /// PruneCachesRequest as `POST /v1/caches/prune`'s body: `apply` false
    /// (the default) is `"dryRun": true`.
    static func pruneBody(_ req: Micropod_V1_PruneCachesRequest) -> Data {
        var body: [String: Any] = ["dryRun": !req.apply, "reason": req.hasReason ? req.reason : "api"]
        if req.all { body["all"] = true }
        if req.hasScope { body["scope"] = req.scope }
        if req.hasTool { body["tool"] = req.tool }
        if req.hasOlderThanSecs { body["olderThanSecs"] = req.olderThanSecs }
        if req.hasMaxBytes { body["maxBytes"] = req.maxBytes }
        if req.hasPartialGoBuild { body["partialGoBuild"] = req.partialGoBuild }
        if req.hasSafetyCutoffSecs { body["safetyCutoffSecs"] = req.safetyCutoffSecs }
        if req.hasMaxUnits { body["maxUnits"] = req.maxUnits }
        return (try? JSONSerialization.data(withJSONObject: body)) ?? Data("{}".utf8)
    }

    /// TrimCachesRequest as `POST /v1/caches/trim`'s body: `apply` false (the
    /// default) is `"dryRun": true`; `live` only when false.
    static func trimBody(_ req: Micropod_V1_TrimCachesRequest) -> Data {
        var body: [String: Any] = ["dryRun": !req.apply, "reason": req.hasReason ? req.reason : "api"]
        if req.hasScope { body["scope"] = req.scope }
        if req.hasTool { body["tool"] = req.tool }
        if req.hasUnit { body["unit"] = req.unit }
        if req.hasMaxBytes { body["maxBytes"] = req.maxBytes }
        if req.hasTargetFreeBytes { body["targetFreeBytes"] = req.targetFreeBytes }
        if req.hasLive, !req.live { body["live"] = false }
        return (try? JSONSerialization.data(withJSONObject: body)) ?? Data("{}".utf8)
    }

    /// ReclaimCacheDisksRequest as `POST /v1/caches/reclaim`'s body: the
    /// fields set, and nothing else.
    static func reclaimBody(_ req: Micropod_V1_ReclaimCacheDisksRequest) -> Data {
        var body: [String: Any] = [:]
        if req.hasSystem { body["system"] = req.system }
        if req.hasBudgetSeconds { body["budgetSeconds"] = req.budgetSeconds }
        if req.hasMinExtentBytes { body["minExtentBytes"] = req.minExtentBytes }
        return (try? JSONSerialization.data(withJSONObject: body)) ?? Data("{}".utf8)
    }

    /// SetCachePolicyRequest as `PUT /v1/caches/policy`'s body: the fields
    /// set, and nothing else ("" and 0 clear, as `null` does over REST).
    static func policyPatchBody(_ req: Micropod_V1_SetCachePolicyRequest) -> Data {
        var body: [String: Any] = [:]
        if req.hasMode { body["mode"] = req.mode }
        if req.hasDefaultScope { body["defaultScope"] = req.defaultScope }
        if req.hasAllowedScopes { body["allowedScopes"] = req.allowedScopes.values }
        if req.hasTools { body["tools"] = req.tools.values }
        if req.hasGoTrimpath { body["goTrimpath"] = req.goTrimpath }
        if req.hasPnpmLegacyEnv { body["pnpmLegacyEnv"] = req.pnpmLegacyEnv }
        if req.hasSharedL0 { body["sharedL0"] = req.sharedL0 }
        if req.hasDefaultTrust { body["defaultTrust"] = req.defaultTrust }
        if req.hasProxyUntrusted { body["proxyUntrusted"] = req.proxyUntrusted }
        if req.hasDockerSocket { body["dockerSocket"] = req.dockerSocket }
        if req.hasDefaultLimits { body["defaultLimits"] = req.defaultLimits }
        if req.hasImageNames { body["imageNames"] = req.imageNames }
        if req.hasGoProxy { body["goProxy"] = req.goProxy }
        if req.hasNpmRegistry { body["npmRegistry"] = req.npmRegistry }
        if req.hasMaxBytes { body["maxBytes"] = req.maxBytes }
        if req.hasMaxAgeDays { body["maxAgeDays"] = req.maxAgeDays }
        if req.hasMinFreeBytes { body["minFreeBytes"] = req.minFreeBytes }
        if req.hasEviction { body["eviction"] = ControlPlaneJSON.eviction(req.eviction) }
        if req.hasEphemeralServiceTmpfsBytes {
            body["ephemeralServiceTmpfsBytes"] = req.ephemeralServiceTmpfsBytes
        }
        if req.hasSealedGo { body["sealedGo"] = ControlPlaneJSON.sealedGoPolicy(req.sealedGo) }
        return (try? JSONSerialization.data(withJSONObject: body)) ?? Data("{}".utf8)
    }
}

/// ListCacheUnits' selection: empty fields select everything.
struct CacheUnitFilter {
    let scope: String
    let layer: String
    let kinds: Set<String>?

    init(scope: String, layer: String, tool: String) throws {
        guard ["", "L0", "L1"].contains(layer) else {
            throw ConnectDecodeError(code: .invalidArgument, message: "layer must be L0 or L1, got '\(layer)'")
        }
        if !scope.isEmpty, !HVFMachineCachePolicy.isValidScope(scope) {
            throw ConnectDecodeError(
                code: .invalidArgument, message: "scope '\(scope)' must match ^[a-z0-9][a-z0-9_-]{0,62}$")
        }
        self.scope = scope
        self.layer = layer
        if tool.isEmpty {
            kinds = nil
        } else {
            guard let normalized = try? HVFMachineCachePolicy.normalizedTools([tool]) else {
                throw ConnectDecodeError(
                    code: .invalidArgument,
                    message:
                        "unknown tool '\(tool)' (known: \(HVFMachineCachePolicy.toolNames.joined(separator: ", ")))")
            }
            kinds = Set(normalized)
        }
    }

    func matches(_ unit: HVFCacheUnitUsage) -> Bool {
        (scope.isEmpty || unit.scope == scope) && (layer.isEmpty || unit.layer == layer)
            && (kinds.map { $0.contains(unit.kind) } ?? true)
    }
}

/// The runtime library's cache models as CacheService messages. Lossless
/// for everything REST encodes, so `ControlPlaneJSON` renders the REST body
/// back from them.
enum CacheProto {
    static func status(_ s: HVFCacheInspection) -> Micropod_V1_CacheStatus {
        .with {
            $0.root = s.root
            $0.mountPoint = s.mountPoint
            if let l0 = s.mountL0Point { $0.mountL0Point = l0 }
            if let policy = s.policy { $0.policy = Self.policy(policy) }
            $0.policyDigest = s.policyDigest
            $0.scopes = s.scopes.mapValues { units in .with { $0.units = units } }
            $0.units = (s.units ?? []).map(unit)
            if let t = s.totals { $0.totals = totals(t) }
            if let b = s.budget {
                $0.budget = .with {
                    $0.maxBytes = b.maxBytes
                    $0.minFreeBytes = b.minFreeBytes
                    $0.maxAgeDays = Int32(clamping: b.maxAgeDays)
                    if let pct = b.utilizationPct { $0.utilizationPct = pct }
                }
            }
            if let e = s.evictions {
                $0.evictions = .with {
                    $0.evictions = e.evictions
                    $0.evictedUnits = e.evictedUnits
                    $0.evictedFiles = e.evictedFiles
                    $0.evictedBytes = e.evictedBytes
                    if let at = e.lastSweepUnix { $0.lastSweepUnix = at }
                    if let why = e.lastSweepReason { $0.lastSweepReason = why }
                    if let byReason = e.byReason {
                        $0.byReason = byReason.mapValues { rc in
                            .with {
                                $0.units = rc.units
                                $0.files = rc.files
                                $0.bytes = rc.bytes
                            }
                        }
                    }
                    if let sf = e.shortfall {
                        $0.shortfall = .with {
                            $0.unix = sf.unix
                            $0.trigger = sf.trigger
                            $0.needBytes = sf.needBytes
                            $0.shortBytes = sf.shortBytes
                            $0.freeBytes = sf.freeBytes
                            $0.reserveBytes = sf.reserveBytes
                        }
                    }
                }
            }
            $0.discardedAtStart = s.discardedAtStart ?? []
            $0.keptAtStart = s.keptAtStart ?? []
            if let disk = s.cacheDisk {
                $0.cacheDisk = .with {
                    if let state = disk.state { $0.state = state }
                    if let device = disk.device { $0.device = device }
                    $0.mounted = disk.mounted
                    if let error = disk.mountInfoError { $0.mountInfoError = error }
                    if let size = disk.sizeBytes { $0.sizeBytes = size }
                    if let free = disk.freeBytes { $0.freeBytes = free }
                }
            }
            if let why = s.unavailable { $0.unavailable = why }
            if let m = s.metrics {
                $0.metrics = .with {
                    $0.attach = m.attach ?? [:]
                    $0.skip = m.skip ?? [:]
                    $0.janitorPasses = m.janitorPasses ?? [:]
                    if let v = m.janitorShortfalls { $0.janitorShortfalls = v }
                    if let v = m.probes { $0.probes = v }
                    if let v = m.probeFailures { $0.probeFailures = v }
                    if let v = m.pruneSkippedDirty { $0.pruneSkippedDirty = v }
                }
            }
            if let pressure = s.pressure { $0.pressure = Self.pressure(pressure) }
            $0.features = s.features ?? []
            if let v = s.liveTrim { $0.liveTrim = v }
            if let janitor = s.janitor { $0.janitor = Self.janitor(janitor) }
            if let sealed = s.sealed {
                $0.sealed = .with {
                    $0.mode = sealed.mode
                    if let why = sealed.modulesWhyNot { $0.modulesWhyNot = why }
                    if let q = sealed.queueDepth { $0.queueDepth = Int32(clamping: q) }
                    if let running = sealed.running { $0.running = running }
                    if let maxB = sealed.maxBytes { $0.maxBytes = maxB }
                    if let usedB = sealed.usedBytes { $0.usedBytes = usedB }
                    if let heldB = sealed.heldBytes { $0.heldBytes = heldB }
                    $0.overlay = sealed.overlay ?? [:]
                    $0.keys = (sealed.keys ?? []).map { k in
                        .with {
                            $0.key = k.key
                            if let ref = k.ref { $0.ref = ref }
                            if let imageID = k.imageID { $0.imageID = imageID }
                            $0.pinned = k.pinned
                            if let go = k.goVersion { $0.goVersion = go }
                            if let series = k.series {
                                $0.series = series.mapValues { sr in
                                    .with {
                                        if let cur = sr.current { $0.current = cur }
                                        if let pub = sr.published { $0.published = pub }
                                        if let files = sr.files { $0.files = files }
                                        if let bytes = sr.bytes { $0.bytes = bytes }
                                        $0.generations = sr.generations ?? []
                                        $0.held = sr.held ?? []
                                    }
                                }
                            }
                            $0.batches = (k.batches ?? []).map { b in
                                .with {
                                    $0.id = b.id
                                    $0.kind = b.kind
                                    $0.config = b.config
                                    $0.status = b.status
                                    if let scope = b.scope { $0.scope = scope }
                                    if let files = b.files { $0.files = files }
                                    if let bytes = b.bytes { $0.bytes = bytes }
                                    if let reason = b.reason { $0.reason = reason }
                                    if let cpu = b.cpuSeconds { $0.cpuSeconds = cpu }
                                    $0.errorCount = UInt32(clamping: b.errors?.count ?? 0)
                                }
                            }
                        }
                    }
                }
            }
        }
    }

    static func unit(_ u: HVFCacheUnitUsage) -> Micropod_V1_CacheUnit {
        .with {
            $0.scope = u.scope
            $0.kind = u.kind
            $0.unit = u.unit
            if let uid = u.uid { $0.uid = uid }
            $0.layer = u.layer
            $0.path = u.path
            $0.bytes = u.bytes
            $0.logicalBytes = u.logicalBytes
            $0.files = u.files
            $0.lastUsedUnix = u.lastUsedUnix
            $0.inUse = u.inUse
            if let dirty = u.dirty { $0.dirty = dirty }
            if let written = u.lastWrittenUnix { $0.lastWrittenUnix = written }
            if let cold = u.coldBytes { $0.coldBytes = cold }
            if let upper = u.viewUpperBytes { $0.viewUpperBytes = upper }
            if let cap = u.capBytes { $0.capBytes = cap }
            if let over = u.overCapBytes { $0.overCapBytes = over }
            if let protected = u.protected { $0.protected = protected }
            if let live = u.liveTrim { $0.liveTrim = live }
        }
    }

    static func setting(_ s: HVFMachineCachePolicy.EvictionSetting) -> Micropod_V1_CacheEvictionSetting {
        .with {
            $0.key = s.key
            $0.flag = s.flag
            $0.value = s.value
            $0.source = s.source
            $0.meaning = s.meaning
        }
    }

    static func eviction(_ e: HVFMachineCachePolicy.Eviction) -> Micropod_V1_CacheEvictionPolicy {
        .with {
            if let v = e.unitCapPct { $0.unitCapPct = Int32(clamping: v) }
            if let v = e.unitCapBytes { $0.unitCapBytes = v }
            if let v = e.lowWaterPct { $0.lowWaterPct = Int32(clamping: v) }
            if let v = e.targetFreeBytes { $0.targetFreeBytes = v }
            if let v = e.liveTrim { $0.liveTrim = v }
            if let v = e.liveTrimIdleSeconds { $0.liveTrimIdleSeconds = Int64(v) }
            if let v = e.intervalSeconds { $0.intervalSeconds = Int64(v) }
            if let v = e.passBudgetSeconds { $0.passBudgetSeconds = Int64(v) }
            if let v = e.capIdleSeconds { $0.capIdleSeconds = Int64(v) }
            $0.protectedScopes = e.protectedScopes ?? []
            $0.scopes = (e.scopes ?? [:]).mapValues { o in
                .with {
                    if let cap = o.capBytes { $0.capBytes = cap }
                    if let p = o.priority { $0.priority = Int32(clamping: p) }
                }
            }
            $0.tools = (e.tools ?? [:]).mapValues { o in
                .with {
                    if let cap = o.capBytes { $0.capBytes = cap }
                    if let live = o.liveTrim { $0.liveTrim = live }
                }
            }
            if !e.extra.isEmpty { $0.extra = ControlPlaneJSON.structValue(e.extra) }
        }
    }

    static func pressure(_ p: HVFCachePressure) -> Micropod_V1_CachePressure {
        .with {
            $0.state = p.state
            $0.reason = p.reason ?? ""
            $0.totalBytes = p.totalBytes
            $0.freeBytes = p.freeBytes
            $0.criticalFreeBytes = p.criticalFreeBytes
            $0.warnFreeBytes = p.warnFreeBytes
            $0.storesBytes = p.storesBytes
            if let ceiling = p.ceilingBytes { $0.ceilingBytes = ceiling }
            $0.reclaimableBytes = p.reclaimableBytes
            $0.pinnedBytes = p.pinnedBytes
            $0.pinnedByReason = p.pinnedByReason ?? [:]
            $0.pinned = (p.pinned ?? []).map { pin in
                .with {
                    $0.scope = pin.scope
                    $0.unit = pin.unit
                    $0.bytes = pin.bytes
                    $0.reason = pin.reason
                    $0.why = pin.why ?? ""
                    if let h = pin.holders {
                        $0.holders = .with {
                            $0.total = UInt32(clamping: h.total)
                            $0.containers = UInt32(clamping: h.containers)
                            $0.views = UInt32(clamping: h.views)
                            $0.direct = UInt32(clamping: h.direct)
                            $0.readOnly = UInt32(clamping: h.readOnly)
                            $0.foreign = UInt32(clamping: h.foreign)
                        }
                    }
                    $0.containers = (pin.containers ?? []).map { c in
                        .with {
                            $0.id = c.id
                            $0.name = c.name
                            $0.createdUnix = c.createdUnix
                            $0.owner = c.owner ?? ""
                        }
                    }
                    $0.moreContainers = UInt32(clamping: pin.moreContainers ?? 0)
                }
            }
            $0.needBytes = p.needBytes ?? 0
            $0.stuck = p.stuck
            $0.measuredUnix = p.measuredUnix
            $0.features = p.features ?? []
            if let v = p.liveTrim { $0.liveTrim = v }
        }
    }

    static func janitorPass(_ r: HVFCacheJanitorPass) -> Micropod_V1_CacheJanitorPass {
        .with {
            $0.unix = r.unix
            $0.trigger = r.trigger
            $0.durationMs = r.durationMs
            if let v = r.targetFreeBytes { $0.targetFreeBytes = v }
            if let v = r.targetStoresBytes { $0.targetStoresBytes = v }
            $0.freedBytes = r.freedBytes
            $0.freedFiles = r.freedFiles
            $0.liveTrimmedBytes = r.liveTrimmedBytes ?? 0
            $0.units = r.units
            $0.skipped = (r.skipped ?? [:]).mapValues(reasonCount)
            $0.shortBytes = r.shortBytes ?? 0
            if let v = r.stoppedBy { $0.stoppedBy = v }
            $0.freeAfterBytes = r.freeAfterBytes
            $0.reclaimedBytes = r.reclaimedBytes ?? 0
        }
    }

    static func janitor(_ j: HVFCacheJanitorState) -> Micropod_V1_CacheJanitor {
        .with {
            $0.intervalSeconds = j.intervalSeconds
            $0.passBudgetSeconds = j.passBudgetSeconds
            if let next = j.nextRunUnix { $0.nextRunUnix = next }
            $0.running = j.running
            if let last = j.last { $0.last = janitorPass(last) }
            $0.recent = (j.recent ?? []).map(janitorPass)
            if let r = j.lastReclaim {
                $0.lastReclaim = .with {
                    $0.unix = r.unix
                    $0.trigger = r.trigger
                    $0.discardedBytes = r.discardedBytes
                    $0.disks = (r.disks ?? []).map(diskReclaim)
                }
            }
        }
    }

    static func diskReclaim(_ d: HVFCacheDiskReclaim) -> Micropod_V1_CacheDiskReclaim {
        .with {
            $0.disk = d.disk
            $0.path = d.path
            $0.discardedBytes = d.discardedBytes
            $0.ranges = Int32(clamping: d.ranges)
            $0.durationMs = d.durationMs
            $0.complete = d.complete
            $0.error = d.error ?? ""
            $0.unsupported = d.unsupported ?? false
        }
    }

    static func reclaim(_ r: HVFCacheReclaimResult) -> Micropod_V1_ReclaimCacheDisksResponse {
        .with {
            $0.discardedBytes = r.discardedBytes
            $0.disks = r.disks.map(diskReclaim)
        }
    }

    static func reasonCount(_ rc: HVFCacheEvictionSummary.ReasonCount) -> Micropod_V1_CacheEvictionReasonCount {
        .with {
            $0.units = rc.units
            $0.files = rc.files
            $0.bytes = rc.bytes
        }
    }

    static func unitExplain(_ e: HVFCacheUnitExplain) -> Micropod_V1_CacheUnitExplain {
        .with {
            $0.usage = unit(e.usage)
            $0.evictable = e.evictable
            $0.summary = e.summary
            $0.reasons = e.reasons
            $0.liveTrimKind = e.liveTrim.kind
            $0.liveTrimKindWhy = e.liveTrim.kindWhy
            $0.liveTrimPolicy = e.liveTrim.policy
            $0.liveTrimPolicyWhy = e.liveTrim.policyWhy ?? ""
            $0.liveTrimIdleSeconds = e.liveTrim.idleSeconds
            if let g = e.liveTrim.gate {
                $0.liveTrimGate = .with {
                    $0.ok = g.ok
                    $0.why = g.why ?? ""
                    $0.holders = Int32(clamping: g.holders)
                    $0.direct = Int32(clamping: g.direct ?? 0)
                    $0.views = Int32(clamping: g.views ?? 0)
                    $0.readOnly = Int32(clamping: g.readOnly ?? 0)
                    $0.foreign = Int32(clamping: g.foreign ?? 0)
                }
            }
            $0.capFrom = e.capFrom ?? ""
            $0.protectedBy = e.protectedBy ?? ""
            $0.priority = Int32(clamping: e.priority)
            if let cap = e.scopeCapBytes { $0.scopeCapBytes = cap }
            $0.ageEvictable = e.ageEvictable ?? false
            $0.maxAgeDays = Int32(clamping: e.maxAgeDays ?? 0)
        }
    }

    static func totals(_ t: HVFCacheTotals) -> Micropod_V1_CacheTotals {
        .with {
            $0.totalBytes = t.totalBytes
            $0.logicalBytes = t.logicalBytes
            $0.totalFiles = t.totalFiles
            $0.scopeCount = Int32(clamping: t.scopeCount)
            $0.unitCount = Int32(clamping: t.unitCount)
            $0.inUseCount = Int32(clamping: t.inUseCount)
            $0.l0Bytes = t.l0Bytes
            $0.l1Bytes = t.l1Bytes
            if let dirty = t.dirtyCount { $0.dirtyCount = Int32(clamping: dirty) }
            if let upper = t.viewUpperBytes { $0.viewUpperBytes = upper }
        }
    }

    static func policy(_ p: HVFMachineCachePolicy) -> Micropod_V1_CachePolicy {
        .with {
            $0.version = Int32(clamping: p.version)
            $0.mode = p.mode.rawValue
            $0.defaultScope = p.defaultScope
            $0.allowedScopes = p.allowedScopes
            $0.tools = p.tools
            $0.goTrimpath = p.goTrimpath
            $0.pnpmLegacyEnv = p.pnpmLegacyEnv
            $0.sharedL0 = p.sharedL0
            if let trust = p.defaultTrust { $0.defaultTrust = trust.rawValue }
            $0.proxyUntrusted = p.proxyUntrusted
            if let socket = p.dockerSocket { $0.dockerSocket = socket.rawValue }
            if let limits = p.defaultLimits { $0.defaultLimits = limits.rawValue }
            if let names = p.imageNames { $0.imageNames = names.rawValue }
            if let proxy = p.goProxy { $0.goProxy = proxy }
            if let registry = p.npmRegistry { $0.npmRegistry = registry }
            if let bytes = p.maxBytes { $0.maxBytes = bytes }
            if let days = p.maxAgeDays { $0.maxAgeDays = Int32(clamping: days) }
            if let free = p.minFreeBytes { $0.minFreeBytes = free }
            $0.buildkit = .with {
                $0.registerBuildx = p.buildkit.registerBuildx
                if !p.buildkit.extra.isEmpty { $0.extra = ControlPlaneJSON.structValue(p.buildkit.extra) }
            }
            // Decoding keeps only the keys it does not know in `extra`.
            if !p.extra.isEmpty { $0.extra = ControlPlaneJSON.structValue(p.extra) }
            if let e = p.eviction, !e.isEmpty { $0.eviction = eviction(e) }
            if let bytes = p.ephemeralServiceTmpfsBytes, bytes > 0 { $0.ephemeralServiceTmpfsBytes = bytes }
            if let sg = p.sealedGo { $0.sealedGo = sealedGo(sg) }
        }
    }

    static func sealedGo(_ s: HVFMachineCachePolicy.SealedGo) -> Micropod_V1_CacheSealedGoPolicy {
        .with {
            $0.mode = s.mode.rawValue
            $0.toolchains = s.toolchains
            $0.configs = s.configs ?? []
            if let v = s.maxBytes { $0.maxBytes = v }
            if let v = s.scopeQuotaBytes { $0.scopeQuotaBytes = v }
            if let v = s.seedCPUs { $0.seedCpus = Int32(clamping: v) }
            if let v = s.seedIdleBusyCPUs { $0.seedIdleBusyCpus = Int32(clamping: v) }
            if let v = s.seedFreezeBusyCPUs { $0.seedFreezeBusyCpus = Int32(clamping: v) }
            if let v = s.seedsPerHour { $0.seedsPerHour = Int32(clamping: v) }
            if let v = s.seedsPerScopeHour { $0.seedsPerScopeHour = Int32(clamping: v) }
            if !s.extra.isEmpty { $0.extra = ControlPlaneJSON.structValue(s.extra) }
        }
    }

    static func recommendations(_ r: HVFRecommendationsReport) -> Micropod_V1_CacheRecommendations {
        .with {
            $0.generatedAt = r.generatedAt
            $0.score = Int32(clamping: r.score)
            $0.activeAccelerators = r.activeAccelerators.map { a in
                .with {
                    $0.id = a.id
                    $0.title = a.title
                    $0.status = a.status
                    $0.detail = a.detail
                }
            }
            $0.recommendations = r.recommendations.map { rec in
                .with {
                    $0.id = rec.id
                    $0.category = rec.category
                    $0.impact = rec.impact
                    $0.title = rec.title
                    $0.summary = rec.summary
                    $0.current = rec.current
                    $0.recommended = rec.recommended
                    $0.evidence = rec.evidence ?? []
                    if let cmd = rec.command { $0.command = cmd }
                    $0.affected = rec.affected ?? []
                }
            }
            $0.versionGroups = r.versionGroups.map { g in
                .with {
                    $0.ecosystem = g.ecosystem
                    $0.dominantVersion = g.dominantVersion
                    $0.fragmented = g.fragmented
                    $0.versions = g.versions.map { row in
                        .with {
                            $0.version = row.version
                            $0.count = Int32(clamping: row.count)
                            $0.images = row.images ?? []
                        }
                    }
                }
            }
        }
    }

    static func staleVolumeRow(_ v: HVFStaleVolumeRow) -> Micropod_V1_StaleVolumeRow {
        .with {
            $0.name = v.name
            $0.sizeBytes = v.sizeBytes
            $0.sizeCached = v.sizeCached
            $0.unusedSeconds = v.unusedSeconds
            $0.useCount = v.useCount
            if let created = v.createdAt { $0.createdAt = created }
            if let active = v.lastActiveAt { $0.lastActiveAt = active }
            $0.reusableCache = v.reusableCache
            $0.labels = v.labels ?? [:]
        }
    }

    static func staleVolumes(_ r: HVFStaleVolumesReport) -> Micropod_V1_StaleVolumesReport {
        .with {
            $0.unusedForSeconds = r.unusedForSeconds
            $0.unreferencedNamed = Int32(clamping: r.unreferencedNamed)
            $0.staleCount = Int32(clamping: r.staleCount)
            $0.staleBytes = r.staleBytes
            $0.reusableCacheCount = Int32(clamping: r.reusableCacheCount)
            $0.reusableCacheBytes = r.reusableCacheBytes
            $0.recentCount = Int32(clamping: r.recentCount)
            $0.recentBytes = r.recentBytes
            $0.stale = r.stale.map(staleVolumeRow)
            $0.reusableCaches = r.reusableCaches.map(staleVolumeRow)
        }
    }

    static func pruneStaleVolumes(_ r: HVFStaleVolumesPruneResult) -> Micropod_V1_PruneStaleVolumesResponse {
        .with {
            $0.dryRun = r.dryRun
            $0.unusedForSeconds = r.unusedForSeconds
            $0.keepCaches = r.keepCaches
            $0.pruned = r.pruned.map(staleVolumeRow)
            $0.reclaimedBytes = r.reclaimedBytes
            $0.keptReusableCaches = Int32(clamping: r.keptReusableCaches)
            $0.keptReusableBytes = r.keptReusableBytes
        }
    }

    static func dedupe(_ d: HVFCacheDedupeSample) -> Micropod_V1_CacheDedupeSample {
        .with {
            $0.scopesSampled = d.scopesSampled
            $0.bucketsSampled = Int32(clamping: d.bucketsSampled)
            $0.totalObjects = d.totalObjects
            $0.uniqueObjects = d.uniqueObjects
            $0.duplicateObjects = d.duplicateObjects
            $0.duplicateBytes = d.duplicateBytes
            $0.estimatedFullDuplicateBytes = d.estimatedFullDuplicateBytes
        }
    }

    static func prune(_ r: HVFCachePruneResult) -> Micropod_V1_PruneCachesResponse {
        .with {
            $0.dryRun = r.dryRun
            $0.reason = r.reason
            $0.freedBytes = r.freedBytes
            $0.freedFiles = r.freedFiles
            $0.evictedUnits = r.evictedUnits
            $0.skippedInUse = r.skippedInUse
            $0.beforeBytes = r.beforeBytes
            $0.afterBytes = r.afterBytes
            $0.actions = r.actions.map { a in
                .with {
                    $0.scope = a.scope
                    $0.unit = a.unit
                    $0.action = a.action
                    if let files = a.files { $0.files = files }
                    $0.bytes = a.bytes
                    if let reason = a.reason { $0.reason = reason }
                    if let pin = a.pin { $0.pin = pin }
                    if let why = a.why { $0.why = why }
                }
            }
            if let dirty = r.skippedDirty { $0.skippedDirty = dirty }
            if let v = r.liveTrimmedBytes { $0.liveTrimmedBytes = v }
            if let v = r.liveTrimmedFiles { $0.liveTrimmedFiles = v }
            if let v = r.skippedProtected { $0.skippedProtected = v }
            $0.skipped = (r.skipped ?? [:]).mapValues(reasonCount)
            if let v = r.needBytes { $0.needBytes = v }
            if let v = r.shortBytes { $0.shortBytes = v }
            if let v = r.targetFreeBytes { $0.targetFreeBytes = v }
            if let v = r.stoppedBy { $0.stoppedBy = v }
            if let v = r.targetReached { $0.targetReached = v }
        }
    }

    static func explain(_ e: HVFContainerCacheExplain) -> Micropod_V1_ContainerCacheExplain {
        .with {
            $0.containerID = e.containerId
            $0.containerName = e.containerName
            $0.image = e.image
            $0.state = e.state
            guard let c = e.cache else { return }
            $0.cache = .with {
                if let scope = c.scope { $0.scope = scope }
                if let uid = c.uid { $0.uid = uid }
                if let gid = c.gid { $0.gid = gid }
                if let home = c.home { $0.home = home }
                if let reason = c.reason { $0.reason = reason }
                if let digest = c.policyDigest { $0.policyDigest = digest }
                if let tools = c.tools {
                    $0.toolsReported = true
                    $0.tools = tools.mapValues { t in
                        .with {
                            $0.mode = t.mode
                            if let path = t.path { $0.path = path }
                            if let reason = t.reason { $0.reason = reason }
                            if let layer = t.layer { $0.layer = layer }
                            if let scope = t.scope { $0.scope = scope }
                            if let access = t.access { $0.access = access }
                        }
                    }
                }
                if let trust = c.trust { $0.trust = trust }
                if let from = c.trustFrom { $0.trustFrom = from }
                if let proxy = c.proxy {
                    $0.proxyReported = true
                    $0.proxy = proxy
                }
            }
        }
    }
}
