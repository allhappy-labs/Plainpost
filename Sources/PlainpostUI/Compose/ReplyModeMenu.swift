import SwiftUI

/// A reply's ↩ ▾ on both apps (the iPhone's card and the page it expands to, the Mac's inline
/// reply): the mode it answers in, the modes offered, and the switch. Made by
/// `ComposeCoordinator.replyModeControls(offersReplyAll:)`.
struct ReplyModeControls {
    let mode: ComposeCoordinator.ReplyMode
    let modes: [ComposeCoordinator.ReplyMode]
    /// `ComposeCoordinator.switchesReplyMode`: off while compose works or its send is scheduled.
    var isEnabled = true
    let switchMode: (ComposeCoordinator.ReplyMode) -> Void
}

/// ↩ ▾: Reply, Reply All or Forward, switched in place, keeping what's written. The mode it's
/// in shows and isn't offered. Only its size differs between the apps.
struct ReplyModeMenu: View {
    let controls: ReplyModeControls

    var body: some View {
        Menu {
            ForEach(controls.modes, id: \.self) { mode in
                Button(mode.title, systemImage: mode.systemImage) { controls.switchMode(mode) }
                    .disabled(!ComposeCoordinator.ReplyMode.isChoosable(mode, current: controls.mode))
                    .accessibilityIdentifier("compose.card.mode.\(mode)")
            }
        } label: {
            HStack(spacing: Metrics.spacing) {
                Image(systemName: controls.mode.systemImage)
                    .font(PlainpostTokens.Typography.glyph(Metrics.iconSize))
                Image(systemName: "chevron.down")
                    .font(PlainpostTokens.Typography.glyph(Metrics.chevronSize, weight: .semibold))
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
            }
            .foregroundStyle(PlainpostTokens.Palette.primaryText)
            .frame(height: Metrics.height)
            .padding(.trailing, Metrics.trailingPadding)
            .contentShape(Rectangle())
        }
        #if os(macOS)
        .menuStyle(.button)
        .buttonStyle(.plain)
        .menuIndicator(.hidden)
        .fixedSize()
        #else
        .buttonStyle(.plain)
        #endif
        .disabled(!controls.isEnabled)
        #if os(macOS)
        .help("Reply, Reply All or Forward")
        #endif
        .accessibilityLabel(controls.mode.title)
        .accessibilityIdentifier("compose.card.mode")
    }

    private enum Metrics {
        #if os(macOS)
        static let spacing: CGFloat = 3
        static let iconSize: CGFloat = 13
        static let chevronSize: CGFloat = 8
        static let height: CGFloat = 26
        static let trailingPadding: CGFloat = 0
        #else
        static let spacing: CGFloat = 4
        static let iconSize: CGFloat = 19
        static let chevronSize: CGFloat = 12
        static let height: CGFloat = 44
        static let trailingPadding: CGFloat = 6
        #endif
    }
}
