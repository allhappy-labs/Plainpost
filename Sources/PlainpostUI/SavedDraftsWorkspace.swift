#if os(macOS)
import AppKit
import Combine
import SwiftUI
import PlainpostCore

/// The Mac's Drafts: every account's drafts saved in the composer, or only those whose Send
/// didn't go out (Not Sent). Clicking one reopens it; drafts written in other mail apps are in
/// each account's Drafts folder. The list is the iPhone's (`SavedDraftsList`).
struct SavedDraftsWorkspace: View {
    let accounts: [Account]
    /// Not Sent: only the drafts whose Send failed, or that the Node couldn't send.
    var notSentOnly = false
    let actions: LocalDraftActions
    /// The session's merge of journal and scheduled-send problems (`MailSession.draftSendProblems`).
    let sendProblems: @MainActor (AccountID) -> [DraftID: DraftSendProblem]
    /// Fires when a Send ends or the Node's scheduled sends are read again.
    let sendChanges: AnyPublisher<Void, Never>
    let openDraft: (ComposerRestoreSnapshot) -> Void
    /// Whether this row's menu offers Send Now (`MailSession.offersSendNow`).
    let offersSendNow: @MainActor (Draft, DraftSendProblem?) -> Bool
    /// A Not Sent row's Send Now.
    let sendNow: (Draft) -> Void
    let openComposer: () -> Void
    /// A draft was deleted here: the drawer's counts read it again.
    var draftsChanged: () -> Void = {}
    @State private var drafts: [Draft] = []
    @State private var problems: [DraftID: DraftSendProblem] = [:]
    @State private var failure: String?

    var body: some View {
        SavedDraftsList(
            entries: drafts.map { SavedDraftsEntry(draft: $0, problem: problems[$0.id], accountLabel: accountLabel(for: $0)) },
            notSentOnly: notSentOnly,
            offersSendNow: { offersSendNow($0.draft, $0.problem) },
            sendNow: sendNow,
            open: { openDraft(actions.snapshot($0)) },
            delete: discard
        ) {
            if notSentOnly {
                EmptyState(SavedDraftsCopy.notSentEmptyTitle, systemImage: "paperplane", message: SavedDraftsCopy.notSentEmptyMessage,
                               tint: MailEmptyStateTint.done)
                    .accessibilityIdentifier(SavedDraftsCopy.emptyIdentifier)
            } else {
                MailboxDestinationWorkspace(destination: .drafts, openComposer: openComposer)
            }
        }
        .navigationTitle(notSentOnly ? "Not Sent" : "Drafts")
        .task { reload() }
        .onReceive(NotificationCenter.default.publisher(for: NSWindow.didBecomeKeyNotification)) { _ in
            // A composer window that saved or sent a draft hands focus back here.
            reload()
        }
        .onChange(of: accounts.map(\.id)) { reload() }
        .onChange(of: notSentOnly) { reload() }
        .onReceive(sendChanges) { reload() }
        .alert("Couldn't Delete Draft", isPresented: Binding(
            get: { failure != nil },
            set: { if !$0 { failure = nil } }
        )) {
            Button("OK", role: .cancel) {}
        } message: {
            Text(failure ?? "")
        }
    }

    private func accountLabel(for draft: Draft) -> String? {
        guard accounts.count > 1 else { return nil }
        return accounts.first { $0.id == draft.accountID }?.email.rawValue
    }

    private func reload() {
        let problems = accounts.reduce(into: [DraftID: DraftSendProblem]()) { result, account in
            result.merge(sendProblems(account.id)) { first, _ in first }
        }
        let saved = accounts.flatMap { actions.load($0.id) }
        drafts = notSentOnly ? saved.filter { problems[$0.id] != nil } : saved
        self.problems = problems
    }

    private func discard(_ draft: Draft) {
        do {
            try actions.discard(draft)
        } catch {
            failure = error.localizedDescription
        }
        reload()
        draftsChanged()
    }
}
#endif
