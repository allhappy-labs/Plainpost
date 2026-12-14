import Foundation
import PlainpostCore

/// One membership row of a message, as `SQLiteMailStore.localFolderUnreadCounts` reads it: the
/// folder it is listed in and the message's states the count looks at.
public struct FolderUnreadRow: Equatable, Sendable {
    public var messageID: MessageID
    public var mailboxPath: String
    public var isSeen: Bool
    public var isDeleted: Bool
    /// A pending Node bulk mail job hides the message (`node_bulk_hidden`).
    public var isHiddenByNodeBulkJob: Bool
    /// A rule this device runs (Skip Inbox, a mute, Move to Junk, a block) holds the message
    /// out of the Inbox: an unreleased `mail_rule_message_actions` row for one of
    /// `FolderUnread.inboxHoldingRuleActions`.
    public var isHeldOutOfInboxByRule: Bool

    public init(
        messageID: MessageID, mailboxPath: String, isSeen: Bool, isDeleted: Bool = false,
        isHiddenByNodeBulkJob: Bool = false, isHeldOutOfInboxByRule: Bool = false
    ) {
        self.messageID = messageID; self.mailboxPath = mailboxPath; self.isSeen = isSeen; self.isDeleted = isDeleted
        self.isHiddenByNodeBulkJob = isHiddenByNodeBulkJob; self.isHeldOutOfInboxByRule = isHeldOutOfInboxByRule
    }
}

/// Which rows count toward a folder's unread number. The Mailboxes list shows it for every folder but
/// the Inbox, which shows (and the app badge sums) its unread conversations instead
/// (`InboxProjectionSource.mailboxDirectory`). `countsTowardUnread` is the pure
/// twin of `condition(path:)` (`+SeedingReads`, DEBUG), the SQL `localFolderUnreadCounts` counts with; the
/// Protocol/unread-v1 vectors pin both (Tests/PlainpostDBTests/UnreadVectorTests.swift), and
/// the Node's twin is `unread.CountsTowardUnread` (Services/PlainpostGo/internal/node/unread).
///
/// A row counts when its message is unseen, not deleted and not hidden by a Node bulk mail job,
/// and, in the Inbox, not held out by a rule. Muted, snoozed, Trash and Junk mail counts like
/// any other in its own folder. An account the device keeps a window of shows the server's count
/// for a folder (a Sync Node's, or a Direct mailbox's STATUS UNSEEN), moved by local change (the
/// core's `FolderUnreadCounts`); its Inbox in the Mailboxes list and the badge count conversations
/// instead (`UnreadCounts`), the server's too.
public enum FolderUnread {
    /// The rule actions whose unreleased hold keeps a message out of the Inbox and its count.
    public static let inboxHoldingRuleActions: [MailRuleAction] = [.skipInbox, .moveToJunk]

    public static func countsTowardUnread(_ row: FolderUnreadRow) -> Bool {
        guard !row.isSeen, !row.isDeleted, !row.isHiddenByNodeBulkJob else { return false }
        return !(isInboxPath(row.mailboxPath) && row.isHeldOutOfInboxByRule)
    }

    /// Distinct counted messages per folder, keyed by `folderKey`. Every path a row names is a
    /// key, so a folder of read mail maps to 0. IMAP mailbox names are case-sensitive except
    /// INBOX (RFC 3501 §5.1), as on the Node (`unread.Counts`): `Work` and `WORK` are two
    /// folders, `inbox` and `Inbox` are the INBOX.
    public static func counts(_ rows: [FolderUnreadRow]) -> [String: Int] {
        var counted: [String: Set<MessageID>] = [:]
        for row in rows {
            let key = folderKey(row.mailboxPath)
            var messages = counted[key] ?? []
            if countsTowardUnread(row) { messages.insert(row.messageID) }
            counted[key] = messages
        }
        return counted.mapValues(\.count)
    }

    /// The folder a path names: the path itself, except INBOX in any (ASCII) case, which is
    /// `INBOX` (RFC 3501 §5.1). The SQL twin is `folderKeySQL(_:)`.
    public static func folderKey(_ path: String) -> String { isInboxPath(path) ? "INBOX" : path }

    /// `folderKey` in SQL, over a path expression. `upper` (ASCII only, as `isInboxPath`) and
    /// not `COLLATE NOCASE`: SQLite would carry that collation onto the CASE result, and GROUP BY
    /// would then merge `Work` and `WORK` again.
    package static func folderKeySQL(_ path: String) -> String {
        "CASE WHEN upper(\(path)) = 'INBOX' THEN 'INBOX' ELSE \(path) END"
    }

    /// `path` is the Inbox as SQLite's `= 'INBOX' COLLATE NOCASE` matches it (ASCII case only).
    static func isInboxPath(_ path: String) -> Bool { asciiLowercased(path) == "inbox" }

    private static func asciiLowercased(_ text: String) -> String {
        String(decoding: text.utf8.map { (65...90).contains($0) ? $0 + 32 : $0 }, as: UTF8.self)
    }
}
