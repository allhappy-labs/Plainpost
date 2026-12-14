import Foundation
import PlainpostCore
import PlainpostProtocolTypes

// List, conversation, count and correspondent reads of the store, through the core's Lists requests (phase 5 plan,
// P5-r2; `CoreReadClient+Lists.swift`). The SQL they replaced is the core's (`query_lists.go`, `query_mailbox.go`),
// pinned row for row by `query-fixture-lists-*` and P4's `query-fixture-*`.

extension SQLiteMailStore {
    /// The people one account has mailed with, newest first: the sender of each received
    /// message and the To and Cc recipients of each sent one, where mail from any of
    /// `ownAddresses` counts as sent. Reads the account's newest `scanLimit` messages that
    /// aren't deleted or in a junk folder. Addresses compare ignoring case, own addresses
    /// never appear, and an address keeps the newest name any scanned message gives it.
    /// Legacy rows without an account belong to their thread's account.
    public func recentCorrespondents(
        accountID: AccountID,
        ownAddresses: Set<String>,
        scanLimit: Int = 2000,
        limit: Int = 200
    ) throws -> [Correspondent] {
        try correspondentHistory(
            accountID: accountID, ownAddresses: ownAddresses, scanLimit: scanLimit, limit: limit
        ).correspondents
    }

    /// `recentCorrespondents`, plus the groups of people the same scanned messages went
    /// between (see `CorrespondentHistory`), read in the one pass.
    public func correspondentHistory(
        accountID: AccountID,
        ownAddresses: Set<String>,
        scanLimit: Int = 2000,
        limit: Int = 200
    ) throws -> CorrespondentHistory {
        try Self.correspondentHistory(
            of: coreReads().correspondentScan(accountID: accountID, scanLimit: scanLimit),
            ownAddresses: ownAddresses, limit: limit
        )
    }

    /// The correspondents of a scan (`Correspondents`): junk folders left out, then Swift's collector.
    package static func correspondentHistory(
        of scan: [CoreAPIV1.CorrespondentMessage], ownAddresses: Set<String>, limit: Int
    ) -> CorrespondentHistory {
        var collector = Correspondent.Collector(ownAddresses: ownAddresses)
        for message in scan where !isJunkMailboxPath(message.mailboxPath) {
            collector.note(
                from: message.from,
                name: message.fromDisplayName,
                recipients: (message.to.split(separator: "\n") + message.cc.split(separator: "\n")).map(String.init),
                sentAt: message.sentAt.map(Date.init(timeIntervalSince1970:))
            )
        }
        return collector.history(limit: limit)
    }

    /// Whether a folder's last path component names it junk ("Junk", "[Gmail]/Spam").
    private static func isJunkMailboxPath(_ path: String) -> Bool {
        let name = path.split(whereSeparator: { $0 == "/" || $0 == "." }).last.map(String.init) ?? path
        return ["junk", "spam", "junk e-mail", "junk email", "bulk mail"].contains(name.lowercased())
    }

    /// A folder's messages, newest first, as many as one list request reads.
    public func mailboxListMessages(inMailboxPath mailboxPath: String) throws -> [MailboxListMessage] {
        try mailboxListMessages(inMailboxPath: mailboxPath, limit: CoreAPIV1.mailboxQueryLimitMaximum, query: "")
    }

    /// A folder's live message IDs (`MailboxMessageIDs`), by id.
    public func mailboxListMessageIDs(inMailboxPath mailboxPath: String) throws -> [MessageID] {
        try coreReads().mailboxMessageIDs(path: mailboxPath, accountID: nil)
    }

    public func mailboxListMessageIDs(
        accountID: AccountID,
        inMailboxPath mailboxPath: String
    ) throws -> [MessageID] {
        try coreReads().mailboxMessageIDs(path: mailboxPath, accountID: accountID)
    }

    public func mailboxListMessages(
        inMailboxPath mailboxPath: String,
        accountID: AccountID? = nil,
        limit: Int,
        query: String
    ) throws -> [MailboxListMessage] {
        try mailboxListMessages(
            inMailboxPath: mailboxPath, accountFilter: MailboxAccountFilter(accountID), limit: limit, query: query
        )
    }

    /// `split` narrows the Inbox to one split tab (`MailboxPage{list: split}`); All, and other folders, ignore it. Rows carry
    /// their reminder chip.
    public func mailboxListMessages(
        inMailboxPath mailboxPath: String,
        accountFilter: MailboxAccountFilter,
        limit: Int,
        query: String,
        split: InboxSplitID? = nil
    ) throws -> [MailboxListMessage] {
        // All is the plain Inbox: no triage.
        if let split, split != .all, mailboxPath.caseInsensitiveCompare("INBOX") == .orderedSame {
            return try inboxSplitListMessages(accountFilter: accountFilter, limit: max(limit, 1), query: query, split: split)
        }
        return try coreReads().mailboxList(
            path: mailboxPath, accounts: accountFilter, query: query, limit: limit, triage: listChipContext()
        )
    }

    /// One account folder's messages, newest first, with their reminder chips.
    public func folderListMessages(accountID: AccountID, mailboxPath: String, limit: Int) throws -> [MailboxListMessage] {
        try coreReads().folderList(accountID: accountID, path: mailboxPath, limit: limit, triage: listChipContext())
    }

    /// The starred (\\Flagged) messages of the filtered accounts, newest first, wherever they
    /// are filed: the Starred mailbox. `messages.is_flagged` says whether any copy is flagged.
    public func flaggedListMessages(accountFilter: MailboxAccountFilter, limit: Int) throws -> [MailboxListMessage] {
        try coreReads().flaggedList(accounts: accountFilter, limit: limit, triage: listChipContext())
    }

    /// The Done view: the accounts' conversations with a copy in their archive, none of whose
    /// live messages has a copy in an excluded folder (Inbox, Junk, Trash), and which aren't
    /// sent mail alone; newest first, one row per conversation (its newest archived message).
    /// A message is sent mail when it has a copy in the account's Sent folder; Gmail also files
    /// it in All Mail, so a thread counts once one of its live messages has copies only outside
    /// Sent. A message with no thread is its own conversation.
    public func doneListMessages(paths: [DoneMailboxPaths], limit: Int) throws -> [MailboxListMessage] {
        guard !paths.isEmpty else { return [] }
        return try coreReads().doneList(paths: paths, limit: limit)
    }

    /// The Muted view's conversations: the live messages of `accountIDs` whose normalized
    /// Message-ID, In-Reply-To or References carry one of `rootMessageIDs` (a muted thread's
    /// root, as `MailRule.normalizedMessageID` writes it), newest first, one row per
    /// conversation (its newest matching message). A message with no thread is its own.
    public func messagesInThreads(rootMessageIDs: [String], accountIDs: [AccountID], limit: Int) throws -> [MailboxListMessage] {
        guard rootMessageIDs.contains(where: { !$0.isEmpty }), !accountIDs.isEmpty else { return [] }
        return try coreReads().mutedList(rootMessageIDs: rootMessageIDs, accountIDs: accountIDs, limit: limit)
    }

    /// A label's conversations: one row per conversation (its newest labelled message), newest
    /// first, in every mailbox but Trash and Spam, in `accountIDs` (nil for every account).
    public func labelListMessages(labelID: String, accountIDs: [AccountID]?, limit: Int) throws -> [MailboxListMessage] {
        if let accountIDs, accountIDs.isEmpty { return [] }
        return try coreReads().labelList(labelID: labelID, accountIDs: accountIDs, limit: limit)
    }

    /// The Contact pane's conversations with a person: those of `accountIDs` where they wrote
    /// a live message, or where the user (a message from one of `ownAddresses`) wrote to them in
    /// To or Cc. Newest first by each conversation's newest live message, which is the row.
    /// Addresses compare as `EmailAddress.normalized`. A message with no thread is its own.
    public func conversationsWith(
        address: String, ownAddresses: Set<String> = [], accountIDs: [AccountID], limit: Int
    ) throws -> [MailboxListMessage] {
        guard !EmailAddress.normalized(address).isEmpty, !accountIDs.isEmpty else { return [] }
        return try coreReads().contactList(
            address: address, ownAddresses: ownAddresses, accountIDs: accountIDs, limit: limit, triage: listChipContext()
        )
    }

    /// The Contact pane's attachments: the newest `limit` live messages of `accountIDs` from
    /// `address` that carry a stored attachment, newest first.
    public func recentAttachmentMessages(from address: String, accountIDs: [AccountID], limit: Int) throws -> [MessageSummary] {
        guard !EmailAddress.normalized(address).isEmpty, !accountIDs.isEmpty else { return [] }
        return try coreReads().attachmentMessages(from: address, accountIDs: accountIDs, limit: limit)
    }

    /// A Sent row belongs to the account whose configured Sent mailbox owns
    /// its membership. Matching a path alone can cross accounts or display a
    /// local copy after that account has moved to Node ownership.
    public func sentMailboxListMessages(
        accountID: AccountID? = nil,
        limit: Int,
        query: String
    ) throws -> [MailboxListMessage] {
        try sentMailboxListMessages(accountFilter: MailboxAccountFilter(accountID), limit: limit, query: query)
    }

    public func sentMailboxListMessages(
        accountFilter: MailboxAccountFilter,
        limit: Int,
        query: String
    ) throws -> [MailboxListMessage] {
        try coreReads().sentList(accounts: accountFilter, sentMailboxes: readAccounts(), query: query, limit: limit)
    }

    public func sentMailboxListMessageCount(accountID: AccountID? = nil, query: String) throws -> Int {
        try sentMailboxListMessageCount(accountFilter: MailboxAccountFilter(accountID), query: query)
    }

    public func sentMailboxListMessageCount(accountFilter: MailboxAccountFilter, query: String) throws -> Int {
        try coreReads().sentListCount(accounts: accountFilter, sentMailboxes: readAccounts(), query: query)
    }

    public func mailboxListMessageCount(
        inMailboxPath mailboxPath: String,
        accountID: AccountID? = nil,
        query: String
    ) throws -> Int {
        try mailboxListMessageCount(inMailboxPath: mailboxPath, accountFilter: MailboxAccountFilter(accountID), query: query)
    }

    /// `split` narrows the Inbox to one split tab (`MailboxCount{list: split}`); All, and other folders, ignore it.
    public func mailboxListMessageCount(
        inMailboxPath mailboxPath: String,
        accountFilter: MailboxAccountFilter,
        query: String,
        split: InboxSplitID? = nil
    ) throws -> Int {
        if let split, split != .all, mailboxPath.caseInsensitiveCompare("INBOX") == .orderedSame {
            return try inboxSplitMessageCount(accountFilter: accountFilter, query: query, split: split)
        }
        return try coreReads().mailboxListCount(path: mailboxPath, accounts: accountFilter, query: query)
    }

    public func mailboxUnreadConversationCounts(
        inMailboxPath mailboxPath: String,
        accountID: AccountID? = nil,
        query: String
    ) throws -> MailboxUnreadConversationCounts {
        try mailboxUnreadConversationCounts(
            inMailboxPath: mailboxPath, accountFilter: MailboxAccountFilter(accountID), query: query
        )
    }

    /// The list's conversations with an unread message (`UnreadCounts`).
    public func mailboxUnreadConversationCounts(
        inMailboxPath mailboxPath: String,
        accountFilter: MailboxAccountFilter,
        query: String
    ) throws -> MailboxUnreadConversationCounts {
        MailboxUnreadConversationCounts(total: try coreReads().unreadConversations(
            path: mailboxPath, accounts: accountFilter, query: query.trimmingCharacters(in: .whitespacesAndNewlines)
        ))
    }

    /// Every live message by id, without its account (`MailboxPage{list: smartInbox}`).
    public func smartInboxListMessages() throws -> [MailboxListMessage] {
        try coreReads().smartInboxList()
    }

    /// The triage context a list that shows the reminder chip sends (the core reads its stored unseen returns), none
    /// when no return is unseen (the usual case).
    package func listChipContext() throws -> CoreAPIV1.TriageContext? {
        try hasUnseenReminderReturns() ? try reminderChipContext() : nil
    }
}
