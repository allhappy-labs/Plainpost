import PlainpostCore
import SwiftUI

/// A saved draft as Drafts and Not Sent list it: the draft, why its Send didn't go out, and its
/// account where several are listed.
struct SavedDraftsEntry {
    let draft: Draft
    var problem: DraftSendProblem?
    var accountLabel: String?
}

/// Drafts and Not Sent on both apps, in the shared mail list: each draft a mail row ("Draft"
/// before its subject, or why its Send didn't go out), Send Now where it can go, Delete, and a
/// quiet line saying where other apps' drafts are. Each app hands in its drafts and actions.
struct SavedDraftsList<Empty: View>: View {
    let entries: [SavedDraftsEntry]
    let notSentOnly: Bool
    let offersSendNow: (SavedDraftsEntry) -> Bool
    let sendNow: (Draft) -> Void
    let open: (Draft) -> Void
    /// Nil where drafts can't be deleted now (the mailbox is read-only).
    let delete: ((Draft) -> Void)?
    @ViewBuilder let empty: () -> Empty

    var body: some View {
        MailRowList(
            sections: [MailRowListSection(id: "savedDrafts", items: entries.map(item))],
            // Not Sent's title says it already.
            footer: notSentOnly ? nil : SavedDraftsCopy.otherAppsNote,
            accessibilityIdentifier: "savedDrafts.list",
            empty: empty
        )
    }

    private func item(_ entry: SavedDraftsEntry) -> MailRowListItem {
        let draft = entry.draft
        var actions: [MailRowAction] = []
        if offersSendNow(entry) {
            actions.append(MailRowAction(id: "savedDrafts.sendNow.\(draft.id.rawValue)", title: "Send Now", systemImage: "paperplane",
                                         swipeEdge: .leading, swipeTint: .blue) { sendNow(draft) })
        }
        actions.append(MailRowAction(id: "savedDrafts.open.\(draft.id.rawValue)", title: "Open Draft", systemImage: "square.and.pencil",
                                     showsOnHover: false, swipeEdge: nil) { open(draft) })
        if let delete {
            actions.append(MailRowAction(id: "savedDrafts.delete.\(draft.id.rawValue)", title: "Delete Draft", systemImage: "trash",
                                         role: .destructive) { delete(draft) })
        }
        return MailRowListItem(
            id: draft.id.rawValue,
            content: .draft(draft, problem: entry.problem, accountLabel: entry.accountLabel),
            accessibilityIdentifier: SavedDraftsCopy.rowIdentifier(draft.id),
            accessibilityHint: "Opens the draft",
            actions: actions,
            open: { open(draft) }
        )
    }
}
