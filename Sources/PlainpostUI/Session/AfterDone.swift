import Foundation

/// What shows after the open conversation is marked Done: the next conversation, or
/// the list. Stored in `@AppStorage(AfterDonePreference.storageKey)`; Settings › General sets it.
enum AfterDonePreference: String, CaseIterable {
    case next, list

    static let storageKey = "Plainpost.afterDone"

    var title: String {
        switch self {
        case .next: "Next conversation"
        case .list: "Back to the list"
        }
    }
}

enum AfterDoneTarget: Equatable {
    case open(String)
    case list
}

enum AfterDone {
    /// What to show after the open conversation `id` leaves the list `orderedIDs`: the one
    /// after it, else the one before it at the end of the list, else the list.
    static func target(after id: String, in orderedIDs: [String], preference: AfterDonePreference) -> AfterDoneTarget {
        guard preference == .next, let index = orderedIDs.firstIndex(of: id) else { return .list }
        if index + 1 < orderedIDs.count { return .open(orderedIDs[index + 1]) }
        if index > 0 { return .open(orderedIDs[index - 1]) }
        return .list
    }

    /// The row E in the list selects after marking `id` Done (without opening it): the
    /// `target` row, or none with the list preference or no rows left.
    static func listSelection(after id: String, in orderedIDs: [String], preference: AfterDonePreference) -> String? {
        if case let .open(next) = target(after: id, in: orderedIDs, preference: preference) { return next }
        return nil
    }

    /// The row the list's focus moves to when `id` leaves it by a removal that isn't Done
    /// (Trash, Spam, a move): the one after it, else the one before, whatever the Done
    /// preference says, so the focus stays where the user was rather than falling back to
    /// the first row.
    static func listNeighbor(after id: String, in orderedIDs: [String]) -> String? {
        listSelection(after: id, in: orderedIDs, preference: .next)
    }
}

/// Whether a conversation is Done, and where Not done (back to the account's Inbox) applies.
enum NotDone {
    /// Done: a copy in the account's archive (`\Archive`, or Gmail's All Mail) and none in its
    /// Inbox. Gmail keeps a message in INBOX in All Mail too, so an archive copy alone isn't Done.
    static func isDone(copyRoles: [MailboxFolder.Role?]) -> Bool {
        copyRoles.contains(.archive) && !copyRoles.contains(.inbox)
    }

    /// Whether the list shows Done conversations, so its rows offer Not done: the Done view,
    /// across accounts or for one, or an account's archive folder opened on its own.
    static func listsDoneRows(rowsSource: FolderRowsModel.Source?) -> Bool {
        switch rowsSource {
        case .done?: true
        case .folder(let folder)?: folder.role == .archive
        case .starred?, .muted?, .label?, nil: false
        }
    }

    /// A list row offers Not done only where the list shows Done conversations, and only
    /// while the row is Done: Gmail's All Mail, opened on its own, holds Inbox mail too.
    static func offersForListRow(rowsSource: FolderRowsModel.Source?, copyRoles: [MailboxFolder.Role?]) -> Bool {
        listsDoneRows(rowsSource: rowsSource) && isDone(copyRoles: copyRoles)
    }

    /// The open conversation offers Not done only while it is Done; from Sent, Trash, Junk or
    /// another folder it does nothing.
    static func offersForOpenConversation(copyRoles: [MailboxFolder.Role?]) -> Bool {
        isDone(copyRoles: copyRoles)
    }
}
