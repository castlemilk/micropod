import SwiftUI

/// An empty tab: its icon from the app's set on a tile (`imageName`), or an
/// SF Symbol where there is none.
/// HIG: every empty surface teaches — an optional next action is prominent.
struct EmptyStateView: View {
    let title: String
    let description: String
    var imageName: String?
    var symbol: String = "square.dashed"
    var actionTitle: String?
    var action: (() -> Void)?
    var accent: Color = Tokens.Palette.accentText

    var body: some View {
        ViewThatFits(in: .vertical) {
            content(artworkSize: 72).fixedSize(horizontal: false, vertical: true)
            content(artworkSize: 48).fixedSize(horizontal: false, vertical: true)
            ScrollView { content(artworkSize: 48) }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        .accessibilityElement(children: .combine)
    }

    private func content(artworkSize: CGFloat) -> some View {
        VStack(spacing: Tokens.Spacing.md) {
            illustration(size: artworkSize)
            Text(title)
                .font(.title3.weight(.semibold))
                .multilineTextAlignment(.center)
            Text(description)
                .font(.callout)
                .foregroundStyle(.secondary)
                .multilineTextAlignment(.center)
                .frame(maxWidth: 340)
            if let actionTitle, let action {
                Button(actionTitle, action: action)
                    .buttonStyle(.pod)
                    .controlSize(.regular)
                    .padding(.top, Tokens.Spacing.xs)
            }
        }
        .padding(Tokens.Spacing.xl)
        .frame(maxWidth: .infinity)
    }

    @ViewBuilder
    private func illustration(size: CGFloat) -> some View {
        if let imageName {
            WorkspaceIconTile(
                name: imageName, size: size, iconSize: (size * 0.54).rounded(), fallback: symbol)
        } else {
            Image(systemName: symbol)
                .font(.system(size: 56, weight: .light))
                .foregroundStyle(accent.opacity(0.85))
                .accessibilityHidden(true)
        }
    }
}

/// What an empty tab or a setup step is about, and its icon in the set.
enum EmptyStateArtwork {
    static let containers = "container"
    static let images = "images"
    static let volumes = "storage"
    static let networks = "network"
    static let registries = "network"
    static let compose = "stack"
    static let environments = "workloads"
    static let onboardingRuntime = "microvm"
    static let onboardingKernel = "cpu"
    static let onboardingPull = "download"
    static let onboardingRun = "play"
    static let onboardingCLI = "terminal"
}
