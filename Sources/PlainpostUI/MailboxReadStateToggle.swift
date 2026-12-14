import SwiftUI

struct MailboxReadStateTogglePresentation: Equatable, Sendable {
    let showsUnreadDotAtRest: Bool
    let hoverSystemImage: String
    let accessibilityLabel: String
    let action: InboxMailAction

    static func resolve(isUnread: Bool) -> Self {
        if isUnread {
            Self(
                showsUnreadDotAtRest: true,
                hoverSystemImage: "eye",
                accessibilityLabel: "Mark as Read",
                action: .markRead
            )
        } else {
            Self(
                showsUnreadDotAtRest: false,
                hoverSystemImage: "eye.slash",
                accessibilityLabel: "Mark as Unread",
                action: .markUnread
            )
        }
    }
}

enum MailboxReadStateToggleLayout {
    static let hitTargetSize: CGFloat = 26
    static let actionPreviewSize: CGFloat = 20
    static let indicatorFootprint = MailboxListMetrics.unreadDotWidth
}

/// Bounds of the row's unread-indicator placeholder; the read-state toggle is
/// centred on it from an overlay so it stays outside the row's main button.
struct MailboxReadStateIndicatorAnchorKey: PreferenceKey {
    static let defaultValue: Anchor<CGRect>? = nil

    static func reduce(value: inout Anchor<CGRect>?, nextValue: () -> Anchor<CGRect>?) {
        value = value ?? nextValue()
    }
}

struct MailboxReadStateToggle: View {
    let presentation: MailboxReadStateTogglePresentation
    let unreadColor: Color
    let isRowHovered: Bool
    let forceDirectHover: Bool
    let isDisabled: Bool
    let action: () -> Void

    @State private var isHovering = false
    @FocusState private var isFocused: Bool

    private var showsActionPreview: Bool {
        forceDirectHover || isHovering || isFocused
    }

    var body: some View {
        Button(action: action) {
            ZStack {
                if showsActionPreview {
                    ZStack {
                        Circle()
                            .fill(unreadColor.opacity(0.10))
                        Circle()
                            .stroke(unreadColor.opacity(0.92), lineWidth: 1)
                        Image(systemName: presentation.hoverSystemImage)
                            .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xxs, weight: .semibold))
                            .foregroundStyle(unreadColor)
                    }
                    .frame(
                        width: MailboxReadStateToggleLayout.actionPreviewSize,
                        height: MailboxReadStateToggleLayout.actionPreviewSize
                    )
                } else if presentation.showsUnreadDotAtRest {
                    Circle()
                        .fill(unreadColor)
                        .frame(
                            width: MailboxReadStateToggleLayout.indicatorFootprint,
                            height: MailboxReadStateToggleLayout.indicatorFootprint
                        )
                } else if isRowHovered {
                    Circle()
                        .stroke(PlainpostTokens.Palette.tertiaryText.opacity(0.72), lineWidth: 1)
                        .frame(
                            width: MailboxReadStateToggleLayout.indicatorFootprint,
                            height: MailboxReadStateToggleLayout.indicatorFootprint
                        )
                }
            }
            .frame(
                width: MailboxReadStateToggleLayout.hitTargetSize,
                height: MailboxReadStateToggleLayout.hitTargetSize
            )
            .contentShape(Circle())
        }
        .buttonStyle(.plain)
        .focusable()
        .focused($isFocused)
        .onHover { isHovering = $0 }
        .help(presentation.accessibilityLabel)
        .accessibilityLabel(Text(presentation.accessibilityLabel))
        .disabled(isDisabled)
        .opacity(isDisabled ? 0.55 : 1)
    }
}
