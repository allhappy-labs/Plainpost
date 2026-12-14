import os
import Foundation
import PlainpostAI
import PlainpostAccountProtocol
import PlainpostCore
import PlainpostDB
import PlainpostProtocolTypes

/// `unreadOnly` on a folder-backed list's read (the Inbox, a split tab, a folder, Done, Sent): the host shows only its
/// unread rows (the iPhone's Unread only), so the query says so (`mailboxQuery.unreadOnly`) and the core pages and
/// cuts the list by its folders' unread mail. The rows are the same; the host still filters them.
protocol InboxProjectionSource: Sendable {
    /// One page of the Inbox's conversation rows (`MailboxRows`), `limit` rows after `cursor` (nil: the first page);
    /// only one split tab's (`list: split`) when `split` is given.
    func mailboxRows(query: String, split: InboxSplitID?, unreadOnly: Bool, after cursor: String?, limit: Int) throws -> MailRowsPage
    func mailboxListMessageCount(query: String, split: InboxSplitID?) throws -> Int
    /// One page of one of `accounts()`'s Inbox narrowed to a split tab (`MailboxRows{list: split}`), one row per
    /// conversation as the All-accounts Inbox's tabs (#120), newest first; none for another account.
    func inboxSplitRows(
        accountID: AccountID, split: InboxSplitID, unreadOnly: Bool, after cursor: String?, limit: Int
    ) throws -> MailRowsPage
    /// One page of one of `accounts()`'s folder (`MailboxRows{list: folder, grouping: message}`), one row per message,
    /// newest first; its Inbox one row per conversation (#120); none for another account.
    func folderRows(accountID: AccountID, path: String, unreadOnly: Bool, after cursor: String?, limit: Int) throws -> MailRowsPage
    /// One page of Starred (`MailboxRows{list: flagged, grouping: newest}`): `accounts()`'s starred messages wherever
    /// they are filed, each conversation's newest alone, newest first, leaving out a message whose own path is one of
    /// its account's `excludedPaths`; only `accountID`'s when given (none for an account not in `accounts()`).
    func starredRows(
        accountID: AccountID?, excludedPaths: [AccountID: [String]], after cursor: String?, limit: Int
    ) throws -> MailRowsPage
    /// How many rows Starred lists (`MailboxCount{list: flagged}`), for the same accounts and exclusions as its rows:
    /// the true count, however many pages that is.
    func starredCount(accountID: AccountID?, excludedPaths: [AccountID: [String]]) throws -> Int
    /// One page of the Done view's rows (`MailboxRows{list: done}`, `DoneMailbox`) of the given accounts' folders,
    /// newest first, one per conversation. Each is one of `accounts()`'s.
    func doneRows(paths: [DoneMailboxPaths], unreadOnly: Bool, after cursor: String?, limit: Int) throws -> MailRowsPage
    /// One page of the Muted view's rows (`MailboxRows{list: muted, accountRoots}`): `accounts()`'s conversations
    /// that carry one of their own account's roots (Message-ID, In-Reply-To or References), newest first, one row
    /// each (its newest matching message).
    func mutedRows(accountRoots: [AccountID: [String]], after cursor: String?, limit: Int) throws -> MailRowsPage
    /// One page of a label's rows (`MailboxRows{list: label}`) in `accountIDs` (nil: every account), one row per
    /// conversation (its newest labelled message).
    func labelRows(labelID: String, accountIDs: [AccountID]?, after cursor: String?, limit: Int) throws -> MailRowsPage
    /// The root Message-IDs of the thread mutes (the core's `RuleIndex`), by the account each is in.
    func mutedThreadRoots() throws -> [AccountID: [String]]
    /// One page of the Contact pane's conversations (`MailboxRows{list: contact}`): `accountIDs`' (each one of
    /// `accounts()`'s) conversations where `address` wrote, or the user (`ownAddresses`) wrote to them; one row each,
    /// its newest message, newest first.
    func contactRows(
        address: String, ownAddresses: Set<String>, accountIDs: [AccountID], after cursor: String?, limit: Int
    ) throws -> MailRowsPage
    /// The newest live messages of `accountIDs` from `address` that carry an attachment: the
    /// Contact pane's attachments come from them.
    func recentAttachmentMessages(from address: String, accountIDs: [AccountID], limit: Int) throws -> [MessageSummary]
    /// One page of the Sent list (`MailboxRows{list: sent, grouping: message}`): each account's Sent folder, one row per
    /// message, newest first.
    func sentRows(query: String, unreadOnly: Bool, after cursor: String?, limit: Int) throws -> MailRowsPage
    func mailboxUnreadConversationCounts(query: String) throws -> MailboxUnreadConversationCounts
    func completeConversation(containing messageID: MessageID) throws -> [MessageSummary]
    /// `completeConversation`, and the conversation's drafts it leaves out, which the reply offers.
    func conversationWithDrafts(containing messageID: MessageID) throws -> (messages: [MessageSummary], drafts: [ThreadServerDraft])
    func attachments(for message: MessageSummary) throws -> [MailAttachment]
    /// What the reader opens `messageID`'s conversation with: its owner, messages (with their attachments), drafts
    /// and thread row. The core's source reads it in one `ConversationOpen` (client-runtime C2).
    func openConversation(containing messageID: MessageID) throws -> OpenedInboxConversation
    /// The body parts an open left unread (`OpenedInboxConversation.Message.unreadBodyParts`): the plain and HTML
    /// body, each nil when not asked for or absent; neither for a message gone or out of scope.
    func messageBodies(messageID: MessageID, parts: [CoreAPIV1.BodyPart]) throws -> (plain: String?, html: String?)
    func accountID(containing messageID: MessageID) throws -> AccountID?
    func thread(id: ThreadID) throws -> MailThread?
    func accounts() throws -> [Account]
    func mailboxes(limit: Int) throws -> [Mailbox]
    /// Unread, non-deleted messages per mailbox path for one of `accounts()`; every path
    /// the account has mail in is a key.
    func folderUnreadCounts(accountID: AccountID) throws -> [String: Int]
    /// The paths `folderUnreadCounts` has keys for, read without the counts, for a caller that wants only the folders.
    func folderPaths(accountID: AccountID) throws -> Set<String>
    /// Unread conversations in one of `accounts()`'s Inbox, as its Inbox list and the All tab count them
    /// (`UnreadCounts{path: INBOX}`: the server's for an account the device keeps a window of, whose list scrolls
    /// to all of its mail; the core chooses); nil from a source that can't say.
    func inboxUnreadConversations(accountID: AccountID) throws -> Int?
    /// The people one of `accounts()` has mailed with, newest first, never one of
    /// `ownAddresses`.
    func recentCorrespondents(accountID: AccountID, ownAddresses: Set<String>) throws -> [Correspondent]
    /// `recentCorrespondents`, plus the groups of people the same mail went between.
    func correspondentHistory(accountID: AccountID, ownAddresses: Set<String>) throws -> CorrespondentHistory
    func pendingApprovalCount() throws -> Int
    func readAuthority() throws -> InboxReadAuthority
    func waitingMessageIDs(_ messageIDs: [MessageID]) throws -> Set<MessageID>
    func notificationMessageIDs(after: MessageID?, limit: Int) throws -> [MessageID]
    func notificationMessageAccountID(_ messageID: MessageID) throws -> AccountID?
}

/// A conversation as the reader opens it (`InboxProjectionSource.openConversation`).
struct OpenedInboxConversation: Equatable, Sendable {
    struct Message: Equatable, Sendable {
        let summary: MessageSummary
        /// The large body parts the open didn't read (the reader doesn't land on the message): read when it shows.
        var unreadBodyParts: [CoreAPIV1.BodyPart] = []
        let attachments: [MailAttachment]

        init(summary: MessageSummary, unreadBodyParts: [CoreAPIV1.BodyPart] = [], attachments: [MailAttachment]) {
            self.summary = summary
            self.unreadBodyParts = unreadBodyParts
            self.attachments = attachments
        }
    }

    /// The account holding the opened message, when the source reads it.
    let owner: AccountID?
    let messages: [Message]
    let drafts: [ThreadServerDraft]
    /// The thread row of the opened message, or of the last one when the opened one isn't among `messages`.
    let thread: MailThread?

    /// The conversation from a source's single reads, as the reader read it before `ConversationOpen`: the owner,
    /// the conversation with its drafts, the thread, then each message's attachments (3 + 3N core calls).
    static func reading(from source: some InboxProjectionSource, containing messageID: MessageID) throws -> Self {
        let owner = try source.accountID(containing: messageID)
        let conversation = try source.conversationWithDrafts(containing: messageID)
        let selected = conversation.messages.first(where: { $0.id == messageID }) ?? conversation.messages.last
        return OpenedInboxConversation(
            owner: owner,
            messages: try conversation.messages.map { .init(summary: $0, attachments: try source.attachments(for: $0)) },
            drafts: conversation.drafts,
            thread: try selected?.threadID.flatMap { try source.thread(id: $0) }
        )
    }
}

extension InboxProjectionSource {
    func openConversation(containing messageID: MessageID) throws -> OpenedInboxConversation {
        try OpenedInboxConversation.reading(from: self, containing: messageID)
    }

    /// A source that reads no drafts offers none.
    func conversationWithDrafts(containing messageID: MessageID) throws -> (messages: [MessageSummary], drafts: [ThreadServerDraft]) {
        (try completeConversation(containing: messageID), [])
    }

    func inboxUnreadConversations(accountID: AccountID) throws -> Int? { nil }

    /// Each account's folders with their unread counts: the Mailboxes list, and the app
    /// icon's badge (its inbox counts).
    ///
    /// The Inbox counts what its list shows: its unread conversations (`inboxUnreadConversations`),
    /// so the badge, the drawer, the Mailboxes list and the list's header agree with the All tab.
    /// Not the folder's unread messages. An account the device keeps only a window of counts the
    /// server's unread conversations: its list scrolls to all of them (scroll past the window).
    func mailboxDirectory() throws -> [MailboxAccountSection] {
        let accounts = try self.accounts()
        var unreadCounts: [AccountID: [String: Int]] = [:]
        for account in accounts {
            var counts = try self.folderUnreadCounts(accountID: account.id)
            if let inbox = try self.inboxUnreadConversations(accountID: account.id) {
                let hadInbox = counts.keys.contains { $0.caseInsensitiveCompare("INBOX") == .orderedSame }
                counts = counts.filter { $0.key.caseInsensitiveCompare("INBOX") != .orderedSame }
                if hadInbox || inbox > 0 { counts["INBOX"] = inbox }
            }
            unreadCounts[account.id] = counts
        }
        return MailboxDirectoryModel.sections(
            accounts: accounts,
            mailboxes: try self.mailboxes(limit: MailboxDirectoryModel.mailboxLimit),
            unreadCounts: unreadCounts
        )
    }

    /// A source that keeps no groups answers with its correspondents alone.
    func correspondentHistory(accountID: AccountID, ownAddresses: Set<String>) throws -> CorrespondentHistory {
        CorrespondentHistory(correspondents: try recentCorrespondents(accountID: accountID, ownAddresses: ownAddresses))
    }

    func readAuthority() throws -> InboxReadAuthority { .init(accountID: nil, source: nil) }
    func waitingMessageIDs(_ messageIDs: [MessageID]) throws -> Set<MessageID> { [] }
    func notificationMessageIDs(after: MessageID?, limit: Int) throws -> [MessageID] { [] }
    func notificationMessageAccountID(_ messageID: MessageID) throws -> AccountID? { nil }

    func attachments(for message: MessageSummary) throws -> [MailAttachment] {
        message.attachments
    }

    func folderRows(accountID: AccountID, path: String, unreadOnly: Bool, after cursor: String?, limit: Int) throws -> MailRowsPage {
        .empty
    }

    func inboxSplitRows(
        accountID: AccountID, split: InboxSplitID, unreadOnly: Bool, after cursor: String?, limit: Int
    ) throws -> MailRowsPage {
        .empty
    }

    func starredRows(
        accountID: AccountID?, excludedPaths: [AccountID: [String]], after cursor: String?, limit: Int
    ) throws -> MailRowsPage {
        .empty
    }

    func doneRows(paths: [DoneMailboxPaths], unreadOnly: Bool, after cursor: String?, limit: Int) throws -> MailRowsPage {
        .empty
    }

    func mutedRows(accountRoots: [AccountID: [String]], after cursor: String?, limit: Int) throws -> MailRowsPage {
        .empty
    }

    func labelRows(labelID: String, accountIDs: [AccountID]?, after cursor: String?, limit: Int) throws -> MailRowsPage {
        .empty
    }

    /// A source whose opens read every body has none left to read.
    func messageBodies(messageID: MessageID, parts: [CoreAPIV1.BodyPart]) throws -> (plain: String?, html: String?) {
        (nil, nil)
    }

    func mutedThreadRoots() throws -> [AccountID: [String]] {
        [:]
    }

    func contactRows(
        address: String, ownAddresses: Set<String>, accountIDs: [AccountID], after cursor: String?, limit: Int
    ) throws -> MailRowsPage {
        .empty
    }

    func recentAttachmentMessages(from address: String, accountIDs: [AccountID], limit: Int) throws -> [MessageSummary] {
        []
    }
}

struct DirectIncomingAttachmentID: Equatable, Sendable {
    let accountID: AccountID
    let messageID: MessageID
    let partPath: String
    let sourceGeneration: Int64

    var encoded: String {
        ["direct-v1", Self.hex(accountID.rawValue), Self.hex(messageID.rawValue),
         Self.hex(partPath), String(sourceGeneration)].joined(separator: "|")
    }

    func attachment(for metadata: SQLiteIncomingAttachmentMetadata) -> MailAttachment {
        let digest = Data(stride(from: 0, to: metadata.sha256.count, by: 2).compactMap { offset -> UInt8? in
            let start = metadata.sha256.index(metadata.sha256.startIndex, offsetBy: offset)
            let end = metadata.sha256.index(start, offsetBy: 2)
            return UInt8(metadata.sha256[start ..< end], radix: 16)
        }).base64EncodedString()
        return MailAttachment(
            id: encoded, filename: metadata.filename,
            mimeType: metadata.mimeType ?? "application/octet-stream",
            // A part with a Content-ID is one the HTML body names by `cid:`.
            disposition: metadata.contentID == nil ? "attachment" : "inline", byteCount: metadata.byteCount,
            contentDigest: digest, awaitsDownload: metadata.isPending
        )
    }

    static func decode(_ encoded: String) -> Self? {
        let components = encoded.split(separator: "|", omittingEmptySubsequences: false)
        guard components.count == 5, components[0] == "direct-v1",
              let account = unhex(components[1]), !account.isEmpty,
              let message = unhex(components[2]), !message.isEmpty,
              let part = unhex(components[3]), !part.isEmpty,
              let generation = Int64(components[4]), generation >= 0 else { return nil }
        return Self(
            accountID: AccountID(account), messageID: MessageID(message),
            partPath: part, sourceGeneration: generation
        )
    }

    private static func hex(_ value: String) -> String {
        value.utf8.map { String(format: "%02x", $0) }.joined()
    }

    private static func unhex(_ value: Substring) -> String? {
        guard value.count.isMultiple(of: 2), value.count <= 2_048 else { return nil }
        var bytes = [UInt8]()
        bytes.reserveCapacity(value.count / 2)
        var index = value.startIndex
        while index < value.endIndex {
            let next = value.index(index, offsetBy: 2)
            guard let byte = UInt8(value[index ..< next], radix: 16) else { return nil }
            bytes.append(byte)
            index = next
        }
        return String(bytes: bytes, encoding: .utf8)
    }
}

enum InboxProjectionReadError: Error {
    case sourceChanged
}

struct InboxReadAuthority: Equatable, Sendable {
    let accountID: AccountID?
    let source: AccountMailSource?
    /// The device-wide runtime's Direct accounts and generations as of the read.
    var deviceDirect: DeviceMailSources? = nil
}

struct NotificationIdentityRead: Sendable {
    let destination: PlainpostNotificationOpenDestination?
    let authority: InboxReadAuthority
}

struct InboxMailboxPage: Sendable {
    let authority: InboxReadAuthority
    let waitingMessageIDs: Set<String>
    let revision: UInt64
    let rows: [MessageRowModel]
    let sentRows: [MessageRowModel]
    let totalRowCount: Int
    /// The rows the list asked for (its window), which Sent's page follows.
    var window: Int = InboxProjectionRepository.pageSize
    let hasMoreRows: Bool
    let hasMoreSentRows: Bool
    /// The Inbox's and Sent's older mail, once the window holds the list's last page (scroll past the window).
    var olderMail: ListOlderMail? = nil
    var sentOlderMail: ListOlderMail? = nil
    let sidebarItems: [SidebarItemModel]
    let aiIndexStatus: AIIndexStatusModel
    let accounts: [Account]
}

actor InboxProjectionRepository {
    static let pageSize = 200

    private struct Index: Sendable {
        /// The Inbox's window of conversation rows and the cursor of the page after it (`MailboxRows`).
        let page: MailRowsPage
        var rows: [MessageRowModel] { page.rows }
        /// Sent's window, one row per message, and its next page's cursor (#97): it grows with the Inbox's window.
        let sentPage: MailRowsPage
        let query: String
        let split: InboxSplitID?
        /// Whether the Inbox and Sent were read for Unread only (`mailboxQuery.unreadOnly`): another list for the core
        /// (its cut and older mail), the same rows.
        let unreadOnly: Bool
        /// The rows the list asked for: the window's size (and Sent's page).
        let loadedLimit: Int
        let totalMessageCount: Int
        let unreadCounts: SidebarUnreadCounts
        let accounts: [Account]
        let pendingApprovalCount: Int
    }

    private let signposter = OSSignposter(subsystem: "com.plainpost.performance", category: "projection")
    private let source: any InboxProjectionSource
    private var index: Index?
    /// Other split tabs' indexes from the same read of the mail, by query, split and Unread only: going
    /// back to a tab reads nothing. Dropped with `index` whenever the mail is read afresh.
    private var parkedIndexes: [String: Index] = [:]
    private var indexAuthority: InboxReadAuthority?
    private var mailSearchMailboxCache: [MailSearchMailbox]?
    private var mailSearchMailboxCacheHiding: Set<AccountID> = []
    private(set) var indexBuildCount = 0
    /// The Inbox rows read so far (the window), for tests.
    var loadedRowCount: Int { index?.rows.count ?? 0 }
    /// The window the Inbox list shows, by query and split: a refresh reads it again from page 1, "load more" grows
    /// it by a page, another query or split starts at one page. Unread only keeps it: the list shows the same rows,
    /// filtered, so turning it on or off reads the window it had.
    private var window = (key: "", rows: InboxProjectionRepository.pageSize)

    init(source: any InboxProjectionSource) {
        self.source = source
    }

    /// The Inbox page, narrowed to one split tab when `split` is given. The index is kept per
    /// query, split and `unreadOnly`, so switching tabs reads that tab from its first page.
    ///
    /// `limit` is the rows wanted; nil keeps the list's window (one page for a new query or split).
    /// `loadingMore` grows the window by a page: only the page after the loaded rows' cursor is read
    /// (client-runtime B3), where the list used to read all of them again. `unreadOnly`: the iPhone shows only the
    /// unread rows, so the Inbox's and Sent's queries say so (`InboxProjectionSource`).
    func mailboxPage(
        limit: Int? = nil, query: String, split: InboxSplitID? = nil, unreadOnly: Bool = false, forceReload: Bool,
        loadingMore: Bool = false
    ) throws -> InboxMailboxPage {
        let interval = signposter.beginInterval("MailboxPage", id: signposter.makeSignpostID())
        defer { signposter.endInterval("MailboxPage", interval) }
        let authority = try source.readAuthority()
        if forceReload || indexAuthority != authority {
            index = nil
            parkedIndexes = [:]
        }
        let normalizedQuery = query.trimmingCharacters(in: .whitespacesAndNewlines)
        let key = Self.parkingKey(query: normalizedQuery, split: split, unreadOnly: false)
        if window.key != key { window = (key, Self.pageSize) }
        if let limit { window.rows = max(limit, 1) } else if loadingMore { window.rows += Self.pageSize }
        let limit = window.rows
        let index = try currentIndex(limit: limit, query: normalizedQuery, split: split, unreadOnly: unreadOnly)
        indexAuthority = authority
        let boundedLimit = min(max(limit, 1), index.rows.count)
        let visibleRows = Array(index.rows.prefix(boundedLimit))
        let aiIndexStatus = AIIndexStatusModel(
            snapshot: AIIndexStatusSnapshot(
                state: .ready,
                indexedMessageCount: index.totalMessageCount,
                providerID: "local-search",
                modelID: "built-in-local-embeddings",
                isStale: false,
                localOnly: true
            )
        )
        // A journal read failure omits the badge; authority verification still
        // throws on source/account failure, including a change during this read.
        let waiting = (try? source.waitingMessageIDs(visibleRows.map { MessageID($0.id) })) ?? []
        try verifyAuthority(authority)
        return InboxMailboxPage(
            authority: authority,
            waitingMessageIDs: Set(waiting.map(\.rawValue)),
            revision: (UInt64(indexBuildCount) << 32) | UInt64(min(index.loadedLimit, Int(UInt32.max))),
            rows: visibleRows,
            sentRows: Array(index.sentPage.rows.prefix(max(limit, 1))),
            totalRowCount: index.totalMessageCount,
            window: limit,
            hasMoreRows: index.page.next != nil || index.rows.count > boundedLimit,
            hasMoreSentRows: index.sentPage.next != nil || index.sentPage.rows.count > max(limit, 1),
            olderMail: index.rows.count > boundedLimit ? nil : index.page.older,
            sentOlderMail: index.sentPage.rows.count > max(limit, 1) ? nil : index.sentPage.older,
            sidebarItems: SidebarItemModel.defaultItems(
                unreadCounts: index.unreadCounts,
                pendingApprovalCount: index.pendingApprovalCount,
                aiIndexWarningCount: aiIndexStatus.needsAttention ? 1 : nil
            ),
            aiIndexStatus: aiIndexStatus,
            accounts: index.accounts
        )
    }

    func readAuthority() throws -> InboxReadAuthority { try source.readAuthority() }

    func verifyAuthority(_ authority: InboxReadAuthority) throws {
        guard try source.readAuthority() == authority else { throw InboxProjectionReadError.sourceChanged }
    }

    func account(id: AccountID?) throws -> Account? {
        guard let id else { return nil }
        return try source.accounts().first { $0.id == id }
    }

    /// Unknown tokens may visit every identity; only one bounded batch is retained.
    func notificationIdentity(_ token: String) throws -> NotificationIdentityRead {
        let interval = signposter.beginInterval("NotificationIdentityRead", id: signposter.makeSignpostID())
        defer { signposter.endInterval("NotificationIdentityRead", interval) }
        let authority = try source.readAuthority()
        var after: MessageID?
        while true {
            try Task.checkCancellation()
            let identities = try source.notificationMessageIDs(after: after, limit: 256)
            signposter.emitEvent("NotificationIdentityBatch", "identity_rows=\(identities.count, privacy: .public) body_rows=0")
            for id in identities {
                let candidate: String
                if let accountID = authority.accountID, let mailSource = authority.source {
                    candidate = NotificationOpaqueIdentities.messageToken(
                        for: id.rawValue, accountID: accountID.rawValue,
                        sourceKind: mailSource.kind.rawValue, sourceGeneration: mailSource.generation
                    )
                } else {
                    candidate = NotificationOpaqueIdentities.messageToken(for: id.rawValue)
                }
                if candidate == token {
                    try verifyAuthority(authority)
                    return NotificationIdentityRead(destination: .message(id.rawValue), authority: authority)
                }
            }
            guard identities.count == 256 else { break }
            after = identities.last
        }
        let account = try source.accounts().first {
            NotificationOpaqueIdentities.accountInboxToken(for: $0.id.rawValue) == token
        }
        try verifyAuthority(authority)
        return NotificationIdentityRead(destination: account.map { .accountInbox($0.id.rawValue) }, authority: authority)
    }

    func notificationMappingIsCurrent(messageID: String, authority: InboxReadAuthority) throws -> Bool {
        let ownerMatches = try authority.accountID == nil
            || source.notificationMessageAccountID(MessageID(messageID)) == authority.accountID
        try verifyAuthority(authority)
        return ownerMatches
    }

    func threadDetail(messageID: String) throws -> ThreadDetailModel {
        let interval = signposter.beginInterval("ThreadDetail", id: signposter.makeSignpostID())
        defer { signposter.endInterval("ThreadDetail", interval) }
        let id = MessageID(messageID)
        let conversation = try source.openConversation(containing: id)
        let owner = conversation.owner
        let opened = conversation.messages.sorted {
            let lhs = $0.summary.sentAt ?? .distantPast
            let rhs = $1.summary.sentAt ?? .distantPast
            return lhs == rhs ? $0.summary.id.rawValue < $1.summary.id.rawValue : lhs < rhs
        }
        let messages = opened.map(\.summary)
        signposter.emitEvent("ConversationHydrated", "body_rows=\(messages.count, privacy: .public)")
        guard let selected = messages.first(where: { $0.id == id }) ?? messages.last else {
            return Self.emptyThread
        }
        let thread = conversation.thread
        let threadParticipants = thread?.accountID == owner
            ? thread?.participantEmails.map(\.rawValue) ?? [] : []
        let messageParticipants = messages.map(\.from.rawValue)
        let accountParticipants = index?.accounts.first(where: { $0.id == owner })
            .map { [$0.email.rawValue] } ?? []
        let participants = Array(Set(threadParticipants + messageParticipants + accountParticipants)).sorted()
        return ThreadDetailModel(
            subject: messages.first?.subject ?? selected.subject,
            participants: participants,
            summaryStatus: "Not summarized",
            actionItems: [],
            availableActions: ["Reply", "Reply all", "Forward", "Archive", "Delete"],
            messages: opened.map(Self.threadMessage),
            categoryLabel: ThreadDetailModel.categoryLabel(selected: selected, messages: messages),
            drafts: conversation.drafts.map(ThreadDraftModel.init)
        )
    }

    /// A conversation's message as the reader shows it. One the reader doesn't land on may come without its large
    /// body (`unreadBodyParts`): it shows its preview until the reader scrolls to it and `messageWithBody` reads the rest.
    static func threadMessage(_ opened: OpenedInboxConversation.Message) -> ThreadMessageModel {
        let message = opened.summary
        let plain = opened.unreadBodyParts.contains(.plain) ? message.preview : message.body
        var model = ThreadMessageModel(
            id: message.id.rawValue,
            sender: message.from.rawValue,
            senderDisplayName: message.fromDisplayName,
            replyTo: message.replyTo?.rawValue,
            dateLabel: MailTimestampFormatter.readerLabel(for: message.sentAt),
            sentAt: message.sentAt,
            deferredBody: message.bodyHTML.map(EmailBodyInput.html) ?? .plainText(plain),
            fallbackText: plain,
            blockedRemoteImageURLs: message.bodyHTML.map(EmailBodyRenderer.remoteImageURLs(inHTML:)) ?? [],
            translationSourceFingerprint: MailTranslationFingerprint.message(message),
            sourceThreadID: message.threadID,
            rfcMessageID: message.rfcMessageID,
            inReplyTo: message.inReplyTo,
            references: message.references,
            attachments: opened.attachments,
            to: message.to.map(\.rawValue),
            cc: message.cc.map(\.rawValue),
            isUnread: !message.isSeen
        )
        model.unreadBodyParts = opened.unreadBodyParts
        return model
    }

    /// `message` with the large body its open left unread (client-runtime C3, P4): read when the reader scrolls to
    /// the message. A message with its whole body comes back as it is; one deleted since shows without that body.
    func messageWithBody(_ message: ThreadMessageModel) throws -> ThreadMessageModel {
        guard message.awaitsBody else { return message }
        let bodies = try source.messageBodies(messageID: MessageID(message.id), parts: message.unreadBodyParts)
        return message.withBodies(plain: bodies.plain, html: bodies.html)
    }

    /// The unread messages of `messageID`'s conversation, the conversation the reader shows.
    func unreadConversationMessageIDs(containing messageID: MessageID) throws -> [MessageID] {
        try source.completeConversation(containing: messageID).filter { !$0.isSeen }.map(\.id)
    }

    /// The mailboxes search offers. `hidingSnoozeFolderFor` leaves out those accounts' Sync
    /// Node snooze folder, as the Mailboxes list does.
    func mailSearchMailboxes(forceReload: Bool, hidingSnoozeFolderFor snoozeAccounts: Set<AccountID> = []) throws -> [MailSearchMailbox] {
        if forceReload || mailSearchMailboxCacheHiding != snoozeAccounts { mailSearchMailboxCache = nil }
        if let mailSearchMailboxCache { return mailSearchMailboxCache }
        mailSearchMailboxCacheHiding = snoozeAccounts
        let mailboxes = try MailboxDirectoryModel.hidingSnoozeFolders(
            in: source.mailboxes(limit: MailSearchMailbox.maximumMetadataCount), for: snoozeAccounts
        ).map {
            MailSearchMailbox(
                id: $0.id,
                accountID: $0.accountID,
                displayName: $0.name.isEmpty ? $0.path : $0.name
            )
        }
        mailSearchMailboxCache = mailboxes
        return mailboxes
    }

    /// Each account's folders with their unread counts, for a Mailboxes list.
    func mailboxDirectory() throws -> [MailboxAccountSection] {
        try source.mailboxDirectory()
    }

    /// One page of an account folder's messages, one row each, newest first (#97), or of its Inbox's conversations
    /// (#120, as the All-accounts Inbox): `limit` rows after `cursor` (nil: the first page), with the next page's cursor. Among messages of the same time, the lesser id comes first.
    /// `unreadOnly`: the iPhone shows only its unread rows (`InboxProjectionSource`).
    func folderRows(
        accountID: AccountID, path: String, unreadOnly: Bool = false, after cursor: String?, limit: Int = pageSize
    ) throws -> MailRowsPage {
        try source.folderRows(accountID: accountID, path: path, unreadOnly: unreadOnly, after: cursor, limit: limit)
    }

    /// An account folder's first `limit` rows.
    func folderRows(accountID: AccountID, path: String, limit: Int = pageSize) throws -> [MessageRowModel] {
        try MailRowsPage.first(window: limit) { try folderRows(accountID: accountID, path: path, after: $0, limit: $1) }.rows
    }

    /// One page of an account's Inbox narrowed to a split tab, newest first: the Mac list under an
    /// account scope. Rows are conversations, as the All-accounts Inbox's split tabs (#120); returned
    /// reminders come first on every tab.
    func inboxSplitRows(
        accountID: AccountID, split: InboxSplitID, unreadOnly: Bool = false, after cursor: String?, limit: Int = pageSize
    ) throws -> MailRowsPage {
        try source.inboxSplitRows(accountID: accountID, split: split, unreadOnly: unreadOnly, after: cursor, limit: limit)
    }

    /// The Inbox's first `limit` rows narrowed to `split` (All: the whole Inbox), read as `mailboxPage` reads them but
    /// apart from the list's window and index: the iPhone pill's page of a neighbouring split.
    func splitPreviewRows(split: InboxSplitID, unreadOnly: Bool = false, limit: Int) throws -> [MessageRowModel] {
        try source.mailboxRows(query: "", split: split, unreadOnly: unreadOnly, after: nil, limit: max(limit, 1)).rows
    }

    /// An account's split tab's first `limit` rows.
    func inboxSplitRows(accountID: AccountID, split: InboxSplitID, limit: Int = pageSize) throws -> [MessageRowModel] {
        try MailRowsPage.first(window: limit) {
            try inboxSplitRows(accountID: accountID, split: split, after: $0, limit: $1)
        }.rows
    }

    /// One page of the Starred mailbox (`StarredMailbox`): one row per conversation with a
    /// starred message (its newest), newest first, across accounts or of `accountID`'s. Mail in
    /// Trash or Junk isn't listed, though it keeps its star: the core leaves out each account's
    /// paths whose role is Trash or Junk (`starredExcludedPaths`).
    func starredRows(accountID: AccountID? = nil, after cursor: String?, limit: Int = pageSize) throws -> MailRowsPage {
        try starredRows(accountID: accountID, excludedPaths: starredExcludedPaths(accountID: accountID), after: cursor, limit: limit)
    }

    /// Starred's first `limit` rows.
    func starredRows(accountID: AccountID? = nil, limit: Int = pageSize) throws -> [MessageRowModel] {
        let excluded = try starredExcludedPaths(accountID: accountID)
        return try MailRowsPage.first(window: limit) {
            try starredRows(accountID: accountID, excludedPaths: excluded, after: $0, limit: $1)
        }.rows
    }

    /// How many conversations the Starred mailbox lists, from the core's count (never by paging its rows).
    func starredCount(accountID: AccountID? = nil) throws -> Int {
        try source.starredCount(accountID: accountID, excludedPaths: starredExcludedPaths(accountID: accountID))
    }

    private func starredRows(
        accountID: AccountID?, excludedPaths: [AccountID: [String]], after cursor: String?, limit: Int
    ) throws -> MailRowsPage {
        try source.starredRows(accountID: accountID, excludedPaths: excludedPaths, after: cursor, limit: limit)
    }

    /// The paths Starred leaves out, by account: each path the account has a folder or mail in whose
    /// role is Trash or Junk. A path's role is Starred's rule: `MailboxDirectoryModel.role` with the
    /// special use of the account's folder matching it ignoring case (Unicode). Every path the
    /// account has mail in is judged on its own, so a folder named with a non-ASCII case variant is
    /// judged as Swift judges it, though the core compares paths ignoring ASCII case only.
    func starredExcludedPaths(accountID: AccountID? = nil) throws -> [AccountID: [String]] {
        let accounts = try source.accounts().filter { accountID == nil || $0.id == accountID }
        guard !accounts.isEmpty else { return [:] }
        let mailboxes = try source.mailboxes(limit: MailboxDirectoryModel.mailboxLimit)
        var excluded: [AccountID: [String]] = [:]
        for account in accounts {
            let accountMailboxes = mailboxes.filter { $0.accountID == account.id }
            let paths = Set(accountMailboxes.map(\.path)).union(try source.folderPaths(accountID: account.id))
            let hidden = paths.filter { path in
                let specialUse = accountMailboxes.first { $0.path.caseInsensitiveCompare(path) == .orderedSame }?.specialUse
                let role = MailboxDirectoryModel.role(path: path, specialUse: specialUse, accountMailboxes: accountMailboxes)
                return role == .trash || role == .junk
            }
            if !hidden.isEmpty { excluded[account.id] = hidden.sorted() }
        }
        return excluded
    }

    /// The Done view (`DoneMailbox`): one row per Done conversation, newest first, across the
    /// source's accounts or of `accountID`'s. Accounts without an archive folder have none.
    /// One page with the core's cursor (#32): `limit` rows after `cursor` (nil: the first page).
    func doneRows(
        accountID: AccountID? = nil, unreadOnly: Bool = false, after cursor: String?, limit: Int = pageSize
    ) throws -> MailRowsPage {
        let done = try donePaths(accountID: accountID)
        guard !done.isEmpty else { return .empty }
        return try source.doneRows(paths: done, unreadOnly: unreadOnly, after: cursor, limit: limit)
    }

    /// The Done view's first `limit` rows.
    func doneRows(accountID: AccountID? = nil, limit: Int = pageSize) throws -> [MessageRowModel] {
        try MailRowsPage.first(window: limit) { try doneRows(accountID: accountID, after: $0, limit: $1) }.rows
    }

    /// Each account's Done folders, across the source's accounts or of `accountID`'s.
    func donePaths(accountID: AccountID? = nil) throws -> [DoneMailboxPaths] {
        let accounts = try source.accounts().filter { accountID == nil || $0.id == accountID }
        guard !accounts.isEmpty else { return [] }
        let mailboxes = try source.mailboxes(limit: MailboxDirectoryModel.mailboxLimit)
        let folders = try directoryFolders(of: accounts, mailboxes: mailboxes)
        return accounts.compactMap { DoneMailbox.paths(for: $0, mailboxes: mailboxes, folders: folders) }
    }

    /// The folders a removal never takes messages along from: each account's Drafts, and its
    /// Sent for Spam.
    func foldersLeftOut(includingSent: Bool) throws -> [AccountID: [String]] {
        let accounts = try source.accounts()
        guard !accounts.isEmpty else { return [:] }
        let mailboxes = try source.mailboxes(limit: MailboxDirectoryModel.mailboxLimit)
        let folders = try directoryFolders(of: accounts, mailboxes: mailboxes)
        var result: [AccountID: [String]] = [:]
        for account in accounts {
            let own = folders.filter { $0.accountID == account.id }
            var paths = own.filter { $0.role == .drafts }.map(\.path)
            if includingSent {
                paths += own.filter { $0.role == .sent }.map(\.path)
                if let sent = DoneMailbox.sentPath(of: account, folders: own) { paths.append(sent) }
            }
            result[account.id] = paths
        }
        return result
    }

    private func directoryFolders(of accounts: [Account], mailboxes: [Mailbox]) throws -> [MailboxFolder] {
        // A Node mirror account has memberships but no folder rows: its folders are the paths
        // its mail is in, as the directory lists them. Only the paths and their roles are wanted
        // here, so the unread counts are not read (each folder shows 0).
        var paths: [AccountID: [String: Int]] = [:]
        for account in accounts {
            paths[account.id] = Dictionary(uniqueKeysWithValues: try source.folderPaths(accountID: account.id).map { ($0, 0) })
        }
        return MailboxDirectoryModel.sections(accounts: accounts, mailboxes: mailboxes, unreadCounts: paths)
            .flatMap(\.folders)
    }

    /// The Muted view: one row per muted conversation (a thread mute's root in its Message-ID,
    /// In-Reply-To or References), newest first, across the source's accounts or of
    /// `accountID`'s. Each account's mutes find only that account's mail.
    ///
    /// One `MailboxRows` query names every account's roots (`accountRoots`), so the view pages with
    /// the core's cursor: `limit` rows after `cursor` (nil: the first page).
    func mutedRows(accountID: AccountID? = nil, after cursor: String?, limit: Int = pageSize) throws -> MailRowsPage {
        let roots = try source.mutedThreadRoots()
        let accounts = try source.accounts().map(\.id).filter { (accountID == nil || $0 == accountID) && roots[$0] != nil }
        guard !accounts.isEmpty else { return .empty }
        return try source.mutedRows(
            accountRoots: Dictionary(uniqueKeysWithValues: accounts.map { ($0, roots[$0] ?? []) }), after: cursor, limit: limit
        )
    }

    /// The Muted view's first `limit` rows.
    func mutedRows(accountID: AccountID? = nil, limit: Int = pageSize) throws -> [MessageRowModel] {
        try MailRowsPage.first(window: limit) { try mutedRows(accountID: accountID, after: $0, limit: $1) }.rows
    }

    /// A label's list: one row per conversation with the label, newest first, across the
    /// source's accounts or of `accountID`'s; `limit` rows after `cursor` (nil: the first page).
    func labelRows(labelID: String, accountID: AccountID? = nil, after cursor: String?, limit: Int = pageSize) throws -> MailRowsPage {
        let accounts = try source.accounts().map(\.id).filter { accountID == nil || $0 == accountID }
        guard !accounts.isEmpty else { return .empty }
        return try source.labelRows(labelID: labelID, accountIDs: accounts, after: cursor, limit: limit)
    }

    /// A label's first `limit` rows.
    func labelRows(labelID: String, accountID: AccountID? = nil, limit: Int = pageSize) throws -> [MessageRowModel] {
        try MailRowsPage.first(window: limit) { try labelRows(labelID: labelID, accountID: accountID, after: $0, limit: $1) }.rows
    }

    /// The Contact pane's mail for `address`: the newest conversations with them (one row
    /// each; `ownAddresses` are the user's, so mail the user wrote to them counts) and the
    /// attachments of their newest messages that carry one, across the source's accounts or of
    /// `accountID`'s.
    func contactActivity(
        address: String, ownAddresses: Set<String> = [], accountID: AccountID? = nil
    ) throws -> ContactActivity {
        let accounts = try source.accounts().map(\.id).filter { accountID == nil || $0 == accountID }
        guard !accounts.isEmpty else { return .empty }
        // One page of the core's rows: the pane shows the newest few and never loads more.
        let conversations = try source.contactRows(
            address: address, ownAddresses: ownAddresses, accountIDs: accounts, after: nil, limit: ContactActivity.conversationLimit
        ).rows
        var attachments: [MailAttachment] = []
        for message in try source.recentAttachmentMessages(
            from: address, accountIDs: accounts, limit: ContactActivity.attachmentLimit
        ) where attachments.count < ContactActivity.attachmentLimit {
            attachments += MailAttachment.files(try source.attachments(for: message))
        }
        return ContactActivity(conversations: conversations, attachments: attachments)
    }

    /// The people the source's accounts have mailed with, merged newest first, for
    /// recipient suggestions. `ownAddresses` are every address the user sends from.
    func recentCorrespondents(ownAddresses: Set<String>) throws -> [Correspondent] {
        Correspondent.merged(try source.accounts().map { account in
            try source.recentCorrespondents(accountID: account.id, ownAddresses: ownAddresses)
        })
    }

    /// `recentCorrespondents(ownAddresses:)`, plus the groups of people the accounts' mail
    /// went between, merged newest first.
    func correspondentHistory(ownAddresses: Set<String>) throws -> CorrespondentHistory {
        CorrespondentHistory.merged(try source.accounts().map { account in
            try source.correspondentHistory(accountID: account.id, ownAddresses: ownAddresses)
        })
    }

    func invalidate() {
        index = nil
        mailSearchMailboxCache = nil
    }

    private func currentIndex(limit: Int, query: String, split: InboxSplitID?, unreadOnly: Bool) throws -> Index {
        let boundedLimit = max(limit, 1)
        if let index, index.query == query, index.split == split, index.unreadOnly == unreadOnly,
           index.loadedLimit >= boundedLimit {
            return index
        }
        let interval = signposter.beginInterval("ProjectionIndexBuild", id: signposter.makeSignpostID())
        defer { signposter.endInterval("ProjectionIndexBuild", interval) }
        let previousIndex = index
        let isIncrementalExtension = previousIndex?.query == query && previousIndex?.split == split
            && previousIndex?.unreadOnly == unreadOnly
        if let previousIndex, !isIncrementalExtension {
            parkedIndexes[Self.parkingKey(
                query: previousIndex.query, split: previousIndex.split, unreadOnly: previousIndex.unreadOnly
            )] = previousIndex
        }
        if let parked = parkedIndexes[Self.parkingKey(query: query, split: split, unreadOnly: unreadOnly)],
           parked.loadedLimit >= boundedLimit {
            index = parked
            return parked
        }
        // "Load more" reads the page after the loaded rows' cursor; anything else reads the window from page 1. A
        // cursor the store moved past (`stale_cursor`) reads the window again from page 1.
        let read: (String?, Int) throws -> MailRowsPage = { [source] in
            try source.mailboxRows(query: query, split: split, unreadOnly: unreadOnly, after: $0, limit: $1)
        }
        let page = try previousIndex.flatMap { isIncrementalExtension ? $0.page : nil }
            .map { try $0.extended(by: boundedLimit - $0.rows.count, read: read) }
            ?? MailRowsPage.first(window: boundedLimit, read: read)
        // Only the split changed: Sent, the accounts and the counts beside the list are the
        // same mail, already read. Unread only is another Sent list (its query says the filter).
        let sameMail = previousIndex.flatMap {
            $0.query == query && $0.unreadOnly == unreadOnly && !isIncrementalExtension && $0.loadedLimit >= boundedLimit
                ? $0 : nil
        }
        // "Load more": the same query and split with a longer page. The index is dropped when the
        // mail changes (`invalidate`), so the folder's totals, the accounts and the approvals are
        // the ones already counted. Counting them again cost about 300 ms on a 200k mailbox for
        // every page loaded.
        let extended = isIncrementalExtension ? previousIndex : nil
        // Sent grows with the window: "load more" reads only the page after its cursor (#97), anything else its window
        // from page 1; a stale cursor reads the window again.
        let readSent: (String?, Int) throws -> MailRowsPage = { [source] in
            try source.sentRows(query: query, unreadOnly: unreadOnly, after: $0, limit: $1)
        }
        let sentPage: MailRowsPage
        if let sameMail {
            sentPage = sameMail.sentPage
        } else if let extended {
            sentPage = extended.sentPage.rows.count >= boundedLimit
                ? extended.sentPage
                : try extended.sentPage.extended(by: boundedLimit - extended.sentPage.rows.count, read: readSent)
        } else {
            sentPage = try MailRowsPage.first(window: boundedLimit, read: readSent)
        }
        let unreadCounts: SidebarUnreadCounts
        // The Inbox's unread total doesn't depend on the split or Unread only.
        if let previousIndex, previousIndex.query == query {
            unreadCounts = previousIndex.unreadCounts
        } else {
            unreadCounts = SidebarUnreadCounts(
                mailboxCounts: try source.mailboxUnreadConversationCounts(query: query)
            )
        }
        let built = Index(
            page: page,
            sentPage: sentPage,
            query: query,
            split: split,
            unreadOnly: unreadOnly,
            loadedLimit: boundedLimit,
            totalMessageCount: try extended?.totalMessageCount ?? source.mailboxListMessageCount(query: query, split: split),
            unreadCounts: unreadCounts,
            accounts: try (sameMail ?? extended)?.accounts ?? source.accounts(),
            pendingApprovalCount: try (sameMail ?? extended)?.pendingApprovalCount ?? source.pendingApprovalCount()
        )
        signposter.emitEvent("ProjectionRowsFetched", "inbox_rows=\(page.rows.count, privacy: .public) sent_rows=\(sentPage.rows.count, privacy: .public)")
        index = built
        if !isIncrementalExtension {
            indexBuildCount += 1
        }
        return built
    }

    private static func parkingKey(query: String, split: InboxSplitID?, unreadOnly: Bool) -> String {
        "\(split?.rawValue ?? "")\u{1F}\(unreadOnly ? "unread" : "")\u{1F}\(query)"
    }

    private static let emptyThread = ThreadDetailModel(
        subject: "No conversation selected",
        participants: [],
        summaryStatus: "Not summarized",
        actionItems: [],
        availableActions: []
    )
}
