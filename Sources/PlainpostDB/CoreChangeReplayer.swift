import Foundation
import os
import PlainpostCore

/// One entry of the core's durable change log (`core_changes`, decision 10).
public struct CoreChangeEntry: Equatable, Sendable {
    public let seq: Int64
    /// The change's kind: a sync kind (`CoreChangeKind`) or a Node store op's scope
    /// (`mailbox`, `accounts`, `operations`).
    public let kind: String
    /// What it names: message IDs for the sync kinds, draft IDs for `draftSaved`.
    public let ids: [String]
    public let created: Date
    /// A `rethreaded` entry's move (`core_changes.detail`, phase 5's header rule); nil for the
    /// other kinds, and for a rethread the core logs without one (an account deletion's
    /// preserved message).
    public let move: CoreChangeMove?
    /// A `sourceChanged` entry's flip (P6-e); nil for the other kinds.
    public let source: CoreSourceChange?
    /// The accounts and threads the change touched (client-runtime design §3.2 item 1; the core logs them since
    /// slice B1, empty when none or over the entry's bound). The replay's `MailChangeSet` carries them.
    public let accountIDs: [String]
    public let threadIDs: [String]

    public init(
        seq: Int64, kind: String, ids: [String], created: Date, move: CoreChangeMove? = nil, source: CoreSourceChange? = nil,
        accountIDs: [String] = [], threadIDs: [String] = []
    ) {
        self.seq = seq
        self.kind = kind
        self.ids = ids
        self.created = created
        self.move = move
        self.source = source
        self.accountIDs = accountIDs
        self.threadIDs = threadIDs
    }
}

/// An account source write the core logged (phase 6 plan, decision 7; P6-e): every flip (a Sync Node account's
/// fallback and return, a switch, a release, a new account's first source row) logs one. `from` and `to` are
/// `direct`, `node` or `fallback` (`from` nil: the account had no source row); `generation` is the new one.
/// `endDirectWork`: the account left direct sync, so its Direct work recorded at an older generation ends.
public struct CoreSourceChange: Equatable, Sendable {
    public let account: AccountID
    public let from: String?
    public let to: String
    public let generation: Int64
    public let endDirectWork: Bool

    public init(account: AccountID, from: String?, to: String, generation: Int64, endDirectWork: Bool) {
        self.account = account
        self.from = from
        self.to = to
        self.generation = generation
        self.endDirectWork = endDirectWork
    }
}

/// A message the core moved to another thread (phase 5 plan, decision 10): from its thread
/// `from` (nil: it had none) to `to`. The replay rekeys the thread-keyed app-DB caches with it.
public struct CoreChangeMove: Equatable, Sendable {
    public let message: MessageID
    public let from: String?
    public let to: String

    public init(message: MessageID, from: String?, to: String) {
        self.message = message
        self.from = from
        self.to = to
    }
}

/// The change kinds the core's sync and draft writes log (core/store/sync.go).
public enum CoreChangeKind {
    public static let mailboxChanged = "mailboxChanged"
    public static let removed = "removed"
    public static let softDeleted = "softDeleted"
    public static let rethreaded = "rethreaded"
    public static let threadsGainedMessage = "threadsGainedMessage"
    public static let newMail = "newMail"
    public static let newMailSuppressed = "newMailSuppressed"
    public static let draftSaved = "draftSaved"
    public static let draftDeleted = "draftDeleted"
    /// Labels the core deleted or merged away (P4-f1b): the app DB's rows that named them go.
    public static let labelDeleted = "labelDeleted"
    /// An account source write (P6-e): its flip is the entry's `source`. The replay ends the account's Direct work
    /// when it left direct sync, and reloads the accounts.
    public static let sourceChanged = "sourceChanged"
    /// A Node mirror page's fresh Inbox arrivals inside the alert window (P6-m, decision 20; ids are message IDs):
    /// the Node twin of `newMail`. The replay queues their new-mail alerts (P6-h0), as the per-message
    /// `recordMirroredNewMailCandidate` did for the Swift mirror.
    public static let mirroredNewMail = "mirroredNewMail"
    /// The core's inbox for Swift's user-record kinds grew (P6-u1; ids are the kinds). It reloads nothing: the replay
    /// posts `userRecordsChangedNotification` in its process, and the runtime hands the inbox to Swift's consumers
    /// (`CoreUserRecordPump`, P6-u4), which reload what they changed.
    public static let userRecordsChanged = "userRecordsChanged"
    /// A mail intent journal row was written (client-runtime B1; ids are operation IDs): it changes the
    /// `operations` scope, as the Node store ops' `operations` entries do.
    public static let intentChanged = "intentChanged"
    /// An approval queue write (agent-actions #71; ids are approval IDs): it changes the `operations` scope, which
    /// reloads both apps' approval queues (the send queue's signal), and names no operation.
    public static let approvalChanged = "approvalChanged"
    /// Posted in process (`NotificationCenter.default`) after a replay saw `userRecordsChanged`.
    public static let userRecordsChangedNotification = Notification.Name("com.marynavdovenko.Plainpost.userRecordsChanged")
}

/// One `ChangesSince` answer: the entries, and the epoch of the core file they come from (nil
/// for a log that has none, such as a test's).
public struct CoreChangePage: Equatable, Sendable {
    public let entries: [CoreChangeEntry]
    public let epoch: String?

    public init(entries: [CoreChangeEntry], epoch: String?) {
        self.entries = entries
        self.epoch = epoch
    }
}

/// Where the replayer reads the log: the core's `ChangesSince`, and `TrimChanges` on the writer.
public protocol CoreChangeLog: Sendable {
    /// The entries after `seq`, oldest first, at most `limit`.
    func changes(since seq: Int64, limit: Int) throws -> [CoreChangeEntry]
    /// The entries after `seq` with the core file's epoch (`ChangesSinceResult.epoch`). The
    /// default has no epoch: the replay then can't notice a core file it didn't hear reset.
    func changePage(since seq: Int64, limit: Int) throws -> CoreChangePage
    /// Deletes the entries below `seq` (writer only).
    func trimChanges(below seq: Int64) throws
}

extension CoreChangeLog {
    public func changePage(since seq: Int64, limit: Int) throws -> CoreChangePage {
        CoreChangePage(entries: try changes(since: seq, limit: limit), epoch: nil)
    }
}

/// Replays the core's change log into the app (phase 4 plan, decision 10; P4-e1): on launch and on
/// every `MailboxChanged`, it reads `ChangesSince` from this consumer's acknowledged seq, runs the
/// Swift follow-ups of each change (decision 9: the dropped app triggers and cascades), reduces the changes to one
/// `MailChangeSet` (client-runtime design §3.2 item 3) and posts it (`MailStoreChangeSignal.post(_:)`: once per
/// scope it touched, the set itself in process only), hands the entries to `onChanges`
/// (new-mail notifications, P4-f), then acknowledges the last seq in the app DB and, on the writer,
/// trims the log below the lowest acknowledged seq. `StoreReset` sets every seq back to 0 and
/// signals `.all`.
///
/// A follow-up runs before its seq is acknowledged, so a crash in between replays it again: each is
/// idempotent. Replays are serial.
///
/// Each ack keeps the core file's epoch. A replay that finds the log on another epoch (the core
/// started its file over and this process missed `StoreReset`: it wasn't running, or the file went
/// missing) starts over from 0 and signals `.all`, as `StoreReset` does (R4, store epoch).
///
/// One process per app DB runs the follow-ups and pins the log: the iPhone app, the Mac service. The
/// Mac app is a **follower** (`runsFollowUps: false`, `pinsLog: false`, P4-f2): its replay reloads
/// in process and wakes the alert delivery, and its seq never holds the service's trim back.
public final class CoreChangeReplayer: @unchecked Sendable {
    /// The consumer name of the process that replays: one row of `core_change_acks` each.
    public let consumer: String
    let store: SQLiteMailStore
    let log: any CoreChangeLog
    let trimsLog: Bool
    let runsFollowUps: Bool
    let pinsLog: Bool
    let batchSize: Int
    let onChanges: (@Sendable ([CoreChangeEntry]) -> Void)?
    let postChanges: @Sendable (MailChangeSet) -> Void
    private let lock = NSLock()
    private static let logger = Logger(subsystem: "com.plainpost.core", category: "change-replay")

    /// - Parameters:
    ///   - trimsLog: whether this process's core is the writer (only the writer trims).
    ///   - runsFollowUps: whether this replay writes decision 9's Swift halves (false for a
    ///     follower: another process on the same app DB runs them).
    ///   - pinsLog: whether this consumer's seq holds the trim back (`core_change_acks.pins_log`).
    ///   - postSignal: given alone, receives the scope signals a replay's set stands for, as before change sets
    ///     (tests record them).
    ///   - postChanges: receives each replay's set. With neither, `MailStoreChangeSignal.post(_:)`.
    public init(
        store: SQLiteMailStore,
        log: any CoreChangeLog,
        consumer: String,
        trimsLog: Bool,
        runsFollowUps: Bool = true,
        pinsLog: Bool = true,
        batchSize: Int = 500,
        onChanges: (@Sendable ([CoreChangeEntry]) -> Void)? = nil,
        postSignal: (@Sendable (MailStoreChangeScope) -> Void)? = nil,
        postChanges: (@Sendable (MailChangeSet) -> Void)? = nil
    ) {
        self.store = store
        self.log = log
        self.consumer = consumer
        self.trimsLog = trimsLog
        self.runsFollowUps = runsFollowUps
        self.pinsLog = pinsLog
        self.batchSize = max(1, batchSize)
        self.onChanges = onChanges
        if let postChanges {
            self.postChanges = postChanges
        } else if let postSignal {
            self.postChanges = { changes in for scope in changes.signalScopes { postSignal(scope) } }
        } else {
            self.postChanges = { MailStoreChangeSignal.post($0) }
        }
    }

    /// What one replay did.
    public struct Replay: Equatable, Sendable {
        public var replayed = 0
        public var acknowledgedSeq: Int64 = 0
        public var scopes: Set<MailStoreChangeScope> = []
        /// What the replayed changes changed, by ID; empty when nothing was replayed.
        public var changes = MailChangeSet()
    }

    /// `MailboxChanged{seq}`: replays when `seq` is past what this consumer acknowledged, or when
    /// the log is on another core file than the acknowledged seq (a seq of the new file can be
    /// below a stale one).
    @discardableResult
    public func mailboxChanged(seq: Int64) throws -> Replay {
        let acknowledged = try store.coreChangeAck(consumer: consumer)
        if seq <= acknowledged {
            let recorded = try store.coreChangeAckEpoch(consumer: consumer)
            guard let recorded, let current = try log.changePage(since: acknowledged, limit: 1).epoch, current != recorded else {
                return Replay(acknowledgedSeq: acknowledged)
            }
        }
        return try replay()
    }

    /// Replays every change after the acknowledged seq.
    @discardableResult
    public func replay() throws -> Replay {
        lock.lock()
        defer { lock.unlock() }
        var result = Replay(acknowledgedSeq: try store.coreChangeAck(consumer: consumer))
        var recordedEpoch = try store.coreChangeAckEpoch(consumer: consumer)
        var sawUserRecords = false
        while true {
            let page = try log.changePage(since: result.acknowledgedSeq, limit: batchSize)
            if let epoch = page.epoch, !epoch.isEmpty, epoch != recordedEpoch {
                if recordedEpoch != nil {
                    // Another core file: this seq is the old log's. Start over on the new one.
                    Self.logger.notice("The core's change log is on a new store epoch: replaying from 0.")
                    try store.restartCoreChanges(consumer: consumer, epoch: epoch, pinsLog: pinsLog)
                    recordedEpoch = epoch
                    result.acknowledgedSeq = 0
                    result.changes.formUnion(.everything())
                    continue
                }
                // The first epoch this consumer sees (or one after StoreReset cleared it): adopt it.
                try store.acknowledgeCoreChanges(consumer: consumer, through: result.acknowledgedSeq, pinsLog: pinsLog, epoch: epoch)
                recordedEpoch = epoch
            }
            let batch = page.entries
            guard let last = batch.last else { break }
            if runsFollowUps, try applyFollowUps(batch) {
                // The ended Direct work isn't named by ID: the operations reload in full.
                result.changes.formUnion(.unnamed(.operations))
            }
            if batch.contains(where: { $0.kind == CoreChangeKind.userRecordsChanged }) { sawUserRecords = true }
            result.changes.formUnion(.replaying(batch))
            onChanges?(batch)
            try store.acknowledgeCoreChanges(consumer: consumer, through: last.seq, pinsLog: pinsLog, epoch: page.epoch)
            result.acknowledgedSeq = last.seq
            result.replayed += batch.count
            if batch.count < batchSize { break }
        }
        result.scopes = result.changes.scopes
        if !result.scopes.isEmpty {
            result.changes.throughSeq = result.acknowledgedSeq
            postChanges(result.changes)
        }
        if sawUserRecords { NotificationCenter.default.post(name: CoreChangeKind.userRecordsChangedNotification, object: nil) }
        if trimsLog, result.replayed > 0, let lowest = try store.lowestCoreChangeAck(), lowest > 0 {
            do {
                try log.trimChanges(below: lowest + 1)
            } catch {
                // The log only grows until the next trim: never a reason to fail the replay.
                Self.logger.error("Trimming the core's change log failed: \(String(describing: error), privacy: .public)")
            }
        }
        return result
    }

    /// `StoreReset`: the writer started the core's file over, so every consumer starts from 0.
    public func storeReset() throws {
        lock.lock()
        defer { lock.unlock() }
        try store.resetCoreChangeAcks()
        postChanges(.everything(throughSeq: 0))
    }

    /// The `MailStoreChangeSignal` scope a change kind reloads.
    public static func scope(of kind: String) -> MailStoreChangeScope {
        switch kind {
        case CoreChangeKind.mailboxChanged, CoreChangeKind.removed, CoreChangeKind.softDeleted,
             CoreChangeKind.rethreaded, CoreChangeKind.threadsGainedMessage, CoreChangeKind.newMail,
             CoreChangeKind.newMailSuppressed, CoreChangeKind.draftSaved, CoreChangeKind.draftDeleted,
             CoreChangeKind.mirroredNewMail:
            return .mailbox
        case CoreChangeKind.sourceChanged:
            return .accounts
        case CoreChangeKind.intentChanged, CoreChangeKind.approvalChanged:
            return .operations
        default:
            return MailStoreChangeScope(rawValue: kind) ?? .all
        }
    }

    /// Decision 9's Swift halves, in log order per kind. The header rule's moves (one `rethreaded`
    /// entry each, logged together) are followed a run at a time: the moved messages' Auto
    /// Drafts and summaries follow their threads (`followRethreads`), then today's
    /// superseded-draft cleanup runs for them. Answers whether a follow-up ended operations (a `sourceChanged`
    /// entry's Direct work), so the replay also reloads them.
    private func applyFollowUps(_ batch: [CoreChangeEntry]) throws -> Bool {
        var endedOperations = false
        var index = batch.startIndex
        while index < batch.endIndex {
            let entry = batch[index]
            if entry.kind == CoreChangeKind.rethreaded {
                var run: [CoreChangeEntry] = []
                while index < batch.endIndex, batch[index].kind == CoreChangeKind.rethreaded {
                    run.append(batch[index])
                    index += 1
                }
                try store.followRethreads(run.compactMap(\.move))
                try store.clearAutoDraftsSupersededBy(run.flatMap(\.ids).map { MessageID($0) })
                continue
            }
            index += 1
            let messages = entry.ids.map { MessageID($0) }
            switch entry.kind {
            case CoreChangeKind.softDeleted:
                try store.clearAutoDraftsAndTranslations(ofSoftDeleted: messages)
            case CoreChangeKind.threadsGainedMessage:
                try store.clearAutoDraftsSupersededBy(messages)
                // A message back after a store reset or a resync gets its cached Smart Inbox classification again.
                try store.restoreCachedSmartInboxClassifications(of: messages)
            case CoreChangeKind.removed:
                try store.clearSwiftRows(ofRemoved: messages)
            case CoreChangeKind.draftSaved:
                try store.clearAutoDraftsAnsweredBy(drafts: entry.ids.map { DraftID($0) })
            case CoreChangeKind.draftDeleted:
                try store.clearSwiftRows(ofDeletedDrafts: entry.ids.map { DraftID($0) })
            case CoreChangeKind.labelDeleted:
                try store.clearSwiftRows(ofDeletedLabels: entry.ids)
            case CoreChangeKind.mirroredNewMail:
                // The Node mirror's new mail (P6-h0): the same alert queue as a Direct sync's `newMail`, in the
                // writer's replay only (a follower's process doesn't queue them twice). It posts `.operations`
                // itself when it queued one.
                _ = try store.recordCoreNewMail(newMail: messages, suppressed: [])
            case CoreChangeKind.sourceChanged:
                // The flip's `endDirectWork` (P6-e): the account's Direct work recorded under an older generation
                // ends (cancelled, never deleted), so it survives a crash between the flip and the flipper's own
                // cleanup. A later flip back to direct sync keeps the work queued under it.
                if let source = entry.source, source.endDirectWork,
                   try store.endDirectWork(of: source.account, before: source.generation, now: Date()) {
                    endedOperations = true
                }
            default:
                break
            }
        }
        return endedOperations
    }
}
