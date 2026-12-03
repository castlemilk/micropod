import Foundation
import MicropodCore
import SwiftProtobuf

/// Per-project and per-GitHub-runner HVF machine volume tools: each calls one
/// `RigService` RPC on the API daemon over the owner's private Unix socket.
enum MachineVolumeTools {
    static let names: Set<String> = [
        "machine_volumes",
        "machine_volume_share",
        "machine_volume_grant",
        "machine_volume_revoke",
        "machine_volume_explain",
    ]

    static func call(_ name: String, _ args: MCPArguments, api: LocalAPI) async throws -> String {
        switch name {
        case "machine_volumes":
            let reply = try await api.unary(
                "RigService", "GetMachineVolumes", Micropod_V1_Empty(), as: Micropod_V1_MachineVolumes.self)
            return try jsonText(reply)

        case "machine_volume_share":
            let action = args.string("action")
            let shareName = args.string("name")
            switch action {
            case "add":
                guard let hostPath = args.optionalString("host_path"), !hostPath.isEmpty else {
                    throw MCPArgumentError(message: "machine_volume_share: action 'add' requires host_path")
                }
                let req = Micropod_V1_UpsertMachineVolumeShareRequest.with {
                    $0.name = shareName
                    $0.hostPath = hostPath
                    if let guestPath = args.optionalString("guest_path"), !guestPath.isEmpty {
                        $0.guestPath = guestPath
                    }
                    $0.readOnly = args.flag("read_only")
                    if let defAccess = args.optionalString("default_access") {
                        $0.defaultAccess = defAccess
                    }
                    $0.required = args.flag("required")
                }
                let reply = try await api.unary(
                    "RigService", "UpsertMachineVolumeShare", req, as: Micropod_V1_UpsertMachineVolumeShareResult.self)
                return try jsonText(reply)

            case "remove":
                let req = Micropod_V1_RemoveMachineVolumeShareRequest.with {
                    $0.name = shareName
                    $0.force = args.flag("force")
                }
                let reply = try await api.unary(
                    "RigService", "RemoveMachineVolumeShare", req, as: Micropod_V1_RemoveMachineVolumeShareResult.self)
                return try jsonText(reply)

            default:
                throw MCPArgumentError(
                    message: "machine_volume_share: unknown action '\(action)' (expected add or remove)")
            }

        case "machine_volume_grant":
            let labels = try parseKeyValueList(args.list("labels"), flag: "labels", tool: "machine_volume_grant")
            let env = try parseKeyValueList(args.list("env"), flag: "env", tool: "machine_volume_grant")
            let req = Micropod_V1_UpsertMachineVolumeGrantRequest.with {
                $0.id = args.string("id")
                $0.source = args.string("source")
                if let target = args.optionalString("target"), !target.isEmpty {
                    $0.target = target
                }
                $0.autoMount = args.flag("auto_mount")
                $0.readOnly = args.flag("read_only")
                if let untrustedRO = args.bool("untrusted_read_only") {
                    $0.untrustedReadOnly = untrustedRO
                }
                if let trust = args.optionalString("trust") {
                    $0.trust = trust
                }
                $0.match = .with {
                    $0.runners = args.list("runners")
                    $0.projects = args.list("projects")
                    $0.scopes = args.list("scopes")
                    $0.labels = labels
                    $0.names = args.list("names")
                }
                $0.env = env
            }
            let reply = try await api.unary(
                "RigService", "UpsertMachineVolumeGrant", req, as: Micropod_V1_UpsertMachineVolumeGrantResult.self)
            return try jsonText(reply)

        case "machine_volume_revoke":
            let req = Micropod_V1_RevokeMachineVolumeGrantRequest.with {
                $0.id = args.string("id")
            }
            let reply = try await api.unary(
                "RigService", "RevokeMachineVolumeGrant", req, as: Micropod_V1_RevokeMachineVolumeGrantResult.self)
            return try jsonText(reply)

        case "machine_volume_explain":
            let labels = try parseKeyValueList(args.list("labels"), flag: "labels", tool: "machine_volume_explain")
            let trust = args.optionalString("trust") ?? "untrusted"
            let req = Micropod_V1_ExplainMachineVolumesRequest.with {
                $0.runner = args.optionalString("runner") ?? ""
                $0.project = args.optionalString("project") ?? ""
                $0.scope = args.optionalString("scope") ?? ""
                $0.labels = labels
                $0.containerName = args.optionalString("name") ?? ""
                $0.trusted = (trust == "trusted")
            }
            let reply = try await api.unary(
                "RigService", "ExplainMachineVolumes", req, as: Micropod_V1_ExplainMachineVolumesResult.self)
            return try jsonText(reply)

        default:
            throw MicropodError.message("\(name) is not a machine volume tool")
        }
    }

    static func parseKeyValueList(_ items: [String], flag: String, tool: String) throws -> [String: String] {
        var result: [String: String] = [:]
        for item in items {
            guard let eq = item.firstIndex(of: "="), eq != item.startIndex else {
                throw MCPArgumentError(message: "\(tool): \(flag) entries must be KEY=VALUE, got '\(item)'")
            }
            let key = String(item[..<eq])
            let value = String(item[item.index(after: eq)...])
            result[key] = value
        }
        return result
    }

    private static func jsonText<M: SwiftProtobuf.Message>(_ message: M) throws -> String {
        var options = JSONEncodingOptions()
        options.alwaysPrintInt64sAsNumbers = false
        return try message.jsonString(options: options)
    }
}
