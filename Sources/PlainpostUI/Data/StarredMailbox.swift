import Combine
import Foundation
import PlainpostCore

/// The Starred mailbox: starred (\\Flagged) conversations across every account, wherever
/// they are filed. Done (Archive) keeps a conversation's star, as in Superhuman, so it stays
/// here; Unstar, Delete and Mark as Spam take it off the list. Mail in Trash or Junk keeps
/// its star on the server but isn't listed.
enum StarredMailbox {
    /// One row per conversation, its newest starred message, newest first, from a Sync Node
    /// snapshot's messages (any order). Their folders' roles come from the folder names, as the
    /// Node gives no special-use flags with them. The store's Starred is the core's
    /// (`MailboxRows{list: flagged, grouping: newest}`, with the Trash and Junk paths
    /// `InboxProjectionRepository.starredExcludedPaths` names).
    static func rows(from messages: [MessageSummary], limit: Int) -> [MessageRowModel] {
        var seen = Set<String>()
        return messages
            .filter { $0.isFlagged && !$0.isDeleted }
            .sorted { lhs, rhs in
                let lhsDate = lhs.sentAt ?? .distantPast
                let rhsDate = rhs.sentAt ?? .distantPast
                return lhsDate == rhsDate ? lhs.id.rawValue > rhs.id.rawValue : lhsDate > rhsDate
            }
            .filter { isListed(MailboxDirectoryModel.role(path: $0.mailboxPath, specialUse: nil)) }
            .filter { seen.insert(listGroupKey(threadID: $0.threadID, messageID: $0.id, subject: $0.subject)).inserted }
            .prefix(limit)
            .map(MessageRowModel.init(message:))
    }

    /// Whether a mail action leaves a Starred row off the list until it reloads. Done and
    /// Move keep the star, so the row stays.
    static func hidesRow(after action: InboxMailAction) -> Bool {
        switch action {
        case .unflag, .delete, .deletePermanently, .markAsJunk: true
        case .archive, .move, .markNotJunk, .markRead, .markUnread, .flag: false
        }
    }

    private static func isListed(_ role: MailboxFolder.Role) -> Bool {
        role != .trash && role != .junk
    }

    /// The conversation grouping the inbox list uses (`MailThreading.listGroupKey`): the thread,
    /// or for a legacy UID thread its normalized subject.
    static func listGroupKey(threadID: ThreadID?, messageID: MessageID, subject: String) -> String {
        MailThreading.listGroupKey(threadID: threadID?.rawValue, messageID: messageID.rawValue, subject: subject)
    }
}

/// How many conversations Starred lists, for the Mailboxes row and the Mac sidebar, as
/// Snoozed and Scheduled count theirs. The count is the core's, however many pages Starred is (issue 108): it
/// never pages the rows to count them.
@MainActor
final class StarredCountModel: ObservableObject {
    @Published private(set) var count: Int?

    func reload(using load: () async throws -> Int) async {
        guard let total = try? await load(), !Task.isCancelled else { return }
        if count != total { count = total }
    }
}
