import Foundation
import MicropodCore
import MicropodRuntime
import SwiftProtobuf

/// `micropod machine top`: the hvf machine engine's resource series
/// (RigService's stats calls, read from the guest in this process as
/// `machine capacity` is): every container's CPU, memory, IO and disk with a
/// sparkline each, its families, or the machine. `machine stats <name>` is
/// Apple's runtime machines'.
enum MachineTopCommand {
    static let usage =
        "machine top [<container>] [--families | --machine] [--since 10m] [--step 30s] [--state running|exited|all] "
        + "[--family NAME] [--fields a,b] [--labels default|all|none] [--watch] [--interval S] [--json]"

    static func run(_ args: [String], client: HVFMachineClient, json: Bool) async throws {
        let parsed = try parseArgs(
            args, boolFlags: ["--families", "--machine", "--watch"],
            valueFlags: ["--since", "--step", "--state", "--family", "--fields", "--labels", "--interval"],
            aliases: ["-w": "--watch"], commandName: "machine top")
        guard parsed.positionals.count <= 1, !(parsed.has("--families") && parsed.has("--machine")),
            parsed.positionals.isEmpty || !(parsed.has("--families") || parsed.has("--machine"))
        else { throw UsageError(message: usage) }
        var values: [String: String] = [:]
        for name in ["since", "step", "state", "family", "fields", "labels"] {
            if let value = parsed.value("--\(name)") { values[name] = value }
        }
        // As `docker ps`: the running ones, unless --state says otherwise.
        if values["state"] == nil, parsed.positionals.isEmpty, !parsed.has("--machine") { values["state"] = "running" }
        // The table's sparklines: the last 10 minutes, 20 buckets.
        if values["since"] == nil, !json { values["since"] = "10m" }
        if values["step"] == nil, !json, values["since"] == "10m" { values["step"] = "30s" }
        let query = try Micropod_V1_EngineStatsQuery.parse(values)
        let watch = parsed.has("--watch")
        var interval = parsed.doubleValue("--interval")
        if let given = interval, !(given >= 1 && given <= 3600) {
            throw UsageError(message: "machine top: --interval is seconds from 1 to 3600")
        }
        while true {
            let output: String
            do {
                output = try await render(
                    client: client, query: query, id: parsed.positionals.first, families: parsed.has("--families"),
                    machine: parsed.has("--machine"), json: json, interval: &interval)
            } catch let error as HVFMachineClient.StatsUnavailable {
                throw MicropodError.message(
                    "\(error.code == .notFound ? "notFound" : error.code.rawValue): \(error.message)")
            }
            if watch, !json { print("\u{1B}[H\u{1B}[2J", terminator: "") }
            print(output)
            guard watch else { return }
            fflush(stdout)
            try await Task.sleep(for: .seconds(interval ?? 5))
        }
    }

    static func render(
        client: HVFMachineClient, query: Micropod_V1_EngineStatsQuery, id: String?, families: Bool, machine: Bool,
        json: Bool, interval: inout Double?
    ) async throws -> String {
        var options = JSONEncodingOptions()
        options.preserveProtoFieldNames = true
        if let id {
            let reply = try await client.engineContainerStats(id: id, query)
            if interval == nil { interval = reply.intervalSeconds }
            return json
                ? try reply.jsonString(options: options) : containerLines(reply.container).joined(separator: "\n")
        }
        if families {
            let reply = try await client.engineFamilyStats(query)
            if interval == nil { interval = reply.intervalSeconds }
            return json ? try reply.jsonString(options: options) : familyLines(reply.families)
        }
        if machine {
            let reply = try await client.engineMachineStats(query)
            if interval == nil { interval = reply.intervalSeconds }
            return json ? try reply.jsonString(options: options) : machineLines(reply).joined(separator: "\n")
        }
        let list = try await client.listEngineContainerStats(query)
        if interval == nil { interval = list.intervalSeconds }
        return json ? try list.jsonString(options: options) : listLines(list).joined(separator: "\n")
    }

    // MARK: Text

    static let bars = Array("▁▂▃▄▅▆▇█")

    /// One character per bucket, scaled to `ceiling` (the largest value
    /// when it is 0); a bucket without a value is a space.
    static func sparkline(_ values: [Double], ceiling: Double = 0) -> String {
        let top = ceiling > 0 ? ceiling : (values.filter { !$0.isNaN }.max() ?? 0)
        return String(
            values.map { value -> Character in
                guard !value.isNaN else { return " " }
                guard top > 0 else { return bars[0] }
                let index = Int((min(max(value, 0), top) / top * Double(bars.count - 1)).rounded())
                return bars[index]
            })
    }

    static func cores(_ value: Double?) -> String { value.map { String(format: "%.2f", $0) } ?? "-" }
    static func bytes(_ value: UInt64?) -> String { value.map { $0 == 0 ? "0 B" : ByteFormat.string($0) } ?? "-" }
    static func rate(_ value: Double?) -> String {
        value.map { ByteFormat.string(UInt64(max(0, $0))) + "/s" } ?? "-"
    }
    static func pct(_ value: Double?) -> String { value.map { String(format: "%.1f%%", $0) } ?? "-" }

    /// What the engine's memory-pressure rule makes of a container, when it
    /// is more than cool: "hot 24 s", "would kill", "killed", "kill failed";
    /// nil when it is cool, not judged, or never followed.
    static func guardNote(_ c: Micropod_V1_EngineContainerStats) -> String? {
        guard c.hasPressureGuard else { return nil }
        let g = c.pressureGuard
        switch g.state {
        case "hot": return String(format: "hot %.0f s", g.hotSeconds)
        case "would_kill": return "would kill"
        case "killed": return "pressure-killed"
        case "kill_failed": return "kill failed"
        default: return nil
        }
    }

    /// The memory-pressure rule's policy and counts, one line.
    static func guardLine(_ g: Micropod_V1_EnginePressureGuardSummary) -> String {
        let rule =
            g.action == "off"
            ? "off"
            : String(format: "%@ at full avg10 %.0f%% for %u s", g.action, g.fullAvg10, g.seconds)
        return "memory-pressure rule: \(rule); \(g.watched) watched, \(g.hot) hot; \(g.killsTotal) killed, "
            + "\(g.reportsTotal) would-kill, \(g.killFailuresTotal) failed kills, \(g.runsTotal) hot runs (\(g.easedTotal) eased)"
    }

    static func listLines(_ list: Micropod_V1_EngineContainerStatsList) -> [String] {
        var lines: [String] = []
        if list.hasMachine {
            lines += machineSummary(list.machine)
        }
        let rows = list.containers.map { c -> [String] in
            let l = c.latest
            let has = c.hasLatest
            let memCeiling =
                c.limits.memoryBytes > 0 && c.limits.memoryBytes < list.machine.memoryBytes
                ? Double(c.limits.memoryBytes) : 0
            return [
                c.name.isEmpty ? String(c.id.prefix(12)) : c.name,
                c.family.isEmpty ? "-" : c.family,
                c.state
                    + (c.oomKilled ? " (oom)" : c.state == "exited" || c.state == "removed" ? " (\(c.exitCode))" : "")
                    + (guardNote(c).map { ", \($0)" } ?? ""),
                has && l.hasCpuCores ? cores(l.cpuCores) : "-",
                sparkline(c.series.cpuCores, ceiling: c.limits.cpus),
                has && l.hasMemWorkingSetBytes ? bytes(l.memWorkingSetBytes) : "-",
                c.limits.memoryBytes > 0 ? ByteFormat.string(c.limits.memoryBytes) : "-",
                sparkline(c.series.memWorkingSetBytes, ceiling: memCeiling),
                has ? "\(l.hasIoReadBps ? rate(l.ioReadBps) : "-") \(l.hasIoWriteBps ? rate(l.ioWriteBps) : "-")" : "-",
                has && l.hasPids ? "\(l.pids)" : "-",
                has && l.hasRootfsBytes ? bytes(l.rootfsBytes) : "-",
                has && l.hasVolumesBytes ? bytes(l.volumesBytes) : "-",
            ]
        }
        if rows.isEmpty {
            lines.append("no containers")
        } else {
            lines.append(
                renderTable(
                    headers: [
                        "NAME", "FAMILY", "STATE", "CPU", "CPU", "MEMORY", "LIMIT", "MEMORY", "IO READ WRITE", "PIDS",
                        "ROOTFS", "VOLUMES",
                    ], rows: rows))
        }
        if list.hasSampler {
            lines.append(samplerLine(list.sampler))
        }
        return lines
    }

    static func machineSummary(_ m: Micropod_V1_EngineMachineStats) -> [String] {
        let l = m.latest
        var line =
            "machine: \(m.cpus) CPUs, cpu \(l.hasCpuCores ? cores(l.cpuCores) : "-") \(sparkline(m.series.cpuCores, ceiling: Double(m.cpus)))"
        line +=
            "  memory \(bytes(l.hasMemUsedBytes ? l.memUsedBytes : nil)) of \(ByteFormat.string(m.memoryBytes)) "
            + sparkline(m.series.memUsedBytes, ceiling: Double(m.memoryBytes))
        line += "  \(l.hasContainersRunning ? l.containersRunning : 0) running"
        let pressure =
            "pressure: cpu \(pct(l.hasCpuPressureSomePct ? l.cpuPressureSomePct : nil)), memory "
            + "\(pct(l.hasMemPressureSomePct ? l.memPressureSomePct : nil))/\(pct(l.hasMemPressureFullPct ? l.memPressureFullPct : nil)), "
            + "io \(pct(l.hasIoPressureSomePct ? l.ioPressureSomePct : nil))/\(pct(l.hasIoPressureFullPct ? l.ioPressureFullPct : nil))"
            + " (some/full)  disks: OS \(bytes(l.hasOsDiskFreeBytes ? l.osDiskFreeBytes : nil)) free"
            + (l.hasCacheDiskFreeBytes ? ", cache \(bytes(l.cacheDiskFreeBytes)) free" : "")
        return m.hasPressureGuard ? [line, pressure, guardLine(m.pressureGuard)] : [line, pressure]
    }

    static func samplerLine(_ s: Micropod_V1_EngineStatsSampler) -> String {
        String(
            format:
                "sampler: every %.0f s; last pass %.2f ms (%.2f ms CPU, %.3f ms holding the engine lock) over %u "
                + "containers; %.1f CPU-s in %llu passes; %u series, %llu points, %@ of %@",
            s.intervalSeconds, s.lastPassMs, s.lastPassCpuMs, s.lastPassLockMs, s.containersSampled, s.cpuSecondsTotal,
            s.passes, s.series, s.points, ByteFormat.string(s.memoryBytes), ByteFormat.string(s.maxMemoryBytes))
    }

    static func familyLines(_ families: [Micropod_V1_EngineFamilyStats]) -> String {
        guard !families.isEmpty else { return "no containers" }
        return renderTable(
            headers: ["FAMILY", "CONTAINERS", "RUNNING", "CPU", "CPU", "MEMORY", "MEMORY", "IO WRITE"],
            rows: families.map { f in
                let l = f.latest
                return [
                    f.name.isEmpty ? "(host)" : f.name, "\(f.containers)", "\(f.running)",
                    f.hasLatest && l.hasCpuCores ? cores(l.cpuCores) : "-", sparkline(f.series.cpuCores),
                    f.hasLatest && l.hasMemWorkingSetBytes ? bytes(l.memWorkingSetBytes) : "-",
                    sparkline(f.series.memWorkingSetBytes),
                    f.hasLatest && l.hasIoWriteBps ? rate(l.ioWriteBps) : "-",
                ]
            })
    }

    static func containerLines(_ c: Micropod_V1_EngineContainerStats) -> [String] {
        var lines = [
            "container:  \(c.name) \(c.id)",
            "image:      \(c.image)",
            "family:     \(c.family.isEmpty ? "(host)" : c.family)\(c.ownerID.isEmpty ? "" : " (created by \(c.ownerID.prefix(12)))")"
                + "\(c.trust.isEmpty ? "" : ", \(c.trust)")\(c.cacheScope.isEmpty ? "" : ", cache scope \(c.cacheScope)")",
            "limits:     \(c.limits.cpus > 0 ? String(format: "%.2f CPUs", c.limits.cpus) : "no CPU limit"), "
                + "\(ByteFormat.string(c.limits.memoryBytes)), \(c.limits.pids) pids",
            "state:      \(c.state), exit \(c.exitCode)\(c.oomKilled ? ", OOM-killed" : "")\(c.restarts > 0 ? ", \(c.restarts) restarts" : "")",
        ]
        if c.hasLatest {
            let l = c.latest
            lines.append(
                "latest:     cpu \(l.hasCpuCores ? cores(l.cpuCores) : "-"), memory \(bytes(l.hasMemWorkingSetBytes ? l.memWorkingSetBytes : nil)) "
                    + "(peak \(bytes(l.hasMemPeakBytes ? l.memPeakBytes : nil))), pids \(l.hasPids ? "\(l.pids)" : "-"), "
                    + "rootfs \(bytes(l.hasRootfsBytes ? l.rootfsBytes : nil)), volumes \(bytes(l.hasVolumesBytes ? l.volumesBytes : nil))"
            )
            lines.append(
                "memory:     pressure avg10 some \(pct(l.hasMemPressureSomeAvg10 ? l.memPressureSomeAvg10 : nil)), "
                    + "full \(pct(l.hasMemPressureFullAvg10 ? l.memPressureFullAvg10 : nil)); events since the sample before: "
                    + "max \(l.hasMemEventsMax ? "\(l.memEventsMax)" : "-"), oom \(l.hasMemEventsOom ? "\(l.memEventsOom)" : "-"), "
                    + "oom_kill \(l.hasMemEventsOomKill ? "\(l.memEventsOomKill)" : "-")")
        }
        if c.hasPressureGuard, !["", "cool", "off"].contains(c.pressureGuard.state) {
            let g = c.pressureGuard
            var line = "pressure:   \(g.state)"
            if g.hotSinceUnixMs > 0 {
                line += String(format: ", hot %.0f s (peak full avg10 %.1f%%)", g.hotSeconds, g.peakFullAvg10)
            }
            if !g.reason.isEmpty { line += "; \(g.reason)" }
            lines.append(line)
        }
        let s = c.series
        if s.count > 0 {
            lines.append("series:     \(s.count) × \(s.stepMs / 1000) s")
            for (name, values, ceiling) in [
                ("cpu_cores", s.cpuCores, c.limits.cpus), ("mem_working_set_bytes", s.memWorkingSetBytes, 0),
                ("mem_pressure_some_pct", s.memPressureSomePct, 100),
                ("mem_pressure_full_avg10", s.memPressureFullAvg10, 100), ("mem_events_max", s.memEventsMax, 0),
                ("cpu_pressure_some_pct", s.cpuPressureSomePct, 100),
                ("io_read_bps", s.ioReadBps, 0), ("io_write_bps", s.ioWriteBps, 0), ("pids", s.pids, 0),
                ("rootfs_bytes", s.rootfsBytes, 0), ("volumes_bytes", s.volumesBytes, 0),
            ] where !values.isEmpty {
                lines.append(
                    "  \(name.padding(toLength: 22, withPad: " ", startingAt: 0)) \(sparkline(values, ceiling: ceiling))"
                )
            }
        }
        return lines
    }

    static func machineLines(_ reply: Micropod_V1_EngineMachineStatsReply) -> [String] {
        var lines = machineSummary(reply.machine)
        let s = reply.machine.series
        for (name, values) in [
            ("cpu_cores", s.cpuCores), ("mem_used_bytes", s.memUsedBytes),
            ("cpu_pressure_some_pct", s.cpuPressureSomePct),
            ("mem_pressure_some_pct", s.memPressureSomePct), ("io_pressure_some_pct", s.ioPressureSomePct),
            ("containers_running", s.containersRunning), ("containers_cpu_cores", s.containersCpuCores),
            ("os_disk_read_bps", s.osDiskReadBps), ("os_disk_write_bps", s.osDiskWriteBps),
            ("cache_disk_write_bps", s.cacheDiskWriteBps),
        ] where !values.isEmpty {
            lines.append("  \(name.padding(toLength: 24, withPad: " ", startingAt: 0)) \(sparkline(values))")
        }
        lines.append(samplerLine(reply.sampler))
        return lines
    }
}
