import CryptoKit
import Foundation
import GRDB
import PlainpostCore
import PlainpostProtocolTypes
import PlainpostOperations
import PlainpostSecrets

public enum ConfirmedMailboxActionConflict: Error, Equatable, Sendable, LocalizedError {
    case sourceChanged
    case membershipChanged

    public var errorDescription: String? {
        "The provider confirmed this action, but local account or mailbox state changed. Sync to reconcile before acting again."
    }
}

public enum ConfirmedMailboxCacheAction: Sendable {
    /// An archive (a move to `to`). Like `.trash`, the copy is keyed by the
    /// provider's new UID from COPYUID, or by a local key when that is unknown;
    /// it never keeps the source UID, which can name another message there.
    case archive(to: String, uidValidity: Int?, uid: Int?)
    /// Delete as a move to Trash. `uidValidity` and `uid` are the provider's
    /// key for the message in Trash (from COPYUID); without them the row gets
    /// a local key no server mailbox matches, so nothing can act on it under
    /// its old Inbox UID before a sync.
    case trash(to: String, uidValidity: Int?, uid: Int?)
    case delete
    /// The provider set (true) or cleared (false) \\Flagged on the copy.
    case flag(Bool)
}

public enum ConfirmedMailboxSourceSnapshot: Sendable {
    case direct(generation: Int64)
    case implicitDirect
}

public struct AccountDeletionCleanupPendingError: Error, Sendable, CustomStringConvertible
{
    public let accountID: AccountID
    public let operationError: any Error

    init(accountID: AccountID, operationError: Error) {
        self.accountID = accountID
        self.operationError = operationError
    }

    public var operationDescription: String {
        String(describing: operationError)
    }

    public var description: String {
        "Account \(accountID.rawValue) was deleted; audit cleanup remains pending: \(operationDescription)"
    }
}

enum AccountDeletionFailpoint: Equatable, Sendable {
    /// The plan is made; the core's part hasn't run.
    case afterPlanBeforeCorePart
    /// The core's part (`PurgeAccountMail`, `DeleteAccount`) committed; the app DB's part hasn't run.
    case afterCorePurgeBeforeSQLiteCommit
}

public struct SmartInboxClassificationCacheRecord: Equatable, Sendable {
    public let messageID: MessageID
    public let sourceFingerprint: String
    public let category: SmartCategory
    public let priority: SmartPriority
    public let requiresAction: Bool
    public let confidence: Double?
    public let labelMatches: [SmartInboxLabelMatch]
    public let catalogFingerprint: String
    public let providerID: String
    public let modelID: String?
    public let classifiedAt: Date
}

struct SmartInboxCatalogFingerprintEntry: Codable {
    let id: String
    let scope: String
    let title: String
    let description: String
    let isSmartInboxEnabled: Bool
}

private struct SmartInboxReconciliationAuditResult: Codable {
    let category: String
    let addedLabelIDs: [String]
    let modelID: String?
    let providerID: String
    let removedLabelIDs: [String]
}

private struct MailLabelDefinitionAuditResult: Codable {
    let isSmartInboxEnabled: Bool
    let labelID: String
    let scope: String
    let title: String
}

private struct MailLabelRenameAuditResult: Codable {
    let labelID: String
    let newTitle: String
    let oldTitle: String
    let scope: String
}

private struct MailLabelEligibilityAuditResult: Codable {
    let isSmartInboxEnabled: Bool
    let labelID: String
    let scope: String
}

private struct MailLabelAssignmentAuditResult: Codable {
    let addedLabelIDs: [String]
    let removedLabelIDs: [String]
    let ruleID: String?
    let source: String
}

private struct MailLabelExclusionAuditResult: Codable {
    let labelID: String
    let source: String
}

private struct MailLabelRuleDiagnosticAuditResult: Codable {
    let errorClass: String
    let labelID: String
    let ruleID: String
    let source: String
}

private struct MailLabelDeletionAuditResult: Codable {
    let affectedMessageCount: Int
    let affectedRuleCount: Int
    let exclusionCount: Int
    let labelID: String
    let ruleAssignmentCount: Int
    let scope: String
    let smartInboxAssignmentCount: Int
    let title: String
    let userAssignmentCount: Int
}

private struct SmartInboxReclassificationStartAuditResult: Codable {
    let jobID: String
    let messageCount: Int
    let modelID: String?
    let providerID: String
    let requestedLabelID: String?
    let scope: String
}

private struct SmartInboxReclassificationCompletionAuditResult: Codable {
    let errorClass: String?
    let failed: Int
    let jobID: String
    let modelID: String?
    let providerID: String
    let requestedLabelID: String?
    let scope: String
    let status: String
    let unchanged: Int
    let updated: Int
}

public enum PlainpostSmartInboxJobEnqueueResult: Sendable {
    case upToDate
    case job(PlainpostDurableJob)
}

public struct PlainpostSyncExecutionScope: Equatable, Sendable {
    public let mailboxPaths: [String]
    public let recentMessageLimit: Int
    public let downloadCompleteHistory: Bool
    public let incrementalOnly: Bool
}

public enum DraftOptimisticUpdateError: Error, Equatable, Sendable {
    case conflict
}

public struct SQLiteIncomingAttachmentMetadata: Equatable, Sendable {
    public let partPath: String
    public let filename: String
    public let mimeType: String?
    public let byteCount: Int
    public let sha256: String
    /// The part's Content-ID: an image the HTML body shows by `cid:`, not a file.
    public let contentID: String?
    /// The part's bytes are not on this device yet (issue #60): a Direct account's sync leaves a part over 1 MB
    /// for when it is opened. `byteCount` is then the size the server declares and `sha256` is empty;
    /// `CoreMailStoreWriting.downloadAttachments` fetches it.
    public let isPending: Bool

    public init(
        partPath: String,
        filename: String,
        mimeType: String?,
        byteCount: Int,
        sha256: String,
        contentID: String? = nil,
        isPending: Bool = false
    ) {
        self.partPath = partPath
        self.filename = filename
        self.mimeType = mimeType
        self.byteCount = byteCount
        self.sha256 = sha256
        self.contentID = contentID
        self.isPending = isPending
    }
}

public struct SQLiteIncomingAttachmentChunk: Equatable, Sendable {
    public let metadata: SQLiteIncomingAttachmentMetadata
    public let offset: Int
    public let data: Data

    public init(
        metadata: SQLiteIncomingAttachmentMetadata,
        offset: Int,
        data: Data
    ) {
        self.metadata = metadata
        self.offset = offset
        self.data = data
    }
}

public struct BackgroundJobRecoverySummary: Equatable, Sendable {
    public let requeuedExpiredCount: Int
    public let cancelledDuplicateCount: Int
    public let cancelledExpiredCount: Int

    public init(
        requeuedExpiredCount: Int,
        cancelledDuplicateCount: Int,
        cancelledExpiredCount: Int = 0
    ) {
        self.requeuedExpiredCount = requeuedExpiredCount
        self.cancelledDuplicateCount = cancelledDuplicateCount
        self.cancelledExpiredCount = cancelledExpiredCount
    }
}

private struct AccountDeletionPermitKey: Hashable, Sendable {
    let databaseIdentity: String
    let accountID: String
}

private actor AccountDeletionCoordinator {
    private var activeKeys: Set<AccountDeletionPermitKey> = []
    private var waiters: [AccountDeletionPermitKey: [CheckedContinuation<Void, Never>]] = [:]

    func withPermit<T: Sendable>(
        for key: AccountDeletionPermitKey,
        operation: @Sendable () async throws -> T
    ) async throws -> T {
        await acquire(for: key)
        do {
            try Task.checkCancellation()
            let result = try await operation()
            release(for: key)
            return result
        } catch {
            release(for: key)
            throw error
        }
    }

    private func acquire(for key: AccountDeletionPermitKey) async {
        if activeKeys.insert(key).inserted {
            return
        }
        await withCheckedContinuation { continuation in
            waiters[key, default: []].append(continuation)
        }
    }

    private func release(for key: AccountDeletionPermitKey) {
        guard var queued = waiters[key], !queued.isEmpty else {
            waiters.removeValue(forKey: key)
            activeKeys.remove(key)
            return
        }
        let next = queued.removeFirst()
        if queued.isEmpty {
            waiters.removeValue(forKey: key)
        } else {
            waiters[key] = queued
        }
        next.resume()
    }
}

/// Who asked a Smart Inbox job to pause. The worker honors both the same way;
/// they differ only in who may resume the job.
public enum PlainpostJobPauseRequestReason: String, Equatable, Sendable {
    /// The user chose Pause. Only the user resumes the job.
    case userRequested = "user-requested"
    /// Low Power Mode paused the job. It resumes when Low Power Mode ends.
    case lowPower = "low-power"
}

public enum PlainpostSmartInboxBoundaryOutcome: Equatable, Sendable {
    case continueRunning
    case yielded
    case leaseLost
}

/// Someone an account has mailed with: a received message's sender, or a To or Cc
/// recipient of a sent one.
public struct Correspondent: Equatable, Sendable {
    public let address: String
    public let displayName: String?
    /// When the newest message with them was sent.
    public let lastSeen: Date?
    /// How many of the scanned messages were with them, for ranking suggestions by how often
    /// the account mails them as well as how lately. At least 1.
    public let messageCount: Int

    public init(address: String, displayName: String?, lastSeen: Date?, messageCount: Int = 1) {
        self.address = address
        self.displayName = displayName
        self.lastSeen = lastSeen
        self.messageCount = max(1, messageCount)
    }

    /// Recent correspondents taken from `messages` by the rules
    /// `SQLiteMailStore.recentCorrespondents` uses, newest first. Mail from any of
    /// `ownAddresses` counts as sent.
    public static func recent(
        in messages: [MessageSummary],
        ownAddresses: Set<String>,
        limit: Int = 200
    ) -> [Correspondent] {
        CorrespondentHistory.recent(in: messages, ownAddresses: ownAddresses, limit: limit).correspondents
    }

    /// The messages `recent(in:ownAddresses:limit:)` reads, collected newest first.
    fileprivate static func collect(
        in messages: [MessageSummary],
        ownAddresses: Set<String>
    ) -> Collector {
        var collector = Collector(ownAddresses: ownAddresses)
        let newestFirst = messages.enumerated().sorted { lhs, rhs in
            switch (lhs.element.sentAt, rhs.element.sentAt) {
            case let (left?, right?) where left != right: return left > right
            case (.some, nil): return true
            case (nil, .some): return false
            default: return lhs.offset < rhs.offset
            }
        }
        for message in newestFirst.map(\.element) where !message.isDeleted {
            collector.note(
                from: message.from.rawValue,
                name: message.fromDisplayName,
                recipients: (message.to + message.cc).map(\.rawValue),
                sentAt: message.sentAt
            )
        }
        return collector
    }

    /// Several accounts' correspondents as one list, newest first; the first address to
    /// appear wins, keeping any name another list knows for it. Message counts add up.
    public static func merged(_ lists: [[Correspondent]], limit: Int = 200) -> [Correspondent] {
        let newestFirst = lists.joined().enumerated().sorted { lhs, rhs in
            switch (lhs.element.lastSeen, rhs.element.lastSeen) {
            case let (left?, right?) where left != right: return left > right
            case (.some, nil): return true
            case (nil, .some): return false
            default: return lhs.offset < rhs.offset
            }
        }
        var collector = Collector(ownAddresses: [])
        for correspondent in newestFirst.map(\.element) {
            collector.add(correspondent.address, name: correspondent.displayName, sentAt: correspondent.lastSeen,
                          count: correspondent.messageCount)
        }
        return collector.correspondents(limit: limit)
    }

    /// Distinct addresses in the order they're first seen, compared ignoring case, each with
    /// how many messages it was on.
    ///
    /// It also keeps the groups of people messages went between (`ParticipantSet`), so the
    /// composer can tell a group the account has mailed together from strangers it is about
    /// to introduce to each other. Like the counts, they're worked out from the scanned
    /// messages each time and never stored.
    struct Collector {
        /// How many distinct groups are kept, newest first. Enough for every group a person
        /// mails in a normal stretch of mail, and small enough to check on every chip commit.
        static let participantSetLimit = 500

        private let ownAddresses: Set<String>
        private var order: [String] = []
        private var byKey: [String: Correspondent] = [:]
        private var participantSets: [ParticipantSet] = []
        private var seenParticipantSets = Set<Set<String>>()

        init(ownAddresses: Set<String>) {
            self.ownAddresses = Set(ownAddresses.map(Self.key))
        }

        /// One message, no newer than any message noted before it. A person listed twice on
        /// it (in To and Cc) counts once.
        mutating func note(from: String, name: String?, recipients: [String], sentAt: Date?) {
            noteParticipants([from] + recipients, sentAt: sentAt)
            if ownAddresses.contains(Self.key(from)) {
                var seen = Set<String>()
                for recipient in recipients where seen.insert(Self.key(recipient)).inserted {
                    add(recipient, name: nil, sentAt: sentAt)
                }
            } else {
                add(from, name: name, sentAt: sentAt)
            }
        }

        mutating func add(_ address: String, name: String?, sentAt: Date?, count: Int = 1) {
            let address = address.trimmingCharacters(in: .whitespacesAndNewlines)
            let key = Self.key(address)
            guard key.contains("@"), !ownAddresses.contains(key) else { return }
            let name = name?.trimmingCharacters(in: .whitespacesAndNewlines)
            let knownName = name?.isEmpty == false ? name : nil
            if let existing = byKey[key] {
                byKey[key] = Correspondent(
                    address: existing.address, displayName: existing.displayName ?? knownName,
                    lastSeen: existing.lastSeen, messageCount: existing.messageCount + count
                )
                return
            }
            order.append(key)
            byKey[key] = Correspondent(address: address, displayName: knownName, lastSeen: sentAt, messageCount: count)
        }

        func correspondents(limit: Int) -> [Correspondent] {
            order.prefix(max(0, limit)).compactMap { byKey[$0] }
        }

        /// The message's people other than the account (sender, To and Cc, lowercased), kept
        /// as a group when there are at least two of them: one other person is a plain
        /// conversation and tells nothing about who knows whom. A group seen before keeps its
        /// newer place.
        mutating func noteParticipants(_ addresses: [String], sentAt: Date?) {
            let people = Set(addresses.map(Self.key).filter { $0.contains("@") && !ownAddresses.contains($0) })
            addParticipantSet(ParticipantSet(addresses: people, lastSeen: sentAt))
        }

        /// A group from another list, no newer than any noted before it.
        mutating func addParticipantSet(_ set: ParticipantSet) {
            guard set.addresses.count >= 2,
                  participantSets.count < Self.participantSetLimit,
                  seenParticipantSets.insert(set.addresses).inserted else { return }
            participantSets.append(set)
        }

        func history(limit: Int) -> CorrespondentHistory {
            CorrespondentHistory(correspondents: correspondents(limit: limit), participantSets: participantSets)
        }

        static func key(_ address: String) -> String {
            address.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        }
    }
}

/// People a message went between, other than the account: its sender, To and Cc, lowercased.
public struct ParticipantSet: Hashable, Sendable {
    public let addresses: Set<String>
    /// When the newest message between them was sent.
    public let lastSeen: Date?

    public init(addresses: Set<String>, lastSeen: Date?) {
        self.addresses = Set(addresses.map(Correspondent.Collector.key))
        self.lastSeen = lastSeen
    }
}

/// What an account's recent mail says about the people it mails: who they are
/// (`correspondents`) and which of them were on the same messages (`participantSets`, at most
/// 500 distinct groups of two or more, newest first).
public struct CorrespondentHistory: Equatable, Sendable {
    public var correspondents: [Correspondent]
    public var participantSets: [ParticipantSet]
    /// Whether `participantSets` covers the recent mail, so a group missing from it really
    /// hasn't mailed together. False when the mail couldn't be read (or only a sliver of it),
    /// and then nobody is flagged as strangers.
    public var knowsParticipantSets: Bool

    public static let empty = CorrespondentHistory(correspondents: [], participantSets: [])
    /// Nothing could be read: no suggestions, and no group is known either way.
    public static let unknown = CorrespondentHistory(correspondents: [], participantSets: [], knowsParticipantSets: false)

    public init(correspondents: [Correspondent], participantSets: [ParticipantSet] = [], knowsParticipantSets: Bool = true) {
        self.correspondents = correspondents
        self.participantSets = participantSets
        self.knowsParticipantSets = knowsParticipantSets
    }

    /// Recent correspondents and groups taken from `messages` by the rules
    /// `SQLiteMailStore.correspondentHistory` uses. Mail from any of `ownAddresses` counts as
    /// sent.
    public static func recent(
        in messages: [MessageSummary],
        ownAddresses: Set<String>,
        limit: Int = 200
    ) -> CorrespondentHistory {
        Correspondent.collect(in: messages, ownAddresses: ownAddresses).history(limit: limit)
    }

    /// Several accounts' histories as one: correspondents as `Correspondent.merged` merges
    /// them, and the groups newest first, each once, up to the cap.
    public static func merged(_ histories: [CorrespondentHistory], limit: Int = 200) -> CorrespondentHistory {
        let sets = histories.flatMap(\.participantSets).enumerated().sorted { lhs, rhs in
            switch (lhs.element.lastSeen, rhs.element.lastSeen) {
            case let (left?, right?) where left != right: return left > right
            case (.some, nil): return true
            case (nil, .some): return false
            default: return lhs.offset < rhs.offset
            }
        }
        var collector = Correspondent.Collector(ownAddresses: [])
        for set in sets.map(\.element) { collector.addParticipantSet(set) }
        return CorrespondentHistory(
            correspondents: Correspondent.merged(histories.map(\.correspondents), limit: limit),
            participantSets: collector.history(limit: 0).participantSets,
            knowsParticipantSets: histories.allSatisfy(\.knowsParticipantSets)
        )
    }
}

/// What cancelling a deferred existing-mail run did: messages shown in the Inbox again, and
/// messages whose move had already started or finished, so it could not be taken back.
/// `mayHaveMoved`: Sync Node messages whose request may already have reached the Node; its
/// delete follows, and the Node may or may not have moved them by then.
public struct MailRuleRunCancellation: Equatable, Sendable {
    public let restored: Int
    public let alreadyMoved: Int
    public let mayHaveMoved: Int

    public init(restored: Int, alreadyMoved: Int, mayHaveMoved: Int = 0) {
        self.restored = restored
        self.alreadyMoved = alreadyMoved
        self.mayHaveMoved = mayHaveMoved
    }
}

/// An existing-mail run the core started or found (`MailRuleRunResult`, #82).
public struct MailRuleRunOutcome: Sendable {
    public let run: MailRuleRun
    /// The rule revision's run was already there: nothing new was written.
    public let existing: Bool
    /// The scope's accounts whose existing mail nobody runs the rule on now, with their route's reason.
    public let skipped: [(accountID: AccountID, reason: String)]
}

/// Why the core wouldn't start an existing-mail run (`MailRuleRunResult.refusal`, #82); the shells word it.
public enum MailRuleRunRefusal: Error, Equatable, Sendable {
    /// The rule shown isn't the stored one: another device changed or deleted it.
    case ruleChanged
    /// The matches are on accounts of two Sync Nodes: one request goes to one Node.
    case differentNodes
    /// A Sync Node account names no Node.
    case nodeUnnamed
    /// A newer core's reason.
    case other(String)

    init(_ refusal: CoreAPIV1.MailRuleRunResultRefusal) {
        switch refusal {
        case .ruleChanged: self = .ruleChanged
        case .differentNodes: self = .differentNodes
        case .nodeUnnamed: self = .nodeUnnamed
        case .unknown(let value): self = .other(value)
        }
    }
}

/// Whether a DEBUG seeding store's new connections attach the core's file (`SQLiteMailStore.migrate()` turns it
/// off). Release connections never attach it (phase 6 plan, decision 8; P6-f).
final class CoreAttachSwitch: @unchecked Sendable {
    private let lock = NSLock()
    private var value = false
    var suspended: Bool {
        get { lock.withLock { value } }
        set { lock.withLock { value = newValue } }
    }
}

public final class SQLiteMailStore: AccountRepository, MailboxRepository, MessageRepository, MailboxMembershipRepository, ThreadRepository, DraftRepository, SendRequestRepository, AuditRepository, MessageMetadataRepository, MailRuleRepository, MailLabelDefinitionRepository, MessageLabelAssignmentRepository, MessageLabelActionSnapshotRepository, ApprovalSendStore, SentMailRecordingStore, SendWarningRecordingStore, LocalAIStore, MailKnowledgeRepository, DurableOperationArtifactRepository, DurableJobRepository, MailSyncPreferenceRepository, @unchecked Sendable {
    private struct CompiledMailSearch {
        var joins: [String] = []
        var predicates: [String] = ["m.is_deleted = 0"]
        var arguments: [(any DatabaseValueConvertible)?] = []
        var ftsQuery: String?
    }

    private struct SmartInboxIncrementalCompatibilityKey: Hashable {
        let classifierDiscriminator: String
        let scopeIdentity: String
        let catalogFingerprint: String?
    }

    private static let documentExtensions = [
        "pdf", "doc", "docx", "odt", "rtf", "txt", "md", "pages",
        "xls", "xlsx", "ods", "numbers", "ppt", "pptx", "odp", "key"
    ]

    package let databasePool: DatabasePool
    package var databaseWriter: any DatabaseWriter { databasePool }
    private static let accountDeletionCoordinator = AccountDeletionCoordinator()
    private let auditLog: RotatingAuditLog
    public let auditLogURL: URL
    private let accountDeletionDatabaseIdentity: String
    private let approvalLock = NSRecursiveLock()
    private let onTransientContention: (@Sendable () throws -> Void)?
    let onSmartInboxClassificationInputRead: (@Sendable () -> Void)?
    let onSmartInboxReclassificationPreviewCountRead: (@Sendable () -> Void)?
    private let onJobCancellationBeforeUpdate: (@Sendable () throws -> Void)?
    private let accountDeletionFailpoint: (@Sendable (AccountDeletionFailpoint) throws -> Void)?
    /// Whether the guarded Node-mode schema is usable; see `SQLiteMailStore+NodeMailMode.swift`.
    let nodeModeSchemaState = NodeModeSchemaState()
    let nodeModeMigrationFailpoint: (@Sendable () throws -> Void)?
    let nodeModeMigrationBodyFailpoint: (@Sendable () throws -> Void)?
    /// The core's `core-mail.sqlite`; nil when there is none (see `CoreStoreAttachment`). Release connections
    /// don't attach it (phase 6 plan, decision 8; P6-f): the store reads it through its core reader
    /// (`coreReads()`, and `coreReads(attachedTo:)` inside a transaction, which finds this path through the
    /// connection's `plainpost_core_store_path()`), and only ImportPending and v109 attach it, on a scoped
    /// attach of their own (`withImportAttach`). A DEBUG seeding store's connections still attach it.
    public let coreStorePath: String?
    /// Whether this store is the core file's writer store: its `migrate()` may run ImportPending and
    /// v109 (through a read-write attach of their own).
    public let coreStoreSplits: Bool
    /// DEBUG test configuration only (`CoreStoreSeeding`): every connection attaches the core's file (the
    /// writer's read-write, the readers' read-only) and the store's write methods seed moved tables there.
    /// Always false in production.
    public let coreStoreSeeding: Bool
    /// The schema name the core's file is attached under.
    public static let coreSchemaName = "core"
    /// Off while `migrate()` runs, so a DEBUG seeding store's connections opened meanwhile don't attach the
    /// core's file.
    let coreAttach: CoreAttachSwitch
    let readOnly: Bool
    let storeSplitState = StoreSplitState()
    /// Whether this store's one-time definitions import ran or was found done (P6-u3).
    let definitionsImportState = DefinitionsImportState()
    /// The definition ops committed label changes left waiting (`pending_definition_ops`; P6-u3).
    let pendingDefinitionOps = PendingDefinitionOpsState()
    let storeSplitFailpoint: (@Sendable () throws -> Void)?
    #if DEBUG
    let migrationStopForTesting = MigrationStop()
    #endif

    /// The app's migrations see the app DB alone: GRDB's `tableExists` and friends look in every
    /// attached schema, and the core's file has tables of the same names (decision 5). Release
    /// connections never attach it (P6-f), so this only concerns a DEBUG seeding store: its
    /// connections opened until the returned closure runs don't attach it either; the closure
    /// attaches it again.
    private func detachCoreStoreForMigration() throws -> () -> Void {
        #if DEBUG
        guard let coreStorePath, coreStoreSeeding else { return {} }
        coreAttach.suspended = true
        databasePool.invalidateReadOnlyConnections()
        try databasePool.writeWithoutTransaction { try Self.detachCore($0) }
        return { [self] in
            coreAttach.suspended = false
            try? databasePool.writeWithoutTransaction { database in
                try Self.attachCore(database, path: coreStorePath, seeding: true)
            }
            databasePool.invalidateReadOnlyConnections()
        }
        #else
        return {}
        #endif
    }

    /// The core's file was started over (`StoreReset`, decision 11). Release connections don't attach it (P6-f):
    /// the store reads the new file through its core reader, which the host reopens. A DEBUG seeding store's
    /// connections attach the new file (an open connection still reads the old one, deleted): readers reopen; the
    /// writer detaches and attaches again.
    public func coreStoreDidReset() throws {
        #if DEBUG
        guard let coreStorePath, coreStoreSeeding else { return }
        try databasePool.writeWithoutTransaction { database in
            try Self.detachCore(database)
            try Self.attachCore(database, path: coreStorePath, seeding: true)
        }
        databasePool.invalidateReadOnlyConnections()
        #endif
    }

    /// `coreStore` is where the Go core's `core-mail.sqlite` is (phase 4 plan, decisions 4 and 5;
    /// `CoreStoreAttachment`): the store reads the tables that moved to the core once v109 dropped them
    /// from the app DB through the core's reader for that file (decision 5); release connections don't
    /// attach it (P6-f). The writer
    /// core creates the file before the app DB opens (the Mac app waits for its service). A split
    /// app DB without its core file doesn't open (`CoreStoreAttachError.coreStoreMissing`).
    public convenience init(
        path: String,
        busyTimeout: TimeInterval = 5,
        readOnly: Bool = false,
        coreStore: CoreStoreAttachment = .automatic
    ) throws {
        try self.init(
            path: path,
            busyTimeout: busyTimeout,
            readOnly: readOnly,
            coreStore: coreStore,
            onTransientContention: nil,
            onSmartInboxClassificationInputRead: nil,
            onSmartInboxReclassificationPreviewCountRead: nil,
            onJobCancellationBeforeUpdate: nil
        )
    }

    /// The P4-e1 form: `coreStorePath` is the store's core file, read-only (decision 5), so the
    /// store never splits; nil has none.
    public convenience init(
        path: String,
        busyTimeout: TimeInterval = 5,
        readOnly: Bool = false,
        coreStorePath: String?
    ) throws {
        try self.init(
            path: path, busyTimeout: busyTimeout, readOnly: readOnly,
            coreStore: coreStorePath.map { .file($0, writable: false) } ?? .none
        )
    }

    convenience init(path: String, storeSplitFailpoint: @escaping @Sendable () throws -> Void) throws {
        try self.init(path: path, busyTimeout: 5, onTransientContention: nil, storeSplitFailpoint: storeSplitFailpoint)
    }

    convenience init(
        path: String,
        auditRedactionFailpoint: @escaping @Sendable (AuditRedactionFailpoint) throws -> Void
    ) throws {
        try self.init(
            path: path,
            busyTimeout: 5,
            onTransientContention: nil,
            onSmartInboxClassificationInputRead: nil,
            onSmartInboxReclassificationPreviewCountRead: nil,
            onJobCancellationBeforeUpdate: nil,
            auditRedactionFailpoint: auditRedactionFailpoint
        )
    }

    convenience init(
        path: String,
        coreStore: CoreStoreAttachment = .automatic,
        accountDeletionFailpoint: @escaping @Sendable (AccountDeletionFailpoint) throws -> Void
    ) throws {
        try self.init(
            path: path,
            busyTimeout: 5,
            coreStore: coreStore,
            onTransientContention: nil,
            onSmartInboxClassificationInputRead: nil,
            onSmartInboxReclassificationPreviewCountRead: nil,
            onJobCancellationBeforeUpdate: nil,
            accountDeletionFailpoint: accountDeletionFailpoint
        )
    }

    convenience init(
        path: String,
        coreStore: CoreStoreAttachment = .automatic,
        nodeModeMigrationFailpoint: @escaping @Sendable () throws -> Void
    ) throws {
        try self.init(
            path: path,
            busyTimeout: 5,
            coreStore: coreStore,
            onTransientContention: nil,
            nodeModeMigrationFailpoint: nodeModeMigrationFailpoint
        )
    }

    convenience init(
        path: String,
        coreStore: CoreStoreAttachment = .automatic,
        nodeModeMigrationBodyFailpoint: @escaping @Sendable () throws -> Void
    ) throws {
        try self.init(
            path: path,
            busyTimeout: 5,
            coreStore: coreStore,
            onTransientContention: nil,
            nodeModeMigrationBodyFailpoint: nodeModeMigrationBodyFailpoint
        )
    }

    init(
        path: String,
        busyTimeout: TimeInterval,
        readOnly: Bool = false,
        coreStore: CoreStoreAttachment = .automatic,
        onTransientContention: (@Sendable () throws -> Void)?,
        onSmartInboxClassificationInputRead: (@Sendable () -> Void)? = nil,
        onSmartInboxReclassificationPreviewCountRead: (@Sendable () -> Void)? = nil,
        onJobCancellationBeforeUpdate: (@Sendable () throws -> Void)? = nil,
        auditRedactionFailpoint: (@Sendable (AuditRedactionFailpoint) throws -> Void)? = nil,
        accountDeletionFailpoint: (@Sendable (AccountDeletionFailpoint) throws -> Void)? = nil,
        nodeModeMigrationFailpoint: (@Sendable () throws -> Void)? = nil,
        nodeModeMigrationBodyFailpoint: (@Sendable () throws -> Void)? = nil,
        storeSplitFailpoint: (@Sendable () throws -> Void)? = nil
    ) throws {
        let auditLog = try RotatingAuditLog(
            databaseURL: URL(fileURLWithPath: path),
            auditRedactionFailpoint: auditRedactionFailpoint,
            readOnly: readOnly
        )
        self.auditLog = auditLog
        self.auditLogURL = auditLog.fileURL
        self.onTransientContention = onTransientContention
        self.onSmartInboxClassificationInputRead = onSmartInboxClassificationInputRead
        self.onSmartInboxReclassificationPreviewCountRead =
            onSmartInboxReclassificationPreviewCountRead
        self.onJobCancellationBeforeUpdate = onJobCancellationBeforeUpdate
        self.accountDeletionFailpoint = accountDeletionFailpoint
        self.nodeModeMigrationFailpoint = nodeModeMigrationFailpoint
        self.nodeModeMigrationBodyFailpoint = nodeModeMigrationBodyFailpoint
        self.storeSplitFailpoint = storeSplitFailpoint
        self.readOnly = readOnly
        let resolvedCore = try Self.resolveCoreStore(coreStore, databasePath: path, readOnly: readOnly)
        self.coreStorePath = resolvedCore?.path
        self.coreStoreSplits = resolvedCore?.splits ?? false
        self.coreStoreSeeding = resolvedCore?.seeding ?? false
        let coreAttach = CoreAttachSwitch()
        self.coreAttach = coreAttach
        var configuration = Configuration()
        configuration.label = "Plainpost"
        configuration.maximumReaderCount = 4
        configuration.busyMode = .timeout(max(0, busyTimeout))
        configuration.readonly = readOnly
        configuration.prepareDatabase { database in
            try database.execute(sql: "PRAGMA foreign_keys = ON")
            database.add(function: DatabaseFunction(
                "plainpost_normalized_subject",
                argumentCount: 1,
                pure: true
            ) { values in
                guard let subject = String.fromDatabaseValue(values[0]) else { return nil }
                return MailThreading.normalizedSubject(subject)
            })
            // Swift String equality includes canonical Unicode equivalence;
            // SQLite BINARY equality on normalized text does not.
            database.add(function: DatabaseFunction(
                "plainpost_subject_matches", argumentCount: 2, pure: true
            ) { values in
                guard let subject = String.fromDatabaseValue(values[0]),
                      let normalized = String.fromDatabaseValue(values[1]) else { return false }
                return MailThreading.normalizedSubject(subject) == normalized
            })
            // The Muted view's match: the same normalization the Mute rule wrote.
            database.add(function: DatabaseFunction(
                "plainpost_normalized_message_id", argumentCount: 1, pure: true
            ) { values in
                guard let id = String.fromDatabaseValue(values[0]) else { return nil }
                return MailRule.normalizedMessageID(id)
            })
            database.add(function: DatabaseFunction(
                "plainpost_mailbox_is_trash_or_junk", argumentCount: 3, pure: true
            ) { values in
                guard let path = String.fromDatabaseValue(values[0]) else { return false }
                return MailMailboxFilter.isTrashOrJunk(
                    path, specialUse: String.fromDatabaseValue(values[1]),
                    accountHasMarkedTrash: Bool.fromDatabaseValue(values[2]) ?? false
                )
            })
            // The store's core file, named on every connection (P6-f): a static read inside an app-DB
            // transaction finds the store's core reader through it (`coreReads(attachedTo:)`), with no attach.
            let corePath = resolvedCore?.path
            database.add(function: DatabaseFunction(
                Self.coreStorePathFunction, argumentCount: 0, pure: true
            ) { _ in corePath })
            // Release connections don't attach the core's file (phase 6 plan, decision 8; P6-f): every read
            // of a table the core owns goes through the core, and only ImportPending and v109 attach it, on
            // a scoped attach of their own (`withImportAttach`). A DEBUG seeding store's connections still
            // attach it (`CoreStoreSeeding`): the writer's read-write for the seeding writers, the readers'
            // read-only for the DEBUG reads (`allow-debug`).
            #if DEBUG
            if let resolvedCore, resolvedCore.seeding, !coreAttach.suspended {
                try Self.attachCore(database, path: resolvedCore.path, seeding: true)
            }
            #endif
        }
        databasePool = try DatabasePool(path: path, configuration: configuration)
        if resolvedCore == nil {
            // A split app DB has no mail tables of its own: without its core file nothing may
            // read or write it.
            let split = try databasePool.read { try Self.storeSplitApplied($0) }
            if split { throw CoreStoreAttachError.coreStoreMissing(databasePath: path) }
        }
        accountDeletionDatabaseIdentity = URL(fileURLWithPath: path)
            .standardizedFileURL
            .resolvingSymlinksInPath()
            .path
    }

    /// `migrate()`, splitting the store only with `splitsStore` (the writer: the iPhone app, the Mac
    /// service). The Mac app passes false and reads the service's outcome with `storeSplitStatus()`.
    public func migrate(splitsStore: Bool) throws {
        storeSplitState.splitsOnMigrate = splitsStore
        defer { storeSplitState.splitsOnMigrate = true }
        try migrate()
    }

    /// Migrates the app DB. With the core's file attached read-write, v1–v108 are followed by
    /// ImportPending and v109, the store split (P4-f0; `storeSplitOutcome` says what happened).
    ///
    /// One process migrates a database at a time (`MigrationLock`, taken before the first migration
    /// runs): GRDB reads the applied migrations outside each migration's transaction, so two
    /// processes (the Mac app and its service on an upgrade, R4 M8) or two stores of one process
    /// could otherwise both run a migration, and the second's `ALTER TABLE … ADD COLUMN` would throw.
    public func migrate() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v1-existing-mail-store") { database in
            try database.execute(sql: """
        CREATE TABLE IF NOT EXISTS accounts (
            id TEXT PRIMARY KEY,
            display_name TEXT NOT NULL,
            email TEXT NOT NULL,
            username TEXT NOT NULL DEFAULT '',
            sent_mailbox TEXT NOT NULL DEFAULT 'Sent',
            imap_host TEXT NOT NULL,
            imap_port INTEGER NOT NULL DEFAULT 993,
            smtp_host TEXT NOT NULL,
            smtp_port INTEGER NOT NULL DEFAULT 587
        );
        """)
            try Self.addColumnIfMissing(database: database, table: "accounts", column: "username", definition: "TEXT NOT NULL DEFAULT ''")
            try Self.addColumnIfMissing(database: database, table: "accounts", column: "sent_mailbox", definition: "TEXT NOT NULL DEFAULT 'Sent'")
            try Self.addColumnIfMissing(database: database, table: "accounts", column: "imap_port", definition: "INTEGER NOT NULL DEFAULT 993")
            try Self.addColumnIfMissing(database: database, table: "accounts", column: "smtp_port", definition: "INTEGER NOT NULL DEFAULT 587")
            try database.execute(sql: """
        CREATE TABLE IF NOT EXISTS mailboxes (
            id TEXT PRIMARY KEY,
            account_id TEXT NOT NULL,
            name TEXT NOT NULL,
            path TEXT NOT NULL,
            special_use TEXT
        );
        """)
            try database.execute(sql: """
        CREATE TABLE IF NOT EXISTS threads (
            id TEXT PRIMARY KEY,
            account_id TEXT NOT NULL,
            subject_normalized TEXT NOT NULL,
            participant_emails TEXT NOT NULL
        );
        """)
            try database.execute(sql: """
        CREATE TABLE IF NOT EXISTS messages (
            id TEXT PRIMARY KEY,
            thread_id TEXT,
            from_email TEXT NOT NULL,
            from_display_name TEXT,
            subject TEXT NOT NULL,
            preview TEXT NOT NULL,
            body_text TEXT NOT NULL DEFAULT '',
            body_html TEXT,
            smart_category TEXT NOT NULL,
            smart_priority TEXT NOT NULL DEFAULT 'normal',
            smart_requires_action INTEGER NOT NULL DEFAULT 0,
            smart_confidence REAL,
            labels_json TEXT NOT NULL DEFAULT '[]',
            is_seen INTEGER NOT NULL DEFAULT 0,
            mailbox_path TEXT NOT NULL DEFAULT 'INBOX',
            is_deleted INTEGER NOT NULL DEFAULT 0,
            sent_at REAL
        );
        """)
            try Self.addColumnIfMissing(database: database, table: "messages", column: "labels_json", definition: "TEXT NOT NULL DEFAULT '[]'")
            try Self.addColumnIfMissing(database: database, table: "messages", column: "body_text", definition: "TEXT NOT NULL DEFAULT ''")
            try Self.addColumnIfMissing(database: database, table: "messages", column: "from_display_name", definition: "TEXT")
            try Self.addColumnIfMissing(database: database, table: "messages", column: "body_html", definition: "TEXT")
            try Self.addColumnIfMissing(database: database, table: "messages", column: "is_seen", definition: "INTEGER NOT NULL DEFAULT 0")
            try Self.addColumnIfMissing(database: database, table: "messages", column: "mailbox_path", definition: "TEXT NOT NULL DEFAULT 'INBOX'")
            try Self.addColumnIfMissing(database: database, table: "messages", column: "is_deleted", definition: "INTEGER NOT NULL DEFAULT 0")
            try Self.addColumnIfMissing(database: database, table: "messages", column: "sent_at", definition: "REAL")
            try database.execute(sql: """
        CREATE TABLE IF NOT EXISTS drafts (
            id TEXT PRIMARY KEY,
            payload_json TEXT NOT NULL
        );
        """)
            try database.execute(sql: """
        CREATE TABLE IF NOT EXISTS send_requests (
            id TEXT PRIMARY KEY,
            payload_json TEXT NOT NULL
        );
        """)
            try database.execute(sql: """
        CREATE TABLE IF NOT EXISTS audit_entries (
            id TEXT PRIMARY KEY,
            actor_id TEXT NOT NULL,
            action TEXT NOT NULL,
            target_type TEXT NOT NULL,
            target_id TEXT NOT NULL,
            result TEXT NOT NULL
        );
        """)
            try database.execute(sql: """
        CREATE TABLE IF NOT EXISTS durable_operation_artifacts (
            id TEXT PRIMARY KEY,
            kind TEXT NOT NULL,
            record_id TEXT NOT NULL,
            payload_json TEXT NOT NULL,
            created_at REAL NOT NULL
        );
        """)
        }
        migrator.registerMigration("v2-local-operations-sync-and-search") { database in
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS durable_jobs (
                    id TEXT PRIMARY KEY,
                    kind TEXT NOT NULL,
                    payload_json TEXT NOT NULL,
                    state TEXT NOT NULL,
                    priority INTEGER NOT NULL DEFAULT 0,
                    available_at REAL NOT NULL,
                    attempt INTEGER NOT NULL DEFAULT 0,
                    max_attempts INTEGER NOT NULL DEFAULT 5,
                    lease_token TEXT,
                    lease_expires_at REAL,
                    cancellation_requested INTEGER NOT NULL DEFAULT 0,
                    pause_requested INTEGER NOT NULL DEFAULT 0,
                    pause_attempt_credit INTEGER NOT NULL DEFAULT 0,
                    idempotency_key TEXT NOT NULL UNIQUE,
                    pause_reason TEXT,
                    progress_current INTEGER,
                    progress_total INTEGER,
                    progress_phase TEXT,
                    progress_label TEXT,
                    result_artifact_id TEXT,
                    error_code TEXT,
                    error_message TEXT,
                    created_at REAL NOT NULL,
                    updated_at REAL NOT NULL
                );
                CREATE INDEX IF NOT EXISTS durable_jobs_claim
                    ON durable_jobs (state, available_at, priority DESC, created_at);

                CREATE TABLE IF NOT EXISTS operation_schedules (
                    id TEXT PRIMARY KEY,
                    kind TEXT NOT NULL,
                    payload_json TEXT NOT NULL,
                    interval_seconds REAL NOT NULL,
                    next_run_at REAL NOT NULL,
                    enabled INTEGER NOT NULL DEFAULT 1
                );

                CREATE TABLE IF NOT EXISTS sync_preferences (
                    account_id TEXT PRIMARY KEY,
                    download_complete_history INTEGER NOT NULL DEFAULT 0,
                    recent_message_limit INTEGER NOT NULL DEFAULT 100,
                    real_time_monitoring_enabled INTEGER NOT NULL DEFAULT 1
                );

                CREATE TABLE IF NOT EXISTS mailbox_sync_preferences (
                    account_id TEXT NOT NULL,
                    mailbox_path TEXT NOT NULL,
                    mode TEXT NOT NULL,
                    PRIMARY KEY (account_id, mailbox_path)
                );

                CREATE TABLE IF NOT EXISTS mailbox_sync_state (
                    account_id TEXT NOT NULL,
                    mailbox_path TEXT NOT NULL,
                    phase TEXT NOT NULL DEFAULT 'discovery',
                    uid_validity INTEGER,
                    uid_next INTEGER,
                    highest_mod_sequence INTEGER,
                    oldest_uid INTEGER,
                    newest_uid INTEGER,
                    downloaded_count INTEGER NOT NULL DEFAULT 0,
                    estimated_total INTEGER,
                    complete INTEGER NOT NULL DEFAULT 0,
                    last_error TEXT,
                    updated_at REAL NOT NULL,
                    PRIMARY KEY (account_id, mailbox_path)
                );

                CREATE TABLE IF NOT EXISTS mailbox_messages (
                    account_id TEXT NOT NULL,
                    mailbox_path TEXT NOT NULL,
                    uid_validity INTEGER NOT NULL,
                    uid INTEGER NOT NULL,
                    message_id TEXT NOT NULL,
                    flags TEXT NOT NULL DEFAULT '',
                    mod_sequence INTEGER,
                    internal_date REAL,
                    byte_size INTEGER,
                    PRIMARY KEY (account_id, mailbox_path, uid_validity, uid)
                );
                CREATE INDEX IF NOT EXISTS mailbox_messages_message_id ON mailbox_messages (message_id);

                CREATE INDEX IF NOT EXISTS messages_thread_id ON messages (thread_id);
                CREATE INDEX IF NOT EXISTS messages_sent_at ON messages (sent_at DESC);
                CREATE INDEX IF NOT EXISTS mailboxes_account_id ON mailboxes (account_id);
                """)
            try SQLiteMailSearchSchema.createLegacyStructures(database)
        }
        migrator.registerMigration("v3-backfill-existing-message-search") { database in
            try database.execute(sql: """
                INSERT OR IGNORE INTO message_search_metadata (
                    message_id, from_value, subject, body_text, mailbox_path, labels
                )
                SELECT id, from_email, subject, body_text, mailbox_path, labels_json FROM messages;

                DELETE FROM message_fts;
                INSERT INTO message_fts (
                    message_id, from_value, to_value, cc_value, bcc_value, subject, body_text,
                    attachment_filenames, message_identifiers, mailbox_path, labels
                )
                SELECT message_id, from_value, to_value, cc_value, bcc_value, subject, body_text,
                    attachment_filenames, message_identifiers, mailbox_path, labels
                FROM message_search_metadata;

                """)
        }
        migrator.registerMigration("v4-wake-outbox") { database in
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS wake_outbox (
                    id TEXT PRIMARY KEY,
                    attempt INTEGER NOT NULL DEFAULT 0,
                    opaque_token BLOB NOT NULL,
                    available_at REAL NOT NULL,
                    created_at REAL NOT NULL,
                    delivered_at REAL
                );
                CREATE INDEX IF NOT EXISTS wake_outbox_pending
                    ON wake_outbox (delivered_at, available_at);
                """)
        }
        migrator.registerMigration("v5-mailbox-baseline-state") { database in
            try Self.addColumnIfMissing(
                database: database,
                table: "mailbox_sync_state",
                column: "baseline_complete",
                definition: "INTEGER NOT NULL DEFAULT 0"
            )
        }
        migrator.registerMigration("v6-wake-token") { database in
            try Self.addColumnIfMissing(
                database: database,
                table: "wake_outbox",
                column: "opaque_token",
                definition: "BLOB"
            )
        }
        migrator.registerMigration("v7-audit-file-outbox") { database in
            try Self.addColumnIfMissing(
                database: database,
                table: "audit_entries",
                column: "occurred_at",
                definition: "REAL"
            )
        }
        migrator.registerMigration("v8-message-reply-ancestry") { database in
            try Self.addColumnIfMissing(database: database, table: "messages", column: "rfc_message_id", definition: "TEXT")
            try Self.addColumnIfMissing(database: database, table: "messages", column: "in_reply_to", definition: "TEXT")
            try Self.addColumnIfMissing(database: database, table: "messages", column: "references_json", definition: "TEXT NOT NULL DEFAULT '[]'")
            try Self.addColumnIfMissing(database: database, table: "messages", column: "reply_to_email", definition: "TEXT")
            try Self.addColumnIfMissing(database: database, table: "messages", column: "to_emails", definition: "TEXT NOT NULL DEFAULT ''")
            try Self.addColumnIfMissing(database: database, table: "messages", column: "cc_emails", definition: "TEXT NOT NULL DEFAULT ''")
        }
        migrator.registerMigration("v9-interactive-ai-preemption") { database in
            try Self.addColumnIfMissing(
                database: database,
                table: "durable_jobs",
                column: "pause_reason",
                definition: "TEXT"
            )
            try database.execute(sql: """
                CREATE INDEX IF NOT EXISTS durable_jobs_priority_claim
                    ON durable_jobs (state, cancellation_requested, available_at, priority DESC, created_at);

                CREATE TABLE IF NOT EXISTS smart_inbox_work_items (
                    job_id TEXT NOT NULL REFERENCES durable_jobs(id) ON DELETE CASCADE,
                    ordinal INTEGER NOT NULL,
                    message_id TEXT NOT NULL,
                    source_fingerprint TEXT NOT NULL,
                    state TEXT NOT NULL,
                    category TEXT,
                    error_message TEXT,
                    retry_reset_attempt INTEGER NOT NULL DEFAULT 0,
                    updated_at REAL NOT NULL,
                    PRIMARY KEY (job_id, ordinal),
                    UNIQUE (job_id, message_id)
                );
                CREATE INDEX IF NOT EXISTS smart_inbox_work_pending
                    ON smart_inbox_work_items (job_id, state, ordinal);
                """)
        }
        migrator.registerMigration("v10-smart-inbox-retry-checkpoint") { database in
            try Self.addColumnIfMissing(
                database: database,
                table: "smart_inbox_work_items",
                column: "retry_reset_attempt",
                definition: "INTEGER NOT NULL DEFAULT 0"
            )
        }
        migrator.registerMigration("v11-durable-mail-embedding-chunks") { database in
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS mail_embedding_chunks (
                    message_id TEXT NOT NULL,
                    provider_id TEXT NOT NULL,
                    model_id TEXT NOT NULL,
                    content_fingerprint TEXT NOT NULL,
                    ordinal INTEGER NOT NULL,
                    chunk_text TEXT NOT NULL,
                    dimensions INTEGER NOT NULL,
                    vector BLOB NOT NULL,
                    updated_at REAL NOT NULL,
                    PRIMARY KEY (message_id, provider_id, model_id, ordinal)
                );
                CREATE INDEX IF NOT EXISTS mail_embedding_chunks_profile
                    ON mail_embedding_chunks (provider_id, model_id, message_id);
                """)
        }
        migrator.registerMigration("v12-sync-gated-smart-inbox-cache") { database in
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS smart_inbox_classification_cache (
                    message_id TEXT PRIMARY KEY REFERENCES messages(id) ON DELETE CASCADE,
                    source_fingerprint TEXT NOT NULL,
                    category TEXT NOT NULL,
                    provider_id TEXT NOT NULL,
                    model_id TEXT,
                    classified_at REAL NOT NULL,
                    updated_at REAL NOT NULL
                );

                CREATE TABLE IF NOT EXISTS account_sync_readiness (
                    account_id TEXT PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
                    state TEXT NOT NULL,
                    sync_job_id TEXT NOT NULL,
                    updated_at REAL NOT NULL
                );
                """)
        }
        migrator.registerMigration("v13-durable-smart-inbox-preparation") { database in
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS smart_inbox_work_preparations (
                    job_id TEXT PRIMARY KEY REFERENCES durable_jobs(id) ON DELETE CASCADE,
                    prepared_at REAL NOT NULL
                );

                INSERT OR IGNORE INTO smart_inbox_work_preparations (job_id, prepared_at)
                SELECT id, updated_at
                FROM durable_jobs
                WHERE progress_label = 'Smart Inbox' AND progress_total IS NOT NULL;

                INSERT OR IGNORE INTO smart_inbox_work_preparations (job_id, prepared_at)
                SELECT job_id, MIN(updated_at)
                FROM smart_inbox_work_items
                GROUP BY job_id;
                """)
        }
        migrator.registerMigration("v14-sync-scope-readiness") { database in
            try Self.addColumnIfMissing(
                database: database,
                table: "account_sync_readiness",
                column: "scope_fingerprint",
                definition: "TEXT"
            )
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS sync_job_scopes (
                    job_id TEXT PRIMARY KEY REFERENCES durable_jobs(id) ON DELETE CASCADE,
                    scope_fingerprint TEXT NOT NULL,
                    mailbox_paths_json TEXT NOT NULL,
                    recent_message_limit INTEGER NOT NULL,
                    download_complete_history INTEGER NOT NULL,
                    incremental_only INTEGER NOT NULL,
                    establishes_readiness INTEGER NOT NULL
                );
                """)
        }
        migrator.registerMigration("v12-structured-mail-search") { database in
            try Self.addColumnIfMissing(
                database: database,
                table: "messages",
                column: "account_id",
                definition: "TEXT"
            )
            try database.execute(sql: """
                UPDATE messages
                SET account_id = (
                    SELECT MIN(mm.account_id)
                    FROM mailbox_messages mm
                    WHERE mm.message_id = messages.id
                )
                WHERE NULLIF(account_id, '') IS NULL
                  AND EXISTS (
                    SELECT 1 FROM mailbox_messages mm WHERE mm.message_id = messages.id
                  );

                UPDATE messages
                SET account_id = (
                    SELECT t.account_id FROM threads t WHERE t.id = messages.thread_id LIMIT 1
                )
                WHERE NULLIF(account_id, '') IS NULL
                  AND EXISTS (
                    SELECT 1 FROM threads t WHERE t.id = messages.thread_id
                  );

                """)
            try SQLiteMailSearchSchema.upgradeLegacySenderProjection(database)
        }
        migrator.registerMigration("v15-durable-desired-seen") { database in
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS message_seen_intents (
                    message_id TEXT PRIMARY KEY REFERENCES messages(id) ON DELETE CASCADE,
                    desired_seen INTEGER NOT NULL CHECK (desired_seen IN (0, 1)),
                    updated_at REAL NOT NULL
                );
                """)
            let legacyJobs = try Row.fetchAll(
                database,
                sql: """
                    SELECT payload_json, updated_at
                    FROM durable_jobs
                    WHERE kind = 'mailbox-flag'
                      AND state IN ('queued', 'running', 'paused', 'failed')
                    ORDER BY created_at, rowid
                    """
            )
            for row in legacyJobs {
                guard let input = try? JSONDecoder().decode(
                    PlainpostMailboxFlagInput.self,
                    from: Data((row["payload_json"] as String).utf8)
                ) else { continue }
                try database.execute(
                    sql: """
                        INSERT INTO message_seen_intents (message_id, desired_seen, updated_at)
                        SELECT ?, ?, ? WHERE EXISTS (SELECT 1 FROM messages WHERE id = ?)
                        ON CONFLICT(message_id) DO UPDATE SET
                            desired_seen = excluded.desired_seen,
                            updated_at = excluded.updated_at
                        """,
                    arguments: [
                        input.messageID.rawValue,
                        input.desiredSeen ? 1 : 0,
                        row["updated_at"] as Double,
                        input.messageID.rawValue,
                    ]
                )
            }
            try database.execute(sql: """
                UPDATE messages
                SET is_seen = (
                    SELECT desired_seen FROM message_seen_intents
                    WHERE message_id = messages.id
                )
                WHERE id IN (SELECT message_id FROM message_seen_intents)
                """)
        }
        migrator.registerMigration("v16-mailbox-list-paging-indexes") { database in
            try database.execute(sql: """
                CREATE INDEX IF NOT EXISTS messages_mailbox_list_page
                    ON messages (sent_at DESC, id DESC)
                    WHERE is_deleted = 0;
                CREATE INDEX IF NOT EXISTS mailbox_messages_message_path
                    ON mailbox_messages (message_id, mailbox_path COLLATE NOCASE);
                """)
        }
        migrator.registerMigration("v17-device-compose-reviews") { database in
            try database.execute(sql: """
                CREATE TABLE device_send_reviews (
                    review_id TEXT PRIMARY KEY NOT NULL,
                    device_id TEXT NOT NULL,
                    draft_id TEXT NOT NULL,
                    draft_hash TEXT NOT NULL,
                    risk_flags_json TEXT NOT NULL,
                    recipient_count INTEGER NOT NULL,
                    attachment_count INTEGER NOT NULL,
                    requires_local_authentication INTEGER NOT NULL,
                    expires_at REAL NOT NULL,
                    committed_send_id TEXT,
                    created_at REAL NOT NULL
                );
                CREATE UNIQUE INDEX device_send_review_commit
                    ON device_send_reviews(device_id, committed_send_id)
                    WHERE committed_send_id IS NOT NULL;

                CREATE TABLE device_compose_mutation_receipts (
                    device_id TEXT NOT NULL,
                    idempotency_key TEXT NOT NULL,
                    method TEXT NOT NULL,
                    request_hash TEXT NOT NULL,
                    state TEXT NOT NULL CHECK (state IN ('in-flight', 'completed')),
                    response_json TEXT,
                    created_at REAL NOT NULL,
                    updated_at REAL NOT NULL,
                    PRIMARY KEY (device_id, idempotency_key)
                );
                """)
        }
        migrator.registerMigration("v18-body-free-device-compose-receipts") { database in
            try Self.sanitizeLegacyDeviceComposeMutationReceipts(database)
        }
        migrator.registerMigration("v19-encrypted-device-compose-recovery") { database in
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS device_compose_mutation_recovery_payloads (
                    device_id TEXT NOT NULL,
                    idempotency_key TEXT NOT NULL,
                    version INTEGER NOT NULL,
                    ciphertext BLOB NOT NULL,
                    created_at REAL NOT NULL,
                    PRIMARY KEY (device_id, idempotency_key),
                    FOREIGN KEY (device_id, idempotency_key)
                        REFERENCES device_compose_mutation_receipts(device_id, idempotency_key)
                        ON DELETE CASCADE
                );
                """)
        }
        migrator.registerMigration("v20-device-projection-history") { database in
            try database.execute(sql: """
                CREATE TABLE device_projection_head (
                    singleton INTEGER PRIMARY KEY NOT NULL CHECK (singleton = 1),
                    revision INTEGER NOT NULL,
                    cursor TEXT NOT NULL UNIQUE,
                    payload_hash TEXT NOT NULL,
                    payload_json TEXT NOT NULL,
                    created_at REAL NOT NULL
                );

                CREATE TABLE device_projection_history (
                    revision INTEGER PRIMARY KEY NOT NULL,
                    cursor TEXT NOT NULL UNIQUE,
                    payload_hash TEXT NOT NULL,
                    payload_json TEXT NOT NULL,
                    created_at REAL NOT NULL
                );
                """)
        }
        migrator.registerMigration("v21-device-projection-cursor-windows") { database in
            try database.execute(sql: """
                ALTER TABLE device_projection_head
                    ADD COLUMN source_generation INTEGER NOT NULL DEFAULT 0;

                CREATE TABLE device_projection_source_generation (
                    singleton INTEGER PRIMARY KEY NOT NULL CHECK (singleton = 1),
                    generation INTEGER NOT NULL
                );
                INSERT INTO device_projection_source_generation(singleton, generation)
                    VALUES (1, 0);

                ALTER TABLE device_projection_history
                    RENAME TO device_projection_history_v20;

                CREATE TABLE device_projection_history (
                    cursor TEXT PRIMARY KEY NOT NULL,
                    revision INTEGER NOT NULL,
                    page_size INTEGER NOT NULL CHECK (page_size BETWEEN 1 AND 500),
                    payload_hash TEXT NOT NULL,
                    payload_json TEXT NOT NULL,
                    created_at REAL NOT NULL
                );

                INSERT INTO device_projection_history (
                    cursor, revision, page_size, payload_hash, payload_json, created_at
                )
                SELECT cursor, revision, 500, payload_hash, payload_json, created_at
                FROM device_projection_history_v20;

                DROP TABLE device_projection_history_v20;

                CREATE INDEX device_projection_history_revision
                    ON device_projection_history(revision DESC, page_size, created_at DESC);

                CREATE TRIGGER device_projection_accounts_insert
                AFTER INSERT ON accounts BEGIN
                    UPDATE device_projection_source_generation
                    SET generation = generation + 1 WHERE singleton = 1;
                END;
                CREATE TRIGGER device_projection_accounts_update
                AFTER UPDATE ON accounts BEGIN
                    UPDATE device_projection_source_generation
                    SET generation = generation + 1 WHERE singleton = 1;
                END;
                CREATE TRIGGER device_projection_accounts_delete
                AFTER DELETE ON accounts BEGIN
                    UPDATE device_projection_source_generation
                    SET generation = generation + 1 WHERE singleton = 1;
                END;

                CREATE TRIGGER device_projection_mailboxes_insert
                AFTER INSERT ON mailboxes BEGIN
                    UPDATE device_projection_source_generation
                    SET generation = generation + 1 WHERE singleton = 1;
                END;
                CREATE TRIGGER device_projection_mailboxes_update
                AFTER UPDATE ON mailboxes BEGIN
                    UPDATE device_projection_source_generation
                    SET generation = generation + 1 WHERE singleton = 1;
                END;
                CREATE TRIGGER device_projection_mailboxes_delete
                AFTER DELETE ON mailboxes BEGIN
                    UPDATE device_projection_source_generation
                    SET generation = generation + 1 WHERE singleton = 1;
                END;

                CREATE TRIGGER device_projection_threads_insert
                AFTER INSERT ON threads BEGIN
                    UPDATE device_projection_source_generation
                    SET generation = generation + 1 WHERE singleton = 1;
                END;
                CREATE TRIGGER device_projection_threads_update
                AFTER UPDATE ON threads BEGIN
                    UPDATE device_projection_source_generation
                    SET generation = generation + 1 WHERE singleton = 1;
                END;
                CREATE TRIGGER device_projection_threads_delete
                AFTER DELETE ON threads BEGIN
                    UPDATE device_projection_source_generation
                    SET generation = generation + 1 WHERE singleton = 1;
                END;

                CREATE TRIGGER device_projection_messages_insert
                AFTER INSERT ON messages BEGIN
                    UPDATE device_projection_source_generation
                    SET generation = generation + 1 WHERE singleton = 1;
                END;
                CREATE TRIGGER device_projection_messages_update
                AFTER UPDATE ON messages BEGIN
                    UPDATE device_projection_source_generation
                    SET generation = generation + 1 WHERE singleton = 1;
                END;
                CREATE TRIGGER device_projection_messages_delete
                AFTER DELETE ON messages BEGIN
                    UPDATE device_projection_source_generation
                    SET generation = generation + 1 WHERE singleton = 1;
                END;
                """)
        }
        migrator.registerMigration("v22-repair-message-search-metadata") { database in
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS message_search_metadata (
                    message_id TEXT PRIMARY KEY,
                    from_value TEXT NOT NULL DEFAULT '',
                    to_value TEXT NOT NULL DEFAULT '',
                    cc_value TEXT NOT NULL DEFAULT '',
                    bcc_value TEXT NOT NULL DEFAULT '',
                    subject TEXT NOT NULL DEFAULT '',
                    body_text TEXT NOT NULL DEFAULT '',
                    attachment_filenames TEXT NOT NULL DEFAULT '',
                    message_identifiers TEXT NOT NULL DEFAULT '',
                    mailbox_path TEXT NOT NULL DEFAULT '',
                    labels TEXT NOT NULL DEFAULT ''
                );
                CREATE VIRTUAL TABLE IF NOT EXISTS message_fts USING fts5(
                    message_id UNINDEXED,
                    from_value,
                    to_value,
                    cc_value,
                    bcc_value,
                    subject,
                    body_text,
                    attachment_filenames,
                    message_identifiers,
                    mailbox_path,
                    labels,
                    tokenize = 'unicode61 remove_diacritics 2'
                );

                INSERT OR IGNORE INTO message_search_metadata (
                    message_id, from_value, subject, body_text, mailbox_path, labels
                )
                SELECT id, from_email, subject, body_text, mailbox_path, labels_json FROM messages;

                DELETE FROM message_fts;
                INSERT INTO message_fts (
                    message_id, from_value, to_value, cc_value, bcc_value, subject, body_text,
                    attachment_filenames, message_identifiers, mailbox_path, labels
                )
                SELECT message_id, from_value, to_value, cc_value, bcc_value, subject, body_text,
                    attachment_filenames, message_identifiers, mailbox_path, labels
                FROM message_search_metadata;
                """)
        }
        migrator.registerMigration("v23-account-scoped-mail-rules") { database in
            try database.execute(sql: """
                CREATE TABLE mail_rules (
                    id TEXT PRIMARY KEY NOT NULL,
                    name TEXT NOT NULL,
                    is_enabled INTEGER NOT NULL CHECK (is_enabled IN (0, 1)),
                    scope_account_id TEXT REFERENCES accounts(id) ON DELETE CASCADE,
                    created_at REAL NOT NULL,
                    updated_at REAL NOT NULL
                );
                CREATE INDEX mail_rules_scope
                    ON mail_rules(scope_account_id, is_enabled, updated_at);

                CREATE TABLE mail_rule_conditions (
                    id TEXT PRIMARY KEY NOT NULL,
                    rule_id TEXT NOT NULL REFERENCES mail_rules(id) ON DELETE CASCADE,
                    ordinal INTEGER NOT NULL,
                    field TEXT NOT NULL,
                    operator TEXT NOT NULL,
                    value TEXT NOT NULL,
                    UNIQUE(rule_id, ordinal)
                );

                CREATE TABLE mail_rule_actions (
                    rule_id TEXT NOT NULL REFERENCES mail_rules(id) ON DELETE CASCADE,
                    action TEXT NOT NULL,
                    PRIMARY KEY(rule_id, action)
                );
                """)
        }
        migrator.registerMigration("v24-mail-rule-actions") { database in
            try database.execute(sql: """
                CREATE TABLE mail_rule_message_actions (
                    message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
                    account_id TEXT NOT NULL,
                    action TEXT NOT NULL,
                    source_rule_ids_json TEXT NOT NULL,
                    created_at REAL NOT NULL,
                    PRIMARY KEY(message_id, action)
                );
                CREATE INDEX mail_rule_message_actions_account
                    ON mail_rule_message_actions(account_id, action);
                """)
        }
        migrator.registerMigration("v25-mail-rule-runs") { database in
            try database.execute(sql: """
                CREATE TABLE mail_rule_runs (
                    id TEXT PRIMARY KEY NOT NULL,
                    rule_id TEXT NOT NULL,
                    created_at REAL NOT NULL,
                    total_items INTEGER NOT NULL,
                    enqueued_items INTEGER NOT NULL DEFAULT 0
                );
                CREATE TABLE mail_rule_run_items (
                    run_id TEXT NOT NULL REFERENCES mail_rule_runs(id) ON DELETE CASCADE,
                    ordinal INTEGER NOT NULL,
                    message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
                    account_id TEXT NOT NULL,
                    actions_json TEXT NOT NULL,
                    job_ids_json TEXT NOT NULL DEFAULT '[]',
                    state TEXT NOT NULL,
                    error_message TEXT,
                    PRIMARY KEY(run_id, ordinal)
                );
                """)
        }
        migrator.registerMigration("v26_smart_inbox_triage") { database in
            try Self.addColumnIfMissing(database: database, table: "messages", column: "smart_priority", definition: "TEXT NOT NULL DEFAULT 'normal'")
            try Self.addColumnIfMissing(database: database, table: "messages", column: "smart_requires_action", definition: "INTEGER NOT NULL DEFAULT 0")
            try Self.addColumnIfMissing(database: database, table: "messages", column: "smart_confidence", definition: "REAL")
            try Self.addColumnIfMissing(database: database, table: "smart_inbox_work_items", column: "priority", definition: "TEXT")
            try Self.addColumnIfMissing(database: database, table: "smart_inbox_work_items", column: "requires_action", definition: "INTEGER")
            try Self.addColumnIfMissing(database: database, table: "smart_inbox_work_items", column: "confidence", definition: "REAL")
            try Self.addColumnIfMissing(database: database, table: "smart_inbox_classification_cache", column: "priority", definition: "TEXT NOT NULL DEFAULT 'normal'")
            try Self.addColumnIfMissing(database: database, table: "smart_inbox_classification_cache", column: "requires_action", definition: "INTEGER NOT NULL DEFAULT 0")
            try Self.addColumnIfMissing(database: database, table: "smart_inbox_classification_cache", column: "confidence", definition: "REAL")
            try Self.createSmartInboxBatchProfilesTable(database)
        }
        migrator.registerMigration("v26-device-projection-pages") { database in
            try database.execute(sql: """
                CREATE TABLE device_projection_pages (
                    token TEXT PRIMARY KEY,
                    base_cursor TEXT NOT NULL REFERENCES device_projection_history(cursor) ON DELETE CASCADE,
                    device_id TEXT NOT NULL,
                    page_size INTEGER NOT NULL CHECK(page_size BETWEEN 1 AND 500),
                    page_start_index INTEGER NOT NULL CHECK(page_start_index > 0),
                    next_token TEXT,
                    created_at REAL NOT NULL,
                    UNIQUE(base_cursor, device_id, page_size, page_start_index)
                );
                CREATE INDEX device_projection_pages_lookup
                    ON device_projection_pages(base_cursor, device_id, page_size, page_start_index);
                """)
        }
        migrator.registerMigration("v27-smart-inbox-labels") { database in
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS mail_labels (
                    id TEXT PRIMARY KEY NOT NULL,
                    title TEXT NOT NULL,
                    normalized_title TEXT NOT NULL,
                    description TEXT NOT NULL DEFAULT '',
                    smart_inbox_enabled INTEGER NOT NULL DEFAULT 0,
                    scope_account_id TEXT REFERENCES accounts(id) ON DELETE CASCADE,
                    created_at REAL NOT NULL,
                    updated_at REAL NOT NULL
                );
                CREATE INDEX IF NOT EXISTS mail_labels_scope_title_idx
                    ON mail_labels(scope_account_id, normalized_title);

                CREATE TABLE IF NOT EXISTS message_label_assignments (
                    message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
                    label_id TEXT NOT NULL REFERENCES mail_labels(id) ON DELETE CASCADE,
                    source_kind TEXT NOT NULL CHECK(source_kind IN ('user', 'rule', 'smartInbox')),
                    source_id TEXT NOT NULL DEFAULT '',
                    created_at REAL NOT NULL,
                    PRIMARY KEY(message_id, label_id, source_kind, source_id)
                );
                CREATE INDEX IF NOT EXISTS message_label_assignments_label_idx
                    ON message_label_assignments(label_id, message_id);

                CREATE TABLE IF NOT EXISTS message_label_exclusions (
                    message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
                    label_id TEXT NOT NULL REFERENCES mail_labels(id) ON DELETE CASCADE,
                    created_at REAL NOT NULL,
                    PRIMARY KEY(message_id, label_id)
                );

                CREATE TABLE IF NOT EXISTS mail_rule_label_actions (
                    rule_id TEXT NOT NULL REFERENCES mail_rules(id) ON DELETE CASCADE,
                    label_id TEXT NOT NULL REFERENCES mail_labels(id) ON DELETE CASCADE,
                    ordinal INTEGER NOT NULL,
                    PRIMARY KEY(rule_id, label_id)
                );

                CREATE TABLE IF NOT EXISTS smart_inbox_label_catalog_snapshots (
                    job_id TEXT PRIMARY KEY NOT NULL REFERENCES durable_jobs(id) ON DELETE CASCADE,
                    catalog_fingerprint TEXT NOT NULL,
                    labels_json TEXT NOT NULL,
                    created_at REAL NOT NULL
                );
                """)
            try Self.addColumnIfMissing(
                database: database,
                table: "smart_inbox_work_items",
                column: "label_matches_json",
                definition: "TEXT NOT NULL DEFAULT '[]'"
            )
            try Self.addColumnIfMissing(
                database: database,
                table: "smart_inbox_work_items",
                column: "catalog_fingerprint",
                definition: "TEXT NOT NULL DEFAULT ''"
            )
            try Self.addColumnIfMissing(
                database: database,
                table: "smart_inbox_classification_cache",
                column: "label_matches_json",
                definition: "TEXT NOT NULL DEFAULT '[]'"
            )
            try Self.addColumnIfMissing(
                database: database,
                table: "smart_inbox_classification_cache",
                column: "catalog_fingerprint",
                definition: "TEXT NOT NULL DEFAULT ''"
            )
            try Self.addColumnIfMissing(
                database: database,
                table: "smart_inbox_work_items",
                column: "classifier_discriminator",
                definition: "TEXT NOT NULL DEFAULT ''"
            )
            try Self.addColumnIfMissing(
                database: database,
                table: "smart_inbox_work_items",
                column: "provider_id",
                definition: "TEXT NOT NULL DEFAULT ''"
            )
            try Self.addColumnIfMissing(
                database: database,
                table: "smart_inbox_work_items",
                column: "model_id",
                definition: "TEXT"
            )
            try Self.addColumnIfMissing(
                database: database,
                table: "smart_inbox_work_items",
                column: "writes_enriched_projection",
                definition: "INTEGER NOT NULL DEFAULT 1"
            )
            try Self.addColumnIfMissing(
                database: database,
                table: "smart_inbox_work_items",
                column: "was_updated",
                definition: "INTEGER"
            )
            try Self.backfillLegacyMailLabels(database)
        }
        migrator.registerMigration("v28-smart-inbox-label-runtime") { database in
            // Task 6 extends work-item state after the v27 schema landed. Keep
            // this idempotent so databases that already recorded v27 receive
            // the runtime columns while fresh databases remain unchanged.
            try Self.addColumnIfMissing(
                database: database,
                table: "smart_inbox_work_items",
                column: "classifier_discriminator",
                definition: "TEXT NOT NULL DEFAULT ''"
            )
            try Self.addColumnIfMissing(
                database: database,
                table: "smart_inbox_work_items",
                column: "provider_id",
                definition: "TEXT NOT NULL DEFAULT ''"
            )
            try Self.addColumnIfMissing(
                database: database,
                table: "smart_inbox_work_items",
                column: "model_id",
                definition: "TEXT"
            )
            try Self.addColumnIfMissing(
                database: database,
                table: "smart_inbox_work_items",
                column: "writes_enriched_projection",
                definition: "INTEGER NOT NULL DEFAULT 1"
            )
            try Self.addColumnIfMissing(
                database: database,
                table: "smart_inbox_work_items",
                column: "was_updated",
                definition: "INTEGER"
            )
            let activeRows = try Row.fetchAll(
                database,
                sql: """
                    SELECT id, payload_json, state, cancellation_requested
                    FROM durable_jobs
                    WHERE kind = 'ai-operation' AND state IN ('queued', 'running', 'paused')
                    ORDER BY created_at, id
                    """
            )
            let now = Date().timeIntervalSince1970
            for row in activeRows {
                guard let input = try? JSONDecoder().decode(
                    PlainpostAIOperationInput.self,
                    from: Data((row["payload_json"] as String).utf8)
                ), input.operation == .recategorizeInbox else {
                    continue
                }
                let jobID: String = row["id"]
                let prepared = try Bool.fetchOne(
                    database,
                    sql: """
                        SELECT EXISTS(
                            SELECT 1 FROM smart_inbox_work_preparations WHERE job_id = ?
                        )
                        """,
                    arguments: [jobID]
                ) ?? false
                let workCount = try Int.fetchOne(
                    database,
                    sql: "SELECT COUNT(*) FROM smart_inbox_work_items WHERE job_id = ?",
                    arguments: [jobID]
                ) ?? 0
                guard prepared || workCount > 0 else { continue }
                let snapshotExists = try Bool.fetchOne(
                    database,
                    sql: """
                        SELECT EXISTS(
                            SELECT 1
                            FROM smart_inbox_label_catalog_snapshots
                            WHERE job_id = ? AND NULLIF(catalog_fingerprint, '') IS NOT NULL
                        )
                        """,
                    arguments: [jobID]
                ) ?? false
                let emptyCatalogWorkCount = try Int.fetchOne(
                    database,
                    sql: """
                        SELECT COUNT(*)
                        FROM smart_inbox_work_items
                        WHERE job_id = ? AND NULLIF(catalog_fingerprint, '') IS NULL
                        """,
                    arguments: [jobID]
                ) ?? 0
                guard !snapshotExists || emptyCatalogWorkCount > 0 else { continue }

                try database.execute(
                    sql: "DELETE FROM smart_inbox_work_items WHERE job_id = ?",
                    arguments: [jobID]
                )
                try database.execute(
                    sql: "DELETE FROM smart_inbox_work_preparations WHERE job_id = ?",
                    arguments: [jobID]
                )
                try database.execute(
                    sql: "DELETE FROM smart_inbox_label_catalog_snapshots WHERE job_id = ?",
                    arguments: [jobID]
                )
                let priorState: String = row["state"]
                let cancellationRequested: Bool = row["cancellation_requested"]
                let migratedState = cancellationRequested ? "cancelled" : "queued"
                try database.execute(
                    sql: """
                        UPDATE durable_jobs
                        SET state = ?,
                            attempt = CASE
                                WHEN ? = 'queued' AND ? IN ('running', 'paused')
                                    THEN MAX(0, attempt - 1)
                                ELSE attempt
                            END,
                            available_at = MIN(available_at, ?),
                            lease_token = NULL,
                            lease_expires_at = NULL,
                            pause_reason = NULL,
                            progress_current = NULL,
                            progress_total = NULL,
                            progress_phase = NULL,
                            progress_label = NULL,
                            error_code = NULL,
                            error_message = NULL,
                            result_artifact_id = NULL,
                            updated_at = ?
                        WHERE id = ?
                        """,
                    arguments: [
                        migratedState,
                        migratedState,
                        priorState,
                        now,
                        now,
                        jobID,
                    ]
                )
            }
        }
        migrator.registerMigration("v29-smart-inbox-completion-audit-marker") { database in
            try Self.addColumnIfMissing(
                database: database,
                table: "durable_jobs",
                column: "smart_inbox_completion_audit_recorded",
                definition: "INTEGER NOT NULL DEFAULT 0"
            )
            let terminalRows = try Row.fetchAll(
                database,
                sql: """
                    SELECT id, payload_json FROM durable_jobs
                    WHERE kind = 'ai-operation'
                      AND state IN ('completed', 'failed', 'cancelled')
                    ORDER BY id
                    """
            )
            for row in terminalRows {
                guard let input = try? JSONDecoder().decode(
                    PlainpostAIOperationInput.self,
                    from: Data((row["payload_json"] as String).utf8)
                ),
                input.operation == .recategorizeInbox,
                input.smartInboxRunMode == .rerunAll else {
                    continue
                }
                try database.execute(
                    sql: """
                        UPDATE durable_jobs
                        SET smart_inbox_completion_audit_recorded = 1
                        WHERE id = ?
                        """,
                    arguments: [row["id"] as String]
                )
            }
        }
        migrator.registerMigration("v30-smart-inbox-user-pause") { database in
            try Self.addColumnIfMissing(
                database: database,
                table: "durable_jobs",
                column: "pause_requested",
                definition: "INTEGER NOT NULL DEFAULT 0"
            )
        }
        migrator.registerMigration("v31-smart-inbox-pause-attempt-credit") { database in
            try Self.addColumnIfMissing(
                database: database,
                table: "durable_jobs",
                column: "pause_attempt_credit",
                definition: "INTEGER NOT NULL DEFAULT 0"
            )
        }
        migrator.registerMigration("v32-unified-local-mail-search") { database in
            try SQLiteMailSearchSchema.migrateV22(database)
        }
        migrator.registerMigration("v33-search-attachment-mime-metadata") { database in
            try SQLiteMailSearchSchema.migrateV23(database)
        }
        migrator.registerMigration("v34-credential-ciphertexts") { database in
            try database.execute(sql: """
                CREATE TABLE credential_ciphertexts (
                    record_key TEXT PRIMARY KEY,
                    version INTEGER NOT NULL,
                    combined BLOB NOT NULL,
                    created_at TEXT NOT NULL,
                    updated_at TEXT NOT NULL
                );
                """)
        }
        migrator.registerMigration("v35-device-smart-inbox-projection") { database in
            try database.execute(sql: """
                CREATE INDEX IF NOT EXISTS messages_device_smart_inbox_projection
                    ON messages (smart_requires_action DESC, sent_at DESC, id)
                    WHERE is_deleted = 0;
                """)
        }
        migrator.registerMigration("v36-device-approval-queue") { database in
            try database.execute(sql: """
                CREATE INDEX IF NOT EXISTS send_requests_device_approval_queue
                    ON send_requests (
                        json_extract(payload_json, '$.status'),
                        json_extract(payload_json, '$.expiresAt'),
                        id
                    );
                """)
        }
        migrator.registerMigration("v37-incoming-message-attachments") { database in
            try database.execute(sql: """
                CREATE TABLE incoming_message_attachments (
                    message_id TEXT NOT NULL
                        REFERENCES messages(id) ON DELETE CASCADE,
                    part_path TEXT NOT NULL,
                    ordinal INTEGER NOT NULL,
                    filename TEXT NOT NULL,
                    mime_type TEXT,
                    byte_count INTEGER NOT NULL,
                    sha256 TEXT NOT NULL,
                    payload BLOB NOT NULL,
                    PRIMARY KEY (message_id, part_path)
                );
                """)
        }
        migrator.registerMigration("v38-message-translation-cache") { database in
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS message_translations (
                    message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
                    target_language_id TEXT NOT NULL,
                    source_fingerprint TEXT NOT NULL,
                    provider_id TEXT NOT NULL,
                    model_id TEXT NOT NULL,
                    contract_version TEXT NOT NULL,
                    body_kind TEXT NOT NULL,
                    translated_body TEXT NOT NULL,
                    created_at REAL NOT NULL,
                    updated_at REAL NOT NULL,
                    PRIMARY KEY (message_id, target_language_id)
                );

                CREATE TRIGGER IF NOT EXISTS message_translations_delete_on_soft_delete
                AFTER UPDATE OF is_deleted ON messages
                WHEN NEW.is_deleted = 1
                BEGIN
                    DELETE FROM message_translations WHERE message_id = NEW.id;
                END;
                """)
        }
        migrator.registerMigration("v39-durable-job-terminal-sequence") { database in
            try Self.addColumnIfMissing(
                database: database,
                table: "durable_jobs",
                column: "terminal_sequence",
                definition: "INTEGER"
            )
            try database.execute(sql: """
                CREATE TABLE durable_job_terminal_events (
                    sequence INTEGER PRIMARY KEY AUTOINCREMENT,
                    job_id TEXT NOT NULL
                );
                """)
            let terminalJobIDs = try String.fetchAll(
                database,
                sql: """
                    SELECT id FROM durable_jobs
                    WHERE state NOT IN ('queued', 'running', 'paused')
                    ORDER BY updated_at, id
                    """
            )
            for jobID in terminalJobIDs {
                try database.execute(
                    sql: "INSERT INTO durable_job_terminal_events (job_id) VALUES (?)",
                    arguments: [jobID]
                )
                try database.execute(
                    sql: "UPDATE durable_jobs SET terminal_sequence = ? WHERE id = ?",
                    arguments: [database.lastInsertedRowID, jobID]
                )
            }
            try database.execute(sql: """
                CREATE INDEX durable_jobs_terminal_diagnostics
                    ON durable_jobs (terminal_sequence, updated_at DESC, id DESC)
                    WHERE state NOT IN ('queued', 'running', 'paused');

                CREATE TRIGGER durable_jobs_assign_terminal_sequence_after_insert
                AFTER INSERT ON durable_jobs
                WHEN NEW.state NOT IN ('queued', 'running', 'paused')
                BEGIN
                    INSERT INTO durable_job_terminal_events (job_id) VALUES (NEW.id);
                    UPDATE durable_jobs
                    SET terminal_sequence = last_insert_rowid()
                    WHERE id = NEW.id;
                END;

                CREATE TRIGGER durable_jobs_assign_terminal_sequence_after_update
                AFTER UPDATE OF state ON durable_jobs
                WHEN OLD.state IN ('queued', 'running', 'paused')
                  AND NEW.state NOT IN ('queued', 'running', 'paused')
                BEGIN
                    INSERT INTO durable_job_terminal_events (job_id) VALUES (NEW.id);
                    UPDATE durable_jobs
                    SET terminal_sequence = last_insert_rowid()
                    WHERE id = NEW.id;
                END;
                """)
        }
        migrator.registerMigration("v40-durable-job-diagnostics-order-index") { database in
            try database.execute(sql: """
                DROP INDEX IF EXISTS durable_jobs_terminal_diagnostics;
                CREATE INDEX durable_jobs_terminal_diagnostics_order
                    ON durable_jobs (updated_at DESC, id DESC, terminal_sequence)
                    WHERE state NOT IN ('queued', 'running', 'paused');
                """)
        }
        migrator.registerMigration("v41-inbox-sync-reconciliation-generation") { database in
            try Self.addColumnIfMissing(
                database: database,
                table: "sync_job_scopes",
                column: "reconciliation_generation",
                definition: "INTEGER NOT NULL DEFAULT 0"
            )
            let activeSyncRows = try Row.fetchAll(
                database,
                sql: """
                    SELECT id, payload_json FROM durable_jobs
                    WHERE kind IN ('inbox-sync', 'historical-sync')
                      AND state IN ('queued', 'running', 'paused')
                    ORDER BY id
                    """
            )
            for row in activeSyncRows {
                guard let input = try? JSONDecoder().decode(
                    PlainpostInboxSyncInput.self,
                    from: Data((row["payload_json"] as String).utf8)
                ) else {
                    continue
                }
                try Self.ensureSyncJobScope(
                    database: database,
                    jobID: row["id"],
                    input: input
                )
            }
        }
        migrator.registerMigration("v42-smart-inbox-incremental-follow-up-demand") { database in
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS smart_inbox_incremental_follow_up_demands (
                    predecessor_job_id TEXT NOT NULL PRIMARY KEY,
                    successor_job_id TEXT NOT NULL,
                    payload_json TEXT NOT NULL,
                    created_at REAL NOT NULL,
                    FOREIGN KEY(predecessor_job_id) REFERENCES durable_jobs(id) ON DELETE CASCADE
                )
                """)
        }
        migrator.registerMigration("v43-smart-inbox-promoted-successor") { database in
            let demandColumns = try Row.fetchAll(
                database,
                sql: "PRAGMA table_info(smart_inbox_incremental_follow_up_demands)"
            ).map { row in row["name"] as String }
            if !demandColumns.contains("successor_job_id") {
                try database.execute(
                    sql: "ALTER TABLE smart_inbox_incremental_follow_up_demands ADD COLUMN successor_job_id TEXT"
                )
            }
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS smart_inbox_promoted_successors (
                    predecessor_job_id TEXT NOT NULL PRIMARY KEY,
                    successor_job_id TEXT NOT NULL
                )
                """)
        }
        migrator.registerMigration("v44-repair-smart-inbox-follow-up-pairs") { database in
            let now = Date().timeIntervalSince1970
            func canonicalKey(predecessorID: String) -> String {
                "ai:recategorizeInbox:follow-up:\(predecessorID)"
            }
            func repairKeyBase(predecessorID: String, payloadJSON: String) -> String {
                let identity = "\(predecessorID)\u{0}\(payloadJSON)"
                let digest = SHA256.hash(data: Data(identity.utf8))
                    .map { String(format: "%02x", $0) }
                    .joined()
                return "\(canonicalKey(predecessorID: predecessorID)):repair:\(digest)"
            }
            func isAcceptedSuccessorKey(
                _ key: String,
                predecessorID: String,
                payloadJSON: String
            ) -> Bool {
                let canonical = canonicalKey(predecessorID: predecessorID)
                guard key != canonical else { return true }
                let base = repairKeyBase(
                    predecessorID: predecessorID,
                    payloadJSON: payloadJSON
                )
                guard key != base else { return true }
                guard key.hasPrefix("\(base):") else { return false }
                let suffix = key.dropFirst(base.count + 1).utf8
                guard let first = suffix.first, (49...57).contains(first) else {
                    return false
                }
                return suffix.dropFirst().allSatisfy { (48...57).contains($0) }
            }
            func decodesCompatibleFollowUp(_ payloadJSON: String) -> Bool {
                guard let input = try? JSONDecoder().decode(
                    PlainpostAIOperationInput.self,
                    from: Data(payloadJSON.utf8)
                ) else {
                    return false
                }
                return input.operation == .recategorizeInbox
                    && input.smartInboxRunMode == .incremental
                    && input.smartInboxClassifierIdentity != nil
            }
            func isCompatibleUnownedSuccessor(
                _ successorID: String,
                predecessorID: String,
                payloadJSON: String
            ) throws -> Bool {
                guard successorID != predecessorID,
                      decodesCompatibleFollowUp(payloadJSON),
                      let successor = try Row.fetchOne(
                        database,
                        sql: """
                            SELECT kind, payload_json, idempotency_key
                            FROM durable_jobs WHERE id = ?
                            """,
                        arguments: [successorID]
                      ),
                      successor["kind"] as String == PlainpostOperationKind.aiOperation.rawValue,
                      successor["payload_json"] as String == payloadJSON,
                      isAcceptedSuccessorKey(
                        successor["idempotency_key"] as String,
                        predecessorID: predecessorID,
                        payloadJSON: payloadJSON
                      ) else {
                    return false
                }
                return !(try Bool.fetchOne(
                    database,
                    sql: """
                        SELECT EXISTS(
                            SELECT 1
                            FROM smart_inbox_incremental_follow_up_demands
                            WHERE successor_job_id = ? AND predecessor_job_id != ?
                            UNION ALL
                            SELECT 1
                            FROM smart_inbox_promoted_successors
                            WHERE successor_job_id = ? AND predecessor_job_id != ?
                        )
                        """,
                    arguments: [successorID, predecessorID, successorID, predecessorID]
                ) ?? false)
            }
            let demands = try Row.fetchAll(
                database,
                sql: """
                    SELECT predecessor_job_id, successor_job_id, payload_json, created_at
                    FROM smart_inbox_incremental_follow_up_demands
                    ORDER BY created_at, predecessor_job_id
                    """
            )
            for demand in demands {
                let predecessorID: String = demand["predecessor_job_id"]
                guard let predecessorState = try String.fetchOne(
                    database,
                    sql: "SELECT state FROM durable_jobs WHERE id = ?",
                    arguments: [predecessorID]
                ) else {
                    let payloadJSON: String = demand["payload_json"]
                    let expectedKey = canonicalKey(predecessorID: predecessorID)
                    if let successorID: String = demand["successor_job_id"] {
                        try database.execute(
                            sql: """
                                UPDATE durable_jobs
                                SET state = 'cancelled', cancellation_requested = 1,
                                    lease_token = NULL, lease_expires_at = NULL, updated_at = ?
                                WHERE id = ? AND kind = 'ai-operation'
                                  AND idempotency_key = ? AND payload_json = ?
                                  AND pause_reason = 'smart-inbox-follow-up'
                                  AND state IN ('queued', 'running', 'paused')
                                """,
                            arguments: [now, successorID, expectedKey, payloadJSON]
                        )
                    }
                    try database.execute(
                        sql: "DELETE FROM smart_inbox_incremental_follow_up_demands WHERE predecessor_job_id = ?",
                        arguments: [predecessorID]
                    )
                    try database.execute(
                        sql: "DELETE FROM smart_inbox_promoted_successors WHERE predecessor_job_id = ?",
                        arguments: [predecessorID]
                    )
                    continue
                }
                let payloadJSON: String = demand["payload_json"]
                let recordedSuccessorID: String? = demand["successor_job_id"]
                guard decodesCompatibleFollowUp(payloadJSON) else {
                    if let recordedSuccessorID,
                       let reserved = try Row.fetchOne(
                        database,
                        sql: "SELECT idempotency_key FROM durable_jobs WHERE id = ?",
                        arguments: [recordedSuccessorID]
                       ) {
                        let reservedKey: String = reserved["idempotency_key"]
                        if isAcceptedSuccessorKey(
                            reservedKey,
                            predecessorID: predecessorID,
                            payloadJSON: payloadJSON
                        ) {
                            try database.execute(
                                sql: """
                                    UPDATE durable_jobs
                                    SET state = 'cancelled', cancellation_requested = 1,
                                        lease_token = NULL, lease_expires_at = NULL, updated_at = ?
                                    WHERE id = ? AND kind = 'ai-operation' AND payload_json = ?
                                      AND pause_reason = 'smart-inbox-follow-up'
                                      AND idempotency_key = ?
                                      AND state IN ('queued', 'running', 'paused')
                                    """,
                                arguments: [
                                    now,
                                    recordedSuccessorID,
                                    payloadJSON,
                                    reservedKey,
                                ]
                            )
                        }
                    }
                    try database.execute(
                        sql: "DELETE FROM smart_inbox_incremental_follow_up_demands WHERE predecessor_job_id = ?",
                        arguments: [predecessorID]
                    )
                    try database.execute(
                        sql: "DELETE FROM smart_inbox_promoted_successors WHERE predecessor_job_id = ?",
                        arguments: [predecessorID]
                    )
                    continue
                }
                let successorID: String
                if let recordedSuccessorID,
                   try isCompatibleUnownedSuccessor(
                    recordedSuccessorID,
                    predecessorID: predecessorID,
                    payloadJSON: payloadJSON
                   ) {
                    successorID = recordedSuccessorID
                } else if let existingID = try String.fetchOne(
                    database,
                    sql: "SELECT id FROM durable_jobs WHERE idempotency_key = ?",
                    arguments: [canonicalKey(predecessorID: predecessorID)]
                ), try isCompatibleUnownedSuccessor(
                    existingID,
                    predecessorID: predecessorID,
                    payloadJSON: payloadJSON
                ) {
                    successorID = existingID
                } else {
                    let canonical = canonicalKey(predecessorID: predecessorID)
                    let canonicalOccupied = try Bool.fetchOne(
                        database,
                        sql: "SELECT EXISTS(SELECT 1 FROM durable_jobs WHERE idempotency_key = ?)",
                        arguments: [canonical]
                    ) ?? false
                    let materialization: (id: String, key: String, needsInsert: Bool)
                    if canonicalOccupied {
                        let base = repairKeyBase(
                            predecessorID: predecessorID,
                            payloadJSON: payloadJSON
                        )
                        materialization = try {
                            var suffix = 0
                            while true {
                                let candidateKey = suffix == 0 ? base : "\(base):\(suffix)"
                                if let candidateID = try String.fetchOne(
                                    database,
                                    sql: "SELECT id FROM durable_jobs WHERE idempotency_key = ?",
                                    arguments: [candidateKey]
                                ) {
                                    if try isCompatibleUnownedSuccessor(
                                        candidateID,
                                        predecessorID: predecessorID,
                                        payloadJSON: payloadJSON
                                    ) {
                                        return (candidateID, candidateKey, false)
                                    }
                                    suffix += 1
                                    continue
                                }
                                return (
                                    "job_\(UUID().uuidString.lowercased())",
                                    candidateKey,
                                    true
                                )
                            }
                        }()
                    } else {
                        materialization = (
                            "job_\(UUID().uuidString.lowercased())",
                            canonical,
                            true
                        )
                    }
                    successorID = materialization.id
                    if materialization.needsInsert {
                        let priority = (try? JSONDecoder().decode(
                            PlainpostAIOperationInput.self,
                            from: Data(payloadJSON.utf8)
                        ).operation.priority) ?? 10
                        try database.execute(
                            sql: """
                                INSERT INTO durable_jobs (
                                    id, kind, payload_json, state, priority, available_at,
                                    attempt, max_attempts, cancellation_requested,
                                    idempotency_key, created_at, updated_at,
                                    pause_reason, progress_phase
                                ) VALUES (?, 'ai-operation', ?, 'paused', ?, ?, 0, 5, 0, ?, ?, ?,
                                    'smart-inbox-follow-up', 'paused')
                                """,
                            arguments: [
                                successorID,
                                payloadJSON,
                                priority,
                                now,
                                materialization.key,
                                now,
                                now,
                            ]
                        )
                        try database.execute(
                            sql: """
                                INSERT OR IGNORE INTO smart_inbox_label_catalog_snapshots (
                                    job_id, catalog_fingerprint, labels_json, created_at
                                )
                                SELECT ?, catalog_fingerprint, labels_json, created_at
                                FROM smart_inbox_label_catalog_snapshots
                                WHERE job_id = ?
                                """,
                            arguments: [successorID, predecessorID]
                        )
                    }
                }
                try database.execute(
                    sql: """
                        UPDATE smart_inbox_incremental_follow_up_demands
                        SET successor_job_id = ?
                        WHERE predecessor_job_id = ?
                        """,
                    arguments: [successorID, predecessorID]
                )
                if ["completed", "failed"].contains(predecessorState) {
                    try database.execute(
                        sql: """
                            UPDATE durable_jobs
                            SET state = 'queued', cancellation_requested = 0,
                                pause_reason = NULL, progress_phase = 'queued',
                                error_code = NULL, error_message = NULL,
                                lease_token = NULL, lease_expires_at = NULL,
                                available_at = ?, updated_at = ?
                            WHERE id = ? AND state != 'completed'
                            """,
                        arguments: [now, now, successorID]
                    )
                    try database.execute(
                        sql: """
                            INSERT INTO smart_inbox_promoted_successors (
                                predecessor_job_id, successor_job_id
                            ) VALUES (?, ?)
                            ON CONFLICT(predecessor_job_id) DO UPDATE SET
                                successor_job_id = excluded.successor_job_id
                            """,
                        arguments: [predecessorID, successorID]
                    )
                    try database.execute(
                        sql: "DELETE FROM smart_inbox_incremental_follow_up_demands WHERE predecessor_job_id = ?",
                        arguments: [predecessorID]
                    )
                } else if ["cancelled", "delivery-uncertain"].contains(predecessorState) {
                    try database.execute(
                        sql: """
                            UPDATE durable_jobs
                            SET state = 'cancelled', cancellation_requested = 1,
                                lease_token = NULL, lease_expires_at = NULL, updated_at = ?
                            WHERE id = ? AND state IN ('queued', 'running', 'paused')
                            """,
                        arguments: [now, successorID]
                    )
                    try database.execute(
                        sql: "DELETE FROM smart_inbox_incremental_follow_up_demands WHERE predecessor_job_id = ?",
                        arguments: [predecessorID]
                    )
                    try database.execute(
                        sql: "DELETE FROM smart_inbox_promoted_successors WHERE predecessor_job_id = ?",
                        arguments: [predecessorID]
                    )
                } else {
                    try database.execute(
                        sql: """
                            UPDATE durable_jobs
                            SET state = 'paused', cancellation_requested = 0,
                                pause_requested = 0,
                                pause_reason = 'smart-inbox-follow-up',
                                progress_phase = 'paused',
                                error_code = NULL, error_message = NULL,
                                lease_token = NULL, lease_expires_at = NULL,
                                updated_at = ?
                            WHERE id = ?
                            """,
                        arguments: [now, successorID]
                    )
                }
            }
            let mappings = try Row.fetchAll(
                database,
                sql: """
                    SELECT predecessor_job_id, successor_job_id
                    FROM smart_inbox_promoted_successors
                    ORDER BY predecessor_job_id
                    """
            )
            for mapping in mappings {
                let predecessorID: String = mapping["predecessor_job_id"]
                let successorID: String = mapping["successor_job_id"]
                let hasCompatibleIdentity = try Bool.fetchOne(
                    database,
                    sql: """
                        SELECT EXISTS(
                            SELECT 1 FROM durable_jobs predecessor
                            JOIN durable_jobs successor ON successor.id = ?
                            WHERE predecessor.id = ?
                              AND successor.kind = 'ai-operation'
                              AND NOT EXISTS (
                                  SELECT 1
                                  FROM smart_inbox_incremental_follow_up_demands demand
                                  WHERE demand.successor_job_id = successor.id
                                    AND demand.predecessor_job_id != ?
                              )
                        )
                        """,
                    arguments: [
                        successorID,
                        predecessorID,
                        predecessorID,
                    ]
                ) ?? false
                let successorPayload = try String.fetchOne(
                    database,
                    sql: "SELECT payload_json FROM durable_jobs WHERE id = ?",
                    arguments: [successorID]
                )
                let successorKey = try String.fetchOne(
                    database,
                    sql: "SELECT idempotency_key FROM durable_jobs WHERE id = ?",
                    arguments: [successorID]
                )
                let valid = successorID != predecessorID
                    && hasCompatibleIdentity
                    && (successorPayload.map(decodesCompatibleFollowUp) ?? false)
                    && (successorPayload.flatMap { payloadJSON in
                        successorKey.map {
                            isAcceptedSuccessorKey(
                                $0,
                                predecessorID: predecessorID,
                                payloadJSON: payloadJSON
                            )
                        }
                    } ?? false)
                if !valid {
                    try database.execute(
                        sql: "DELETE FROM smart_inbox_promoted_successors WHERE predecessor_job_id = ?",
                        arguments: [predecessorID]
                    )
                }
            }
            try database.execute(sql: """
                CREATE TABLE smart_inbox_incremental_follow_up_demands_v44 (
                    predecessor_job_id TEXT NOT NULL PRIMARY KEY,
                    successor_job_id TEXT NOT NULL UNIQUE,
                    payload_json TEXT NOT NULL,
                    created_at REAL NOT NULL,
                    FOREIGN KEY(predecessor_job_id) REFERENCES durable_jobs(id) ON DELETE CASCADE,
                    FOREIGN KEY(successor_job_id) REFERENCES durable_jobs(id) ON DELETE CASCADE
                );
                INSERT INTO smart_inbox_incremental_follow_up_demands_v44 (
                    predecessor_job_id, successor_job_id, payload_json, created_at
                )
                SELECT demands.predecessor_job_id, demands.successor_job_id,
                    demands.payload_json, demands.created_at
                FROM smart_inbox_incremental_follow_up_demands demands
                JOIN durable_jobs predecessor ON predecessor.id = demands.predecessor_job_id
                JOIN durable_jobs successor ON successor.id = demands.successor_job_id;
                DROP TABLE smart_inbox_incremental_follow_up_demands;
                ALTER TABLE smart_inbox_incremental_follow_up_demands_v44
                    RENAME TO smart_inbox_incremental_follow_up_demands;

                CREATE TABLE smart_inbox_promoted_successors_v44 (
                    predecessor_job_id TEXT NOT NULL PRIMARY KEY,
                    successor_job_id TEXT NOT NULL UNIQUE,
                    FOREIGN KEY(predecessor_job_id) REFERENCES durable_jobs(id) ON DELETE CASCADE,
                    FOREIGN KEY(successor_job_id) REFERENCES durable_jobs(id) ON DELETE CASCADE
                );
                INSERT INTO smart_inbox_promoted_successors_v44 (
                    predecessor_job_id, successor_job_id
                )
                SELECT mappings.predecessor_job_id, mappings.successor_job_id
                FROM smart_inbox_promoted_successors mappings
                JOIN durable_jobs predecessor ON predecessor.id = mappings.predecessor_job_id
                JOIN durable_jobs successor ON successor.id = mappings.successor_job_id;
                DROP TABLE smart_inbox_promoted_successors;
                ALTER TABLE smart_inbox_promoted_successors_v44
                    RENAME TO smart_inbox_promoted_successors;
                """)
        }
        migrator.registerMigration("v45-repair-smart-inbox-follow-up-collisions") { database in
            let now = Date().timeIntervalSince1970
            func canonicalKey(predecessorID: String) -> String {
                "ai:recategorizeInbox:follow-up:\(predecessorID)"
            }
            func repairKeyBase(predecessorID: String, payloadJSON: String) -> String {
                let identity = "\(predecessorID)\u{0}\(payloadJSON)"
                let digest = SHA256.hash(data: Data(identity.utf8))
                    .map { String(format: "%02x", $0) }
                    .joined()
                return "\(canonicalKey(predecessorID: predecessorID)):repair:\(digest)"
            }
            func isAcceptedRepairKey(
                _ key: String,
                predecessorID: String,
                payloadJSON: String
            ) -> Bool {
                let canonical = canonicalKey(predecessorID: predecessorID)
                guard key != canonical else { return true }
                let base = repairKeyBase(
                    predecessorID: predecessorID,
                    payloadJSON: payloadJSON
                )
                guard key != base else { return true }
                guard key.hasPrefix("\(base):") else { return false }
                let suffix = key.dropFirst(base.count + 1).utf8
                guard let first = suffix.first, (49...57).contains(first) else {
                    return false
                }
                return suffix.dropFirst().allSatisfy { (48...57).contains($0) }
            }
            func isValidDemandPayload(_ payloadJSON: String) -> Bool {
                guard let input = try? JSONDecoder().decode(
                    PlainpostAIOperationInput.self,
                    from: Data(payloadJSON.utf8)
                ) else {
                    return false
                }
                return input.operation == .recategorizeInbox
                    && input.smartInboxRunMode == .incremental
                    && input.smartInboxClassifierIdentity != nil
            }
            func isCompatibleUnownedSuccessor(
                _ successorID: String,
                predecessorID: String,
                payloadJSON: String
            ) throws -> Bool {
                guard successorID != predecessorID,
                      let successor = try Row.fetchOne(
                        database,
                        sql: """
                            SELECT kind, payload_json, idempotency_key
                            FROM durable_jobs WHERE id = ?
                            """,
                        arguments: [successorID]
                      ),
                      successor["kind"] as String == PlainpostOperationKind.aiOperation.rawValue,
                      successor["payload_json"] as String == payloadJSON,
                      isAcceptedRepairKey(
                        successor["idempotency_key"] as String,
                        predecessorID: predecessorID,
                        payloadJSON: payloadJSON
                      ) else {
                    return false
                }
                return !(try Bool.fetchOne(
                    database,
                    sql: """
                        SELECT EXISTS(
                            SELECT 1
                            FROM smart_inbox_incremental_follow_up_demands
                            WHERE successor_job_id = ? AND predecessor_job_id != ?
                            UNION ALL
                            SELECT 1
                            FROM smart_inbox_promoted_successors
                            WHERE successor_job_id = ? AND predecessor_job_id != ?
                        )
                        """,
                    arguments: [successorID, predecessorID, successorID, predecessorID]
                ) ?? false)
            }
            func cancelIdentifiedReservation(
                successorID: String?,
                predecessorID: String,
                payloadJSON: String
            ) throws {
                guard let successorID else { return }
                guard let reservation = try Row.fetchOne(
                    database,
                    sql: "SELECT idempotency_key FROM durable_jobs WHERE id = ?",
                    arguments: [successorID]
                ) else { return }
                let reservationKey: String = reservation["idempotency_key"]
                guard isAcceptedRepairKey(
                    reservationKey,
                    predecessorID: predecessorID,
                    payloadJSON: payloadJSON
                ) else { return }
                try database.execute(
                    sql: """
                        UPDATE durable_jobs
                        SET state = 'cancelled', cancellation_requested = 1,
                            lease_token = NULL, lease_expires_at = NULL, updated_at = ?
                        WHERE id = ? AND kind = 'ai-operation' AND payload_json = ?
                          AND pause_reason = 'smart-inbox-follow-up'
                          AND idempotency_key = ?
                          AND state IN ('queued', 'running', 'paused')
                        """,
                    arguments: [
                        now,
                        successorID,
                        payloadJSON,
                        reservationKey,
                    ]
                )
            }
            func discardDemand(predecessorID: String) throws {
                try database.execute(
                    sql: "DELETE FROM smart_inbox_incremental_follow_up_demands WHERE predecessor_job_id = ?",
                    arguments: [predecessorID]
                )
                try database.execute(
                    sql: "DELETE FROM smart_inbox_promoted_successors WHERE predecessor_job_id = ?",
                    arguments: [predecessorID]
                )
            }
            func insertReservedSuccessor(
                predecessorID: String,
                payloadJSON: String,
                idempotencyKey: String
            ) throws -> String {
                let successorID = "job_\(UUID().uuidString.lowercased())"
                let priority = try JSONDecoder().decode(
                    PlainpostAIOperationInput.self,
                    from: Data(payloadJSON.utf8)
                ).operation.priority
                try database.execute(
                    sql: """
                        INSERT INTO durable_jobs (
                            id, kind, payload_json, state, priority, available_at,
                            attempt, max_attempts, cancellation_requested,
                            idempotency_key, created_at, updated_at,
                            pause_reason, progress_phase
                        ) VALUES (?, 'ai-operation', ?, 'paused', ?, ?, 0, 5, 0, ?, ?, ?,
                            'smart-inbox-follow-up', 'paused')
                        """,
                    arguments: [
                        successorID,
                        payloadJSON,
                        priority,
                        now,
                        idempotencyKey,
                        now,
                        now,
                    ]
                )
                try database.execute(
                    sql: """
                        INSERT OR IGNORE INTO smart_inbox_label_catalog_snapshots (
                            job_id, catalog_fingerprint, labels_json, created_at
                        )
                        SELECT ?, catalog_fingerprint, labels_json, created_at
                        FROM smart_inbox_label_catalog_snapshots
                        WHERE job_id = ?
                        """,
                    arguments: [successorID, predecessorID]
                )
                return successorID
            }

            let demands = try Row.fetchAll(
                database,
                sql: """
                    SELECT predecessor_job_id, successor_job_id, payload_json
                    FROM smart_inbox_incremental_follow_up_demands
                    ORDER BY created_at, predecessor_job_id
                    """
            )
            for demand in demands {
                let predecessorID: String = demand["predecessor_job_id"]
                let recordedSuccessorID: String? = demand["successor_job_id"]
                let payloadJSON: String = demand["payload_json"]
                guard isValidDemandPayload(payloadJSON) else {
                    try cancelIdentifiedReservation(
                        successorID: recordedSuccessorID,
                        predecessorID: predecessorID,
                        payloadJSON: payloadJSON
                    )
                    try discardDemand(predecessorID: predecessorID)
                    continue
                }
                guard let predecessorState = try String.fetchOne(
                    database,
                    sql: "SELECT state FROM durable_jobs WHERE id = ?",
                    arguments: [predecessorID]
                ) else {
                    try cancelIdentifiedReservation(
                        successorID: recordedSuccessorID,
                        predecessorID: predecessorID,
                        payloadJSON: payloadJSON
                    )
                    try discardDemand(predecessorID: predecessorID)
                    continue
                }

                let successorID: String
                if let recordedSuccessorID,
                   try isCompatibleUnownedSuccessor(
                    recordedSuccessorID,
                    predecessorID: predecessorID,
                    payloadJSON: payloadJSON
                   ) {
                    successorID = recordedSuccessorID
                } else if let canonicalSuccessorID = try String.fetchOne(
                    database,
                    sql: "SELECT id FROM durable_jobs WHERE idempotency_key = ?",
                    arguments: [canonicalKey(predecessorID: predecessorID)]
                ), try isCompatibleUnownedSuccessor(
                    canonicalSuccessorID,
                    predecessorID: predecessorID,
                    payloadJSON: payloadJSON
                ) {
                    successorID = canonicalSuccessorID
                } else {
                    let base = repairKeyBase(
                        predecessorID: predecessorID,
                        payloadJSON: payloadJSON
                    )
                    var suffix = 0
                    while true {
                        let candidateKey = suffix == 0 ? base : "\(base):\(suffix)"
                        if let candidateID = try String.fetchOne(
                            database,
                            sql: "SELECT id FROM durable_jobs WHERE idempotency_key = ?",
                            arguments: [candidateKey]
                        ) {
                            if try isCompatibleUnownedSuccessor(
                                candidateID,
                                predecessorID: predecessorID,
                                payloadJSON: payloadJSON
                            ) {
                                successorID = candidateID
                                break
                            }
                            suffix += 1
                            continue
                        }
                        successorID = try insertReservedSuccessor(
                            predecessorID: predecessorID,
                            payloadJSON: payloadJSON,
                            idempotencyKey: candidateKey
                        )
                        break
                    }
                }
                try database.execute(
                    sql: """
                        UPDATE smart_inbox_incremental_follow_up_demands
                        SET successor_job_id = ?
                        WHERE predecessor_job_id = ?
                        """,
                    arguments: [successorID, predecessorID]
                )
                if ["completed", "failed"].contains(predecessorState) {
                    try database.execute(
                        sql: """
                            UPDATE durable_jobs
                            SET state = 'queued', cancellation_requested = 0,
                                pause_reason = NULL, progress_phase = 'queued',
                                error_code = NULL, error_message = NULL,
                                lease_token = NULL, lease_expires_at = NULL,
                                available_at = ?, updated_at = ?
                            WHERE id = ? AND state != 'completed'
                            """,
                        arguments: [now, now, successorID]
                    )
                    try database.execute(
                        sql: """
                            INSERT INTO smart_inbox_promoted_successors (
                                predecessor_job_id, successor_job_id
                            ) VALUES (?, ?)
                            ON CONFLICT(predecessor_job_id) DO UPDATE SET
                                successor_job_id = excluded.successor_job_id
                            """,
                        arguments: [predecessorID, successorID]
                    )
                    try database.execute(
                        sql: "DELETE FROM smart_inbox_incremental_follow_up_demands WHERE predecessor_job_id = ?",
                        arguments: [predecessorID]
                    )
                } else if ["cancelled", "delivery-uncertain"].contains(predecessorState) {
                    try database.execute(
                        sql: """
                            UPDATE durable_jobs
                            SET state = 'cancelled', cancellation_requested = 1,
                                lease_token = NULL, lease_expires_at = NULL, updated_at = ?
                            WHERE id = ? AND state IN ('queued', 'running', 'paused')
                            """,
                        arguments: [now, successorID]
                    )
                    try discardDemand(predecessorID: predecessorID)
                } else {
                    try database.execute(
                        sql: """
                            UPDATE durable_jobs
                            SET state = 'paused', cancellation_requested = 0,
                                pause_requested = 0,
                                pause_reason = 'smart-inbox-follow-up',
                                progress_phase = 'paused',
                                error_code = NULL, error_message = NULL,
                                lease_token = NULL, lease_expires_at = NULL,
                                updated_at = ?
                            WHERE id = ?
                            """,
                        arguments: [now, successorID]
                    )
                }
            }
        }
        migrator.registerMigration("v46-account-owned-local-data") { database in
            let ownerTables = [
                "drafts", "send_requests", "durable_jobs", "operation_schedules",
                "durable_operation_artifacts", "smart_inbox_work_items",
                "mail_rule_run_items", "device_send_reviews",
                "device_compose_mutation_receipts",
                "device_compose_mutation_recovery_payloads", "audit_entries",
            ]
            for table in ownerTables {
                try Self.addColumnIfMissing(
                    database: database,
                    table: table,
                    column: "owner_account_id",
                    definition: "TEXT"
                )
                try database.execute(sql: "CREATE INDEX IF NOT EXISTS \(table)_owner_account ON \(table) (owner_account_id)")
                try Self.addColumnIfMissing(
                    database: database,
                    table: table,
                    column: "ownership_kind",
                    definition: "TEXT NOT NULL DEFAULT 'ambiguous'"
                )
                try database.execute(
                    sql: "CREATE INDEX IF NOT EXISTS \(table)_ownership_kind_owner ON \(table) (ownership_kind, owner_account_id)"
                )
                try database.execute(sql: "DROP TRIGGER IF EXISTS \(table)_ownership_validate_insert")
                try database.execute(sql: "DROP TRIGGER IF EXISTS \(table)_ownership_validate_update")
            }

            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS device_compose_recovery_credentials (
                    device_id TEXT NOT NULL,
                    idempotency_key TEXT NOT NULL,
                    credential_record_key TEXT NOT NULL UNIQUE,
                    owner_account_id TEXT NOT NULL,
                    PRIMARY KEY (device_id, idempotency_key),
                    FOREIGN KEY (device_id, idempotency_key)
                        REFERENCES device_compose_mutation_receipts(device_id, idempotency_key)
                        ON DELETE CASCADE
                );
                CREATE INDEX IF NOT EXISTS device_compose_recovery_credentials_owner
                    ON device_compose_recovery_credentials (owner_account_id);
                """)

            try Self.reconcileOwnershipV46(database)
            try Self.migrateLegacyRecoveryCredentialAssociationsV46(database)
            try Self.recreateOwnershipValidationTriggersV46(database, tables: ownerTables)
        }
        migrator.registerMigration("v47-account-ownership-foundations") { database in
            let ownerTables = [
                "drafts", "send_requests", "durable_jobs", "operation_schedules",
                "durable_operation_artifacts", "smart_inbox_work_items",
                "mail_rule_run_items", "device_send_reviews",
                "device_compose_mutation_receipts",
                "device_compose_mutation_recovery_payloads", "audit_entries",
            ]
            for table in ownerTables {
                try database.execute(sql: "DROP TRIGGER IF EXISTS \(table)_ownership_validate_insert")
                try database.execute(sql: "DROP TRIGGER IF EXISTS \(table)_ownership_validate_update")
                try Self.addColumnIfMissing(
                    database: database,
                    table: table,
                    column: "owner_account_id",
                    definition: "TEXT"
                )
                try Self.addColumnIfMissing(
                    database: database,
                    table: table,
                    column: "ownership_kind",
                    definition: "TEXT NOT NULL DEFAULT 'ambiguous'"
                )
                try database.execute(sql: "CREATE INDEX IF NOT EXISTS \(table)_owner_account ON \(table) (owner_account_id)")
                try database.execute(
                    sql: "CREATE INDEX IF NOT EXISTS \(table)_ownership_kind_owner ON \(table) (ownership_kind, owner_account_id)"
                )
            }
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS device_compose_recovery_credentials (
                    device_id TEXT NOT NULL,
                    idempotency_key TEXT NOT NULL,
                    credential_record_key TEXT NOT NULL UNIQUE,
                    owner_account_id TEXT NOT NULL,
                    PRIMARY KEY (device_id, idempotency_key),
                    FOREIGN KEY (device_id, idempotency_key)
                        REFERENCES device_compose_mutation_receipts(device_id, idempotency_key)
                        ON DELETE CASCADE
                );
                CREATE INDEX IF NOT EXISTS device_compose_recovery_credentials_owner
                    ON device_compose_recovery_credentials (owner_account_id);
                CREATE TABLE IF NOT EXISTS local_account_orphan_owner_queue (
                    owner_account_id TEXT PRIMARY KEY,
                    discovered_at REAL NOT NULL,
                    status TEXT NOT NULL DEFAULT 'pending'
                        CHECK (status IN ('pending', 'purged'))
                );
                CREATE INDEX IF NOT EXISTS local_account_orphan_owner_queue_status
                    ON local_account_orphan_owner_queue (status, discovered_at);
                """)

            try Self.reconcileOwnershipV46(database)
            try Self.migrateLegacyRecoveryCredentialAssociationsV46(database)
            let discoveredAt = Date().timeIntervalSince1970
            for table in ownerTables {
                try database.execute(
                    sql: """
                        INSERT OR IGNORE INTO local_account_orphan_owner_queue (
                            owner_account_id, discovered_at, status
                        )
                        SELECT DISTINCT owned.owner_account_id, ?, 'pending'
                        FROM \(table) owned
                        WHERE owned.ownership_kind = 'account'
                          AND owned.owner_account_id IS NOT NULL
                          AND NOT EXISTS (
                              SELECT 1 FROM accounts
                              WHERE accounts.id = owned.owner_account_id
                          )
                        """,
                    arguments: [discoveredAt]
                )
            }
            try Self.recreateOwnershipValidationTriggersV46(database, tables: ownerTables)
        }
        migrator.registerMigration("v48-durable-job-produced-drafts") { database in
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS durable_job_produced_drafts (
                    job_id TEXT PRIMARY KEY,
                    draft_id TEXT NOT NULL UNIQUE,
                    FOREIGN KEY (job_id) REFERENCES durable_jobs(id) ON DELETE CASCADE,
                    FOREIGN KEY (draft_id) REFERENCES drafts(id) ON DELETE CASCADE
                );
                """)
        }
        migrator.registerMigration("v49-account-deletion-audit-redaction") { database in
            try database.execute(sql: """
                CREATE TABLE account_deletion_audit_redaction_commits (
                    journal_id TEXT PRIMARY KEY NOT NULL,
                    committed_at REAL NOT NULL
                );
                """)
        }
        migrator.registerMigration("v50-account-deletion-credential-intent") { database in
            try database.execute(sql: """
                CREATE TABLE account_deletion_intents (
                    account_id TEXT PRIMARY KEY NOT NULL,
                    credential_record_keys_json TEXT NOT NULL,
                    created_at REAL NOT NULL
                );
                """)
        }
        Self.registerLegacyPairingRemovalV51(on: &migrator)
        migrator.registerMigration("v52-direct-notification-producer") { database in
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS local_notification_mailboxes (
                    account_id TEXT NOT NULL,
                    plainpost_account_id TEXT NOT NULL,
                    mailbox_path TEXT NOT NULL,
                    logical_mailbox_id TEXT NOT NULL,
                    logical_mailbox_id_bytes BLOB NOT NULL DEFAULT X'0000000000000000000000000000000000000000000000000000000000000000',
                    uid_validity INTEGER NOT NULL,
                    selected_producer_device_id TEXT,
                    selected_producer_kind TEXT NOT NULL DEFAULT 'mac',
                    policy_mode TEXT NOT NULL DEFAULT 'off',
                    policy_version INTEGER NOT NULL DEFAULT 0,
                    config_revision INTEGER NOT NULL DEFAULT 0,
                    config_version TEXT NOT NULL DEFAULT 'default',
                    producer_generation INTEGER NOT NULL DEFAULT 0,
                    baseline_complete INTEGER NOT NULL DEFAULT 0,
                    updated_at REAL NOT NULL,
                    PRIMARY KEY (account_id, mailbox_path),
                    FOREIGN KEY (account_id) REFERENCES accounts(id) ON DELETE CASCADE
                );
                CREATE TABLE IF NOT EXISTS local_notification_watermarks (
                    account_id TEXT NOT NULL,
                    mailbox_path TEXT NOT NULL,
                    uid_validity INTEGER NOT NULL,
                    watermark_uid INTEGER NOT NULL DEFAULT 0,
                    updated_at REAL NOT NULL,
                    PRIMARY KEY (account_id, mailbox_path, uid_validity),
                    FOREIGN KEY (account_id) REFERENCES accounts(id) ON DELETE CASCADE
                );
                CREATE TABLE IF NOT EXISTS local_notification_publications (
                    id TEXT PRIMARY KEY,
                    account_id TEXT NOT NULL,
                    plainpost_account_id TEXT NOT NULL,
                    message_id TEXT NOT NULL,
                    mailbox_path TEXT NOT NULL,
                    logical_mailbox_id TEXT NOT NULL,
                    logical_mailbox_id_bytes BLOB NOT NULL DEFAULT X'0000000000000000000000000000000000000000000000000000000000000000',
                    uid_validity INTEGER NOT NULL,
                    uid INTEGER NOT NULL,
                    thread_id TEXT,
                    provider_arrival_at REAL,
                    producer_device_id TEXT,
                    producer_kind TEXT NOT NULL DEFAULT 'mac',
                    policy_mode TEXT NOT NULL DEFAULT 'off',
                    policy_version INTEGER NOT NULL DEFAULT 0,
                    config_revision INTEGER NOT NULL DEFAULT 0,
                    config_version TEXT NOT NULL,
                    producer_generation INTEGER NOT NULL,
                    committed_at REAL NOT NULL,
                    expires_at REAL NOT NULL,
                    state TEXT NOT NULL CHECK (state IN ('pending','claimed','frozen','cancelled','completed')),
                    terminal_reason TEXT,
                    last_error TEXT,
                    lease_token TEXT,
                    lease_expires_at REAL,
                    created_at REAL NOT NULL,
                    updated_at REAL NOT NULL,
                    UNIQUE (account_id, mailbox_path, uid_validity, uid),
                    UNIQUE (account_id, message_id, config_version, producer_generation),
                    FOREIGN KEY (account_id) REFERENCES accounts(id) ON DELETE CASCADE,
                    FOREIGN KEY (message_id) REFERENCES messages(id) ON DELETE CASCADE
                );
                CREATE INDEX IF NOT EXISTS local_notification_publications_claim
                    ON local_notification_publications (state, lease_expires_at, created_at);
                CREATE TABLE IF NOT EXISTS local_notification_deliveries (
                    publication_id TEXT NOT NULL,
                    recipient_id TEXT NOT NULL,
                    producer_device_id TEXT,
                    producer_generation INTEGER NOT NULL DEFAULT 0,
                    policy_version INTEGER NOT NULL DEFAULT 0,
                    replay_id TEXT,
                    collapse_digest BLOB,
                    routing_handle BLOB NOT NULL,
                    agreement_public_key BLOB NOT NULL,
                    envelope_bytes BLOB NOT NULL,
                    envelope_digest BLOB,
                    outcome TEXT,
                    attempt_count INTEGER NOT NULL DEFAULT 0,
                    next_attempt_at REAL,
                    lease_token TEXT,
                    lease_expires_at REAL,
                    completed_at REAL,
                    PRIMARY KEY (publication_id, recipient_id),
                    FOREIGN KEY (publication_id) REFERENCES local_notification_publications(id)
                        ON DELETE CASCADE
                );
                """)
        }
        migrator.registerMigration("v53-direct-notification-eligibility") { database in
            try Self.addColumnIfMissing(
                database: database,
                table: "local_notification_mailboxes",
                column: "notification_eligible",
                definition: "INTEGER NOT NULL DEFAULT 1"
            )
            try Self.addColumnIfMissing(
                database: database,
                table: "local_notification_mailboxes",
                column: "notification_revoked",
                definition: "INTEGER NOT NULL DEFAULT 0"
            )
        }
        migrator.registerMigration("v54-direct-notification-assignment-identity") { database in
            try Self.addColumnIfMissing(
                database: database,
                table: "local_notification_mailboxes",
                column: "producer_identity_digest",
                definition: "TEXT"
            )
        }
        migrator.registerMigration("v55-direct-notification-policy-scope") { database in
            try Self.addColumnIfMissing(
                database: database,
                table: "local_notification_mailboxes",
                column: "policy_override",
                definition: "INTEGER"
            )
        }
        migrator.registerMigration("v56-direct-notification-scope-coordinate") { database in
            try Self.addColumnIfMissing(
                database: database,
                table: "local_notification_mailboxes",
                column: "direct_policy_scope_version",
                definition: "INTEGER NOT NULL DEFAULT 0"
            )
            // v55 temporarily stored the Direct scope high-water in
            // config_revision because the dedicated column did not yet
            // exist.  ADD COLUMN ... DEFAULT 0 makes those rows look like
            // scope zero, so identify the old Direct rows by their metadata
            // rather than by NULL in the new column.  Pre-Task4 rows have no
            // Direct metadata and retain their legacy config revision.
            // v55 did not persist an authoritative non-Direct revision to
            // restore; reset the overloaded field instead of fabricating
            // trust/config authority.  The next authenticated reconciliation
            // supplies the current assignment revision when applicable.
            try database.execute(sql: """
                UPDATE local_notification_mailboxes
                SET direct_policy_scope_version = config_revision,
                    config_revision = 0
                WHERE (policy_override IS NOT NULL OR producer_identity_digest IS NOT NULL)
                  AND direct_policy_scope_version = 0
                """)
            try database.execute(sql: """
                UPDATE local_notification_mailboxes
                SET direct_policy_scope_version = 0
                WHERE direct_policy_scope_version IS NULL
                """)
        }
        migrator.registerMigration("v57-remove-legacy-wake-outbox") { database in
            // The wake-outbox path was removed, but its historical v4/v6
            // registrations remain so existing migration histories stay valid.
            try database.execute(sql: "DROP TABLE IF EXISTS wake_outbox")
        }
        migrator.registerMigration("v58-smart-inbox-failure-suppressions") { database in
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS smart_inbox_failure_suppressions (
                    message_id TEXT PRIMARY KEY REFERENCES messages(id) ON DELETE CASCADE,
                    source_fingerprint TEXT NOT NULL,
                    catalog_fingerprint TEXT NOT NULL,
                    classifier_discriminator TEXT NOT NULL,
                    diagnostic_codes_json TEXT NOT NULL,
                    failed_at REAL NOT NULL
                );
                """)
            let latestFailedRows = try Row.fetchAll(
                database,
                sql: """
                    SELECT work.message_id, work.source_fingerprint,
                        work.catalog_fingerprint, work.updated_at, jobs.payload_json
                    FROM smart_inbox_work_items work
                    JOIN durable_jobs jobs ON jobs.id = work.job_id
                    WHERE work.state = 'failed'
                      AND NOT EXISTS (
                        SELECT 1
                        FROM smart_inbox_work_items newer
                        WHERE newer.message_id = work.message_id
                          AND (
                            newer.updated_at > work.updated_at
                            OR (newer.updated_at = work.updated_at AND newer.rowid > work.rowid)
                          )
                      )
                    ORDER BY work.message_id
                    """
            )
            let diagnosticCodesJSON = String(
                decoding: try JSONEncoder().encode(["validation.invalid_response"]),
                as: UTF8.self
            )
            for row in latestFailedRows {
                guard let input = try? JSONDecoder().decode(
                    PlainpostAIOperationInput.self,
                    from: Data((row["payload_json"] as String).utf8)
                ), input.operation == .recategorizeInbox else {
                    continue
                }
                try database.execute(
                    sql: """
                        INSERT INTO smart_inbox_failure_suppressions (
                            message_id, source_fingerprint, catalog_fingerprint,
                            classifier_discriminator, diagnostic_codes_json, failed_at
                        ) VALUES (?, ?, ?, ?, ?, ?)
                        ON CONFLICT(message_id) DO UPDATE SET
                            source_fingerprint = excluded.source_fingerprint,
                            catalog_fingerprint = excluded.catalog_fingerprint,
                            classifier_discriminator = excluded.classifier_discriminator,
                            diagnostic_codes_json = excluded.diagnostic_codes_json,
                            failed_at = excluded.failed_at
                        """,
                    arguments: [
                        row["message_id"] as String,
                        row["source_fingerprint"] as String,
                        row["catalog_fingerprint"] as String,
                        input.resolvedSmartInboxClassifierIdentity.discriminator,
                        diagnosticCodesJSON,
                        row["updated_at"] as Double,
                    ]
                )
            }
        }
        migrator.registerMigration("v59-mac-new-mail-notifications") { database in
            try database.execute(sql: """
                CREATE TABLE mac_new_mail_deliveries (
                    id TEXT PRIMARY KEY,
                    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
                    kind TEXT NOT NULL CHECK (kind IN ('individual', 'summary')),
                    state TEXT NOT NULL CHECK (state IN (
                        'ready', 'leased', 'submitting', 'submitted',
                        'retry_wait', 'suppressed', 'expired', 'failed'
                    )),
                    event_count INTEGER NOT NULL CHECK (event_count > 0),
                    first_provider_arrival_at REAL NOT NULL,
                    expires_at REAL NOT NULL,
                    attempt_count INTEGER NOT NULL DEFAULT 0,
                    next_attempt_at REAL,
                    lease_token TEXT,
                    lease_expires_at REAL,
                    terminal_reason TEXT,
                    last_error_category TEXT,
                    created_at REAL NOT NULL,
                    updated_at REAL NOT NULL
                );

                CREATE TABLE mac_new_mail_events (
                    id TEXT PRIMARY KEY,
                    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
                    message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
                    state TEXT NOT NULL CHECK (state IN (
                        'awaiting_rules', 'ready', 'assigned', 'suppressed', 'expired'
                    )),
                    provider_arrival_at REAL NOT NULL,
                    ready_at REAL,
                    expires_at REAL NOT NULL,
                    delivery_id TEXT REFERENCES mac_new_mail_deliveries(id) ON DELETE SET NULL,
                    terminal_reason TEXT,
                    created_at REAL NOT NULL,
                    updated_at REAL NOT NULL,
                    UNIQUE (account_id, message_id),
                    CHECK (state != 'assigned' OR delivery_id IS NOT NULL)
                );

                CREATE INDEX mac_new_mail_events_rule_work
                    ON mac_new_mail_events (state, expires_at, provider_arrival_at, id);
                CREATE INDEX mac_new_mail_events_ready_account
                    ON mac_new_mail_events (account_id, state, ready_at, provider_arrival_at, id);
                CREATE INDEX mac_new_mail_events_terminal_cleanup
                    ON mac_new_mail_events (state, updated_at, id);
                CREATE INDEX mac_new_mail_deliveries_due
                    ON mac_new_mail_deliveries (state, next_attempt_at, expires_at, created_at, id);
                CREATE INDEX mac_new_mail_deliveries_expired_lease
                    ON mac_new_mail_deliveries (state, lease_expires_at, id);
                CREATE INDEX mac_new_mail_deliveries_terminal_cleanup
                    ON mac_new_mail_deliveries (state, updated_at, id);

                CREATE TRIGGER mac_new_mail_events_delivery_account_insert
                BEFORE INSERT ON mac_new_mail_events
                WHEN NEW.delivery_id IS NOT NULL
                  AND NOT EXISTS (
                    SELECT 1 FROM mac_new_mail_deliveries delivery
                    WHERE delivery.id = NEW.delivery_id
                      AND delivery.account_id = NEW.account_id
                  )
                BEGIN
                    SELECT RAISE(ABORT, 'mac notification event and delivery accounts differ');
                END;

                CREATE TRIGGER mac_new_mail_events_delivery_account_update
                BEFORE UPDATE OF account_id, delivery_id ON mac_new_mail_events
                WHEN NEW.delivery_id IS NOT NULL
                  AND NOT EXISTS (
                    SELECT 1 FROM mac_new_mail_deliveries delivery
                    WHERE delivery.id = NEW.delivery_id
                      AND delivery.account_id = NEW.account_id
                  )
                BEGIN
                    SELECT RAISE(ABORT, 'mac notification event and delivery accounts differ');
                END;
                """)
        }
        Self.registerAccountAuthenticationV60(on: &migrator)
        Self.registerMicrosoftAccountAuthenticationV61(on: &migrator)
        let migrationLock = try MigrationLock.acquire(besideDatabaseAt: databasePool.path)
        defer { migrationLock.release() }
        #if DEBUG
        let stop = migrationStopForTesting.value
        #else
        let stop: String? = nil
        #endif
        let restoreCoreAttach = try detachCoreStoreForMigration()
        var coreAttachRestored = false
        defer { if !coreAttachRestored { restoreCoreAttach() } }
        if let stop, migrator.migrations.contains(stop) {
            try migrator.migrate(databasePool, upTo: stop)
            return
        }
        try migrator.migrate(databasePool)
        // Whether `stop` (tests only) is applied: the steps below each register migrations of their own.
        let reachedStop = { [databasePool] () throws -> Bool in
            guard let stop else { return false }
            return try databasePool.read {
                try Bool.fetchOne($0, sql: "SELECT EXISTS(SELECT 1 FROM grdb_migrations WHERE identifier = ?)", arguments: [stop])
            } ?? false
        }
        // Guarded and never rethrown: a failure before the schema exists
        // leaves every account Direct; one after it changes nothing.
        let nodeModeSchemaMigrated = migrateNodeMode()
        if try reachedStop() { return }
        let steps: [() throws -> Void] = [
            migrateMailIntentSendLater,
            migrateDirectSendIntent,
            migrateDirectAccountDeletionIntentSource,
            migrateAccountDeletionCorePurge,
            migrateRecentCorrespondentsIndex,
            migrateSmartInboxPolicy,
            migrateForegroundInboxRefresh,
            migrateMessageFlagged,
            migrateIncomingAttachmentContentID,
            migrateCredentialCiphertextArchive,
            migrateHTMLBodySearchText,
            migrateSearchBodySourceFingerprint,
            migrateMarkupPreviews,
            migrateStylesheetPreviews,
            migrateMailTemplates,
            migrateMessageBcc,
            migrateRuleMoveCompletion,
            migrateMailRuleSync,
            migrateWritingStyle,
            migrateRemoveDirectNotificationProducer,
            migrateListUnsubscribe,
            migrateSenderIndex,
            migrateInboxSplits,
            migrateUserRecordSync,
            migratePreviewLinks,
            migrateInboxNotificationPolicy,
            migrateWriterProfile,
            migrateReminderReturns,
            migrateCalendarPreferences,
            migrateSignatures,
            migrateThreadSummaries,
            migrateAutoLabels,
            migrateAutoDrafts,
            migrateQueuedMailChanges,
            migrateMailboxSelectable,
        ]
        for step in steps {
            try step()
            if try reachedStop() { return }
        }
        // ImportPending and v109 (P4-f0) attach the core's file themselves, read-write on the writer, for
        // the copy only (`withImportAttach`). Every later step is the app DB's alone (P6-f's
        // classification); only a DEBUG seeding store's connections attach it again here.
        restoreCoreAttach()
        coreAttachRestored = true
        if storeSplitState.splitsOnMigrate, storeSplitState.value != .alreadySplit {
            storeSplitState.value = splitStoreIfReady()
        }
        try migrateCoreChangeAcks()
        // The post-split hook (P6-u3): a writer store whose core writer is already installed copies the app DB's
        // definitions into the core once. Hosts that install their writer after `migrate()` call it then; any
        // store does before its first definitions read or write.
        if storeSplitState.splitsOnMigrate, coreMailWriter != nil { _ = try? importDefinitionsIfNeeded() }
        // Accounts older than `account_mail_sources` get their explicit Direct source here too, before any Direct
        // action reads it (`adoptImplicitDirectSources`); hosts that install their writer later call it then.
        if storeSplitState.splitsOnMigrate, coreMailWriter != nil { adoptImplicitDirectSourcesLoggingFailure() }
        // After the split: it writes only the app DB's job tables (P4-g).
        try migrateRetireSwiftMailJobs()
        try migrateSourceFenceGenerations()
        try migratePendingDefinitionOps()
        // A label change's definition ops a crash left waiting (P6-u3).
        if storeSplitState.splitsOnMigrate, coreMailWriter != nil { try? replayPendingDefinitionOps() }
        // The app DB without `accounts` (CR-10), once the store is split: an unsplit store's mail tables still key on it.
        try migrateAppDatabaseWithoutAccounts()
        // v118 (#82, CR-10): the existing-mail runs go to the core and the old rule sync's tables are dropped, once a
        // writer can take them (else at the writer's prepare); empty tables are dropped at once.
        _ = try? importMailRuleRunsHoldingMigrationLock(installedWriterOnly: true)
        try databasePool.write { database in
            try SQLiteMailSearchSchema.prepareDatabase(database)
            try Self.ensureApprovedDeliveryRequestIndex(database)
        }
        try recoverAuditRedactionJournal()
        try flushAuditOutbox()
        // Audited only when the failure really leaves a Node-mode table absent
        // (v1 sources or the v2 intent journal); a failed re-run over an
        // existing schema changes nothing.
        if !nodeModeSchemaMigrated, let missing = firstAbsentNodeModeMigration() {
            recordNodeModeSchemaUnavailable(missingMigration: missing)
        }
    }

    /// A redacted, global audit entry. The target is the missing migration's
    /// fixed identifier; the underlying error is never recorded.
    func recordNodeModeSchemaUnavailable(missingMigration: String) {
        precondition(Self.nodeModeMigrations.contains(missingMigration))
        try? databasePool.write { database in
            try database.execute(
                sql: """
                    INSERT INTO audit_entries (
                        id, actor_id, action, target_type, target_id, result, occurred_at,
                        owner_account_id, ownership_kind
                    ) VALUES (?, 'plainpost-runtime', 'node_mode.schema_unavailable',
                              'node_mode', ?, 'failed', ?, NULL, 'global')
                    """,
                arguments: [
                    "aud_\(UUID().uuidString.lowercased())",
                    missingMigration,
                    Date().timeIntervalSince1970,
                ]
            )
        }
        try? flushAuditOutbox()
    }

    /// The Mac's Direct push producer went with the Central account: its
    /// configuration and publication outbox (v52-v56) are no longer read or
    /// written. The local new-mail alerts (`mac_new_mail_*`) stay.
    private func migrateRemoveDirectNotificationProducer() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v87-remove-direct-notification-producer", foreignKeyChecks: .immediate) { database in
            try database.execute(sql: """
                DROP TABLE IF EXISTS local_notification_deliveries;
                DROP TABLE IF EXISTS local_notification_publications;
                DROP TABLE IF EXISTS local_notification_watermarks;
                DROP TABLE IF EXISTS local_notification_mailboxes;
                """)
        }
        try migrator.migrate(databasePool)
    }

    /// v108: `mailboxes.is_selectable`, false for a LIST entry marked \\Noselect or
    /// \\NonExistent (`Mailbox.isSelectable`). Rows from before read as selectable until the
    /// next sync caches the folder list again, which rewrites the column.
    private func migrateMailboxSelectable() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v108-mailbox-selectable") { database in
            try Self.addColumnIfMissing(
                database: database, table: "mailboxes", column: "is_selectable", definition: "INTEGER NOT NULL DEFAULT 1"
            )
        }
        try migrator.migrate(databasePool)
    }

    /// v88: `messages.list_unsubscribe_json`, the message's `ListUnsubscribe` as JSON (NULL
    /// when it has none), and `unsubscribed_senders`, the addresses the user unsubscribed from
    /// on this device, so the link isn't offered for them again.
    private func migrateListUnsubscribe() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v88-list-unsubscribe", foreignKeyChecks: .immediate) { database in
            try Self.addColumnIfMissing(
                database: database, table: "messages", column: "list_unsubscribe_json", definition: "TEXT"
            )
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS unsubscribed_senders (
                    address TEXT PRIMARY KEY,
                    unsubscribed_at REAL NOT NULL,
                    method TEXT NOT NULL
                );
                """)
        }
        try migrator.migrate(databasePool)
    }

    /// v89: lets the Contact pane read one sender's mail (`conversationsWith`,
    /// `recentAttachmentMessages`) without walking every message of the accounts.
    private func migrateSenderIndex() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v89-messages-from-email-index") { database in
            try database.execute(sql: """
                CREATE INDEX IF NOT EXISTS messages_from_email
                    ON messages (from_email COLLATE NOCASE)
                    WHERE is_deleted = 0
                """)
        }
        try migrator.migrate(databasePool)
    }

    private func migrateDirectAccountDeletionIntentSource() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v64-direct-account-deletion-intent-source") { database in
            try database.execute(sql: "ALTER TABLE account_deletion_intents ADD COLUMN direct_source_generation INTEGER")
        }
        try migrator.migrate(databasePool)
    }

    /// The deletion's core result (P4-f2): what `PurgeAccountMail` removed and the Node mailbox the
    /// source named, kept until the Swift part commits (`StoredCorePurge`).
    private func migrateAccountDeletionCorePurge() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v111-account-deletion-core-purge") { database in
            try database.execute(sql: "ALTER TABLE account_deletion_intents ADD COLUMN core_purge_json TEXT")
        }
        try migrator.migrate(databasePool)
    }

    /// The Swift mail jobs (inbox and history sync, flag and archive write-back, search rebuild)
    /// ended with the Swift engine (phase 4, P4-g): the core's sync, seen intents and held rule rows
    /// cover what they did. Their rows and schedules go (cascading to their scopes and events), and a
    /// Smart Inbox run paused for a Swift sync runs again.
    private func migrateRetireSwiftMailJobs() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v113-retire-swift-mail-jobs") { database in
            let kinds = PlainpostOperationKind.legacyMailJobKinds
            let placeholders = Array(repeating: "?", count: kinds.count).joined(separator: ", ")
            // GRDB runs a migration with foreign keys off and checks them when it ends, so ON DELETE CASCADE never
            // fires here: a Swift sync's leftover sync_job_scopes row would fail that check and the store would never
            // open (a real Mac upgraded from before P4-g). Remove every row that points at a retired job first.
            let tables = try String.fetchAll(
                database, sql: "SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'"
            )
            for table in tables {
                let columns = try String.fetchAll(
                    database,
                    sql: "SELECT \"from\" FROM pragma_foreign_key_list(?) WHERE \"table\" = 'durable_jobs'",
                    arguments: [table]
                )
                for column in columns {
                    try database.execute(
                        sql: """
                            DELETE FROM \(table.quotedDatabaseIdentifier) WHERE \(column.quotedDatabaseIdentifier) IN
                                (SELECT id FROM durable_jobs WHERE kind IN (\(placeholders)))
                            """,
                        arguments: StatementArguments(kinds)
                    )
                }
            }
            try database.execute(
                sql: "DELETE FROM durable_jobs WHERE kind IN (\(placeholders))", arguments: StatementArguments(kinds)
            )
            try database.execute(
                sql: "DELETE FROM operation_schedules WHERE kind IN (\(placeholders))", arguments: StatementArguments(kinds)
            )
            try database.execute(
                sql: """
                    UPDATE durable_jobs SET state = 'queued', pause_reason = NULL,
                        attempt = MAX(0, attempt - 1), available_at = ?, updated_at = ?
                    WHERE kind = 'ai-operation' AND state = 'paused'
                      AND pause_reason IN ('mail-sync', 'mail-sync-failed')
                    """,
                arguments: [Date().timeIntervalSince1970, Date().timeIntervalSince1970]
            )
        }
        try migrator.migrate(databasePool)
    }

    /// The source generation an app-DB-only AI result was kept under (phase 6 plan, decision 7; P6-e): a cached
    /// translation's account and generation, an operation artifact's generation (its account is its owner). Each
    /// is checked when the row is read, so a row a source flip left behind is never used. NULL: kept with no
    /// fence (before v115, or by a caller that names none).
    private func migrateSourceFenceGenerations() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v115-source-fence-generations") { database in
            try Self.addColumnIfMissing(
                database: database, table: "message_translations", column: "source_account_id", definition: "TEXT"
            )
            try Self.addColumnIfMissing(
                database: database, table: "message_translations", column: "source_generation", definition: "INTEGER"
            )
            try Self.addColumnIfMissing(
                database: database, table: "durable_operation_artifacts", column: "source_generation", definition: "INTEGER"
            )
        }
        try migrator.migrate(databasePool)
    }

    /// v60 and v61: the app DB's sign-in method and state, the registry's since CR-6; v117 drops the table (CR-10).
    /// Kept as shipped: a fresh install still runs them before the split.
    static func registerAccountAuthenticationV60(on migrator: inout DatabaseMigrator) {
        migrator.registerMigration("v60-account-authentication") { database in
            try database.execute(sql: """
                CREATE TABLE account_authentication (
                    account_id TEXT PRIMARY KEY NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
                    method TEXT NOT NULL CHECK (method IN ('password', 'google_oauth')),
                    state TEXT NOT NULL DEFAULT 'ready' CHECK (state IN ('ready', 'reauthorization_required')),
                    updated_at REAL NOT NULL
                );
                """)
        }
    }

    static func registerMicrosoftAccountAuthenticationV61(on migrator: inout DatabaseMigrator) {
        migrator.registerMigration("v61-microsoft-account-authentication") { database in
            // SQLite cannot widen a CHECK in place. Keep the shipped v60
            // migration unchanged and copy every existing row, including its
            // original state and timestamp, into the widened table.
            try database.execute(sql: """
                CREATE TABLE account_authentication_v61 (
                    account_id TEXT PRIMARY KEY NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
                    method TEXT NOT NULL CHECK (method IN ('password', 'google_oauth', 'microsoft_oauth')),
                    state TEXT NOT NULL DEFAULT 'ready' CHECK (state IN ('ready', 'reauthorization_required')),
                    updated_at REAL NOT NULL
                );
                INSERT INTO account_authentication_v61 (account_id, method, state, updated_at)
                SELECT account_id, method, state, updated_at FROM account_authentication;
                DROP TABLE account_authentication;
                ALTER TABLE account_authentication_v61 RENAME TO account_authentication;
                """)
        }
    }

    /// The migration that drops the app DB's account table (core-account-registry design §2.5, CR-10, Q1 b).
    public static let appDatabaseWithoutAccountsMigration = "v117-app-db-without-accounts"

    /// The tables v117 drops: the account registry's (`accounts`, `account_authentication`, the deletion intents the
    /// core's `core_account_deletions` replaced), the user records the core imported once and keeps (`schema.go`'s
    /// `core_*` copies: the rules with their condition, action and label tables, the reminder returns, the new-mail
    /// alert policies), and the v46 orphan-owner list nothing reads (`AccountJanitor` finds orphans itself).
    /// Children before parents.
    public static let tablesDroppedWithAccounts: [String] = [
        "account_authentication", "account_deletion_intents", "local_account_orphan_owner_queue",
        "mail_rule_actions", "mail_rule_conditions", "mail_rule_label_actions", "mail_rule_unresolved_labels", "mail_rules",
        "reminder_return_messages", "reminder_returns", "reminder_removed_mailboxes",
        "inbox_notification_policies",
    ]

    /// The caches v117 recreates empty without their key to `accounts` (children first): every row belongs to an
    /// account of the pre-cutover registry, which the new one never has (§2.6). Summaries are written again, and the
    /// Mac's new-mail bookkeeping starts over behind the core's new-mail window (owner follow-up 4).
    public static let cachesRecreatedWithoutAccounts: [String] = [
        "mac_new_mail_events", "mac_new_mail_deliveries", "thread_summaries",
    ]

    /// v117 (CR-10): the app DB keeps no account table. Runs only on a split store (after v109): before the split the
    /// app DB's mail tables still key on `accounts`, and an unsplit store (DEBUG fixtures, or a split a send in flight
    /// holds back) keeps it until it splits. Never copies a row: the cutover build's registry starts empty (§2.6).
    /// Every statement tolerates a table that is already gone, so a partly hand-edited or older DB opens too.
    private func migrateAppDatabaseWithoutAccounts() throws {
        guard try databasePool.read({ try Self.storeSplitApplied($0) }) else { return }
        var migrator = DatabaseMigrator()
        migrator.registerMigration(Self.appDatabaseWithoutAccountsMigration) { database in
            try Self.dropAccountTables(database)
        }
        try migrator.migrate(databasePool)
    }

    /// v117's statements, on `database` (GRDB runs a migration with foreign keys off and checks them at its end).
    static func dropAccountTables(_ database: Database) throws {
        // Each cache's table, indexes and triggers as they are now (v109 already took their keys to moved tables).
        var recreated: [(create: String, others: [String])] = []
        for table in cachesRecreatedWithoutAccounts.reversed() {
            let schema = try Row.fetchAll(
                database,
                sql: "SELECT type, sql FROM main.sqlite_master WHERE tbl_name = ? AND sql IS NOT NULL ORDER BY rowid",
                arguments: [table]
            )
            guard let create: String = schema.first(where: { $0["type"] == "table" })?["sql"] else { continue }
            recreated.append((strippingKeys(from: create, to: ["accounts"]), schema.filter { $0["type"] != "table" }.map { $0["sql"] }))
        }
        for table in cachesRecreatedWithoutAccounts + tablesDroppedWithAccounts + ["accounts"] {
            try database.execute(sql: "DROP TABLE IF EXISTS main.\(quoted(table))")
        }
        for table in recreated {
            try database.execute(sql: table.create)
            for sql in table.others { try database.execute(sql: sql) }
        }
        // Nothing left may name the dropped table: a key to it would fail every write of its table.
        let keyed = try String.fetchAll(database, sql: """
            SELECT DISTINCT t.name FROM main.sqlite_master t, pragma_foreign_key_list(t.name, 'main') fk
            WHERE t.type = 'table' AND fk."table" = 'accounts'
            """)
        guard keyed.isEmpty else {
            throw PlainpostError.validationFailed("These tables still key on accounts: \(keyed.sorted().joined(separator: ", ")).")
        }
    }

    /// Lets `recentCorrespondents` read one account's newest messages in order and stop at its
    /// scan limit.
    private func migrateRecentCorrespondentsIndex() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v65-messages-account-sent-at-index") { database in
            try database.execute(sql: """
                CREATE INDEX IF NOT EXISTS messages_account_sent_at
                    ON messages (account_id, sent_at DESC)
                    WHERE is_deleted = 0
                """)
        }
        try migrator.migrate(databasePool)
    }

    private func migrateForegroundInboxRefresh() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v67-foreground-inbox-refresh-checkpoint") { database in
            try database.execute(sql: """
                ALTER TABLE sync_job_scopes ADD COLUMN foreground_requested_revision INTEGER NOT NULL DEFAULT 0;
                ALTER TABLE sync_job_scopes ADD COLUMN foreground_requested_recent_limit INTEGER NOT NULL DEFAULT 0;
                ALTER TABLE sync_job_scopes ADD COLUMN foreground_checkpoint_json TEXT;
                """)
        }
        try migrator.migrate(databasePool)
    }

    /// `messages.is_flagged`: whether any copy of the message carries \\Flagged, kept by
    /// triggers on its memberships so every writer (sync, the mirror, a Flag action) keeps it.
    private func migrateMessageFlagged() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v69-message-flagged") { database in
            try database.execute(sql: """
                ALTER TABLE messages ADD COLUMN is_flagged INTEGER NOT NULL DEFAULT 0;
                UPDATE messages SET is_flagged = EXISTS (
                    SELECT 1 FROM mailbox_messages
                    WHERE message_id = messages.id AND lower(flags) LIKE '%flagged%'
                );
                CREATE TRIGGER messages_flagged_after_membership_insert AFTER INSERT ON mailbox_messages
                BEGIN
                    UPDATE messages SET is_flagged = EXISTS (
                        SELECT 1 FROM mailbox_messages
                        WHERE message_id = NEW.message_id AND lower(flags) LIKE '%flagged%'
                    ) WHERE id = NEW.message_id;
                END;
                CREATE TRIGGER messages_flagged_after_membership_flags AFTER UPDATE OF flags, message_id ON mailbox_messages
                BEGIN
                    UPDATE messages SET is_flagged = EXISTS (
                        SELECT 1 FROM mailbox_messages
                        WHERE message_id = NEW.message_id AND lower(flags) LIKE '%flagged%'
                    ) WHERE id = NEW.message_id;
                    UPDATE messages SET is_flagged = EXISTS (
                        SELECT 1 FROM mailbox_messages
                        WHERE message_id = OLD.message_id AND lower(flags) LIKE '%flagged%'
                    ) WHERE id = OLD.message_id;
                END;
                CREATE TRIGGER messages_flagged_after_membership_delete AFTER DELETE ON mailbox_messages
                BEGIN
                    UPDATE messages SET is_flagged = EXISTS (
                        SELECT 1 FROM mailbox_messages
                        WHERE message_id = OLD.message_id AND lower(flags) LIKE '%flagged%'
                    ) WHERE id = OLD.message_id;
                END;
                """)
        }
        try migrator.migrate(databasePool)
    }

    /// `cid:` image sources in a message's HTML name their part by Content-ID.
    private func migrateIncomingAttachmentContentID() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v70-incoming-attachment-content-id") { database in
            try Self.addColumnIfMissing(
                database: database,
                table: "incoming_message_attachments",
                column: "content_id",
                definition: "TEXT"
            )
        }
        try migrator.migrate(databasePool)
    }

    /// Where "Start Over with Saved Sign-ins" keeps the encrypted credentials a
    /// lost vault key can no longer open. Rows are only ever added: they are
    /// kept, not deleted, in case the old key ever turns up.
    private func migrateCredentialCiphertextArchive() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v71-credential-ciphertexts-archive") { database in
            try database.execute(sql: """
                CREATE TABLE credential_ciphertexts_archive (
                    id INTEGER PRIMARY KEY AUTOINCREMENT,
                    record_key TEXT NOT NULL,
                    version INTEGER NOT NULL,
                    combined BLOB NOT NULL,
                    created_at TEXT NOT NULL,
                    updated_at TEXT NOT NULL,
                    archived_at TEXT NOT NULL,
                    reason TEXT NOT NULL CHECK (reason IN ('key_missing'))
                );
                """)
        }
        try migrator.migrate(databasePool)
    }

    /// HTML-only mail stored before search read HTML text gets its search text once. The
    /// migration only recorded that; the Swift backfill rendered it later in batches (the core writes search text since P4-g),
    /// because rendering every message at launch froze the main thread (13 s for 2,183).
    private func migrateHTMLBodySearchText() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v72-search-html-body-backfill") { database in
            try SQLiteMailSearchSchema.scheduleHTMLOnlyBodiesBackfill(database)
        }
        try migrator.migrate(databasePool)
    }

    /// Search text derived from HTML is saved with a fingerprint of that HTML, so text from
    /// HTML that has since been replaced is never reused.
    private func migrateSearchBodySourceFingerprint() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v73-search-body-source-fingerprint") { database in
            try SQLiteMailSearchSchema.addBodySourceFingerprint(database)
        }
        try migrator.migrate(databasePool)
    }

    /// Mail whose plain-text part is HTML was stored with that markup as its list preview.
    /// Those previews are made again from the stored body, which holds the whole text.
    private func migrateMarkupPreviews() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v74-markup-previews") { database in
            let rows = try Row.fetchAll(database, sql: "SELECT id, preview, body_text FROM messages WHERE preview LIKE '<%'")
            for row in rows {
                let stored: String = row["preview"]
                let preview = MailPreviewNormalizer.normalized(row["body_text"])
                guard preview != stored else { continue }
                try database.execute(sql: "UPDATE messages SET preview = ? WHERE id = ?", arguments: [preview, row["id"] as String])
            }
        }
        try migrator.migrate(databasePool)
    }

    /// Mail whose plain-text part opens with its HTML page's stylesheet was stored with
    /// that stylesheet as its list preview. Those previews are made again from the stored body.
    private func migrateStylesheetPreviews() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v75-stylesheet-previews") { database in
            let rows = try Row.fetchAll(database, sql: "SELECT id, preview, body_text FROM messages WHERE preview LIKE '%{%'")
            for row in rows {
                let stored: String = row["preview"]
                let preview = MailPreviewNormalizer.normalized(row["body_text"])
                guard preview != stored else { continue }
                try database.execute(sql: "UPDATE messages SET preview = ? WHERE id = ?", arguments: [preview, row["id"] as String])
            }
        }
        try migrator.migrate(databasePool)
    }

    /// Previews kept links (with their tracking queries) and a newsletter's opening "View in
    /// browser" line, and the Node mirror's hydration didn't normalise them at all. Those
    /// previews are made again from the stored body; one without a body (a Node message's
    /// preview may be its subject) is left as it is.
    private func migratePreviewLinks() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v92-preview-links") { database in
            // Pages by rowid, each body read only as far as a preview needs (the normaliser
            // reads no further), so a large mailbox is neither held in memory nor read whole.
            var after: Int64 = 0
            while true {
                let rows = try Row.fetchAll(database, sql: """
                    SELECT rowid, id, preview, substr(body_text, 1, 65536) AS body FROM messages
                    WHERE rowid > ?
                      AND (preview LIKE '%http%' OR preview LIKE '%www.%' OR preview LIKE 'view %')
                      AND body_text <> ''
                    ORDER BY rowid LIMIT 500
                    """, arguments: [after])
                guard let last = rows.last else { break }
                after = last["rowid"]
                for row in rows {
                    let stored: String = row["preview"]
                    let preview = MailPreviewNormalizer.normalized(row["body"])
                    guard preview != stored else { continue }
                    try database.execute(sql: "UPDATE messages SET preview = ? WHERE id = ?", arguments: [preview, row["id"] as String])
                }
            }
        }
        try migrator.migrate(databasePool)
    }

    /// `messages.bcc_emails`: who a message was blind-copied to. Until now only the search index
    /// kept it, so existing rows take it from there.
    private func migrateMessageBcc() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v78-message-bcc", foreignKeyChecks: .immediate) { database in
            try Self.addColumnIfMissing(
                database: database, table: "messages", column: "bcc_emails", definition: "TEXT NOT NULL DEFAULT ''"
            )
            // A fresh database has no search index yet, and nothing to backfill.
            guard try database.tableExists("mail_search_documents") else { return }
            // The index keeps the addresses space-joined as written ("Big Boss <boss@x>"), so each
            // is read back as the tokens that hold an "@".
            let rows = try Row.fetchAll(database, sql: """
                SELECT messages.id AS id, document.bcc_value AS bcc FROM messages
                JOIN mail_search_documents AS document ON document.message_id = messages.id
                WHERE messages.bcc_emails = '' AND trim(document.bcc_value) != ''
                """)
            for row in rows {
                let value: String = row["bcc"]
                var seen = Set<String>()
                let addresses = value.split(whereSeparator: \.isWhitespace)
                    .map { $0.trimmingCharacters(in: CharacterSet(charactersIn: "<>,;\"'")) }
                    .filter { $0.contains("@") && seen.insert($0.lowercased()).inserted }
                guard !addresses.isEmpty else { continue }
                try database.execute(
                    sql: "UPDATE messages SET bcc_emails = ? WHERE id = ?",
                    arguments: [addresses.joined(separator: "\n"), row["id"] as String]
                )
            }
        }
        try migrator.migrate(databasePool)
    }

    /// A rule's hold on a message (`mail_rule_message_actions` rows for `skipInbox` and
    /// `moveToJunk`) hides it from the Inbox while the rule's move is pending or done. Each
    /// row is also the marker that the rule has been applied to that message, so it is never
    /// deleted to un-hide: it is released (`released_at`), and the Inbox queries ignore
    /// released rows while `INSERT OR IGNORE` still sees them, so no rule re-applies to a
    /// message the user, another client or a failure has put back.
    /// - `moved_uid_validity/moved_uid` (v79): the Inbox copy the completed move took the
    ///   message from. A message later seen in the Inbox under another key was rescued
    ///   elsewhere (say in webmail).
    /// - `released_at` (v80), with a backfill of rows written by builds before the release
    ///   state existed: a row whose move can no longer happen (no queued or running archive
    ///   job for the message) is released when the message is still in the Inbox, and stamped
    ///   with a placeholder move (0, 0) when it is not, so a later rescue releases it.
    private func migrateRuleMoveCompletion() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v79-mail-rule-move-completion", foreignKeyChecks: .immediate) { database in
            try Self.addColumnIfMissing(
                database: database, table: "mail_rule_message_actions", column: "moved_uid_validity",
                definition: "INTEGER"
            )
            try Self.addColumnIfMissing(
                database: database, table: "mail_rule_message_actions", column: "moved_uid",
                definition: "INTEGER"
            )
        }
        migrator.registerMigration("v80-mail-rule-hold-release", foreignKeyChecks: .immediate) { database in
            try Self.addColumnIfMissing(
                database: database, table: "mail_rule_message_actions", column: "released_at",
                definition: "REAL"
            )
            let noPendingMove = """
                moved_uid IS NULL AND released_at IS NULL
                AND action IN ('skipInbox', 'moveToJunk')
                AND NOT EXISTS (
                    SELECT 1 FROM durable_jobs j
                    WHERE j.kind = 'mailbox-archive'
                      AND j.state NOT IN ('completed', 'failed', 'cancelled')
                      AND substr(j.idempotency_key, 1, length('mailbox-archive:' || mail_rule_message_actions.message_id || ':'))
                          = 'mailbox-archive:' || mail_rule_message_actions.message_id || ':'
                )
                """
            let inInbox = """
                EXISTS (
                    SELECT 1 FROM mailbox_messages mm
                    WHERE mm.message_id = mail_rule_message_actions.message_id
                      AND (mm.mailbox_path = 'INBOX' COLLATE NOCASE OR EXISTS (
                          SELECT 1 FROM mailboxes mb
                          WHERE mb.account_id = mm.account_id AND mb.path = mm.mailbox_path COLLATE NOCASE
                            AND mb.special_use = '\\Inbox' COLLATE NOCASE
                      ))
                )
                """
            try database.execute(
                sql: "UPDATE mail_rule_message_actions SET released_at = ? WHERE \(noPendingMove) AND \(inInbox)",
                arguments: [Date().timeIntervalSince1970]
            )
            try database.execute(
                sql: "UPDATE mail_rule_message_actions SET moved_uid_validity = 0, moved_uid = 0 WHERE \(noPendingMove) AND NOT \(inInbox)"
            )
        }
        try migrator.migrate(databasePool)
    }

    /// v81: a Send Later save journals how it is signed, so a save redone after a restart
    /// still expects its base revision and carries the Markdown source:
    /// `send_later_base_revision` (TEXT, NULL for the Node's current revision) and
    /// `send_later_carries_markdown` (0/1). The journal belongs to the guarded Node-mode
    /// schema and may be created on a later launch, so the columns are also added then
    /// (every launch, when missing). A migration step (`allow-migration`, P6-f): it runs on
    /// each launch inside `migrate`'s step list, before ImportPending, with nothing attached,
    /// so it reads only the app DB's own journal, which an unsplit store still holds; after
    /// the split the app DB has none and it reads nothing.
    private func migrateMailIntentSendLater() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v81-mail-intent-send-later", foreignKeyChecks: .immediate) { database in
            try Self.addMailIntentSendLaterColumns(database)
        }
        migrator.registerMigration("v82-node-bulk-hidden", foreignKeyChecks: .immediate) { database in
            try Self.createNodeBulkHiddenTables(database)
        }
        try migrator.migrate(databasePool)
        let missing = try databasePool.read { database in
            try database.tableExists("mail_intent_journal")
                && !(try database.columns(in: "mail_intent_journal").contains { $0.name == "send_later_carries_markdown" })
        }
        // Idempotent: adds nothing until the journal is in its final (v4) shape.
        if missing { try databasePool.write { try Self.addMailIntentSendLaterColumns($0) } }
    }

    /// Only on the journal's final shape: the v4 rebuild copies rows with `SELECT *`, so the
    /// columns must never be added to an older table that v4 will still rebuild.
    private static func addMailIntentSendLaterColumns(_ database: Database) throws {
        guard try database.tableExists("mail_intent_journal"),
              try Bool.fetchOne(database, sql: "SELECT EXISTS(SELECT 1 FROM grdb_migrations WHERE identifier = ?)",
                                arguments: [nodeModeMailIntentFolderActionsMigration]) == true
        else { return }
        try addColumnIfMissing(
            database: database, table: "mail_intent_journal", column: "send_later_base_revision",
            definition: "TEXT CHECK (send_later_base_revision IS NULL OR (kind = 'save_draft' AND length(send_later_base_revision) BETWEEN 1 AND 20))"
        )
        try addColumnIfMissing(
            database: database, table: "mail_intent_journal", column: "send_later_carries_markdown",
            definition: "INTEGER NOT NULL DEFAULT 0 CHECK (send_later_carries_markdown IN (0, 1))"
        )
    }

    #if DEBUG
    /// Ends a rule's hold on a message (see `migrateRuleMoveCompletion`). The row stays, so
    /// no rule applies to the message again.
    @discardableResult
    private static func releaseRuleHolds(messageID: MessageID, database: Database) throws -> Bool {
        try database.execute(
            sql: """
                UPDATE mail_rule_message_actions SET released_at = ?
                WHERE message_id = ? AND action IN ('skipInbox', 'moveToJunk') AND released_at IS NULL
                """,
            arguments: [Date().timeIntervalSince1970, messageID.rawValue]
        )
        return database.changesCount > 0
    }
    #endif

    #if DEBUG
    /// A sync that stores a message in the Inbox releases a rule's hold on it once the rule's
    /// move has completed and the copy is not the one that was moved (a stale listing of the
    /// old copy must not un-hide it). A move still queued keeps its hold.
    private static func releaseCompletedRuleHolds(
        messageID: MessageID, accountID: AccountID, mailboxPath: String,
        uidValidity: Int, uid: Int, database: Database
    ) throws {
        guard try isInboxPath(accountID: accountID, path: mailboxPath, database: database) else { return }
        try database.execute(
            sql: """
                UPDATE mail_rule_message_actions SET released_at = ?
                WHERE message_id = ? AND action IN ('skipInbox', 'moveToJunk') AND released_at IS NULL
                  AND moved_uid IS NOT NULL
                  AND NOT (moved_uid_validity = ? AND moved_uid = ?)
                """,
            arguments: [Date().timeIntervalSince1970, messageID.rawValue, uidValidity, uid]
        )
    }
    #endif

    #if DEBUG
    /// Records a message's Bcc. A copy that doesn't name one (an Archive copy whose server
    /// dropped the header) never erases what another copy recorded.
    static func recordBcc(_ bcc: [EmailAddress], messageID: MessageID, database: Database) throws {
        guard !bcc.isEmpty else { return }
        try database.execute(
            sql: "UPDATE messages SET bcc_emails = ? WHERE id = ?",
            arguments: [bcc.map(\.rawValue).joined(separator: "\n"), messageID.rawValue]
        )
    }
    #endif

    static func registerLegacyPairingRemovalV51(on migrator: inout DatabaseMigrator) {
        migrator.registerMigration("v51-remove-legacy-device-pairing-state") { database in
            // Triggers attached to ordinary mail tables must be removed before their
            // projection target disappears or later account/mail writes will fail.
            for type in ["trigger", "view", "index"] {
                let names = try String.fetchAll(
                    database,
                    sql: """
                        SELECT name
                        FROM sqlite_master
                        WHERE type = ?
                          AND (
                              name LIKE 'device_projection%'
                              OR name LIKE 'device_compose%'
                              OR name LIKE 'device_send%'
                          )
                        ORDER BY name
                        """,
                    arguments: [type]
                )
                for name in names {
                    let quotedName = name.replacingOccurrences(of: "\"", with: "\"\"")
                    try database.execute(sql: "DROP \(type.uppercased()) IF EXISTS \"\(quotedName)\"")
                }
            }
            try database.execute(sql: """
                DROP INDEX IF EXISTS messages_device_smart_inbox_projection;
                DROP INDEX IF EXISTS send_requests_device_approval_queue;
                """)

            // Pairing clients were removed in the clean break. Child tables are
            // dropped before their referenced parents; their rows are not preserved.
            try database.execute(sql: """
                DROP TABLE IF EXISTS device_compose_recovery_credentials;
                DROP TABLE IF EXISTS device_compose_mutation_recovery_payloads;
                DROP TABLE IF EXISTS device_compose_mutation_receipts;
                DROP TABLE IF EXISTS device_send_reviews;
                DROP TABLE IF EXISTS device_projection_pages;
                DROP TABLE IF EXISTS device_projection_history;
                DROP TABLE IF EXISTS device_projection_head;
                DROP TABLE IF EXISTS device_projection_source_generation;
                """)
        }
    }

    /// Additive and idempotent (never an edit of an applied migration): a
    /// partial expression index for finding a send request's approval jobs
    /// by their payload, whatever their idempotency key.
    static let approvedDeliveryRequestIndex = "durable_jobs_approved_delivery_request"

    static func ensureApprovedDeliveryRequestIndex(_ database: Database) throws {
        try database.execute(sql: """
            CREATE INDEX IF NOT EXISTS \(approvedDeliveryRequestIndex)
                ON durable_jobs (json_extract(payload_json, '$.requestID'))
                WHERE kind = 'approved-delivery'
            """)
    }

    private static func sanitizeLegacyDeviceComposeMutationReceipts(
        _ database: Database
    ) throws {
        try database.execute(
            sql: """
                UPDATE device_compose_mutation_receipts
                SET response_json = CASE
                    WHEN json_valid(response_json) = 0 THEN json_object(
                        'kind', 'invalid',
                        'draftID', '',
                        'draftHash', '',
                        'deletedHash', NULL
                    )
                    WHEN method IN (
                        'compose.draftCreate',
                        'compose.replyBegin',
                        'compose.attachmentPut',
                        'compose.attachmentRemove'
                    ) THEN json_object(
                        'kind', 'draft',
                        'draftID', json_extract(response_json, '$.draft.id'),
                        'draftHash', json_extract(response_json, '$.draft.contentHash'),
                        'deletedHash', NULL
                    )
                    WHEN method = 'compose.draftUpdate'
                         AND json_extract(response_json, '$.outcome') = 'conflict'
                    THEN json_object(
                        'kind', 'conflict',
                        'draftID', json_extract(response_json, '$.conflict.authoritative.id'),
                        'draftHash', json_extract(response_json, '$.conflict.authoritative.contentHash'),
                        'deletedHash', NULL
                    )
                    WHEN method = 'compose.draftUpdate' THEN json_object(
                        'kind', 'draft',
                        'draftID', json_extract(response_json, '$.draft.id'),
                        'draftHash', json_extract(response_json, '$.draft.contentHash'),
                        'deletedHash', NULL
                    )
                    WHEN method = 'compose.draftDelete' THEN json_object(
                        'kind', 'deleted',
                        'draftID', json_extract(response_json, '$.draftID'),
                        'draftHash', json_extract(response_json, '$.deletedHash'),
                        'deletedHash', json_extract(response_json, '$.deletedHash')
                    )
                    ELSE json_object(
                        'kind', 'invalid',
                        'draftID', '',
                        'draftHash', '',
                        'deletedHash', NULL
                    )
                END
                WHERE state = 'completed'
                  AND response_json IS NOT NULL
                  -- Approval decisions use the same durable receipt table,
                  -- but their completed response is a protocol result rather
                  -- than a compose recovery descriptor.
                  AND method <> 'approval-decision-v1'
                  AND CASE
                      WHEN json_valid(response_json) = 0 THEN 1
                      ELSE json_extract(response_json, '$.kind') IS NULL
                  END
                """
        )
    }

    public var accounts: [Account] {
        (try? readAccounts()) ?? []
    }

    public func smartInboxClassificationCache() throws -> [MessageID: SmartInboxClassificationCacheRecord] {
        let rows = try fetchRows("SELECT * FROM smart_inbox_classification_cache ORDER BY message_id")
        return Dictionary(uniqueKeysWithValues: try rows.map { row in
            guard let category = SmartCategory(rawValue: row["category"]) else {
                throw PlainpostError.validationFailed("Smart Inbox cache category is invalid.")
            }
            let record = SmartInboxClassificationCacheRecord(
                messageID: MessageID(row["message_id"]),
                sourceFingerprint: row["source_fingerprint"],
                category: category,
                priority: SmartPriority(rawValue: row["priority"]) ?? .normal,
                requiresAction: row["requires_action"],
                confidence: row["confidence"],
                labelMatches: try decodeSmartInboxLabelMatches(row["label_matches_json"]),
                catalogFingerprint: row["catalog_fingerprint"],
                providerID: row["provider_id"],
                modelID: row["model_id"],
                classifiedAt: Date(timeIntervalSince1970: row["classified_at"])
            )
            return (record.messageID, record)
        })
    }

    public func cachedTranslation(
        messageID: MessageID,
        targetLanguageID: String
    ) throws -> CachedMessageTranslation? {
        guard let row = try fetchRows(
            """
            SELECT message_id, target_language_id, source_fingerprint, provider_id, model_id,
                contract_version, body_kind, translated_body, created_at, updated_at,
                source_account_id, source_generation
            FROM message_translations
            WHERE message_id = ? AND target_language_id = ?
            """,
            [messageID.rawValue, targetLanguageID]
        ).first else {
            return nil
        }
        // A translation kept under a source generation is used only while the account is still at it (P6-e,
        // decision 7's check at use): one a source flip left behind reads as absent.
        if let account = row["source_account_id"] as String?, let generation = row["source_generation"] as Int64?,
           try sourceFence().generation(accountID: AccountID(account)) != generation {
            return nil
        }
        guard let bodyKind = EmailBodyKind(rawValue: row["body_kind"]) else {
            throw PlainpostError.validationFailed("Message translation cache body kind is invalid.")
        }
        return CachedMessageTranslation(
            messageID: MessageID(row["message_id"]),
            targetLanguageID: row["target_language_id"],
            sourceFingerprint: row["source_fingerprint"],
            providerID: row["provider_id"],
            modelID: row["model_id"],
            contractVersion: row["contract_version"],
            bodyKind: bodyKind,
            translatedBody: row["translated_body"],
            createdAt: Date(timeIntervalSince1970: row["created_at"]),
            updatedAt: Date(timeIntervalSince1970: row["updated_at"])
        )
    }

    public func compareAndSaveCachedTranslation(
        _ translation: CachedMessageTranslation,
        expectedSourceFingerprint: String
    ) throws -> MailTranslationCacheSaveResult {
        try compareAndSaveCachedTranslation(
            translation, expectedSourceFingerprint: expectedSourceFingerprint,
            expectedDirectSourceGeneration: nil
        )
    }

    public func compareAndSaveCachedTranslation(
        _ translation: CachedMessageTranslation,
        expectedSourceFingerprint: String,
        expectedDirectSourceGeneration: Int64
    ) throws -> MailTranslationCacheSaveResult {
        try compareAndSaveCachedTranslation(
            translation, expectedSourceFingerprint: expectedSourceFingerprint,
            expectedDirectSourceGeneration: Optional(expectedDirectSourceGeneration)
        )
    }

    private func compareAndSaveCachedTranslation(
        _ translation: CachedMessageTranslation,
        expectedSourceFingerprint: String,
        expectedDirectSourceGeneration: Int64?
    ) throws -> MailTranslationCacheSaveResult {
        guard translation.sourceFingerprint == expectedSourceFingerprint else {
            return .sourceChanged
        }
        // The body the translation read, from the core: a message with no text part (an HTML-only newsletter) shows
        // its preview as its text, and an empty HTML body is none, as `MessageSummary` has them.
        let source = try coreReads().messages(ids: [translation.messageID]).first
        // The source the translation started under, Direct or Sync Node: a translation reads only the local body
        // and writes only this cache, so a Sync Node account's message is kept like a Direct one's. A source change
        // since (a switch moves the generation) refuses it: read before the write and kept on the row, checked
        // again after the commit and when the cache is read (P6-e, decision 7).
        var fenced: (fence: CoreSourceFence, accountID: AccountID, generation: Int64)?
        if let expectedDirectSourceGeneration {
            let ownership = try databasePool.read { database in
                try Self.messageRelationOwnership(
                    messageID: translation.messageID.rawValue, explicitAccountID: nil, database: database
                )
            }
            guard ownership.kind == .account, let owner = ownership.owner else {
                throw NodeMailModeStoreError.generationConflict
            }
            let fence = try sourceFence()
            try fence.require(.unchanged, accountID: AccountID(owner), generation: expectedDirectSourceGeneration)
            fenced = (fence, AccountID(owner), expectedDirectSourceGeneration)
        }
        do {
            let saved: MailTranslationCacheSaveResult = try databasePool.write { database in
                guard let source, !source.isDeleted,
                      MailTranslationFingerprint.source(
                          messageID: translation.messageID,
                          plainBody: source.body,
                          htmlBody: source.bodyHTML
                      ) == expectedSourceFingerprint
                else {
                    return .sourceChanged
                }

                try database.execute(
                    sql: """
                        INSERT INTO message_translations (
                            message_id, target_language_id, source_fingerprint, provider_id, model_id,
                            contract_version, body_kind, translated_body, created_at, updated_at,
                            source_account_id, source_generation
                        ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
                        ON CONFLICT(message_id, target_language_id) DO UPDATE SET
                            source_fingerprint = excluded.source_fingerprint,
                            provider_id = excluded.provider_id,
                            model_id = excluded.model_id,
                            contract_version = excluded.contract_version,
                            body_kind = excluded.body_kind,
                            translated_body = excluded.translated_body,
                            updated_at = excluded.updated_at,
                            source_account_id = excluded.source_account_id,
                            source_generation = excluded.source_generation
                        """,
                    arguments: [
                        translation.messageID.rawValue,
                        translation.targetLanguageID,
                        translation.sourceFingerprint,
                        translation.providerID,
                        translation.modelID,
                        translation.contractVersion,
                        translation.bodyKind.rawValue,
                        translation.translatedBody,
                        translation.createdAt.timeIntervalSince1970,
                        translation.updatedAt.timeIntervalSince1970,
                        fenced?.accountID.rawValue,
                        fenced?.generation,
                    ]
                )
                return .saved
            }
            // A flip that landed between the read and the commit: the row just written goes (by its key and
            // generation, so a newer one written meanwhile stays), and the save is refused.
            if saved == .saved, let fenced,
               try !fenced.fence.isCurrent(accountID: fenced.accountID, generation: fenced.generation) {
                try databasePool.write { database in
                    try database.execute(
                        sql: """
                            DELETE FROM message_translations
                            WHERE message_id = ? AND target_language_id = ? AND source_generation = ?
                            """,
                        arguments: [translation.messageID.rawValue, translation.targetLanguageID, fenced.generation]
                    )
                }
                throw NodeMailModeStoreError.generationConflict
            }
            return saved
        } catch let error as NodeMailModeStoreError {
            throw error
        } catch {
            throw databaseError(error)
        }
    }

    public func smartInboxBatchProfile(
        providerID: String,
        modelID: String,
        classifierDiscriminator: String
    ) throws -> SmartInboxBatchProfile? {
        guard let row = try fetchRows(
            """
            SELECT provider_id, model_id, classifier_discriminator, max_message_count,
                max_prompt_characters, memory_ceiling_bytes, benchmarked_at
            FROM smart_inbox_batch_profiles
            WHERE provider_id = ? AND model_id = ? AND classifier_discriminator = ?
            """,
            [providerID, modelID, classifierDiscriminator]
        ).first else { return nil }
        let memoryCeilingBytes: Int64? = row["memory_ceiling_bytes"]
        return SmartInboxBatchProfile(
            providerID: row["provider_id"],
            modelID: row["model_id"],
            classifierDiscriminator: row["classifier_discriminator"],
            maxMessageCount: row["max_message_count"],
            maxPromptCharacters: row["max_prompt_characters"],
            memoryCeilingBytes: memoryCeilingBytes.map(UInt64.init),
            benchmarkedAt: Date(timeIntervalSince1970: row["benchmarked_at"])
        )
    }

    public func saveSmartInboxBatchProfile(_ profile: SmartInboxBatchProfile) throws {
        guard profile.maxMessageCount > 0, profile.maxPromptCharacters > 0 else {
            throw PlainpostError.validationFailed("Smart Inbox batch profile limits must be positive.")
        }
        guard profile.memoryCeilingBytes.map({ $0 <= UInt64(Int64.max) }) ?? true else {
            throw PlainpostError.validationFailed("Smart Inbox batch profile memory ceiling is too large.")
        }
        try databasePool.write { database in
            try Self.createSmartInboxBatchProfilesTable(database)
            try database.execute(
                sql: """
                    INSERT INTO smart_inbox_batch_profiles (
                        provider_id, model_id, classifier_discriminator, max_message_count,
                        max_prompt_characters, memory_ceiling_bytes, benchmarked_at
                    ) VALUES (?, ?, ?, ?, ?, ?, ?)
                    ON CONFLICT(provider_id, model_id, classifier_discriminator) DO UPDATE SET
                        max_message_count = excluded.max_message_count,
                        max_prompt_characters = excluded.max_prompt_characters,
                        memory_ceiling_bytes = excluded.memory_ceiling_bytes,
                        benchmarked_at = excluded.benchmarked_at
                    """,
                arguments: [
                    profile.providerID,
                    profile.modelID,
                    profile.classifierDiscriminator,
                    profile.maxMessageCount,
                    profile.maxPromptCharacters,
                    profile.memoryCeilingBytes.map(Int64.init),
                    profile.benchmarkedAt.timeIntervalSince1970,
                ]
            )
        }
    }

    private static func createSmartInboxBatchProfilesTable(_ database: Database) throws {
        try database.execute(sql: """
            CREATE TABLE IF NOT EXISTS smart_inbox_batch_profiles (
                provider_id TEXT NOT NULL,
                model_id TEXT NOT NULL,
                classifier_discriminator TEXT NOT NULL,
                max_message_count INTEGER NOT NULL CHECK (max_message_count > 0),
                max_prompt_characters INTEGER NOT NULL CHECK (max_prompt_characters > 0),
                memory_ceiling_bytes INTEGER,
                benchmarked_at REAL NOT NULL,
                PRIMARY KEY (provider_id, model_id, classifier_discriminator)
            );
            """)
    }

    private struct LegacyMailLabelVariant {
        let title: String
        let count: Int
    }

    private static func backfillLegacyMailLabels(_ database: Database) throws {
        let rows = try Row.fetchAll(
            database,
            sql: """
                SELECT id, labels_json
                FROM messages
                WHERE labels_json <> '' AND labels_json <> '[]'
                ORDER BY id
                """
        )
        var variantCounts: [String: [String: Int]] = [:]
        var messageRelationships: [String: Set<String>] = [:]

        for row in rows {
            let messageID: String = row["id"]
            let labelsJSON: String = row["labels_json"]
            let labels = try JSONDecoder().decode([String].self, from: Data(labelsJSON.utf8))
            for rawTitle in labels {
                let title = rawTitle.trimmingCharacters(in: .whitespacesAndNewlines)
                let normalizedTitle = normalizeMailLabelTitle(title)
                guard !normalizedTitle.isEmpty else { continue }
                variantCounts[normalizedTitle, default: [:]][title, default: 0] += 1
                messageRelationships[messageID, default: []].insert(normalizedTitle)
            }
        }

        let now = Date().timeIntervalSince1970
        var definitionsByNormalizedTitle: [String: (id: String, title: String)] = [:]
        for normalizedTitle in variantCounts.keys.sorted() {
            let variants = variantCounts[normalizedTitle, default: [:]]
                .map { LegacyMailLabelVariant(title: $0.key, count: $0.value) }
                .sorted { lhs, rhs in
                    if lhs.count != rhs.count { return lhs.count > rhs.count }
                    let comparison = lhs.title.localizedCaseInsensitiveCompare(rhs.title)
                    if comparison != .orderedSame { return comparison == .orderedAscending }
                    return lhs.title < rhs.title
                }
            guard let chosen = variants.first else { continue }
            let labelID = legacyMailLabelID(normalizedTitle: normalizedTitle)
            definitionsByNormalizedTitle[normalizedTitle] = (labelID, chosen.title)
            try database.execute(
                sql: """
                    INSERT OR IGNORE INTO mail_labels (
                        id, title, normalized_title, description, smart_inbox_enabled,
                        scope_account_id, created_at, updated_at
                    ) VALUES (?, ?, ?, '', 0, NULL, ?, ?)
                    """,
                arguments: [labelID, chosen.title, normalizedTitle, now, now]
            )

            let resultData = try JSONSerialization.data(
                withJSONObject: [
                    "chosenTitle": chosen.title,
                    "discardedVariants": variants.dropFirst().map(\.title),
                    "normalizedTitle": normalizedTitle,
                ],
                options: [.sortedKeys]
            )
            try database.execute(
                sql: """
                    INSERT OR IGNORE INTO audit_entries (
                        id, actor_id, action, target_type, target_id, result, occurred_at
                    ) VALUES (?, 'migration-v27', 'mail_label.legacy_backfill',
                        'mail_label', ?, ?, ?)
                    """,
                arguments: [
                    "aud-v27-\(legacyMailLabelDigest(normalizedTitle))",
                    labelID,
                    String(decoding: resultData, as: UTF8.self),
                    now,
                ]
            )
        }

        for messageID in messageRelationships.keys.sorted() {
            let definitions = messageRelationships[messageID, default: []]
                .compactMap { definitionsByNormalizedTitle[$0] }
                .sorted { lhs, rhs in
                    let comparison = lhs.title.localizedCaseInsensitiveCompare(rhs.title)
                    if comparison != .orderedSame { return comparison == .orderedAscending }
                    return lhs.id < rhs.id
                }
            for definition in definitions {
                try database.execute(
                    sql: """
                        INSERT OR IGNORE INTO message_label_assignments (
                            message_id, label_id, source_kind, source_id, created_at
                        ) VALUES (?, ?, 'user', '', ?)
                        """,
                    arguments: [messageID, definition.id, now]
                )
            }
            let titles = definitions.map(\.title)
            try database.execute(
                sql: "UPDATE messages SET labels_json = ? WHERE id = ?",
                arguments: [labelsJSON(titles), messageID]
            )
            // The search row's label text: DEBUG only (P4-f3), as Swift writes no search row in a
            // release build; the core indexes the message again when it next writes it.
            #if DEBUG
            if try database.tableExists("mail_search_documents") {
                try Self.refreshSearchProjectionIfIndexable(
                    messageID: MessageID(messageID),
                    database: database
                )
            }
            #endif
        }
    }

    private static func normalizeMailLabelTitle(_ title: String) -> String {
        title.folding(
            options: [.caseInsensitive, .diacriticInsensitive],
            locale: Locale(identifier: "en_US_POSIX")
        )
            .trimmingCharacters(in: .whitespacesAndNewlines)
            .lowercased()
            .precomposedStringWithCanonicalMapping
    }

    private static func legacyMailLabelDigest(_ normalizedTitle: String) -> String {
        SHA256.hash(data: Data(normalizedTitle.utf8))
            .map { String(format: "%02x", $0) }
            .joined()
    }

    private static func legacyMailLabelID(normalizedTitle: String) -> String {
        "legacy-label-\(legacyMailLabelDigest(normalizedTitle))"
    }

    #if DEBUG
    private func acknowledgeDesiredSeenIfObserved(
        messageID: MessageID,
        observedSeen: Bool,
        database: Database
    ) throws {
        guard try desiredSeenState(messageID: messageID, database: database) == observedSeen else {
            return
        }
        try database.execute(
            sql: "DELETE FROM message_seen_intents WHERE message_id = ?",
            arguments: [messageID.rawValue]
        )
    }
    #endif

    public var auditEntries: [AuditEntry] {
        combinedAuditEntries()
    }

    public func recentAuditEntries(limit: Int) throws -> [AuditEntry] {
        guard limit > 0 else { return [] }
        return Array(combinedAuditEntries().suffix(limit).reversed())
    }

    public func recentAuditEntries(
        limit: Int,
        accountID: AccountID,
        sourceGeneration: Int64
    ) throws -> [AuditEntry] {
        try recentTimestampedAuditEntries(
            limit: limit, accountID: accountID, sourceGeneration: sourceGeneration
        ).map(\.entry)
    }

    /// The account-scoped audit query with each entry's own time, for the export.
    public func recentTimestampedAuditEntries(
        limit: Int,
        accountID: AccountID,
        sourceGeneration: Int64
    ) throws -> [TimestampedAuditEntry] {
        // The file log retains ownership while AuditEntry intentionally does not.
        // Filter both stores before applying the display limit.
        let persisted = try auditLog.timestampedEntries(ownerAccountID: accountID.rawValue)
        try sourceFence().require(.direct, accountID: accountID, generation: sourceGeneration)
        return try databasePool.read { database in
            guard limit > 0 else { return [] }
            let pending = try Row.fetchAll(
                database,
                sql: """
                    SELECT id, actor_id, action, target_type, target_id, result, occurred_at
                    FROM audit_entries
                    WHERE ownership_kind = 'account' AND owner_account_id = ?
                    ORDER BY rowid
                    """,
                arguments: [accountID.rawValue]
            ).map { row in
                TimestampedAuditEntry(
                    entry: decodeAuditEntry(row),
                    occurredAt: (row["occurred_at"] as Double?).map(Date.init(timeIntervalSince1970:))
                )
            }
            var seen = Set<String>()
            let owned = (persisted + pending).filter { seen.insert($0.entry.id).inserted }
            return Array(owned.suffix(limit).reversed())
        }
    }

    public func saveDurableOperationArtifact(
        _ artifact: DurableOperationArtifact,
        forJobID jobID: String
    ) throws {
        // The source the job started under, read before the write and kept on the row (P6-e, decision 7).
        let jobPayload = try databasePool.read { database in
            try String.fetchOne(database, sql: "SELECT payload_json FROM durable_jobs WHERE id = ? AND kind = 'ai-operation'",
                                arguments: [jobID])
        }
        let fenced = try jobPayload.flatMap { payload in
            try fenceAIArtifact(try JSONDecoder().decode(PlainpostAIOperationInput.self, from: Data(payload.utf8)))
        }
        try databasePool.write { database in
            guard let jobRow = try Row.fetchOne(
                database,
                sql: "SELECT kind, payload_json, owner_account_id, ownership_kind FROM durable_jobs WHERE id = ?",
                arguments: [jobID]
            ),
            let jobKind = PlainpostOperationKind(rawValue: jobRow["kind"] as String) else {
                throw PlainpostError.validationFailed("The artifact job is missing or invalid.")
            }
            let descriptor = try Self.requiredJobOwnership(jobID: jobID, database: database)
            if jobKind == .aiOperation {
                let input = try JSONDecoder().decode(
                    PlainpostAIOperationInput.self,
                    from: Data((jobRow["payload_json"] as String).utf8)
                )
                // The job read in the transaction is the one fenced before it.
                guard input.expectedDirectSourceGeneration == fenced?.generation,
                      input.expectedDirectSourceGeneration == nil || input.accountID == fenced?.accountID else {
                    throw NodeMailModeStoreError.generationConflict
                }
            }
            try Self.validateArtifact(
                artifact,
                forJobID: jobID,
                jobKind: jobKind,
                jobPayloadJSON: jobRow["payload_json"],
                descriptor: descriptor,
                database: database
            )
            try database.execute(
                sql: """
                    INSERT OR REPLACE INTO durable_operation_artifacts (
                        id, kind, record_id, payload_json, created_at, owner_account_id,
                        ownership_kind, source_generation
                    ) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
                    """,
                arguments: [
                    artifact.id, artifact.kind, artifact.recordID, artifact.payloadJSON,
                    artifact.createdAt.timeIntervalSince1970, descriptor.owner,
                    descriptor.kind.rawValue, fenced?.generation,
                ]
            )
        }
        try confirmAIArtifact(artifact.id, fenced: fenced)
    }

    /// Step 1 of an AI artifact's fence (P6-e, decision 7): the source the operation started under, required now.
    /// Nil for an operation that names no generation.
    private func fenceAIArtifact(
        _ input: PlainpostAIOperationInput
    ) throws -> (fence: CoreSourceFence, accountID: AccountID, generation: Int64)? {
        guard let generation = input.expectedDirectSourceGeneration else { return nil }
        guard let accountID = input.accountID else { throw NodeMailModeStoreError.generationConflict }
        let fence = try sourceFence()
        try fence.require(Self.aiArtifactRequirement(input), accountID: accountID, generation: generation)
        return (fence, accountID, generation)
    }

    /// Step 2: after the commit, an artifact whose source moved meanwhile goes (by its ID and generation) and the
    /// save is refused.
    private func confirmAIArtifact(
        _ id: String, fenced: (fence: CoreSourceFence, accountID: AccountID, generation: Int64)?
    ) throws {
        guard let fenced, try !fenced.fence.isCurrent(accountID: fenced.accountID, generation: fenced.generation) else { return }
        try databasePool.write { database in
            try database.execute(
                sql: "DELETE FROM durable_operation_artifacts WHERE id = ? AND source_generation = ?",
                arguments: [id, fenced.generation]
            )
        }
        throw NodeMailModeStoreError.generationConflict
    }

    private static func validateArtifact(
        _ artifact: DurableOperationArtifact,
        forJobID jobID: String,
        jobKind: PlainpostOperationKind,
        jobPayloadJSON: String,
        descriptor: OwnershipClassification,
        database: Database
    ) throws {
        switch jobKind {
        case .aiOperation:
            let input = try JSONDecoder().decode(
                PlainpostAIOperationInput.self,
                from: Data(jobPayloadJSON.utf8)
            )
            guard artifact.kind == input.operation.rawValue,
                  artifact.recordID == input.recordID,
                  let payload = try? JSONDecoder().decode(
                      PlainpostLocalAIArtifactPayload.self,
                      from: Data(artifact.payloadJSON.utf8)
                  ),
                  aiArtifactPayload(payload, matches: input) else {
                throw PlainpostError.validationFailed("The AI artifact does not match its persisted job.")
            }
            let resolved = try operationOwnership(
                kind: jobKind,
                payloadJSON: jobPayloadJSON,
                database: database,
                resolutionMode: .migration(explicit: descriptor)
            )
            guard resolved.kind == descriptor.kind, resolved.owner == descriptor.owner else {
                throw PlainpostError.validationFailed("The AI artifact job ownership is inconsistent.")
            }
            if input.operation == .draftReply {
                let expectedDraftID = "drf_ai_\(jobID)"
                let expectedSourceThreadID: ThreadID?
                switch input.conversationReferenceKind {
                case .thread:
                    expectedSourceThreadID = ThreadID(input.recordID)
                case .message:
                    let sourceThreadID = try coreReads(attachedTo: database).messageOwner(input.recordID)?.threadID
                    expectedSourceThreadID = sourceThreadID.map { ThreadID($0) }
                case nil:
                    expectedSourceThreadID = nil
                }
                guard descriptor.kind == .account,
                      let owner = descriptor.owner,
                      payload.resultRecordID == expectedDraftID,
                      let draftJSON = try coreReads(attachedTo: database).drafts(.init(ids: [expectedDraftID])).first?.payloadJSON,
                      let draft = try? JSONDecoder().decode(
                          Draft.self,
                          from: Data(draftJSON.utf8)
                      ),
                      draft.id.rawValue == expectedDraftID,
                      draft.accountID.rawValue == owner,
                      draft.createdBy == "local-operation-agent",
                      draft.aiGenerated,
                      draft.sourceThreadID == expectedSourceThreadID else {
                    throw PlainpostError.validationFailed("The reply artifact does not reference the draft produced by its job.")
                }
                try database.execute(
                    sql: "INSERT OR REPLACE INTO durable_job_produced_drafts (job_id, draft_id) VALUES (?, ?)",
                    arguments: [jobID, expectedDraftID]
                )
            }
        case .approvedDelivery, .denySend:
            throw PlainpostError.validationFailed("This operation kind does not produce a durable artifact.")
        }
    }

    public func saveTypedAIOperationArtifact(
        _ artifact: DurableOperationArtifact,
        input: PlainpostAIOperationInput
    ) throws {
        guard artifact.kind == input.operation.rawValue,
              artifact.recordID == input.recordID,
              let payload = try? JSONDecoder().decode(
                  PlainpostLocalAIArtifactPayload.self,
                  from: Data(artifact.payloadJSON.utf8)
              ),
              Self.aiArtifactPayload(payload, matches: input) else {
            throw PlainpostError.validationFailed("The typed AI artifact does not match its operation input.")
        }
        let fenced = try fenceAIArtifact(input)
        try databasePool.write { database in
            let descriptor = try Self.operationOwnership(
                kind: .aiOperation,
                payloadJSON: String(decoding: try JSONEncoder().encode(input), as: UTF8.self),
                database: database
            )
            if input.operation == .draftReply {
                guard descriptor.kind == .account,
                      let descriptorOwner = descriptor.owner,
                      let resultDraftID = payload.resultRecordID,
                      try Self.coreReads(attachedTo: database).drafts(.init(ids: [resultDraftID])).first?.ownerAccountID
                          == descriptorOwner else {
                    throw PlainpostError.validationFailed("The reply artifact draft does not match its operation owner.")
                }
            }
            try database.execute(
                sql: """
                    INSERT OR REPLACE INTO durable_operation_artifacts (
                        id, kind, record_id, payload_json, created_at, owner_account_id,
                        ownership_kind, source_generation
                    ) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
                    """,
                arguments: [
                    artifact.id, artifact.kind, artifact.recordID, artifact.payloadJSON,
                    artifact.createdAt.timeIntervalSince1970, descriptor.owner,
                    descriptor.kind.rawValue, fenced?.generation,
                ]
            )
        }
        try confirmAIArtifact(artifact.id, fenced: fenced)
    }

    private static func aiArtifactPayload(
        _ payload: PlainpostLocalAIArtifactPayload,
        matches input: PlainpostAIOperationInput
    ) -> Bool {
        switch input.operation {
        case .summarizeThread, .summarizeMessage, .answerThreadQuestion:
            return payload.text != nil && payload.resultRecordID == input.recordID
        case .translateMessage:
            return payload.resultRecordID == input.recordID
                && payload.translatedBodyKind != nil
                && payload.translatedBody != nil
                && payload.sourceFingerprint != nil
        case .answerMailboxQuestion:
            return payload.text != nil
        case .draftReply:
            return payload.resultRecordID?.isEmpty == false
        case .rewriteDraft:
            return payload.text != nil && payload.resultRecordID == input.recordID
        case .classifyMessage:
            return payload.resultRecordID == input.recordID && payload.category != nil
        case .recategorizeInbox:
            return payload.categorizedMessageCount != nil
                && payload.failedMessageCount != nil
        case .learnWritingStyle:
            return payload.text != nil && payload.resultRecordID == input.recordID
        case .autoDraft:
            // Its result is the saved Auto Draft; it writes no artifact.
            return false
        }
    }

    public func durableOperationArtifact(id: String) throws -> DurableOperationArtifact {
        let row = try fetchRows(
            """
            SELECT id, kind, record_id, payload_json, created_at, owner_account_id, ownership_kind, source_generation
            FROM durable_operation_artifacts WHERE id = ?;
            """,
            [id]
        ).first
        guard let row, try artifactSourceIsCurrent(row) else {
            throw PlainpostError.notFound("Durable operation artifact not found.")
        }
        return DurableOperationArtifact(
            id: row["id"],
            kind: row["kind"],
            recordID: row["record_id"],
            payloadJSON: row["payload_json"],
            createdAt: Date(timeIntervalSince1970: row["created_at"])
        )
    }

    public func durableOperationArtifact(id: String, accountID: AccountID) throws -> DurableOperationArtifact {
        let row = try fetchRows(
            """
                SELECT id, kind, record_id, payload_json, created_at, owner_account_id, ownership_kind, source_generation
                FROM durable_operation_artifacts
                WHERE id = ? AND ownership_kind = 'account' AND owner_account_id = ?
                """,
            [id, accountID.rawValue]
        ).first
        guard let row, try artifactSourceIsCurrent(row) else {
            throw PlainpostError.permissionDenied("The operation artifact does not belong to the selected account.")
        }
        return DurableOperationArtifact(
            id: row["id"], kind: row["kind"], recordID: row["record_id"],
            payloadJSON: row["payload_json"],
            createdAt: Date(timeIntervalSince1970: row["created_at"])
        )
    }

    /// Step 3 of an artifact's fence (P6-e, decision 7): an artifact kept under a source generation is used only
    /// while its account is still at it; one a flip left behind reads as absent.
    private func artifactSourceIsCurrent(_ row: Row) throws -> Bool {
        guard let generation = row["source_generation"] as Int64? else { return true }
        guard (row["ownership_kind"] as String?) == "account", let owner = row["owner_account_id"] as String? else { return false }
        return try sourceFence().generation(accountID: AccountID(owner)) == generation
    }

    /// Deletes the account (core-account-registry design §2.5, CR-10). The core's part goes first: a purge fenced by the
    /// source generation the caller read (`PurgeAccountMail`), then `DeleteAccount`, which records the deletion (and
    /// resumes it after a crash), removes the account's mail, calendar, vault secrets and registry row and emits
    /// `AccountsChanged`. The app DB's part follows (`commitAccountDeletion`). A failure after the purge throws
    /// `AccountDeletionCleanupPendingError`: once the registry has dropped the account, `AccountJanitor` finishes the
    /// app DB's part at the next `AccountsChanged` or writer open. `credentials` is only a DEBUG seeding store's
    /// without a core writer, which removes the account's vault records as the core's `DeleteAccount` would.
    public func deleteAccountData(
        accountID: AccountID,
        credentials: any CredentialVault
    ) async throws {
        try await deleteAccountData(
            accountID: accountID, expectedDirectSourceGeneration: nil, expectedNodeSourceGeneration: nil,
            credentials: credentials
        )
    }

    /// Removes a mirrored Sync Node account from this device while its source is still the
    /// Node-backed one the caller read. The Node keeps the account and its mail.
    public func deleteNodeBackedAccountData(
        accountID: AccountID,
        expectedSourceGeneration: Int64,
        credentials: any CredentialVault
    ) async throws {
        let source = try mailSource(accountID: accountID)
        guard source.kind == .nodeBacked, source.generation == expectedSourceGeneration else {
            throw NodeMailModeStoreError.generationConflict
        }
        // The core's purge checks the source again: one rebound or flipped meanwhile is kept.
        try await deleteAccountData(
            accountID: accountID, expectedDirectSourceGeneration: nil,
            expectedNodeSourceGeneration: expectedSourceGeneration, credentials: credentials
        )
    }

    /// iOS deletion is authorized by the exact persisted Direct source that initiated it (the core's purge checks it).
    public func deleteDirectAccountData(
        accountID: AccountID,
        expectedSourceGeneration: Int64,
        credentials: any CredentialVault
    ) async throws {
        try await deleteAccountData(
            accountID: accountID, expectedDirectSourceGeneration: expectedSourceGeneration,
            expectedNodeSourceGeneration: nil, credentials: credentials
        )
    }

    private func deleteAccountData(
        accountID: AccountID,
        expectedDirectSourceGeneration: Int64?,
        expectedNodeSourceGeneration: Int64?,
        credentials: any CredentialVault
    ) async throws {
        importDefinitionsBeforeUse()
        let permitKey = AccountDeletionPermitKey(
            databaseIdentity: accountDeletionDatabaseIdentity, accountID: accountID.rawValue
        )
        try await Self.accountDeletionCoordinator.withPermit(for: permitKey) { [self] in
            try recoverAuditRedactionJournal()
            // Live means the core's registry has it.
            guard let account = try registryAccount(accountID: accountID) else {
                throw PlainpostError.notFound("Account not found.")
            }
            let acceptedPlan = try await databasePool.read { database in
                try LocalAccountDeletion.makePlan(accountID: accountID, database: database)
            }
            try accountDeletionFailpoint?(.afterPlanBeforeCorePart)
            // Without a core writer only a DEBUG seeding store deletes the moved tables' rows itself.
            try requireCoreWriterOrSeeding()
            var corePurged: CorePurgedAccount?
            if let coreMailWriter {
                corePurged = try await runCorePart(
                    of: acceptedPlan, writer: coreMailWriter,
                    expectedDirectSourceGeneration: expectedDirectSourceGeneration,
                    expectedNodeSourceGeneration: expectedNodeSourceGeneration
                )
            } else {
                #if DEBUG
                for key in Self.accountCredentialKeys(accountID) { try await credentials.remove(key) }
                #endif
            }
            do {
                try commitAccountDeletion(
                    acceptedPlan: acceptedPlan, accountEmail: account.email, corePurged: corePurged,
                    requiresLiveAccount: corePurged == nil, expectedDirectSourceGeneration: expectedDirectSourceGeneration,
                    expectedNodeSourceGeneration: expectedNodeSourceGeneration
                )
            } catch let pending as AuditRedactionCleanupPendingError {
                // The rows are committed; only the audit log's redaction is left (it finishes at the next open).
                throw AccountDeletionCleanupPendingError(accountID: accountID, operationError: pending.operationError)
            }
        }
    }

    /// The vault records of an account's mail sign-in (`account:<id>:<kind>`, the core's four device kinds).
    static func accountCredentialKeys(_ accountID: AccountID) -> [CredentialRecordKey] {
        ["google-refresh-token", "imap-password", "microsoft-refresh-token", "smtp-password"].map {
            CredentialRecordKey(rawValue: "account:\(accountID.rawValue):\($0)")
        }
    }

    /// The app DB's part for an account the registry no longer has (`AccountJanitor`): its plan made now, after the
    /// core's part, so it finds only the app DB's rows. Under the account's deletion permit, as a deletion.
    func cleanUpAccountTheRegistryDropped(_ accountID: AccountID) async throws {
        let permitKey = AccountDeletionPermitKey(
            databaseIdentity: accountDeletionDatabaseIdentity, accountID: accountID.rawValue
        )
        try await Self.accountDeletionCoordinator.withPermit(for: permitKey) { [self] in
            try recoverAuditRedactionJournal()
            let plan = try await databasePool.read { database in
                try LocalAccountDeletion.makePlan(accountID: accountID, database: database)
            }
            // Its address went with its registry row: signature defaults (kept by address) stay.
            try commitAccountDeletion(
                acceptedPlan: plan, accountEmail: nil, corePurged: CorePurgedAccount(purge: .nothing, nodeMailbox: nil),
                requiresLiveAccount: false
            )
        }
    }

    /// Internal database-only primitive retained for isolated store tests and
    /// orphan repair. Production callers must use the semantic vault overload.
    func deleteAccountData(accountID: AccountID) throws {
        try deleteAccountData(accountID: accountID, requiresLiveAccount: true)
    }

    func deleteAccountData(accountID: AccountID, requiresLiveAccount: Bool) throws {
        // The plan reads the account's rules from the core's definitions (P6-u3).
        importDefinitionsBeforeUse()
        try recoverAuditRedactionJournal()
        let email = try registryAccount(accountID: accountID)?.email
        if requiresLiveAccount, email == nil { throw PlainpostError.notFound("Account not found.") }
        let acceptedPlan = try databasePool.read { database in
            try LocalAccountDeletion.makePlan(accountID: accountID, database: database)
        }
        // The core's part is a submit (`DeleteAccount`): with a core writer the semantic, async deletion runs it.
        guard coreMailWriter == nil else {
            throw CoreWriteBoundaryError.noCoreWriter(function: "deleteAccountData(accountID:) with a core writer")
        }
        try requireCoreWriterOrSeeding()
        try commitAccountDeletion(
            acceptedPlan: acceptedPlan, accountEmail: email, corePurged: nil, requiresLiveAccount: requiresLiveAccount
        )
    }

    /// The app DB's part of a deletion, after the core's (`corePurged`; nil on a DEBUG seeding store without a writer,
    /// which deletes the moved tables' rows itself).
    private func commitAccountDeletion(
        acceptedPlan: LocalAccountDeletion.Plan,
        accountEmail: String?,
        corePurged: CorePurgedAccount?,
        requiresLiveAccount: Bool,
        expectedDirectSourceGeneration: Int64? = nil,
        expectedNodeSourceGeneration: Int64? = nil
    ) throws {
        do {
            if corePurged != nil { try accountDeletionFailpoint?(.afterCorePurgeBeforeSQLiteCommit) }
            try auditLog.withRedactionJournal(
                ownerAccountID: acceptedPlan.accountID.rawValue,
                acceptedRecordIDs: Set(acceptedPlan.directDeletion.auditEntryIDs),
                performSQLiteCommit: { journalID in
                    try databasePool.write { database in
                        // Only a DEBUG seeding store (no core writer) gets here unpurged; with a writer the core's
                        // `PurgeAccountMail` fenced the source (P6-e).
                        #if DEBUG
                        if corePurged == nil, let expectedDirectSourceGeneration {
                            try Self.requireSeedingSource(
                                .direct, accountID: acceptedPlan.accountID,
                                generation: expectedDirectSourceGeneration, database: database
                            )
                        }
                        if corePurged == nil, let expectedNodeSourceGeneration {
                            try Self.requireSeedingSource(
                                .nodeBacked, accountID: acceptedPlan.accountID,
                                generation: expectedNodeSourceGeneration, database: database
                            )
                        }
                        #endif
                        // After the core's part the registry no longer has it: the core checked it was live.
                        if requiresLiveAccount, corePurged == nil,
                           try !Self.registryHasAccount(acceptedPlan.accountID.rawValue, in: database) {
                            throw PlainpostError.notFound("Account not found.")
                        }
                        try Self.deleteAccountData(
                            plan: acceptedPlan,
                            accountEmail: accountEmail,
                            corePurged: corePurged,
                            database: database
                        )
                        try database.execute(
                            sql: """
                                INSERT INTO account_deletion_audit_redaction_commits (
                                    journal_id, committed_at
                                ) VALUES (?, ?)
                                """,
                            arguments: [journalID, Date().timeIntervalSince1970]
                        )
                    }
                },
                clearSQLiteCommit: { journalID in
                    try clearAuditRedactionCommit(journalID: journalID)
                }
            )
        } catch let error as AuditRedactionCleanupPendingError {
            postAccountDeletionChangeSignals()
            throw error
        } catch {
            guard corePurged != nil else { throw error }
            postAccountDeletionChangeSignals()
            throw AccountDeletionCleanupPendingError(accountID: acceptedPlan.accountID, operationError: error)
        }
        postAccountDeletionChangeSignals()
    }

    /// What account deletion's core part (`PurgeAccountMail`, `DeleteAccount`) removed, and the Node mailbox the
    /// account's source named before it went.
    struct CorePurgedAccount: Codable, Equatable {
        var purge: CoreAccountMailPurge
        var nodeMailbox: String?
    }

    /// The core part of a deletion: the fenced purge, then `DeleteAccount` (what the purge left, if mail came back
    /// since, the calendar, the vault's mail secrets and the registry row, then `AccountsChanged`). A purge refusal
    /// throws as is (nothing ran); anything after the purge committed throws `AccountDeletionCleanupPendingError`.
    private func runCorePart(
        of plan: LocalAccountDeletion.Plan,
        writer: any CoreMailStoreWriting,
        expectedDirectSourceGeneration: Int64?,
        expectedNodeSourceGeneration: Int64?
    ) async throws -> CorePurgedAccount {
        let accountID = plan.accountID
        let nodeMailbox = try coreReads().mailSourceRow(accountID: accountID)?.logicalMailboxID
        let purge = try writer.purgeAccountMail(
            accountID: accountID,
            expectedDirectSourceGeneration: expectedDirectSourceGeneration,
            expectedNodeSourceGeneration: expectedNodeSourceGeneration
        )
        do {
            let rest = try await writer.deleteAccount(accountID: accountID)
            return CorePurgedAccount(purge: purge.union(rest), nodeMailbox: nodeMailbox)
        } catch {
            throw AccountDeletionCleanupPendingError(accountID: accountID, operationError: error)
        }
    }

    private func postAccountDeletionChangeSignals() {
        MailStoreChangeSignal.post(scope: .accounts)
        MailStoreChangeSignal.post(scope: .mailbox)
        MailStoreChangeSignal.post(scope: .operations)
    }

    private func recoverAuditRedactionJournal() throws {
        try auditLog.recoverRedactionJournal(
            isSQLiteCommitted: { journalID in
                try databasePool.read { database in
                    try Bool.fetchOne(
                        database,
                        sql: """
                            SELECT EXISTS(
                                SELECT 1 FROM account_deletion_audit_redaction_commits
                                WHERE journal_id = ?
                            )
                            """,
                        arguments: [journalID]
                    ) == true
                }
            },
            clearSQLiteCommit: { journalID in
                try clearAuditRedactionCommit(journalID: journalID)
            }
        )
    }

    private func clearAuditRedactionCommit(journalID: String) throws {
        try databasePool.write { database in
            try database.execute(
                sql: "DELETE FROM account_deletion_audit_redaction_commits WHERE journal_id = ?",
                arguments: [journalID]
            )
        }
    }

    #if DEBUG
    /// Test and fixture seeding only (CR-6): the device's accounts are the core's registry, which production changes
    /// through `AddAccount` and `UpdateAccount` (`AccountSetupService`, the account settings). Seeds each account's
    /// registry row, keeping a seeded sign-in method (an unsplit test store: its app-DB row, CR-10).
    public func cacheAccounts(_ accounts: [Account]) throws {
        do {
            for account in accounts {
                if coreMailWriter != nil {
                    // The writer registers it again: the sign-in it has stays (read through the core).
                    let current = try? registryAccount(accountID: account.id)
                    try seedRegistryAccount(
                        account, authentication: current.map { AccountAuthenticationMethod($0.authKind) } ?? .password,
                        state: current?.authState == .needsSignIn ? .reauthorizationRequired : .ready)
                } else if seedsCoreTables || coreStorePath == nil {
                    try seedRegistryAccount(account, conflict: .keepAuthentication)
                } else {
                    // A production attach in a test has neither a writer nor a seeding attach: nothing can register it.
                    throw CoreWriteBoundaryError.noCoreWriter(function: #function)
                }
            }
        } catch let error as DatabaseError {
            throw databaseError(error)
        }
        MailStoreChangeSignal.post(scope: .accounts)
    }

    /// Test and fixture seeding only (CR-6; production adds accounts with `AddAccount`): the account, its inbox and,
    /// given one, its Direct source.
    public func cacheAccountSetup(account: Account, inbox: Mailbox) throws {
        try cacheAccountSetup(account: account, inbox: inbox, source: nil)
    }

    public func cacheAccountSetup(account: Account, inbox: Mailbox, source: AccountMailSource) throws {
        try cacheAccountSetup(account: account, inbox: inbox, source: source, authentication: nil)
    }

    /// A seeded OAuth account, its Direct source and its auth method.
    public func cacheOAuthAccountSetup(
        account: Account, inbox: Mailbox, source: AccountMailSource,
        authentication: AccountAuthenticationMethod
    ) throws {
        guard authentication != .password else { throw PlainpostError.validationFailed("OAuth account method required.") }
        try cacheAccountSetup(account: account, inbox: inbox, source: source, authentication: authentication)
    }

    private func cacheAccountSetup(
        account: Account, inbox: Mailbox, source: AccountMailSource,
        authentication: AccountAuthenticationMethod?
    ) throws {
        guard source.accountID == account.id, inbox.accountID == account.id,
              source.kind == .direct, source.generation == 1 else {
            throw AccountMailSourceError.invalidSource
        }
        try source.validate()
        guard try nodeModeSchemaStatus() == .available else {
            throw NodeMailModeStoreError.schemaUnavailable
        }
        try cacheAccountSetup(account: account, inbox: inbox, source: Optional(source), authentication: authentication)
    }

    private func cacheAccountSetup(
        account: Account, inbox: Mailbox, source: AccountMailSource?,
        authentication: AccountAuthenticationMethod? = nil
    ) throws {
        // Published once: an account whose setup ran (its mail source; an unsplit store's app-DB row) is refused. A
        // registry row alone (a test that registered the account with its own servers first) is kept as registered.
        if source != nil, try setupRan(accountID: account.id) {
            throw AccountMailSourceError.invalidSource
        }
        if let coreMailWriter {
            // The inbox and the Direct source are the core's (`CacheAccountSetup`), then the registry row.
            try coreMailWriter.cacheAccountSetup(accountID: account.id, inbox: inbox, directSource: source != nil)
            // A row a test registered itself first (its own servers) stays.
            if (try? registryAccount(accountID: account.id)) == nil {
                try seedRegistryAccount(account, authentication: authentication ?? .password)
            }
            MailStoreChangeSignal.post(scope: .accounts)
            return
        }
        try requireSwiftCoreTableWrites()
        try databasePool.write { database in
            if try Self.tableExists(database, schema: "main", "accounts") {
                try Self.upsertSetupAccount(account, authentication: nil, database: database)
            }
            try database.execute(
                sql: """
                    INSERT INTO mailboxes (id, account_id, name, path, special_use)
                    VALUES (?, ?, ?, ?, ?)
                    ON CONFLICT(id) DO UPDATE SET
                        account_id = excluded.account_id,
                        name = excluded.name,
                        path = excluded.path,
                        special_use = excluded.special_use
                    """,
                arguments: [
                    inbox.id.rawValue,
                    inbox.accountID.rawValue,
                    inbox.name,
                    inbox.path,
                    inbox.specialUse,
                ]
            )
            if let source {
                do {
                    try database.execute(
                        sql: """
                            INSERT INTO account_mail_sources (
                                account_id, kind, mode, node_id, logical_mailbox_id,
                                provider_identity, generation, mode_changed_at
                            ) VALUES (?, 'direct', NULL, NULL, NULL, NULL, ?, ?)
                            """,
                        arguments: [source.accountID.rawValue, source.generation, Date().timeIntervalSince1970]
                    )
                } catch let error as DatabaseError where error.resultCode == .SQLITE_CONSTRAINT {
                    // Published once: the account's setup ran.
                    throw AccountMailSourceError.invalidSource
                }
            }
        }
        // After the attach's transaction: a writer core registers it on the same file.
        try seedRegistryAccount(account, authentication: authentication ?? .password, conflict: .keepRow)
        MailStoreChangeSignal.post(scope: .accounts)
    }

    /// Whether the account's seeded setup ran, for an unsplit store: its app-DB row. A seeding store without a writer
    /// finds out from its source insert instead, which the existing row refuses (its read over the attach would be a
    /// new core read, decision 7); with a writer the core's `CacheAccountSetup` decides (a source the test or the
    /// core wrote first is kept).
    private func setupRan(accountID: AccountID) throws -> Bool {
        guard coreStorePath == nil else { return false }
        return try databasePool.read { database in
            try Bool.fetchOne(database, sql: "SELECT EXISTS(SELECT 1 FROM accounts WHERE id = ?)",
                              arguments: [accountID.rawValue]) ?? false
        }
    }

    /// An unsplit test store's app-DB account row (the only stores that keep the table after v117).
    static func upsertSetupAccount(
        _ account: Account, authentication: AccountAuthenticationMethod?, database: Database
    ) throws {
        try database.execute(
            sql: """
                INSERT INTO accounts (
                    id, display_name, email, username, sent_mailbox,
                    imap_host, imap_port, smtp_host, smtp_port
                )
                VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
                ON CONFLICT(id) DO UPDATE SET
                    display_name = excluded.display_name,
                    email = excluded.email,
                    username = excluded.username,
                    sent_mailbox = excluded.sent_mailbox,
                    imap_host = excluded.imap_host,
                    imap_port = excluded.imap_port,
                    smtp_host = excluded.smtp_host,
                    smtp_port = excluded.smtp_port
                """,
            arguments: [
                account.id.rawValue,
                account.displayName,
                account.email.rawValue,
                account.username,
                account.sentMailbox,
                account.imapHost,
                String(account.imapPort),
                account.smtpHost,
                String(account.smtpPort),
            ]
        )
    }
    #endif

    public func cacheMailboxes(_ mailboxes: [Mailbox]) throws {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        guard !mailboxes.isEmpty else { return }
        let changed = try databasePool.write { database -> Bool in
            var changed = false
            for mailbox in mailboxes {
                var affectedMessageIDs: Set<String> = []
                if let displacedMailbox = try Row.fetchOne(
                    database,
                    sql: "SELECT account_id, name, path, special_use, is_selectable FROM mailboxes WHERE id = ?",
                    arguments: [mailbox.id.rawValue]
                ) {
                    let displacedAccountID: String = displacedMailbox["account_id"]
                    let displacedPath: String = displacedMailbox["path"]
                    // Every sync caches every mailbox, nearly always unchanged. A message's
                    // search row reads only these columns of its mailboxes, so an identical
                    // row leaves every one of its messages as it is; a changed selectability
                    // alone (no search column) is written without touching them.
                    if displacedAccountID == mailbox.accountID.rawValue,
                       displacedPath == mailbox.path,
                       displacedMailbox["name"] as String == mailbox.name,
                       displacedMailbox["special_use"] as String? == mailbox.specialUse {
                        if (displacedMailbox["is_selectable"] as Bool? ?? true) != mailbox.isSelectable {
                            try database.execute(
                                sql: "UPDATE mailboxes SET is_selectable = ? WHERE id = ?",
                                arguments: [mailbox.isSelectable, mailbox.id.rawValue]
                            )
                            changed = true
                        }
                        continue
                    }
                    affectedMessageIDs.formUnion(try String.fetchAll(
                        database,
                        sql: """
                            SELECT DISTINCT message_id FROM mailbox_messages
                            WHERE account_id = ? AND mailbox_path = ? COLLATE NOCASE
                            """,
                        arguments: [displacedAccountID, displacedPath]
                    ))
                }
                changed = true
                try database.execute(
                    sql: """
                        INSERT OR REPLACE INTO mailboxes (id, account_id, name, path, special_use, is_selectable)
                        VALUES (?, ?, ?, ?, ?, ?)
                        """,
                    arguments: [
                        mailbox.id.rawValue,
                        mailbox.accountID.rawValue,
                        mailbox.name,
                        mailbox.path,
                        mailbox.specialUse,
                        mailbox.isSelectable,
                    ]
                )
                affectedMessageIDs.formUnion(try String.fetchAll(
                    database,
                    sql: """
                        SELECT DISTINCT message_id FROM mailbox_messages
                        WHERE account_id = ? AND mailbox_path = ? COLLATE NOCASE
                        """,
                    arguments: [mailbox.accountID.rawValue, mailbox.path]
                ))
                for messageID in affectedMessageIDs.sorted() {
                    // A mailbox can hold thousands of messages; without a pool per message
                    // their temporaries live until the whole write ends.
                    try autoreleasepool {
                        try Self.refreshSearchProjectionIfIndexable(
                            messageID: MessageID(messageID),
                            database: database
                        )
                    }
                }
            }
            return changed
        }
        // Every sync caches the account's folders, nearly always as they were. Only a real
        // change is news: the service's mail monitor answers an accounts signal by syncing
        // every account, so posting one for an unchanged list made each sync start the next.
        if changed { MailStoreChangeSignal.post(scope: .accounts) }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    public func cacheThreads(_ threads: [MailThread]) throws {
        try cacheThreads(threads, mergingParticipants: false)
    }

    /// `mergingParticipants`: keep the stored row's participants too, sorted case-insensitively (`cacheThread`).
    private func cacheThreads(_ threads: [MailThread], mergingParticipants: Bool) throws {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        try databasePool.write { database in
            for var thread in threads {
                if mergingParticipants {
                    let stored = try String.fetchOne(
                        database, sql: "SELECT participant_emails FROM threads WHERE id = ?", arguments: [thread.id.rawValue]
                    ).map { $0.split(separator: "\n").map { EmailAddress(String($0)) } } ?? []
                    thread = MailThread(
                        id: thread.id, accountID: thread.accountID, subjectNormalized: thread.subjectNormalized,
                        participantEmails: Array(Set(stored + thread.participantEmails))
                            .sorted { $0.rawValue.localizedCaseInsensitiveCompare($1.rawValue) == .orderedAscending }
                    )
                }
                try database.execute(
                    sql: """
                        INSERT OR REPLACE INTO threads (id, account_id, subject_normalized, participant_emails)
                        VALUES (?, ?, ?, ?)
                        """,
                    arguments: [
                        thread.id.rawValue,
                        thread.accountID.rawValue,
                        thread.subjectNormalized,
                        thread.participantEmails.map(\.rawValue).joined(separator: "\n"),
                    ]
                )
                let messageIDs = try String.fetchAll(
                    database,
                    sql: "SELECT id FROM messages WHERE thread_id = ? ORDER BY id",
                    arguments: [thread.id.rawValue]
                )
                for messageID in messageIDs {
                    try Self.refreshSearchProjectionIfIndexable(
                        messageID: MessageID(messageID),
                        database: database
                    )
                }
            }
        }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// Test seeding (DEBUG): one thread, its stored participants kept (read in the write, by primary key).
    public func cacheThread(_ thread: MailThread) throws {
        try cacheThreads([thread], mergingParticipants: true)
    }

    public func cacheMessage(_ message: MessageSummary) throws {
        try cacheMessageReliably(message)
    }

    public func cacheMessageReliably(_ message: MessageSummary) throws {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        try databasePool.write { database in
            let insertedCanonicalMessage = !(try Bool.fetchOne(
                database,
                sql: "SELECT EXISTS(SELECT 1 FROM messages WHERE id = ?)",
                arguments: [message.id.rawValue]
            ) ?? false)
            let values: [String?] = [
                message.id.rawValue, message.threadID?.rawValue, message.from.rawValue,
                message.fromDisplayName, message.subject, message.preview,
                message.smartCategory.rawValue, labelsJSON(message.labels), message.isSeen ? "1" : "0",
                message.mailboxPath, message.isDeleted ? "1" : "0",
                message.sentAt.map { String($0.timeIntervalSince1970) }, message.rfcMessageID,
                message.inReplyTo, labelsJSON(message.references), message.replyTo?.rawValue,
                message.to.map(\.rawValue).joined(separator: "\n"),
                message.cc.map(\.rawValue).joined(separator: "\n")
            ]
            try database.execute(
                sql: """
                    INSERT INTO messages (id, thread_id, from_email, from_display_name, subject, preview, smart_category, labels_json, is_seen, mailbox_path, is_deleted, sent_at, rfc_message_id, in_reply_to, references_json, reply_to_email, to_emails, cc_emails)
                    VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
                    ON CONFLICT(id) DO UPDATE SET
                        thread_id = excluded.thread_id, from_email = excluded.from_email,
                        from_display_name = excluded.from_display_name, subject = excluded.subject,
                        preview = excluded.preview,
                        smart_category = excluded.smart_category, labels_json = messages.labels_json,
                        is_seen = COALESCE(
                            (SELECT desired_seen FROM message_seen_intents WHERE message_id = excluded.id),
                            excluded.is_seen
                        ), mailbox_path = excluded.mailbox_path,
                        is_deleted = excluded.is_deleted, sent_at = excluded.sent_at,
                        rfc_message_id = excluded.rfc_message_id, in_reply_to = excluded.in_reply_to,
                        references_json = excluded.references_json, reply_to_email = excluded.reply_to_email,
                        to_emails = excluded.to_emails, cc_emails = excluded.cc_emails
                    """,
                arguments: StatementArguments(values)
            )
            try Self.writeBodies(of: message, database: database)
            try Self.recordBcc(message.bcc, messageID: message.id, database: database)
            try Self.recordListUnsubscribe(message.listUnsubscribe, messageID: message.id, database: database)
            if insertedCanonicalMessage {
                try importUserVisibleLabels(
                    message.labels,
                    database: database,
                    messageID: message.id.rawValue,
                    accountID: try messageAccountID(
                        database: database,
                        messageID: message.id.rawValue
                    ),
                    actorID: "mail-ingestion"
                )
            }
            try Self.refreshSearchProjectionIfIndexable(
                messageID: message.id,
                database: database
            )
        }
        MailStoreChangeSignal.post(scope: .mailbox)
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    public func commitIncomingMessage(
        _ message: MessageSummary,
        metadata: IncomingMessageSearchMetadata,
        accountID: AccountID,
        mailboxPath: String,
        uidValidity: Int,
        uid: Int,
        notificationEligible: Bool
    ) throws -> IncomingMessageCommitResult {
        try commitIncomingMessage(
            message,
            metadata: metadata,
            persistedAttachments: nil,
            accountID: accountID,
            mailboxPath: mailboxPath,
            uidValidity: uidValidity,
            uid: uid,
            notificationEligible: notificationEligible
        )
    }

    public func commitIncomingMessage(
        _ message: MessageSummary,
        metadata: IncomingMessageSearchMetadata,
        accountID: AccountID,
        mailboxPath: String,
        uidValidity: Int,
        uid: Int,
        notificationDisposition: IncomingNotificationDisposition
    ) throws -> IncomingMessageCommitResult {
        try commitIncomingMessage(
            message,
            metadata: metadata,
            persistedAttachments: nil,
            accountID: accountID,
            mailboxPath: mailboxPath,
            uidValidity: uidValidity,
            uid: uid,
            notificationEligible: notificationDisposition.isEligible,
            notificationDisposition: notificationDisposition
        )
    }

    public func commitIncomingMessage(
        _ message: MessageSummary,
        metadata: IncomingMessageSearchMetadata,
        attachments: [IncomingMessageAttachmentPayload],
        accountID: AccountID,
        mailboxPath: String,
        uidValidity: Int,
        uid: Int,
        notificationDisposition: IncomingNotificationDisposition
    ) throws -> IncomingMessageCommitResult {
        let payloadMetadata = attachments.map {
            IncomingMessageAttachmentMetadata(filename: $0.filename, mimeType: $0.mimeType)
        }
        guard payloadMetadata == metadata.attachments else {
            throw PlainpostError.validationFailed("Incoming attachment metadata and payloads do not match.")
        }
        return try commitIncomingMessage(
            message,
            metadata: metadata,
            persistedAttachments: attachments,
            accountID: accountID,
            mailboxPath: mailboxPath,
            uidValidity: uidValidity,
            uid: uid,
            notificationEligible: notificationDisposition.isEligible,
            notificationDisposition: notificationDisposition
        )
    }

    public func commitIncomingMessage(
        _ message: MessageSummary,
        metadata: IncomingMessageSearchMetadata,
        attachments: [IncomingMessageAttachmentPayload],
        accountID: AccountID,
        mailboxPath: String,
        uidValidity: Int,
        uid: Int,
        notificationEligible: Bool
    ) throws -> IncomingMessageCommitResult {
        let payloadMetadata = attachments.map {
            IncomingMessageAttachmentMetadata(
                filename: $0.filename,
                mimeType: $0.mimeType
            )
        }
        guard payloadMetadata == metadata.attachments,
              attachments.count <= IncomingMessageAttachmentPayload.maximumAttachmentCount,
              Set(attachments.map(\.partPath)).count == attachments.count,
              attachments.allSatisfy(Self.validIncomingAttachment),
              Self.validIncomingAttachmentAggregate(attachments)
        else {
            throw PlainpostError.validationFailed(
                "Incoming attachment metadata and payloads do not match."
            )
        }
        return try commitIncomingMessage(
            message,
            metadata: metadata,
            persistedAttachments: attachments,
            accountID: accountID,
            mailboxPath: mailboxPath,
            uidValidity: uidValidity,
            uid: uid,
            notificationEligible: notificationEligible
        )
    }

    private func commitIncomingMessage(
        _ message: MessageSummary,
        metadata: IncomingMessageSearchMetadata,
        persistedAttachments: [IncomingMessageAttachmentPayload]?,
        accountID: AccountID,
        mailboxPath: String,
        uidValidity: Int,
        uid: Int,
        notificationEligible: Bool,
        notificationDisposition: IncomingNotificationDisposition = .ineligible
    ) throws -> IncomingMessageCommitResult {
        do {
            let result = try databasePool.write { database in
                try writeIncomingMessage(
                    message, metadata: metadata, persistedAttachments: persistedAttachments,
                    accountID: accountID, mailboxPath: mailboxPath, uidValidity: uidValidity, uid: uid,
                    notificationEligible: notificationEligible,
                    notificationDisposition: notificationDisposition,
                    database: database
                )
            }
            MailStoreChangeSignal.post(scope: .mailbox)
            if result.insertedMacNotificationEvent {
                MailStoreChangeSignal.post(scope: .operations)
            }
            return IncomingMessageCommitResult(
                messageID: message.id,
                insertedMembership: result.insertedMembership,
                insertedCanonicalMessage: result.insertedCanonicalMessage
            )
        } catch {
            throw databaseError(error)
        }
    }

    /// The body of `commitIncomingMessage` inside the caller's write
    /// transaction, so the Node mirror can commit every membership of one
    /// message, its link and its membership removals atomically. Posts no
    /// change signal; the caller does.
    package func writeIncomingMessage(
        _ message: MessageSummary,
        metadata: IncomingMessageSearchMetadata,
        persistedAttachments: [IncomingMessageAttachmentPayload]?,
        accountID: AccountID,
        mailboxPath: String,
        uidValidity: Int,
        uid: Int,
        notificationEligible: Bool,
        notificationDisposition: IncomingNotificationDisposition = .ineligible,
        database: Database
    ) throws -> (insertedMembership: Bool, insertedCanonicalMessage: Bool, insertedMacNotificationEvent: Bool) {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        let canonicalMessageExists = try Bool.fetchOne(
            database,
            sql: "SELECT EXISTS(SELECT 1 FROM messages WHERE id = ?)",
            arguments: [message.id.rawValue]
        ) ?? false
        let insertedCanonicalMessage = !canonicalMessageExists
        let values: [String?] = [
            message.id.rawValue, accountID.rawValue, message.threadID?.rawValue, message.from.rawValue,
            message.fromDisplayName, message.subject, message.preview,
            message.smartCategory.rawValue, labelsJSON(message.labels), message.isSeen ? "1" : "0",
            message.mailboxPath, message.isDeleted ? "1" : "0",
            message.sentAt.map { String($0.timeIntervalSince1970) }, message.rfcMessageID,
            message.inReplyTo, labelsJSON(message.references), message.replyTo?.rawValue,
            message.to.map(\.rawValue).joined(separator: "\n"),
            message.cc.map(\.rawValue).joined(separator: "\n")
        ]
        try database.execute(
            sql: """
                INSERT INTO messages (id, account_id, thread_id, from_email, from_display_name, subject, preview, smart_category, labels_json, is_seen, mailbox_path, is_deleted, sent_at, rfc_message_id, in_reply_to, references_json, reply_to_email, to_emails, cc_emails)
                VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
                ON CONFLICT(id) DO UPDATE SET
                    account_id = excluded.account_id, thread_id = excluded.thread_id, from_email = excluded.from_email,
                    from_display_name = excluded.from_display_name, subject = excluded.subject,
                    preview = excluded.preview,
                    labels_json = messages.labels_json,
                    is_seen = COALESCE(
                        (SELECT desired_seen FROM message_seen_intents WHERE message_id = excluded.id),
                        excluded.is_seen
                    ), mailbox_path = excluded.mailbox_path,
                    is_deleted = excluded.is_deleted, sent_at = excluded.sent_at,
                    rfc_message_id = excluded.rfc_message_id, in_reply_to = excluded.in_reply_to,
                    references_json = excluded.references_json, reply_to_email = excluded.reply_to_email,
                    to_emails = excluded.to_emails, cc_emails = excluded.cc_emails
                """,
            arguments: StatementArguments(values)
        )
        try Self.writeBodies(of: message, database: database)
        try Self.recordBcc(metadata.bcc, messageID: message.id, database: database)
        try Self.recordListUnsubscribe(message.listUnsubscribe, messageID: message.id, database: database)
        try acknowledgeDesiredSeenIfObserved(
            messageID: message.id,
            observedSeen: message.isSeen,
            database: database
        )
        if insertedCanonicalMessage {
            try importUserVisibleLabels(
                message.labels,
                database: database,
                messageID: message.id.rawValue,
                accountID: accountID.rawValue,
                actorID: "mail-ingestion"
            )
        }
        try database.execute(
            sql: """
                INSERT OR IGNORE INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id)
                VALUES (?, ?, ?, ?, ?)
                """,
            arguments: [accountID.rawValue, mailboxPath, uidValidity, uid, message.id.rawValue]
        )
        let insertedMembership = database.changesCount > 0
        if insertedMembership {
            try Self.releaseCompletedRuleHolds(
                messageID: message.id, accountID: accountID, mailboxPath: mailboxPath,
                uidValidity: uidValidity, uid: uid, database: database
            )
        }
        if uidValidity > 0 {
            // The server's copy has arrived: it replaces the local key a move
            // without COPYUID left in this mailbox (UIDVALIDITY 0, negative UID),
            // so actions on the message can reach the server again.
            try database.execute(
                sql: """
                    DELETE FROM mailbox_messages
                    WHERE account_id = ? AND mailbox_path = ? AND message_id = ?
                      AND uid_validity = 0 AND uid < 0
                      AND EXISTS(
                          SELECT 1 FROM mailbox_messages
                          WHERE account_id = ? AND mailbox_path = ? AND uid_validity = ? AND uid = ? AND message_id = ?
                      )
                    """,
                arguments: [
                    accountID.rawValue, mailboxPath, message.id.rawValue,
                    accountID.rawValue, mailboxPath, uidValidity, uid, message.id.rawValue,
                ]
            )
        }
        try database.execute(
            sql: """
                UPDATE mailbox_messages SET internal_date = COALESCE(?, internal_date)
                WHERE account_id = ? AND mailbox_path = ? AND uid_validity = ? AND uid = ?
                """,
            arguments: [notificationDisposition.providerArrivalAt?.timeIntervalSince1970,
                         accountID.rawValue, mailboxPath, uidValidity, uid]
        )
        if let persistedAttachments {
            try database.execute(
                sql: "DELETE FROM incoming_message_attachments WHERE message_id = ?",
                arguments: [message.id.rawValue]
            )
            for (ordinal, attachment) in persistedAttachments.enumerated() {
                try database.execute(
                    sql: """
                        INSERT INTO incoming_message_attachments (
                            message_id, part_path, ordinal, filename, mime_type,
                            byte_count, sha256, payload, content_id
                        ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
                        """,
                    arguments: [
                        message.id.rawValue,
                        attachment.partPath,
                        ordinal,
                        attachment.filename,
                        attachment.mimeType,
                        attachment.byteCount,
                        attachment.sha256,
                        attachment.data,
                        attachment.contentID,
                    ]
                )
            }
        }
        try SQLiteMailSearchProjectionWriter.upsert(
            messageID: message.id,
            metadata: metadata,
            database: database
        )
        let insertedMacNotificationEvent: Bool
        if notificationEligible || notificationDisposition != .ineligible {
            insertedMacNotificationEvent = try Self.applyLocalNotificationState(
                database: database,
                accountID: accountID,
                mailboxPath: mailboxPath,
                messageID: message.id,
                canonicalMessageInserted: insertedCanonicalMessage,
                membershipInserted: insertedMembership,
                disposition: notificationDisposition,
                now: Date()
            )
        } else {
            insertedMacNotificationEvent = false
        }
        return (insertedMembership, insertedCanonicalMessage, insertedMacNotificationEvent)
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    static func validIncomingAttachment(
        _ attachment: IncomingMessageAttachmentPayload
    ) -> Bool {
        validStoredIncomingAttachmentMetadata(
            partPath: attachment.partPath,
            filename: attachment.filename,
            mimeType: attachment.mimeType,
            byteCount: attachment.byteCount,
            sha256: attachment.sha256
        ) &&
            attachment.byteCount == attachment.data.count
    }

    /// Queues the Mac's local new-mail alert for a fresh Inbox arrival
    /// (`mac_new_mail_events`); the alert waits for the mail rules.
    private static func applyLocalNotificationState(
        database: Database,
        accountID: AccountID,
        mailboxPath: String,
        messageID: MessageID,
        canonicalMessageInserted: Bool,
        membershipInserted: Bool,
        disposition: IncomingNotificationDisposition,
        now: Date
    ) throws -> Bool {
        guard mailboxPath.caseInsensitiveCompare("INBOX") == .orderedSame,
              canonicalMessageInserted, membershipInserted,
              case .candidate(let candidateArrivalAt) = disposition,
              let freshArrivalAt = candidateArrivalAt
        else { return false }
        return try insertMacNewMailEvent(
            database: database, accountID: accountID, messageID: messageID,
            providerArrivalAt: freshArrivalAt, now: now
        )
    }

    static func stableNotificationID(_ value: String) -> String {
        let digest = SHA256.hash(data: Data(value.utf8))
        return digest.map { String(format: "%02x", $0) }.joined()
    }

    static func validStoredIncomingAttachmentMetadata(
        partPath: String,
        filename: String,
        mimeType: String?,
        byteCount: Int,
        sha256: String
    ) -> Bool {
        let pathSegments = partPath.split(
            separator: ".",
            omittingEmptySubsequences: false
        )
        let validPartPath =
            !pathSegments.isEmpty &&
            partPath.utf8.count <=
                IncomingMessageAttachmentPayload.maximumPartPathUTF8Length &&
            pathSegments.allSatisfy { segment in
                guard let value = Int(segment) else { return false }
                return value > 0 && String(value) == segment
            }
        let validFilename =
            !filename.isEmpty &&
            filename != "." &&
            filename != ".." &&
            filename == filename.precomposedStringWithCanonicalMapping &&
            filename == filename.trimmingCharacters(in: .whitespacesAndNewlines) &&
            filename.utf8.count <=
                IncomingMessageAttachmentPayload.maximumFilenameUTF8Length &&
            !filename.contains("/") &&
            !filename.contains("\\") &&
            !filename.unicodeScalars.contains {
                $0.properties.generalCategory == .control
            }
        let validMIMEType = mimeType.map { mimeType in
            mimeType.utf8.count <=
                IncomingMessageAttachmentPayload.maximumMIMETypeUTF8Length &&
            MailSearchDocumentClassifier.canonicalMIMEType(mimeType) == mimeType
        } ?? true
        return validPartPath &&
            validFilename &&
            validMIMEType &&
            byteCount >= 0 &&
            byteCount <=
                IncomingMessageAttachmentPayload.maximumDecodedBytesPerAttachment &&
            sha256.count == 64 &&
            sha256.utf8.allSatisfy {
                (48 ... 57).contains($0) || (97 ... 102).contains($0)
            }
    }

    private static func validIncomingAttachmentAggregate(
        _ attachments: [IncomingMessageAttachmentPayload]
    ) -> Bool {
        var aggregate = 0
        for attachment in attachments {
            let (next, overflow) = aggregate.addingReportingOverflow(attachment.byteCount)
            guard !overflow,
                  next <= IncomingMessageAttachmentPayload.maximumAggregateDecodedBytes
            else {
                return false
            }
            aggregate = next
        }
        return true
    }

    public func addLabel(_ label: String, to messageID: MessageID, actor: Actor) throws -> MessageSummary {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        guard actor.permissions.addLabels else {
            throw PlainpostError.permissionDenied("Actor is not allowed to modify labels.")
        }
        let title = label.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !title.isEmpty else {
            throw PlainpostError.validationFailed("Label cannot be empty.")
        }
        let validatedTitle = try MailLabelDefinition.validated(
            title: title,
            description: "",
            isSmartInboxEnabled: false,
            scope: .allAccounts
        )
        do {
            try databasePool.write { database in
                let accountID = try messageAccountID(
                    database: database,
                    messageID: messageID.rawValue
                )
                let labelID = try resolveOrCreateLegacyMailLabel(
                    database: database,
                    validatedTitle: validatedTitle,
                    accountID: accountID,
                    actorID: actor.id
                )
                let hadExclusion = try labelExclusionExists(
                    database: database,
                    labelID: labelID,
                    messageID: messageID.rawValue
                )
                let assignmentAdded = try addUserLabelOwnership(
                    database: database,
                    labelID: labelID,
                    messageID: messageID.rawValue
                )
                try rebuildEffectiveLabelProjection(
                    database: database,
                    messageID: messageID.rawValue
                )
                try insertAudit(
                    database: database,
                    actorID: actor.id,
                    action: "label.add",
                    targetType: "message",
                    targetID: messageID.rawValue,
                    result: try canonicalAuditResult(
                        MailLabelAssignmentAuditResult(
                            addedLabelIDs: assignmentAdded ? [labelID] : [],
                            removedLabelIDs: [],
                            ruleID: nil,
                            source: "user"
                        )
                    )
                )
                if hadExclusion {
                    try insertAudit(
                        database: database,
                        actorID: actor.id,
                        action: "mail_label.exclusion_clear",
                        targetType: "message",
                        targetID: messageID.rawValue,
                        result: try canonicalAuditResult(
                            MailLabelExclusionAuditResult(
                                labelID: labelID,
                                source: "user"
                            )
                        )
                    )
                }
            }
        } catch let error as MailLabelValidationError {
            throw error
        } catch let error as PlainpostError {
            throw error
        } catch {
            throw databaseError(error)
        }
        try? flushAuditOutbox()
        MailStoreChangeSignal.post(scope: .mailbox)
        guard let updated = (try? wholeMessages(ids: [messageID]))?.first else { // by id, not the whole mailbox
            throw PlainpostError.notFound("Message not found.")
        }
        return updated
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    public func removeLabel(_ label: String, from messageID: MessageID, actor: Actor) throws -> MessageSummary {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        guard actor.permissions.addLabels else {
            throw PlainpostError.permissionDenied("Actor is not allowed to modify labels.")
        }
        let normalizedTitle = Self.normalizeMailLabelTitle(label)
        do {
            try databasePool.write { database in
                let accountID = try messageAccountID(
                    database: database,
                    messageID: messageID.rawValue
                )
                let labelIDs = try String.fetchAll(
                    database,
                    sql: """
                        SELECT id FROM mail_labels
                        WHERE normalized_title = ?
                          AND (
                            scope_account_id IS NULL
                            OR scope_account_id = ?
                          )
                        ORDER BY id
                        """,
                    arguments: [normalizedTitle, accountID]
                )
                var removedLabelIDs: [String] = []
                for labelID in labelIDs {
                    let hadUserOwnership = try labelAssignmentExists(
                        database: database,
                        labelID: labelID,
                        messageID: messageID.rawValue,
                        sourceKind: "user",
                        sourceID: ""
                    )
                    let hadSmartInboxOwnership = try labelAssignmentExists(
                        database: database,
                        labelID: labelID,
                        messageID: messageID.rawValue,
                        sourceKind: "smartInbox",
                        sourceID: ""
                    )
                    let hadExclusion = try labelExclusionExists(
                        database: database,
                        labelID: labelID,
                        messageID: messageID.rawValue
                    )
                    try removeUserOrSmartInboxLabelOwnership(
                        database: database,
                        labelID: labelID,
                        messageID: messageID.rawValue
                    )
                    if hadUserOwnership || hadSmartInboxOwnership {
                        removedLabelIDs.append(labelID)
                    }
                    if hadSmartInboxOwnership, !hadExclusion {
                        try insertAudit(
                            database: database,
                            actorID: actor.id,
                            action: "mail_label.exclusion_create",
                            targetType: "message",
                            targetID: messageID.rawValue,
                            result: try canonicalAuditResult(
                                MailLabelExclusionAuditResult(
                                    labelID: labelID,
                                    source: "user"
                                )
                            )
                        )
                    }
                }
                try rebuildEffectiveLabelProjection(
                    database: database,
                    messageID: messageID.rawValue
                )
                try insertAudit(
                    database: database,
                    actorID: actor.id,
                    action: "label.remove",
                    targetType: "message",
                    targetID: messageID.rawValue,
                    result: try canonicalAuditResult(
                        MailLabelAssignmentAuditResult(
                            addedLabelIDs: [],
                            removedLabelIDs: removedLabelIDs.sorted(),
                            ruleID: nil,
                            source: "user"
                        )
                    )
                )
            }
        } catch let error as PlainpostError {
            throw error
        } catch {
            throw databaseError(error)
        }
        try? flushAuditOutbox()
        MailStoreChangeSignal.post(scope: .mailbox)
        guard let updated = (try? wholeMessages(ids: [messageID]))?.first else { // by id, not the whole mailbox
            throw PlainpostError.notFound("Message not found.")
        }
        return updated
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    public func recategorize(_ messageID: MessageID, as category: SmartCategory, actor: Actor) throws -> MessageSummary {
        guard actor.permissions.recategorize else {
            throw PlainpostError.permissionDenied("Actor is not allowed to recategorize messages.")
        }
        if coreMailWriter != nil {
            try recategorize([MessageCategoryUpdate(messageID: messageID, category: category)], actor: actor)
            guard let updated = try messageSummary(id: messageID) else { throw PlainpostError.notFound("Message not found.") }
            return updated
        }
        let updated = try updateMessage(messageID, actor: actor, action: "category.change") { message in
            message.withSmartCategory(category)
        }
        try databasePool.write { database in
            try Self.recordCategoriesInSmartInboxCache([MessageCategoryUpdate(messageID: messageID, category: category)], database: database)
        }
        return updated
    }

    /// A recategorize's category wins over the Smart Inbox's cached one: the cache row takes it, so a message restored
    /// after a store reset (`restoreCachedSmartInboxClassifications`) comes back with the user's choice. Its source
    /// fingerprint stays, so an incremental run doesn't reclassify the message over it either.
    static func recordCategoriesInSmartInboxCache(_ updates: [MessageCategoryUpdate], database: Database) throws {
        guard !updates.isEmpty, try database.tableExists("smart_inbox_classification_cache") else { return }
        let now = Date().timeIntervalSince1970
        for update in updates {
            try database.execute(
                sql: "UPDATE smart_inbox_classification_cache SET category = ?, updated_at = ? WHERE message_id = ?",
                arguments: [update.category.rawValue, now, update.messageID.rawValue]
            )
        }
    }

    public func recategorize(_ updates: [MessageCategoryUpdate], actor: Actor) throws {
        if let coreMailWriter {
            // The category is the core's (`SetClassification`, category only; P4-f3); the audit rows
            // stay the app DB's.
            guard actor.permissions.recategorize else {
                throw PlainpostError.permissionDenied("Actor is not allowed to recategorize messages.")
            }
            for update in updates {
                try coreMailWriter.setClassification(
                    messageID: update.messageID, category: update.category.rawValue,
                    priority: nil, requiresAction: nil, confidence: nil
                )
                try appendAudit(actorID: actor.id, action: "category.change", targetType: "message",
                                targetID: update.messageID.rawValue)
            }
            try databasePool.write { try Self.recordCategoriesInSmartInboxCache(updates, database: $0) }
            if !updates.isEmpty { MailStoreChangeSignal.post(scope: .mailbox) }
            return
        }
        #if DEBUG
        try requireSwiftCoreTableWrites()
        guard actor.permissions.recategorize else {
            throw PlainpostError.permissionDenied("Actor is not allowed to recategorize messages.")
        }
        guard !updates.isEmpty else { return }
        try databasePool.write { database in
            for update in updates {
                try database.execute(
                    sql: "UPDATE messages SET smart_category = ? WHERE id = ?",
                    arguments: [update.category.rawValue, update.messageID.rawValue]
                )
                try insertAudit(
                    database: database,
                    actorID: actor.id,
                    action: "category.change",
                    targetType: "message",
                    targetID: update.messageID.rawValue
                )
            }
            try Self.recordCategoriesInSmartInboxCache(updates, database: database)
        }
        try? flushAuditOutbox()
        MailStoreChangeSignal.post(scope: .mailbox)
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    public func markSeen(_ messageID: MessageID, seen: Bool, actor: Actor) throws -> MessageSummary {
        try markSeen(messageID, seen: seen, actor: actor, schedulesDirectFlag: true)
    }

    /// `schedulesDirectFlag: false` records the user's desired seen state
    /// locally (message, search projection, durable seen intent and audit)
    /// without enqueuing the direct IMAP flag job: the Sync Node carries the
    /// change for an account in Node mode, and the mirror acknowledges the
    /// intent once it observes the provider state.
    public func markSeen(
        _ messageID: MessageID,
        seen: Bool,
        actor: Actor,
        schedulesDirectFlag: Bool
    ) throws -> MessageSummary {
        guard actor.permissions.markSeen else {
            throw PlainpostError.permissionDenied("Actor is not allowed to change seen state.")
        }
        if actor.kind == .user {
            let result = try persistHumanDesiredSeen(
                messageID,
                seen: seen,
                actor: actor,
                onlyIfChanged: false,
                schedulesDirectFlag: schedulesDirectFlag
            )
            try? flushAuditOutbox()
            MailStoreChangeSignal.post(scope: .mailbox)
            return result.message
        }
        return try updateMessage(messageID, actor: actor, action: seen ? "message.mark_seen" : "message.mark_unseen") { message in
            message.withSeen(seen)
        }
    }

    /// Persist a selected iOS Direct action and its provider flag job under
    /// the same source-generation check. An old runtime cannot enqueue work
    /// after this account has moved away and back to Direct mail.
    public func markSelectedDirectSeen(
        _ messageID: MessageID,
        seen: Bool,
        actor: Actor,
        accountID: AccountID,
        expectedSourceGeneration: Int64
    ) throws -> MessageSummary {
        guard actor.permissions.markSeen, actor.kind == .user else {
            throw PlainpostError.permissionDenied("Actor is not allowed to change seen state.")
        }
        let result = try persistHumanDesiredSeen(
            messageID,
            seen: seen,
            actor: actor,
            onlyIfChanged: false,
            selectedDirectSource: (accountID, expectedSourceGeneration)
        )
        try? flushAuditOutbox()
        MailStoreChangeSignal.post(scope: .mailbox)
        return result.message
    }

    public func openMessageForHuman(_ messageID: MessageID, actor: Actor) throws -> MessageSummary {
        try openMessageForHumanResult(messageID, actor: actor).message
    }

    public func openMessageForHumanResult(
        _ messageID: MessageID,
        actor: Actor
    ) throws -> (message: MessageSummary, scheduledRemoteFlag: Bool) {
        try openMessageForHumanResult(
            messageID, actor: actor, selectedDirectSource: nil
        )
    }

    public func openSelectedDirectMessageForHumanResult(
        _ messageID: MessageID,
        actor: Actor,
        accountID: AccountID,
        expectedSourceGeneration: Int64
    ) throws -> (message: MessageSummary, scheduledRemoteFlag: Bool) {
        try openMessageForHumanResult(
            messageID, actor: actor,
            selectedDirectSource: (accountID, expectedSourceGeneration)
        )
    }

    private func openMessageForHumanResult(
        _ messageID: MessageID,
        actor: Actor,
        selectedDirectSource: (AccountID, Int64)?
    ) throws -> (message: MessageSummary, scheduledRemoteFlag: Bool) {
        guard actor.permissions.markSeen else {
            throw PlainpostError.permissionDenied("Actor is not allowed to change seen state.")
        }
        let result = try persistHumanDesiredSeen(
            messageID,
            seen: true,
            actor: actor,
            onlyIfChanged: true,
            selectedDirectSource: selectedDirectSource
        )
        if result.changed {
            try? flushAuditOutbox()
            MailStoreChangeSignal.post(scope: .mailbox)
        }
        return (result.message, result.changed)
    }

    /// `persistHumanDesiredSeen`'s checks, read only (P4-f1b: `CoreNodeHostMailWriter.recordDesiredSeen`
    /// writes through the core after them): the message is there and not deleted, its owner resolves
    /// and it has exactly one copy in its mailbox.
    package func requireHumanDesiredSeenTarget(_ messageID: MessageID) throws {
        guard let message = try coreReads().messages(ids: [messageID]).first, !message.isDeleted else {
            throw PlainpostError.notFound("Message not found.")
        }
        try databasePool.read { database in
            let accountID = AccountID(try Self.requiredMessageRelationOwner(
                messageID: messageID.rawValue, database: database
            ))
            _ = try Self.canonicalMailboxFlagMembership(messageID: messageID, accountID: accountID, database: database)
        }
    }

    private func persistHumanDesiredSeen(
        _ messageID: MessageID,
        seen: Bool,
        actor: Actor,
        onlyIfChanged: Bool,
        schedulesDirectFlag: Bool = true,
        selectedDirectSource: (AccountID, Int64)? = nil
    ) throws -> (message: MessageSummary, changed: Bool) {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        return try databasePool.write { database in
            guard let row = try Row.fetchOne(
                database,
                sql: """
                    SELECT id, thread_id, from_email, from_display_name, subject, preview,
                        \(SQLiteMailStore.messageBodyColumnsSQL(database)),
                        smart_category, labels_json, is_seen, is_flagged, mailbox_path, is_deleted,
                        sent_at, rfc_message_id, in_reply_to, references_json, reply_to_email,
                        to_emails, cc_emails
                    FROM messages
                    WHERE id = ?
                    LIMIT 1
                    """,
                arguments: [messageID.rawValue]
            ) else {
                throw PlainpostError.notFound("Message not found.")
            }
            let message = decodeMessage(row)
            guard !message.isDeleted else {
                throw PlainpostError.notFound("Message not found.")
            }
            let accountID = AccountID(try Self.requiredMessageRelationOwner(
                messageID: messageID.rawValue,
                database: database
            ))
            if let selectedDirectSource {
                guard accountID == selectedDirectSource.0 else {
                    throw PlainpostError.permissionDenied("The message does not belong to the selected Direct account.")
                }
                try Self.requireSeedingSource(
                    .direct(allowNodeFallback: true), accountID: accountID,
                    generation: selectedDirectSource.1, database: database
                )
            }
            guard !onlyIfChanged || message.isSeen != seen else { return (message, false) }

            try database.execute(
                sql: "UPDATE messages SET is_seen = ? WHERE id = ?",
                arguments: [seen ? 1 : 0, messageID.rawValue]
            )
            try Self.refreshSearchProjectionIfIndexable(
                messageID: messageID,
                database: database
            )
            try database.execute(
                sql: """
                    INSERT INTO message_seen_intents (message_id, desired_seen, updated_at)
                    VALUES (?, ?, ?)
                    ON CONFLICT(message_id) DO UPDATE SET
                        desired_seen = excluded.desired_seen,
                        updated_at = excluded.updated_at
                    """,
                arguments: [messageID.rawValue, seen ? 1 : 0, Date().timeIntervalSince1970]
            )
            try insertAudit(
                database: database,
                actorID: actor.id,
                action: seen ? "message.mark_seen" : "message.mark_unseen",
                targetType: "message",
                targetID: messageID.rawValue
            )
            return (message.withSeen(seen), true)
        }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    public func moveMessage(_ messageID: MessageID, toMailboxPath mailboxPath: String, actor: Actor) throws -> MessageSummary {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        guard let existing = (try? wholeMessages(ids: [messageID]))?.first else { // by id, not the whole mailbox
            throw PlainpostError.notFound("Message not found.")
        }
        let updated = existing.withMailboxPath(mailboxPath)
        try databasePool.write { database in
            _ = try Self.moveCanonicalMailboxMembership(
                messageID: messageID,
                accountID: nil,
                sourceMailboxPath: existing.mailboxPath,
                destinationMailboxPath: mailboxPath,
                database: database
            )
            try self.releaseRuleHoldsIfMovedToInbox(
                messageID: messageID, destinationMailboxPath: mailboxPath, database: database
            )
            try Self.refreshSearchProjectionIfIndexable(
                messageID: messageID,
                database: database
            )
            try insertAudit(
                database: database,
                actorID: actor.id,
                action: "message.move",
                targetType: "message",
                targetID: messageID.rawValue
            )
        }
        try? flushAuditOutbox()
        MailStoreChangeSignal.post(scope: .mailbox)
        return updated
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    public func markDeleted(_ messageID: MessageID, deleted: Bool, actor: Actor) throws -> MessageSummary {
        try updateMessage(messageID, actor: actor, action: "message.delete") { message in
            message.withDeleted(deleted)
        }
    }

    /// Commits a confirmed provider action only while its original Direct source
    /// and canonical mailbox membership still own the local message. The check
    /// and mutation share one write transaction with sync and source changes.
    /// `duplicateUIDs` are the other copies of the message in the same mailbox
    /// (see `duplicateCopyUIDs`) the provider also moved or erased.
    public func applyConfirmedMailboxAction(
        _ action: ConfirmedMailboxCacheAction,
        membership: MailboxMessageMembership,
        duplicateUIDs: [Int] = [],
        sourceSnapshot: ConfirmedMailboxSourceSnapshot,
        actor: Actor
    ) throws -> MessageSummary {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        let message = try databasePool.write { database in
            switch sourceSnapshot {
            case .direct(let expectedSourceGeneration):
                let sourceMatches = try Bool.fetchOne(
                    database,
                    sql: """
                        SELECT EXISTS(
                            SELECT 1 FROM account_mail_sources
                            WHERE account_id = ? AND generation = ?
                              AND (kind = 'direct' OR (kind = 'node_backed' AND mode = 'fallback'))
                        )
                        """,
                    arguments: [membership.accountID.rawValue, expectedSourceGeneration]
                ) ?? false
                guard sourceMatches else { throw ConfirmedMailboxActionConflict.sourceChanged }
            case .implicitDirect:
                let schemaExists = try Bool.fetchOne(
                    database,
                    sql: "SELECT EXISTS(SELECT 1 FROM pragma_table_list WHERE name = 'account_mail_sources')"
                ) ?? false
                if schemaExists {
                    let sourceAppeared = try Bool.fetchOne(
                        database,
                        sql: "SELECT EXISTS(SELECT 1 FROM account_mail_sources WHERE account_id = ?)",
                        arguments: [membership.accountID.rawValue]
                    ) ?? false
                    guard !sourceAppeared else { throw ConfirmedMailboxActionConflict.sourceChanged }
                }
            }
            // The exact copy the action targeted (see `displayedMembership`) must
            // still exist; another copy of the same message is not a substitute.
            let targetExists = try Bool.fetchOne(
                database,
                sql: """
                    SELECT EXISTS(
                        SELECT 1 FROM mailbox_messages
                        WHERE message_id = ? AND account_id = ? AND mailbox_path = ?
                          AND uid_validity = ? AND uid = ?
                    )
                    """,
                arguments: [
                    membership.messageID.rawValue, membership.accountID.rawValue,
                    membership.mailboxPath, membership.uidValidity, membership.uid,
                ]
            ) ?? false
            guard targetExists else {
                return try self.alreadyReflectedConfirmedAction(
                    action, membership: membership, actor: actor, database: database
                )
            }
            let row = try Row.fetchOne(
                database,
                sql: """
                    SELECT id, thread_id, from_email, from_display_name, subject, preview,
                        \(SQLiteMailStore.messageBodyColumnsSQL(database)),
                        smart_category, labels_json, is_seen, is_flagged, mailbox_path, is_deleted,
                        sent_at, rfc_message_id, in_reply_to, references_json, reply_to_email,
                        to_emails, cc_emails
                    FROM messages WHERE id = ? LIMIT 1
                    """,
                arguments: [membership.messageID.rawValue]
            )
            guard let row else { throw ConfirmedMailboxActionConflict.membershipChanged }
            let current = decodeMessage(row)
            // The target copy need not be the one `messages.mailbox_path` names (the
            // last copy synced): a self-addressed message has INBOX and Sent copies.
            // The returned summary describes the copy acted on.
            guard !current.isDeleted else {
                throw ConfirmedMailboxActionConflict.membershipChanged
            }
            let updated: MessageSummary
            let auditAction: String
            switch action {
            case .flag(let flagged):
                let stored = try String.fetchOne(
                    database,
                    sql: """
                        SELECT flags FROM mailbox_messages
                        WHERE message_id = ? AND account_id = ? AND mailbox_path = ? AND uid_validity = ? AND uid = ?
                        """,
                    arguments: [
                        membership.messageID.rawValue, membership.accountID.rawValue,
                        membership.mailboxPath, membership.uidValidity, membership.uid,
                    ]
                ) ?? ""
                var flags = Set(stored.split(separator: " ").map { $0.lowercased() })
                if flagged { flags.insert("\\flagged") } else { flags = flags.filter { !$0.hasSuffix("flagged") } }
                try database.execute(
                    sql: """
                        UPDATE mailbox_messages SET flags = ?
                        WHERE message_id = ? AND account_id = ? AND mailbox_path = ? AND uid_validity = ? AND uid = ?
                        """,
                    arguments: [
                        flags.sorted().joined(separator: " "), membership.messageID.rawValue, membership.accountID.rawValue,
                        membership.mailboxPath, membership.uidValidity, membership.uid,
                    ]
                )
                updated = current.flagged(flagged)
                auditAction = flagged ? "message.flag" : "message.unflag"
            case .archive(let destination, let uidValidity, let uid):
                let providerKey = uidValidity.flatMap { validity in uid.map { (uidValidity: validity, uid: $0) } }
                try Self.moveConfirmedMembership(
                    membership, to: destination, providerKey: providerKey,
                    duplicateUIDs: duplicateUIDs, database: database
                )
                try self.releaseRuleHoldsIfMovedToInbox(
                    messageID: membership.messageID, destinationMailboxPath: destination, database: database
                )
                updated = current.withMailboxPath(destination)
                auditAction = "message.move"
            case .trash(let destination, let uidValidity, let uid):
                let providerKey = uidValidity.flatMap { validity in uid.map { (uidValidity: validity, uid: $0) } }
                try Self.moveConfirmedMembership(
                    membership, to: destination, providerKey: providerKey,
                    duplicateUIDs: duplicateUIDs, database: database
                )
                updated = current.withMailboxPath(destination)
                auditAction = "message.trash"
            case .delete:
                // The erased copies: the target and its erased duplicates.
                let erasedUIDs = [membership.uid] + duplicateUIDs
                let erasedCopies = """
                    account_id = ? AND mailbox_path = ? AND uid_validity = ?
                      AND uid IN (\(databaseQuestionMarks(count: erasedUIDs.count)))
                    """
                let erasedArguments = StatementArguments(
                    [membership.accountID.rawValue, membership.mailboxPath, membership.uidValidity]
                        as [DatabaseValueConvertible]
                ) + StatementArguments(erasedUIDs)
                let otherCopy = try String.fetchOne(
                    database,
                    sql: """
                        SELECT mailbox_path FROM mailbox_messages
                        WHERE message_id = ? AND NOT (\(erasedCopies))
                        ORDER BY CASE WHEN mailbox_path = 'INBOX' COLLATE NOCASE THEN 0 ELSE 1 END, mailbox_path
                        LIMIT 1
                        """,
                    arguments: [membership.messageID.rawValue] + erasedArguments
                )
                if let otherCopy {
                    // Another copy (say in Sent) survives: drop only the erased ones.
                    try database.execute(
                        sql: "DELETE FROM mailbox_messages WHERE message_id = ? AND \(erasedCopies)",
                        arguments: [membership.messageID.rawValue] + erasedArguments
                    )
                    try database.execute(
                        sql: "UPDATE messages SET mailbox_path = ? WHERE id = ? AND mailbox_path = ?",
                        arguments: [otherCopy, membership.messageID.rawValue, membership.mailboxPath]
                    )
                } else {
                    try database.execute(
                        sql: "UPDATE messages SET is_deleted = 1 WHERE id = ?",
                        arguments: [membership.messageID.rawValue]
                    )
                }
                // The message itself: still there (in its remaining copy's mailbox)
                // when another copy survives, deleted only when none does.
                updated = otherCopy.map { current.mailboxPath == membership.mailboxPath ? current.withMailboxPath($0) : current }
                    ?? current.withDeleted(true)
                auditAction = "message.delete"
            }
            try Self.refreshSearchProjectionIfIndexable(
                messageID: membership.messageID, database: database
            )
            try insertAudit(
                database: database,
                actorID: actor.id,
                action: auditAction,
                targetType: "message",
                targetID: membership.messageID.rawValue
            )
            return updated
        }
        try? flushAuditOutbox()
        MailStoreChangeSignal.post(scope: .mailbox)
        return message
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    #if DEBUG
    /// The targeted copy is gone. A sync that reconciled away the UID the provider just moved
    /// or erased already shows that half of the action, so a move or delete is no conflict: the
    /// move's copy goes in under the provider's key (from COPYUID) when there is one, its holds
    /// are released as any move into the Inbox does, and it's audited and indexed. A star
    /// can't be shown on a copy that's gone, and a copy of the message under another UID in that
    /// mailbox is a real change: both are still a conflict.
    private func alreadyReflectedConfirmedAction(
        _ action: ConfirmedMailboxCacheAction, membership: MailboxMessageMembership, actor: Actor, database: Database
    ) throws -> MessageSummary {
        let replaced = try Bool.fetchOne(
            database,
            sql: """
                SELECT EXISTS(
                    SELECT 1 FROM mailbox_messages
                    WHERE message_id = ? AND account_id = ? AND mailbox_path = ?
                )
                """,
            arguments: [membership.messageID.rawValue, membership.accountID.rawValue, membership.mailboxPath]
        ) ?? false
        guard !replaced, let row = try Row.fetchOne(
            database,
            sql: """
                SELECT id, thread_id, from_email, from_display_name, subject, preview,
                    \(SQLiteMailStore.messageBodyColumnsSQL(database)),
                    smart_category, labels_json, is_seen, is_flagged, mailbox_path, is_deleted,
                    sent_at, rfc_message_id, in_reply_to, references_json, reply_to_email,
                    to_emails, cc_emails
                FROM messages WHERE id = ? LIMIT 1
                """,
            arguments: [membership.messageID.rawValue]
        ) else { throw ConfirmedMailboxActionConflict.membershipChanged }
        let current = decodeMessage(row)
        let updated: MessageSummary
        let auditAction: String
        switch action {
        case .flag:
            throw ConfirmedMailboxActionConflict.membershipChanged
        case .archive(let destination, let uidValidity, let uid), .trash(let destination, let uidValidity, let uid):
            let providerKey = uidValidity.flatMap { validity in uid.map { (uidValidity: validity, uid: $0) } }
            try Self.insertReflectedMoveCopy(
                membership, to: destination, providerKey: providerKey, database: database
            )
            if case .archive = action {
                try self.releaseRuleHoldsIfMovedToInbox(
                    messageID: membership.messageID, destinationMailboxPath: destination, database: database
                )
            }
            updated = current.withMailboxPath(destination).withDeleted(false)
            if case .archive = action { auditAction = "message.move" } else { auditAction = "message.trash" }
        case .delete:
            updated = current.withDeleted(true)
            auditAction = "message.delete"
        }
        try Self.refreshSearchProjectionIfIndexable(messageID: membership.messageID, database: database)
        try insertAudit(
            database: database, actorID: actor.id, action: auditAction,
            targetType: "message", targetID: membership.messageID.rawValue
        )
        return updated
    }
    #endif

    #if DEBUG
    /// The copy a move left at its destination, when sync removed the source first: under the
    /// provider's key, unless the destination already holds the message or that key is taken.
    /// Without a key the destination's next sync brings it.
    private static func insertReflectedMoveCopy(
        _ membership: MailboxMessageMembership, to destination: String,
        providerKey: (uidValidity: Int, uid: Int)?, database: Database
    ) throws {
        guard let providerKey else { return }
        let accountID = membership.accountID.rawValue
        let messageID = membership.messageID.rawValue
        let present = try Bool.fetchOne(
            database,
            sql: """
                SELECT EXISTS(
                    SELECT 1 FROM mailbox_messages
                    WHERE account_id = ? AND mailbox_path = ?
                      AND (message_id = ? OR (uid_validity = ? AND uid = ?))
                )
                """,
            arguments: [accountID, destination, messageID, providerKey.uidValidity, providerKey.uid]
        ) ?? true
        guard !present else { return }
        try database.execute(
            sql: """
                INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id, flags)
                VALUES (?, ?, ?, ?, ?, '')
                """,
            arguments: [accountID, destination, providerKey.uidValidity, providerKey.uid, messageID]
        )
        try database.execute(
            sql: "UPDATE messages SET mailbox_path = ?, is_deleted = 0 WHERE id = ?",
            arguments: [destination, messageID]
        )
    }
    #endif

    private func updateMessage(
        _ messageID: MessageID,
        actor: Actor,
        action: String,
        transform: (MessageSummary) throws -> MessageSummary
    ) throws -> MessageSummary {
        guard let existing = (try? wholeMessages(ids: [messageID]))?.first else { // by id, not the whole mailbox
            throw PlainpostError.notFound("Message not found.")
        }
        let updated = try transform(existing)
        try cacheMessageReliably(updated)
        try appendAudit(actorID: actor.id, action: action, targetType: "message", targetID: messageID.rawValue)
        return updated
    }

    public func createDraft(_ draft: Draft, actor: Actor) throws -> Draft {
        try createDraft(draft, actor: actor, revision: DraftRevisionCheck())
        return draft
    }

    /// A composed draft's save with its revision checks (#37): `revision.baseRevision` the stored draft must be at
    /// (else `DraftRevisionConflict` local, nothing saved), `revision.serverBase` keep my version. Answers the saved
    /// revision (nil without a core writer: the Swift seeding path keeps none).
    @discardableResult
    public func createDraft(_ draft: Draft, actor: Actor, revision: DraftRevisionCheck) throws -> Int64? {
        guard actor.permissions.createDrafts else {
            throw PlainpostError.permissionDenied("Actor is not allowed to create drafts.")
        }

        let saved = try saveDraft(draft, revision: revision)
        try appendAudit(actorID: actor.id, action: "draft.create", targetType: "draft", targetID: draft.id.rawValue)
        return saved
    }

    /// Commits an AI reply draft only while the account's source, Direct or Sync Node, is
    /// still at the generation captured before provider work began. The draft is local, as
    /// any composed draft is; sending it goes to the account's own route.
    public func createAIDraft(
        _ draft: Draft,
        actor: Actor,
        expectedDirectSourceGeneration: Int64
    ) throws -> Draft {
        try createSourceFencedDraft(draft, actor: actor, requirement: .unchanged, generation: expectedDirectSourceGeneration)
    }

    /// Persists a device-local draft only while its selected Direct source
    /// still matches the generation captured by the runtime.
    public func createDirectDraft(
        _ draft: Draft,
        actor: Actor,
        expectedDirectSourceGeneration: Int64
    ) throws -> Draft {
        try createSourceFencedDraft(draft, actor: actor, requirement: .direct, generation: expectedDirectSourceGeneration)
    }

    /// `createDirectDraft` with the draft's revision checks (#37, as `createDraft(_:actor:revision:)`). Answers the
    /// saved revision.
    @discardableResult
    public func createDirectDraft(
        _ draft: Draft,
        actor: Actor,
        expectedDirectSourceGeneration: Int64,
        revision: DraftRevisionCheck
    ) throws -> Int64? {
        var saved: Int64?
        try createSourceFencedDraft(
            draft, actor: actor, requirement: .direct, generation: expectedDirectSourceGeneration, revision: revision,
            savedRevision: &saved)
        return saved
    }

    @discardableResult
    private func createSourceFencedDraft(
        _ draft: Draft,
        actor: Actor,
        requirement: CoreSourceFence.Requirement,
        generation: Int64
    ) throws -> Draft {
        var saved: Int64?
        return try createSourceFencedDraft(
            draft, actor: actor, requirement: requirement, generation: generation, revision: DraftRevisionCheck(),
            savedRevision: &saved)
    }

    @discardableResult
    private func createSourceFencedDraft(
        _ draft: Draft,
        actor: Actor,
        requirement: CoreSourceFence.Requirement,
        generation: Int64,
        revision: DraftRevisionCheck,
        savedRevision: inout Int64?
    ) throws -> Draft {
        guard actor.permissions.createDrafts else {
            throw PlainpostError.permissionDenied("Actor is not allowed to create drafts.")
        }
        if let coreMailWriter {
            // The source's kind is checked here; its generation again by the core in the save's transaction
            // (`SaveDraft.expectedSourceGeneration`, P6-e), with the owner fence. A flip in between refuses the
            // save: nothing is written, and no draft is ever deleted by the fence.
            try sourceFence().require(requirement, accountID: draft.accountID, generation: generation)
            savedRevision = try coreMailWriter.saveDraft(
                draft, expectedHash: nil, expectedSourceGeneration: generation, revision: revision).revision
            try appendAudit(actorID: actor.id, action: "draft.create", targetType: "draft", targetID: draft.id.rawValue)
            return draft
        }
        #if DEBUG
        try requireSwiftCoreTableWrites()
        try databasePool.write { database in
            try Self.requireSeedingSource(requirement, accountID: draft.accountID, generation: generation, database: database)
            // Saving again under a draft's id never moves it to another account.
            if let owner = try String.fetchOne(
                database, sql: "SELECT owner_account_id FROM drafts WHERE id = ?", arguments: [draft.id.rawValue]
            ), owner != draft.accountID.rawValue {
                throw PlainpostError.permissionDenied("This draft belongs to another account.")
            }
            try database.execute(
                sql: """
                    INSERT OR REPLACE INTO drafts (id, payload_json, owner_account_id, ownership_kind)
                    VALUES (?, ?, ?, 'account')
                    """,
                arguments: [draft.id.rawValue, try encodeJSON(draft), draft.accountID.rawValue]
            )
        }
        try appendAudit(actorID: actor.id, action: "draft.create", targetType: "draft", targetID: draft.id.rawValue)
        return draft
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    public func updateDraft(id: DraftID, patch: DraftPatch, actor: Actor) throws -> Draft {
        guard actor.permissions.createDrafts else {
            throw PlainpostError.permissionDenied("Actor is not allowed to update drafts.")
        }
        let existing = try draft(id: id)
        let updated = existing.applying(patch)
        try saveDraft(updated)
        try appendAudit(actorID: actor.id, action: "draft.update", targetType: "draft", targetID: id.rawValue)
        return updated
    }

    public func updateDraft(
        id: DraftID,
        expectedHash: String,
        patch: DraftPatch,
        actor: Actor,
        requiredIDPrefix: String? = nil,
        requiredCreatorID: String? = nil
    ) throws -> Draft {
        guard actor.permissions.createDrafts else {
            throw PlainpostError.permissionDenied("Actor is not allowed to update drafts.")
        }
        if let coreMailWriter {
            // `SaveDraft` over the same hash (P4-f2: the browser and AI draft routes, the CLI), the checks first.
            let existing = try draft(id: id)
            if let requiredIDPrefix, !id.rawValue.hasPrefix(requiredIDPrefix) {
                throw PlainpostError.permissionDenied("This client cannot access that draft.")
            }
            if let requiredCreatorID, existing.createdBy != requiredCreatorID {
                throw PlainpostError.permissionDenied("This client cannot access that draft.")
            }
            guard existing.contentHash == expectedHash else { throw DraftOptimisticUpdateError.conflict }
            let updated = existing.applying(patch)
            guard updated != existing else { return existing }
            _ = try coreMailWriter.saveDraft(updated, expectedHash: expectedHash)
            try appendAudit(actorID: actor.id, action: "draft.update", targetType: "draft", targetID: id.rawValue)
            return updated
        }
        #if DEBUG
        try requireSwiftCoreTableWrites()
        let updated = try databasePool.write { database in
            guard let row = try Row.fetchOne(
                database,
                sql: "SELECT payload_json FROM drafts WHERE id = ?",
                arguments: [id.rawValue]
            ) else {
                throw PlainpostError.notFound("Draft not found.")
            }
            let existing = try decodeJSON(Draft.self, from: row["payload_json"])
            if let requiredIDPrefix, !id.rawValue.hasPrefix(requiredIDPrefix) {
                throw PlainpostError.permissionDenied("This client cannot access that draft.")
            }
            if let requiredCreatorID, existing.createdBy != requiredCreatorID {
                throw PlainpostError.permissionDenied("This client cannot access that draft.")
            }
            guard existing.contentHash == expectedHash else {
                throw DraftOptimisticUpdateError.conflict
            }

            let updated = existing.applying(patch)
            guard updated != existing else { return existing }
            try database.execute(
                sql: "UPDATE drafts SET payload_json = ? WHERE id = ?",
                arguments: [try encodeJSON(updated), id.rawValue]
            )
            try insertAudit(
                database: database,
                actorID: actor.id,
                action: "draft.update",
                targetType: "draft",
                targetID: id.rawValue
            )
            return updated
        }
        try? flushAuditOutbox()
        return updated
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    public func deleteDraft(
        id: DraftID,
        expectedHash: String,
        actor: Actor,
        requiredIDPrefix: String,
        requiredCreatorID: String
    ) throws {
        guard actor.permissions.createDrafts else {
            throw PlainpostError.permissionDenied("Actor is not allowed to delete drafts.")
        }
        if let coreMailWriter {
            let existing = try draft(id: id)
            guard id.rawValue.hasPrefix(requiredIDPrefix), existing.createdBy == requiredCreatorID else {
                throw PlainpostError.permissionDenied("This client cannot access that draft.")
            }
            guard existing.contentHash == expectedHash else { throw DraftOptimisticUpdateError.conflict }
            try coreMailWriter.deleteDraft(id, expectedHash: expectedHash)
            try appendAudit(actorID: actor.id, action: "draft.delete", targetType: "draft", targetID: id.rawValue)
            return
        }
        #if DEBUG
        try requireSwiftCoreTableWrites()
        try databasePool.write { database in
            guard let row = try Row.fetchOne(
                database,
                sql: "SELECT payload_json FROM drafts WHERE id = ?",
                arguments: [id.rawValue]
            ) else {
                throw PlainpostError.notFound("Draft not found.")
            }
            let existing = try decodeJSON(Draft.self, from: row["payload_json"])
            guard id.rawValue.hasPrefix(requiredIDPrefix),
                  existing.createdBy == requiredCreatorID else {
                throw PlainpostError.permissionDenied("This client cannot access that draft.")
            }
            guard existing.contentHash == expectedHash else {
                throw DraftOptimisticUpdateError.conflict
            }
            try database.execute(
                sql: "DELETE FROM drafts WHERE id = ?",
                arguments: [id.rawValue]
            )
            try insertAudit(
                database: database,
                actorID: actor.id,
                action: "draft.delete",
                targetType: "draft",
                targetID: id.rawValue
            )
        }
        try? flushAuditOutbox()
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    public func recordServerDraft(id: DraftID, uid: Int?, mailboxID: String, actor: Actor) throws -> Draft {
        let existing = try draft(id: id)
        let updated = existing.recordingServerDraft(uid: uid, mailboxID: mailboxID)
        try saveDraft(updated)
        try appendAudit(actorID: actor.id, action: "draft.server_sync", targetType: "draft", targetID: id.rawValue)
        return updated
    }

    /// A draft has one send request ID, so asking again replaces the
    /// earlier request. In one write it is refused while an earlier approval
    /// can still send the message or may have sent it
    /// (`refuseReopeningSendRequest`), and replacing a finished request
    /// retires its finished approval and denial jobs, so the new request's
    /// decision runs a job of its own.
    public func requestSend(draftID: DraftID, actor: Actor, reason: String?) throws -> SendRequest {
        if let coreMailWriter {
            // The core writes the request with the same refusals (P4-f2); an approved-delivery job
            // queued before the switch still holds it, so the job half of the check runs here first.
            let policyID = try SendRequestPolicy().requestSend(draft: try draft(id: draftID), actor: actor, reason: reason).id
            try databasePool.read { database in try refuseReopeningSendRequestJobs(policyID, database: database) }
            let id = try coreMailWriter.requestSend(draftID: draftID, actor: actor, reason: reason)
            try appendAudit(actorID: actor.id, action: "send.request", targetType: "send_request", targetID: id.rawValue)
            return try sendRequest(id: id)
        }
        #if DEBUG
        try requireSwiftCoreTableWrites()
        let draft = try draft(id: draftID)
        let request = try SendRequestPolicy().requestSend(draft: draft, actor: actor, reason: reason)
        try approvalLock.withLock {
            try databasePool.write { database in
                try refuseReopeningSendRequest(request.id, database: database)
                try retireFinishedDecisionJobs(for: request.id, database: database)
                let ownerAccountID = try String.fetchOne(
                    database,
                    sql: "SELECT owner_account_id FROM drafts WHERE id = ?",
                    arguments: [request.draftID.rawValue]
                )
                try database.execute(
                    sql: """
                        INSERT OR REPLACE INTO send_requests (id, payload_json, owner_account_id, ownership_kind)
                        VALUES (?, ?, ?, 'account')
                        """,
                    arguments: [request.id.rawValue, try encodeJSON(request), ownerAccountID]
                )
            }
        }
        try appendAudit(actorID: actor.id, action: "send.request", targetType: "send_request", targetID: request.id.rawValue)
        return request
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    public static let sendRequestInProgressMessage =
        "This message was already approved or sent. Check Sent before asking to send it again."
    public static let sendRequestPossiblySentMessage =
        "This message may already have been sent. Check Sent before asking to send it again."
    public static let sendRequestApprovalRunningMessage =
        "This message's approved send hasn't finished yet (it's waiting, paused or running). Wait for it before asking again."

    /// A send request may be replaced (asked for again) only when no earlier
    /// approval can still send it or may have sent it:
    /// - its status is not `approved`, `sending`, `sent` or `deliveryUncertain`;
    /// - no approved-delivery job for it, whatever its idempotency key
    ///   (retired or not) or actor, is `delivery-uncertain`;
    /// - no approved-delivery job for it is still queued, running or paused
    ///   (its approval would send the new content, and a request can read
    ///   `failed` while its job is still finishing).
    private func refuseReopeningSendRequest(_ id: SendRequestID, database: Database) throws {
        if let existing = try sendRequest(id: id, database: database) {
            switch existing.status {
            case .approved, .sending, .sent:
                throw PlainpostError.validationFailed(Self.sendRequestInProgressMessage)
            case .deliveryUncertain:
                throw PlainpostError.validationFailed(Self.sendRequestPossiblySentMessage)
            case .pending, .failed, .denied, .cancelled, .expired:
                break
            }
        }
        try refuseReopeningSendRequestJobs(id, database: database)
    }

    /// The job half of `refuseReopeningSendRequest`: an approved-delivery job for the request that
    /// may have sent, or may still send.
    private func refuseReopeningSendRequestJobs(_ id: SendRequestID, database: Database) throws {
        let states = try String.fetchAll(
            database,
            sql: """
                SELECT state FROM durable_jobs
                WHERE kind = 'approved-delivery' AND json_extract(payload_json, '$.requestID') = ?
                """,
            arguments: [id.rawValue]
        )
        if states.contains(PlainpostOperationState.deliveryUncertain.rawValue) {
            throw PlainpostError.validationFailed(Self.sendRequestPossiblySentMessage)
        }
        let active = [PlainpostOperationState.queued, .running, .paused].map(\.rawValue)
        if states.contains(where: active.contains) {
            throw PlainpostError.validationFailed(Self.sendRequestApprovalRunningMessage)
        }
    }

    /// Retires the replaced request's finished approval and denial jobs, so
    /// the new request's approval or denial runs a job of its own. A
    /// `delivery-uncertain` job is never retired (the refusal above stops
    /// the re-request first).
    private func retireFinishedDecisionJobs(for id: SendRequestID, database: Database) throws {
        try database.execute(
            sql: """
                UPDATE durable_jobs SET idempotency_key = 'retired:' || lower(hex(randomblob(16))) || ':' || idempotency_key
                WHERE idempotency_key IN (?, ?) AND state IN ('completed', 'failed', 'cancelled')
                """,
            arguments: ["approved-delivery:\(id.rawValue)", "deny-send:\(id.rawValue)"]
        )
    }

    public func authorizeAndEnqueueApprovedDelivery(
        draftID: DraftID,
        expectedHash: String,
        actor: Actor,
        reason: String,
        idempotencyKey: String,
        requiredDraftIDPrefix: String
    ) throws -> PlainpostApprovedDeliveryAuthorization {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        let now = Date()
        let authorization = try databasePool.write { database in
            guard let draftRow = try Row.fetchOne(
                database,
                sql: "SELECT payload_json FROM drafts WHERE id = ?",
                arguments: [draftID.rawValue]
            ) else {
                throw PlainpostError.notFound("Draft not found.")
            }
            let draft = try decodeJSON(Draft.self, from: draftRow["payload_json"])
            guard draft.id.rawValue.hasPrefix(requiredDraftIDPrefix), draft.createdBy == actor.id else {
                throw PlainpostError.permissionDenied("This client cannot access that draft.")
            }
            guard draft.contentHash == expectedHash else {
                throw PlainpostError.validationFailed("The draft changed. Reload it before sending.")
            }

            let candidateRequest = try SendRequestPolicy().requestSend(
                draft: draft,
                actor: actor,
                reason: reason
            )
            if let existingRow = try Row.fetchOne(
                database,
                sql: "SELECT * FROM durable_jobs WHERE idempotency_key = ?",
                arguments: [idempotencyKey]
            ) {
                let existing = try decodeJob(existingRow)
                let existingInput = try approvedDeliveryInput(job: existing)
                guard existingInput.requestID == candidateRequest.id,
                      existingInput.actorID == actor.id,
                      let request = try sendRequest(
                          id: candidateRequest.id,
                          database: database
                      ),
                      request.draftID == draft.id,
                      request.requestedDraftHash == expectedHash,
                      request.requestedBy == actor.id else {
                    throw PlainpostError.validationFailed(
                        "The idempotency key belongs to a different delivery."
                    )
                }
                return PlainpostApprovedDeliveryAuthorization(request: request, job: existing)
            }

            let prior = try Row.fetchAll(
                database,
                // Served by the partial expression index on the payload's
                // request ID; the decode below still checks the actor.
                sql: """
                    SELECT * FROM durable_jobs
                    WHERE kind = 'approved-delivery' AND json_extract(payload_json, '$.requestID') = ?
                    ORDER BY created_at DESC, rowid DESC
                    """,
                arguments: [candidateRequest.id.rawValue]
            ).compactMap { row -> PlainpostDurableJob? in
                let job = try decodeJob(row)
                guard let input = try? approvedDeliveryInput(job: job),
                      input.requestID == candidateRequest.id,
                      input.actorID == actor.id else {
                    return nil
                }
                return job
            }
            if let uncertain = prior.first(where: { $0.state == .deliveryUncertain }) {
                guard let request = try sendRequest(id: candidateRequest.id, database: database),
                      request.draftID == draft.id,
                      request.requestedBy == actor.id else {
                    throw PlainpostError.validationFailed(
                        "A prior uncertain delivery receipt does not match this draft."
                    )
                }
                return PlainpostApprovedDeliveryAuthorization(request: request, job: uncertain)
            }

            // A completed job answers a retry only while its request says it
            // sent (or is sending/approved). A completed job whose request
            // settled otherwise (a routed send that later failed) is no
            // receipt: fall through to the re-request.
            let currentStatus = try sendRequest(id: candidateRequest.id, database: database)?.status
            let completedIsReceipt = currentStatus.map { [.sent, .sending, .approved].contains($0) } ?? false
            let reusable = prior.first { [.queued, .running, .paused].contains($0.state) }
                ?? (completedIsReceipt ? prior.first { $0.state == .completed } : nil)
            if let reusable {
                guard let request = try sendRequest(id: candidateRequest.id, database: database),
                      request.draftID == draft.id,
                      request.requestedDraftHash == expectedHash,
                      request.requestedBy == actor.id else {
                    throw PlainpostError.validationFailed(
                        "A prior delivery receipt does not match the current draft."
                    )
                }
                return PlainpostApprovedDeliveryAuthorization(request: request, job: reusable)
            }

            // A new browser authorization replaces the request: never over
            // one another approval can still send or may have sent.
            try refuseReopeningSendRequest(candidateRequest.id, database: database)
            try retireFinishedDecisionJobs(for: candidateRequest.id, database: database)
            try database.execute(
                sql: """
                    INSERT OR REPLACE INTO send_requests (id, payload_json, owner_account_id, ownership_kind)
                    VALUES (?, ?, ?, 'account')
                    """,
                arguments: [
                    candidateRequest.id.rawValue,
                    try encodeJSON(candidateRequest),
                    draft.accountID.rawValue,
                ]
            )
            try insertAudit(
                database: database,
                actorID: actor.id,
                action: "send.request",
                targetType: "send_request",
                targetID: candidateRequest.id.rawValue
            )
            let input = PlainpostApprovalDecisionInput(
                requestID: candidateRequest.id,
                actorID: actor.id
            )
            let job = try enqueueJob(
                PlainpostJobRequest(
                    kind: .approvedDelivery,
                    payloadJSON: String(decoding: try JSONEncoder().encode(input), as: UTF8.self),
                    priority: 100,
                    maxAttempts: 1,
                    idempotencyKey: idempotencyKey
                ),
                database: database,
                now: now
            )
            return PlainpostApprovedDeliveryAuthorization(request: candidateRequest, job: job)
        }
        try? flushAuditOutbox()
        return authorization
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    private func approvedDeliveryInput(job: PlainpostDurableJob) throws -> PlainpostApprovalDecisionInput {
        guard job.kind == .approvedDelivery else {
            throw PlainpostError.validationFailed("The delivery job is invalid.")
        }
        return try JSONDecoder().decode(
            PlainpostApprovalDecisionInput.self,
            from: Data(job.payloadJSON.utf8)
        )
    }

    private func ensureApprovedDeliveryJob(
        requestID: SendRequestID,
        actorID: String,
        database: Database,
        now: Date
    ) throws {
        let input = PlainpostApprovalDecisionInput(requestID: requestID, actorID: actorID)
        let payload = String(decoding: try JSONEncoder().encode(input), as: UTF8.self)
        _ = try enqueueJob(
            PlainpostJobRequest(
                kind: .approvedDelivery,
                payloadJSON: payload,
                priority: 100,
                maxAttempts: 1,
                idempotencyKey: "approved-delivery:\(requestID.rawValue)"
            ),
            database: database,
            now: now
        )
    }

    public func cancelSendRequest(id: SendRequestID, actor: Actor) throws -> SendRequest {
        if let coreMailWriter {
            // `CancelSendRequest` in the core (P4-f2); the audit row stays the app DB's.
            let request = try sendRequest(id: id)
            guard Self.isCanonicalSendTransition(from: request.status, to: .cancelled) else {
                throw PlainpostError.validationFailed("The send request is no longer eligible for this transition.")
            }
            try coreMailWriter.cancelSendRequest(requestID: id, actorID: actor.id)
            try appendAudit(actorID: actor.id, action: "send.cancel", targetType: "send_request", targetID: id.rawValue)
            return try sendRequest(id: id)
        }
        #if DEBUG
        try requireSwiftCoreTableWrites()
        let updated = try approvalLock.withLock {
            try databasePool.write { database in
                guard let request = try sendRequest(id: id, database: database) else {
                    throw PlainpostError.notFound("Send request not found.")
                }
                guard Self.isCanonicalSendTransition(from: request.status, to: .cancelled) else {
                    throw PlainpostError.validationFailed("The send request is no longer eligible for this transition.")
                }
                let updated = request.updating(status: .cancelled)
                try database.execute(
                    sql: "UPDATE send_requests SET payload_json = ? WHERE id = ?",
                    arguments: [try encodeJSON(updated), id.rawValue]
                )
                try insertAudit(
                    database: database,
                    actorID: actor.id,
                    action: "send.cancel",
                    targetType: "send_request",
                    targetID: id.rawValue
                )
                return updated
            }
        }
        try? flushAuditOutbox()
        return updated
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    public func updateSendRequest(
        id: SendRequestID,
        status: SendRequestStatus,
        approvedBy: String?,
        approvedDraftHash: String?
    ) throws -> SendRequest {
        if status == .denied, let coreMailWriter {
            // `DenySend` in the core (P4-f1b); the audit row stays the app DB's.
            let request = try sendRequest(id: id)
            guard Self.isCanonicalSendTransition(from: request.status, to: status) else {
                throw PlainpostError.validationFailed("The send request is no longer eligible for this transition.")
            }
            try coreMailWriter.denySend(requestID: id, actorID: approvedBy ?? request.requestedBy)
            try appendAudit(actorID: approvedBy ?? request.requestedBy, action: "send.denied",
                            targetType: "send_request", targetID: id.rawValue)
            return try sendRequest(id: id)
        }
        if status == .deliveryUncertain, let coreMailWriter {
            // A request claimed by an attempt that didn't route, which may have sent (P4-f3): the
            // canonical transition, in the core (`SettleRoutedSend` without an operation).
            let request = try sendRequest(id: id)
            guard Self.isCanonicalSendTransition(from: request.status, to: status),
                  try coreMailWriter.settleRoutedSend(requestID: id, to: status, deliveryOperationID: nil) else {
                throw PlainpostError.validationFailed("The send request is no longer eligible for this transition.")
            }
            try appendAudit(actorID: approvedBy ?? request.requestedBy, action: "send.\(status.rawValue)",
                            targetType: "send_request", targetID: id.rawValue)
            return try sendRequest(id: id)
        }
        #if DEBUG
        try requireSwiftCoreTableWrites()
        let updated = try approvalLock.withLock {
            try databasePool.write { database in
                guard let request = try sendRequest(id: id, database: database) else {
                    throw PlainpostError.notFound("Send request not found.")
                }
                guard Self.isCanonicalSendTransition(from: request.status, to: status) else {
                    throw PlainpostError.validationFailed("The send request is no longer eligible for this transition.")
                }
                let updated = request.updating(
                    status: status,
                    approvedBy: approvedBy,
                    approvedDraftHash: approvedDraftHash
                )
                try database.execute(
                    sql: "UPDATE send_requests SET payload_json = ? WHERE id = ?",
                    arguments: [try encodeJSON(updated), id.rawValue]
                )
                try insertAudit(
                    database: database,
                    actorID: approvedBy ?? request.requestedBy,
                    action: "send.\(status.rawValue)",
                    targetType: "send_request",
                    targetID: id.rawValue
                )
                return updated
            }
        }
        try? flushAuditOutbox()
        return updated
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// Settles a send routed through the mail-intent journal, in one write
    /// and only for the request's own operation (`deliveryOperationID`), so
    /// a re-approval never inherits an earlier approval's outcome. Allowed:
    /// `sending` → `sent`/`failed`/`deliveryUncertain`, and, because the
    /// journal is authoritative where lease recovery acted on missing
    /// information, `deliveryUncertain` → `sent` (the intent is `confirmed`)
    /// or `failed` (the intent failed provably before any provider effect,
    /// or its exact replay was rejected). Returns false when nothing moved,
    /// so exactly one caller acts on a transition (the Sent copy).
    public func settleRoutedSendRequest(id: SendRequestID, operationID: String, to status: SendRequestStatus) throws -> Bool {
        if let coreMailWriter {
            // `SettleRoutedSend` in the core (P4-f3); the audit row stays the app DB's.
            guard let request = try? sendRequest(id: id), request.deliveryOperationID == operationID else { return false }
            guard try coreMailWriter.settleRoutedSend(requestID: id, to: status, deliveryOperationID: operationID) else {
                return false
            }
            try appendAudit(actorID: request.approvedBy ?? request.requestedBy, action: "send.\(status.rawValue)",
                            targetType: "send_request", targetID: id.rawValue)
            return true
        }
        #if DEBUG
        try requireSwiftCoreTableWrites()
        let settled = try approvalLock.withLock {
            try databasePool.write { database -> Bool in
                guard let request = try sendRequest(id: id, database: database),
                      request.deliveryOperationID == operationID
                else { return false }
                switch (request.status, status) {
                case (.sending, .sent), (.sending, .failed), (.sending, .deliveryUncertain),
                     (.deliveryUncertain, .sent), (.deliveryUncertain, .failed):
                    break
                default:
                    return false
                }
                let updated = request.updating(status: status)
                try database.execute(
                    sql: "UPDATE send_requests SET payload_json = ? WHERE id = ?",
                    arguments: [try encodeJSON(updated), id.rawValue]
                )
                try insertAudit(
                    database: database, actorID: request.approvedBy ?? request.requestedBy,
                    action: "send.\(status.rawValue)", targetType: "send_request", targetID: id.rawValue
                )
                return true
            }
        }
        if settled { try? flushAuditOutbox() }
        return settled
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    private static func isCanonicalSendTransition(
        from current: SendRequestStatus,
        to next: SendRequestStatus
    ) -> Bool {
        switch (current, next) {
        case (.pending, .approved), (.pending, .denied), (.pending, .cancelled), (.pending, .expired),
             (.approved, .sending), (.approved, .failed), (.approved, .deliveryUncertain),
             (.sending, .sent), (.sending, .failed), (.sending, .deliveryUncertain):
            return true
        default:
            return false
        }
    }

    public func claimSendRequestForDelivery(
        id: SendRequestID,
        currentDraftHash: String,
        actor: Actor
    ) throws -> SendRequest {
        try claimSendRequestForDelivery(id: id, currentDraftHash: currentDraftHash, actor: actor, deliveryOperationID: nil)
    }

    /// `deliveryOperationID`: the mail-intent operation this approval is
    /// routed under, written atomically with the `sending` claim.
    public func claimSendRequestForDelivery(
        id: SendRequestID,
        currentDraftHash: String,
        actor: Actor,
        deliveryOperationID: String?
    ) throws -> SendRequest {
        if let coreMailWriter, let deliveryOperationID {
            // A Sync Node account's approved send, which the mail-intent router sends (P4-f3):
            // `ClaimRoutedSend` in the core; the approval policy and the audit rows are the app DB's.
            let request = try sendRequest(id: id)
            try ApprovalPolicy.validateApproval(request: request, currentDraftHash: currentDraftHash, actor: actor)
            guard request.status == .pending || request.status == .approved else {
                throw PlainpostError.validationFailed("Send request is already being processed or is no longer pending.")
            }
            if request.status == .approved, request.approvedDraftHash != currentDraftHash {
                throw PlainpostError.validationFailed("Approved draft hash does not match the current draft.")
            }
            try coreMailWriter.claimRoutedSend(
                requestID: id, actorID: actor.id, currentDraftHash: currentDraftHash, deliveryOperationID: deliveryOperationID
            )
            if request.status == .pending {
                try appendAudit(actorID: actor.id, action: "send.approved", targetType: "send_request", targetID: id.rawValue)
            }
            try appendAudit(actorID: actor.id, action: "send.sending", targetType: "send_request", targetID: id.rawValue)
            return try sendRequest(id: id)
        }
        #if DEBUG
        try requireSwiftCoreTableWrites()
        let request = try approvalLock.withLock {
            try databasePool.write { database in
                guard let row = try Row.fetchOne(
                    database,
                    sql: "SELECT payload_json FROM send_requests WHERE id = ?",
                    arguments: [id.rawValue]
                ) else {
                    throw PlainpostError.notFound("Send request not found.")
                }
                let request = try decodeJSON(SendRequest.self, from: row["payload_json"])
            try ApprovalPolicy.validateApproval(request: request, currentDraftHash: currentDraftHash, actor: actor)
            guard request.status == .pending || request.status == .approved else {
                throw PlainpostError.validationFailed("Send request is already being processed or is no longer pending.")
            }

            let approved: SendRequest
            if request.status == .pending {
                approved = request.updating(
                    status: .approved,
                    approvedBy: actor.id,
                    approvedDraftHash: currentDraftHash
                )
            } else {
                // Preserve an existing approval and only claim the subsequent
                // sending transition.
                guard request.approvedDraftHash == currentDraftHash else {
                    throw PlainpostError.validationFailed("Approved draft hash does not match the current draft.")
                }
                approved = request
            }
            var sending = approved.updating(status: .sending)
            if let deliveryOperationID {
                sending = sending.claimedForRoutedDelivery(operationID: deliveryOperationID)
            }
                try database.execute(
                    sql: "UPDATE send_requests SET payload_json = ? WHERE id = ?",
                    arguments: [try encodeJSON(sending), id.rawValue]
                )
                if request.status == .pending {
                    try insertAudit(
                        database: database,
                        actorID: actor.id,
                        action: "send.approved",
                        targetType: "send_request",
                        targetID: id.rawValue
                    )
                }
                try insertAudit(
                    database: database,
                    actorID: actor.id,
                    action: "send.sending",
                    targetType: "send_request",
                    targetID: id.rawValue
                )
                return sending
            }
        }
        try? flushAuditOutbox()
        return request
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    private func insertAudit(
        database: Database,
        actorID: String,
        action: String,
        targetType: String,
        targetID: String,
        result: String = "ok",
        ownership explicitOwnership: OwnershipClassification? = nil
    ) throws {
        let ownership = try explicitOwnership ?? Self.auditOwnership(
            action: action, targetType: targetType, targetID: targetID, database: database
        )
        try database.execute(
            sql: """
                INSERT INTO audit_entries (
                    id, actor_id, action, target_type, target_id, result, occurred_at,
                    owner_account_id, ownership_kind
                ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
                """,
            arguments: [
                "aud_\(UUID().uuidString.lowercased())", actorID, action, targetType, targetID, result,
                Date().timeIntervalSince1970, ownership.owner,
                ownership.kind.rawValue,
            ]
            )
    }

    private func canonicalAuditResult<Value: Encodable>(_ value: Value) throws -> String {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys, .withoutEscapingSlashes]
        return String(decoding: try encoder.encode(value), as: UTF8.self)
    }

    private func auditScope(_ scope: MailLabelScope) -> String {
        switch scope {
        case .allAccounts:
            return "allAccounts"
        case .account(let accountID):
            return "account:\(accountID.rawValue)"
        }
    }

    private func auditScope(_ scope: PlainpostSmartInboxRunScope) -> String {
        switch scope {
        case .allAccounts:
            return "allAccounts"
        case .account(let accountID):
            return "account:\(accountID.rawValue)"
        }
    }

    /// A send request's local Sent copy (an approval, a browser reply). Its ID is the canonical ID
    /// of the Message-ID it's sent with, as a direct send's, so the next Sent sync's copy is the
    /// same row (P4-f2, message-identity-v1). Copies recorded before kept `msg_sent_<request>`;
    /// `requestID` no longer names the copy.
    public func recordSentMessage(draft: Draft, requestID: SendRequestID, actor: Actor) throws -> MessageSummary {
        return try recordSentMessage(
            draft: draft,
            messageID: Self.sentCopyID(draft),
            actor: actor,
            auditAction: "message.sent_copy"
        )
    }

    public func recordDirectSentMessage(draft: Draft, actor: Actor) throws -> MessageSummary {
        return try recordSentMessage(
            draft: draft,
            messageID: Self.sentCopyID(draft),
            actor: actor,
            auditAction: "message.direct_send"
        )
    }

    /// The local Sent copy's ID: the canonical ID of `<draft ID@plainpost.local>`.
    public static func sentCopyID(_ draft: Draft) -> MessageID {
        MessageID(MailMessageIdentity.canonicalMessageID(
            accountID: draft.accountID, rfcMessageID: "<\(draft.id.rawValue)@plainpost.local>"))
    }

    private func recordSentMessage(
        draft: Draft,
        messageID: MessageID,
        actor: Actor,
        auditAction: String
    ) throws -> MessageSummary {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        let sentAt = Date(timeIntervalSince1970: Date().timeIntervalSince1970.rounded(.down))
        let rfcMessageID = "<\(draft.id.rawValue)@plainpost.local>"
        let sentMailboxID = MailboxID("mbx_\(draft.accountID.rawValue)_sent")
        let message = try databasePool.write { database in
            let sentMailbox = try Self.registryAccounts(in: database)
                .first { $0.accountID == draft.accountID.rawValue }?.sentMailbox ?? "Sent"
            var affectedMailboxOwnerIDs: Set<String> = []
            if let displacedMailbox = try Row.fetchOne(
                database,
                sql: "SELECT account_id, path FROM mailboxes WHERE id = ?",
                arguments: [sentMailboxID.rawValue]
            ) {
                let displacedAccountID: String = displacedMailbox["account_id"]
                let displacedPath: String = displacedMailbox["path"]
                affectedMailboxOwnerIDs.formUnion(try String.fetchAll(
                    database,
                    sql: """
                        SELECT DISTINCT message_id FROM mailbox_messages
                        WHERE account_id = ? AND mailbox_path = ? COLLATE NOCASE
                        """,
                    arguments: [displacedAccountID, displacedPath]
                ))
            }
            let message = MessageSummary(
                id: messageID,
                threadID: draft.sourceThreadID,
                from: draft.from,
                subject: draft.subject,
                preview: draft.bodyPlain,
                smartCategory: .personal,
                labels: [],
                isSeen: true,
                mailboxPath: sentMailbox,
                isDeleted: false,
                body: draft.bodyPlain,
                sentAt: sentAt,
                rfcMessageID: rfcMessageID,
                inReplyTo: draft.inReplyTo,
                references: draft.references,
                to: draft.to,
                cc: draft.cc
            )
            try database.execute(
                sql: """
                    INSERT INTO mailboxes (id, account_id, name, path, special_use)
                    VALUES (?, ?, ?, ?, '\\Sent')
                    ON CONFLICT(id) DO UPDATE SET
                        account_id = excluded.account_id,
                        name = excluded.name,
                        path = excluded.path,
                        special_use = excluded.special_use
                    """,
                arguments: [
                    sentMailboxID.rawValue,
                    draft.accountID.rawValue,
                    sentMailbox,
                    sentMailbox,
                ]
            )
            affectedMailboxOwnerIDs.formUnion(try String.fetchAll(
                database,
                sql: """
                    SELECT DISTINCT message_id FROM mailbox_messages
                    WHERE account_id = ? AND mailbox_path = ? COLLATE NOCASE
                    """,
                arguments: [draft.accountID.rawValue, sentMailbox]
            ))
            let values: [String?] = [
                message.id.rawValue, draft.accountID.rawValue, message.threadID?.rawValue,
                message.from.rawValue, message.fromDisplayName, message.subject, message.preview,
                message.smartCategory.rawValue,
                labelsJSON(message.labels), "1", message.mailboxPath, "0",
                String(sentAt.timeIntervalSince1970), rfcMessageID, message.inReplyTo,
                labelsJSON(message.references), message.replyTo?.rawValue,
                message.to.map(\.rawValue).joined(separator: "\n"),
                message.cc.map(\.rawValue).joined(separator: "\n"),
            ]
            try database.execute(
                sql: """
                    INSERT INTO messages (
                        id, account_id, thread_id, from_email, from_display_name, subject,
                        preview, smart_category, labels_json, is_seen,
                        mailbox_path, is_deleted, sent_at, rfc_message_id, in_reply_to,
                        references_json, reply_to_email, to_emails, cc_emails
                    ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
                    ON CONFLICT(id) DO UPDATE SET
                        account_id = excluded.account_id,
                        thread_id = excluded.thread_id,
                        from_email = excluded.from_email,
                        from_display_name = excluded.from_display_name,
                        subject = excluded.subject,
                        preview = excluded.preview,
                        smart_category = excluded.smart_category,
                        labels_json = excluded.labels_json,
                        is_seen = excluded.is_seen,
                        mailbox_path = excluded.mailbox_path,
                        is_deleted = excluded.is_deleted,
                        sent_at = excluded.sent_at,
                        rfc_message_id = excluded.rfc_message_id,
                        in_reply_to = excluded.in_reply_to,
                        references_json = excluded.references_json,
                        reply_to_email = excluded.reply_to_email,
                        to_emails = excluded.to_emails,
                        cc_emails = excluded.cc_emails
                """,
                arguments: StatementArguments(values)
            )
            try Self.writeBodies(of: message, database: database)
            // Plainpost sent it, so it knows exactly who was blind-copied.
            try Self.recordBcc(draft.bcc, messageID: message.id, database: database)
            try importUserVisibleLabels(
                message.labels,
                database: database,
                messageID: message.id.rawValue,
                accountID: draft.accountID.rawValue,
                actorID: actor.id
            )
            let existingLocalUID = try Int.fetchOne(
                database,
                sql: """
                    SELECT uid FROM mailbox_messages
                    WHERE account_id = ? AND mailbox_path = ? COLLATE NOCASE
                      AND uid_validity = 0 AND message_id = ?
                    LIMIT 1
                    """,
                arguments: [draft.accountID.rawValue, sentMailbox, message.id.rawValue]
            )
            let localUID = try existingLocalUID ?? Self.allocateLocalMailboxUID(
                accountID: draft.accountID.rawValue,
                mailboxPath: sentMailbox,
                database: database
            )
            if existingLocalUID == nil {
                try database.execute(
                    sql: """
                        INSERT INTO mailbox_messages (
                            account_id, mailbox_path, uid_validity, uid, message_id,
                            flags, internal_date
                        ) VALUES (?, ?, 0, ?, ?, '\\Seen', ?)
                        """,
                    arguments: [
                        draft.accountID.rawValue,
                        sentMailbox,
                        localUID,
                        message.id.rawValue,
                        sentAt.timeIntervalSince1970,
                    ]
                )
            }
            try SQLiteMailSearchProjectionWriter.upsert(
                messageID: message.id,
                metadata: IncomingMessageSearchMetadata(
                    to: draft.to,
                    cc: draft.cc,
                    bcc: draft.bcc,
                    attachments: draft.attachments.map {
                        IncomingMessageAttachmentMetadata(
                            filename: $0.filename,
                            mimeType: $0.mimeType
                        )
                    },
                    messageIdentifiers: [rfcMessageID] + draft.references
                ),
                database: database
            )
            affectedMailboxOwnerIDs.remove(message.id.rawValue)
            for affectedMessageID in affectedMailboxOwnerIDs.sorted() {
                try Self.refreshSearchProjectionIfIndexable(
                    messageID: MessageID(affectedMessageID),
                    database: database
                )
            }
            try insertAudit(
                database: database,
                actorID: actor.id,
                action: auditAction,
                targetType: "message",
                targetID: message.id.rawValue
            )
            return message
        }
        MailStoreChangeSignal.post(scope: .mailbox)
        return message
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    public func recordSendWarning(requestID: SendRequestID, action: String, actor: Actor) {
        try? appendAudit(actorID: actor.id, action: action, targetType: "send_request", targetID: requestID.rawValue)
    }

    // MARK: - Durable local operations

    public func enqueueJob(_ request: PlainpostJobRequest) throws -> PlainpostDurableJob {
        let now = Date()
        let result: PlainpostDurableJob = try databasePool.write { database in
            try enqueueJob(request, database: database, now: now)
        }
        MailStoreChangeSignal.post(scope: .operations)
        return result
    }

    package func resolvedSmartInboxInput(
        _ input: PlainpostAIOperationInput
    ) throws -> PlainpostAIOperationInput {
        let resolvedInput = input.resolvingSmartInboxClassifierIdentity()
        if resolvedInput.smartInboxRunMode == .rerunAll,
           let requestedLabelID = resolvedInput.smartInboxRunRequest.requestedLabelID {
            guard let requestedLabel = try mailLabel(id: requestedLabelID) else {
                throw MailLabelValidationError.unknownLabel
            }
            let scope: PlainpostSmartInboxRunScope = requestedLabel.scope.accountID
                .map(PlainpostSmartInboxRunScope.account)
                ?? .allAccounts
            return PlainpostAIOperationInput(
                operation: resolvedInput.operation,
                recordID: resolvedInput.recordID,
                conversationReferenceKind: resolvedInput.conversationReferenceKind,
                accountID: resolvedInput.accountID,
                expectedDirectSourceGeneration: resolvedInput.expectedDirectSourceGeneration,
                providerID: resolvedInput.providerID,
                modelID: resolvedInput.modelID,
                question: resolvedInput.question,
                conversation: resolvedInput.conversation,
                retrievalScope: resolvedInput.retrievalScope,
                activeConversationKey: resolvedInput.activeConversationKey,
                smartInboxRunRequest: PlainpostSmartInboxRunRequest(
                    mode: .rerunAll,
                    scope: scope,
                    requestedLabelID: requestedLabelID
                ),
                smartInboxRequestID: resolvedInput.smartInboxRequestID,
                smartInboxClassifierIdentity: resolvedInput.smartInboxClassifierIdentity,
                enqueueOnly: resolvedInput.enqueueOnly,
                askMailFilterOverride: resolvedInput.askMailFilterOverride
            )
        }
        return resolvedInput
    }

    func enqueueSmartInboxJob(
        input: PlainpostAIOperationInput
    ) throws -> PlainpostSmartInboxJobEnqueueResult {
        let durableInput = try resolvedSmartInboxInput(input)
        let catalogSnapshot = try smartInboxLabelCatalogSnapshot()
        let classificationInputs = try smartInboxClassificationInputs(
            scope: durableInput.smartInboxRunRequest.scope
        )
        return try enqueueSmartInboxJob(
            input: durableInput,
            classificationInputs: classificationInputs,
            catalogSnapshot: catalogSnapshot
        )
    }

    package func enqueueSmartInboxJob(
        input: PlainpostAIOperationInput,
        classificationInputs: [SmartInboxClassificationInput],
        catalogSnapshot: MailLabelCatalogSnapshot
    ) throws -> PlainpostSmartInboxJobEnqueueResult {
        let durableInput = try resolvedSmartInboxInput(input)
        if case .account(let accountID) = durableInput.smartInboxRunRequest.scope,
           classificationInputs.contains(where: { $0.accountID != accountID }) {
            throw PlainpostError.validationFailed(
                "Smart Inbox classification inputs must match the requested account scope."
            )
        }
        let payload = try JSONEncoder().encode(durableInput)
        let classifierDiscriminator = durableInput.resolvedSmartInboxClassifierIdentity.discriminator
        let now = Date()
        // The Direct source the run is for, read before the write and kept in the job's payload (P6-e, decision 7).
        let fence = try sourceFence()
        try Self.requireSmartInboxDirectSource(input: durableInput, fence: fence)
        let result: PlainpostSmartInboxJobEnqueueResult = try databasePool.write { database in
            try Self.requireSmartInboxEnabled(in: database)
            if let requestedLabelID = durableInput.smartInboxRunRequest.requestedLabelID {
                guard let requestedLabel = try coreReads().smartInboxLabelState(labelIDs: [requestedLabelID]).labels
                    .first(where: { $0.id == requestedLabelID }) else {
                    throw MailLabelValidationError.unknownLabel
                }
                let rawAccountID: String? = requestedLabel.scopeAccountID
                let currentScope: PlainpostSmartInboxRunScope = rawAccountID
                    .map { .account(AccountID($0)) }
                    ?? .allAccounts
                guard currentScope == durableInput.smartInboxRunRequest.scope else {
                    throw PlainpostError.validationFailed(
                        "The requested Smart Inbox label scope changed before enqueue."
                    )
                }
            }
            if durableInput.smartInboxRunMode == .rerunAll {
                guard durableInput.smartInboxRequestID?.isEmpty == false else {
                    throw PlainpostError.validationFailed("A full Smart Inbox rerun requires a request ID.")
                }
                if let active = try activeSmartInboxRerunJob(
                    database: database,
                    classifierIdentity: durableInput.resolvedSmartInboxClassifierIdentity,
                    scope: durableInput.smartInboxRunRequest.scope,
                    catalogFingerprint: catalogSnapshot.fingerprint
                ) {
                    if let activeInput = try? JSONDecoder().decode(
                        PlainpostAIOperationInput.self, from: Data(active.payloadJSON.utf8)
                    ), activeInput.expectedDirectSourceGeneration == durableInput.expectedDirectSourceGeneration {
                    return .job(active)
                    }
                }
            } else if let activeIncremental = try Row.fetchAll(
                database,
                sql: """
                    SELECT * FROM durable_jobs
                    WHERE kind = 'ai-operation' AND state IN ('queued', 'running', 'paused')
                      AND NOT (state = 'paused' AND pause_reason = 'smart-inbox-follow-up')
                    ORDER BY created_at, id
                    """
            ).lazy.compactMap({ row -> PlainpostDurableJob? in
                guard let activeInput = try? JSONDecoder().decode(
                    PlainpostAIOperationInput.self,
                    from: Data((row["payload_json"] as String).utf8)
                ), activeInput.operation == .recategorizeInbox,
                   activeInput.smartInboxRunMode == .incremental,
                   activeInput.smartInboxRunRequest.scope == durableInput.smartInboxRunRequest.scope,
                   activeInput.expectedDirectSourceGeneration == durableInput.expectedDirectSourceGeneration,
                   activeInput.resolvedSmartInboxClassifierIdentity
                    == durableInput.resolvedSmartInboxClassifierIdentity else {
                    return nil
                }
                let activeCatalogFingerprint = try? String.fetchOne(
                    database,
                    sql: """
                        SELECT catalog_fingerprint
                        FROM smart_inbox_label_catalog_snapshots
                        WHERE job_id = ?
                        """,
                    arguments: [row["id"] as String]
                )
                guard activeCatalogFingerprint == catalogSnapshot.fingerprint else {
                    return nil
                }
                return try decodeJob(row)
            }).first {
                let hasEligibleWork = try !eligibleIncrementalSmartInboxInputs(
                    database: database,
                    classificationInputs: classificationInputs,
                    classifierDiscriminator: classifierDiscriminator,
                    catalogFingerprint: catalogSnapshot.fingerprint
                ).isEmpty
                let isPrepared = try Bool.fetchOne(
                    database,
                    sql: "SELECT EXISTS(SELECT 1 FROM smart_inbox_work_preparations WHERE job_id = ?)",
                    arguments: [activeIncremental.id]
                ) ?? false
                if isPrepared, hasEligibleWork {
                    let existingSuccessorID = try String.fetchOne(
                        database,
                        sql: """
                            SELECT successor_job_id
                            FROM smart_inbox_incremental_follow_up_demands
                            WHERE predecessor_job_id = ?
                            """,
                        arguments: [activeIncremental.id]
                    )
                    let successorID: String
                    if let existingSuccessorID {
                        successorID = existingSuccessorID
                    } else {
                        let successor = try enqueueJob(
                            PlainpostJobRequest(
                                kind: .aiOperation,
                                payloadJSON: String(decoding: payload, as: UTF8.self),
                                priority: durableInput.operation.priority,
                                idempotencyKey: "ai:recategorizeInbox:follow-up:\(activeIncremental.id)"
                            ),
                            database: database,
                            now: now
                        )
                        successorID = successor.id
                        try database.execute(
                            sql: """
                                UPDATE durable_jobs
                                SET state = 'paused', pause_reason = 'smart-inbox-follow-up',
                                    progress_phase = 'paused'
                                WHERE id = ?
                            """,
                            arguments: [successorID]
                        )
                        let labelsJSON = String(
                            decoding: try JSONEncoder().encode(catalogSnapshot.labels),
                            as: UTF8.self
                        )
                        try database.execute(
                            sql: """
                                INSERT INTO smart_inbox_label_catalog_snapshots (
                                    job_id, catalog_fingerprint, labels_json, created_at
                                ) VALUES (?, ?, ?, ?)
                                """,
                            arguments: [
                                successorID,
                                catalogSnapshot.fingerprint,
                                labelsJSON,
                                catalogSnapshot.createdAt.timeIntervalSince1970,
                            ]
                        )
                    }
                    try database.execute(
                        sql: """
                            INSERT INTO smart_inbox_incremental_follow_up_demands (
                                predecessor_job_id, successor_job_id, payload_json, created_at
                            ) VALUES (?, ?, ?, ?)
                            ON CONFLICT(predecessor_job_id) DO UPDATE SET
                                successor_job_id = excluded.successor_job_id,
                                payload_json = excluded.payload_json,
                                created_at = excluded.created_at
                            """,
                        arguments: [activeIncremental.id, successorID, String(decoding: payload, as: UTF8.self), now.timeIntervalSince1970]
                    )
                }
                return .job(activeIncremental)
            }
            let eligible = durableInput.smartInboxRunMode == .rerunAll
                ? classificationInputs
                : try eligibleIncrementalSmartInboxInputs(
                    database: database,
                    classificationInputs: classificationInputs,
                    classifierDiscriminator: classifierDiscriminator,
                    catalogFingerprint: catalogSnapshot.fingerprint
                )
            if durableInput.smartInboxRunMode == .incremental, eligible.isEmpty {
                return .upToDate
            }
            let discriminator: String
            switch durableInput.smartInboxRunMode {
            case .incremental:
                discriminator = "incremental:\(durableInput.smartInboxRunRequest.scope.identityValue)"
            case .rerunAll:
                discriminator = "rerun-current-workset:\(durableInput.smartInboxRunRequest.scope.identityValue)"
            }
            let sourceDiscriminator = durableInput.expectedDirectSourceGeneration.map {
                ":direct-generation:\($0)"
            } ?? ""
            let fingerprint = SmartInboxClassificationFingerprint.workSet(
                inputs: eligible,
                discriminator: discriminator + sourceDiscriminator,
                classifierDiscriminator: classifierDiscriminator,
                catalogFingerprint: catalogSnapshot.fingerprint
            )
            let request = PlainpostJobRequest(
                kind: .aiOperation,
                payloadJSON: String(decoding: payload, as: UTF8.self),
                priority: durableInput.operation.priority,
                idempotencyKey: "ai:recategorizeInbox:v3:\(fingerprint)",
                replaceTerminalDuplicate: durableInput.smartInboxRunMode == .rerunAll
            )
            let job = try enqueueJob(request, database: database, now: now)
            let labelsJSON = String(
                decoding: try JSONEncoder().encode(catalogSnapshot.labels),
                as: UTF8.self
            )
            try database.execute(
                sql: """
                    INSERT OR IGNORE INTO smart_inbox_label_catalog_snapshots (
                        job_id, catalog_fingerprint, labels_json, created_at
                    ) VALUES (?, ?, ?, ?)
                    """,
                arguments: [
                    job.id,
                    catalogSnapshot.fingerprint,
                    labelsJSON,
                    catalogSnapshot.createdAt.timeIntervalSince1970,
                ]
            )
            if durableInput.smartInboxRunMode == .rerunAll {
                let ownership = try Self.requiredJobOwnership(jobID: job.id, database: database)
                try insertAudit(
                    database: database,
                    actorID: "local-user",
                    action: "smart_inbox.reclassification.start",
                    targetType: "smart_inbox_reclassification",
                    targetID: job.id,
                    result: try canonicalAuditResult(
                        SmartInboxReclassificationStartAuditResult(
                            jobID: job.id,
                            messageCount: eligible.count,
                            modelID: durableInput.resolvedSmartInboxClassifierIdentity.modelID,
                            providerID: durableInput.resolvedSmartInboxClassifierIdentity.providerID,
                            requestedLabelID: durableInput.smartInboxRunRequest.requestedLabelID,
                            scope: auditScope(durableInput.smartInboxRunRequest.scope)
                        )
                    ),
                    ownership: ownership
                )
            }
            return .job(job)
        }
        // A flip between the read and the commit: the job this call answers is for a source that is gone. It is
        // cancelled by its ID (a job row is never deleted: its events and the activity UI keep it), and the
        // enqueue is refused. A follow-up it queued carries the same generation, so its claim refuses it.
        if case .job(let job) = result, let accountID = durableInput.accountID,
           let generation = durableInput.expectedDirectSourceGeneration,
           try !fence.isCurrent(accountID: accountID, generation: generation) {
            try databasePool.write { database in _ = try cancelJob(database: database, id: job.id, now: Date()) }
            MailStoreChangeSignal.post(scope: .operations)
            throw NodeMailModeStoreError.generationConflict
        }
        if durableInput.smartInboxRunMode == .rerunAll {
            MailStoreChangeSignal.post(scope: .operations)
        }
        return result
    }

    /// The writing-style learning run that is queued, running or paused, if any.
    public func activeWritingStyleLearningJob() throws -> PlainpostDurableJob? {
        try databasePool.read { database in
            let rows = try Row.fetchAll(database, sql: """
                SELECT * FROM durable_jobs
                WHERE kind = 'ai-operation' AND state IN ('queued', 'running', 'paused')
                ORDER BY created_at, id
                """)
            for row in rows {
                guard let input = try? JSONDecoder().decode(
                    PlainpostAIOperationInput.self, from: Data((row["payload_json"] as String).utf8)
                ), input.operation == .learnWritingStyle else { continue }
                return try decodeJob(row)
            }
            return nil
        }
    }

    public func activeSmartInboxRerunJob() throws -> PlainpostDurableJob? {
        try databasePool.read { database in
            try activeSmartInboxRerunJob(
                database: database,
                classifierIdentity: nil,
                scope: nil,
                catalogFingerprint: nil
            )
        }
    }

    public func activeSmartInboxRerunJob(
        accountID: AccountID,
        sourceGeneration: Int64
    ) throws -> PlainpostDurableJob? {
        try databasePool.read { database in
            try Self.sourceFence(database).require(.direct, accountID: accountID, generation: sourceGeneration)
            return try activeSmartInboxRerunJob(
                database: database,
                classifierIdentity: nil,
                scope: .account(accountID),
                catalogFingerprint: nil,
                selectedAccountID: accountID,
                selectedSourceGeneration: sourceGeneration
            )
        }
    }

    public func latestSmartInboxRerunJob() throws -> PlainpostDurableJob? {
        try databasePool.read { database in
            let rows = try Row.fetchAll(
                database,
                sql: """
                    SELECT * FROM durable_jobs
                    WHERE kind = 'ai-operation'
                    ORDER BY created_at DESC, rowid DESC
                    """
            )
            return try rows.lazy.compactMap { row -> PlainpostDurableJob? in
                guard let input = try? JSONDecoder().decode(
                    PlainpostAIOperationInput.self,
                    from: Data((row["payload_json"] as String).utf8)
                ), input.operation == .recategorizeInbox, input.smartInboxRunMode == .rerunAll else {
                    return nil
                }
                return try decodeJob(row)
            }.first
        }
    }

    public func smartInboxActivityJob(now: Date = Date()) throws -> PlainpostDurableJob? {
        try databasePool.read { database in
            try smartInboxActivityJob(database: database, now: now)
        }
    }

    public func smartInboxActivityJob(
        accountID: AccountID,
        sourceGeneration: Int64,
        now: Date = Date()
    ) throws -> PlainpostDurableJob? {
        try databasePool.read { database in
            try Self.sourceFence(database).require(.direct, accountID: accountID, generation: sourceGeneration)
            return try smartInboxActivityJob(
                database: database, now: now,
                selectedAccountID: accountID, selectedSourceGeneration: sourceGeneration
            )
        }
    }

    private func smartInboxActivityJob(
        database: Database,
        now: Date,
        selectedAccountID: AccountID? = nil,
        selectedSourceGeneration: Int64? = nil
    ) throws -> PlainpostDurableJob? {
        let rows = try Row.fetchAll(
            database,
            sql: """
                SELECT * FROM durable_jobs
                WHERE kind = 'ai-operation'
                  AND (? IS NULL OR (owner_account_id = ? AND ownership_kind = 'account'))
                  AND (
                    state IN ('queued', 'running', 'paused')
                    OR (state = 'failed' AND updated_at >= ?)
                  )
                ORDER BY
                  CASE state
                    WHEN 'running' THEN 0
                    WHEN 'paused' THEN CASE pause_reason
                      WHEN 'user-requested' THEN 1
                      WHEN 'low-power' THEN 1
                      WHEN 'smart-inbox-follow-up' THEN 4
                      ELSE 2
                    END
                    WHEN 'queued' THEN 3
                    WHEN 'failed' THEN 5
                    ELSE 6
                  END,
                  updated_at DESC,
                  rowid DESC
                """,
            arguments: [
                selectedAccountID?.rawValue, selectedAccountID?.rawValue,
                now.addingTimeInterval(-3_600).timeIntervalSince1970,
            ]
        )
        return try rows.lazy.compactMap { row -> PlainpostDurableJob? in
            guard let input = try? JSONDecoder().decode(
                PlainpostAIOperationInput.self,
                from: Data((row["payload_json"] as String).utf8)
            ), input.operation == .recategorizeInbox else {
                return nil
            }
            if let selectedAccountID {
                guard input.smartInboxRunRequest.scope == .account(selectedAccountID),
                      input.accountID == selectedAccountID,
                      input.expectedDirectSourceGeneration == selectedSourceGeneration else {
                    return nil
                }
            }
            return try decodeJob(row)
        }.first
    }

    private func activeSmartInboxRerunJob(
        database: Database,
        classifierIdentity: SmartInboxClassifierIdentity?,
        scope: PlainpostSmartInboxRunScope?,
        catalogFingerprint: String?,
        selectedAccountID: AccountID? = nil,
        selectedSourceGeneration: Int64? = nil
    ) throws -> PlainpostDurableJob? {
        let rows = try Row.fetchAll(
            database,
            sql: """
                SELECT * FROM durable_jobs
                WHERE kind = 'ai-operation' AND state IN ('queued', 'running', 'paused')
                  AND (? IS NULL OR (owner_account_id = ? AND ownership_kind = 'account'))
                ORDER BY created_at, id
                """,
            arguments: [selectedAccountID?.rawValue, selectedAccountID?.rawValue]
        )
        for row in rows {
            guard let input = try? JSONDecoder().decode(
                PlainpostAIOperationInput.self,
                from: Data((row["payload_json"] as String).utf8)
            ), input.operation == .recategorizeInbox, input.smartInboxRunMode == .rerunAll else {
                continue
            }
            if let classifierIdentity,
               input.resolvedSmartInboxClassifierIdentity != classifierIdentity {
                continue
            }
            if let scope, input.smartInboxRunRequest.scope != scope {
                continue
            }
            if let selectedAccountID,
               (input.smartInboxRunRequest.scope != .account(selectedAccountID)
                || input.accountID != selectedAccountID
                || input.expectedDirectSourceGeneration != selectedSourceGeneration) {
                continue
            }
            if let catalogFingerprint {
                let storedFingerprint = try String.fetchOne(
                    database,
                    sql: """
                        SELECT catalog_fingerprint
                        FROM smart_inbox_label_catalog_snapshots
                        WHERE job_id = ?
                        """,
                    arguments: [row["id"] as String]
                )
                if storedFingerprint != catalogFingerprint {
                    continue
                }
            }
            return try decodeJob(row)
        }
        return nil
    }

    private func enqueueJob(
        _ request: PlainpostJobRequest,
        database: Database,
        now: Date
    ) throws -> PlainpostDurableJob {
        if request.kind == .aiOperation,
           let input = try? JSONDecoder().decode(PlainpostAIOperationInput.self, from: Data(request.payloadJSON.utf8)),
           input.operation == .recategorizeInbox {
            try Self.requireSmartInboxEnabled(in: database)
        }
        if let row = try Row.fetchOne(
            database,
            sql: "SELECT * FROM durable_jobs WHERE idempotency_key = ?",
            arguments: [request.idempotencyKey]
        ) {
            let existing = try decodeJob(row)
            if request.replaceTerminalDuplicate,
               [.completed, .failed, .cancelled, .deliveryUncertain].contains(existing.state) {
                try database.execute(
                    sql: "UPDATE durable_jobs SET idempotency_key = ? WHERE id = ?",
                    arguments: [
                        "retired:\(UUID().uuidString.lowercased()):\(existing.idempotencyKey)",
                        existing.id,
                    ]
                )
            } else {
                return existing
            }
        }

        let job = PlainpostDurableJob(
            id: "job_\(UUID().uuidString.lowercased())",
            kind: request.kind,
            payloadJSON: request.payloadJSON,
            priority: request.priority,
            availableAt: request.availableAt ?? now,
            maxAttempts: request.maxAttempts,
            idempotencyKey: request.idempotencyKey,
            createdAt: now,
            updatedAt: now
        )
        let ownership = try Self.operationOwnership(
            kind: request.kind,
            payloadJSON: request.payloadJSON,
            database: database
        )
        try database.execute(
            sql: """
                INSERT INTO durable_jobs (
                    id, kind, payload_json, state, priority, available_at, attempt, max_attempts,
                    cancellation_requested, idempotency_key, created_at, updated_at,
                    owner_account_id, ownership_kind
                ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?, ?, ?)
                """,
            arguments: [
                job.id, job.kind.rawValue, job.payloadJSON, job.state.rawValue,
                job.priority, job.availableAt.timeIntervalSince1970, job.attempt,
                job.maxAttempts, job.idempotencyKey,
                job.createdAt.timeIntervalSince1970, job.updatedAt.timeIntervalSince1970,
                ownership.owner,
                ownership.kind.rawValue,
            ]
        )
        return job
    }

    struct SyncJobScope {
        let fingerprint: String
        let mailboxPaths: [String]
        let recentMessageLimit: Int
        let downloadCompleteHistory: Bool
        let incrementalOnly: Bool
        let establishesReadiness: Bool
        let reconciliationGeneration: Int
    }

    static func requiresRemoteStateReconciliation(_ input: PlainpostInboxSyncInput) -> Bool {
        input.trigger != .realTimeSignal
    }

    private static func ensureSyncJobScope(
        database: Database,
        jobID: String,
        input: PlainpostInboxSyncInput
    ) throws {
        guard try Row.fetchOne(
            database,
            sql: "SELECT 1 FROM sync_job_scopes WHERE job_id = ?",
            arguments: [jobID]
        ) == nil else {
            return
        }
        let scope = try makeSyncJobScope(database: database, input: input)
        try database.execute(
            sql: """
                INSERT INTO sync_job_scopes (
                    job_id, scope_fingerprint, mailbox_paths_json, recent_message_limit,
                    download_complete_history, incremental_only, establishes_readiness,
                    reconciliation_generation
                ) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
                ON CONFLICT(job_id) DO NOTHING
                """,
            arguments: [
                jobID,
                scope.fingerprint,
                String(decoding: try JSONEncoder().encode(scope.mailboxPaths), as: UTF8.self),
                scope.recentMessageLimit,
                scope.downloadCompleteHistory,
                scope.incrementalOnly,
                scope.establishesReadiness,
                scope.reconciliationGeneration,
            ]
        )
        if database.changesCount != 1 {
            guard try Row.fetchOne(
                database,
                sql: "SELECT 1 FROM sync_job_scopes WHERE job_id = ?",
                arguments: [jobID]
            ) != nil else {
                throw PlainpostError.validationFailed("Inbox sync scope could not be persisted.")
            }
        }
    }

    static func syncScopeFingerprint(
        preferences: MailSyncPreferences,
        selectedModes: [(key: String, value: MailboxSyncMode)]
    ) -> String {
        var data = Data()
        let values = [
            "sync-scope-v1",
            String(preferences.recentMessageLimit),
            preferences.keepDays.map { "days:\($0)" } ?? "count",
            preferences.downloadCompleteHistory ? "complete" : "recent",
        ] + selectedModes.flatMap { [$0.key, $0.value.rawValue] }
        for value in values {
            let bytes = Data(value.utf8)
            var length = UInt64(bytes.count).bigEndian
            withUnsafeBytes(of: &length) { data.append(contentsOf: $0) }
            data.append(bytes)
        }
        return SHA256.hash(data: data).map { String(format: "%02x", $0) }.joined()
    }

    public func job(id: String) throws -> PlainpostDurableJob {
        guard let row = try fetchRows("SELECT * FROM durable_jobs WHERE id = ?", [id]).first else {
            throw PlainpostError.notFound("Local operation not found.")
        }
        return try decodeJob(row)
    }

    public func job(idempotencyKey: String) throws -> PlainpostDurableJob? {
        guard let row = try fetchRows(
            "SELECT * FROM durable_jobs WHERE idempotency_key = ?",
            [idempotencyKey]
        ).first else {
            return nil
        }
        return try decodeJob(row)
    }

    public func jobs(limit: Int = 100) throws -> [PlainpostDurableJob] {
        let rows = try fetchRows(
            "SELECT * FROM durable_jobs ORDER BY created_at DESC LIMIT ?",
            [String(max(1, min(limit, 1_000)))]
        )
        return try rows.map(decodeJob)
    }

    public func earliestQueuedJobAvailability(
        allowedKinds: Set<PlainpostOperationKind>
    ) throws -> Date? {
        try earliestQueuedJobAvailability(
            strictlyAfter: nil,
            allowedKinds: allowedKinds
        )
    }

    public func earliestQueuedJobAvailability(
        strictlyAfterReadyCutoff date: Date,
        allowedKinds: Set<PlainpostOperationKind>
    ) throws -> Date? {
        try earliestQueuedJobAvailability(
            strictlyAfter: date,
            allowedKinds: allowedKinds
        )
    }

    /// When the next job queued for later becomes due, counting only jobs never yet attempted
    /// (an Undo window, a scheduled start), not a retry backoff: those have run and failed, and
    /// a worker that wakes for them would burn the job's attempts while the device is offline.
    public func earliestDeferredFirstAttemptJobAvailability(
        strictlyAfterReadyCutoff date: Date,
        allowedKinds: Set<PlainpostOperationKind>
    ) throws -> Date? {
        try earliestQueuedJobAvailability(
            strictlyAfter: date,
            allowedKinds: allowedKinds,
            firstAttemptOnly: true
        )
    }

    private func earliestQueuedJobAvailability(
        strictlyAfter date: Date?,
        allowedKinds: Set<PlainpostOperationKind>,
        firstAttemptOnly: Bool = false
    ) throws -> Date? {
        guard !allowedKinds.isEmpty else { return nil }
        let kinds = allowedKinds.map(\.rawValue).sorted()
        let placeholders = Array(
            repeating: "?",
            count: kinds.count
        ).joined(separator: ", ")
        let availabilityClause =
            date == nil ? "" : "AND available_at > ?"
        var arguments: StatementArguments = date.map { [$0.timeIntervalSince1970] } ?? []
        _ = arguments.append(contentsOf: StatementArguments(kinds))
        let rows: [Row]
        do {
            rows = try databasePool.read { database in
                try Row.fetchAll(
                    database,
                    sql: """
                        SELECT MIN(available_at) AS next_available_at
                        FROM durable_jobs
                        WHERE state = 'queued'
                          \(availabilityClause)
                          \(firstAttemptOnly ? "AND attempt = 0" : "")
                          AND kind IN (\(placeholders))
                        """,
                    arguments: arguments
                )
            }
        } catch {
            throw databaseError(error)
        }
        let timestamp: Double? = rows.first?["next_available_at"]
        return timestamp.map(Date.init(timeIntervalSince1970:))
    }

    public func diagnosticsJobPage(
        now: Date,
        anchor: PlainpostDiagnosticsPageAnchor?,
        offset: Int,
        limit: Int
    ) throws -> PlainpostDiagnosticsJobPage {
        try diagnosticsJobPage(
            now: now, anchor: anchor, offset: offset, limit: limit, selectedDirectSource: nil
        )
    }

    public func diagnosticsJobPage(
        now: Date,
        anchor: PlainpostDiagnosticsPageAnchor?,
        offset: Int,
        limit: Int,
        accountID: AccountID,
        sourceGeneration: Int64
    ) throws -> PlainpostDiagnosticsJobPage {
        try diagnosticsJobPage(
            now: now, anchor: anchor, offset: offset, limit: limit,
            selectedDirectSource: (accountID, sourceGeneration)
        )
    }

    private func diagnosticsJobPage(
        now: Date,
        anchor: PlainpostDiagnosticsPageAnchor?,
        offset: Int,
        limit: Int,
        selectedDirectSource: (AccountID, Int64)?
    ) throws -> PlainpostDiagnosticsJobPage {
        let normalizedOffset = max(0, offset)
        let normalizedLimit = max(0, limit)
        do {
            return try databasePool.read { database in
                if let (accountID, generation) = selectedDirectSource {
                    try Self.sourceFence(database).require(.direct, accountID: accountID, generation: generation)
                }
                let ownerPredicate = selectedDirectSource == nil
                    ? ""
                    : " AND ownership_kind = 'account' AND owner_account_id = ?"
                let ownerArguments: StatementArguments = selectedDirectSource.map {
                    [$0.0.rawValue]
                } ?? []
                let activeRows = try Row.fetchAll(
                    database,
                    sql: """
                        SELECT * FROM durable_jobs
                        WHERE state IN ('queued', 'running', 'paused')
                          \(ownerPredicate)
                          AND NOT (
                            state = 'paused'
                            AND pause_reason = 'smart-inbox-follow-up'
                          )
                        ORDER BY updated_at DESC, id DESC
                        """,
                    arguments: ownerArguments
                )
                let terminalCutoff = anchor?.terminalCutoff ?? now.addingTimeInterval(-3_600)
                let maximumTerminalSequence: Int64
                if let anchoredMaximumTerminalSequence = anchor?.maximumTerminalSequence {
                    maximumTerminalSequence = anchoredMaximumTerminalSequence
                } else {
                    maximumTerminalSequence = try Int64.fetchOne(
                        database,
                        sql: """
                            SELECT COALESCE(
                                (SELECT seq FROM sqlite_sequence
                                 WHERE name = 'durable_job_terminal_events'),
                                0
                            )
                            """
                    ) ?? 0
                }
                let resolvedAnchor: PlainpostDiagnosticsPageAnchor?
                if let anchor {
                    resolvedAnchor = PlainpostDiagnosticsPageAnchor(
                        updatedAt: anchor.updatedAt,
                        id: anchor.id,
                        terminalCutoff: terminalCutoff,
                        maximumTerminalSequence: maximumTerminalSequence,
                        terminalJobIDs: anchor.terminalJobIDs
                    )
                } else {
                    let row = try Row.fetchOne(
                        database,
                        sql: """
                            SELECT updated_at, id FROM durable_jobs
                            WHERE state NOT IN ('queued', 'running', 'paused')
                              \(ownerPredicate)
                              AND updated_at >= ?
                              AND terminal_sequence <= ?
                            ORDER BY updated_at DESC, id DESC
                            LIMIT 1
                            """,
                        arguments: ownerArguments + [
                            terminalCutoff.timeIntervalSince1970, maximumTerminalSequence
                        ]
                    )
                    let timestamp: Double? = row?["updated_at"]
                    let id: String? = row?["id"]
                    resolvedAnchor = timestamp.flatMap { timestamp in
                        id.map {
                            PlainpostDiagnosticsPageAnchor(
                                updatedAt: Date(timeIntervalSince1970: timestamp),
                                id: $0,
                                terminalCutoff: terminalCutoff,
                                maximumTerminalSequence: maximumTerminalSequence
                            )
                        }
                    }
                }
                guard let resolvedAnchor else {
                    return PlainpostDiagnosticsJobPage(
                        activeJobs: try activeRows.map(decodeJob),
                        terminalJobs: [],
                        anchor: nil,
                        totalTerminalCount: 0,
                        offset: 0,
                        limit: normalizedLimit
                    )
                }
                let terminalArguments: StatementArguments = ownerArguments + [
                    terminalCutoff.timeIntervalSince1970,
                    resolvedAnchor.updatedAt.timeIntervalSince1970,
                    resolvedAnchor.updatedAt.timeIntervalSince1970,
                    resolvedAnchor.id,
                    maximumTerminalSequence,
                ]
                let totalTerminalCount = try Int.fetchOne(
                    database,
                    sql: """
                        SELECT COUNT(*) FROM durable_jobs
                        WHERE state NOT IN ('queued', 'running', 'paused')
                          \(ownerPredicate)
                          AND updated_at >= ?
                          AND (updated_at < ? OR (updated_at = ? AND id <= ?))
                          AND terminal_sequence <= ?
                        """,
                    arguments: terminalArguments
                ) ?? 0
                let effectiveOffset: Int
                if normalizedLimit == 0 || totalTerminalCount == 0 {
                    effectiveOffset = 0
                } else if normalizedOffset >= totalTerminalCount {
                    effectiveOffset = ((totalTerminalCount - 1) / normalizedLimit) * normalizedLimit
                } else {
                    effectiveOffset = normalizedOffset
                }
                let terminalRows = try Row.fetchAll(
                    database,
                    sql: """
                        SELECT * FROM durable_jobs
                        WHERE state NOT IN ('queued', 'running', 'paused')
                          \(ownerPredicate)
                          AND updated_at >= ?
                          AND (updated_at < ? OR (updated_at = ? AND id <= ?))
                          AND terminal_sequence <= ?
                        ORDER BY updated_at DESC, id DESC
                        LIMIT ? OFFSET ?
                        """,
                    arguments: terminalArguments + [normalizedLimit, effectiveOffset]
                )
                return try PlainpostDiagnosticsJobPage(
                    activeJobs: activeRows.map(decodeJob),
                    terminalJobs: terminalRows.map(decodeJob),
                    anchor: resolvedAnchor,
                    totalTerminalCount: totalTerminalCount,
                    offset: effectiveOffset,
                    limit: normalizedLimit
                )
            }
        } catch {
            throw databaseError(error)
        }
    }

    public func diagnosticsJobs(
        now: Date = Date(),
        recentTerminalLimit: Int = 50
    ) throws -> [PlainpostDurableJob] {
        let page = try diagnosticsJobPage(
            now: now,
            anchor: nil,
            offset: 0,
            limit: recentTerminalLimit
        )
        return (page.activeJobs + page.terminalJobs)
            .sorted { ($0.updatedAt, $0.id) > ($1.updatedAt, $1.id) }
    }

    public func claimNextJob(now: Date = Date(), leaseDuration: TimeInterval = 120) throws -> PlainpostDurableJob? {
        try claimNextJob(now: now, leaseDuration: leaseDuration, allowedKinds: nil)
    }

    public func cancelQueuedJobBeforeAvailability(id: String, now: Date = Date()) throws -> Bool {
        let cancelled = try databasePool.write { database in
            try database.execute(
                sql: """
                    UPDATE durable_jobs
                    SET state = 'cancelled', updated_at = ?
                    WHERE id = ? AND state = 'queued' AND available_at > ?
                    """,
                arguments: [now.timeIntervalSince1970, id, now.timeIntervalSince1970]
            )
            let cancelled = database.changesCount == 1
            if cancelled {
                try self.resolveSmartInboxFollowUpPair(
                    database: database,
                    predecessorID: id,
                    resolution: .cancel,
                    now: now
                )
            }
            return cancelled
        }
        if cancelled {
            MailStoreChangeSignal.post(scope: .operations)
        }
        return cancelled
    }

    public func recoverBackgroundAgentJobs(
        allowedKinds: Set<PlainpostOperationKind>,
        now: Date = Date()
    ) throws -> BackgroundJobRecoverySummary {
        guard !allowedKinds.isEmpty else {
            return BackgroundJobRecoverySummary(requeuedExpiredCount: 0, cancelledDuplicateCount: 0)
        }
        let kindValues = allowedKinds.map(\.rawValue).sorted()
        let placeholders = Array(repeating: "?", count: kindValues.count).joined(separator: ", ")
        let uncertainDeliveryKinds = [PlainpostOperationKind.approvedDelivery]
            .filter(allowedKinds.contains).map(\.rawValue).sorted()
        let uncertainPlaceholders = Array(
            repeating: "?",
            count: uncertainDeliveryKinds.count
        ).joined(separator: ", ")
        let cancellationExclusionPredicate = uncertainDeliveryKinds.isEmpty
            ? ""
            : " AND kind NOT IN (\(uncertainPlaceholders))"
        func recoveryArguments(_ timestamps: [TimeInterval]) -> StatementArguments {
            var arguments = StatementArguments(timestamps)
            _ = arguments.append(contentsOf: StatementArguments(kindValues))
            return arguments
        }
        func cancellationRecoveryArguments(_ timestamps: [TimeInterval]) -> StatementArguments {
            var arguments = recoveryArguments(timestamps)
            _ = arguments.append(contentsOf: StatementArguments(uncertainDeliveryKinds))
            return arguments
        }
        let recovery = try databasePool.write {
            database -> (summary: BackgroundJobRecoverySummary, acknowledgedPauseCount: Int) in
            let expiredCancellationJobIDs = try String.fetchAll(
                database,
                sql: """
                    SELECT id FROM durable_jobs
                    WHERE state = 'running' AND cancellation_requested = 1
                      AND COALESCE(lease_expires_at, 0) < ?
                      AND kind IN (\(placeholders))\(cancellationExclusionPredicate)
                    ORDER BY id
                    """,
                arguments: cancellationRecoveryArguments([now.timeIntervalSince1970])
            )
            try database.execute(
                sql: """
                    UPDATE durable_jobs
                    SET state = 'cancelled', lease_token = NULL, lease_expires_at = NULL, updated_at = ?
                    WHERE state = 'running' AND cancellation_requested = 1
                      AND COALESCE(lease_expires_at, 0) < ?
                      AND kind IN (\(placeholders))\(cancellationExclusionPredicate)
                    """,
                arguments: cancellationRecoveryArguments([
                    now.timeIntervalSince1970,
                    now.timeIntervalSince1970,
                ])
            )
            for jobID in expiredCancellationJobIDs {
                try self.recordSmartInboxReclassificationCompletion(
                    database: database,
                    jobID: jobID,
                    status: "cancelled",
                    errorClass: "cancelled"
                )
                try self.resolveSmartInboxFollowUpPair(
                    database: database,
                    predecessorID: jobID,
                    resolution: .cancel,
                    now: now
                )
            }
            try database.execute(
                sql: """
                    UPDATE durable_jobs
                    SET state = 'paused',
                        pause_requested = 0,
                        pause_attempt_credit = 1,
                        pause_reason = CASE WHEN pause_reason IN ('smart-inbox-disabled', 'low-power') THEN pause_reason ELSE 'user-requested' END,
                        lease_token = NULL,
                        lease_expires_at = NULL,
                        updated_at = ?
                    WHERE state = 'running'
                      AND cancellation_requested = 0
                      AND pause_requested = 1
                      AND COALESCE(lease_expires_at, 0) < ?
                      AND kind IN (\(placeholders))
                    """,
                arguments: recoveryArguments([
                    now.timeIntervalSince1970,
                    now.timeIntervalSince1970,
                ])
            )
            let acknowledgedPauseCount = database.changesCount
            if !uncertainDeliveryKinds.isEmpty {
                try self.markExpiredApprovedDeliveriesUncertain(database: database, now: now)
            }
            try database.execute(
                sql: """
                    UPDATE durable_jobs
                    SET state = 'queued', lease_token = NULL, lease_expires_at = NULL,
                        attempt = MIN(attempt, MAX(max_attempts - 1, 0)),
                        available_at = MIN(available_at, ?), updated_at = ?
                    WHERE state = 'running' AND cancellation_requested = 0
                      AND pause_requested = 0
                      AND COALESCE(lease_expires_at, 0) < ?
                      AND kind IN (\(placeholders))
                    """,
                arguments: recoveryArguments([
                    now.timeIntervalSince1970,
                    now.timeIntervalSince1970,
                    now.timeIntervalSince1970,
                ])
            )
            let requeuedExpiredCount = database.changesCount

            var cancelledDuplicateCount = 0
            if allowedKinds.contains(.aiOperation) {
                let rows = try Row.fetchAll(
                    database,
                    sql: """
                        SELECT jobs.id, jobs.payload_json, jobs.state, jobs.pause_reason,
                            snapshots.catalog_fingerprint
                        FROM durable_jobs jobs
                        LEFT JOIN smart_inbox_label_catalog_snapshots snapshots
                          ON snapshots.job_id = jobs.id
                        WHERE jobs.kind = 'ai-operation'
                          AND jobs.state IN ('queued', 'running', 'paused')
                          AND NOT (
                            jobs.state = 'paused'
                            AND jobs.pause_reason = 'smart-inbox-follow-up'
                          )
                        ORDER BY CASE
                            WHEN jobs.state = 'paused'
                              AND jobs.pause_reason = 'user-requested' THEN 0
                            WHEN jobs.state = 'running' THEN 1
                            ELSE 2
                        END, jobs.created_at, jobs.id
                        """
                )
                let incrementalRows = rows.compactMap { row
                    -> (row: Row, key: SmartInboxIncrementalCompatibilityKey)? in
                    guard let input = try? JSONDecoder().decode(
                        PlainpostAIOperationInput.self,
                        from: Data((row["payload_json"] as String).utf8)
                    ), input.operation == .recategorizeInbox,
                       input.smartInboxRunMode == .incremental else {
                        return nil
                    }
                    let catalogFingerprint: String? = row["catalog_fingerprint"]
                    return (
                        row,
                        SmartInboxIncrementalCompatibilityKey(
                            classifierDiscriminator: input.resolvedSmartInboxClassifierIdentity.discriminator,
                            scopeIdentity: input.smartInboxRunRequest.scope.identityValue,
                            catalogFingerprint: catalogFingerprint
                        )
                    )
                }
                var retainedIncrementalKeys = Set<SmartInboxIncrementalCompatibilityKey>()
                for candidate in incrementalRows {
                    let state = candidate.row["state"] as String
                    let pauseReason: String? = candidate.row["pause_reason"]
                    if state == PlainpostOperationState.paused.rawValue,
                       pauseReason == "user-requested" {
                        retainedIncrementalKeys.insert(candidate.key)
                        continue
                    }
                    guard !retainedIncrementalKeys.insert(candidate.key).inserted,
                          state != PlainpostOperationState.running.rawValue else {
                        continue
                    }
                    try database.execute(
                        sql: """
                            UPDATE durable_jobs
                            SET state = 'cancelled', error_code = 'SUPERSEDED_INCREMENTAL',
                                error_message = 'Superseded by existing incremental Smart Inbox work.',
                                lease_token = NULL, lease_expires_at = NULL, updated_at = ?
                            WHERE id = ? AND state IN ('queued', 'paused')
                              AND NOT (
                                state = 'paused' AND pause_reason = 'user-requested'
                              )
                            """,
                        arguments: [now.timeIntervalSince1970, candidate.row["id"] as String]
                    )
                    cancelledDuplicateCount += database.changesCount
                    if database.changesCount == 1 {
                        try self.resolveSmartInboxFollowUpPair(
                            database: database,
                            predecessorID: candidate.row["id"],
                            resolution: .cancel,
                            now: now
                        )
                    }
                }
            }
            return (
                BackgroundJobRecoverySummary(
                    requeuedExpiredCount: requeuedExpiredCount,
                    cancelledDuplicateCount: cancelledDuplicateCount,
                    cancelledExpiredCount: expiredCancellationJobIDs.count
                ),
                acknowledgedPauseCount
            )
        }
        if recovery.acknowledgedPauseCount > 0
            || recovery.summary.requeuedExpiredCount > 0
            || recovery.summary.cancelledDuplicateCount > 0
            || recovery.summary.cancelledExpiredCount > 0 {
            MailStoreChangeSignal.post(scope: .operations)
        }
        return recovery.summary
    }

    public func claimNextJob(
        now: Date = Date(),
        leaseDuration: TimeInterval = 120,
        allowedKinds: Set<PlainpostOperationKind>?,
        onlyJobID: String? = nil
    ) throws -> PlainpostDurableJob? {
        if let allowedKinds, allowedKinds.isEmpty {
            return nil
        }
        let kindValues = allowedKinds?.map(\.rawValue).sorted() ?? []
        let kindClause = kindValues.isEmpty
            ? ""
            : "AND kind IN (\(Array(repeating: "?", count: kindValues.count).joined(separator: ", ")))"
        var selectArguments: StatementArguments = [now.timeIntervalSince1970, now.timeIntervalSince1970]
        _ = selectArguments.append(contentsOf: StatementArguments(kindValues))
        // A caller waiting on its own job claims only that one, never an older job of the same kind.
        let onlyJobClause = onlyJobID == nil ? "" : "AND id = ?"
        if let onlyJobID {
            _ = selectArguments.append(contentsOf: StatementArguments([onlyJobID]))
        }
        let claimResult: (job: PlainpostDurableJob?, acknowledgedPauseCount: Int, cancelledExpiredCount: Int) =
            try databasePool.write { database in
            let expiredCancellationJobIDs = try String.fetchAll(
                database,
                sql: """
                    SELECT id FROM durable_jobs
                    WHERE state = 'running' AND cancellation_requested = 1
                      AND COALESCE(lease_expires_at, 0) < ?
                      AND kind != 'approved-delivery'
                    ORDER BY id
                    """,
                arguments: [now.timeIntervalSince1970]
            )
            // An expired approved delivery may already have crossed the SMTP
            // boundary, so a cancellation cannot make it `cancelled`; it is
            // marked uncertain below.
            try database.execute(
                sql: """
                    UPDATE durable_jobs
                    SET state = 'cancelled', lease_token = NULL, lease_expires_at = NULL, updated_at = ?
                    WHERE state = 'running' AND cancellation_requested = 1
                      AND COALESCE(lease_expires_at, 0) < ?
                      AND kind != 'approved-delivery'
                """,
                arguments: [now.timeIntervalSince1970, now.timeIntervalSince1970]
            )
            for jobID in expiredCancellationJobIDs {
                try self.recordSmartInboxReclassificationCompletion(
                    database: database,
                    jobID: jobID,
                    status: "cancelled",
                    errorClass: "cancelled"
                )
                try self.resolveSmartInboxFollowUpPair(
                    database: database,
                    predecessorID: jobID,
                    resolution: .cancel,
                    now: now
                )
            }
            #if DEBUG
            if self.coreMailWriter == nil, self.seedsCoreTables { try database.execute(
                sql: """
                    UPDATE account_sync_readiness
                    SET state = 'failed', updated_at = ?
                    WHERE state != 'failed' AND sync_job_id IN (
                        SELECT id FROM durable_jobs
                        WHERE state = 'cancelled' AND cancellation_requested = 1
                        )
                """,
                arguments: [now.timeIntervalSince1970]
            ) }
            #endif
            try database.execute(
                sql: """
                    UPDATE durable_jobs
                    SET state = 'paused',
                        pause_requested = 0,
                        pause_attempt_credit = 1,
                        pause_reason = CASE WHEN pause_reason IN ('smart-inbox-disabled', 'low-power') THEN pause_reason ELSE 'user-requested' END,
                        lease_token = NULL,
                        lease_expires_at = NULL,
                        updated_at = ?
                    WHERE state = 'running'
                      AND cancellation_requested = 0
                      AND pause_requested = 1
                      AND COALESCE(lease_expires_at, 0) < ?
                    """,
                arguments: [now.timeIntervalSince1970, now.timeIntervalSince1970]
            )
            let acknowledgedPauseCount = database.changesCount
            // A requeued delivery could never be claimed again (one attempt,
            // already spent) and would sit `queued` with no review prompt.
            try self.markExpiredApprovedDeliveriesUncertain(database: database, now: now)
            // Keep one attempt available, as background recovery does, so an
            // expired one-shot job such as a deny is not requeued dead.
            try database.execute(
                sql: """
                    UPDATE durable_jobs
                    SET state = 'queued',
                        attempt = MIN(attempt, MAX(max_attempts - 1, 0)),
                        lease_token = NULL,
                        lease_expires_at = NULL,
                        updated_at = ?
                    WHERE state = 'running'
                      AND cancellation_requested = 0
                      AND pause_requested = 0
                      AND COALESCE(lease_expires_at, 0) < ?
                    """,
                arguments: [now.timeIntervalSince1970, now.timeIntervalSince1970]
            )
            let rows = try Row.fetchAll(
                database,
                sql: """
                    SELECT * FROM durable_jobs
                    WHERE cancellation_requested = 0
                      AND (state = 'paused' OR attempt < max_attempts)
                      AND available_at <= ?
                      AND (state IN ('queued', 'paused') OR (state = 'running' AND lease_expires_at < ?))
                      AND NOT (state = 'paused' AND pause_reason IN (
                          'credentials-unavailable',
                          'user-requested',
                          'low-power',
                          'smart-inbox-follow-up'
                      ))
                    \(kindClause)
                    \(onlyJobClause)
                    ORDER BY priority DESC, available_at, created_at
                    """,
                arguments: selectArguments
            )
            guard let row = try rows.first(where: { candidate in
                try isClaimableCandidate(
                    candidate,
                    database: database,
                    now: now,
                    explicitAllowedKindValues: allowedKinds == nil ? nil : kindValues
                )
            }) else {
                return (nil, acknowledgedPauseCount, expiredCancellationJobIDs.count)
            }

            let id: String = row["id"]
            let previousState: String = row["state"]
            let leaseToken = UUID().uuidString.lowercased()
            let expiry = now.addingTimeInterval(max(10, leaseDuration))
            try database.execute(
                sql: """
                    UPDATE durable_jobs
                    SET state = 'running',
                        attempt = CASE WHEN ? = 'paused' THEN attempt ELSE attempt + 1 END,
                        lease_token = ?, lease_expires_at = ?, pause_reason = NULL, pause_attempt_credit = 0, updated_at = ?
                    WHERE id = ?
                    """,
                arguments: [previousState, leaseToken, expiry.timeIntervalSince1970, now.timeIntervalSince1970, id]
            )
            guard let claimed = try Row.fetchOne(database, sql: "SELECT * FROM durable_jobs WHERE id = ?", arguments: [id]) else {
                return (nil, acknowledgedPauseCount, expiredCancellationJobIDs.count)
            }
            return (try decodeJob(claimed), acknowledgedPauseCount, expiredCancellationJobIDs.count)
        }
        if claimResult.job != nil
            || claimResult.acknowledgedPauseCount > 0
            || claimResult.cancelledExpiredCount > 0 {
            MailStoreChangeSignal.post(scope: .operations)
        }
        return claimResult.job
    }

    private func isClaimableCandidate(
        _ row: Row,
        database: Database,
        now: Date,
        explicitAllowedKindValues: [String]?
    ) throws -> Bool {
        let kind = PlainpostOperationKind(rawValue: row["kind"] as String)
        if kind == .aiOperation,
           let input = try? JSONDecoder().decode(
               PlainpostAIOperationInput.self,
               from: Data((row["payload_json"] as String).utf8)
           ), input.operation == .recategorizeInbox {
            guard try Self.smartInboxEnabled(in: database) else { return false }
            do {
                try Self.requireSmartInboxDirectSource(input: input, database: database)
            } catch {
                return false
            }
        }
        let aiKindValues = [PlainpostOperationKind.aiOperation.rawValue]
        let serializedKindValues: [String]
        if kind == .aiOperation {
            serializedKindValues = aiKindValues
        } else if let explicitAllowedKindValues {
            serializedKindValues = explicitAllowedKindValues.filter { !aiKindValues.contains($0) }
        } else {
            return true
        }
        guard !serializedKindValues.isEmpty else { return true }
        let placeholders = Array(repeating: "?", count: serializedKindValues.count).joined(separator: ", ")
        var arguments: StatementArguments = [now.timeIntervalSince1970]
        _ = arguments.append(contentsOf: StatementArguments(serializedKindValues))
        let runningRows = try Row.fetchAll(
            database,
            sql: """
                SELECT kind, payload_json FROM durable_jobs
                WHERE state = 'running' AND lease_expires_at >= ?
                  AND kind IN (\(placeholders))
                """,
            arguments: arguments
        )
        return runningRows.isEmpty
    }

    public func nextPendingJob(
        higherPriorityThan priority: Int,
        now: Date = Date(),
        allowedKinds: Set<PlainpostOperationKind>? = nil
    ) throws -> PlainpostDurableJob? {
        try databasePool.read { database in
            try nextPendingJob(
                database: database,
                higherPriorityThan: priority,
                now: now,
                allowedKinds: allowedKinds
            )
        }
    }

    public func acknowledgeSmartInboxBoundary(
        jobID: String,
        leaseToken: String,
        priority: Int,
        allowedKinds: Set<PlainpostOperationKind>,
        now: Date = Date()
    ) throws -> PlainpostSmartInboxBoundaryOutcome {
        let outcome: PlainpostSmartInboxBoundaryOutcome = try databasePool.write { database in
            guard let row = try Row.fetchOne(
                database,
                sql: "SELECT * FROM durable_jobs WHERE id = ?",
                arguments: [jobID]
            ) else { return .leaseLost }
            let job = try decodeJob(row)
            if job.cancellationRequested {
                try database.execute(
                    sql: """
                        UPDATE durable_jobs
                        SET state = 'cancelled', lease_token = NULL, lease_expires_at = NULL, updated_at = ?
                        WHERE id = ? AND lease_token = ? AND state = 'running' AND cancellation_requested = 1
                    """,
                    arguments: [now.timeIntervalSince1970, jobID, leaseToken]
                )
                guard database.changesCount == 1 else { return .leaseLost }
                try self.recordSmartInboxReclassificationCompletion(
                    database: database,
                    jobID: jobID,
                    status: "cancelled",
                    errorClass: "cancelled"
                )
                try self.resolveSmartInboxFollowUpPair(
                    database: database,
                    predecessorID: jobID,
                    resolution: .cancel,
                    now: now
                )
                return .yielded
            }
            if try job.pauseRequested || !Self.smartInboxEnabled(in: database) {
                let pauseReason: String
                if job.pauseRequested,
                   job.pauseReason == PlainpostJobPauseRequestReason.lowPower.rawValue {
                    pauseReason = PlainpostJobPauseRequestReason.lowPower.rawValue
                } else if job.pauseRequested, job.pauseReason != "smart-inbox-disabled" {
                    pauseReason = PlainpostJobPauseRequestReason.userRequested.rawValue
                } else {
                    pauseReason = "smart-inbox-disabled"
                }
                let summary = try smartInboxWorkSummary(database: database, jobID: jobID)
                try database.execute(
                    sql: """
                        UPDATE durable_jobs
                        SET state = 'paused', pause_requested = 0, pause_attempt_credit = 1,
                            pause_reason = ?, progress_current = ?, progress_total = ?,
                            progress_phase = 'paused', progress_label = ?, lease_token = NULL,
                            lease_expires_at = NULL, updated_at = ?
                        WHERE id = ? AND state = 'running' AND lease_token = ?
                          AND cancellation_requested = 0
                        """,
                    arguments: [pauseReason, summary.processed, summary.total, "Smart Inbox", now.timeIntervalSince1970, jobID, leaseToken]
                )
                return database.changesCount == 1 ? .yielded : .leaseLost
            }
            guard job.state == .running, job.leaseToken == leaseToken else { return .leaseLost }
            let reason: String?
            if let pending = try nextPendingJob(
                database: database,
                higherPriorityThan: priority,
                now: now,
                allowedKinds: allowedKinds
            ) {
                let input = try? JSONDecoder().decode(
                    PlainpostAIOperationInput.self,
                    from: Data(pending.payloadJSON.utf8)
                )
                reason = input?.operation.schedulerPauseReason ?? "interactive-ai"
            } else {
                reason = nil
            }
            guard let reason else { return .continueRunning }
            let summary = try smartInboxWorkSummary(database: database, jobID: jobID)
            try database.execute(
                sql: """
                    UPDATE durable_jobs
                    SET state = 'paused', pause_reason = ?, progress_current = ?, progress_total = ?,
                        progress_phase = 'paused', progress_label = ?, lease_token = NULL,
                        lease_expires_at = NULL, updated_at = ?
                    WHERE id = ? AND lease_token = ? AND state = 'running'
                      AND cancellation_requested = 0 AND pause_requested = 0
                    """,
                arguments: [reason, summary.processed, summary.total, "Smart Inbox", now.timeIntervalSince1970, jobID, leaseToken]
            )
            return database.changesCount == 1 ? .yielded : .leaseLost
        }
        if outcome == .yielded { MailStoreChangeSignal.post(scope: .operations) }
        return outcome
    }

    private func nextPendingJob(
        database: Database,
        higherPriorityThan priority: Int,
        now: Date,
        allowedKinds: Set<PlainpostOperationKind>?
    ) throws -> PlainpostDurableJob? {
        if let allowedKinds, allowedKinds.isEmpty { return nil }
        let kindValues = allowedKinds?.map(\.rawValue).sorted() ?? []
        let kindClause = kindValues.isEmpty
            ? ""
            : "AND kind IN (\(Array(repeating: "?", count: kindValues.count).joined(separator: ", ")))"
        var arguments: StatementArguments = [priority, now.timeIntervalSince1970]
        _ = arguments.append(contentsOf: StatementArguments(kindValues))
        guard let row = try Row.fetchOne(
            database,
            sql: """
                    SELECT * FROM durable_jobs
                    WHERE cancellation_requested = 0
                      AND priority > ?
                      AND available_at <= ?
                      AND state IN ('queued', 'paused')
                      AND NOT (state = 'paused' AND pause_reason IN (
                          'credentials-unavailable',
                          'user-requested',
                          'low-power'
                      ))
                      \(kindClause)
                    ORDER BY priority DESC, available_at, created_at, id
                    LIMIT 1
            """,
            arguments: arguments
        ) else { return nil }
        return try decodeJob(row)
    }

    public func pauseJob(
        id: String,
        leaseToken: String,
        reason: String,
        progress: PlainpostOperationProgress
    ) throws {
        try pauseJob(
            id: id,
            leaseToken: leaseToken,
            reason: reason,
            progress: progress,
            restoreAttempt: false
        )
    }

    public func pauseJob(
        id: String,
        leaseToken: String,
        reason: String,
        progress: PlainpostOperationProgress,
        restoreAttempt: Bool
    ) throws {
        try updateLeasedJob(
            id: id,
            leaseToken: leaseToken,
            sql: """
                UPDATE durable_jobs
                SET state = 'paused', attempt = CASE WHEN ? THEN MAX(0, attempt - 1) ELSE attempt END,
                    pause_reason = ?, progress_current = ?, progress_total = ?,
                    progress_phase = 'paused', progress_label = ?, lease_token = NULL,
                    lease_expires_at = NULL, updated_at = ?
                WHERE id = ? AND lease_token = ? AND state = 'running' AND cancellation_requested = 0
            """,
            values: [
                restoreAttempt ? "1" : "0", reason, String(progress.current), progress.total.map(String.init), progress.label,
                Date().timeIntervalSince1970, id, leaseToken
            ]
        )
        MailStoreChangeSignal.post(scope: .operations)
    }

    @discardableResult
    public func releaseJobLeaseForRetry(
        id: String,
        leaseToken: String,
        now: Date = Date()
    ) throws -> Bool {
        let released = try databasePool.write { database in
            try database.execute(
                sql: """
                    UPDATE durable_jobs
                    SET state = 'queued', attempt = MAX(0, attempt - 1),
                        available_at = ?, pause_reason = NULL,
                        lease_token = NULL, lease_expires_at = NULL, updated_at = ?
                    WHERE id = ? AND lease_token = ? AND state = 'running'
                      AND cancellation_requested = 0
                    """,
                arguments: [now.timeIntervalSince1970, now.timeIntervalSince1970, id, leaseToken]
            )
            return database.changesCount == 1
        }
        if released {
            MailStoreChangeSignal.post(scope: .operations)
        }
        return released
    }

    /// Pauses a queued job at once, or asks a running one to pause at its next
    /// boundary. A Low Power pause never replaces a pause already requested.
    public func requestJobPause(
        id: String,
        accountID: AccountID? = nil,
        sourceGeneration: Int64? = nil,
        reason: PlainpostJobPauseRequestReason = .userRequested
    ) throws {
        let now = Date()
        try databasePool.write { database in
            let job = try self.userPausableSmartInboxJob(
                database: database, id: id,
                selectedAccountID: accountID, selectedSourceGeneration: sourceGeneration
            )
            switch job.state {
            case .running where reason == .lowPower && job.pauseRequested:
                return
            case .queued, .running:
                guard !job.cancellationRequested else {
                    throw PlainpostError.validationFailed("Cancelled local operations cannot be paused.")
                }
                try database.execute(
                    sql: """
                        UPDATE durable_jobs
                        SET state = CASE WHEN state = 'queued' THEN 'paused' ELSE state END,
                            pause_reason = ?,
                            pause_requested = CASE WHEN state = 'running' THEN 1 ELSE 0 END,
                            lease_token = CASE WHEN state = 'queued' THEN NULL ELSE lease_token END,
                            lease_expires_at = CASE WHEN state = 'queued' THEN NULL ELSE lease_expires_at END,
                            updated_at = ?
                        WHERE id = ?
                        """,
                    arguments: [reason.rawValue, now.timeIntervalSince1970, id]
                )
                guard database.changesCount == 1 else {
                    throw PlainpostError.validationFailed("Local operation pause request could not be recorded.")
                }
            case .paused where reason == .lowPower && job.pauseReason == PlainpostJobPauseRequestReason.lowPower.rawValue:
                return
            case .paused where reason == .lowPower && !job.cancellationRequested &&
                ["mail-sync", "mail-sync-failed", "interactive-ai"].contains(job.pauseReason ?? ""):
                // A system pause would be lifted (or claimed through) during Low Power
                // Mode. Take it over; lifting the Low Power pause later re-queues the job
                // and returns the attempt the system resume would have.
                try database.execute(
                    sql: """
                        UPDATE durable_jobs
                        SET pause_reason = 'low-power', pause_attempt_credit = 1, updated_at = ?
                        WHERE id = ? AND state = 'paused'
                        """,
                    arguments: [now.timeIntervalSince1970, id]
                )
            case .paused where reason == .userRequested && !job.cancellationRequested &&
                (job.pauseReason == "user-requested" || job.pauseReason == "smart-inbox-disabled"
                    || job.pauseReason == PlainpostJobPauseRequestReason.lowPower.rawValue):
                try database.execute(sql: "UPDATE durable_jobs SET pause_reason = 'user-requested', updated_at = ? WHERE id = ?",
                                     arguments: [now.timeIntervalSince1970, id])
            default:
                throw PlainpostError.validationFailed("Local operation cannot be paused in its current state.")
            }
        }
        MailStoreChangeSignal.post(scope: .operations)
    }

    /// Lifts every Low Power pause: a paused job is queued again, and a running
    /// job that has not reached its pause yet keeps running. A user's own pause
    /// is never lifted. Returns how many jobs changed.
    @discardableResult
    public func resumeLowPowerPausedJobs(now: Date = Date()) throws -> Int {
        let changed = try databasePool.write { database -> Int in
            try database.execute(
                sql: """
                    UPDATE durable_jobs
                    SET state = 'queued',
                        attempt = MAX(0, attempt - pause_attempt_credit),
                        pause_attempt_credit = 0,
                        pause_requested = 0,
                        pause_reason = NULL,
                        available_at = ?,
                        updated_at = ?
                    WHERE state = 'paused'
                      AND pause_reason = 'low-power'
                      AND cancellation_requested = 0
                    """,
                arguments: [now.timeIntervalSince1970, now.timeIntervalSince1970]
            )
            var changed = database.changesCount
            try database.execute(
                sql: """
                    UPDATE durable_jobs
                    SET pause_requested = 0, pause_reason = NULL, updated_at = ?
                    WHERE state = 'running'
                      AND pause_requested = 1
                      AND pause_reason = 'low-power'
                      AND cancellation_requested = 0
                    """,
                arguments: [now.timeIntervalSince1970]
            )
            changed += database.changesCount
            return changed
        }
        if changed > 0 { MailStoreChangeSignal.post(scope: .operations) }
        return changed
    }

    public func acknowledgeJobPause(
        id: String,
        leaseToken: String,
        progress: PlainpostOperationProgress
    ) throws {
        let now = Date()
        try databasePool.write { database in
            _ = try self.userPausableSmartInboxJob(database: database, id: id)
            try database.execute(
                sql: """
                    UPDATE durable_jobs
                    SET state = 'paused',
                        pause_requested = 0,
                        pause_attempt_credit = 1,
                        pause_reason = CASE WHEN pause_reason IN ('smart-inbox-disabled', 'low-power') THEN pause_reason ELSE 'user-requested' END,
                        progress_current = ?,
                        progress_total = ?,
                        progress_phase = 'paused',
                        progress_label = ?,
                        lease_token = NULL,
                        lease_expires_at = NULL,
                        updated_at = ?
                    WHERE id = ?
                      AND state = 'running'
                      AND lease_token = ?
                      AND pause_requested = 1
                      AND cancellation_requested = 0
                    """,
                arguments: [
                    progress.current,
                    progress.total,
                    progress.label,
                    now.timeIntervalSince1970,
                    id,
                    leaseToken,
                ]
            )
            guard database.changesCount == 1 else {
                throw PlainpostError.validationFailed("Local operation pause request is no longer valid.")
            }
        }
        MailStoreChangeSignal.post(scope: .operations)
    }

    public func resumeUserPausedJob(
        id: String,
        accountID: AccountID? = nil,
        sourceGeneration: Int64? = nil,
        now: Date
    ) throws {
        try databasePool.write { database in
            try Self.requireSmartInboxEnabled(in: database)
            let job = try self.userPausableSmartInboxJob(
                database: database, id: id,
                selectedAccountID: accountID, selectedSourceGeneration: sourceGeneration
            )
            switch job.state {
            // The caller checks Low Power Mode is off before resuming a job still
            // paused for it.
            case .paused where (job.pauseReason == "user-requested" || job.pauseReason == "low-power")
                && !job.cancellationRequested:
                try database.execute(
                    sql: """
                        UPDATE durable_jobs
                        SET state = 'queued',
                            attempt = MAX(0, attempt - pause_attempt_credit),
                            pause_attempt_credit = 0,
                            pause_requested = 0,
                            pause_reason = NULL,
                            available_at = ?,
                            updated_at = ?
                        WHERE id = ?
                          AND state = 'paused'
                          AND pause_reason IN ('user-requested', 'low-power')
                          AND cancellation_requested = 0
                        """,
                    arguments: [now.timeIntervalSince1970, now.timeIntervalSince1970, id]
                )
                guard database.changesCount == 1 else {
                    throw PlainpostError.validationFailed("Local operation pause could not be resumed.")
                }
            case .queued where !job.cancellationRequested,
                 .running where !job.cancellationRequested:
                break
            default:
                throw PlainpostError.validationFailed("Local operation is not paused by the user.")
            }
        }
        MailStoreChangeSignal.post(scope: .operations)
    }

    public func acknowledgeJobCancellation(id: String, leaseToken: String) throws {
        let now = Date()
        try updateLeasedJob(
            id: id,
            leaseToken: leaseToken,
            sql: """
                UPDATE durable_jobs
                SET state = 'cancelled', lease_token = NULL, lease_expires_at = NULL, updated_at = ?
                WHERE id = ? AND lease_token = ? AND state = 'running' AND cancellation_requested = 1
                """,
            values: [now.timeIntervalSince1970, id, leaseToken],
            afterUpdate: { database in
                try self.reconcileApprovedDeliveryTerminalOutcome(
                    database: database,
                    jobID: id,
                    terminalStatus: .cancelled,
                    updatedAt: now
                )
                try self.recordSmartInboxReclassificationCompletion(
                    database: database,
                    jobID: id,
                    status: "cancelled",
                    errorClass: "cancelled"
                )
                try self.resolveSmartInboxFollowUpPair(
                    database: database,
                    predecessorID: id,
                    resolution: .cancel,
                    now: now
                )
            }
        )
        MailStoreChangeSignal.post(scope: .operations)
    }

    public func prepareSmartInboxWork(
        jobID: String,
        leaseToken: String,
        seeds: [PlainpostSmartInboxWorkSeed],
        catalogSnapshot: MailLabelCatalogSnapshot? = nil
    ) throws {
        try databasePool.write { database in
            try validateRunningLease(database: database, jobID: jobID, leaseToken: leaseToken)
            let storedCatalogFingerprint = try String.fetchOne(
                database,
                sql: """
                    SELECT catalog_fingerprint
                    FROM smart_inbox_label_catalog_snapshots
                    WHERE job_id = ?
                    """,
                arguments: [jobID]
            )
            if storedCatalogFingerprint == nil, let catalogSnapshot {
                let labelsJSON = String(
                    decoding: try JSONEncoder().encode(
                        catalogSnapshot.labels.sorted { $0.id < $1.id }
                    ),
                    as: UTF8.self
                )
                try database.execute(
                    sql: """
                        INSERT INTO smart_inbox_label_catalog_snapshots (
                            job_id, catalog_fingerprint, labels_json, created_at
                        ) VALUES (?, ?, ?, ?)
                        """,
                    arguments: [
                        jobID,
                        catalogSnapshot.fingerprint,
                        labelsJSON,
                        catalogSnapshot.createdAt.timeIntervalSince1970,
                    ]
                )
            }
            let catalogFingerprint = storedCatalogFingerprint
                ?? catalogSnapshot?.fingerprint
                ?? ""
            let existingCount = try Int.fetchOne(
                database,
                sql: "SELECT COUNT(*) FROM smart_inbox_work_items WHERE job_id = ?",
                arguments: [jobID]
            ) ?? 0
            let jobRow = try Row.fetchOne(
                database,
                sql: "SELECT attempt FROM durable_jobs WHERE id = ?",
                arguments: [jobID]
            )
            let isPrepared = try Bool.fetchOne(
                database,
                sql: "SELECT EXISTS(SELECT 1 FROM smart_inbox_work_preparations WHERE job_id = ?)",
                arguments: [jobID]
            ) ?? false
            if existingCount > 0 || isPrepared {
                let attempt: Int = jobRow?["attempt"] ?? 0
                if attempt > 1 {
                    try database.execute(
                        sql: """
                            UPDATE smart_inbox_work_items
                            SET state = 'pending', error_message = NULL, retry_reset_attempt = ?, updated_at = ?
                            WHERE job_id = ? AND state = 'failed' AND retry_reset_attempt < ?
                            """,
                        arguments: [attempt, Date().timeIntervalSince1970, jobID, attempt]
                    )
                }
                let summary = try smartInboxWorkSummary(database: database, jobID: jobID)
                try database.execute(
                    sql: """
                        UPDATE durable_jobs
                        SET progress_current = ?, progress_total = ?, progress_phase = 'classifying',
                            progress_label = 'Smart Inbox', updated_at = ?
                        WHERE id = ? AND lease_token = ? AND state = 'running'
                        """,
                    arguments: [
                        summary.processed, summary.total, Date().timeIntervalSince1970, jobID, leaseToken,
                    ]
                )
                return
            }
            let now = Date().timeIntervalSince1970
            try database.execute(
                sql: "INSERT INTO smart_inbox_work_preparations (job_id, prepared_at) VALUES (?, ?)",
                arguments: [jobID, now]
            )
            for seed in seeds {
                let ownership = try Self.messageRelationOwnership(
                    messageID: seed.messageID,
                    explicitAccountID: nil,
                    database: database
                )
                try database.execute(
                    sql: """
                        INSERT INTO smart_inbox_work_items (
                            job_id, ordinal, message_id, source_fingerprint, state,
                            catalog_fingerprint, updated_at, owner_account_id,
                            ownership_kind
                        ) VALUES (?, ?, ?, ?, 'pending', ?, ?, ?, ?)
                        """,
                    arguments: [
                        jobID, seed.ordinal, seed.messageID, seed.sourceFingerprint,
                        catalogFingerprint, now, ownership.owner, ownership.kind.rawValue,
                    ]
                )
            }
            try database.execute(
                sql: """
                    UPDATE durable_jobs
                    SET progress_current = 0, progress_total = ?, progress_phase = 'classifying',
                        progress_label = 'Smart Inbox', updated_at = ?
                    WHERE id = ? AND lease_token = ? AND state = 'running'
                    """,
                arguments: [seeds.count, now, jobID, leaseToken]
            )
        }
    }

    public func nextSmartInboxWorkItem(
        jobID: String,
        leaseToken: String
    ) throws -> PlainpostSmartInboxWorkItem? {
        try nextSmartInboxWorkItems(jobID: jobID, leaseToken: leaseToken, limit: 1).first
    }

    public func nextSmartInboxWorkItems(
        jobID: String,
        leaseToken: String,
        limit: Int
    ) throws -> [PlainpostSmartInboxWorkItem] {
        guard limit > 0 else {
            throw PlainpostError.validationFailed("Smart Inbox work item limit must be positive.")
        }
        return try databasePool.read { database in
            try validateRunningLease(database: database, jobID: jobID, leaseToken: leaseToken)
            let rows = try Row.fetchAll(
                database,
                sql: """
                    SELECT job_id, ordinal, message_id, source_fingerprint, state,
                        category, priority, requires_action, confidence, label_matches_json,
                        catalog_fingerprint, error_message
                    FROM smart_inbox_work_items
                    WHERE job_id = ? AND state = 'pending'
                    ORDER BY ordinal ASC
                    LIMIT ?
                    """,
                arguments: [jobID, limit]
            )
            return try rows.map(decodeSmartInboxWorkItem)
        }
    }

    @discardableResult
    public func recordSmartInboxWorkItem(
        jobID: String,
        leaseToken: String,
        ordinal: Int,
        state requestedState: PlainpostSmartInboxWorkState,
        classifierDiscriminator: String = SmartInboxClassifierContract.legacyDiscriminator,
        category: SmartCategory? = nil,
        diagnosticCodes: [String] = [],
        errorMessage: String? = nil
    ) throws -> PlainpostSmartInboxWorkSummary {
        try databasePool.write { database in
            try validateRunningLease(database: database, jobID: jobID, leaseToken: leaseToken)
            guard let workRow = try Row.fetchOne(
                database,
                sql: "SELECT message_id, source_fingerprint, catalog_fingerprint FROM smart_inbox_work_items WHERE job_id = ? AND ordinal = ? AND state = 'pending'",
                arguments: [jobID, ordinal]
            ) else {
                throw PlainpostError.validationFailed("Smart Inbox checkpoint is no longer pending.")
            }

            let expectedFingerprint: String = workRow["source_fingerprint"]
            let messageID: String = workRow["message_id"]
            let catalogFingerprint: String = workRow["catalog_fingerprint"]
            let classificationInput = try smartInboxClassificationInput(messageID: messageID)
            let isCurrent = classificationInput.map { input in
                return !input.message.isDeleted
                    && SmartInboxClassificationFingerprint.message(
                        input,
                        classifierDiscriminator: classifierDiscriminator
                    ) == expectedFingerprint
            } ?? false
            let state = isCurrent ? requestedState : .skipped
            let now = Date().timeIntervalSince1970
            try database.execute(
                sql: """
                    UPDATE smart_inbox_work_items
                    SET state = ?, category = ?, priority = NULL, requires_action = NULL,
                        confidence = NULL, error_message = ?, updated_at = ?
                    WHERE job_id = ? AND ordinal = ? AND state = 'pending'
                    """,
                arguments: [state.rawValue, state == .completed ? category?.rawValue : nil,
                            state == .failed ? errorMessage : nil, now, jobID, ordinal]
            )
            if state == .failed {
                let codes = diagnosticCodes.isEmpty
                    ? ["validation.invalid_response"]
                    : Array(Set(diagnosticCodes)).sorted()
                let codesJSON = String(
                    decoding: try JSONEncoder().encode(codes),
                    as: UTF8.self
                )
                try database.execute(
                    sql: """
                        INSERT INTO smart_inbox_failure_suppressions (
                            message_id, source_fingerprint, catalog_fingerprint,
                            classifier_discriminator, diagnostic_codes_json, failed_at
                        ) VALUES (?, ?, ?, ?, ?, ?)
                        ON CONFLICT(message_id) DO UPDATE SET
                            source_fingerprint = excluded.source_fingerprint,
                            catalog_fingerprint = excluded.catalog_fingerprint,
                            classifier_discriminator = excluded.classifier_discriminator,
                            diagnostic_codes_json = excluded.diagnostic_codes_json,
                            failed_at = excluded.failed_at
                        """,
                    arguments: [
                        messageID, expectedFingerprint, catalogFingerprint,
                        classifierDiscriminator, codesJSON, now,
                    ]
                )
            }
            let summary = try smartInboxWorkSummary(database: database, jobID: jobID)
            try database.execute(
                sql: """
                    UPDATE durable_jobs
                    SET progress_current = ?, progress_total = ?, progress_phase = 'classifying',
                        progress_label = 'Smart Inbox', updated_at = ?
                    WHERE id = ? AND lease_token = ? AND state = 'running'
                    """,
                arguments: [summary.processed, summary.total, now, jobID, leaseToken]
            )
            return summary
        }
    }

    @discardableResult
    public func recordSmartInboxClassification(
        jobID: String,
        leaseToken: String,
        ordinal: Int,
        classification: SmartInboxClassification,
        providerID: String,
        modelID: String,
        classifierDiscriminator: String? = nil,
        actor: Actor
    ) throws -> PlainpostSmartInboxWorkSummary {
        try recordSmartInboxClassification(
            jobID: jobID,
            leaseToken: leaseToken,
            ordinal: ordinal,
            expectedMessageID: classification.messageID,
            category: classification.category,
            priority: classification.priority,
            requiresAction: classification.requiresAction,
            confidence: classification.confidence,
            labelMatches: classification.labelMatches,
            providerID: providerID,
            modelID: modelID,
            classifierDiscriminator: classifierDiscriminator
                ?? SmartInboxClassifierContract.discriminator(providerID: providerID, modelID: modelID),
            writesEnrichedProjection: true,
            actor: actor
        )
    }

    @discardableResult
    public func recordSmartInboxClassification(
        jobID: String,
        leaseToken: String,
        ordinal: Int,
        category: SmartCategory,
        providerID: String,
        modelID: String?,
        actor: Actor
    ) throws -> PlainpostSmartInboxWorkSummary {
        try recordSmartInboxClassification(
            jobID: jobID,
            leaseToken: leaseToken,
            ordinal: ordinal,
            expectedMessageID: nil,
            category: category,
            priority: nil,
            requiresAction: nil,
            confidence: nil,
            labelMatches: [],
            providerID: providerID,
            modelID: modelID,
            classifierDiscriminator: SmartInboxClassifierContract.legacyDiscriminator,
            writesEnrichedProjection: false,
            actor: actor
        )
    }

    private func recordSmartInboxClassification(
        jobID: String,
        leaseToken: String,
        ordinal: Int,
        expectedMessageID: MessageID?,
        category: SmartCategory,
        priority: SmartPriority?,
        requiresAction: Bool?,
        confidence: Double?,
        labelMatches: [SmartInboxLabelMatch],
        providerID: String,
        modelID: String?,
        classifierDiscriminator: String,
        writesEnrichedProjection: Bool,
        actor: Actor
    ) throws -> PlainpostSmartInboxWorkSummary {
        guard actor.permissions.recategorize else {
            throw PlainpostError.permissionDenied("Actor is not allowed to recategorize messages.")
        }
        return try databasePool.write { database in
            try validateRunningLease(database: database, jobID: jobID, leaseToken: leaseToken)
            guard let workRow = try Row.fetchOne(
                database,
                sql: "SELECT message_id, source_fingerprint FROM smart_inbox_work_items WHERE job_id = ? AND ordinal = ? AND state = 'pending'",
                arguments: [jobID, ordinal]
            ) else {
                throw PlainpostError.validationFailed("Smart Inbox checkpoint is no longer pending.")
            }

            let expectedFingerprint: String = workRow["source_fingerprint"]
            let messageID: String = workRow["message_id"]
            if let expectedMessageID {
                guard expectedMessageID.rawValue == messageID else {
                    throw PlainpostError.validationFailed("Smart Inbox classification message does not match its checkpoint.")
                }
            }
            let classificationInput = try smartInboxClassificationInput(messageID: messageID)
            let isCurrent = classificationInput.map { input in
                return !input.message.isDeleted
                    && SmartInboxClassificationFingerprint.message(
                        input,
                        classifierDiscriminator: classifierDiscriminator
                    ) == expectedFingerprint
            } ?? false
            let now = Date().timeIntervalSince1970
            if isCurrent {
                let labelMatchesJSON = try encodeSmartInboxLabelMatches(labelMatches)
                try database.execute(
                    sql: """
                        UPDATE smart_inbox_work_items
                        SET state = 'completed', category = ?, priority = ?, requires_action = ?,
                            confidence = ?, label_matches_json = ?, classifier_discriminator = ?,
                            provider_id = ?, model_id = ?, writes_enriched_projection = ?,
                            error_message = NULL, updated_at = ?
                        WHERE job_id = ? AND ordinal = ? AND state = 'pending'
                        """,
                    arguments: [
                        category.rawValue, priority?.rawValue, requiresAction, confidence,
                        labelMatchesJSON, classifierDiscriminator, providerID, modelID,
                        writesEnrichedProjection, now, jobID, ordinal,
                    ]
                )
            } else {
                try database.execute(
                    sql: """
                        UPDATE smart_inbox_work_items
                        SET state = 'skipped', category = NULL, priority = NULL,
                            requires_action = NULL, confidence = NULL, label_matches_json = '[]',
                            error_message = NULL, updated_at = ?
                        WHERE job_id = ? AND ordinal = ? AND state = 'pending'
                        """,
                    arguments: [now, jobID, ordinal]
                )
            }
            let summary = try smartInboxWorkSummary(database: database, jobID: jobID)
            try database.execute(
                sql: """
                    UPDATE durable_jobs
                    SET progress_current = ?, progress_total = ?, progress_phase = 'classifying',
                        progress_label = 'Smart Inbox', updated_at = ?
                    WHERE id = ? AND lease_token = ? AND state = 'running'
                    """,
                arguments: [summary.processed, summary.total, now, jobID, leaseToken]
            )
            return summary
        }
    }

    public func smartInboxWorkSummary(jobID: String) throws -> PlainpostSmartInboxWorkSummary {
        try databasePool.read { database in
            try smartInboxWorkSummary(database: database, jobID: jobID)
        }
    }

    @discardableResult
    public func applySmartInboxWork(
        jobID: String,
        leaseToken: String,
        actor: Actor
    ) throws -> PlainpostSmartInboxWorkSummary {
        guard actor.permissions.recategorize else {
            throw PlainpostError.permissionDenied("Actor is not allowed to recategorize messages.")
        }
        let ordinals = try databasePool.read { database in
            try validateRunningLease(database: database, jobID: jobID, leaseToken: leaseToken)
            return try Int.fetchAll(
                database,
                sql: """
                    SELECT ordinal
                    FROM smart_inbox_work_items
                    WHERE job_id = ? AND state = 'completed'
                    ORDER BY ordinal
                    """,
                arguments: [jobID]
            )
        }
        var appliedCount = 0
        for ordinal in ordinals {
            let applied = try writeMovingLabelsToCore { database in
                try validateRunningLease(database: database, jobID: jobID, leaseToken: leaseToken)
                let auditOwnership = try Self.requiredJobOwnership(jobID: jobID, database: database)
                guard let work = try Row.fetchOne(
                    database,
                    sql: """
                        SELECT message_id, source_fingerprint, category, priority,
                            requires_action, confidence, label_matches_json,
                            catalog_fingerprint, classifier_discriminator, provider_id,
                            model_id, writes_enriched_projection
                        FROM smart_inbox_work_items
                        WHERE job_id = ? AND ordinal = ? AND state = 'completed'
                        """,
                    arguments: [jobID, ordinal]
                ) else {
                    return false
                }
                let messageID: String = work["message_id"]
                let classifierDiscriminator: String = work["classifier_discriminator"]
                let expectedFingerprint: String = work["source_fingerprint"]
                guard let input = try smartInboxClassificationInput(messageID: messageID), !input.message.isDeleted,
                   SmartInboxClassificationFingerprint.message(
                       input,
                       classifierDiscriminator: classifierDiscriminator
                   ) == expectedFingerprint else {
                    try database.execute(
                        sql: """
                            UPDATE smart_inbox_work_items
                            SET state = 'skipped', category = NULL, priority = NULL,
                                requires_action = NULL, confidence = NULL,
                                label_matches_json = '[]', was_updated = NULL, updated_at = ?
                            WHERE job_id = ? AND ordinal = ? AND state = 'completed'
                            """,
                        arguments: [Date().timeIntervalSince1970, jobID, ordinal]
                    )
                    return false
                }
                guard let category = SmartCategory(rawValue: work["category"]) else {
                    throw PlainpostError.validationFailed(
                        "Smart Inbox checkpoint category is invalid."
                    )
                }
                let priority = (work["priority"] as String?).flatMap(SmartPriority.init(rawValue:))
                let requiresAction: Bool? = work["requires_action"]
                let confidence: Double? = work["confidence"]
                let requestedMatches = try decodeSmartInboxLabelMatches(
                    work["label_matches_json"]
                )
                let snapshotRow = try Row.fetchOne(
                    database,
                    sql: """
                        SELECT labels_json
                        FROM smart_inbox_label_catalog_snapshots
                        WHERE job_id = ?
                        """,
                    arguments: [jobID]
                )
                let snapshotLabels: [MailLabelDefinition]
                if let snapshotRow {
                    let labelsJSON: String = snapshotRow["labels_json"]
                    snapshotLabels = try JSONDecoder().decode(
                        [MailLabelDefinition].self,
                        from: Data(labelsJSON.utf8)
                    )
                } else {
                    snapshotLabels = []
                }
                let eligibleSnapshotIDs = Set(
                    snapshotLabels
                        .filter {
                            $0.isSmartInboxEnabled
                                && !$0.description.isEmpty
                                && $0.scope.includes(input.accountID)
                        }
                        .map(\.id)
                )
                // The labels' scopes, the message's exclusions and its Smart Inbox labels come from the core.
                let labelState = try coreReads().smartInboxLabelState(
                    labelIDs: Array(Set(requestedMatches.map(\.labelID).filter(eligibleSnapshotIDs.contains))).sorted(),
                    messageID: MessageID(messageID)
                )
                let exclusions = Set(labelState.excludedLabelIDs)
                let labelScopes = Dictionary(
                    labelState.labels.map { ($0.id, $0.scopeAccountID) }, uniquingKeysWith: { first, _ in first }
                )
                var acceptedMatches: [SmartInboxLabelMatch] = []
                for match in requestedMatches where eligibleSnapshotIDs.contains(match.labelID) {
                    guard !exclusions.contains(match.labelID),
                          let scopedAccountID = labelScopes[match.labelID] else {
                        continue
                    }
                    guard scopedAccountID == nil || scopedAccountID == input.accountID.rawValue else {
                        continue
                    }
                    acceptedMatches.append(match)
                }
                acceptedMatches.sort { $0.labelID < $1.labelID }
                let desiredSmartLabelIDs = Set(acceptedMatches.map(\.labelID))
                let previousSmartLabelIDs = Set(labelState.smartLabelIDs)
                let previousMessage = input.message
                let writesEnrichedProjection: Bool = work["writes_enriched_projection"]
                let now = Date().timeIntervalSince1970
                if let coreMailWriter, let batch = try coreBatch(database) {
                    // The moved tables' half goes to the core once this write committed (the core
                    // can't write while it is open); the work item, the cache and the audit below
                    // are the app DB's.
                    let classification = (
                        category: category.rawValue,
                        priority: writesEnrichedProjection ? (priority?.rawValue ?? SmartPriority.normal.rawValue) : nil,
                        requiresAction: writesEnrichedProjection ? (requiresAction ?? false) : nil,
                        confidence: writesEnrichedProjection ? confidence : nil)
                    let labelIDs = desiredSmartLabelIDs.sorted()
                    batch.afterCommit {
                        try coreMailWriter.setClassification(
                            messageID: MessageID(messageID), category: classification.category,
                            priority: classification.priority, requiresAction: classification.requiresAction,
                            confidence: classification.confidence)
                        try coreMailWriter.setAILabels(messageID: MessageID(messageID), labelIDs: labelIDs)
                    }
                } else {
                    #if DEBUG
                    try requireSwiftCoreTableWrites()
                    if writesEnrichedProjection {
                        try database.execute(
                            sql: """
                                UPDATE messages
                                SET smart_category = ?, smart_priority = ?,
                                    smart_requires_action = ?, smart_confidence = ?
                                WHERE id = ?
                                """,
                            arguments: [
                                category.rawValue,
                                priority?.rawValue ?? SmartPriority.normal.rawValue,
                                requiresAction ?? false,
                                confidence,
                                messageID,
                            ]
                        )
                    } else {
                        try database.execute(
                            sql: "UPDATE messages SET smart_category = ? WHERE id = ?",
                            arguments: [category.rawValue, messageID]
                        )
                    }
                    try database.execute(
                        sql: """
                            DELETE FROM message_label_assignments
                            WHERE message_id = ? AND source_kind = 'smartInbox' AND source_id = ''
                            """,
                        arguments: [messageID]
                    )
                    for labelID in desiredSmartLabelIDs.sorted() {
                        try database.execute(
                            sql: """
                                INSERT INTO message_label_assignments (
                                    message_id, label_id, source_kind, source_id, created_at
                                ) VALUES (?, ?, 'smartInbox', '', ?)
                                """,
                            arguments: [messageID, labelID, now]
                        )
                    }
                    try rebuildEffectiveLabelProjection(database: database, messageID: messageID)
                    #else
                    throw CoreWriteBoundaryError.noCoreWriter(function: #function)
                    #endif
                }
                let acceptedMatchesJSON = try encodeSmartInboxLabelMatches(acceptedMatches)
                let catalogFingerprint: String = work["catalog_fingerprint"]
                let providerID: String = work["provider_id"]
                let modelID: String? = work["model_id"]
                try database.execute(
                    sql: """
                        INSERT INTO smart_inbox_classification_cache (
                            message_id, source_fingerprint, category, priority, requires_action,
                            confidence, label_matches_json, catalog_fingerprint, provider_id,
                            model_id, classified_at, updated_at
                        ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
                        ON CONFLICT(message_id) DO UPDATE SET
                            source_fingerprint = excluded.source_fingerprint,
                            category = excluded.category,
                            priority = excluded.priority,
                            requires_action = excluded.requires_action,
                            confidence = excluded.confidence,
                            label_matches_json = excluded.label_matches_json,
                            catalog_fingerprint = excluded.catalog_fingerprint,
                            provider_id = excluded.provider_id,
                            model_id = excluded.model_id,
                            classified_at = excluded.classified_at,
                            updated_at = excluded.updated_at
                        """,
                    arguments: [
                        messageID,
                        expectedFingerprint,
                        category.rawValue,
                        priority?.rawValue ?? SmartPriority.normal.rawValue,
                        requiresAction ?? false,
                        confidence,
                        acceptedMatchesJSON,
                        catalogFingerprint,
                        providerID,
                        modelID,
                        now,
                        now,
                    ]
                )
                try database.execute(
                    sql: "DELETE FROM smart_inbox_failure_suppressions WHERE message_id = ?",
                    arguments: [messageID]
                )
                let triageChanged = previousMessage.smartCategory != category
                    || (
                        writesEnrichedProjection
                            && (
                                previousMessage.smartPriority != (priority ?? .normal)
                                    || previousMessage.smartRequiresAction != (requiresAction ?? false)
                                    || previousMessage.smartConfidence != confidence
                            )
                    )
                let wasUpdated = triageChanged || previousSmartLabelIDs != desiredSmartLabelIDs
                try database.execute(
                    sql: """
                        UPDATE smart_inbox_work_items
                        SET state = 'applied', label_matches_json = ?, was_updated = ?, updated_at = ?
                        WHERE job_id = ? AND ordinal = ? AND state = 'completed'
                        """,
                    arguments: [
                        acceptedMatchesJSON, wasUpdated, now, jobID, ordinal,
                    ]
                )
                let auditResult = SmartInboxReconciliationAuditResult(
                    category: category.rawValue,
                    addedLabelIDs: desiredSmartLabelIDs
                        .subtracting(previousSmartLabelIDs)
                        .sorted(),
                    modelID: modelID,
                    providerID: providerID,
                    removedLabelIDs: previousSmartLabelIDs
                        .subtracting(desiredSmartLabelIDs)
                        .sorted()
                )
                try insertAudit(
                    database: database,
                    actorID: actor.id,
                    action: "smart_inbox.reconcile",
                    targetType: "message",
                    targetID: messageID,
                    result: try canonicalAuditResult(auditResult),
                    ownership: auditOwnership
                )
                return true
            }
            if applied {
                appliedCount += 1
            }
        }
        if appliedCount > 0 {
            try? flushAuditOutbox()
            MailStoreChangeSignal.post(scope: .mailbox)
        }
        return try smartInboxWorkSummary(jobID: jobID)
    }

    public func updateJobProgress(id: String, leaseToken: String, progress: PlainpostOperationProgress) throws {
        try updateLeasedJob(
            id: id,
            leaseToken: leaseToken,
            sql: """
                UPDATE durable_jobs SET progress_current = ?, progress_total = ?, progress_phase = ?,
                    progress_label = ?, updated_at = ? WHERE id = ? AND lease_token = ? AND state = 'running'
                """,
            values: [
                String(progress.current), progress.total.map(String.init), progress.phase, progress.label,
                Date().timeIntervalSince1970, id, leaseToken
            ]
        )
        // Settings › Advanced shows a running job's progress from this signal (client-runtime B4c); a scope of its
        // own, so the approvals and the other `.operations` readers don't read again on every step.
        MailStoreChangeSignal.post(scope: .jobProgress)
    }

    public func updateSmartInboxPreemptionProgress(
        id: String,
        leaseToken: String,
        phase: String
    ) throws -> Bool {
        try databasePool.write { database in
            try database.execute(
                sql: """
                UPDATE durable_jobs SET progress_phase = ?, progress_label = 'Smart Inbox', updated_at = ?
                WHERE id = ? AND lease_token = ? AND state = 'running'
                  AND cancellation_requested = 0 AND pause_requested = 0
                """,
                arguments: [phase, Date().timeIntervalSince1970, id, leaseToken]
            )
            return database.changesCount == 1
        }
    }

    public func clearSmartInboxPreemptionProgress(id: String, leaseToken: String) throws {
        try databasePool.write { database in
            try database.execute(
                sql: """
                    UPDATE durable_jobs
                    SET progress_phase = 'classifying', progress_label = 'Smart Inbox', updated_at = ?
                    WHERE id = ? AND lease_token = ? AND state = 'running' AND progress_phase = 'pausing'
                    """,
                arguments: [Date().timeIntervalSince1970, id, leaseToken]
            )
        }
    }

    public func renewJobLease(id: String, leaseToken: String, now: Date = Date(), leaseDuration: TimeInterval = 180) throws {
        try updateLeasedJob(
            id: id,
            leaseToken: leaseToken,
            sql: """
                UPDATE durable_jobs SET lease_expires_at = ?, updated_at = ?
                WHERE id = ? AND lease_token = ? AND state = 'running'
                """,
            values: [now.addingTimeInterval(max(10, leaseDuration)).timeIntervalSince1970,
                     now.timeIntervalSince1970, id, leaseToken]
        )
    }

    public func renewSmartInboxLease(
        id: String,
        leaseToken: String,
        now: Date = Date(),
        leaseDuration: TimeInterval = 180
    ) throws -> Bool {
        try databasePool.write { database in
            try database.execute(
                sql: """
                    UPDATE durable_jobs SET lease_expires_at = ?, updated_at = ?
                    WHERE id = ? AND lease_token = ? AND state = 'running'
                    """,
                arguments: [
                    now.addingTimeInterval(max(10, leaseDuration)).timeIntervalSince1970,
                    now.timeIntervalSince1970,
                    id,
                    leaseToken,
                ]
            )
            return database.changesCount == 1
        }
    }

    public func completeJob(id: String, leaseToken: String, resultArtifactID: String?) throws {
        let now = Date()
        _ = try databasePool.write { database in
            try validateRunningLease(database: database, jobID: id, leaseToken: leaseToken)
            try Self.validateResultArtifactOwnership(
                database: database,
                jobID: id,
                resultArtifactID: resultArtifactID
            )
            let completionErrorCode = try self.smartInboxCompletionErrorCode(
                database: database,
                resultArtifactID: resultArtifactID
            )
            try database.execute(sql: """
                UPDATE durable_jobs SET state = 'completed', result_artifact_id = ?, lease_token = NULL,
                    lease_expires_at = NULL, error_code = ?, error_message = NULL, updated_at = ?
                WHERE id = ? AND lease_token = ? AND state = 'running'
                    AND cancellation_requested = 0
                """, arguments: [
                    resultArtifactID, completionErrorCode, now.timeIntervalSince1970, id, leaseToken,
                ])
            guard database.changesCount == 1 else {
                throw PlainpostError.validationFailed("Local operation lease is no longer valid.")
            }
            try self.recordSmartInboxReclassificationCompletion(
                database: database, jobID: id, status: "completed", errorClass: nil
            )
            try self.resolveSmartInboxFollowUpPair(
                database: database,
                predecessorID: id,
                resolution: .promote,
                now: now
            )
        }
        MailStoreChangeSignal.post(scope: .operations)
    }

    private func smartInboxCompletionErrorCode(
        database: Database,
        resultArtifactID: String?
    ) throws -> String? {
        guard let resultArtifactID,
              let payloadJSON = try String.fetchOne(
                database,
                sql: "SELECT payload_json FROM durable_operation_artifacts WHERE id = ?",
                arguments: [resultArtifactID]
              ),
              let payload = try? JSONDecoder().decode(
                PlainpostLocalAIArtifactPayload.self,
                from: Data(payloadJSON.utf8)
              ),
              (payload.failedMessageCount ?? 0) > 0 else {
            return nil
        }
        return "SMART_INBOX_PARTIAL_FAILURE"
    }

    private enum SmartInboxFollowUpResolution {
        case promote
        case cancel
    }

    private func resolveSmartInboxFollowUpPair(
        database: Database,
        predecessorID: String,
        resolution: SmartInboxFollowUpResolution,
        now: Date
    ) throws {
        guard let row = try Row.fetchOne(
            database,
            sql: """
                SELECT predecessor_job_id, successor_job_id
                FROM smart_inbox_incremental_follow_up_demands
                WHERE predecessor_job_id = ? OR successor_job_id = ?
                """,
            arguments: [predecessorID, predecessorID]
        ) else { return }
        let resolvedPredecessorID: String = row["predecessor_job_id"]
        guard let successorID = row["successor_job_id"] as String? else {
            throw PlainpostError.validationFailed("Smart Inbox follow-up pair is incomplete.")
        }
        let effectiveResolution: SmartInboxFollowUpResolution
        switch resolution {
        case .promote:
            effectiveResolution = try smartInboxFollowUpHasEligibleWork(
                database: database,
                successorID: successorID
            ) ? .promote : .cancel
        case .cancel:
            effectiveResolution = .cancel
        }
        switch effectiveResolution {
        case .promote:
            try database.execute(
                sql: """
                    UPDATE durable_jobs
                    SET state = 'queued', pause_reason = NULL, progress_phase = 'queued',
                        available_at = ?, updated_at = ?
                    WHERE id = ? AND state = 'paused'
                      AND pause_reason = 'smart-inbox-follow-up'
                    """,
                arguments: [now.timeIntervalSince1970, now.timeIntervalSince1970, successorID]
            )
            guard database.changesCount == 1 else {
                throw PlainpostError.validationFailed("Smart Inbox follow-up could not be promoted.")
            }
            try database.execute(
                sql: """
                    INSERT INTO smart_inbox_promoted_successors (
                        predecessor_job_id, successor_job_id
                    ) VALUES (?, ?)
                    ON CONFLICT(predecessor_job_id) DO UPDATE SET
                        successor_job_id = excluded.successor_job_id
                    """,
                arguments: [resolvedPredecessorID, successorID]
            )
        case .cancel:
            try database.execute(
                sql: """
                    UPDATE durable_jobs
                    SET state = 'cancelled', cancellation_requested = 1,
                        lease_token = NULL, lease_expires_at = NULL, updated_at = ?
                    WHERE id = ? AND state IN ('queued', 'running', 'paused')
                    """,
                arguments: [now.timeIntervalSince1970, successorID]
            )
            try database.execute(
                sql: "DELETE FROM smart_inbox_promoted_successors WHERE predecessor_job_id = ?",
                arguments: [resolvedPredecessorID]
            )
        }
        try database.execute(
            sql: "DELETE FROM smart_inbox_incremental_follow_up_demands WHERE predecessor_job_id = ?",
            arguments: [resolvedPredecessorID]
        )
    }

    private func smartInboxFollowUpHasEligibleWork(
        database: Database,
        successorID: String
    ) throws -> Bool {
        guard let row = try Row.fetchOne(
            database,
            sql: "SELECT payload_json FROM durable_jobs WHERE id = ?",
            arguments: [successorID]
        ),
        let input = try? JSONDecoder().decode(
            PlainpostAIOperationInput.self,
            from: Data((row["payload_json"] as String).utf8)
        ),
        input.operation == .recategorizeInbox,
        input.smartInboxRunMode == .incremental,
        let catalogFingerprint = try String.fetchOne(
            database,
            sql: """
                SELECT catalog_fingerprint
                FROM smart_inbox_label_catalog_snapshots
                WHERE job_id = ?
                """,
            arguments: [successorID]
        ) else {
            return true
        }
        let classifierDiscriminator = input.resolvedSmartInboxClassifierIdentity.discriminator
        let classificationInputs = try smartInboxClassificationInputs(
            database: database,
            scope: input.smartInboxRunRequest.scope
        )
        return try !eligibleIncrementalSmartInboxInputs(
            database: database,
            classificationInputs: classificationInputs,
            classifierDiscriminator: classifierDiscriminator,
            catalogFingerprint: catalogFingerprint
        ).isEmpty
    }

    public func terminalSmartInboxSuccessor(after jobID: String) throws -> String? {
        try databasePool.read { database in
            try String.fetchOne(
                database,
                sql: "SELECT successor_job_id FROM smart_inbox_promoted_successors WHERE predecessor_job_id = ?",
                arguments: [jobID]
            )
        }
    }

    public func failJob(id: String, leaseToken: String, code: String, message: String, retryAt: Date?) throws {
        let state = retryAt == nil ? PlainpostOperationState.failed.rawValue : PlainpostOperationState.queued.rawValue
        let now = Date()
        var releasedRuleHold = false
        try updateLeasedJob(
            id: id,
            leaseToken: leaseToken,
            sql: """
                UPDATE durable_jobs SET state = ?, available_at = COALESCE(?, available_at), error_code = ?,
                    error_message = ?, lease_token = NULL, lease_expires_at = NULL, updated_at = ?
                WHERE id = ? AND lease_token = ? AND state = 'running'
                """,
            values: [state, retryAt?.timeIntervalSince1970, code, message,
                     now.timeIntervalSince1970, id, leaseToken],
            afterUpdate: { database in
                if retryAt == nil {
                    try self.reconcileApprovedDeliveryTerminalOutcome(
                        database: database,
                        jobID: id,
                        terminalStatus: .failed,
                        updatedAt: now
                    )
                    try self.recordSmartInboxReclassificationCompletion(
                        database: database,
                        jobID: id,
                        status: "failed",
                        errorClass: code
                    )
                    try self.resolveSmartInboxFollowUpPair(
                        database: database,
                        predecessorID: id,
                        resolution: .promote,
                        now: now
                    )
                }
            }
        )
        MailStoreChangeSignal.post(scope: .operations)
        // A released message is back in the Inbox list.
        if releasedRuleHold { MailStoreChangeSignal.post(scope: .mailbox) }
    }

    public func markDeliveryUncertain(id: String, leaseToken: String, message: String) throws {
        let now = Date()
        try updateLeasedJob(
            id: id,
            leaseToken: leaseToken,
            sql: """
                UPDATE durable_jobs SET state = 'delivery-uncertain', error_code = 'DELIVERY_UNCERTAIN',
                    error_message = ?, lease_token = NULL, lease_expires_at = NULL, updated_at = ?
                WHERE id = ? AND lease_token = ? AND state = 'running'
                """,
            values: [message, now.timeIntervalSince1970, id, leaseToken],
            afterUpdate: { database in
                try self.reconcileApprovedDeliveryTerminalOutcome(
                    database: database,
                    jobID: id,
                    terminalStatus: .deliveryUncertain,
                    updatedAt: now
                )
            }
        )
        MailStoreChangeSignal.post(scope: .operations)
    }

    /// AI was turned off: every AI job not yet finished (queued, paused or running: Smart Inbox
    /// runs, label runs, writing-style learning) is cancelled in one write. Returns how many.
    @discardableResult
    public func cancelUnfinishedAIJobs(now: Date = Date()) throws -> Int {
        let released = try databasePool.write { database -> (count: Int, releasedHold: Bool) in
            let ids = try String.fetchAll(database, sql: """
                SELECT id FROM durable_jobs
                WHERE kind = 'ai-operation' AND state IN ('queued', 'paused', 'running')
                  AND cancellation_requested = 0
                """)
            var releasedHold = false
            for id in ids where try self.cancelJob(database: database, id: id, now: now) { releasedHold = true }
            return (ids.count, releasedHold)
        }
        guard released.count > 0 else { return 0 }
        MailStoreChangeSignal.post(scope: .operations)
        if released.releasedHold { MailStoreChangeSignal.post(scope: .mailbox) }
        return released.count
    }

    /// Auto Draft jobs that haven't started: queued and never attempted. The iPhone going to the
    /// background cancels these; a running job finishes, and one already tried isn't queued again
    /// (its attempt was counted). Returns how many.
    @discardableResult
    public func cancelQueuedAutoDraftJobs(now: Date = Date()) throws -> Int {
        let count = try databasePool.write { database -> Int in
            let ids = try String.fetchAll(database, sql: """
                SELECT id FROM durable_jobs
                WHERE idempotency_key LIKE ? AND state = 'queued' AND attempt = 0 AND cancellation_requested = 0
                """, arguments: [Self.autoDraftJobKeyPrefix + "%"])
            for id in ids { _ = try self.cancelJob(database: database, id: id, now: now) }
            return ids.count
        }
        if count > 0 { MailStoreChangeSignal.post(scope: .operations) }
        return count
    }

    /// Auto Draft jobs only: the toggle went off or the provider changed. Returns how many.
    @discardableResult
    public func cancelUnfinishedAutoDraftJobs(now: Date = Date()) throws -> Int {
        let count = try databasePool.write { database -> Int in
            let ids = try String.fetchAll(database, sql: """
                SELECT id FROM durable_jobs
                WHERE idempotency_key LIKE ? AND state IN ('queued', 'paused', 'running') AND cancellation_requested = 0
                """, arguments: [Self.autoDraftJobKeyPrefix + "%"])
            for id in ids { _ = try self.cancelJob(database: database, id: id, now: now) }
            return ids.count
        }
        if count > 0 { MailStoreChangeSignal.post(scope: .operations) }
        return count
    }

    public func requestJobCancellation(id: String) throws {
        let isTerminal = try databasePool.read { database in
            guard let state = try String.fetchOne(
                database,
                sql: "SELECT state FROM durable_jobs WHERE id = ?",
                arguments: [id]
            ) else {
                return true
            }
            return ["completed", "failed", "cancelled", "delivery-uncertain"].contains(state)
        }
        // This is only a contention-avoidance fast path. The state predicate
        // in the write below remains authoritative if a peer completes after
        // this read and before the write transaction begins.
        guard !isTerminal else { return }
        let now = Date()
        try onJobCancellationBeforeUpdate?()
        let releasedRuleHold = try databasePool.write { database in
            try self.cancelJob(database: database, id: id, now: now)
        }
        MailStoreChangeSignal.post(scope: .operations)
        // A released message is back in the Inbox list.
        if releasedRuleHold { MailStoreChangeSignal.post(scope: .mailbox) }
    }

    /// The database-transaction core of job cancellation, shared by
    /// `requestJobCancellation` and any other write that must cancel a job as
    /// part of a larger atomic transaction (e.g. switching the Smart Inbox
    /// mode). Callers own their own write transaction and the
    /// `MailStoreChangeSignal.post` that follows it. Returns whether cancelling released a
    /// rule's hold on a message, in which case the caller also posts a `.mailbox` change.
    @discardableResult
    package func cancelJob(database: Database, id: String, now: Date) throws -> Bool {
        try database.execute(
            sql: """
                UPDATE durable_jobs SET cancellation_requested = 1,
                    state = CASE WHEN state IN ('queued', 'paused') THEN 'cancelled' ELSE state END,
                    lease_token = CASE WHEN state IN ('queued', 'paused') THEN NULL ELSE lease_token END,
                    lease_expires_at = CASE WHEN state IN ('queued', 'paused') THEN NULL ELSE lease_expires_at END,
                    updated_at = ?
                WHERE id = ?
                  AND state NOT IN ('completed', 'failed', 'cancelled', 'delivery-uncertain')
            """,
            arguments: [now.timeIntervalSince1970, id]
        )
        guard database.changesCount == 1 else { return false }
        var releasedRuleHold = false
        let isCancelled = try Bool.fetchOne(
            database,
            sql: "SELECT state = 'cancelled' FROM durable_jobs WHERE id = ?",
            arguments: [id]
        ) ?? false
        if isCancelled {
            try self.reconcileApprovedDeliveryTerminalOutcome(
                database: database,
                jobID: id,
                terminalStatus: .cancelled,
                updatedAt: now
            )
            try recordSmartInboxReclassificationCompletion(
                database: database,
                jobID: id,
                status: "cancelled",
                errorClass: "cancelled"
            )
            try resolveSmartInboxFollowUpPair(
                database: database,
                predecessorID: id,
                resolution: .cancel,
                now: now
            )
        }
        return releasedRuleHold
    }

    public func pruneTerminalJobs(before: Date) throws {
        do {
            try databasePool.write { database in
                try database.execute(
                    sql: "DELETE FROM durable_jobs WHERE state IN ('completed', 'failed', 'cancelled') AND updated_at < ?",
                    arguments: [before.timeIntervalSince1970]
                )
                try database.execute(sql: """
                    DELETE FROM durable_job_terminal_events
                    WHERE NOT EXISTS (
                        SELECT 1 FROM durable_jobs
                        WHERE durable_jobs.id = durable_job_terminal_events.job_id
                    )
                    """)
            }
        } catch {
            throw databaseError(error)
        }
    }

    private func validateRunningLease(database: Database, jobID: String, leaseToken: String) throws {
        let valid = try Bool.fetchOne(
            database,
            sql: """
                SELECT EXISTS(
                    SELECT 1 FROM durable_jobs
                    WHERE id = ? AND lease_token = ? AND state = 'running' AND cancellation_requested = 0
                )
                """,
            arguments: [jobID, leaseToken]
        ) ?? false
        guard valid else {
            throw PlainpostError.validationFailed("Local operation lease is no longer valid.")
        }
        if let row = try Row.fetchOne(
            database,
            sql: "SELECT kind, payload_json, pause_requested, pause_reason FROM durable_jobs WHERE id = ?",
            arguments: [jobID]
        ), (row["kind"] as String) == PlainpostOperationKind.aiOperation.rawValue,
           let input = try? JSONDecoder().decode(
               PlainpostAIOperationInput.self,
               from: Data((row["payload_json"] as String).utf8)
           ), input.operation == .recategorizeInbox {
            try Self.requireSmartInboxEnabled(in: database)
            if row["pause_requested"] as Bool {
                throw SmartInboxPolicyError.disabled
            }
            try Self.requireSmartInboxDirectSource(input: input, database: database)
        }
    }

    /// The at-use check (a claim, a running lease, pause and resume) inside the job's transaction.
    private static func requireSmartInboxDirectSource(
        input: PlainpostAIOperationInput,
        database: Database
    ) throws {
        try requireSmartInboxDirectSource(input: input, fence: sourceFence(database))
    }

    private static func requireSmartInboxDirectSource(
        input: PlainpostAIOperationInput,
        fence: @autoclosure () throws -> CoreSourceFence
    ) throws {
        guard input.operation == .recategorizeInbox else { return }
        guard input.accountID != nil || input.expectedDirectSourceGeneration != nil else { return }
        guard let accountID = input.accountID,
              let generation = input.expectedDirectSourceGeneration,
              input.smartInboxRunRequest.scope == .account(accountID) else {
            throw PlainpostError.validationFailed(
                "A Direct Smart Inbox job requires its account and source generation."
            )
        }
        try fence().require(.direct, accountID: accountID, generation: generation)
    }

    /// A Smart Inbox job's Direct source, before it runs a step (`LocalOperationRuntime`): the core's
    /// `MailSources` (P6-e).
    public func requireSmartInboxDirectSource(_ input: PlainpostAIOperationInput) throws {
        try Self.requireSmartInboxDirectSource(input: input, fence: sourceFence())
    }

    private func decodeSmartInboxWorkItem(_ row: Row) throws -> PlainpostSmartInboxWorkItem {
        guard let state = PlainpostSmartInboxWorkState(rawValue: row["state"]) else {
            throw PlainpostError.validationFailed("Smart Inbox checkpoint is invalid.")
        }
        return PlainpostSmartInboxWorkItem(
            jobID: row["job_id"],
            ordinal: row["ordinal"],
            messageID: row["message_id"],
            sourceFingerprint: row["source_fingerprint"],
            state: state,
            category: row["category"],
            priority: row["priority"],
            requiresAction: row["requires_action"],
            confidence: row["confidence"],
            labelMatches: try decodeSmartInboxLabelMatches(row["label_matches_json"]),
            catalogFingerprint: row["catalog_fingerprint"],
            errorMessage: row["error_message"]
        )
    }

    private func decodeSmartInboxLabelMatches(_ json: String) throws -> [SmartInboxLabelMatch] {
        try JSONDecoder().decode([SmartInboxLabelMatch].self, from: Data(json.utf8))
    }

    private func encodeSmartInboxLabelMatches(_ matches: [SmartInboxLabelMatch]) throws -> String {
        String(decoding: try JSONEncoder().encode(matches), as: UTF8.self)
    }

    private func smartInboxWorkSummary(
        database: Database,
        jobID: String
    ) throws -> PlainpostSmartInboxWorkSummary {
        let row = try Row.fetchOne(
            database,
            sql: """
                SELECT COUNT(*) AS total,
                    SUM(CASE WHEN state != 'pending' THEN 1 ELSE 0 END) AS processed,
                    SUM(CASE WHEN state = 'applied' AND was_updated = 1 THEN 1 ELSE 0 END) AS categorized,
                    SUM(CASE WHEN state = 'applied' AND was_updated = 0 THEN 1 ELSE 0 END) AS unchanged,
                    SUM(CASE WHEN state = 'failed' THEN 1 ELSE 0 END) AS failed
                FROM smart_inbox_work_items WHERE job_id = ?
                """,
            arguments: [jobID]
        )
        return PlainpostSmartInboxWorkSummary(
            total: row?["total"] ?? 0,
            processed: row?["processed"] ?? 0,
            categorized: row?["categorized"] ?? 0,
            unchanged: row?["unchanged"] ?? 0,
            failed: row?["failed"] ?? 0
        )
    }

    private func recordSmartInboxReclassificationCompletion(
        database: Database,
        jobID: String,
        status: String,
        errorClass: String?
    ) throws {
        guard let payloadJSON = try String.fetchOne(
            database,
            sql: "SELECT payload_json FROM durable_jobs WHERE id = ?",
            arguments: [jobID]
        ),
        let input = try? JSONDecoder().decode(
            PlainpostAIOperationInput.self,
            from: Data(payloadJSON.utf8)
        ),
        input.operation == .recategorizeInbox,
        input.smartInboxRunMode == .rerunAll else {
            return
        }
        try database.execute(
            sql: """
                UPDATE durable_jobs
                SET smart_inbox_completion_audit_recorded = 1
                WHERE id = ? AND smart_inbox_completion_audit_recorded = 0
                """,
            arguments: [jobID]
        )
        guard database.changesCount == 1 else { return }
        let summary = try smartInboxWorkSummary(database: database, jobID: jobID)
        let classifierIdentity = input.resolvedSmartInboxClassifierIdentity
        let ownership = try Self.requiredJobOwnership(jobID: jobID, database: database)
        try insertAudit(
            database: database,
            actorID: "local-user",
            action: "smart_inbox.reclassification.complete",
            targetType: "smart_inbox_reclassification",
            targetID: jobID,
            result: try canonicalAuditResult(
                SmartInboxReclassificationCompletionAuditResult(
                    errorClass: errorClass.map(safeAuditErrorClass),
                    failed: summary.failed,
                    jobID: jobID,
                    modelID: classifierIdentity.modelID,
                    providerID: classifierIdentity.providerID,
                    requestedLabelID: input.smartInboxRunRequest.requestedLabelID,
                    scope: auditScope(input.smartInboxRunRequest.scope),
                    status: status,
                    unchanged: summary.unchanged,
                    updated: summary.categorized
                )
            ),
            ownership: ownership
        )
    }

    private func safeAuditErrorClass(_ value: String) -> String {
        switch value {
        case "cancelled", "CANCELLED", "JOB_CANCELLED":
            return "cancelled"
        case "SMART_INBOX_ALL_FAILED", "ALL_FAILED":
            return "all-failed"
        case "AI_PROVIDER_UNAVAILABLE", "PROVIDER_UNAVAILABLE", "AI_UNAVAILABLE":
            return "provider-unavailable"
        case "OPERATION_FAILED":
            return "operation-failed"
        case "VALIDATION_FAILED":
            return "validation-failed"
        case "DATABASE_BUSY":
            return "database-busy"
        default:
            return "unknown"
        }
    }

    private func updateLeasedJob(
        id: String,
        leaseToken: String,
        sql: String,
        values: StatementArguments,
        afterUpdate: ((Database) throws -> Void)? = nil
    ) throws {
        try databasePool.write { database in
            try database.execute(sql: sql, arguments: values)
            guard database.changesCount == 1 else {
                throw PlainpostError.validationFailed("Local operation lease is no longer valid.")
            }
            try afterUpdate?(database)
        }
    }

    /// Marks each running approved delivery whose lease expired as
    /// delivery-uncertain, and its send request with it. The sender may have
    /// crossed the SMTP acceptance boundary before it stopped, so the job is
    /// neither retried nor cancelled; it waits for review. Both recovery
    /// paths share this so neither can strand a delivery.
    private func markExpiredApprovedDeliveriesUncertain(
        database: Database, now: Date
    ) throws {
        // Bind timestamps as REAL: `COALESCE(...)` has no column affinity,
        // and a TEXT argument would make every lease look expired.
        let expiredIDs = try String.fetchAll(
            database,
            sql: """
                SELECT id FROM durable_jobs
                WHERE kind = 'approved-delivery' AND state = 'running'
                  AND pause_requested = 0
                  AND COALESCE(lease_expires_at, 0) < ?
                ORDER BY id
                """,
            arguments: [now.timeIntervalSince1970]
        )
        for jobID in expiredIDs {
            try database.execute(
                sql: """
                    UPDATE durable_jobs
                    SET state = 'delivery-uncertain', error_code = 'DELIVERY_UNCERTAIN',
                        error_message = ?, lease_token = NULL, lease_expires_at = NULL,
                        updated_at = ?
                    WHERE id = ?
                    """,
                arguments: [
                    "Delivery may have crossed the SMTP acceptance boundary before restart. Review before any new send.",
                    now.timeIntervalSince1970,
                    jobID,
                ]
            )
            try reconcileApprovedDeliveryTerminalOutcome(
                database: database,
                jobID: jobID,
                terminalStatus: .deliveryUncertain,
                updatedAt: now
            )
        }
    }

    /// Makes an approved-delivery terminal result durable at the same time as
    /// the job state. Retried or paused work deliberately stays approved.
    private func reconcileApprovedDeliveryTerminalOutcome(
        database: Database,
        jobID: String,
        terminalStatus: SendRequestStatus,
        updatedAt: Date
    ) throws {
        // The send request is the core's (decision 6, P4-f3): its delivery settles it there
        // (`DeliverApprovedSend`), so a Swift job's end writes nothing into it. Test seeding only.
        #if DEBUG
        guard seedsCoreTables else { return }
        guard [.failed, .cancelled, .deliveryUncertain].contains(terminalStatus),
              let row = try Row.fetchOne(
                  database,
                  sql: "SELECT kind, payload_json FROM durable_jobs WHERE id = ?",
                  arguments: [jobID]
              ),
              PlainpostOperationKind(rawValue: row["kind"] as String) == .approvedDelivery,
              let input = try? JSONDecoder().decode(
                  PlainpostApprovalDecisionInput.self,
                  from: Data((row["payload_json"] as String).utf8)
              ),
              let request = try sendRequest(id: input.requestID, database: database),
              [.approved, .sending].contains(request.status)
        else {
            return
        }

        let updated = request.updating(status: terminalStatus)
        try database.execute(
            sql: "UPDATE send_requests SET payload_json = ? WHERE id = ?",
            arguments: [try encodeJSON(updated), request.id.rawValue]
        )
        try insertAudit(
            database: database,
            actorID: input.actorID,
            action: "send.\(terminalStatus.rawValue)",
            targetType: "send_request",
            targetID: request.id.rawValue
        )
        #endif
    }

    private func userPausableSmartInboxJob(
        database: Database,
        id: String,
        selectedAccountID: AccountID? = nil,
        selectedSourceGeneration: Int64? = nil
    ) throws -> PlainpostDurableJob {
        if let selectedAccountID, let selectedSourceGeneration {
            try Self.sourceFence(database).require(.direct, accountID: selectedAccountID, generation: selectedSourceGeneration)
        } else if selectedAccountID != nil || selectedSourceGeneration != nil {
            throw PlainpostError.validationFailed("A selected Smart Inbox account needs its source generation.")
        }
        guard let row = try Row.fetchOne(
            database,
            sql: "SELECT * FROM durable_jobs WHERE id = ?",
            arguments: [id]
        ) else {
            throw PlainpostError.notFound("Local operation not found.")
        }
        guard PlainpostOperationKind(rawValue: row["kind"] as String) == .aiOperation,
              let payloadJSON: String = row["payload_json"],
              let input = try? JSONDecoder().decode(
                PlainpostAIOperationInput.self,
                from: Data(payloadJSON.utf8)
              ),
              input.operation == .recategorizeInbox else {
            throw PlainpostError.validationFailed("Only Smart Inbox operations can be paused by the user.")
        }
        if let selectedAccountID {
            let owner: String? = row["owner_account_id"]
            let ownershipKind: String = row["ownership_kind"]
            guard ownershipKind == "account", owner == selectedAccountID.rawValue,
                  input.smartInboxRunRequest.scope == .account(selectedAccountID),
                  input.accountID == selectedAccountID,
                  input.expectedDirectSourceGeneration == selectedSourceGeneration else {
                throw PlainpostError.permissionDenied(
                    "This Smart Inbox operation belongs to another account or source."
                )
            }
        }
        return try decodeJob(row)
    }

    private func decodeJob(_ row: Row) throws -> PlainpostDurableJob {
        guard let kind = PlainpostOperationKind(rawValue: row["kind"]),
              let state = PlainpostOperationState(rawValue: row["state"]) else {
            throw PlainpostError.validationFailed("Local operation record is invalid.")
        }
        let progressPhase: String? = row["progress_phase"]
        let progress: PlainpostOperationProgress? = progressPhase.map { phase in
            PlainpostOperationProgress(
                current: row["progress_current"] ?? 0,
                total: row["progress_total"],
                phase: phase,
                label: row["progress_label"]
            )
        }
        let leaseExpiry: Double? = row["lease_expires_at"]
        return PlainpostDurableJob(
            id: row["id"],
            kind: kind,
            payloadJSON: row["payload_json"],
            state: state,
            priority: row["priority"],
            availableAt: Date(timeIntervalSince1970: row["available_at"]),
            attempt: row["attempt"],
            maxAttempts: row["max_attempts"],
            leaseToken: row["lease_token"],
            leaseExpiresAt: leaseExpiry.map(Date.init(timeIntervalSince1970:)),
            cancellationRequested: row["cancellation_requested"],
            pauseRequested: row["pause_requested"],
            idempotencyKey: row["idempotency_key"],
            pauseReason: row["pause_reason"],
            progress: progress,
            resultArtifactID: row["result_artifact_id"],
            errorCode: row["error_code"],
            errorMessage: row["error_message"],
            createdAt: Date(timeIntervalSince1970: row["created_at"]),
            updatedAt: Date(timeIntervalSince1970: row["updated_at"])
        )
    }

    // MARK: - Durable mail-rule actions

    public func enqueueMailRuleActions(
        messageID: MessageID,
        accountID: AccountID,
        actions: Set<MailRuleAction>,
        sourceRuleIDs: [String],
        expectedDirectSourceGeneration: Int64? = nil,
        availableAt: Date? = nil
    ) throws -> [MailRuleMessageActionRecord] {
        guard !actions.isEmpty else { return [] }
        var actions = actions
        // D9: Junk wins over Skip Inbox, so a message gets one move and it is to Junk.
        if actions.contains(.moveToJunk) { actions.remove(.skipInbox) }
        let now = Date()
        if let coreMailWriter {
            return try enqueueMailRuleActionsInCore(
                coreMailWriter, messageID: messageID, accountID: accountID, actions: actions,
                sourceRuleIDs: sourceRuleIDs, expectedDirectSourceGeneration: expectedDirectSourceGeneration,
                availableAt: availableAt
            )
        }
        #if DEBUG
        try requireSwiftCoreTableWrites()
        let sourceRuleIDsJSON = labelsJSON(Array(Set(sourceRuleIDs)).sorted())
        let records = try databasePool.write { database in
            if let expectedDirectSourceGeneration {
                try Self.requireSeedingSource(
                    .direct, accountID: accountID, generation: expectedDirectSourceGeneration, database: database
                )
            }
            var records: [MailRuleMessageActionRecord] = []
            for action in actions.sorted(by: { $0.rawValue < $1.rawValue }) {
                try database.execute(
                    sql: """
                        INSERT OR IGNORE INTO mail_rule_message_actions (
                            message_id, account_id, action, source_rule_ids_json, created_at
                        ) VALUES (?, ?, ?, ?, ?)
                        """,
                    arguments: [
                        messageID.rawValue,
                        accountID.rawValue,
                        action.rawValue,
                        sourceRuleIDsJSON,
                        now.timeIntervalSince1970,
                    ]
                )
                guard database.changesCount == 1 else { continue }

                let durableJobIDs: [String] = []
                switch action {
                case .markAsRead:
                    try database.execute(
                        sql: "UPDATE messages SET is_seen = 1 WHERE id = ? AND is_deleted = 0",
                        arguments: [messageID.rawValue]
                    )
                    guard database.changesCount == 1 else {
                        throw PlainpostError.notFound("Message not found.")
                    }
                    try database.execute(
                        sql: """
                            INSERT INTO message_seen_intents (message_id, desired_seen, updated_at)
                            VALUES (?, 1, ?)
                            ON CONFLICT(message_id) DO UPDATE SET
                                desired_seen = 1,
                                updated_at = excluded.updated_at
                            """,
                        arguments: [messageID.rawValue, now.timeIntervalSince1970]
                    )
                case .skipInbox:
                    // The Inbox copy the core's rule move acts on (the Swift archive job is gone).
                    _ = try inboxMembership(messageID: messageID, accountID: accountID, database: database)
                case .moveToJunk:
                    guard JunkMailbox.path(in: try Self.accountMailboxes(accountID: accountID, database: database)) != nil else {
                        // No Junk folder: the message must not stay hidden with nothing
                        // moving it, so the action is dropped and the reason recorded. Only
                        // the hold just written goes: a released marker of an earlier move
                        // stays, so the rule never applies to the message again.
                        try database.execute(
                            sql: "DELETE FROM mail_rule_message_actions WHERE message_id = ? AND action = ? AND released_at IS NULL",
                            arguments: [messageID.rawValue, MailRuleAction.moveToJunk.rawValue]
                        )
                        try insertAudit(
                            database: database,
                            actorID: "mail-rule-engine",
                            action: "mail_rule.junk_missing",
                            targetType: "account",
                            targetID: accountID.rawValue
                        )
                        continue
                    }
                    _ = try inboxMembership(messageID: messageID, accountID: accountID, database: database)
                case .suppressNotification:
                    break
                }
                records.append(.init(
                    messageID: messageID,
                    action: action,
                    durableJobIDs: durableJobIDs
                ))
            }
            return records
        }
        if !records.isEmpty {
            MailStoreChangeSignal.post(scope: .mailbox)
        }
        return records
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// `enqueueMailRuleActions` with a core writer (P4-f1b): the held rows, Mark as Read's local
    /// write and the jobs that carry the actions out are the core's (`RecordRuleActions`), and its
    /// journal runs them; no Swift mailbox-flag or mailbox-archive job is queued (the Swift
    /// write-back worker doesn't run beside a core writer). The fences and Junk folder are read here
    /// as before; the junk-missing audit stays the app DB's.
    private func enqueueMailRuleActionsInCore(
        _ writer: any CoreMailStoreWriting,
        messageID: MessageID,
        accountID: AccountID,
        actions: Set<MailRuleAction>,
        sourceRuleIDs: [String],
        expectedDirectSourceGeneration: Int64?,
        availableAt: Date?
    ) throws -> [MailRuleMessageActionRecord] {
        // Mark as Read's first time needs the message's flag membership (the core's rule actions say).
        let firstMarkAsRead = try actions.contains(.markAsRead) && !coreReads().ruleActions([messageID]).contains {
            $0.action == MailRuleAction.markAsRead.rawValue
        }
        // The source's kind is checked here; its generation again by the core in the write's transaction
        // (`RecordRuleActions.expectedSourceGeneration`, P6-e).
        if let expectedDirectSourceGeneration {
            try sourceFence().require(.direct, accountID: accountID, generation: expectedDirectSourceGeneration)
        }
        try databasePool.read { database in
            if firstMarkAsRead {
                _ = try Self.canonicalMailboxFlagMembership(messageID: messageID, accountID: accountID, database: database)
            }
        }
        let junkAvailable = JunkMailbox.path(in: try accountMailboxesByPath(accountID: accountID)) != nil
        let recorded = try writer.recordRuleActions(CoreRuleActionsRequest(
            messageID: messageID, accountID: accountID, actions: actions,
            sourceRuleIDs: Array(Set(sourceRuleIDs)).sorted(), junkAvailable: junkAvailable, availableAt: availableAt,
            expectedSourceGeneration: expectedDirectSourceGeneration
        ))
        if recorded.junkMissing {
            try databasePool.write { database in
                try insertAudit(
                    database: database, actorID: "mail-rule-engine", action: "mail_rule.junk_missing",
                    targetType: "account", targetID: accountID.rawValue
                )
            }
        }
        let records = recorded.records.map {
            MailRuleMessageActionRecord(messageID: messageID, action: $0.action, durableJobIDs: $0.jobIDs)
        }
        if !records.isEmpty || recorded.junkMissing {
            MailStoreChangeSignal.post(scope: .mailbox)
        }
        return records
    }

    public func recordMailRuleEvaluationFailure(messageID: MessageID, error: Error) throws {
        _ = error
        try recordMailRuleDiagnostic(
            action: "mail_rule.evaluate_failed",
            targetID: messageID.rawValue
        )
    }

    /// Apply to Existing and Block's existing mail (#82; core-account-registry design CR-9): the core previews `rule`
    /// again, writes one run and runs its device matches (their jobs held until `availableAt`, Undo's window); with
    /// `nodeAccounts` (Block), a Sync Node account's matches go to its Node as one `mail_rule_apply.v1` request, held
    /// in the core's user-record outbox until `availableAt`, which the core sends when the window ends. A repeat of
    /// the same stored rule answers the run already there. The core decides where each account's rules run: nothing
    /// here branches on the mode. A refusal throws `MailRuleRunRefusal`.
    public func applyMailRuleToExisting(_ rule: MailRule, nodeAccounts: Bool, availableAt: Date? = nil) throws -> MailRuleRun {
        try applyMailRuleToExistingOutcome(rule, nodeAccounts: nodeAccounts, availableAt: availableAt).run
    }

    /// `applyMailRuleToExisting` with the rest of the core's answer: whether the run was already there, and the
    /// scope's accounts nobody runs the rule on now, with their route's reason.
    public func applyMailRuleToExistingOutcome(
        _ rule: MailRule, nodeAccounts: Bool, availableAt: Date? = nil
    ) throws -> MailRuleRunOutcome {
        // The rule as stored: with the labels it keeps aside for other devices (as `saveMailRule` writes it), so an
        // unchanged rule is the stored record and a changed one is refused.
        let stored = try coreMailRules().rules.first { $0.id == rule.id }
        let applied = try stored.map { try resolvingRuleLabels([$0])[0].labelIDs } ?? []
        let keptAside = (stored?.labelIDs ?? []).filter { !applied.contains($0) && !rule.labelIDs.contains($0) }
        let record = try Self.mailRuleRecord(rule, extraLabelIDs: keptAside)
        let result = try withMailRuleRunWriter {
            try $0.applyRuleToExisting(record, nodeAccounts: nodeAccounts, availableAt: availableAt)
        }
        if let refusal = result.refusal { throw MailRuleRunRefusal(refusal) }
        guard let run = result.run else { throw CoreReadClient.ReadError.unexpectedResult }
        if run.totalItems > 0 { MailStoreChangeSignal.post(scope: .mailbox) }
        return MailRuleRunOutcome(
            run: Self.mailRuleRun(run), existing: result.existing,
            skipped: result.skipped.map { (AccountID($0.accountID), $0.reason.rawValue) }
        )
    }

    /// Undo for an existing-mail run (`CancelRuleRun`): a Direct item whose jobs are all still held is restored to
    /// the Inbox; one with a job that started or finished counts in `alreadyMoved`. A Sync Node request still held
    /// is withdrawn (its messages restored); one that may have left is deleted on the Node (which waits before
    /// acting): its messages this device sees out of the Inbox count as `alreadyMoved`, the rest as `mayHaveMoved`.
    @discardableResult
    public func cancelMailRuleRun(runID: String, now: Date? = nil) throws -> MailRuleRunCancellation {
        let cancelled = try withMailRuleRunWriter { try $0.cancelRuleRun(runID: runID, now: now) }
        if cancelled.restored > 0 { MailStoreChangeSignal.post(scope: .mailbox) }
        return MailRuleRunCancellation(
            restored: cancelled.restored, alreadyMoved: cancelled.alreadyMoved, mayHaveMoved: cancelled.mayHaveMoved
        )
    }

    /// `body` with this store's core writer for a rule run (#82): the process's installed writer (the iPhone's core,
    /// the Mac service's, the Mac app's channel to the service), or under XCTest a writer core opened on a seeding
    /// store's core directory for this call (DEBUG), as the definitions writes do.
    func withMailRuleRunWriter<T>(_ function: String = #function, _ body: (any CoreMailRuleRunWriting) throws -> T) throws -> T {
        if let writer = coreMailWriter { return try body(writer) }
        #if DEBUG
        if let coreStorePath, coreStoreSeeding,
           let answer = try TestCoreWriters.withWriter(forCoreFile: coreStorePath, { transport in
               try body(CoreMailRuleRunCalls { request in
                   do {
                       return try CoreReadClient(reader: CoreCallReader(transport)).call(request)
                   } catch CoreReadClient.ReadError.failed(let code, let message) where code == CoreAPIV1.CoreErrorCode.notFound.rawValue {
                       throw PlainpostError.notFound(message)
                   }
               })
           }) {
            return answer
        }
        #endif
        throw CoreWriteBoundaryError.noCoreWriter(function: function)
    }

    /// A run as the core answers it (`MailRuleRunState`).
    static func mailRuleRun(_ run: CoreAPIV1.MailRuleRunState) -> MailRuleRun {
        MailRuleRun(
            id: run.runID, ruleID: run.ruleID, messageIDs: run.messageIDs.map { MessageID($0) },
            totalItemCount: run.totalItems, enqueuedItemCount: run.enqueuedItems,
            completedItemCount: run.completedItems, failedItemCount: run.failedItems
        )
    }

    /// The account's Junk folder as the store knows it; nil when it has none.
    public func junkMailboxPath(accountID: AccountID) -> String? {
        JunkMailbox.path(in: mailboxes.filter { $0.accountID == accountID })
    }

    /// A rule's archive or Junk job whose Node handoff did not move the message (the intent
    /// failed, was refused as read-only, or is still pending): the message is still in the
    /// server Inbox and nothing here will stamp it, so the rule's hold on it ends and it shows
    /// in the Inbox again. A message with no active hold (a user's own archive) is untouched.
    public func releaseMailRuleHoldAfterUnmovedHandoff(messageID: MessageID, accountID: AccountID) throws {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        let released = try databasePool.write { database -> Bool in
            guard try Self.releaseRuleHolds(messageID: messageID, database: database) else { return false }
            try insertAudit(
                database: database,
                actorID: "mail-rule-engine",
                action: "mail_rule.handoff_not_moved",
                targetType: "account",
                targetID: accountID.rawValue
            )
            return true
        }
        if released { MailStoreChangeSignal.post(scope: .mailbox) }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    #if DEBUG
    /// A user move into the Inbox (Not Spam, Move to Inbox) rescues the message from the rules
    /// that hid it: their hold is released, and a rule move still queued is cancelled so it
    /// cannot take the message out again. The released rows stay, so a later sync doesn't
    /// apply the rules to the message again.
    private func releaseRuleHoldsIfMovedToInbox(
        messageID: MessageID, destinationMailboxPath: String, database: Database
    ) throws {
        let isInbox = try Bool.fetchOne(
            database,
            sql: """
                SELECT EXISTS(
                    SELECT 1 FROM mailboxes mb
                    WHERE mb.account_id IN (SELECT account_id FROM mailbox_messages WHERE message_id = ?)
                      AND mb.path = ? COLLATE NOCASE AND mb.special_use = '\\Inbox' COLLATE NOCASE
                ) OR ? = 'INBOX' COLLATE NOCASE
                """,
            arguments: [messageID.rawValue, destinationMailboxPath, destinationMailboxPath]
        ) ?? false
        guard isInbox else { return }
        let holding = try Bool.fetchOne(
            database,
            sql: """
                SELECT EXISTS(
                    SELECT 1 FROM mail_rule_message_actions
                    WHERE message_id = ? AND action IN ('skipInbox', 'moveToJunk') AND released_at IS NULL
                )
                """,
            arguments: [messageID.rawValue]
        ) ?? false
        guard holding else { return }
        let prefix = "mailbox-archive:\(messageID.rawValue):"
        let queuedJobIDs = try String.fetchAll(
            database,
            sql: """
                SELECT id FROM durable_jobs
                WHERE kind = 'mailbox-archive' AND state IN ('queued', 'paused')
                  AND substr(idempotency_key, 1, length(?)) = ?
                """,
            arguments: [prefix, prefix]
        )
        for jobID in queuedJobIDs {
            try cancelJob(database: database, id: jobID, now: Date())
        }
        try Self.releaseRuleHolds(messageID: messageID, database: database)
    }
    #endif

    // MARK: - Mail labels

    public func saveMailLabel(_ label: MailLabelDefinition) throws {
        let validated = try MailLabelDefinition.validated(
            id: label.id,
            title: label.title,
            description: label.description,
            isSmartInboxEnabled: label.isSmartInboxEnabled,
            autoDone: label.autoDone,
            scope: label.scope,
            createdAt: label.createdAt,
            updatedAt: label.updatedAt
        )
        do {
            try writeMovingLabelsToCore { database in
                let previous = try mailLabel(id: validated.id)
                if let previous {
                    let storedAccountID = previous.scope.accountID?.rawValue
                    guard storedAccountID == validated.scope.accountID?.rawValue else {
                        throw MailLabelValidationError.immutableScope
                    }
                }
                try validateEffectiveTitleUniqueness(database: database, label: validated)
                try validateEffectiveSmartInboxLimit(database: database, replacing: validated)
                // A label saved here (Settings, the split library) is the user's: it syncs
                // (`mail_label.v1`) from now on, even one first imported from the provider.
                try writeMailLabelRow(validated, database: database)
                try Self.queueUserRecordChange(
                    kind: MailLabelRecordV1.kind, recordID: validated.id,
                    payload: try MailLabelRecordV1.encode(validated), database: database
                )
                try rebuildEffectiveLabelProjection(database: database, labelID: validated.id)
                try insertAudit(
                    database: database,
                    actorID: "local-user",
                    action: previous == nil ? "mail_label.create" : "mail_label.update",
                    targetType: "mail_label",
                    targetID: validated.id,
                    result: try canonicalAuditResult(
                        MailLabelDefinitionAuditResult(
                            isSmartInboxEnabled: validated.isSmartInboxEnabled,
                            labelID: validated.id,
                            scope: auditScope(validated.scope),
                            title: validated.title
                        )
                    )
                )
                if let previous, previous.title != validated.title {
                    try insertAudit(
                        database: database,
                        actorID: "local-user",
                        action: "mail_label.rename",
                        targetType: "mail_label",
                        targetID: validated.id,
                        result: try canonicalAuditResult(
                            MailLabelRenameAuditResult(
                                labelID: validated.id,
                                newTitle: validated.title,
                                oldTitle: previous.title,
                                scope: auditScope(validated.scope)
                            )
                        )
                    )
                }
                if let previous,
                   previous.isSmartInboxEnabled != validated.isSmartInboxEnabled {
                    try insertAudit(
                        database: database,
                        actorID: "local-user",
                        action: "mail_label.eligibility_change",
                        targetType: "mail_label",
                        targetID: validated.id,
                        result: try canonicalAuditResult(
                            MailLabelEligibilityAuditResult(
                                isSmartInboxEnabled: validated.isSmartInboxEnabled,
                                labelID: validated.id,
                                scope: auditScope(validated.scope)
                            )
                        )
                    )
                }
            }
        } catch let error as MailLabelValidationError {
            throw error
        } catch {
            throw databaseError(error)
        }
        MailStoreChangeSignal.post(scope: .all)
    }

    public func setMailLabelSmartInboxEnabled(id: String, isEnabled: Bool) throws {
        do {
            try writeMovingLabelsToCore { database in
                guard let stored = try mailLabel(id: id) else {
                    throw MailLabelValidationError.unknownLabel
                }
                let updatedAt = Date()
                let validated = try MailLabelDefinition.validated(
                    id: stored.id,
                    title: stored.title,
                    description: stored.description,
                    isSmartInboxEnabled: isEnabled,
                    // Auto Done needs the Smart Inbox pass.
                    autoDone: isEnabled && stored.autoDone,
                    scope: stored.scope,
                    createdAt: stored.createdAt,
                    updatedAt: updatedAt
                )
                try validateEffectiveSmartInboxLimit(
                    database: database,
                    replacing: validated
                )
                if let batch = try coreBatch(database) {
                    // The same row: the stored label with the switch (and its update time) changed.
                    batch.add(.upsert(validated))
                } else {
                    #if DEBUG
                    try requireSwiftCoreTableWrites()
                    try database.execute(
                        sql: """
                            UPDATE mail_labels
                            SET smart_inbox_enabled = ?, auto_done = ?, updated_at = ?, synced = 1
                            WHERE id = ?
                            """,
                        arguments: [isEnabled, validated.autoDone, updatedAt.timeIntervalSince1970, id]
                    )
                    #else
                    throw CoreWriteBoundaryError.noCoreWriter(function: #function)
                    #endif
                }
                // A user's edit, like `saveMailLabel`: the label syncs from now on.
                try Self.queueUserRecordChange(
                    kind: MailLabelRecordV1.kind, recordID: id,
                    payload: try MailLabelRecordV1.encode(validated), database: database
                )
                try insertAudit(
                    database: database,
                    actorID: "local-user",
                    action: "mail_label.update",
                    targetType: "mail_label",
                    targetID: id,
                    result: try canonicalAuditResult(
                        MailLabelDefinitionAuditResult(
                            isSmartInboxEnabled: isEnabled,
                            labelID: id,
                            scope: auditScope(stored.scope),
                            title: stored.title
                        )
                    )
                )
                try insertAudit(
                    database: database,
                    actorID: "local-user",
                    action: "mail_label.eligibility_change",
                    targetType: "mail_label",
                    targetID: id,
                    result: try canonicalAuditResult(
                        MailLabelEligibilityAuditResult(
                            isSmartInboxEnabled: isEnabled,
                            labelID: id,
                            scope: auditScope(stored.scope)
                        )
                    )
                )
            }
        } catch let error as MailLabelValidationError {
            throw error
        } catch {
            throw databaseError(error)
        }
        MailStoreChangeSignal.post(scope: .all)
    }

    public func deleteMailLabel(id: String) throws {
        do {
            try writeMovingLabelsToCore { database in
                try removeMailLabel(id: id, database: database, actorID: "local-user", journal: true)
            }
        } catch let error as MailLabelValidationError {
            throw error
        } catch {
            throw databaseError(error)
        }
        MailStoreChangeSignal.post(scope: .all)
    }

    /// Deletes the label and everything that names it: assignments, exclusions, rule actions
    /// and its `label.<id>` split. With `journal` (a delete made here) a rule left with nothing
    /// to do is disabled, and the rules', the label's and the split's changes are queued for
    /// the Sync Node; a delete pulled from the Node (`journal` false) queues nothing.
    func removeMailLabel(id: String, database: Database, actorID: String, journal: Bool) throws {
        guard let stored = try storedMailLabel(id: id) else {
            throw MailLabelValidationError.unknownLabel
        }
            let label = CoreReadMapping.label(stored)
            let labelRows = try coreReads().labelRows(labelID: id)
            let messageIDs = Array(Set(labelRows.assignments.map(\.messageID))).sorted()
            // The rules naming it (the core's records; P6-u3).
            let namingRules = try coreMailRules().rules.filter { $0.labelIDs.contains(id) }
            let ruleIDs = namingRules.map(\.id)
            let userAssignmentCount = labelRows.assignments.filter { $0.sourceKind == "user" }.count
            let ruleAssignmentCount = labelRows.assignments.filter { $0.sourceKind == "rule" }.count
            let smartInboxAssignmentCount = labelRows.assignments.filter { $0.sourceKind == "smartInbox" }.count
            let exclusionCount = labelRows.exclusions.count
            let auditResult = try canonicalAuditResult(
                MailLabelDeletionAuditResult(
                    affectedMessageCount: messageIDs.count,
                    affectedRuleCount: ruleIDs.count,
                    exclusionCount: exclusionCount,
                    labelID: id,
                    ruleAssignmentCount: ruleAssignmentCount,
                    scope: auditScope(label.scope),
                    smartInboxAssignmentCount: smartInboxAssignmentCount,
                    title: label.title,
                    userAssignmentCount: userAssignmentCount
                )
            )
            let auditOwnership: OwnershipClassification
            switch label.scope {
            case .account(let accountID):
                auditOwnership = .account(accountID.rawValue)
            case .allAccounts:
                auditOwnership = .init(kind: .shared, owner: nil)
            }

            if let batch = try coreBatch(database) {
                batch.add(.delete(labelID: id))
            } else {
                #if DEBUG
                try requireSwiftCoreTableWrites()
                try database.execute(
                    sql: "DELETE FROM mail_labels WHERE id = ?",
                    arguments: [id]
                )
                #else
                throw CoreWriteBoundaryError.noCoreWriter(function: #function)
                #endif
            }
            // The rules lose the label (a rule left with nothing to do is disabled; labels another device has
            // still count: the rule does something there), and the Node and the other devices hear about it. A
            // delete pulled from the Node changes no rule: the device that deleted the label sent their changes.
            if journal {
                try changeDefinitions(database: database, .delete(labelID: id))
            }
            try rebuildEffectiveLabelProjections(database: database, messageIDs: messageIDs)
            try insertAudit(
                database: database,
                actorID: actorID,
                action: "mail_label.delete",
                targetType: "mail_label",
                targetID: id,
                result: auditResult,
                ownership: auditOwnership
            )
            try insertAudit(
                database: database,
                actorID: actorID,
                action: "mail_label.assignment_cleanup",
                targetType: "mail_label",
                targetID: id,
                result: auditResult,
                ownership: auditOwnership
            )
            try insertAudit(
                database: database,
                actorID: actorID,
                action: "mail_label.rule_cleanup",
                targetType: "mail_label",
                targetID: id,
                result: auditResult,
                ownership: auditOwnership
            )
        // A pulled delete changes no definition: the split's tombstone comes from the Node (P6-u3).
        guard journal else { return }
        let nodeHasLabel = try Bool.fetchOne(
            database,
            sql: "SELECT EXISTS(SELECT 1 FROM user_record_remote WHERE kind = ? AND record_id = ? AND deleted = 0)",
            arguments: [MailLabelRecordV1.kind, id]
        ) == true
        if stored.synced || nodeHasLabel {
            try Self.queueUserRecordChange(kind: MailLabelRecordV1.kind, recordID: id, payload: nil, database: database)
        } else {
            try database.execute(
                sql: "DELETE FROM user_record_outbox WHERE kind = ? AND record_id = ?",
                arguments: [MailLabelRecordV1.kind, id]
            )
        }
    }

    public func addUserLabel(labelID: String, to messageID: MessageID, actor: Actor) throws {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        guard actor.permissions.addLabels else {
            throw PlainpostError.permissionDenied("Actor is not allowed to modify labels.")
        }
        do {
            try databasePool.write { database in
                _ = try accessibleMailLabel(
                    database: database,
                    labelID: labelID,
                    messageID: messageID.rawValue
                )
                let hadExclusion = try labelExclusionExists(
                    database: database,
                    labelID: labelID,
                    messageID: messageID.rawValue
                )
                let assignmentAdded = try addUserLabelOwnership(
                    database: database,
                    labelID: labelID,
                    messageID: messageID.rawValue
                )
                try rebuildEffectiveLabelProjection(
                    database: database,
                    messageID: messageID.rawValue
                )
                try insertAudit(
                    database: database,
                    actorID: actor.id,
                    action: "mail_label.user_add",
                    targetType: "message",
                    targetID: messageID.rawValue,
                    result: try canonicalAuditResult(
                        MailLabelAssignmentAuditResult(
                            addedLabelIDs: assignmentAdded ? [labelID] : [],
                            removedLabelIDs: [],
                            ruleID: nil,
                            source: "user"
                        )
                    )
                )
                if hadExclusion {
                    try insertAudit(
                        database: database,
                        actorID: actor.id,
                        action: "mail_label.exclusion_clear",
                        targetType: "message",
                        targetID: messageID.rawValue,
                        result: try canonicalAuditResult(
                            MailLabelExclusionAuditResult(
                                labelID: labelID,
                                source: "user"
                            )
                        )
                    )
                }
            }
        } catch let error as MailLabelValidationError {
            throw error
        } catch let error as PlainpostError {
            throw error
        } catch {
            throw databaseError(error)
        }
        try? flushAuditOutbox()
        MailStoreChangeSignal.post(scope: .mailbox)
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// The message is the selected account's. Its source is checked before the transaction with a core writer
    /// (`writeMovingLabelsToCore(selectedSource:)`, P6-e); a DEBUG seeding store checks it here.
    private static func requireSelectedDirectMessage(
        messageID: MessageID,
        accountID: AccountID,
        generation: Int64,
        seeding: Bool,
        database: Database
    ) throws {
        let ownership = try messageRelationOwnership(
            messageID: messageID.rawValue,
            explicitAccountID: accountID,
            database: database
        )
        guard ownership.kind == .account,
              ownership.owner == accountID.rawValue else {
            throw PlainpostError.permissionDenied(
                "The message does not belong to the selected Direct account."
            )
        }
        // Labels never leave this database, so a mirrored Sync Node account's mail takes them too.
        #if DEBUG
        if seeding {
            try requireSeedingSource(.localMail, accountID: accountID, generation: generation, database: database)
        }
        #endif
    }

    public func establishUserLabel(
        labelID: String,
        on messageID: MessageID,
        actor: Actor
    ) throws {
        try establishUserLabel(
            labelID: labelID, on: messageID, actor: actor,
            selectedDirectSource: nil
        )
    }

    public func establishUserLabel(
        labelID: String,
        on messageID: MessageID,
        actor: Actor,
        selectedDirectSource: (AccountID, Int64)?
    ) throws {
        guard actor.permissions.addLabels else {
            throw PlainpostError.permissionDenied("Actor is not allowed to modify labels.")
        }
        do {
            try writeMovingLabelsToCore(selectedSource: selectedDirectSource) { database in
                if let (accountID, generation) = selectedDirectSource {
                    try Self.requireSelectedDirectMessage(
                        messageID: messageID, accountID: accountID,
                        generation: generation, seeding: coreMailWriter == nil, database: database
                    )
                }
                _ = try accessibleMailLabel(
                    database: database,
                    labelID: labelID,
                    messageID: messageID.rawValue
                )
                let hadExclusion = try labelExclusionExists(
                    database: database,
                    labelID: labelID,
                    messageID: messageID.rawValue
                )
                let hadSmartInboxOwnership = try labelAssignmentExists(
                    database: database,
                    labelID: labelID,
                    messageID: messageID.rawValue,
                    sourceKind: "smartInbox",
                    sourceID: ""
                )
                let assignmentAdded: Bool
                if let coreMailWriter, let batch = try coreBatch(database) {
                    assignmentAdded = try !labelAssignmentExists(
                        database: database, labelID: labelID, messageID: messageID.rawValue,
                        sourceKind: "user", sourceID: ""
                    )
                    let expected = batch.expectedSource
                    batch.afterCommit {
                        try coreMailWriter.setMessageLabel(messageID: messageID, labelID: labelID, add: true, expectedSource: expected)
                    }
                } else {
                    #if DEBUG
                    try requireSwiftCoreTableWrites()
                    try database.execute(
                        sql: """
                            DELETE FROM message_label_assignments
                            WHERE message_id = ?
                              AND label_id = ?
                              AND source_kind = 'smartInbox'
                            """,
                        arguments: [messageID.rawValue, labelID]
                    )
                    assignmentAdded = try addUserLabelOwnership(
                        database: database,
                        labelID: labelID,
                        messageID: messageID.rawValue
                    )
                    try rebuildEffectiveLabelProjection(
                        database: database,
                        messageID: messageID.rawValue
                    )
                    #else
                    throw CoreWriteBoundaryError.noCoreWriter(function: #function)
                    #endif
                }
                try insertAudit(
                    database: database,
                    actorID: actor.id,
                    action: "mail_label.user_establish",
                    targetType: "message",
                    targetID: messageID.rawValue,
                    result: try canonicalAuditResult(
                        MailLabelAssignmentAuditResult(
                            addedLabelIDs: assignmentAdded ? [labelID] : [],
                            removedLabelIDs: hadSmartInboxOwnership ? [labelID] : [],
                            ruleID: nil,
                            source: "user"
                        )
                    )
                )
                if hadExclusion {
                    try insertAudit(
                        database: database,
                        actorID: actor.id,
                        action: "mail_label.exclusion_clear",
                        targetType: "message",
                        targetID: messageID.rawValue,
                        result: try canonicalAuditResult(
                            MailLabelExclusionAuditResult(
                                labelID: labelID,
                                source: "user"
                            )
                        )
                    )
                }
            }
        } catch let error as MailLabelValidationError {
            throw error
        } catch let error as PlainpostError {
            throw error
        } catch let error as NodeMailModeStoreError {
            throw error
        } catch {
            throw databaseError(error)
        }
        try? flushAuditOutbox()
        MailStoreChangeSignal.post(scope: .mailbox)
    }

    public func removeUserOrSmartInboxLabel(
        labelID: String,
        from messageID: MessageID,
        actor: Actor
    ) throws {
        try removeUserOrSmartInboxLabel(
            labelID: labelID, from: messageID, actor: actor,
            selectedDirectSource: nil
        )
    }

    public func removeUserOrSmartInboxLabel(
        labelID: String,
        from messageID: MessageID,
        actor: Actor,
        selectedDirectSource: (AccountID, Int64)?
    ) throws {
        guard actor.permissions.addLabels else {
            throw PlainpostError.permissionDenied("Actor is not allowed to modify labels.")
        }
        do {
            try writeMovingLabelsToCore(selectedSource: selectedDirectSource) { database in
                if let (accountID, generation) = selectedDirectSource {
                    try Self.requireSelectedDirectMessage(
                        messageID: messageID, accountID: accountID,
                        generation: generation, seeding: coreMailWriter == nil, database: database
                    )
                }
                _ = try accessibleMailLabel(
                    database: database,
                    labelID: labelID,
                    messageID: messageID.rawValue
                )
                let hadUserOwnership = try labelAssignmentExists(
                    database: database,
                    labelID: labelID,
                    messageID: messageID.rawValue,
                    sourceKind: "user",
                    sourceID: ""
                )
                let hadSmartInboxOwnership = try labelAssignmentExists(
                    database: database,
                    labelID: labelID,
                    messageID: messageID.rawValue,
                    sourceKind: "smartInbox",
                    sourceID: ""
                )
                let hadExclusion = try labelExclusionExists(
                    database: database,
                    labelID: labelID,
                    messageID: messageID.rawValue
                )
                if let coreMailWriter, let batch = try coreBatch(database) {
                    let expected = batch.expectedSource
                    batch.afterCommit {
                        try coreMailWriter.setMessageLabel(messageID: messageID, labelID: labelID, add: false, expectedSource: expected)
                    }
                } else {
                    #if DEBUG
                    try requireSwiftCoreTableWrites()
                    try removeUserOrSmartInboxLabelOwnership(
                        database: database,
                        labelID: labelID,
                        messageID: messageID.rawValue
                    )
                    try rebuildEffectiveLabelProjection(
                        database: database,
                        messageID: messageID.rawValue
                    )
                    #else
                    throw CoreWriteBoundaryError.noCoreWriter(function: #function)
                    #endif
                }
                try insertAudit(
                    database: database,
                    actorID: actor.id,
                    action: "mail_label.user_remove",
                    targetType: "message",
                    targetID: messageID.rawValue,
                    result: try canonicalAuditResult(
                        MailLabelAssignmentAuditResult(
                            addedLabelIDs: [],
                            removedLabelIDs: hadUserOwnership || hadSmartInboxOwnership
                                ? [labelID]
                                : [],
                            ruleID: nil,
                            source: "user"
                        )
                    )
                )
                if hadSmartInboxOwnership, !hadExclusion {
                    try insertAudit(
                        database: database,
                        actorID: actor.id,
                        action: "mail_label.exclusion_create",
                        targetType: "message",
                        targetID: messageID.rawValue,
                        result: try canonicalAuditResult(
                            MailLabelExclusionAuditResult(
                                labelID: labelID,
                                source: "user"
                            )
                        )
                    )
                }
            }
        } catch let error as MailLabelValidationError {
            throw error
        } catch let error as PlainpostError {
            throw error
        } catch let error as NodeMailModeStoreError {
            throw error
        } catch {
            throw databaseError(error)
        }
        try? flushAuditOutbox()
        MailStoreChangeSignal.post(scope: .mailbox)
    }

    public func replaceRuleLabels(
        ruleID: String,
        labelIDs: [String],
        on messageID: MessageID,
        actor: Actor
    ) throws {
        try replaceRuleLabels(
            ruleID: ruleID, labelIDs: labelIDs, on: messageID,
            actor: actor, selectedDirectSource: nil
        )
    }

    public func replaceRuleLabels(
        ruleID: String,
        labelIDs: [String],
        on messageID: MessageID,
        actor: Actor,
        selectedDirectSource: (AccountID, Int64)?
    ) throws {
        guard actor.permissions.addLabels else {
            throw PlainpostError.permissionDenied("Actor is not allowed to modify labels.")
        }
        let ruleID = ruleID.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !ruleID.isEmpty else {
            throw PlainpostError.validationFailed("A rule-owned label assignment requires a rule ID.")
        }
        do {
            try writeMovingLabelsToCore(selectedSource: selectedDirectSource) { database in
                if let (accountID, generation) = selectedDirectSource {
                    try Self.requireSelectedDirectMessage(
                        messageID: messageID, accountID: accountID,
                        generation: generation, seeding: coreMailWriter == nil, database: database
                    )
                }
                var acceptedLabelIDs = Set<String>()
                for labelID in Set(labelIDs).sorted() {
                    do {
                        _ = try accessibleMailLabel(
                            database: database,
                            labelID: labelID,
                            messageID: messageID.rawValue
                        )
                        acceptedLabelIDs.insert(labelID)
                    } catch MailLabelValidationError.unknownLabel {
                        try? insertAudit(
                            database: database,
                            actorID: actor.id,
                            action: "mail_rule.label_missing",
                            targetType: "mail_label",
                            targetID: labelID,
                            result: try canonicalAuditResult(
                                MailLabelRuleDiagnosticAuditResult(
                                    errorClass: "unknownLabel",
                                    labelID: labelID,
                                    ruleID: ruleID,
                                    source: "rule"
                                )
                            )
                        )
                    }
                }
                let existingLabelIDs = try coreReads().labelRows(messageIDs: [messageID], ruleID: ruleID).assignments
                    .map(\.labelID)
                if let batch = try coreBatch(database) {
                    batch.add(.replaceRuleLabels(ruleID: ruleID, messageID: messageID, labelIDs: acceptedLabelIDs.sorted()))
                } else {
                    #if DEBUG
                    try requireSwiftCoreTableWrites()
                    for labelID in existingLabelIDs where !acceptedLabelIDs.contains(labelID) {
                        try database.execute(
                            sql: """
                                DELETE FROM message_label_assignments
                                WHERE message_id = ? AND label_id = ?
                                  AND source_kind = 'rule' AND source_id = ?
                                """,
                            arguments: [messageID.rawValue, labelID, ruleID]
                        )
                    }
                    let now = Date().timeIntervalSince1970
                    for labelID in acceptedLabelIDs.sorted() {
                        try database.execute(
                            sql: """
                                INSERT OR IGNORE INTO message_label_assignments (
                                    message_id, label_id, source_kind, source_id, created_at
                                ) VALUES (?, ?, 'rule', ?, ?)
                                """,
                            arguments: [messageID.rawValue, labelID, ruleID, now]
                        )
                    }
                    #else
                    throw CoreWriteBoundaryError.noCoreWriter(function: #function)
                    #endif
                }
                try rebuildEffectiveLabelProjection(
                    database: database,
                    messageID: messageID.rawValue
                )
                try insertAudit(
                    database: database,
                    actorID: actor.id,
                    action: "mail_label.rule_replace",
                    targetType: "message",
                    targetID: messageID.rawValue,
                    result: try canonicalAuditResult(
                        MailLabelAssignmentAuditResult(
                            addedLabelIDs: acceptedLabelIDs
                                .subtracting(Set(existingLabelIDs))
                                .sorted(),
                            removedLabelIDs: Set(existingLabelIDs)
                                .subtracting(acceptedLabelIDs)
                                .sorted(),
                            ruleID: ruleID,
                            source: "rule"
                        )
                    )
                )
            }
        } catch let error as MailLabelValidationError {
            throw error
        } catch let error as PlainpostError {
            throw error
        } catch let error as NodeMailModeStoreError {
            throw error
        } catch {
            throw databaseError(error)
        }
        try? flushAuditOutbox()
        MailStoreChangeSignal.post(scope: .mailbox)
    }

    public func replaceSmartInboxLabels(
        labelIDs: [String],
        on messageID: MessageID,
        actor: Actor
    ) throws {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        guard actor.permissions.addLabels else {
            throw PlainpostError.permissionDenied("Actor is not allowed to modify labels.")
        }
        do {
            try databasePool.write { database in
                let requestedLabelIDs = Set(labelIDs)
                for labelID in requestedLabelIDs {
                    _ = try accessibleMailLabel(
                        database: database,
                        labelID: labelID,
                        messageID: messageID.rawValue
                    )
                }
                let excludedLabelIDs = Set(try String.fetchAll(
                    database,
                    sql: """
                        SELECT label_id FROM message_label_exclusions
                        WHERE message_id = ?
                        """,
                    arguments: [messageID.rawValue]
                ))
                let acceptedLabelIDs = requestedLabelIDs.subtracting(excludedLabelIDs)
                let existingLabelIDs = try String.fetchAll(
                    database,
                    sql: """
                        SELECT label_id FROM message_label_assignments
                        WHERE message_id = ?
                          AND source_kind = 'smartInbox' AND source_id = ''
                        """,
                    arguments: [messageID.rawValue]
                )
                for labelID in existingLabelIDs where !acceptedLabelIDs.contains(labelID) {
                    try database.execute(
                        sql: """
                            DELETE FROM message_label_assignments
                            WHERE message_id = ? AND label_id = ?
                              AND source_kind = 'smartInbox' AND source_id = ''
                            """,
                        arguments: [messageID.rawValue, labelID]
                    )
                }
                let now = Date().timeIntervalSince1970
                for labelID in acceptedLabelIDs.sorted() {
                    try database.execute(
                        sql: """
                            INSERT OR IGNORE INTO message_label_assignments (
                                message_id, label_id, source_kind, source_id, created_at
                            ) VALUES (?, ?, 'smartInbox', '', ?)
                            """,
                        arguments: [messageID.rawValue, labelID, now]
                    )
                }
                try rebuildEffectiveLabelProjection(
                    database: database,
                    messageID: messageID.rawValue
                )
                try insertAudit(
                    database: database,
                    actorID: actor.id,
                    action: "mail_label.smart_inbox_replace",
                    targetType: "message",
                    targetID: messageID.rawValue,
                    result: try canonicalAuditResult(
                        MailLabelAssignmentAuditResult(
                            addedLabelIDs: acceptedLabelIDs
                                .subtracting(Set(existingLabelIDs))
                                .sorted(),
                            removedLabelIDs: Set(existingLabelIDs)
                                .subtracting(acceptedLabelIDs)
                                .sorted(),
                            ruleID: nil,
                            source: "smartInbox"
                        )
                    )
                )
            }
        } catch let error as MailLabelValidationError {
            throw error
        } catch let error as PlainpostError {
            throw error
        } catch {
            throw databaseError(error)
        }
        try? flushAuditOutbox()
        MailStoreChangeSignal.post(scope: .mailbox)
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    #if DEBUG
    @discardableResult
    private func addUserLabelOwnership(
        database: Database,
        labelID: String,
        messageID: String
    ) throws -> Bool {
        try database.execute(
            sql: """
                DELETE FROM message_label_exclusions
                WHERE message_id = ? AND label_id = ?
                """,
            arguments: [messageID, labelID]
        )
        try database.execute(
            sql: """
                INSERT OR IGNORE INTO message_label_assignments (
                    message_id, label_id, source_kind, source_id, created_at
                ) VALUES (?, ?, 'user', '', ?)
                """,
            arguments: [messageID, labelID, Date().timeIntervalSince1970]
        )
        return database.changesCount == 1
    }
    #endif

    #if DEBUG
    private func removeUserOrSmartInboxLabelOwnership(
        database: Database,
        labelID: String,
        messageID: String
    ) throws {
        let smartInboxOwned = try Bool.fetchOne(
            database,
            sql: """
                SELECT EXISTS(
                    SELECT 1 FROM message_label_assignments
                    WHERE message_id = ? AND label_id = ?
                      AND source_kind = 'smartInbox' AND source_id = ''
                )
                """,
            arguments: [messageID, labelID]
        ) ?? false
        try database.execute(
            sql: """
                DELETE FROM message_label_assignments
                WHERE message_id = ? AND label_id = ?
                  AND source_kind IN ('user', 'smartInbox')
                """,
            arguments: [messageID, labelID]
        )
        if smartInboxOwned {
            try database.execute(
                sql: """
                    INSERT OR IGNORE INTO message_label_exclusions (
                        message_id, label_id, created_at
                    ) VALUES (?, ?, ?)
                    """,
                arguments: [messageID, labelID, Date().timeIntervalSince1970]
            )
        }
    }
    #endif

    #if DEBUG
    private func resolveOrCreateLegacyMailLabel(
        database: Database,
        validatedTitle: MailLabelDefinition,
        accountID: String?,
        actorID: String
    ) throws -> String {
        if let existingID = try String.fetchOne(
            database,
            sql: """
                SELECT id
                FROM mail_labels
                WHERE normalized_title = ?
                  AND (
                    scope_account_id IS NULL
                    OR scope_account_id = ?
                  )
                ORDER BY CASE WHEN scope_account_id IS NULL THEN 0 ELSE 1 END, id
                LIMIT 1
                """,
            arguments: [validatedTitle.normalizedTitle, accountID]
        ) {
            return existingID
        }

        let normalizedTitleExists = try Bool.fetchOne(
            database,
            sql: """
                SELECT EXISTS(
                    SELECT 1 FROM mail_labels WHERE normalized_title = ?
                )
                """,
            arguments: [validatedTitle.normalizedTitle]
        ) ?? false
        let scopeAccountID: String?
        if normalizedTitleExists {
            guard let accountID else {
                throw MailLabelValidationError.duplicateEffectiveTitle
            }
            scopeAccountID = accountID
        } else {
            scopeAccountID = nil
        }
        let id = UUID().uuidString.lowercased()
        let now = Date().timeIntervalSince1970
        try database.execute(
            sql: """
                INSERT INTO mail_labels (
                    id, title, normalized_title, description, smart_inbox_enabled,
                    scope_account_id, created_at, updated_at
                ) VALUES (?, ?, ?, '', 0, ?, ?, ?)
                """,
            arguments: [
                id, validatedTitle.title, validatedTitle.normalizedTitle,
                scopeAccountID, now, now,
            ]
        )
        try insertAudit(
            database: database,
            actorID: actorID,
            action: "mail_label.create",
            targetType: "mail_label",
            targetID: id,
            result: try canonicalAuditResult(
                MailLabelDefinitionAuditResult(
                    isSmartInboxEnabled: false,
                    labelID: id,
                    scope: scopeAccountID
                        .map { auditScope(MailLabelScope.account(AccountID($0))) }
                        ?? auditScope(MailLabelScope.allAccounts),
                    title: validatedTitle.title
                )
            )
        )
        return id
    }
    #endif

    #if DEBUG
    private func importUserVisibleLabels(
        _ titles: [String],
        database: Database,
        messageID: String,
        accountID: String?,
        actorID: String
    ) throws {
        guard !titles.isEmpty else { return }
        for rawTitle in titles {
            let title = rawTitle.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !title.isEmpty else { continue }
            let validatedTitle = try MailLabelDefinition.validated(
                title: title,
                description: "",
                isSmartInboxEnabled: false,
                scope: .allAccounts
            )
            let labelID = try resolveOrCreateLegacyMailLabel(
                database: database,
                validatedTitle: validatedTitle,
                accountID: accountID,
                actorID: actorID
            )
            if try addUserLabelOwnership(
                database: database,
                labelID: labelID,
                messageID: messageID
            ) {
                try insertAudit(
                    database: database,
                    actorID: actorID,
                    action: "label.add",
                    targetType: "message",
                    targetID: messageID,
                    result: try canonicalAuditResult(
                        MailLabelAssignmentAuditResult(
                            addedLabelIDs: [labelID],
                            removedLabelIDs: [],
                            ruleID: nil,
                            source: "user"
                        )
                    )
                )
            }
        }
        try rebuildEffectiveLabelProjection(database: database, messageID: messageID)
    }
    #endif

    func rebuildEffectiveLabelProjection(database: Database, labelID: String) throws {
        try rebuildEffectiveLabelProjections(database: database, messageIDs: labelMessageIDs(labelID: labelID))
    }

    func rebuildEffectiveLabelProjections(
        database: Database,
        messageIDs: [String]
    ) throws {
        for messageID in messageIDs {
            try rebuildEffectiveLabelProjection(database: database, messageID: messageID)
        }
    }

    private func rebuildEffectiveLabelProjection(
        database: Database,
        messageID: String
    ) throws {
        // In a core write the core rebuilds every message its label ops touch (P4-f1b).
        if openCoreBatch(database) != nil { return }
        #if DEBUG
        try requireSwiftCoreTableWrites()
        let titles = try String.fetchAll(
            database,
            sql: """
                SELECT DISTINCT labels.title
                FROM message_label_assignments assignments
                JOIN mail_labels labels ON labels.id = assignments.label_id
                WHERE assignments.message_id = ?
                ORDER BY labels.normalized_title ASC, labels.id ASC
                """,
            arguments: [messageID]
        )
        try database.execute(
            sql: "UPDATE messages SET labels_json = ? WHERE id = ?",
            arguments: [labelsJSON(titles), messageID]
        )
        try Self.refreshSearchProjectionIfIndexable(
            messageID: MessageID(messageID),
            database: database
        )        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    // MARK: - Mail rules (the core's definitions; phase 6 plan, decision 14, P6-u3)

    /// The rules the core stores (`core_mail_rules`, `mail_rule.v1` records), as this device reads them.
    struct CoreMailRules {
        /// The readable rules of accounts this device has (and every account's), in the list's order: all-accounts
        /// rules first, then by name, then ID. Each names every label its record names, this device's or not.
        var rules: [MailRule]
        /// Records this build can't read (a newer Plainpost's form), by ID with their bytes: listed nowhere, never
        /// edited here, deletable.
        var unreadable: [String: Data]
        /// Rules for an account this device doesn't have: the core keeps them (and never applies them here), the
        /// lists hide them.
        var absentAccount: Int
    }

    /// The core's rules (`Definitions{mailRules}`), sorted for the lists.
    func coreMailRules() throws -> CoreMailRules {
        let records = try definitions([.mailRules]).mailRules ?? []
        let accounts = Set(try readAccounts().map(\.id.rawValue))
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys, .withoutEscapingSlashes]
        var result = CoreMailRules(rules: [], unreadable: [:], absentAccount: 0)
        for record in records {
            let data = try encoder.encode(record)
            guard let rule = try? MailRuleRecordV1.decode(data) else {
                result.unreadable[record.id] = data
                continue
            }
            if case .account(let accountID) = rule.scope, !accounts.contains(accountID.rawValue) {
                result.absentAccount += 1
                continue
            }
            result.rules.append(rule)
        }
        result.rules.sort { lhs, rhs in
            let lhsAll = lhs.scope == .allAccounts, rhsAll = rhs.scope == .allAccounts
            if lhsAll != rhsAll { return lhsAll }
            let byName = Self.nocaseCompare(lhs.name, rhs.name)
            if byName != .orderedSame { return byName == .orderedAscending }
            return lhs.id < rhs.id
        }
        return result
    }

    /// SQLite's `COLLATE NOCASE`: ASCII letters folded, everything else by bytes.
    private static func nocaseCompare(_ lhs: String, _ rhs: String) -> ComparisonResult {
        func folded(_ text: String) -> [UInt8] {
            text.utf8.map { $0 >= 65 && $0 <= 90 ? $0 + 32 : $0 }
        }
        let l = folded(lhs), r = folded(rhs)
        if l == r { return .orderedSame }
        return l.lexicographicallyPrecedes(r) ? .orderedAscending : .orderedDescending
    }

    /// `rules` with only the labels this device has that fit each rule's scope, as a rule runs here; the others
    /// (`unresolvedLabelIDsByRule`) stay on the stored record for the devices that have them.
    func resolvingRuleLabels(_ rules: [MailRule]) throws -> [MailRule] {
        let named = Set(rules.flatMap(\.labelIDs))
        guard !named.isEmpty else { return rules }
        let scopes: [String: String?] = Dictionary(
            try coreReads().labels(ids: named.sorted()).map { ($0.id, $0.scopeAccountID) }, uniquingKeysWith: { first, _ in first }
        )
        return rules.map { rule in
            var resolved = rule
            resolved.labelIDs = rule.labelIDs.filter { Self.labelFits(scopes[$0], rule: rule.scope) }
            return resolved
        }
    }

    /// Whether a label here (its scope account, nil for every account; absent: not here) fits a rule's scope.
    private static func labelFits(_ labelScope: String??, rule scope: MailRuleScope) -> Bool {
        guard let labelAccountID = labelScope else { return false }
        switch scope {
        case .allAccounts: return labelAccountID == nil
        case .account(let accountID): return labelAccountID == nil || labelAccountID == accountID.rawValue
        }
    }

    /// The rules that run for `accountID` (every rule when nil), each with the labels this device applies.
    public func mailRules(effectiveFor accountID: AccountID?) throws -> [MailRule] {
        var rules = try coreMailRules().rules
        if let accountID {
            rules = rules.filter { $0.scope == .allAccounts || $0.scope == .account(accountID) }
        }
        return try resolvingRuleLabels(rules)
    }

    public func mailRule(id: String) throws -> MailRule? {
        guard let rule = try coreMailRules().rules.first(where: { $0.id == id }) else { return nil }
        return try resolvingRuleLabels([rule]).first
    }

    /// Every rule, each with every label it names: the labels this device has and those it
    /// keeps aside for other devices. Block and Unblock compare rules this way, so a rule
    /// with another device's label is never taken for a plain block rule (merged away or
    /// deleted by Unblock).
    public func mailRulesNamingEveryLabel() throws -> [MailRule] {
        try coreMailRules().rules
    }

    /// Labels the rule names that this device doesn't have.
    public func unresolvedLabelIDs(ruleID: String) throws -> [String] {
        try unresolvedLabelIDsByRule()[ruleID] ?? []
    }

    /// Every rule's labels that this device doesn't have, for the rules list's notes.
    public func unresolvedLabelIDsByRule() throws -> [String: [String]] {
        let named = try coreMailRules().rules
        let resolved = Dictionary(try resolvingRuleLabels(named).map { ($0.id, Set($0.labelIDs)) }, uniquingKeysWith: { first, _ in first })
        var result: [String: [String]] = [:]
        for rule in named {
            let missing = rule.labelIDs.filter { !(resolved[rule.id] ?? []).contains($0) }.sorted()
            if !missing.isEmpty { result[rule.id] = missing }
        }
        return result
    }

    /// Rules stored in a form this version can't read (made by a newer Plainpost): they can be deleted, not edited.
    public func readOnlyMailRuleIDs() throws -> Set<String> {
        Set(try coreMailRules().unreadable.keys)
    }

    /// Rules this device can't use: made by a newer Plainpost, or for an account that isn't here.
    public func parkedMailRuleCounts() throws -> (undecodable: Int, unknownAccount: Int) {
        let stored = try coreMailRules()
        return (stored.unreadable.count, stored.absentAccount)
    }

    /// A rule record this version can't read, as the core stores it.
    public func parkedMailRulePayload(ruleID: String) throws -> Data? {
        try coreMailRules().unreadable[ruleID]
    }

    /// Every rule's Node status this device can read, by rule ID (`mail_rule_status.v1`, the core's).
    public func mailRuleNodeStatuses() throws -> [String: MailRuleNodeStatusV1] {
        var statuses: [String: MailRuleNodeStatusV1] = [:]
        for stored in try definitions([.mailRuleStatuses]).mailRuleStatuses ?? [] {
            guard let payload = stored.payloadJSON, let status = try? MailRuleNodeStatusV1.decode(Data(payload.utf8)) else {
                continue
            }
            statuses[stored.ruleID] = status
        }
        return statuses
    }

    public func mailRuleNodeStatus(ruleID: String) throws -> MailRuleNodeStatusV1? {
        try mailRuleNodeStatuses()[ruleID]
    }

    /// Saves a rule made on this device (`PutMailRule`); the core queues it for the Sync Node. Every label it names
    /// must be here and fit its scope; the labels the stored rule keeps aside for other devices stay on it.
    public func saveMailRule(_ rule: MailRule) throws {
        let validated = try MailRule.validated(
            id: rule.id,
            name: rule.name,
            isEnabled: rule.isEnabled,
            scope: rule.scope,
            conditions: rule.conditions,
            actions: rule.actions,
            labelIDs: rule.labelIDs,
            createdAt: rule.createdAt,
            updatedAt: rule.updatedAt
        )
        do {
            let stored = try coreMailRules()
            guard stored.unreadable[validated.id] == nil else { throw MailRuleSyncError.madeOnNewerVersion }
            // The labels are the core's (their committed rows).
            let labelScopes: [String: String?] = validated.labelIDs.isEmpty ? [:] : Dictionary(
                try coreReads().labels(ids: validated.labelIDs).map { ($0.id, $0.scopeAccountID) },
                uniquingKeysWith: { first, _ in first }
            )
            for labelID in validated.labelIDs {
                guard let labelAccountID = labelScopes[labelID] else { throw MailLabelValidationError.unknownLabel }
                guard Self.labelFits(.some(labelAccountID), rule: validated.scope) else {
                    throw MailLabelValidationError.outOfScopeLabel
                }
            }
            let previous = stored.rules.first { $0.id == validated.id }
            let applied = try previous.map { try resolvingRuleLabels([$0])[0].labelIDs } ?? []
            let keptAside = (previous?.labelIDs ?? []).filter { !applied.contains($0) }
            let record = try Self.mailRuleRecord(validated, extraLabelIDs: keptAside)
            try writeMovingLabelsToCore { database in
                try removeRuleLabelAssignments(
                    ruleID: validated.id, labelIDs: Set(applied).subtracting(validated.labelIDs).sorted(),
                    database: database, actorID: "local-user"
                )
                try Self.queueDefinitionOps([.putMailRule(.init(rule: record))], database: database)
            }
        } catch let error as MailLabelValidationError {
            throw error
        } catch let error as MailRuleSyncError {
            throw error
        } catch let error as MailRuleValidationError {
            throw error
        } catch {
            throw databaseError(error)
        }
        try? flushAuditOutbox()
        MailStoreChangeSignal.post(scope: .all)
    }

    /// `rule` as the core's `mail_rule.v1` record, with `extraLabelIDs` (labels kept aside for other devices).
    static func mailRuleRecord(_ rule: MailRule, extraLabelIDs: [String] = []) throws -> CoreAPIV1.MailRuleRecord {
        try JSONDecoder().decode(CoreAPIV1.MailRuleRecord.self, from: MailRuleRecordV1.encode(rule, extraLabelIDs: extraLabelIDs))
    }

    /// The rule's labels that it no longer applies come off the messages it put them on, with an audit row each.
    /// Inside a `writeMovingLabelsToCore` transaction.
    private func removeRuleLabelAssignments(ruleID: String, labelIDs: [String], database: Database, actorID: String) throws {
        guard !labelIDs.isEmpty else { return }
        var affectedMessageIDs = Set<String>()
        let batch = try coreBatch(database)
        if let batch { batch.add(.dropRuleLabels(ruleID: ruleID, labelIDs: labelIDs)) }
        for labelID in labelIDs {
            let removedMessageIDs = try coreReads().labelRows(labelID: labelID, ruleID: ruleID).assignments.map(\.messageID)
            affectedMessageIDs.formUnion(removedMessageIDs)
            if batch == nil {
                #if DEBUG
                try requireSwiftCoreTableWrites()
                try database.execute(
                    sql: """
                        DELETE FROM message_label_assignments
                        WHERE label_id = ? AND source_kind = 'rule' AND source_id = ?
                        """,
                    arguments: [labelID, ruleID]
                )
                #else
                throw CoreWriteBoundaryError.noCoreWriter(function: #function)
                #endif
            }
            for messageID in removedMessageIDs {
                try insertMailRuleLabelAssignmentRemovalAudit(
                    database: database, actorID: actorID, ruleID: ruleID, labelID: labelID, messageID: messageID
                )
            }
        }
        try rebuildEffectiveLabelProjections(database: database, messageIDs: affectedMessageIDs.sorted())
    }

    /// Turns a rule on or off. Turning on a rule with nothing to do throws (labels another device has count: the
    /// rule does something there); a rule this version can't read can't be changed.
    public func setMailRuleEnabled(id: String, isEnabled: Bool) throws {
        do {
            let stored = try coreMailRules()
            guard stored.unreadable[id] == nil else { throw MailRuleSyncError.madeOnNewerVersion }
            guard var rule = stored.rules.first(where: { $0.id == id }) else { return }
            if isEnabled, rule.actions.isEmpty, rule.labelIDs.isEmpty { throw MailRuleValidationError.missingActions }
            rule.isEnabled = isEnabled
            rule.updatedAt = Date()
            try writeDefinitions([.putMailRule(.init(rule: Self.mailRuleRecord(rule)))])
        } catch let error as MailRuleValidationError {
            throw error
        } catch let error as MailRuleSyncError {
            throw error
        } catch {
            throw databaseError(error)
        }
        MailStoreChangeSignal.post(scope: .all)
    }

    /// Deletes a rule (`DeleteMailRule`, queued for the Sync Node) and the labels it put on messages.
    public func deleteMailRule(id: String) throws {
        do {
            let stored = try coreMailRules()
            let rule = stored.rules.first { $0.id == id }
            guard rule != nil || stored.unreadable[id] != nil else { return }
            try writeMovingLabelsToCore { database in
                try removeMailRuleSideEffects(id: id, scope: rule?.scope, database: database, actorID: "local-user")
                try Self.queueDefinitionOps([.deleteMailRule(.init(ruleID: id))], database: database)
            }
        } catch {
            throw databaseError(error)
        }
        try? flushAuditOutbox()
        MailStoreChangeSignal.post(scope: .all)
    }

    /// The Swift half of a rule's delete, in `database`'s transaction: the labels it put on messages go (the core's
    /// `dropRuleLabels`), with their audit rows and the rule's delete audit.
    private func removeMailRuleSideEffects(id: String, scope: MailRuleScope?, database: Database, actorID: String) throws {
        let auditOwnership: OwnershipClassification = switch scope {
        case .account(let accountID): .account(accountID.rawValue)
        default: .init(kind: .shared, owner: nil)
        }
        let assignmentRows = try coreReads().labelRows(ruleID: id).assignments
        let messageIDs = Set(assignmentRows.map(\.messageID)).sorted()
        if let batch = try coreBatch(database) {
            if !assignmentRows.isEmpty { batch.add(.dropRuleLabels(ruleID: id, labelIDs: nil)) }
        } else if !assignmentRows.isEmpty {
            #if DEBUG
            try requireSwiftCoreTableWrites()
            try database.execute(
                sql: "DELETE FROM message_label_assignments WHERE source_kind = 'rule' AND source_id = ?",
                arguments: [id]
            )
            #else
            throw CoreWriteBoundaryError.noCoreWriter(function: #function)
            #endif
        }
        for row in assignmentRows {
            try insertMailRuleLabelAssignmentRemovalAudit(
                database: database, actorID: actorID, ruleID: id, labelID: row.labelID, messageID: row.messageID
            )
        }
        try rebuildEffectiveLabelProjections(database: database, messageIDs: messageIDs)
        try insertAudit(
            database: database,
            actorID: actorID,
            action: "mail_rule.delete",
            targetType: "mail_rule",
            targetID: id,
            ownership: auditOwnership
        )
    }

    private func recordMailRuleDiagnostic(action: String, targetID: String) throws {
        try databasePool.write { database in
            try insertAudit(
                database: database,
                actorID: "mail-rule-engine",
                action: action,
                targetType: "mail_rule",
                targetID: targetID
            )
        }
        try? flushAuditOutbox()
    }

    private func insertMailRuleLabelAssignmentRemovalAudit(
        database: Database,
        actorID: String,
        ruleID: String,
        labelID: String,
        messageID: String
    ) throws {
        try insertAudit(
            database: database,
            actorID: actorID,
            action: "mail_rule.label_assignment_removed",
            targetType: "message_label_assignment",
            targetID: "\(messageID):\(labelID):rule:\(ruleID)",
            result: try canonicalAuditResult(
                MailLabelAssignmentAuditResult(
                    addedLabelIDs: [],
                    removedLabelIDs: [labelID],
                    ruleID: ruleID,
                    source: "rule"
                )
            )
        )
    }

    // MARK: - Sync preferences and persisted progress

    public func recordCachedUID(
        accountID: AccountID,
        mailboxPath: String,
        uidValidity: Int,
        uid: Int,
        messageID: MessageID
    ) throws {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        try databasePool.write { database in
            let displacedMessageID = try String.fetchOne(
                database,
                sql: """
                    SELECT message_id FROM mailbox_messages
                    WHERE account_id = ? AND mailbox_path = ?
                      AND uid_validity = ? AND uid = ?
                    """,
                arguments: [accountID.rawValue, mailboxPath, uidValidity, uid]
            )
            try database.execute(
                sql: """
                    INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id)
                    VALUES (?, ?, ?, ?, ?)
                    ON CONFLICT(account_id, mailbox_path, uid_validity, uid)
                    DO UPDATE SET message_id = excluded.message_id
                """,
                arguments: [accountID.rawValue, mailboxPath, uidValidity, uid, messageID.rawValue]
            )
            let affectedMessageIDs = Set([displacedMessageID, messageID.rawValue].compactMap { $0 })
            for affectedMessageID in affectedMessageIDs.sorted() {
                try Self.refreshSearchProjectionIfIndexable(
                    messageID: MessageID(affectedMessageID),
                    database: database
                )
            }
        }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    public func recordMailboxSyncProgress(
        accountID: AccountID,
        mailboxPath: String,
        phase: String,
        downloaded: Int,
        estimatedTotal: Int,
        complete: Bool,
        error: String?
    ) throws {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        try execute(
            """
            INSERT INTO mailbox_sync_state (
                account_id, mailbox_path, phase, downloaded_count, estimated_total, complete, last_error, updated_at
            ) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
            ON CONFLICT(account_id, mailbox_path) DO UPDATE SET
                phase = excluded.phase, downloaded_count = excluded.downloaded_count,
                estimated_total = excluded.estimated_total, complete = excluded.complete,
                last_error = excluded.last_error, updated_at = excluded.updated_at
            """,
            [accountID.rawValue, mailboxPath, phase, String(downloaded), String(estimatedTotal),
             complete ? "1" : "0", error, String(Date().timeIntervalSince1970)]
        )
        let updateStride = max(1, estimatedTotal / 20)
        if complete || downloaded.isMultiple(of: updateStride) {
            MailStoreChangeSignal.post(scope: .operations)
        }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    public func saveSyncPreferences(_ preferences: MailSyncPreferences) throws {
        if let coreMailWriter {
            // The core reads these when it syncs, and owns them (P4-f1b).
            try coreMailWriter.saveSyncPreferences(preferences)
            MailStoreChangeSignal.post(scope: .accounts)
            return
        }
        #if DEBUG
        try requireSwiftCoreTableWrites()
        try execute(
            """
            INSERT INTO sync_preferences (account_id, download_complete_history, recent_message_limit, real_time_monitoring_enabled)
            VALUES (?, ?, ?, ?)
            ON CONFLICT(account_id) DO UPDATE SET
                download_complete_history = excluded.download_complete_history,
                recent_message_limit = excluded.recent_message_limit,
                real_time_monitoring_enabled = excluded.real_time_monitoring_enabled
            """,
            [preferences.accountID.rawValue, preferences.downloadCompleteHistory ? "1" : "0",
             String(preferences.recentMessageLimit), preferences.realTimeMonitoringEnabled ? "1" : "0"]
        )
        MailStoreChangeSignal.post(scope: .accounts)
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    public func saveMailboxSyncPreference(_ preference: MailboxSyncPreference) throws {
        if let coreMailWriter {
            try coreMailWriter.saveMailboxSyncPreference(preference)
            MailStoreChangeSignal.post(scope: .accounts)
            return
        }
        #if DEBUG
        try requireSwiftCoreTableWrites()
        try execute(
            """
            INSERT INTO mailbox_sync_preferences (account_id, mailbox_path, mode) VALUES (?, ?, ?)
            ON CONFLICT(account_id, mailbox_path) DO UPDATE SET mode = excluded.mode
            """,
            [preference.accountID.rawValue, preference.mailboxPath, preference.mode.rawValue]
        )
        MailStoreChangeSignal.post(scope: .accounts)
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// The whole-text phrase search (Ask Mail's `searchMessages`), through the core's `KnowledgeSearch` (P5-S2a).
    public func searchMessages(_ query: String, limit: Int = 100) throws -> [MessageID] {
        try CoreMailKnowledgeSearch.phrase(query, limit: limit, client: coreReads())
    }

    /// Ask Mail's lexical retrieval, through the core's `KnowledgeSearch` (P5-S2a): the natural-language query,
    /// filters, account and active conversation, ranked as Swift's FTS query was (knowledge-v1).
    public func rankedMailSearch(_ query: MailKnowledgeQuery) throws -> [RankedMailKnowledgeCandidate] {
        try CoreMailKnowledgeSearch.ranked(query, client: coreReads())
    }

    public func storedMailEmbeddingChunks(
        providerID: String,
        modelID: String
    ) throws -> [StoredMailEmbeddingChunk] {
        try databasePool.read { database in
            try Row.fetchAll(
                database,
                sql: """
                    SELECT message_id, provider_id, model_id, content_fingerprint, ordinal,
                        chunk_text, dimensions, vector, updated_at
                    FROM mail_embedding_chunks
                    WHERE provider_id = ? AND model_id = ?
                    ORDER BY message_id, ordinal
                    """,
                arguments: [providerID, modelID]
            ).compactMap { row in
                let data: Data = row["vector"]
                let dimensions: Int = row["dimensions"]
                let vector = Self.decodeEmbeddingVector(data, dimensions: dimensions)
                guard vector.count == dimensions else { return nil }
                return StoredMailEmbeddingChunk(
                    messageID: MessageID(row["message_id"]),
                    providerID: row["provider_id"],
                    modelID: row["model_id"],
                    contentFingerprint: row["content_fingerprint"],
                    ordinal: row["ordinal"],
                    text: row["chunk_text"],
                    vector: vector,
                    updatedAt: Date(timeIntervalSince1970: row["updated_at"])
                )
            }
        }
    }

    public func replaceMailEmbeddingChunks(
        messageID: MessageID,
        providerID: String,
        modelID: String,
        contentFingerprint: String,
        chunks: [StoredMailEmbeddingChunk]
    ) throws {
        try databasePool.write { database in
            try database.execute(
                sql: "DELETE FROM mail_embedding_chunks WHERE message_id = ? AND provider_id = ? AND model_id = ?",
                arguments: [messageID.rawValue, providerID, modelID]
            )
            for chunk in chunks {
                let vector = Self.encodeEmbeddingVector(chunk.vector)
                try database.execute(
                    sql: """
                        INSERT INTO mail_embedding_chunks (
                            message_id, provider_id, model_id, content_fingerprint, ordinal,
                            chunk_text, dimensions, vector, updated_at
                        ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
                        """,
                    arguments: [
                        messageID.rawValue, providerID, modelID, contentFingerprint, chunk.ordinal,
                        chunk.text, chunk.vector.count, vector, chunk.updatedAt.timeIntervalSince1970
                    ]
                )
            }
        }
    }

    private static func encodeEmbeddingVector(_ vector: [Double]) -> Data {
        vector.map(Float32.init).withUnsafeBytes { Data($0) }
    }

    private static func decodeEmbeddingVector(_ data: Data, dimensions: Int) -> [Double] {
        guard dimensions >= 0, data.count == dimensions * MemoryLayout<Float32>.stride else { return [] }
        return data.withUnsafeBytes { rawBuffer in
            Array(rawBuffer.bindMemory(to: Float32.self)).map(Double.init)
        }
    }

    private static func reconcileOwnershipV46(_ database: Database) throws {
        for row in try Row.fetchAll(database, sql: "SELECT id, payload_json, owner_account_id, ownership_kind FROM drafts") {
            let id: String = row["id"]
            let derived: OwnershipClassification?
            do {
                let draft = try JSONDecoder().decode(Draft.self, from: Data((row["payload_json"] as String).utf8))
                derived = .account(draft.accountID.rawValue)
            } catch {
                derived = nil
            }
            let resolved = try validateStoredOwnership(
                table: "drafts", identity: id, storedOwner: row["owner_account_id"],
                storedKindRaw: row["ownership_kind"], derived: derived
            )
            try database.execute(
                sql: "UPDATE drafts SET owner_account_id = ?, ownership_kind = ? WHERE id = ?",
                arguments: [resolved.owner, resolved.kind.rawValue, id]
            )
        }

        for row in try Row.fetchAll(database, sql: "SELECT id, kind, payload_json, owner_account_id, ownership_kind FROM durable_jobs") {
            let id: String = row["id"]
            let kindRaw: String = row["kind"]
            let storedOwner: String? = row["owner_account_id"]
            let storedKindRaw: String = row["ownership_kind"]
            let storedKind = PersistedOwnershipKind(rawValue: storedKindRaw)
            let migrationExplicit = storedKind.flatMap { kind -> OwnershipClassification? in
                guard storedOwner != nil || kind != .ambiguous else { return nil }
                return OwnershipClassification(kind: kind, owner: storedOwner)
            }
            let derived: OwnershipClassification?
            if let kind = PlainpostOperationKind(rawValue: kindRaw) {
                do {
                    derived = try operationOwnership(
                        kind: kind,
                        payloadJSON: row["payload_json"],
                        database: database,
                        resolutionMode: .migration(explicit: migrationExplicit)
                    )
                } catch {
                    if storedOwner != nil || storedKindRaw != PersistedOwnershipKind.ambiguous.rawValue {
                        throw PlainpostError.validationFailed(
                            "durable_jobs \(id) has an explicit descriptor but its typed payload cannot be decoded."
                        )
                    }
                    derived = nil
                }
            } else {
                if storedOwner != nil || storedKindRaw != PersistedOwnershipKind.ambiguous.rawValue {
                    throw PlainpostError.validationFailed(
                        "durable_jobs \(id) has an explicit descriptor but an unknown operation kind."
                    )
                }
                derived = nil
            }
            let resolved = try validateStoredOwnership(
                table: "durable_jobs", identity: id, storedOwner: storedOwner,
                storedKindRaw: storedKindRaw, derived: derived
            )
            try database.execute(
                sql: "UPDATE durable_jobs SET owner_account_id = ?, ownership_kind = ? WHERE id = ?",
                arguments: [resolved.owner, resolved.kind.rawValue, id]
            )
        }

        for row in try Row.fetchAll(database, sql: "SELECT id, payload_json, owner_account_id, ownership_kind FROM send_requests") {
            let id: String = row["id"]
            let derived: OwnershipClassification?
            do {
                let request = try JSONDecoder().decode(
                    SendRequest.self,
                    from: Data((row["payload_json"] as String).utf8)
                )
                derived = .account(try String.fetchOne(
                    database,
                    sql: "SELECT owner_account_id FROM drafts WHERE id = ?",
                    arguments: [request.draftID.rawValue]
                ))
            } catch {
                derived = nil
            }
            let resolved = try validateStoredOwnership(
                table: "send_requests", identity: id, storedOwner: row["owner_account_id"],
                storedKindRaw: row["ownership_kind"], derived: derived
            )
            try database.execute(
                sql: "UPDATE send_requests SET owner_account_id = ?, ownership_kind = ? WHERE id = ?",
                arguments: [resolved.owner, resolved.kind.rawValue, id]
            )
        }

        struct ScheduledAccountPayload: Decodable { let accountID: AccountID }
        for row in try Row.fetchAll(database, sql: "SELECT id, payload_json, owner_account_id, ownership_kind FROM operation_schedules") {
            let id: String = row["id"]
            let derived: ScheduledAccountPayload?
            do {
                derived = try JSONDecoder().decode(
                    ScheduledAccountPayload.self,
                    from: Data((row["payload_json"] as String).utf8)
                )
            } catch {
                derived = nil
            }
            let resolved = try validateStoredOwnership(
                table: "operation_schedules", identity: id, storedOwner: row["owner_account_id"],
                storedKindRaw: row["ownership_kind"],
                derived: derived.map { .account($0.accountID.rawValue) }
            )
            try database.execute(
                sql: "UPDATE operation_schedules SET owner_account_id = ?, ownership_kind = ? WHERE id = ?",
                arguments: [resolved.owner, resolved.kind.rawValue, id]
            )
        }

        for row in try Row.fetchAll(
            database,
            sql: "SELECT id, kind, record_id, owner_account_id, ownership_kind FROM durable_operation_artifacts"
        ) {
            let id: String = row["id"]
            let kind: String = row["kind"]
            let recordID: String = row["record_id"]
            let linkedRows = try Row.fetchAll(
                database,
                sql: """
                    SELECT owner_account_id, ownership_kind
                    FROM durable_jobs
                    WHERE result_artifact_id = ?
                    """,
                arguments: [id]
            )
            let linkedDescriptors = Set(linkedRows.map { linkedRow in
                "\(linkedRow["ownership_kind"] as String)|\((linkedRow["owner_account_id"] as String?) ?? "")"
            })
            guard linkedDescriptors.count <= 1 else {
                throw PlainpostError.validationFailed("durable_operation_artifacts \(id) has conflicting linked jobs.")
            }
            let linked: OwnershipClassification? = try linkedRows.first.map { linkedRow in
                guard let kind = PersistedOwnershipKind(rawValue: linkedRow["ownership_kind"] as String) else {
                    throw PlainpostError.validationFailed("durable_jobs linked to \(id) has invalid ownership.")
                }
                return OwnershipClassification(kind: kind, owner: linkedRow["owner_account_id"])
            }
            let recordOwner = try artifactRecordOwnership(
                kind: kind,
                recordID: recordID,
                database: database
            )
            let resolved = try validateStoredArtifactOwnership(
                identity: id,
                storedOwner: row["owner_account_id"],
                storedKindRaw: row["ownership_kind"],
                authoritative: linked ?? recordOwner
            )
            try database.execute(
                sql: "UPDATE durable_operation_artifacts SET owner_account_id = ?, ownership_kind = ? WHERE id = ?",
                arguments: [resolved.owner, resolved.kind.rawValue, id]
            )
        }

        let relationalTables: [(String, String, String)] = [
            ("device_send_reviews", "review_id", "SELECT drafts.owner_account_id FROM drafts WHERE drafts.id = device_send_reviews.draft_id"),
        ]
        for (table, key, ownerSQL) in relationalTables {
            let rows = try Row.fetchAll(
                database,
                sql: "SELECT \(key) row_key, owner_account_id, ownership_kind, (\(ownerSQL)) derived_owner FROM \(table)"
            )
            for row in rows {
                let identity: String = row["row_key"]
                let derivedOwner: String? = row["derived_owner"]
                let resolved = try validateStoredOwnership(
                    table: table, identity: identity, storedOwner: row["owner_account_id"],
                    storedKindRaw: row["ownership_kind"], derived: derivedOwner.map(OwnershipClassification.account)
                )
                try database.execute(
                    sql: "UPDATE \(table) SET owner_account_id = ?, ownership_kind = ? WHERE \(key) = ?",
                    arguments: [resolved.owner, resolved.kind.rawValue, identity]
                )
            }
        }

        for row in try Row.fetchAll(
            database,
            sql: "SELECT id, action, target_type, target_id, owner_account_id, ownership_kind FROM audit_entries"
        ) {
            let id: String = row["id"]
            let action: String = row["action"]
            let targetType: String = row["target_type"]
            let targetID: String = row["target_id"]
            let derived = try auditOwnership(
                action: action, targetType: targetType, targetID: targetID, database: database
            )
            let resolved = try validateStoredOwnership(
                table: "audit_entries", identity: id, storedOwner: row["owner_account_id"],
                storedKindRaw: row["ownership_kind"], derived: derived
            )
            try database.execute(
                sql: "UPDATE audit_entries SET owner_account_id = ?, ownership_kind = ? WHERE id = ?",
                arguments: [resolved.owner, resolved.kind.rawValue, id]
            )
        }

        let rowIDOwnershipQueries: [(String, String)] = [
            ("smart_inbox_work_items", "SELECT account_id FROM messages WHERE id = smart_inbox_work_items.message_id"),
            ("mail_rule_run_items", "SELECT account_id"),
            ("device_compose_mutation_recovery_payloads", "SELECT owner_account_id FROM device_compose_mutation_receipts r WHERE r.device_id = device_compose_mutation_recovery_payloads.device_id AND r.idempotency_key = device_compose_mutation_recovery_payloads.idempotency_key"),
        ]
        for (table, ownerSQL) in rowIDOwnershipQueries {
            let rows = try Row.fetchAll(
                database,
                sql: "SELECT rowid row_key, owner_account_id, ownership_kind, (\(ownerSQL)) derived_owner FROM \(table)"
            )
            for row in rows {
                let rowID: Int64 = row["row_key"]
                let derivedOwner: String? = row["derived_owner"]
                let resolved = try validateStoredOwnership(
                    table: table, identity: String(rowID), storedOwner: row["owner_account_id"],
                    storedKindRaw: row["ownership_kind"], derived: derivedOwner.map(OwnershipClassification.account)
                )
                try database.execute(
                    sql: "UPDATE \(table) SET owner_account_id = ?, ownership_kind = ? WHERE rowid = ?",
                    arguments: [resolved.owner, resolved.kind.rawValue, rowID]
                )
            }
        }

        for row in try Row.fetchAll(
            database,
            sql: "SELECT rowid row_key, device_id, idempotency_key, response_json, owner_account_id, ownership_kind FROM device_compose_mutation_receipts"
        ) {
            let rowID: Int64 = row["row_key"]
            let storedOwner: String? = row["owner_account_id"]
            var derived = storedOwner.map(OwnershipClassification.account)
            if storedOwner == nil, let responseJSON: String = row["response_json"] {
                let object: [String: Any]
                do {
                    object = try JSONSerialization.jsonObject(with: Data(responseJSON.utf8)) as? [String: Any] ?? [:]
                } catch {
                    derived = nil
                    let resolved = try validateStoredOwnership(
                        table: "device_compose_mutation_receipts", identity: String(rowID),
                        storedOwner: storedOwner, storedKindRaw: row["ownership_kind"], derived: derived
                    )
                    _ = resolved
                    continue
                }
                if let accountID = object["accountID"] as? String {
                    derived = .account(accountID)
                } else if let draftID = object["draftID"] as? String {
                    derived = .account(try String.fetchOne(
                        database, sql: "SELECT owner_account_id FROM drafts WHERE id = ?",
                        arguments: [draftID]
                    ))
                }
            }
            let resolved = try validateStoredOwnership(
                table: "device_compose_mutation_receipts", identity: String(rowID),
                storedOwner: storedOwner, storedKindRaw: row["ownership_kind"], derived: derived
            )
            try database.execute(
                sql: "UPDATE device_compose_mutation_receipts SET owner_account_id = ?, ownership_kind = ? WHERE rowid = ?",
                arguments: [resolved.owner, resolved.kind.rawValue, rowID]
            )
        }
    }

    private static func recreateOwnershipValidationTriggersV46(
        _ database: Database,
        tables: [String]
    ) throws {
        let legacyInferenceTriggers = [
            "smart_inbox_work_owner_after_insert", "mail_rule_run_item_owner_after_insert",
            "device_send_review_owner_after_insert", "operation_schedule_owner_after_insert",
            "durable_job_owner_after_insert", "durable_artifact_owner_after_insert",
            "audit_entry_owner_after_insert", "device_receipt_owner_after_insert",
            "device_receipt_owner_after_response", "device_recovery_owner_after_insert",
        ]
        for trigger in legacyInferenceTriggers {
            try database.execute(sql: "DROP TRIGGER IF EXISTS \(trigger)")
        }
        for table in tables {
            for event in ["INSERT", "UPDATE"] {
                let suffix = event.lowercased()
                let trigger = "\(table)_ownership_validate_\(suffix)"
                try database.execute(sql: "DROP TRIGGER IF EXISTS \(trigger)")
                try database.execute(sql: """
                    CREATE TRIGGER \(trigger)
                    BEFORE \(event) ON \(table)
                    WHEN NOT (
                        (NEW.ownership_kind = 'account' AND NEW.owner_account_id IS NOT NULL)
                        OR
                        (NEW.ownership_kind IN ('global', 'shared', 'ambiguous')
                         AND NEW.owner_account_id IS NULL)
                    )
                    BEGIN
                        SELECT RAISE(ABORT, 'invalid ownership descriptor');
                    END
                    """)
            }
        }
    }

    private static func migrateLegacyRecoveryCredentialAssociationsV46(_ database: Database) throws {
        try database.execute(sql: """
            INSERT OR IGNORE INTO device_compose_recovery_credentials (
                device_id, idempotency_key, credential_record_key, owner_account_id
            )
            SELECT receipts.device_id, receipts.idempotency_key,
                   'device-compose:' || receipts.idempotency_key || ':recovery-key',
                   receipts.owner_account_id
            FROM device_compose_mutation_receipts receipts
            WHERE receipts.owner_account_id IS NOT NULL
              AND EXISTS (
                  SELECT 1 FROM credential_ciphertexts credentials
                  WHERE credentials.record_key =
                      'device-compose:' || receipts.idempotency_key || ':recovery-key'
              )
              AND 1 = (
                  SELECT COUNT(*) FROM device_compose_mutation_receipts peers
                  WHERE peers.idempotency_key = receipts.idempotency_key
              );
            """)
    }

    private static func deleteAccountData(
        plan: LocalAccountDeletion.Plan,
        accountEmail: String?,
        corePurged: CorePurgedAccount? = nil,
        database: Database
    ) throws {
        // `accountEmail`: the account's address while the registry had it (its signature defaults go by address); nil
        // for an account the registry already dropped, whose address nothing here knows any more.
        if let corePurged {
            // The moved tables' rows went in the core (`PurgeAccountMail`): Swift writes none.
            try deleteAccountData(
                plan: plan, accountEmail: accountEmail, corePurged: corePurged, nodeMailbox: corePurged.nodeMailbox,
                database: database)
            return
        }
        #if DEBUG
        // Test seeding only: the store deletes the moved tables' rows itself (its caller checked
        // `requireSwiftCoreTableWrites`). Production always has the core's purge (P4-f3).
        let nodeMailbox = try String.fetchOne(
            database, sql: "SELECT logical_mailbox_id FROM account_mail_sources WHERE account_id = ?",
            arguments: [plan.accountID.rawValue]
        )
        try deleteAccountData(
            plan: plan, accountEmail: accountEmail, corePurged: nil, nodeMailbox: nodeMailbox, database: database)
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    private static func deleteAccountData(
        plan: LocalAccountDeletion.Plan,
        accountEmail: String?,
        corePurged: CorePurgedAccount?,
        nodeMailbox: String?,
        database: Database
    ) throws {
        let accountID = plan.accountID.rawValue
        let movedTablesHere = corePurged == nil

        // Message, thread, mailbox, and search mutations are the first SQLite
        // writes and execute only after the accepted immutable plan is revalidated.
        if let corePurged {
            try LocalAccountDeletion.executeSwiftOwnedSurgeries(plan: plan, purge: corePurged.purge, database: database)
        } else {
            #if DEBUG
            try LocalAccountDeletion.executePlannedSurgeries(plan: plan, database: database)
            // The registry row is the core's (CR-6); a seeding store deletes it as `DeleteAccount` would.
            if try Self.coreRegistryAttached(database) {
                try database.execute(sql: "DELETE FROM \(coreSchemaName).core_accounts WHERE account_id = ?", arguments: [accountID])
            }
            if try isSplit(database) {
                // What the keys from Swift tables to `messages` and `drafts` cascaded before v109 (the
                // change log's follow-ups in production): a seeding store says it outright.
                for table in messageKeyedSwiftTables where try tableExists(database, schema: "main", table) {
                    try database.execute(sql: "DELETE FROM main.\(quoted(table)) WHERE message_id NOT IN (SELECT id FROM messages)")
                }
                try database.execute(
                    sql: "DELETE FROM main.durable_job_produced_drafts WHERE draft_id NOT IN (SELECT id FROM drafts)"
                )
            }
            #else
            throw CoreWriteBoundaryError.noCoreWriter(function: #function)
            #endif
        }

        let jobIDs = Set(plan.directDeletion.jobIDs)
        try deleteRows(from: "durable_job_terminal_events", where: "job_id", matching: jobIDs, database: database)
        try deleteRows(from: "smart_inbox_incremental_follow_up_demands", where: "predecessor_job_id", matching: jobIDs, database: database)
        try deleteRows(from: "smart_inbox_incremental_follow_up_demands", where: "successor_job_id", matching: jobIDs, database: database)
        try deleteRows(from: "smart_inbox_promoted_successors", where: "predecessor_job_id", matching: jobIDs, database: database)
        try deleteRows(from: "smart_inbox_promoted_successors", where: "successor_job_id", matching: jobIDs, database: database)
        try deleteRows(from: "durable_operation_artifacts", where: "id", matching: Set(plan.directDeletion.artifactIDs), database: database)
        try deleteRows(from: "operation_schedules", where: "id", matching: Set(plan.directDeletion.scheduleIDs), database: database)

        try deleteRows(from: "durable_jobs", where: "id", matching: jobIDs, database: database)
        #if DEBUG
        if movedTablesHere {
            try database.execute(
                sql: "DELETE FROM mail_rule_message_actions WHERE account_id = ?",
                arguments: [accountID]
            )
        }
        #endif
        try deleteRows(from: "audit_entries", where: "id", matching: Set(plan.directDeletion.auditEntryIDs), database: database)

        #if DEBUG
        if movedTablesHere {
            try deleteRows(from: "send_requests", where: "id", matching: Set(plan.directDeletion.sendRequestIDs), database: database)
            try deleteRows(from: "drafts", where: "id", matching: Set(plan.directDeletion.draftIDs), database: database)
            try database.execute(sql: "DELETE FROM mailbox_sync_preferences WHERE account_id = ?", arguments: [accountID])
            try database.execute(sql: "DELETE FROM mailbox_sync_state WHERE account_id = ?", arguments: [accountID])
            try database.execute(sql: "DELETE FROM sync_preferences WHERE account_id = ?", arguments: [accountID])
            try database.execute(sql: "DELETE FROM account_sync_readiness WHERE account_id = ?", arguments: [accountID])
            // What the moved tables' keys to `accounts` cascaded before v109 (`PurgeAccountMail` does
            // it in production): a seeding store says it outright.
            if try isSplit(database) {
                for table in [
                    "account_mail_sources", "direct_send_intents", "mail_confirmed_changes", "mail_intent_batch_operations",
                    "mail_intent_journal", "node_mirror_account_bootstrap", "node_mirror_message_links",
                    "node_mirror_unread_counts", "node_send_intents",
                ] {
                    try database.execute(sql: "DELETE FROM \(table) WHERE account_id = ?", arguments: [accountID])
                }
                // The account's definitions' sync state (P6-u3), as `PurgeAccountMail` forgets it, before its labels go.
                let quoted = "\"" + accountID + "\""
                let rules = "SELECT id FROM core.core_mail_rules WHERE scope_account_id = ?"
                let labelSplits = "SELECT 'label.' || id FROM core.mail_labels WHERE scope_account_id = ?"
                // Other rules' Node statuses naming the account (noJunkFolderAccountIDs, lastError) go with their
                // Node state, as `PurgeAccountMail` does.
                let namedStatuses = "SELECT rule_id FROM core.core_mail_rule_status WHERE payload_json IS NOT NULL AND instr(payload_json, ?) > 0"
                for (table, payload) in [("core_user_record_outbox", "payload"), ("core_user_record_remote", "parked_payload")] {
                    try database.execute(
                        sql: """
                            DELETE FROM core.\(table)
                            WHERE (kind IN ('mail_rule.v1', 'mail_rule_status.v1') AND record_id IN (\(rules)))
                               OR (kind = 'mail_rule_status.v1' AND record_id IN (\(namedStatuses)))
                               OR (kind = 'inbox_split.v1' AND record_id IN (\(labelSplits)))
                               OR (\(payload) IS NOT NULL AND instr(CAST(\(payload) AS TEXT), ?) > 0)
                            """,
                        arguments: [accountID, quoted, accountID, quoted]
                    )
                }
                try database.execute(
                    sql: "DELETE FROM core.core_mail_rule_status WHERE rule_id IN (\(rules)) OR rule_id IN (\(namedStatuses))",
                    arguments: [accountID, quoted]
                )
                try database.execute(sql: "DELETE FROM core.core_inbox_splits WHERE id IN (\(labelSplits))", arguments: [accountID])
                try database.execute(sql: "DELETE FROM mail_labels WHERE scope_account_id = ?", arguments: [accountID])
                // The account's definitions (P6-u3), as `PurgeAccountMail` deletes them.
                try database.execute(sql: "DELETE FROM core.core_mail_rules WHERE scope_account_id = ?", arguments: [accountID])
                try database.execute(sql: "DELETE FROM core.core_reminder_returns WHERE account_id = ?", arguments: [accountID])
                try database.execute(
                    sql: "DELETE FROM core.core_inbox_notification_policies WHERE account_id = ?", arguments: [accountID]
                )
            }
        }
        #endif
        // The old rule sync's rows of the account's rules, and every one naming the account, on an app DB v118 hasn't
        // reached yet (#82: it hands them to the core and drops the tables). The core keeps its own (`PurgeAccountMail`).
        let ruleIDs = Set(plan.directDeletion.ruleIDs)
        if try database.tableExists("mail_rule_sync_pending") {
            // Existing-mail requests for the account's rules go too (their payload names the rule).
            for ruleID in ruleIDs.sorted() {
                try database.execute(
                    sql: "DELETE FROM mail_rule_sync_pending WHERE record_kind = ? AND json_extract(payload_json, '$.ruleID') = ?",
                    arguments: [MailRuleApplyRecordV1.kind, ruleID]
                )
            }
            try deleteRows(from: "mail_rule_sync_pending", where: "record_id", matching: ruleIDs, database: database)
        }
        for (table, column) in [("mail_rule_sync_pending", "record_id"), ("mail_rule_sync_remote", "rule_id"), ("mail_rule_node_status", "rule_id")]
        where try database.tableExists(table) {
            if column == "rule_id" { try deleteRows(from: table, where: column, matching: ruleIDs, database: database) }
            try database.execute(
                sql: "DELETE FROM \(table) WHERE instr(payload_json, '\"' || ? || '\"') > 0",
                arguments: [accountID]
            )
        }
        // The account's labels' sync state, and every synced record naming the account (a label
        // scoped to it, parked or waiting). The Node keeps its own copies.
        // Their `label.<id>` splits go too (no tab for a label that isn't here); both come
        // back from the Node once an account is added again.
        let labelIDs = Set(plan.directDeletion.labelIDs).union(corePurged?.purge.labelIDs ?? [])
        #if DEBUG
        if movedTablesHere {
            try deleteRows(from: "mail_labels", where: "id", matching: labelIDs, database: database)
        }
        #endif
        let labelSplitIDs = Set(labelIDs.map { InboxSplitCatalog.labelSplitID(labelID: $0).rawValue })
        try deleteRows(from: "inbox_splits", where: "id", matching: labelSplitIDs, database: database)
        for ids in [labelIDs, labelSplitIDs] {
            try deleteRows(from: "user_record_outbox", where: "record_id", matching: ids, database: database)
            try deleteRows(from: "user_record_remote", where: "record_id", matching: ids, database: database)
        }
        try database.execute(
            sql: "DELETE FROM user_record_outbox WHERE instr(payload_json, '\"' || ? || '\"') > 0",
            arguments: [accountID]
        )
        try database.execute(
            sql: "DELETE FROM user_record_remote WHERE instr(undecodable_payload, '\"' || ? || '\"') > 0",
            arguments: [accountID]
        )
        // The caches and notification state keyed on the account (`AccountScopedTables`), in the same transaction.
        try AccountJanitor.deleteAccountScopedRows(of: accountID, database: database)
        let hadCalendarEventLinks = try forgetCalendarEventLinks(accountID: accountID, database: database)
        #if DEBUG
        if movedTablesHere {
            try database.execute(sql: "DELETE FROM auto_done_log WHERE account_id = ?", arguments: [accountID])
        }
        #endif
        let hadSignatureDefaults = try accountEmail.map {
            try forgetSignatureDefaults(accountID: accountID, email: $0, database: database)
        } ?? false
        #if DEBUG
        // An unsplit test store keeps its accounts in the app DB (it never runs v117).
        if try tableExists(database, schema: "main", "accounts") {
            try database.execute(sql: "DELETE FROM main.accounts WHERE id = ?", arguments: [accountID])
        }
        #endif
        // The rules, splits, reminder returns and their re-pull are the core's (`PurgeAccountMail`, P6-u3); the
        // account's labels are pulled again if an account comes back.
        if !labelIDs.isEmpty {
            try scheduleUserRecordRepullAfterAccountDeletion(kinds: [MailLabelRecordV1.kind], deletedAccountID: accountID, database: database)
        }
        if hadCalendarEventLinks {
            try scheduleUserRecordRepullAfterAccountDeletion(
                kinds: [CalendarEventLinkRecordV1.kind], deletedAccountID: accountID, database: database)
        }
        if hadSignatureDefaults {
            try scheduleUserRecordRepullAfterAccountDeletion(
                kinds: [SignatureDefaultsRecordV1.kind], deletedAccountID: accountID, database: database)
        }
    }

    private static func deleteRows(
        from table: String,
        where column: String,
        matching values: Set<String>,
        database: Database
    ) throws {
        for value in values.sorted() {
            try database.execute(
                sql: "DELETE FROM \(table) WHERE \(column) = ?",
                arguments: [value]
            )
        }
    }

    private func readAuditEntries() throws -> [AuditEntry] {
        try fetchRows("SELECT id, actor_id, action, target_type, target_id, result FROM audit_entries ORDER BY rowid;")
            .map(decodeAuditEntry)
    }

    private func decodeAuditEntry(_ row: Row) -> AuditEntry {
        AuditEntry(
            id: row["id"],
            actorID: row["actor_id"],
            action: row["action"],
            targetType: row["target_type"],
            targetID: row["target_id"],
            result: row["result"]
        )
    }

    private func saveDraft(_ draft: Draft) throws {
        try saveDraft(draft, revision: DraftRevisionCheck())
    }

    /// Answers the saved revision: nil on the Swift seeding path, which keeps none (and checks none).
    @discardableResult
    private func saveDraft(_ draft: Draft, revision: DraftRevisionCheck) throws -> Int64? {
        if let coreMailWriter {
            return try coreMailWriter.saveDraft(draft, expectedHash: nil, expectedSourceGeneration: nil, revision: revision)
                .revision
        }
        #if DEBUG
        try requireSwiftCoreTableWrites()
        try execute(
            """
            INSERT OR REPLACE INTO drafts (id, payload_json, owner_account_id, ownership_kind)
            VALUES (?, ?, ?, 'account');
            """,
            [
                draft.id.rawValue,
                try encodeJSON(draft),
                draft.accountID.rawValue,
            ]
        )
        return nil
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    #if DEBUG
    package static func refreshSearchProjectionIfIndexable(
        messageID: MessageID,
        database: Database
    ) throws {
        let hasCanonicalAccount = try Bool.fetchOne(
            database,
            sql: """
                SELECT EXISTS(
                    SELECT 1
                    FROM messages m
                    WHERE m.id = ?
                      AND COALESCE(
                          NULLIF(m.account_id, ''),
                          (SELECT MIN(mm.account_id) FROM mailbox_messages mm WHERE mm.message_id = m.id),
                          (SELECT t.account_id FROM threads t WHERE t.id = m.thread_id LIMIT 1)
                      ) IS NOT NULL
                )
                """,
            arguments: [messageID.rawValue]
        ) ?? false
        if hasCanonicalAccount {
            try SQLiteMailSearchProjectionWriter.refresh(
                messageID: messageID,
                database: database
            )
        } else {
            try SQLiteMailSearchProjectionWriter.remove(
                messageID: messageID,
                database: database
            )
        }
    }
    #endif

    #if DEBUG
    private static func moveCanonicalMailboxMembership(
        messageID: MessageID,
        accountID requestedAccountID: AccountID?,
        sourceMailboxPath: String,
        destinationMailboxPath: String,
        database: Database
    ) throws -> Bool {
        guard let message = try Row.fetchOne(
            database,
            sql: """
                SELECT m.mailbox_path, m.account_id, m.thread_id, m.is_seen, m.sent_at,
                       COALESCE(
                           NULLIF(m.account_id, ''),
                           (SELECT MIN(mm.account_id) FROM mailbox_messages mm WHERE mm.message_id = m.id),
                           (SELECT t.account_id FROM threads t WHERE t.id = m.thread_id LIMIT 1)
                       ) AS resolved_account_id
                FROM messages m WHERE m.id = ?
                """,
            arguments: [messageID.rawValue]
        ) else {
            throw PlainpostError.notFound("Message not found.")
        }
        let canonicalMailboxPath: String = message["mailbox_path"]
        guard sourceMailboxPath.caseInsensitiveCompare(destinationMailboxPath) != .orderedSame else {
            return false
        }
        let resolvedAccountID: String? = message["resolved_account_id"]
        let accountID = requestedAccountID?.rawValue ?? resolvedAccountID
        guard let accountID, !accountID.isEmpty else {
            throw SQLiteMailSearchSchemaError.missingCanonicalAccount(messageID.rawValue)
        }

        let sourceMemberships = try Row.fetchAll(
            database,
            sql: """
                SELECT uid_validity, uid, flags, mod_sequence, internal_date, byte_size
                FROM mailbox_messages
                WHERE account_id = ? AND message_id = ?
                  AND mailbox_path = ? COLLATE NOCASE
                ORDER BY uid_validity, uid
                """,
            arguments: [accountID, messageID.rawValue, sourceMailboxPath]
        )
        let destinationExists = try Bool.fetchOne(
            database,
            sql: """
                SELECT EXISTS(
                    SELECT 1 FROM mailbox_messages
                    WHERE account_id = ? AND message_id = ?
                      AND mailbox_path = ? COLLATE NOCASE
                )
                """,
            arguments: [accountID, messageID.rawValue, destinationMailboxPath]
        ) ?? false
        if sourceMemberships.isEmpty,
           canonicalMailboxPath.caseInsensitiveCompare(sourceMailboxPath) != .orderedSame {
            return false
        }

        if !destinationExists {
            if sourceMemberships.isEmpty {
                let localUID = try allocateLocalMailboxUID(
                    accountID: accountID,
                    mailboxPath: destinationMailboxPath,
                    database: database
                )
                let isSeen: Bool = message["is_seen"]
                try database.execute(
                    sql: """
                        INSERT INTO mailbox_messages (
                            account_id, mailbox_path, uid_validity, uid, message_id,
                            flags, internal_date
                        ) VALUES (?, ?, 0, ?, ?, ?, ?)
                        """,
                    arguments: [
                        accountID,
                        destinationMailboxPath,
                        localUID,
                        messageID.rawValue,
                        isSeen ? "\\Seen" : "",
                        message["sent_at"] as Double?,
                    ]
                )
            } else {
                for source in sourceMemberships {
                    var uidValidity: Int = source["uid_validity"]
                    var uid: Int = source["uid"]
                    let keyOccupied = try Bool.fetchOne(
                        database,
                        sql: """
                            SELECT EXISTS(
                                SELECT 1 FROM mailbox_messages
                                WHERE account_id = ? AND mailbox_path = ? COLLATE NOCASE
                                  AND uid_validity = ? AND uid = ?
                            )
                            """,
                        arguments: [accountID, destinationMailboxPath, uidValidity, uid]
                    ) ?? false
                    if keyOccupied {
                        uidValidity = 0
                        uid = try allocateLocalMailboxUID(
                            accountID: accountID,
                            mailboxPath: destinationMailboxPath,
                            database: database
                        )
                    }
                    try database.execute(
                        sql: """
                            INSERT INTO mailbox_messages (
                                account_id, mailbox_path, uid_validity, uid, message_id,
                                flags, mod_sequence, internal_date, byte_size
                            ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
                            """,
                        arguments: [
                            accountID,
                            destinationMailboxPath,
                            uidValidity,
                            uid,
                            messageID.rawValue,
                            source["flags"] as String,
                            source["mod_sequence"] as Int?,
                            source["internal_date"] as Double?,
                            source["byte_size"] as Int?,
                        ]
                    )
                }
            }
        }

        try database.execute(
            sql: """
                DELETE FROM mailbox_messages
                WHERE account_id = ? AND message_id = ?
                  AND mailbox_path = ? COLLATE NOCASE
            """,
            arguments: [accountID, messageID.rawValue, sourceMailboxPath]
        )
        if canonicalMailboxPath.caseInsensitiveCompare(sourceMailboxPath) == .orderedSame {
            try database.execute(
                sql: "UPDATE messages SET mailbox_path = ?, account_id = ? WHERE id = ?",
                arguments: [destinationMailboxPath, accountID, messageID.rawValue]
            )
        }
        return true
    }
    #endif

    /// Records a provider-confirmed move (an archive or a move to Trash) on a
    /// path with no Direct source to check, keyed like `moveConfirmedMembership`.
    public func recordConfirmedMove(
        membership: MailboxMessageMembership,
        to trashMailbox: String,
        uidValidity: Int?,
        uid: Int?,
        duplicateUIDs: [Int] = [],
        auditAction: String = "message.move",
        actor: Actor
    ) throws -> MessageSummary {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        let message = try databasePool.write { database -> MessageSummary in
            guard let row = try Row.fetchOne(
                database,
                sql: """
                    SELECT id, thread_id, from_email, from_display_name, subject, preview,
                        \(SQLiteMailStore.messageBodyColumnsSQL(database)),
                        smart_category, labels_json, is_seen, is_flagged, mailbox_path, is_deleted,
                        sent_at, rfc_message_id, in_reply_to, references_json, reply_to_email,
                        to_emails, cc_emails
                    FROM messages WHERE id = ? LIMIT 1
                    """,
                arguments: [membership.messageID.rawValue]
            ) else { throw ConfirmedMailboxActionConflict.membershipChanged }
            let current = decodeMessage(row)
            guard !current.isDeleted else { throw ConfirmedMailboxActionConflict.membershipChanged }
            let providerKey = uidValidity.flatMap { validity in uid.map { (uidValidity: validity, uid: $0) } }
            try Self.moveConfirmedMembership(
                membership, to: trashMailbox, providerKey: providerKey,
                duplicateUIDs: duplicateUIDs, database: database
            )
            try Self.refreshSearchProjectionIfIndexable(messageID: membership.messageID, database: database)
            try insertAudit(
                database: database, actorID: actor.id, action: auditAction,
                targetType: "message", targetID: membership.messageID.rawValue
            )
            return current.withMailboxPath(trashMailbox)
        }
        try? flushAuditOutbox()
        MailStoreChangeSignal.post(scope: .mailbox)
        return message
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// Records a move to Trash that the provider confirmed on a path with no
    /// Direct source to check (the Mac's direct route for a Node-backed account
    /// in fallback). Keys the Trash copy like `.trash` in
    /// `applyConfirmedMailboxAction`, never with the old Inbox UID.
    public func recordConfirmedTrashMove(
        membership: MailboxMessageMembership,
        to trashMailbox: String,
        uidValidity: Int?,
        uid: Int?,
        duplicateUIDs: [Int] = [],
        actor: Actor
    ) throws -> MessageSummary {
        try recordConfirmedMove(
            membership: membership, to: trashMailbox, uidValidity: uidValidity, uid: uid,
            duplicateUIDs: duplicateUIDs, auditAction: "message.trash", actor: actor
        )
    }

    #if DEBUG
    /// Moves a provider-confirmed membership to `destinationMailboxPath` under
    /// the provider's new key, or a local one (UIDVALIDITY 0, negative UID)
    /// when the key is unknown or already taken. Unlike
    /// `moveCanonicalMailboxMembership` it never carries the source UID over:
    /// in another mailbox that UID can name a different message.
    ///
    /// Only the moved copies leave the source mailbox: `membership` and the
    /// duplicate UIDs in `duplicateUIDs` (see `duplicateCopyUIDs`), plus any
    /// local-key copy there. A copy the server still holds stays, or the next
    /// sync would find its UID uncached and bring the message back.
    package static func moveConfirmedMembership(
        _ membership: MailboxMessageMembership,
        to destinationMailboxPath: String,
        providerKey: (uidValidity: Int, uid: Int)?,
        duplicateUIDs: [Int] = [],
        database: Database
    ) throws {
        let accountID = membership.accountID.rawValue
        let messageID = membership.messageID.rawValue
        guard let source = try Row.fetchOne(
            database,
            sql: """
                SELECT flags, internal_date, byte_size FROM mailbox_messages
                WHERE account_id = ? AND message_id = ? AND mailbox_path = ?
                  AND uid_validity = ? AND uid = ?
                """,
            arguments: [accountID, messageID, membership.mailboxPath, membership.uidValidity, membership.uid]
        ) else {
            throw ConfirmedMailboxActionConflict.membershipChanged
        }
        let destinationHasMessage = try Bool.fetchOne(
            database,
            sql: """
                SELECT EXISTS(
                    SELECT 1 FROM mailbox_messages
                    WHERE account_id = ? AND message_id = ? AND mailbox_path = ?
                )
                """,
            arguments: [accountID, messageID, destinationMailboxPath]
        ) ?? false
        if !destinationHasMessage {
            var key = providerKey
            if let candidate = key {
                let occupied = try Bool.fetchOne(
                    database,
                    sql: """
                        SELECT EXISTS(
                            SELECT 1 FROM mailbox_messages
                            WHERE account_id = ? AND mailbox_path = ? AND uid_validity = ? AND uid = ?
                        )
                        """,
                    arguments: [accountID, destinationMailboxPath, candidate.uidValidity, candidate.uid]
                ) ?? true
                if occupied { key = nil }
            }
            let resolved = try key ?? (
                uidValidity: 0,
                uid: allocateLocalMailboxUID(accountID: accountID, mailboxPath: destinationMailboxPath, database: database)
            )
            let flags = (source["flags"] as String? ?? "")
                .split(separator: " ")
                .filter { $0.caseInsensitiveCompare("\\Deleted") != .orderedSame }
                .joined(separator: " ")
            try database.execute(
                sql: """
                    INSERT INTO mailbox_messages (
                        account_id, mailbox_path, uid_validity, uid, message_id,
                        flags, internal_date, byte_size
                    ) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
                    """,
                arguments: [
                    accountID, destinationMailboxPath, resolved.uidValidity, resolved.uid, messageID,
                    flags, source["internal_date"] as Double?, source["byte_size"] as Int?,
                ]
            )
        }
        let movedUIDs = [membership.uid] + duplicateUIDs
        try database.execute(
            sql: """
                DELETE FROM mailbox_messages
                WHERE account_id = ? AND message_id = ? AND mailbox_path = ?
                  AND ((uid_validity = ? AND uid IN (\(databaseQuestionMarks(count: movedUIDs.count))))
                       OR uid_validity = 0)
                """,
            arguments: StatementArguments(
                [accountID, messageID, membership.mailboxPath, membership.uidValidity] as [DatabaseValueConvertible]
            ) + StatementArguments(movedUIDs)
        )
        let sourceKeepsACopy = try Bool.fetchOne(
            database,
            sql: """
                SELECT EXISTS(
                    SELECT 1 FROM mailbox_messages
                    WHERE account_id = ? AND message_id = ? AND mailbox_path = ?
                )
                """,
            arguments: [accountID, messageID, membership.mailboxPath]
        ) ?? false
        guard !sourceKeepsACopy else { return }
        try database.execute(
            sql: "UPDATE messages SET mailbox_path = ?, account_id = ? WHERE id = ? AND mailbox_path = ?",
            arguments: [destinationMailboxPath, accountID, messageID, membership.mailboxPath]
        )
    }
    #endif

    package func appendAudit(actorID: String, action: String, targetType: String, targetID: String) throws {
        try databasePool.write { database in
            try insertAudit(
                database: database,
                actorID: actorID,
                action: action,
                targetType: targetType,
                targetID: targetID
            )
        }
        try? flushAuditOutbox()
    }

    private func combinedAuditEntries() -> [AuditEntry] {
        let persisted = (try? auditLog.entries()) ?? []
        let pending = (try? readAuditEntries()) ?? []
        var seen = Set<String>()
        return (persisted + pending).filter { seen.insert($0.id).inserted }
    }

    func flushAuditOutbox() throws {
        let batchSize = 500
        try auditLog.drainAll(
            loadNextBatch: { [databasePool] in
                try databasePool.read { database in
                    try Row.fetchAll(
                        database,
                        sql: "SELECT id, actor_id, action, target_type, target_id, result, occurred_at, owner_account_id FROM audit_entries ORDER BY rowid LIMIT ?",
                        arguments: [batchSize]
                    ).map { row in
                        let occurredAt = (row["occurred_at"] as Double?).map(Date.init(timeIntervalSince1970:))
                        return PersistedAuditRecord(
                            entry: self.decodeAuditEntry(row),
                            occurredAt: occurredAt,
                            ownerAccountID: row["owner_account_id"]
                        )
                    }
                }
            },
            didPersist: { [databasePool] ids in
                guard !ids.isEmpty else { return }
                let placeholders = Array(repeating: "?", count: ids.count).joined(separator: ", ")
                try databasePool.write { database in
                    try database.execute(
                        sql: "DELETE FROM audit_entries WHERE id IN (\(placeholders))",
                        arguments: StatementArguments(ids)
                    )
                }
            }
        )
    }

    private func execute(_ sql: String, _ values: [String?] = []) throws {
        do {
            try databasePool.write { database in
                try database.execute(sql: sql, arguments: StatementArguments(values))
            }
        } catch {
            throw databaseError(error)
        }
    }

    static func addColumnIfMissing(
        database: Database,
        table: String,
        column: String,
        definition: String
    ) throws {
        guard try database.columns(in: table).contains(where: { $0.name == column }) == false else { return }
        try database.execute(sql: "ALTER TABLE \(table) ADD COLUMN \(column) \(definition)")
    }

    func fetchRows(_ sql: String, _ values: [String?] = []) throws -> [Row] {
        do {
            return try databasePool.read { database in
                try Row.fetchAll(database, sql: sql, arguments: StatementArguments(values))
            }
        } catch {
            throw databaseError(error)
        }
    }

    package func databaseError(_ error: Error) -> any Error {
        if let databaseError = error as? DatabaseError {
            let primaryResultCode = databaseError.extendedResultCode.primaryResultCode
            if primaryResultCode == .SQLITE_BUSY || primaryResultCode == .SQLITE_LOCKED {
                do {
                    try onTransientContention?()
                } catch {
                    return error
                }
                return SQLiteMailStoreError.transientContention
            }
        }
        return PlainpostError.validationFailed("Local database operation failed: \(error.localizedDescription)")
    }

    private func encodeJSON<T: Encodable>(_ value: T) throws -> String {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys]
        let data = try encoder.encode(value)
        return String(decoding: data, as: UTF8.self)
    }

    func decodeJSON<T: Decodable>(_ type: T.Type, from json: String) throws -> T {
        guard let data = json.data(using: .utf8) else {
            throw PlainpostError.validationFailed("Invalid JSON payload.")
        }
        return try JSONDecoder().decode(type, from: data)
    }
}

func labelsJSON(_ labels: [String]) -> String {
    guard
        let data = try? JSONSerialization.data(withJSONObject: labels, options: [.sortedKeys])
    else {
        return "[]"
    }
    return String(decoding: data, as: UTF8.self)
}

private func searchableSenderValue(email: EmailAddress, displayName: String?) -> String {
    [email.rawValue, displayName?.trimmingCharacters(in: .whitespacesAndNewlines)]
        .compactMap { value in
            guard let value, !value.isEmpty else { return nil }
            return value
        }
        .joined(separator: " ")
}

private func sanitizedSearchSnippet(_ value: String) -> String {
    String(value.unicodeScalars.filter { scalar in
        scalar.value != 0x1E
            && scalar.value != 0x1F
            && !CharacterSet.controlCharacters.contains(scalar)
    })
}

func parseLabelsJSON(_ json: String) -> [String] {
    guard
        let data = json.data(using: .utf8),
        let labels = try? JSONSerialization.jsonObject(with: data) as? [String]
    else {
        return []
    }
    return labels
}

/// The Swift mailbox-flag job's payload, as v15 reads it from rows of a kind gone since phase 4
/// (P4-g). The migration's source stays byte for byte as it shipped (LegacyPairingStorageMigrationTests).
private struct PlainpostMailboxFlagInput: Decodable {
    let messageID: MessageID
    let desiredSeen: Bool
}
