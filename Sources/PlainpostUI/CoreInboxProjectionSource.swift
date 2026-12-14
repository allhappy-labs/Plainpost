import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostProtocolTypes

/// The inbox projection's reads (phase 4 plan, "InboxProjectionSource in phase 4"; P4-e1, P5-r2): every list, count,
/// conversation and reader read through the core's requests, on the host's reader (`core`, else the store's own,
/// `SQLiteMailStore.coreReads()`). The scope (which accounts a read covers: one, every explicit Direct account, or
/// all) and the bookkeeping reads (accounts, sources, approvals, the Node intent journal) stay here, over the app DB.
///
/// The reminder chip comes from the core: a list that shows it sends the unseen returns as its query's triage
/// context (P5-T2a), as a split tab sends the whole context.
struct CoreInboxProjectionSource: InboxProjectionSource, @unchecked Sendable {
    /// `deviceDirect` reads every account whose source is an explicit `.direct`, as of each
    /// read: the device-wide runtime's projection.
    enum Scope { case deviceDirect }

    let store: SQLiteMailStore
    let accountID: AccountID?
    let isDeviceDirect: Bool
    private let explicitCore: CoreReadClient?

    init(store: SQLiteMailStore, accountID: AccountID? = nil, core: CoreReadClient? = nil) {
        self.store = store
        self.accountID = accountID
        self.isDeviceDirect = false
        self.explicitCore = core
    }

    init(store: SQLiteMailStore, scope: Scope, core: CoreReadClient? = nil) {
        self.store = store
        self.accountID = nil
        self.isDeviceDirect = true
        self.explicitCore = core
    }

    /// The reader every read goes through: the host's, else the store's (which refuses without one).
    private var core: CoreReadClient {
        get throws { try explicitCore ?? store.coreReads() }
    }

    // MARK: Scope

    /// The accounts a read covers: one, every Direct account, or all.
    /// A device-wide source over a store with no accounts yet reads it all, as an unscoped
    /// runtime does: there is no Sync Node account's mail to keep out.
    var accountFilter: MailboxAccountFilter {
        if isDeviceDirect, !store.accounts.isEmpty {
            return .accounts(DeviceMailScope.current(in: store).accountIDs)
        }
        return MailboxAccountFilter(accountID)
    }

    /// Whether `owner` is one of the accounts this source reads.
    func covers(_ owner: AccountID) -> Bool {
        if isDeviceDirect, !store.accounts.isEmpty {
            return DeviceMailScope.current(in: store).accountIDs.contains(owner)
        }
        return accountID == nil || owner == accountID
    }

    func readAuthority() throws -> InboxReadAuthority {
        if isDeviceDirect {
            return InboxReadAuthority(accountID: nil, source: nil, deviceDirect: DeviceMailScope.current(in: store))
        }
        let accounts = try store.readAccounts()
        guard let accountID else { return InboxReadAuthority(accountID: nil, source: nil) }
        guard accounts.contains(where: { $0.id == accountID }) else { throw InboxProjectionReadError.sourceChanged }
        let source = try store.mailSource(accountID: accountID)
        return InboxReadAuthority(accountID: accountID, source: source)
    }

    func waitingMessageIDs(_ messageIDs: [MessageID]) throws -> Set<MessageID> {
        try store.mailIntentsWaitingForNode(messageIDs: messageIDs)
    }

    func notificationMessageIDs(after: MessageID?, limit: Int) throws -> [MessageID] {
        try store.notificationMessageIDs(accountFilter: accountFilter, after: after, limit: limit)
    }

    func notificationMessageAccountID(_ messageID: MessageID) throws -> AccountID? {
        try store.notificationMessageAccountID(messageID)
    }

    func accounts() throws -> [Account] {
        let filter = accountFilter
        return try store.readAccounts().filter { account in
            if case .accounts(let ids) = filter { return ids.contains(account.id) }
            return true
        }
    }

    func pendingApprovalCount() throws -> Int {
        try store.approvalQueueRequests.filter { request in
            guard request.status == .pending else { return false }
            let draft = try store.draft(id: request.draftID)
            return covers(draft.accountID)
        }.count
    }

    /// The thread mutes' roots, by account: the core's `RuleIndex` over the app DB's rules (P5-T2b).
    func mutedThreadRoots() throws -> [AccountID: [String]] {
        try store.mutedThreadRoots()
    }

    // MARK: Lists and counts

    /// A split tab (`MailboxPage{list: split}`) with the context read now.
    private func splitQuery(
        split: InboxSplitID, accounts: MailboxAccountFilter, query text: String, limit: Int, unreadOnly: Bool = false
    ) throws -> CoreAPIV1.MailboxQuery {
        try store.splitQuery(
            accountFilter: accounts, query: text.trimmingCharacters(in: .whitespacesAndNewlines), split: split,
            limit: max(limit, 1), unreadOnly: unreadOnly
        )
    }

    func mailboxRows(
        query text: String, split: InboxSplitID?, unreadOnly: Bool, after cursor: String?, limit: Int
    ) throws -> MailRowsPage {
        // All is the plain Inbox (no triage), read as the Inbox without tabs is.
        let split = split == .all ? nil : split
        let query = try split.map {
            try splitQuery(split: $0, accounts: accountFilter, query: text, limit: limit, unreadOnly: unreadOnly)
        } ?? CoreReadClient.inboxQuery(
            accounts: accountFilter, query: text, limit: limit, triage: store.listChipContext(), unreadOnly: unreadOnly
        )
        return try rows(query, after: cursor)
    }

    /// One `MailboxRows` page as the apps' rows: conversations, or with `grouping` messages (#97). The last page
    /// carries the list's older mail with the query that loads it (scroll past the window).
    private func rows(
        _ query: CoreAPIV1.MailboxQuery?, after cursor: String?, grouping: CoreAPIV1.MailboxRowsGrouping? = nil
    ) throws -> MailRowsPage {
        guard let query else { return .empty }
        let page = try core.mailboxRowsPage(query, after: cursor, grouping: grouping)
        return MailRowsPage(
            rows: page.rows.map(MessageRowModel.init(row:)), next: page.next, older: ListOlderMail(page.older, query: query)
        )
    }

    func mailboxListMessageCount(query text: String, split: InboxSplitID?) throws -> Int {
        if let split, split != .all { return try core.mailboxCount(splitQuery(split: split, accounts: accountFilter, query: text, limit: 0)) }
        return try core.mailboxListCount(path: "INBOX", accounts: accountFilter, query: text)
    }

    func inboxSplitRows(
        accountID requested: AccountID, split: InboxSplitID, unreadOnly: Bool, after cursor: String?, limit: Int
    ) throws -> MailRowsPage {
        guard covers(requested) else { return .empty }
        // All is the account's plain Inbox folder, one row per conversation as the folder reads it.
        if split == .all {
            return try folderRows(accountID: requested, path: "INBOX", unreadOnly: unreadOnly, after: cursor, limit: limit)
        }
        // Conversations, as the All-accounts Inbox's split tabs (#120).
        return try rows(
            splitQuery(split: split, accounts: .accounts([requested]), query: "", limit: limit, unreadOnly: unreadOnly),
            after: cursor
        )
    }

    func folderRows(
        accountID requested: AccountID, path: String, unreadOnly: Bool, after cursor: String?, limit: Int
    ) throws -> MailRowsPage {
        guard covers(requested) else { return .empty }
        return try rows(
            CoreReadClient.folderQuery(
                accountID: requested, path: path, limit: limit, triage: store.listChipContext(), unreadOnly: unreadOnly
            ),
            after: cursor, grouping: MailRowsPage.groupsConversations(folder: path) ? nil : .message
        )
    }

    func starredRows(
        accountID requested: AccountID?, excludedPaths: [AccountID: [String]], after cursor: String?, limit: Int
    ) throws -> MailRowsPage {
        let accounts: MailboxAccountFilter
        if let requested {
            guard covers(requested) else { return .empty }
            accounts = .accounts([requested])
        } else {
            accounts = accountFilter
        }
        return try rows(
            CoreReadClient.starredQuery(
                accounts: accounts, excludedPaths: excludedPaths.filter { covers($0.key) }, limit: limit,
                triage: store.listChipContext()
            ),
            after: cursor, grouping: .newest
        )
    }

    func starredCount(accountID requested: AccountID?, excludedPaths: [AccountID: [String]]) throws -> Int {
        let accounts: MailboxAccountFilter
        if let requested {
            guard covers(requested) else { return 0 }
            accounts = .accounts([requested])
        } else {
            accounts = accountFilter
        }
        return try core.mailboxCount(CoreReadClient.starredQuery(
            accounts: accounts, excludedPaths: excludedPaths.filter { covers($0.key) }, limit: 1
        ))
    }

    func sentRows(query text: String, unreadOnly: Bool, after cursor: String?, limit: Int) throws -> MailRowsPage {
        try rows(
            CoreReadClient.sentQuery(
                accounts: accountFilter, sentMailboxes: store.readAccounts(), query: text, limit: limit, unreadOnly: unreadOnly
            ),
            after: cursor, grouping: .message
        )
    }

    func mailboxUnreadConversationCounts(query text: String) throws -> MailboxUnreadConversationCounts {
        MailboxUnreadConversationCounts(total: try core.unreadConversations(
            path: "INBOX", accounts: accountFilter, query: text.trimmingCharacters(in: .whitespacesAndNewlines)
        ))
    }

    func doneRows(paths: [DoneMailboxPaths], unreadOnly: Bool, after cursor: String?, limit: Int) throws -> MailRowsPage {
        try rows(
            CoreReadClient.doneQuery(paths: paths.filter { covers($0.accountID) }, limit: limit, unreadOnly: unreadOnly),
            after: cursor
        )
    }

    func mutedRows(accountRoots: [AccountID: [String]], after cursor: String?, limit: Int) throws -> MailRowsPage {
        try rows(CoreReadClient.mutedQuery(accountRoots: accountRoots.filter { covers($0.key) }, limit: limit), after: cursor)
    }

    func labelRows(labelID: String, accountIDs: [AccountID]?, after cursor: String?, limit: Int) throws -> MailRowsPage {
        try rows(CoreReadClient.labelQuery(labelID: labelID, accountIDs: accountIDs?.filter(covers), limit: limit), after: cursor)
    }

    func contactRows(
        address: String, ownAddresses: Set<String>, accountIDs: [AccountID], after cursor: String?, limit: Int
    ) throws -> MailRowsPage {
        let accounts = accountIDs.filter(covers)
        guard !EmailAddress.normalized(address).isEmpty, !accounts.isEmpty else { return .empty }
        return try rows(CoreReadClient.contactQuery(
            address: address, ownAddresses: ownAddresses, accountIDs: accounts, limit: limit,
            triage: store.listChipContext()
        ), after: cursor)
    }

    func recentAttachmentMessages(from address: String, accountIDs: [AccountID], limit: Int) throws -> [MessageSummary] {
        // Only Direct accounts' attachments are listed, so Node mirror mail must not take the limit.
        let direct = accountIDs.filter { covers($0) && (try? store.mailSource(accountID: $0).kind) == .direct }
        return try core.attachmentMessages(from: address, accountIDs: direct, limit: limit)
    }

    func mailboxes(limit: Int) throws -> [Mailbox] {
        try core.mailboxes(accounts: accountFilter, limit: limit)
    }

    func folderUnreadCounts(accountID requested: AccountID) throws -> [String: Int] {
        guard covers(requested) else { return [:] }
        return try core.folderUnreadCounts(accountID: requested)
    }

    func folderPaths(accountID requested: AccountID) throws -> Set<String> {
        guard covers(requested) else { return [] }
        return try core.folderPaths(accountID: requested)
    }

    /// Each Sync Node's part of the Inbox count, by lowercase Node ID: the number a push from it badges
    /// (`NotificationBadgeLedger`).
    func inboxNodeParts() throws -> [String: Int] {
        try core.inboxNodeParts(accounts: accountFilter)
    }

    func inboxUnreadConversations(accountID requested: AccountID) throws -> Int? {
        guard covers(requested) else { return nil }
        return try core.unreadConversations(path: "INBOX", accounts: .accounts([requested]), query: "")
    }

    func recentCorrespondents(accountID requested: AccountID, ownAddresses: Set<String>) throws -> [Correspondent] {
        try correspondentHistory(accountID: requested, ownAddresses: ownAddresses).correspondents
    }

    func correspondentHistory(accountID requested: AccountID, ownAddresses: Set<String>) throws -> CorrespondentHistory {
        guard covers(requested) else { return .empty }
        return SQLiteMailStore.correspondentHistory(
            of: try core.correspondentScan(accountID: requested, scanLimit: 2000), ownAddresses: ownAddresses, limit: 200
        )
    }

    // MARK: Conversation and reader

    func completeConversation(containing messageID: MessageID) throws -> [MessageSummary] {
        // The core's scope is the source's filter: `.all` exactly when a message no account holds may be read.
        try core.threadDetail(messageID: messageID, scope: accountFilter)
    }

    func conversationWithDrafts(containing messageID: MessageID) throws -> (messages: [MessageSummary], drafts: [ThreadServerDraft]) {
        try core.threadDetailWithDrafts(messageID: messageID, scope: accountFilter)
    }

    func attachments(for message: MessageSummary) throws -> [MailAttachment] {
        let core = try core
        guard let owner = try core.messageAccount(message.id), covers(owner) else { return [] }
        let generation = try core.mailSource(accountID: owner).generation
        return try core.attachments(messageID: message.id).map { metadata in
            DirectIncomingAttachmentID(
                accountID: owner, messageID: message.id, partPath: metadata.partPath, sourceGeneration: generation
            ).attachment(for: metadata)
        }
    }

    /// One `ConversationOpen` (client-runtime C2), plus a `MessageBody` per body over 64 KiB of the messages the
    /// reader lands on (`ConversationOpenPolicy.bodiesReadAtOpen`); the rest read theirs when the reader scrolls to
    /// them (`messageBodies`). The owner and its source generation stamp the attachments' IDs, as `attachments(for:)` does.
    func openConversation(containing messageID: MessageID) throws -> OpenedInboxConversation {
        let opened = try core.openConversation(messageID: messageID, scope: accountFilter) { conversation in
            ConversationOpenPolicy.bodiesReadAtOpen(of: conversation, opening: messageID)
        }
        return OpenedInboxConversation(
            owner: opened.owner,
            messages: opened.messages.map { message in
                .init(summary: message.summary, unreadBodyParts: message.unreadBodyParts, attachments: opened.owner.map { owner in
                    message.attachments.map { metadata in
                        DirectIncomingAttachmentID(
                            accountID: owner, messageID: message.summary.id, partPath: metadata.partPath,
                            sourceGeneration: opened.sourceGeneration
                        ).attachment(for: metadata)
                    }
                } ?? [])
            },
            drafts: opened.drafts,
            thread: opened.thread
        )
    }

    func messageBodies(messageID: MessageID, parts: [CoreAPIV1.BodyPart]) throws -> (plain: String?, html: String?) {
        // As the open's scope: a message no account holds reads only where every account is read.
        let owner = try core.messageAccount(messageID)
        guard owner.map(covers) ?? (accountFilter == .all) else { return (nil, nil) }
        return try core.messageBodies(messageID: messageID, parts: parts)
    }

    func accountID(containing messageID: MessageID) throws -> AccountID? {
        guard let owner = try core.messageAccount(messageID) else { return nil }
        return covers(owner) ? owner : nil
    }

    func thread(id: ThreadID) throws -> MailThread? {
        guard let thread = try core.thread(id: id) else { return nil }
        return covers(thread.accountID) ? thread : nil
    }
}
