import Foundation
import GRDB
import PlainpostCore
import PlainpostProtocolTypes

// MARK: Labels and rules (P4-f1b)

/// One `MailLabelWrite` op: a write `SQLiteMailStore` made into the moved label tables
/// (`mail_labels`, `message_label_assignments`, `message_label_exclusions`, `labels_json`).
public enum CoreMailLabelOp: Equatable, Sendable {
    /// `upsertMailLabel`; the core rebuilds its messages' `labels_json` when the title changed.
    case upsert(MailLabelDefinition)
    /// `removeMailLabel`'s moved half: the label with its assignments and exclusions.
    case delete(labelID: String)
    /// `mergeMailLabel`'s moved half: `from`'s assignments and exclusions go to `into`, `from` goes.
    case merge(from: String, into: String)
    /// A rule's assignments: of `labelIDs`, or all of them (nil).
    case dropRuleLabels(ruleID: String, labelIDs: [String]?)
    /// `replaceRuleLabels` on one message.
    case replaceRuleLabels(ruleID: String, messageID: MessageID, labelIDs: [String])
}

/// `RecordRuleActions`.
public struct CoreRuleActionsRequest: Equatable, Sendable {
    public var messageID: MessageID
    public var accountID: AccountID
    public var actions: Set<MailRuleAction>
    public var sourceRuleIDs: [String]
    public var junkAvailable: Bool
    public var availableAt: Date?
    /// The account's source generation the actions were decided under (P6-e): the core records nothing unless
    /// the account is still at it, checked in its transaction.
    public var expectedSourceGeneration: Int64?

    public init(
        messageID: MessageID, accountID: AccountID, actions: Set<MailRuleAction>, sourceRuleIDs: [String],
        junkAvailable: Bool, availableAt: Date?, expectedSourceGeneration: Int64? = nil
    ) {
        self.messageID = messageID
        self.accountID = accountID
        self.actions = actions
        self.sourceRuleIDs = sourceRuleIDs
        self.junkAvailable = junkAvailable
        self.availableAt = availableAt
        self.expectedSourceGeneration = expectedSourceGeneration
    }
}

/// What `RecordRuleActions` answers: each action recorded the first time with its core job IDs, and whether
/// Move to Junk was dropped for want of a Junk folder.
public struct CoreRecordedRuleActions: Equatable, Sendable {
    public var records: [(action: MailRuleAction, jobIDs: [String])]
    public var junkMissing: Bool

    public init(records: [(action: MailRuleAction, jobIDs: [String])], junkMissing: Bool) {
        self.records = records
        self.junkMissing = junkMissing
    }

    public static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.junkMissing == rhs.junkMissing && lhs.records.map(\.action) == rhs.records.map(\.action)
            && lhs.records.map(\.jobIDs) == rhs.records.map(\.jobIDs)
    }
}

/// The moved-table writes of one Swift write transaction, sent to the core once it committed
/// (`SQLiteMailStore.writeMovingLabelsToCore`). The core can't write while the transaction is open, so
/// the Swift half (definitions, record outboxes, audit) commits first and the core's half follows: no
/// later statement of the transaction reads these rows back (reads that would leave out the labels a
/// queued op deletes, through `deletedLabelIDs`). A core refusal after the commit is thrown to the caller.
final class CoreMailWriteBatch {
    enum Entry {
        case label(CoreMailLabelOp)
        case call(() throws -> Void)
    }

    private(set) var entries: [Entry] = []
    /// The source the transaction's writes were decided under (P6-e): the label batches carry it, and the core
    /// refuses them unless the account is still at it.
    var expectedSource: CoreExpectedSource?
    /// Labels a queued op deletes or merges away: still in the core until the batch is sent, so
    /// reads in the same transaction leave them out.
    private(set) var deletedLabelIDs: Set<String> = []

    func add(_ op: CoreMailLabelOp) {
        entries.append(.label(op))
        switch op {
        case .delete(let id): deletedLabelIDs.insert(id)
        case .merge(let from, _): deletedLabelIDs.insert(from)
        default: break
        }
    }

    /// A core call to make after the commit (one that would wait on the core's write lock inside it).
    func afterCommit(_ call: @escaping () throws -> Void) {
        entries.append(.call(call))
    }

    /// A savepoint's rollback: the ops queued since `mark` go too.
    var mark: (Int, Set<String>) { (entries.count, deletedLabelIDs) }

    func rollBack(to mark: (Int, Set<String>)) {
        entries.removeLast(entries.count - mark.0)
        deletedLabelIDs = mark.1
    }

    /// Sends the entries in order: consecutive label ops as one `MailLabelWrite`.
    func send(to writer: any CoreMailStoreWriting) throws {
        var pending: [CoreMailLabelOp] = []
        func flush() throws {
            for chunk in stride(from: 0, to: pending.count, by: 256) {
                try writer.writeMailLabels(Array(pending[chunk..<min(chunk + 256, pending.count)]), expectedSource: expectedSource)
            }
            pending.removeAll()
        }
        for entry in entries {
            switch entry {
            case .label(let op): pending.append(op)
            case .call(let call):
                try flush()
                try call()
            }
        }
        try flush()
    }
}

/// The definition writes one `writeMovingLabelsToCore` transaction queued (P6-u3), written once it committed: the
/// rule saves' and deletes' ops as they are, and the label changes' rewrites as intents (`LabelDefinitionRewrite`),
/// recomputed from the core's definitions when they are written.
final class DefinitionOpQueue {
    var ops: [CoreAPIV1.DefinitionOp] = []
    var rewrites: [LabelDefinitionRewrite] = []
    /// The rules, splits and overrides as the queued rewrites leave them (read from the core on first use), so a
    /// second change in the same transaction (two labels merged into one) builds on the first.
    var working: DefinitionsWorkingCopy?

    var mark: (Int, Int, DefinitionsWorkingCopy?) { (ops.count, rewrites.count, working) }

    func rollBack(to mark: (Int, Int, DefinitionsWorkingCopy?)) {
        ops.removeLast(ops.count - mark.0)
        rewrites.removeLast(rewrites.count - mark.1)
        working = mark.2
    }
}

/// A label change's rewrite of the definitions (P6-u3), kept in the app DB (`pending_definition_ops`) until the core
/// took it. Label IDs are unique across accounts, so the mapping alone says what to rewrite. Applied to whatever the
/// core holds when it is written: a definition that no longer names the label is left alone, so writing it again
/// (a replay) is harmless and never puts back an older version.
enum LabelDefinitionRewrite: Codable, Equatable, Sendable {
    /// The label was deleted: rules drop it (disabled when nothing is left to do), its `label.<id>` split goes.
    case delete(labelID: String)
    /// `from` was merged into `into` (`SQLiteMailStore.mergeLabel`).
    case merge(from: String, into: String)

    func apply(to definitions: inout DefinitionsWorkingCopy, now: Date) {
        switch self {
        case .delete(let labelID): SQLiteMailStore.deleteLabel(labelID, in: &definitions, now: now)
        case .merge(let from, let into): SQLiteMailStore.mergeLabel(from, into: into, in: &definitions, now: now)
        }
    }
}

/// The definitions a label change rewrites, as a transaction's queued ops leave them.
struct DefinitionsWorkingCopy {
    /// Each rule naming every label its record names.
    var rules: [MailRule]
    var splits: [InboxSplit]
    var overrides: [SenderSplitOverride]
}

extension SQLiteMailStore {
    fileprivate static let coreBatchLock = NSLock()
    nonisolated(unsafe) fileprivate static var coreBatches: [ObjectIdentifier: CoreMailWriteBatch] = [:]
    nonisolated(unsafe) fileprivate static var definitionQueues: [ObjectIdentifier: DefinitionOpQueue] = [:]

    /// `databasePool.write`, and with a core writer the moved-table writes `body` queued
    /// (`coreBatch(_:)`) sent to the core after the commit. A core call can't run inside the
    /// transaction: the writer connection's `BEGIN IMMEDIATE` holds the attached core file's write
    /// lock until it ends, so the core would wait out its busy timeout.
    func writeMovingLabelsToCore<T>(_ body: (Database) throws -> T) throws -> T {
        try writeMovingLabelsToCore(selectedSource: nil, body)
    }

    /// `writeMovingLabelsToCore` for a write decided under `selectedSource` (an account and its source generation;
    /// P6-e): with a core writer the source is checked before the transaction (a Direct account, or a Sync Node
    /// account this device mirrors), and the core batch carries it, so the core refuses it if a flip landed in
    /// between. Without one (DEBUG seeding) the body checks it on its own connection (`requireSelectedDirectMessage`).
    func writeMovingLabelsToCore<T>(selectedSource: (AccountID, Int64)?, _ body: (Database) throws -> T) throws -> T {
        // The definitions the transaction changes (rules, splits, overrides: P6-u3) are queued too
        // (`queueDefinitionOps`) and written after the label ops, with or without a label writer.
        // The import first (it can't run inside the transaction: the core's file is locked until it ends).
        importDefinitionsBeforeUse()
        let definitions = DefinitionOpQueue()
        func withDefinitionQueue(_ database: Database, _ run: () throws -> T) rethrows -> T {
            let key = ObjectIdentifier(database)
            Self.coreBatchLock.withLock { Self.definitionQueues[key] = definitions }
            defer { Self.coreBatchLock.withLock { Self.definitionQueues[key] = nil } }
            return try run()
        }
        // The label changes' rewrites are kept in the app DB in the same transaction (`pending_definition_ops`), so
        // a crash or a refusal between the commit and their write leaves them for `replayPendingDefinitionOps` (the
        // next definitions use, or launch) rather than rules naming a merged-away label.
        var pendingRow: Int64?
        func persistingDefinitions(_ database: Database, _ run: () throws -> T) throws -> T {
            let result = try withDefinitionQueue(database, run)
            pendingRow = try Self.persistLabelRewrites(definitions.rewrites, database: database)
            return result
        }
        guard let writer = coreMailWriter else {
            let result = try databasePool.write { database in try persistingDefinitions(database) { try body(database) } }
            try writeCommittedDefinitions(pendingRow)
            try writeDefinitions(definitions.ops)
            return result
        }
        let batch = CoreMailWriteBatch()
        if let (accountID, generation) = selectedSource {
            try sourceFence().require(.localMail, accountID: accountID, generation: generation)
            batch.expectedSource = CoreExpectedSource(accountID: accountID, generation: generation)
        }
        let result = try databasePool.write { database in
            let key = ObjectIdentifier(database)
            Self.coreBatchLock.withLock { Self.coreBatches[key] = batch }
            defer { Self.coreBatchLock.withLock { Self.coreBatches[key] = nil } }
            return try persistingDefinitions(database) { try body(database) }
        }
        do {
            try batch.send(to: writer)
        } catch {
            // The core refused the label half: the rewrite that follows it doesn't go either.
            discardPendingDefinitionOps(pendingRow)
            throw error
        }
        try writeCommittedDefinitions(pendingRow)
        try writeDefinitions(definitions.ops)
        return result
    }

    /// Queues definition ops (`DefinitionWrite`) for after the current `writeMovingLabelsToCore` transaction commits.
    /// A write path that opened no queue is refused: the definitions are the core's, never written over the attach.
    static func queueDefinitionOps(_ ops: [CoreAPIV1.DefinitionOp], database: Database) throws {
        guard !ops.isEmpty else { return }
        guard let queue = coreBatchLock.withLock({ definitionQueues[ObjectIdentifier(database)] }) else {
            throw PlainpostError.validationFailed("A definitions write reached the store outside a core write.")
        }
        queue.ops += ops
    }

    /// The current transaction's definitions queue, if one is open (a savepoint rolls it back with `mark`).
    static func openDefinitionQueue(_ database: Database) -> DefinitionOpQueue? {
        coreBatchLock.withLock { definitionQueues[ObjectIdentifier(database)] }
    }

    /// Applies a label change's rewrite to the transaction's working copy (so later reads in it see it) and queues
    /// it, as an intent, for after the commit (P6-u3).
    func changeDefinitions(database: Database, _ rewrite: LabelDefinitionRewrite) throws {
        guard let queue = Self.openDefinitionQueue(database) else {
            throw PlainpostError.validationFailed("A definitions write reached the store outside a core write.")
        }
        var working = try queue.working ?? currentDefinitionsWorkingCopy()
        rewrite.apply(to: &working, now: Date())
        queue.working = working
        queue.rewrites.append(rewrite)
    }

    /// The rules, splits and overrides the core holds now (the rules this version reads, of accounts this device has).
    func currentDefinitionsWorkingCopy() throws -> DefinitionsWorkingCopy {
        let stored = try definitions([.mailRules, .inboxSplits, .senderSplitOverrides])
        return DefinitionsWorkingCopy(
            rules: try coreMailRules().rules, splits: Self.inboxSplits(of: stored), overrides: Self.senderSplitOverrides(of: stored)
        )
    }

    /// A put or delete of each rule, split and override `after` changed from `before`.
    static func definitionOps(from before: DefinitionsWorkingCopy, to after: DefinitionsWorkingCopy) throws -> [CoreAPIV1.DefinitionOp] {
        var ops: [CoreAPIV1.DefinitionOp] = []
        let oldRules = Dictionary(before.rules.map { ($0.id, $0) }, uniquingKeysWith: { first, _ in first })
        let newRules = Set(after.rules.map(\.id))
        for rule in after.rules where oldRules[rule.id] != rule {
            ops.append(.putMailRule(.init(rule: try mailRuleRecord(rule))))
        }
        for rule in before.rules where !newRules.contains(rule.id) {
            ops.append(.deleteMailRule(.init(ruleID: rule.id)))
        }
        let oldSplits = Dictionary(before.splits.map { ($0.id, $0) }, uniquingKeysWith: { first, _ in first })
        let newSplits = Set(after.splits.map(\.id))
        for split in before.splits where !newSplits.contains(split.id) {
            ops.append(.deleteInboxSplit(.init(splitID: split.id.rawValue)))
        }
        for split in after.splits where oldSplits[split.id] != split {
            ops.append(putInboxSplit(split))
        }
        let oldOverrides = Dictionary(before.overrides.map { ($0.address, $0) }, uniquingKeysWith: { first, _ in first })
        let newOverrides = Set(after.overrides.map(\.address))
        for override in before.overrides where !newOverrides.contains(override.address) {
            ops.append(.clearSenderSplitOverride(.init(address: override.address)))
        }
        for override in after.overrides where oldOverrides[override.address] != override {
            ops.append(.setSenderSplitOverride(.init(
                address: override.address, target: override.target.splitID.rawValue,
                updatedAt: override.updatedAt.timeIntervalSince1970
            )))
        }
        return ops
    }

    /// The definitions' half of a label delete: the rules lose the label (a rule left with nothing to do is disabled;
    /// labels another device has still count: the rule does something there), and its `label.<id>` split goes.
    static func deleteLabel(_ id: String, in definitions: inout DefinitionsWorkingCopy, now: Date) {
        for index in definitions.rules.indices where definitions.rules[index].labelIDs.contains(id) {
            definitions.rules[index].labelIDs.removeAll { $0 == id }
            if definitions.rules[index].actions.isEmpty, definitions.rules[index].labelIDs.isEmpty {
                definitions.rules[index].isEnabled = false
                definitions.rules[index].updatedAt = now
            }
        }
        let split = InboxSplitCatalog.labelSplitID(labelID: id)
        definitions.splits.removeAll { $0.id == split }
    }

    /// The batch the current `writeMovingLabelsToCore` transaction queues moved-table writes in, or nil
    /// when this store has no core writer (the store writes them itself). A writer with no batch open
    /// is a write path not routed to the core yet: refused rather than written behind the core's back.
    /// A label this transaction's batch upserts, before the core has it: audit rows written in the
    /// same Swift transaction take its scope as their owner (else they would read as ambiguous and
    /// block account deletion).
    static func pendingCoreLabel(_ labelID: String, database: Database) -> MailLabelDefinition? {
        let key = ObjectIdentifier(database)
        guard let batch = coreBatchLock.withLock({ coreBatches[key] }) else { return nil }
        for entry in batch.entries.reversed() {
            if case .label(.upsert(let label)) = entry, label.id == labelID { return label }
        }
        return nil
    }

    func coreBatch(_ database: Database) throws -> CoreMailWriteBatch? {
        guard coreMailWriter != nil else { return nil }
        let key = ObjectIdentifier(database)
        guard let batch = Self.coreBatchLock.withLock({ Self.coreBatches[key] }) else {
            throw PlainpostError.validationFailed("A label write reached the store outside a core write.")
        }
        return batch
    }

    /// The batch, only when one is open (no writer, or a caller that doesn't route: nil).
    func openCoreBatch(_ database: Database) -> CoreMailWriteBatch? {
        guard coreMailWriter != nil else { return nil }
        let key = ObjectIdentifier(database)
        return Self.coreBatchLock.withLock { Self.coreBatches[key] }
    }

    /// `upsertMailLabel`, or with a core writer the same row as a core op.
    func writeMailLabelRow(_ label: MailLabelDefinition, database: Database) throws {
        if let batch = try coreBatch(database) {
            batch.add(.upsert(label))
        } else {
            // Test seeding only (P4-f3): production labels are the core's (`MailLabelWrite`).
            #if DEBUG
            try Self.requireSwiftCoreTableWrites(database)
            try Self.upsertMailLabel(label, database: database)
            #else
            throw CoreWriteBoundaryError.noCoreWriter(function: #function)
            #endif
        }
    }

    /// `labelDeleted`: what the label key cascaded in the app DB before v109: the rule label actions
    /// of labels that are gone (the core says which are still stored, `MessageOwners`; P5-r4). The table went with
    /// v117 (CR-10, the rules are the core's): only a store that kept it (an unsplit test store) has rows to clear.
    public func clearSwiftRows(ofDeletedLabels labelIDs: [String]) throws {
        guard !labelIDs.isEmpty,
              try databasePool.read({ try Self.tableExists($0, schema: "main", "mail_rule_label_actions") }) else { return }
        let stored = Set(try coreReads().messageOwners(.init(labelIDs: labelIDs)).labels.map(\.id))
        let gone = labelIDs.filter { !stored.contains($0) }
        guard !gone.isEmpty else { return }
        try databasePool.write { database in
            for id in gone {
                try database.execute(sql: "DELETE FROM mail_rule_label_actions WHERE label_id = ?", arguments: [id])
            }
        }
    }
}
