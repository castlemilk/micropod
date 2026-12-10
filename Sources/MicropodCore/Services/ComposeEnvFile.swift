import Foundation

/// An env-file or interpolation failure, without the service it belongs to:
/// the Compose parser adds that when it reports it. A message names a file,
/// a line number, a variable name or a single character, and never a value
/// or a line: env files hold secrets, and these messages reach CI logs.
struct ComposeEnvFileError: Error, Equatable, Sendable {
    let message: String
    init(_ message: String) { self.message = message }
}

/// What loading a Compose file raised without failing, in the order it was
/// raised, as docker compose prints WARN lines.
final class ComposeWarnings {
    private(set) var messages: [String] = []
    private var unsetNames: Set<String> = []

    func add(_ message: String) { messages.append(message) }

    /// A plain `$NAME` or `${NAME}` that nothing sets: docker compose's
    /// warning, once per name. It names the variable only.
    func unset(_ name: String) {
        guard unsetNames.insert(name).inserted else { return }
        messages.append("The \"\(name)\" variable is not set. Defaulting to a blank string.")
    }
}

/// The variables a Compose file is interpolated with, and where an unset
/// one is reported.
struct ComposeVariables {
    let values: [String: String]
    let warnings: ComposeWarnings

    subscript(key: String) -> String? { values[key] }
}

/// One `env_file` entry of a Compose service. The short syntax (a path or a
/// list of paths) is a required file in the default format.
struct ComposeEnvFileEntry: Equatable, Sendable {
    /// Absolute path, resolved against the Compose file's directory.
    var path: String
    /// A missing file is an error when true (the default), skipped when false.
    var required: Bool = true
    /// "" (or ".env") is Compose's env-file syntax; "raw" takes values verbatim.
    var format: String = ""
}

/// A container environment in declaration order. Setting a key again keeps
/// its first position and takes the new value. A nil value is a bare `KEY`:
/// no value was found for it, and the runtime resolves or drops it.
struct ComposeEnvironment: Equatable, Sendable {
    private var order: [String] = []
    private var values: [String: String?] = [:]

    /// The key's value, or nil when it is unset or bare.
    func value(_ key: String) -> String? { values[key] ?? nil }

    mutating func set(_ key: String, _ value: String?) {
        if values.index(forKey: key) == nil { order.append(key) }
        values[key] = .some(value)
    }

    /// The keys that carry a value, in order.
    var pairs: [(key: String, value: String)] {
        order.compactMap { key in value(key).map { (key, $0) } }
    }

    /// `KEY=VALUE` entries (a bare `KEY` when it has no value), in order.
    var list: [String] {
        order.map { key in value(key).map { "\(key)=\($0)" } ?? key }
    }
}

/// Compose `env_file` support: the short and long syntax, and the two file
/// formats docker compose reads. The default format follows compose-go's
/// dotenv parser (docker compose's loader); `format: raw` follows
/// `docker run --env-file` (docker/cli's kvfile), as docker compose
/// registers it.
enum ComposeEnvFile {
    /// The service's `env_file` entries. `interpolate` resolves variables in
    /// the path and options; `resolvePath` makes a path absolute.
    static func entries(
        _ raw: Any,
        interpolate: (String) -> String,
        resolvePath: (String) -> String
    ) throws -> [ComposeEnvFileEntry] {
        let items: [Any]
        switch raw {
        case is NSNull: return []
        case let string as String: items = [string]
        case let list as [Any]: items = list
        default:
            throw ComposeEnvFileError(
                "env_file must be a path or a list of paths and {path, required, format} mappings")
        }
        return try items.map { item in
            if let mapping = item as? [String: Any] {
                guard let path = mapping["path"], !(path is NSNull) else {
                    throw ComposeEnvFileError("env_file entry \(describe(mapping)) has no path")
                }
                var entry = ComposeEnvFileEntry(path: resolvePath(expandUser(interpolate("\(path)"))))
                if let required = mapping["required"] {
                    entry.required = try parseBool(required, interpolate: interpolate, path: entry.path)
                }
                if let format = mapping["format"], !(format is NSNull) {
                    entry.format = interpolate("\(format)")
                }
                return entry
            }
            if item is [Any] || item is NSNull {
                throw ComposeEnvFileError("env_file entries must be paths or {path, required, format} mappings")
            }
            return ComposeEnvFileEntry(path: resolvePath(expandUser(interpolate("\(item)"))))
        }
    }

    /// Reads one entry into `vars`; a later file's value replaces an earlier
    /// one. `lookup` is what interpolation and a bare `KEY` see first (the
    /// project environment, then the service's `environment`); values the
    /// env files already set come after it. `unset` hears each `$NAME` that
    /// none of them sets.
    static func load(
        _ entry: ComposeEnvFileEntry,
        into vars: inout ComposeEnvironment,
        lookup: (String) -> String?,
        unset: (String) -> Void = { _ in }
    ) throws {
        var isDirectory: ObjCBool = false
        guard FileManager.default.fileExists(atPath: entry.path, isDirectory: &isDirectory) else {
            if entry.required {
                throw ComposeEnvFileError("env file \(entry.path) not found")
            }
            return
        }
        guard !isDirectory.boolValue else {
            throw ComposeEnvFileError("env file \(entry.path) is a directory")
        }
        guard let data = FileManager.default.contents(atPath: entry.path) else {
            throw ComposeEnvFileError("env file \(entry.path) could not be read")
        }
        guard let text = String(data: data, encoding: .utf8) else {
            throw ComposeEnvFileError("env file \(entry.path) is not valid UTF-8")
        }
        do {
            switch entry.format {
            case "", ".env": try parseDotEnv(text, into: &vars, lookup: lookup, unset: unset)
            case "raw": try parseRaw(text, into: &vars, lookup: lookup)
            default: throw ComposeEnvFileError("unsupported env_file format \"\(entry.format)\"")
            }
        } catch let error as ComposeEnvFileError {
            throw ComposeEnvFileError("env file \(entry.path): \(error.message)")
        }
    }

    // MARK: - Default format (compose-go dotenv)

    /// Compose's env-file syntax: `KEY=VAL` or `KEY: VAL`, an optional
    /// `export ` prefix, `#` comments (inline after an unquoted value only
    /// when preceded by a space), single quotes literal, double quotes with
    /// escapes (`\n`, `\t`, `\"`, `\\`, `\$`, …) and interpolation, quoted
    /// values across lines, unquoted values interpolated and trimmed, a bare
    /// `KEY` taken from `lookup` (and left out when it has no value), CRLF
    /// line ends and a UTF-8 BOM.
    static func parseDotEnv(
        _ text: String,
        into vars: inout ComposeEnvironment,
        lookup: (String) -> String?,
        unset: (String) -> Void = { _ in }
    ) throws {
        var src = Array(text.unicodeScalars)
        if src.first == "\u{FEFF}" { src.removeFirst() }
        var parser = DotEnvParser(src: src)
        try parser.parse(into: &vars, lookup: lookup, unset: unset)
    }

    private struct DotEnvParser {
        let src: [Unicode.Scalar]
        var line = 1

        init(src: [Unicode.Scalar]) { self.src = src }

        mutating func parse(
            into vars: inout ComposeEnvironment,
            lookup: (String) -> String?,
            unset: (String) -> Void
        ) throws {
            var position = 0
            while let start = statementStart(from: position) {
                let located = try locateKey(from: start)
                let key = located.key
                if key.isEmpty { throw ComposeEnvFileError("line \(line): key cannot be empty") }
                if key.contains(" ") { throw ComposeEnvFileError("line \(line): key cannot contain a space") }
                if located.inherited {
                    line += 1
                    if let value = lookup(key) { vars.set(key, value) }
                    position = located.rest
                    continue
                }
                let extracted = try extractValue(of: key, from: located.rest, unset: unset) { name in
                    lookup(name) ?? vars.value(name)
                }
                vars.set(key, extracted.value)
                position = extracted.rest
            }
        }

        /// The start of the next statement, past whitespace and comment lines.
        private mutating func statementStart(from start: Int) -> Int? {
            var index = start
            while true {
                while index < src.count, src[index].properties.isWhitespace {
                    if src[index] == "\n" { line += 1 }
                    index += 1
                }
                guard index < src.count else { return nil }
                guard src[index] == "#" else { return index }
                while index < src.count, src[index] != "\n" { index += 1 }
                guard index < src.count else { return nil }
            }
        }

        /// The key at `start` (after an `export ` prefix), whether it stands
        /// alone (inherited from the environment), and where its value starts.
        private func locateKey(from start: Int) throws -> (key: String, inherited: Bool, rest: Int) {
            var begin = start
            let export: [Unicode.Scalar] = ["e", "x", "p", "o", "r", "t"]
            if src.count > begin + export.count, Array(src[begin..<begin + export.count]) == export,
                Self.isRegexSpace(src[begin + export.count])
            {
                begin += export.count
                while begin < src.count, Self.isSpace(src[begin]) { begin += 1 }
            }
            guard begin < src.count else { throw ComposeEnvFileError("zero length string") }

            var keyEnd = src.count
            var offset = src.count
            var inherited = true
            var index = begin
            scan: while index < src.count {
                let scalar = src[index]
                if Self.isSpace(scalar) {
                    index += 1
                    continue
                }
                switch scalar {
                case "=", ":", "\n":
                    keyEnd = index
                    offset = index + 1
                    inherited = scalar == "\n"
                    break scan
                case "_", ".", "-", "[", "]":
                    break
                default:
                    guard Self.isLetterOrNumber(scalar) else {
                        // Not the line: it may be a value (a secret).
                        throw ComposeEnvFileError(
                            "line \(line): unexpected character \"\(Character(scalar))\" in a variable name")
                    }
                }
                index += 1
            }

            var key = Array(src[begin..<keyEnd])
            while let last = key.last, last.properties.isWhitespace { key.removeLast() }
            var rest = offset
            while rest < src.count, Self.isSpace(src[rest]) { rest += 1 }
            return (scalarString(key[...]), inherited, rest)
        }

        /// The value of `key` at `start` and where the next statement starts.
        private mutating func extractValue(
            of key: String,
            from start: Int,
            unset: (String) -> Void,
            lookup: (String) -> String?
        ) throws -> (value: String, rest: Int) {
            let startLine = line
            guard start < src.count, src[start] == "\"" || src[start] == "'" else {
                var end = start
                while end < src.count, src[end] != "\n" { end += 1 }
                line += 1
                var value = Array(src[start..<end])
                if let comment = value.indices.first(where: {
                    value[$0] == " " && $0 + 1 < value.count && value[$0 + 1] == "#"
                }) {
                    value.removeSubrange(comment...)
                }
                while let last = value.last, last.properties.isWhitespace { value.removeLast() }
                let expanded = try ComposeInterpolation.substitute(
                    scalarString(value[...]), strict: true, lookup: lookup, unset: unset)
                return (expanded, min(end + 1, src.count))
            }

            let quote = src[start]
            var escaped = false
            var chars: [Unicode.Scalar] = []
            var index = start + 1
            while index < src.count {
                let scalar = src[index]
                if scalar == "\n" { line += 1 }
                if scalar != quote {
                    if !escaped, scalar == "\\" {
                        escaped = true
                    } else {
                        if escaped {
                            escaped = false
                            chars.append("\\")
                        }
                        chars.append(scalar)
                    }
                    index += 1
                    continue
                }
                if escaped {
                    // \" or \' : the quote itself.
                    escaped = false
                    chars.append(scalar)
                    index += 1
                    continue
                }
                // Single quotes: the text as written, but for the escaped
                // quotes above (`'Let\'s go!'` is `Let's go!`, in compose-go
                // and in Compose's documentation).
                var value = scalarString(chars[...])
                if quote == "\"" {
                    value = try ComposeInterpolation.substitute(
                        Self.expandEscapes(value), strict: true, lookup: lookup, unset: unset)
                }
                return (value, index + 1)
            }
            // The line the value starts on, and the key: not the value.
            throw ComposeEnvFileError("line \(startLine): unterminated quoted value of \(key)")
        }

        /// Double-quoted escapes: \a \b \f \n \r \t \v \" \\, `\$` as a
        /// literal `$`, and `\0ooo` octal. Anything else keeps its backslash.
        static func expandEscapes(_ value: String) -> String {
            let scalars = Array(value.unicodeScalars)
            var out = String.UnicodeScalarView()
            var index = 0
            while index < scalars.count {
                let scalar = scalars[index]
                guard scalar == "\\", index + 1 < scalars.count else {
                    out.append(scalar)
                    index += 1
                    continue
                }
                let next = scalars[index + 1]
                let simple: String? =
                    switch next {
                    case "a": "\u{07}"
                    case "b": "\u{08}"
                    case "f": "\u{0C}"
                    case "n": "\n"
                    case "r": "\r"
                    case "t": "\t"
                    case "v": "\u{0B}"
                    case "\"": "\""
                    case "\\": "\\"
                    // Interpolation reads `$$` as a literal dollar.
                    case "$": "$$"
                    default: nil
                    }
                if let simple {
                    out.append(contentsOf: simple.unicodeScalars)
                    index += 2
                    continue
                }
                if next == "0" {
                    var digits: [Unicode.Scalar] = []
                    var cursor = index + 2
                    while cursor < scalars.count, digits.count < 3, ("0"..."9").contains(scalars[cursor]) {
                        digits.append(scalars[cursor])
                        cursor += 1
                    }
                    if digits.count == 3, digits.allSatisfy({ ("0"..."7").contains($0) }),
                        let code = UInt32(scalarString(digits[...]), radix: 8), code <= 255,
                        let decoded = Unicode.Scalar(code)
                    {
                        out.append(decoded)
                    } else {
                        out.append(contentsOf: scalars[index..<cursor])
                    }
                    index = cursor
                    continue
                }
                out.append(scalar)
                index += 1
            }
            return String(out)
        }

        /// Whitespace other than a line break.
        static func isSpace(_ scalar: Unicode.Scalar) -> Bool {
            switch scalar {
            case "\t", "\u{0B}", "\u{0C}", "\r", " ", "\u{85}", "\u{A0}": true
            default: false
            }
        }

        /// RE2's `\s`.
        static func isRegexSpace(_ scalar: Unicode.Scalar) -> Bool {
            switch scalar {
            case "\t", "\n", "\u{0C}", "\r", " ": true
            default: false
            }
        }

        static func isLetterOrNumber(_ scalar: Unicode.Scalar) -> Bool {
            switch scalar.properties.generalCategory {
            case .uppercaseLetter, .lowercaseLetter, .titlecaseLetter, .modifierLetter, .otherLetter,
                .decimalNumber, .letterNumber, .otherNumber:
                true
            default: false
            }
        }

    }

    // MARK: - Raw format (docker run --env-file)

    /// `docker run --env-file` rules: each line is `KEY=VALUE` with the value
    /// taken verbatim (quotes, `$`, backslashes and trailing spaces kept);
    /// leading whitespace is dropped; empty lines and lines starting with `#`
    /// are skipped; a bare `KEY` is taken from `lookup` and left out when it
    /// has no value. A key may not contain whitespace.
    static func parseRaw(
        _ text: String,
        into vars: inout ComposeEnvironment,
        lookup: (String) -> String?
    ) throws {
        // Scalars, not Characters: "\r\n" is one Character.
        var scalars = Array(text.unicodeScalars)
        if scalars.first == "\u{FEFF}" { scalars.removeFirst() }
        var lines = scalars.split(separator: "\n", omittingEmptySubsequences: false).map { line in
            line.last == "\r" ? line.dropLast() : line
        }
        // A final line break ends the last line; it does not start another.
        if lines.last?.isEmpty == true { lines.removeLast() }
        for (number, rawLine) in zip(1..., lines) {
            let line = rawLine.drop { $0.properties.isWhitespace }
            if line.isEmpty || line.first == "#" { continue }
            let key: String
            let value: String?
            if let equals = line.firstIndex(of: "=") {
                key = scalarString(line[..<equals])
                value = scalarString(line[(equals + 1)...])
            } else {
                key = scalarString(line)
                value = nil
            }
            // Neither names the line or the key: without an `=` the "key" is
            // the whole line, which may be a value (a secret).
            if key.isEmpty {
                throw ComposeEnvFileError("line \(number): no variable name")
            }
            if key.unicodeScalars.contains(where: { $0 == " " || $0 == "\t" }) {
                throw ComposeEnvFileError("line \(number): variable name contains whitespace")
            }
            if let value {
                vars.set(key, value)
            } else if let inherited = lookup(key) {
                vars.set(key, inherited)
            }
        }
    }

    // MARK: - Helpers

    private static func parseBool(_ raw: Any, interpolate: (String) -> String, path: String) throws -> Bool {
        if let bool = raw as? Bool { return bool }
        switch interpolate("\(raw)").lowercased() {
        case "true": return true
        case "false": return false
        default:
            throw ComposeEnvFileError("env_file \(path): required must be true or false, not \"\(raw)\"")
        }
    }

    /// `~` and `~/…` as the home directory, as Compose expands env_file paths.
    private static func expandUser(_ path: String) -> String {
        guard path == "~" || path.hasPrefix("~/") else { return path }
        return NSHomeDirectory() + path.dropFirst()
    }

    private static func describe(_ mapping: [String: Any]) -> String {
        "{" + mapping.keys.sorted().joined(separator: ", ") + "}"
    }
}

/// Compose variable interpolation: `$VAR`, `${VAR}`, `${VAR:-default}`,
/// `${VAR-default}`, `${VAR:+replacement}`, `${VAR+replacement}`,
/// `${VAR:?error}`, `${VAR?error}`, and `$$` for a literal `$`. Defaults and
/// replacements are interpolated in turn. A `$` that starts none of these
/// stays as it is.
enum ComposeInterpolation {
    /// `strict` makes `${VAR:?error}` and `${VAR?error}` throw when the
    /// variable is missing; otherwise they resolve to what the variable holds.
    /// `unset` hears each plain `$VAR` or `${VAR}` that `lookup` has no value
    /// for (docker compose warns about those; a default or `?` form is not
    /// reported).
    static func substitute(
        _ value: String,
        strict: Bool,
        lookup: (String) -> String?,
        unset: (String) -> Void = { _ in }
    ) throws -> String {
        guard value.unicodeScalars.contains("$") else { return value }
        let scalars = Array(value.unicodeScalars)
        var out = String.UnicodeScalarView()
        var index = 0
        while index < scalars.count {
            let scalar = scalars[index]
            guard scalar == "$", index + 1 < scalars.count else {
                out.append(scalar)
                index += 1
                continue
            }
            let next = scalars[index + 1]
            if next == "$" {
                out.append("$")
                index += 2
                continue
            }
            if next == "{" {
                var depth = 1
                var close = index + 2
                while close < scalars.count {
                    if scalars[close] == "{" { depth += 1 }
                    if scalars[close] == "}" {
                        depth -= 1
                        if depth == 0 { break }
                    }
                    close += 1
                }
                if close < scalars.count {
                    let expression = scalarString(scalars[(index + 2)..<close])
                    let resolved = try resolve(expression, strict: strict, lookup: lookup, unset: unset)
                    out.append(contentsOf: resolved.unicodeScalars)
                    index = close + 1
                    continue
                }
            }
            if isNameStart(next) {
                var end = index + 1
                while end < scalars.count, isNameStart(scalars[end]) || ("0"..."9").contains(scalars[end]) {
                    end += 1
                }
                let name = scalarString(scalars[(index + 1)..<end])
                out.append(contentsOf: named(name, lookup: lookup, unset: unset).unicodeScalars)
                index = end
                continue
            }
            out.append(scalar)
            index += 1
        }
        return String(out)
    }

    private static func named(_ name: String, lookup: (String) -> String?, unset: (String) -> Void) -> String {
        guard let value = lookup(name) else {
            unset(name)
            return ""
        }
        return value
    }

    private static func resolve(
        _ expression: String,
        strict: Bool,
        lookup: (String) -> String?,
        unset: (String) -> Void
    ) throws -> String {
        let scalars = Array(expression.unicodeScalars)
        let nameEnd = scalars.firstIndex { !(isNameStart($0) || ("0"..."9").contains($0)) } ?? scalars.count
        guard nameEnd > 0 else { return lookup(expression) ?? "" }
        let name = scalarString(scalars[..<nameEnd])
        var rest = scalars[nameEnd...]
        if rest.isEmpty { return named(name, lookup: lookup, unset: unset) }
        let colon = rest.first == ":"
        if colon { rest = rest.dropFirst() }
        guard let operation = rest.first, operation == "-" || operation == "+" || operation == "?" else {
            return lookup(expression) ?? ""
        }
        let argument = scalarString(rest.dropFirst())
        let value = lookup(name)
        let present = colon ? (value?.isEmpty == false) : value != nil
        switch operation {
        case "-":
            return present
                ? (value ?? "") : try substitute(argument, strict: strict, lookup: lookup, unset: unset)
        case "+":
            return present ? try substitute(argument, strict: strict, lookup: lookup, unset: unset) : ""
        default:
            if present || !strict { return value ?? "" }
            // The message as written, not interpolated (as compose-go).
            throw ComposeEnvFileError(
                "required variable \(name) is missing a value" + (argument.isEmpty ? "" : ": \(argument)"))
        }
    }

    private static func isNameStart(_ scalar: Unicode.Scalar) -> Bool {
        scalar == "_" || ("a"..."z").contains(scalar) || ("A"..."Z").contains(scalar)
    }
}

/// Unicode scalars as a String. The parsers work on scalars, not
/// Characters, because "\r\n" (and a quote or `=` followed by a combining
/// mark) is a single Character.
private func scalarString(_ scalars: some Sequence<Unicode.Scalar>) -> String {
    var view = String.UnicodeScalarView()
    view.append(contentsOf: scalars)
    return String(view)
}
