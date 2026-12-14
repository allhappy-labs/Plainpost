import Foundation
import GRDB
import os
import PlainpostCore
import PlainpostProtocolTypes

public enum MailRuleSyncError: Error, Equatable, Sendable {
    /// The rule was last changed by a newer Plainpost; this version can't edit it.
    case madeOnNewerVersion
}

/// The app DB's rule sync tables (v82–v84), kept as shipped so a fresh install migrates as every install did. Their
/// rows went to the core: the rules and the Node's records with the definitions import (P6-u3), the existing-mail runs
/// and their waiting Node requests with v118 (#82, CR-10: `importMailRuleRunsIfNeeded`), which then drops them.
extension SQLiteMailStore {

    func migrateMailRuleSync() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v82-mail-rule-sync", foreignKeyChecks: .immediate) { database in
            try database.execute(sql: """
                CREATE TABLE mail_rule_sync_pending (
                    record_kind TEXT NOT NULL,
                    record_id TEXT NOT NULL,
                    operation_id TEXT NOT NULL UNIQUE,
                    payload_json TEXT,
                    queued_at REAL NOT NULL,
                    PRIMARY KEY(record_kind, record_id)
                );
                CREATE TABLE mail_rule_sync_remote (
                    rule_id TEXT PRIMARY KEY NOT NULL,
                    revision INTEGER NOT NULL,
                    deleted INTEGER NOT NULL CHECK (deleted IN (0, 1)),
                    payload_json TEXT,
                    parked_reason TEXT CHECK (parked_reason IS NULL OR parked_reason IN ('undecodable', 'unknownAccount'))
                );
                CREATE TABLE mail_rule_unresolved_labels (
                    rule_id TEXT NOT NULL REFERENCES mail_rules(id) ON DELETE CASCADE,
                    label_id TEXT NOT NULL,
                    PRIMARY KEY(rule_id, label_id)
                );
                CREATE TABLE mail_rule_node_status (
                    rule_id TEXT PRIMARY KEY NOT NULL,
                    revision INTEGER NOT NULL,
                    payload_json TEXT
                );
                """)
        }
        // A re-pull of the Node's rules is due once an account comes back after its data was
        // deleted here (`takeMailRuleRepullIfAccountAdded`).
        migrator.registerMigration("v83-mail-rule-sync-repull", foreignKeyChecks: .immediate) { database in
            try database.execute(sql: """
                CREATE TABLE mail_rule_sync_repull (
                    id INTEGER PRIMARY KEY CHECK (id = 1),
                    account_ids_json TEXT NOT NULL
                )
                """)
        }
        // An existing-mail request waits on this device for its Undo window (`available_at`)
        // and names the Sync Node its mail is on (`node_id`), so a request for a Node the
        // device left is dropped while one for the same Node survives a reactivation.
        migrator.registerMigration("v84-mail-rule-apply-hold", foreignKeyChecks: .immediate) { database in
            try database.execute(sql: """
                ALTER TABLE mail_rule_sync_pending ADD COLUMN available_at REAL;
                ALTER TABLE mail_rule_sync_pending ADD COLUMN node_id TEXT;
                """)
        }
        try migrator.migrate(databasePool)
    }

    // MARK: - v118: the runs go to the core (#82, CR-10)

    /// The migration that hands the app DB's existing-mail runs to the core and drops the old rule sync's tables.
    public static let mailRuleRunsInCoreMigration = "v118-mail-rule-runs-in-core"

    /// The tables v118 drops (children first): the runs (the core's `core_mail_rule_runs` since #82), the apply
    /// requests waiting for the Node (the core's user-record outbox), and the old rule sync's state the definitions
    /// import read (P6-u3).
    public static let tablesDroppedWithMailRuleRuns: [String] = [
        "mail_rule_runs", "mail_rule_sync_pending", "mail_rule_sync_remote", "mail_rule_unresolved_labels",
        "mail_rule_node_status", "mail_rule_sync_repull",
    ]

    /// v118 (#82, CR-10): the app DB's existing-mail runs (`mail_rule_runs`) and the apply requests still waiting in
    /// `mail_rule_sync_pending` go to the core once (`ImportMailRuleRuns`, under their own operation IDs, a held one
    /// with its Undo window), then the six tables are dropped. Runs on a split store. Tables with nothing to hand over
    /// are dropped at once; otherwise it waits for a core writer (the iPhone's core, the Mac service's or the Mac
    /// app's channel to it; DEBUG a test's writer core) and for the definitions import, which reads the old rule
    /// sync's rows. `migrate()` runs it, and the writers' prepare (`CoreMailEngine`) once their writer is installed.
    /// True when it dropped the tables now.
    @discardableResult
    public func importMailRuleRunsIfNeeded() throws -> Bool {
        try MigrationLock.withLock(besideDatabaseAt: databasePool.path) {
            try importMailRuleRunsHoldingMigrationLock(installedWriterOnly: false)
        }
    }

    /// `importMailRuleRunsIfNeeded` with the migration lock held (`migrate()`). `installedWriterOnly`: hand over only
    /// through the process's installed writer, as `migrate()`'s other post-split steps do (a test's writer core is
    /// for an explicit call).
    func importMailRuleRunsHoldingMigrationLock(installedWriterOnly: Bool) throws -> Bool {
        let (remain, runs, keepsDefinitions) = try databasePool.read { database in
            guard try Self.storeSplitApplied(database),
                  try Self.tablesDroppedWithMailRuleRuns.contains(where: { try database.tableExists($0, in: "main") })
            else { return (false, [CoreAPIV1.MailRuleRunImport](), false) }
            return (true, try Self.mailRuleRunImports(database), try Self.mailRuleSyncHoldsDefinitions(database))
        }
        guard remain else { return false }
        if installedWriterOnly, keepsDefinitions || !runs.isEmpty, coreMailWriter == nil { return false }
        if keepsDefinitions {
            // The definitions import reads the old rule sync's rows: it goes first.
            guard hasDefinitionsWriter else { return false }
            _ = try importDefinitionsIfNeeded()
            guard definitionsImportState.isDone else { return false }
        }
        if !runs.isEmpty {
            let size = CoreAPIV1.importMailRuleRunsRunsMaxItems
            let imported = try withMailRuleRunWriter { writer -> Int in
                var imported = 0
                for start in stride(from: 0, to: runs.count, by: size) {
                    imported += try writer.importMailRuleRuns(Array(runs[start..<min(start + size, runs.count)]))
                        .filter { $0 }.count
                }
                return imported
            }
            Self.definitionsLogger.notice(
                "Mail rule runs import: sent \(runs.count, privacy: .public), written \(imported, privacy: .public)"
            )
        }
        var migrator = DatabaseMigrator()
        migrator.registerMigration(Self.mailRuleRunsInCoreMigration) { database in
            for table in Self.tablesDroppedWithMailRuleRuns {
                try database.execute(sql: "DROP TABLE IF EXISTS main.\(Self.quoted(table))")
            }
        }
        try migrator.migrate(databasePool)
        return true
    }

    /// The runs and waiting apply requests as `ImportMailRuleRuns` takes them, oldest first; a row the request's
    /// bounds refuse (only an unvalidated legacy row could be one) is left out, as the definitions import does.
    static func mailRuleRunImports(_ database: Database) throws -> [CoreAPIV1.MailRuleRunImport] {
        struct Waiting {
            let operationID: String
            let payload: String?
            let availableAt: Double?
            let nodeID: String?
            let queuedAt: Double
        }
        var waiting: [String: Waiting] = [:]
        if try database.tableExists("mail_rule_sync_pending", in: "main") {
            let columns = Set(try database.columns(in: "mail_rule_sync_pending", in: "main").map(\.name))
            let held = columns.contains("available_at") ? "available_at" : "NULL"
            let node = columns.contains("node_id") ? "node_id" : "NULL"
            for row in try Row.fetchAll(database, sql: """
                SELECT record_id, operation_id, payload_json, \(held) AS available_at, \(node) AS node_id, queued_at
                FROM main.mail_rule_sync_pending WHERE record_kind = ?
                """, arguments: [MailRuleApplyRecordV1.kind]) {
                waiting[row["record_id"]] = Waiting(
                    operationID: row["operation_id"], payload: row["payload_json"], availableAt: row["available_at"],
                    nodeID: row["node_id"], queuedAt: row["queued_at"]
                )
            }
        }
        var runs: [CoreAPIV1.MailRuleRunImport] = []
        var named: Set<String> = []
        func add(runID: String, ruleID: String, createdAt: Double, total: Int, enqueued: Int) {
            let request = waiting[runID]
            runs.append(.init(
                runID: runID, ruleID: ruleID, createdAt: max(createdAt, 0), totalItems: max(total, 0),
                enqueuedItems: max(enqueued, 0), nodeID: request?.nodeID.flatMap { $0.isEmpty ? nil : $0 }, requestJSON: request?.payload,
                deleted: request.map { $0.payload == nil }, operationID: request?.operationID,
                availableAt: request?.availableAt.map { max($0, 0) }
            ))
            named.insert(runID)
        }
        if try database.tableExists("mail_rule_runs", in: "main") {
            for row in try Row.fetchAll(database, sql: """
                SELECT id, rule_id, created_at, total_items, enqueued_items FROM main.mail_rule_runs ORDER BY created_at, id
                """) {
                add(runID: row["id"], ruleID: row["rule_id"], createdAt: row["created_at"], total: row["total_items"],
                    enqueued: row["enqueued_items"])
            }
        }
        // A request whose run row is gone still names its rule in its payload; a delete without one can't be sent.
        for (runID, request) in waiting.sorted(by: { ($0.value.queuedAt, $0.key) < ($1.value.queuedAt, $1.key) })
        where !named.contains(runID) {
            guard let payload = request.payload,
                  let object = try? JSONSerialization.jsonObject(with: Data(payload.utf8)) as? [String: Any],
                  let ruleID = object["ruleID"] as? String else { continue }
            add(runID: runID, ruleID: ruleID, createdAt: request.queuedAt, total: 0, enqueued: 0)
        }
        func fits(_ text: String?, _ minimum: Int, _ maximum: Int) -> Bool {
            guard let text else { return true }
            return text.count >= minimum && text.utf8.count <= maximum
        }
        return runs.filter {
            fits($0.runID, CoreAPIV1.mailRuleRunImportRunIDMinLength, CoreAPIV1.mailRuleRunImportRunIDMaxLength)
                && fits($0.ruleID, CoreAPIV1.mailRuleRunImportRuleIDMinLength, CoreAPIV1.mailRuleRunImportRuleIDMaxLength)
                && fits($0.nodeID, CoreAPIV1.mailRuleRunImportNodeIDMinLength, CoreAPIV1.mailRuleRunImportNodeIDMaxLength)
                && fits($0.requestJSON, CoreAPIV1.mailRuleRunImportRequestJSONMinLength,
                        CoreAPIV1.mailRuleRunImportRequestJSONMaxLength)
                && fits($0.operationID, CoreAPIV1.mailRuleRunImportOperationIDMinLength,
                        CoreAPIV1.mailRuleRunImportOperationIDMaxLength)
        }
    }

    /// Whether the old rule sync's tables still hold what the definitions import reads: a rule change waiting for
    /// the Node, or a Node rule parked here (`definitionsImport`, `legacyPendingDefinitionChanges`).
    static func mailRuleSyncHoldsDefinitions(_ database: Database) throws -> Bool {
        if try database.tableExists("mail_rule_sync_pending", in: "main"),
           try Bool.fetchOne(database, sql: "SELECT EXISTS(SELECT 1 FROM main.mail_rule_sync_pending WHERE record_kind = ?)",
                             arguments: [MailRuleRecordV1.kind]) == true {
            return true
        }
        if try database.tableExists("mail_rule_sync_remote", in: "main"),
           try Bool.fetchOne(database, sql: """
               SELECT EXISTS(SELECT 1 FROM main.mail_rule_sync_remote
                   WHERE deleted = 0 AND parked_reason IS NOT NULL AND payload_json IS NOT NULL)
               """) == true {
            return true
        }
        return false
    }

    // MARK: - Leaving a Node

    /// Leaving a Node account, once its Sync Node accounts are gone, before joining another
    /// (nothing calls it yet: kept for that flow): what this device knows about the Node's
    /// side goes. Templates and rules stay with the Direct accounts that
    /// remain; with the Node's side forgotten, a Sync Node connected later receives them all
    /// in its first upload. Refused while a Sync Node account remains.
    public func deleteSyncNodeRecordState() throws {
        // The sources are the core's: a store without a core file has none.
        if coreStorePath != nil, try coreReads().mailSources().contains(where: { $0.kind == .nodeBacked }) {
            throw PlainpostError.validationFailed("\(PlainpostNodeWording.process.productName) accounts remain; their sync state is kept.")
        }
        try databasePool.write { database in
            // A database the migrations haven't reached yet has none of these.
            for table in [
                "mail_template_outbox", "mail_template_remote",
                "writing_style_outbox", "writing_style_remote",
                "user_record_outbox", "user_record_remote", "user_record_repull",
            ] where try database.tableExists(table) {
                try database.execute(sql: "DELETE FROM \(table)")
            }
            if try database.tableExists("writing_style_state") {
                try database.execute(sql: "UPDATE writing_style_state SET node_checked = 0")
            }
        }
    }
}
