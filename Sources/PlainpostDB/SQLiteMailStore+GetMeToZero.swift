import Foundation
import PlainpostCore

/// What Get Me To Zero marks Done: every Inbox message of the chosen conversations, newest
/// first, and how many conversations that is (what the sheet and toast count).
public struct InboxOlderThanSelection: Equatable, Sendable {
    public let messageIDs: [MessageID]
    public let conversationCount: Int
    /// Each message's conversation, so the toast, the progress line and a failure count
    /// conversations.
    public let conversationKeys: [MessageID: String]

    public init(messageIDs: [MessageID], conversationCount: Int, conversationKeys: [MessageID: String] = [:]) {
        self.messageIDs = messageIDs
        self.conversationCount = conversationCount
        self.conversationKeys = conversationKeys
    }
}

/// Which of a conversation's messages a removal takes along with the one it names.
public enum ConversationCopies: Equatable, Sendable {
    /// Those in this folder. `requireMember`: a message that isn't in the folder itself takes
    /// nothing along (a list row shown from elsewhere); the reader, showing the whole
    /// conversation, passes false.
    case mailbox(String, requireMember: Bool)
    /// Those in the mailbox the message itself is in (its Inbox copy, else where it is filed):
    /// a list that isn't one mailbox, such as Starred.
    case ownMailbox
    /// The account's Done ones: a copy in its archive and none in an excluded folder.
    /// `includingSent: false` leaves out sent mail, which never belonged in the Inbox.
    case done([DoneMailboxPaths], includingSent: Bool)
}

/// A message taken along with a row, and the copy of it that was matched, which is the one
/// the action must name: a message can also have copies elsewhere.
public struct ConversationSibling: Equatable, Sendable {
    public let id: MessageID
    public let mailboxPath: String

    public init(id: MessageID, mailboxPath: String) {
        self.id = id
        self.mailboxPath = mailboxPath
    }
}

/// What a removal never takes along, whichever copies it asked for: messages with a copy in one
/// of their account's `folders` (Drafts; Sent for Spam) or sent from one of `ownAddresses` (Spam).
public struct ConversationLeftOut: Equatable, Sendable {
    public let folders: [AccountID: [String]]
    public let ownAddresses: Set<String>

    public init(folders: [AccountID: [String]] = [:], ownAddresses: Set<String> = []) {
        self.folders = folders
        self.ownAddresses = ownAddresses
    }
}

extension SQLiteMailStore {
    /// The other messages of each message's conversation that `copies` names, as the list groups
    /// them, in the message's own account: what a removal takes along with a row. One read for
    /// the whole set (`ConversationSiblings`); run it off the main thread (a legacy thread groups by subject).
    public func conversationSiblings(
        of messageIDs: [MessageID], in copies: ConversationCopies, leavingOut leftOut: ConversationLeftOut = ConversationLeftOut()
    ) throws -> [MessageID: [ConversationSibling]] {
        guard !messageIDs.isEmpty else { return [:] }
        let found = try coreReads().conversationSiblings(of: messageIDs, in: copies, leavingOut: leftOut)
        return found.compactMapValues { siblings in
            let actable = siblings.filter { nodeActsOnCopy(of: $0.id, in: $0.mailboxPath) }
            return actable.isEmpty ? nil : actable
        }
    }

    /// The Sync Node's intents name a message, not a copy: it acts on the one `membership(for:)`
    /// picks, and naming another is refused. A message whose picked copy is elsewhere can't be
    /// taken along from `path`: the action would refuse it and stop the rest of its conversation,
    /// or take a copy it never meant to.
    private func nodeActsOnCopy(of messageID: MessageID, in path: String) -> Bool {
        guard path.caseInsensitiveCompare("INBOX") != .orderedSame,
              let account = accountID(forMessageID: messageID),
              (try? mailSource(accountID: account).kind) == .nodeBacked else { return true }
        return (try? membership(for: messageID).mailboxPath.caseInsensitiveCompare(path)) == .orderedSame
    }

    /// Get Me To Zero's selection (spec §5.8): the Inbox conversations, in every split and under
    /// `accountFilter`, whose newest Inbox message was sent before `cutoff`. `keepUnread` keeps
    /// a conversation with any unread Inbox message; `keepStarred` one with any starred one.
    /// The Inbox is the list's (memberships, the accounts, rule-skipped mail left out), grouped
    /// into conversations as the list groups them (`InboxOlderThan`), so a conversation with a
    /// reply inside the window stays whole.
    public func inboxMessageIDs(
        olderThan cutoff: Date,
        keepUnread: Bool,
        keepStarred: Bool,
        accountFilter: MailboxAccountFilter
    ) throws -> InboxOlderThanSelection {
        let rows = try coreReads().inboxOlderThan(
            cutoff: cutoff, keepUnread: keepUnread, keepStarred: keepStarred, accounts: accountFilter
        )
        let keys = Dictionary(rows.map { ($0.id, $0.conversationKey) }, uniquingKeysWith: { first, _ in first })
        return InboxOlderThanSelection(
            messageIDs: rows.map(\.id), conversationCount: Set(keys.values).count, conversationKeys: keys
        )
    }
}
