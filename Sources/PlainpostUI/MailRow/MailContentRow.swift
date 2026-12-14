#if os(macOS)
import SwiftUI

/// The Mac's mail row for a `MailRowContent`, built from the main list row's own pieces
/// (`MailMessageListRow`, `MailboxRowLines`): the read dot's gutter, the fixed sender column with
/// its count, the marker, subject and preview (or note) on one line, the chip slot, then the
/// state lanes (star, time) that the row's actions replace under the pointer, at the same
/// heights, type and fills (hover, selection and its bar). Drafts, Not Sent, Scheduled,
/// Reminders and Agent Approvals list with it through `MailRowList`, so every list reads like the
/// inbox. (The iPhone draws the same content with `MobileMailRow`.)
struct MailContentRow: View {
    let content: MailRowContent
    var widthClass: MailboxListWidthClass = .wide
    var selected = false
    var actions: [MailRowAction] = []
    var open: () -> Void = {}
    @State private var hovering = false

    private var metrics: MailboxListMetrics { .resolve(widthClass) }
    private var hoverActions: [MailRowAction] { actions.filter(\.showsOnHover) }
    private var showsActions: Bool { hovering && !hoverActions.isEmpty }

    var body: some View {
        HStack(spacing: MailboxListMetrics.quickActionSpacing) {
            Button(action: open) {
                lines
                    .frame(height: metrics.fixedRowHeight)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityLabel("\(content.title), \(content.subject)")
            .accessibilityValue(accessibilityValue)
            .accessibilityAddTraits(selected ? .isSelected : [])
            trailingSlot
        }
        .font(PlainpostTokens.Typography.body)
        .padding(.leading, MailboxListMetrics.leadingPadding)
        .padding(.trailing, MailboxListMetrics.horizontalPadding)
        // The list's fill and accent bar; the hover also shows the row's actions.
        .listRowChrome(selected: selected, hovered: $hovering)
        .contentShape(Rectangle())
        .contextMenu { MailRowActionMenu(actions: actions) }
        .accessibilityElement(children: .contain)
        // The hover buttons show under the pointer only.
        .modifier(MailRowAccessibilityActions(actions: actions))
    }

    private var accessibilityValue: String {
        var value = content.accessibilityValue(selected: selected)
        if let note = content.note { value += ", \(note.text)" }
        // The main list's rows don't show the account; VoiceOver still names it.
        if let account = content.accountLabel { value += ", \(account)" }
        return value
    }

    @ViewBuilder
    private var lines: some View {
        switch widthClass {
        case .wide:
            // The dot's gutter, the fixed sender column, 16 pt, then the subject: every row's
            // subject starts on the main list's x.
            HStack(spacing: 0) {
                MailboxUnreadDot(isUnread: content.isUnread)
                    .padding(.trailing, MailboxListMetrics.unreadGutterSpacing)
                sender
                    .frame(width: metrics.senderColumnWidth, alignment: .leading)
                    .padding(.trailing, MailboxListMetrics.senderSubjectGap)
                subjectAndPreview
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .layoutPriority(MailboxRowLayoutPriority.subjectAndPreview)
                let chipSlot = MailRowChipSlot(chips: MailRowLabelChips(content.labelTitles), reminderLabel: content.reminder)
                if !chipSlot.isEmpty {
                    chipSlot
                        .padding(.leading, MailboxListMetrics.chipSlotGap)
                        .layoutPriority(MailboxRowLayoutPriority.trailingMetadata)
                }
            }
        case .narrow:
            HStack(alignment: .top, spacing: 0) {
                MailboxUnreadDot(isUnread: content.isUnread)
                    .frame(height: MailboxRowLines.narrowFirstLineHeight)
                    .padding(.trailing, MailboxListMetrics.unreadGutterSpacing)
                VStack(alignment: .leading, spacing: MailboxListMetrics.narrowLineSpacing) {
                    HStack(spacing: PlainpostTokens.Spacing.s) {
                        sender
                            .fixedSize(horizontal: false, vertical: true)
                            .layoutPriority(1)
                        Spacer(minLength: 6)
                    }
                    HStack(spacing: PlainpostTokens.Spacing.xs) {
                        subjectAndPreview
                            .frame(maxWidth: .infinity, alignment: .leading)
                        if !content.labelTitles.isEmpty {
                            MailRowLabelChipsView(chips: MailRowLabelChips(content.labelTitles), truncatesTitles: true)
                                .fixedSize()
                        }
                    }
                }
            }
        }
    }

    private var sender: some View {
        MailRowSenderLabel(name: content.title, count: content.count > 1 ? content.count : nil, isUnread: content.isUnread)
    }

    /// The marker, the subject, then the note or the preview, by the main row's layout: the
    /// preview (or note) takes what the subject leaves.
    private var subjectAndPreview: some View {
        MailRowSubjectPreviewLayout(spacing: MailboxListMetrics.subjectPreviewSpacing) {
            if let marker = content.marker {
                Text(marker.title)
                    .font(PlainpostTokens.Typography.footnote.weight(.semibold))
                    .foregroundStyle(marker.tint)
                    .lineLimit(1)
                    .fixedSize()
                    .accessibilityIdentifier(marker.identifier)
            }
            Text(MailboxRowLines.oneLine(content.subject, limit: 200))
                .fontWeight(MailboxRowStyle.subjectWeight(unread: content.isUnread))
                .foregroundStyle(MailboxRowStyle.subjectColor(unread: content.isUnread))
                .lineLimit(1)
            Group {
                if let note = content.note {
                    (Text(Image(systemName: note.systemImage)).font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xs)) + Text(" " + note.text))
                        .foregroundStyle(note.tint)
                        .accessibilityIdentifier(note.identifier ?? "")
                } else {
                    Text(MailboxRowLines.oneLine(content.preview, limit: 300))
                        .foregroundStyle(MailboxRowStyle.previewColor(unread: content.isUnread))
                }
            }
            .lineLimit(1)
            // Clipped: a preview with no room left draws nothing, not its first letter.
            .frame(minWidth: 0, maxWidth: .infinity, alignment: .leading)
            .clipShape(MailRowHorizontalClip())
        }
    }

    /// The item's symbols, then the state slot (star, time) that the row's
    /// actions take over under the pointer, as the main row's.
    private var trailingSlot: some View {
        let gap = widthClass == .wide ? MailboxListMetrics.chipSlotGap : MailboxListMetrics.trailingTextGap
        return HStack(spacing: MailboxRowStyle.clusterSpacing) {
            ForEach(content.icons, id: \.systemImage) { icon in
                Image(systemName: icon.systemImage).accessibilityLabel(icon.label)
            }
            MailboxRowStateLanes(
                reminderLabel: widthClass == .wide ? nil : content.reminder,
                isFlagged: content.isFlagged,
                dateLabel: content.date
            )
            // Hidden, not gone, under the actions: the slot keeps its width, so nothing moves.
            .opacity(showsActions ? 0 : 1)
            .accessibilityHidden(showsActions)
            .frame(minWidth: max(MailboxListMetrics.trailingActionSlotWidth, MailRowActionBar.width(for: hoverActions.count)),
                   alignment: .trailing)
            .contentShape(Rectangle())
            .onTapGesture(perform: open)
            .overlay(alignment: .trailing) {
                if showsActions { MailRowActionBar(actions: hoverActions) }
            }
        }
        .font(.caption)
        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
        .lineLimit(1)
        .fixedSize()
        .padding(.leading, gap - MailboxListMetrics.quickActionSpacing)
        .layoutPriority(MailboxRowLayoutPriority.trailingMetadata)
    }
}

/// Every action of a row as a VoiceOver action, since its buttons show only under the pointer.
struct MailRowAccessibilityActions: ViewModifier {
    let actions: [MailRowAction]

    func body(content: Content) -> some View {
        let enabled = actions.filter(\.isEnabled)
        content.accessibilityActions {
            ForEach(enabled) { action in
                Button(action.title, action: action.perform)
            }
        }
    }
}
#endif
