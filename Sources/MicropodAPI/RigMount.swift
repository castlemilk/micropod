import Foundation
import MicropodCore
import MicropodRuntime
import SwiftProtobuf

/// RigService and TelemetryService, plus the system and sandbox reports the
/// MCP server reads over Connect, and the code the REST routes under
/// `/v1/rig` and `/v1/ci` share with them.
extension APIHandlers {
    /// Dispatches a RigService, TelemetryService, `GetRuntimeDependency`,
    /// `GetDiskUsage` or `GetSandboxStatus` method; nil for any other name.
    func rigRPC(_ method: String, _ body: Data, binary: Bool) async throws -> HTTPResponse? {
        do {
            switch method {
            case "GetRigHealth":
                return unary(RigProto.health(await rigHealthSnapshot()), binary: binary)

            case "GetRigMode":
                return unary(rigMode(listingModes: true), binary: binary)

            case "SetRigMode":
                let req = try decode(Micropod_V1_SetRigModeRequest.self, body, binary: binary)
                guard !req.mode.isEmpty else {
                    throw ConnectDecodeError(code: .invalidArgument, message: "mode is required (container|sandbox)")
                }
                _ = try await setDefaultRuntime(req.mode, await runtime.current)
                return unary(rigMode(listingModes: true), binary: binary)

            case "GetHVFUpdateStatus":
                return unary(
                    RigProto.updateStatus(HVFPayloadStore.status(layout: hvfMachineClient().layout)), binary: binary)

            case "RollbackHVFUpdate", "ApplyHVFUpdate":
                let req = try decode(Micropod_V1_HVFUpdateRequest.self, body, binary: binary)
                let layout = hvfMachineClient().layout
                let result =
                    method == "ApplyHVFUpdate"
                    ? try await HVFPayloadStore.activate(layout: layout, force: req.force)
                    : try await HVFPayloadStore.rollback(layout: layout, force: req.force)
                if let code = Self.updateFailure(result.action, applying: method == "ApplyHVFUpdate") {
                    throw ConnectDecodeError(code: code, message: "\(result.action.rawValue): \(result.detail)")
                }
                return unary(RigProto.updateResult(result), binary: binary)

            case "GetMachineStatus":
                return unary(await machineStatus(hvfMachineClient()), binary: binary)

            case "GetMachineCapacity":
                return unary(try await machineCapacity(), binary: binary)

            case "ListEngineContainerStats":
                let query = try decode(Micropod_V1_EngineStatsQuery.self, body, binary: binary)
                return unary(try await engineStats { try await $0.listEngineContainerStats(query) }, binary: binary)

            case "GetEngineContainerStats":
                let req = try decode(Micropod_V1_GetEngineContainerStatsRequest.self, body, binary: binary)
                guard !req.id.isEmpty else {
                    throw ConnectDecodeError(code: .invalidArgument, message: "id is required")
                }
                return unary(
                    try await engineStats { try await $0.engineContainerStats(id: req.id, req.query) }, binary: binary)

            case "ListEngineFamilyStats":
                let query = try decode(Micropod_V1_EngineStatsQuery.self, body, binary: binary)
                return unary(try await engineStats { try await $0.engineFamilyStats(query) }, binary: binary)

            case "GetEngineMachineStats":
                let query = try decode(Micropod_V1_EngineStatsQuery.self, body, binary: binary)
                return unary(try await engineStats { try await $0.engineMachineStats(query) }, binary: binary)

            case "ControlMachine":
                let req = try decode(Micropod_V1_ControlMachineRequest.self, body, binary: binary)
                let client = hvfMachineClient()
                guard ["start", "stop", "restart"].contains(req.action) else {
                    throw ConnectDecodeError(
                        code: .invalidArgument, message: "action must be start, stop or restart, got '\(req.action)'")
                }
                if req.action != "start", !req.force, let busy = await Self.machineBusy(client) {
                    throw ConnectDecodeError(
                        code: .failedPrecondition,
                        message: "deferred: \(busy); nothing was stopped (force: true to \(req.action) anyway)")
                }
                switch req.action {
                case "start":
                    try await client.ensureRunning()
                    // An explicit start, as `machine start`: the canonical
                    // socket follows it under the same rules.
                    _ = client.autoLinkCanonicalDockerSocket()
                case "stop": try await client.stop()
                default: try await client.restart()
                }
                return unary(await machineStatus(client), binary: binary)

            case "SetMachineAutostart":
                let req = try decode(Micropod_V1_SetMachineAutostartRequest.self, body, binary: binary)
                let client = hvfMachineClient()
                let agent = machineAutostart(client.layout)
                do {
                    if req.enabled {
                        _ = try await agent.enable(
                            load: true,
                            program: Self.autostartProgram(environment: agent.environment),
                            force: req.force)
                    } else {
                        _ = try await agent.disable(force: req.force)
                    }
                } catch {
                    throw Self.connectError(error)
                }
                return unary(await machineStatus(client, autostart: agent), binary: binary)

            case "SetupMachine":
                let (req, diskImage, allowDownload) = try decodeSetupMachine(body, binary: binary)
                return unary(
                    await setupMachine(req, diskImage: diskImage, allowDownload: allowDownload), binary: binary)

            case "GetMachineResources":
                return unary(await machineResources().message, binary: binary)

            case "SetMachineResources":
                let req = try decode(Micropod_V1_SetMachineResourcesRequest.self, body, binary: binary)
                return unary(try await setMachineResources(req), binary: binary)

            case "GetMachineVolumes":
                return unary(try await machineVolumes(), binary: binary)

            case "UpsertMachineVolumeShare":
                let req = try decode(Micropod_V1_UpsertMachineVolumeShareRequest.self, body, binary: binary)
                return unary(try upsertMachineVolumeShare(req), binary: binary)

            case "RemoveMachineVolumeShare":
                let req = try decode(Micropod_V1_RemoveMachineVolumeShareRequest.self, body, binary: binary)
                return unary(try removeMachineVolumeShare(req), binary: binary)

            case "UpsertMachineVolumeGrant":
                let req = try decode(Micropod_V1_UpsertMachineVolumeGrantRequest.self, body, binary: binary)
                return unary(try upsertMachineVolumeGrant(req), binary: binary)

            case "RevokeMachineVolumeGrant":
                let req = try decode(Micropod_V1_RevokeMachineVolumeGrantRequest.self, body, binary: binary)
                return unary(try revokeMachineVolumeGrant(req), binary: binary)

            case "ExplainMachineVolumes":
                let req = try decode(Micropod_V1_ExplainMachineVolumesRequest.self, body, binary: binary)
                return unary(try explainMachineVolumes(req), binary: binary)

            case "GetRigDrain":
                return unary(await rigDrainStatus(), binary: binary)

            case "DrainRig":
                let req = try decode(Micropod_V1_DrainRigRequest.self, body, binary: binary)
                return unary(try await drainRig(req), binary: binary)

            case "ReleaseRigDrain":
                return unary(try await releaseRigDrain(), binary: binary)

            case "GetMachineProfile":
                return unary(try await machineProfile(), binary: binary)

            case "ApplyMachineProfile":
                let req = try decode(Micropod_V1_ApplyMachineProfileRequest.self, body, binary: binary)
                return unary(try await applyMachineProfile(req), binary: binary)

            case "GetTelemetryHealth":
                return unary(RigProto.telemetryHealth(try await ciHealth()), binary: binary)

            case "ListTelemetryIssues":
                let report = try await ciHealth()
                return unary(
                    Micropod_V1_TelemetryIssues.with {
                        $0.verdict = report.verdict.rawValue
                        $0.warnings = report.warnings
                        $0.issues = (report.runtimeEngine?.recentIssues ?? []).map(RigProto.issue)
                    }, binary: binary)

            case "GetTraces":
                let traces: Data
                do {
                    traces = try ciWorker().tracesOTLPJSON()
                } catch {
                    throw ConnectDecodeError(code: .unavailable, message: error.localizedDescription)
                }
                let spans = (try? JSONSerialization.jsonObject(with: traces) as? [String: Any])?["resourceSpans"]
                return unary(
                    Micropod_V1_TelemetryTraces.with {
                        $0.otlpJson = traces
                        $0.resourceSpanCount = Int32((spans as? [Any])?.count ?? 0)
                    }, binary: binary)

            case "GetRuntimeDependency":
                let services = await runtime.refreshIfNeeded()
                let (report, status) = await RuntimeDependencyProbe.inspectWithStatus(
                    system: system, services: services)
                return unary(RigProto.dependency(report, status: status), binary: binary)

            case "GetDiskUsage":
                if let machine = defaultHVFMachine {
                    do {
                        let df = try await HVFMachineClient(layout: machine.layout).systemDF()
                        return unary(df.toProto(), binary: binary)
                    } catch {
                        throw ConnectDecodeError(code: .unavailable, message: error.localizedDescription)
                    }
                }
                return unary(try await system.diskUsage(), binary: binary)

            case "GetSandboxStatus":
                return unary(RigProto.sandboxStatus(sandboxStatus()), binary: binary)

            default:
                return nil
            }
        } catch let error as BadRequest {
            throw ConnectDecodeError(code: .invalidArgument, message: error.message)
        } catch let error as OwnerSocketOnly {
            throw ConnectDecodeError(code: .permissionDenied, message: error.message)
        }
    }

    /// `GetMachineCapacity` and `GET /v1/rig/capacity`: one guest request;
    /// `unavailable` while the machine does not serve.
    func machineCapacity() async throws -> Micropod_V1_MachineCapacity {
        do {
            return try await hvfMachineClient().capacityMessage()
        } catch let error as HVFMachineClient.CapacityUnavailable {
            throw ConnectDecodeError(code: .unavailable, message: error.message)
        }
    }

    /// `GetMachineResources` and `GET /v1/rig/resources`: files, the volume
    /// and, while the machine serves, one guest request for what is in use.
    func machineResources() async -> HVFMachineResources.Report {
        let client = hvfMachineClient()
        let capacity = client.isServing ? try? await client.capacityMessage(timeout: .seconds(1)) : nil
        return HVFMachineResources.report(layout: client.layout, capacity: capacity)
    }

    /// `SetMachineResources` and `PUT /v1/rig/resources`: checked against
    /// the bounds, written, and with `restart` applied now under
    /// ControlMachine restart's guard (deferred while containers run unless
    /// `force`; the change stays saved).
    func setMachineResources(_ req: Micropod_V1_SetMachineResourcesRequest) async throws
        -> Micropod_V1_SetMachineResourcesResult
    {
        let change = HVFMachineResources.Change(req)
        if req.revertPending, !change.isEmpty {
            throw ConnectDecodeError(
                code: .invalidArgument, message: "revert_pending takes no change with it; nothing was written")
        }
        guard !change.isEmpty || req.revertPending || req.restart else {
            throw ConnectDecodeError(
                code: .invalidArgument,
                message: "name a resource to change (cpus, memory_bytes, os_disk_bytes, cache_disk_bytes, "
                    + "cache_budget_bytes, cache_max_age_days, cache_min_free_bytes), revert_pending or restart; "
                    + "nothing was written")
        }
        let client = hvfMachineClient()
        let capacity = client.isServing ? try? await client.capacityMessage(timeout: .seconds(1)) : nil
        var applied: HVFMachineResources.Applied
        do {
            if req.revertPending {
                applied = try HVFMachineResources.revertPending(
                    layout: client.layout, capacity: capacity, dryRun: req.dryRun)
            } else if change.isEmpty {
                applied = HVFMachineResources.Applied(
                    report: HVFMachineResources.report(layout: client.layout, capacity: capacity), changes: [],
                    warnings: [], dryRun: req.dryRun)
            } else {
                applied = try HVFMachineResources.apply(
                    change, layout: client.layout, capacity: capacity, dryRun: req.dryRun)
            }
        } catch {
            throw Self.connectError(error)
        }
        var appliedNow = false
        if req.restart, !req.dryRun, applied.report.resources.contains(where: { $0.pending != nil }) {
            if client.isServing {
                if !req.force, let busy = await Self.machineBusy(client) {
                    throw ConnectDecodeError(
                        code: .failedPrecondition,
                        message: "deferred: \(busy); the change is saved and waits for the next restart "
                            + "(force: true to restart now)")
                }
                do {
                    try await client.restart()
                } catch {
                    throw Self.connectError(error)
                }
                appliedNow = true
            } else {
                // Stopped: grow its disks now, without booting it; vCPUs
                // and memory are already what its next start gets.
                let grew = await HVFMachineResources.growPendingDisks(layout: client.layout) != nil
                appliedNow =
                    grew && HVFMachineResources.report(layout: client.layout, capacity: nil).outcome?.failed == false
            }
            applied.report = await machineResources()
        }
        let result = applied
        return .with {
            $0.resources = result.report.message
            $0.changes = result.changes
            $0.warnings = result.warnings
            $0.appliedNow = appliedNow
        }
    }

    /// RigService's stats calls and `GET /v1/rig/stats/…`: one guest
    /// request each (HVFMachineStats.swift), its failure as the Connect code
    /// it is.
    func engineStats<M: Sendable>(_ call: (HVFMachineClient) async throws -> M) async throws -> M {
        do {
            return try await call(hvfMachineClient())
        } catch let error as HVFMachineClient.StatsUnavailable {
            let code: ConnectWireCode =
                switch error.code {
                case .unavailable: .unavailable
                case .notFound: .notFound
                case .invalidArgument: .invalidArgument
                }
            throw ConnectDecodeError(code: code, message: error.message)
        }
    }

    /// Decodes `SetupMachineRequest`, also accepting optional JSON `disk_image` / `diskImage`
    /// and `allow_download` / `allowDownload` fields without requiring proto regeneration.
    func decodeSetupMachine(_ body: Data, binary: Bool) throws -> (
        req: Micropod_V1_SetupMachineRequest, diskImage: String?, allowDownload: Bool
    ) {
        if binary {
            return (try decode(Micropod_V1_SetupMachineRequest.self, body, binary: true), nil, false)
        }
        let payload = body.isEmpty ? Data("{}".utf8) : body
        let rawObject = (try? JSONSerialization.jsonObject(with: payload)) as? [String: Any]
        let rawDiskImage = (rawObject?["disk_image"] as? String) ?? (rawObject?["diskImage"] as? String)
        let diskImage: String? = rawDiskImage.flatMap { value -> String? in
            let trimmed = value.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !trimmed.isEmpty else { return nil }
            return trimmed == "default" ? HVFMachineInstaller.defaultDiskImage : trimmed
        }
        let allowDownload =
            (rawObject?["allow_download"] as? Bool) ?? (rawObject?["allowDownload"] as? Bool) ?? false
        var options = JSONDecodingOptions()
        options.ignoreUnknownFields = true
        let req: Micropod_V1_SetupMachineRequest
        do {
            req = try Micropod_V1_SetupMachineRequest(jsonUTF8Data: payload, options: options)
        } catch {
            throw ConnectDecodeError(
                code: .invalidArgument, message: "invalid request body: \(error.localizedDescription)")
        }
        return (req, diskImage, allowDownload)
    }

    /// `SetupMachine`: `micropod setup` for the API's machine. Its package
    /// is this process's app bundle or CLI package unless `payload_path`
    /// names one; only downloads when `diskImage` or `allowDownload` is explicitly set.
    func setupMachine(
        _ req: Micropod_V1_SetupMachineRequest, diskImage: String? = nil, allowDownload: Bool = false
    ) async -> Micropod_V1_SetupMachineResult {
        let client = hvfMachineClient()
        func url(_ path: String) -> URL? {
            path.isEmpty ? nil : URL(fileURLWithPath: NSString(string: path).expandingTildeInPath)
        }
        let options = HVFMachineBootstrap.Options(
            payload: url(req.payloadPath), diskFrom: url(req.diskFrom), diskImage: diskImage,
            allowDownload: allowDownload,
            cacheDiskBytes: req.cacheDiskBytes == 0 ? nil : req.cacheDiskBytes, noCacheDisk: req.noCacheDisk,
            start: req.start)
        let steps = await HVFMachineBootstrap(
            layout: client.layout, options: options, environment: client.environment,
            packagedExecutable: CLIInstall.currentExecutable(), runtimes: .registry(engineRegistry)
        ).run()
        if steps.contains(where: { $0.id == .start && $0.state == .done }) {
            // A start asked for, as `machine start`: the canonical socket
            // follows it under the same rules.
            _ = client.autoLinkCanonicalDockerSocket()
        }
        let machine = await machineStatus(client)
        return .with {
            $0.ok = !steps.contains { $0.state == .failed }
            $0.steps = steps.map { step in
                .with {
                    $0.id = step.id.rawValue
                    $0.state = step.state.rawValue
                    $0.detail = step.detail
                }
            }
            $0.machine = machine
        }
    }

    /// GetMachineStatus, ControlMachine's and SetMachineAutostart's reply.
    func machineStatus(_ client: HVFMachineClient, autostart: HVFMachineAutostartAgent? = nil) async
        -> Micropod_V1_HVFMachineStatus
    {
        await client.statusMessage(timeout: .seconds(1), autostart: autostart ?? machineAutostart(client.layout))
    }

    /// The CLI the LaunchAgent runs when the API turns autostart on: this
    /// process is not one, so the CLI `machine start` would launch
    /// (`MICROPOD_CLI`, a sibling, the installed link); one inside an app
    /// bundle is replaced by `~/.local/bin/micropod`, which outlives updates.
    static func autostartProgram(environment: [String: String]) -> URL {
        HVFMachineAutostartAgent.resolveProgram(
            explicit: nil, environment: environment,
            current: HVFMachineClient.supervisorExecutable(environment: environment) ?? CLIInstall.currentExecutable())
    }

    /// A refusal's Connect code, and its message without the code prefix
    /// (`failedPrecondition: deferred: …` → `deferred: …`).
    static func connectError(_ error: Error) -> Error {
        let message = error.localizedDescription
        guard let code = ConnectWireCode(rawValue: ConnectCodeMapping.code(for: error)) else { return error }
        if let colon = message.firstIndex(of: ":"), message[..<colon].allSatisfy(\.isLetter),
            message[message.index(after: colon)...].hasPrefix(" ")
        {
            return ConnectDecodeError(code: code, message: String(message[message.index(colon, offsetBy: 2)...]))
        }
        return ConnectDecodeError(code: code, message: message)
    }

    /// Success for noop, activated and (for a rollback) rolled_back. A
    /// deferral changed nothing: `failed_precondition`. An activation that
    /// returned to known-good did not take, and taking it again would only
    /// repeat the stop, the failed trial boot and the rollback, so it is
    /// `failed_precondition` too (the message says `rolled_back`): never
    /// `aborted`, which retry policies (the Go SDK's default among them)
    /// replay. A failed boot with no way back: `internal`.
    static func updateFailure(_ action: HVFActivationResult.Action, applying: Bool) -> ConnectWireCode? {
        switch action {
        case .noop, .activated: return nil
        case .rolledBack: return applying ? .failedPrecondition : nil
        case .deferred: return .failedPrecondition
        case .failedRollback, .failed: return .internal
        }
    }

    /// What a stop or restart of `client`'s machine would interrupt, as the
    /// payload activation's drain check sees it: running containers or live
    /// reaper sessions, or a serving guest that cannot say. nil for a machine
    /// that is not serving (stopped, failed, booting): nothing runs on it.
    static func machineBusy(
        _ client: HVFMachineClient, drain: (any HVFDrainCoordinating)? = nil
    ) async -> String? {
        await client.activeWorkloadSummary(drain: drain)
    }

    // MARK: Shared with REST

    /// `/v1/rig/mode` and RigMode: the active mode (or the default runtime's
    /// name when it maps to none) and, when `listingModes`, every mode.
    func rigMode(listingModes: Bool) -> Micropod_V1_RigMode {
        .with {
            $0.mode = engineRegistry.activeMode?.rawValue ?? engineRegistry.defaultName
            $0.defaultRuntime = engineRegistry.defaultName
            if listingModes {
                $0.modes = RuntimeMode.allCases.map { mode in
                    .with {
                        $0.name = mode.rawValue
                        $0.engine = mode.engineName
                        $0.summary = mode.summary
                    }
                }
            }
        }
    }

    /// What rig health reports, read once.
    struct RigHealthSnapshot {
        var mode: String
        var defaultRuntime: String
        var hvf: HVFMachineStatus
        var dockerEndpoint: String
        var config: HVFMachineConfig
        var configError: String?
        var payload: HVFPayloadStatus
        var depproxyHealthy: Bool
        var cacheDisk: HVFCacheDiskObservation
        var draining: Bool
    }

    func rigHealthSnapshot() async -> RigHealthSnapshot {
        let client = hvfMachineClient()
        let hvf = client.status()
        // Shown with the defaults' values, but flagged: a machine.json that
        // does not load is never presented as the config in force.
        let loaded = Result { try HVFMachineConfig.load(from: client.layout.config) }
        var configError: String?
        if case .failure(let error) = loaded { configError = error.localizedDescription }
        return RigHealthSnapshot(
            mode: engineRegistry.activeMode?.rawValue ?? engineRegistry.defaultName,
            defaultRuntime: engineRegistry.defaultName, hvf: hvf, dockerEndpoint: client.layout.dockerEndpoint,
            config: (try? loaded.get()) ?? HVFMachineConfig(), configError: configError,
            payload: HVFPayloadStore.status(layout: client.layout),
            depproxyHealthy: await Self.probeLoopbackDepproxy(), cacheDisk: await client.cacheDiskObservation(),
            draining: HVFMachineDrain.isDraining(layout: client.layout))
    }

    /// `GET /v1/rig/health`'s body.
    static func rigHealthBody(_ s: RigHealthSnapshot) -> [String: Any] {
        let policy = s.config.effectiveCachePolicy
        var health: [String: Any] = [
            "mode": s.mode,
            "defaultRuntime": s.defaultRuntime,
            "hvf": [
                "installed": s.hvf.installed,
                "phase": s.hvf.phase.rawValue,
                "summary": s.hvf.summary,
                "root": s.hvf.root,
                "dockerEndpoint": s.dockerEndpoint,
                // The guest's own account: a caches.ext4 the guest failed to
                // mount is not present, and its shared caches are then off.
                "cacheDiskPresent": s.cacheDisk.mounted,
                "cacheDisk": s.cacheDisk.jsonObject,
                "sharedCaches": s.cacheDisk.sharedCaches,
                "updatePending": s.hvf.updatePending,
                "payloadVersion": s.payload.current?.version ?? "",
                "draining": s.draining,
            ],
            "cachePolicy": [
                "mode": policy.mode.rawValue,
                "sharedL0": policy.sharedL0,
                "defaultTrust": policy.effectiveDefaultTrust.rawValue,
                "dockerSocket": policy.effectiveDockerSocket.rawValue,
                "defaultLimits": policy.effectiveDefaultLimits.rawValue,
                "imageNames": policy.effectiveImageNames.rawValue,
                "goProxy": policy.goProxy ?? "",
                "toolCount": policy.tools.count,
            ],
            "depproxy": [
                "url": "http://127.0.0.1:7677",
                "healthy": s.depproxyHealthy,
            ],
        ]
        if let error = s.configError { health["configError"] = error }
        return health
    }

    /// The live engine this API reports telemetry on: explicit `MICROPOD_CI_HOME`
    /// or a running legacy CI worker first, else the shared HVF machine.
    func ciWorker() -> CIWorker {
        var env = ProcessInfo.processInfo.environment
        env["MICROPOD_CI_ENGINE"] = env["MICROPOD_CI_ENGINE"] ?? "containerd"
        if let hvf = engineRegistry.engine("hvf") as? HVFEngine,
            env["MICROPOD_HVF_ROOT"] == nil
        {
            env["MICROPOD_HVF_ROOT"] = hvf.machine.layout.root.path
        }
        return CIWorker.resolveTelemetryTarget(environment: env)
    }

    /// No worker to ask (stopped, booting, unreachable) is `unavailable`.
    private func ciHealth() async throws -> CIWorker.HealthReport {
        do {
            return try await ciWorker().health()
        } catch {
            throw ConnectDecodeError(code: .unavailable, message: error.localizedDescription)
        }
    }
}

/// The runtime library's rig, telemetry and sandbox models as messages.
enum RigProto {
    private static func rfc3339(_ date: Date) -> String {
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime]
        return formatter.string(from: date)
    }

    static func health(_ s: APIHandlers.RigHealthSnapshot) -> Micropod_V1_RigHealth {
        let policy = s.config.effectiveCachePolicy
        let disk = s.cacheDisk
        return .with {
            $0.mode = s.mode
            $0.defaultRuntime = s.defaultRuntime
            $0.hvf = .with {
                $0.installed = s.hvf.installed
                $0.phase = s.hvf.phase.rawValue
                $0.summary = s.hvf.summary
                $0.root = s.hvf.root
                $0.dockerEndpoint = s.dockerEndpoint
                $0.cacheDiskPresent = disk.mounted
                $0.cacheDisk = HVFMachineClient.cacheDiskMessage(disk)
                $0.sharedCaches = disk.sharedCaches
                $0.updatePending = s.hvf.updatePending
                $0.payloadVersion = s.payload.current?.version ?? ""
                $0.draining = s.draining
            }
            $0.cachePolicy = .with {
                $0.mode = policy.mode.rawValue
                $0.sharedL0 = policy.sharedL0
                $0.defaultTrust = policy.effectiveDefaultTrust.rawValue
                $0.dockerSocket = policy.effectiveDockerSocket.rawValue
                $0.defaultLimits = policy.effectiveDefaultLimits.rawValue
                $0.imageNames = policy.effectiveImageNames.rawValue
                $0.goProxy = policy.goProxy ?? ""
                $0.toolCount = Int32(clamping: policy.tools.count)
            }
            $0.depproxy = .with {
                $0.url = "http://127.0.0.1:7677"
                $0.healthy = s.depproxyHealthy
            }
            if let error = s.configError { $0.configError = error }
        }
    }

    static func manifest(_ m: HVFPayloadManifest) -> Micropod_V1_HVFPayloadManifest {
        .with {
            $0.schema = Int32(clamping: m.schema)
            $0.version = m.version
            $0.revision = m.revision
            $0.installedAt = rfc3339(m.installedAt)
            $0.digests = m.digests
            if let origin = m.origin { $0.origin = origin }
        }
    }

    static func updateStatus(_ s: HVFPayloadStatus) -> Micropod_V1_HVFUpdateStatus {
        .with {
            if let path = s.currentPath { $0.currentPath = path }
            if let path = s.previousPath { $0.previousPath = path }
            if let path = s.stagedPath { $0.stagedPath = path }
            if let path = s.knownGoodPath { $0.knownGoodPath = path }
            if let m = s.current { $0.current = manifest(m) }
            if let m = s.previous { $0.previous = manifest(m) }
            if let m = s.staged { $0.staged = manifest(m) }
            if let m = s.knownGood { $0.knownGood = manifest(m) }
            if let path = s.runningPath { $0.runningPath = path }
            if let version = s.runningVersion { $0.runningVersion = version }
            if let revision = s.runningRevision { $0.runningRevision = revision }
            $0.updatePending = s.updatePending
            $0.availableVersions = s.availableVersions
            if let failure = s.lastActivationFailure { $0.lastActivationFailure = failure }
        }
    }

    static func updateResult(_ r: HVFActivationResult) -> Micropod_V1_HVFUpdateResult {
        .with {
            $0.action = r.action.rawValue
            if let from = r.fromVersion { $0.fromVersion = from }
            if let to = r.toVersion { $0.toVersion = to }
            $0.activeContainers = Int32(clamping: r.activeContainers)
            $0.detail = r.detail
            if let target = r.targetVersion { $0.targetVersion = target }
            if let ms = r.switchoverMilliseconds { $0.switchoverMilliseconds = Int64(ms) }
        }
    }

    /// The fields of a machine status that need no guest round trip.
    static func machineStatus(_ s: HVFMachineStatus) -> Micropod_V1_HVFMachineStatus {
        HVFMachineClient.statusMessage(s)
    }

    static func telemetryHealth(_ r: CIWorker.HealthReport) -> Micropod_V1_TelemetryHealth {
        .with {
            $0.verdict = r.verdict.rawValue
            $0.warnings = r.warnings
            $0.timestamp = rfc3339(r.timestamp)
            $0.engine = .with {
                $0.vmm = r.engine.vmm.rawValue
                $0.engine = r.engine.engine
                $0.engineVersion = r.engine.engineVersion
                $0.cpus = Int32(clamping: r.engine.cpus)
                $0.memoryBytes = r.engine.memoryBytes
                $0.storageDriver = r.engine.storageDriver
                $0.cgroupDriver = r.engine.cgroupDriver
                $0.buildkitAvailable = r.engine.buildkitAvailable
                $0.worker = r.engine.worker.uuidString
                $0.instance = r.engine.instance.uuidString
                $0.boot = r.engine.boot.uuidString
            }
            $0.workloads = .with {
                $0.runningCount = Int32(clamping: r.workloads.runningCount)
                $0.totalCount = Int32(clamping: r.workloads.totalCount)
            }
            if let totals = r.cacheInventory?.totals { $0.cacheTotals = CacheProto.totals(totals) }
            $0.hypervisorReported = r.hypervisor != nil
            $0.kernelReported = r.kernel != nil
        }
    }

    static func issue(_ i: CIWorker.RuntimeIssue) -> Micropod_V1_TelemetryIssue {
        .with {
            $0.tsUnixNs = i.tsUnixNs
            $0.kind = i.kind
            $0.source = i.source
            $0.method = i.method
            $0.route = i.route
            $0.status = Int32(clamping: i.status)
            $0.durationMs = i.durationMs
            if let message = i.message { $0.message = message }
        }
    }

    static func sandboxStatus(_ s: SandboxVM.AssetStatus) -> Micropod_V1_SandboxStatus {
        .with {
            $0.root = s.root
            $0.kernelOrigin = s.kernelOrigin.rawValue
            if let path = s.kernelPath { $0.kernelPath = path }
            if let source = s.kernelSource {
                $0.kernelSource = .with {
                    $0.origin = source.origin
                    $0.path = source.path
                    $0.sha256 = source.sha256
                }
            }
            $0.vminit = s.vminit
            $0.contentOrigin = s.contentOrigin.rawValue
            $0.contentPath = s.contentPath
            $0.initfsPaths = s.initfsPaths
            $0.standaloneReady = s.standaloneReady
        }
    }

    static func dependency(_ d: RuntimeDependencyStatus, status: Micropod_V1_SystemStatus?)
        -> Micropod_V1_RuntimeDependency
    {
        .with {
            $0.state = d.state.rawValue
            $0.cliPath = d.cliPath
            $0.cliVersion = d.cliVersion
            $0.cliVersionSupported = d.cliVersionSupported
            $0.apiServerVersion = d.apiServerVersion
            $0.backend = d.backend
            $0.runtimeInstallRoot = d.runtimeInstallRoot
            $0.maintenanceBlocked = d.maintenanceBlocked
            $0.message = d.message
            $0.nextAction = d.nextAction
            $0.installerURL = d.installerURL
            if let status { $0.status = status }
        }
    }
}
