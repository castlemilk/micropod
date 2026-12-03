import Foundation
import MicropodBuildInfo
import MicropodCore
import MicropodRuntime
import SwiftProtobuf

enum SystemCommands {
    /// The Apple runtime's status (`micropod system status`; `micropod
    /// status` shows the same under `apple:` when Apple is enabled).
    static func appleStatus(_ args: [String], _ services: Services) async throws {
        let parsed = try parseArgs(args, boolFlags: [], valueFlags: [], commandName: "system status")
        guard !parsed.has("--help") else {
            print("usage: micropod system status [--json]")
            return
        }
        let status = try await services.system.status()
        if MicropodCLI.jsonOutput {
            print(try String(data: status.jsonUTF8Data(), encoding: .utf8) ?? "{}")
            return
        }
        let stateIcon =
            status.status.lowercased() == "running"
            ? Ansi.ok(status.status) : Ansi.fail(status.status)
        print("runtime:  \(stateIcon)")
        print("cli:      \(status.cliVersion)")
        print("apiserver: \(status.apiServerVersion)")
        if !status.appRoot.isEmpty { print("approot:  \(status.appRoot)") }
    }

    static func version(_ services: Services) async throws {
        let status = try await services.system.status()
        print("micropod-cli \(MicropodBuildInfo.version)")
        print("container cli \(status.cliVersion)")
        print("apiserver \(status.apiServerVersion)")
    }

    static func df(_ args: [String], _ services: Services) async throws {
        let parsed = try parseArgs(args, boolFlags: [], valueFlags: [], commandName: "df")
        _ = parsed
        let hvf = HVFMachineClient(environment: ProcessInfo.processInfo.environment)
        // The dedicated Apple runtime's RuntimeHost is outside every engine:
        // shown whichever engine answers, so its copies are never invisible.
        async let dedicatedTask = RuntimeStorageCommands.dfReport()
        if FileManager.default.fileExists(atPath: hvf.layout.dockerSocket.path) {
            try await dfHVF(client: hvf, dedicated: await dedicatedTask)
            return
        }
        async let diskTask = services.system.diskUsage()
        async let reportTask = services.usage.report()
        let (usage, report) = try await (diskTask, reportTask)
        let dedicated = await dedicatedTask

        if MicropodCLI.jsonOutput {
            var payload: [String: Any] = [
                "images": report.images.map { entry -> [String: Any] in
                    [
                        "id": entry.image.id,
                        "names": entry.image.names,
                        "sizeBytes": entry.image.sizeBytes,
                        "createdAt": entry.image.createdAt,
                        "usedByContainerIDs": entry.usedByContainerIDs,
                        "inUse": entry.inUse,
                    ]
                },
                "volumes": report.volumes.map { entry -> [String: Any] in
                    [
                        "id": entry.volume.id,
                        "sizeBytes": entry.volume.sizeBytes,
                        "createdAt": entry.volume.createdAt,
                        "usedByContainerIDs": entry.usedByContainerIDs,
                        "inUse": entry.inUse,
                    ]
                },
                "reclaimableImageBytes": report.reclaimableImageBytes,
                "reclaimableVolumeBytes": report.reclaimableVolumeBytes,
                "stoppedContainerCount": report.stoppedContainerCount,
            ]
            if let dedicated {
                payload["dedicatedRuntime"] = RuntimeStorageCommands.dfJSON(dedicated.report, source: dedicated.source)
            }
            let data = try JSONSerialization.data(
                withJSONObject: payload, options: [.prettyPrinted, .sortedKeys])
            print(String(data: data, encoding: .utf8) ?? "{}")
            return
        }

        func row(_ name: String, _ category: Micropod_V1_DiskCategory) -> [String] {
            [
                name,
                ByteFormat.string(category.sizeBytes),
                ByteFormat.string(category.active),
                "\(category.total)",
                ByteFormat.string(category.reclaimableBytes),
            ]
        }
        let rows = [
            row("containers", usage.containers),
            row("images", usage.images),
            row("volumes", usage.volumes),
        ]
        print(renderTable(headers: ["TYPE", "SIZE", "ACTIVE", "COUNT", "RECLAIMABLE"], rows: rows))

        // Per-image usage: what's actually safe to delete.
        let imageRows = report.images
            .sorted { $0.image.sizeBytes > $1.image.sizeBytes }
            .map { entry -> [String] in
                [
                    entry.image.names.first ?? entry.image.id,
                    ByteFormat.string(entry.image.sizeBytes),
                    entry.inUse ? "\(entry.usedByContainerIDs.count) container(s)" : "unused",
                    entry.image.createdAt.isEmpty ? "-" : String(entry.image.createdAt.prefix(10)),
                ]
            }
        print("\nIMAGES")
        print(renderTable(headers: ["IMAGE", "SIZE", "IN USE", "CREATED"], rows: imageRows))

        if !report.volumes.isEmpty {
            let volumeRows = report.volumes
                .sorted { $0.volume.sizeBytes > $1.volume.sizeBytes }
                .map { entry -> [String] in
                    [
                        entry.volume.id,
                        ByteFormat.string(entry.volume.sizeBytes),
                        entry.inUse ? "\(entry.usedByContainerIDs.count) container(s)" : "unused",
                        entry.volume.createdAt.isEmpty ? "-" : String(entry.volume.createdAt.prefix(10)),
                    ]
                }
            print("\nVOLUMES")
            print(renderTable(headers: ["VOLUME", "SIZE", "IN USE", "CREATED"], rows: volumeRows))
        }

        print("")
        print(
            "Reclaimable: \(ByteFormat.string(report.reclaimableImageBytes)) images + "
                + "\(ByteFormat.string(report.reclaimableVolumeBytes)) volumes, "
                + "\(report.stoppedContainerCount) stopped container(s)")
        print("Cleanup: micropod prune [--dry-run] [--images] [--volumes] [--all]")
        if let dedicated {
            print("\n" + RuntimeStorageCommands.dfText(dedicated.report, source: dedicated.source))
        }
    }

    private static func dfHVF(
        client: HVFMachineClient, dedicated: (report: IsolatedRuntimeStorageReport, source: String)?
    ) async throws {
        async let dfTask = client.systemDF()
        async let cacheTask: HVFCacheInspection? = try? await client.cacheInspection(includeStats: true)
        let (df, cache) = try await (dfTask, cacheTask)
        let osDisk = HVFMachineDisks.sizes(.os, layout: client.layout)
        let cacheDisk = HVFMachineDisks.sizes(.cache, layout: client.layout)
        let cacheUsed = cache?.totals?.totalBytes ?? 0
        let cacheActive = cache?.totals?.inUseCount ?? 0
        let cacheUnits = cache?.totals?.unitCount ?? 0

        if MicropodCLI.jsonOutput {
            var payload: [String: Any] = [
                "engine": "hvf",
                "images": df.imageEntries.map { entry -> [String: Any] in
                    [
                        "id": entry.id,
                        "names": entry.names,
                        "sizeBytes": entry.sizeBytes,
                        "containers": entry.containers,
                        "inUse": entry.containers > 0,
                    ]
                },
                "volumes": df.volumeEntries.map { entry -> [String: Any] in
                    [
                        "id": entry.name,
                        "sizeBytes": entry.sizeBytes,
                        "refCount": entry.refCount,
                        "inUse": entry.refCount > 0,
                    ]
                },
                "summary": [
                    "images": [
                        "sizeBytes": df.images.sizeBytes, "active": df.images.activeCount,
                        "count": df.images.totalCount, "reclaimableBytes": df.images.reclaimableBytes,
                    ],
                    "containers": [
                        "sizeBytes": df.containers.sizeBytes, "active": df.containers.activeCount,
                        "count": df.containers.totalCount, "reclaimableBytes": df.containers.reclaimableBytes,
                    ],
                    "volumes": [
                        "sizeBytes": df.volumes.sizeBytes, "active": df.volumes.activeCount,
                        "count": df.volumes.totalCount, "reclaimableBytes": df.volumes.reclaimableBytes,
                    ],
                    "buildCache": [
                        "sizeBytes": df.buildCache.sizeBytes, "active": df.buildCache.activeCount,
                        "count": df.buildCache.totalCount, "reclaimableBytes": df.buildCache.reclaimableBytes,
                    ],
                    "hvfCaches": [
                        "sizeBytes": cacheUsed, "active": cacheActive,
                        "count": cacheUnits, "l0Bytes": cache?.totals?.l0Bytes ?? 0,
                        "l1Bytes": cache?.totals?.l1Bytes ?? 0,
                    ],
                ],
                "reclaimableImageBytes": df.images.reclaimableBytes,
                "reclaimableVolumeBytes": df.volumes.reclaimableBytes,
                "reclaimableBuildCacheBytes": df.buildCache.reclaimableBytes,
                "stoppedContainerCount": max(0, df.containers.totalCount - df.containers.activeCount),
            ]
            var hostDisks: [String: Any] = [:]
            if let osDisk {
                hostDisks["os"] = [
                    "imageBytes": osDisk.imageBytes,
                    "allocatedBytes": osDisk.allocatedBytes ?? 0,
                    "filesystemBytes": osDisk.filesystemBytes ?? 0,
                ]
            }
            if let cacheDisk {
                hostDisks["cache"] = [
                    "imageBytes": cacheDisk.imageBytes,
                    "allocatedBytes": cacheDisk.allocatedBytes ?? 0,
                    "filesystemBytes": cacheDisk.filesystemBytes ?? 0,
                ]
            }
            payload["hostDisks"] = hostDisks
            if let dedicated {
                payload["dedicatedRuntime"] = RuntimeStorageCommands.dfJSON(dedicated.report, source: dedicated.source)
            }
            let data = try JSONSerialization.data(
                withJSONObject: payload, options: [.prettyPrinted, .sortedKeys])
            print(String(decoding: data, as: UTF8.self))
            return
        }

        func row(_ name: String, _ cat: HVFSystemDFReport.Category) -> [String] {
            [
                name,
                ByteFormat.string(cat.sizeBytes),
                "\(cat.activeCount)",
                "\(cat.totalCount)",
                ByteFormat.string(cat.reclaimableBytes),
            ]
        }
        var rows = [
            row("images", df.images),
            row("containers", df.containers),
            row("volumes", df.volumes),
            row("build-cache", df.buildCache),
        ]
        if cache != nil {
            rows.append([
                "caches.ext4",
                ByteFormat.string(cacheUsed),
                "\(cacheActive)",
                "\(cacheUnits)",
                "use `micropod cache prune --dry-run`",
            ])
        }
        print("ENGINE: hvf (\(client.layout.root.path))")
        print(renderTable(headers: ["TYPE", "SIZE", "ACTIVE", "COUNT", "RECLAIMABLE"], rows: rows))

        if osDisk != nil || cacheDisk != nil {
            var diskRows: [[String]] = []
            if let osDisk {
                diskRows.append([
                    "disk.ext4 (OS)",
                    ByteFormat.string(osDisk.allocatedBytes ?? 0),
                    ByteFormat.string(osDisk.imageBytes),
                ])
            }
            if let cacheDisk {
                diskRows.append([
                    "caches.ext4",
                    ByteFormat.string(cacheDisk.allocatedBytes ?? 0),
                    ByteFormat.string(cacheDisk.imageBytes),
                ])
            }
            print("\nHOST APFS DISKS")
            print(renderTable(headers: ["DISK", "ALLOCATED", "VIRTUAL"], rows: diskRows))
        }

        if !df.imageEntries.isEmpty {
            let imageRows = df.imageEntries
                .sorted { $0.sizeBytes > $1.sizeBytes }
                .prefix(20)
                .map { entry -> [String] in
                    [
                        entry.names.first ?? String(entry.id.prefix(19)),
                        ByteFormat.string(entry.sizeBytes),
                        entry.containers > 0 ? "\(entry.containers) container(s)" : "unused",
                    ]
                }
            print("\nIMAGES (top \(imageRows.count) of \(df.imageEntries.count))")
            print(renderTable(headers: ["IMAGE", "SIZE", "IN USE"], rows: Array(imageRows)))
        }

        let nonEmptyVolumes = df.volumeEntries.filter { $0.sizeBytes > 0 }
        if !nonEmptyVolumes.isEmpty {
            let volumeRows =
                nonEmptyVolumes
                .sorted { $0.sizeBytes > $1.sizeBytes }
                .prefix(15)
                .map { entry -> [String] in
                    [
                        entry.name,
                        ByteFormat.string(entry.sizeBytes),
                        entry.refCount > 0 ? "\(entry.refCount) container(s)" : "unused",
                    ]
                }
            print("\nVOLUMES (top \(volumeRows.count) non-empty of \(df.volumeEntries.count))")
            print(renderTable(headers: ["VOLUME", "SIZE", "IN USE"], rows: Array(volumeRows)))
        }

        print("")
        print(
            "Reclaimable in HVF: \(ByteFormat.string(df.images.reclaimableBytes)) images + "
                + "\(ByteFormat.string(df.volumes.reclaimableBytes)) volumes + "
                + "\(ByteFormat.string(df.buildCache.reclaimableBytes)) build cache")
        if let dedicated {
            print("\n" + RuntimeStorageCommands.dfText(dedicated.report, source: dedicated.source))
        }
    }

    /// System-level prune: stopped containers, dangling (or with --all every
    /// unused) image, and unused volumes — with a dry-run preview grounded
    /// in live in-use computation.
    static func systemPrune(_ args: [String], _ services: Services) async throws {
        let parsed = try parseArgs(
            args, boolFlags: ["--dry-run", "--images", "--volumes", "--all"], valueFlags: [],
            commandName: "prune")
        let report = try await services.usage.report()

        let pruneImages = parsed.has("--images") || parsed.has("--all")
        let pruneVolumes = parsed.has("--volumes") || parsed.has("--all")
        let dryRun = parsed.has("--dry-run")

        let stoppedIDs = report.containers.filter { !$0.running }.map { $0.container.id }
        let unusedImages = report.images.filter { !$0.inUse }
        let unusedVolumes = pruneVolumes ? report.volumes.filter { !$0.inUse } : []
        // Bare prune keeps docker's default: dangling images only. --images /
        // --all escalate to every unused image.
        let danglingOnly = !pruneImages

        if dryRun {
            print("Dry run — would remove:")
            print("  \(stoppedIDs.count) stopped container(s)")
            let imageBytes = danglingOnly ? 0 : unusedImages.reduce(0) { $0 + $1.image.sizeBytes }
            print(
                "  \(danglingOnly ? "dangling" : "\(unusedImages.count) unused") image(s)"
                    + (danglingOnly ? "" : ", \(ByteFormat.string(imageBytes))"))
            print(
                "  \(unusedVolumes.count) unused volume(s), "
                    + ByteFormat.string(unusedVolumes.reduce(0) { $0 + $1.volume.sizeBytes }))
            if !danglingOnly {
                for image in unusedImages {
                    print("    image \(image.image.names.first ?? image.image.id)")
                }
            }
            for volume in unusedVolumes {
                print("    volume \(volume.volume.id)")
            }
            return
        }

        var reclaimed: UInt64 = 0
        for id in stoppedIDs {
            if (try? await services.containers.delete(id, force: true)) != nil {
                print("deleted container \(id)")
            }
        }

        let imagesBefore = try await services.images.list()
        _ = try? await services.images.prune(danglingOnly: danglingOnly)
        let imagesAfter = try await services.images.list()
        let imageIDsAfter = Set(imagesAfter.map { $0.id })
        let deletedImages = imagesBefore.filter { !imageIDsAfter.contains($0.id) }
        reclaimed += deletedImages.reduce(0) { $0 + $1.sizeBytes }
        for image in deletedImages {
            print("deleted image \(image.names.first ?? image.id)")
        }

        if pruneVolumes {
            let volumesBefore = try await services.volumes.list()
            _ = try? await services.volumes.prune()
            let volumesAfter = try await services.volumes.list()
            let volumeIDsAfter = Set(volumesAfter.map { $0.id })
            let deletedVolumes = volumesBefore.filter { !volumeIDsAfter.contains($0.id) }
            reclaimed += deletedVolumes.reduce(0) { $0 + $1.sizeBytes }
            for volume in deletedVolumes {
                print("deleted volume \(volume.id)")
            }
        }
        print("Reclaimed ~\(ByteFormat.string(reclaimed))")
    }

    static func machines(_ args: [String], _ services: Services) async throws {
        guard let sub = args.first else {
            try await machineList([], services)
            return
        }
        switch sub {
        case "ls", "list": try await machineList(Array(args.dropFirst()), services)
        case "create":
            let parsed = try parseArgs(
                Array(args.dropFirst()),
                boolFlags: [],
                valueFlags: ["--name", "--cpus", "--memory"],
                commandName: "machine create")
            guard let image = parsed.positionals.first else {
                throw UsageError(message: "machine create <image> [--name n] [--cpus n] [--memory 2GB]")
            }
            try await services.machines.create(
                image: image,
                name: parsed.value("--name"),
                cpus: parsed.value("--cpus"),
                memory: parsed.value("--memory"))
            print("Created machine")
        case "rm", "delete":
            let parsed = try parseArgs(
                Array(args.dropFirst()), boolFlags: [], valueFlags: [], commandName: "machine rm")
            guard let name = parsed.positionals.first else {
                throw UsageError(message: "machine rm <name>")
            }
            try await services.machines.delete(name)
            print("Deleted machine \(name)")
        case "stop":
            let parsed = try parseArgs(
                Array(args.dropFirst()), boolFlags: [], valueFlags: [], commandName: "machine stop")
            guard let name = parsed.positionals.first else {
                throw UsageError(message: "machine stop <name>")
            }
            try await services.machines.stop(name)
            print("Stopped machine \(name)")
        case "run":
            let parsed = try parseArgs(
                Array(args.dropFirst()),
                boolFlags: [],
                valueFlags: ["--env", "-e", "--workdir", "-w"],
                commandName: "machine run")
            guard let name = parsed.positionals.first else {
                throw UsageError(
                    message: "machine run <name> [--env K=V]... [--workdir dir] -- <exe> [args...]")
            }
            let command = Array(parsed.positionals.dropFirst())
            guard !command.isEmpty else {
                throw UsageError(
                    message: "machine run <name> [--env K=V]... [--workdir dir] -- <exe> [args...]")
            }
            var extraArgs: [String] = []
            for env in parsed.values("--env") + parsed.values("-e") { extraArgs += ["--env", env] }
            if let workdir = parsed.value("--workdir") ?? parsed.value("-w") {
                extraArgs += ["--workdir", workdir]
            }
            for try await chunk in services.machines.runStreaming(
                name: name, extraArgs: extraArgs, command: command)
            {
                FileHandle.standardOutput.write(chunk)
            }
        case "logs":
            let parsed = try parseArgs(
                Array(args.dropFirst()),
                boolFlags: ["--follow", "--boot"],
                valueFlags: ["--tail"],
                aliases: ["-f": "--follow", "-n": "--tail"],
                commandName: "machine logs")
            guard let name = parsed.positionals.first else {
                throw UsageError(message: "machine logs <name> [-f] [-n N] [--boot]")
            }
            let tail = parsed.intValue("--tail", default: 100)
            let boot = parsed.has("--boot")
            if parsed.has("--follow") {
                for try await line in services.machines.streamLogs(name, tail: tail, boot: boot) {
                    print(line.text)
                }
            } else {
                for line in try await services.machines.logs(name, tail: tail, boot: boot) { print(line.text) }
            }
        case "stats":
            let parsed = try parseArgs(
                Array(args.dropFirst()), boolFlags: [], valueFlags: [], commandName: "machine stats")
            let snapshot = try await MachineStatsSampler(client: services.client)
                .snapshot(id: parsed.positionals.first)
            if MicropodCLI.jsonOutput {
                print(try snapshot.jsonString())
                return
            }
            if snapshot.machines.isEmpty {
                print("No running machines")
                return
            }
            let rows = snapshot.machines.map { m in
                [
                    m.id,
                    String(format: "%.1f%%", m.cpuPercent),
                    "\(ByteFormat.string(m.memoryUsedBytes)) / \(ByteFormat.string(m.memoryLimitBytes))",
                    "↓\(ByteFormat.string(m.networkRxBytes)) ↑\(ByteFormat.string(m.networkTxBytes))",
                    "r \(ByteFormat.string(m.blockReadBytes)) w \(ByteFormat.string(m.blockWriteBytes))",
                    "\(m.pids)",
                    m.containerID,
                ]
            }
            print(
                renderTable(
                    headers: ["MACHINE", "CPU", "MEMORY", "NET", "BLOCK", "PIDS", "CONTAINER"], rows: rows))
        case "properties":
            let properties = try await services.machines.properties()
            if MicropodCLI.jsonOutput {
                let data = try JSONSerialization.data(withJSONObject: properties, options: [.prettyPrinted])
                print(String(data: data, encoding: .utf8) ?? "")
                return
            }
            for (section, entries) in properties.sorted(by: { $0.key < $1.key }) {
                print(Ansi.paint(section, Ansi.bold))
                for (key, value) in entries.sorted(by: { $0.key < $1.key }) {
                    print("  \(key): \(value.displayString)")
                }
            }
        default:
            if sub.hasPrefix("-") {
                try await machineList(args, services)
            } else {
                throw UsageError(message: "unknown machines subcommand '\(sub)'")
            }
        }
    }

    static func machineList(_ args: [String], _ services: Services) async throws {
        _ = try parseArgs(args, boolFlags: [], valueFlags: [], commandName: "machines")
        let machines = try await services.machines.list()
        if MicropodCLI.jsonOutput {
            let encoder = JSONEncoder()
            encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
            let data = try encoder.encode(machines)
            print(String(data: data, encoding: .utf8) ?? "")
            return
        }
        let rows = machines.map { machine in
            [
                machine.name + (machine.defaultMachine == true ? " *" : ""),
                machine.state ?? "—",
                machine.ip ?? "—",
                machine.cpus.map { "\($0)" } ?? "—",
                machine.memory ?? "—",
                relativeAge(from: machine.created ?? ""),
            ]
        }
        print(renderTable(headers: ["NAME", "STATE", "IP", "CPUS", "MEMORY", "CREATED"], rows: rows))
    }

    static func system(_ args: [String], _ services: Services) async throws {
        guard let sub = args.first else {
            throw UsageError(message: "system start|stop|logs|status")
        }
        switch sub {
        case "start":
            try await services.system.start()
            print("Runtime started")
        case "stop":
            try await services.system.stop()
            print("Runtime stopped")
        case "status":
            try await appleStatus(Array(args.dropFirst()), services)
        case "logs":
            try await systemLogs(Array(args.dropFirst()), services)
        default:
            throw UsageError(message: "unknown system subcommand '\(sub)'")
        }
    }

    static func systemLogs(_ args: [String], _ services: Services) async throws {
        let parsed = try parseArgs(
            args,
            boolFlags: ["--follow"],
            valueFlags: ["--last", "--level"],
            aliases: ["-f": "--follow", "-n": "--last"],
            commandName: "system logs")
        let last = parsed.value("--last") ?? "5m"
        let output = try await services.system.systemLogs(last: last)
        var lines = output.split(separator: "\n").map(String.init)
        if let level = parsed.value("--level")?.lowercased() {
            lines =
                level == "error" || level == "err"
                ? lines.filter {
                    $0.localizedCaseInsensitiveContains("error") || $0.localizedCaseInsensitiveContains("fail")
                        || $0.localizedCaseInsensitiveContains("panic")
                }
                : lines.filter { $0.lowercased().contains(level) }
        }
        if parsed.has("--follow") {
            for line in lines { print(line) }
            while true {
                try await Task.sleep(for: .seconds(2))
                let fresh = try await services.system.systemLogs(last: last).split(separator: "\n").map(String.init)
                for line in fresh.suffix(from: min(lines.count, fresh.count)) where !lines.contains(line) {
                    print(line)
                }
            }
        } else {
            for line in lines { print(line) }
        }
    }
}
