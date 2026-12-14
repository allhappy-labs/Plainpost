import PlainpostCore
import SwiftUI

/// The Scheduled mailbox in the shared mail list: one row per held message, with Edit, Change
/// Time, Send Now and Cancel (back to Drafts). A copy the Sync Node has not confirmed says so and offers only
/// Return to Drafts. The rows only render `ScheduledMailModel`.
struct ScheduledMailboxView: View {
    @ObservedObject var model: ScheduledMailModel
    let edit: (ScheduledSendRow) -> Void
    @State private var changingTime: ScheduledSendRow?

    var body: some View {
        MailRowList(
            sections: [MailRowListSection(id: "scheduled", items: model.scheduled.map(item))],
            notice: model.errorMessage.map { MailRowListNotice(text: $0, identifier: "scheduled.error") },
            accessibilityIdentifier: "scheduled.list"
        ) {
            EmptyState("No Scheduled Messages", systemImage: "clock.arrow.circlepath",
                           message: "Messages you schedule with Send Later wait here.", tint: MailEmptyStateTint.scheduled)
                .accessibilityIdentifier("scheduled.empty")
        }
        .navigationTitle("Scheduled")
        #if os(iOS)
        .navigationBarTitleDisplayMode(.inline)
        #endif
        .task { await model.reload() }
        .refreshable { await model.reload() }
        .sheet(item: $changingTime) { row in
            TimePresetSheet(title: "Change Time", purpose: .sendLater, alertMe: nil,
                            onPick: { date in changingTime = nil; Task { await model.changeTime(row, to: date) } },
                            onClose: { changingTime = nil })
        }
    }

    private func item(_ row: ScheduledSendRow) -> MailRowListItem {
        let state = ScheduledRowActionsState(row: row)
        let actions: [MailRowAction] = state.actions.map { action in
            switch action {
            case .edit:
                MailRowAction(id: "scheduled.edit", title: "Edit", systemImage: "pencil", swipeEdge: nil) { edit(row) }
            case .changeTime:
                MailRowAction(id: "scheduled.changeTime", title: "Change Time", systemImage: "clock",
                              isEnabled: state.isEnabled(.changeTime), swipeTint: .orange) { changingTime = row }
            case .sendNow:
                MailRowAction(id: "scheduled.sendNow", title: "Send Now", systemImage: "paperplane",
                              isEnabled: state.isEnabled(.sendNow), swipeEdge: .leading, swipeTint: .blue) {
                    Task { await model.sendNow(row) }
                }
            case .cancel:
                MailRowAction(id: "scheduled.cancel", title: "Cancel", systemImage: "xmark.circle", role: .destructive,
                              isEnabled: state.isEnabled(.cancel)) { Task { await model.cancel(row) } }
            case .returnToDrafts:
                MailRowAction(id: "scheduled.returnToDrafts", title: "Return to Drafts", systemImage: "arrow.uturn.backward",
                              swipeTint: .orange) { model.returnToDrafts(row) }
            }
        }
        return MailRowListItem(
            id: row.jobID, content: .scheduled(row, time: model.timeText(row.dueAt)),
            accessibilityIdentifier: "scheduled.row.\(row.jobID)", accessibilityHint: "Opens the message to edit",
            actions: actions,
            // A copy the Node hasn't confirmed can only go back to Drafts.
            open: { if state.actions.contains(.edit) { edit(row) } }
        )
    }
}
