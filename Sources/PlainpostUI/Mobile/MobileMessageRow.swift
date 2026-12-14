#if os(iOS)
import SwiftUI

/// One conversation in a mailbox list: unread dot, sender, date, subject, a preview of up to two
/// lines, the thread count, and the row's chips: Reminder, Draft or Auto Draft, labels. At
/// accessibility sizes nothing truncates: every line wraps in full and the date moves under
/// the sender. The layout is `MobileMailRow`'s, which the other mail lists (Drafts, Not Sent,
/// Scheduled, Reminders, Approvals) share.
struct MobileMessageRow: View {
    let row: MessageRowModel
    /// The row's cleaned lines, computed once per row: the list passes the copy it also reads
    /// the accessibility label from.
    let text: MailRowText
    @Environment(\.mailReplyDraftKeys) private var replyDraftKeys
    @Environment(\.mailAutoDraftKeys) private var autoDraftKeys
    @Environment(\.plainpostNow) private var plainpostNow

    init(row: MessageRowModel, text: MailRowText? = nil) {
        self.row = row
        self.text = text ?? MailRowText(row: row)
    }

    /// The row's leading list inset: the unread dot sits in a small gutter there, and the text
    /// starts after it. The list screens apply it, since a row inset set inside a button's
    /// label never reaches the list.
    static let leadingListInset: CGFloat = MobileMailRow.leadingListInset

    var body: some View {
        MobileMailRow(content: .conversation(row, text: text, replyDraftKeys: replyDraftKeys, autoDraftKeys: autoDraftKeys,
                                             now: plainpostNow()))
            .equatable()
    }

    /// A label keeps its hue: chosen from its title, so it's the same in every row and launch.
    static func labelTint(_ title: String) -> Color { MobileMailRow.labelTint(title) }
}

/// The mail list row's layout, as in Spark: the unread dot in a small leading gutter, centred on
/// the title's line, then a text column of the title and date, the subject with its marker, and a
/// preview of up to two lines (or a note). At accessibility sizes every line wraps in full and the
/// date moves under the title. Equatable on `content` so unchanged rows skip body evaluation when
/// the surrounding list screen redraws.
struct MobileMailRow: View, Equatable {
    let content: MailRowContent
    @Environment(\.dynamicTypeSize) private var dynamicTypeSize
    /// How far above the title's first baseline its line's middle sits (half a headline cap
    /// height), so the dot stays centred on the name at every text size.
    @ScaledMetric(relativeTo: .headline) private var titleLineMiddle: CGFloat = 6

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.content == rhs.content
    }

    static let leadingListInset: CGFloat = 6
    static let unreadDotSize: CGFloat = 8
    /// The gap from the dot to the text column, whose leading edge the subject, preview, chips
    /// and the separator share.
    static let unreadDotSpacing: CGFloat = 8

    private var isLarge: Bool { dynamicTypeSize.isAccessibilitySize }

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: Self.unreadDotSpacing) {
            Circle()
                .fill(content.isUnread ? PlainpostTokens.Palette.accent : Color.clear)
                .frame(width: Self.unreadDotSize, height: Self.unreadDotSize)
                .alignmentGuide(.firstTextBaseline) { $0[VerticalAlignment.center] + titleLineMiddle }
                .accessibilityHidden(true)
            textColumn
        }
        .padding(.vertical, 4)
        .frame(minHeight: 44)
        .contentShape(Rectangle())
    }

    private var textColumn: some View {
        VStack(alignment: .leading, spacing: 2) {
            header
            subjectLine
            if let note = content.note {
                HStack(alignment: .firstTextBaseline, spacing: 4) {
                    Image(systemName: note.systemImage).imageScale(.small)
                    Text(note.text).lineLimit(isLarge ? nil : 2)
                }
                .font(.footnote.weight(.medium))
                .foregroundStyle(note.tint)
                .accessibilityElement(children: .combine)
                .accessibilityIdentifier(note.identifier ?? "")
            } else if !content.preview.isEmpty {
                Text(content.preview)
                    .font(.subheadline)
                    .foregroundStyle(.secondary)
                    .lineLimit(isLarge ? nil : 2)
            }
            if !content.labelTitles.isEmpty {
                labelChips
            }
            if content.isWaitingForNode {
                WaitingForSyncNodeBadge(selected: false)
            }
        }
        // Separators start under the text, not under the dot's gutter, and end with it (a
        // group's last row too, whose divider the list would run to the screen's edge).
        .alignmentGuide(.listRowSeparatorLeading) { $0[.leading] }
        .alignmentGuide(.listRowSeparatorTrailing) { $0[.trailing] }
    }

    @ViewBuilder
    private var header: some View {
        if isLarge {
            VStack(alignment: .leading, spacing: 2) {
                titleLine
                if !content.date.isEmpty {
                    Text(content.date).font(.footnote.monospacedDigit()).foregroundStyle(.secondary)
                }
                if let reminder = content.reminder {
                    ReminderRowMark(label: reminder).font(.footnote)
                }
                if !content.icons.isEmpty { HStack(spacing: 4) { rowIcons } }
            }
        } else {
            HStack(alignment: .firstTextBaseline, spacing: 4) {
                titleLine
                Spacer(minLength: 4)
                if let reminder = content.reminder {
                    ReminderRowMark(label: reminder).font(.footnote)
                }
                if content.isFlagged {
                    Image(systemName: "star.fill")
                        .font(.caption)
                        .foregroundStyle(MailboxRowStyle.starColor)
                        .accessibilityLabel("Starred")
                }
                rowIcons
                Text(content.date).font(.footnote.monospacedDigit()).foregroundStyle(.secondary).fixedSize()
            }
        }
    }

    /// The row's small symbols (an approval's lock and paperclip), as on the Mac.
    private var rowIcons: some View {
        ForEach(content.icons, id: \.systemImage) { icon in
            Image(systemName: icon.systemImage)
                .font(.caption)
                .foregroundStyle(.secondary)
                .accessibilityLabel(icon.label)
        }
    }

    /// The marker before the subject, as on the Mac. It stacks at accessibility sizes.
    @ViewBuilder
    private var subjectLine: some View {
        let subject = Text(content.subject)
            .font(.subheadline.weight(content.isUnread ? .semibold : .regular))
            .lineLimit(isLarge ? nil : 1)
        if isLarge {
            VStack(alignment: .leading, spacing: 2) {
                markerText
                subject
            }
        } else {
            HStack(alignment: .firstTextBaseline, spacing: 4) {
                markerText
                subject
            }
        }
    }

    @ViewBuilder
    private var markerText: some View {
        if let marker = content.marker {
            Text(marker.title)
                .font(.subheadline.weight(.semibold))
                .foregroundStyle(marker.tint)
                .fixedSize()
                .accessibilityIdentifier(marker.identifier)
        }
    }

    /// Two chips and "+N" in one line; every chip, one under the other, at accessibility sizes.
    private var labelChips: some View {
        MailRowLabelChipsView(chips: MailRowLabelChips(content.labelTitles), stacked: isLarge)
    }

    /// A label keeps its hue: chosen from its title, so it's the same in every row and launch.
    static func labelTint(_ title: String) -> Color { MailRowLabelChips.tint(title) }

    private var titleLine: some View {
        HStack(alignment: .firstTextBaseline, spacing: 4) {
            Text(content.title).font(.headline).lineLimit(isLarge ? nil : 1)
            if content.count > 1 {
                Text(content.count, format: .number)
                    .font(.footnote)
                    .foregroundStyle(.secondary)
            }
        }
    }
}
#endif
