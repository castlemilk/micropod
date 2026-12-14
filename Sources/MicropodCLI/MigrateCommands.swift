import Foundation
import MicropodCore
import MicropodRuntime

enum MigrateCommands {
    static func dispatch(_ args: [String], _ services: Services) async throws {
        guard let sub = args.first else {
            throw UsageError(
                message:
                    "migrate docker [--socket <path>] [--dry-run] [--image <ref>…] [--volume <name>…] "
                    + "[--allow-live] [--replace] [--resume <job-id>] [--clean <job-id>] [--runtime r] [--json]")
        }
        switch sub {
        case "docker":
            try await docker(Array(args.dropFirst()), services)
        default:
            throw UsageError(message: "unknown migrate source '\(sub)' — expected `docker`")
        }
    }

    private static func docker(_ args: [String], _ services: Services) async throws {
        let parsed = try parseArgs(
            args,
            boolFlags: ["--dry-run", "--allow-live", "--replace", "--json"],
            valueFlags: ["--socket", "--image", "--volume", "--resume", "--clean", "--runtime"],
            commandName: "migrate docker")

        if let cleanJobID = parsed.value("--clean") {
            let removed = try DockerMigration.cleanupStaging(jobID: cleanJobID)
            if MicropodCLI.jsonOutput || parsed.has("--json") {
                try emitJSON(["jobID": cleanJobID, "removed": removed ? "true" : "false"])
            } else {
                print(
                    removed
                        ? "Cleaned owned migration staging for \(cleanJobID)"
                        : "No staging directory found for \(cleanJobID)")
            }
            return
        }

        let socketPath =
            parsed.value("--socket")
            ?? DockerMigration.candidateSourceSockets().first
        guard let socketPath, FileManager.default.fileExists(atPath: socketPath) else {
            throw MicropodError.message(
                "notFound: no source Docker socket found — pass --socket /path/to/docker.sock")
        }

        let images = parsed.values("--image")
        let volumes = parsed.values("--volume")
        let inv = try DockerMigration.inventory(
            socketPath: socketPath,
            selectedImages: images.isEmpty ? nil : images,
            selectedVolumes: volumes.isEmpty ? nil : volumes)

        if parsed.has("--dry-run") {
            if MicropodCLI.jsonOutput || parsed.has("--json") {
                try emitJSON(inv)
                return
            }
            print("Docker migration dry-run inventory (source \(inv.sourceSocket), read-only):")
            print(
                "  Images:      \(inv.images.count) (\(ByteFormat.string(inv.estimatedImageBytes)))")
            for img in inv.images {
                print("    - \(img.reference) [\(img.platform)] \(ByteFormat.string(img.sizeBytes))")
            }
            print(
                "  Volumes:     \(inv.volumes.count) (\(ByteFormat.string(inv.estimatedVolumeBytes))"
                    + (inv.unknownVolumeSizes > 0 ? ", \(inv.unknownVolumeSizes) size unknown" : "") + ")")
            for vol in inv.volumes {
                print("    - \(vol.name) (\(vol.consistencyRequirement))")
            }
            if !inv.unsupportedItems.isEmpty {
                print("  Unsupported (not transferred automatically):")
                for item in inv.unsupportedItems {
                    print("    - [\(item.kind)] \(item.name): \(item.reason)")
                }
            }
            return
        }

        let runtime = parsed.value("--runtime")
        let targetEngine = runtime ?? "default"
        let target = DockerMigrationTarget(
            engineName: targetEngine,
            loadImage: { candidate, stagedTar, _ in
                try await services.images.load(from: stagedTar.path, runtime: runtime)
                return "\(targetEngine):\(candidate.reference)"
            },
            resolveVolumeTransfer: { candidate in
                let sourceImg = URL(fileURLWithPath: candidate.mountpoint)
                let existingVolumes = try await services.volumes.list(runtime: runtime)
                if let existing = existingVolumes.first(where: { $0.id == candidate.name }),
                    !existing.source.isEmpty
                {
                    return (sourceImg, URL(fileURLWithPath: existing.source))
                }
                try await services.volumes.create(
                    name: candidate.name, size: nil, labels: ["com.micropod.migrated-from=docker"],
                    options: [], runtime: runtime)
                let refreshed = try await services.volumes.list(runtime: runtime)
                let created = try VolumeClone.requireVolume(
                    refreshed.first(where: { $0.id == candidate.name }), named: candidate.name)
                return (sourceImg, URL(fileURLWithPath: created.source))
            })

        let jobID = parsed.value("--resume") ?? "mig-\(UUID().uuidString.prefix(8).lowercased())"
        let journal = try await DockerMigration.execute(
            inventory: inv,
            target: target,
            jobID: jobID,
            allowLiveVolumes: parsed.has("--allow-live"),
            replaceExistingVolumes: parsed.has("--replace"))

        if MicropodCLI.jsonOutput || parsed.has("--json") {
            try emitJSON(journal)
            return
        }
        let promoted = journal.items.filter { $0.phase == .promoted }.count
        print(
            "Migration \(journal.jobID) complete (\(promoted)/\(journal.items.count) item(s) promoted to \(targetEngine))"
        )
        print("Run `micropod migrate docker --clean \(journal.jobID)` to remove owned staging files")
    }

    private static func emitJSON<T: Encodable>(_ value: T) throws {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        encoder.dateEncodingStrategy = .iso8601
        let data = try encoder.encode(value)
        print(String(data: data, encoding: .utf8) ?? "")
    }
}
