import Foundation
import MicropodCore
import MicropodRuntime
import SwiftProtobuf

/// RigService's per-project / per-GitHub-runner machine volume RPCs and their
/// `/v1/rig/volumes` REST twins.
///
/// Mutating host Virtio-FS shares or per-project volume grants changes which
/// macOS host paths containers in the shared HVF VM can read or write, so
/// every mutating operation requires the owner's private API socket
/// (`RequestOrigin.ownerSocket`) — never loopback TCP.
extension APIHandlers {
    private static func requireOwnerSocketForVolumeMutation(_ action: String) throws {
        guard RequestOrigin.ownerSocket else {
            throw OwnerSocketOnly(
                message: "machine volumes: \(action) is accepted only on the owner's private API socket "
                    + "(or via `micropod machine volume …`); nothing was written")
        }
    }

    private static func loadMachineConfigOrDefault(_ layout: HVFMachineLayout) throws -> HVFMachineConfig {
        if FileManager.default.fileExists(atPath: layout.config.path) {
            return try HVFMachineConfig.load(from: layout.config)
        }
        return HVFMachineConfig()
    }

    /// `GetMachineVolumes` and `GET /v1/rig/volumes`.
    func machineVolumes() async throws -> Micropod_V1_MachineVolumes {
        let client = hvfMachineClient()
        let config: HVFMachineConfig
        do {
            config = try Self.loadMachineConfigOrDefault(client.layout)
        } catch {
            throw Self.connectError(error)
        }
        let supervisorAlive = client.status().supervisorAlive
        let live = supervisorAlive ? try? await client.volumePolicyStatus(timeout: .seconds(3)) : nil
        let liveByName = Dictionary(uniqueKeysWithValues: (live?.shares ?? []).map { ($0.name, $0) })

        var shareMessages: [Micropod_V1_MachineVolumeShare] = []
        var seenNames = Set<String>()
        for sh in config.shares {
            seenNames.insert(sh.name)
            let liveSh = liveByName[sh.name]
            let status: String
            if let liveSh {
                status = liveSh.status
            } else if supervisorAlive {
                status = "unknown"
            } else {
                status = "stopped"
            }
            shareMessages.append(
                .with {
                    $0.name = sh.name
                    $0.tag = sh.virtiofsTag
                    $0.hostPath = sh.hostPath
                    $0.guestPath = sh.effectiveGuestPath
                    $0.readOnly = sh.readOnly
                    $0.defaultAccess = sh.defaultAccess.rawValue
                    $0.required = sh.required
                    $0.status = status
                    $0.mounted = liveSh?.mounted ?? false
                    $0.configured = true
                })
        }
        if let live {
            for liveSh in live.shares where !seenNames.contains(liveSh.name) {
                shareMessages.append(
                    .with {
                        $0.name = liveSh.name
                        $0.tag = liveSh.tag
                        $0.hostPath = liveSh.hostPath
                        $0.guestPath = liveSh.guestPath
                        $0.readOnly = liveSh.readOnly
                        $0.defaultAccess = liveSh.defaultAccess
                        $0.required = liveSh.required
                        $0.status = liveSh.status
                        $0.mounted = liveSh.mounted
                        $0.configured = liveSh.configured
                    })
            }
        }
        let policy = config.volumes ?? HVFMachineVolumePolicy()
        return .with {
            $0.version = UInt32(policy.version)
            $0.shares = shareMessages
            $0.grants = policy.grants.map(Self.volumeGrantProto)
            $0.live = live != nil
            $0.failedClosed = live?.failedClosed ?? false
            if let c = live?.counters {
                $0.counters = .with {
                    $0.autoMounts = c.autoMounts
                    $0.explicitAllows = c.explicitAllows
                    $0.denies = c.denies
                    $0.skippedUnmounted = c.skippedUnmounted
                }
            }
        }
    }

    /// `UpsertMachineVolumeShare` and `PUT /v1/rig/volumes/shares`.
    func upsertMachineVolumeShare(_ req: Micropod_V1_UpsertMachineVolumeShareRequest) throws
        -> Micropod_V1_UpsertMachineVolumeShareResult
    {
        try Self.requireOwnerSocketForVolumeMutation("configuring host volume shares")
        guard !req.name.isEmpty, !req.hostPath.isEmpty else {
            throw ConnectDecodeError(code: .invalidArgument, message: "name and host_path are required")
        }
        let defaultAccessRaw =
            req.defaultAccess.isEmpty ? HVFMachineShare.DefaultAccess.deny.rawValue : req.defaultAccess
        guard let defaultAccess = HVFMachineShare.DefaultAccess(rawValue: defaultAccessRaw) else {
            throw ConnectDecodeError(
                code: .invalidArgument,
                message: "default_access must be deny, ro, or rw, got '\(defaultAccessRaw)'")
        }
        let hostPath = HVFMachineLayout.canonicalPath(NSString(string: req.hostPath).expandingTildeInPath)
        let guestPath: String? =
            req.hasGuestPath && !req.guestPath.isEmpty
            ? HVFMachineLayout.canonicalPath(req.guestPath)
            : nil

        let client = hvfMachineClient()
        let layout = client.layout
        if layout.installInProgress {
            throw ConnectDecodeError(
                code: .failedPrecondition, message: layout.installInProgressError().localizedDescription)
        }
        let share = HVFMachineShare(
            name: req.name,
            hostPath: hostPath,
            guestPath: guestPath,
            readOnly: req.readOnly,
            defaultAccess: defaultAccess,
            required: req.required)
        let updated: Bool
        do {
            // Load, change and save under machine.json's writer lock: two
            // changes at once each keep the other's.
            let writing = try HVFMachineConfig.lockConfig(layout)
            defer { writing.release() }
            var config = try Self.loadMachineConfigOrDefault(layout)
            updated = config.shares.contains { $0.name == share.name }
            if let idx = config.shares.firstIndex(where: { $0.name == share.name }) {
                config.shares[idx] = share
            } else {
                config.shares.append(share)
            }
            try config.validate(machineRoot: layout.root)
            try FileManager.default.createDirectory(at: layout.root, withIntermediateDirectories: true)
            try config.save(to: layout.config)
            if client.status().supervisorAlive {
                try HVFMachineSupervisor.rewriteVolumePolicy(layout: layout)
            }
        } catch {
            throw Self.connectError(error)
        }
        let supervisorAlive = client.status().supervisorAlive
        let restartRequired = supervisorAlive && !updated
        var warnings: [String] = []
        if !FileManager.default.fileExists(atPath: share.hostPath) {
            warnings.append(
                "host_path '\(share.hostPath)' does not currently exist; it will be skipped at boot unless present")
        }
        if restartRequired {
            warnings.append(
                "restart the HVF machine once so micropod-vmm attaches Virtio-FS device '\(share.virtiofsTag)'")
        }
        return .with {
            $0.share = .with {
                $0.name = share.name
                $0.tag = share.virtiofsTag
                $0.hostPath = share.hostPath
                $0.guestPath = share.effectiveGuestPath
                $0.readOnly = share.readOnly
                $0.defaultAccess = share.defaultAccess.rawValue
                $0.required = share.required
                $0.status = restartRequired ? "pending-restart" : (supervisorAlive ? "unknown" : "stopped")
                $0.mounted = false
                $0.configured = true
            }
            $0.updated = updated
            $0.restartRequired = restartRequired
            $0.warnings = warnings
        }
    }

    /// `RemoveMachineVolumeShare` and `DELETE /v1/rig/volumes/shares/{name}`.
    func removeMachineVolumeShare(_ req: Micropod_V1_RemoveMachineVolumeShareRequest) throws
        -> Micropod_V1_RemoveMachineVolumeShareResult
    {
        try Self.requireOwnerSocketForVolumeMutation("removing host volume shares")
        guard !req.name.isEmpty else {
            throw ConnectDecodeError(code: .invalidArgument, message: "name is required")
        }
        let client = hvfMachineClient()
        let layout = client.layout
        if layout.installInProgress {
            throw ConnectDecodeError(
                code: .failedPrecondition, message: layout.installInProgressError().localizedDescription)
        }
        var removedGrants: [String] = []
        do {
            // Load, change and save under machine.json's writer lock: two
            // changes at once each keep the other's.
            let writing = try HVFMachineConfig.lockConfig(layout)
            defer { writing.release() }
            var config = try Self.loadMachineConfigOrDefault(layout)
            guard config.shares.contains(where: { $0.name == req.name }) else {
                throw ConnectDecodeError(code: .notFound, message: "share '\(req.name)' is not configured")
            }
            var policy = config.volumes ?? HVFMachineVolumePolicy()
            let dependent = policy.grants.filter {
                (try? $0.parsedSource()).map { $0.kind == "share" && $0.name == req.name } ?? false
            }
            if !dependent.isEmpty && !req.force {
                let ids = dependent.map(\.id).joined(separator: ", ")
                throw ConnectDecodeError(
                    code: .failedPrecondition,
                    message:
                        "share '\(req.name)' is still referenced by grants [\(ids)] — revoke them first or pass force: true"
                )
            }
            removedGrants = dependent.map(\.id)
            if !removedGrants.isEmpty {
                let drop = Set(removedGrants)
                policy.grants.removeAll { drop.contains($0.id) }
                config.volumes = policy.grants.isEmpty ? nil : policy
            }
            config.shares.removeAll { $0.name == req.name }
            try config.validate(machineRoot: layout.root)
            try FileManager.default.createDirectory(at: layout.root, withIntermediateDirectories: true)
            try config.save(to: layout.config)
            if client.status().supervisorAlive {
                try HVFMachineSupervisor.rewriteVolumePolicy(layout: layout)
            }
        } catch let error as ConnectDecodeError {
            throw error
        } catch {
            throw Self.connectError(error)
        }
        let supervisorAlive = client.status().supervisorAlive
        return .with {
            $0.removedShare = req.name
            $0.removedGrants = removedGrants
            $0.restartRequired = supervisorAlive
        }
    }

    /// `UpsertMachineVolumeGrant` and `PUT /v1/rig/volumes/grants`.
    func upsertMachineVolumeGrant(_ req: Micropod_V1_UpsertMachineVolumeGrantRequest) throws
        -> Micropod_V1_UpsertMachineVolumeGrantResult
    {
        try Self.requireOwnerSocketForVolumeMutation("granting machine volumes")
        guard !req.id.isEmpty, !req.source.isEmpty else {
            throw ConnectDecodeError(code: .invalidArgument, message: "id and source are required")
        }
        let trustRaw = req.trust.isEmpty ? HVFVolumeGrant.TrustRequirement.any.rawValue : req.trust
        guard let trust = HVFVolumeGrant.TrustRequirement(rawValue: trustRaw) else {
            throw ConnectDecodeError(
                code: .invalidArgument, message: "trust must be any or trusted, got '\(trustRaw)'")
        }
        let client = hvfMachineClient()
        let layout = client.layout
        if layout.installInProgress {
            throw ConnectDecodeError(
                code: .failedPrecondition, message: layout.installInProgressError().localizedDescription)
        }
        let grant: HVFVolumeGrant
        let updated: Bool
        var hotReloaded = false
        do {
            // Load, change and save under machine.json's writer lock: two
            // changes at once each keep the other's.
            let writing = try HVFMachineConfig.lockConfig(layout)
            defer { writing.release() }
            var config = try Self.loadMachineConfigOrDefault(layout)
            let normalizedSource = try HVFMachineVolumePolicy.normalizeGrantSource(req.source, shares: config.shares)
            let target: String? =
                req.hasTarget && !req.target.isEmpty ? HVFMachineLayout.canonicalPath(req.target) : nil
            let matcher = HVFVolumeMatcher(
                runners: req.hasMatch ? req.match.runners : [],
                projects: req.hasMatch ? req.match.projects : [],
                scopes: req.hasMatch ? req.match.scopes : [],
                labels: req.hasMatch ? req.match.labels : [:],
                names: req.hasMatch ? req.match.names : [])
            grant = HVFVolumeGrant(
                id: req.id,
                source: normalizedSource,
                target: target,
                autoMount: req.autoMount,
                readOnly: req.readOnly,
                untrustedReadOnly: req.hasUntrustedReadOnly ? req.untrustedReadOnly : true,
                trust: trust,
                match: matcher,
                env: req.env)
            var policy = config.volumes ?? HVFMachineVolumePolicy()
            updated = policy.grants.contains { $0.id == grant.id }
            if let idx = policy.grants.firstIndex(where: { $0.id == grant.id }) {
                policy.grants[idx] = grant
            } else {
                policy.grants.append(grant)
            }
            config.volumes = policy
            try config.validate(machineRoot: layout.root)
            try FileManager.default.createDirectory(at: layout.root, withIntermediateDirectories: true)
            try config.save(to: layout.config)
            if client.status().supervisorAlive {
                try HVFMachineSupervisor.rewriteVolumePolicy(layout: layout)
                hotReloaded = true
            }
        } catch {
            throw Self.connectError(error)
        }
        return .with {
            $0.grant = Self.volumeGrantProto(grant)
            $0.updated = updated
            $0.hotReloaded = hotReloaded
        }
    }

    /// `RevokeMachineVolumeGrant` and `DELETE /v1/rig/volumes/grants/{id}`.
    func revokeMachineVolumeGrant(_ req: Micropod_V1_RevokeMachineVolumeGrantRequest) throws
        -> Micropod_V1_RevokeMachineVolumeGrantResult
    {
        try Self.requireOwnerSocketForVolumeMutation("revoking machine volume grants")
        guard !req.id.isEmpty else {
            throw ConnectDecodeError(code: .invalidArgument, message: "id is required")
        }
        let client = hvfMachineClient()
        let layout = client.layout
        if layout.installInProgress {
            throw ConnectDecodeError(
                code: .failedPrecondition, message: layout.installInProgressError().localizedDescription)
        }
        var hotReloaded = false
        do {
            // Load, change and save under machine.json's writer lock: two
            // changes at once each keep the other's.
            let writing = try HVFMachineConfig.lockConfig(layout)
            defer { writing.release() }
            var config = try Self.loadMachineConfigOrDefault(layout)
            var policy = config.volumes ?? HVFMachineVolumePolicy()
            guard policy.grants.contains(where: { $0.id == req.id }) else {
                throw ConnectDecodeError(code: .notFound, message: "volume grant '\(req.id)' does not exist")
            }
            policy.grants.removeAll { $0.id == req.id }
            config.volumes = policy.grants.isEmpty ? nil : policy
            try config.validate(machineRoot: layout.root)
            try FileManager.default.createDirectory(at: layout.root, withIntermediateDirectories: true)
            try config.save(to: layout.config)
            if client.status().supervisorAlive {
                try HVFMachineSupervisor.rewriteVolumePolicy(layout: layout)
                hotReloaded = true
            }
        } catch let error as ConnectDecodeError {
            throw error
        } catch {
            throw Self.connectError(error)
        }
        return .with {
            $0.revokedID = req.id
            $0.hotReloaded = hotReloaded
        }
    }

    /// `ExplainMachineVolumes` and `POST /v1/rig/volumes/explain`.
    func explainMachineVolumes(_ req: Micropod_V1_ExplainMachineVolumesRequest) throws
        -> Micropod_V1_ExplainMachineVolumesResult
    {
        let config: HVFMachineConfig
        do {
            config = try Self.loadMachineConfigOrDefault(hvfMachineClient().layout)
        } catch {
            throw Self.connectError(error)
        }
        var labels = req.labels
        if !req.runner.isEmpty { labels["io.micropod.runner"] = req.runner }
        if !req.project.isEmpty { labels["io.micropod.project"] = req.project }
        let input = HVFMachineVolumePolicy.EvaluationInput(
            containerName: req.containerName,
            scope: req.scope,
            labels: labels,
            trusted: req.trusted)
        let matches = HVFMachineVolumePolicy.evaluate(config: config, input: input)
        return .with {
            $0.trusted = req.trusted
            $0.matches = matches.map { m in
                .with {
                    $0.id = m.id
                    $0.source = m.source
                    $0.resolvedSource = m.resolvedSource
                    $0.target = m.target ?? ""
                    $0.autoMount = m.autoMount
                    $0.effectiveReadOnly = m.effectiveReadOnly
                    $0.env = m.env
                }
            }
        }
    }

    // MARK: - REST helper

    func restVolumeCall<M: SwiftProtobuf.Message>(_ body: () async throws -> M) async throws -> HTTPResponse {
        do {
            return unary(try await body())
        } catch let error as ConnectDecodeError {
            let status =
                [
                    ConnectWireCode.invalidArgument: 400,
                    .permissionDenied: 403,
                    .notFound: 404,
                    .failedPrecondition: 409,
                    .unavailable: 503,
                ][error.code] ?? 500
            return .json(status, ["code": error.code.rawValue, "message": error.message, "error": error.message])
        }
    }

    // MARK: - Proto conversion

    private static func volumeGrantProto(_ g: HVFVolumeGrant) -> Micropod_V1_MachineVolumeGrant {
        .with {
            $0.id = g.id
            $0.source = g.source
            $0.target = g.target ?? ""
            $0.autoMount = g.autoMount
            $0.readOnly = g.readOnly
            $0.untrustedReadOnly = g.untrustedReadOnly
            $0.trust = g.trust.rawValue
            $0.match = .with {
                $0.runners = g.match.runners
                $0.projects = g.match.projects
                $0.scopes = g.match.scopes
                $0.labels = g.match.labels
                $0.names = g.match.names
            }
            $0.env = g.env
        }
    }
}
