import Foundation

/// Text a rig reports beyond this Mac: `micropod update status`, the Connect
/// API's update state, which a rig coordinator relays to its operator. One
/// line, the account's home directory as `~`, clauses joined with ". ", never
/// starting with a path, and bounded. A coordinator withholds a detail that
/// names a home directory, reads like a command line (`; `), starts with a
/// path or runs long, and the operator then sees no reason at all.
public enum RigReportText {
    /// The most bytes a reported text keeps.
    public static let limit = 480

    /// `text` with the home directory (as given, or as the data volume names
    /// it) written `~`, where it is a whole path component.
    public static func homeRelative(_ text: String, home: String = NSHomeDirectory()) -> String {
        let home = home.hasSuffix("/") ? String(home.dropLast()) : home
        guard home.count > 1 else { return text }
        var out = text
        for prefix in ["/System/Volumes/Data" + home, "/private" + home, home] {
            let pattern = NSRegularExpression.escapedPattern(for: prefix) + "(?=/|$|[^A-Za-z0-9._-])"
            guard let regex = try? NSRegularExpression(pattern: pattern) else { continue }
            out = regex.stringByReplacingMatches(
                in: out, range: NSRange(out.startIndex..., in: out), withTemplate: "~")
        }
        return out
    }

    /// `text` home-relative on one line: every run of whitespace, line
    /// breaks included, as one space.
    public static func oneLine(_ text: String, home: String = NSHomeDirectory()) -> String {
        homeRelative(text, home: home).split(whereSeparator: \.isWhitespace).joined(separator: " ")
    }

    /// `text` as a rig reports it: one line, home-relative, clauses joined
    /// with ". " in place of "; ", not starting with a path, at most `limit`
    /// bytes (cut at a character, with `…`).
    public static func report(_ text: String, home: String = NSHomeDirectory(), limit: Int = Self.limit) -> String {
        var line = oneLine(text, home: home).replacingOccurrences(of: "; ", with: ". ")
        if line.hasPrefix("~/") || line.hasPrefix("/") { line = "At " + line }
        guard line.utf8.count > limit else { return line }
        var cut = ""
        for character in line {
            if cut.utf8.count + character.utf8.count > limit - "…".utf8.count { break }
            cut.append(character)
        }
        return cut + "…"
    }
}
