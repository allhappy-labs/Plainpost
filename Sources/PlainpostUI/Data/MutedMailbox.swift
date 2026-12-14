import Foundation
import PlainpostCore

/// The Muted view's conversations from a Sync Node snapshot (a Node account's mail isn't in
/// the store): the same match the store's `messagesInThreads` makes.
enum MutedMailbox {
    /// One row per muted conversation, newest first. A message belongs to a muted thread when
    /// its Message-ID, In-Reply-To or References carry one of `roots` (normalized root
    /// Message-IDs).
    static func rows(from messages: [MessageSummary], roots: Set<String>, limit: Int) -> [MessageRowModel] {
        guard !roots.isEmpty else { return [] }
        func carriesRoot(_ message: MessageSummary) -> Bool {
            let ids = [message.rfcMessageID, message.inReplyTo].compactMap { $0 } + message.references
            return ids.contains { roots.contains(MailRule.normalizedMessageID($0)) }
        }
        var seen = Set<String>()
        return messages
            .filter { !$0.isDeleted && carriesRoot($0) }
            .sorted { lhs, rhs in
                let lhsDate = lhs.sentAt ?? .distantPast
                let rhsDate = rhs.sentAt ?? .distantPast
                return lhsDate == rhsDate ? lhs.id.rawValue > rhs.id.rawValue : lhsDate > rhsDate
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
