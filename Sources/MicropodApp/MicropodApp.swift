import AppKit
import MicropodCore
import SwiftUI

@main
struct MicropodApp: App {
    @NSApplicationDelegateAdaptor(MicropodApplicationDelegate.self) private var appDelegate
    @State private var store: AppStore
    @Environment(\.openWindow) private var openWindow

    init() {
        // One Micropod app per user, whatever the bundle: a second launch
        // shows the running one and exits here, before any scene or
        // menu-bar item exists.
        AppInstance.enforceSingleInstance()
        // A rig monitor build (AppRole) writes nothing outside its own
        // preferences: none of the desktop's launch work below runs.
        let desktop = AppRole.current.managesDesktop
        // First, before the store or anything else can write under
        // ~/.micropod: that would make a fresh install look like an
        // existing one.
        if desktop { InstallOrigin.resolve() }
        _store = State(initialValue: AppStore())
        // Before any desktop command can start, retain a fence left by an
        // interrupted installer. Other processes keep serving their jobs.
        if desktop { DesktopActivity.shared.enable(closed: UpdateContinuityStore.standard.requiresRecovery) }
        if let url = Bundle.micropodResources.url(
            forResource: "app-tile", withExtension: "svg", subdirectory: "uplift"),
            let image = NSImage(contentsOf: url)
        {
            NSApplication.shared.applicationIconImage = image
        }
        guard desktop else { return }
        // Control socket for the API server / MCP to reach app-process
        // features (Sparkle update checks today).
        AppControlServer.shared.start()
        // ~/.local/bin/micropod + micropod-mcp → this bundle, so the CLI and
        // MCP server update with the app.
        CLIToolLinks.refresh()
        // Hot service paths (exec, stats, logs, lifecycle) swap to direct
        // apiserver XPC when the handshake succeeds — CLI fallback otherwise.
        Task { await AppDependencies.shared.useNativeBackend() }
    }

    var body: some Scene {
        MainWindowScene {
            MainPanelView(store: store)
                .frame(minWidth: 720, minHeight: 460)
                .background(MainWindowFrameRestorer())
                .background(
                    MainWindowVisibilityObserver { id, visible in
                        store.setMainWindowVisible(visible, windowID: id)
                    }
                )
                .preferredColorScheme(store.appearance.colorScheme)
        }
        .defaultSize(width: 1280, height: 820)
        // A rig monitor starts in the menu bar; the window opens from it.
        .defaultLaunchBehavior(AppRole.current.isRigMonitor ? .suppressed : .automatic)
        .windowStyle(.titleBar)
        .commands {
            CommandGroup(replacing: .newItem) {}
            CommandGroup(after: .newItem) {
                Button("Command Palette…") {
                    store.showCommandPalette = true
                }
                .keyboardShortcut("k", modifiers: .command)
            }
            CommandGroup(after: .appInfo) {
                Button("Open Main Window") {
                    showMainWindow()
                }
                .keyboardShortcut("o", modifiers: [.command, .shift])
                if AppRole.current.managesDesktop {
                    Button("Check for Updates…") {
                        UpdateController.shared.checkForUpdates()
                    }
                    .disabled(!UpdateController.shared.canCheckForUpdates)
                }
            }
            CommandMenu("View") {
                ForEach(AppStore.ActiveTab.allCases) { tab in
                    Button(tab.title) {
                        store.activeTab = tab
                    }
                    // Tabs without a shortcut (storage) get none — the old
                    // ?? "s" fallback gave Storage a stray ⌃⌘S binding.
                    .keyboardShortcut(
                        shortcut(for: tab).map { KeyboardShortcut($0, modifiers: [.command, .control]) })
                }
                Divider()
                Button("Refresh") {
                    Task { await store.refreshAll() }
                }
                .keyboardShortcut("r", modifiers: [.command, .shift])
            }
            if AppRole.current.managesDesktop {
                containerMenu
            }
        }

        MenuBarExtra {
            // Width is owned by MenuBarPanelView; don't pin a second,
            // conflicting width here.
            MenuBarPanelView(store: store)
        } label: {
            MenuBarLabel(store: store)
        }
        .menuBarExtraStyle(.window)

        Settings {
            SettingsView(store: store)
        }
    }

    /// Apple's runtime: a desktop's menu only.
    @CommandsBuilder private var containerMenu: some Commands {
        CommandMenu("Container") {
            Button("Start Runtime") {
                Task { await store.startRuntime() }
            }
            .disabled(store.isRuntimeRunning)
            Button("Stop Runtime") {
                showMainWindow()
                store.requestRuntimeStop()
            }
            .disabled(!store.isRuntimeRunning)
            Divider()
            Button("Prune Stopped Containers") {
                Task { await store.pruneContainers() }
            }
        }
    }

    private func showMainWindow() {
        MainWindowPresenter.shared.show { openWindow(id: MainWindowPresenter.sceneID) }
    }

    private func shortcut(for tab: AppStore.ActiveTab) -> KeyEquivalent? {
        switch tab {
        case .dashboard: "1"
        case .rig: nil
        case .containers: "2"
        case .images: "3"
        case .volumes: "4"
        case .networks: "5"
        case .registries: "6"
        case .build: "7"
        case .compose: "8"
        case .environments: "9"
        case .machines, .storage, .workloads, .cache, .recommendations: nil
        case .settings: "0"
        }
    }
}
