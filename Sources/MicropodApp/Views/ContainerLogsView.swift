import MicropodCore
import SwiftUI
import UniformTypeIdentifiers

/// Streaming log viewer for one container (`container logs -f`) or, via
/// `makeStream`, any other line source (machine logs).
/// HIG: severity filtering, search with match highlight, follow pause, wrap,
/// copy/save, diagnostic snippet export, and direct troubleshooting docs link.
struct ContainerLogsView: View {
    enum SeverityFilter: String, CaseIterable, Identifiable {
        case all = "All"
        case errors = "Errors"
        case warnings = "Warnings"

        var id: String { rawValue }
    }

    enum LineSeverity {
        case normal
        case warning
        case error

        static func classify(_ text: String) -> LineSeverity {
            let lower = text.lowercased()
            if lower.contains("fatal") || lower.contains("panic") || lower.contains("error")
                || lower.contains("exception") || lower.contains("oomkilled") || lower.contains("exit status")
                || lower.contains("failed:") || lower.contains("[err]") || lower.contains("level=error")
            {
                return .error
            }
            if lower.contains("warn") || lower.contains("deprecated") || lower.contains("timeout")
                || lower.contains("retry") || lower.contains("backoff") || lower.contains("level=warn")
            {
                return .warning
            }
            return .normal
        }
    }

    @Bindable var store: AppStore
    let containerID: String
    /// Line source — container stdio by default; machines pass their own.
    private let makeStream: (@MainActor (_ boot: Bool) -> AsyncThrowingStream<LogLine, Error>)?
    /// Static fixture lines for previews and deterministic snapshot tests.
    private let previewLines: [LogLine]?

    init(
        store: AppStore, containerID: String,
        makeStream: (@MainActor (_ boot: Bool) -> AsyncThrowingStream<LogLine, Error>)? = nil,
        previewLines: [LogLine]? = nil
    ) {
        self._store = Bindable(store)
        self.containerID = containerID
        self.makeStream = makeStream
        self.previewLines = previewLines
        self._lines = State(initialValue: previewLines ?? [])
    }

    @State private var lines: [LogLine]
    @State private var showBoot = false
    @State private var follow = true
    @State private var wrap = false
    @State private var severityFilter: SeverityFilter = .all
    @State private var searchText = ""
    @State private var currentMatch: Int = 0
    @State private var streamError: String?
    @State private var streamTask: Task<Void, Never>?
    @State private var streamGeneration = UUID()
    @State private var discardedLines = 0
    @State private var truncatedLines = 0
    @State private var ignoredLineIDs = Set<LogLine.ID>()
    @State private var snapshotLineIDs = Set<LogLine.ID>()
    @State private var copiedDiagnostics = false
    /// Incremental match index: line id → match ordinal. Rebuilt once per
    /// lines/search change — the previous per-row rescan was O(n²) while
    /// scrolling a capped buffer.
    @State private var matchOrdinalByID: [LogLine.ID: Int] = [:]
    @State private var matchedIDsInOrder: [LogLine.ID] = []
    @State private var seenLineIDs = Set<LogLine.ID>()

    private var matchCount: Int { matchedIDsInOrder.count }

    private var errorCount: Int {
        lines.reduce(into: 0) { count, line in
            if LineSeverity.classify(line.text) == .error { count += 1 }
        }
    }

    private var warningCount: Int {
        lines.reduce(into: 0) { count, line in
            if LineSeverity.classify(line.text) == .warning { count += 1 }
        }
    }

    private var visibleLines: [LogLine] {
        switch severityFilter {
        case .all:
            return lines
        case .errors:
            return lines.filter { LineSeverity.classify($0.text) == .error }
        case .warnings:
            return lines.filter {
                let s = LineSeverity.classify($0.text)
                return s == .warning || s == .error
            }
        }
    }

    var body: some View {
        VStack(spacing: 0) {
            toolbar
            Divider()
            logArea
        }
        .onAppear {
            if previewLines == nil { restart() } else { reconcileMatches() }
        }
        .onDisappear {
            streamTask?.cancel()
            streamTask = nil
            streamGeneration = UUID()
        }
        .onChange(of: containerID) {
            if previewLines == nil { restart() }
        }
        .onChange(of: lines) { reconcileMatches() }
        .onChange(of: searchText) {
            seenLineIDs = []
            currentMatch = 0
            reconcileMatches()
        }
        .onChange(of: severityFilter) {
            seenLineIDs = []
            currentMatch = 0
            reconcileMatches()
        }
    }

    private var toolbar: some View {
        VStack(alignment: .leading, spacing: 8) {
            HStack(spacing: 8) {
                searchField
                if matchCount > 0 {
                    Button {
                        currentMatch = (currentMatch - 1 + matchCount) % matchCount
                    } label: {
                        Image(systemName: "chevron.up")
                    }
                    .buttonStyle(.borderless)
                    .help("Previous match")
                    Button {
                        currentMatch = (currentMatch + 1) % matchCount
                    } label: {
                        Image(systemName: "chevron.down")
                    }
                    .buttonStyle(.borderless)
                    .help("Next match")
                    Text("\(currentMatch + 1)/\(matchCount)")
                        .font(.caption.monospacedDigit())
                        .foregroundStyle(.secondary)
                }
            }
            HStack(spacing: 8) {
                severityStrip
                Spacer(minLength: 4)
                Button {
                    wrap.toggle()
                } label: {
                    Label("Wrap", systemImage: "text.alignleft")
                }
                .buttonStyle(.borderless)
                .controlSize(.small)
                .help("Toggle line wrapping")
                .accessibilityLabel("Toggle line wrapping")

                Button {
                    follow.toggle()
                } label: {
                    Label(
                        follow ? "Following" : "Paused",
                        systemImage: follow ? "arrow.down.to.line" : "arrow.down.to.line.slash")
                }
                .buttonStyle(.borderless)
                .controlSize(.small)
                .fixedSize()
                .help(
                    follow
                        ? "Pause autoscroll; logs continue to enter the bounded buffer."
                        : "Resume autoscroll to the latest log line."
                )
                .accessibilityLabel(follow ? "Pause log follow" : "Resume log follow")

                Button {
                    DocsLinks.open(DocsLinks.uiTroubleshooting)
                } label: {
                    Label("Troubleshoot", systemImage: "questionmark.circle")
                }
                .buttonStyle(.borderless)
                .controlSize(.small)
                .foregroundStyle(errorCount > 0 ? Tokens.Palette.warning : Tokens.Palette.secondary)
                .help("Open Micropod UI & logs troubleshooting guide")

                Menu {
                    Toggle("Boot log", isOn: $showBoot)
                        .onChange(of: showBoot) { restart() }
                    Divider()
                    Button {
                        copyDiagnosticBundle()
                    } label: {
                        MenuItemIconLabel(
                            title: copiedDiagnostics ? "Copied Diagnostics" : "Copy Diagnostic Bundle",
                            icon: "copy", fallback: "stethoscope")
                    }
                    Button {
                        copyAll()
                    } label: {
                        MenuItemIconLabel(title: "Copy Visible Logs", icon: "copy", fallback: "doc.on.doc")
                    }
                    Button {
                        saveLogs()
                    } label: {
                        MenuItemIconLabel(title: "Save to File…", icon: "save", fallback: "square.and.arrow.down")
                    }
                    Divider()
                    Button {
                        DocsLinks.open(DocsLinks.uiTroubleshooting)
                    } label: {
                        MenuItemIconLabel(
                            title: "Open Troubleshooting Docs…", icon: "activity",
                            fallback: "book")
                    }
                    Divider()
                    Button {
                        ignoredLineIDs = snapshotLineIDs
                        lines.removeAll()
                    } label: {
                        MenuItemIconLabel(title: "Clear", icon: "clear", fallback: "eraser")
                    }
                    Button {
                        restart()
                    } label: {
                        MenuItemIconLabel(title: "Restart Stream", icon: "refresh", fallback: "arrow.clockwise")
                    }
                } label: {
                    Image(systemName: "ellipsis.circle")
                }
                .menuStyle(.borderlessButton)
                .controlSize(.small)
                .accessibilityLabel("More log actions")
            }
            if let error = streamError {
                HStack(spacing: 8) {
                    Text(error).font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.danger).lineLimit(2)
                        .help(error)
                        .textSelection(.enabled)
                    Spacer(minLength: 4)
                    Button("Troubleshoot ↗") { DocsLinks.open(DocsLinks.troubleshooting) }
                        .buttonStyle(.link)
                        .font(Tokens.Typography.metadata)
                }
            }
            if discardedLines > 0 {
                Text("Older output discarded · latest 1,000 lines / 1 MiB")
                    .font(Tokens.Typography.metadata)
                    .foregroundStyle(.secondary)
                    .lineLimit(1)
                    .help("The log viewer retains up to 1,000 lines and 1 MiB of text to keep memory bounded.")
            }
            if truncatedLines > 0 {
                Text("\(truncatedLines) long lines truncated for display at 16 KiB")
                    .font(Tokens.Typography.metadata)
                    .foregroundStyle(.secondary)
                    .lineLimit(1)
                    .help("Large individual lines are shortened in the viewer; CLI and API log output remain complete.")
            }
        }
        .padding(.horizontal, 12)
        .padding(.vertical, 8)
        .background(Tokens.Palette.canvas)
    }

    private var severityStrip: some View {
        HStack(spacing: 4) {
            severityPill(.all, label: "All", count: lines.count, tint: Tokens.Palette.accent)
            severityPill(.errors, label: "Errors", count: errorCount, tint: Tokens.Palette.danger)
            severityPill(.warnings, label: "Warnings", count: warningCount, tint: Tokens.Palette.warning)
        }
    }

    private func severityPill(_ filter: SeverityFilter, label: String, count: Int, tint: Color) -> some View {
        let selected = severityFilter == filter
        return Button {
            severityFilter = filter
        } label: {
            HStack(spacing: 4) {
                if filter != .all {
                    Circle()
                        .fill(count > 0 ? tint : Tokens.Palette.tertiary.opacity(0.5))
                        .frame(width: 6, height: 6)
                }
                Text(count > 0 || filter == .all ? "\(label) \(count)" : label)
                    .font(.system(size: 11, weight: selected ? .semibold : .regular).monospacedDigit())
            }
            .padding(.horizontal, 7)
            .padding(.vertical, 3)
            .background(
                selected ? tint.opacity(0.15) : Color.secondary.opacity(0.08),
                in: Capsule()
            )
            .overlay(
                Capsule()
                    .strokeBorder(selected ? tint.opacity(0.5) : Color.clear, lineWidth: 0.75)
            )
            .foregroundStyle(selected ? Tokens.Palette.primary : Tokens.Palette.secondary)
        }
        .buttonStyle(.plain)
        .accessibilityLabel("\(label): \(count)")
    }

    private var searchField: some View {
        HStack(spacing: 4) {
            Image(systemName: "magnifyingglass").foregroundStyle(.secondary).font(.system(size: 11))
            TextField("Find in logs", text: $searchText)
                .textFieldStyle(.plain)
                .frame(minWidth: 70, maxWidth: .infinity)
            if !searchText.isEmpty {
                Button {
                    searchText = ""
                    currentMatch = 0
                } label: {
                    Image(systemName: "xmark.circle.fill").foregroundStyle(.secondary)
                }
                .buttonStyle(.plain)
                .help("Clear search")
                .accessibilityLabel("Clear search")
            }
        }
        .padding(.horizontal, 8)
        .padding(.vertical, 4)
        .background(.quaternary.opacity(0.5), in: RoundedRectangle(cornerRadius: Tokens.Radius.sm))
    }

    private var logArea: some View {
        let displayed = visibleLines
        return GeometryReader { geo in
            ScrollViewReader { proxy in
                ScrollView(wrap ? .vertical : [.vertical, .horizontal]) {
                    LazyVStack(alignment: .leading, spacing: 2) {
                        if displayed.isEmpty {
                            Text(
                                severityFilter == .all
                                    ? "Waiting for log output…"
                                    : "No \(severityFilter.rawValue.lowercased()) in buffered output."
                            )
                            .font(Tokens.Typography.metadata)
                            .foregroundStyle(Tokens.Palette.tertiary)
                            .padding(.vertical, 12)
                        } else {
                            ForEach(displayed) { line in
                                let severity = LineSeverity.classify(line.text)
                                HStack(alignment: .center, spacing: 8) {
                                    Rectangle()
                                        .fill(severityBarColor(severity))
                                        .frame(width: 2.5, height: 15)
                                    Text(highlighted(line.text))
                                        .font(Tokens.Typography.log)
                                        .foregroundStyle(severityTextColor(severity))
                                        .textSelection(.enabled)
                                        .lineLimit(wrap ? nil : 1)
                                        .fixedSize(horizontal: !wrap, vertical: wrap)
                                    Spacer(minLength: 0)
                                }
                                .padding(.vertical, 2)
                                .padding(.trailing, 8)
                                .frame(minWidth: max(0, geo.size.width - 20), alignment: .leading)
                                .background(rowBackground(line.id, severity: severity))
                                .id(line.id)
                            }
                        }
                    }
                    .padding(.horizontal, 10)
                    .padding(.vertical, 8)
                    .frame(minWidth: geo.size.width, minHeight: geo.size.height, alignment: .topLeading)
                }
                .onChange(of: displayed.last?.id) {
                    if follow, let last = displayed.last {
                        proxy.scrollTo(last.id, anchor: .bottom)
                    }
                }
                .onChange(of: follow) { _, enabled in
                    if enabled, let last = displayed.last { proxy.scrollTo(last.id, anchor: .bottom) }
                }
            }
        }
        .background(.background)
    }

    private func severityBarColor(_ severity: LineSeverity) -> Color {
        switch severity {
        case .error: Tokens.Palette.danger
        case .warning: Tokens.Palette.warning
        case .normal: .clear
        }
    }

    private func severityTextColor(_ severity: LineSeverity) -> Color {
        switch severity {
        case .error: Tokens.Palette.danger
        case .warning: Tokens.Palette.primary
        case .normal: Tokens.Palette.primary
        }
    }

    private func rowBackground(_ id: LogLine.ID, severity: LineSeverity) -> Color {
        if matchOrdinalByID[id] == currentMatch {
            return Color.accentColor.opacity(0.18)
        }
        switch severity {
        case .error: return Tokens.Palette.danger.opacity(0.08)
        case .warning: return Tokens.Palette.warning.opacity(0.07)
        case .normal: return .clear
        }
    }

    /// Search match highlight via AttributedString.
    private func highlighted(_ text: String) -> AttributedString {
        guard !searchText.isEmpty else { return AttributedString(text) }
        var attributed = AttributedString(text)
        var searchRange = attributed.startIndex..<attributed.endIndex
        while let range = attributed[searchRange].range(of: searchText, options: .caseInsensitive) {
            attributed[range].backgroundColor = .yellow.opacity(0.4)
            attributed[range].foregroundColor = .primary
            searchRange = range.upperBound..<attributed.endIndex
        }
        return attributed
    }

    /// Keeps the match index consistent with the visible buffer: new lines
    /// are scanned once on arrival; evicted lines drop their match ordinals.
    private func reconcileMatches() {
        let displayed = visibleLines
        guard !searchText.isEmpty else {
            matchedIDsInOrder = []
            matchOrdinalByID = [:]
            seenLineIDs = []
            return
        }
        let currentIDs = Set(displayed.map(\.id))
        guard currentIDs != seenLineIDs else { return }
        matchedIDsInOrder.removeAll { !currentIDs.contains($0) }
        for line in displayed where !seenLineIDs.contains(line.id) {
            if line.text.localizedCaseInsensitiveContains(searchText) {
                matchedIDsInOrder.append(line.id)
            }
        }
        seenLineIDs = currentIDs
        matchOrdinalByID = Dictionary(
            matchedIDsInOrder.enumerated().map { ($0.element, $0.offset) },
            uniquingKeysWith: { first, _ in first })
        if !matchedIDsInOrder.isEmpty {
            currentMatch = min(currentMatch, matchedIDsInOrder.count - 1)
        } else {
            currentMatch = 0
        }
    }

    private func copyAll() {
        NSPasteboard.general.clearContents()
        NSPasteboard.general.setString(visibleLines.map(\.text).joined(separator: "\n"), forType: .string)
    }

    private func copyDiagnosticBundle() {
        let tail = visibleLines.suffix(50).map(\.text).joined(separator: "\n")
        let snippet = """
            # Micropod Container Diagnostics
            container: \(containerID)
            buffered_lines: \(lines.count) (errors: \(errorCount), warnings: \(warningCount))
            filter: \(severityFilter.rawValue)
            docs: \(DocsLinks.uiTroubleshooting.absoluteString)

            ```log
            \(tail)
            ```
            """
        NSPasteboard.general.clearContents()
        NSPasteboard.general.setString(snippet, forType: .string)
        copiedDiagnostics = true
        Task {
            try? await Task.sleep(for: .seconds(2))
            copiedDiagnostics = false
        }
    }

    private func saveLogs() {
        let panel = NSSavePanel()
        panel.nameFieldStringValue = "\(containerID).log"
        panel.allowedContentTypes = [.plainText]
        guard panel.runModal() == .OK, let url = panel.url else { return }
        try? visibleLines.map(\.text).joined(separator: "\n").write(to: url, atomically: true, encoding: .utf8)
    }

    private func restart() {
        streamTask?.cancel()
        let generation = UUID()
        streamGeneration = generation
        lines.removeAll()
        discardedLines = 0
        truncatedLines = 0
        ignoredLineIDs = []
        snapshotLineIDs = []
        seenLineIDs = []
        matchedIDsInOrder = []
        matchOrdinalByID = [:]
        currentMatch = 0
        streamError = nil
        let stream =
            makeStream?(showBoot)
            ?? store.dependencies.logStreamer.stream(id: containerID, tail: 200, boot: showBoot)
        let snapshots = CoalescedUIStream.snapshots(
            from: stream, initial: BoundedLogRenderBuffer(),
            append: { $0.append($1) }, snapshot: { $0.snapshot })
        streamTask = Task {
            do {
                for try await snapshot in snapshots {
                    guard !Task.isCancelled, streamGeneration == generation else { break }
                    snapshotLineIDs = Set(snapshot.lines.map(\.id))
                    ignoredLineIDs.formIntersection(snapshotLineIDs)
                    lines = snapshot.lines.filter { !ignoredLineIDs.contains($0.id) }
                    discardedLines = snapshot.discardedLines
                    truncatedLines = snapshot.truncatedLines
                }
            } catch is CancellationError {
                // Expected on tab switch.
            } catch {
                if !Task.isCancelled, streamGeneration == generation {
                    streamError = error.localizedDescription
                }
            }
        }
    }
}
