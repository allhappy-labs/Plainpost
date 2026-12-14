import Foundation
import PlainpostCore
import PlainpostCoreBridge
import PlainpostDB
import PlainpostProtocolTypes

/// The Node-mode writes the hosts still make (`NodeHostMailWriting`, P6-f), through the writer core's
/// `HostMirrorWrite`: the seen intent of a Sync Node account's read/unread, its withdrawal, and the Node bulk jobs'
/// hidden rows. A write that spans both files (the audit row of a seen change) runs the core part first, then the
/// Swift part in `appStore` (phase 4 decision 10). Over the in-process writer core (the iPhone, the Mac service) or
/// the Mac app's XPC core channel (`CoreServiceClient.nodeHostMailWriter`).
public final class CoreNodeHostMailWriter: NodeHostMailWriting {
    /// One core-api-v1 round trip: a request envelope in, a response envelope out (`pp_core_call`).
    public typealias Transport = CoreNodeStoreCall.Transport

    /// The app DB: the Swift half of a split write, and the facts the core can't read.
    public let appStore: SQLiteMailStore
    let transport: Transport

    /// A writer on `core`, the writer core (a reader core answers `forbidden`).
    public convenience init(core: PlainpostCore, appStore: SQLiteMailStore) {
        self.init(appStore: appStore) { try core.callRaw($0) }
    }

    public init(appStore: SQLiteMailStore, transport: @escaping Transport) {
        self.appStore = appStore
        self.transport = transport
    }

    /// Runs one host mirror op.
    func write(_ op: CoreAPIV1.HostMirrorOp) throws -> CoreAPIV1.MirrorOpResult {
        guard case .mirrorBatchResult(let batch) = try CoreNodeStoreCall.call(
            CoreNodeStoreCall.hostMirrorWrite([op]), transport: transport
        ), batch.results.count == 1 else { throw CoreNodeStoreError.unexpectedResult }
        return batch.results[0]
    }

    @discardableResult
    public func withdrawSeenIntent(messageID: MessageID, desiredSeen: Bool) throws -> Bool {
        guard case .withdrawSeenIntentResult(let result) = try write(.withdrawSeenIntent(.init(
            messageID: messageID.rawValue, desiredSeen: desiredSeen
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        if result.value { MailStoreChangeSignal.post(scope: .mailbox) }
        return result.value
    }

    /// `SQLiteMailStore.markSeen(schedulesDirectFlag: false)` (P4-f1b): the permission and the message's owner and
    /// flag membership are checked in the app store first, then the core writes the read state and seen intent
    /// (`RecordDesiredSeen`), then the audit row goes to the app DB. Posts `.mailbox`, as Swift does.
    public func recordDesiredSeen(messageID: MessageID, seen: Bool, actor: Actor) throws {
        guard actor.permissions.markSeen else {
            throw PlainpostError.permissionDenied("Actor is not allowed to change seen state.")
        }
        try appStore.requireHumanDesiredSeenTarget(messageID)
        guard case .recordDesiredSeenResult(let result) = try write(.recordDesiredSeen(.init(
            messageID: messageID.rawValue, desiredSeen: seen
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        guard result.value else { throw PlainpostError.notFound("Message not found.") }
        try appStore.appendAudit(
            actorID: actor.id, action: seen ? "message.mark_seen" : "message.mark_unseen",
            targetType: "message", targetID: messageID.rawValue
        )
        MailStoreChangeSignal.post(scope: .mailbox)
    }

    public func hideForNodeBulkJob(_ job: NodeBulkHiddenJob) throws {
        guard case .hideForNodeBulkJobResult = try write(.hideForNodeBulkJob(.init(job: .init(
            jobID: job.jobID, accountID: job.accountID.rawValue, mailboxPath: job.mailboxPath,
            payload: job.payload.base64EncodedString(), dueAt: job.dueAt.coreSeconds, createdAt: job.createdAt.coreSeconds,
            scheduled: job.scheduled,
            rows: job.rows.map { .init(messageID: $0.messageID.rawValue, conversationKey: $0.conversationKey) }
        )))) else { throw CoreNodeStoreError.unexpectedResult }
    }

    public func markNodeBulkJobScheduled(jobID: String) throws {
        guard case .markNodeBulkJobScheduledResult = try write(.markNodeBulkJobScheduled(.init(jobID: jobID))) else {
            throw CoreNodeStoreError.unexpectedResult
        }
    }

    @discardableResult
    public func releaseNodeBulkJob(jobID: String) throws -> [NodeBulkHiddenRow] {
        guard case .releaseNodeBulkJobResult(let result) = try write(.releaseNodeBulkJob(.init(jobID: jobID))) else {
            throw CoreNodeStoreError.unexpectedResult
        }
        return result.rows.map { NodeBulkHiddenRow(messageID: MessageID($0.messageID), conversationKey: $0.conversationKey) }
    }
}

/// A core store write over any transport, with the core's store refusals as the Swift store's errors
/// (`CoreMailStoreWriter`'s account writes and `CoreNodeHostMailWriter`).
public enum CoreNodeStoreCall {
    public typealias Transport = @Sendable (Data) throws -> Data

    /// The release request for host mirror ops (P6-f: `ApplyMirrorBatch` is DEBUG-only).
    static func hostMirrorWrite(_ ops: [CoreAPIV1.HostMirrorOp]) -> CoreAPIV1.Request {
        .hostMirrorWrite(.init(ops: ops))
    }

    /// The release request for account store ops (P6-f: `JournalIntent` is DEBUG-only).
    static func accountStoreWrite(_ ops: [CoreAPIV1.AccountStoreOp]) -> CoreAPIV1.Request {
        .accountStoreWrite(.init(ops: ops))
    }

    /// The release request for host queued-change ops (P6-f: `QueuedChange` is DEBUG-only).
    static func hostQueuedWrite(_ ops: [CoreAPIV1.HostQueuedOp]) -> CoreAPIV1.Request {
        .hostQueuedWrite(.init(ops: ops))
    }

    /// A refused op throws its `NodeMailModeStoreError`, as `SQLiteMailStore` did; another core error throws
    /// `PlainpostCore.CoreError.failed`.
    static func call(_ request: CoreAPIV1.Request, transport: Transport) throws -> CoreAPIV1.Result {
        let raw = try transport(JSONEncoder().encode(CoreAPIV1.RequestEnvelope.attributed(request)))
        let response: CoreAPIV1.ResponseEnvelope
        do {
            response = try JSONDecoder().decode(CoreAPIV1.ResponseEnvelope.self, from: raw)
        } catch {
            throw PlainpostCore.CoreError.undecodable(String(describing: error))
        }
        if response.ok, let result = response.result { return result }
        guard let error = response.error else { throw CoreNodeStoreError.unexpectedResult }
        if error.code == .storeRefused, let refusal = error.storeRefusal {
            throw Self.storeError(refusal)
        }
        // A draft save refused by its revision (#37): the composer offers keep mine / keep both.
        if error.code == .draftConflict, let conflict = error.draftConflict {
            throw PlainpostCore.revisionConflict(conflict)
        }
        throw PlainpostCore.CoreError.failed(code: error.code, message: error.message)
    }

    /// The Swift error the store threw for the same refusal.
    static func storeError(_ refusal: CoreAPIV1.StoreRefusal) -> any Error {
        switch refusal {
        case .schemaUnavailable: NodeMailModeStoreError.schemaUnavailable
        case .generationConflict: NodeMailModeStoreError.generationConflict
        case .messageIdentityMismatch: NodeMailModeStoreError.messageIdentityMismatch
        case .mailIntentNotFound: NodeMailModeStoreError.mailIntentNotFound
        case .invalidMailIntent: NodeMailModeStoreError.invalidMailIntent
        case .mirrorScopeChanged: NodeMailModeStoreError.mirrorScopeChanged
        case .invalidMirrorPayload: NodeMailModeStoreError.invalidMirrorPayload
        case .directSendUnresolved: NodeMailModeStoreError.directSendUnresolved
        case .nodeSendUnresolved: NodeMailModeStoreError.nodeSendUnresolved
        case .operationUnresolved: NodeMailModeStoreError.operationUnresolved
        case .accountExists: NodeMailModeStoreError.accountExists
        case .invalidMailSource: AccountMailSourceError.invalidSource
        case .nodeSendMissingReservation: NodeSendIntentError.missingReservation
        case .nodeSendOperationMismatch: NodeSendIntentError.operationMismatch
        case .nodeSendTerminalReservation: NodeSendIntentError.terminalReservation
        }
    }
}

/// The core answered a store op with a result of another kind (a bridge/core mismatch).
public enum CoreNodeStoreError: Error, Equatable, Sendable {
    case unexpectedResult
}

/// Swift `Date` ↔ the ops' seconds since 1970.
extension Date {
    var coreSeconds: Double { timeIntervalSince1970 }
    init(coreSeconds: Double) { self.init(timeIntervalSince1970: coreSeconds) }
}
