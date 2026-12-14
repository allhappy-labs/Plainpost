import Foundation
import GRDB
import PlainpostCore
@testable import PlainpostDB
import PlainpostProtocolTypes
import PlainpostTestSupport
import XCTest

/// The app DB without `accounts` (core-account-registry design §2.5, CR-10): v117 on a pre-cutover DB, the schema walk
/// that keeps `AccountScopedTables` complete, and the janitor against the registry. Both apps run this store.
final class AppDatabaseWithoutAccountsTests: XCTestCase {
    private var directories: [URL] = []

    override func tearDown() {
        CoreAttachSeedingForTesting.isOn = false
        for directory in directories { try? FileManager.default.removeItem(at: directory) }
        directories = []
    }

    private func appPath() throws -> String {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("no-accounts-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        directories.append(directory)
        return directory.appendingPathComponent("app.sqlite").path
    }

    /// The tables v117 removes, and the caches it recreates.
    private static var gone: [String] { SQLiteMailStore.tablesDroppedWithAccounts + ["accounts"] }

    /// A row in every table v117 drops or recreates, as a pre-cutover device has them (the app DB's `accounts` and
    /// what keyed on it).
    private static let preCutoverRows = """
        INSERT OR IGNORE INTO accounts (id, display_name, email, imap_host, smtp_host) VALUES ('acc', 'A', 'a@example.com', 'imap', 'smtp');
        INSERT INTO account_authentication (account_id, method, state, updated_at) VALUES ('acc', 'google_oauth', 'reauthorization_required', 0);
        INSERT INTO account_deletion_intents (account_id, credential_record_keys_json, created_at, direct_source_generation, core_purge_json)
            VALUES ('acc', '[]', 0, 1, '{}');
        INSERT INTO local_account_orphan_owner_queue (owner_account_id, discovered_at) VALUES ('acc_gone', 0);
        INSERT INTO mail_rules (id, name, is_enabled, scope_account_id, created_at, updated_at) VALUES ('r1', 'Rule', 1, 'acc', 0, 0);
        INSERT INTO mail_rule_conditions (id, rule_id, ordinal, field, operator, value) VALUES ('c1', 'r1', 0, 'from', 'contains', 'x');
        INSERT INTO mail_rule_actions (rule_id, action) VALUES ('r1', 'archive');
        INSERT INTO mail_rule_unresolved_labels (rule_id, label_id) VALUES ('r1', 'lbl_elsewhere');
        INSERT INTO reminder_returns (job_id, account_id, rfc_message_ids_json, subject, sender, returned_at)
            VALUES ('job1', 'acc', '["<a@x>"]', 'S', 'b@example.com', 0);
        INSERT INTO reminder_return_messages (job_id, account_id, rfc_message_id) VALUES ('job1', 'acc', '<a@x>');
        INSERT INTO reminder_removed_mailboxes (logical_mailbox_id) VALUES ('AAAA');
        INSERT INTO inbox_notification_policies (account_id, policy) VALUES ('acc', 'all');
        INSERT INTO thread_summaries (account_id, thread_key, version, text, provider_id, model_id, created_at)
            VALUES ('acc', 'k', 'v', 'Summary', 'p', 'm', 0);
        INSERT INTO mac_new_mail_deliveries (id, account_id, kind, state, event_count, first_provider_arrival_at, expires_at,
            created_at, updated_at) VALUES ('d1', 'acc', 'individual', 'ready', 1, 0, 0, 0, 0);
        INSERT INTO mac_new_mail_events (id, account_id, message_id, state, provider_arrival_at, expires_at, delivery_id,
            created_at, updated_at) VALUES ('e1', 'acc', 'm1', 'assigned', 0, 0, 'd1', 0, 0);
        """

    /// What every app DB must look like after v117, whatever it started from.
    private func assertWithoutAccounts(_ store: SQLiteMailStore, file: StaticString = #filePath, line: UInt = #line) throws {
        try store.databasePool.read { database in
            for table in Self.gone {
                XCTAssertFalse(try SQLiteMailStore.tableExists(database, schema: "main", table), "\(table) is still there", file: file, line: line)
            }
            for table in SQLiteMailStore.cachesRecreatedWithoutAccounts {
                XCTAssertTrue(try SQLiteMailStore.tableExists(database, schema: "main", table), "\(table) is gone", file: file, line: line)
                XCTAssertEqual(try Int.fetchOne(database, sql: "SELECT count(*) FROM main.\(table) WHERE account_id = 'acc'"), 0,
                               "\(table) keeps the pre-cutover rows", file: file, line: line)
            }
            let keyed = try String.fetchAll(database, sql: """
                SELECT DISTINCT t.name FROM main.sqlite_master t, pragma_foreign_key_list(t.name, 'main') fk
                WHERE t.type = 'table' AND fk."table" IN (\(Self.gone.map { "'\($0)'" }.joined(separator: ", ")))
                """)
            XCTAssertEqual(keyed, [], "a key to a dropped table", file: file, line: line)
            // No trigger or view still names a dropped table (it would fail when it fires).
            let bodies = try Row.fetchAll(database, sql: "SELECT name, sql FROM main.sqlite_master WHERE type IN ('trigger', 'view') AND sql IS NOT NULL")
            for row in bodies {
                // Its statements, without string literals (a RAISE message may say "accounts").
                let sql = (row["sql"] as String).replacingOccurrences(of: "'[^']*'", with: "''", options: .regularExpression)
                for table in Self.gone where sql.range(of: "\\b\(table)\\b", options: .regularExpression) != nil {
                    XCTFail("\(row["name"] as String) names \(table)", file: file, line: line)
                }
            }
            XCTAssertEqual(try Row.fetchAll(database, sql: "PRAGMA main.foreign_key_check").count, 0, file: file, line: line)
            XCTAssertTrue(try Bool.fetchOne(
                database, sql: "SELECT EXISTS(SELECT 1 FROM grdb_migrations WHERE identifier = ?)",
                arguments: [SQLiteMailStore.appDatabaseWithoutAccountsMigration]) ?? false, file: file, line: line)
        }
        // The recreated tables take writes, with the Mac's event/delivery trigger still checking accounts agree.
        let n = UUID().uuidString
        try store.databasePool.write { database in
            try database.execute(sql: """
                INSERT INTO mac_new_mail_deliveries (id, account_id, kind, state, event_count, first_provider_arrival_at, expires_at,
                    created_at, updated_at) VALUES ('d_\(n)', 'acc2_x', 'individual', 'ready', 1, 0, 0, 0, 0);
                INSERT INTO mac_new_mail_events (id, account_id, message_id, state, provider_arrival_at, expires_at, delivery_id,
                    created_at, updated_at) VALUES ('e_\(n)', 'acc2_x', 'm_\(n)', 'assigned', 0, 0, 'd_\(n)', 0, 0);
                INSERT INTO thread_summaries (account_id, thread_key, version, text, provider_id, model_id, created_at)
                    VALUES ('acc2_x', 'k_\(n)', 'v', 'Summary', 'p', 'm', 0);
                """)
            XCTAssertThrowsError(try database.execute(sql: """
                INSERT INTO mac_new_mail_events (id, account_id, message_id, state, provider_arrival_at, expires_at, delivery_id,
                    created_at, updated_at) VALUES ('o_\(n)', 'acc2_y', 'mo_\(n)', 'assigned', 0, 0, 'd_\(n)', 0, 0)
                """), "the delivery-account trigger came back", file: file, line: line)
        }
    }

    // MARK: v117

    /// A device that never split (or whose split waited for a send): ImportPending, v109 and v117 in one `migrate`.
    /// Every dropped table still holds rows; nothing fails on them, and none is copied.
    func testV117DropsTheAccountTablesOfAnUnsplitPreCutoverDatabase() throws {
        let path = try appPath()
        let unsplit = try SQLiteMailStore(path: path, coreStore: .none)
        try unsplit.migrate()
        try unsplit.databasePool.write { try $0.execute(sql: StoreSplitTests.seed + Self.preCutoverRows) }
        XCTAssertTrue(try unsplit.databasePool.read { try SQLiteMailStore.tableExists($0, schema: "main", "accounts") },
                      "an unsplit store keeps accounts: its mail tables key on it")

        let store = try SQLiteMailStore(path: path)
        try store.migrate()
        guard case .split = store.storeSplitOutcome else { return XCTFail("not split: \(store.storeSplitOutcome)") }
        try assertWithoutAccounts(store)

        // Again: nothing to do, nothing fails.
        let reopened = try SQLiteMailStore(path: path)
        try reopened.migrate()
        XCTAssertEqual(reopened.storeSplitOutcome, .alreadySplit)
        try assertWithoutAccounts(reopened)
    }

    /// The device every pre-cutover install is: split long ago (v109–v116), its account tables still there with
    /// rows, the three caches still keyed on `accounts`. v117 drops and recreates them on the next open.
    func testV117DropsTheAccountTablesOfASplitPreCutoverDatabase() throws {
        let path = try appPath()
        // The legacy tables' shapes as an unsplit store still has them, to rebuild a pre-v117 split store from.
        let legacy = try SQLiteMailStore(path: try appPath(), coreStore: .none)
        try legacy.migrate()
        let legacySchema = try legacy.databasePool.read { database in
            try Self.gone.reversed().map { table -> [String] in
                try String.fetchAll(database, sql: "SELECT sql FROM main.sqlite_master WHERE tbl_name = ? AND sql IS NOT NULL ORDER BY type DESC, rowid",
                                    arguments: [table])
            }
        }
        let store = try SQLiteMailStore(path: path)
        try store.migrate()
        try store.databasePool.writeWithoutTransaction { database in
            try database.execute(sql: "PRAGMA foreign_keys = OFF")
            defer { try? database.execute(sql: "PRAGMA foreign_keys = ON") }
            for statements in legacySchema {
                for sql in statements { try database.execute(sql: sql) }
            }
            // The caches as v109 left them: keyed on accounts.
            for table in SQLiteMailStore.cachesRecreatedWithoutAccounts {
                let create = try XCTUnwrap(String.fetchOne(database, sql: "SELECT sql FROM main.sqlite_master WHERE type = 'table' AND name = ?", arguments: [table]))
                let others = try String.fetchAll(database, sql: "SELECT sql FROM main.sqlite_master WHERE type <> 'table' AND tbl_name = ? AND sql IS NOT NULL", arguments: [table])
                let keyed = create.replacingOccurrences(
                    of: "account_id TEXT NOT NULL", with: "account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE",
                    options: [], range: create.range(of: "account_id TEXT NOT NULL"))
                XCTAssertNotEqual(keyed, create, table)
                try database.execute(sql: "DROP TABLE main.\(table)")
                try database.execute(sql: keyed)
                for sql in others { try database.execute(sql: sql) }
            }
            try database.execute(sql: Self.preCutoverRows)
            try database.execute(sql: "DELETE FROM grdb_migrations WHERE identifier = ?", arguments: [SQLiteMailStore.appDatabaseWithoutAccountsMigration])
        }
        XCTAssertEqual(try store.databasePool.read {
            try String.fetchAll($0, sql: "SELECT DISTINCT m.name FROM main.sqlite_master m, pragma_foreign_key_list(m.name, 'main') fk WHERE m.type = 'table' AND fk.\"table\" = 'accounts' ORDER BY m.name")
        }, ["account_authentication", "inbox_notification_policies", "mac_new_mail_deliveries", "mac_new_mail_events", "mail_rules",
            "reminder_returns", "thread_summaries"], "the pre-cutover shape")

        let reopened = try SQLiteMailStore(path: path)
        try reopened.migrate()
        try assertWithoutAccounts(reopened)
    }

    /// Before the split the app DB's mail tables key on `accounts`: an unsplit store (DEBUG fixtures; a split a send
    /// in flight holds back) keeps it, and its accounts are its rows.
    func testAnUnsplitStoreKeepsItsAccountsUntilItSplits() throws {
        let store = try SQLiteMailStore(path: try appPath(), coreStore: .none)
        try store.migrate()
        try store.databasePool.write { try $0.execute(sql: "INSERT INTO accounts (id, display_name, email, imap_host, smtp_host) VALUES ('acc', 'A', 'a@example.com', 'imap', 'smtp')") }
        XCTAssertEqual(try store.readAccounts().map(\.id), [AccountID("acc")])
        XCTAssertFalse(try store.databasePool.read {
            try Bool.fetchOne($0, sql: "SELECT EXISTS(SELECT 1 FROM grdb_migrations WHERE identifier = ?)",
                              arguments: [SQLiteMailStore.appDatabaseWithoutAccountsMigration]) ?? true
        })
    }

    // MARK: The schema walk

    /// Every app-DB table with a column naming an account is the janitor's (`AccountScopedTables.all`) or exempt with
    /// a reason; a new table with one fails here until it says how its rows go. Stale entries fail too.
    func testEveryAccountColumnIsTheJanitorsOrExempt() throws {
        let store = try SQLiteMailStore(path: try appPath())
        try store.migrate()
        let columns = try store.databasePool.read { database -> [String: [String]] in
            let tables = try String.fetchAll(database, sql: """
                SELECT name FROM main.sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite\\_%' ESCAPE '\\' ORDER BY name
                """)
            var result: [String: [String]] = [:]
            for table in tables {
                let names = try String.fetchAll(database, sql: "SELECT name FROM pragma_table_info(?, 'main')", arguments: [table])
                    .filter { $0.lowercased().contains("account") }
                if !names.isEmpty { result[table] = names }
            }
            return result
        }
        XCTAssertFalse(columns.isEmpty)
        let listed = Dictionary(grouping: AccountScopedTables.all, by: \.table)
        for (table, names) in columns.sorted(by: { $0.key < $1.key }) {
            if AccountScopedTables.exempt[table] != nil { continue }
            guard let entries = listed[table] else {
                XCTFail("\(table) has \(names) but isn't in AccountScopedTables.all or exempt: say how its rows go")
                continue
            }
            XCTAssertEqual(Set(entries.map(\.column)), Set(names), "\(table): every account column is listed")
        }
        for entry in AccountScopedTables.all {
            XCTAssertEqual(columns[entry.table]?.contains(entry.column), true, "\(entry.table).\(entry.column) doesn't exist")
        }
        for table in AccountScopedTables.exempt.keys {
            XCTAssertNotNil(columns[table], "exempt \(table) has no account column")
        }
        XCTAssertNil(columns["accounts"])
    }

    // MARK: The janitor

    /// The janitor keeps a live account's rows and removes an orphan's, reading the registry; a store without a core
    /// (an unsplit test store) never runs it.
    func testTheJanitorRemovesOnlyAccountsTheRegistryDoesntHave() async throws {
        let path = try appPath()
        let store = try SQLiteMailStore(path: path)
        try store.migrate()
        CoreAttachSeedingForTesting.isOn = true
        let seeding = try SQLiteMailStore(path: path)
        try seeding.seedRegistryAccount(Account(
            id: AccountID("acc_live"), displayName: "Live", email: EmailAddress("live@example.com"),
            imapHost: "imap.example.com", smtpHost: "smtp.example.com"))
        CoreAttachSeedingForTesting.isOn = false
        try await store.databasePool.write { database in
            for account in ["acc_live", "acc_gone"] {
                try database.execute(sql: """
                    INSERT INTO thread_summaries (account_id, thread_key, version, text, provider_id, model_id, created_at)
                        VALUES (?, 'k', 'v', 'Summary', 'p', 'm', 0);
                    INSERT INTO auto_drafts (message_id, account_id, thread_key, replies_json, provider_id, model_id, created_at)
                        VALUES ('m_' || ?, ?, 'k', '[]', 'p', 'm', 0);
                    INSERT INTO message_translations (message_id, target_language_id, source_fingerprint, provider_id, model_id,
                        contract_version, body_kind, translated_body, created_at, updated_at, source_account_id)
                        VALUES ('m_' || ?, 'de', 'f', 'p', 'm', 'v1', 'plain', 'Hallo', 0, 0, ?);
                    """, arguments: [account, account, account, account, account])
            }
            // A translation kept with no fence names no account: it stays.
            try database.execute(sql: """
                INSERT INTO message_translations (message_id, target_language_id, source_fingerprint, provider_id, model_id,
                    contract_version, body_kind, translated_body, created_at, updated_at) VALUES ('m_legacy', 'de', 'f', 'p', 'm', 'v1', 'plain', 'Hallo', 0, 0)
                """)
        }
        let outcome = await AccountJanitor(store: store).run()
        XCTAssertEqual(outcome, .cleaned([AccountID("acc_gone")]))
        let left = try await store.databasePool.read { database in
            [
                try String.fetchAll(database, sql: "SELECT account_id FROM thread_summaries"),
                try String.fetchAll(database, sql: "SELECT account_id FROM auto_drafts"),
                try String.fetchAll(database, sql: "SELECT coalesce(source_account_id, '-') FROM message_translations ORDER BY 1"),
            ]
        }
        XCTAssertEqual(left, [["acc_live"], ["acc_live"], ["-", "acc_live"]])
        let again = await AccountJanitor(store: store).run()
        XCTAssertEqual(again, .cleaned([]))

        let unsplit = try SQLiteMailStore(path: try appPath(), coreStore: .none)
        try unsplit.migrate()
        let skipped = await AccountJanitor(store: unsplit).run()
        XCTAssertEqual(skipped, .skipped)
    }
}
