#if os(iOS)
import PlainpostCore
import SwiftUI

/// Drafts saved on this iPhone, on every account (Mailboxes > Drafts), or only those whose
/// Send didn't go out (Mailboxes > Not Sent: failed, or a scheduled send the Node couldn't
/// make). Each says why it is here; opening it is how it is fixed and sent again.
struct MobileSavedDraftsScreen: View {
    let session: MailSession
    /// The drawer's account scope, as its counts are.
    let scope: MailAccountScope
    let notSentOnly: Bool
    let openDraft: (ComposerRestoreSnapshot) -> Void
    @ObservedObject private var refreshBus: MailboxRefreshBus
    @ObservedObject private var composeCoordinator: ComposeCoordinator
    @Environment(\.dynamicTypeSize) private var dynamicTypeSize
    @State private var drafts: [(draft: Draft, problem: DraftSendProblem?)] = []
    @State private var failure: String?

    init(session: MailSession, scope: MailAccountScope, notSentOnly: Bool, openDraft: @escaping (ComposerRestoreSnapshot) -> Void) {
        self.session = session
        self.scope = scope
        self.notSentOnly = notSentOnly
        self.openDraft = openDraft
        _refreshBus = ObservedObject(wrappedValue: session.refreshBus)
        _composeCoordinator = ObservedObject(wrappedValue: session.compose)
    }

    var body: some View {
        SavedDraftsList(
            entries: drafts.map { SavedDraftsEntry(draft: $0.draft, problem: $0.problem) },
            notSentOnly: notSentOnly,
            offersSendNow: { session.offersSendNow($0.draft, problem: $0.problem) },
            sendNow: { session.sendDraftNow($0) },
            open: { openDraft(session.localDrafts.snapshot($0)) },
            delete: deleteAction
        ) {
            if notSentOnly {
                EmptyState(SavedDraftsCopy.notSentEmptyTitle, systemImage: "paperplane", message: SavedDraftsCopy.notSentEmptyMessage,
                               tint: MailEmptyStateTint.done)
                    .accessibilityIdentifier(SavedDraftsCopy.emptyIdentifier)
            } else {
                EmptyState("No Drafts", systemImage: "doc.text", message: "Drafts you save appear here.",
                               tint: MailEmptyStateTint.drafts)
                    .accessibilityIdentifier(SavedDraftsCopy.emptyIdentifier)
            }
        }
        .task(id: [refreshBus.revision, composeCoordinator.isPresented ? 1 : 0]) {
            // An open composer may still be saving; the list catches up when it closes.
            guard !composeCoordinator.isPresented else { return }
            reload()
        }
        .alert("Couldn't Delete Draft", isPresented: Binding(get: { failure != nil }, set: { if !$0 { failure = nil } })) {
            Button("OK", role: .cancel) {}
        } message: {
            Text(failure ?? "")
        }
        .navigationTitle(title)
        .navigationBarTitleDisplayMode(.inline)
        .toolbar {
            ToolbarItem(placement: .principal) {
                HStack(spacing: PlainpostTokens.Spacing.xs) {
                    if !dynamicTypeSize.isAccessibilitySize {
                        Color.clear
                            .frame(width: MailSyncIndicatorView.side, height: MailSyncIndicatorView.side)
                            .accessibilityHidden(true)
                    }
                    Text(title)
                        .font(.headline)
                        .lineLimit(1)
                        .accessibilityAddTraits(.isHeader)
                        .accessibilityShowsLargeContentViewer { Text(title) }
                    MailSyncIndicatorView(
                        activity: session.activity, queued: session.actions.queued, undoSend: session.undoSend
                    )
                }
            }
        }
    }

    private var title: String { notSentOnly ? "Not Sent" : "Drafts" }

    /// Delete, while the mailbox takes changes.
    private var deleteAction: ((Draft) -> Void)? {
        guard session.allowsMailboxMutations() else { return nil }
        return { discard($0) }
    }

    private func reload() {
        let saved = session.savedDrafts(in: scope)
        drafts = notSentOnly ? saved.filter { $0.problem != nil } : saved
    }

    private func discard(_ draft: Draft) {
        do {
            try session.localDrafts.discard(draft)
        } catch {
            failure = error.localizedDescription
        }
        reload()
    }
}
#endif
