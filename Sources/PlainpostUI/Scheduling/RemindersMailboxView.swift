#if os(macOS)
import PlainpostCore
import SwiftUI

/// J, K or ↩ on the Reminders view's rows: each press is a new serial.
struct RemindersKeyRequest: Equatable {
    let command: MailKeyCommand
    let serial: Int
}

/// The Reminders view: "Coming back" and "Waiting for reply" in the shared mail list
/// (`RemindersListBody`). Without a Node account, the Needs Plainpost Sync content in place of the list.
struct RemindersMailboxView: View {
    let session: MailSession
    var keyRequest: RemindersKeyRequest?
    @StateObject private var model: RemindersModel
    @State private var followUpAnchors = RemindMeAnchors()

    init(session: MailSession, keyRequest: RemindersKeyRequest? = nil) {
        self.session = session
        self.keyRequest = keyRequest
        _model = StateObject(wrappedValue: RemindersModel(
            snoozed: session.snoozedMail, scheduled: session.scheduledMail,
            hasNodeAccount: { [weak session] in session?.hasNodeBackedAccount ?? false }
        ))
    }

    var body: some View {
        content
            .navigationTitle("Reminders")
            .task { await model.reload() }
            .refreshable { await model.reload() }
            .onChange(of: keyRequest) { _, request in
                if let request { perform(request.command) }
            }
            .overlay {
                if let scheduled = model.scheduled, let row = scheduled.requestedFollowUp {
                    RemindMePopoverHost(
                        picker: scheduled.makeFollowUpPicker(for: row), anchors: [RemindersListBody.followUpAnchor(row)],
                        registry: followUpAnchors, close: { scheduled.requestedFollowUp = nil }
                    )
                    .id(row.jobID)
                }
            }
            .onDisappear { model.scheduled?.requestedFollowUp = nil }
    }

    private func perform(_ command: MailKeyCommand) {
        switch command {
        case .next: model.moveFocus(down: true)
        case .previous: model.moveFocus(down: false)
        case .open: if let item = model.focusedItem { open(item) }
        default: break
        }
    }

    private func open(_ item: RemindersModel.Item) {
        switch item {
        case .reminder(let row):
            session.openFromReminders(session.snoozedConversationID(row))
        case .followUp(let row):
            Task { if let id = await model.scheduled?.open(row) { session.openFromReminders(id) } }
        }
    }

    @ViewBuilder
    private var content: some View {
        if model.showsNeedsSync, let inline = session.remindersNeedsSyncContent {
            RemindersNeedsSyncView(session: session, inline: inline)
        } else {
            RemindersListBody(model: model, open: open, followUpAnchors: followUpAnchors)
        }
    }
}
#endif
