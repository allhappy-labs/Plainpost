import SwiftUI

/// Something a special list's row can do (Change Time, Delete Draft, Send Now), once for both
/// apps: the Mac shows it under the pointer in the row's state slot, where the main list's
/// Done, Remind Me and Star sit, and in the row's menu; the iPhone puts it in the row's swipe
/// and menu. `MailRowList` lays every list's rows out with these.
struct MailRowAction: Identifiable {
    /// Its accessibility identifier, unique in the row.
    let id: String
    var title: String
    var systemImage: String
    var role: ButtonRole?
    var isEnabled = true
    /// On the Mac, a button under the pointer; off for an action only the menu offers.
    var showsOnHover = true
    /// On the iPhone, which swipe holds it (nil: only the menu).
    var swipeEdge: HorizontalEdge? = .trailing
    var swipeTint: Color?
    /// Behind the Mac's hover button: a marker a popover anchors to (Remind Me's).
    var anchor: AnyView?
    let perform: () -> Void

    init(
        id: String, title: String, systemImage: String, role: ButtonRole? = nil, isEnabled: Bool = true,
        showsOnHover: Bool = true, swipeEdge: HorizontalEdge? = .trailing, swipeTint: Color? = nil,
        anchor: AnyView? = nil, perform: @escaping () -> Void
    ) {
        self.id = id
        self.title = title
        self.systemImage = systemImage
        self.role = role
        self.isEnabled = isEnabled
        self.showsOnHover = showsOnHover
        self.swipeEdge = swipeEdge
        self.swipeTint = swipeTint
        self.anchor = anchor
        self.perform = perform
    }
}

/// A row's actions as its context menu lists them, on both apps.
struct MailRowActionMenu: View {
    let actions: [MailRowAction]

    var body: some View {
        ForEach(actions) { action in
            Button(action.title, systemImage: action.systemImage, role: action.role, action: action.perform)
                .disabled(!action.isEnabled)
                .accessibilityIdentifier(action.id)
        }
    }
}

#if os(macOS)
/// The Mac row's hover buttons, as the main list's (`MailboxRowHoverActionBar`): 13 pt glyphs on
/// a 24 pt pitch, tiled with no gaps, in place of the row's star and time.
struct MailRowActionBar: View {
    let actions: [MailRowAction]

    static func width(for count: Int) -> CGFloat {
        CGFloat(count) * MailboxListMetrics.quickActionButtonWidth
    }

    var body: some View {
        HStack(spacing: 0) {
            ForEach(actions) { action in
                Button(action: action.perform) {
                    Image(systemName: action.systemImage)
                        .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.s, weight: .medium))
                        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                        .frame(width: MailboxListMetrics.quickActionButtonWidth, height: MailboxListMetrics.quickActionButtonSize)
                        .contentShape(Rectangle())
                }
                .buttonStyle(.borderless)
                .background { action.anchor }
                .disabled(!action.isEnabled)
                .help(action.title)
                .accessibilityLabel(Text(action.title))
                .accessibilityIdentifier(action.id)
            }
        }
        .accessibilityElement(children: .contain)
    }
}
#endif
