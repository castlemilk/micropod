import MicropodCore
import SwiftUI

/// Settings for a rig monitor build (`AppRole.rigMonitor`): appearance and
/// the menu-bar count. It manages nothing on the Mac, so it has no update,
/// CLI link, agent, runtime or autostart controls: the machine's autostart,
/// watchdog mode, host reach and trust policy are `micropod` CLI settings.
struct RigMonitorSettings: View {
    @Bindable var store: AppStore
    @AppStorage(UserDefaultsKeys.showMenuBarCount) private var showMenuBarCount = true
    @AppStorage(RigMonitor.sampleStatsKey) private var sampleStats = true
    @AppStorage(RigMonitor.readCacheHistoryKey) private var readCacheHistory = true

    var body: some View {
        VStack(spacing: 0) {
            WorkspacePageHeader(
                title: "Settings", subtitle: "A rig monitor: it watches the hvf machine and changes nothing by itself",
                icon: "settings", fallback: "gearshape"
            )
            .padding(Tokens.Spacing.contentInset)
            .frame(maxWidth: 860)
            .frame(maxWidth: .infinity, alignment: .top)
            Form {
                Section("Appearance") {
                    Picker("Theme", selection: $store.appearance) {
                        ForEach(AppStore.Appearance.allCases) { appearance in
                            Text(appearance.title).tag(appearance)
                        }
                    }
                    .pickerStyle(.segmented)
                    Toggle("Show the running container count in the menu bar", isOn: $showMenuBarCount)
                        .toggleStyle(.checkbox)
                }
                Section("Containers") {
                    Toggle("Sample each container's CPU and memory", isOn: $sampleStats)
                        .toggleStyle(.checkbox)
                    Text(
                        "Every 15 s while the panel or the Rig tab is open: one engine request per container running for 10 s or more. Unlike the other reads the engine counts it, and a container that exits during it adds an error to the engine's recent issues."
                    )
                    .font(Tokens.Typography.micro).foregroundStyle(Tokens.Palette.secondary).fixedSize(
                        horizontal: false, vertical: true)
                }
                Section("Caches") {
                    Toggle("Read each job's cache record from the local Cuttlefish agent", isOn: $readCacheHistory)
                        .toggleStyle(.checkbox)
                    Text(
                        "Every minute while the Rig tab or the panel is open: the records after the last one read from 127.0.0.1:5555/cache/history (the newest 640 on the first read), kept in memory for 24 hours. They say which stores each job found, attached or skipped. Off, cache health shows the stores alone."
                    )
                    .font(Tokens.Typography.micro).foregroundStyle(Tokens.Palette.secondary).fixedSize(
                        horizontal: false, vertical: true)
                }
                Section("Machine") {
                    LabeledContent("State", value: store.hvfMachine.headline)
                    LabeledContent("Autostart", value: store.hvfMachine.autostartSummary ?? "unknown")
                    Text(
                        "The engine's CPU cores, memory, disks and cache budget are sized in the Rig tab (Engine resources). Autostart, the watchdog mode, host reach and the cache trust policy are set with the `micropod` CLI, not here."
                    )
                    .font(Tokens.Typography.micro).foregroundStyle(Tokens.Palette.secondary)
                }
                Section("What this build does") {
                    Text(
                        """
                        Reads the machine through the API socket (~/.micropod/api.sock), the engine socket \
                        (~/.micropod/hvf/run/docker.sock) and the machine's state file: every 5 s while the \
                        panel or the Rig tab is open (caches and metrics every 15 s, the machine's size every \
                        30 s, disk usage every 2 minutes), every 30 s otherwise, backing off up to 2 minutes \
                        when a read fails. While \
                        shown it also reads the local Cuttlefish agent's cache records once a minute. It does \
                        not update itself, link the CLI, start agents, write under ~/.micropod, or start at \
                        login. It changes the rig only when you confirm a machine start, stop or restart, a \
                        cache scope prune, or a change of the engine's resources (saved and applied by the API).
                        """
                    )
                    .font(Tokens.Typography.micro).foregroundStyle(Tokens.Palette.secondary).fixedSize(
                        horizontal: false, vertical: true)
                    LabeledContent("Version") {
                        Text(
                            "\(Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String ?? "dev") · \(Bundle.main.object(forInfoDictionaryKey: "MicropodSourceRevision") as? String ?? "unknown revision")"
                        )
                        .textSelection(.enabled)
                    }
                }
            }
            .formStyle(.grouped)
            .frame(maxWidth: 860)
            .frame(maxWidth: .infinity)
        }
        .background(Tokens.Palette.canvas)
    }
}
