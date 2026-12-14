import CryptoKit
import Foundation
import GRDB
import PlainpostCore
import PlainpostOperations
import PlainpostProtocolTypes

// The live reads of the Node tables the apps' UI, the service and the operation runtime make (phase 6 plan, P6-s):
// the status line, the bulk coordinator, the runtime's link maps and send marks, the projection source, the mail
// scope, new-mail delivery, provider search, the iPhone's send journal, and the approved-send and operation lookups.
// Since P6-q each is a core read (decision 6: only the core reads the Node tables): `NodeClientStatus`,
// `NodeMessageLinks`, `MailIntents`, `NodeBulkJobs`, `NodeSendIntents` and `SendRequestIDs`
// (`CoreReadClient+Node`), answering what the Swift SQL here answered (`CoreNodeQueryFixtureTests`). Both apps read
// through these, so the iPhone and the Mac share one implementation.

// MARK: - Client status

public extension SQLiteMailStore {
    /// The Sync Node client's status from the core (decision 6): the device's `state` for the status line (`noNode`
    /// only when no account is Node-backed; `unknown` while a Node an account names has no fresh persisted row, i.e.
    /// the core's supervisor, P6-fb, hasn't written it in the last 180 s), each such Node's state, each Node-backed
    /// account's source and journal counts, and the mirror passes. `state`, `nodes` and `accounts` are always
    /// present here (they are absent only from a `mirrorPassOf` read).
    func nodeClientStatus() throws -> CoreAPIV1.NodeClientStatusResult {
        try coreReads().nodeClientStatus()
    }
}

// MARK: - Mail intents

public extension SQLiteMailStore {
    /// One intent by its operation ID, or nil when it was never journaled. A read error propagates.
    func mailIntent(operationID: String) throws -> MailIntentRecord? {
        try coreReads().mailIntents(.init(operationIDs: [operationID])).first
    }

    /// Per account in fallback, the latest reason one of its still-pending
    /// changes is waiting on a transient failure (the mail server or Google
    /// unreachable), most recent first. Rows of accounts in Node mode are
    /// not waiting on the mail server and do not count, nor are accounts this
    /// store has no row for (the name comes from the core's registry).
    func pendingDirectDeferrals() throws -> [PendingDirectDeferral] {
        let rows = try coreReads().mailIntents(.init(deferredInFallback: true))
        guard !rows.isEmpty else { return [] }
        let accountIDs = Array(Set(rows.map(\.accountID.rawValue)))
        let wanted = Set(accountIDs)
        let names = Dictionary(
            try registryAccounts().filter { wanted.contains($0.accountID) }.map { ($0.accountID, $0.displayName) },
            uniquingKeysWith: { first, _ in first }
        )
        var seen: Set<AccountID> = []
        return rows.compactMap { row -> PendingDirectDeferral? in
            guard let reason = row.deferralReason, let name = names[row.accountID.rawValue],
                  seen.insert(row.accountID).inserted
            else { return nil }
            return PendingDirectDeferral(accountID: row.accountID, accountName: name, reason: reason)
        }
    }

    /// Sends that ended `failed`, `unconfirmed` or `unconfirmed_after_removal`
    /// after the watermark `(after, afterOperationID)`, whose outcome no
    /// request reported: oldest first, at most `limit`. The operation ID
    /// breaks ties, so two outcomes with one timestamp are both shown.
    /// `limit` is capped at 1000 (`CoreReadClient.nodeLookupChunk`, the schema's maximum): page with the last row's
    /// `(updatedAt, operationID)` as the next watermark for more.
    func unreportedSendOutcomes(after: Date, afterOperationID: String = "", limit: Int) throws -> [MailIntentRecord] {
        guard limit > 0 else { return [] }
        return try coreReads().mailIntents(.init(unreportedSends: .init(
            after: after.timeIntervalSince1970, afterOperationID: afterOperationID,
            limit: min(limit, CoreReadClient.nodeLookupChunk)
        )))
    }

    /// Each of the account's drafts' newest Send, keyed by draft: what the Drafts list marks
    /// ("Not sent" for a failed one whose content the draft still has).
    func latestSendIntents(accountID: AccountID) throws -> [DraftID: MailIntentRecord] {
        var latest: [DraftID: MailIntentRecord] = [:]
        for row in try coreReads().mailIntents(.init(latestSendsOf: accountID.rawValue)) {
            if let draftID = row.draftID { latest[draftID] = row }
        }
        return latest
    }

    /// Send intents in `states` last written after `after`, oldest first.
    func sendIntents(states: Set<MailIntentState>, updatedAfter after: Date) throws -> [MailIntentRecord] {
        guard !states.isEmpty else { return [] }
        let values = states.map(\.rawValue).sorted().compactMap(CoreAPIV1.MailIntentState.init(rawValue:))
        return try coreReads().mailIntents(.init(sends: .init(states: values, updatedAfter: after.timeIntervalSince1970)))
    }

    /// Messages with an `admitted` or `uncertain` Node intent: the ones the UI
    /// marks "Waiting for Sync Node".
    func mailIntentsWaitingForNode(messageIDs: [MessageID]) throws -> Set<MessageID> {
        var seen = Set<String>()
        let unique = messageIDs.map(\.rawValue).filter { seen.insert($0).inserted }
        guard !unique.isEmpty else { return [] }
        let reads = try coreReads()
        var waiting = Set<MessageID>()
        for start in stride(from: 0, to: unique.count, by: CoreReadClient.nodeLookupChunk) {
            let chunk = Array(unique[start..<min(start + CoreReadClient.nodeLookupChunk, unique.count)])
            waiting.formUnion(try reads.mailIntents(.init(waitingForNode: chunk)).compactMap(\.messageID))
        }
        return waiting
    }

    /// The send request routed under `operationID`, if any.
    func sendRequestID(deliveryOperationID operationID: String) throws -> SendRequestID? {
        try coreReads().sendRequestIDs(.init(deliveryOperationID: operationID)).first
    }

    /// Send requests in `status`, by ID (reconciling approved sends routed
    /// through the mail-intent journal).
    func sendRequestIDs(status: SendRequestStatus) throws -> [SendRequestID] {
        try coreReads().sendRequestIDs(.init(status: status.rawValue))
    }
}

// MARK: - Mirror links

public extension SQLiteMailStore {
    /// The device's message mirrored from this Node message, if the mirror holds it.
    public func mirroredMessageID(forNodeMessageID nodeMessageID: String, accountID: AccountID) throws -> MessageID? {
        try messageID(forNodeMessageID: nodeMessageID, accountID: accountID)
    }

    func messageID(forNodeMessageID nodeMessageID: String, accountID: AccountID) throws -> MessageID? {
        try coreReads().nodeMessageLinks(.init(nodeMessages: .init(accountID: accountID.rawValue, nodeMessageIDs: [nodeMessageID])))
            .first.map { MessageID($0.messageID) }
    }

    /// The Node message a local message is linked to (the lowest when two
    /// Node messages share one RFC Message-ID).
    func nodeMessageID(for messageID: MessageID) throws -> String? {
        try coreReads().nodeMessageLinks(.init(messageIDs: [messageID.rawValue])).first?.nodeMessageID
    }

    /// The account's linked Node message IDs after `after`, in byte order.
    func mirroredNodeMessageIDs(accountID: AccountID, after: String, limit: Int) throws -> [String] {
        guard limit > 0 else { return [] }
        let reads = try coreReads()
        var ids: [String] = []
        var cursor = after
        while ids.count < limit {
            let want = min(limit - ids.count, CoreReadClient.nodeLookupChunk)
            let page = try reads.nodeMessageLinks(.init(page: .init(accountID: accountID.rawValue, after: cursor, limit: want)))
            ids += page.map(\.nodeMessageID)
            guard page.count == want, let last = page.last else { break }
            cursor = last.nodeMessageID
        }
        return ids
    }

    /// When this device last mirrored the Node `accountID` syncs through without a failure;
    /// nil for an account with no mirror or before the first pass.
    func nodeMirrorLastPassSucceededAt(accountID: AccountID) throws -> Date? {
        try coreReads().nodeMirrorLastPassSucceededAt(accountID: accountID)
    }
}

// MARK: - Node bulk jobs

extension SQLiteMailStore {
    /// The jobs not settled yet, oldest first, each with its rows in the order they were hidden.
    public func pendingNodeBulkJobs() throws -> [NodeBulkHiddenJob] {
        try coreReads().nodeBulkJobs(.init(pending: true))
    }

    /// The job's rows still in its mailbox: the Node hasn't moved them (yet).
    public func nodeBulkRowsStillInMailbox(jobID: String) throws -> [NodeBulkHiddenRow] {
        try coreReads().nodeBulkJobs(.init(stillInMailbox: jobID)).first?.rows ?? []
    }

    /// The Node message each local message is linked to (the lowest when two share one), for
    /// those the mirror links. A Node job names Node messages.
    public func nodeMessageIDs(for messageIDs: [MessageID]) throws -> [MessageID: String] {
        guard !messageIDs.isEmpty else { return [:] }
        let reads = try coreReads()
        var result: [MessageID: String] = [:]
        for start in stride(from: 0, to: messageIDs.count, by: CoreReadClient.nodeLookupChunk) {
            let chunk = messageIDs[start..<min(start + CoreReadClient.nodeLookupChunk, messageIDs.count)].map(\.rawValue)
            for link in try reads.nodeMessageLinks(.init(messageIDs: chunk)) {
                result[MessageID(link.messageID)] = link.nodeMessageID
            }
        }
        return result
    }

    /// Each message's account, for those the store has.
    public func accountIDs(ofMessages messageIDs: [MessageID]) throws -> [MessageID: AccountID] {
        guard !messageIDs.isEmpty else { return [:] }
        let reads = try coreReads()
        var result: [MessageID: AccountID] = [:]
        for start in stride(from: 0, to: messageIDs.count, by: CoreReadClient.nodeLookupChunk) {
            let chunk = messageIDs[start..<min(start + CoreReadClient.nodeLookupChunk, messageIDs.count)].map(\.rawValue)
            for message in try reads.messageOwners(.init(messageIDs: chunk)).messages {
                if let accountID = message.accountID { result[MessageID(message.id)] = AccountID(accountID) }
            }
        }
        return result
    }

    #if DEBUG
    /// The job's rows still in its mailbox, inside the DEBUG seeding writer's transaction (`releaseNodeBulkJob`).
    package static func rowsStillInMailbox(jobID: String, in database: Database) throws -> [NodeBulkHiddenRow] {
        guard let path = try String.fetchOne(database, sql: "SELECT mailbox_path FROM node_bulk_jobs WHERE job_id = ?", arguments: [jobID]) else {
            return []
        }
        return try Row.fetchAll(
            database,
            sql: """
                SELECT h.message_id, h.conversation_key FROM node_bulk_hidden h
                JOIN messages m ON m.id = h.message_id AND m.is_deleted = 0
                WHERE h.job_id = ? AND (
                    EXISTS (SELECT 1 FROM mailbox_messages mm WHERE mm.message_id = m.id AND mm.mailbox_path = ? COLLATE NOCASE)
                    OR (NOT EXISTS (SELECT 1 FROM mailbox_messages mm WHERE mm.message_id = m.id)
                        AND m.mailbox_path = ? COLLATE NOCASE)
                )
                ORDER BY h.rowid
                """,
            arguments: [jobID, path, path]
        ).map { NodeBulkHiddenRow(messageID: MessageID($0["message_id"] as String), conversationKey: $0["conversation_key"]) }
    }
    #endif
}

// MARK: - Node send intents

public extension SQLiteMailStore {
    /// Exact signed bytes are required to reconcile a send after process death.
    /// A legacy hash-only reservation remains a fail-closed source fence.
    func unresolvedNodeSends(accountID: AccountID) throws -> [Data] {
        try coreReads().nodeSendIntents(accountID: accountID).map { row in
            guard let operation = row.canonicalOperation.flatMap({ Data(base64Encoded: $0) }),
                  !operation.isEmpty, operation.count <= 1_048_576,
                  let hash = Data(base64Encoded: row.canonicalOperationSha256),
                  Data(SHA256.hash(data: operation)) == hash else {
                throw NodeSendIntentError.missingCanonicalOperation
            }
            return operation
        }
    }
}

extension SQLiteMailStore {
    static func placeholders(_ count: Int) -> String {
        Array(repeating: "?", count: count).joined(separator: ", ")
    }
}
