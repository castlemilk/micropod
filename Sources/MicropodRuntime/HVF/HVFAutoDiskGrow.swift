import Darwin
import Foundation
import MicropodCore

/// Host-APFS-aware automatic disk growth policy for the HVF machine's sparse
/// OS (`disk.ext4`) and cache (`caches.ext4`) disks.
///
/// Safety invariants:
/// - Never grows a disk if doing so would reduce host macOS volume free space
///   below `max(50 GiB, 15% of host volume)`.
/// - Bounds each disk to a sane per-host cap (`min(512 GiB, 35% of host)` for
///   OS disk, `min(256 GiB, 25% of host)` for cache disk) and grows in modest
///   steps (`+32 GiB` OS, `+16 GiB` cache) with a cooldown between grows.
/// - For non-`sparse_super2` disks, grows live online with zero VM restart via
///   `POST /v1/disks/grow` + `RESIZE_FS`.
/// - For legacy `sparse_super2` disks, queues the grow target in
///   `HVFMachineResources` (`resources.json`) so the next start/upgrade expands
///   it automatically via `growPendingDisks()`.
public struct HVFAutoDiskGrowPolicy: Sendable, Equatable {
    public var minHostReserveBytes: UInt64
    public var hostReservePercent: UInt64
    public var osDiskLowWaterPercent: UInt64
    public var osDiskMinFreeBytes: UInt64
    public var osDiskStepBytes: UInt64
    public var osDiskMaxBytes: UInt64
    public var osDiskMaxHostPercent: UInt64
    public var cacheDiskLowWaterPercent: UInt64
    public var cacheDiskMinFreeBytes: UInt64
    public var cacheDiskStepBytes: UInt64
    public var cacheDiskMaxBytes: UInt64
    public var cacheDiskMaxHostPercent: UInt64
    public var pollInterval: Duration
    public var cooldown: Duration

    public init(
        minHostReserveBytes: UInt64 = 50 << 30,
        hostReservePercent: UInt64 = 15,
        osDiskLowWaterPercent: UInt64 = 15,
        osDiskMinFreeBytes: UInt64 = 16 << 30,
        osDiskStepBytes: UInt64 = 32 << 30,
        osDiskMaxBytes: UInt64 = 512 << 30,
        osDiskMaxHostPercent: UInt64 = 35,
        cacheDiskLowWaterPercent: UInt64 = 15,
        cacheDiskMinFreeBytes: UInt64 = 12 << 30,
        cacheDiskStepBytes: UInt64 = 16 << 30,
        cacheDiskMaxBytes: UInt64 = 256 << 30,
        cacheDiskMaxHostPercent: UInt64 = 25,
        pollInterval: Duration = .seconds(60),
        cooldown: Duration = .seconds(600)
    ) {
        self.minHostReserveBytes = minHostReserveBytes
        self.hostReservePercent = hostReservePercent
        self.osDiskLowWaterPercent = osDiskLowWaterPercent
        self.osDiskMinFreeBytes = osDiskMinFreeBytes
        self.osDiskStepBytes = osDiskStepBytes
        self.osDiskMaxBytes = osDiskMaxBytes
        self.osDiskMaxHostPercent = osDiskMaxHostPercent
        self.cacheDiskLowWaterPercent = cacheDiskLowWaterPercent
        self.cacheDiskMinFreeBytes = cacheDiskMinFreeBytes
        self.cacheDiskStepBytes = cacheDiskStepBytes
        self.cacheDiskMaxBytes = cacheDiskMaxBytes
        self.cacheDiskMaxHostPercent = cacheDiskMaxHostPercent
        self.pollInterval = pollInterval
        self.cooldown = cooldown
    }

    public enum Decision: Sendable, Equatable {
        case grow(targetBytes: UInt64, deltaBytes: UInt64)
        case skip(reason: String)
    }

    public func hostReserveBytes(hostTotal: UInt64) -> UInt64 {
        max(minHostReserveBytes, hostTotal / 100 * hostReservePercent)
    }

    public func lowWaterBytes(disk: HVFMachineDisks.Disk, guestTotal: UInt64) -> UInt64 {
        switch disk {
        case .os:
            return max(guestTotal / 100 * osDiskLowWaterPercent, osDiskMinFreeBytes)
        case .cache:
            return max(guestTotal / 100 * cacheDiskLowWaterPercent, cacheDiskMinFreeBytes)
        }
    }

    public func stepBytes(disk: HVFMachineDisks.Disk) -> UInt64 {
        disk == .os ? osDiskStepBytes : cacheDiskStepBytes
    }

    public func capBytes(disk: HVFMachineDisks.Disk, hostTotal: UInt64) -> UInt64 {
        switch disk {
        case .os:
            let pctCap = hostTotal / 100 * osDiskMaxHostPercent
            return pctCap > 0 ? min(osDiskMaxBytes, pctCap) : osDiskMaxBytes
        case .cache:
            let pctCap = hostTotal / 100 * cacheDiskMaxHostPercent
            return pctCap > 0 ? min(cacheDiskMaxBytes, pctCap) : cacheDiskMaxBytes
        }
    }

    /// Decides whether `disk` should grow given current guest usage, sparse
    /// image size, and host Mac APFS volume headroom.
    public func decide(
        disk: HVFMachineDisks.Disk,
        guestTotal: UInt64,
        guestFree: UInt64,
        currentImageBytes: UInt64,
        hostTotal: UInt64,
        hostFree: UInt64,
        pendingTargetBytes: UInt64? = nil
    ) -> Decision {
        guard guestTotal > 0, currentImageBytes > 0, hostTotal > 0 else {
            return .skip(reason: "disk geometry unavailable")
        }
        let lowWater = lowWaterBytes(disk: disk, guestTotal: guestTotal)
        guard guestFree < lowWater else {
            return .skip(reason: "guest free space above low-water threshold")
        }
        let step = stepBytes(disk: disk)
        let cap = capBytes(disk: disk, hostTotal: hostTotal)
        let desired = min(cap, align4KiB(currentImageBytes &+ step))
        guard desired > currentImageBytes else {
            return .skip(reason: "disk already at or above auto-grow cap (\(HVFMachineDisks.gib(cap)))")
        }
        if let pending = pendingTargetBytes, pending >= desired {
            return .skip(reason: "pending grow to \(HVFMachineDisks.gib(pending)) already queued")
        }
        let delta = desired - currentImageBytes
        let reserve = hostReserveBytes(hostTotal: hostTotal)
        guard hostFree > reserve, hostFree - reserve >= delta else {
            return .skip(
                reason: "host APFS headroom insufficient (\(HVFMachineDisks.gib(hostFree)) free, "
                    + "reserve \(HVFMachineDisks.gib(reserve)), need +\(HVFMachineDisks.gib(delta)))")
        }
        return .grow(targetBytes: desired, deltaBytes: delta)
    }

    private func align4KiB(_ bytes: UInt64) -> UInt64 {
        (bytes &+ 4095) & ~UInt64(4095)
    }
}

/// Periodic supervisor helper that checks guest disk pressure against host APFS
/// headroom and expands disks online (when supported) or schedules a pending
/// grow for the next start (for legacy `sparse_super2` disks).
enum HVFAutoDiskGrower {
    static func hostVolumeSpace(at url: URL) -> (total: UInt64, free: UInt64)? {
        var st = statvfs()
        guard statvfs(url.path, &st) == 0 else { return nil }
        let frsize = UInt64(st.f_frsize)
        guard frsize > 0 else { return nil }
        return (total: UInt64(st.f_blocks) * frsize, free: UInt64(st.f_bavail) * frsize)
    }

    static func guestDisks(dockerSocket: URL, timeout: Duration = .seconds(2)) async -> HVFGuestCapacity.Disks? {
        guard let body = await HVFUnixHTTP.get(dockerSocket.path, "/micropod/capacity", timeout: timeout) else {
            return nil
        }
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        return (try? decoder.decode(HVFGuestCapacity.self, from: body))?.disks
    }

    /// Runs one host-aware auto-grow evaluation cycle across `.os` and `.cache`.
    static func runOnce(
        layout: HVFMachineLayout,
        policy: HVFAutoDiskGrowPolicy,
        lastGrowAt: inout [HVFMachineDisks.Disk: ContinuousClock.Instant],
        now: ContinuousClock.Instant = .now,
        log: @Sendable (String) -> Void
    ) async {
        guard let hostSpace = hostVolumeSpace(at: layout.root),
            let guestDisks = await guestDisks(dockerSocket: layout.dockerSocket)
        else { return }

        let pendingDisks = (try? HVFMachineResources.loadRecord(layout).disks) ?? [:]
        var checks: [(HVFMachineDisks.Disk, HVFGuestCapacity.Disk)] = [(.os, guestDisks.os)]
        if let cache = guestDisks.cache {
            checks.append((.cache, cache))
        }

        for (disk, usage) in checks {
            if let last = lastGrowAt[disk], now - last < policy.cooldown { continue }
            guard let sizes = HVFMachineDisks.sizes(disk, layout: layout) else { continue }
            let decision = policy.decide(
                disk: disk,
                guestTotal: usage.totalBytes,
                guestFree: usage.freeBytes,
                currentImageBytes: sizes.imageBytes,
                hostTotal: hostSpace.total,
                hostFree: hostSpace.free,
                pendingTargetBytes: pendingDisks[disk.rawValue])
            guard case .grow(let target, _) = decision else { continue }

            let diskURL = HVFMachineDisks.url(disk, layout: layout)
            if HVFMachineDisks.supportsOnlineGrow(diskURL) {
                if let result = await HVFMachineDisks.growOnline(disk, to: target, layout: layout) {
                    lastGrowAt[disk] = now
                    log(
                        "auto-grow: grew \(disk.label) online \(HVFMachineDisks.gib(result.beforeBytes)) -> "
                            + "\(HVFMachineDisks.gib(result.afterBytes)) (guestNotified=\(result.guestNotified), "
                            + "host APFS \(HVFMachineDisks.gib(hostSpace.free)) free)")
                    continue
                }
            }
            // Legacy sparse_super2 disk (or VMM without online grow): queue the
            // target in resources.json so the next start/upgrade expands it via
            // HVFMachineResources.growPendingDisks().
            do {
                try queuePendingGrow(disk: disk, targetBytes: target, layout: layout)
                lastGrowAt[disk] = now
                log(
                    "auto-grow: queued \(disk.label) \(HVFMachineDisks.gib(sizes.imageBytes)) -> "
                        + "\(HVFMachineDisks.gib(target)) for next start (guest \(HVFMachineDisks.gib(usage.freeBytes)) "
                        + "free, host APFS \(HVFMachineDisks.gib(hostSpace.free)) free)")
            } catch {
                log("auto-grow: failed to queue \(disk.label) grow: \(error.localizedDescription)")
            }
        }
    }

    static func queuePendingGrow(disk: HVFMachineDisks.Disk, targetBytes: UInt64, layout: HVFMachineLayout) throws {
        try HVFMachineResources.update(layout) { record in
            let existing = record.disks[disk.rawValue] ?? 0
            if targetBytes > existing {
                record.disks[disk.rawValue] = targetBytes
            }
        }
    }

    static func loop(
        layout: HVFMachineLayout,
        policy: HVFAutoDiskGrowPolicy = HVFAutoDiskGrowPolicy(),
        log: @Sendable @escaping (String) -> Void
    ) async {
        var lastGrowAt: [HVFMachineDisks.Disk: ContinuousClock.Instant] = [:]
        while !Task.isCancelled {
            try? await Task.sleep(for: policy.pollInterval)
            guard !Task.isCancelled else { break }
            await runOnce(layout: layout, policy: policy, lastGrowAt: &lastGrowAt, log: log)
        }
    }
}
