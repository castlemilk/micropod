import MicropodCore
import MicropodRuntime
import SwiftUI

/// Settings › Caches: the cache disk's pressure, usage per scope against the
/// budget and each unit's cap, what the janitor last did, and the knobs of
/// the eviction policy (`micropod cache policy`), with "Trim now". A change
/// applies to the running engine within seconds, without a restart.
struct CacheEvictionSettingsSection: View {
    let cache: HVFCacheModel

    @State private var form = HVFCacheEvictionForm()
    @State private var loadedFrom: Micropod_V1_CachePolicy?
    @State private var formError: String?
    @State private var confirmTrim = false

    private static let shownScopes = 6

    var body: some View {
        Group {
            pressureRows
            usageRows
            janitorRow
            controls
        }
        .task { await cache.refresh() }
        .onAppear { load(cache.effectivePolicy) }
        .onChange(of: cache.effectivePolicy) { _, policy in
            // Never over what the user is typing.
            if form == HVFCacheEvictionForm(policy: loadedFrom) { load(policy) }
        }
        .confirmationDialog("Trim the caches now?", isPresented: $confirmTrim, titleVisibility: .visible) {
            Button("Trim now", role: .destructive) { Task { await cache.trimNow() } }
            Button("Cancel", role: .cancel) {}
        } message: {
            Text(
                "One janitor pass to the policy's targets: units over their cap first, then the least recently "
                    + "used idle units. In-use Go build caches lose only entries unused for the live-trim idle age.")
        }
    }

    private func load(_ policy: Micropod_V1_CachePolicy?) {
        loadedFrom = policy
        form = HVFCacheEvictionForm(policy: policy)
    }

    // MARK: State

    @ViewBuilder private var pressureRows: some View {
        if let p = cache.pressure {
            HStack(spacing: Tokens.Spacing.sm) {
                Text("Cache disk").font(Tokens.Typography.metadata)
                Spacer()
                WorkspaceStatusBadge(title: Self.stateTitle(p), color: Self.stateColor(p.state))
                    .accessibilityIdentifier("caches.pressure")
            }
            Text(
                "\(ByteFormat.string(p.freeBytes)) free of \(ByteFormat.string(p.totalBytes)) · critical under "
                    + "\(ByteFormat.string(p.criticalFreeBytes)), warn under \(ByteFormat.string(p.warnFreeBytes)) · "
                    + "\(ByteFormat.string(p.reclaimableBytes)) reclaimable now, \(ByteFormat.string(p.pinnedBytes)) "
                    + "pinned"
            )
            .font(Tokens.Typography.micro)
            .foregroundStyle(Tokens.Palette.secondary)
            if !p.reason.isEmpty {
                Text(p.reason)
                    .font(Tokens.Typography.micro)
                    .foregroundStyle(p.state == "ok" ? Tokens.Palette.secondary : Self.stateColor(p.state))
            }
        } else if let error = cache.error {
            Text(error).font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.secondary)
        } else {
            Text("Loading…").font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.secondary)
        }
    }

    @ViewBuilder private var usageRows: some View {
        if cache.isAvailable {
            let ceiling = cache.effectivePolicy.flatMap { $0.hasMaxBytes && $0.maxBytes > 0 ? $0.maxBytes : nil }
            HStack(spacing: Tokens.Spacing.sm) {
                Text("Stores").font(Tokens.Typography.metadata)
                Spacer()
                Text(
                    ByteFormat.string(cache.totalBytes)
                        + (ceiling.map { " of \(ByteFormat.string($0)) ceiling" } ?? " (no ceiling)")
                )
                .font(Tokens.Typography.metadata)
                .foregroundStyle(Tokens.Palette.secondary)
            }
            if let ceiling, ceiling > 0 {
                ProgressView(value: min(1, Double(cache.totalBytes) / Double(ceiling)))
                    .tint(cache.totalBytes > ceiling ? Tokens.Palette.warning : Tokens.Palette.accent)
            }
            ForEach(Array(cache.scopeUsage.prefix(Self.shownScopes))) { row in
                HStack(spacing: Tokens.Spacing.sm) {
                    Text(row.scope).font(Tokens.Typography.log).lineLimit(1)
                    if row.overCap {
                        Text("over cap")
                            .font(Tokens.Typography.micro)
                            .foregroundStyle(Tokens.Palette.warning)
                            .help("A unit of this scope holds more than its cap; the janitor takes it back.")
                    }
                    Spacer()
                    Text(ByteFormat.string(row.bytes))
                        .font(Tokens.Typography.metadata)
                        .monospacedDigit()
                        .foregroundStyle(Tokens.Palette.secondary)
                }
            }
        }
    }

    @ViewBuilder private var janitorRow: some View {
        if let j = cache.janitor {
            HStack(alignment: .top, spacing: Tokens.Spacing.sm) {
                Text("Janitor").font(Tokens.Typography.metadata)
                Spacer()
                Text(Self.janitorText(j, now: Date()))
                    .font(Tokens.Typography.metadata)
                    .foregroundStyle(Tokens.Palette.secondary)
                    .multilineTextAlignment(.trailing)
            }
        }
    }

    // MARK: Controls

    @ViewBuilder private var controls: some View {
        LabeledContent("Ceiling") {
            TextField("none", text: $form.ceiling).textFieldStyle(.roundedBorder).frame(maxWidth: 120)
        }
        .help("The stores' total; a pass over it trims them to 90% of it (`--max-bytes`).")
        LabeledContent("Minimum free") {
            TextField("5% of the disk", text: $form.minFree).textFieldStyle(.roundedBorder).frame(maxWidth: 120)
        }
        .help("Below this much free space the janitor starts on its own (`--min-free-bytes`).")
        LabeledContent("Unit cap") {
            TextField("50%", text: $form.unitCap).textFieldStyle(.roundedBorder).frame(maxWidth: 120)
        }
        .help("The most one unit may hold: a share of the budget (50%), a size (20g) or off (`--unit-cap`).")
        Toggle("Trim in-use Go build caches (experimental)", isOn: $form.liveTrim)
            .toggleStyle(.checkbox)
            .help(
                "Entries nobody used within the idle age go even while a container holds the cache (`--live-trim`). "
                    + "Experimental, and only for a cache writers hold bound to the store: never one held through "
                    + "copy-on-write views, as every one is on a rig with the sealed Go store.")
        Stepper(value: $form.liveTrimIdleHours, in: HVFCacheEvictionForm.idleHoursRange) {
            Text("Live-trim idle age: \(form.liveTrimIdleHours) h").font(Tokens.Typography.metadata)
        }
        .disabled(!form.liveTrim)
        Stepper(value: $form.maxAgeDays, in: 0...365) {
            Text(form.maxAgeDays == 0 ? "Max age: none" : "Max age: \(form.maxAgeDays) d")
                .font(Tokens.Typography.metadata)
        }
        .help("Units unused for longer are evicted whole (`--max-age-days`).")
        LabeledContent("Protected scopes") {
            TextField("none", text: $form.protectedScopes).textFieldStyle(.roundedBorder).frame(maxWidth: 220)
        }
        .help("Scopes (or name* prefixes) no pass evicts or trims (`--protect-scopes`).")
        HStack(spacing: Tokens.Spacing.sm) {
            Button(cache.isUpdatingPolicy ? "Applying…" : "Apply") { apply() }
                .buttonStyle(.borderedProminent)
                .tint(Tokens.Palette.action)
                .disabled(cache.isUpdatingPolicy || form == HVFCacheEvictionForm(policy: loadedFrom))
                .accessibilityIdentifier("caches.apply")
            Button("Revert") { load(loadedFrom) }
                .buttonStyle(.bordered)
                .disabled(form == HVFCacheEvictionForm(policy: loadedFrom))
            Spacer()
            Button(cache.isPruning ? "Trimming…" : "Trim now") { confirmTrim = true }
                .buttonStyle(.bordered)
                .disabled(
                    cache.isPruning
                        || HVFCacheModel.trimNowRequest(pressure: cache.pressure, policy: cache.effectivePolicy) == nil
                )
                .accessibilityIdentifier("caches.trimNow")
        }
        .controlSize(.small)
        if let message = formError ?? cache.policyError ?? cache.pruneError {
            Text(message).font(Tokens.Typography.micro).foregroundStyle(Tokens.Palette.danger)
        }
        if let result = cache.lastPruneResult {
            Text(Self.pruneText(result))
                .font(Tokens.Typography.micro)
                .foregroundStyle(Tokens.Palette.secondary)
        }
    }

    private func apply() {
        do {
            let request = try form.request(over: loadedFrom)
            formError = nil
            Task {
                await cache.updatePolicy(request)
                if cache.policyError == nil { load(cache.effectivePolicy) }
            }
        } catch let invalid as HVFCacheEvictionForm.Invalid {
            formError = invalid.message
        } catch {
            formError = error.localizedDescription
        }
    }

    // MARK: Text

    static func stateTitle(_ p: Micropod_V1_CachePressure) -> String {
        let state = p.state.isEmpty ? "unknown" : p.state.capitalized
        return p.stuck ? "\(state), stuck" : state
    }

    static func stateColor(_ state: String) -> Color {
        switch state {
        case "ok": Tokens.Palette.success
        case "warn": Tokens.Palette.warning
        case "critical": Tokens.Palette.danger
        default: Tokens.Palette.tertiary
        }
    }

    static func janitorText(_ j: Micropod_V1_CacheJanitor, now: Date) -> String {
        var parts = ["every \(HVFMachineCacheEvictionText.duration(Int(j.intervalSeconds)))"]
        if j.running {
            parts.append("a pass runs now")
        } else if j.hasLast {
            let last = j.last
            let ago = RelativeDateTimeFormatter().localizedString(
                for: Date(timeIntervalSince1970: TimeInterval(last.unix)), relativeTo: now)
            var text = "last \(last.trigger) pass \(ago) freed \(ByteFormat.string(last.freedBytes))"
            if last.liveTrimmedBytes > 0 { text += " (\(ByteFormat.string(last.liveTrimmedBytes)) live)" }
            if last.shortBytes > 0 { text += ", \(ByteFormat.string(last.shortBytes)) short" }
            parts.append(text)
        }
        if j.hasNextRunUnix {
            let next = RelativeDateTimeFormatter().localizedString(
                for: Date(timeIntervalSince1970: TimeInterval(j.nextRunUnix)), relativeTo: now)
            parts.append("next \(next)")
        }
        return parts.joined(separator: " · ")
    }

    static func pruneText(_ r: Micropod_V1_PruneCachesResponse) -> String {
        var text = "Last trim freed \(ByteFormat.string(r.freedBytes))"
        if r.hasLiveTrimmedBytes, r.liveTrimmedBytes > 0 {
            text += " (\(ByteFormat.string(r.liveTrimmedBytes)) live from caches in use)"
        }
        if r.hasShortBytes, r.shortBytes > 0 {
            text += "; \(ByteFormat.string(r.shortBytes)) short"
            if r.hasStoppedBy { text += " (stopped by its \(r.stoppedBy))" }
        }
        return text
    }
}
