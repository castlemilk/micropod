/// Carries a validated request trace through the native Connect-to-Docker bridge.
public enum RuntimeTraceContext {
    private static let parent = TaskLocal<String?>(wrappedValue: nil)
    static var traceparent: String? { parent.get() }

    public static func withTraceparent<Result>(
        _ header: String?, operation: () async throws -> Result
    ) async rethrows -> Result {
        try await parent.withValue(validated(header), operation: operation)
    }

    static func validated(_ header: String?) -> String? {
        guard let header, header.utf8.count == 55 else { return nil }
        let fields = header.split(separator: "-", omittingEmptySubsequences: false)
        guard fields.count == 4, fields[0] == "00",
            fields[1].utf8.count == 32, fields[2].utf8.count == 16, fields[3].utf8.count == 2,
            fields[1].contains(where: { $0 != "0" }), fields[2].contains(where: { $0 != "0" }),
            fields.allSatisfy({ $0.utf8.allSatisfy { (48...57).contains($0) || (97...102).contains($0) } })
        else { return nil }
        return header
    }
}
