import Foundation
import PlainpostCore
import PlainpostProtocolTypes

/// The Node reads (P6-q; core-api-v1 `NodeClientStatus`, `NodeMessageLinks`, `MailIntents`, `NodeBulkJobs`,
/// `NodeSendIntents`, `SendRequestIDs`): the Node tables the apps' UI, the service and the operation runtime read
/// (`SQLiteMailStore+NodeClientReads`). Only the core reads those tables (phase 6 plan, decision 6); joins with
/// app-DB tables (an account's name) happen in Swift.
extension CoreReadClient {
    /// The most keys one `NodeMessageLinks` or `MailIntents` lookup names (the schema's `maxItems`).
    public static let nodeLookupChunk = 1000

    /// The whole status: `state`, `nodes` and `accounts` are present (a result without them is unexpected).
    public func nodeClientStatus() throws -> CoreAPIV1.NodeClientStatusResult {
        guard case .nodeClientStatusResult(let result) = try call(.nodeClientStatus(.init())),
              result.state != nil, result.nodes != nil, result.accounts != nil
        else { throw ReadError.unexpectedResult }
        return result
    }

    /// One account's last successful mirror pass (`NodeClientStatus` with `mirrorPassOf`: the pass table only, not
    /// the journal counts): nil for an account with no mirror or before the first pass.
    public func nodeMirrorLastPassSucceededAt(accountID: AccountID) throws -> Date? {
        guard case .nodeClientStatusResult(let result) = try call(.nodeClientStatus(.init(mirrorPassOf: accountID.rawValue)))
        else { throw ReadError.unexpectedResult }
        return result.mirrorPasses.first { $0.accountID == accountID.rawValue }.map { Date(timeIntervalSince1970: $0.lastSucceededAt) }
    }

    public func nodeMessageLinks(_ request: CoreAPIV1.NodeMessageLinks) throws -> [CoreAPIV1.NodeMessageLink] {
        guard case .nodeMessageLinksResult(let result) = try call(.nodeMessageLinks(request)) else { throw ReadError.unexpectedResult }
        return result.links
    }

    public func mailIntents(_ request: CoreAPIV1.MailIntents) throws -> [MailIntentRecord] {
        guard case .mailIntentsResult(let result) = try call(.mailIntents(request)) else { throw ReadError.unexpectedResult }
        return try result.intents.map(Self.mailIntentRecord)
    }

    public func nodeBulkJobs(_ request: CoreAPIV1.NodeBulkJobs) throws -> [NodeBulkHiddenJob] {
        guard case .nodeBulkJobsResult(let result) = try call(.nodeBulkJobs(request)) else { throw ReadError.unexpectedResult }
        return try result.jobs.map { job in
            guard let payload = Data(base64Encoded: job.payload) else { throw ReadError.unexpectedResult }
            return NodeBulkHiddenJob(
                jobID: job.jobID, accountID: AccountID(job.accountID), mailboxPath: job.mailboxPath, payload: payload,
                dueAt: Date(timeIntervalSince1970: job.dueAt),
                createdAt: Date(timeIntervalSince1970: job.createdAt), scheduled: job.scheduled,
                rows: job.rows.map { NodeBulkHiddenRow(messageID: MessageID($0.messageID), conversationKey: $0.conversationKey) }
            )
        }
    }

    public func nodeSendIntents(accountID: AccountID) throws -> [CoreAPIV1.NodeSendIntentRow] {
        guard case .nodeSendIntentsResult(let result) = try call(.nodeSendIntents(.init(accountID: accountID.rawValue)))
        else { throw ReadError.unexpectedResult }
        return result.intents
    }

    public func sendRequestIDs(_ request: CoreAPIV1.SendRequestIDs) throws -> [SendRequestID] {
        guard case .sendRequestIDsResult(let result) = try call(.sendRequestIDs(request)) else { throw ReadError.unexpectedResult }
        return result.ids.map { SendRequestID($0) }
    }

    /// The core's journal row as `MailIntentRecord`: what `decodeMailIntent` read from the same row.
    static func mailIntentRecord(_ record: CoreAPIV1.MailIntentRecord) throws -> MailIntentRecord {
        guard let kind = MailIntentKind(rawValue: record.kind.rawValue),
              let state = MailIntentState(rawValue: record.state.rawValue)
        else { throw NodeMailModeStoreError.invalidMailIntent }
        var route: MailIntentRoute?
        if let raw = record.route {
            guard let value = MailIntentRoute(rawValue: raw.rawValue) else { throw NodeMailModeStoreError.invalidMailIntent }
            route = value
        }
        var reason: DirectDeferralReason?
        if let raw = record.deferralReason {
            guard let value = DirectDeferralReason(rawValue: raw.rawValue) else { throw NodeMailModeStoreError.invalidMailIntent }
            reason = value
        }
        return MailIntentRecord(
            operationID: record.operationID,
            accountID: AccountID(record.accountID),
            kind: kind,
            route: route,
            state: state,
            messageID: record.messageID.map { MessageID($0) },
            draftID: record.draftID.map { DraftID($0) },
            createdAt: Date(timeIntervalSince1970: record.createdAt),
            updatedAt: Date(timeIntervalSince1970: record.updatedAt),
            idempotencyKey: record.idempotencyKey,
            contentHash: record.contentHash,
            archiveMailbox: record.archiveMailbox,
            sendRevision: record.sendRevision,
            deferralCount: record.deferralCount,
            deferralReason: reason,
            firstDeferredAt: record.firstDeferredAt.map(Date.init(timeIntervalSince1970:)),
            deferralDueAt: record.deferralDueAt.map(Date.init(timeIntervalSince1970:)),
            nextAttemptAt: record.nextAttemptAt.map(Date.init(timeIntervalSince1970:)),
            sendLaterBaseRevision: record.sendLaterBaseRevision,
            sendLaterCarriesMarkdown: record.sendLaterCarriesMarkdown
        )
    }
}
