import Foundation
import GRDB
import PlainpostCore
import PlainpostProtocolTypes

// Message, thread, mailbox-copy, attachment, seen-intent and count reads of the store (phase 5 batch P5-r1): each
// asks the store's core (`coreReads()`, the Rows requests of core-api-v1) and keeps what it made of its rows before:
// its error for no row, the columns it read (`withoutColumns`), its attachment checks. The SQL they replaced is
// pinned by core/store/sqlite/testdata/query-fixture-rows-* (Swift's answers over the same rows).

extension SQLiteMailStore {
    public var mailboxes: [Mailbox] {
        (try? readMailboxes()) ?? []
    }

    public func mailboxes(limit: Int, accountID: AccountID? = nil) throws -> [Mailbox] {
        try mailboxes(limit: limit, accountFilter: MailboxAccountFilter(accountID))
    }

    /// Up to `limit` mailboxes of the filter's accounts, by id.
    public func mailboxes(limit: Int, accountFilter: MailboxAccountFilter) throws -> [Mailbox] {
        let boundedLimit = max(0, limit)
        guard boundedLimit > 0 else { return [] }
        return try coreReads().mailboxes(accounts: accountFilter, limit: boundedLimit)
    }

    /// The account's folder paths, each once, by path ignoring ASCII case, then by its bytes.
    public func mailboxPaths(accountID: AccountID) throws -> [String] {
        let rows = try coreReads().mailboxes(accounts: .accounts([accountID]), limit: CoreAPIV1.mailboxesLimitMaximum)
        return Array(Set(rows.map(\.path))).sorted(by: CoreReadMapping.noCaseThenBytes)
    }

    /// One account's mailboxes ordered by path (its bytes), as `JunkMailbox.path(in:)` reads them.
    func accountMailboxesByPath(accountID: AccountID) throws -> [Mailbox] {
        try coreReads().mailboxes(accounts: .accounts([accountID]), limit: CoreAPIV1.mailboxesLimitMaximum)
            .sorted { $0.path.utf8.lexicographicallyPrecedes($1.path.utf8) }
    }

    public var messages: [MessageSummary] {
        (try? readMessages()) ?? []
    }

    /// `messages` with no body read (P5-r6's `bodies: false`).
    public var messagesWithoutBodies: [MessageSummary] {
        let rows = try? coreReads().messages(.init(kind: .all), order: .id, bodies: false)
        return rows?.map { $0.withoutColumns(bcc: true, listUnsubscribe: true) } ?? []
    }

    public func message(id: MessageID) -> MessageSummary? {
        (try? messageSummary(id: id)) ?? nil
    }

    /// One account's messages, deleted ones included. Old cached rows may lack messages.account_id, so ownership
    /// falls back to membership, then thread.
    /// Read in pages (`wholeRows`): the account's every body in one reply was 501 MB on a large phone store.
    public func messages(accountID: AccountID? = nil) -> [MessageSummary] {
        guard let accountID else { return messages }
        return (try? wholeRows(.init(kind: .account, accountID: accountID.rawValue))) ?? []
    }

    /// The whole messages among `ids` (deleted ones included), oldest first; read in batches under the core's reply
    /// bound (`CoreReadClient.messages(ids:)`).
    public func wholeMessages(ids: [MessageID]) throws -> [MessageSummary] {
        guard !ids.isEmpty else { return [] }
        return try coreReads().messages(ids: ids).map { $0.withoutColumns(bcc: true, listUnsubscribe: true) }
    }

    /// The messages `filter` picks, by id, each whole: the rows are read without bodies in one reply (a few hundred
    /// bytes each), then whole by id in batches (`CoreReadClient.bodyRowIDsPerRequest`), so no reply carries the
    /// mailbox's every body (core-api-v1 reply_too_large). bcc and List-Unsubscribe aren't read.
    func wholeRows(_ filter: CoreAPIV1.MessagesFilter) throws -> [MessageSummary] {
        let client = try coreReads()
        let headers = try client.messages(filter, order: .id, bodies: false)
        guard !headers.isEmpty else { return [] }
        let byID = Dictionary(
            try client.messages(ids: headers.map(\.id)).map { ($0.id, $0) }, uniquingKeysWith: { first, _ in first }
        )
        // In the headers' order (by id); a message deleted between the two reads is left out.
        return headers.compactMap { byID[$0.id]?.withoutColumns(bcc: true, listUnsubscribe: true) }
    }

    /// `messages(accountID:)` without the bodies (each body empty, no HTML; nil: every account's, as
    /// `messagesWithoutBodies`), by id.
    public func messagesWithoutBodies(accountID: AccountID?) throws -> [MessageSummary] {
        let filter: CoreAPIV1.MessagesFilter = accountID.map { .init(kind: .account, accountID: $0.rawValue) } ?? .init(kind: .all)
        return try coreReads().messages(filter, order: .id, bodies: false)
            .map { $0.withoutColumns(bcc: true, listUnsubscribe: true) }
    }

    /// The messages of `messages(accountID:)` that `isIncluded` picks, each whole, in the same order (by id). The pick
    /// runs over the rows read without their bodies (it sees none), and only the picked messages are read with
    /// theirs. Every body of an account is its mailbox: on a large phone store that one reply was 501 MB, and copying
    /// it out of the core aborted the app (2026-11-17), so a caller that wants a few of an account's messages reads
    /// them this way.
    public func messages(
        accountID: AccountID?, where isIncluded: (MessageSummary) -> Bool
    ) throws -> [MessageSummary] {
        try messages(accountID: accountID, picking: { rows in rows.filter(isIncluded) })
    }

    /// `messages(accountID:where:)` for a pick that needs the rows together (a message and its conversation, whose
    /// key is the message's): `pick` gets every body-free row and answers the ones to read whole.
    public func messages(
        accountID: AccountID?, picking pick: ([MessageSummary]) -> [MessageSummary]
    ) throws -> [MessageSummary] {
        let picked = pick(try messagesWithoutBodies(accountID: accountID)).map(\.id)
        return try wholeMessages(ids: picked)
            .sorted { $0.id.rawValue.utf8.lexicographicallyPrecedes($1.id.rawValue.utf8) }
    }

    /// Body-free keyset batches for opaque notification token resolution. Keep the
    /// same explicit/membership/thread ownership precedence as `messages(accountID:)`.
    /// A caller cannot accidentally materialize an entire mailbox with Int.max.
    package func notificationMessageIDs(
        accountFilter: MailboxAccountFilter, after: MessageID?, limit: Int = 256
    ) throws -> [MessageID] {
        guard limit > 0 else { return [] }
        return try coreReads().notificationMessageIDs(accounts: accountFilter, after: after, limit: limit)
    }

    package func notificationMessageIDs(
        accountID: AccountID?, after: MessageID?, limit: Int = 256
    ) throws -> [MessageID] {
        try notificationMessageIDs(accountFilter: MailboxAccountFilter(accountID), after: after, limit: limit)
    }

    /// Notification resolver ownership without the legacy full-message fallback.
    package func notificationMessageAccountID(_ messageID: MessageID) throws -> AccountID? {
        try coreReads().messageAccount(messageID)
    }

    public func messageSummary(id: MessageID) throws -> MessageSummary? {
        try coreReads().messages(ids: [id]).first
    }

    /// The message's image parts that its HTML can show inline, within the resolver's limits.
    public func inlineImageParts(messageID: MessageID) throws -> [InlineImagePart] {
        try coreReads().inlineImageParts(messageID: messageID, maximumBytes: InlineImageResolver.maximumImageBytes)
    }

    public func incomingMessageAttachments(
        messageID: MessageID
    ) throws -> [IncomingMessageAttachmentPayload] {
        let reads = try coreReads()
        let metadata = try Self.storedAttachmentMetadata { try reads.attachments(messageID: messageID) }
        return try metadata.map { stored in
            guard stored.byteCount <= IncomingMessageAttachmentPayload.maximumDecodedBytesPerAttachment else {
                throw PlainpostError.validationFailed("Stored incoming attachment collection is invalid.")
            }
            let data = stored.byteCount == 0 ? Data() : try reads.attachmentBytes(
                messageID: messageID, partPath: stored.partPath, offset: 0, length: stored.byteCount
            )
            guard let data else {
                throw PlainpostError.validationFailed("Stored incoming attachment collection changed during read.")
            }
            let payload = IncomingMessageAttachmentPayload(
                partPath: stored.partPath,
                filename: stored.filename,
                mimeType: stored.mimeType,
                data: data,
                contentID: stored.contentID
            )
            guard payload.byteCount == stored.byteCount,
                  payload.sha256 == stored.sha256,
                  payload.partPath == stored.partPath,
                  payload.filename == stored.filename,
                  payload.mimeType == stored.mimeType,
                  Self.validIncomingAttachment(payload)
            else {
                throw PlainpostError.validationFailed(
                    "Stored incoming attachment payload is invalid."
                )
            }
            return payload
        }
    }

    public func incomingMessageAttachmentMetadata(
        messageID: MessageID
    ) throws -> [SQLiteIncomingAttachmentMetadata] {
        let reads = try coreReads()
        return try Self.storedAttachmentMetadata { try reads.attachments(messageID: messageID) }
    }

    /// The core's attachment rows; rows that break the stored invariants throw Swift's error for them.
    private static func storedAttachmentMetadata(
        _ read: () throws -> [SQLiteIncomingAttachmentMetadata]
    ) throws -> [SQLiteIncomingAttachmentMetadata] {
        do {
            return try read()
        } catch CoreReadClient.ReadError.failed(code: "internal", let message)
            where message.contains("stored incoming attachment collection is invalid") {
            throw PlainpostError.validationFailed("Stored incoming attachment collection is invalid.")
        }
    }

    public func incomingMessageAttachmentChunk(
        messageID: MessageID,
        partPath: String,
        offset: Int,
        length: Int
    ) throws -> SQLiteIncomingAttachmentChunk? {
        guard offset >= 0,
              offset <= IncomingMessageAttachmentPayload.maximumDecodedBytesPerAttachment,
              (1 ... 512 * 1_024).contains(length),
              let metadata = try incomingMessageAttachmentMetadata(messageID: messageID)
                .first(where: { $0.partPath == partPath }),
              offset <= metadata.byteCount else {
            return nil
        }
        guard let data = try coreReads().attachmentBytes(
            messageID: messageID, partPath: partPath, offset: offset, length: length
        ) else {
            return nil
        }
        let (end, overflow) = offset.addingReportingOverflow(data.count)
        guard data.count <= length,
              !overflow,
              end <= metadata.byteCount else {
            throw PlainpostError.validationFailed(
                "Stored incoming attachment chunk is invalid."
            )
        }
        return SQLiteIncomingAttachmentChunk(
            metadata: metadata,
            offset: offset,
            data: data
        )
    }

    public func messageSummaries(ids: [MessageID]) throws -> [MessageSummary] {
        guard !ids.isEmpty else { return [] }
        return try coreReads().messages(ids: ids).map { $0.withoutColumns(bcc: true) }
    }

    public func messageSummaries(threadID: ThreadID) throws -> [MessageSummary] {
        try coreReads().messages(.init(kind: .thread, threadID: threadID.rawValue), order: .oldestFirst)
            .map { $0.withoutColumns(bcc: true) }
    }

    public func messageSummaries(threadID: ThreadID, accountID: AccountID) throws -> [MessageSummary] {
        try coreReads().messages(
            .init(kind: .thread, accountID: accountID.rawValue, threadID: threadID.rawValue), order: .oldestFirst
        ).map { $0.withoutColumns(bcc: true) }
    }

    public func desiredSeenState(messageID: MessageID) throws -> Bool? {
        try coreReads().seenIntents(messageIDs: [messageID])[messageID]
    }

    /// Live messages with a copy in `mailboxPath` (any ASCII case), by id. Pre-membership stores and unit fixtures
    /// only persisted messages.mailbox_path: the core reads that only while no mailbox membership exists at all.
    /// Read in pages (`wholeRows`). A caller that shows rows only reads `messagesWithoutBodies(inMailboxPath:)`.
    public func messages(inMailboxPath mailboxPath: String, accountID: AccountID? = nil) -> [MessageSummary] {
        (try? wholeRows(.init(kind: .mailbox, accountID: accountID?.rawValue, path: mailboxPath))) ?? []
    }

    /// `messages(inMailboxPath:accountID:)` without the bodies (each body empty, no HTML), by id.
    public func messagesWithoutBodies(inMailboxPath mailboxPath: String, accountID: AccountID? = nil) -> [MessageSummary] {
        let rows = try? coreReads().messages(
            .init(kind: .mailbox, accountID: accountID?.rawValue, path: mailboxPath), order: .id, bodies: false
        )
        return rows?.map { $0.withoutColumns(bcc: true, listUnsubscribe: true) } ?? []
    }

    /// Unread, non-deleted messages per mailbox path for one account, read through
    /// `mailbox_messages` membership. Every path the account has mail in is a key, so a
    /// folder of read mail maps to 0; this is also the only folder list a Node mirror
    /// account has, since the mirror writes memberships but no `mailboxes` rows. Paths
    /// group case-insensitively, and the inbox leaves out messages a rule kept out of it,
    /// as the inbox list does. Before any membership exists, legacy rows group by their
    /// own `mailbox_path`, owned by their account or else their thread's account (as
    /// `messages(inMailboxPath:accountID:)` resolves them).
    ///
    /// A Sync Node account that keeps only its recent mail shows the Node's own count
    /// instead, so its folders agree with the badge. The core's `FolderUnreadCounts` (P4-e1).
    public func folderUnreadCounts(accountID: AccountID) throws -> [String: Int] {
        try coreReads().folderUnreadCounts(accountID: accountID)
    }

    /// The folders `folderUnreadCounts` lists, without the counts: for a caller that wants only the paths.
    public func folderPaths(accountID: AccountID) throws -> Set<String> {
        try coreReads().folderPaths(accountID: accountID)
    }

    public func activeMessageCount() throws -> Int {
        try coreReads().messageCounts(accountIDs: []).active
    }

    /// Counts active messages owned by one account. Legacy rows without an
    /// explicit owner follow the same exclusive membership/thread fallback as
    /// `messages(accountID:)`; ambiguous and unowned rows are excluded.
    public func activeMessageCount(accountID: AccountID) throws -> Int {
        try coreReads().messageCounts(accountIDs: [accountID]).accounts[accountID] ?? 0
    }

    public var threads: [MailThread] {
        (try? readThreads()) ?? []
    }

    public func thread(id: ThreadID) throws -> MailThread? {
        try coreReads().thread(id: id)
    }

    public func accountID(forMessageID messageID: MessageID) -> AccountID? {
        (try? coreReads().messageAccount(messageID)) ?? nil
    }

    /// Every mailbox a message has a copy in. `messages.mailbox_path` names only the copy sync
    /// committed last (a Gmail message in INBOX can read `[Gmail]/All Mail` there).
    public func mailboxPaths(forMessage messageID: MessageID) throws -> [String] {
        var paths: [String] = []
        for copy in try coreReads().memberships(.copies, messageID: messageID) where paths.last != copy.mailboxPath {
            paths.append(copy.mailboxPath)
        }
        return paths
    }

    public func membership(for messageID: MessageID) throws -> MailboxMessageMembership {
        guard let membership = try coreReads().memberships(.first, messageID: messageID).first else {
            throw PlainpostError.notFound("Message mailbox membership was not found.")
        }
        return membership
    }

    /// The copy of a message an archive or delete acts on. A message can have
    /// several copies (a self-addressed message in INBOX and Sent), and
    /// `messages.mailbox_path` is only the copy sync committed last, so:
    /// - with `shownIn`, the copy in that mailbox (with `uid`, exactly that
    ///   one), preferring a provider key over a local one; it throws, before
    ///   any server contact, when that mailbox holds no such copy;
    /// - without it, the INBOX copy, else the copy in `messages.mailbox_path`.
    public func actionMembership(
        for messageID: MessageID, shownIn mailboxPath: String? = nil, uid: Int? = nil
    ) throws -> MailboxMessageMembership {
        if let mailboxPath {
            // INBOX in any case reads the Inbox (the core compares it case-insensitively); another path exactly.
            let shown = mailboxPath.caseInsensitiveCompare("INBOX") == .orderedSame ? "INBOX" : mailboxPath
            guard let found = try coreReads().memberships(.action, messageID: messageID, mailboxPath: shown, uid: uid).first
            else {
                throw PlainpostError.validationFailed(
                    "This message is no longer in \(mailboxPath). Refresh, then try again."
                )
            }
            return found
        }
        guard let found = try coreReads().memberships(.action, messageID: messageID).first else {
            throw PlainpostError.validationFailed("This message changed. Sync, then try again.")
        }
        return found
    }

    /// `actionMembership(for:)` without a shown mailbox.
    public func displayedMembership(for messageID: MessageID) throws -> MailboxMessageMembership {
        try actionMembership(for: messageID)
    }

    /// The other server UIDs of `membership`'s message in the same mailbox and
    /// UIDVALIDITY. Some servers (Purelymail) deliver one message twice: two
    /// UIDs under one Message-ID, shown as one row. An archive or delete of
    /// that row moves every copy.
    public func duplicateCopyUIDs(of membership: MailboxMessageMembership) throws -> [Int] {
        try coreReads().memberships(
            .duplicates, messageID: membership.messageID, accountID: membership.accountID,
            mailboxPath: membership.mailboxPath, uidValidity: membership.uidValidity, uid: membership.uid
        ).map(\.uid)
    }

    public func membership(
        for messageID: MessageID,
        accountID: AccountID
    ) throws -> MailboxMessageMembership {
        let rows = try coreReads().memberships(.account, messageID: messageID, accountID: accountID)
        guard let first = rows.first else {
            throw PlainpostError.notFound("Message mailbox membership was not found for the explicit account.")
        }
        let identities = Set(rows.map { "\($0.mailboxPath)|\($0.uidValidity)|\($0.uid)" })
        guard identities.count == rows.count else {
            throw PlainpostError.validationFailed("Message mailbox membership is ambiguous for the explicit account.")
        }
        return first
    }

    public func membership(
        for messageID: MessageID,
        accountID: AccountID,
        mailboxPath: String,
        uidValidity: Int,
        uid: Int
    ) throws -> MailboxMessageMembership {
        guard let found = try coreReads().memberships(
            .exact, messageID: messageID, accountID: accountID, mailboxPath: mailboxPath, uidValidity: uidValidity, uid: uid
        ).first else {
            throw PlainpostError.validationFailed(
                "The mailbox flag membership is unavailable or changed."
            )
        }
        return found
    }

    /// The stored message an account holds under this Message-ID, if any.
    public func messageID(accountID: AccountID, rfcMessageID: String) throws -> MessageID? {
        try coreReads().messages(
            .init(kind: .rfcMessageID, accountID: accountID.rawValue, rfcMessageID: rfcMessageID), order: .id, limit: 1
        ).first?.id
    }

    public func hasInboxMembership(messageID: MessageID, accountID: AccountID) throws -> Bool {
        try !coreReads().memberships(.inbox, messageID: messageID, accountID: accountID).isEmpty
    }

    public func cachedUIDs(accountID: AccountID, mailboxPath: String, uidValidity: Int) throws -> Set<Int> {
        Set(try coreReads().memberships(.mailbox, accountID: accountID, mailboxPath: mailboxPath, uidValidity: uidValidity)
            .map(\.uid))
    }

    private func readMailboxes() throws -> [Mailbox] {
        try coreReads().mailboxes(accounts: .all, limit: CoreAPIV1.mailboxesLimitMaximum)
    }

    private func readThreads() throws -> [MailThread] {
        try coreReads().threads()
    }

    private func readMessages() throws -> [MessageSummary] {
        try wholeRows(.init(kind: .all))
    }

    func decodeMessage(_ row: Row) -> MessageSummary {
        let category: String = row["smart_category"]
        let labels: String = row["labels_json"]
        let referencesJSON: String = row["references_json"]
        let toEmails: String = row["to_emails"]
        let ccEmails: String = row["cc_emails"]
        let sentAt: Double? = row["sent_at"]
        return MessageSummary(
            id: MessageID(row["id"]),
            threadID: (row["thread_id"] as String?).map { ThreadID($0) },
            from: EmailAddress(row["from_email"]),
            fromDisplayName: row["from_display_name"],
            subject: row["subject"],
            preview: row["preview"],
            smartCategory: SmartCategory(rawValue: category) ?? .unknown,
            labels: parseLabelsJSON(labels),
            isSeen: row["is_seen"],
            mailboxPath: row["mailbox_path"],
            isDeleted: row["is_deleted"],
            body: row["body_text"],
            bodyHTML: row["body_html"],
            sentAt: sentAt.map(Date.init(timeIntervalSince1970:)),
            rfcMessageID: row["rfc_message_id"],
            inReplyTo: row["in_reply_to"],
            references: parseLabelsJSON(referencesJSON),
            replyTo: (row["reply_to_email"] as String?).map { EmailAddress($0) },
            to: toEmails.split(separator: "\n").map { EmailAddress(String($0)) },
            cc: ccEmails.split(separator: "\n").map { EmailAddress(String($0)) }
        ).flagged(row.hasColumn("is_flagged") ? row["is_flagged"] : false)
            .withBcc(row.hasColumn("bcc_emails")
                ? (row["bcc_emails"] as String).split(separator: "\n").map { EmailAddress(String($0)) }
                : [])
            .withListUnsubscribe(row.hasColumn("list_unsubscribe_json")
                ? (row["list_unsubscribe_json"] as String?).flatMap {
                    try? JSONDecoder().decode(ListUnsubscribe.self, from: Data($0.utf8))
                }
                : nil)
    }
}

extension MessageSummary {
    /// The row without the columns a store method didn't read before it moved to the core (P5-r1): `messages`,
    /// `messages(accountID:)` and `messages(inMailboxPath:)` read neither bcc nor List-Unsubscribe, and
    /// `messageSummaries` no bcc. The core reads every column.
    func withoutColumns(bcc: Bool, listUnsubscribe: Bool = false) -> MessageSummary {
        var row = self
        if bcc { row = row.withBcc([]) }
        if listUnsubscribe { row = row.withListUnsubscribe(nil) }
        return row
    }
}
