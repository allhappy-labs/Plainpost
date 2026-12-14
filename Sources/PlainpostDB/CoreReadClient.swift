import Foundation
import PlainpostCore
import PlainpostProtocolTypes

/// The core's read requests (core-api-v1 `MailboxPage` … `ChangesSince`, P4-e1), typed as the app's
/// models: the client every read of a moved table goes through (phase 5 plan, decision 5; P5-r0b moved it
/// here from PlainpostUI, so the store's own reads use it). The mapping is lossless: a core row and the Swift
/// value it becomes carry the same facts (`CoreReadMapping`, pinned by round-trip tests).
///
/// It reaches a core through a `CoreMailStoreReading`: a call (`pp_core_call`) answers synchronously, a
/// submit (`pp_core_submit`) asynchronously, cancelled with its task (decision 3). PlainpostDB doesn't link
/// the core's bridge (Spec A8): the process that opened the core installs it (`CoreMailStoreReaders`), and a
/// store finds it by its core file (`SQLiteMailStore.coreReads()`). Reads never touch the network.
public struct CoreReadClient: Sendable {
    public typealias Transport = @Sendable (Data) throws -> Data
    public let reader: any CoreMailStoreReading

    public init(reader: any CoreMailStoreReading) {
        self.reader = reader
    }

    /// A call-only client: `transport` is one `pp_core_call` round trip (`PlainpostCore.callRaw`), and a
    /// submit runs it too (`CoreCallReader`).
    public init(transport: @escaping Transport) {
        self.reader = CoreCallReader(transport)
    }

    /// The core answered an error (`code` is core-api-v1's `coreErrorCode`, e.g. `store_unavailable`
    /// on a reader before its writer made the file), or a result of another kind. `store_corrupt` throws
    /// `MailStorageDamaged` instead.
    public enum ReadError: Error, Equatable, Sendable {
        case failed(code: String, message: String)
        case unexpectedResult
        case undecodable(String)

        /// Whether the core refused the read as over its reply bound (core-api-v1 `reply_too_large`).
        public var isReplyTooLarge: Bool {
            if case .failed(let code, _) = self { return code == CoreAPIV1.CoreErrorCode.replyTooLarge.rawValue }
            return false
        }

        /// Whether the core refused a `MailboxRows` cursor (core-api-v1 `stale_cursor`): the store changed since that
        /// page, the query differs, or the file was reset. Read page 1 again.
        public var isStaleCursor: Bool {
            if case .failed(let code, _) = self { return code == CoreAPIV1.CoreErrorCode.staleCursor.rawValue }
            return false
        }
    }

    /// `request` as a call: answered at once, on the caller's thread.
    public func call(_ request: CoreAPIV1.Request) throws -> CoreAPIV1.Result {
        let raw = try reader.callRaw(JSONEncoder().encode(CoreAPIV1.RequestEnvelope.attributed(request)))
        let response: CoreAPIV1.ResponseEnvelope
        do {
            response = try JSONDecoder().decode(CoreAPIV1.ResponseEnvelope.self, from: raw)
        } catch {
            throw ReadError.undecodable(String(describing: error))
        }
        return try Self.result(of: response)
    }

    /// `request` as a submit, for a read that may run long (search, decision 3): cancelling the calling task
    /// ends the wait with `CancellationError` and cancels the read in the core.
    public func submit(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.Result {
        let envelope = try JSONEncoder().encode(CoreAPIV1.RequestEnvelope.attributed(request))
        return try Self.result(of: await reader.submitRaw(envelope))
    }

    static func result(of response: CoreAPIV1.ResponseEnvelope) throws -> CoreAPIV1.Result {
        if response.ok, let result = response.result { return result }
        guard let error = response.error else { throw ReadError.unexpectedResult }
        // STO-5: a damaged store (the reader core's SQLite read a malformed page) is the app's to offer Reset Mail
        // Storage for, not a failed read; the bridge has reported it (`MailStorageDamageMonitor`).
        if error.code == .storeCorrupt { throw MailStorageDamaged(detail: error.message) }
        throw ReadError.failed(code: error.code.rawValue, message: error.message)
    }

    // MARK: Undo and queued changes (client-runtime A5)

    /// The device user's undo stack (`UndoStack`), newest first: at most 20 entries, each open 10 minutes.
    public func undoStack(scope: String? = nil) throws -> [CoreAPIV1.UndoEntry] {
        guard case .undoStackResult(let stack) = try call(.undoStack(.init(scope: scope))) else { throw ReadError.unexpectedResult }
        return stack.entries
    }

    /// The journal rows of these changes (`MailIntents{operationIDs}`); a change the journal doesn't have is left out.
    public func mailIntents(operationIDs: [String]) throws -> [CoreAPIV1.MailIntentRecord] {
        guard !operationIDs.isEmpty else { return [] }
        guard case .mailIntentsResult(let rows) = try call(.mailIntents(.init(operationIDs: operationIDs))) else {
            throw ReadError.unexpectedResult
        }
        return rows.intents
    }

    // MARK: Lists

    /// `MailboxPage`: with the query's triage context, each row's reminder chip too (P5-T2a).
    public func mailboxPage(_ query: CoreAPIV1.MailboxQuery) throws -> [MailboxListMessage] {
        guard case .mailboxPageResult(let page) = try call(.mailboxPage(.init(query: query))) else { throw ReadError.unexpectedResult }
        return page.messages.map(CoreReadMapping.listMessage)
    }

    /// `MailboxRows` (client-runtime B3, #32): one page of the list's conversation rows after `cursor` (nil: the first
    /// page), `query.limit` rows at most, and the cursor of the page after it (nil at the list's end). A cursor read
    /// before any later write answers `stale_cursor` (`ReadError.isStaleCursor`): read page 1 again.
    ///
    /// `grouping` (#97): nil groups the list into conversations; `.message` makes each message its own row (Sent, an
    /// account's folder other than its Inbox); `.newest` lists each conversation's newest message in the list alone
    /// (Starred). A cursor answers only the grouping it was read with.
    public func mailboxRows(
        _ query: CoreAPIV1.MailboxQuery, after cursor: String?, grouping: CoreAPIV1.MailboxRowsGrouping? = nil
    ) throws -> (rows: [CoreAPIV1.ConversationRow], next: String?) {
        let page = try mailboxRowsPage(query, after: cursor, grouping: grouping)
        return (page.rows, page.next)
    }

    /// `MailboxRows` with the list's older mail (scroll past the window, phase 2): `older` is set on a folder-backed
    /// list's last page (`next` nil) while a windowed account-folder of it has older mail still to load
    /// (`.available`, or `.failed` with `retryAfter`, seconds since 1970, when a scroll may ask again); nil when the
    /// list is whole. Rows below that folder's edge wait until `CoreMailStoreWriting.loadOlderMail` brings them.
    public func mailboxRowsPage(
        _ query: CoreAPIV1.MailboxQuery, after cursor: String?, grouping: CoreAPIV1.MailboxRowsGrouping? = nil
    ) throws -> CoreAPIV1.MailboxRowsResult {
        guard case .mailboxRowsResult(let page) = try call(.mailboxRows(.init(
            query: query, after: cursor, grouping: grouping
        ))) else {
            throw ReadError.unexpectedResult
        }
        return page
    }

    public func mailboxCount(_ query: CoreAPIV1.MailboxQuery) throws -> Int {
        guard case .mailboxCountResult(let result) = try call(.mailboxCount(.init(query: query))) else { throw ReadError.unexpectedResult }
        return result.count
    }

    /// `UnreadCounts`: the list's conversations with an unread message.
    public func unreadConversations(path: String, accounts: MailboxAccountFilter, query: String) throws -> Int {
        guard case .unreadCountsResult(let result) = try call(.unreadCounts(.init(
            path: path, accounts: CoreReadMapping.filter(accounts), query: query.isEmpty ? nil : query
        ))) else { throw ReadError.unexpectedResult }
        return result.conversations
    }

    /// `UnreadCounts{path: INBOX, byNode}`: each Sync Node's part of the Inbox count (a Node all of whose accounts
    /// here count its unread conversations), by lowercase Node ID: the number a push from it badges.
    public func inboxNodeParts(accounts: MailboxAccountFilter) throws -> [String: Int] {
        guard case .unreadCountsResult(let result) = try call(.unreadCounts(.init(
            path: "INBOX", accounts: CoreReadMapping.filter(accounts), byNode: true
        ))) else { throw ReadError.unexpectedResult }
        return Dictionary((result.nodes ?? []).map { ($0.nodeID, $0.conversations) }, uniquingKeysWith: +)
    }

    public func folderUnreadCounts(accountID: AccountID) throws -> [String: Int] {
        guard case .folderUnreadCountsResult(let result) = try call(.folderUnreadCounts(.init(accountID: accountID.rawValue)))
        else { throw ReadError.unexpectedResult }
        return Dictionary(result.folders.map { ($0.path, $0.unread) }, uniquingKeysWith: { $1 })
    }

    /// `FolderUnreadCounts` with `pathsOnly`: the folders `folderUnreadCounts` lists, and no count read behind them
    /// (a caller that wants only the paths: core sync audit ST-3).
    public func folderPaths(accountID: AccountID) throws -> Set<String> {
        guard case .folderUnreadCountsResult(let result) = try call(.folderUnreadCounts(.init(
            accountID: accountID.rawValue, pathsOnly: true
        ))) else { throw ReadError.unexpectedResult }
        return Set(result.folders.map(\.path))
    }

    // MARK: Conversation and reader

    public func threadDetail(messageID: MessageID, scope: MailboxAccountFilter) throws -> [MessageSummary] {
        try threadDetailWithDrafts(messageID: messageID, scope: scope).messages
    }

    /// The conversation (its drafts left out, unless one was asked for) and those drafts, as the reply offers
    /// them (core-api-v1 `ThreadDetailResult.drafts`).
    public func threadDetailWithDrafts(
        messageID: MessageID, scope: MailboxAccountFilter
    ) throws -> (messages: [MessageSummary], drafts: [ThreadServerDraft]) {
        guard case .threadDetailResult(let result) = try call(.threadDetail(.init(
            messageID: messageID.rawValue, scope: CoreReadMapping.filter(scope)
        ))) else { throw ReadError.unexpectedResult }
        return (result.messages.map(CoreReadMapping.summary), result.drafts.map(CoreReadMapping.serverDraft))
    }

    public func messageAccount(_ messageID: MessageID) throws -> AccountID? {
        guard case .messageAccountResult(let result) = try call(.messageAccount(.init(messageID: messageID.rawValue)))
        else { throw ReadError.unexpectedResult }
        return result.accountID.map { AccountID($0) }
    }

    public func thread(id: ThreadID) throws -> MailThread? {
        guard case .readThreadResult(let result) = try call(.readThread(.init(threadID: id.rawValue)))
        else { throw ReadError.unexpectedResult }
        return result.thread.map(CoreReadMapping.thread)
    }

    public func attachments(messageID: MessageID) throws -> [SQLiteIncomingAttachmentMetadata] {
        guard case .messageAttachmentsResult(let result) = try call(.messageAttachments(.init(messageID: messageID.rawValue)))
        else { throw ReadError.unexpectedResult }
        return result.attachments.map(CoreReadMapping.attachment)
    }

    // MARK: Folders and sources

    public func mailboxes(accounts: MailboxAccountFilter, limit: Int) throws -> [Mailbox] {
        guard case .mailboxesResult(let result) = try call(.mailboxes(.init(
            accounts: CoreReadMapping.filter(accounts), limit: min(max(limit, 0), CoreAPIV1.mailboxesLimitMaximum)
        ))) else { throw ReadError.unexpectedResult }
        return result.mailboxes.map(CoreReadMapping.mailbox)
    }

    /// The core's `account_mail_sources` rows; an account without one is Direct at generation 0.
    public func mailSources() throws -> [AccountMailSource] {
        guard case .mailSourcesResult(let result) = try call(.mailSources(.init())) else { throw ReadError.unexpectedResult }
        return try result.sources.map(CoreReadMapping.mailSource)
    }

    /// One account's source: its row, else Direct at generation 0 (as `SQLiteMailStore.mailSource`).
    /// Only that row is validated, as the GRDB read validates only the row it reads.
    public func mailSource(accountID: AccountID) throws -> AccountMailSource {
        guard case .mailSourcesResult(let result) = try call(.mailSources(.init())) else { throw ReadError.unexpectedResult }
        guard let row = result.sources.first(where: { $0.accountID == accountID.rawValue }) else { return .direct(accountID) }
        return try CoreReadMapping.mailSource(row)
    }

    // MARK: Change log

    public func changes(since seq: Int64, limit: Int) throws -> [CoreChangeEntry] {
        try changePage(since: seq, limit: limit).entries
    }

    /// `ChangesSince` with the core file's epoch (the replay restarts on a new one).
    public func changePage(since seq: Int64, limit: Int) throws -> CoreChangePage {
        guard case .changesSinceResult(let result) = try call(.changesSince(.init(
            seq: Int(max(0, seq)), limit: min(max(limit, CoreAPIV1.changesSinceLimitMinimum), CoreAPIV1.changesSinceLimitMaximum)
        ))) else { throw ReadError.unexpectedResult }
        return CoreChangePage(entries: result.changes.map(CoreReadMapping.change), epoch: result.epoch)
    }

    /// `TrimChanges` (the writer core only; a reader answers `forbidden`). Returns how many went.
    @discardableResult
    public func trimChangeLog(below seq: Int64) throws -> Int {
        guard case .trimChangesResult(let result) = try call(.trimChanges(.init(belowSeq: Int(max(0, seq)))))
        else { throw ReadError.unexpectedResult }
        return result.deleted
    }
}

extension CoreReadClient: CoreChangeLog {
    public func trimChanges(below seq: Int64) throws {
        try trimChangeLog(below: seq)
    }
}

/// Core row ↔ app model. Each `to*` is the inverse of its mapping, for the round-trip tests and
/// for anything that hands app values to the core. Package-wide: PlainpostUI's projection source maps
/// through it too.
/// A draft of a conversation, kept out of its messages: the message (with its body and Bcc) and the server copy a
/// reply continuing it takes over (`Draft.serverDraftUID` in `serverDraftMailboxID`). `draftID` is this device's
/// draft whose copy it is; nil when none here is (another device's or app's draft).
public struct ThreadServerDraft: Equatable, Sendable {
    public let message: MessageSummary
    public let accountID: AccountID
    public let mailboxPath: String
    public let uid: Int
    public let draftID: DraftID?

    public init(message: MessageSummary, accountID: AccountID, mailboxPath: String, uid: Int, draftID: DraftID? = nil) {
        self.message = message
        self.accountID = accountID
        self.mailboxPath = mailboxPath
        self.uid = uid
        self.draftID = draftID
    }
}

package enum CoreReadMapping {
    package static func filter(_ filter: MailboxAccountFilter) -> CoreAPIV1.AccountFilter {
        switch filter {
        case .all: .init(all: true, ids: [])
        case .accounts(let ids): .init(all: false, ids: ids.map(\.rawValue).sorted())
        }
    }

    package static func seconds(_ date: Date?) -> Double? { date?.timeIntervalSince1970 }
    package static func date(_ seconds: Double?) -> Date? { seconds.map(Date.init(timeIntervalSince1970:)) }

    package static func listMessage(_ m: CoreAPIV1.MailboxListMessage) -> MailboxListMessage {
        MailboxListMessage(
            id: MessageID(m.id), threadID: m.threadID.map { ThreadID($0) }, from: EmailAddress(m.from),
            fromDisplayName: m.fromDisplayName, subject: m.subject, preview: m.preview,
            smartCategory: SmartCategory(rawValue: m.smartCategory) ?? .unknown,
            smartPriority: SmartPriority(rawValue: m.smartPriority) ?? .normal,
            smartRequiresAction: m.smartRequiresAction, smartConfidence: m.smartConfidence, labels: m.labels,
            isSeen: m.isSeen, mailboxPath: m.mailboxPath, isDeleted: m.isDeleted, sentAt: date(m.sentAt),
            accountID: m.accountID.map { AccountID($0) }, isFlagged: m.isFlagged,
            returnedReminderAt: date(m.returnedReminderAt)
        )
    }

    package static func toCore(_ m: MailboxListMessage) -> CoreAPIV1.MailboxListMessage {
        .init(
            id: m.id.rawValue, threadID: m.threadID?.rawValue, from: m.from.rawValue, fromDisplayName: m.fromDisplayName,
            subject: m.subject, preview: m.preview, smartCategory: m.smartCategory.rawValue,
            smartPriority: m.smartPriority.rawValue, smartRequiresAction: m.smartRequiresAction,
            smartConfidence: m.smartConfidence, labels: m.labels, isSeen: m.isSeen, isFlagged: m.isFlagged,
            mailboxPath: m.mailboxPath, isDeleted: m.isDeleted, sentAt: seconds(m.sentAt), accountID: m.accountID?.rawValue,
            returnedReminderAt: seconds(m.returnedReminderAt)
        )
    }

    package static func summary(_ m: CoreAPIV1.MessageSummary) -> MessageSummary {
        MessageSummary(
            id: MessageID(m.id), threadID: m.threadID.map { ThreadID($0) }, from: EmailAddress(m.from),
            fromDisplayName: m.fromDisplayName, subject: m.subject, preview: m.preview,
            smartCategory: SmartCategory(rawValue: m.smartCategory) ?? .unknown, labels: m.labels, isSeen: m.isSeen,
            mailboxPath: m.mailboxPath, isDeleted: m.isDeleted, body: m.body, bodyHTML: m.bodyHTML, sentAt: date(m.sentAt),
            rfcMessageID: m.rfcMessageID, inReplyTo: m.inReplyTo, references: m.references,
            replyTo: m.replyTo.map { EmailAddress($0) }, to: m.to.map { EmailAddress($0) }, cc: m.cc.map { EmailAddress($0) }
        )
        .flagged(m.isFlagged)
        .withBcc(m.bcc.map { EmailAddress($0) })
        .withListUnsubscribe(m.listUnsubscribe.map {
            ListUnsubscribe(httpsURL: $0.httpsURL.flatMap(URL.init(string:)), mailto: $0.mailto.flatMap(URL.init(string:)), oneClick: $0.oneClick)
        })
    }

    package static func toCore(_ m: MessageSummary) -> CoreAPIV1.MessageSummary {
        .init(
            id: m.id.rawValue, threadID: m.threadID?.rawValue, from: m.from.rawValue, fromDisplayName: m.fromDisplayName,
            subject: m.subject, preview: m.preview, body: m.body, bodyHTML: m.bodyHTML, smartCategory: m.smartCategory.rawValue,
            labels: m.labels, isSeen: m.isSeen, isFlagged: m.isFlagged, bcc: m.bcc.map(\.rawValue),
            listUnsubscribe: m.listUnsubscribe.map {
                .init(httpsURL: $0.httpsURL?.absoluteString, mailto: $0.mailto?.absoluteString, oneClick: $0.oneClick)
            },
            mailboxPath: m.mailboxPath, isDeleted: m.isDeleted, sentAt: seconds(m.sentAt), rfcMessageID: m.rfcMessageID,
            inReplyTo: m.inReplyTo, references: m.references, replyTo: m.replyTo?.rawValue, to: m.to.map(\.rawValue),
            cc: m.cc.map(\.rawValue)
        )
    }

    package static func thread(_ t: CoreAPIV1.MailThread) -> MailThread {
        MailThread(id: ThreadID(t.id), accountID: AccountID(t.accountID), subjectNormalized: t.subjectNormalized,
                   participantEmails: t.participantEmails.map { EmailAddress($0) })
    }

    package static func toCore(_ t: MailThread) -> CoreAPIV1.MailThread {
        .init(id: t.id.rawValue, accountID: t.accountID.rawValue, subjectNormalized: t.subjectNormalized,
              participantEmails: t.participantEmails.map(\.rawValue))
    }

    package static func attachment(_ a: CoreAPIV1.AttachmentMetadata) -> SQLiteIncomingAttachmentMetadata {
        SQLiteIncomingAttachmentMetadata(partPath: a.partPath, filename: a.filename, mimeType: a.mimeType,
                                         byteCount: a.byteCount, sha256: a.sha256, contentID: a.contentID,
                                         isPending: a.pending == true)
    }

    package static func toCore(_ a: SQLiteIncomingAttachmentMetadata) -> CoreAPIV1.AttachmentMetadata {
        .init(partPath: a.partPath, filename: a.filename, mimeType: a.mimeType, byteCount: a.byteCount,
              sha256: a.sha256, contentID: a.contentID, pending: a.isPending ? true : nil)
    }

    package static func mailbox(_ m: CoreAPIV1.MailboxRow) -> Mailbox {
        Mailbox(id: MailboxID(m.id), accountID: AccountID(m.accountID), name: m.name, path: m.path,
                specialUse: m.specialUse, isSelectable: m.isSelectable)
    }

    package static func toCore(_ m: Mailbox) -> CoreAPIV1.MailboxRow {
        .init(id: m.id.rawValue, accountID: m.accountID.rawValue, name: m.name, path: m.path,
              specialUse: m.specialUse, isSelectable: m.isSelectable)
    }

    /// A row Swift's own validation refuses (`AccountMailSource.init`) throws, as the GRDB read does.
    package static func mailSource(_ s: CoreAPIV1.MailSourceRow) throws -> AccountMailSource {
        guard let kind = AccountMailSourceKind(rawValue: s.source) else {
            throw AccountMailSourceError.invalidSource
        }
        let mode = try s.mode.map { raw -> NodeBackedMode in
            guard let mode = NodeBackedMode(rawValue: raw) else { throw AccountMailSourceError.invalidSource }
            return mode
        }
        return try AccountMailSource(
            accountID: AccountID(s.accountID), kind: kind, mode: mode, nodeID: s.nodeID,
            logicalMailboxID: s.logicalMailboxID, providerIdentity: s.providerIdentity, generation: Int64(s.generation)
        )
    }

    package static func toCore(_ s: AccountMailSource) -> CoreAPIV1.MailSourceRow {
        .init(accountID: s.accountID.rawValue, source: s.kind.rawValue, mode: s.mode?.rawValue, nodeID: s.nodeID,
              logicalMailboxID: s.logicalMailboxID, providerIdentity: s.providerIdentity, generation: Int(s.generation))
    }

    package static func change(_ c: CoreAPIV1.CoreChange) -> CoreChangeEntry {
        CoreChangeEntry(seq: Int64(c.seq), kind: c.change, ids: c.ids, created: Date(timeIntervalSince1970: c.created),
                        move: c.detail.map { CoreChangeMove(message: MessageID($0.message), from: $0.from, to: $0.to) },
                        source: c.source.map {
                            CoreSourceChange(account: AccountID($0.account), from: $0.from, to: $0.to,
                                             generation: Int64($0.generation), endDirectWork: $0.endDirectWork)
                        },
                        accountIDs: c.accountIDs ?? [], threadIDs: c.threadIDs ?? [])
    }
}

extension CoreReadClient.ReadError: MailActionFailureDescribing {
    /// A read the core refused as over its reply bound has its own copy on both apps (issue #7); the others
    /// stay generic.
    public var mailActionFailureKind: MailActionFailureKind? { isReplyTooLarge ? .tooLargeToLoad : nil }

    /// The code only: never the core's message, which can name what was read.
    public var mailActionDiagnosticCode: String {
        switch self {
        case .failed(let code, _): "failed(\(code))"
        case .unexpectedResult: "unexpectedResult"
        case .undecodable: "undecodable"
        }
    }
}

