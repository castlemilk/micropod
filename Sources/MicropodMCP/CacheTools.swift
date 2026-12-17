import Foundation
import MicropodCore
import SwiftProtobuf

/// The HVF machine's cache, rig and telemetry tools: each is one CacheService,
/// RigService or TelemetryService call to the API daemon, which owns the
/// machine. Replies are the JSON the REST twins (`/v1/caches…`, `/v1/rig…`,
/// `/v1/ci…`) answer, rendered from the typed reply (`ControlPlaneJSON`).
enum CacheTools {
    static let names: Set<String> = [
        "cache_status", "cache_ls", "cache_explain", "cache_dedupe", "cache_prune", "cache_policy", "cache_policy_set",
        "cache_pressure", "cache_trim", "cache_reclaim", "cache_recommendations", "volume_stale", "volume_prune_stale",
        "runtime_mode", "rig_health", "update_hvf_status", "update_hvf_apply", "update_hvf_rollback",
        "machine_status", "machine_control", "rig_drain", "telemetry_health", "telemetry_issues", "telemetry_traces",
        "engine_stats",
    ]

    static func call(_ name: String, _ args: MCPArguments, api: LocalAPI) async throws -> String {
        let empty = Micropod_V1_Empty()
        switch name {
        case "cache_status":
            let status = try await api.unary(
                "CacheService", "GetCacheStatus", Micropod_V1_GetCacheStatusRequest(), as: Micropod_V1_CacheStatus.self)
            return ControlPlaneJSON.text(ControlPlaneJSON.status(status))
        case "cache_ls":
            let units = try await api.unary(
                "CacheService", "ListCacheUnits",
                Micropod_V1_ListCacheUnitsRequest.with {
                    $0.scope = args.optionalString("scope") ?? ""
                    $0.layer = args.optionalString("layer") ?? ""
                    $0.tool = args.optionalString("tool") ?? ""
                }, as: Micropod_V1_ListCacheUnitsResponse.self)
            return ControlPlaneJSON.text([
                "policyDigest": units.policyDigest, "units": units.units.map(ControlPlaneJSON.unit),
            ])
        case "cache_explain":
            let id = args.string("id")
            // A container name never has a '/': scope/unit is a cache unit.
            if let (scope, unit) = unitReference(id) {
                let explain = try await api.unary(
                    "CacheService", "ExplainCacheUnit",
                    Micropod_V1_ExplainCacheUnitRequest.with {
                        $0.scope = scope
                        $0.unit = unit
                    }, as: Micropod_V1_CacheUnitExplain.self, timeout: api.longCallSeconds)
                return ControlPlaneJSON.text(ControlPlaneJSON.unitExplain(explain))
            }
            _ = try LocalAPI.pathSegment(id, name: "id")
            let explain = try await api.unary(
                "CacheService", "ExplainContainerCache", Micropod_V1_ContainerRef.with { $0.id = id },
                as: Micropod_V1_ContainerCacheExplain.self)
            return ControlPlaneJSON.text(ControlPlaneJSON.explain(explain))
        case "cache_dedupe":
            let sample = try await api.unary(
                "CacheService", "SampleCacheDedupe",
                Micropod_V1_SampleCacheDedupeRequest.with { $0.buckets = UInt32(args.integer("buckets") ?? 16) },
                as: Micropod_V1_CacheDedupeSample.self)
            return ControlPlaneJSON.text(ControlPlaneJSON.dedupe(sample))
        case "cache_prune":
            let result = try await api.unary(
                "CacheService", "PruneCaches", try pruneRequest(args), as: Micropod_V1_PruneCachesResponse.self,
                timeout: max(api.longCallSeconds, passWaitSeconds))
            return ControlPlaneJSON.text(ControlPlaneJSON.prune(result))
        case "cache_policy":
            let policy = try await api.unary("CacheService", "GetCachePolicy", empty, as: Micropod_V1_CachePolicy.self)
            return ControlPlaneJSON.text(ControlPlaneJSON.policy(policy))
        case "cache_policy_set":
            let eviction = evictionArgs.contains(where: args.has)
            let sealedGo = sealedGoArgs.contains(where: args.has)
            var patch = try policyPatch(args, evictionNamed: eviction, sealedGoNamed: sealedGo)
            if eviction || sealedGo {
                // SetCachePolicy replaces the whole eviction / sealedGo object:
                // the knobs named change, the rest stay as machine.json has them.
                let current = try await api.unary(
                    "CacheService", "GetCachePolicy", empty, as: Micropod_V1_CachePolicy.self)
                if eviction {
                    patch.eviction = try evictionPatch(args, current: current.eviction)
                }
                if sealedGo {
                    patch.sealedGo = try sealedGoPatch(args, current: current.sealedGo)
                }
            }
            let saved = try await api.unary(
                "CacheService", "SetCachePolicy", patch, as: Micropod_V1_SetCachePolicyResponse.self)
            return ControlPlaneJSON.text(ControlPlaneJSON.policyUpdate(saved))
        case "cache_recommendations":
            let report = try await api.unary(
                "CacheService", "GetCacheRecommendations",
                Micropod_V1_GetCacheRecommendationsRequest.with {
                    if let category = args.optionalString("category") { $0.category = category }
                    if let impact = args.optionalString("impact") { $0.impact = impact }
                }, as: Micropod_V1_CacheRecommendations.self)
            return ControlPlaneJSON.text(ControlPlaneJSON.recommendations(report))
        case "volume_stale":
            let report = try await api.unary(
                "CacheService", "GetStaleVolumes",
                Micropod_V1_GetStaleVolumesRequest.with {
                    if let unusedFor = args.optionalString("unused_for") { $0.unusedFor = unusedFor }
                    $0.measure = args.flag("measure")
                }, as: Micropod_V1_StaleVolumesReport.self, timeout: api.longCallSeconds)
            return ControlPlaneJSON.text(ControlPlaneJSON.staleVolumes(report))
        case "volume_prune_stale":
            let result = try await api.unary(
                "CacheService", "PruneStaleVolumes", try staleVolumePruneRequest(args),
                as: Micropod_V1_PruneStaleVolumesResponse.self,
                timeout: max(api.longCallSeconds, passWaitSeconds))
            return ControlPlaneJSON.text(ControlPlaneJSON.pruneStaleVolumes(result))
        case "cache_trim":
            // Its own RPC: an API daemon that predates it answers unimplemented,
            // and nothing is pruned.
            let result = try await api.unary(
                "CacheService", "TrimCaches", try trimRequest(args), as: Micropod_V1_PruneCachesResponse.self,
                timeout: max(api.longCallSeconds, passWaitSeconds))
            return ControlPlaneJSON.text(ControlPlaneJSON.prune(result))
        case "cache_reclaim":
            // The API daemon sends it only to an engine that names the
            // cache-reclaim feature (failed_precondition otherwise).
            let result = try await api.unary(
                "CacheService", "ReclaimCacheDisks", try reclaimRequest(args),
                as: Micropod_V1_ReclaimCacheDisksResponse.self, timeout: max(api.longCallSeconds, passWaitSeconds))
            return ControlPlaneJSON.text(ControlPlaneJSON.reclaim(result))
        case "cache_pressure":
            let pressure = try await api.unary(
                "CacheService", "GetCachePressure",
                Micropod_V1_GetCachePressureRequest.with { $0.measure = args.flag("measure") },
                as: Micropod_V1_CachePressure.self, timeout: api.longCallSeconds)
            return ControlPlaneJSON.text(ControlPlaneJSON.pressure(pressure))
        case "runtime_mode":
            guard let mode = args.optionalString("mode") else {
                let shown = try await api.unary("RigService", "GetRigMode", empty, as: Micropod_V1_RigMode.self)
                return ControlPlaneJSON.text(ControlPlaneJSON.rigMode(shown))
            }
            var switched = try await api.unary(
                "RigService", "SetRigMode", Micropod_V1_SetRigModeRequest.with { $0.mode = mode },
                as: Micropod_V1_RigMode.self)
            // As PUT /v1/rig/mode answers: the mode and the default it wrote.
            switched.modes = []
            return ControlPlaneJSON.text(ControlPlaneJSON.rigMode(switched))
        case "rig_health":
            let health = try await api.unary("RigService", "GetRigHealth", empty, as: Micropod_V1_RigHealth.self)
            return ControlPlaneJSON.text(ControlPlaneJSON.rigHealth(health))
        case "update_hvf_status":
            let status = try await api.unary(
                "RigService", "GetHVFUpdateStatus", empty, as: Micropod_V1_HVFUpdateStatus.self)
            return ControlPlaneJSON.text(ControlPlaneJSON.updateStatus(status))
        case "update_hvf_rollback", "update_hvf_apply":
            // Deferred (failed_precondition), or a boot that did not take, is
            // a tool error carrying the daemon's detail.
            let result = try await api.unary(
                "RigService", name == "update_hvf_apply" ? "ApplyHVFUpdate" : "RollbackHVFUpdate",
                Micropod_V1_HVFUpdateRequest.with { $0.force = args.flag("force") },
                as: Micropod_V1_HVFUpdateResult.self,
                timeout: api.longCallSeconds)
            return ControlPlaneJSON.text(ControlPlaneJSON.updateResult(result))
        case "machine_status":
            let status = try await api.unary(
                "RigService", "GetMachineStatus", empty, as: Micropod_V1_HVFMachineStatus.self)
            return ControlPlaneJSON.text(ControlPlaneJSON.machineStatus(status))
        case "machine_control":
            let status = try await api.unary(
                "RigService", "ControlMachine",
                Micropod_V1_ControlMachineRequest.with {
                    $0.action = args.string("action")
                    $0.force = args.flag("force")
                },
                as: Micropod_V1_HVFMachineStatus.self, timeout: api.longCallSeconds)
            return ControlPlaneJSON.text(ControlPlaneJSON.machineStatus(status))
        case "rig_drain":
            let action = args.optionalString("action") ?? "status"
            let status: Micropod_V1_RigDrainStatus
            switch action {
            case "status":
                status = try await api.unary("RigService", "GetRigDrain", empty, as: Micropod_V1_RigDrainStatus.self)
            case "drain", "start":
                let req = Micropod_V1_DrainRigRequest.with {
                    if let reason = args.optionalString("reason") { $0.reason = reason }
                    if let op = args.optionalString("operation_id") { $0.operationID = op }
                    if let timeout = args.integer("timeout_seconds"), timeout > 0 {
                        $0.timeoutSeconds = UInt32(timeout)
                    }
                    $0.stopContainers = args.flag("stop_containers")
                    if let ttl = args.integer("ttl_seconds"), ttl > 0 {
                        $0.ttlSeconds = UInt32(ttl)
                    }
                }
                status = try await api.unary(
                    "RigService", "DrainRig", req, as: Micropod_V1_RigDrainStatus.self, timeout: api.longCallSeconds)
            case "release":
                status = try await api.unary(
                    "RigService", "ReleaseRigDrain", empty, as: Micropod_V1_RigDrainStatus.self)
            default:
                throw MCPArgumentError(
                    message: "rig_drain: unknown action '\(action)' (expected status, drain, or release)")
            }
            var options = JSONEncodingOptions()
            options.alwaysPrintInt64sAsNumbers = true
            options.preserveProtoFieldNames = false
            return String(decoding: try status.jsonUTF8Data(options: options), as: UTF8.self)
        case "engine_stats":
            return try await engineStats(args, api: api)
        case "telemetry_health":
            let health = try await api.unary(
                "TelemetryService", "GetTelemetryHealth", empty, as: Micropod_V1_TelemetryHealth.self)
            return ControlPlaneJSON.text(ControlPlaneJSON.telemetryHealth(health))
        case "telemetry_issues":
            let issues = try await api.unary(
                "TelemetryService", "ListTelemetryIssues", empty, as: Micropod_V1_TelemetryIssues.self)
            return ControlPlaneJSON.text(ControlPlaneJSON.telemetryIssues(issues))
        case "telemetry_traces":
            let traces = try await api.unary(
                "TelemetryService", "GetTraces", empty, as: Micropod_V1_TelemetryTraces.self)
            return String(decoding: traces.otlpJson, as: UTF8.self)
        default:
            throw MicropodError.message("\(name) is not a cache, rig or telemetry tool")
        }
    }

    /// `engine_stats`: one of RigService's stats calls, answered as the
    /// proto JSON with the engine's own field names (snake_case), so the
    /// reply reads like docs/shared-engine-rig.md "Resource series".
    static func engineStats(_ args: MCPArguments, api: LocalAPI) async throws -> String {
        var query = Micropod_V1_EngineStatsQuery()
        if let since = args.integer("since") { query.sinceSeconds = UInt32(clamping: since) }
        if let step = args.integer("step") { query.stepSeconds = UInt32(clamping: step) }
        query.fields = args.list("fields")
        query.state = args.optionalString("state") ?? ""
        query.family = args.optionalString("family") ?? ""
        query.labels = args.optionalString("labels") ?? ""
        var options = JSONEncodingOptions()
        options.preserveProtoFieldNames = true
        let id = args.optionalString("id")
        switch args.optionalString("view") ?? (id == nil ? "containers" : "container") {
        case "container":
            guard let id else { throw MCPArgumentError(message: "engine_stats: view container needs id") }
            _ = try LocalAPI.pathSegment(id, name: "id")
            let reply = try await api.unary(
                "RigService", "GetEngineContainerStats",
                Micropod_V1_GetEngineContainerStatsRequest.with {
                    $0.id = id
                    $0.query = query
                }, as: Micropod_V1_EngineContainerStatsReply.self)
            return try reply.jsonString(options: options)
        case "families":
            let reply = try await api.unary(
                "RigService", "ListEngineFamilyStats", query, as: Micropod_V1_EngineFamilyStatsList.self)
            return try reply.jsonString(options: options)
        case "machine":
            let reply = try await api.unary(
                "RigService", "GetEngineMachineStats", query, as: Micropod_V1_EngineMachineStatsReply.self)
            return try reply.jsonString(options: options)
        default:
            let reply = try await api.unary(
                "RigService", "ListEngineContainerStats", query, as: Micropod_V1_EngineContainerStatsList.self)
            return try reply.jsonString(options: options)
        }
    }

    /// The guest engine's cache kinds (its cacheTable; the host's
    /// `HVFMachineCachePolicy.toolKinds`).
    static let cacheKinds: Set<String> = [
        "gomod", "gobuild", "golangcilint", "npm", "pnpm", "yarn", "yarnberry", "pip", "uv", "cargo", "corepack",
        "maven", "gradle", "bun", "sccache", "playwright", "swiftpm",
    ]

    /// `scope/unit` (a scope name, then a cache kind or kind.u<uid>), or nil
    /// for anything else, which is read as a container id.
    static func unitReference(_ id: String) -> (String, String)? {
        let parts = id.split(separator: "/", omittingEmptySubsequences: false).map(String.init)
        guard parts.count == 2, let first = parts[0].unicodeScalars.first, parts[0].count <= 63,
            CharacterSet(charactersIn: "abcdefghijklmnopqrstuvwxyz0123456789").contains(first),
            parts[0].unicodeScalars.allSatisfy({
                CharacterSet(charactersIn: "abcdefghijklmnopqrstuvwxyz0123456789_-").contains($0)
            })
        else { return nil }
        let unit = parts[1].split(separator: ".", maxSplits: 1, omittingEmptySubsequences: false).map(String.init)
        guard cacheKinds.contains(unit[0]) else { return nil }
        if unit.count == 2 {
            guard unit[1].hasPrefix("u"), UInt32(unit[1].dropFirst()) != nil else { return nil }
        }
        return (parts[0], parts[1])
    }

    /// PruneCaches' request. A prune is a dry run unless the call says
    /// `apply: true`, and an apply that names no scope, tool, budget or age —
    /// a sweep of every idle unit in every scope — also needs `all: true`.
    static func pruneRequest(_ args: MCPArguments) throws -> Micropod_V1_PruneCachesRequest {
        func refuse(_ detail: String) -> MCPArgumentError { MCPArgumentError(message: "cache_prune: \(detail)") }
        let apply = args.flag("apply")
        switch args.bool("dry_run") {
        case true? where apply:
            throw refuse("dry_run true and apply true contradict each other; nothing was pruned")
        case false? where !apply:
            throw refuse(
                "dry_run false does not evict on its own: pass apply: true to evict (nothing was pruned)")
        default:
            break
        }
        var request = Micropod_V1_PruneCachesRequest()
        request.apply = apply
        request.reason = "mcp"
        if let scope = args.optionalString("scope") { request.scope = scope }
        if let tool = args.optionalString("tool") { request.tool = tool }
        if let maxBytes = args.bytes("max_bytes") {
            guard maxBytes > 0 else { throw refuse("max_bytes must be positive (it is the size to prune down to)") }
            request.maxBytes = maxBytes
        }
        if let older = args.integer("older_than_secs") {
            guard older > 0 else { throw refuse("older_than_secs must be positive") }
            request.olderThanSecs = older
        }
        if let partial = args.bool("partial_go_build") { request.partialGoBuild = partial }
        if args.flag("all") { request.all = true }
        let selected = request.hasScope || request.hasTool || request.hasMaxBytes || request.hasOlderThanSecs
        if apply, !selected, !args.flag("all") {
            throw refuse(
                "apply with no scope, tool, max_bytes or older_than_secs evicts every idle cache unit in every "
                    + "scope; pass all: true to confirm (nothing was pruned)")
        }
        return request
    }

    /// The longest a prune, trim or reclaim may take: the most a pass budget
    /// may be (an hour) and a margin. The API daemon bounds it by the
    /// policy's own.
    static let passWaitSeconds = 3660

    /// TrimCaches' request: a dry run unless `apply: true`; a target
    /// (target_free_bytes, the cache disk's free space, or max_bytes, the
    /// stores' total) is required; `live: false` keeps in-use units whole.
    static func trimRequest(_ args: MCPArguments) throws -> Micropod_V1_TrimCachesRequest {
        func refuse(_ detail: String) -> MCPArgumentError { MCPArgumentError(message: "cache_trim: \(detail)") }
        var request = Micropod_V1_TrimCachesRequest()
        request.apply = args.flag("apply")
        request.reason = "mcp"
        if let scope = args.optionalString("scope") { request.scope = scope }
        if let tool = args.optionalString("tool") { request.tool = tool }
        if let unit = args.optionalString("unit") { request.unit = unit }
        if let target = args.bytes("target_free_bytes") {
            guard target > 0 else { throw refuse("target_free_bytes must be positive (the free space to reach)") }
            request.targetFreeBytes = target
        }
        if let maxBytes = args.bytes("max_bytes") {
            guard maxBytes > 0 else { throw refuse("max_bytes must be positive (the stores' total to reach)") }
            request.maxBytes = maxBytes
        }
        guard request.hasTargetFreeBytes || request.hasMaxBytes else {
            throw refuse(
                "name a target: target_free_bytes (the cache disk's free space) or max_bytes (the stores' total); "
                    + "nothing was trimmed")
        }
        if args.bool("live") == false { request.live = false }
        return request
    }

    /// ReclaimCacheDisks' request: the cache disk, and the OS disk with
    /// `system: true`; `budget_seconds` bounds it (the policy's pass budget
    /// by default, and at most).
    static func reclaimRequest(_ args: MCPArguments) throws -> Micropod_V1_ReclaimCacheDisksRequest {
        var request = Micropod_V1_ReclaimCacheDisksRequest()
        if args.flag("system") { request.system = true }
        if let budget = args.integer("budget_seconds") {
            guard budget > 0 else {
                throw MCPArgumentError(
                    message: "cache_reclaim: budget_seconds must be positive (how long it may run); nothing was sent")
            }
            request.budgetSeconds = budget
        }
        if let minExtent = args.bytes("min_extent_bytes") {
            request.minExtentBytes = minExtent
        }
        return request
    }

    static func staleVolumePruneRequest(_ args: MCPArguments) throws -> Micropod_V1_PruneStaleVolumesRequest {
        func refuse(_ detail: String) -> MCPArgumentError {
            MCPArgumentError(message: "volume_prune_stale: \(detail)")
        }
        let apply = args.flag("apply")
        switch args.bool("dry_run") {
        case true? where apply:
            throw refuse("dry_run true and apply true contradict each other; nothing was pruned")
        case false? where !apply:
            throw refuse("dry_run false does not prune on its own: pass apply: true to prune (nothing was pruned)")
        default:
            break
        }
        var request = Micropod_V1_PruneStaleVolumesRequest()
        request.apply = apply
        if let unused = args.optionalString("unused_for") { request.unusedFor = unused }
        if let keep = args.bool("keep_caches") { request.keepCaches = keep }
        return request
    }

    /// SetCachePolicy's request: only the settings the call names. A call
    /// naming none is refused rather than sent as an empty write.
    ///
    /// For go_proxy, npm_registry and default_scope an explicit `""` is a
    /// clear (as REST and earlier releases read it), like "off"/"none" —
    /// never silently dropped while another setting is written.
    static func policyPatch(_ args: MCPArguments, evictionNamed: Bool = false, sealedGoNamed: Bool = false) throws
        -> Micropod_V1_SetCachePolicyRequest
    {
        /// "off" and "none" clear a URL, as `micropod cache policy` reads them.
        func url(_ raw: String) -> String { ["off", "none"].contains(raw.lowercased()) ? "" : raw }
        var patch = Micropod_V1_SetCachePolicyRequest()
        var named = false
        if let mode = args.optionalString("mode") {
            patch.mode = mode
            named = true
        }
        if let trimpath = args.bool("go_trimpath") {
            patch.goTrimpath = trimpath
            named = true
        }
        if let shared = args.bool("shared_l0") {
            patch.sharedL0 = shared
            named = true
        }
        if let trust = args.optionalString("default_trust") {
            patch.defaultTrust = trust
            named = true
        }
        if let proxy = args.bool("proxy_untrusted") {
            patch.proxyUntrusted = proxy
            named = true
        }
        if let socket = args.optionalString("docker_socket") {
            patch.dockerSocket = socket
            named = true
        }
        if let limits = args.optionalString("default_limits") {
            patch.defaultLimits = limits
            named = true
        }
        if let names = args.optionalString("image_names") {
            patch.imageNames = names
            named = true
        }
        if let goProxy = args.optionalString("go_proxy") {
            patch.goProxy = url(goProxy)
            named = true
        } else if args.isEmptyString("go_proxy") {
            patch.goProxy = ""
            named = true
        }
        if let registry = args.optionalString("npm_registry") {
            patch.npmRegistry = url(registry)
            named = true
        } else if args.isEmptyString("npm_registry") {
            patch.npmRegistry = ""
            named = true
        }
        if let scope = args.optionalString("default_scope") {
            patch.defaultScope = scope == "none" ? "" : scope
            named = true
        } else if args.isEmptyString("default_scope") {
            patch.defaultScope = ""
            named = true
        }
        if let maxBytes = args.bytes("max_bytes") {
            patch.maxBytes = maxBytes
            named = true
        }
        if let days = args.integer("max_age_days") {
            patch.maxAgeDays = UInt32(clamping: days)
            named = true
        }
        if let free = args.bytes("min_free_bytes") {
            patch.minFreeBytes = free
            named = true
        }
        if let rawTmpfs = args.optionalString("ephemeral_service_tmpfs_bytes"),
            ["off", "none", "0"].contains(rawTmpfs.trimmingCharacters(in: .whitespaces).lowercased())
        {
            patch.ephemeralServiceTmpfsBytes = 0
            named = true
        } else if let tmpfs = args.bytes("ephemeral_service_tmpfs_bytes") {
            patch.ephemeralServiceTmpfsBytes = tmpfs
            named = true
        }
        guard named || evictionNamed || sealedGoNamed else {
            throw MCPArgumentError(
                message: "cache_policy_set: name at least one setting to change (mode, go_trimpath, shared_l0, "
                    + "default_trust, proxy_untrusted, docker_socket, default_limits, image_names, go_proxy, "
                    + "npm_registry, default_scope, max_bytes, max_age_days, min_free_bytes, "
                    + "ephemeral_service_tmpfs_bytes, a sealed Go setting ("
                    + sealedGoArgs.joined(separator: ", ") + "), or an eviction setting: "
                    + evictionArgs.joined(separator: ", ") + "); nothing was written")
        }
        return patch
    }

    static let sealedGoArgs = [
        "sealed_go_mode", "sealed_go_toolchains", "sealed_go_add", "sealed_go_rm", "sealed_go_configs",
    ]

    /// `current` (machine.json's sealedGo) patched with the sealed_go_* args.
    static func sealedGoPatch(_ args: MCPArguments, current: Micropod_V1_CacheSealedGoPolicy) throws
        -> Micropod_V1_CacheSealedGoPolicy
    {
        var s = current
        if s.mode.isEmpty { s.mode = "off" }
        if let mode = args.optionalString("sealed_go_mode") {
            s.mode = mode
        }
        if args.has("sealed_go_toolchains") {
            let refs = args.list("sealed_go_toolchains")
            s.toolchains = refs == ["none"] ? [] : refs
        }
        for ref in args.list("sealed_go_add") where !ref.isEmpty && !s.toolchains.contains(ref) {
            s.toolchains.append(ref)
        }
        let removals = Set(args.list("sealed_go_rm"))
        if !removals.isEmpty {
            s.toolchains.removeAll { removals.contains($0) }
        }
        if args.has("sealed_go_configs") {
            let cfgs = args.list("sealed_go_configs")
            s.configs = cfgs == ["default"] || cfgs == ["none"] ? [] : cfgs
        }
        return s
    }

    /// The eviction settings cache_policy_set takes, with the
    /// `micropod cache policy` flag each mirrors.
    static let evictionArgs = [
        "unit_cap", "low_water_pct", "target_free_bytes", "live_trim", "live_trim_idle_seconds", "cap_idle_seconds",
        "interval_seconds", "pass_budget_seconds", "protected_scopes", "scope_caps", "scope_priorities", "tool_caps",
        "tool_live_trim", "eviction_defaults",
    ]

    /// `current` (machine.json's eviction) with the settings the call names:
    /// SetCachePolicy replaces the whole object, so what the call leaves out
    /// is sent back as it was. `eviction_defaults` restores the knobs it
    /// names (by their argument names) to their defaults first.
    static func evictionPatch(_ args: MCPArguments, current: Micropod_V1_CacheEvictionPolicy) throws
        -> Micropod_V1_CacheEvictionPolicy
    {
        func refuse(_ detail: String) -> MCPArgumentError {
            MCPArgumentError(message: "cache_policy_set: \(detail); nothing was written")
        }
        var e = current
        for name in args.list("eviction_defaults") {
            switch name {
            case "unit_cap":
                e.clearUnitCapPct()
                e.clearUnitCapBytes()
            case "low_water_pct": e.clearLowWaterPct()
            case "target_free_bytes": e.clearTargetFreeBytes()
            case "live_trim": e.clearLiveTrim()
            case "live_trim_idle_seconds": e.clearLiveTrimIdleSeconds()
            case "cap_idle_seconds": e.clearCapIdleSeconds()
            case "interval_seconds": e.clearIntervalSeconds()
            case "pass_budget_seconds": e.clearPassBudgetSeconds()
            case "protected_scopes": e.protectedScopes = []
            case "scope_caps", "scope_priorities": e.scopes = [:]
            case "tool_caps", "tool_live_trim": e.tools = [:]
            default:
                throw refuse(
                    "eviction_defaults names '\(name)', not an eviction setting ("
                        + evictionArgs.filter { $0 != "eviction_defaults" }.joined(separator: ", ") + ")")
            }
        }
        if let raw = args.optionalString("unit_cap") {
            let text = raw.trimmingCharacters(in: .whitespaces).lowercased()
            if ["off", "none", "0"].contains(text) {
                e.unitCapPct = 0
                e.clearUnitCapBytes()
            } else if text.hasSuffix("%"), let pct = Int32(text.dropLast()) {
                e.unitCapPct = pct
                e.clearUnitCapBytes()
            } else if let bytes = MCPArguments.parseSize(text) {
                e.unitCapBytes = bytes
                e.clearUnitCapPct()
            } else {
                throw refuse("unit_cap wants a share such as 50%, a size such as 20g, or off, got '\(raw)'")
            }
        }
        if let pct = args.integer("low_water_pct") { e.lowWaterPct = Int32(clamping: pct) }
        if let target = args.bytes("target_free_bytes") {
            if target == 0 { e.clearTargetFreeBytes() } else { e.targetFreeBytes = target }
        }
        if let live = args.bool("live_trim") { e.liveTrim = live }
        if let idle = args.integer("live_trim_idle_seconds") { e.liveTrimIdleSeconds = idle }
        if let capIdle = args.integer("cap_idle_seconds") { e.capIdleSeconds = capIdle }
        if let interval = args.integer("interval_seconds") { e.intervalSeconds = interval }
        if let budget = args.integer("pass_budget_seconds") { e.passBudgetSeconds = budget }
        if args.has("protected_scopes") {
            let scopes = args.list("protected_scopes")
            e.protectedScopes = scopes == ["none"] ? [] : scopes
        }
        func pairs(_ key: String) throws -> [(String, String)] {
            try args.list(key).map { item in
                let parts = item.split(separator: "=", maxSplits: 1).map { $0.trimmingCharacters(in: .whitespaces) }
                guard parts.count == 2, !parts[0].isEmpty, !parts[1].isEmpty else {
                    throw refuse("\(key) wants NAME=VALUE items, got '\(item)'")
                }
                return (parts[0], parts[1])
            }
        }
        func clears(_ value: String) -> Bool { ["off", "none", "default", "0"].contains(value.lowercased()) }
        for (scope, value) in try pairs("scope_caps") {
            var o = e.scopes[scope] ?? .init()
            if clears(value) {
                o.clearCapBytes()
            } else if let bytes = MCPArguments.parseSize(value) {
                o.capBytes = bytes
            } else {
                throw refuse("scope_caps wants SCOPE=SIZE (such as main=10g) or SCOPE=off, got '\(scope)=\(value)'")
            }
            e.scopes[scope] = o
        }
        for (scope, value) in try pairs("scope_priorities") {
            var o = e.scopes[scope] ?? .init()
            if value.lowercased() == "default" {
                o.clearPriority()
            } else if let priority = Int32(value) {
                o.priority = priority
            } else {
                throw refuse("scope_priorities wants SCOPE=N (-100 to 100), got '\(scope)=\(value)'")
            }
            e.scopes[scope] = o
        }
        e.scopes = e.scopes.filter { $0.value.hasCapBytes || $0.value.hasPriority }
        for (kind, value) in try pairs("tool_caps") {
            var o = e.tools[kind] ?? .init()
            if clears(value) {
                o.clearCapBytes()
            } else if let bytes = MCPArguments.parseSize(value) {
                o.capBytes = bytes
            } else {
                throw refuse("tool_caps wants KIND=SIZE (such as gobuild=20g) or KIND=off, got '\(kind)=\(value)'")
            }
            e.tools[kind] = o
        }
        for (kind, value) in try pairs("tool_live_trim") {
            var o = e.tools[kind] ?? .init()
            switch value.lowercased() {
            case "on", "true": o.liveTrim = true
            case "off", "false": o.liveTrim = false
            case "default": o.clearLiveTrim()
            default: throw refuse("tool_live_trim wants KIND=on, off or default, got '\(kind)=\(value)'")
            }
            e.tools[kind] = o
        }
        e.tools = e.tools.filter { $0.value.hasCapBytes || $0.value.hasLiveTrim }
        return e
    }
}
