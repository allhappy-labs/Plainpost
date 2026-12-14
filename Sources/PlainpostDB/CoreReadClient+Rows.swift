import Foundation
import PlainpostCore
import PlainpostProtocolTypes

/// The Rows requests (core-api-v1 `Messages` … `MessageArrivals`, phase 5 batch P5-r1), typed as the app's models:
/// the message, thread, mailbox-copy, attachment, seen-intent and count reads `SQLiteMailStore+MessageReads` answers
/// through the store's core (`coreReads()`). Each answers rows; what a store method makes of them (its error for
/// no row, the columns it used to read) stays in that method.
extension CoreReadClient {
    /// The most ids one `Messages`, `SeenIntents` or `MessageArrivals` request names.
    public static let rowIDsPerRequest = CoreAPIV1.messagesIdsMaxItems

    /// The most ids one `Messages` request names when it reads bodies: a batch of large bodies stays far under the
    /// core's reply bound (core-api-v1 reply_too_large). A batch the core still refuses is read in halves.
    public static let bodyRowIDsPerRequest = 200

    /// The byte budget a read of whole bodies asks the core for (core-api-v1 `maxBytes`, issue 91): a page stops before
    /// the message that would take it past this, at its encoded size, and a part that alone can't fit comes by
    /// reference (`bodyRefs`), read back here with `MessageBody`, so no reply nears an iPhone's 32 MiB reply bound.
    public static let bodyPageBytes = 4 << 20

    /// Every column of the stored messages among `ids`, oldest first (sent time, none as 0, then id). Any number of
    /// ids: more than one request's worth are read in batches and ordered as one read would.
    public func messages(ids: [MessageID]) throws -> [MessageSummary] {
        let unique = Array(Set(ids.map(\.rawValue)))
        let batch = Self.bodyRowIDsPerRequest
        guard unique.count > batch else { return try messageBatch(unique).sorted(by: CoreReadMapping.oldestFirst) }
        var rows: [MessageSummary] = []
        for start in stride(from: 0, to: unique.count, by: batch) {
            rows += try messageBatch(Array(unique[start ..< min(start + batch, unique.count)]))
        }
        return rows.sorted(by: CoreReadMapping.oldestFirst)
    }

    /// One `Messages` read of `ids` in pages of `bodyPageBytes` (issue 91: each page's `next` reads the rest, each part
    /// by reference is read back); a reply the core still refuses (reply_too_large) is read again in halves, down to one
    /// message.
    private func messageBatch(_ ids: [String]) throws -> [MessageSummary] {
        do {
            var rows: [MessageSummary] = []
            var after: String?
            repeat {
                guard case .messagesResult(let result) = try call(.messages(.init(
                    ids: ids, maxBytes: Self.bodyPageBytes, after: after
                ))) else { throw ReadError.unexpectedResult }
                rows += try withReferencedBodies(result).map(CoreReadMapping.summary)
                after = result.next
            } while after != nil
            return rows
        } catch let error as ReadError where error.isReplyTooLarge && ids.count > 1 {
            let half = ids.count / 2
            return try messageBatch(Array(ids[..<half])) + messageBatch(Array(ids[half...]))
        }
    }

    /// `MessagesQuery`: the messages `filter` picks, in `order`, at most `limit` (nil: all), every column.
    public func messages(
        _ filter: CoreAPIV1.MessagesFilter, order: CoreAPIV1.MessagesQueryOrder, limit: Int? = nil
    ) throws -> [MessageSummary] {
        try messagesQueryPages(filter, order: order, limit: limit, bodies: nil, pageSize: Self.bodyRowIDsPerRequest)
            .map(CoreReadMapping.summary)
    }

    /// The most messages one `MessagesQuery` page holds (core-api-v1: `limit` is required, 1…1000).
    public static let messagesQueryPageLimit = CoreAPIV1.messagesQueryLimitMaximum

    /// `MessagesQuery` read a page at a time (client-runtime C1): each page holds at most `pageSize` messages and the
    /// next continues after its `next` cursor, until `limit` messages (nil: every one the filter picks) are read.
    func messagesQueryPages(
        _ filter: CoreAPIV1.MessagesFilter, order: CoreAPIV1.MessagesQueryOrder, limit: Int?, bodies: Bool?,
        pageSize: Int
    ) throws -> [CoreAPIV1.MessageSummary] {
        var messages: [CoreAPIV1.MessageSummary] = []
        var after: String?
        while true {
            let wanted = limit.map { $0 - messages.count } ?? Int.max
            guard wanted > 0 else { return messages }
            let page = min(wanted, pageSize, Self.messagesQueryPageLimit)
            guard case .messagesResult(let result) = try call(.messagesQuery(.init(
                filter: filter, order: order, limit: max(page, 1), after: after, bodies: bodies,
                maxBytes: bodies == false ? nil : Self.bodyPageBytes
            ))) else { throw ReadError.unexpectedResult }
            messages += try withReferencedBodies(result)
            guard let next = result.next else { return messages }
            after = next
        }
    }

    /// A budgeted page's messages (issue 91) with each part its `bodyRefs` names read back (`MessageBody`), so callers
    /// get whole messages; a message deleted since the page keeps that part empty, as the next read leaves it out.
    func withReferencedBodies(_ result: CoreAPIV1.MessagesResult) throws -> [CoreAPIV1.MessageSummary] {
        guard let refs = result.bodyRefs, !refs.isEmpty else { return result.messages }
        let partsByID = Dictionary(refs.map { ($0.messageID, $0.parts) }, uniquingKeysWith: { first, _ in first })
        return try result.messages.map { message in
            guard let parts = partsByID[message.id] else { return message }
            var whole = message
            let bodies = try messageBodies(messageID: MessageID(message.id), parts: parts)
            if parts.contains(.plain) { whole.body = bodies.plain ?? "" }
            if parts.contains(.html) { whole.bodyHTML = bodies.html }
            return whole
        }
    }

    /// Every thread row, by id.
    public func threads() throws -> [MailThread] {
        guard case .threadsResult(let result) = try call(.threads(.init())) else { throw ReadError.unexpectedResult }
        return result.threads.map(CoreReadMapping.thread)
    }

    /// `Memberships`: a message's mailbox copies as `pick` chooses them (core-api-v1 `memberships`).
    public func memberships(
        _ pick: CoreAPIV1.MembershipsPick, messageID: MessageID? = nil, accountID: AccountID? = nil,
        mailboxPath: String? = nil, uidValidity: Int? = nil, uid: Int? = nil
    ) throws -> [MailboxMessageMembership] {
        guard case .membershipsResult(let result) = try call(.memberships(.init(
            pick: pick, messageID: messageID?.rawValue, accountID: accountID?.rawValue, mailboxPath: mailboxPath,
            uidValidity: uidValidity, uid: uid
        ))) else { throw ReadError.unexpectedResult }
        return result.memberships.map {
            MailboxMessageMembership(accountID: AccountID($0.accountID), mailboxPath: $0.mailboxPath,
                                     uidValidity: $0.uidValidity, uid: $0.uid, messageID: MessageID($0.messageID))
        }
    }

    /// `AttachmentBytes`: `length` bytes of a stored part from `offset`; nil when the message has no such part.
    public func attachmentBytes(messageID: MessageID, partPath: String, offset: Int, length: Int) throws -> Data? {
        guard case .attachmentBytesResult(let result) = try call(.attachmentBytes(.init(
            messageID: messageID.rawValue, partPath: partPath, offset: offset, length: length
        ))) else { throw ReadError.unexpectedResult }
        return try result.bytes.map(CoreReadMapping.data)
    }

    /// `InlineImageParts`: the message's image parts of at most `maximumBytes`, by ordinal, then part path.
    public func inlineImageParts(messageID: MessageID, maximumBytes: Int) throws -> [InlineImagePart] {
        guard case .inlineImagePartsResult(let result) = try call(.inlineImageParts(.init(
            messageID: messageID.rawValue, maximumBytes: maximumBytes
        ))) else { throw ReadError.unexpectedResult }
        // Every part's file is read (and so deleted) even when one fails.
        var parts: [InlineImagePart] = []
        var failure: Error?
        for part in result.parts {
            do {
                let data = try CoreReadMapping.data(part.bytes)
                parts.append(InlineImagePart(
                    contentID: part.contentID, filename: part.filename, mimeType: part.mimeType, data: data,
                    isPending: part.pending == true))
            } catch {
                failure = failure ?? error
            }
        }
        if let failure { throw failure }
        return parts
    }

    /// `SeenIntents`: the read state each message's pending seen change wants; a message without one is absent.
    public func seenIntents(messageIDs: [MessageID]) throws -> [MessageID: Bool] {
        var intents: [MessageID: Bool] = [:]
        for batch in Self.batches(messageIDs.map(\.rawValue)) {
            guard case .seenIntentsResult(let result) = try call(.seenIntents(.init(messageIDs: batch)))
            else { throw ReadError.unexpectedResult }
            for intent in result.intents { intents[MessageID(intent.messageID)] = intent.desiredSeen }
        }
        return intents
    }

    /// `MessageCounts`: the store's live messages, and each of `accountIDs`'s.
    public func messageCounts(accountIDs: [AccountID]) throws -> (active: Int, accounts: [AccountID: Int]) {
        guard case .messageCountsResult(let result) = try call(.messageCounts(.init(accountIDs: accountIDs.map(\.rawValue))))
        else { throw ReadError.unexpectedResult }
        return (result.active, Dictionary(result.accounts.map { (AccountID($0.accountID), $0.active) }, uniquingKeysWith: { $1 }))
    }

    /// `NotificationMessages`: a keyset page of live message ids after `after`, at most `limit` (≤ 256).
    public func notificationMessageIDs(accounts: MailboxAccountFilter, after: MessageID?, limit: Int) throws -> [MessageID] {
        guard case .notificationMessagesResult(let result) = try call(.notificationMessages(.init(
            accounts: CoreReadMapping.filter(accounts), after: after?.rawValue,
            limit: min(max(limit, 0), CoreAPIV1.notificationMessagesLimitMaximum)
        ))) else { throw ReadError.unexpectedResult }
        return result.messageIDs.map { MessageID($0) }
    }

    /// `MessageArrivals`: each message's owner and when it arrived (its latest Inbox copy's internal date, else its
    /// sent time), for messages with an owner column.
    public func messageArrivals(messageIDs: [MessageID]) throws -> [MessageID: (accountID: AccountID, arrivedAt: Date?)] {
        var arrivals: [MessageID: (accountID: AccountID, arrivedAt: Date?)] = [:]
        for batch in Self.batches(messageIDs.map(\.rawValue)) {
            guard case .messageArrivalsResult(let result) = try call(.messageArrivals(.init(messageIDs: batch)))
            else { throw ReadError.unexpectedResult }
            for arrival in result.arrivals {
                arrivals[MessageID(arrival.messageID)] = (AccountID(arrival.accountID), CoreReadMapping.date(arrival.arrivedAt))
            }
        }
        return arrivals
    }

    private static func batches(_ ids: [String]) -> [[String]] {
        let unique = Array(Set(ids))
        guard !unique.isEmpty else { return [] }
        return stride(from: 0, to: unique.count, by: rowIDsPerRequest).map {
            Array(unique[$0 ..< min($0 + rowIDsPerRequest, unique.count)])
        }
    }
}

extension CoreReadMapping {
    /// Bytes the core handed over: inline, or a file in its `tmp/`, read and then deleted.
    package static func data(_ bytes: CoreAPIV1.CoreBytes) throws -> Data {
        switch (bytes.inlineBase64, bytes.path) {
        case (let inline?, nil):
            guard let data = Data(base64Encoded: inline) else {
                throw CoreReadClient.ReadError.undecodable("coreBytes.inlineBase64 isn't base64")
            }
            return data
        case (nil, let path?):
            defer { try? FileManager.default.removeItem(atPath: path) }
            return try Data(contentsOf: URL(fileURLWithPath: path), options: .mappedIfSafe)
        default:
            throw CoreReadClient.ReadError.undecodable("coreBytes carries one of inlineBase64 and path")
        }
    }

    /// The core's oldest-first order: sent time (none as 0), then id by its bytes, as SQLite orders it.
    package static func oldestFirst(_ a: MessageSummary, _ b: MessageSummary) -> Bool {
        let (left, right) = (a.sentAt?.timeIntervalSince1970 ?? 0, b.sentAt?.timeIntervalSince1970 ?? 0)
        if left != right { return left < right }
        return a.id.rawValue.utf8.lexicographicallyPrecedes(b.id.rawValue.utf8)
    }

    /// SQLite's `ORDER BY path COLLATE NOCASE, path`: ASCII letters folded, then the bytes.
    package static func noCaseThenBytes(_ a: String, _ b: String) -> Bool {
        let fold: (UInt8) -> UInt8 = { (65 ... 90).contains($0) ? $0 + 32 : $0 }
        let (left, right) = (a.utf8.map(fold), b.utf8.map(fold))
        if left != right { return left.lexicographicallyPrecedes(right) }
        return a.utf8.lexicographicallyPrecedes(b.utf8)
    }
}
