import Foundation
import SwiftProtobuf

/// The REST JSON shape of the control-plane messages (CacheService,
/// RigService, TelemetryService, the sandbox and runtime-dependency
/// reports), for a client that reads them over binary Connect but shows
/// what the REST twin shows — the MCP server. Each rendering carries the
/// keys and value types of the REST route's body: present where REST
/// writes them, absent where REST leaves an unset optional out, numbers as
/// JSON numbers (never proto-JSON's quoted 64-bit integers), false and zero
/// kept. MicropodAPITests checks every one against its REST route.
public enum ControlPlaneJSON {
    /// `object` as text, keys sorted, slashes unescaped (as REST writes them).
    public static func text(_ object: Any) -> String {
        guard JSONSerialization.isValidJSONObject(object),
            let data = try? JSONSerialization.data(
                withJSONObject: object, options: [.sortedKeys, .withoutEscapingSlashes])
        else { return "{}" }
        return String(decoding: data, as: UTF8.self)
    }

    /// Pretty-printed `text(_:)`.
    public static func prettyText(_ object: Any) -> String {
        guard JSONSerialization.isValidJSONObject(object),
            let data = try? JSONSerialization.data(
                withJSONObject: object, options: [.sortedKeys, .withoutEscapingSlashes, .prettyPrinted])
        else { return "{}" }
        return String(decoding: data, as: UTF8.self)
    }

    // MARK: JSON values

    /// A JSON value as `google.protobuf.Value` (numbers are doubles in both).
    public static func value(_ json: JSONValue) -> Google_Protobuf_Value {
        switch json {
        case .string(let text): return Google_Protobuf_Value(stringValue: text)
        case .number(let number): return Google_Protobuf_Value(numberValue: number)
        case .bool(let flag): return Google_Protobuf_Value(boolValue: flag)
        case .null: return Google_Protobuf_Value(nilLiteral: ())
        case .array(let items): return Google_Protobuf_Value(listValue: .init(values: items.map(value)))
        case .object(let fields): return Google_Protobuf_Value(structValue: structValue(fields))
        }
    }

    public static func structValue(_ fields: [String: JSONValue]) -> Google_Protobuf_Struct {
        Google_Protobuf_Struct(fields: fields.mapValues(value))
    }

    /// `google.protobuf.Value` back as a JSON value.
    public static func jsonValue(_ value: Google_Protobuf_Value) -> JSONValue {
        switch value.kind {
        case .stringValue(let text): return .string(text)
        case .numberValue(let number): return .number(number)
        case .boolValue(let flag): return .bool(flag)
        case .nullValue, nil: return .null
        case .listValue(let list): return .array(list.values.map(jsonValue))
        case .structValue(let object): return .object(object.fields.mapValues(jsonValue))
        }
    }

    public static func jsonFields(_ value: Google_Protobuf_Struct) -> [String: JSONValue] {
        value.fields.mapValues(jsonValue)
    }

    /// A JSON value as a Foundation object for JSONSerialization.
    public static func foundation(_ json: JSONValue) -> Any {
        switch json {
        case .string(let text): return text
        case .number(let number):
            // An integral double prints as an integer, as JSONEncoder writes it.
            if number.rounded() == number, abs(number) < 9.007_199_254_740_992e15 { return Int64(number) }
            return number
        case .bool(let flag): return flag
        case .null: return NSNull()
        case .array(let items): return items.map(foundation)
        case .object(let fields): return fields.mapValues(foundation)
        }
    }

    // MARK: Caches

    /// `HVFMachineCachePolicy.encode(to:)`: off flags and unset limits are
    /// left out; unknown keys follow at the top level.
    public static func policy(_ p: Micropod_V1_CachePolicy) -> [String: Any] {
        var out: [String: Any] = [:]
        for (key, value) in p.extra.fields { out[key] = foundation(jsonValue(value)) }
        out["version"] = Int(p.version)
        out["mode"] = p.mode
        out["defaultScope"] = p.defaultScope
        out["allowedScopes"] = p.allowedScopes
        out["tools"] = p.tools
        out["goTrimpath"] = p.goTrimpath
        out["pnpmLegacyEnv"] = p.pnpmLegacyEnv
        if p.sharedL0 { out["sharedL0"] = true }
        if p.hasGoProxy, !p.goProxy.isEmpty { out["goProxy"] = p.goProxy }
        if p.hasNpmRegistry, !p.npmRegistry.isEmpty { out["npmRegistry"] = p.npmRegistry }
        if p.hasMaxBytes, p.maxBytes > 0 { out["maxBytes"] = p.maxBytes }
        if p.hasMaxAgeDays, p.maxAgeDays > 0 { out["maxAgeDays"] = Int(p.maxAgeDays) }
        if p.hasMinFreeBytes, p.minFreeBytes > 0 { out["minFreeBytes"] = p.minFreeBytes }
        if p.hasDefaultTrust { out["defaultTrust"] = p.defaultTrust }
        if p.proxyUntrusted { out["proxyUntrusted"] = true }
        if p.hasDockerSocket { out["dockerSocket"] = p.dockerSocket }
        if p.hasDefaultLimits { out["defaultLimits"] = p.defaultLimits }
        if p.hasImageNames { out["imageNames"] = p.imageNames }
        if p.hasImageNamesApplied { out["imageNamesApplied"] = p.imageNamesApplied }
        if p.hasEphemeralServiceTmpfsBytes, p.ephemeralServiceTmpfsBytes > 0 {
            out["ephemeralServiceTmpfsBytes"] = p.ephemeralServiceTmpfsBytes
        }
        if p.hasSealedGo { out["sealedGo"] = sealedGoPolicy(p.sealedGo) }
        if p.hasEviction { out["eviction"] = eviction(p.eviction) }
        if !p.evictionSettings.isEmpty {
            out["evictionSettings"] = p.evictionSettings.map { s -> [String: Any] in
                ["key": s.key, "flag": s.flag, "value": s.value, "source": s.source, "meaning": s.meaning]
            }
        }
        var buildkit: [String: Any] = [:]
        for (key, value) in p.buildkit.extra.fields { buildkit[key] = foundation(jsonValue(value)) }
        buildkit["registerBuildx"] = p.buildkit.registerBuildx
        out["buildkit"] = buildkit
        return out
    }

    /// machine.json `cache.sealedGo` (`HVFMachineCachePolicy.SealedGo`).
    public static func sealedGoPolicy(_ s: Micropod_V1_CacheSealedGoPolicy) -> [String: Any] {
        var out: [String: Any] = [:]
        for (key, value) in s.extra.fields { out[key] = foundation(jsonValue(value)) }
        out["mode"] = s.mode.isEmpty ? "off" : s.mode
        if !s.toolchains.isEmpty { out["toolchains"] = s.toolchains }
        if !s.configs.isEmpty { out["configs"] = s.configs }
        if s.hasMaxBytes { out["maxBytes"] = s.maxBytes }
        if s.hasScopeQuotaBytes { out["scopeQuotaBytes"] = s.scopeQuotaBytes }
        if s.hasSeedCpus { out["seedCPUs"] = Int(s.seedCpus) }
        if s.hasSeedIdleBusyCpus { out["seedIdleBusyCPUs"] = Int(s.seedIdleBusyCpus) }
        if s.hasSeedFreezeBusyCpus { out["seedFreezeBusyCPUs"] = Int(s.seedFreezeBusyCpus) }
        if s.hasSeedsPerHour { out["seedsPerHour"] = Int(s.seedsPerHour) }
        if s.hasSeedsPerScopeHour { out["seedsPerScopeHour"] = Int(s.seedsPerScopeHour) }
        return out
    }

    public static func unit(_ u: Micropod_V1_CacheUnit) -> [String: Any] {
        var out: [String: Any] = [
            "scope": u.scope, "kind": u.kind, "unit": u.unit, "layer": u.layer, "path": u.path, "bytes": u.bytes,
            "logicalBytes": u.logicalBytes, "files": u.files, "lastUsedUnix": u.lastUsedUnix, "inUse": u.inUse,
        ]
        if u.hasUid { out["uid"] = u.uid }
        if u.hasDirty { out["dirty"] = u.dirty }
        if u.hasLastWrittenUnix { out["lastWrittenUnix"] = u.lastWrittenUnix }
        if u.hasColdBytes { out["coldBytes"] = u.coldBytes }
        if u.hasViewUpperBytes { out["viewUpperBytes"] = u.viewUpperBytes }
        if u.hasCapBytes { out["capBytes"] = u.capBytes }
        if u.hasOverCapBytes { out["overCapBytes"] = u.overCapBytes }
        if u.hasProtected { out["protected"] = u.protected }
        if u.hasLiveTrim { out["liveTrim"] = u.liveTrim }
        return out
    }

    public static func totals(_ t: Micropod_V1_CacheTotals) -> [String: Any] {
        var out: [String: Any] = [
            "totalBytes": t.totalBytes, "logicalBytes": t.logicalBytes, "totalFiles": t.totalFiles,
            "scopeCount": Int(t.scopeCount), "unitCount": Int(t.unitCount), "inUseCount": Int(t.inUseCount),
            "l0Bytes": t.l0Bytes, "l1Bytes": t.l1Bytes,
        ]
        if t.hasDirtyCount { out["dirtyCount"] = Int(t.dirtyCount) }
        if t.hasViewUpperBytes { out["viewUpperBytes"] = t.viewUpperBytes }
        return out
    }

    public static func budget(_ b: Micropod_V1_CacheBudget) -> [String: Any] {
        var out: [String: Any] = [
            "maxBytes": b.maxBytes, "minFreeBytes": b.minFreeBytes, "maxAgeDays": Int(b.maxAgeDays),
        ]
        if b.hasUtilizationPct { out["utilizationPct"] = b.utilizationPct }
        return out
    }

    public static func evictions(_ e: Micropod_V1_CacheEvictions) -> [String: Any] {
        var out: [String: Any] = [
            "evictions": e.evictions, "evictedUnits": e.evictedUnits, "evictedFiles": e.evictedFiles,
            "evictedBytes": e.evictedBytes,
        ]
        if e.hasLastSweepUnix { out["lastSweepUnix"] = e.lastSweepUnix }
        if e.hasLastSweepReason { out["lastSweepReason"] = e.lastSweepReason }
        if !e.byReason.isEmpty {
            out["byReason"] = e.byReason.mapValues { rc -> [String: Any] in
                ["units": rc.units, "files": rc.files, "bytes": rc.bytes]
            }
        }
        if e.hasShortfall {
            let sf = e.shortfall
            out["shortfall"] = [
                "unix": sf.unix, "trigger": sf.trigger, "needBytes": sf.needBytes,
                "shortBytes": sf.shortBytes, "freeBytes": sf.freeBytes, "reserveBytes": sf.reserveBytes,
            ]
        }
        return out
    }

    public static func cacheMetrics(_ m: Micropod_V1_CacheMetrics) -> [String: Any] {
        var out: [String: Any] = [:]
        if !m.attach.isEmpty { out["cache_attach"] = m.attach }
        if !m.skip.isEmpty { out["cache_skip"] = m.skip }
        if !m.janitorPasses.isEmpty { out["cache_janitor_passes"] = m.janitorPasses }
        if m.hasJanitorShortfalls { out["cache_janitor_shortfalls"] = m.janitorShortfalls }
        if m.hasProbes { out["cache_probes"] = m.probes }
        if m.hasProbeFailures { out["cache_probe_failures"] = m.probeFailures }
        if m.hasPruneSkippedDirty { out["cache_prune_skipped_dirty"] = m.pruneSkippedDirty }
        return out
    }

    public static func sealed(_ s: Micropod_V1_SealedGoStatus) -> [String: Any] {
        var out: [String: Any] = ["mode": s.mode]
        if s.hasModulesWhyNot { out["modulesWhyNot"] = s.modulesWhyNot }
        if s.hasQueueDepth { out["queueDepth"] = Int(s.queueDepth) }
        if s.hasRunning { out["running"] = s.running }
        if s.hasMaxBytes { out["maxBytes"] = s.maxBytes }
        if s.hasUsedBytes { out["usedBytes"] = s.usedBytes }
        if s.hasHeldBytes { out["heldBytes"] = s.heldBytes }
        if !s.overlay.isEmpty { out["overlay"] = s.overlay }
        if !s.keys.isEmpty {
            out["keys"] = s.keys.map { k -> [String: Any] in
                var ko: [String: Any] = ["key": k.key, "pinned": k.pinned]
                if k.hasRef { ko["ref"] = k.ref }
                if k.hasImageID { ko["imageID"] = k.imageID }
                if k.hasGoVersion { ko["goVersion"] = k.goVersion }
                if !k.series.isEmpty {
                    ko["series"] = k.series.mapValues { sr -> [String: Any] in
                        var so: [String: Any] = [:]
                        if sr.hasCurrent { so["current"] = sr.current }
                        if sr.hasPublished { so["published"] = sr.published }
                        if sr.hasFiles { so["files"] = sr.files }
                        if sr.hasBytes { so["bytes"] = sr.bytes }
                        if !sr.generations.isEmpty { so["generations"] = sr.generations }
                        if !sr.held.isEmpty { so["held"] = sr.held }
                        return so
                    }
                }
                if !k.batches.isEmpty {
                    ko["batches"] = k.batches.map { b -> [String: Any] in
                        var bo: [String: Any] = [
                            "id": b.id, "kind": b.kind, "config": b.config, "status": b.status,
                            "errorCount": Int(b.errorCount),
                        ]
                        if b.hasScope { bo["scope"] = b.scope }
                        if b.hasFiles { bo["files"] = b.files }
                        if b.hasBytes { bo["bytes"] = b.bytes }
                        if b.hasReason { bo["reason"] = b.reason }
                        if b.hasCpuSeconds { bo["cpuSeconds"] = b.cpuSeconds }
                        return bo
                    }
                }
                return ko
            }
        }
        return out
    }

    public static func cacheDisk(_ d: Micropod_V1_CacheDisk) -> [String: Any] {
        var out: [String: Any] = ["mounted": d.mounted]
        if d.hasState { out["state"] = d.state }
        if d.hasDevice { out["device"] = d.device }
        if d.hasMountInfoError { out["mountInfoError"] = d.mountInfoError }
        if d.hasSizeBytes { out["sizeBytes"] = d.sizeBytes }
        if d.hasFreeBytes { out["freeBytes"] = d.freeBytes }
        return out
    }

    /// GET /v1/caches.
    public static func status(_ s: Micropod_V1_CacheStatus) -> [String: Any] {
        var out: [String: Any] = [
            "root": s.root, "mountPoint": s.mountPoint, "policyDigest": s.policyDigest,
            "scopes": s.scopes.mapValues(\.units), "units": s.units.map(unit),
        ]
        if s.hasMountL0Point { out["mountL0Point"] = s.mountL0Point }
        if s.hasPolicy { out["policy"] = policy(s.policy) }
        if s.hasTotals { out["totals"] = totals(s.totals) }
        if s.hasBudget { out["budget"] = budget(s.budget) }
        if s.hasEvictions { out["evictions"] = evictions(s.evictions) }
        if !s.discardedAtStart.isEmpty { out["discardedAtStart"] = s.discardedAtStart }
        if !s.keptAtStart.isEmpty { out["keptAtStart"] = s.keptAtStart }
        if s.hasCacheDisk { out["cacheDisk"] = cacheDisk(s.cacheDisk) }
        if s.hasUnavailable { out["unavailable"] = s.unavailable }
        if s.hasMetrics { out["metrics"] = cacheMetrics(s.metrics) }
        if s.hasSealed { out["sealed"] = sealed(s.sealed) }
        if s.hasPressure { out["pressure"] = pressure(s.pressure) }
        if s.hasJanitor { out["janitor"] = janitor(s.janitor) }
        if !s.features.isEmpty { out["features"] = s.features }
        if !s.liveTrim.isEmpty { out["liveTrim"] = s.liveTrim }
        return out
    }

    /// machine.json `cache.eviction` (`HVFMachineCachePolicy.Eviction`):
    /// only what is set, unknown keys at the top.
    public static func eviction(_ e: Micropod_V1_CacheEvictionPolicy) -> [String: Any] {
        var out: [String: Any] = [:]
        for (key, value) in e.extra.fields { out[key] = foundation(jsonValue(value)) }
        if e.hasUnitCapPct { out["unitCapPct"] = Int(e.unitCapPct) }
        if e.hasUnitCapBytes { out["unitCapBytes"] = e.unitCapBytes }
        if e.hasLowWaterPct { out["lowWaterPct"] = Int(e.lowWaterPct) }
        if e.hasTargetFreeBytes { out["targetFreeBytes"] = e.targetFreeBytes }
        if e.hasLiveTrim { out["liveTrim"] = e.liveTrim }
        if e.hasLiveTrimIdleSeconds { out["liveTrimIdleSeconds"] = e.liveTrimIdleSeconds }
        if e.hasIntervalSeconds { out["intervalSeconds"] = e.intervalSeconds }
        if e.hasPassBudgetSeconds { out["passBudgetSeconds"] = e.passBudgetSeconds }
        if e.hasCapIdleSeconds { out["capIdleSeconds"] = e.capIdleSeconds }
        if !e.protectedScopes.isEmpty { out["protectedScopes"] = e.protectedScopes }
        if !e.scopes.isEmpty {
            out["scopes"] = e.scopes.mapValues { o -> [String: Any] in
                var scope: [String: Any] = [:]
                if o.hasCapBytes { scope["capBytes"] = o.capBytes }
                if o.hasPriority { scope["priority"] = Int(o.priority) }
                return scope
            }
        }
        if !e.tools.isEmpty {
            out["tools"] = e.tools.mapValues { o -> [String: Any] in
                var tool: [String: Any] = [:]
                if o.hasCapBytes { tool["capBytes"] = o.capBytes }
                if o.hasLiveTrim { tool["liveTrim"] = o.liveTrim }
                return tool
            }
        }
        return out
    }

    /// GET /v1/caches/pressure (and `pressure` in GET /v1/caches).
    public static func pressure(_ p: Micropod_V1_CachePressure) -> [String: Any] {
        var out: [String: Any] = [
            "state": p.state, "totalBytes": p.totalBytes, "freeBytes": p.freeBytes,
            "criticalFreeBytes": p.criticalFreeBytes, "warnFreeBytes": p.warnFreeBytes, "storesBytes": p.storesBytes,
            "reclaimableBytes": p.reclaimableBytes, "pinnedBytes": p.pinnedBytes, "stuck": p.stuck,
            "measuredUnix": p.measuredUnix,
        ]
        if !p.reason.isEmpty { out["reason"] = p.reason }
        if p.hasCeilingBytes { out["ceilingBytes"] = p.ceilingBytes }
        if !p.pinnedByReason.isEmpty { out["pinnedByReason"] = p.pinnedByReason }
        if !p.pinned.isEmpty {
            out["pinned"] = p.pinned.map { pin -> [String: Any] in
                var item: [String: Any] = [
                    "scope": pin.scope, "unit": pin.unit, "bytes": pin.bytes, "reason": pin.reason,
                ]
                if !pin.why.isEmpty { item["why"] = pin.why }
                // pinned-holders: who holds a unit in use; absent from guests
                // before it, as for a unit nothing holds.
                if pin.hasHolders {
                    let h = pin.holders
                    item["holders"] = [
                        "total": h.total, "containers": h.containers, "views": h.views, "direct": h.direct,
                        "readOnly": h.readOnly, "foreign": h.foreign,
                    ]
                }
                if !pin.containers.isEmpty {
                    item["containers"] = pin.containers.map { c -> [String: Any] in
                        var container: [String: Any] = ["id": c.id, "name": c.name, "createdUnix": c.createdUnix]
                        if !c.owner.isEmpty { container["owner"] = c.owner }
                        return container
                    }
                }
                if pin.moreContainers > 0 { item["moreContainers"] = pin.moreContainers }
                return item
            }
        }
        if p.needBytes > 0 { out["needBytes"] = p.needBytes }
        if !p.features.isEmpty { out["features"] = p.features }
        if !p.liveTrim.isEmpty { out["liveTrim"] = p.liveTrim }
        return out
    }

    /// One janitor pass (`janitor.recent`).
    public static func janitorPass(_ r: Micropod_V1_CacheJanitorPass) -> [String: Any] {
        var out: [String: Any] = [
            "unix": r.unix, "trigger": r.trigger, "durationMs": r.durationMs, "freedBytes": r.freedBytes,
            "freedFiles": r.freedFiles, "units": r.units, "freeAfterBytes": r.freeAfterBytes,
        ]
        if r.hasTargetFreeBytes { out["targetFreeBytes"] = r.targetFreeBytes }
        if r.hasTargetStoresBytes { out["targetStoresBytes"] = r.targetStoresBytes }
        if r.liveTrimmedBytes > 0 { out["liveTrimmedBytes"] = r.liveTrimmedBytes }
        if !r.skipped.isEmpty { out["skipped"] = r.skipped.mapValues(reasonCount) }
        if r.shortBytes > 0 { out["shortBytes"] = r.shortBytes }
        if r.hasStoppedBy { out["stoppedBy"] = r.stoppedBy }
        if r.reclaimedBytes > 0 { out["reclaimedBytes"] = r.reclaimedBytes }
        return out
    }

    /// `janitor` in GET /v1/caches.
    public static func janitor(_ j: Micropod_V1_CacheJanitor) -> [String: Any] {
        var out: [String: Any] = [
            "intervalSeconds": j.intervalSeconds, "passBudgetSeconds": j.passBudgetSeconds, "running": j.running,
        ]
        if j.hasNextRunUnix { out["nextRunUnix"] = j.nextRunUnix }
        if j.hasLast { out["last"] = janitorPass(j.last) }
        if !j.recent.isEmpty { out["recent"] = j.recent.map(janitorPass) }
        if j.hasLastReclaim {
            let r = j.lastReclaim
            out["lastReclaim"] = [
                "unix": r.unix, "trigger": r.trigger, "discardedBytes": r.discardedBytes,
                "disks": r.disks.map(diskReclaim),
            ]
        }
        return out
    }

    /// One disk of a reclaim (`disks` in POST /v1/caches/reclaim and in
    /// `janitor.lastReclaim`).
    public static func diskReclaim(_ d: Micropod_V1_CacheDiskReclaim) -> [String: Any] {
        var out: [String: Any] = [
            "disk": d.disk, "path": d.path, "discardedBytes": d.discardedBytes, "ranges": Int(d.ranges),
            "durationMs": d.durationMs, "complete": d.complete,
        ]
        if !d.error.isEmpty { out["error"] = d.error }
        if d.unsupported { out["unsupported"] = true }
        return out
    }

    /// POST /v1/caches/reclaim.
    public static func reclaim(_ r: Micropod_V1_ReclaimCacheDisksResponse) -> [String: Any] {
        ["discardedBytes": r.discardedBytes, "disks": r.disks.map(diskReclaim)]
    }

    /// GET /v1/caches/recommendations.
    public static func recommendations(_ r: Micropod_V1_CacheRecommendations) -> [String: Any] {
        [
            "generated_at": r.generatedAt,
            "score": Int(r.score),
            "active_accelerators": r.activeAccelerators.map { a -> [String: Any] in
                ["id": a.id, "title": a.title, "status": a.status, "detail": a.detail]
            },
            "recommendations": r.recommendations.map { rec -> [String: Any] in
                var item: [String: Any] = [
                    "id": rec.id, "category": rec.category, "impact": rec.impact, "title": rec.title,
                    "summary": rec.summary, "current": rec.current, "recommended": rec.recommended,
                ]
                if !rec.evidence.isEmpty { item["evidence"] = rec.evidence }
                if rec.hasCommand { item["command"] = rec.command }
                if !rec.affected.isEmpty { item["affected"] = rec.affected }
                return item
            },
            "version_groups": r.versionGroups.map { g -> [String: Any] in
                [
                    "ecosystem": g.ecosystem,
                    "dominant_version": g.dominantVersion,
                    "fragmented": g.fragmented,
                    "versions": g.versions.map { row -> [String: Any] in
                        var item: [String: Any] = ["version": row.version, "count": Int(row.count)]
                        if !row.images.isEmpty { item["images"] = row.images }
                        return item
                    },
                ]
            },
        ]
    }

    public static func staleVolumeRow(_ v: Micropod_V1_StaleVolumeRow) -> [String: Any] {
        var out: [String: Any] = [
            "name": v.name,
            "size_bytes": v.sizeBytes,
            "size_cached": v.sizeCached,
            "unused_seconds": v.unusedSeconds,
            "use_count": v.useCount,
            "reusable_cache": v.reusableCache,
        ]
        if v.hasCreatedAt { out["created_at"] = v.createdAt }
        if v.hasLastActiveAt { out["last_active_at"] = v.lastActiveAt }
        if !v.labels.isEmpty { out["labels"] = v.labels }
        return out
    }

    /// GET /v1/volumes/stale.
    public static func staleVolumes(_ r: Micropod_V1_StaleVolumesReport) -> [String: Any] {
        [
            "unused_for_seconds": r.unusedForSeconds,
            "unreferenced_named": Int(r.unreferencedNamed),
            "stale_count": Int(r.staleCount),
            "stale_bytes": r.staleBytes,
            "reusable_cache_count": Int(r.reusableCacheCount),
            "reusable_cache_bytes": r.reusableCacheBytes,
            "recent_count": Int(r.recentCount),
            "recent_bytes": r.recentBytes,
            "stale": r.stale.map(staleVolumeRow),
            "reusable_caches": r.reusableCaches.map(staleVolumeRow),
        ]
    }

    /// POST /v1/volumes/prune.
    public static func pruneStaleVolumes(_ r: Micropod_V1_PruneStaleVolumesResponse) -> [String: Any] {
        [
            "dry_run": r.dryRun,
            "unused_for_seconds": r.unusedForSeconds,
            "keep_caches": r.keepCaches,
            "pruned": r.pruned.map(staleVolumeRow),
            "reclaimed_bytes": r.reclaimedBytes,
            "kept_reusable_caches": Int(r.keptReusableCaches),
            "kept_reusable_bytes": r.keptReusableBytes,
        ]
    }

    static func reasonCount(_ rc: Micropod_V1_CacheEvictionReasonCount) -> [String: Any] {
        ["units": rc.units, "files": rc.files, "bytes": rc.bytes]
    }

    /// GET /v1/caches/explain?scope=S&unit=U.
    public static func unitExplain(_ e: Micropod_V1_CacheUnitExplain) -> [String: Any] {
        var live: [String: Any] = [
            "kind": e.liveTrimKind, "kindWhy": e.liveTrimKindWhy, "policy": e.liveTrimPolicy,
            "idleSeconds": e.liveTrimIdleSeconds,
        ]
        if !e.liveTrimPolicyWhy.isEmpty { live["policyWhy"] = e.liveTrimPolicyWhy }
        if e.hasLiveTrimGate {
            let g = e.liveTrimGate
            var gate: [String: Any] = ["ok": g.ok, "holders": Int(g.holders)]
            if !g.why.isEmpty { gate["why"] = g.why }
            if g.direct > 0 { gate["direct"] = Int(g.direct) }
            if g.views > 0 { gate["views"] = Int(g.views) }
            if g.readOnly > 0 { gate["readOnly"] = Int(g.readOnly) }
            if g.foreign > 0 { gate["foreign"] = Int(g.foreign) }
            live["gate"] = gate
        }
        var out: [String: Any] = [
            "usage": unit(e.usage), "evictable": e.evictable, "summary": e.summary, "reasons": e.reasons,
            "liveTrim": live, "priority": Int(e.priority),
        ]
        if !e.capFrom.isEmpty { out["capFrom"] = e.capFrom }
        if !e.protectedBy.isEmpty { out["protectedBy"] = e.protectedBy }
        if e.hasScopeCapBytes { out["scopeCapBytes"] = e.scopeCapBytes }
        if e.maxAgeDays > 0 { out["maxAgeDays"] = Int(e.maxAgeDays) }
        if e.ageEvictable { out["ageEvictable"] = true }
        return out
    }

    /// GET /v1/caches/dedupe.
    public static func dedupe(_ d: Micropod_V1_CacheDedupeSample) -> [String: Any] {
        [
            "scopesSampled": d.scopesSampled, "bucketsSampled": Int(d.bucketsSampled),
            "totalObjects": d.totalObjects, "uniqueObjects": d.uniqueObjects,
            "duplicateObjects": d.duplicateObjects, "duplicateBytes": d.duplicateBytes,
            "estimatedFullDuplicateBytes": d.estimatedFullDuplicateBytes,
        ]
    }

    /// POST /v1/caches/prune.
    public static func prune(_ r: Micropod_V1_PruneCachesResponse) -> [String: Any] {
        var out: [String: Any] = [
            "dryRun": r.dryRun, "reason": r.reason, "freedBytes": r.freedBytes, "freedFiles": r.freedFiles,
            "evictedUnits": r.evictedUnits, "skippedInUse": r.skippedInUse, "beforeBytes": r.beforeBytes,
            "afterBytes": r.afterBytes,
            "actions": r.actions.map { a -> [String: Any] in
                var action: [String: Any] = ["scope": a.scope, "unit": a.unit, "action": a.action, "bytes": a.bytes]
                if a.hasFiles { action["files"] = a.files }
                if a.hasReason { action["reason"] = a.reason }
                if a.hasPin { action["pin"] = a.pin }
                if a.hasWhy { action["why"] = a.why }
                return action
            },
        ]
        if r.hasSkippedDirty { out["skippedDirty"] = r.skippedDirty }
        if r.hasLiveTrimmedBytes { out["liveTrimmedBytes"] = r.liveTrimmedBytes }
        if r.hasLiveTrimmedFiles { out["liveTrimmedFiles"] = r.liveTrimmedFiles }
        if r.hasSkippedProtected { out["skippedProtected"] = r.skippedProtected }
        if !r.skipped.isEmpty { out["skipped"] = r.skipped.mapValues(reasonCount) }
        if r.hasNeedBytes { out["needBytes"] = r.needBytes }
        if r.hasShortBytes { out["shortBytes"] = r.shortBytes }
        if r.hasTargetFreeBytes { out["targetFreeBytes"] = r.targetFreeBytes }
        if r.hasStoppedBy { out["stoppedBy"] = r.stoppedBy }
        if r.hasTargetReached { out["targetReached"] = r.targetReached }
        return out
    }

    /// PUT /v1/caches/policy: the saved policy, plus `warnings` when any.
    public static func policyUpdate(_ r: Micropod_V1_SetCachePolicyResponse) -> [String: Any] {
        var out = policy(r.policy)
        if !r.warnings.isEmpty { out["warnings"] = r.warnings }
        return out
    }

    /// GET /v1/caches/explain/{id}.
    public static func explain(_ e: Micropod_V1_ContainerCacheExplain) -> [String: Any] {
        var out: [String: Any] = [
            "containerId": e.containerID, "containerName": e.containerName, "image": e.image, "state": e.state,
        ]
        guard e.hasCache else { return out }
        let c = e.cache
        var plan: [String: Any] = [:]
        if c.hasScope { plan["scope"] = c.scope }
        if c.hasUid { plan["uid"] = c.uid }
        if c.hasGid { plan["gid"] = c.gid }
        if c.hasHome { plan["home"] = c.home }
        if c.hasReason { plan["reason"] = c.reason }
        if c.hasPolicyDigest { plan["policyDigest"] = c.policyDigest }
        if c.hasTrust { plan["trust"] = c.trust }
        if c.hasTrustFrom { plan["trustFrom"] = c.trustFrom }
        if c.toolsReported {
            plan["tools"] = c.tools.mapValues { t -> [String: Any] in
                var tool: [String: Any] = ["mode": t.mode]
                if t.hasPath { tool["path"] = t.path }
                if t.hasReason { tool["reason"] = t.reason }
                if t.hasLayer { tool["layer"] = t.layer }
                if t.hasScope { tool["scope"] = t.scope }
                if t.hasAccess { tool["access"] = t.access }
                return tool
            }
        }
        if c.proxyReported { plan["proxy"] = c.proxy }
        out["cache"] = plan
        return out
    }

    // MARK: Rig

    /// GET /v1/rig/mode (PUT leaves out `modes`).
    public static func rigMode(_ m: Micropod_V1_RigMode) -> [String: Any] {
        var out: [String: Any] = ["mode": m.mode, "defaultRuntime": m.defaultRuntime]
        if !m.modes.isEmpty {
            out["modes"] = m.modes.map { ["name": $0.name, "engine": $0.engine, "summary": $0.summary] }
        }
        return out
    }

    public static func rigCacheDisk(_ d: Micropod_V1_RigCacheDisk) -> [String: Any] {
        var out: [String: Any] = [
            "mounted": d.mounted, "configured": d.configured, "source": d.source, "sharedCaches": d.sharedCaches,
            "summary": d.summary,
        ]
        if d.hasMissing { out["missing"] = d.missing }
        if d.hasReason { out["reason"] = d.reason }
        if d.hasState { out["state"] = d.state }
        if d.hasDevice { out["device"] = d.device }
        if d.hasMountInfoError { out["mountInfoError"] = d.mountInfoError }
        if d.hasSizeBytes { out["sizeBytes"] = d.sizeBytes }
        if d.hasFreeBytes { out["freeBytes"] = d.freeBytes }
        if d.hasUnavailable { out["unavailable"] = d.unavailable }
        return out
    }

    /// GET /v1/rig/health.
    public static func rigHealth(_ h: Micropod_V1_RigHealth) -> [String: Any] {
        var out: [String: Any] = [
            "mode": h.mode, "defaultRuntime": h.defaultRuntime,
            "hvf": [
                "installed": h.hvf.installed, "phase": h.hvf.phase, "summary": h.hvf.summary, "root": h.hvf.root,
                "dockerEndpoint": h.hvf.dockerEndpoint, "cacheDiskPresent": h.hvf.cacheDiskPresent,
                "cacheDisk": rigCacheDisk(h.hvf.cacheDisk), "sharedCaches": h.hvf.sharedCaches,
                "updatePending": h.hvf.updatePending, "payloadVersion": h.hvf.payloadVersion,
                "draining": h.hvf.draining,
            ] as [String: Any],
            "cachePolicy": [
                "mode": h.cachePolicy.mode, "sharedL0": h.cachePolicy.sharedL0,
                "defaultTrust": h.cachePolicy.defaultTrust, "goProxy": h.cachePolicy.goProxy,
                "dockerSocket": h.cachePolicy.dockerSocket.isEmpty ? "trusted" : h.cachePolicy.dockerSocket,
                "defaultLimits": h.cachePolicy.defaultLimits.isEmpty ? "job" : h.cachePolicy.defaultLimits,
                "imageNames": h.cachePolicy.imageNames.isEmpty ? "shared" : h.cachePolicy.imageNames,
                "toolCount": Int(h.cachePolicy.toolCount),
            ] as [String: Any],
            "depproxy": ["url": h.depproxy.url, "healthy": h.depproxy.healthy] as [String: Any],
        ]
        if h.hasConfigError { out["configError"] = h.configError }
        return out
    }

    public static func manifest(_ m: Micropod_V1_HVFPayloadManifest) -> [String: Any] {
        var out: [String: Any] = [
            "schema": Int(m.schema), "version": m.version, "revision": m.revision, "installedAt": m.installedAt,
            "digests": m.digests,
        ]
        if m.hasOrigin { out["origin"] = m.origin }
        return out
    }

    /// GET /v1/rig/hvf/update.
    public static func updateStatus(_ s: Micropod_V1_HVFUpdateStatus) -> [String: Any] {
        var out: [String: Any] = ["updatePending": s.updatePending, "availableVersions": s.availableVersions]
        if s.hasCurrentPath { out["currentPath"] = s.currentPath }
        if s.hasPreviousPath { out["previousPath"] = s.previousPath }
        if s.hasStagedPath { out["stagedPath"] = s.stagedPath }
        if s.hasKnownGoodPath { out["knownGoodPath"] = s.knownGoodPath }
        if s.hasCurrent { out["current"] = manifest(s.current) }
        if s.hasPrevious { out["previous"] = manifest(s.previous) }
        if s.hasStaged { out["staged"] = manifest(s.staged) }
        if s.hasKnownGood { out["knownGood"] = manifest(s.knownGood) }
        if s.hasRunningPath { out["runningPath"] = s.runningPath }
        if s.hasRunningVersion { out["runningVersion"] = s.runningVersion }
        if s.hasRunningRevision { out["runningRevision"] = s.runningRevision }
        if s.hasLastActivationFailure { out["lastActivationFailure"] = s.lastActivationFailure }
        return out
    }

    /// POST /v1/rig/hvf/update/rollback's 200 body (an activation's too).
    public static func updateResult(_ r: Micropod_V1_HVFUpdateResult) -> [String: Any] {
        var out: [String: Any] = [
            "action": r.action, "activeContainers": Int(r.activeContainers), "detail": r.detail,
        ]
        if r.hasFromVersion { out["fromVersion"] = r.fromVersion }
        if r.hasToVersion { out["toVersion"] = r.toVersion }
        if r.hasTargetVersion { out["targetVersion"] = r.targetVersion }
        if r.hasSwitchoverMilliseconds { out["switchoverMilliseconds"] = r.switchoverMilliseconds }
        return out
    }

    /// The machine status (`micropod machine status`'s facts).
    public static func machineStatus(_ s: Micropod_V1_HVFMachineStatus) -> [String: Any] {
        var out: [String: Any] = [
            "root": s.root, "socket": s.socket, "missing": s.missing, "installed": s.installed,
            "supervisorAlive": s.supervisorAlive, "phase": s.phase, "updatePending": s.updatePending,
            "summary": s.summary, "stoppedOnRequest": s.stoppedOnRequest,
        ]
        if s.hasProblem { out["problem"] = s.problem }
        if s.hasStateError { out["stateError"] = s.stateError }
        if !s.readiness.isEmpty { out["readiness"] = s.readiness }
        if s.hasFailureReason { out["failureReason"] = s.failureReason }
        if !s.dockerEndpoint.isEmpty { out["dockerEndpoint"] = s.dockerEndpoint }
        if s.hasEngineVersion { out["engineVersion"] = s.engineVersion }
        if s.hasEngineApiVersion { out["engineAPIVersion"] = s.engineApiVersion }
        if s.hasEngineMinApiVersion { out["engineMinAPIVersion"] = s.engineMinApiVersion }
        if s.hasContainersTotal { out["containersTotal"] = Int(s.containersTotal) }
        if s.hasContainersRunning { out["containersRunning"] = Int(s.containersRunning) }
        if !s.diskFlush.isEmpty { out["diskFlush"] = s.diskFlush }
        if s.hasCacheDisk { out["cacheDisk"] = rigCacheDisk(s.cacheDisk) }
        if s.hasPayloadVersion { out["payloadVersion"] = s.payloadVersion }
        if s.hasStagedVersion { out["stagedVersion"] = s.stagedVersion }
        if s.hasAutostart {
            let a = s.autostart
            var autostart: [String: Any] = [
                "enabled": a.enabled, "loaded": a.loaded, "label": a.label, "plistPath": a.plistPath,
                "summary": a.summary,
            ]
            if a.hasProgram { autostart["program"] = a.program }
            if a.hasExitTimeoutSeconds { autostart["exitTimeoutSeconds"] = Int(a.exitTimeoutSeconds) }
            if a.hasProblem { autostart["problem"] = a.problem }
            out["autostart"] = autostart
        }
        if s.hasState {
            let st = s.state
            var state: [String: Any] = [
                "phase": st.phase, "supervisorPID": Int(st.supervisorPid), "restartCount": Int(st.restartCount),
                "updatedAt": st.updatedAt,
            ]
            if st.hasVmmPid { state["vmmPID"] = Int(st.vmmPid) }
            if st.hasStartedAt { state["startedAt"] = st.startedAt }
            if st.hasReadyAt { state["readyAt"] = st.readyAt }
            if st.hasLastExitReason { state["lastExitReason"] = st.lastExitReason }
            if st.hasLastExitCode { state["lastExitCode"] = Int(st.lastExitCode) }
            if st.hasLoadedPayloadPath { state["loadedPayloadPath"] = st.loadedPayloadPath }
            if st.hasLoadedPayloadVersion { state["loadedPayloadVersion"] = st.loadedPayloadVersion }
            out["state"] = state
        }
        return out
    }

    // MARK: Telemetry

    public static func telemetryHealth(_ h: Micropod_V1_TelemetryHealth) -> [String: Any] {
        let e = h.engine
        var out: [String: Any] = [
            "verdict": h.verdict, "warnings": h.warnings, "timestamp": h.timestamp,
            "engine": [
                "vmm": e.vmm, "engine": e.engine, "engineVersion": e.engineVersion, "cpus": Int(e.cpus),
                "memoryBytes": e.memoryBytes, "storageDriver": e.storageDriver, "cgroupDriver": e.cgroupDriver,
                "buildkitAvailable": e.buildkitAvailable, "worker": e.worker, "instance": e.instance, "boot": e.boot,
            ] as [String: Any],
            "workloads": ["runningCount": Int(h.workloads.runningCount), "totalCount": Int(h.workloads.totalCount)],
            "hypervisorReported": h.hypervisorReported, "kernelReported": h.kernelReported,
        ]
        if h.hasCacheTotals { out["cacheTotals"] = totals(h.cacheTotals) }
        return out
    }

    public static func telemetryIssues(_ i: Micropod_V1_TelemetryIssues) -> [String: Any] {
        [
            "verdict": i.verdict, "warnings": i.warnings,
            "recentIssues": i.issues.map { issue -> [String: Any] in
                var out: [String: Any] = [
                    "tsUnixNs": issue.tsUnixNs, "kind": issue.kind, "source": issue.source, "method": issue.method,
                    "route": issue.route, "status": Int(issue.status), "durationMs": issue.durationMs,
                ]
                if issue.hasMessage { out["message"] = issue.message }
                return out
            },
        ]
    }

    // MARK: Sandbox and the Apple runtime

    /// `micropod sandbox status --json`.
    public static func sandboxStatus(_ s: Micropod_V1_SandboxStatus) -> [String: Any] {
        var out: [String: Any] = [
            "root": s.root, "kernelOrigin": s.kernelOrigin, "vminit": s.vminit, "contentOrigin": s.contentOrigin,
            "contentPath": s.contentPath, "initfsPaths": s.initfsPaths, "standaloneReady": s.standaloneReady,
        ]
        if s.hasKernelPath { out["kernelPath"] = s.kernelPath }
        if s.hasKernelSource {
            out["kernelSource"] = [
                "origin": s.kernelSource.origin, "path": s.kernelSource.path, "sha256": s.kernelSource.sha256,
            ]
        }
        return out
    }

    /// GET /v1/system/dependency (`RuntimeDependencyStatus`'s keys).
    public static func runtimeDependency(_ d: Micropod_V1_RuntimeDependency) -> [String: Any] {
        [
            "state": d.state, "cliPath": d.cliPath, "cliVersion": d.cliVersion,
            "cliVersionSupported": d.cliVersionSupported, "apiServerVersion": d.apiServerVersion,
            "backend": d.backend, "runtimeInstallRoot": d.runtimeInstallRoot,
            "maintenanceBlocked": d.maintenanceBlocked, "message": d.message, "nextAction": d.nextAction,
            "installerURL": d.installerURL,
        ]
    }
}
