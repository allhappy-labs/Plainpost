import SwiftUI

/// The buttons a Mac list row shows under the pointer.
enum MailboxRowHoverAction: String, CaseIterable {
    case done, snooze, star
}

enum MailboxRowHoverActions {
    /// On every account; Remind Me routes what pressing it does.
    static let all: [MailboxRowHoverAction] = [.done, .snooze, .star]

    /// The mailbox action a button performs; Remind Me opens its own popover instead.
    static func mailAction(for action: MailboxRowHoverAction, isStarred: Bool) -> InboxMailAction? {
        switch action {
        case .done: .archive
        case .snooze: nil
        case .star: isStarred ? .unflag : .flag
        }
    }
}

/// Done, Remind Me and Star in the state slot of a Mac row, in place of its star and time.
struct MailboxRowHoverActionBar: View {
    let actions: [MailboxRowHoverAction]
    let isStarred: Bool
    /// The row's message: its clock anchors the Remind Me popover.
    var rowID: String?
    var actionsDisabled = false
    /// Set when the label center closed and asked for focus to come back to this row.
    var focusRequest = false
    var consumeFocusRequest: () -> Void = {}
    var onFocusChange: (Bool) -> Void = { _ in }
    let perform: (MailboxRowHoverAction) -> Void
    @FocusState private var focused: MailboxRowHoverAction?
    @Environment(\.mailSnoozeActions) private var snoozeActions

    init(
        actions: [MailboxRowHoverAction],
        isStarred: Bool,
        rowID: String? = nil,
        actionsDisabled: Bool = false,
        focusRequest: Bool = false,
        consumeFocusRequest: @escaping () -> Void = {},
        onFocusChange: @escaping (Bool) -> Void = { _ in },
        perform: @escaping (MailboxRowHoverAction) -> Void
    ) {
        self.actions = actions
        self.isStarred = isStarred
        self.rowID = rowID
        self.actionsDisabled = actionsDisabled
        self.focusRequest = focusRequest
        self.consumeFocusRequest = consumeFocusRequest
        self.onFocusChange = onFocusChange
        self.perform = perform
    }

    /// Where focus lands when the label center hands it back: the first action.
    static func focusTarget(for actions: [MailboxRowHoverAction]) -> MailboxRowHoverAction? {
        actions.first
    }

    static func title(_ action: MailboxRowHoverAction, isStarred: Bool) -> String {
        switch action {
        case .done: "Done"
        case .snooze: "Remind Me"
        case .star: isStarred ? "Unstar" : "Star"
        }
    }

    /// One Star toggle that shows the state: a filled amber star on a starred row (the resting
    /// star it replaces), an outline one otherwise. Never an "unstar" glyph.
    static func systemImage(_ action: MailboxRowHoverAction, isStarred: Bool) -> String {
        switch action {
        case .done: "checkmark.circle"
        case .snooze: "clock"
        case .star: isStarred ? "star.fill" : "star"
        }
    }

    /// Whether the action's glyph wears the star's amber (the filled Star on a starred row);
    /// the others are secondary grey.
    static func usesStarColor(_ action: MailboxRowHoverAction, isStarred: Bool) -> Bool {
        action == .star && isStarred
    }

    var body: some View {
        // Tiled with no gaps: the three buttons are exactly the state slot they replace.
        HStack(spacing: 0) {
            ForEach(actions, id: \.self) { action in
                let title = Self.title(action, isStarred: isStarred)
                Button { perform(action) } label: {
                    Image(systemName: Self.systemImage(action, isStarred: isStarred))
                        .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.s, weight: .medium))
                        .foregroundStyle(Self.usesStarColor(action, isStarred: isStarred)
                            ? MailboxRowStyle.starColor : PlainpostTokens.Palette.secondaryText)
                        .frame(
                            width: MailboxListMetrics.quickActionButtonWidth,
                            height: MailboxListMetrics.quickActionButtonSize
                        )
                        .contentShape(Rectangle())
                }
                .buttonStyle(.borderless)
                #if os(macOS)
                .background {
                    if action == .snooze, let rowID, let anchors = snoozeActions?.anchors {
                        RemindMeAnchorMarker(anchor: .row(rowID), anchors: anchors)
                    }
                }
                #endif
                .disabled(actionsDisabled)
                .focused($focused, equals: action)
                .accessibilityLabel(Text(title))
                .accessibilityIdentifier("mailbox.row.hover.\(action.rawValue)")
                .help(title)
            }
        }
        .accessibilityElement(children: .contain)
        .onChange(of: focused) { _, action in onFocusChange(action != nil) }
        .onAppear(perform: acceptFocusRequest)
        .onChange(of: focusRequest) { _, _ in acceptFocusRequest() }
    }

    /// The label center's close puts focus back on the row's first action.
    private func acceptFocusRequest() {
        guard focusRequest else { return }
        onFocusChange(true)
        focused = Self.focusTarget(for: actions)
        consumeFocusRequest()
    }
}

#if os(macOS)
import AppKit

extension View {
    /// Turns off AppKit's own row highlight so the accent fill and bar are the only selection visual.
    func hidesNativeSelectionHighlight() -> some View {
        background(NativeSelectionHighlightHider())
    }
}

private struct NativeSelectionHighlightHider: NSViewRepresentable {
    func makeNSView(context: Context) -> NSView { HiderView() }
    func updateNSView(_ view: NSView, context: Context) { (view as? HiderView)?.apply() }

    private final class HiderView: NSView {
        override func viewDidMoveToWindow() {
            super.viewDidMoveToWindow()
            apply()
        }

        /// The list's table is a sibling branch of this background, so look up from here.
        func apply() {
            DispatchQueue.main.async { [weak self] in
                var ancestor = self?.superview
                while let current = ancestor {
                    if let table = Self.table(in: current) {
                        table.selectionHighlightStyle = .none
                        return
                    }
                    ancestor = current.superview
                }
            }
        }

        private static func table(in view: NSView) -> NSTableView? {
            if let table = view as? NSTableView { return table }
            for sub in view.subviews { if let t = table(in: sub) { return t } }
            return nil
        }
    }
}
#endif
