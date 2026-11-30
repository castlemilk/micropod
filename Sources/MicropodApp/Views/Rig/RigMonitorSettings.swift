import MicropodCore
import SwiftUI

/// Settings for a rig monitor build (`AppRole.rigMonitor`): appearance and
/// the menu-bar count. It manages nothing on the Mac, so it has no update,
/// CLI link, agent, runtime or autostart controls: the machine's autostart,
/// watchdog mode, host reach and trust policy are `micropod` CLI settings.
struct RigMonitorSettings: View {
    @Bindable var store: AppStore
    @AppStorage(UserDefaultsKeys.showMenuBarCount) private var showMenuBarCount = true

    var body: some View {
        VStack(spacing: 0) {
            WorkspacePageHeader(
                title: "Settings", subtitle: "A rig monitor: it watches the hvf machine and changes nothing by itself",
                icon: "settings", fallback: "gearshape"
            ) { EmptyView() }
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
                Section("Machine") {
                    LabeledContent("State", value: store.hvfMachine.headline)
                    LabeledContent("Autostart", value: store.hvfMachine.autostartSummary ?? "unknown")
                    Text(
                        "Autostart, the watchdog mode, host reach and the cache trust policy are set with the `micropod` CLI, not here."
                    )
                    .font(.caption2).foregroundStyle(.secondary)
                }
                Section("What this build does") {
                    Text(
                        """
                        Reads the machine through the API socket (~/.micropod/api.sock), the engine socket \
                        (~/.micropod/hvf/run/docker.sock) and the machine's state file: every 5 s while the panel \
                        or the Rig tab is open, every 30 s otherwise, backing off up to 2 minutes when a read fails. \
                        It does not update itself, link the CLI, start agents, write under ~/.micropod, or start at \
                        login. It changes the rig only when you confirm a machine start, stop or restart, or a cache \
                        scope prune.
                        """
                    )
                    .font(.caption).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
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
