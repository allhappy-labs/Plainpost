// DEBUG test seeding (P6-f): the Node store writes through a writer core that production's Swift Node client made
// (`CoreNodeMirrorStore`, deleted from PlainpostCoreNodeStore), kept for tests that seed a core file with Node-mode
// rows. Its `ApplyMirrorBatch`, `JournalIntent` and `QueuedChange` requests are DEBUG-only in the core: the core it
// calls opens with `debugHooks: true`.
#if DEBUG
import Foundation
import PlainpostCore
import PlainpostCoreBridge
import PlainpostDB
import PlainpostProtocolTypes

/// Node mail mode's store writes through the Go core (phase 4 plan, decision 16; P4-e2).
///
/// The write methods `PlainpostNodeMailMode` (NodeMailMirror, MailIntentRouter, NodePendingSwitch,
/// DeviceNodeMailBridge, …) calls on `SQLiteMailStore` for the moved tables, with the same
/// signatures and semantics, as core store commands: `ApplyMirrorBatch`, `JournalIntent` and
/// `QueuedChange` (core-api-v1), one op per call, so each method keeps its own transaction. The
/// Node mail logic stays Swift until phase 6; P4-f switches its composition to this store.
///
/// Some writes span both files (a new-mail alert, an account row, a cancelled job): the core part
/// runs first, then the Swift part in `appStore` (decision 10). Facts only the app DB holds (does
/// the account exist) are read from `appStore` and passed in.
///
/// Reads are not here: they read the moved tables through the attach (P4-e1).
public final class CoreNodeMirrorStore: Sendable {
    /// One core-api-v1 round trip: a request envelope in, a response envelope out (`pp_core_call`).
    public typealias Transport = @Sendable (Data) throws -> Data

    /// The app DB: the Swift half of a split write, and the facts the core can't read.
    public let appStore: SQLiteMailStore
    let transport: Transport

    /// A store on `core`, the writer core (a reader core answers `forbidden`).
    public convenience init(core: PlainpostCore, appStore: SQLiteMailStore) {
        self.init(appStore: appStore) { try core.callRaw($0) }
    }

    public init(appStore: SQLiteMailStore, transport: @escaping Transport) {
        self.appStore = appStore
        self.transport = transport
    }

    /// Runs one mirror op.
    public func mirror(_ op: CoreAPIV1.MirrorOp) throws -> CoreAPIV1.MirrorOpResult {
        guard case .mirrorBatchResult(let batch) = try call(.applyMirrorBatch(.init(ops: [op]))),
              batch.results.count == 1 else { throw CoreNodeStoreError.unexpectedResult }
        return batch.results[0]
    }

    /// Runs one journal op.
    public func journal(_ op: CoreAPIV1.JournalOp) throws -> CoreAPIV1.JournalOpResult {
        guard case .journalIntentResult(let batch) = try call(.journalIntent(.init(ops: [op]))),
              batch.results.count == 1 else { throw CoreNodeStoreError.unexpectedResult }
        return batch.results[0]
    }

    /// Runs one queued/confirmed change op.
    public func queued(_ op: CoreAPIV1.QueuedOp) throws -> CoreAPIV1.QueuedOpResult {
        guard case .queuedChangeResult(let batch) = try call(.queuedChange(.init(ops: [op]))),
              batch.results.count == 1 else { throw CoreNodeStoreError.unexpectedResult }
        return batch.results[0]
    }

    /// A refused op throws its `NodeMailModeStoreError`, as `SQLiteMailStore` does; another core
    /// error throws `PlainpostCore.CoreError.failed`.
    public func call(_ request: CoreAPIV1.Request) throws -> CoreAPIV1.Result {
        try Self.call(request, transport: transport)
    }

    /// `call(_:)` over any transport (`CoreMailStoreWriter`'s store ops, P4-f1b).
    public static func call(_ request: CoreAPIV1.Request, transport: Transport) throws -> CoreAPIV1.Result {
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
        throw PlainpostCore.CoreError.failed(code: error.code, message: error.message)
    }
}

/// The core answered a Node store op with a result of another kind (a bridge/core mismatch).
enum CoreNodeStoreError: Error, Equatable, Sendable {
    case unexpectedResult
}

extension CoreNodeMirrorStore {
    /// The Swift error `SQLiteMailStore` throws for the same refusal.
    public static func storeError(_ refusal: CoreAPIV1.StoreRefusal) -> any Error {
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

/// Swift `Date` ↔ the ops' seconds since 1970.
extension Date {
    var coreSeconds: Double { timeIntervalSince1970 }
    init(coreSeconds: Double) { self.init(timeIntervalSince1970: coreSeconds) }
}
/// The mail intent journal, the mail sources and the Node send reservations through the core's
/// `JournalIntent` command (P4-e2), with `SQLiteMailStore`'s signatures and defaults.
///
/// The journal and Node-send writes touch only moved tables; `SQLiteMailStore` posts no change
/// signal for them (MailIntentRouter posts `.mailbox` after them), so neither does this. The three
/// mail-source writes span both files: the app-DB facts are read first and passed in, the core op
/// runs, then the app-DB half runs in `appStore` and the signals `SQLiteMailStore` posts go out.
extension CoreNodeMirrorStore {
    public func journalMailIntent(
        operationID: String, accountID: AccountID, kind: MailIntentKind, messageID: MessageID?, draftID: DraftID?,
        contentHash: String? = nil, archiveMailbox: String? = nil, sendLaterBaseRevision: String? = nil,
        sendLaterCarriesMarkdown: Bool = false, now: Date
    ) throws -> MailIntentRecord {
        guard case .journalMailIntentResult(let result) = try journal(.journalMailIntent(.init(
            operationID: operationID, accountID: accountID.rawValue, intentKind: Self.coreIntentKind(kind),
            messageID: messageID?.rawValue, draftID: draftID?.rawValue, contentHash: contentHash,
            archiveMailbox: archiveMailbox, sendLaterBaseRevision: sendLaterBaseRevision,
            sendLaterCarriesMarkdown: sendLaterCarriesMarkdown ? true : nil, now: now.coreSeconds
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        return try Self.mailIntentRecord(result.record)
    }

    public func journalMailIntents(
        _ entries: [(operationID: String, accountID: AccountID, messageID: MessageID)],
        kind: MailIntentKind, archiveMailbox: String?, now: Date
    ) throws {
        guard case .journalMailIntentsResult = try journal(.journalMailIntents(.init(
            entries: entries.map { .init(operationID: $0.operationID, accountID: $0.accountID.rawValue, messageID: $0.messageID.rawValue) },
            intentKind: Self.coreIntentKind(kind), archiveMailbox: archiveMailbox, now: now.coreSeconds
        ))) else { throw CoreNodeStoreError.unexpectedResult }
    }

    public func beginMailIntentDispatches(
        operationIDs: [String], canonicalOperation: Data, idempotencyKey: String, now: Date
    ) throws -> [MailIntentRecord] {
        guard case .beginMailIntentDispatchesResult(let result) = try journal(.beginMailIntentDispatches(.init(
            operationIDs: operationIDs, canonicalOperation: canonicalOperation.base64EncodedString(),
            idempotencyKey: idempotencyKey, now: now.coreSeconds
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        return try result.records.map(Self.mailIntentRecord)
    }

    public func storeMailIntentBatchOperation(
        replacing oldKey: String, idempotencyKey newKey: String, canonicalOperation: Data, now: Date
    ) throws -> [MailIntentRecord] {
        guard case .storeMailIntentBatchOperationResult(let result) = try journal(.storeMailIntentBatchOperation(.init(
            replacing: oldKey, idempotencyKey: newKey, canonicalOperation: canonicalOperation.base64EncodedString(),
            now: now.coreSeconds
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        return try result.records.map(Self.mailIntentRecord)
    }

    public func pruneMailIntentBatchOperation(idempotencyKey: String) throws {
        guard case .pruneMailIntentBatchOperationResult = try journal(.pruneMailIntentBatchOperation(.init(
            idempotencyKey: idempotencyKey
        ))) else { throw CoreNodeStoreError.unexpectedResult }
    }

    public func beginMailIntentDispatch(
        operationID: String, route: MailIntentRoute, canonicalOperation: Data? = nil, idempotencyKey: String? = nil,
        sendRevision: String? = nil, now: Date
    ) throws -> MailIntentRecord {
        guard case .beginMailIntentDispatchResult(let result) = try journal(.beginMailIntentDispatch(.init(
            operationID: operationID, route: Self.coreRoute(route), canonicalOperation: canonicalOperation?.base64EncodedString(),
            idempotencyKey: idempotencyKey, sendRevision: sendRevision, now: now.coreSeconds
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        return try Self.mailIntentRecord(result.record)
    }

    public func recordMailIntentOutcome(operationID: String, state: MailIntentState, now: Date) throws -> MailIntentRecord {
        guard case .recordMailIntentOutcomeResult(let result) = try journal(.recordMailIntentOutcome(.init(
            operationID: operationID, state: Self.coreState(state), now: now.coreSeconds
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        return try Self.mailIntentRecord(result.record)
    }

    public func storeMailIntentOperation(
        operationID: String, idempotencyKey: String, canonicalOperation: Data, now: Date
    ) throws -> MailIntentRecord {
        guard case .storeMailIntentOperationResult(let result) = try journal(.storeMailIntentOperation(.init(
            operationID: operationID, idempotencyKey: idempotencyKey,
            canonicalOperation: canonicalOperation.base64EncodedString(), now: now.coreSeconds
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        return try Self.mailIntentRecord(result.record)
    }

    public func storeMailIntentSaveKey(
        operationID: String, idempotencyKey: String, sendRevision: String?, now: Date
    ) throws -> MailIntentRecord {
        guard case .storeMailIntentSaveKeyResult(let result) = try journal(.storeMailIntentSaveKey(.init(
            operationID: operationID, idempotencyKey: idempotencyKey, sendRevision: sendRevision, now: now.coreSeconds
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        return try Self.mailIntentRecord(result.record)
    }

    public func failMailIntentSaveStage(operationID: String, now: Date) throws -> MailIntentRecord {
        guard case .failMailIntentSaveStageResult(let result) = try journal(.failMailIntentSaveStage(.init(
            operationID: operationID, now: now.coreSeconds
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        return try Self.mailIntentRecord(result.record)
    }

    public func refuseUnroutedMailIntent(operationID: String, now: Date) throws -> MailIntentRecord {
        guard case .refuseUnroutedMailIntentResult(let result) = try journal(.refuseUnroutedMailIntent(.init(
            operationID: operationID, now: now.coreSeconds
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        return try Self.mailIntentRecord(result.record)
    }

    /// `SQLiteMailStore` retries this once on a busy database; the core's writer waits out a busy
    /// lock itself (its busy timeout), so this doesn't.
    public func deferDirectMailIntent(
        operationID: String, now: Date, transient: TransientDirectDeferral? = nil
    ) throws -> MailIntentRecord {
        guard case .deferDirectMailIntentResult(let result) = try journal(.deferDirectMailIntent(.init(
            operationID: operationID, now: now.coreSeconds,
            transient: transient.map {
                .init(reason: Self.coreDeferralReason($0.reason), attempts: $0.attempts,
                      startedAt: $0.startedAt.coreSeconds, nextAttemptAt: $0.nextAttemptAt.coreSeconds)
            }
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        return try Self.mailIntentRecord(result.record)
    }

    public func failDeferredDirectMailIntent(
        operationID: String, reason: DirectDeferralReason, now: Date
    ) throws -> MailIntentRecord {
        guard case .failDeferredDirectMailIntentResult(let result) = try journal(.failDeferredDirectMailIntent(.init(
            operationID: operationID, reason: Self.coreDeferralReason(reason), now: now.coreSeconds
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        return try Self.mailIntentRecord(result.record)
    }

    public func markMailIntentReported(operationID: String) throws {
        guard case .markMailIntentReportedResult = try journal(.markMailIntentReported(.init(operationID: operationID)))
        else { throw CoreNodeStoreError.unexpectedResult }
    }

    public func markNodeIntentsUnconfirmed(accountID: AccountID, now: Date) throws -> Int {
        guard case .markNodeIntentsUnconfirmedResult(let result) = try journal(.markNodeIntentsUnconfirmed(.init(
            accountID: accountID.rawValue, now: now.coreSeconds
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        return result.count
    }

    public func supersedePendingCredentialPushes(accountID: AccountID, keeping operationID: String, now: Date) throws -> Int {
        guard case .supersedePendingCredentialPushesResult(let result) = try journal(.supersedePendingCredentialPushes(.init(
            accountID: accountID.rawValue, keeping: operationID, now: now.coreSeconds
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        return result.count
    }

    public func recoverInterruptedMailIntentDispatches(dispatchedBefore cutoff: Date, now: Date) throws -> Int {
        guard case .recoverInterruptedMailIntentDispatchesResult(let result) = try journal(.recoverInterruptedMailIntentDispatches(.init(
            dispatchedBefore: cutoff.coreSeconds, now: now.coreSeconds
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        return result.count
    }

    // MARK: - Mail sources (split writes)

    /// `SQLiteMailStore.createNodeBackedAccount`. The registry first (does another account have this id
    /// or address?), then the core (the inbox and the source, or the account the Node mailbox is
    /// already bound to), then the account's registry row (an unsplit test store's app-DB row), kept
    /// when there, so a crash between the core write and the row heals on the next run. Posts
    /// `.accounts` when it writes, as Swift does.
    @discardableResult
    public func createNodeBackedAccount(_ account: Account, source: AccountMailSource) throws -> AccountID {
        try source.validate()
        let exists = try appStore.nodeBackedAccountExists(account)
        guard case .createNodeBackedAccountResult(let result) = try journal(.createNodeBackedAccount(.init(
            accountID: account.id.rawValue, source: Self.coreSource(source), accountExists: exists
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        let bound = AccountID(result.accountID)
        guard result.created || bound == account.id else { return bound }
        let inserted = try appStore.insertNodeBackedAccountRow(account)
        #if DEBUG
        // The account is the core registry's (CR-6): a Node catalog account's row, as the core's switcher writes it.
        if result.created || inserted { try appStore.seedRegistryAccount(account, origin: .node) }
        #endif
        if result.created || inserted { MailStoreChangeSignal.post(scope: .accounts) }
        return bound
    }

    /// `SQLiteMailStore.replaceMailSource`. The app DB's job and deletion facts are read first and
    /// passed in; the core makes the compare-and-swap. A Direct sync of the account running across
    /// the switch stops at its next write: the core's sync checks the source in each write's
    /// transaction. A source that left direct sync ends the account's Direct work here. Signals as
    /// Swift: `.operations` when jobs ended, `.accounts` when the source was written.
    @discardableResult
    public func replaceMailSource(_ source: AccountMailSource, expectedGeneration: Int64) throws -> AccountMailSource {
        try source.validate()
        let now = Date()
        let facts = try appStore.mailSourceAppFacts(accountID: source.accountID, now: now)
        guard case .replaceMailSourceResult(let result) = try journal(.replaceMailSource(.init(
            source: Self.coreSource(source), expectedGeneration: Int(expectedGeneration),
            deliveryJobsUnresolved: facts.deliveryJobsUnresolved, jobsUnresolved: facts.jobsUnresolved,
            deletionPending: facts.deletionPending
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        // The same cleanup rides the flip's `sourceChanged` change, which the replay runs too (P6-e): it survives a
        // crash between the flip and this line.
        if result.endDirectWork, try appStore.endDirectWork(of: source.accountID, before: source.generation, now: now) {
            MailStoreChangeSignal.post(scope: .operations)
        }
        MailStoreChangeSignal.post(scope: .accounts)
        return source
    }

    /// `SQLiteMailStore.releaseNodeBackedAccountToDirect`: the deletion fact from the app DB, the
    /// source in the core. Posts `.accounts`.
    public func releaseNodeBackedAccountToDirect(_ source: AccountMailSource) throws {
        guard source.kind == .nodeBacked else { throw NodeMailModeStoreError.generationConflict }
        try source.revertedToDirect().validate()
        let deletionPending = try appStore.accountDeletionPending(accountID: source.accountID)
        guard case .releaseNodeBackedAccountToDirectResult = try journal(.releaseNodeBackedAccountToDirect(.init(
            source: Self.coreSource(source), deletionPending: deletionPending
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        MailStoreChangeSignal.post(scope: .accounts)
    }

    // MARK: - Node send reservations

    public func reserveNodeSend(
        accountID: AccountID, expectedGeneration: Int64, nodeID: String, logicalMailboxID: String,
        idempotencyKey: String, canonicalOperationSHA256: Data, canonicalOperation: Data? = nil
    ) throws {
        guard case .reserveNodeSendResult = try journal(.reserveNodeSend(.init(
            accountID: accountID.rawValue, expectedGeneration: Int(expectedGeneration), nodeID: nodeID,
            logicalMailboxID: logicalMailboxID, idempotencyKey: idempotencyKey,
            canonicalOperationSHA256: canonicalOperationSHA256.base64EncodedString(),
            canonicalOperation: canonicalOperation?.base64EncodedString()
        ))) else { throw CoreNodeStoreError.unexpectedResult }
    }

    public func settleNodeSend(
        accountID: AccountID, expectedGeneration: Int64, idempotencyKey: String,
        canonicalOperationSHA256: Data, state: NodeSendSettlement
    ) throws {
        let coreState: CoreAPIV1.SettleNodeSendState = switch state {
        case .pending: .pending
        case .applied: .applied
        case .rejected: .rejected
        case .conflicted: .conflicted
        case .deliveryUncertain: .deliveryUncertain
        }
        guard case .settleNodeSendResult = try journal(.settleNodeSend(.init(
            accountID: accountID.rawValue, expectedGeneration: Int(expectedGeneration), idempotencyKey: idempotencyKey,
            canonicalOperationSHA256: canonicalOperationSHA256.base64EncodedString(), state: coreState
        ))) else { throw CoreNodeStoreError.unexpectedResult }
    }
}

// MARK: - Swift ↔ core-api-v1 types

extension CoreNodeMirrorStore {
    public static func coreIntentKind(_ kind: MailIntentKind) -> CoreAPIV1.MailIntentKind {
        CoreAPIV1.MailIntentKind(rawValue: kind.rawValue)!
    }

    public static func coreRoute(_ route: MailIntentRoute) -> CoreAPIV1.MailIntentRoute {
        route == .node ? .node : .direct
    }

    public static func coreState(_ state: MailIntentState) -> CoreAPIV1.MailIntentState {
        CoreAPIV1.MailIntentState(rawValue: state.rawValue)!
    }

    public static func coreDeferralReason(_ reason: DirectDeferralReason) -> CoreAPIV1.DirectDeferralReason {
        CoreAPIV1.DirectDeferralReason(rawValue: reason.rawValue)!
    }

    public static func coreSource(_ source: AccountMailSource) -> CoreAPIV1.AccountMailSource {
        CoreAPIV1.AccountMailSource(
            accountID: source.accountID.rawValue,
            kind: source.kind == .nodeBacked ? .nodeBacked : .direct,
            mode: source.mode.map { $0 == .node ? .node : .fallback },
            nodeID: source.nodeID, logicalMailboxID: source.logicalMailboxID,
            providerIdentity: source.providerIdentity, generation: Int(source.generation)
        )
    }

    /// The core's journal row as `MailIntentRecord` (decodeMailIntent's reading of the same row).
    public static func mailIntentRecord(_ record: CoreAPIV1.MailIntentRecord) throws -> MailIntentRecord {
        guard let kind = MailIntentKind(rawValue: record.kind.rawValue),
              let state = MailIntentState(rawValue: record.state.rawValue)
        else { throw NodeMailModeStoreError.invalidMailIntent }
        return MailIntentRecord(
            operationID: record.operationID,
            accountID: AccountID(record.accountID),
            kind: kind,
            route: record.route.map { $0 == .node ? .node : .direct },
            state: state,
            messageID: record.messageID.map { MessageID($0) },
            draftID: record.draftID.map { DraftID($0) },
            createdAt: Date(coreSeconds: record.createdAt),
            updatedAt: Date(coreSeconds: record.updatedAt),
            idempotencyKey: record.idempotencyKey,
            contentHash: record.contentHash,
            archiveMailbox: record.archiveMailbox,
            sendRevision: record.sendRevision,
            deferralCount: record.deferralCount,
            deferralReason: record.deferralReason.flatMap { DirectDeferralReason(rawValue: $0.rawValue) },
            firstDeferredAt: record.firstDeferredAt.map(Date.init(coreSeconds:)),
            deferralDueAt: record.deferralDueAt.map(Date.init(coreSeconds:)),
            nextAttemptAt: record.nextAttemptAt.map(Date.init(coreSeconds:)),
            sendLaterBaseRevision: record.sendLaterBaseRevision,
            sendLaterCarriesMarkdown: record.sendLaterCarriesMarkdown
        )
    }
}
/// The Node mirror's writes through the core (`ApplyMirrorBatch`, P4-e2): the same signatures,
/// refusals and change signals as `SQLiteMailStore`'s. Two writes span both files (decision 10):
/// the bootstrap guard reads whether the account exists from the app DB first, and a commit that
/// reports a new-mail candidate queues the Mac's local alert in the app DB afterwards.
extension CoreNodeMirrorStore {
    public func saveNodeMirrorCursor(_ cursor: NodeMirrorCursor, expected: NodeMirrorCursor?) throws {
        guard case .saveNodeMirrorCursorResult = try mirror(.saveNodeMirrorCursor(.init(
            cursor: Self.core(cursor), expected: expected.map(Self.core)
        ))) else { throw CoreNodeStoreError.unexpectedResult }
    }

    public func saveNodeMirrorAccountBootstrap(_ bootstrap: NodeMirrorAccountBootstrap) throws {
        let exists = try appStore.nodeMirrorAccountExists(accountID: bootstrap.accountID)
        guard case .saveNodeMirrorAccountBootstrapResult = try mirror(.saveNodeMirrorAccountBootstrap(.init(
            bootstrap: Self.core(bootstrap), accountExists: exists
        ))) else { throw CoreNodeStoreError.unexpectedResult }
    }

    public func resetNodeMirror(nodeID: String) throws {
        guard case .resetNodeMirrorResult = try mirror(.resetNodeMirror(.init(nodeID: nodeID))) else {
            throw CoreNodeStoreError.unexpectedResult
        }
    }

    public func seedNodeMirrorAccount(_ scope: NodeMirrorScope) throws {
        let exists = try appStore.nodeMirrorAccountExists(accountID: scope.accountID)
        guard case .seedNodeMirrorAccountResult = try mirror(.seedNodeMirrorAccount(.init(
            scope: Self.core(scope), accountExists: exists
        ))) else { throw CoreNodeStoreError.unexpectedResult }
    }

    public func markNodeMirrorAccountsExcluded(nodeID: String, mirrored: [AccountID]) throws {
        guard case .markNodeMirrorAccountsExcludedResult = try mirror(.markNodeMirrorAccountsExcluded(.init(
            nodeID: nodeID, mirrored: mirrored.map(\.rawValue)
        ))) else { throw CoreNodeStoreError.unexpectedResult }
    }

    public func markNodeMirrorLinksListed(accountID: AccountID, nodeMessageIDs: [String]) throws {
        guard !nodeMessageIDs.isEmpty else { return }
        guard case .markNodeMirrorLinksListedResult = try mirror(.markNodeMirrorLinksListed(.init(
            accountID: accountID.rawValue, nodeMessageIDs: nodeMessageIDs
        ))) else { throw CoreNodeStoreError.unexpectedResult }
    }

    @discardableResult
    public func sweepUnlistedMirroredMessages(scope: NodeMirrorScope) throws -> Int {
        guard case .sweepUnlistedMirroredMessagesResult(let result) = try mirror(.sweepUnlistedMirroredMessages(.init(
            scope: Self.core(scope)
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        return result.removed
    }

    public func scheduleMirrorAuditRetry(accountID: AccountID, nodeMessageIDs: [String], at: Date) throws {
        guard !nodeMessageIDs.isEmpty else { return }
        guard case .scheduleMirrorAuditRetryResult = try mirror(.scheduleMirrorAuditRetry(.init(
            accountID: accountID.rawValue, nodeMessageIDs: nodeMessageIDs, at: at.coreSeconds
        ))) else { throw CoreNodeStoreError.unexpectedResult }
    }

    public func rebindNodeMirrorAccount(_ scope: NodeMirrorScope) throws {
        let exists = try appStore.nodeMirrorAccountExists(accountID: scope.accountID)
        guard case .rebindNodeMirrorAccountResult = try mirror(.rebindNodeMirrorAccount(.init(
            scope: Self.core(scope), accountExists: exists
        ))) else { throw CoreNodeStoreError.unexpectedResult }
    }

    /// The core commits the message; a new-mail candidate it reports then goes through the
    /// alert window into the app DB's `mac_new_mail_events`, and `.operations` is posted when an
    /// alert was queued, as `SQLiteMailStore.commitMirroredMessage` does.
    public func commitMirroredMessage(
        _ message: MessageSummary,
        metadata: IncomingMessageSearchMetadata,
        scope: NodeMirrorScope,
        nodeMessageID: String,
        memberships: [MirroredMembership],
        notification: IncomingNotificationDisposition,
        preserveExistingBodies: Bool,
        hydration: NodeMirrorHydrationState,
        nodeAttachmentIDs: [String],
        providerThreadID: String?,
        listUnsubscribe: String?
    ) throws -> IncomingMessageCommitResult {
        guard let commitHydration = CoreAPIV1.NodeMirrorCommitHydration(rawValue: hydration.rawValue) else {
            throw NodeMailModeStoreError.invalidMirrorPayload
        }
        let op = CoreAPIV1.CommitMirroredMessage(
            message: try Self.core(message), metadata: Self.core(metadata), scope: Self.core(scope),
            nodeMessageID: nodeMessageID, memberships: memberships.map(Self.core),
            notification: Self.core(notification), preserveExistingBodies: preserveExistingBodies,
            hydration: commitHydration, nodeAttachmentIDs: nodeAttachmentIDs,
            providerThreadID: providerThreadID, listUnsubscribe: listUnsubscribe
        )
        guard case .commitMirroredMessageResult(let result) = try mirror(.commitMirroredMessage(op)) else {
            throw CoreNodeStoreError.unexpectedResult
        }
        if let candidate = result.newMailCandidate,
           try appStore.recordMirroredNewMailCandidate(
               accountID: AccountID(candidate.accountID), messageID: MessageID(candidate.messageID),
               providerArrivalAt: Date(coreSeconds: candidate.providerArrivalAt)
           ) {
            MailStoreChangeSignal.post(scope: .operations)
        }
        return IncomingMessageCommitResult(
            messageID: MessageID(result.messageID), insertedMembership: result.insertedMembership,
            insertedCanonicalMessage: result.insertedCanonicalMessage
        )
    }

    @discardableResult
    public func syncMirroredMemberships(scope: NodeMirrorScope, nodeMessageID: String, memberships: [MirroredMembership]) throws -> Bool {
        guard case .syncMirroredMembershipsResult(let result) = try mirror(.syncMirroredMemberships(.init(
            scope: Self.core(scope), nodeMessageID: nodeMessageID, memberships: memberships.map(Self.core)
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        return result.value
    }

    @discardableResult
    public func withdrawSeenIntent(messageID: MessageID, desiredSeen: Bool) throws -> Bool {
        guard case .withdrawSeenIntentResult(let result) = try mirror(.withdrawSeenIntent(.init(
            messageID: messageID.rawValue, desiredSeen: desiredSeen
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        if result.value { MailStoreChangeSignal.post(scope: .mailbox) }
        return result.value
    }

    /// `SQLiteMailStore.markSeen(schedulesDirectFlag: false)` (P4-f1b): the permission and the
    /// message's owner and flag membership are checked in the app store first, then the core writes
    /// the read state and seen intent (`RecordDesiredSeen`), then the audit row goes to the app DB.
    /// Posts `.mailbox`, as Swift does.
    public func recordDesiredSeen(messageID: MessageID, seen: Bool, actor: Actor) throws {
        guard actor.permissions.markSeen else {
            throw PlainpostError.permissionDenied("Actor is not allowed to change seen state.")
        }
        try appStore.requireHumanDesiredSeenTarget(messageID)
        guard case .recordDesiredSeenResult(let result) = try mirror(.recordDesiredSeen(.init(
            messageID: messageID.rawValue, desiredSeen: seen
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        guard result.value else { throw PlainpostError.notFound("Message not found.") }
        try appStore.appendAudit(
            actorID: actor.id, action: seen ? "message.mark_seen" : "message.mark_unseen",
            targetType: "message", targetID: messageID.rawValue
        )
        MailStoreChangeSignal.post(scope: .mailbox)
    }

    public func removeLegacyNodeHandleMailboxes() throws {
        guard case .removeLegacyNodeHandleMailboxesResult = try mirror(.removeLegacyNodeHandleMailboxes(.init())) else {
            throw CoreNodeStoreError.unexpectedResult
        }
    }

    @discardableResult
    public func removeMirroredMessage(nodeMessageID: String, scope: NodeMirrorScope) throws -> Bool {
        guard case .removeMirroredMessageResult(let result) = try mirror(.removeMirroredMessage(.init(
            nodeMessageID: nodeMessageID, scope: Self.core(scope)
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        return result.value
    }

    public func completeMirrorHydration(
        messageID: MessageID, scope: NodeMirrorScope, textBody: String?, htmlBody: String?,
        attachments: [IncomingMessageAttachmentPayload]
    ) throws {
        guard case .completeMirrorHydrationResult = try mirror(.completeMirrorHydration(.init(
            messageID: messageID.rawValue, scope: Self.core(scope), textBody: textBody, htmlBody: htmlBody,
            attachments: attachments.map {
                .init(partPath: $0.partPath, filename: $0.filename, mimeType: $0.mimeType, byteCount: $0.byteCount,
                      sha256: $0.sha256, data: $0.data.base64EncodedString(), contentID: $0.contentID)
            }
        ))) else { throw CoreNodeStoreError.unexpectedResult }
    }

    public func failMirrorHydration(messageID: MessageID, scope: NodeMirrorScope, now: Date, jitter: Double) throws {
        guard case .failMirrorHydrationResult = try mirror(.failMirrorHydration(.init(
            messageID: messageID.rawValue, scope: Self.core(scope), now: now.coreSeconds, jitter: jitter
        ))) else { throw CoreNodeStoreError.unexpectedResult }
    }

    public func recordNodeMirrorPassSucceeded(nodeID: String, at date: Date) throws {
        guard case .recordNodeMirrorPassSucceededResult = try mirror(.recordNodeMirrorPassSucceeded(.init(
            nodeID: nodeID, at: date.coreSeconds
        ))) else { throw CoreNodeStoreError.unexpectedResult }
    }

    @discardableResult
    public func saveNodeMirrorUnreadCounts(_ counts: [NodeMirrorUnreadCount], scope: NodeMirrorScope, readAt: Date) throws -> Bool {
        guard case .saveNodeMirrorUnreadCountsResult(let result) = try mirror(.saveNodeMirrorUnreadCounts(.init(
            counts: counts.map { .init(mailboxPath: $0.mailboxPath, unread: $0.unread, inbox: $0.inbox) },
            scope: Self.core(scope), readAt: readAt.coreSeconds
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        return result.value
    }

    @discardableResult
    public func clearNodeMirrorUnreadCounts(accountID: AccountID) throws -> Bool {
        guard case .clearNodeMirrorUnreadCountsResult(let result) = try mirror(.clearNodeMirrorUnreadCounts(.init(
            accountID: accountID.rawValue
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        return result.value
    }

    public func hideForNodeBulkJob(_ job: NodeBulkHiddenJob) throws {
        guard case .hideForNodeBulkJobResult = try mirror(.hideForNodeBulkJob(.init(job: .init(
            jobID: job.jobID, accountID: job.accountID.rawValue, mailboxPath: job.mailboxPath,
            payload: job.payload.base64EncodedString(), dueAt: job.dueAt.coreSeconds, createdAt: job.createdAt.coreSeconds,
            scheduled: job.scheduled,
            rows: job.rows.map { .init(messageID: $0.messageID.rawValue, conversationKey: $0.conversationKey) }
        )))) else { throw CoreNodeStoreError.unexpectedResult }
    }

    public func markNodeBulkJobScheduled(jobID: String) throws {
        guard case .markNodeBulkJobScheduledResult = try mirror(.markNodeBulkJobScheduled(.init(jobID: jobID))) else {
            throw CoreNodeStoreError.unexpectedResult
        }
    }

    @discardableResult
    public func releaseNodeBulkJob(jobID: String) throws -> [NodeBulkHiddenRow] {
        guard case .releaseNodeBulkJobResult(let result) = try mirror(.releaseNodeBulkJob(.init(jobID: jobID))) else {
            throw CoreNodeStoreError.unexpectedResult
        }
        return result.rows.map { NodeBulkHiddenRow(messageID: MessageID($0.messageID), conversationKey: $0.conversationKey) }
    }
}

// Swift types → the ops' types.
extension CoreNodeMirrorStore {
    public static func core(_ scope: NodeMirrorScope) -> CoreAPIV1.NodeMirrorScope {
        .init(accountID: scope.accountID.rawValue, nodeID: scope.nodeID, logicalMailboxID: scope.logicalMailboxID)
    }

    public static func core(_ cursor: NodeMirrorCursor) -> CoreAPIV1.NodeMirrorCursor {
        .init(nodeID: cursor.nodeID, deltaCursor: cursor.deltaCursor, revision: cursor.revision, complete: cursor.complete)
    }

    public static func core(_ bootstrap: NodeMirrorAccountBootstrap) -> CoreAPIV1.NodeMirrorAccountBootstrap {
        .init(
            accountID: bootstrap.accountID.rawValue, nodeID: bootstrap.nodeID, logicalMailboxID: bootstrap.logicalMailboxID,
            snapshotCursor: bootstrap.snapshotCursor, complete: bootstrap.complete,
            reconcileState: CoreAPIV1.NodeMirrorReconcileState(rawValue: bootstrap.reconcileState.rawValue) ?? CoreAPIV1.NodeMirrorReconcileState.none,
            snapshotGeneration: Int(bootstrap.snapshotGeneration), sweepPending: bootstrap.sweepPending,
            snapshotRetryAt: bootstrap.snapshotRetryAt?.coreSeconds, needsReseed: bootstrap.needsReseed,
            everComplete: bootstrap.everComplete
        )
    }

    public static func core(_ membership: MirroredMembership) -> CoreAPIV1.MirroredMembership {
        .init(key: .init(accountID: membership.key.accountID.rawValue, mailboxPath: membership.key.mailboxPath,
                         uidValidity: membership.key.uidValidity, uid: membership.key.uid),
              flags: membership.flags)
    }

    public static func core(_ metadata: IncomingMessageSearchMetadata) -> CoreAPIV1.SearchMetadata {
        .init(to: metadata.to.map(\.rawValue), cc: metadata.cc.map(\.rawValue), bcc: metadata.bcc.map(\.rawValue),
              attachments: metadata.attachments.map { .init(filename: $0.filename, mimeType: $0.mimeType) },
              messageIdentifiers: metadata.messageIdentifiers)
    }

    public static func core(_ notification: IncomingNotificationDisposition) -> CoreAPIV1.IncomingNotificationDisposition {
        switch notification {
        case .ineligible: .init(kind: .ineligible)
        case .establishWatermark: .init(kind: .establishWatermark)
        case .candidate(let arrival): .init(kind: .candidate, providerArrivalAt: arrival?.coreSeconds)
        }
    }

    /// The summary as `writeIncomingMessage` reads it. Labels go only when there are some (the
    /// core refuses them: the mirror commits none). List-Unsubscribe is encoded as
    /// `recordListUnsubscribe` encodes it.
    public static func core(_ message: MessageSummary) throws -> CoreAPIV1.MirroredMessage {
        .init(
            id: message.id.rawValue, from: message.from.rawValue,
            fromDisplayName: message.fromDisplayName, subject: message.subject, preview: message.preview,
            body: message.body, bodyHTML: message.bodyHTML,
            labels: message.labels.isEmpty ? nil : message.labels, isSeen: message.isSeen,
            mailboxPath: message.mailboxPath, isDeleted: message.isDeleted, sentAt: message.sentAt?.coreSeconds,
            rfcMessageID: message.rfcMessageID, inReplyTo: message.inReplyTo, references: message.references,
            replyTo: message.replyTo?.rawValue, to: message.to.map(\.rawValue), cc: message.cc.map(\.rawValue),
            listUnsubscribeJSON: try message.listUnsubscribe.map { String(decoding: try JSONEncoder().encode($0), as: UTF8.self) }
        )
    }
}
/// Queued and confirmed mail changes through the core's `QueuedChange` command (P4-e2). Every
/// table these writes touch moved into the core, so there is no app-DB half; the wrapper posts the
/// `MailStoreChangeSignal` scope `SQLiteMailStore` posts.
extension CoreNodeMirrorStore {
    /// `SQLiteMailStore.recordConfirmedMailChange`. Swift posts `.mailbox` when the message exists;
    /// the op's result doesn't say, so the signal goes for every kind the op acts on (a reload with
    /// nothing changed is harmless).
    public func recordConfirmedMailChange(
        operationID: String, kind: MailIntentKind, messageID: MessageID, folder: String?,
        route: MailIntentRoute, before: [StableMessageKey], now: Date
    ) throws {
        let result = try queued(.recordConfirmedMailChange(.init(
            operationID: operationID, intentKind: Self.queuedIntentKind(kind), messageID: messageID.rawValue, folder: folder,
            route: route == .node ? .node : .direct, before: before.map(Self.queuedCoreKey), now: now.coreSeconds
        )))
        guard case .recordConfirmedMailChangeResult = result else { throw CoreNodeStoreError.unexpectedResult }
        if Self.queuedHeldKinds.contains(kind) { MailStoreChangeSignal.post(scope: .mailbox) }
    }

    @discardableResult
    public func showQueuedMailChange(
        operationID: String, kind: MailIntentKind, messageID: MessageID, folder: String?, now: Date
    ) throws -> Bool {
        guard case .showQueuedMailChangeResult(let result) = try queued(.showQueuedMailChange(.init(
            operationID: operationID, intentKind: Self.queuedIntentKind(kind), messageID: messageID.rawValue, folder: folder,
            now: now.coreSeconds
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        if result.shown { MailStoreChangeSignal.post(scope: .mailbox) }
        return result.shown
    }

    public func settleQueuedMailChange(operationID: String) throws {
        guard case .settleQueuedMailChangeResult = try queued(.settleQueuedMailChange(.init(operationID: operationID)))
        else { throw CoreNodeStoreError.unexpectedResult }
    }

    @discardableResult
    public func withdrawQueuedMailChange(operationID: String, now: Date) throws -> Bool {
        guard case .withdrawQueuedMailChangeResult(let result) = try queued(.withdrawQueuedMailChange(.init(
            operationID: operationID, now: now.coreSeconds
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        if result.withdrawn { MailStoreChangeSignal.post(scope: .mailbox) }
        return result.withdrawn
    }

    /// `SQLiteMailStore.restoreQueuedMailChangeForDirect` posts nothing (its caller does).
    @discardableResult
    public func restoreQueuedMailChangeForDirect(operationID: String) throws -> Bool {
        guard case .restoreQueuedMailChangeForDirectResult(let result) = try queued(
            .restoreQueuedMailChangeForDirect(.init(operationID: operationID))
        ) else { throw CoreNodeStoreError.unexpectedResult }
        return result.restored
    }

    /// `SQLiteMailStore.reconcileQueuedMailChanges`: one transaction here; Swift posts `.mailbox`
    /// once per withdrawn operation.
    @discardableResult
    public func reconcileQueuedMailChanges(now: Date) throws -> Int {
        guard case .reconcileQueuedMailChangesResult(let result) = try queued(
            .reconcileQueuedMailChanges(.init(now: now.coreSeconds))
        ) else { throw CoreNodeStoreError.unexpectedResult }
        if result.withdrawn > 0 { MailStoreChangeSignal.post(scope: .mailbox) }
        return result.withdrawn
    }
}

extension CoreNodeMirrorStore {
    /// The kinds the confirmed/queued change ops act on (`SQLiteMailStore.queuedChangeKinds`).
    static let queuedHeldKinds: Set<MailIntentKind> = [.archive, .delete, .move, .flag, .unflag]

    public static func queuedIntentKind(_ kind: MailIntentKind) -> CoreAPIV1.QueuedMailIntentKind {
        switch kind {
        case .markRead: .markRead
        case .markUnread: .markUnread
        case .archive: .archive
        case .delete: .delete
        case .flag: .flag
        case .unflag: .unflag
        case .move: .move
        case .saveDraft: .saveDraft
        case .send: .send
        case .credentialPush: .credentialPush
        }
    }

    public static func queuedCoreKey(_ key: StableMessageKey) -> CoreAPIV1.StableMessageKey {
        CoreAPIV1.StableMessageKey(
            accountID: key.accountID.rawValue, mailboxPath: key.mailboxPath, uidValidity: key.uidValidity, uid: key.uid
        )
    }
}
#endif
