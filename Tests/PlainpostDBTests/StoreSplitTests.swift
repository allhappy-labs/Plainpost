import Foundation
import GRDB
@testable import PlainpostDB
import SQLite3
import XCTest

/// The store split (phase 4 plan, decisions 4 and 7; P4-f0): ImportPending and v109 on a migrated
/// app DB with a core file, in-flight sends, the blocked states, and the split store's TEMP triggers.
final class StoreSplitTests: XCTestCase {
    private var directories: [URL] = []

    override func tearDown() {
        for directory in directories { try? FileManager.default.removeItem(at: directory) }
        directories = []
    }

    private func appPath() throws -> String {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("store-split-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        directories.append(directory)
        return directory.appendingPathComponent("app.sqlite").path
    }

    /// A migrated app DB that kept its tables (no core attached): v108 plus v110, as every app DB
    /// on `main` before P4-f0.
    private func unsplitDatabase(seed: String = StoreSplitTests.seed) throws -> String {
        let path = try appPath()
        let store = try SQLiteMailStore(path: path, coreStore: .none)
        try store.migrate()
        XCTAssertEqual(store.storeSplitOutcome, .notAttempted)
        try store.databasePool.write { try $0.execute(sql: seed) }
        return path
    }

    /// One row of each kind ImportPending carries, and the caches beside them.
    static let seed = """
        INSERT INTO accounts (id, display_name, email, imap_host, smtp_host) VALUES ('acc', 'A', 'a@example.com', 'imap', 'smtp');
        INSERT INTO account_mail_sources (account_id, kind, generation, mode_changed_at) VALUES ('acc', 'direct', 1, 0);
        INSERT INTO mailboxes (id, account_id, name, path) VALUES ('mbx_inbox', 'acc', 'Inbox', 'INBOX');
        INSERT INTO messages (id, account_id, thread_id, from_email, subject, preview, body_text, body_html, smart_category, sent_at)
            VALUES ('m1', 'acc', 'thr_1', 'b@example.com', 'Quarterly plans', 'p', 'The plan', '<p>The plan</p>', 'primary', 100);
        INSERT INTO messages (id, account_id, thread_id, from_email, subject, preview, smart_category, sent_at)
            VALUES ('m2', 'acc', 'thr_2', 'c@example.com', 'Lunch', 'p', 'primary', 200);
        INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id, flags)
            VALUES ('acc', 'INBOX', 1, 1, 'm1', '\\Flagged');
        INSERT INTO mail_search_documents (message_id, account_id, sort_date, subject, is_seen, is_flagged, is_delegated,
            is_deleted, is_trash, is_inbox, is_sent, has_attachments, has_documents)
            VALUES ('m1', 'acc', 100, 'Quarterly plans', 0, 1, 0, 0, 0, 1, 0, 0, 0);
        INSERT INTO mail_labels (id, title, normalized_title, scope_account_id, created_at, updated_at, auto_done)
            VALUES ('lbl_1', 'Receipts', 'receipts', 'acc', 0, 0, 1);
        UPDATE mail_labels SET auto_done_since = 42 WHERE id = 'lbl_1';
        INSERT INTO drafts (id, payload_json, owner_account_id, ownership_kind) VALUES ('drf_1', '{"id":"drf_1","sendLater":1700000000}', 'acc', 'account');
        INSERT INTO send_requests (id, payload_json, owner_account_id, ownership_kind)
            VALUES ('sr_1', '{"status":"pending","approvals":[{"by":"me"}]}', 'acc', 'account');
        INSERT INTO direct_send_intents (draft_id, content_hash, account_id, state, created_at, updated_at, source_generation)
            VALUES ('drf_1', 'h1', 'acc', 'reserved', 0, 0, 1);
        INSERT INTO mail_queued_changes (operation_id, message_id, kind, removed_keys, was_flagged, shown_at)
            VALUES ('op_1', 'm1', 'archive', '[]', 0, 5);
        INSERT INTO auto_drafts (message_id, account_id, thread_key, replies_json, provider_id, model_id, created_at)
            VALUES ('m1', 'acc', 'thr_1', '[]', 'p', 'm', 0);
        INSERT INTO message_translations (message_id, target_language_id, source_fingerprint, provider_id, model_id,
            contract_version, body_kind, translated_body, created_at, updated_at)
            VALUES ('m2', 'de', 'f', 'p', 'm', 'v1', 'plain', 'Hallo', 0, 0);
        """

    /// Every row of every moved table in `schema`, as text, table by table.
    /// Every moved table's rows, by `columns` (nil: the table's own in `schema`). The core may add
    /// columns of its own (phase 5, decision 14: `messages.parent_rfc_message_id`,
    /// `provider_thread_id`, `header_thread_id`), so a copy is compared by the app DB's columns, which ImportPending
    /// copies.
    private static func dump(_ database: Database, schema: String, columns: [String: [String]]? = nil) throws -> [String: [String]] {
        var result: [String: [String]] = [:]
        for table in SQLiteMailStore.movedToCore where table != "mail_search_fts" {
            let list = try columns?[table] ?? Self.columns(database, schema: schema, table)
            // The core keeps a message's bodies in `message_bodies`: they read from there as the app DB's
            // columns read, an empty text and no HTML when the message has no row.
            let own = Set(try Self.columns(database, schema: schema, table))
            let selected = list.map { column -> String in
                guard table == "messages", !own.contains(column), ["body_text", "body_html"].contains(column) else {
                    return "\"\(column)\""
                }
                let value = "(SELECT \"\(column)\" FROM \(schema).message_bodies WHERE message_id = \(table).id)"
                return (column == "body_text" ? "COALESCE(\(value), '')" : value) + " AS \"\(column)\""
            }
            let rows = try Row.fetchAll(database, sql: "SELECT \(selected.joined(separator: ", ")) FROM \(schema).\(table)")
            result[table] = rows.map { $0.description }.sorted()
        }
        return result
    }

    private static func columns(_ database: Database, schema: String, _ table: String) throws -> [String] {
        try String.fetchAll(database, sql: "SELECT name FROM pragma_table_xinfo(?, ?) WHERE hidden = 0", arguments: [table, schema])
    }

    private static func tableSchemas(_ store: SQLiteMailStore, _ name: String) throws -> [String] {
        try store.databasePool.read {
            try String.fetchAll($0, sql: "SELECT schema FROM pragma_table_list WHERE name = ? ORDER BY schema", arguments: [name])
        }
    }

    private static func didSplit(_ outcome: StoreSplitOutcome) -> Bool {
        if case .split = outcome { return true }
        return false
    }

    // MARK: The gate

    /// A real migrated app DB and a core file: after v109 every moved name resolves to `core` alone,
    /// every row arrived, the Swift-owned tables kept theirs without their keys to moved tables.
    func testV109MovesEveryTableToTheCoreWithItsRows() throws {
        let path = try unsplitDatabase()
        let (before, appColumns) = try SQLiteMailStore(path: path, coreStore: .none).databasePool.read { database in
            (try Self.dump(database, schema: "main"),
             try Dictionary(uniqueKeysWithValues: SQLiteMailStore.movedToCore.map { ($0, try Self.columns(database, schema: "main", $0)) }))
        }
        XCTAssertEqual(before["messages"]?.count, 2)

        let store = try SQLiteMailStore(path: path)
        try store.migrate()
        guard case .split(let imported) = store.storeSplitOutcome else {
            return XCTFail("not split: \(store.storeSplitOutcome)")
        }
        XCTAssertEqual(imported, before.values.map(\.count).reduce(0, +))
        XCTAssertEqual(try store.storeSplitStatus(), .split)

        for table in SQLiteMailStore.movedToCore {
            XCTAssertEqual(try Self.tableSchemas(store, table), ["core"], table)
        }
        try store.databasePool.read { database in
            XCTAssertEqual(try Self.dump(database, schema: "core", columns: appColumns), before)
            // The core's own columns: the parent link comes from the copied headers; the provider thread and the
            // header thread ID are unset (the core's existing-rows pass and X-GM-THRID backfill fill them).
            XCTAssertEqual(
                try String.fetchAll(database, sql: "SELECT id || ' ' || quote(parent_rfc_message_id) || ' ' || quote(provider_thread_id) || ' ' || quote(header_thread_id) FROM core.messages ORDER BY id"),
                ["m1 NULL NULL NULL", "m2 NULL NULL NULL"]
            )
            // A message's bodies are in their own table (core schema 25): a row for the message that has any.
            XCTAssertEqual(
                try String.fetchAll(database, sql: "SELECT message_id || ' ' || body_text || ' ' || body_html FROM core.message_bodies"),
                ["m1 The plan <p>The plan</p>"]
            )
            // Exactly as they were: no trigger restamped the label's time during the copy.
            XCTAssertEqual(try Double.fetchOne(database, sql: "SELECT auto_done_since FROM mail_labels WHERE id = 'lbl_1'"), 42)
            // The FTS index was rebuilt from the copied documents.
            XCTAssertEqual(try String.fetchAll(database, sql: "SELECT d.message_id FROM mail_search_fts JOIN mail_search_documents d ON d.rowid = mail_search_fts.rowid WHERE mail_search_fts MATCH 'quarterly'"), ["m1"])
            // The Swift-owned rows stayed, with no key left to a moved table.
            XCTAssertEqual(try Int.fetchOne(database, sql: "SELECT count(*) FROM main.auto_drafts"), 1)
            XCTAssertEqual(try Int.fetchOne(database, sql: "SELECT count(*) FROM main.message_translations"), 1)
            let moved = Set(SQLiteMailStore.movedToCore)
            let tables = try String.fetchAll(database, sql: "SELECT name FROM main.sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite\\_%' ESCAPE '\\'")
            for table in tables {
                let targets = try String.fetchAll(database, sql: "SELECT \"table\" FROM pragma_foreign_key_list(?, 'main')", arguments: [table])
                XCTAssertTrue(targets.allSatisfy { !moved.contains($0) }, "\(table) still keys \(targets)")
            }
            // The core's triggers are all there again.
            XCTAssertEqual(
                try Int.fetchOne(database, sql: "SELECT count(*) FROM core.sqlite_master WHERE type = 'trigger'"),
                try Self.freshCoreTriggerCount()
            )
        }
        // Again: nothing to do.
        let reopened = try SQLiteMailStore(path: path)
        try reopened.migrate()
        XCTAssertEqual(reopened.storeSplitOutcome, .alreadySplit)
    }

    private static func freshCoreTriggerCount() throws -> Int {
        let queue = try DatabaseQueue()
        try queue.write { try $0.execute(sql: CoreStoreSchema.sql) }
        return try queue.read { try Int.fetchOne($0, sql: "SELECT count(*) FROM sqlite_master WHERE type = 'trigger'") ?? 0 }
    }

    /// The Swift-owned tables a fresh install ends with equal an upgraded DB's: v1–v108 create the
    /// moved tables and v109 drops them at once.
    func testAFreshInstallEndsWithTheSameAppSchemaAsAnUpgrade() throws {
        let fresh = try SQLiteMailStore(path: try appPath())
        try fresh.migrate()
        XCTAssertTrue(Self.didSplit(fresh.storeSplitOutcome), "\(fresh.storeSplitOutcome)")
        let upgraded = try SQLiteMailStore(path: try unsplitDatabase(seed: ""))
        try upgraded.migrate()
        let schema = { (store: SQLiteMailStore) in
            try store.databasePool.read {
                try String.fetchAll($0, sql: "SELECT type || ' ' || name || ' ' || coalesce(sql, '') FROM main.sqlite_master WHERE name <> 'grdb_migrations' ORDER BY type, name")
            }
        }
        XCTAssertEqual(try schema(fresh), try schema(upgraded))
        for table in SQLiteMailStore.movedToCore {
            XCTAssertEqual(try Self.tableSchemas(fresh, table), ["core"], table)
        }
    }

    /// GRDB runs each of these migrators on its own: a DB with v110 and no v109 (every app DB of
    /// `main` after P4-e1) gets v109 all the same.
    func testV109RunsOnADatabaseThatAlreadyHasV110() throws {
        let path = try unsplitDatabase(seed: "")
        let applied = try SQLiteMailStore(path: path, coreStore: .none).databasePool.read {
            try String.fetchAll($0, sql: "SELECT identifier FROM grdb_migrations WHERE identifier IN ('v109-store-split', 'v110-core-change-acks')")
        }
        XCTAssertEqual(applied, ["v110-core-change-acks"])
        let store = try SQLiteMailStore(path: path)
        try store.migrate()
        XCTAssertTrue(Self.didSplit(store.storeSplitOutcome), "\(store.storeSplitOutcome)")
    }

    // MARK: Sends in flight

    /// A send in flight at the switch (its process ended mid-delivery) doesn't hold the split back: it
    /// is copied as uncertain (`settleInFlightSends`), so the core never resends it. A Direct
    /// `submitting` intent becomes `uncertain`; a `sending` send request becomes `delivery_uncertain`,
    /// unless the journal carries its delivery (the journal settles that one), which stays `sending`.
    func testSendsInFlightAreImportedAsUncertainAndTheSplitRuns() throws {
        let path = try unsplitDatabase()
        let journaled = "00000000-0000-4000-8000-000000000001"
        try SQLiteMailStore(path: path, coreStore: .none).databasePool.write {
            try $0.execute(sql: "UPDATE direct_send_intents SET state = 'submitting'")
            try $0.execute(sql: #"UPDATE send_requests SET payload_json = '{"status":"sending","deliveryOperationID":"op-unrouted"}'"#)
            try $0.execute(sql: """
                INSERT INTO send_requests (id, payload_json, owner_account_id, ownership_kind)
                    VALUES ('sr_2', '{"status":"sending","deliveryOperationID":"\(journaled)"}', 'acc', 'account');
                INSERT INTO send_requests (id, payload_json, owner_account_id, ownership_kind)
                    VALUES ('sr_3', '{"status":"sent","deliveryOperationID":"op-done"}', 'acc', 'account');
                INSERT INTO mail_intent_journal (operation_id, account_id, kind, route, state, draft_id, created_at, updated_at)
                    VALUES ('\(journaled)', 'acc', 'send', 'node', 'pending', 'drf_1', 0, 0);
                """)
        }
        let store = try SQLiteMailStore(path: path)
        try store.migrate()
        XCTAssertTrue(Self.didSplit(store.storeSplitOutcome), "\(store.storeSplitOutcome)")
        XCTAssertEqual(try store.storeSplitStatus(), .split)
        XCTAssertEqual(try Self.tableSchemas(store, "direct_send_intents"), ["core"])
        try store.databasePool.read { database in
            XCTAssertEqual(
                try String.fetchOne(database, sql: "SELECT state FROM core.direct_send_intents WHERE draft_id = 'drf_1'"),
                "uncertain"
            )
            let statuses = try Dictionary(uniqueKeysWithValues: Row.fetchAll(
                database, sql: "SELECT id, json_extract(payload_json, '$.status') AS status FROM core.send_requests"
            ).map { (row: Row) -> (String, String) in (row["id"], row["status"]) })
            XCTAssertEqual(statuses, ["sr_1": "delivery_uncertain", "sr_2": "sending", "sr_3": "sent"])
        }
    }

    /// The settle itself, on the app DB's own tables: what it counts and what it leaves alone.
    func testSettleInFlightSendsCountsWhatItSettles() throws {
        let path = try unsplitDatabase()
        let store = try SQLiteMailStore(path: path, coreStore: .none)
        let settled = try store.databasePool.write { database -> Int in
            try database.execute(sql: """
                UPDATE direct_send_intents SET state = 'submitting';
                UPDATE send_requests SET payload_json = '{"status":"sending","deliveryOperationID":"op-1","to":["x@example.com"]}';
                """)
            return try SQLiteMailStore.settleInFlightSends(database, schema: "main", now: Date(timeIntervalSince1970: 500))
        }
        XCTAssertEqual(settled, 2)
        try store.databasePool.read { database in
            let intent = try XCTUnwrap(Row.fetchOne(database, sql: "SELECT state, updated_at FROM direct_send_intents"))
            XCTAssertEqual(intent["state"] as String, "uncertain")
            XCTAssertEqual(intent["updated_at"] as Double, 500)
            XCTAssertEqual(
                try String.fetchOne(database, sql: "SELECT payload_json FROM send_requests WHERE id = 'sr_1'"),
                #"{"status":"delivery_uncertain","deliveryOperationID":"op-1","to":["x@example.com"]}"#
            )
        }
        XCTAssertEqual(
            try store.databasePool.write { try SQLiteMailStore.settleInFlightSends($0, schema: "main") }, 0,
            "nothing is in flight any more"
        )
    }

    /// A failure between the copy and v109 drops nothing; the next launch copies again, once.
    func testAFailedSplitDropsNothingAndTheNextOneCopiesOnce() throws {
        let path = try unsplitDatabase()
        struct Stop: Error {}
        let failing = try SQLiteMailStore(path: path, storeSplitFailpoint: { throw Stop() })
        try failing.migrate()
        guard case .blocked(.importFailed) = failing.storeSplitOutcome else {
            return XCTFail("\(failing.storeSplitOutcome)")
        }
        XCTAssertEqual(try Self.tableSchemas(failing, "messages"), ["core", "main"])
        XCTAssertEqual(try failing.databasePool.read { try Int.fetchOne($0, sql: "SELECT count(*) FROM core.messages") }, 2)

        let store = try SQLiteMailStore(path: path)
        try store.migrate()
        XCTAssertTrue(Self.didSplit(store.storeSplitOutcome), "\(store.storeSplitOutcome)")
        XCTAssertEqual(try store.databasePool.read { try Int.fetchOne($0, sql: "SELECT count(*) FROM messages") }, 2)
    }

    /// A row the core can't take (here: a column it doesn't have) stops the split.
    func testARowThatCannotBeCopiedStopsTheSplit() throws {
        let path = try unsplitDatabase()
        try SQLiteMailStore(path: path, coreStore: .none).databasePool.write {
            try $0.execute(sql: "ALTER TABLE drafts ADD COLUMN extra TEXT")
        }
        let store = try SQLiteMailStore(path: path)
        try store.migrate()
        XCTAssertEqual(store.storeSplitOutcome, .blocked(.importFailed(table: "drafts", reason: "the core has no column extra")))
        XCTAssertEqual(try Self.tableSchemas(store, "drafts"), ["core", "main"])
    }

    func testASplitDatabaseWithoutItsCoreFileDoesNotOpen() throws {
        let path = try appPath()
        try SQLiteMailStore(path: path).migrate()
        XCTAssertThrowsError(try SQLiteMailStore(path: path, coreStore: .none)) { error in
            XCTAssertEqual(error as? CoreStoreAttachError, .coreStoreMissing(databasePath: path))
        }
    }

    // MARK: The split store

    /// A test's own core file is a seeding file (`CoreStoreSeeding`): its writer attaches it read-write.
    func testATestSeedingStoresWriterAttachesTheCoreReadWriteAndReadersReadOnly() throws {
        let store = try SQLiteMailStore(path: try appPath())
        try store.migrate()
        try store.databasePool.write { database in
            XCTAssertEqual(sqlite3_db_readonly(database.sqliteConnection, "core"), 0)
            try database.execute(sql: "INSERT INTO mailboxes (id, account_id, name, path) VALUES ('mbx', 'acc', 'Inbox', 'INBOX')")
        }
        try store.databasePool.read { database in
            XCTAssertEqual(sqlite3_db_readonly(database.sqliteConnection, "core"), 1)
            XCTAssertEqual(try Int.fetchOne(database, sql: "SELECT count(*) FROM core.mailboxes"), 1)
        }
    }

    /// The keys v109 dropped and the five app triggers it took with the moved tables are no Swift
    /// triggers any more (P4-f3): the writer attaches the core's file read-only, so nothing of
    /// Swift's reaches it, and what they did are the change log's follow-ups
    /// (`CoreChangeReplayerTests`: removed, softDeleted, rethreaded, threadsGainedMessage, draftSaved;
    /// `CoreMailStoreWriterLabelTests`: labelDeleted; `testDraftDeletedDoesWhatTheDraftsKeyDid`: draftDeleted) and
    /// account deletion's `PurgeAccountMail` (`CoreMailStoreWriterAccountTests`).
    func testTheSplitStoreHasNoSwiftTriggersOnTheCoresTables() throws {
        let store = try SQLiteMailStore(path: try unsplitDatabase())
        try store.migrate()
        guard case .split = store.storeSplitOutcome else { return XCTFail("\(store.storeSplitOutcome)") }
        let triggers = try store.databasePool.write { database in
            try String.fetchAll(database, sql: "SELECT name FROM temp.sqlite_master WHERE type = 'trigger'")
        }
        XCTAssertEqual(triggers, [])
    }

    /// A production store (P6-f; P4-f3 attached the beside file read-only on every connection): only
    /// ImportPending's own scoped attach opens the core's file, and it is gone after the split, on the
    /// writer and the readers alike. A store that isn't a test's seeding store refuses a moved table's write:
    /// the app DB has no such table.
    func testAProductionStoreAttachesNothingAfterItsSplit() throws {
        let path = try appPath()
        let core = SQLiteMailStore.coreStoreURL(besideDatabase: URL(fileURLWithPath: path))
        try FileManager.default.createDirectory(at: core.deletingLastPathComponent(), withIntermediateDirectories: true)
        try TestCoreStoreTemplate.ensure(at: core.path)
        // The writer core holds its file open (WAL), as the apps' does before the app DB opens.
        let writerCore = try DatabaseQueue(path: core.path)
        defer { try? writerCore.close() }
        try writerCore.read { _ = try Int.fetchOne($0, sql: "PRAGMA user_version") }
        let store = try SQLiteMailStore(path: path)
        try store.migrate()
        XCTAssertEqual(store.coreStorePath.map { URL(fileURLWithPath: $0).standardizedFileURL.path }, core.standardizedFileURL.path)
        XCTAssertFalse(store.coreStoreSeeding)
        XCTAssertEqual(try store.storeSplitStatus(), .split)
        try store.databasePool.write { database in
            XCTAssertEqual(sqlite3_db_readonly(database.sqliteConnection, "core"), -1, "not attached")
            XCTAssertThrowsError(try database.execute(sql: "INSERT INTO mailboxes (id, account_id, name, path) VALUES ('mbx', 'acc', 'Inbox', 'INBOX')"))
            XCTAssertEqual(SQLiteMailStore.coreStorePath(of: database), store.coreStorePath)
        }
        try store.databasePool.read { database in
            XCTAssertEqual(sqlite3_db_readonly(database.sqliteConnection, "core"), -1, "not attached")
        }
        XCTAssertGreaterThan(try writerCore.read { try Int.fetchOne($0, sql: "SELECT count(*) FROM mail_labels WHERE id LIKE 'builtin.%'") } ?? 0, 0,
                             "the split copied the built-in labels into the core's file")
    }
    // MARK: A core that has run (R4 B1, M2)

    /// The core's own file, written as the core's writer does (outside the app DB's connections).
    private static func writeCore(_ store: SQLiteMailStore, _ sql: String) throws {
        var configuration = Configuration()
        configuration.foreignKeysEnabled = false
        let queue = try DatabaseQueue(path: try XCTUnwrap(store.coreStorePath), configuration: configuration)
        defer { try? queue.close() }
        try queue.write { try $0.execute(sql: sql) }
    }

    private static let coreWroteADraftAndALogEntry = """
        INSERT INTO drafts (id, payload_json, owner_account_id, ownership_kind) VALUES ('drf_core', '{"id":"drf_core"}', 'acc', 'account');
        INSERT INTO core_changes (kind, ids, created) VALUES ('draftSaved', '["drf_core"]', 1);
        """

    /// The R4 B1 sequence: the split blocks, the core writes anyway (a draft, its change-log entry), and the next
    /// migrate, at launch or mid-session, would copy the app DB's older rows over it. It refuses, distinctly, and
    /// changes nothing on either side.
    func testABlockedSplitNeverOverwritesWhatTheCoreWroteSince() throws {
        let path = try unsplitDatabase()
        struct Stop: Error {}
        let blocked = try SQLiteMailStore(path: path, storeSplitFailpoint: { throw Stop() })
        try blocked.migrate()
        guard case .blocked(.importFailed) = blocked.storeSplitOutcome else { return XCTFail("\(blocked.storeSplitOutcome)") }
        try Self.writeCore(blocked, Self.coreWroteADraftAndALogEntry)
        let coreBefore = try blocked.databasePool.read { try Self.dump($0, schema: "core") }

        for _ in 0..<2 {
            let store = try SQLiteMailStore(path: path)
            try store.migrate()
            XCTAssertEqual(store.storeSplitOutcome, .blocked(.coreAlreadyLive(table: "core_changes")))
            XCTAssertEqual(try Self.tableSchemas(store, "drafts"), ["core", "main"], "nothing was dropped")
            try store.databasePool.read { database in
                XCTAssertEqual(try Self.dump(database, schema: "core"), coreBefore, "nothing the core wrote was deleted")
                XCTAssertEqual(try String.fetchAll(database, sql: "SELECT id FROM core.drafts ORDER BY id"), ["drf_1", "drf_core"])
            }
            XCTAssertEqual(try store.mailStoreStartupReport()?.splitBlock, .coreAlreadyLive(table: "core_changes"))
        }
    }

    /// Each of the core's own tables says it has run; so does a change log that was pruned empty.
    func testEveryCoreOnlyTableCountsAsTheCoreHavingRun() throws {
        let writes = [
            "core_sync_cursors": "INSERT INTO core_sync_cursors (account_id, mailbox_path, uid_validity) VALUES ('acc', 'INBOX', 1)",
            "core_mutations": """
                INSERT INTO core_mutations (id, kind, account_id, idempotency_key, payload_json, state, available_at, created_at, updated_at)
                VALUES ('mut_1', 'seen', 'acc', 'k1', '{}', 'queued', 0, 0, 0)
                """,
            "core_changes": """
                INSERT INTO core_changes (kind, ids, created) VALUES ('draftSaved', '[]', 1);
                DELETE FROM core_changes;
                """,
        ]
        for (table, sql) in writes {
            let path = try unsplitDatabase()
            let store = try SQLiteMailStore(path: path)
            try Self.writeCore(store, sql)
            try store.migrate()
            XCTAssertEqual(store.storeSplitOutcome, .blocked(.coreAlreadyLive(table: table)), table)
        }
    }

    /// R4 M2: the app DB is lost or replaced by a fresh one while the core's file survives. The fresh DB has
    /// nothing to bring across, so the core keeps every row it had (drafts, outbox, labels, sources), and the split
    /// runs (v109 only).
    func testAFreshAppDatabaseBesideALiveCoreKeepsTheCoresContent() throws {
        let path = try unsplitDatabase()
        let first = try SQLiteMailStore(path: path)
        try first.migrate()
        XCTAssertTrue(Self.didSplit(first.storeSplitOutcome), "\(first.storeSplitOutcome)")
        try Self.writeCore(first, Self.coreWroteADraftAndALogEntry)
        let coreBefore = try first.databasePool.read { try Self.dump($0, schema: "core") }
        XCTAssertFalse(coreBefore["drafts"]?.isEmpty ?? true)
        let corePath = try XCTUnwrap(first.coreStorePath)
        try first.databasePool.close()

        // The user deletes Plainpost.sqlite (and its WAL); `Core/` stays.
        for suffix in ["", "-wal", "-shm", ".migrate-lock"] { try? FileManager.default.removeItem(atPath: path + suffix) }
        XCTAssertTrue(FileManager.default.fileExists(atPath: corePath))

        let fresh = try SQLiteMailStore(path: path)
        try fresh.migrate()
        XCTAssertEqual(fresh.storeSplitOutcome, .split(importedRows: 0))
        XCTAssertEqual(try fresh.storeSplitStatus(), .split)
        try fresh.databasePool.read { database in
            XCTAssertEqual(try Self.dump(database, schema: "core"), coreBefore, "the core's user content is all there")
        }
    }

    /// A core file with rows that never ran (no core-only table written), beside a fresh app DB: still left alone.
    func testAFreshAppDatabaseNeverEmptiesTheCoresTables() throws {
        let seeded = try SQLiteMailStore(path: try unsplitDatabase())
        try seeded.migrate()
        let corePath = try XCTUnwrap(seeded.coreStorePath)
        let before = try seeded.databasePool.read { try Self.dump($0, schema: "core") }
        let path = try appPath()
        let fresh = try SQLiteMailStore(path: path, coreStore: .file(corePath))
        try fresh.migrate()
        XCTAssertEqual(fresh.storeSplitOutcome, .split(importedRows: 0))
        XCTAssertEqual(try fresh.databasePool.read { try Self.dump($0, schema: "core") }, before)
    }

    /// The other half of M2: an older app DB with mail of its own (restored from a backup) beside a core that has
    /// run since: neither side is overwritten; the split is blocked, distinctly.
    func testAnOlderAppDatabaseBesideALiveCoreBlocksTheSplit() throws {
        let live = try SQLiteMailStore(path: try unsplitDatabase())
        try live.migrate()
        try Self.writeCore(live, Self.coreWroteADraftAndALogEntry)
        let corePath = try XCTUnwrap(live.coreStorePath)
        let before = try live.databasePool.read { try Self.dump($0, schema: "core") }

        let restored = try SQLiteMailStore(path: try unsplitDatabase(), coreStore: .file(corePath))
        try restored.migrate()
        XCTAssertEqual(restored.storeSplitOutcome, .blocked(.coreAlreadyLive(table: "core_changes")))
        XCTAssertEqual(try restored.databasePool.read { try Self.dump($0, schema: "core") }, before)
        XCTAssertEqual(try restored.storeSplitStatus(), .pending)
    }

    // MARK: Trying again, and the startup report (R4 B1, M1, M5)

    /// Another process's write between the copy and v109 may be gone a moment later: the split tries again.
    func testASplitThatAnotherProcessInterruptedIsTriedAgain() throws {
        let path = try unsplitDatabase()
        let calls = LockedCounter()
        let store = try SQLiteMailStore(path: path, storeSplitFailpoint: {
            if calls.increment() == 1 { throw StoreSplitBlock.changedDuringImport(table: "messages") }
        })
        try store.migrate()
        XCTAssertTrue(Self.didSplit(store.storeSplitOutcome), "\(store.storeSplitOutcome)")
        XCTAssertEqual(calls.value, 2)
        XCTAssertNil(try store.mailStoreStartupReport()?.splitBlock)
    }

    /// A block that won't pass on its own is tried once.
    func testASplitThatCannotPassIsTriedOnce() throws {
        let calls = LockedCounter()
        struct Stop: Error {}
        let store = try SQLiteMailStore(path: try unsplitDatabase(), storeSplitFailpoint: {
            calls.increment()
            throw Stop()
        })
        try store.migrate()
        guard case .blocked(.importFailed) = store.storeSplitOutcome else { return XCTFail("\(store.storeSplitOutcome)") }
        XCTAssertEqual(calls.value, 1)
    }

    /// The writer records a block (the Mac app reads its service's), and a later split clears it and records the
    /// sends it marked "may have been sent", until the user has seen them.
    func testTheWriterRecordsItsSplitForTheApps() throws {
        let path = try unsplitDatabase()
        try SQLiteMailStore(path: path, coreStore: .none).databasePool.write {
            try $0.execute(sql: "UPDATE direct_send_intents SET state = 'submitting'")
            try $0.execute(sql: #"UPDATE send_requests SET payload_json = '{"status":"sending","deliveryOperationID":"op-1"}'"#)
        }
        struct Stop: Error {}
        let blocked = try SQLiteMailStore(path: path, storeSplitFailpoint: { throw Stop() })
        try blocked.migrate()
        let report = try XCTUnwrap(try blocked.mailStoreStartupReport())
        guard case .importFailed = report.splitBlock else { return XCTFail("\(report)") }
        XCTAssertEqual(report.settledSends, 0)

        // The app's own store (the Mac app never splits) reads the same report.
        let app = try SQLiteMailStore(path: path)
        try app.migrate(splitsStore: false)
        XCTAssertEqual(app.storeSplitOutcome, .notAttempted)
        XCTAssertEqual(try app.mailStoreStartupReport(), report)
        XCTAssertEqual(try app.storeSplitStatus(), .pending)

        let writer = try SQLiteMailStore(path: path)
        try writer.migrate()
        XCTAssertTrue(Self.didSplit(writer.storeSplitOutcome))
        XCTAssertEqual(try app.mailStoreStartupReport(), MailStoreStartupReport(splitBlock: nil, settledSends: 2))
        try app.acknowledgeSettledSends()
        XCTAssertEqual(try writer.mailStoreStartupReport()?.settledSends, 0)

        // A later start doesn't bring it back, and records the writer's core.
        let later = try SQLiteMailStore(path: path)
        try later.migrate()
        try later.recordWriterCoreStart(fault: "disk full")
        XCTAssertEqual(try app.mailStoreStartupReport(), MailStoreStartupReport(writerCoreFault: "disk full"))
        try later.recordWriterCoreStart(fault: nil)
        XCTAssertEqual(try app.mailStoreStartupReport(), MailStoreStartupReport())
    }

    /// No writer has reported (a store that never split): no report.
    func testAStoreNoWriterReportedOnHasNoReport() throws {
        let store = try SQLiteMailStore(path: try appPath(), coreStore: .none)
        try store.migrate()
        XCTAssertNil(try store.mailStoreStartupReport())
    }

    /// Mid-session migrates (account setup, the iPhone's Node bridge) pass `splitsStore: false`: they never split,
    /// whatever the split's state.
    func testANonWriterMigrateNeverSplits() throws {
        let path = try unsplitDatabase()
        let store = try SQLiteMailStore(path: path)
        try store.migrate(splitsStore: false)
        XCTAssertEqual(store.storeSplitOutcome, .notAttempted)
        XCTAssertEqual(try store.storeSplitStatus(), .pending)
        XCTAssertEqual(try store.databasePool.read { try Int.fetchOne($0, sql: "SELECT count(*) FROM core.messages") }, 0)
    }

    // MARK: A lost core file (R4 M3)

    /// The app DB was split, then `Core/` went (deleted, a partial restore): the writer's next start records a
    /// store reset before its core makes an empty file, so every consumer replays the new log from 0 and the apps
    /// say the storage was rebuilt, instead of skipping every new change below the old acks.
    func testASplitDatabaseWhoseCoreFileIsGoneIsAStoreReset() throws {
        let directory = URL(fileURLWithPath: try appPath()).deletingLastPathComponent()
        let databaseURL = directory.appendingPathComponent("Plainpost.sqlite")
        let core = SQLiteMailStore.coreStoreURL(besideDatabase: databaseURL)
        try FileManager.default.createDirectory(at: core.deletingLastPathComponent(), withIntermediateDirectories: true)
        try TestCoreStoreTemplate.ensure(at: core.path)
        // The writer core holds its file open (WAL), as the apps' does before the app DB opens.
        let firstCore = try DatabaseQueue(path: core.path)
        try firstCore.read { _ = try Int.fetchOne($0, sql: "PRAGMA user_version") }
        XCTAssertFalse(try SQLiteMailStore.markCoreStoreLostIfMissing(databaseURL: databaseURL), "no app DB yet")
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate(splitsStore: true)
        XCTAssertEqual(try store.storeSplitStatus(), .split)
        try store.acknowledgeCoreChanges(consumer: "ios-app", through: 500, epoch: "old-epoch")
        try store.acknowledgeCoreChanges(consumer: "mac-app", through: 480, pinsLog: false)
        XCTAssertFalse(try SQLiteMailStore.markCoreStoreLostIfMissing(databaseURL: databaseURL), "the core file is there")
        try store.databasePool.close()
        try firstCore.close()

        try FileManager.default.removeItem(at: core.deletingLastPathComponent())
        XCTAssertTrue(try SQLiteMailStore.markCoreStoreLostIfMissing(databaseURL: databaseURL))
        // The writer core makes its empty file and holds it open (WAL); the store opens on it.
        try FileManager.default.createDirectory(at: core.deletingLastPathComponent(), withIntermediateDirectories: true)
        try TestCoreStoreTemplate.ensure(at: core.path)
        let writerCore = try DatabaseQueue(path: core.path)
        defer { try? writerCore.close() }
        try writerCore.read { _ = try Int.fetchOne($0, sql: "PRAGMA user_version") }
        let reopened = try SQLiteMailStore(path: databaseURL.path)
        try reopened.migrate(splitsStore: true)
        for consumer in ["ios-app", "mac-app"] {
            XCTAssertEqual(try reopened.coreChangeAck(consumer: consumer), 0, consumer)
            XCTAssertNil(try reopened.coreChangeAckEpoch(consumer: consumer), "\(consumer) adopts the new file's epoch")
        }
        XCTAssertEqual(try reopened.mailStoreStartupReport()?.coreStoreLost, true)
        try reopened.acknowledgeCoreStoreLost()
        XCTAssertEqual(try reopened.mailStoreStartupReport()?.coreStoreLost, false)
    }

    /// An app DB that was never split (an older release's) has no core file to lose.
    func testAnUnsplitDatabaseWithoutACoreFileIsNotALostStore() throws {
        let path = try unsplitDatabase()
        XCTAssertFalse(try SQLiteMailStore.markCoreStoreLostIfMissing(databaseURL: URL(fileURLWithPath: path)))
    }

    func testTheWordsForAStoreTheCoreCannotUse() {
        let unusable = MailCantStartFault.text("The Plainpost core didn't open (pp_core_open -4).", storeUnusable: true)
        XCTAssertTrue(unusable.contains("can't be used"), unusable)
        XCTAssertTrue(unusable.contains("pp_core_open -4"), unusable)
        XCTAssertEqual(MailCantStartFault.text("disk full", storeUnusable: false), "disk full")
    }

    // MARK: One migrate at a time (R4 M8)

    /// The Mac app and its service migrate an upgraded database at once: one waits for the other, neither throws,
    /// and the service's split runs.
    func testTheAppAndItsServiceMigratingAtOnceBothSucceed() async throws {
        for _ in 0..<4 {
            let path = try appPath()
            let old = try SQLiteMailStore(path: path, coreStore: .none)
            try old.migrateForTesting(stoppingAfter: "v59-mac-new-mail-notifications")
            try old.databasePool.close()
            let service = try SQLiteMailStore(path: path)
            let app = try SQLiteMailStore(path: path)
            async let serviceMigrate: Void = Task.detached { try service.migrate(splitsStore: true) }.value
            async let appMigrate: Void = Task.detached { try app.migrate(splitsStore: false) }.value
            _ = try await (serviceMigrate, appMigrate)
            let outcome = service.storeSplitOutcome
            XCTAssertTrue(Self.didSplit(outcome) || outcome == .alreadySplit, "\(outcome)")
            XCTAssertEqual(try app.storeSplitStatus(), .split)
        }
    }

    /// The lock itself: a second migrate waits for the first, and gives up after its timeout.
    func testASecondMigrateWaitsForTheFirst() throws {
        let path = try appPath()
        let entered = DispatchSemaphore(value: 0)
        let release = DispatchSemaphore(value: 0)
        let holder = Thread {
            try? SQLiteMailStore.MigrationLock.withLock(besideDatabaseAt: path) {
                entered.signal()
                release.wait()
            }
        }
        holder.start()
        entered.wait()
        XCTAssertThrowsError(
            try SQLiteMailStore.MigrationLock.withLock(besideDatabaseAt: path, timeout: .milliseconds(100)) {}
        ) { XCTAssertEqual($0 as? MigrationLockError, .timedOut) }
        release.signal()
        var ran = false
        try SQLiteMailStore.MigrationLock.withLock(besideDatabaseAt: path, timeout: .seconds(5)) { ran = true }
        XCTAssertTrue(ran)
    }
}

private final class LockedCounter: @unchecked Sendable {
    private let lock = NSLock()
    private var count = 0
    var value: Int { lock.withLock { count } }
    @discardableResult func increment() -> Int { lock.withLock { count += 1; return count } }
}
