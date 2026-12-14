import Foundation
import GRDB
import XCTest
import PlainpostTestSupport
import PlainpostCoreTestSupport
@testable import PlainpostCore
@testable import PlainpostDB
import PlainpostProtocolTypes

/// Decision 14's data move (P6-u3): a device's app DB, as an older release left it (R4-F2's legacy-database
/// fixtures: migrated only as far as that release did, rows put in by its schema), upgraded and split as the writer
/// does, then the definitions copied into the core once (`importDefinitionsIfNeeded`): the splits and overrides (the
/// rules, reminder returns and alert policies went with v117, CR-10), and the changes the app DB's outboxes still
/// waited to send, which arrive in the core's outbox under their own
/// operation IDs (so an edit made offline before the switch still reaches the Node, as the same operation).
final class DefinitionsImportTests: XCTestCase {
    private var directories: [URL] = []

    override func tearDown() {
        for directory in directories { try? FileManager.default.removeItem(at: directory) }
        directories = []
    }

    private static let release = "v107-mail-queued-changes"
    private static let ruleOperation = "6f1d2c3b-4a59-4e6f-8a7b-9c0d1e2f3a4b"
    private static let deletedRuleOperation = "0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"
    private static let splitOperation = "11111111-2222-4333-8444-555555555555"
    private static let overrideOperation = "22222222-3333-4444-8555-666666666666"
    private static let seenOperation = "33333333-4444-4555-8666-777777777777"

    func testALegacyAppDBsDefinitionsAndWaitingChangesArriveInTheCore() throws {
        let path = try legacyDatabase()
        let store = try SQLiteMailStore(path: path)
        try store.migrate(splitsStore: true)
        guard case .split = store.storeSplitOutcome else { return XCTFail("\(store.storeSplitOutcome)") }

        XCTAssertTrue(try store.importDefinitionsIfNeeded())
        XCTAssertFalse(try store.importDefinitionsIfNeeded(), "once")

        // The app DB's own rules, reminder returns and alert policies went with v117 (CR-10): every install imported
        // them before, so a store upgraded past it has none to import. Its splits and overrides still arrive.
        XCTAssertNil(try store.mailRule(id: "rule_legacy"))
        XCTAssertEqual(try store.inboxSplits().map(\.id.rawValue), ["notifications", "newsletters", "updates", "receipts"])
        XCTAssertEqual(try store.senderSplitOverrides().map(\.address), ["anna@x.com"])
        XCTAssertEqual(try store.inboxNotificationPolicy(accountID: AccountID("acc_legacy")), .default)
        XCTAssertEqual(try store.definitions([.reminderReturns]).reminderReturns ?? [], [])

        // The waiting changes, under their own operation IDs.
        let rules = try store.coreUserRecordOutbox(kind: MailRuleRecordV1.kind)
        XCTAssertEqual(rules.map(\.operationID), [Self.ruleOperation, Self.deletedRuleOperation])
        XCTAssertEqual(rules.map(\.recordID), ["rule_legacy", "rule_gone"])
        XCTAssertEqual(try MailRuleRecordV1.decode(XCTUnwrap(rules[0].payload)).name, "Receipts (edited offline)")
        XCTAssertNil(rules[1].payload, "a delete")
        XCTAssertEqual(try store.coreUserRecordOutbox(kind: InboxSplitRecordV1.kind).map(\.operationID), [Self.splitOperation])
        XCTAssertEqual(try store.coreUserRecordOutbox(kind: SenderSplitRecordV1.kind).map(\.operationID), [Self.overrideOperation])
        XCTAssertEqual(try store.coreUserRecordOutbox(kind: ReminderSeenRecordV1.kind).map(\.operationID), [Self.seenOperation])
        // Swift's kinds stay Swift's: the label's change waits where it was.
        XCTAssertEqual(try store.coreUserRecordOutbox(kind: MailLabelRecordV1.kind).count, 0)
        XCTAssertEqual(try store.userRecordPendingChanges(kind: MailLabelRecordV1.kind).map(\.recordID), ["here"])
        // The existing-mail request is the core's since v118 (#82): its run arrives; with no Node named (a request
        // older than v84's node_id) there is nowhere to send it.
        XCTAssertTrue(try store.importMailRuleRunsIfNeeded())
        XCTAssertEqual(try store.mailRuleRun(id: "run-1").ruleID, "rule_legacy")
        XCTAssertEqual(try store.coreUserRecordOutbox(kind: MailRuleApplyRecordV1.kind).count, 0)

        // Marked in the core: a store opened later (the next launch) doesn't import again, and a change made since
        // stays.
        try store.deleteInboxSplit(id: InboxSplitID("receipts"))
        let next = try SQLiteMailStore(path: path)
        try next.migrate(splitsStore: true)
        XCTAssertFalse(try next.importDefinitionsIfNeeded())
        XCTAssertNotNil(try next.definitions([.notificationPolicies]).importedAt)
        XCTAssertFalse(try next.inboxSplits().contains { $0.id.rawValue == "receipts" })
    }

    private static let heldApplyOperation = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
    private static let undoneApplyOperation = "bbbbbbbb-cccc-4ddd-8eee-ffffffffffff"

    /// v118 (#82, CR-10) on a pre-v118 app DB with existing-mail runs and Node requests still waiting: a held
    /// request, an Undo's delete of one that had left, and a finished run. A store with no installed writer leaves
    /// the tables for the writer; the import (the definitions first, which read the same tables) hands the runs and
    /// the waiting changes to the core under their own operation IDs, the held one with its window, and drops the six
    /// tables. Once.
    func testV118HandsTheRunsAndWaitingNodeRequestsToTheCoreThenDropsTheTables() throws {
        let path = try legacyDatabase()
        let legacy = try DatabaseQueue(path: path)
        let heldUntil = 4_102_444_800.0 // 2100: still inside its Undo window
        let heldPayload = String(decoding: try MailRuleApplyRecordV1.encode(
            runID: "rule_run_held", ruleID: "rule_legacy", requestedAt: Date(timeIntervalSince1970: 1_800_000_000)
        ), as: UTF8.self)
        try legacy.write { database in
            try database.execute(sql: """
                DELETE FROM mail_rule_sync_pending WHERE record_kind = 'mail_rule_apply.v1';
                INSERT INTO mail_rule_runs (id, rule_id, created_at, total_items, enqueued_items) VALUES
                    ('rule_run_held', 'rule_legacy', 1800000000, 2, 0),
                    ('rule_run_undone', 'rule_legacy', 1800000010, 1, 0),
                    ('rule_run_done', 'rule_legacy', 1800000020, 3, 3);
                INSERT INTO mail_rule_sync_repull (id, account_ids_json) VALUES (1, '["acc_legacy"]');
                INSERT INTO mail_rule_node_status (rule_id, revision, payload_json) VALUES ('rule_legacy', 1, NULL);
                """)
            try database.execute(sql: """
                INSERT INTO mail_rule_sync_pending
                    (record_kind, record_id, operation_id, payload_json, queued_at, available_at, node_id)
                VALUES ('mail_rule_apply.v1', 'rule_run_held', ?, ?, 5, ?, 'node-a'),
                       ('mail_rule_apply.v1', 'rule_run_undone', ?, NULL, 6, NULL, 'node-a')
                """, arguments: [Self.heldApplyOperation, heldPayload, heldUntil, Self.undoneApplyOperation])
        }
        try legacy.close()

        let store = try SQLiteMailStore(path: path)
        try store.migrate(splitsStore: true)
        guard case .split = store.storeSplitOutcome else { return XCTFail("\(store.storeSplitOutcome)") }
        func remaining() throws -> [String] {
            try store.databasePool.read { database in
                try SQLiteMailStore.tablesDroppedWithMailRuleRuns.filter { try database.tableExists($0, in: "main") }
            }
        }
        XCTAssertEqual(try remaining(), ["mail_rule_runs", "mail_rule_sync_pending", "mail_rule_sync_remote",
                                         "mail_rule_node_status", "mail_rule_sync_repull"],
                       "no installed writer: the runs wait for one (v117 took the unresolved labels)")

        XCTAssertTrue(try store.importMailRuleRunsIfNeeded())
        XCTAssertEqual(try remaining(), [])
        XCTAssertNotNil(try store.definitions([.notificationPolicies]).importedAt, "the definitions went first")
        XCTAssertEqual(try store.coreUserRecordOutbox(kind: MailRuleRecordV1.kind).map(\.operationID),
                       [Self.ruleOperation, Self.deletedRuleOperation])

        XCTAssertEqual(try store.mailRuleRun(id: "rule_run_done"), MailRuleRun(
            id: "rule_run_done", ruleID: "rule_legacy", messageIDs: [], totalItemCount: 3, enqueuedItemCount: 3,
            completedItemCount: 0, failedItemCount: 0
        ))
        XCTAssertEqual(try store.mailRuleRun(id: "rule_run_held").totalItemCount, 2)
        let requests = try store.coreUserRecordOutbox(kind: MailRuleApplyRecordV1.kind).sorted { $0.recordID < $1.recordID }
        XCTAssertEqual(requests.map(\.recordID), ["rule_run_held", "rule_run_undone"])
        XCTAssertEqual(requests.map(\.operationID), [Self.heldApplyOperation, Self.undoneApplyOperation])
        XCTAssertEqual(requests[0].payload.map { String(decoding: $0, as: UTF8.self) }, heldPayload)
        XCTAssertNil(requests[1].payload, "Undo's delete stays a delete")
        let held = try store.databasePool.read { database in
            try Row.fetchAll(database, sql: """
                SELECT record_id, node_id, available_at FROM core.core_user_record_outbox WHERE kind = ? ORDER BY record_id
                """, arguments: [MailRuleApplyRecordV1.kind])
        }
        XCTAssertEqual(held.map { $0["node_id"] as String? }, ["node-a", "node-a"])
        XCTAssertEqual(held.map { $0["available_at"] as Double? }, [heldUntil, nil], "the held request keeps its window")

        XCTAssertFalse(try store.importMailRuleRunsIfNeeded(), "once")
        let next = try SQLiteMailStore(path: path)
        try next.migrate(splitsStore: true)
        XCTAssertEqual(try next.mailRuleRun(id: "rule_run_done").enqueuedItemCount, 3)
    }

    /// A store whose old rule tables hold nothing to hand over drops them in `migrate()`, with no writer.
    func testV118DropsEmptyRuleTablesInMigrate() throws {
        let url = SQLiteTestFiles.databaseURL("definitions-import-v118-empty")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.databasePool.read { database in
            for table in SQLiteMailStore.tablesDroppedWithMailRuleRuns {
                XCTAssertFalse(try database.tableExists(table, in: "main"), table)
            }
            XCTAssertTrue(try Bool.fetchOne(
                database, sql: "SELECT EXISTS(SELECT 1 FROM grdb_migrations WHERE identifier = ?)",
                arguments: [SQLiteMailStore.mailRuleRunsInCoreMigration]
            ) ?? false)
        }
    }

    /// What the import leaves out (a waiting change whose IDs the Node can't take) or the core refuses is counted
    /// for its log line: those rows stay only in the app DB's tables, which the drop-tables migration must keep.
    func testTheImportCountsWhatItLeavesOutAndWhatTheCoreRefused() throws {
        let path = try legacyDatabase()
        let legacy = try DatabaseQueue(path: path)
        try legacy.write { database in
            try database.execute(sql: """
                INSERT INTO mail_rule_sync_pending(record_kind, record_id, operation_id, payload_json, queued_at)
                VALUES ('mail_rule.v1', 'rule with spaces', '77777777-8888-4999-8aaa-bbbbbbbbbbbb', NULL, 4)
                """)
        }
        try legacy.close()
        let store = try SQLiteMailStore(path: path)
        try store.migrate(splitsStore: true)

        var left = DefinitionsImportLeftOut()
        let request = try store.definitionsImport(now: Date(), leftOut: &left)
        XCTAssertEqual(left.pendingBadIdentifier, 1)
        XCTAssertEqual(left.recordsOverBounds + left.recordsOverLimit + left.pendingOverBounds + left.pendingOverLimit, 0)
        XCTAssertFalse(request.pendingChanges?.contains { $0.recordID == "rule with spaces" } ?? true)

        left.count(CoreAPIV1.ImportUserRecordsResult(
            outcomes: [.imported, .unchanged, .invalid, .unknownAccount, .missingReturn, .unsupportedKind], seq: 1,
            importedAt: 1, pendingOutcomes: [.queued, .unchanged, .invalid, .unsupportedKind]
        ))
        XCTAssertEqual(left.refusedRecords, 4)
        XCTAssertEqual(left.refusedPending, 2)
    }

    /// A new device: the app DB's three seeded defaults are its first splits, and nothing waits for the Node.
    func testAFreshDeviceImportsTheDefaultSplits() throws {
        let url = SQLiteTestFiles.databaseURL("definitions-import-fresh")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        XCTAssertEqual(try store.inboxSplits(), InboxSplitCatalog.defaults)
        XCTAssertNotNil(try store.definitions([.inboxSplits]).importedAt)
        for kind in [MailRuleRecordV1.kind, InboxSplitRecordV1.kind, SenderSplitRecordV1.kind, ReminderSeenRecordV1.kind] {
            XCTAssertEqual(try store.coreUserRecordOutbox(kind: kind).count, 0, kind)
        }
    }

    /// The triage requests read the core's stored definitions: the host sends no splits, overrides or returns.
    func testTheTriageContextLeavesTheDefinitionsToTheCore() throws {
        let url = SQLiteTestFiles.databaseURL("definitions-import-triage")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let context = try store.coreTriageContext()
        XCTAssertNil(context.splits)
        XCTAssertNil(context.overrides)
        XCTAssertNil(context.returns)
    }

    // MARK: - The legacy app DB

    /// An app DB as `release` left it, with definitions and waiting changes in it.
    private func legacyDatabase() throws -> String {
        let directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("definitions-import-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        directories.append(directory)
        let path = directory.appendingPathComponent("Plainpost.sqlite").path
        let old = try SQLiteMailStore(path: path, coreStore: .none)
        try old.migrateForTesting(stoppingAfter: Self.release)
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys]
        let receipts = InboxSplit(
            id: InboxSplitID("receipts"), title: "Receipts", source: .category([.finance]), position: 4,
            alsoShowInImportant: false, updatedAt: Date(timeIntervalSince1970: 1_800_000_000)
        )
        var offline = try MailRule.validated(
            id: "rule_legacy", name: "Receipts (edited offline)", scope: .allAccounts,
            conditions: [.init(field: .subject, operator: .contains, value: "Receipt")], actions: [.markAsRead],
            labelIDs: ["here"], createdAt: Date(timeIntervalSince1970: 1_800_000_000),
            updatedAt: Date(timeIntervalSince1970: 1_800_000_100)
        )
        offline.labelIDs = ["here"]
        let override = SenderSplitOverride(
            address: "anna@x.com", target: .split(receipts.id), updatedAt: Date(timeIntervalSince1970: 1_800_000_000)
        )
        try old.databasePool.write { database in
            try database.execute(sql: """
                INSERT INTO accounts(id, display_name, email, imap_host, smtp_host)
                VALUES ('acc_legacy', 'Legacy', 'me@legacy.example', 'imap', 'smtp');
                INSERT INTO mail_labels(id, title, normalized_title, description, smart_inbox_enabled, created_at, updated_at)
                VALUES ('here', 'Here', 'here', '', 0, 0, 0);
                INSERT INTO mail_rules(id, name, is_enabled, scope_account_id, created_at, updated_at)
                VALUES ('rule_legacy', 'Receipts', 1, NULL, 1800000000, 1800000000);
                INSERT INTO mail_rule_conditions(id, rule_id, ordinal, field, operator, value)
                VALUES ('c1', 'rule_legacy', 0, 'subject', 'contains', 'Receipt');
                INSERT INTO mail_rule_actions(rule_id, action) VALUES ('rule_legacy', 'markAsRead');
                INSERT INTO mail_rule_label_actions(rule_id, label_id, ordinal) VALUES ('rule_legacy', 'here', 0);
                INSERT INTO mail_rule_unresolved_labels(rule_id, label_id) VALUES ('rule_legacy', 'elsewhere');
                INSERT INTO inbox_notification_policies(account_id, policy) VALUES ('acc_legacy', 'none');
                INSERT INTO reminder_returns(job_id, account_id, rfc_message_ids_json, subject, sender, returned_at, seen_at, alert_settled)
                VALUES ('job-1', 'acc_legacy', '["<m1@x.test>"]', 'Lunch', 'Ada', 1800000000, 1800000500, 1);
                INSERT INTO reminder_return_messages(job_id, account_id, rfc_message_id) VALUES ('job-1', 'acc_legacy', '<m1@x.test>');
                """)
            try database.execute(
                sql: "INSERT INTO inbox_splits(id, payload_json, position, updated_at) VALUES ('receipts', ?, 4, 1800000000)",
                arguments: [String(decoding: try encoder.encode(receipts), as: UTF8.self)]
            )
            try database.execute(
                sql: "INSERT INTO sender_split_overrides(address, record_id, target_split_id, updated_at) VALUES (?, ?, 'receipts', 1800000000)",
                arguments: [override.address, override.recordID]
            )
            // The rule sync's waiting changes: an edit made offline, a delete, an existing-mail request (Swift's).
            for (kind, record, operation, payload, queuedAt) in [
                (MailRuleRecordV1.kind, "rule_legacy", Self.ruleOperation,
                 Optional(String(decoding: try MailRuleRecordV1.encode(offline, extraLabelIDs: ["elsewhere"]), as: UTF8.self)), 1.0),
                (MailRuleRecordV1.kind, "rule_gone", Self.deletedRuleOperation, nil, 2.0),
                (MailRuleApplyRecordV1.kind, "run-1", "44444444-5555-4666-8777-888888888888",
                 Optional(String(decoding: try MailRuleApplyRecordV1.encode(
                     runID: "run-1", ruleID: "rule_legacy", requestedAt: Date(timeIntervalSince1970: 1_800_000_000)
                 ), as: UTF8.self)), 3.0),
            ] {
                try database.execute(
                    sql: """
                        INSERT INTO mail_rule_sync_pending(record_kind, record_id, operation_id, payload_json, queued_at)
                        VALUES (?, ?, ?, ?, ?)
                        """,
                    arguments: [kind, record, operation, payload, queuedAt]
                )
            }
            // The other kinds' waiting changes: the split, the override, a seen record, and a label (Swift's).
            for (kind, record, operation, payload) in [
                (InboxSplitRecordV1.kind, "receipts", Self.splitOperation, try InboxSplitRecordV1.encode(receipts)),
                (SenderSplitRecordV1.kind, override.recordID, Self.overrideOperation, try SenderSplitRecordV1.encode(override)),
                (ReminderSeenRecordV1.kind, "job-1", Self.seenOperation,
                 try ReminderSeenRecordV1.encode(jobID: "job-1", seenAt: Date(timeIntervalSince1970: 1_800_000_500))),
                (MailLabelRecordV1.kind, "here", "55555555-6666-4777-8888-999999999999", Data(#"{"kind":"mail_label.v1"}"#.utf8)),
            ] {
                try database.execute(
                    sql: """
                        INSERT INTO user_record_outbox(kind, record_id, operation_id, payload_json, queued_at)
                        VALUES (?, ?, ?, ?, 1)
                        """,
                    arguments: [kind, record, operation, String(decoding: payload, as: UTF8.self)]
                )
            }
        }
        try old.databasePool.close()
        return path
    }
}
