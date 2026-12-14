import Foundation

/// A mailbox conversation as a mail row, the same on both apps: the iPhone's `MobileMessageRow`,
/// the Mac's SwiftUI row and its Core Text painter all take the Draft or Auto Draft marker and
/// VoiceOver's value from here.
extension MailRowContent {
    /// The row for `row`: its cleaned lines (`text`, when the list already made them), the
    /// marker before the subject, and its chips. `now` dates a returned reminder's mark.
    static func conversation(
        _ row: MessageRowModel, text: MailRowText? = nil, replyDraftKeys: Set<String>, autoDraftKeys: Set<String>,
        now: Date = Date()
    ) -> MailRowContent {
        let text = text ?? MailRowText(row: row)
        return MailRowContent(
            title: text.sender,
            count: row.threadMessageCount,
            date: row.dateLabel,
            isUnread: row.isUnread,
            isFlagged: row.isFlagged,
            reminder: MailRowReminder.label(returnedAt: row.returnedReminderAt, now: now),
            marker: draftMarker(for: row, replyDraftKeys: replyDraftKeys, autoDraftKeys: autoDraftKeys),
            subject: text.subject,
            preview: text.preview,
            labelTitles: row.labelTitles,
            isWaitingForNode: row.isWaitingForNode,
            categoryLabel: row.categoryLabel,
            signalLabels: SmartInboxSignalSet(priority: row.smartPriority, requiresAction: row.requiresAction)
                .items.map(\.accessibilityLabel)
        )
    }

    /// "Draft" before the subject when this conversation has an unsent reply, else "Auto Draft"
    /// when one was written for it; nil for neither. Cheap: the Mac's painter asks it per row.
    static func draftMarker(for row: MessageRowModel, replyDraftKeys: Set<String>, autoDraftKeys: Set<String>) -> Marker? {
        if row.showsReplyDraft(in: replyDraftKeys) {
            return Marker(title: "Draft", identifier: "mailbox.row.draft")
        }
        if row.showsAutoDraft(in: autoDraftKeys, replyDraftKeys: replyDraftKeys) {
            return Marker(title: "Auto Draft", identifier: "mailbox.row.autoDraft")
        }
        return nil
    }

    /// What VoiceOver reads after the row's label ("sender, subject"), on both apps: read state,
    /// a change waiting for the Node, Starred, Reminder, the marker, Selected (the Mac's focused
    /// row), the category, the labels, the date, the preview and the signals.
    func accessibilityValue(selected: Bool) -> String {
        var parts: [String] = [isUnread ? "Unread" : "Read"]
        if isWaitingForNode { parts.append(WaitingForSyncNodeBadge.accessibilityText) }
        if isFlagged { parts.append("Starred") }
        if reminder != nil { parts.append("Reminder") }
        if let marker { parts.append(marker.title) }
        if selected { parts.append("Selected") }
        if let categoryLabel, !categoryLabel.isEmpty { parts.append(categoryLabel) }
        parts += labelTitles
        if !date.isEmpty { parts.append(date) }
        if !preview.isEmpty { parts.append(preview) }
        if !signalLabels.isEmpty { parts.append(signalLabels.joined(separator: ", ")) }
        return parts.joined(separator: ", ")
    }

    var accessibilityValue: String { accessibilityValue(selected: false) }
}
