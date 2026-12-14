import Foundation
import PlainpostCore

/// A label's conversations from a Sync Node snapshot (a Node account's mail isn't in the store):
/// the same list the store's `labelListMessages` makes, by the label's title.
enum LabelMailbox {
    static func rows(from messages: [MessageSummary], title: String?, limit: Int) -> [MessageRowModel] {
        guard let title else { return [] }
        var seen = Set<String>()
        return messages
            .filter { message in
                !message.isDeleted && message.labels.contains(title)
                    && !MailMailboxFilter.isTrashOrJunk(message.mailboxPath)
            }
            .sorted { lhs, rhs in
                let (l, r) = (lhs.sentAt ?? .distantPast, rhs.sentAt ?? .distantPast)
                return l == r ? lhs.id.rawValue > rhs.id.rawValue : l > r
            }
            .filter { message in
                seen.insert(StarredMailbox.listGroupKey(
                    threadID: message.threadID, messageID: message.id, subject: message.subject
                )).inserted
            }
            .prefix(limit)
            .map(MessageRowModel.init(message:))
    }
}
