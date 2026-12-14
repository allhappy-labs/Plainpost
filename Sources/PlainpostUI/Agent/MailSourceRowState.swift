import Foundation
import PlainpostCore

/// What a message row the agent showed says once its message has left the folder it was shown
/// in: "Moved to Trash", "Moved to Archive", "Moved to <folder>", "Deleted", or "No longer
/// available" when the message is gone.
@MainActor
enum MailSourceRowState {
    /// Nil while the message is still in `shownIn`.
    static func label(shownIn: String, now message: MessageSummary?, backend: any MailAgentBackend) -> String? {
        guard let message else { return "No longer available" }
        if message.isDeleted { return "Moved to Trash" }
        guard message.mailboxPath.caseInsensitiveCompare(shownIn) != .orderedSame else { return nil }
        return label(movedTo: message.mailboxPath, messageID: message.id.rawValue, backend: backend)
    }

    /// The label for a message now in `path`, read against its account's folders.
    static func label(movedTo path: String, messageID: String, backend: any MailAgentBackend) -> String {
        let mailboxes = (try? backend.mailboxes(accountID: backend.accountID(for: MessageID(messageID)))) ?? []
        let mailbox = mailboxes.first { $0.path == path }
        // Its account's `\Trash` folder, or a Trash name when the folder list doesn't say.
        let isTrash = mailbox.map { TrashMailbox.isTrash(path: $0.path, specialUse: $0.specialUse, accountMailboxes: mailboxes) }
            ?? TrashMailbox.isTrashPath(path)
        if isTrash { return "Moved to Trash" }
        if ArchiveMailbox.isArchive(path: path, specialUse: mailbox?.specialUse, accountMailboxes: mailboxes) {
            return "Marked Done"
        }
        return "Moved to \(mailbox?.name ?? path.split(separator: "/").last.map(String.init) ?? path)"
    }

    /// Where the source reader's own action sent the message; nil for one that doesn't move it.
    static func label(after action: InboxMailAction, result: InboxMailActionResult?, messageID: String,
                      backend: any MailAgentBackend) -> String? {
        switch action {
        case .archive: "Marked Done"
        case .delete: "Moved to Trash"
        case .deletePermanently: "Deleted"
        case let .move(path), let .markAsJunk(path), let .markNotJunk(path): label(movedTo: result?.mailboxPath ?? path, messageID: messageID, backend: backend)
        case .markRead, .markUnread, .flag, .unflag: nil
        }
    }
}
