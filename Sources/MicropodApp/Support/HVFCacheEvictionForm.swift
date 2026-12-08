import Foundation
import MicropodCore

/// The Caches settings' editable knobs, as the user types them, and the
/// `SetCachePolicy` request they make. The ranges are checked where the CLI
/// checks them (the API's policy validation), so the message a bad value
/// gets is the one `micropod cache policy` gives, with its fix.
struct HVFCacheEvictionForm: Equatable {
    /// The ceiling on the stores' total ("" or "off": none), e.g. 28g.
    var ceiling = ""
    /// The floor on the cache disk's free space ("" or "off": the default).
    var minFree = ""
    /// The most one unit may hold: "" (default, half the budget), "40%",
    /// "20g" or "off".
    var unitCap = ""
    var liveTrim = false
    /// Hours an entry must have gone unused for a live trim.
    var liveTrimIdleHours = HVFCacheEvictionForm.defaultIdleHours
    /// 0: no age limit.
    var maxAgeDays = 0
    /// Comma-separated scope names or name* prefixes.
    var protectedScopes = ""

    static let defaultIdleHours = 24
    static let idleHoursRange = 6...168

    struct Invalid: Error, Equatable {
        let message: String
    }

    init() {}

    /// The form for the policy in force (machine.json's, as the guest reports it).
    init(policy: Micropod_V1_CachePolicy?) {
        guard let policy else { return }
        if policy.hasMaxBytes, policy.maxBytes > 0 { ceiling = Self.sizeText(policy.maxBytes) }
        if policy.hasMinFreeBytes, policy.minFreeBytes > 0 { minFree = Self.sizeText(policy.minFreeBytes) }
        if policy.hasMaxAgeDays { maxAgeDays = Int(policy.maxAgeDays) }
        let e = policy.eviction
        if e.hasUnitCapBytes {
            unitCap = Self.sizeText(e.unitCapBytes)
        } else if e.hasUnitCapPct {
            unitCap = e.unitCapPct == 0 ? "off" : "\(e.unitCapPct)%"
        }
        if e.hasLiveTrim { liveTrim = e.liveTrim }
        if e.hasLiveTrimIdleSeconds { liveTrimIdleHours = Int(e.liveTrimIdleSeconds / 3600) }
        protectedScopes = e.protectedScopes.joined(separator: ", ")
    }

    /// The request that writes this form over `policy`: the ceiling, floor
    /// and age, and the eviction object with the knobs here changed and the
    /// rest (scope and tool overrides, the low water, the schedule) as they
    /// were. A knob at its default is left out, so machine.json keeps saying
    /// "default" rather than today's number.
    func request(over policy: Micropod_V1_CachePolicy?) throws -> Micropod_V1_SetCachePolicyRequest {
        var req = Micropod_V1_SetCachePolicyRequest()
        req.maxBytes = try Self.optionalSize(ceiling, "Ceiling")
        req.minFreeBytes = try Self.optionalSize(minFree, "Minimum free")
        req.maxAgeDays = UInt32(clamping: max(0, maxAgeDays))
        var e = policy?.eviction ?? Micropod_V1_CacheEvictionPolicy()
        let cap = unitCap.trimmingCharacters(in: .whitespaces).lowercased()
        e.clearUnitCapPct()
        e.clearUnitCapBytes()
        if cap == "off" || cap == "none" {
            e.unitCapPct = 0
        } else if cap.hasSuffix("%") {
            guard let pct = Int32(cap.dropLast()) else {
                throw Invalid(message: "Unit cap \(unitCap) is not a share such as 50%")
            }
            e.unitCapPct = pct
        } else if !cap.isEmpty {
            guard let bytes = Self.parseSize(cap) else {
                throw Invalid(message: "Unit cap \(unitCap) is neither a share such as 50% nor a size such as 20g")
            }
            e.unitCapBytes = bytes
        }
        if liveTrim { e.liveTrim = true } else { e.clearLiveTrim() }
        if liveTrimIdleHours == Self.defaultIdleHours {
            e.clearLiveTrimIdleSeconds()
        } else {
            e.liveTrimIdleSeconds = Int64(liveTrimIdleHours) * 3600
        }
        e.protectedScopes = protectedScopes.split(separator: ",")
            .map { $0.trimmingCharacters(in: .whitespaces) }.filter { !$0.isEmpty }
        req.eviction = e
        return req
    }

    /// 0 (clears) for "" or "off"; the bytes of "20g", "512m", "1t" or a
    /// byte count.
    static func optionalSize(_ text: String, _ what: String) throws -> UInt64 {
        let trimmed = text.trimmingCharacters(in: .whitespaces).lowercased()
        if trimmed.isEmpty || trimmed == "off" || trimmed == "none" { return 0 }
        guard let bytes = parseSize(trimmed) else {
            throw Invalid(message: "\(what) \(text) is not a size such as 28g or 512m")
        }
        return bytes
    }

    static func parseSize(_ text: String) -> UInt64? {
        let units: [(String, UInt64)] = [
            ("tib", 1 << 40), ("tb", 1 << 40), ("t", 1 << 40), ("gib", 1 << 30), ("gb", 1 << 30), ("g", 1 << 30),
            ("mib", 1 << 20), ("mb", 1 << 20), ("m", 1 << 20), ("kib", 1 << 10), ("kb", 1 << 10), ("k", 1 << 10),
            ("b", 1),
        ]
        let lower = text.trimmingCharacters(in: .whitespaces).lowercased()
        let (suffix, scale) = units.first { lower.hasSuffix($0.0) } ?? ("", 1)
        guard let count = UInt64(lower.dropLast(suffix.count)), count > 0 else { return nil }
        let (bytes, overflow) = count.multipliedReportingOverflow(by: scale)
        return overflow ? nil : bytes
    }

    /// 28g for 28 GiB, 512m for 512 MiB, else the byte count.
    static func sizeText(_ bytes: UInt64) -> String {
        if bytes % (1 << 30) == 0 { return "\(bytes >> 30)g" }
        if bytes % (1 << 20) == 0 { return "\(bytes >> 20)m" }
        return "\(bytes)"
    }
}
