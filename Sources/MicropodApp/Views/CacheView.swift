import AppKit
import MicropodCore
import MicropodSharedFS
import SwiftUI

/// Cache telemetry stays local and comes from manifests/the owning
/// daemon. No filesystem enumeration is performed by the view.
struct CacheView: View {
    @Bindable var store: AppStore
    @State private var showCleanup = false
    @State private var expandedContext: String?
    @State private var hvfScopeFilter = ""
    @State private var hvfLayerFilter = ""
    @State private var hvfHideEmptyUnits = true
    @State private var hvfPrunePreset: HVFPrunePreset = .olderThan14d

    private var cache: CacheStore { store.cacheStore }
    private var hvfCache: HVFCacheModel { store.hvfCache }

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: Tokens.Spacing.xl) {
                header
                if store.hvfMachine.isShown || hvfCache.isAvailable {
                    RigRecommendationsSummaryCard(monitor: store.rig) {
                        store.activeTab = .recommendations
                    }
                    hvfSharedCachesSection
                }
                if let error = cache.error {
                    Label(error, systemImage: "exclamationmark.triangle")
                        .font(Tokens.Typography.body)
                        .foregroundStyle(Tokens.Palette.danger)
                        .textSelection(.enabled)
                }
                CICacheInventoryView(cache: store.ciCacheStore, stats: store.statsSnapshot)
                if let snapshot = cache.snapshot {
                    cacheSummary(snapshot)
                } else if cache.error == nil {
                    HStack(spacing: Tokens.Spacing.sm) {
                        ProgressView().controlSize(.small)
                        Text("Reading local cache state…")
                            .foregroundStyle(Tokens.Palette.secondary)
                    }
                    .padding(.vertical, Tokens.Spacing.xl)
                }
                if let snapshot = cache.snapshot {
                    buildInventory(snapshot)
                    packageInventory(snapshot)
                }
            }
            .padding(Tokens.Spacing.xl)
            .frame(maxWidth: 1200, alignment: .leading)
            .frame(maxWidth: .infinity)
        }
        .background(Tokens.Palette.canvas)
        // SwiftUI cancels this surface's loop on disappearance. Leave the
        // coalesced store read alive for another observer, including the tray.
        .task { await CachePageRefreshLoop.run { await refresh() } }
        .sheet(
            isPresented: $showCleanup,
            onDismiss: { cache.dismissCleanupReview() },
            content: { CacheCleanupSheet(cache: cache) { showCleanup = false } })
    }

    private var header: some View {
        WorkspacePageHeader(
            title: "Cache", subtitle: "Build contexts, HVF shared caches, package chunks and CI named volumes.",
            icon: "cache", fallback: "externaldrive"
        ) {
            VStack(alignment: .leading, spacing: Tokens.Spacing.xs) {
                Button {
                    Task { await refresh(force: true) }
                } label: {
                    Label("Refresh", systemImage: "arrow.clockwise")
                }
                .disabled(
                    cache.isRefreshing || cache.isMutating || store.ciCacheStore.isRefreshing || hvfCache.isRefreshing)
                if let date = hvfCache.measuredAt ?? cache.snapshot?.measuredAt {
                    Text("Updated \(date.formatted(date: .omitted, time: .shortened))")
                        .font(Tokens.Typography.metadata)
                        .foregroundStyle(Tokens.Palette.tertiary)
                }
            }
        }
    }

    private func refresh(force: Bool = false) async {
        async let localCache: Void = cache.refresh(force: force)
        async let volumes: Void = store.refreshCICacheInventory()
        if store.hvfMachine.isShown {
            async let hvf: Void = hvfCache.refresh()
            _ = await (localCache, volumes, hvf)
        } else {
            _ = await (localCache, volumes)
        }
    }

    // MARK: - HVF Shared Caches (`caches.ext4`)

    private var hvfSharedCachesSection: some View {
        PanelCard {
            ResponsiveRow(spacing: Tokens.Spacing.md) {
                HStack(spacing: Tokens.Spacing.sm) {
                    WorkspaceIcon(name: "cache", size: 16, fallback: "externaldrive")
                        .foregroundStyle(Tokens.Palette.accentText)
                    VStack(alignment: .leading, spacing: 2) {
                        Text("HVF shared caches (caches.ext4)")
                            .font(Tokens.Typography.section)
                            .foregroundStyle(Tokens.Palette.primary)
                            .accessibilityAddTraits(.isHeader)
                        if let status = hvfCache.status, !status.mountPoint.isEmpty {
                            Text(status.mountPoint)
                                .font(Tokens.Typography.micro.monospaced())
                                .foregroundStyle(Tokens.Palette.tertiary)
                        }
                    }
                }
            } trailing: {
                HStack(spacing: Tokens.Spacing.sm) {
                    if let unavailable = hvfCache.unavailableMessage {
                        WorkspaceStatusBadge(title: "Unavailable", color: Tokens.Palette.warning)
                            .help(unavailable)
                    } else if hvfCache.isAvailable {
                        WorkspaceStatusBadge(
                            title: hvfCache.status?.cacheDisk.mounted == true ? "Mounted" : "Active",
                            color: Tokens.Palette.success)
                        Picker("Prune preset", selection: $hvfPrunePreset) {
                            ForEach(HVFPrunePreset.allCases) { preset in
                                Text(preset.title).tag(preset)
                            }
                        }
                        .labelsHidden()
                        .pickerStyle(.menu)
                        .controlSize(.small)
                        .frame(maxWidth: 160)
                        Button {
                            Task {
                                await hvfCache.previewPrune(
                                    scope: hvfScopeFilter.isEmpty ? nil : hvfScopeFilter,
                                    tool: hvfPrunePreset.tool,
                                    olderThanDays: hvfPrunePreset.olderThanDays,
                                    partialGoBuild: hvfPrunePreset.partialGoBuild,
                                    all: hvfPrunePreset == .allIdle)
                            }
                        } label: {
                            Label("Dry-run prune", systemImage: "scissors")
                        }
                        .buttonStyle(.bordered)
                        .controlSize(.small)
                        .disabled(hvfCache.isPruning || hvfCache.units.isEmpty)
                    }
                }
            }

            if let unavailable = hvfCache.unavailableMessage {
                Text(unavailable)
                    .font(Tokens.Typography.metadata)
                    .foregroundStyle(Tokens.Palette.warning)
            } else if let error = hvfCache.error, !hvfCache.isAvailable {
                Text(error)
                    .font(Tokens.Typography.metadata)
                    .foregroundStyle(Tokens.Palette.secondary)
            }

            if let status = hvfCache.status {
                hvfBudgetAndBreakdown(status)
                hvfObservabilityStrip(status)
            }

            if let footprint = hvfCache.hostDiskFootprint {
                Divider()
                hvfHostStorageStrip(footprint)
            }

            if let policy = hvfCache.effectivePolicy {
                Divider()
                hvfPolicySummary(policy)
            }

            if hvfCache.isAvailable {
                Divider()
                hvfDedupeSection
            }

            if let preview = hvfCache.prunePreview {
                hvfPruneReviewBox(preview)
            }

            if let pruneError = hvfCache.pruneError {
                Label(pruneError, systemImage: "exclamationmark.triangle")
                    .font(Tokens.Typography.metadata)
                    .foregroundStyle(Tokens.Palette.danger)
            }

            if let result = hvfCache.lastPruneResult {
                HStack(spacing: Tokens.Spacing.sm) {
                    Image(systemName: "checkmark.circle.fill")
                        .foregroundStyle(Tokens.Palette.success)
                    Text(
                        "Pruned \(result.evictedUnits) unit\(result.evictedUnits == 1 ? "" : "s") · freed \(bytes(result.freedBytes)) (\(result.freedFiles) files)"
                    )
                    .font(Tokens.Typography.metadata.monospacedDigit())
                    .foregroundStyle(Tokens.Palette.success)
                }
            }

            if hvfCache.isAvailable {
                Divider()
                hvfUnitsSection
            }
        }
    }

    private func hvfBudgetAndBreakdown(_ status: Micropod_V1_CacheStatus) -> some View {
        VStack(alignment: .leading, spacing: Tokens.Spacing.md) {
            // Disk / budget meter
            VStack(alignment: .leading, spacing: Tokens.Spacing.xs) {
                HStack {
                    Text(hvfCache.diskSizeBytes != nil ? "Cache disk (caches.ext4)" : "Configured cache budget")
                        .font(Tokens.Typography.metadata.weight(.medium))
                        .foregroundStyle(Tokens.Palette.secondary)
                    Spacer()
                    if let used = hvfCache.diskUsedBytes, let size = hvfCache.diskSizeBytes {
                        Text("\(bytes(used)) used / \(bytes(size)) (\(bytes(hvfCache.diskFreeBytes ?? 0)) free)")
                            .font(Tokens.Typography.metadata.monospacedDigit())
                            .foregroundStyle(Tokens.Palette.primary)
                    } else if hvfCache.budgetCapBytes > 0 {
                        Text("\(bytes(hvfCache.totalBytes)) / \(bytes(hvfCache.budgetCapBytes))")
                            .font(Tokens.Typography.metadata.monospacedDigit())
                            .foregroundStyle(Tokens.Palette.primary)
                    } else {
                        Text(bytes(hvfCache.totalBytes))
                            .font(Tokens.Typography.metadata.monospacedDigit())
                            .foregroundStyle(Tokens.Palette.primary)
                    }
                }
                WorkspaceBudgetMeter(
                    used: hvfCache.diskUsedBytes ?? hvfCache.totalBytes,
                    cap: hvfCache.diskSizeBytes ?? hvfCache.budgetCapBytes,
                    label: "HVF cache disk usage",
                    color: Tokens.Chart.cpu,
                    height: 8)
            }

            // L0 vs L1 breakdown
            LazyVGrid(
                columns: [GridItem(.adaptive(minimum: 180), spacing: Tokens.Spacing.md)],
                spacing: Tokens.Spacing.md
            ) {
                WorkspaceMetric(
                    title: "L0 shared cache",
                    value: bytes(hvfCache.l0Bytes),
                    icon: "cache",
                    detail: "Fleet-shareable read/write tool caches",
                    color: Tokens.Chart.cpu, fallback: "square.stack.3d.down.right")
                WorkspaceMetric(
                    title: "L1 project build caches",
                    value: bytes(hvfCache.l1Bytes),
                    icon: "build",
                    detail: "Per-scope compiler and build stores",
                    color: Tokens.Chart.memory, fallback: "hammer")
                WorkspaceMetric(
                    title: "Active units",
                    value: "\(hvfCache.unitCount)",
                    icon: "storage",
                    detail: "\(hvfCache.scopeCount) scopes · \(hvfCache.inUseCount) in use"
                        + (hvfCache.dirtyCount > 0 ? " · \(hvfCache.dirtyCount) dirty" : ""),
                    color: hvfCache.dirtyCount > 0 ? Tokens.Palette.warning : Tokens.Palette.success,
                    fallback: "externaldrive")
            }

            if hvfCache.l0Bytes + hvfCache.l1Bytes > 0 {
                let total = Double(hvfCache.l0Bytes + hvfCache.l1Bytes)
                let l0Frac = Double(hvfCache.l0Bytes) / total
                GeometryReader { geo in
                    HStack(spacing: 2) {
                        if hvfCache.l0Bytes > 0 {
                            RoundedRectangle(cornerRadius: Tokens.Radius.sm, style: .continuous)
                                .fill(Tokens.Chart.cpu)
                                .frame(width: max(4, geo.size.width * l0Frac))
                        }
                        if hvfCache.l1Bytes > 0 {
                            RoundedRectangle(cornerRadius: Tokens.Radius.sm, style: .continuous)
                                .fill(Tokens.Chart.memory)
                                .frame(maxWidth: .infinity)
                        }
                    }
                }
                .frame(height: 6)
                .accessibilityLabel("L0 versus L1 cache share")
            }
        }
    }

    private func hvfObservabilityStrip(_ status: Micropod_V1_CacheStatus) -> some View {
        VStack(alignment: .leading, spacing: Tokens.Spacing.sm) {
            if let shortfall = hvfCache.evictionShortfall {
                HStack(spacing: Tokens.Spacing.sm) {
                    Image(systemName: "exclamationmark.triangle.fill")
                        .foregroundStyle(Tokens.Palette.warning)
                    Text(
                        "Janitor shortfall (\(shortfall.trigger)): lacked \(bytes(shortfall.shortBytes)) of \(bytes(shortfall.needBytes)) target (\(bytes(shortfall.freeBytes)) free)."
                    )
                    .font(Tokens.Typography.metadata)
                    .foregroundStyle(Tokens.Palette.warning)
                }
            }
            if status.hasMetrics || hvfCache.sealedGo != nil {
                LazyVGrid(
                    columns: [GridItem(.adaptive(minimum: 220), spacing: Tokens.Spacing.sm, alignment: .leading)],
                    alignment: .leading, spacing: Tokens.Spacing.sm
                ) {
                    if status.hasMetrics {
                        let skipSummary =
                            hvfCache.actionableSkipCounts.isEmpty
                            ? "None"
                            : hvfCache.actionableSkipCounts.prefix(3)
                                .map { "\($0.reason): \($0.count)" }
                                .joined(separator: " · ")
                        policyChip(
                            "Attach / actionable skips",
                            "\(hvfCache.attachTotal) attaches · \(skipSummary)")
                    }
                    if let sealed = hvfCache.sealedGo {
                        let usedStr = sealed.hasUsedBytes ? bytes(sealed.usedBytes) : "0 B"
                        let maxStr = sealed.hasMaxBytes ? bytes(sealed.maxBytes) : "unbounded"
                        let errNote =
                            hvfCache.sealedBatchErrorCount > 0
                            ? " · \(hvfCache.sealedBatchErrorCount) batch err" : ""
                        policyChip("Sealed Go (\(sealed.mode))", "\(usedStr) / \(maxStr)\(errNote)")
                    }
                }
            }
        }
    }

    private func hvfHostStorageStrip(_ footprint: HVFHostDiskFootprint) -> some View {
        VStack(alignment: .leading, spacing: Tokens.Spacing.sm) {
            Text("Host APFS footprint")
                .font(Tokens.Typography.metadata.weight(.semibold))
                .foregroundStyle(Tokens.Palette.secondary)
            LazyVGrid(
                columns: [GridItem(.adaptive(minimum: 180), spacing: Tokens.Spacing.sm, alignment: .leading)],
                alignment: .leading, spacing: Tokens.Spacing.sm
            ) {
                if let osAlloc = footprint.osAllocatedBytes {
                    let virt = footprint.osImageBytes.map { " / \(bytes($0)) sparse" } ?? ""
                    policyChip("disk.ext4 (OS + BuildKit)", "\(bytes(osAlloc))\(virt)")
                }
                if let cacheAlloc = footprint.cacheAllocatedBytes {
                    let virt = footprint.cacheImageBytes.map { " / \(bytes($0)) sparse" } ?? ""
                    policyChip("caches.ext4 (APFS)", "\(bytes(cacheAlloc))\(virt)")
                }
                if footprint.payloadVersionCount > 0 {
                    let note = footprint.payloadVersionCount > 3 ? " (prune via update hvf prune)" : ""
                    policyChip("HVF payload versions", "\(footprint.payloadVersionCount) on disk\(note)")
                }
            }
        }
    }

    private var hvfDedupeSection: some View {
        VStack(alignment: .leading, spacing: Tokens.Spacing.sm) {
            ResponsiveRow(spacing: Tokens.Spacing.sm) {
                Text("Cross-scope Go build dedupe")
                    .font(Tokens.Typography.metadata.weight(.semibold))
                    .foregroundStyle(Tokens.Palette.secondary)
            } trailing: {
                Button {
                    Task { await hvfCache.sampleDedupe(buckets: 32) }
                } label: {
                    Label(
                        hvfCache.isSamplingDedupe ? "Sampling…" : "Sample dedupe",
                        systemImage: "square.on.square.dashed")
                }
                .buttonStyle(.bordered)
                .controlSize(.small)
                .disabled(hvfCache.isSamplingDedupe)
            }
            if let error = hvfCache.dedupeError {
                Text(error)
                    .font(Tokens.Typography.metadata)
                    .foregroundStyle(Tokens.Palette.danger)
            } else if let sample = hvfCache.dedupeSample {
                Text(
                    "Sampled \(sample.bucketsSampled)/256 buckets across \(sample.scopesSampled.count) scopes: "
                        + "\(sample.duplicateObjects)/\(sample.totalObjects) duplicate objects "
                        + "(~\(bytes(sample.estimatedFullDuplicateBytes)) estimated reclaimable across 256 buckets)."
                )
                .font(Tokens.Typography.metadata.monospacedDigit())
                .foregroundStyle(Tokens.Palette.primary)
            } else {
                Text("Sample 32/256 Go build-cache buckets on demand to quantify cross-scope duplication.")
                    .font(Tokens.Typography.metadata)
                    .foregroundStyle(Tokens.Palette.tertiary)
            }
        }
    }

    private func hvfPolicySummary(_ policy: Micropod_V1_CachePolicy) -> some View {
        VStack(alignment: .leading, spacing: Tokens.Spacing.sm) {
            ResponsiveRow(spacing: Tokens.Spacing.sm) {
                Text("Cache policy")
                    .font(Tokens.Typography.metadata.weight(.semibold))
                    .foregroundStyle(Tokens.Palette.secondary)
            } trailing: {
                HStack(spacing: Tokens.Spacing.sm) {
                    Button(policy.sharedL0 ? "Disable Shared L0" : "Enable Shared L0") {
                        Task {
                            await hvfCache.updatePolicy(
                                Micropod_V1_SetCachePolicyRequest.with { $0.sharedL0 = !policy.sharedL0 })
                        }
                    }
                    .buttonStyle(.bordered)
                    .controlSize(.small)
                    .disabled(hvfCache.isUpdatingPolicy)

                    if hvfCache.budgetMinFreeBytes == 0 {
                        Button("Set 6 GiB free floor") {
                            Task {
                                await hvfCache.updatePolicy(
                                    Micropod_V1_SetCachePolicyRequest.with { $0.minFreeBytes = 6 * 1024 * 1024 * 1024 })
                            }
                        }
                        .buttonStyle(.bordered)
                        .controlSize(.small)
                        .disabled(hvfCache.isUpdatingPolicy)
                    }
                }
            }
            if let policyError = hvfCache.policyError {
                Text(policyError)
                    .font(Tokens.Typography.metadata)
                    .foregroundStyle(Tokens.Palette.danger)
            }
            ForEach(hvfCache.policyWarnings, id: \.self) { warning in
                Text(warning)
                    .font(Tokens.Typography.metadata)
                    .foregroundStyle(Tokens.Palette.warning)
            }
            LazyVGrid(
                columns: [GridItem(.adaptive(minimum: 140), spacing: Tokens.Spacing.sm, alignment: .leading)],
                alignment: .leading, spacing: Tokens.Spacing.sm
            ) {
                policyChip("Mode", policy.mode.isEmpty ? "auto" : policy.mode)
                policyChip("Shared L0", policy.sharedL0 ? "on" : "off")
                policyChip("Default trust", policy.hasDefaultTrust ? policy.defaultTrust : "trusted")
                policyChip("Docker socket", policy.hasDockerSocket ? policy.dockerSocket : "trusted")
                policyChip("Default limits", policy.hasDefaultLimits ? policy.defaultLimits : "job")
                policyChip("Image names", policy.hasImageNames ? policy.imageNames : "shared")
                if hvfCache.budgetMinFreeBytes > 0 {
                    policyChip("Min free floor", bytes(hvfCache.budgetMinFreeBytes))
                }
                if !policy.tools.isEmpty {
                    policyChip("Tools", policy.tools.joined(separator: ", "))
                }
            }
        }
    }

    private func policyChip(_ key: String, _ value: String) -> some View {
        VStack(alignment: .leading, spacing: 2) {
            Text(key)
                .font(Tokens.Typography.micro)
                .foregroundStyle(Tokens.Palette.tertiary)
            Text(value)
                .font(Tokens.Typography.metadata.weight(.medium))
                .foregroundStyle(Tokens.Palette.primary)
                .lineLimit(1)
                .truncationMode(.tail)
                .help(value)
        }
        .padding(.horizontal, Tokens.Spacing.sm)
        .padding(.vertical, Tokens.Spacing.xs)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(
            RoundedRectangle(cornerRadius: Tokens.Radius.sm, style: .continuous)
                .fill(Tokens.Palette.elevated)
                .overlay {
                    RoundedRectangle(cornerRadius: Tokens.Radius.sm, style: .continuous)
                        .strokeBorder(Tokens.Palette.separator.opacity(0.65), lineWidth: 1)
                }
        )
    }

    private func hvfPruneReviewBox(_ preview: Micropod_V1_PruneCachesResponse) -> some View {
        VStack(alignment: .leading, spacing: Tokens.Spacing.sm) {
            HStack(spacing: Tokens.Spacing.sm) {
                Image(systemName: "scissors")
                    .foregroundStyle(Tokens.Palette.warning)
                Text("Dry-run prune preview")
                    .font(Tokens.Typography.section)
                    .foregroundStyle(Tokens.Palette.primary)
                Spacer()
                Button("Cancel") { hvfCache.clearPrunePreview() }
                    .buttonStyle(.bordered)
                    .controlSize(.small)
                if preview.evictedUnits > 0 || preview.freedBytes > 0 {
                    Button(hvfCache.isPruning ? "Pruning…" : "Apply prune", role: .destructive) {
                        Task {
                            await hvfCache.applyPrune(
                                scope: hvfScopeFilter.isEmpty ? nil : hvfScopeFilter,
                                tool: hvfPrunePreset.tool,
                                olderThanDays: hvfPrunePreset.olderThanDays,
                                partialGoBuild: hvfPrunePreset.partialGoBuild,
                                all: hvfPrunePreset == .allIdle)
                        }
                    }
                    .buttonStyle(.borderedProminent)
                    .tint(Tokens.Palette.danger)
                    .controlSize(.small)
                    .disabled(hvfCache.isPruning)
                }
            }
            Text(
                preview.evictedUnits > 0
                    ? "Would evict \(preview.evictedUnits) unit\(preview.evictedUnits == 1 ? "" : "s") and free \(bytes(preview.freedBytes)) (\(preview.freedFiles) files). Total \(bytes(preview.beforeBytes)) → \(bytes(preview.afterBytes))."
                    : "Nothing eligible to prune right now."
            )
            .font(Tokens.Typography.metadata.monospacedDigit())
            .foregroundStyle(Tokens.Palette.secondary)
            if preview.skippedInUse > 0 || (preview.hasSkippedDirty && preview.skippedDirty > 0) {
                Text(
                    "Protected: \(preview.skippedInUse) in use"
                        + (preview.hasSkippedDirty && preview.skippedDirty > 0
                            ? " · \(preview.skippedDirty) dirty" : "")
                )
                .font(Tokens.Typography.micro.monospacedDigit())
                .foregroundStyle(Tokens.Palette.tertiary)
            }
        }
        .padding(Tokens.Spacing.md)
        .background(
            RoundedRectangle(cornerRadius: Tokens.Radius.md, style: .continuous)
                .fill(Tokens.Palette.elevated)
                .overlay {
                    RoundedRectangle(cornerRadius: Tokens.Radius.md, style: .continuous)
                        .strokeBorder(Tokens.Palette.warning.opacity(0.45), lineWidth: 1)
                }
        )
    }

    private var filteredHVFUnits: [Micropod_V1_CacheUnit] {
        let base = hvfCache.sortedUnits.filter { unit in
            (hvfScopeFilter.isEmpty || unit.scope == hvfScopeFilter)
                && (hvfLayerFilter.isEmpty || unit.layer == hvfLayerFilter)
        }
        guard hvfHideEmptyUnits, base.contains(where: { $0.bytes > 0 }) else { return base }
        return base.filter { $0.bytes > 0 }
    }

    private var hvfUnitsSection: some View {
        VStack(alignment: .leading, spacing: Tokens.Spacing.sm) {
            ResponsiveRow(spacing: Tokens.Spacing.sm) {
                HStack(spacing: Tokens.Spacing.sm) {
                    Text("Cache units (\(filteredHVFUnits.count))")
                        .font(Tokens.Typography.section)
                        .foregroundStyle(Tokens.Palette.primary)
                    if hvfCache.emptyScopeCount > 0 {
                        Text("\(hvfCache.emptyScopeCount) empty scopes")
                            .font(Tokens.Typography.micro)
                            .foregroundStyle(Tokens.Palette.tertiary)
                    }
                }
            } trailing: {
                HStack(spacing: Tokens.Spacing.sm) {
                    if hvfCache.emptyUnitCount > 0 {
                        Toggle(
                            "Hide empty (\(hvfCache.emptyUnitCount))",
                            isOn: $hvfHideEmptyUnits
                        )
                        .toggleStyle(.checkbox)
                        .controlSize(.small)
                        .font(Tokens.Typography.micro)
                    }
                    if hvfCache.availableScopes.count > 1 {
                        Picker("Scope", selection: $hvfScopeFilter) {
                            Text("All scopes").tag("")
                            ForEach(hvfCache.availableScopes, id: \.self) { scope in
                                Text(scope).tag(scope)
                            }
                        }
                        .pickerStyle(.menu)
                        .controlSize(.small)
                        .frame(maxWidth: 160)
                    }
                    Picker("Layer", selection: $hvfLayerFilter) {
                        Text("All layers").tag("")
                        Text("L0").tag("L0")
                        Text("L1").tag("L1")
                    }
                    .pickerStyle(.segmented)
                    .controlSize(.small)
                    .frame(maxWidth: 180)
                }
            }

            if filteredHVFUnits.isEmpty {
                Text("No HVF cache units match the current selection.")
                    .font(Tokens.Typography.metadata)
                    .foregroundStyle(Tokens.Palette.secondary)
                    .padding(.vertical, Tokens.Spacing.sm)
            } else {
                LazyVStack(alignment: .leading, spacing: 0) {
                    ForEach(Array(filteredHVFUnits.enumerated()), id: \.offset) { index, unit in
                        if index > 0 { Divider() }
                        hvfUnitRow(unit)
                    }
                }
            }
        }
    }

    private func hvfUnitRow(_ unit: Micropod_V1_CacheUnit) -> some View {
        HStack(spacing: Tokens.Spacing.md) {
            VStack(alignment: .leading, spacing: 2) {
                HStack(spacing: Tokens.Spacing.sm) {
                    Text(unit.scope.isEmpty ? "default" : unit.scope)
                        .font(Tokens.Typography.body.weight(.medium))
                        .foregroundStyle(Tokens.Palette.primary)
                    Text(unit.unit.isEmpty ? unit.kind : unit.unit)
                        .font(Tokens.Typography.log)
                        .foregroundStyle(Tokens.Palette.secondary)
                    Text(unit.layer.isEmpty ? "L1" : unit.layer)
                        .font(.system(size: 10, weight: .semibold))
                        .foregroundStyle(unit.layer == "L0" ? Tokens.Chart.cpu : Tokens.Chart.memory)
                        .padding(.horizontal, Tokens.Spacing.xs)
                        .padding(.vertical, 1)
                        .background(
                            RoundedRectangle(cornerRadius: Tokens.Radius.sm, style: .continuous)
                                .fill(
                                    (unit.layer == "L0" ? Tokens.Chart.cpu : Tokens.Chart.memory).opacity(0.10))
                        )
                }
                if !unit.path.isEmpty {
                    Text(unit.path)
                        .font(Tokens.Typography.micro.monospaced())
                        .foregroundStyle(Tokens.Palette.tertiary)
                        .lineLimit(1)
                        .truncationMode(.middle)
                }
            }
            Spacer(minLength: Tokens.Spacing.sm)
            if unit.inUse {
                WorkspaceStatusBadge(title: "In use", color: Tokens.Palette.success)
            }
            if unit.hasDirty && unit.dirty {
                WorkspaceStatusBadge(title: "Dirty", color: Tokens.Palette.warning)
            }
            VStack(alignment: .trailing, spacing: 2) {
                Text(bytes(unit.bytes))
                    .font(Tokens.Typography.body.weight(.medium).monospacedDigit())
                    .foregroundStyle(Tokens.Palette.primary)
                HStack(spacing: Tokens.Spacing.sm) {
                    Text("\(unit.files) files")
                    if unit.lastUsedUnix > 0 {
                        Text(
                            Date(timeIntervalSince1970: TimeInterval(unit.lastUsedUnix))
                                .formatted(.relative(presentation: .named)))
                    }
                }
                .font(Tokens.Typography.micro.monospacedDigit())
                .foregroundStyle(Tokens.Palette.tertiary)
            }
            .fixedSize(horizontal: true, vertical: false)
        }
        .padding(.vertical, Tokens.Spacing.sm)
    }

    // MARK: - Local build & SharedFS cache cards

    private func cacheSummary(_ snapshot: CacheSnapshot) -> some View {
        CacheSummaryLayout {
            summaryCards(snapshot)
        }
    }

    private func summaryCards(_ snapshot: CacheSnapshot) -> some View {
        Group {
            summaryCard(
                title: "Build contexts", icon: "cache", fallback: "externaldrive",
                value: snapshot.buildError == nil
                    ? bytes(snapshot.buildStats.contentBytes)
                        + (snapshot.buildStats.contentAccountingComplete ? "" : " known")
                    : "Unavailable",
                detail: snapshot.buildStats.contentAccountingComplete
                    ? "Logical retained content" : "Partial content measurement; legacy contexts have unknown sizes",
                used: snapshot.buildError == nil && snapshot.buildStats.contentAccountingComplete
                    ? snapshot.buildStats.contentBytes : nil,
                cap: snapshot.buildStats.capBytes,
                color: Tokens.Palette.accent,
                footer:
                    snapshot.buildError == nil
                    ? "\(snapshot.buildStats.entries) contexts"
                        + (snapshot.buildStats.contentAccountingComplete
                            ? "" : " · \(snapshot.buildStats.unknownContentEntries) content sizes unknown")
                        + " · \(snapshot.buildDisabled ? "Caching disabled" : "Automatic LRU eviction")"
                    : "Context inventory unavailable"
            )
            if let package = snapshot.package {
                summaryCard(
                    title: "Shared package chunks", icon: "container", fallback: "shippingbox",
                    value: bytes(package.storedBytes),
                    detail: "SharedFS chunk data; separate from the CI dependency proxy",
                    used: package.storedBytes, cap: package.capBytes,
                    color: Tokens.Palette.success,
                    footer: "\(package.chunkCount) chunks · \(package.activeMounts.count) active mounts")
            } else {
                PanelCard {
                    HStack(spacing: Tokens.Spacing.md) {
                        WorkspaceIconTile(name: "container", fallback: "shippingbox")
                        Text("Shared package chunks").font(Tokens.Typography.section)
                    }
                    Text("Agent unavailable").font(Tokens.Typography.metric)
                    Text(snapshot.packageError ?? "The shared cache agent has not reported its state.")
                        .font(Tokens.Typography.metadata)
                        .foregroundStyle(Tokens.Palette.secondary)
                        .fixedSize(horizontal: false, vertical: true)
                }
                .frame(maxHeight: .infinity, alignment: .top)
            }
        }
    }

    private func summaryCard(
        title: String, icon: String, fallback: String, value: String, detail: String,
        used: UInt64?, cap: UInt64, color: Color, footer: String
    ) -> some View {
        PanelCard {
            HStack(alignment: .top, spacing: Tokens.Spacing.md) {
                WorkspaceIconTile(name: icon, color: color, fallback: fallback)
                VStack(alignment: .leading, spacing: Tokens.Spacing.xs) {
                    Text(title).font(Tokens.Typography.section)
                    Text(value).font(Tokens.Typography.metric).monospacedDigit()
                }
            }
            Text(detail).font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.secondary)
            if let used {
                WorkspaceBudgetMeter(
                    used: used, cap: cap, label: "\(title) configured limit",
                    color: used > cap ? Tokens.Palette.warning : color)
            } else {
                Text("Usage unknown").font(Tokens.Typography.metadata)
                    .foregroundStyle(Tokens.Palette.secondary)
            }
            ResponsiveRow(spacing: Tokens.Spacing.sm) {
                Text(footer)
            } trailing: {
                Text("\(bytes(cap)) cap").monospacedDigit().fixedSize()
            }
            .font(Tokens.Typography.metadata)
            .foregroundStyle(Tokens.Palette.secondary)
            .fixedSize(horizontal: false, vertical: true)
            Spacer(minLength: 0)
        }
        .frame(maxHeight: .infinity, alignment: .top)
    }

    private func buildInventory(_ snapshot: CacheSnapshot) -> some View {
        PanelCard {
            ResponsiveRow {
                Label {
                    Text("Retained build contexts")
                } icon: {
                    WorkspaceIcon(name: "cache", size: 16, fallback: "externaldrive")
                        .foregroundStyle(Tokens.Palette.accentText)
                }
                .font(Tokens.Typography.section)
            } trailing: {
                Button("Reveal cache folder") { reveal(snapshot.buildRoot.path) }
                    .controlSize(.small)
            }
            if let error = snapshot.buildError {
                Text(error).font(Tokens.Typography.body).foregroundStyle(Tokens.Palette.warning)
            } else if snapshot.buildEntries.isEmpty {
                Text(
                    "Your next Docker build can retain its extracted context here. Identical contexts skip extraction on later builds."
                )
                .font(Tokens.Typography.body)
                .foregroundStyle(Tokens.Palette.secondary)
                .padding(.vertical, Tokens.Spacing.lg)
            } else {
                Text(
                    "\(bytes(snapshot.buildStats.sharedBytes)) of measured content appears in multiple contexts."
                        + (snapshot.buildStats.contentAccountingComplete
                            ? "" : " Sharing for legacy contexts is unknown.")
                )
                .font(Tokens.Typography.body)
                .foregroundStyle(Tokens.Palette.secondary)
                Text("Content reuse is measured from file digests. It does not represent physical disk savings.")
                    .font(Tokens.Typography.metadata)
                    .foregroundStyle(Tokens.Palette.tertiary)
                Divider()
                LazyVStack(alignment: .leading, spacing: 0) {
                    ForEach(snapshot.buildEntries, id: \.treeHash) { entry in
                        contextRow(entry)
                        Divider()
                    }
                }
            }
            Text(
                "The build agent protects contexts while builds use them. This inventory is read-only; cleanup and Keep controls require coordination with that agent."
            )
            .font(Tokens.Typography.metadata)
            .foregroundStyle(Tokens.Palette.tertiary)
            .fixedSize(horizontal: false, vertical: true)
        }
    }

    private func contextRow(_ entry: BuildManifest) -> some View {
        VStack(alignment: .leading, spacing: Tokens.Spacing.sm) {
            Button {
                expandedContext = expandedContext == entry.treeHash ? nil : entry.treeHash
            } label: {
                HStack(spacing: Tokens.Spacing.md) {
                    Image(systemName: expandedContext == entry.treeHash ? "chevron.down" : "chevron.right")
                        .font(.system(size: 10, weight: .semibold))
                    Text(String(entry.treeHash.prefix(12)))
                        .font(Tokens.Typography.log)
                    Text(entry.contentBytesKnown ? "\(entry.files.count) files" : "Legacy context")
                        .foregroundStyle(Tokens.Palette.secondary)
                    Spacer()
                    Text(entry.contentBytesKnown ? bytes(entry.contentBytes) : "Content unknown")
                        .monospacedDigit()
                }
                .font(Tokens.Typography.body)
                .padding(.vertical, Tokens.Spacing.md)
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityLabel(
                "Inspect context \(entry.treeHash.prefix(12)), "
                    + (entry.contentBytesKnown ? "\(entry.files.count) files" : "content unknown"))
            if expandedContext == entry.treeHash {
                VStack(alignment: .leading, spacing: Tokens.Spacing.xs) {
                    ForEach(Array(entry.files.prefix(50).enumerated()), id: \.offset) { _, file in
                        HStack {
                            Text(file.path).lineLimit(1).truncationMode(.middle).help(file.path)
                            Spacer()
                            Text(bytes(file.size)).monospacedDigit().fixedSize()
                        }
                        .font(Tokens.Typography.log)
                        .foregroundStyle(Tokens.Palette.secondary)
                    }
                    if entry.files.count > 50 {
                        Text("Showing the first 50 of \(entry.files.count) files.")
                            .font(Tokens.Typography.metadata)
                    }
                    Text("Tree hash: \(entry.treeHash)")
                        .font(Tokens.Typography.log)
                        .textSelection(.enabled)
                }
                .padding(.leading, Tokens.Spacing.xl)
                .padding(.bottom, Tokens.Spacing.md)
            }
        }
    }

    private func packageInventory(_ snapshot: CacheSnapshot) -> some View {
        Group {
            if let package = snapshot.package {
                PanelCard {
                    ResponsiveRow {
                        Label {
                            Text("Package cache retention")
                        } icon: {
                            WorkspaceIcon(name: "cache-pin", size: 16, fallback: "pin")
                                .foregroundStyle(Tokens.Palette.accentText)
                        }
                        .font(Tokens.Typography.section)
                    } trailing: {
                        Button {
                            showCleanup = true
                            Task { await cache.reviewCleanup() }
                        } label: {
                            Label {
                                Text("Review cleanup…")
                            } icon: {
                                WorkspaceIcon(name: "cache-clean", size: 16, fallback: "trash")
                            }
                        }
                        .disabled(cache.isMutating)
                    }
                    Toggle(
                        "Keep package cache",
                        isOn: Binding(
                            get: { cache.snapshot?.package?.keepEnabled ?? false },
                            set: { enabled in Task { await cache.setKeepEnabled(enabled) } })
                    )
                    .toggleStyle(.switch)
                    .disabled(cache.isMutating)
                    Text(
                        package.keepEnabled
                            ? "All current and future package chunks are kept locally. Automatic eviction is paused while this is enabled."
                            : "Unused package chunks are evicted in order of last use when the configured cap is exceeded."
                    )
                    .font(Tokens.Typography.body)
                    .foregroundStyle(Tokens.Palette.secondary)
                    if let warning = package.retentionWarning {
                        Label(warning, systemImage: "exclamationmark.triangle")
                            .font(Tokens.Typography.metadata)
                            .foregroundStyle(Tokens.Palette.warning)
                    }
                    if package.overCap {
                        Label(
                            package.keepEnabled
                                ? "Kept package data exceeds the configured cap. Disable Keep to resume automatic eviction."
                                : "Package data is above the cap. Active data remains protected while eviction catches up.",
                            systemImage: "exclamationmark.triangle"
                        )
                        .font(Tokens.Typography.metadata)
                        .foregroundStyle(Tokens.Palette.warning)
                    }
                    Divider()
                    Text("\(package.activeMounts.count) active cache mounts")
                        .font(Tokens.Typography.section)
                    if package.activeMounts.isEmpty {
                        Text("No active cache mounts are reported by the agent.")
                            .font(Tokens.Typography.body)
                            .foregroundStyle(Tokens.Palette.secondary)
                    } else {
                        ForEach(package.activeMounts, id: \.id) { mount in
                            HStack(spacing: Tokens.Spacing.sm) {
                                Image(systemName: "lock.fill").foregroundStyle(Tokens.Palette.accent)
                                Text(mount.src)
                                    .font(Tokens.Typography.log)
                                    .lineLimit(1).truncationMode(.middle)
                                    .textSelection(.enabled)
                                    .help(mount.src)
                                Spacer()
                                WorkspaceStatusBadge(title: "In use", color: Tokens.Palette.success, compact: true)
                            }
                            .padding(.vertical, Tokens.Spacing.xs)
                        }
                    }
                    if let result = cache.lastCleanup {
                        Label(
                            "Removed \(result.chunksRemoved) chunks · \(bytes(result.bytesReclaimed)) of stored data",
                            systemImage: "checkmark.circle"
                        )
                        .font(Tokens.Typography.metadata)
                        .foregroundStyle(Tokens.Palette.success)
                    }
                    ResponsiveRow {
                        Text("The agent's configured cap is \(bytes(package.capBytes)).")
                            .font(Tokens.Typography.metadata)
                            .foregroundStyle(Tokens.Palette.tertiary)
                    } trailing: {
                        Button("Reveal cache folder") { reveal(package.cacheRoot) }
                            .controlSize(.small)
                    }
                }
            }
        }
    }

    private func bytes(_ value: UInt64) -> String { ByteFormat.string(value) }
    private func reveal(_ path: String) {
        NSWorkspace.shared.selectFile(nil, inFileViewerRootedAtPath: path)
    }
}

/// A scrolling review with a stable action row, even in a short attached sheet.
struct CacheCleanupSheet: View {
    let cache: CacheStore
    var onDismiss: () -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            Text("Review package cache cleanup")
                .font(Tokens.Typography.pageTitle)
                .padding(Tokens.Spacing.xl)
            Divider()
            ScrollView {
                VStack(alignment: .leading, spacing: Tokens.Spacing.lg) {
                    if cache.isMutating {
                        ProgressView("Checking retained chunks…")
                    } else if let review = cache.cleanupReview {
                        if let reason = review.blockedReason {
                            Label(reason, systemImage: "lock.fill")
                                .foregroundStyle(Tokens.Palette.warning)
                        } else {
                            Text(
                                "Remove \(review.chunkCount) unused chunks containing \(bytes(review.storedBytes)) of stored data?"
                            )
                            Text(
                                "Packages will be downloaded again when needed. The agent checks for active mounts and retained data again before removing the reviewed chunks. Newer chunks are excluded."
                            )
                            .foregroundStyle(Tokens.Palette.secondary)
                            Text("The actual physical space freed can differ on APFS.")
                                .font(Tokens.Typography.metadata)
                                .foregroundStyle(Tokens.Palette.tertiary)
                        }
                        Text("\(review.protectedChunkCount) chunks protected")
                            .font(Tokens.Typography.metadata)
                            .foregroundStyle(Tokens.Palette.secondary)
                    } else {
                        Text(cache.error ?? "No cleanup review is available.")
                            .foregroundStyle(Tokens.Palette.secondary)
                    }
                }
                .font(Tokens.Typography.body)
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(Tokens.Spacing.xl)
            }
            Divider()
            HStack {
                Spacer()
                Button("Cancel") { onDismiss() }
                    .keyboardShortcut(.cancelAction)
                if let review = cache.cleanupReview, review.blockedReason == nil, review.chunkCount > 0 {
                    Button("Remove reviewed chunks", role: .destructive) {
                        Task {
                            await cache.cleanReviewedCache()
                            onDismiss()
                        }
                    }
                    .disabled(cache.isMutating)
                }
            }
            .padding(Tokens.Spacing.lg)
        }
        .frame(minWidth: 360, idealWidth: 520, maxWidth: 640, minHeight: 280, idealHeight: 360, maxHeight: 540)
        .background(Tokens.Palette.surface)
    }

    private func bytes(_ value: UInt64) -> String { ByteFormat.string(value) }
}

/// One or two equally sized cards. Width comes from the parent proposal;
/// layout never feeds its own measured content back into view state.
struct CacheSummaryLayout: Layout {
    private let spacing: CGFloat = Tokens.Spacing.lg

    private func columnCount(width: CGFloat, count: Int) -> Int {
        min(count, width >= 576 ? 2 : 1)
    }

    func sizeThatFits(proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) -> CGSize {
        guard !subviews.isEmpty else { return .zero }
        let width = proposal.width ?? 576
        let columns = columnCount(width: width, count: subviews.count)
        let columnWidth = max(0, (width - CGFloat(columns - 1) * spacing) / CGFloat(columns))
        let heights = subviews.map { $0.sizeThatFits(ProposedViewSize(width: columnWidth, height: nil)).height }
        var height: CGFloat = 0
        for index in stride(from: 0, to: heights.count, by: columns) {
            height += heights[index..<min(index + columns, heights.count)].max() ?? 0
            if index > 0 { height += spacing }
        }
        return CGSize(width: width, height: height)
    }

    func placeSubviews(in bounds: CGRect, proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) {
        guard !subviews.isEmpty else { return }
        let columns = columnCount(width: bounds.width, count: subviews.count)
        let width = max(0, (bounds.width - CGFloat(columns - 1) * spacing) / CGFloat(columns))
        var y = bounds.minY
        for index in stride(from: 0, to: subviews.count, by: columns) {
            let row = index..<min(index + columns, subviews.count)
            let height =
                row.map { subviews[$0].sizeThatFits(ProposedViewSize(width: width, height: nil)).height }.max() ?? 0
            for item in row {
                subviews[item].place(
                    at: CGPoint(x: bounds.minX + CGFloat(item - index) * (width + spacing), y: y),
                    anchor: .topLeading, proposal: ProposedViewSize(width: width, height: height))
            }
            y += height + spacing
        }
    }
}
