import AppKit
import MicropodCore
import SwiftUI

/// Dedicated Accelerate / Recommendations page: surfaces live acceleration score,
/// quantified savings, version alignment opportunities across builds, actionable
/// tuning recommendations with one-click copyable CLI commands, and active
/// accelerator status.
struct AccelerateView: View {
    @Bindable var store: AppStore
    @State private var selectedCategory: RigRecommendationCategory = .all
    @State private var copiedSummary = false
    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    private var monitor: RigMonitor { store.rig }

    var body: some View {
        let snapshot = monitor.accelerationRecommendations()
        ScrollView {
            LazyVStack(alignment: .leading, spacing: Tokens.Spacing.xl) {
                header(snapshot)
                if !snapshot.hasData {
                    emptyWaitingCard
                } else {
                    heroCard(snapshot)
                    recommendationsSection(snapshot)
                    if !snapshot.versionGroups.isEmpty {
                        versionAlignmentCard(snapshot)
                    }
                    if !snapshot.accelerators.isEmpty {
                        activeAcceleratorsCard(snapshot)
                    }
                }
            }
            .padding(Tokens.Spacing.xl)
            .frame(maxWidth: 1200, alignment: .leading)
            .frame(maxWidth: .infinity)
        }
        .background(Tokens.Palette.canvas)
        .onAppear { store.setRigTabVisible(true) }
        .onDisappear { store.setRigTabVisible(false) }
    }

    // MARK: - Header

    private func header(_ snapshot: RigRecommendationsSnapshot) -> some View {
        WorkspacePageHeader(
            title: "Accelerate",
            subtitle: snapshot.hasData
                ? "Score \(snapshot.score)/100 · \(snapshot.scoreLabel)"
                : "Signal-backed recommendations to maximize build reuse and cut CI latency.",
            icon: "bolt", fallback: "bolt.badge.checkmark"
        ) {
            HStack(spacing: Tokens.Spacing.sm) {
                Button {
                    monitor.refreshNow()
                } label: {
                    Label("Refresh", systemImage: "arrow.clockwise")
                }
                if snapshot.hasData {
                    Button {
                        NSPasteboard.general.clearContents()
                        NSPasteboard.general.setString(snapshot.plainTextSummary(), forType: .string)
                        copiedSummary = true
                        Task {
                            try? await Task.sleep(for: .seconds(1.8))
                            copiedSummary = false
                        }
                    } label: {
                        Label(
                            copiedSummary ? "Copied" : "Copy report",
                            systemImage: copiedSummary ? "checkmark" : "doc.on.doc")
                    }
                }
            }
        }
    }

    private var emptyWaitingCard: some View {
        PanelCard(
            title: "Waiting for engine telemetry",
            subtitle:
                "Start the HVF machine or wait a moment for the engine to report live cache and container metrics."
        ) {
            HStack(spacing: Tokens.Spacing.md) {
                if store.hvfMachine.canStart {
                    Button("Start HVF machine") {
                        Task { await store.hvfMachine.perform(.start) }
                    }
                    .buttonStyle(.borderedProminent)
                } else {
                    ProgressView().controlSize(.small)
                    Text("Polling engine metrics and image inventory…")
                        .font(Tokens.Typography.body)
                        .foregroundStyle(Tokens.Palette.secondary)
                }
            }
        }
    }

    // MARK: - Hero Overview Card

    private func heroCard(_ snapshot: RigRecommendationsSnapshot) -> some View {
        PanelCard {
            ResponsiveRow(spacing: Tokens.Spacing.xl) {
                HStack(spacing: Tokens.Spacing.lg) {
                    AccelerationScoreRing(score: snapshot.score, color: snapshot.scoreColor)
                    VStack(alignment: .leading, spacing: Tokens.Spacing.xs) {
                        HStack(spacing: Tokens.Spacing.sm) {
                            Text("Acceleration Score")
                                .font(Tokens.Typography.section)
                                .foregroundStyle(Tokens.Palette.primary)
                            WorkspaceStatusBadge(
                                title: snapshot.fromLiveEngineRoute ? "Live engine" : "Derived",
                                color: snapshot.fromLiveEngineRoute ? Tokens.Palette.success : Tokens.Palette.accentText
                            )
                        }
                        Text(snapshot.scoreLabel)
                            .font(Tokens.Typography.body)
                            .foregroundStyle(Tokens.Palette.secondary)
                        HStack(spacing: Tokens.Spacing.md) {
                            miniPill(
                                symbol: "checkmark.seal.fill",
                                color: Tokens.Palette.success,
                                text: "\(snapshot.activeAcceleratorCount)/\(snapshot.accelerators.count) active")
                            if snapshot.fragmentedCount > 0 {
                                miniPill(
                                    symbol: "square.stack.3d.up.trianglebadge.exclamationmark",
                                    color: Tokens.Palette.warning,
                                    text:
                                        "\(snapshot.fragmentedCount) fragmented ecosystem\(snapshot.fragmentedCount == 1 ? "" : "s")"
                                )
                            } else if !snapshot.versionGroups.isEmpty {
                                miniPill(
                                    symbol: "equal.circle.fill",
                                    color: Tokens.Palette.success,
                                    text: "Versions aligned")
                            }
                        }
                        .padding(.top, 2)
                    }
                }
            } trailing: {
                savingsStrip(snapshot.savings)
            }
        }
    }

    private func miniPill(symbol: String, color: Color, text: String) -> some View {
        HStack(spacing: Tokens.Spacing.xs) {
            Image(systemName: symbol)
                .font(.system(size: 11, weight: .semibold))
                .foregroundStyle(color)
            Text(text)
                .font(Tokens.Typography.metadata.monospacedDigit())
                .foregroundStyle(Tokens.Palette.secondary)
        }
    }

    private func savingsStrip(_ savings: RigAccelerationSavings) -> some View {
        HStack(spacing: Tokens.Spacing.lg) {
            savingsTile(
                label: "Depproxy saved",
                value: savings.depproxyBytesSaved > 0 ? ByteFormat.string(savings.depproxyBytesSaved) : "0 B",
                sub: "\(savings.depproxyHits) local hits",
                color: Tokens.Palette.success)
            Divider().frame(height: 36)
            savingsTile(
                label: "Syncs skipped",
                value: "\(savings.imageSyncsSkipped)",
                sub: savings.localDigestPullHits > 0
                    ? "\(savings.localDigestPullHits) digest fast-path"
                    : "of \(savings.imageSyncsTotal) pulls",
                color: Tokens.Palette.accentText)
            Divider().frame(height: 36)
            savingsTile(
                label: "Tmpfs DBs",
                value: "\(savings.serviceTmpfsCreated)",
                sub: "\(savings.serviceTmpfsActive) live in RAM",
                color: Tokens.Chart.memory)
            Divider().frame(height: 36)
            savingsTile(
                label: "Sealed Go views",
                value: "\(savings.sealedViewsTotal)",
                sub: "rig-wide reuse",
                color: Tokens.Chart.storage)
        }
        .padding(.horizontal, Tokens.Spacing.md)
        .padding(.vertical, Tokens.Spacing.sm)
        .background(Tokens.Palette.elevated, in: RoundedRectangle(cornerRadius: Tokens.Radius.md, style: .continuous))
    }

    private func savingsTile(label: String, value: String, sub: String, color: Color) -> some View {
        VStack(alignment: .leading, spacing: 2) {
            Text(label)
                .font(Tokens.Typography.micro)
                .foregroundStyle(Tokens.Palette.tertiary)
            Text(value)
                .font(Tokens.Typography.compactMetric)
                .foregroundStyle(color)
                .contentTransition(.numericText())
            Text(sub)
                .font(Tokens.Typography.micro.monospacedDigit())
                .foregroundStyle(Tokens.Palette.secondary)
        }
    }

    // MARK: - Recommendations List

    private func recommendationsSection(_ snapshot: RigRecommendationsSnapshot) -> some View {
        let filtered = snapshot.items(in: selectedCategory)
        return VStack(alignment: .leading, spacing: Tokens.Spacing.md) {
            ResponsiveRow(spacing: Tokens.Spacing.md) {
                VStack(alignment: .leading, spacing: 2) {
                    Text("Recommendations")
                        .font(Tokens.Typography.section)
                        .foregroundStyle(Tokens.Palette.primary)
                        .accessibilityAddTraits(.isHeader)
                    Text("Ranked by impact from live container, cache, image, and volume signals.")
                        .font(Tokens.Typography.metadata)
                        .foregroundStyle(Tokens.Palette.secondary)
                }
            } trailing: {
                RigFlowLayout(spacing: Tokens.Spacing.xs, lineSpacing: Tokens.Spacing.xs) {
                    ForEach(RigRecommendationCategory.allCases) { category in
                        let count = snapshot.count(in: category)
                        let active = selectedCategory == category
                        Button {
                            if reduceMotion {
                                selectedCategory = category
                            } else {
                                withAnimation(.easeOut(duration: 0.14)) { selectedCategory = category }
                            }
                        } label: {
                            HStack(spacing: Tokens.Spacing.xs) {
                                Image(systemName: category.symbol)
                                    .font(.system(size: 11, weight: .medium))
                                Text(category.shortTitle)
                                    .font(Tokens.Typography.metadata.weight(active ? .semibold : .regular))
                                if count > 0 {
                                    Text("\(count)")
                                        .font(Tokens.Typography.micro.monospacedDigit().weight(.semibold))
                                        .padding(.horizontal, 5)
                                        .padding(.vertical, 1)
                                        .background(
                                            (active ? Tokens.Palette.accent : Tokens.Palette.separator).opacity(0.22),
                                            in: Capsule())
                                }
                            }
                            .padding(.horizontal, Tokens.Spacing.sm)
                            .padding(.vertical, 5)
                            .foregroundStyle(active ? Tokens.Palette.accentText : Tokens.Palette.secondary)
                            .background(
                                active ? Tokens.Palette.selection : Tokens.Palette.surface,
                                in: RoundedRectangle(cornerRadius: Tokens.Radius.sm, style: .continuous)
                            )
                            .overlay {
                                RoundedRectangle(cornerRadius: Tokens.Radius.sm, style: .continuous)
                                    .strokeBorder(
                                        active
                                            ? Tokens.Palette.accent.opacity(0.45)
                                            : Tokens.Palette.separator.opacity(0.8),
                                        lineWidth: 1)
                            }
                        }
                        .buttonStyle(.plain)
                    }
                }
            }

            if filtered.isEmpty {
                PanelCard {
                    HStack(spacing: Tokens.Spacing.md) {
                        Image(systemName: "checkmark.seal.fill")
                            .font(.system(size: 24))
                            .foregroundStyle(Tokens.Palette.success)
                        VStack(alignment: .leading, spacing: 2) {
                            Text(
                                selectedCategory == .all
                                    ? "No open acceleration recommendations"
                                    : "No \(selectedCategory.shortTitle.lowercased()) recommendations"
                            )
                            .font(Tokens.Typography.section)
                            .foregroundStyle(Tokens.Palette.primary)
                            Text(
                                selectedCategory == .all
                                    ? "Toolchains, caches, ephemeral service storage, and volume reuse look clean."
                                    : "Try switching to All to inspect other categories."
                            )
                            .font(Tokens.Typography.metadata)
                            .foregroundStyle(Tokens.Palette.secondary)
                        }
                        Spacer()
                    }
                }
            } else {
                VStack(alignment: .leading, spacing: Tokens.Spacing.md) {
                    ForEach(filtered) { item in
                        RecommendationDetailCard(item: item)
                    }
                }
            }
        }
    }

    // MARK: - Version Alignment Matrix

    private func versionAlignmentCard(_ snapshot: RigRecommendationsSnapshot) -> some View {
        PanelCard(
            title: "Runtime & Toolchain Version Alignment",
            subtitle:
                "Consolidating builds onto a single version per ecosystem maximizes shared layers, sealed Go stdlib reuse, and L0/L1 dependency cache hits."
        ) {
            VStack(alignment: .leading, spacing: Tokens.Spacing.sm) {
                ForEach(Array(snapshot.versionGroups.enumerated()), id: \.element.id) { index, group in
                    if index > 0 { Divider() }
                    ResponsiveRow(spacing: Tokens.Spacing.md) {
                        HStack(spacing: Tokens.Spacing.sm) {
                            Text(group.displayName)
                                .font(Tokens.Typography.body.weight(.semibold))
                                .foregroundStyle(Tokens.Palette.primary)
                                .frame(minWidth: 110, alignment: .leading)
                            WorkspaceStatusBadge(
                                title: group.fragmented
                                    ? "Consolidate → \(group.dominantVersion)"
                                    : "Aligned",
                                color: group.fragmented ? Tokens.Palette.warning : Tokens.Palette.success)
                        }
                    } trailing: {
                        RigFlowLayout(spacing: Tokens.Spacing.xs, lineSpacing: Tokens.Spacing.xs) {
                            ForEach(group.versions) { row in
                                let isDominant = row.version == group.dominantVersion
                                HStack(spacing: Tokens.Spacing.xs) {
                                    Text(row.version)
                                        .font(
                                            Tokens.Typography.metadata.monospaced().weight(
                                                isDominant ? .semibold : .regular)
                                        )
                                        .foregroundStyle(
                                            isDominant ? Tokens.Palette.primary : Tokens.Palette.secondary)
                                    Text("×\(row.count)")
                                        .font(Tokens.Typography.micro.monospacedDigit().weight(.semibold))
                                        .foregroundStyle(
                                            isDominant ? Tokens.Palette.accentText : Tokens.Palette.tertiary)
                                }
                                .padding(.horizontal, Tokens.Spacing.sm)
                                .padding(.vertical, 3)
                                .background(
                                    (isDominant ? Tokens.Palette.selection : Tokens.Palette.elevated),
                                    in: RoundedRectangle(cornerRadius: Tokens.Radius.sm, style: .continuous)
                                )
                                .overlay {
                                    RoundedRectangle(cornerRadius: Tokens.Radius.sm, style: .continuous)
                                        .strokeBorder(
                                            isDominant
                                                ? Tokens.Palette.accent.opacity(0.35)
                                                : Tokens.Palette.separator.opacity(0.7),
                                            lineWidth: 1)
                                }
                                .help(row.images.isEmpty ? row.version : row.images.joined(separator: "\n"))
                            }
                        }
                    }
                    .padding(.vertical, 2)
                }
            }
        }
    }

    // MARK: - Active Accelerators Grid

    private func activeAcceleratorsCard(_ snapshot: RigRecommendationsSnapshot) -> some View {
        let columns = [GridItem(.adaptive(minimum: 280, maximum: 560), spacing: Tokens.Spacing.md)]
        return PanelCard(
            title: "Engine Accelerators",
            subtitle: "Live status of Micropod's built-in cache, storage, and container lifecycle accelerators."
        ) {
            LazyVGrid(columns: columns, alignment: .leading, spacing: Tokens.Spacing.md) {
                ForEach(snapshot.accelerators) { acc in
                    VStack(alignment: .leading, spacing: Tokens.Spacing.xs) {
                        HStack(spacing: Tokens.Spacing.sm) {
                            Image(systemName: acc.state.symbol)
                                .font(.system(size: 13, weight: .semibold))
                                .foregroundStyle(acc.state.color)
                            Text(acc.title)
                                .font(Tokens.Typography.body.weight(.semibold))
                                .foregroundStyle(Tokens.Palette.primary)
                            Spacer(minLength: Tokens.Spacing.xs)
                            WorkspaceStatusBadge(title: acc.state.title, color: acc.state.color)
                        }
                        Text(acc.detail)
                            .font(Tokens.Typography.metadata)
                            .foregroundStyle(Tokens.Palette.secondary)
                            .fixedSize(horizontal: false, vertical: true)
                    }
                    .padding(Tokens.Spacing.md)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .background(
                        Tokens.Palette.elevated,
                        in: RoundedRectangle(cornerRadius: Tokens.Radius.md, style: .continuous)
                    )
                    .overlay {
                        RoundedRectangle(cornerRadius: Tokens.Radius.md, style: .continuous)
                            .strokeBorder(Tokens.Palette.separator.opacity(0.75), lineWidth: 1)
                    }
                }
            }
        }
    }
}

// MARK: - Recommendation Card

private struct RecommendationDetailCard: View {
    let item: RigRecommendationItem
    @State private var copied = false

    var body: some View {
        PanelCard {
            VStack(alignment: .leading, spacing: Tokens.Spacing.sm) {
                ResponsiveRow(spacing: Tokens.Spacing.sm) {
                    HStack(spacing: Tokens.Spacing.sm) {
                        HStack(spacing: 4) {
                            Image(systemName: item.impact.symbol)
                                .font(.system(size: 10, weight: .bold))
                            Text(item.impact.title)
                                .font(Tokens.Typography.micro.weight(.semibold))
                        }
                        .foregroundStyle(item.impact.color)
                        .padding(.horizontal, Tokens.Spacing.sm)
                        .padding(.vertical, 3)
                        .background(item.impact.color.opacity(0.14), in: Capsule())

                        Label(item.category.shortTitle, systemImage: item.category.symbol)
                            .font(Tokens.Typography.micro.weight(.medium))
                            .foregroundStyle(Tokens.Palette.secondary)
                            .padding(.horizontal, Tokens.Spacing.sm)
                            .padding(.vertical, 3)
                            .background(Tokens.Palette.elevated, in: Capsule())
                    }
                } trailing: {
                    if !item.evidence.isEmpty {
                        RigFlowLayout(spacing: Tokens.Spacing.xs, lineSpacing: Tokens.Spacing.xs) {
                            ForEach(item.evidence.prefix(3), id: \.self) { sig in
                                Text(sig)
                                    .font(Tokens.Typography.micro.monospacedDigit())
                                    .foregroundStyle(Tokens.Palette.tertiary)
                                    .padding(.horizontal, 6)
                                    .padding(.vertical, 2)
                                    .background(
                                        Tokens.Palette.elevated,
                                        in: RoundedRectangle(cornerRadius: Tokens.Radius.sm, style: .continuous))
                            }
                        }
                    }
                }

                Text(item.title)
                    .font(Tokens.Typography.section)
                    .foregroundStyle(Tokens.Palette.primary)
                    .fixedSize(horizontal: false, vertical: true)

                Text(item.summary)
                    .font(Tokens.Typography.body)
                    .foregroundStyle(Tokens.Palette.secondary)
                    .fixedSize(horizontal: false, vertical: true)

                // Current -> Recommended alignment strip
                HStack(spacing: Tokens.Spacing.sm) {
                    VStack(alignment: .leading, spacing: 2) {
                        Text("CURRENT")
                            .font(.system(size: 9, weight: .semibold))
                            .foregroundStyle(Tokens.Palette.tertiary)
                        Text(item.current)
                            .font(Tokens.Typography.metadata)
                            .foregroundStyle(Tokens.Palette.secondary)
                            .fixedSize(horizontal: false, vertical: true)
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)

                    Image(systemName: "arrow.right")
                        .font(.system(size: 11, weight: .semibold))
                        .foregroundStyle(Tokens.Palette.tertiary)

                    VStack(alignment: .leading, spacing: 2) {
                        Text("RECOMMENDED")
                            .font(.system(size: 9, weight: .semibold))
                            .foregroundStyle(Tokens.Palette.accentText)
                        Text(item.recommended)
                            .font(Tokens.Typography.metadata.weight(.medium))
                            .foregroundStyle(Tokens.Palette.primary)
                            .fixedSize(horizontal: false, vertical: true)
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                }
                .padding(Tokens.Spacing.sm)
                .background(
                    Tokens.Palette.elevated,
                    in: RoundedRectangle(cornerRadius: Tokens.Radius.md, style: .continuous))

                if let command = item.command, !command.isEmpty {
                    HStack(spacing: Tokens.Spacing.sm) {
                        Text(command)
                            .font(Tokens.Typography.log)
                            .foregroundStyle(Tokens.Palette.primary)
                            .textSelection(.enabled)
                            .lineLimit(2)
                            .frame(maxWidth: .infinity, alignment: .leading)
                        Button {
                            NSPasteboard.general.clearContents()
                            NSPasteboard.general.setString(command, forType: .string)
                            copied = true
                            Task {
                                try? await Task.sleep(for: .seconds(1.8))
                                copied = false
                            }
                        } label: {
                            Label(copied ? "Copied" : "Copy", systemImage: copied ? "checkmark" : "doc.on.doc")
                                .font(Tokens.Typography.metadata.weight(.medium))
                        }
                        .buttonStyle(.bordered)
                        .controlSize(.small)
                    }
                    .padding(.horizontal, Tokens.Spacing.sm)
                    .padding(.vertical, 6)
                    .background(
                        Tokens.Palette.canvas,
                        in: RoundedRectangle(cornerRadius: Tokens.Radius.sm, style: .continuous)
                    )
                    .overlay {
                        RoundedRectangle(cornerRadius: Tokens.Radius.sm, style: .continuous)
                            .strokeBorder(Tokens.Palette.separator.opacity(0.85), lineWidth: 1)
                    }
                }
            }
        }
    }
}

// MARK: - Score Ring

private struct AccelerationScoreRing: View {
    let score: Int
    let color: Color

    var body: some View {
        ZStack {
            Circle()
                .stroke(Tokens.Palette.separator.opacity(0.45), lineWidth: 7)
            Circle()
                .trim(from: 0, to: CGFloat(max(0, min(100, score))) / 100.0)
                .stroke(color, style: StrokeStyle(lineWidth: 7, lineCap: .round))
                .rotationEffect(.degrees(-90))
            VStack(spacing: 0) {
                Text("\(score)")
                    .font(.system(size: 20, weight: .bold).monospacedDigit())
                    .foregroundStyle(Tokens.Palette.primary)
                    .contentTransition(.numericText())
                Text("/ 100")
                    .font(.system(size: 9, weight: .medium).monospacedDigit())
                    .foregroundStyle(Tokens.Palette.tertiary)
            }
        }
        .frame(width: 68, height: 68)
        .accessibilityElement(children: .ignore)
        .accessibilityLabel("Acceleration score \(score) out of 100")
    }
}

// MARK: - Compact Summary Card (Rig & Cache Tabs)

/// Compact recommendations card embedded in `RigView` and `CacheView`,
/// surfacing the live score, top opportunities, and one-click jump to `Accelerate`.
struct RigRecommendationsSummaryCard: View {
    let monitor: RigMonitor
    let onOpenAccelerate: () -> Void
    @State private var copiedID: String?

    var body: some View {
        let snapshot = monitor.accelerationRecommendations()
        if snapshot.hasData {
            PanelCard {
                ResponsiveRow(spacing: Tokens.Spacing.md) {
                    HStack(spacing: Tokens.Spacing.sm) {
                        Image(systemName: "bolt.badge.checkmark")
                            .font(.system(size: 15, weight: .semibold))
                            .foregroundStyle(snapshot.scoreColor)
                        VStack(alignment: .leading, spacing: 2) {
                            HStack(spacing: Tokens.Spacing.sm) {
                                Text("Acceleration Recommendations")
                                    .font(Tokens.Typography.section)
                                    .foregroundStyle(Tokens.Palette.primary)
                                    .accessibilityAddTraits(.isHeader)
                                WorkspaceStatusBadge(
                                    title: "Score \(snapshot.score)/100",
                                    color: snapshot.scoreColor)
                            }
                            Text(snapshot.scoreLabel)
                                .font(Tokens.Typography.metadata)
                                .foregroundStyle(Tokens.Palette.secondary)
                        }
                    }
                } trailing: {
                    Button {
                        onOpenAccelerate()
                    } label: {
                        HStack(spacing: 4) {
                            Text("Open Accelerate")
                            Image(systemName: "chevron.right")
                                .font(.system(size: 10, weight: .semibold))
                        }
                        .font(Tokens.Typography.metadata.weight(.medium))
                    }
                    .buttonStyle(.bordered)
                    .controlSize(.small)
                }

                if snapshot.recommendations.isEmpty {
                    HStack(spacing: Tokens.Spacing.sm) {
                        Image(systemName: "checkmark.circle.fill")
                            .foregroundStyle(Tokens.Palette.success)
                        Text("All active accelerators and runtime versions are aligned for maximum cache reuse.")
                            .font(Tokens.Typography.metadata)
                            .foregroundStyle(Tokens.Palette.secondary)
                    }
                } else {
                    VStack(alignment: .leading, spacing: Tokens.Spacing.xs) {
                        ForEach(snapshot.recommendations.prefix(3)) { rec in
                            HStack(alignment: .center, spacing: Tokens.Spacing.sm) {
                                Image(systemName: rec.impact.symbol)
                                    .font(.system(size: 11, weight: .semibold))
                                    .foregroundStyle(rec.impact.color)
                                    .frame(width: 14)
                                VStack(alignment: .leading, spacing: 1) {
                                    Text(rec.title)
                                        .font(Tokens.Typography.body.weight(.medium))
                                        .foregroundStyle(Tokens.Palette.primary)
                                        .lineLimit(1)
                                    Text("\(rec.current) → \(rec.recommended)")
                                        .font(Tokens.Typography.metadata)
                                        .foregroundStyle(Tokens.Palette.secondary)
                                        .lineLimit(1)
                                }
                                Spacer(minLength: Tokens.Spacing.sm)
                                if let cmd = rec.command, !cmd.isEmpty {
                                    Button {
                                        NSPasteboard.general.clearContents()
                                        NSPasteboard.general.setString(cmd, forType: .string)
                                        copiedID = rec.id
                                        Task {
                                            try? await Task.sleep(for: .seconds(1.5))
                                            if copiedID == rec.id { copiedID = nil }
                                        }
                                    } label: {
                                        Label(
                                            copiedID == rec.id ? "Copied" : "Copy fix",
                                            systemImage: copiedID == rec.id ? "checkmark" : "doc.on.doc"
                                        )
                                        .font(Tokens.Typography.micro.weight(.medium))
                                    }
                                    .buttonStyle(.borderless)
                                    .foregroundStyle(Tokens.Palette.accentText)
                                }
                            }
                            .padding(.horizontal, Tokens.Spacing.sm)
                            .padding(.vertical, 6)
                            .background(
                                Tokens.Palette.elevated,
                                in: RoundedRectangle(cornerRadius: Tokens.Radius.sm, style: .continuous))
                        }
                        if snapshot.recommendations.count > 3 {
                            Button(
                                "View \(snapshot.recommendations.count - 3) more recommendation(s) and version alignment…"
                            ) {
                                onOpenAccelerate()
                            }
                            .buttonStyle(.link)
                            .font(Tokens.Typography.metadata)
                        }
                    }
                }
            }
        }
    }
}
