import Foundation
import GRDB
import os
import PlainpostCore
import PlainpostProtocolTypes

/// The mail definitions are the core's (phase 6 plan, decision 14; P6-u3): the rules, the Inbox splits and sender
/// overrides, the reminder returns, the Node's per-rule statuses and the accounts' new-mail alert policies live in
/// the core's file (`core_mail_rules` and the rest, P6-u2). The apps read them with `Definitions` and write them with
/// `DefinitionWrite`, which also queues each change for the Sync Node (P6-u1); the triage requests read them in the
/// core. The app DB's remaining tables (`inbox_splits`, `sender_split_overrides`, their outboxes) are only the source
/// of the one-time import (`importDefinitionsIfNeeded`); v117 dropped the rules, reminder returns and alert policies
/// (CR-10).
extension SQLiteMailStore {
    // MARK: Reads

    /// `Definitions`: the stored definitions of `parts`, through this store's core reader. A store whose writer may
    /// import first does (`importDefinitionsIfNeeded`), so a device's first read already sees its app DB's.
    public func definitions(_ parts: [CoreAPIV1.DefinitionsPartsItem]) throws -> CoreAPIV1.DefinitionsResult {
        importDefinitionsBeforeUse()
        // A label change's rewrite still waiting (`pending_definition_ops`) goes first; if it fails again the read
        // shows the definitions as they are. A read retries a failed replay only after `retryDelay`.
        if pendingDefinitionOps.mayRetryFromRead { try? replayPendingDefinitionOps() }
        guard case .definitionsResult(let result) = try coreReads().call(.definitions(.init(parts: parts))) else {
            throw CoreReadClient.ReadError.unexpectedResult
        }
        return result
    }

    // MARK: Writes

    /// `DefinitionWrite` through this store's core writer: the ops in order, in one core transaction per 256, each
    /// one's `changed`. Called outside any app-DB transaction (the core writes its own file). Posts nothing: the
    /// caller posts the store change it means.
    @discardableResult
    public func writeDefinitions(_ ops: [CoreAPIV1.DefinitionOp], function: String = #function) throws -> [Bool] {
        guard !ops.isEmpty else { return [] }
        importDefinitionsBeforeUse()
        return try pendingDefinitionOps.lock.withLock {
            // Waiting ops of an earlier label change are older than these: written first, or nothing is.
            try replayPendingDefinitionOps()
            return try writeDefinitionOps(ops, function: function)
        }
    }

    /// The ops, as `writeDefinitions`, without the waiting ops first.
    private func writeDefinitionOps(_ ops: [CoreAPIV1.DefinitionOp], function: String) throws -> [Bool] {
        #if DEBUG
        try pendingDefinitionOps.failpoint()
        #endif
        var changed: [Bool] = []
        let size = CoreAPIV1.definitionWriteOpsMaxItems
        try withDefinitionsWriter(function) { client in
            for start in stride(from: 0, to: ops.count, by: size) {
                let chunk = Array(ops[start..<min(start + size, ops.count)])
                guard case .definitionWriteResult(let result) = try client.call(.definitionWrite(.init(ops: chunk))),
                      result.changed.count == chunk.count else { throw CoreReadClient.ReadError.unexpectedResult }
                changed += result.changed
            }
        }
        return changed
    }

    /// Runs `body` with a client of this store's core writer: the process's installed writer (the iPhone's core,
    /// the Mac service's, the Mac app's channel to the service), or under XCTest a writer core opened on the test
    /// store's core directory for this call (DEBUG). Without either it throws `CoreWriteBoundaryError.noCoreWriter`.
    func withDefinitionsWriter<T>(_ function: String = #function, _ body: (CoreReadClient) throws -> T) throws -> T {
        if let writer = coreMailWriter, let transport = writer.definitionsTransport {
            return try body(CoreReadClient(reader: CoreCallReader(transport)))
        }
        #if DEBUG
        if let coreStorePath, coreStoreSeeding,
           let answer = try TestCoreWriters.withWriter(forCoreFile: coreStorePath, { transport in
               try body(CoreReadClient(reader: CoreCallReader(transport)))
           }) {
            return answer
        }
        #endif
        throw CoreWriteBoundaryError.noCoreWriter(function: function)
    }

    // MARK: Label changes whose definitions rewrite is waiting

    /// Keeps a transaction's label changes (`LabelDefinitionRewrite`, `writeMovingLabelsToCore`) in the app DB, in
    /// that transaction: the row's ID, or nil when there were none (or this app DB predates v116).
    static func persistLabelRewrites(_ rewrites: [LabelDefinitionRewrite], database: Database) throws -> Int64? {
        guard !rewrites.isEmpty, try database.tableExists("pending_definition_ops", in: "main") else { return nil }
        let json = String(decoding: try JSONEncoder().encode(rewrites), as: UTF8.self)
        try database.execute(
            sql: "INSERT INTO main.pending_definition_ops (rewrites_json, failures, queued_at) VALUES (?, 0, ?)",
            arguments: [json, Date().timeIntervalSince1970]
        )
        return database.lastInsertedRowID
    }

    /// After the label change committed: writes its rewrite (every waiting row, oldest first). A refusal isn't the
    /// caller's failure (the label change happened): the row stays for the next definitions use.
    /// A store with no definitions writer at all is a wiring error, not a refusal: thrown, as before (P4-f3).
    func writeCommittedDefinitions(_ row: Int64?, function: String = #function) throws {
        guard row != nil else { return }
        guard hasDefinitionsWriter else {
            discardPendingDefinitionOps(row)
            throw CoreWriteBoundaryError.noCoreWriter(function: function)
        }
        pendingDefinitionOps.markPending()
        do {
            try replayPendingDefinitionOps()
        } catch {
            Self.definitionsLogger.error(
                "A committed label change's definitions rewrite waits for the next definitions use: \(String(describing: type(of: error)), privacy: .public)"
            )
        }
    }

    /// Drops a row whose label change the core refused (`writeMovingLabelsToCore`), or one given up on.
    func discardPendingDefinitionOps(_ row: Int64?) {
        guard let row else { return }
        _ = try? databasePool.write { database in
            try database.execute(sql: "DELETE FROM main.pending_definition_ops WHERE id = ?", arguments: [row])
        }
    }

    /// Failed attempts after which a waiting rewrite is given up (counted across launches), so a core that keeps
    /// refusing doesn't hold back every later definitions write.
    static let pendingDefinitionRewriteMaxFailures = 5

    /// Writes the rewrites of committed label changes still waiting (`pending_definition_ops`), oldest first: each is
    /// recomputed from the definitions the core holds now (a newer version pulled from the Node is the base; a
    /// definition that no longer names the label is left alone), only what changed is written, and the row is
    /// dropped. Writing one again is harmless, so a crash between the write and the drop only repeats it. A refusal
    /// counts against the row and is thrown (later rows, and later definition writes, wait behind it); at
    /// `pendingDefinitionRewriteMaxFailures`, or on a refusal that won't pass (`isLastingDefinitionsRefusal`), the
    /// row is logged and dropped. Launch, every definitions write, and reads (at most every `retryDelay` after a
    /// failure) run it.
    public func replayPendingDefinitionOps() throws {
        guard pendingDefinitionOps.mayHavePending, hasDefinitionsWriter else { return }
        try pendingDefinitionOps.lock.withLock {
            // The reads below (`currentDefinitionsWorkingCopy`) come back here: they read as things are.
            guard pendingDefinitionOps.beginReplay() else { return }
            defer { pendingDefinitionOps.endReplay() }
            let rows = try databasePool.read { database -> [Row] in
                guard try database.tableExists("pending_definition_ops", in: "main") else { return [] }
                return try Row.fetchAll(
                    database, sql: "SELECT id, rewrites_json, failures FROM main.pending_definition_ops ORDER BY id"
                )
            }
            for row in rows {
                let id: Int64 = row["id"]
                guard let rewrites = try? JSONDecoder().decode(
                    [LabelDefinitionRewrite].self, from: Data((row["rewrites_json"] as String).utf8)
                ) else {
                    Self.definitionsLogger.error("Dropped a waiting label rewrite that doesn't decode")
                    discardPendingDefinitionOps(id)
                    continue
                }
                do {
                    let before = try currentDefinitionsWorkingCopy()
                    var after = before
                    let now = Date()
                    for rewrite in rewrites { rewrite.apply(to: &after, now: now) }
                    let ops = try Self.definitionOps(from: before, to: after)
                    if !ops.isEmpty { _ = try writeDefinitionOps(ops, function: "replayPendingDefinitionOps") }
                    discardPendingDefinitionOps(id)
                } catch {
                    let failures = (row["failures"] as Int) + 1
                    if failures >= Self.pendingDefinitionRewriteMaxFailures || Self.isLastingDefinitionsRefusal(error) {
                        Self.definitionsLogger.error("""
                            Gave up a label change's definitions rewrite after \(failures, privacy: .public) attempts: \
                            \(String(describing: type(of: error)), privacy: .public)
                            """)
                        discardPendingDefinitionOps(id)
                        continue
                    }
                    _ = try? databasePool.write { database in
                        try database.execute(
                            sql: "UPDATE main.pending_definition_ops SET failures = ? WHERE id = ?", arguments: [failures, id]
                        )
                    }
                    pendingDefinitionOps.failed()
                    throw error
                }
            }
            pendingDefinitionOps.markReplayed()
        }
    }

    /// A core answer that trying again won't change: the request itself is refused.
    static func isLastingDefinitionsRefusal(_ error: Error) -> Bool {
        switch error {
        case CoreReadClient.ReadError.failed(let code, _):
            let lasting: Set<CoreAPIV1.CoreErrorCode> = [.invalidRequest, .unsupportedRequest, .forbidden, .debugDisabled, .storeRefused]
            return lasting.contains(CoreAPIV1.CoreErrorCode(rawValue: code))
        case CoreReadClient.ReadError.unexpectedResult, CoreReadClient.ReadError.undecodable:
            return true
        case is EncodingError, is DecodingError:
            return true
        default:
            return false
        }
    }

    /// v116: the label changes whose definitions rewrite the core hasn't taken yet (P6-u3).
    func migratePendingDefinitionOps() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v116-pending-definition-ops") { database in
            // One row per transaction: its label changes (`[LabelDefinitionRewrite]`), not the definitions they
            // rewrote, so a replay rewrites what the core holds then.
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS pending_definition_ops (
                    id INTEGER PRIMARY KEY AUTOINCREMENT,
                    rewrites_json TEXT NOT NULL,
                    failures INTEGER NOT NULL DEFAULT 0,
                    queued_at REAL NOT NULL
                )
                """)
        }
        try migrator.migrate(databasePool)
    }

    static let definitionsLogger = Logger(subsystem: "com.plainpost.store", category: "definitions")

    /// Whether a definitions write would find a writer (`withDefinitionsWriter`).
    var hasDefinitionsWriter: Bool {
        if coreMailWriter?.definitionsTransport != nil { return true }
        #if DEBUG
        if coreStorePath != nil, coreStoreSeeding, TestCoreWriters.isInstalled { return true }
        #endif
        return false
    }

    // MARK: The one-time import (decision 14's data move)

    /// The app DB's definitions copied into the core once (`ImportUserRecords`, marked in the core so it never runs
    /// again, even after a schema bump): the rules (with the labels this device keeps aside, and the Node's records
    /// parked here), splits, sender overrides, reminder returns and their seen times, the alert policies, and the
    /// changes the app DB's outboxes still waited to send for the Node (`mail_rule_sync_pending`,
    /// `user_record_outbox`), under their own operation IDs, so an edit made offline before the switch still reaches
    /// the Node. Runs on a store with a core writer (the Mac service, the iPhone; tests): the post-split hook of
    /// `migrate()`, the hosts once they installed their writer, and before a store's first definitions read or
    /// write. True when it ran now.
    @discardableResult
    public func importDefinitionsIfNeeded() throws -> Bool {
        guard !definitionsImportState.isDone, hasDefinitionsWriter else { return false }
        return try definitionsImportState.running {
            // The marker is read through the store's reader (the Mac app's channel to the service writes, never reads).
            guard case .definitionsResult(let stored) = try coreReads().call(.definitions(.init(parts: [.notificationPolicies])))
            else { throw CoreReadClient.ReadError.unexpectedResult }
            if stored.importedAt != nil { return false }
            let ran = try withDefinitionsWriter { client -> Bool in
                var left = DefinitionsImportLeftOut()
                let request = try definitionsImport(now: Date(), leftOut: &left)
                guard case .importUserRecordsResult(let result) = try client.call(.importUserRecords(request)),
                      result.importedAt != nil else { throw CoreReadClient.ReadError.unexpectedResult }
                left.count(result)
                // The rows the import refused stay in the app DB's tables: the migration that drops them must keep
                // or export them (P6-f). Counts only, never a payload.
                Self.definitionsLogger.notice("""
                    Definitions import: records sent \(request.records.count, privacy: .public), \
                    left out over bounds \(left.recordsOverBounds, privacy: .public), \
                    over the count limit \(left.recordsOverLimit, privacy: .public); \
                    pending sent \(request.pendingChanges?.count ?? 0, privacy: .public), \
                    left out with a bad ID \(left.pendingBadIdentifier, privacy: .public), \
                    over bounds \(left.pendingOverBounds, privacy: .public), \
                    over the count limit \(left.pendingOverLimit, privacy: .public); \
                    refused records \(left.refusedRecords, privacy: .public), \
                    refused pending \(left.refusedPending, privacy: .public)
                    """)
                return true
            }
            if ran { MailStoreChangeSignal.post(scope: .all) }
            return ran
        }
    }

    /// `importDefinitionsIfNeeded` before a read or write; a failure is left for the next use (and the write itself
    /// says what failed).
    func importDefinitionsBeforeUse() {
        guard !definitionsImportState.isDone, definitionsImportState.mayRetry else { return }
        do {
            try importDefinitionsIfNeeded()
        } catch {
            // A process's writer that refused waits a while; a test's writer core (opened per write) tries each time.
            if coreMailWriter != nil { definitionsImportState.failed() }
        }
    }

    /// The import request: everything the app DB holds of the definitions, in the Sync Node's record JSON.
    func definitionsImport(now: Date) throws -> CoreAPIV1.ImportUserRecords {
        var left = DefinitionsImportLeftOut()
        return try definitionsImport(now: now, leftOut: &left)
    }

    /// The import request, counting in `leftOut` what it leaves out.
    func definitionsImport(now: Date, leftOut: inout DefinitionsImportLeftOut) throws -> CoreAPIV1.ImportUserRecords {
        let (request, left) = try databasePool.read { database -> (CoreAPIV1.ImportUserRecords, DefinitionsImportLeftOut) in
            var left = DefinitionsImportLeftOut()
            var records: [CoreAPIV1.UserRecordImport] = []
            func add(_ kind: String, _ id: String, _ payload: Data, accountID: String? = nil) {
                records.append(.init(
                    recordKind: kind, recordID: id, payloadJSON: String(decoding: payload, as: UTF8.self), accountID: accountID
                ))
            }
            // The Node's rule records parked here (an account this device lacks, or a newer Plainpost's form): the
            // core keeps them as they are. The app DB's own rules, reminder returns and alert policies went with v117
            // (CR-10): every install imported them before.
            if try database.tableExists("mail_rule_sync_remote") {
                for row in try Row.fetchAll(database, sql: """
                    SELECT rule_id, payload_json FROM mail_rule_sync_remote
                    WHERE deleted = 0 AND parked_reason IS NOT NULL AND payload_json IS NOT NULL ORDER BY rule_id
                    """) {
                    add(MailRuleRecordV1.kind, row["rule_id"], Data((row["payload_json"] as String).utf8))
                }
            }
            if try database.tableExists("inbox_splits") {
                for split in try Self.legacyInboxSplits(in: database) {
                    add(InboxSplitRecordV1.kind, split.id.rawValue, try InboxSplitRecordV1.encode(split))
                }
            }
            if try database.tableExists("sender_split_overrides") {
                for row in try Row.fetchAll(
                    database, sql: "SELECT address, target_split_id, updated_at FROM sender_split_overrides ORDER BY address"
                ) {
                    let override = SenderSplitOverride(
                        address: row["address"], target: SenderSplitTarget(splitID: InboxSplitID(row["target_split_id"] as String)),
                        updatedAt: Date(timeIntervalSince1970: row["updated_at"])
                    )
                    add(SenderSplitRecordV1.kind, override.recordID, try SenderSplitRecordV1.encode(override))
                }
            }
            // What the request's bounds refuse would fail the whole import on every launch: such a record (only an
            // unvalidated legacy row could be one) is left out.
            func fits(_ text: String?, _ maximum: Int, minimum: Int = 0) -> Bool {
                guard let text else { return true }
                return text.utf8.count <= maximum && text.count >= minimum
            }
            let fitting = records.filter {
                fits($0.recordID, CoreAPIV1.userRecordImportRecordIDMaxLength)
                    && fits($0.payloadJSON, CoreAPIV1.userRecordImportPayloadJSONMaxLength)
                    && fits($0.accountID, CoreAPIV1.userRecordImportAccountIDMaxLength)
            }
            left.recordsOverBounds = records.count - fitting.count
            left.recordsOverLimit = max(0, fitting.count - CoreAPIV1.importUserRecordsRecordsMaxItems)
            let legacyPending = try Self.legacyPendingDefinitionChanges(in: database)
            let namedPending = legacyPending.filter { Self.isNodeIdentifier($0.recordID) && Self.isNodeIdentifier($0.operationID) }
            let fittingPending = namedPending.filter {
                fits($0.payloadJSON, CoreAPIV1.userRecordPendingImportPayloadJSONMaxLength,
                     minimum: CoreAPIV1.userRecordPendingImportPayloadJSONMinLength)
            }
            left.pendingBadIdentifier = legacyPending.count - namedPending.count
            left.pendingOverBounds = namedPending.count - fittingPending.count
            left.pendingOverLimit = max(0, fittingPending.count - CoreAPIV1.importUserRecordsPendingChangesMaxItems)
            return (CoreAPIV1.ImportUserRecords(
                records: Array(fitting.prefix(CoreAPIV1.importUserRecordsRecordsMaxItems)),
                notificationPolicies: [],
                markImported: true, now: now.timeIntervalSince1970,
                pendingChanges: Array(fittingPending.prefix(CoreAPIV1.importUserRecordsPendingChangesMaxItems))
            ), left)
        }
        leftOut = left
        return request
    }

    /// The Sync Node's record and operation ID form (`[A-Za-z0-9._-]{1,128}`, not `.` or `..`).
    static func isNodeIdentifier(_ id: String) -> Bool {
        guard !id.isEmpty, id.utf8.count <= CoreAPIV1.userRecordPendingImportRecordIDMaxLength, id != ".", id != ".." else {
            return false
        }
        return id.utf8.allSatisfy { byte in
            (byte >= 0x30 && byte <= 0x39) || (byte >= 0x41 && byte <= 0x5A) || (byte >= 0x61 && byte <= 0x7A)
                || byte == 0x2E || byte == 0x5F || byte == 0x2D
        }
    }

    /// The app DB's waiting changes of the core's kinds, oldest first: the rules' (`mail_rule_sync_pending`) and the
    /// splits', overrides' and seen records' (`user_record_outbox`).
    static func legacyPendingDefinitionChanges(in database: Database) throws -> [CoreAPIV1.UserRecordPendingImport] {
        var changes: [CoreAPIV1.UserRecordPendingImport] = []
        if try database.tableExists("mail_rule_sync_pending") {
            for row in try Row.fetchAll(database, sql: """
                SELECT record_id, operation_id, payload_json FROM mail_rule_sync_pending
                WHERE record_kind = ? ORDER BY queued_at, record_id
                """, arguments: [MailRuleRecordV1.kind]) {
                changes.append(.init(
                    recordKind: MailRuleRecordV1.kind, recordID: row["record_id"], operationID: row["operation_id"],
                    payloadJSON: row["payload_json"]
                ))
            }
        }
        if try database.tableExists("user_record_outbox") {
            for kind in [InboxSplitRecordV1.kind, SenderSplitRecordV1.kind, ReminderSeenRecordV1.kind] {
                for entry in try pendingUserRecordChanges(kind: kind, database: database) {
                    changes.append(.init(
                        recordKind: kind, recordID: entry.recordID, operationID: entry.operationID,
                        payloadJSON: entry.payload.map { String(decoding: $0, as: UTF8.self) }
                    ))
                }
            }
        }
        return changes
    }

    /// The app DB's splits (v90's `inbox_splits`), as stored: rows whose payload doesn't decode are left out.
    static func legacyInboxSplits(in database: Database) throws -> [InboxSplit] {
        let decoder = JSONDecoder()
        return try Row.fetchAll(
            database, sql: "SELECT payload_json, position, updated_at FROM main.inbox_splits ORDER BY position, id"
        ).compactMap { row in
            guard var split = try? decoder.decode(InboxSplit.self, from: Data((row["payload_json"] as String).utf8)) else {
                return nil
            }
            split.position = row["position"]
            split.updatedAt = Date(timeIntervalSince1970: row["updated_at"])
            return split
        }
    }
}

/// What the one-time definitions import left out or the core refused (counts only, for its log line).
struct DefinitionsImportLeftOut: Equatable {
    var recordsOverBounds = 0
    var recordsOverLimit = 0
    var pendingBadIdentifier = 0
    var pendingOverBounds = 0
    var pendingOverLimit = 0
    /// Records the core answered other than imported or unchanged.
    var refusedRecords = 0
    /// Pending changes the core answered invalid or unsupportedKind.
    var refusedPending = 0

    mutating func count(_ result: CoreAPIV1.ImportUserRecordsResult) {
        refusedRecords = result.outcomes.filter { $0 != .imported && $0 != .unchanged }.count
        refusedPending = (result.pendingOutcomes ?? []).filter { $0 == .invalid || $0 == .unsupportedKind }.count
    }
}

/// Whether `pending_definition_ops` may hold rows (true until a replay found it empty), the lock that keeps a
/// replay and the writes after it in order, and when a replay last failed (reads wait `retryDelay` after it).
final class PendingDefinitionOpsState: @unchecked Sendable {
    let lock = NSRecursiveLock()
    private let flagLock = NSLock()
    private var pending = true
    private var replaying = false
    private var failedAt: Date?
    #if DEBUG
    /// Definition writes to refuse with `refusalForTesting` before the next succeeds.
    var refusalsForTesting = 0
    var refusalForTesting: Error = DefinitionWriteRefusedForTesting()
    #endif

    var mayHavePending: Bool { flagLock.withLock { pending } }
    var mayRetryFromRead: Bool {
        flagLock.withLock {
            pending && (failedAt.map { Date().timeIntervalSince($0) >= DefinitionsImportState.retryDelay } ?? true)
        }
    }
    func markPending() { flagLock.withLock { pending = true } }
    func markReplayed() { flagLock.withLock { pending = false; failedAt = nil } }
    func failed() { flagLock.withLock { failedAt = Date() } }

    /// False when this thread is already replaying (called under `lock`).
    func beginReplay() -> Bool {
        flagLock.withLock {
            if replaying { return false }
            replaying = true
            return true
        }
    }

    func endReplay() { flagLock.withLock { replaying = false } }

    #if DEBUG
    func failpoint() throws {
        let refusal = flagLock.withLock { () -> Error? in
            guard refusalsForTesting > 0 else { return nil }
            refusalsForTesting -= 1
            return refusalForTesting
        }
        if let refusal { throw refusal }
    }
    #endif
}

#if DEBUG
struct DefinitionWriteRefusedForTesting: Error {}
#endif

/// Whether this store's import ran (or found the core's marker), so it is checked once per store.
final class DefinitionsImportState: @unchecked Sendable {
    private let lock = NSRecursiveLock()
    private var done = false
    private var failedAt: Date?
    /// How long a failed import waits before a definitions use tries it again (an explicit call always tries).
    static let retryDelay: TimeInterval = 30

    var isDone: Bool { lock.withLock { done } }

    var mayRetry: Bool {
        lock.withLock { failedAt.map { Date().timeIntervalSince($0) >= Self.retryDelay } ?? true }
    }

    func failed() { lock.withLock { failedAt = Date() } }

    /// Runs the import once at a time; a true or false answer (it ran, or the marker was there) marks it done.
    func running(_ body: () throws -> Bool) throws -> Bool {
        try lock.withLock {
            if done { return false }
            let ran = try body()
            done = true
            return ran
        }
    }
}

// MARK: - The core's definitions as the app's types

extension SQLiteMailStore {
    /// Every stored rule's scope account (nil: every account), by rule ID, read through the core attached to
    /// `database`'s connection: for code that runs inside an app-DB transaction (account deletion, ownership).
    static func coreRuleScopes(attachedTo database: Database) throws -> [String: String?] {
        guard case .definitionsResult(let result) = try coreReads(attachedTo: database).call(.definitions(.init(parts: [.mailRules])))
        else { throw CoreReadClient.ReadError.unexpectedResult }
        return Dictionary(
            (result.mailRules ?? []).map { ($0.id, $0.scope.type == .account ? $0.scope.accountID : nil) },
            uniquingKeysWith: { first, _ in first }
        )
    }
}

extension SQLiteMailStore {
    /// The stored splits this build reads, in order, each stamped with its update time.
    static func inboxSplits(of result: CoreAPIV1.DefinitionsResult) -> [InboxSplit] {
        (result.inboxSplits ?? []).compactMap {
            InboxSplitMapping.split($0.split, updatedAt: Date(timeIntervalSince1970: $0.updatedAt))
        }
    }

    static func senderSplitOverrides(of result: CoreAPIV1.DefinitionsResult) -> [SenderSplitOverride] {
        (result.senderSplitOverrides ?? []).map {
            SenderSplitOverride(
                address: $0.address, target: SenderSplitTarget(splitID: InboxSplitID($0.target)),
                updatedAt: Date(timeIntervalSince1970: $0.updatedAt)
            )
        }
    }
}
