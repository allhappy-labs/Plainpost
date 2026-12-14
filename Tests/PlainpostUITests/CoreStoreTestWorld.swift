import Foundation
import GRDB
import PlainpostAccounts
import PlainpostCore
import PlainpostCoreBridge
@testable import PlainpostDB
import PlainpostProtocolTypes
import PlainpostSecrets
@testable import PlainpostUI
import SQLite3
import XCTest

/// A real Go core in a temp directory for the P4-e1 tests (read calls, the attach, change replay),
/// on macOS and the iOS simulator: a writer `PlainpostCore` that owns `core-mail.sqlite`, its own
/// IMAP fixture (`DebugStartIMAPFixture`, the phase 0 spike corpus) and a password account whose
/// credential `CoreSecretHost` reads from an in-memory vault, so `sync(…)` fills the store the way
/// the device sync does.
final class CoreStoreTestWorld: @unchecked Sendable {
    static let accountID = AccountID("acc_core_example_com")
    static let email = "core@example.com"

    let directory: URL
    let core: PlainpostCore
    var corePath: String { directory.appendingPathComponent("core-mail.sqlite").path }
    var client: CoreReadClient {
        let core = core
        return CoreReadClient { try core.callRaw($0) }
    }

    private actor Vault: CredentialVault {
        var records: [CredentialRecordKey: Data] = [:]
        func store(_ secret: Data, for key: CredentialRecordKey) async throws { records[key] = secret }
        func load(_ key: CredentialRecordKey) async throws -> Data? { records[key] }
        func remove(_ key: CredentialRecordKey) async throws { records[key] = nil }
        func loadOrCreate(_ keys: [CredentialRecordKey], create: @escaping @Sendable () throws -> [Data]) async throws -> [Data?] {
            keys.map { records[$0] }
        }
        func seed(_ key: CredentialRecordKey, _ value: String) { records[key] = Data(value.utf8) }
    }

    private let vault = Vault()

    init(role: CoreAPIV1.CoreRole = .writer, directory: URL? = nil) throws {
        let directory = directory ?? FileManager.default.temporaryDirectory
            .appendingPathComponent("core-store-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        self.directory = directory
        let host = CoreSecretHost(vault: vault)
        core = try PlainpostCore(
            configuration: .init(dataDirectory: directory, role: role, debugHooks: true, allowTestAnchors: true),
            hostHandler: { request in
                guard let result = try await host.answer(request) else { throw CancellationError() }
                return result
            })
    }

    func close() { core.close() }

    func removeFiles() {
        core.close()
        try? FileManager.default.removeItem(at: directory)
    }

    /// Serves `count` spike-corpus messages in INBOX and syncs them all into the core's store.
    func sync(messages count: Int) async throws {
        await vault.seed(MailCredentialKeys.imapPassword(Self.accountID), "pw")
        await vault.seed(MailCredentialKeys.smtpPassword(Self.accountID), "pw")
        guard case .debugIMAPFixtureStarted(let fixture) = try core.call(.debugStartIMAPFixture(.init(
            username: Self.email, password: "pw", messageCount: count))) else {
            throw NSError(domain: "CoreStoreTestWorld", code: 1, userInfo: [NSLocalizedDescriptionKey: "no IMAP fixture"])
        }
        try core.registerAccount(.init(
            accountID: Self.accountID.rawValue, email: Self.email, username: Self.email,
            servers: .init(imap: .init(host: fixture.host, port: fixture.port, security: .ssl),
                           smtp: .init(host: fixture.host, port: fixture.port, security: .implicitTLS)),
            authKind: .password,
            secretRefs: .init(imapPassword: PlainpostCore.secretRef(Self.accountID, .imapPassword),
                              smtpPassword: PlainpostCore.secretRef(Self.accountID, .smtpPassword))))
        _ = try await core.submit(.historicalSync(.init(accountID: Self.accountID.rawValue, mailbox: "INBOX")))
    }

    /// Runs SQL on the core's file through a connection of its own (fixtures only: the core is the
    /// file's one writer in the apps). Foreign keys are on, as the core has them.
    func execute(_ sql: String) throws {
        try Self.execute(sql, path: corePath)
    }

    static func execute(_ sql: String, path: String, foreignKeys: Bool = true) throws {
        var handle: OpaquePointer?
        guard sqlite3_open_v2(path, &handle, SQLITE_OPEN_READWRITE, nil) == SQLITE_OK, let db = handle else {
            throw NSError(domain: "sqlite", code: 1, userInfo: [NSLocalizedDescriptionKey: "open \(path)"])
        }
        defer { sqlite3_close(db) }
        sqlite3_busy_timeout(db, 5_000)
        var message: UnsafeMutablePointer<CChar>?
        // A fixture written for a `messages` row that holds its bodies (the Go core's query fixture) runs as the
        // core's own fixtures run it (`ExecAppScript`): the bodies end in `message_bodies`.
        // An app DB's own `messages` (an unsplit store's) still has the columns, and runs it as it is.
        let namesBodies = (sql.contains("body_text") || sql.contains("body_html")) && !sql.contains("message_bodies")
        let script = try namesBodies && coreMessages(db) ? SQLiteMailStore.appMailScript(sql) : sql
        let text = "PRAGMA foreign_keys = \(foreignKeys ? "ON" : "OFF"); " + script
        guard sqlite3_exec(db, text, nil, nil, &message) == SQLITE_OK else {
            let error = message.map { String(cString: $0) } ?? "unknown"
            sqlite3_free(message)
            throw NSError(domain: "sqlite", code: 2, userInfo: [NSLocalizedDescriptionKey: error])
        }
    }

    /// Whether the file's `messages` is the core's: there, and without the body columns.
    private static func coreMessages(_ db: OpaquePointer) throws -> Bool {
        var statement: OpaquePointer?
        let sql = "SELECT count(*), coalesce(sum(name = 'body_text'), 0) FROM pragma_table_info('messages')"
        guard sqlite3_prepare_v2(db, sql, -1, &statement, nil) == SQLITE_OK else { throw NSError(domain: "sqlite", code: 3) }
        defer { sqlite3_finalize(statement) }
        guard sqlite3_step(statement) == SQLITE_ROW else { throw NSError(domain: "sqlite", code: 4) }
        return sqlite3_column_int(statement, 0) > 0 && sqlite3_column_int(statement, 1) == 0
    }

    /// One integer from a read-only connection of the test's own.
    static func scalar(_ sql: String, path: String) throws -> Int {
        var handle: OpaquePointer?
        guard sqlite3_open_v2("file:\(path)?mode=ro", &handle, SQLITE_OPEN_READONLY | SQLITE_OPEN_URI, nil) == SQLITE_OK,
              let db = handle else { throw NSError(domain: "sqlite", code: 1) }
        defer { sqlite3_close(db) }
        var statement: OpaquePointer?
        guard sqlite3_prepare_v2(db, sql, -1, &statement, nil) == SQLITE_OK else { throw NSError(domain: "sqlite", code: 3) }
        defer { sqlite3_finalize(statement) }
        guard sqlite3_step(statement) == SQLITE_ROW else { throw NSError(domain: "sqlite", code: 4) }
        return Int(sqlite3_column_int64(statement, 0))
    }

    /// Strings from the core's file, on a read-only connection of the test's own.
    static func coreStrings(_ sql: String, _ arguments: [String] = [], path: String) throws -> [String] {
        var configuration = Configuration()
        configuration.readonly = true
        let queue = try DatabaseQueue(path: path, configuration: configuration)
        defer { try? queue.close() }
        return try queue.read { try String.fetchAll($0, sql: sql, arguments: StatementArguments(arguments)) }
    }

    // Synchronous reads for async tests (GRDB's async overloads want Sendable results).

    static func int(_ store: SQLiteMailStore, _ sql: String, onWriter: Bool = false) throws -> Int? {
        onWriter ? try store.databasePool.write { try Int.fetchOne($0, sql: sql) } : try store.databasePool.read { try Int.fetchOne($0, sql: sql) }
    }

    static func strings(_ store: SQLiteMailStore, _ sql: String, _ arguments: [String] = []) throws -> [String] {
        try store.databasePool.read { try String.fetchAll($0, sql: sql, arguments: StatementArguments(arguments)) }
    }

    /// Holds a write transaction (IMMEDIATE, as every GRDB write) that wrote the app DB, from `entered` until
    /// `release`.
    static func holdWrite(_ store: SQLiteMailStore, entered: DispatchSemaphore, release: DispatchSemaphore) throws {
        try store.databasePool.write { database in
            try database.execute(sql: "INSERT INTO core_change_acks (consumer, seq, updated_at) VALUES ('swift', 1, 0)")
            entered.signal()
            _ = release.wait(timeout: .now() + 10)
        }
    }

    /// The core query fixture (`core/store/sqlite/testdata`): accounts for the app DB, mail rows
    /// for either file. Both the Swift store and the Go core answer its cases alike (P4-a2).
    static func queryFixture(_ name: String) throws -> String {
        let testdata = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .appendingPathComponent("../../Services/PlainpostGo/core/store/sqlite/testdata").standardizedFileURL
        return try String(contentsOf: testdata.appendingPathComponent(name), encoding: .utf8)
    }

    /// The app-DB tables that move to the core (core/store/sqlite/schema.go, `movedTables`).
    static let movedTables = [
        "account_mail_sources", "account_sync_readiness", "sync_preferences", "mailbox_sync_preferences",
        "mailbox_sync_state", "mailboxes", "threads", "messages", "mailbox_messages", "incoming_message_attachments",
        "mail_labels", "message_label_assignments", "message_label_exclusions", "message_seen_intents",
        "mail_queued_changes", "mail_confirmed_changes", "auto_done_log",
        "mail_search_documents", "mail_search_fts", "mail_search_html_backfill", "mail_search_maintenance", "mail_search_state",
        "node_mirror_account_bootstrap", "node_mirror_attachment_links", "node_mirror_cursors",
        "node_mirror_membership_links", "node_mirror_message_links", "node_mirror_pass_state",
        "node_mirror_unread_counts", "mail_intent_journal", "mail_intent_batch_operations", "node_bulk_hidden",
        "node_bulk_jobs", "node_send_intents",
        "drafts", "direct_send_intents", "send_requests", "mail_rule_message_actions", "mail_rule_run_items",
    ]

    /// A migrated app DB at `path` with the moved tables dropped and the Swift-owned tables'
    /// keys to `messages` gone, the way P4-f's v109 store split leaves it (decision 4): a stand-in
    /// for the tests, which recreates each such table without the key, with its rows, indexes and
    /// triggers.
    static func splitAppDatabase(at path: String) throws {
        try SQLiteMailStore(path: path, coreStore: .none).migrate()
        var script = "PRAGMA legacy_alter_table = ON; BEGIN;"
        script += Self.movedTables.map { "DROP TABLE IF EXISTS \($0);" }.joined(separator: " ")
        let store = try SQLiteMailStore(path: path, coreStore: .none)
        for table in SQLiteMailStore.messageKeyedSwiftTables {
            let schema = try store.databasePool.read { database in
                try Row.fetchAll(database, sql: "SELECT type, sql FROM sqlite_master WHERE tbl_name = ? AND sql IS NOT NULL", arguments: [table])
            }
            guard let create: String = schema.first(where: { $0["type"] == "table" })?["sql"] else { continue }
            let others: [String] = schema.filter { $0["type"] != "table" }.map { $0["sql"] }
            script += """
                ALTER TABLE \(table) RENAME TO \(table)__presplit;
                \(create.replacingOccurrences(of: " REFERENCES messages(id) ON DELETE CASCADE", with: ""));
                INSERT INTO \(table) SELECT * FROM \(table)__presplit;
                DROP TABLE \(table)__presplit;
                \(others.map { $0 + ";" }.joined(separator: "\n"))
                """
        }
        script += "COMMIT;"
        try execute(script, path: path, foreignKeys: false)
    }
}
