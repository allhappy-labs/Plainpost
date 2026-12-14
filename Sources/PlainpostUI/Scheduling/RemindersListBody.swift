import PlainpostCore
import SwiftUI

/// The Reminders list on both apps, as a mailbox: "Coming back" and "Waiting for reply" under
/// the list's date-header titles, each row a mail row with its actions (the Mac's hover buttons
/// and menu, the iPhone's swipes and menu), and the empty state. Each app hands in only how a
/// row opens; the Mac also shows its keyboard focus.
struct RemindersListBody: View {
    @ObservedObject var model: RemindersModel
    let open: (RemindersModel.Item) -> Void
    #if os(macOS)
    /// The Mac's follow-up anchors, which Remind Again's popover points at.
    var followUpAnchors: RemindMeAnchors?
    #endif

    var body: some View {
        MailRowList(
            sections: model.sections.map { section, items in
                MailRowListSection(id: "reminders.section.\(section.rawValue)", title: section.title,
                                   items: items.compactMap(listItem))
            },
            notice: model.errorText.map { MailRowListNotice(text: $0, identifier: "reminders.error") },
            selectedID: Self.showsFocus ? model.focusedItemID : nil,
            accessibilityIdentifier: "reminders.list"
        ) {
            EmptyState("No Reminders", systemImage: "clock", message: RemindersCopy.emptyHint,
                           tint: MailEmptyStateTint.reminders)
                .accessibilityIdentifier("reminders.empty")
        }
    }

    #if os(macOS)
    private static let showsFocus = true
    #else
    private static let showsFocus = false
    #endif

    private func listItem(_ item: RemindersModel.Item) -> MailRowListItem? {
        switch item {
        case .reminder(let row):
            guard let snoozed = model.snoozed else { return nil }
            return MailRowListItem(
                id: item.id, content: .reminder(row, time: snoozed.reminderTimeText(row)),
                accessibilityIdentifier: "reminders.row.\(row.jobID)",
                actions: reminderActions(row, model: snoozed), open: { open(item) }
            )
        case .followUp(let row):
            guard let scheduled = model.scheduled else { return nil }
            return MailRowListItem(
                id: item.id,
                content: .followUp(row, time: scheduled.timeText(row.dueAt), isUnopenable: scheduled.unopenableFollowUpID == row.jobID),
                accessibilityIdentifier: "reminders.followUp.\(row.jobID)",
                actions: followUpActions(row, model: scheduled), open: { open(item) }
            )
        }
    }

    private func reminderActions(_ row: SnoozedRow, model: SnoozedMailModel) -> [MailRowAction] {
        let state = SnoozedRowActionsState(row: row, availability: model.availability(for: row.accountID))
        guard state.actions.contains(.changeTime) else { return [] }
        let anchor = RemindMeAnchor.row("reminder.\(row.jobID)")
        return [
            MailRowAction(id: "reminders.changeTime", title: RemindersCopy.changeTime, systemImage: "clock",
                          isEnabled: state.isEnabled(.changeTime), swipeTint: .blue,
                          anchor: reminderMarker(anchor, model)) {
                model.requestChangeTime(row, anchors: Self.anchors(anchor))
            },
            MailRowAction(id: "reminders.remove", title: RemindersCopy.removeReminder, systemImage: "tray.and.arrow.down",
                          isEnabled: state.isEnabled(.unsnooze), swipeTint: .indigo) {
                Task { await model.unsnooze(row) }
            },
        ]
    }

    private func followUpActions(_ row: FollowUpRow, model: ScheduledMailModel) -> [MailRowAction] {
        [
            MailRowAction(id: "reminders.followUp.again", title: row.remindAgainTitle, systemImage: "bell", swipeTint: .blue,
                          anchor: followUpMarker(row)) {
                model.requestRemindAgain(row)
            },
            MailRowAction(id: "reminders.followUp.dismiss", title: row.removeTitle, systemImage: "checkmark", swipeTint: .indigo) {
                Task { await model.dismiss(row) }
            },
        ]
    }

    /// Where a follow-up's Remind Again popover points on the Mac.
    static func followUpAnchor(_ row: FollowUpRow) -> RemindMeAnchor { .row("followUp.\(row.jobID)") }

    /// The Mac's popovers point at the hover button; the iPhone's sheets need no anchor.
    private func reminderMarker(_ anchor: RemindMeAnchor, _ model: SnoozedMailModel) -> AnyView? {
        #if os(macOS)
        AnyView(RemindMeAnchorMarker(anchor: anchor, anchors: model.remindMeAnchors))
        #else
        nil
        #endif
    }

    private func followUpMarker(_ row: FollowUpRow) -> AnyView? {
        #if os(macOS)
        followUpAnchors.map { AnyView(RemindMeAnchorMarker(anchor: Self.followUpAnchor(row), anchors: $0)) }
        #else
        nil
        #endif
    }

    private static func anchors(_ anchor: RemindMeAnchor) -> [RemindMeAnchor] {
        #if os(macOS)
        [anchor]
        #else
        []
        #endif
    }
}

/// Reminders' words, once for both apps.
enum RemindersCopy {
    /// How to make a reminder: the shell's gesture or key.
    static var emptyHint: String {
        #if os(iOS)
        "Swipe right on a conversation to bring it back later."
        #else
        "Hit H on a conversation to bring it back later."
        #endif
    }

    static let changeTime = "Change Time"
    static let removeReminder = "Remove Reminder"
}

extension FollowUpRow {
    /// A follow-up's first action: Remind Again once it's due, else Change Time.
    var remindAgainTitle: String { isDue ? "Remind Again" : RemindersCopy.changeTime }
    /// Its second: Dismiss once it's due, else Remove Reminder.
    var removeTitle: String { isDue ? "Dismiss" : RemindersCopy.removeReminder }
}

/// The Needs Plainpost Sync content where the Reminders list would be: nothing to dismiss, so no
/// Not now. An action prompt in the list's place, on both apps (it scrolls when it doesn't fit).
struct RemindersNeedsSyncView: View {
    let session: MailSession
    let inline: MailSession.RemindersNeedsSync

    var body: some View {
        if let copy = NeedsPlainpostSyncCopy(route: inline.route) {
            let model = session.needsPlainpostSync
            let request = inline.request
            ActionPrompt(
                systemImage: MailRowReminder.systemImage,
                title: copy.title,
                message: NeedsPlainpostSyncCopy.remindersBody(route: inline.route) ?? copy.body,
                layout: .page,
                actions: model.buttons(for: inline.route).filter { $0 != .notNow }.map { button in
                    PlainpostPromptAction(button.title, identifier: button.identifier) {
                        model.perform(button, for: request)
                    }
                }
            )
            .accessibilityIdentifier("reminders.needsSync")
        }
    }
}
