import Foundation
import PlainpostCore
import PlainpostProtocolTypes

/// The Lists requests (phase 5 plan, P5-r2): the list, selection, contact pane, Get Me To Zero and Unsubscribe reads.
/// The store's list methods and the inbox projection source both read through these, so a list is built once.
extension CoreReadClient {
    // MARK: Lists (MailboxPage)

    /// A path's messages across the accounts, newest first (`MailboxPage{list: mailbox}`), with the chips `triage` sets.
    public func mailboxList(
        path: String, accounts: MailboxAccountFilter, query: String, limit: Int, triage: CoreAPIV1.TriageContext? = nil
    ) throws -> [MailboxListMessage] {
        try mailboxPage(.init(
            list: .mailbox, path: path, accounts: CoreReadMapping.filter(accounts), query: Self.listQuery(query),
            limit: Self.listLimit(limit), triage: triage
        ))
    }

    public func mailboxListCount(path: String, accounts: MailboxAccountFilter, query: String) throws -> Int {
        try mailboxCount(.init(
            list: .mailbox, path: path, accounts: CoreReadMapping.filter(accounts), query: Self.listQuery(query), limit: 0
        ))
    }

    /// One account's folder, newest first.
    public func folderList(
        accountID: AccountID, path: String, limit: Int, triage: CoreAPIV1.TriageContext? = nil
    ) throws -> [MailboxListMessage] {
        try mailboxPage(.init(
            list: .folder, path: path, accountID: accountID.rawValue, accounts: CoreReadMapping.filter(.accounts([])),
            limit: Self.listLimit(limit), triage: triage
        ))
    }

    /// One account's folder (`list: folder`), for `MailboxRows{grouping: message}`: one row per message (its Inbox by
    /// conversation, #120). `unreadOnly`: the host shows only its unread rows (`unreadOnlyMember`).
    public static func folderQuery(
        accountID: AccountID, path: String, limit: Int, triage: CoreAPIV1.TriageContext? = nil, unreadOnly: Bool = false
    ) -> CoreAPIV1.MailboxQuery {
        .init(
            list: .folder, path: path, accountID: accountID.rawValue, accounts: CoreReadMapping.filter(.accounts([])),
            limit: listLimit(limit), triage: triage, unreadOnly: unreadOnlyMember(unreadOnly)
        )
    }

    /// `mailboxQuery.unreadOnly` for a folder-backed list (mailbox, folder, split, sent, done) the host shows only the
    /// unread rows of (the iPhone's Unread only): the core pages and cuts it by its folders' unread mail, the rows
    /// stay the same. Absent when off, so an unfiltered list's query is as it always was. Starred, Muted, labels and
    /// Contact ignore it, so their builders never set it.
    public static func unreadOnlyMember(_ unreadOnly: Bool) -> Bool? {
        unreadOnly ? true : nil
    }

    /// The Starred list (`list: flagged`, for `MailboxRows{grouping: newest}`): the accounts' starred messages wherever
    /// they are filed, without those whose own path is one of `excludedPaths`' (their account's Trash and Junk). An
    /// account with more paths than one entry holds takes several entries.
    public static func starredQuery(
        accounts: MailboxAccountFilter, excludedPaths: [AccountID: [String]], limit: Int,
        triage: CoreAPIV1.TriageContext? = nil
    ) -> CoreAPIV1.MailboxQuery {
        var entries: [CoreAPIV1.AccountPaths] = []
        for account in excludedPaths.keys.sorted(by: { $0.rawValue < $1.rawValue }) {
            let paths = Array(Set((excludedPaths[account] ?? []).filter { !$0.isEmpty })).sorted()
            for start in stride(from: 0, to: paths.count, by: CoreAPIV1.accountPathsPathsMaxItems) {
                entries.append(.init(
                    accountID: account.rawValue,
                    paths: Array(paths[start..<min(start + CoreAPIV1.accountPathsPathsMaxItems, paths.count)])
                ))
            }
        }
        return .init(
            list: .flagged, accounts: CoreReadMapping.filter(accounts), limit: listLimit(limit), triage: triage,
            excludedPaths: entries.isEmpty ? nil : entries
        )
    }

    /// The accounts' starred messages wherever they are filed, newest first.
    public func flaggedList(
        accounts: MailboxAccountFilter, limit: Int, triage: CoreAPIV1.TriageContext? = nil
    ) throws -> [MailboxListMessage] {
        try mailboxPage(.init(
            list: .flagged, accounts: CoreReadMapping.filter(accounts), limit: Self.listLimit(limit), triage: triage
        ))
    }

    /// The Direct accounts' Sent folders (each account's configured Sent folder, from the app DB), newest first.
    public func sentList(
        accounts: MailboxAccountFilter, sentMailboxes: [Account], query: String, limit: Int
    ) throws -> [MailboxListMessage] {
        try mailboxPage(Self.sentQuery(accounts: accounts, sentMailboxes: sentMailboxes, query: query, limit: limit))
    }

    public func sentListCount(accounts: MailboxAccountFilter, sentMailboxes: [Account], query: String) throws -> Int {
        try mailboxCount(Self.sentQuery(accounts: accounts, sentMailboxes: sentMailboxes, query: query, limit: 0))
    }

    /// The Done view: one row per Done conversation of the accounts' folders, newest first.
    public func doneList(paths: [DoneMailboxPaths], limit: Int) throws -> [MailboxListMessage] {
        guard let query = Self.doneQuery(paths: paths, limit: limit) else { return [] }
        return try mailboxPage(query)
    }

    /// The Done view's list (`list: done`) of the accounts' folders; nil without any.
    public static func doneQuery(paths: [DoneMailboxPaths], limit: Int, unreadOnly: Bool = false) -> CoreAPIV1.MailboxQuery? {
        guard !paths.isEmpty else { return nil }
        return .init(
            list: .done, accounts: CoreReadMapping.filter(.accounts([])),
            done: paths.map { .init(accountID: $0.accountID.rawValue, archive: $0.archive, excluded: $0.excluded, sent: $0.sent) },
            limit: listLimit(limit), unreadOnly: unreadOnlyMember(unreadOnly)
        )
    }

    /// A label's conversations outside Trash and Spam, one row each, in `accountIDs` (nil: every account).
    public func labelList(labelID: String, accountIDs: [AccountID]?, limit: Int) throws -> [MailboxListMessage] {
        guard let query = Self.labelQuery(labelID: labelID, accountIDs: accountIDs, limit: limit) else { return [] }
        return try mailboxPage(query)
    }

    /// A label's list (`list: label`) in `accountIDs` (nil: every account); nil when no account is asked for.
    public static func labelQuery(labelID: String, accountIDs: [AccountID]?, limit: Int) -> CoreAPIV1.MailboxQuery? {
        if let accountIDs, accountIDs.isEmpty { return nil }
        return .init(
            list: .label, accounts: CoreReadMapping.filter(accountIDs.map { .accounts(Set($0)) } ?? .all),
            limit: listLimit(limit), labelID: labelID
        )
    }

    /// The Muted view's list in one query (`list: muted` with `accountRoots`, C3): each account's thread mutes find
    /// only that account's mail. An account with more roots than one entry holds takes several entries (the core
    /// reads the pairs once each). Nil when no account has a root.
    public static func mutedQuery(accountRoots: [AccountID: [String]], limit: Int) -> CoreAPIV1.MailboxQuery? {
        var entries: [CoreAPIV1.AccountRoots] = []
        for account in accountRoots.keys.sorted(by: { $0.rawValue < $1.rawValue }) {
            let roots = Array(Set((accountRoots[account] ?? []).filter { !$0.isEmpty })).sorted()
            for start in stride(from: 0, to: roots.count, by: CoreAPIV1.accountRootsRootsMaxItems) {
                entries.append(.init(
                    accountID: account.rawValue,
                    roots: Array(roots[start..<min(start + CoreAPIV1.accountRootsRootsMaxItems, roots.count)])
                ))
            }
        }
        guard !entries.isEmpty else { return nil }
        return .init(
            list: .muted, accounts: CoreReadMapping.filter(.accounts(Set(entries.map { AccountID($0.accountID) }))),
            limit: listLimit(limit), accountRoots: entries
        )
    }

    /// The Inbox's list (`list: mailbox` of INBOX), with the chips `triage` sets.
    public static func inboxQuery(
        accounts: MailboxAccountFilter, query: String, limit: Int, triage: CoreAPIV1.TriageContext? = nil,
        unreadOnly: Bool = false
    ) -> CoreAPIV1.MailboxQuery {
        .init(
            list: .mailbox, path: "INBOX", accounts: CoreReadMapping.filter(accounts), query: listQuery(query),
            limit: listLimit(limit), triage: triage, unreadOnly: unreadOnlyMember(unreadOnly)
        )
    }

    /// The Muted view's conversations: the accounts' live mail naming one of the roots (as
    /// `MailRule.normalizedMessageID` writes them), one row per conversation.
    public func mutedList(rootMessageIDs: [String], accountIDs: [AccountID], limit: Int) throws -> [MailboxListMessage] {
        let roots = Array(Set(rootMessageIDs.filter { !$0.isEmpty })).sorted()
        guard !roots.isEmpty, !accountIDs.isEmpty else { return [] }
        var rows: [MailboxListMessage] = []
        // The roots go in chunks of the request's bound; each chunk's conversations are newest first, so the merge is.
        for start in stride(from: 0, to: roots.count, by: CoreAPIV1.mailboxQueryRootsMaxItems) {
            rows += try mailboxPage(.init(
                list: .muted, accounts: CoreReadMapping.filter(.accounts(Set(accountIDs))), limit: Self.listLimit(limit),
                roots: Array(roots[start..<min(start + CoreAPIV1.mailboxQueryRootsMaxItems, roots.count)])
            ))
        }
        guard roots.count > CoreAPIV1.mailboxQueryRootsMaxItems else { return rows }
        var seen = Set<MessageID>()
        return Array(rows.filter { seen.insert($0.id).inserted }.sorted(by: Self.newestFirst).prefix(max(limit, 1)))
    }

    /// The Contact pane's conversations with `address`: where they wrote, or the user (`ownAddresses`) wrote to them,
    /// one row each, its newest live message. Addresses compare as `EmailAddress.normalized`.
    public func contactList(
        address: String, ownAddresses: Set<String>, accountIDs: [AccountID], limit: Int,
        triage: CoreAPIV1.TriageContext? = nil
    ) throws -> [MailboxListMessage] {
        guard let query = Self.contactQuery(
            address: address, ownAddresses: ownAddresses, accountIDs: accountIDs, limit: limit, triage: triage
        ) else { return [] }
        return try mailboxPage(query)
    }

    /// The Contact pane's list (`list: contact`); nil without a person or an account.
    public static func contactQuery(
        address: String, ownAddresses: Set<String>, accountIDs: [AccountID], limit: Int,
        triage: CoreAPIV1.TriageContext? = nil
    ) -> CoreAPIV1.MailboxQuery? {
        let person = EmailAddress.normalized(address)
        let own = Set(ownAddresses.map(EmailAddress.normalized)).subtracting([person, ""]).sorted()
        guard !person.isEmpty, !accountIDs.isEmpty else { return nil }
        return .init(
            list: .contact, accounts: CoreReadMapping.filter(.accounts(Set(accountIDs))), limit: listLimit(limit),
            triage: triage, address: person, ownAddresses: own
        )
    }

    /// Every live message by id, without its account (at most the request's bound).
    public func smartInboxList() throws -> [MailboxListMessage] {
        try mailboxPage(.init(
            list: .smartInbox, accounts: CoreReadMapping.filter(.all), limit: CoreAPIV1.mailboxQueryLimitMaximum
        ))
    }

    // MARK: Selections

    /// `MailboxMessageIDs`: a folder's live message IDs (with `accountID`, that account's copies), by id.
    public func mailboxMessageIDs(path: String, accountID: AccountID?) throws -> [MessageID] {
        guard case .mailboxMessageIDsResult(let result) = try call(.mailboxMessageIDs(.init(
            path: path, accountID: accountID?.rawValue
        ))) else { throw ReadError.unexpectedResult }
        return result.messageIDs.map { MessageID($0) }
    }

    /// `InboxOlderThan`: Get Me To Zero's selection, newest first, each message with its conversation key.
    public func inboxOlderThan(
        cutoff: Date, keepUnread: Bool, keepStarred: Bool, accounts: MailboxAccountFilter
    ) throws -> [(id: MessageID, conversationKey: String)] {
        guard case .inboxOlderThanResult(let result) = try call(.inboxOlderThan(.init(
            cutoff: cutoff.timeIntervalSince1970, keepUnread: keepUnread, keepStarred: keepStarred,
            accounts: CoreReadMapping.filter(accounts)
        ))) else { throw ReadError.unexpectedResult }
        return result.messages.map { (MessageID($0.id), $0.conversationKey) }
    }

    /// `Correspondents`: the account's newest `scanLimit` live messages, newest first, as the correspondents' scan
    /// reads them.
    public func correspondentScan(accountID: AccountID, scanLimit: Int) throws -> [CoreAPIV1.CorrespondentMessage] {
        guard case .correspondentsResult(let result) = try call(.correspondents(.init(
            accountID: accountID.rawValue,
            scanLimit: min(max(scanLimit, 0), CoreAPIV1.correspondentsScanLimitMaximum)
        ))) else { throw ReadError.unexpectedResult }
        return result.messages
    }

    /// `ConversationSiblings`, before the host's Sync Node copy check.
    public func conversationSiblings(
        of messageIDs: [MessageID], in copies: ConversationCopies, leavingOut leftOut: ConversationLeftOut
    ) throws -> [MessageID: [ConversationSibling]] {
        let wire: CoreAPIV1.ConversationCopies
        switch copies {
        case let .mailbox(path, requireMember):
            wire = .init(kind: .mailbox, path: path, requireMember: requireMember)
        case .ownMailbox:
            wire = .init(kind: .ownMailbox)
        case let .done(paths, includingSent):
            wire = .init(
                kind: .done,
                done: paths.map { .init(accountID: $0.accountID.rawValue, archive: $0.archive, excluded: $0.excluded, sent: $0.sent) },
                includingSent: includingSent
            )
        }
        let left: CoreAPIV1.ConversationLeftOut? = leftOut.folders.isEmpty && leftOut.ownAddresses.isEmpty ? nil : .init(
            folders: leftOut.folders.sorted { $0.key.rawValue < $1.key.rawValue }
                .map { .init(accountID: $0.key.rawValue, paths: $0.value) },
            ownAddresses: leftOut.ownAddresses.sorted()
        )
        let ids = messageIDs.map(\.rawValue)
        var found: [MessageID: [ConversationSibling]] = [:]
        for start in stride(from: 0, to: ids.count, by: CoreAPIV1.conversationSiblingsMessageIDsMaxItems) {
            guard case .conversationSiblingsResult(let result) = try call(.conversationSiblings(.init(
                messageIDs: Array(ids[start..<min(start + CoreAPIV1.conversationSiblingsMessageIDsMaxItems, ids.count)]),
                copies: wire, leftOut: left
            ))) else { throw ReadError.unexpectedResult }
            for conversation in result.conversations {
                found[MessageID(conversation.messageID)] = conversation.siblings.map {
                    ConversationSibling(id: MessageID($0.id), mailboxPath: $0.mailboxPath)
                }
            }
        }
        return found
    }

    /// `UnsubscribeCandidates`: the mail from `address` in an Inbox of one of `accountIDs`, newest first, each with the
    /// account whose Inbox has it.
    public func unsubscribeCandidates(
        address: String, accountIDs: Set<AccountID>
    ) throws -> [(messageID: MessageID, accountID: AccountID)] {
        guard case .unsubscribeCandidatesResult(let result) = try call(.unsubscribeCandidates(.init(
            address: EmailAddress.normalized(address), accountIDs: accountIDs.map(\.rawValue).sorted()
        ))) else { throw ReadError.unexpectedResult }
        return result.messages.map { (MessageID($0.messageID), AccountID($0.accountID)) }
    }

    /// The Contact pane's attachment messages: the newest `limit` live messages of `accountIDs` from `address` that
    /// carry a stored attachment (`MessagesQuery{attachmentsFrom}`). The statement it replaced read no bcc.
    public func attachmentMessages(from address: String, accountIDs: [AccountID], limit: Int) throws -> [MessageSummary] {
        let sender = EmailAddress.normalized(address)
        guard !sender.isEmpty, !accountIDs.isEmpty else { return [] }
        return try messages(
            .init(kind: .attachmentsFrom, sender: sender, accountIDs: Set(accountIDs.map(\.rawValue)).sorted()),
            order: .newestFirst, limit: max(limit, 1)
        ).map { $0.withoutColumns(bcc: true) }
    }

    // MARK: Helpers

    static func listLimit(_ limit: Int) -> Int {
        min(max(limit, CoreAPIV1.mailboxQueryLimitMinimum), CoreAPIV1.mailboxQueryLimitMaximum)
    }

    static func listQuery(_ query: String) -> String? {
        let trimmed = query.trimmingCharacters(in: .whitespacesAndNewlines)
        return trimmed.isEmpty ? nil : trimmed
    }

    /// The Direct accounts' Sent folders (`list: sent`), for `MailboxRows{grouping: message}` too.
    public static func sentQuery(
        accounts: MailboxAccountFilter, sentMailboxes: [Account], query: String, limit: Int, unreadOnly: Bool = false
    ) -> CoreAPIV1.MailboxQuery {
        .init(
            list: .sent, accounts: CoreReadMapping.filter(accounts), query: listQuery(query),
            sentMailboxes: sentMailboxes.map { .init(accountID: $0.id.rawValue, path: $0.sentMailbox) },
            limit: listLimit(limit), unreadOnly: unreadOnlyMember(unreadOnly)
        )
    }

    static func newestFirst(_ a: MailboxListMessage, _ b: MailboxListMessage) -> Bool {
        switch (a.sentAt, b.sentAt) {
        case let (l?, r?) where l != r: return l > r
        case (nil, _?): return false
        case (_?, nil): return true
        default: return a.id.rawValue > b.id.rawValue
        }
    }
}
