import Darwin
import Foundation

// MARK: - Deterministic Secret & Path Redaction (#191)

/// Reproducible redactor for diagnostic bundles, logs, URLs, HTTP headers,
/// environment maps, and CLI argument vectors.
///
/// Strips credentials, tokens, private keys, and host usernames while
/// preserving operational correlation data (container IDs, request/operation
/// IDs, timestamps, exit codes, and error classes).
public enum DiagnosticRedactor {
    public static let redactedToken = "[REDACTED]"

    private static let sensitiveKeyFragments: [String] = [
        "TOKEN", "SECRET", "PASSWORD", "PASSWD", "API_KEY", "APIKEY",
        "PRIVATE_KEY", "ACCESS_KEY", "AUTH", "COOKIE", "CREDENTIAL",
        "BEARER", "SESSION_KEY", "SIGNING_KEY", "GITHUB_PAT",
    ]

    private static let sensitiveCLIFlags: Set<String> = [
        "--password", "-p", "--token", "--secret", "--api-key",
        "--auth", "--bearer", "--access-token", "--registry-auth",
        "--client-secret", "--private-key",
    ]

    /// Redacts secrets and macOS usernames from arbitrary log/header/URL text
    /// while preserving container IDs, request IDs, timestamps, and exit codes.
    public static func redactText(_ input: String) -> String {
        var text = input

        // 1. PEM private key blocks.
        text = replaceRegex(
            in: text,
            pattern: #"-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----"#,
            with: "[REDACTED_PRIVATE_KEY]")

        // 2. URL userinfo (scheme://user:pass@host, including passwords containing '@').
        let urlSchemes = "https?|socks(?:4a?|5h?)?|ssh|postgres(?:ql)?|mysql|redis|amqps?|oci|docker|ftp"
        text = replaceRegex(
            in: text,
            pattern: #"((?:"# + urlSchemes + #")://)([^\s/'"]+)@"#,
            with: "$1\(redactedToken)@")

        // 3. Sensitive HTTP/gRPC headers (case-insensitive).
        let headerNames =
            "Authorization|Proxy-Authorization|X-Registry-Auth|X-Api-Key|X-Auth-Token|Cookie|Set-Cookie"
        text = replaceRegex(
            in: text,
            pattern: #"(?im)^([ \t]*(?:"# + headerNames + #")\s*:\s*)(.+)$"#,
            with: "$1\(redactedToken)")

        // 4. Inline Authorization / Bearer tokens anywhere on a line.
        text = replaceRegex(
            in: text,
            pattern: #"(?i)\b(Bearer|Basic)\s+[A-Za-z0-9._~+/=-]{8,}"#,
            with: "$1 \(redactedToken)")

        // 5. Known token prefixes (GitHub, OpenAI/Anthropic/Stripe-style sk-, AWS keys, JWTs).
        text = replaceRegex(
            in: text,
            pattern: #"\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9_]{16,}\b"#,
            with: redactedToken)
        text = replaceRegex(
            in: text,
            pattern: #"\bgithub_pat_[A-Za-z0-9_]{20,}\b"#,
            with: redactedToken)
        text = replaceRegex(
            in: text,
            pattern: #"\bsk-(?:proj-|live-|test-|ant-)?[A-Za-z0-9_-]{16,}\b"#,
            with: redactedToken)
        text = replaceRegex(
            in: text,
            pattern: #"\b(?:AKIA|ASIA)[0-9A-Z]{16}\b"#,
            with: redactedToken)
        text = replaceRegex(
            in: text,
            pattern: #"\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b"#,
            with: redactedToken)

        // 6. Sensitive CLI flags (--password=val, --password val, --token=val, etc.).
        let flagNames =
            "password|token|secret|api-key|auth|bearer|access-token|client-secret|private-key"
        text = replaceRegex(
            in: text,
            pattern: #"(?i)(--(?:"# + flagNames + #"))(=|\s+)([^\s'"]+)"#,
            with: "$1$2\(redactedToken)")

        // 7. Sensitive key=value assignments in logs or env dumps.
        let kvNames =
            "TOKEN|SECRET|PASSWORD|PASSWD|API_KEY|ACCESS_KEY|PRIVATE_KEY|AUTH_CONFIG|CREDENTIAL"
        text = replaceRegex(
            in: text,
            pattern: #"(?i)\b([A-Z0-9_]*(?:"# + kvNames + #")[A-Z0-9_]*)=([^\s,;'"`]+)"#,
            with: "$1=\(redactedToken)")

        // 8. macOS user home path segments (/Users/<name> -> /Users/[REDACTED]), keeping /Users/Shared.
        text = replaceRegex(
            in: text,
            pattern: #"/Users/(?!Shared(?:/|$))([^/\s:'"]+)"#,
            with: "/Users/\(redactedToken)")

        return text
    }

    /// Redacts sensitive environment variable values and scrubs paths/URLs in
    /// remaining values so support bundles never leak credentials.
    public static func redactEnvironment(_ env: [String: String]) -> [String: String] {
        var out: [String: String] = [:]
        out.reserveCapacity(env.count)
        for (key, value) in env {
            let upper = key.uppercased()
            if sensitiveKeyFragments.contains(where: { upper.contains($0) }) {
                out[key] = redactedToken
            } else {
                out[key] = redactText(value)
            }
        }
        return out
    }

    /// Redacts sensitive CLI flags (`--password`, `-p`, `--token`, etc.) plus
    /// embedded URLs/tokens/usernames in an argument vector.
    public static func redactArguments(_ argv: [String]) -> [String] {
        var result: [String] = []
        result.reserveCapacity(argv.count)
        var redactNext = false
        for arg in argv {
            if redactNext {
                result.append(redactedToken)
                redactNext = false
                continue
            }
            let lower = arg.lowercased()
            if sensitiveCLIFlags.contains(lower) {
                result.append(arg)
                redactNext = true
                continue
            }
            if let eq = arg.firstIndex(of: "=") {
                let flag = String(arg[..<eq]).lowercased()
                if sensitiveCLIFlags.contains(flag) {
                    result.append("\(arg[..<eq])=\(redactedToken)")
                    continue
                }
            }
            result.append(redactText(arg))
        }
        return result
    }

    private static func replaceRegex(in text: String, pattern: String, with template: String) -> String {
        guard let regex = try? NSRegularExpression(pattern: pattern, options: []) else {
            return text
        }
        let range = NSRange(text.startIndex..<text.endIndex, in: text)
        return regex.stringByReplacingMatches(in: text, options: [], range: range, withTemplate: template)
    }
}

// MARK: - Reconciled Identity, Counter Semantics & Read-Only Support Bundle (#191)

/// Explicit counter definitions shared across CLI, API, and UI so consumers
/// agree on units, normalization, and non-additive APFS/process attribution.
public struct DiagnosticCounterSemantics: Codable, Sendable, Equatable {
    public let cpuNormalization: String
    public let memoryFootprintVsRSS: String
    public let diskAllocationBasis: String
    public let networkCounterOwnership: String

    public static let canonical = DiagnosticCounterSemantics(
        cpuNormalization:
            "Per-container CPU percentage uses container cgroup CPU delta / wall interval (100% = 1 vCPU); "
            + "host-normalized share divides by host activeProcessorCount.",
        memoryFootprintVsRSS:
            "Host hypervisor memory reports macOS task_vm_info.phys_footprint (dirty + compressed + wired), "
            + "distinct from RSS and distinct from guest kernel MemTotal/MemAvailable; shared helper processes "
            + "are attributed once at engine scope, never summed per container.",
        diskAllocationBasis:
            "Logical bytes (st_size), distinct content bytes (SHA-256 deduped), stored representation bytes, "
            + "and allocated blocks (st_blocks * 512) are reported separately. APFS clonefile extents are "
            + "flagged non-additive and excluded from unique physical totals; unavailable measurements stay null/unknown.",
        networkCounterOwnership:
            "Container RX/TX counters measure guest veth/NIC traffic; host-loopback relay counters belong to "
            + "the engine port broker and are never added to container interface totals.")
}

/// Separate installed/current/desired identity for one Micropod component.
public struct DiagnosticComponentIdentity: Codable, Sendable, Equatable {
    public let name: String
    public let installedVersion: String
    public let currentVersion: String
    public let desiredVersion: String
    public let revision: String
    public let state: String
    public let detail: String

    public init(
        name: String,
        installedVersion: String = ComponentProbe.unknown,
        currentVersion: String = ComponentProbe.unknown,
        desiredVersion: String = ComponentProbe.unknown,
        revision: String = ComponentProbe.unknown,
        state: String = ComponentState.unknown.rawValue,
        detail: String = ""
    ) {
        self.name = name
        self.installedVersion = installedVersion.isEmpty ? ComponentProbe.unknown : installedVersion
        self.currentVersion = currentVersion.isEmpty ? ComponentProbe.unknown : currentVersion
        self.desiredVersion = desiredVersion.isEmpty ? ComponentProbe.unknown : desiredVersion
        self.revision = revision.isEmpty ? ComponentProbe.unknown : revision
        self.state = state.isEmpty ? ComponentState.unknown.rawValue : state
        self.detail = DiagnosticRedactor.redactText(detail)
    }
}

/// Redacted health-check outcome included in a diagnostic bundle.
public struct DiagnosticCheckRecord: Codable, Sendable, Equatable {
    public let name: String
    public let ok: Bool
    public let detail: String

    public init(name: String, ok: Bool, detail: String) {
        self.name = name
        self.ok = ok
        self.detail = DiagnosticRedactor.redactText(detail)
    }
}

/// Allowlisted, size-bounded, redacted log file included in a diagnostic bundle.
public struct DiagnosticLogArtifact: Codable, Sendable, Equatable {
    public let filename: String
    public let redactedSourcePath: String
    public let originalBytes: UInt64
    public let retainedBytes: UInt64
    public let truncated: Bool
}

/// Top-level manifest written to `<bundleDir>/manifest.json`.
public struct DiagnosticBundleManifest: Codable, Sendable, Equatable {
    public static let currentSchema = 1

    public let schema: Int
    public let correlationID: String
    public let generatedAt: Date
    public let readOnlyCollection: Bool
    public let uploadedAutomatically: Bool
    public let hostOSVersion: String
    public let hostArch: String
    public let hostCPUs: Int
    public let components: [DiagnosticComponentIdentity]
    public let checks: [DiagnosticCheckRecord]
    public let counterSemantics: DiagnosticCounterSemantics
    public let storageReport: StorageAccountingReport?
    public let logs: [DiagnosticLogArtifact]
    public let skippedFiles: [String]
}

/// Strictly read-only, allowlisted, bounded, redacted support-bundle builder.
///
/// Never starts, stops, or restarts any runtime; never reads Keychain,
/// `registry.sock`, `.env`, SSH keys, or arbitrary host paths; never uploads
/// automatically.
public enum DiagnosticBundle {
    public static let manifestFilename = "manifest.json"
    public static let defaultMaxLogBytes = 64 * 1024

    /// Only these exact log filenames are eligible for bounded tail inclusion.
    public static let allowlistedLogFilenames: Set<String> = [
        "supervisor.log",
        "api.log",
        "micropod.log",
        "guest-console.log",
        "sharedfs.log",
        "docker-shim.log",
    ]

    /// Creates a user-reviewable, redacted diagnostic bundle directory at
    /// `outputDir`. Non-allowlisted log candidates are skipped and recorded in
    /// `skippedFiles` without reading their contents.
    public static func create(
        outputDir: URL,
        correlationID: String = UUID().uuidString.lowercased(),
        components: [DiagnosticComponentIdentity],
        checks: [DiagnosticCheckRecord],
        storageReport: StorageAccountingReport? = nil,
        candidateLogFiles: [URL] = [],
        maxLogBytes: Int = defaultMaxLogBytes
    ) throws -> DiagnosticBundleManifest {
        let fm = FileManager.default
        try fm.createDirectory(at: outputDir, withIntermediateDirectories: true)
        try? fm.setAttributes([.posixPermissions: 0o700], ofItemAtPath: outputDir.path)

        let logsDir = outputDir.appendingPathComponent("logs", isDirectory: true)
        try fm.createDirectory(at: logsDir, withIntermediateDirectories: true)
        try? fm.setAttributes([.posixPermissions: 0o700], ofItemAtPath: logsDir.path)

        var logArtifacts: [DiagnosticLogArtifact] = []
        var skipped: [String] = []
        var seenNames = Set<String>()
        let cap = max(1024, maxLogBytes)

        for url in candidateLogFiles {
            let name = url.lastPathComponent
            guard allowlistedLogFilenames.contains(name) else {
                skipped.append("denied-not-allowlisted:\(name)")
                continue
            }
            // Refuse symlinks so a symlink named supervisor.log cannot exfiltrate
            // an unrelated secret file (e.g. ~/.ssh/id_ed25519 or ~/.docker/config.json).
            var st = Darwin.stat()
            guard lstat(url.path, &st) == 0 else {
                skipped.append("missing:\(name)")
                continue
            }
            guard (st.st_mode & S_IFMT) == S_IFREG else {
                skipped.append("denied-non-regular:\(name)")
                continue
            }

            let originalBytes = UInt64(max(st.st_size, 0))
            let (rawTail, truncated) = try readBoundedTail(url: url, fileSize: originalBytes, maxBytes: cap)
            let redacted = DiagnosticRedactor.redactText(String(decoding: rawTail, as: UTF8.self))
            let outName = uniqueFilename(name, seen: &seenNames)
            let outURL = logsDir.appendingPathComponent(outName)
            let outData = Data(redacted.utf8)
            try outData.write(to: outURL, options: .atomic)
            try? fm.setAttributes([.posixPermissions: 0o600], ofItemAtPath: outURL.path)

            logArtifacts.append(
                DiagnosticLogArtifact(
                    filename: "logs/\(outName)",
                    redactedSourcePath: DiagnosticRedactor.redactText(url.path),
                    originalBytes: originalBytes,
                    retainedBytes: UInt64(outData.count),
                    truncated: truncated))
        }

        let manifest = DiagnosticBundleManifest(
            schema: DiagnosticBundleManifest.currentSchema,
            correlationID: correlationID,
            generatedAt: Date(timeIntervalSince1970: floor(Date().timeIntervalSince1970)),
            readOnlyCollection: true,
            uploadedAutomatically: false,
            hostOSVersion: ProcessInfo.processInfo.operatingSystemVersionString,
            hostArch: hostArchitecture(),
            hostCPUs: ProcessInfo.processInfo.activeProcessorCount,
            components: components,
            checks: checks,
            counterSemantics: .canonical,
            storageReport: storageReport,
            logs: logArtifacts,
            skippedFiles: skipped)

        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        encoder.dateEncodingStrategy = .iso8601
        let manifestData = try encoder.encode(manifest)
        let manifestURL = outputDir.appendingPathComponent(manifestFilename)
        try manifestData.write(to: manifestURL, options: .atomic)
        try? fm.setAttributes([.posixPermissions: 0o600], ofItemAtPath: manifestURL.path)
        return manifest
    }

    private static func readBoundedTail(url: URL, fileSize: UInt64, maxBytes: Int) throws -> (Data, Bool) {
        let handle = try FileHandle(forReadingFrom: url)
        defer { try? handle.close() }
        let cap = UInt64(maxBytes)
        if fileSize > cap {
            try handle.seek(toOffset: fileSize - cap)
            let data = try handle.read(upToCount: maxBytes) ?? Data()
            return (data, true)
        }
        let data = try handle.read(upToCount: maxBytes) ?? Data()
        return (data, false)
    }

    private static func uniqueFilename(_ name: String, seen: inout Set<String>) -> String {
        if seen.insert(name).inserted { return name }
        var idx = 2
        while !seen.insert("\(idx)-\(name)").inserted { idx += 1 }
        return "\(idx)-\(name)"
    }

    private static func hostArchitecture() -> String {
        var sys = utsname()
        uname(&sys)
        return withUnsafePointer(to: &sys.machine) { ptr in
            ptr.withMemoryRebound(to: CChar.self, capacity: Int(_SYS_NAMELEN)) {
                String(cString: $0)
            }
        }
    }
}
