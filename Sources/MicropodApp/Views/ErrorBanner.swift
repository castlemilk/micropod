import SwiftUI

/// Non-modal inline error banner pinned to the top of the window. Replaces
/// the old modal alert: background poll failures no longer interrupt the UI,
/// and the banner stays visible (with copy + dismiss) without blocking input.
struct ErrorBanner: View {
    let message: String
    var onDismiss: () -> Void

    var body: some View {
        HStack(spacing: Tokens.Spacing.md) {
            Image(systemName: "exclamationmark.triangle.fill")
                .foregroundStyle(Tokens.Palette.warning)
                .font(.system(size: 14))
            Text(message)
                .font(Tokens.Typography.metadata)
                .foregroundStyle(Tokens.Palette.primary)
                .lineLimit(2)
                .textSelection(.enabled)
                .frame(maxWidth: .infinity, alignment: .leading)
            Button {
                NSPasteboard.general.clearContents()
                NSPasteboard.general.setString(message, forType: .string)
            } label: {
                IconLabel(title: "Copy", icon: "copy", fallback: "doc.on.doc")
            }
            .buttonStyle(.bordered)
            .controlSize(.small)
            Button {
                onDismiss()
            } label: {
                Image(systemName: "xmark")
                    .font(.system(size: 10, weight: .semibold))
                    .foregroundStyle(Tokens.Palette.secondary)
                    .frame(width: 24, height: 24)
                    .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .subtleHoverSurface(cornerRadius: Tokens.Radius.sm)
            .help("Dismiss")
            .accessibilityLabel("Dismiss error")
        }
        .padding(.horizontal, Tokens.Spacing.md)
        .padding(.vertical, Tokens.Spacing.sm)
        .background(Tokens.Palette.surface, in: RoundedRectangle(cornerRadius: Tokens.Radius.md, style: .continuous))
        .overlay {
            RoundedRectangle(cornerRadius: Tokens.Radius.md, style: .continuous)
                .strokeBorder(Tokens.Palette.warning.opacity(0.4), lineWidth: 1)
        }
    }
}
