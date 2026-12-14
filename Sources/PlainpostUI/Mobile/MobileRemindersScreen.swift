#if os(iOS)
import PlainpostCore
import SwiftUI

/// One Reminders view: Coming back, and Waiting for reply with due follow-ups first. With no
/// account on Plainpost Sync it offers Sync in place of the list.
struct MobileRemindersScreen: View {
    let session: MailSession
    @StateObject private var model: RemindersModel

    init(session: MailSession) {
        self.session = session
        _model = StateObject(wrappedValue: RemindersModel(
            snoozed: session.snoozedMail, scheduled: session.scheduledMail,
            hasNodeAccount: { [weak session] in session?.hasNodeBackedAccount ?? false }
        ))
    }

    var body: some View {
        content
            .navigationTitle("Reminders")
            .navigationBarTitleDisplayMode(.inline)
            .task { await model.reload() }
            .refreshable { await model.reload() }
            .modifier(FollowUpPickerPresenting(model: model.scheduled))
    }

    @ViewBuilder
    private var content: some View {
        if model.showsNeedsSync, let inline = session.remindersNeedsSyncContent {
            RemindersNeedsSyncView(session: session, inline: inline)
        } else {
            RemindersListBody(model: model, open: open)
        }
    }

    private func open(_ item: RemindersModel.Item) {
        switch item {
        case let .reminder(row):
            session.search.open(session.snoozedConversationID(row), closesSearch: false)
        case let .followUp(row):
            Task { if let id = await model.scheduled?.open(row) { session.search.open(id, closesSearch: false) } }
        }
    }
}

/// Remind Again and Change Time on a follow-up, where the session has them.
private struct FollowUpPickerPresenting: ViewModifier {
    let model: ScheduledMailModel?

    func body(content: Content) -> some View {
        if let model {
            content.modifier(Presenting(model: model))
        } else {
            content
        }
    }

    private struct Presenting: ViewModifier {
        @ObservedObject var model: ScheduledMailModel

        func body(content: Content) -> some View {
            content.sheet(item: $model.requestedFollowUp) { row in
                RemindMeSheet(picker: model.makeFollowUpPicker(for: row), close: { model.requestedFollowUp = nil })
            }
        }
    }
}
#endif
