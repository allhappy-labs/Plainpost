import Foundation
import GRDB
import PlainpostCore
import SQLite3

/// The store split (phase 4 plan, decisions 4 and 7; P4-f0) and the write boundary (decisions 5
/// and 6; P4-f3).
///
/// The moved tables (decision 2, `movedToCore`) live in the Go core's `core-mail.sqlite`: only the core
/// writes them, and Swift reads them through the core (`coreReads()`, phase 5 plan, decision 5). Release
/// connections of the app DB don't attach the file (phase 6 plan, decision 8; P6-f); only ImportPending and
/// v109 below attach it, on the writer's connection, for the copy only. A DEBUG seeding store's connections
/// attach it as `core` (`CoreStoreSeeding`).
///
/// - `ImportPending` (decision 7): before v109 drops anything, the writer copies every row of every
///   moved table into the core's file, in one transaction on that file, and checks the counts. It
///   is the one Swift write into the core's file, through a read-write attach of its own that it
///   detaches once the copy and v109 are done. A send in flight at the switch (its process ended
///   mid-delivery) is copied as uncertain (`settleInFlightSends`): the core never resends it, and
///   it shows as "may have been sent" for the user to check, as any interrupted send does. If a
///   row can't be copied, v109 doesn't run: the app DB keeps its tables (unqualified names read
///   `main` first) and the apps show "Mail storage update didn't finish".
/// - v109 drops the moved tables from the app DB, and recreates each Swift-owned table that had a
///   key to one of them without that key, keeping its rows, indexes and triggers. What those keys
///   cascaded, and the five app triggers on moved tables, are the core's change log's follow-ups
///   (`CoreChangeReplayer`, decision 10) and account deletion's `PurgeAccountMail`.
/// - Tests (and the DEBUG seeded Mac app) seed the moved tables through `SQLiteMailStore`'s write
///   methods over a read-write attach: `CoreStoreSeeding`, DEBUG only, never a production default.
///
/// There is no other migration code: on a fresh install v1–v108 still create the moved tables in
/// the app DB, and v109 drops them (empty) at once.
extension SQLiteMailStore {
    /// Where a store finds the core's file (read through the core's reader for it; release connections don't
    /// attach it, P6-f).
    public enum CoreStoreAttachment: Equatable, Sendable {
        /// The apps and tools: `Core/core-mail.sqlite` beside the app DB, when it
        /// exists (the writer core creates it before the app DB opens). Under XCTest instead a file
        /// of the store's own beside the database (`<database>.core/core-mail.sqlite`), made from the
        /// core's schema when missing, so every test store runs on the split store; that file is a
        /// test's seeding file (`CoreStoreSeeding`), and a reader core opens its directory
        /// (`TestCoreReaders`, P5-r0b).
        case automatic
        /// This file, which must exist. `writable: false` (the P4-e1 tests)
        /// never splits; `writable: true` is the file's writer store: it splits (ImportPending
        /// through its own read-write attach), and under XCTest it is a seeding file
        /// (`CoreStoreSeeding`).
        case file(String, writable: Bool = true)
        /// No core file: the app DB keeps its tables and never splits.
        case none
    }

    /// The tables of a v108 app DB that moved to the core (decision 2, as built in P4-a1;
    /// `movedTables` in core/store/sqlite/schema.go), in the core schema's order: parents first.
    public static let movedToCore: [String] = [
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

    /// The store-split migration's identifier. v110 (`core_change_acks`) was registered first, as a
    /// pure addition: each migration here has a migrator of its own, so v109 runs on a DB that has
    /// v110 alike.
    public static let storeSplitMigration = "v109-store-split"

    /// The last migration a writer's `migrate()` applies before ImportPending and v109: every migration that
    /// creates a moved table comes before it (pinned by `StoreSplitWriterOrderTests`).
    public static let lastMigrationBeforeSplit = "v108-mailbox-selectable"

    /// Whether the database's writer (the Mac service) has migrated it past every step that creates a moved
    /// table: v109 ran, or `lastMigrationBeforeSplit` did (a store migrated before the split, or one whose split
    /// waits for sends). A process that isn't the writer (the Mac app, the CLI on the installed store) runs its
    /// `migrate(splitsStore: false)` only then: on a fresh install it would otherwise create the moved tables in
    /// the app DB beside the writer's migrate, and one created after v109 dropped them would shadow the core's
    /// for good (an unqualified name reads `main` first). Opens the file read-only; false while it doesn't exist.
    public static func writerHasMigrated(databaseAt path: String) -> Bool {
        guard FileManager.default.fileExists(atPath: path) else { return false }
        var configuration = Configuration()
        configuration.readonly = true
        guard let queue = try? DatabaseQueue(path: path, configuration: configuration) else { return false }
        defer { try? queue.close() }
        return (try? queue.read { database in
            guard try Bool.fetchOne(
                database, sql: "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'grdb_migrations')"
            ) ?? false else { return false }
            return try Bool.fetchOne(
                database, sql: "SELECT EXISTS(SELECT 1 FROM grdb_migrations WHERE identifier IN (?, ?))",
                arguments: [storeSplitMigration, lastMigrationBeforeSplit]
            ) ?? false
        }) ?? false
    }

    /// Waits up to `timeout` for `writerHasMigrated`; false when it never did.
    public static func waitForWriterMigration(
        databaseAt path: String, timeout: Duration, poll: Duration = .milliseconds(50)
    ) -> Bool {
        let clock = ContinuousClock()
        let deadline = clock.now + timeout
        while !writerHasMigrated(databaseAt: path) {
            guard clock.now < deadline else { return false }
            Thread.sleep(forTimeInterval: Double(poll.components.seconds) + Double(poll.components.attoseconds) / 1e18)
        }
        return true
    }

    /// The core's file beside an app database, as the apps' writer core creates it:
    /// `<database folder>/Core/core-mail.sqlite` (`PlainpostCoreRuntime.dataDirectory(besideDatabase:)`).
    public static func coreStoreURL(besideDatabase databaseURL: URL) -> URL {
        databaseURL.deletingLastPathComponent()
            .appendingPathComponent("Core", isDirectory: true)
            .appendingPathComponent("core-mail.sqlite")
    }

    /// A test store's own core file: `<database>.core/core-mail.sqlite` (P5-r0b; `<database>-core.sqlite`
    /// before). A core opens `core-mail.sqlite` in the directory it's given, so a reader core reads a test
    /// store's file with `dataDirectory = <database>.core`, with no ABI change.
    public static func testCoreStorePath(forDatabaseAt path: String) -> String {
        testCoreStoreDirectory(forDatabaseAt: path) + "/core-mail.sqlite"
    }

    /// A test store's core directory: `<database>.core`.
    public static func testCoreStoreDirectory(forDatabaseAt path: String) -> String { path + ".core" }

    /// Test stores use their own core file: in a test process, and in the processes a test starts (a service
    /// or CLI under test opens the same database), which inherit `testCoreStoresEnvironmentKey`.
    /// Always false in release builds (R4 M9): neither XCTest nor the environment can turn a release
    /// process's test paths on (`MacCoreStoreWait`, the CLI's wait for the service, test core files).
    static let testCoreStoresEnvironmentKey = "PLAINPOST_TEST_CORE_STORES"
    #if DEBUG
    public static let runsUnderXCTest: Bool = {
        if NSClassFromString("XCTestCase") != nil {
            setenv(testCoreStoresEnvironmentKey, "1", 1)
            return true
        }
        return ProcessInfo.processInfo.environment[testCoreStoresEnvironmentKey] == "1"
    }()
    #else
    public static let runsUnderXCTest = false
    #endif

    /// What a store attaches: the file, whether this store is the file's writer store (its
    /// `migrate()` may run ImportPending and v109), and whether its writable connection attaches
    /// it read-write for seeding (DEBUG test configuration only; `CoreStoreSeeding`).
    struct ResolvedCoreStore: Equatable {
        var path: String
        var splits: Bool
        var seeding: Bool
        #if DEBUG
        /// Under XCTest, the store's hold on the test reader core of `path` (`TestCoreReaders`): the
        /// store's connections keep this value (their attach), so the reader stays open while the
        /// store lives and closes after the last store on the file goes.
        var testReaderLease: TestCoreReaders.Lease?
        #endif

        static func == (lhs: ResolvedCoreStore, rhs: ResolvedCoreStore) -> Bool {
            lhs.path == rhs.path && lhs.splits == rhs.splits && lhs.seeding == rhs.seeding
        }
    }

    static func resolveCoreStore(
        _ attachment: CoreStoreAttachment, databasePath: String, readOnly: Bool
    ) throws -> ResolvedCoreStore? {
        #if DEBUG
        // Under XCTest every store's core reads go through a real reader core (P5-r0b): the test bootstrap
        // (`PlainpostCoreTestSupport`) installs its factory, and the store holds its file's reader.
        if runsUnderXCTest {
            TestCoreReaders.bootstrapIfLinked()
            guard var resolved = try resolveCoreStoreFile(attachment, databasePath: databasePath, readOnly: readOnly) else {
                return nil
            }
            resolved.testReaderLease = TestCoreReaders.lease(forCoreFile: resolved.path)
            return resolved
        }
        #endif
        return try resolveCoreStoreFile(attachment, databasePath: databasePath, readOnly: readOnly)
    }

    private static func resolveCoreStoreFile(
        _ attachment: CoreStoreAttachment, databasePath: String, readOnly: Bool
    ) throws -> ResolvedCoreStore? {
        switch attachment {
        case .none:
            return nil
        case .file(let path, let writable):
            let splits = writable && !readOnly
            return ResolvedCoreStore(path: path, splits: splits, seeding: splits && CoreStoreSeeding.testFile)
        case .automatic:
            #if DEBUG
            if runsUnderXCTest {
                // A test that opened a real writer core beside its database (`Core/core-mail.sqlite`,
                // as the apps do) attaches that one, as the app does: read-only, unless the test
                // seeds through the store (`CoreAttachSeedingForTesting`).
                let beside = coreStoreURL(besideDatabase: URL(fileURLWithPath: databasePath))
                if FileManager.default.fileExists(atPath: beside.path) {
                    return ResolvedCoreStore(
                        path: beside.path, splits: !readOnly,
                        seeding: !readOnly && (CoreAttachSeedingForTesting.isOn || CoreStoreSeeding.debugApp)
                    )
                }
                let path = testCoreStorePath(forDatabaseAt: databasePath)
                try TestCoreStoreTemplate.ensure(at: path)
                return ResolvedCoreStore(path: path, splits: !readOnly, seeding: !readOnly)
            }
            #endif
            let url = coreStoreURL(besideDatabase: URL(fileURLWithPath: databasePath))
            guard FileManager.default.fileExists(atPath: url.path) else { return nil }
            return ResolvedCoreStore(path: url.path, splits: !readOnly, seeding: !readOnly && CoreStoreSeeding.debugApp)
        }
    }

    /// `file:<path>?mode=ro` (or `mode=rw`), the path percent-encoded so `?`, `#` and `%` in it stay
    /// part of it.
    static func coreAttachURI(_ path: String, writable: Bool = false) -> String {
        var allowed = CharacterSet.urlPathAllowed
        allowed.remove(charactersIn: "?#%")
        return "file:\(path.addingPercentEncoding(withAllowedCharacters: allowed) ?? path)?mode=\(writable ? "rw" : "ro")"
    }

    // MARK: Attach

    /// The SQL function every connection of a store answers with the store's core file (NULL without one):
    /// how a static read inside an app-DB transaction finds the store's core reader with no attach (P6-f).
    static let coreStorePathFunction = "plainpost_core_store_path"

    /// The core file of the store `database`'s connection belongs to (`coreStorePathFunction`); nil when the
    /// store has none, or the connection isn't a store's.
    static func coreStorePath(of database: Database) -> String? {
        guard let statement = try? database.cachedStatement(sql: "SELECT \(coreStorePathFunction)()"),
              let path = try? String.fetchOne(statement), !path.isEmpty else {
            return nil
        }
        return path
    }

    #if DEBUG
    /// DEBUG seeding stores only (P6-f; release connections never attach the core's file): attaches the
    /// core's file on `database`: read-only, or read-write on a writable connection of a seeding store
    /// (`seeding`).
    static func attachCore(_ database: Database, path: String, seeding: Bool) throws {
        let attached = try Bool.fetchOne(
            database, sql: "SELECT EXISTS(SELECT 1 FROM pragma_database_list WHERE name = ?)", arguments: [coreSchemaName]
        ) ?? false
        if !attached {
            try database.execute(
                sql: "ATTACH DATABASE ? AS \(coreSchemaName)",
                arguments: [coreAttachURI(path, writable: seeding && !database.configuration.readonly)]
            )
        }
    }
    #endif

    /// Detaches the core's file.
    static func detachCore(_ database: Database) throws {
        let attached = try Bool.fetchOne(
            database, sql: "SELECT EXISTS(SELECT 1 FROM pragma_database_list WHERE name = ?)", arguments: [coreSchemaName]
        ) ?? false
        if attached { try database.execute(sql: "DETACH DATABASE \(coreSchemaName)") }
    }

    /// Runs `body` with the core's file attached read-write on `database`, the writer's connection:
    /// ImportPending's copy and v109, the one Swift write into the core's file (decision 7). The scoped
    /// attach (P6-f): the only attach of the core's file in release, for `body` only; it is detached
    /// afterwards, whatever `body` did. A DEBUG seeding store's connection gets its own attach back.
    static func withImportAttach<T>(
        _ database: Database, path: String, seeding: Bool, _ body: () throws -> T
    ) throws -> T {
        try detachCore(database)
        try database.execute(sql: "ATTACH DATABASE ? AS \(coreSchemaName)", arguments: [coreAttachURI(path, writable: true)])
        defer {
            try? detachCore(database)
            #if DEBUG
            if seeding { try? attachCore(database, path: path, seeding: true) }
            #endif
        }
        return try body()
    }

    /// The app DB is split: it has no `messages` of its own, and it was migrated (it has `accounts`, or v109 ran:
    /// v117 drops `accounts` after the split, CR-10).
    static func isSplit(_ database: Database) throws -> Bool {
        let row = try Row.fetchOne(database, sql: """
            SELECT
                EXISTS(SELECT 1 FROM main.sqlite_master WHERE type = 'table' AND name = 'accounts') AS hasAccounts,
                EXISTS(SELECT 1 FROM main.sqlite_master WHERE type = 'table' AND name = 'messages') AS hasMessages
            """)
        guard !(row?["hasMessages"] as Bool? ?? true) else { return false }
        return try (row?["hasAccounts"] as Bool? ?? false) || storeSplitApplied(database)
    }

    /// Whether v109 ran on this database (it may lack the migrations table).
    static func storeSplitApplied(_ database: Database) throws -> Bool {
        guard try Bool.fetchOne(
            database, sql: "SELECT EXISTS(SELECT 1 FROM main.sqlite_master WHERE type = 'table' AND name = 'grdb_migrations')"
        ) ?? false else { return false }
        return try Bool.fetchOne(
            database, sql: "SELECT EXISTS(SELECT 1 FROM main.grdb_migrations WHERE identifier = ?)",
            arguments: [storeSplitMigration]
        ) ?? false
    }

    // MARK: Status

    /// Where the split stands, read from the database (any process may ask: the Mac app reads what
    /// its service's migrate did).
    public func storeSplitStatus() throws -> StoreSplitStatus {
        guard coreStorePath != nil else { return .notAttached }
        return try databasePool.read { database in
            if try Self.storeSplitApplied(database) { return .split }
            guard try Bool.fetchOne(
                database, sql: "SELECT EXISTS(SELECT 1 FROM main.sqlite_master WHERE type = 'table' AND name = 'messages')"
            ) ?? false else { return .split }
            return .pending
        }
    }

    /// The writer core started its file over and couldn't carry the old file's user content over yet: the old
    /// file waits beside it (`core-mail.sqlite.reset-<ts>` after a schema change, core/store/sqlite/carryover.go,
    /// or `core-mail.sqlite.held-<ts>` after Reset Mail Storage) and the next start tries again. Nothing is lost;
    /// the apps say the update didn't finish.
    public var coreStoreCarryOverPending: Bool {
        guard let coreStorePath else { return false }
        return !Self.coreStoreFilesAside(coreStorePath: coreStorePath).isEmpty
    }

    /// The older core files waiting beside `coreStorePath` for their user content to come over: aside
    /// (`.reset-`) and held (`.held-`) ones, without their sidecars.
    public static func coreStoreFilesAside(coreStorePath: String) -> [URL] {
        coreStoreFiles(coreStorePath: coreStorePath, suffixes: [".reset-", ".held-"])
    }

    /// The older core files whose carry-over the writer core gave up on (STO-1): after its last attempt it renamed
    /// the aside or held file `core-mail.sqlite.failed-<ts>` (core/store/sqlite/carryover.go), kept for support and
    /// never tried again. The drafts, outbox mail and queued changes in it didn't come back. Oldest first.
    public static func coreStoreFilesGivenUp(coreStorePath: String) -> [URL] {
        coreStoreFiles(coreStorePath: coreStorePath, suffixes: [".failed-"])
    }

    /// `coreStoreFilesGivenUp` beside this store's core file (none without one).
    public var coreStoreCarryOverGivenUp: [URL] {
        guard let coreStorePath else { return [] }
        return Self.coreStoreFilesGivenUp(coreStorePath: coreStorePath)
    }

    /// The files named `<core file><suffix>…` beside the core file, without their sidecars, oldest first (the
    /// suffixes end in the Unix-nanosecond time they were moved, all the same width).
    private static func coreStoreFiles(coreStorePath: String, suffixes: [String]) -> [URL] {
        let url = URL(fileURLWithPath: coreStorePath)
        let directory = url.deletingLastPathComponent()
        let prefixes = suffixes.map { url.lastPathComponent + $0 }
        let names = (try? FileManager.default.contentsOfDirectory(atPath: directory.path)) ?? []
        return names.filter { name in
            prefixes.contains { name.hasPrefix($0) } && !name.hasSuffix("-wal") && !name.hasSuffix("-shm")
                && !name.hasSuffix("-journal")
        }.sorted().map { directory.appendingPathComponent($0) }
    }

    /// What this store's last `migrate()` did about the split.
    public var storeSplitOutcome: StoreSplitOutcome { storeSplitState.value }

    /// Sends the switch finds half done, now copied into the core (decision 7, revised in P4-g): the
    /// process that started them ended mid-delivery, and the Swift engine that could have finished
    /// them is gone, so a split that waited for them would wait for good. A Direct send between
    /// reserving and its result becomes `uncertain`; an approved send mid-delivery that no journal
    /// intent carries becomes `delivery_uncertain` (one the journal carries stays `sending`: the
    /// mail-intent router and `ServiceApprovedSendRouting` settle it from its intent). Neither is
    /// ever sent again; both show as "may have been sent" for the user to check Sent. Sends
    /// already uncertain, a Node send whose acknowledgement was lost and a journaled send stay as
    /// they are: the core and the router resolve those as before. Returns the sends marked.
    @discardableResult
    static func settleInFlightSends(_ database: Database, schema: String, now: Date = Date()) throws -> Int {
        try database.execute(
            sql: "UPDATE \(schema).direct_send_intents SET state = 'uncertain', updated_at = ? WHERE state = 'submitting'",
            arguments: [now.timeIntervalSince1970]
        )
        var settled = database.changesCount
        try database.execute(sql: """
            UPDATE \(schema).send_requests
            SET payload_json = json_set(payload_json, '$.status', 'delivery_uncertain')
            WHERE json_extract(payload_json, '$.status') = 'sending'
              AND NOT EXISTS (
                SELECT 1 FROM \(schema).mail_intent_journal journal
                WHERE journal.operation_id = json_extract(send_requests.payload_json, '$.deliveryOperationID'))
            """)
        settled += database.changesCount
        return settled
    }

    // MARK: ImportPending + v109

    /// `ImportPending` then v109, on the writer, through a read-write attach of the core's file
    /// that only this copy uses (`withImportAttach`). Called by `migrate()` once v1–v108 have run.
    /// A block that may pass on its own (another process wrote between the copy and v109, or kept
    /// the database busy) is tried again a few times first. Whatever it ends with is recorded in
    /// the app DB (`mailStoreStartupReport()`), where both apps read it (the Mac app reads its
    /// service's).
    func splitStoreIfReady() -> StoreSplitOutcome {
        guard let coreStorePath, coreStoreSplits, !readOnly else { return .notAttempted }
        let seeding = coreStoreSeeding
        var outcome = StoreSplitOutcome.notAttempted
        var settledSends = 0
        for (attempt, delay) in Self.splitRetryDelays.enumerated() {
            if attempt > 0 { Thread.sleep(forTimeInterval: delay) }
            do {
                outcome = try databasePool.writeWithoutTransaction { database -> StoreSplitOutcome in
                    if try Self.storeSplitApplied(database) { return .alreadySplit }
                    return try Self.withImportAttach(database, path: coreStorePath, seeding: seeding) {
                        try Self.importAndSplit(database, failpoint: storeSplitFailpoint, settledSends: &settledSends)
                    }
                }
            } catch {
                outcome = .blocked(.importFailed(table: "", reason: String(describing: error)))
            }
            guard case .blocked(let block) = outcome, block.mayPassOnRetry else { break }
        }
        recordStoreSplit(outcome, settledSends: settledSends)
        return outcome
    }

    /// The pauses before each try of the split: a first try, then up to three more.
    static let splitRetryDelays: [TimeInterval] = [0, 0.25, 0.5, 1]

    /// ImportPending and v109 on `database`, the core's file attached read-write.
    private static func importAndSplit(
        _ database: Database, failpoint: (@Sendable () throws -> Void)?, settledSends: inout Int
    ) throws -> StoreSplitOutcome {
        let imported: ImportPendingResult
        do {
            imported = try importPending(database)
        } catch let failure as StoreSplitBlock {
            return .blocked(failure)
        }
        do {
            try runStoreSplit(database, failpoint: failpoint, copied: imported.copied)
        } catch let failure as StoreSplitBlock {
            return .blocked(failure)
        }
        settledSends = imported.settledSends
        return .split(importedRows: imported.copiedRows)
    }

    /// What ImportPending did: the rows it copied, and the sends in flight it settled as "may have
    /// been sent" (`settleInFlightSends`).
    struct ImportPendingResult: Equatable {
        var copiedRows: Int
        var settledSends: Int
        /// False when the app DB had no mail of its own and the core's rows were left alone.
        var copied = true
    }

    /// The core's tables that only the core's own writes fill: a row in any (or a change-log
    /// sequence that ever moved, which outlives pruning) means the core has run on this file, and
    /// what it wrote isn't in the app DB.
    static let coreLivenessTables = ["core_changes", "core_sync_cursors", "core_mutations"]

    /// The first sign that the core has run on its file: the table that says so, or nil.
    static func coreLivenessEvidence(_ database: Database) throws -> String? {
        for table in coreLivenessTables where try tableExists(database, schema: "core", table) {
            if try Bool.fetchOne(database, sql: "SELECT EXISTS(SELECT 1 FROM core.\(quoted(table)))") ?? false {
                return table
            }
        }
        if try tableExists(database, schema: "core", "sqlite_sequence"),
           (try Int.fetchOne(database, sql: "SELECT seq FROM core.sqlite_sequence WHERE name = 'core_changes'") ?? 0) > 0 {
            return "core_changes"
        }
        return nil
    }

    /// Copies every row of every moved table into the core's file, in one transaction on it: the
    /// core's moved tables are emptied first (a crash after an earlier copy repeats it), its
    /// triggers are dropped for the copy and created again, so the rows arrive exactly as they are
    /// (no trigger restamps a time or bumps a revision), and the FTS index is rebuilt from the copied
    /// documents. The counts must match. The core's `search_repair` marker goes with the copy, so the writer core
    /// repairs the copied search documents (decision 9). Returns the rows copied.
    ///
    /// Two guards keep it from deleting what only the core has (R4 B1, M2):
    /// - When the app DB has no mail of its own (only the rows every fresh migrate makes,
    ///   `migrationSeededRows`: a fresh install, or an app DB that was lost or replaced beside a
    ///   core file that survived) and the core's tables hold rows, there is nothing to bring across:
    ///   the core's rows stay exactly as they are, and v109 runs. (Over an empty core the copy runs,
    ///   bringing the built-in labels across, and deletes nothing.)
    /// - When the app DB has mail of its own and the core has run on its file
    ///   (`coreLivenessEvidence`), the core's rows are newer, and copying would delete them: the
    ///   split is blocked (`coreAlreadyLive`) and nothing is changed on either side.
    static func importPending(_ database: Database) throws -> ImportPendingResult {
        try requireCoreSchema(database)
        guard try tableExists(database, schema: "core", "message_bodies") else {
            throw StoreSplitBlock.importFailed(table: "message_bodies", reason: "the core's file has no such table")
        }
        if try !mainHoldsUserRows(database) {
            if try coreHoldsMovedRows(database) {
                return ImportPendingResult(copiedRows: 0, settledSends: 0, copied: false)
            }
        } else if let table = try coreLivenessEvidence(database) {
            throw StoreSplitBlock.coreAlreadyLive(table: table)
        }
        try database.execute(sql: "PRAGMA foreign_keys = OFF")
        defer { try? database.execute(sql: "PRAGMA foreign_keys = ON") }
        try database.execute(sql: "BEGIN IMMEDIATE")
        do {
            let triggers = try Row.fetchAll(
                database, sql: "SELECT name, sql FROM core.sqlite_master WHERE type = 'trigger' AND sql IS NOT NULL ORDER BY rowid"
            ).map { (name: $0["name"] as String, sql: $0["sql"] as String) }
            for trigger in triggers {
                try database.execute(sql: "DROP TRIGGER core.\(quoted(trigger.name))")
            }
            var copied = 0
            for table in movedToCore where table != "mail_search_fts" {
                guard try tableExists(database, schema: "main", table) else { continue }
                // The core keeps a message's bodies in a table of their own (`message_bodies`, core schema 25,
                // ST-8): the row is copied without them, and its bodies there.
                let kept: Set<String> = table == "messages" ? ["body_text", "body_html"] : []
                let mainColumns = try columns(database, schema: "main", table).filter { !kept.contains($0.name) }
                let coreColumns = Set(try columns(database, schema: "core", table).map(\.name))
                if let missing = mainColumns.first(where: { !coreColumns.contains($0.name) }) {
                    throw StoreSplitBlock.importFailed(table: table, reason: "the core has no column \(missing.name)")
                }
                var list = mainColumns.map { quoted($0.name) }
                if try keepsRowID(database, table, mainColumns) { list.insert("rowid", at: 0) }
                let columnList = list.joined(separator: ", ")
                do {
                    try database.execute(sql: "DELETE FROM core.\(quoted(table))")
                    try database.execute(sql: "INSERT INTO core.\(quoted(table)) (\(columnList)) SELECT \(columnList) FROM main.\(quoted(table))")
                    if table == "messages" {
                        // A message's bodies: a row for each message that has one. Foreign keys are off for the
                        // copy, so the rows of the messages just deleted go here.
                        try database.execute(sql: "DELETE FROM core.message_bodies")
                        try database.execute(sql: """
                            INSERT INTO core.message_bodies (message_id, body_text, body_html)
                            SELECT id, body_text, body_html FROM main.messages WHERE body_text <> '' OR body_html IS NOT NULL
                            """)
                    }
                } catch {
                    throw StoreSplitBlock.importFailed(table: table, reason: String(describing: error))
                }
                let source = try Int.fetchOne(database, sql: "SELECT count(*) FROM main.\(quoted(table))") ?? 0
                let target = try Int.fetchOne(database, sql: "SELECT count(*) FROM core.\(quoted(table))") ?? -1
                guard source == target else {
                    throw StoreSplitBlock.importFailed(table: table, reason: "copied \(target) of \(source) rows")
                }
                copied += source
            }
            let settled = try settleInFlightSends(database, schema: "core")
            // The search documents came over as Swift projected them: without the marker (and with no progress
            // from an earlier pass), the writer core recomputes each one in its repair pass (phase 5 plan,
            // decision 9; the apps submit RepairSearch after the split, and a writer open runs it too).
            try database.execute(sql: "DELETE FROM core.core_store_meta WHERE key IN ('search_repair', 'search_repair_after')")
            try database.execute(sql: "INSERT INTO core.mail_search_fts(mail_search_fts) VALUES('rebuild')")
            for trigger in triggers {
                try database.execute(sql: qualifiedTriggerSQL(trigger.sql, schema: coreSchemaName))
            }
            let restored = try Int.fetchOne(database, sql: "SELECT count(*) FROM core.sqlite_master WHERE type = 'trigger'") ?? 0
            guard restored == triggers.count else {
                throw StoreSplitBlock.importFailed(table: "", reason: "the core's triggers didn't come back")
            }
            try database.execute(sql: "COMMIT")
            return ImportPendingResult(copiedRows: copied, settledSends: settled)
        } catch {
            try? database.execute(sql: "ROLLBACK")
            throw error
        }
    }

    /// The rows of moved tables that every fresh migrate makes (v1–v108), so they say nothing about
    /// whether an app DB has mail of its own: the built-in labels, and the search index's bookkeeping
    /// rows (nil: the whole table).
    static let migrationSeededRows: [String: String?] = [
        "mail_labels": "id LIKE 'builtin.%'",
        "mail_search_html_backfill": nil,
        "mail_search_maintenance": nil,
    ]

    /// Whether any moved table of the app DB holds a row a fresh migrate didn't make (the FTS index is
    /// the documents', so it doesn't count).
    static func mainHoldsUserRows(_ database: Database) throws -> Bool {
        for table in movedToCore where table != "mail_search_fts" {
            guard try tableExists(database, schema: "main", table) else { continue }
            let filter: String
            switch migrationSeededRows[table] {
            case .none: filter = ""
            case .some(.none): continue
            case .some(.some(let seeded)): filter = " WHERE NOT (\(seeded))"
            }
            if try Bool.fetchOne(database, sql: "SELECT EXISTS(SELECT 1 FROM main.\(quoted(table))\(filter))") ?? false {
                return true
            }
        }
        return false
    }

    /// Whether any moved table of the core's file holds a row.
    static func coreHoldsMovedRows(_ database: Database) throws -> Bool {
        for table in movedToCore where table != "mail_search_fts" {
            if try Bool.fetchOne(database, sql: "SELECT EXISTS(SELECT 1 FROM core.\(quoted(table)))") ?? false {
                return true
            }
        }
        return false
    }

    /// The core's file has the schema the copy writes into.
    static func requireCoreSchema(_ database: Database) throws {
        let version = try Int.fetchOne(database, sql: "PRAGMA core.user_version") ?? 0
        guard version > 0 else {
            throw StoreSplitBlock.importFailed(table: "", reason: "the core's file has no schema")
        }
        for table in movedToCore where try !tableExists(database, schema: "core", table) {
            throw StoreSplitBlock.importFailed(table: table, reason: "the core's file has no such table")
        }
    }

    /// v109 (decision 4), in one transaction on the app DB, right after the import: the counts are
    /// checked again (a write in between, from another process, stops it: the next launch imports
    /// again), each Swift-owned table with a key to a moved table is recreated without it, and the
    /// moved tables are dropped. When the import found nothing to copy (`copied` false), the app DB's
    /// moved tables must still hold no mail of their own instead.
    static func runStoreSplit(
        _ database: Database, failpoint: (@Sendable () throws -> Void)?, copied: Bool = true
    ) throws {
        try database.execute(sql: "PRAGMA foreign_keys = OFF")
        defer { try? database.execute(sql: "PRAGMA foreign_keys = ON") }
        try database.execute(sql: "PRAGMA legacy_alter_table = ON")
        defer { try? database.execute(sql: "PRAGMA legacy_alter_table = OFF") }
        try database.execute(sql: "BEGIN IMMEDIATE")
        do {
            if copied {
                for table in movedToCore where table != "mail_search_fts" {
                    guard try tableExists(database, schema: "main", table) else { continue }
                    let source = try Int.fetchOne(database, sql: "SELECT count(*) FROM main.\(quoted(table))") ?? 0
                    let target = try Int.fetchOne(database, sql: "SELECT count(*) FROM core.\(quoted(table))") ?? -1
                    guard source == target else { throw StoreSplitBlock.changedDuringImport(table: table) }
                }
            } else if try mainHoldsUserRows(database) {
                throw StoreSplitBlock.changedDuringImport(table: "")
            }
            try failpoint?()
            let moved = Set(movedToCore)
            let keyed = try String.fetchAll(database, sql: """
                SELECT DISTINCT t.name FROM main.sqlite_master t, pragma_foreign_key_list(t.name, 'main') fk
                WHERE t.type = 'table' AND t.name NOT LIKE 'sqlite\\_%' ESCAPE '\\'
                ORDER BY t.name
                """).filter { name in
                    !moved.contains(name)
                }
            for table in keyed {
                let targets = try String.fetchAll(
                    database, sql: "SELECT \"table\" FROM pragma_foreign_key_list(?, 'main')", arguments: [table]
                )
                guard targets.contains(where: moved.contains) else { continue }
                try recreateWithoutKeysToMovedTables(database, table: table, moved: moved)
            }
            for table in movedToCore.reversed() where try tableExists(database, schema: "main", table) {
                try database.execute(sql: "DROP TABLE main.\(quoted(table))")
            }
            try database.execute(
                sql: "INSERT INTO main.grdb_migrations (identifier) VALUES (?)", arguments: [storeSplitMigration]
            )
            try database.execute(sql: "COMMIT")
        } catch {
            try? database.execute(sql: "ROLLBACK")
            throw error
        }
    }

    /// Recreates `table` without its keys to the moved tables: the same columns, rows, indexes and
    /// triggers.
    static func recreateWithoutKeysToMovedTables(_ database: Database, table: String, moved: Set<String>) throws {
        let schema = try Row.fetchAll(
            database, sql: "SELECT type, sql FROM main.sqlite_master WHERE tbl_name = ? AND sql IS NOT NULL ORDER BY rowid",
            arguments: [table]
        )
        guard let create: String = schema.first(where: { $0["type"] == "table" })?["sql"] else { return }
        let others: [String] = schema.filter { $0["type"] != "table" }.map { $0["sql"] }
        let stripped = strippingKeys(from: create, to: moved)
        let temporary = "\(table)__presplit"
        try database.execute(sql: "ALTER TABLE main.\(quoted(table)) RENAME TO \(quoted(temporary))")
        try database.execute(sql: stripped)
        let columns = try columns(database, schema: "main", temporary).map { quoted($0.name) }.joined(separator: ", ")
        try database.execute(sql: "INSERT INTO main.\(quoted(table)) (\(columns)) SELECT \(columns) FROM main.\(quoted(temporary))")
        try database.execute(sql: "DROP TABLE main.\(quoted(temporary))")
        for sql in others { try database.execute(sql: sql) }
        let left = try String.fetchAll(
            database, sql: "SELECT \"table\" FROM pragma_foreign_key_list(?, 'main')", arguments: [table]
        )
        if let target = left.first(where: moved.contains) {
            throw StoreSplitBlock.importFailed(table: table, reason: "its key to \(target) is still there")
        }
    }

    /// `create` without its column (`REFERENCES t(…) ON DELETE …`) and table (`, FOREIGN KEY (…)
    /// REFERENCES t(…) …`) constraints naming a table of `moved`.
    static func strippingKeys(from create: String, to moved: Set<String>) -> String {
        let names = moved.sorted().map(NSRegularExpression.escapedPattern(for:)).joined(separator: "|")
        let action = #"(?:\s+ON\s+(?:DELETE|UPDATE)\s+(?:CASCADE|RESTRICT|NO\s+ACTION|SET\s+NULL|SET\s+DEFAULT))*"#
        let patterns = [
            #",\s*FOREIGN\s+KEY\s*\([^)]*\)\s*REFERENCES\s+"?(?:"# + names + #")"?\s*\([^)]*\)"# + action,
            #"\s+REFERENCES\s+"?(?:"# + names + #")"?\s*\([^)]*\)"# + action,
        ]
        var result = create
        for pattern in patterns {
            let expression = try! NSRegularExpression(pattern: pattern, options: [.caseInsensitive])
            result = expression.stringByReplacingMatches(
                in: result, range: NSRange(result.startIndex..., in: result), withTemplate: ""
            )
        }
        return result
    }

    /// `CREATE TRIGGER name …` as `CREATE TRIGGER schema.name …`.
    static func qualifiedTriggerSQL(_ sql: String, schema: String) -> String {
        let expression = try! NSRegularExpression(
            pattern: #"^\s*CREATE\s+TRIGGER\s+(?:IF\s+NOT\s+EXISTS\s+)?"#, options: [.caseInsensitive]
        )
        return expression.stringByReplacingMatches(
            in: sql, range: NSRange(sql.startIndex..., in: sql), withTemplate: "CREATE TRIGGER \(schema)."
        )
    }

    static func tableExists(_ database: Database, schema: String, _ table: String) throws -> Bool {
        try Bool.fetchOne(
            database, sql: "SELECT EXISTS(SELECT 1 FROM \(schema).sqlite_master WHERE type = 'table' AND name = ?)",
            arguments: [table]
        ) ?? false
    }

    struct ColumnInfo { let name: String; let type: String; let primaryKey: Int }

    static func columns(_ database: Database, schema: String, _ table: String) throws -> [ColumnInfo] {
        try Row.fetchAll(database, sql: "SELECT name, type, pk FROM pragma_table_xinfo(?, ?) WHERE hidden = 0", arguments: [table, schema])
            .map { ColumnInfo(name: $0["name"], type: $0["type"], primaryKey: $0["pk"]) }
    }

    /// A rowid table without an INTEGER PRIMARY KEY (which is its rowid already): its rowids are
    /// copied too, so the FTS index and anything keyed on them stay the same.
    static func keepsRowID(_ database: Database, _ table: String, _ columns: [ColumnInfo]) throws -> Bool {
        let withoutRowID = try Bool.fetchOne(
            database, sql: "SELECT wr FROM pragma_table_list WHERE schema = 'main' AND name = ?", arguments: [table]
        ) ?? false
        if withoutRowID { return false }
        let keys = columns.filter { $0.primaryKey > 0 }
        return !(keys.count == 1 && keys[0].type.uppercased() == "INTEGER")
    }

    static func quoted(_ name: String) -> String { "\"\(name.replacingOccurrences(of: "\"", with: "\"\""))\"" }
}

/// Where the split stands in a database (`SQLiteMailStore.storeSplitStatus()`).
public enum StoreSplitStatus: Equatable, Sendable {
    /// No core file is attached: the app DB keeps its mail tables (a tool's store, or one opened
    /// before the writer core made the file).
    case notAttached
    case split
    /// The app DB still has the moved tables: its writer hasn't split it yet.
    case pending
}

/// What a `migrate()` did about the split.
public enum StoreSplitOutcome: Equatable, Sendable {
    /// No read-write core attach (a reader, a read-only store, no core file), or not attempted yet.
    case notAttempted
    case alreadySplit
    case split(importedRows: Int)
    /// v109 didn't run; the app DB keeps its tables and the next writer `migrate()` tries again.
    case blocked(StoreSplitBlock)
}

/// Why v109 didn't run.
public enum StoreSplitBlock: Error, Equatable, Sendable {
    /// A row (or the core's schema) couldn't be copied; nothing was dropped.
    case importFailed(table: String, reason: String)
    /// A table changed between the copy and v109 (another process wrote it); nothing was dropped.
    case changedDuringImport(table: String)
    /// The core has already run on its file (`table` holds what only the core writes) while the app
    /// DB still has mail of its own: copying would delete what the core wrote since, so nothing was
    /// copied or dropped (R4 B1).
    case coreAlreadyLive(table: String)

    /// Another process's write, or a busy database, may be gone a moment later.
    public var mayPassOnRetry: Bool {
        switch self {
        case .changedDuringImport: return true
        case .importFailed(_, let reason): return reason.contains("SQLITE_BUSY") || reason.contains("database is locked")
        case .coreAlreadyLive: return false
        }
    }
}

final class StoreSplitState: @unchecked Sendable {
    private let lock = NSLock()
    private var outcome: StoreSplitOutcome = .notAttempted
    private var splits = true
    var value: StoreSplitOutcome {
        get { lock.withLock { outcome } }
        set { lock.withLock { outcome = newValue } }
    }
    /// Whether the running `migrate()` splits the store (`migrate(splitsStore:)`).
    var splitsOnMigrate: Bool {
        get { lock.withLock { splits } }
        set { lock.withLock { splits = newValue } }
    }
}

#if DEBUG
/// The test stores' core file: the core's schema (`CoreStoreSchema`, the Go core's copy) made once
/// per process in a template file (`<TestProcessFolder>/core-template-<id>.sqlite`), then copied per store.
enum TestCoreStoreTemplate {
    private static let lock = NSLock()
    nonisolated(unsafe) private static var templatePath: String?

    static func ensure(at path: String) throws {
        if FileManager.default.fileExists(atPath: path) { return }
        // A test store's own file sits in a directory of its own (`<database>.core/`), as a core's does.
        try FileManager.default.createDirectory(
            atPath: (path as NSString).deletingLastPathComponent, withIntermediateDirectories: true
        )
        let template = try templateFile()
        let temporary = path + ".\(UUID().uuidString).tmp"
        try FileManager.default.copyItem(atPath: template, toPath: temporary)
        defer { try? FileManager.default.removeItem(atPath: temporary) }
        // link(2) fails when another store made the file meanwhile: that one stays.
        if link(temporary, path) != 0, errno != EEXIST {
            throw CocoaError(.fileWriteUnknown, userInfo: [NSFilePathErrorKey: path])
        }
    }

    private static func templateFile() throws -> String {
        try lock.withLock {
            if let templatePath, FileManager.default.fileExists(atPath: templatePath) { return templatePath }
            // In the test process's folder, which goes when the process exits (or with the next test process,
            // when this one died first).
            let path = TestProcessFolder.directory
                .appendingPathComponent("core-template-\(UUID().uuidString.prefix(8)).sqlite").path
            let queue = try DatabaseQueue(path: path)
            try queue.writeWithoutTransaction { database in
                try database.execute(sql: "PRAGMA journal_mode = WAL")
                try database.inTransaction {
                    try database.execute(sql: CoreStoreSchema.sql)
                    try database.execute(sql: "PRAGMA user_version = \(CoreStoreSchema.version)")
                    return .commit
                }
            }
            try queue.close()
            templatePath = path
            return path
        }
    }
}

#endif

/// The app DB can't open as it is.
public enum CoreStoreAttachError: Error, Equatable, Sendable {
    /// The app DB was split (v109) but its core file isn't there to attach.
    case coreStoreMissing(databasePath: String)
}

/// Seeding the moved tables through `SQLiteMailStore`'s write methods (P4-f3): a read-write attach of
/// the core's file, DEBUG builds only, never a production default. A seeding store's writable
/// connection attaches the core's file read-write, and its write methods for moved tables, which
/// otherwise refuse (`CoreWriteBoundaryError`), run their SQL there when no core writer takes them.
///
/// - Every test store's own core file (`<database>.core/core-mail.sqlite`, `.automatic` under XCTest) and a
///   test's `.file(_, writable: true)` seed (`testFile`): the 165 test files keep seeding as before
///   (phase 4 plan, P4-f0; the helpers move to `PlainpostTestSupport` in P4-g).
/// - A real writer core's file beside a test's database attaches as production does, read-only,
///   unless the test turns `CoreAttachSeedingForTesting` on.
/// - The DEBUG seeded Mac app turns `debugApp` on for its decorative seed data (P4-f2).
public enum CoreStoreSeeding {
    /// A test's own core file seeds.
    static var testFile: Bool {
        #if DEBUG
        SQLiteMailStore.runsUnderXCTest
        #else
        false
        #endif
    }

    #if DEBUG
    private static let lock = NSLock()
    nonisolated(unsafe) private static var debugAppValue = false
    /// The DEBUG seeded Mac app: its stores on the beside file seed.
    public static var debugApp: Bool {
        get { lock.withLock { debugAppValue } }
        set { lock.withLock { debugAppValue = newValue } }
    }
    #else
    static var debugApp: Bool { false }
    #endif
}

#if DEBUG
/// Tests only: every store that attaches a real writer core's file beside its database
/// (`Core/core-mail.sqlite`, as the apps do) attaches it read-write, so the test can seed moved
/// tables through `SQLiteMailStore`. Off by default: such a store attaches it read-only, as
/// production does, and the write-boundary proofs (`IOSWriteBoundaryTests`,
/// `MacServiceWriteBoundaryTests`) run in that production configuration.
public enum CoreAttachSeedingForTesting {
    private static let lock = NSLock()
    nonisolated(unsafe) private static var value = false
    public static var isOn: Bool {
        get { lock.withLock { value } }
        set { lock.withLock { value = newValue && SQLiteMailStore.runsUnderXCTest } }
    }
}
#endif

extension SQLiteMailStore {
    #if DEBUG
    /// The seeding helpers' gate (decision 6, P4-f3): a write method for moved tables that no core
    /// writer took runs its SQL only on a DEBUG seeding store (`CoreStoreSeeding`) or a store with
    /// no core file attached (the app DB's own tables); otherwise it is refused. Release builds have
    /// no such SQL: the method throws `CoreWriteBoundaryError` instead.
    package func requireSwiftCoreTableWrites(_ function: String = #function) throws {
        guard seedsCoreTables else { throw CoreWriteBoundaryError.noCoreWriter(function: function) }
    }

    /// Whether this store's write methods run their moved-table SQL: a seeding store, or no core
    /// file attached.
    var seedsCoreTables: Bool { coreStorePath == nil || coreStoreSeeding }

    /// The same gate from a connection, for static helpers: the store has no core file (the app DB's
    /// own tables), or its core file is attached read-write on it (a seeding store's writer).
    package static func requireSwiftCoreTableWrites(_ database: Database, _ function: String = #function) throws {
        guard let connection = database.sqliteConnection,
              coreStorePath(of: database) == nil || sqlite3_db_readonly(connection, coreSchemaName) == 0 else {
            throw CoreWriteBoundaryError.noCoreWriter(function: function)
        }
    }
    #endif
}

extension SQLiteMailStore {
    /// For a write whose moved-table half goes to the core writer (`coreMailWriter`): without one,
    /// only a DEBUG seeding store writes that half itself (`#if DEBUG` SQL); otherwise it is refused
    /// before anything is written (decision 6, P4-f3).
    func requireCoreWriterOrSeeding(_ function: String = #function) throws {
        guard coreMailWriter == nil else { return }
        #if DEBUG
        try requireSwiftCoreTableWrites(function)
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: function)
        #endif
    }
}

/// A Swift write to a moved table that no core writer took (decision 6, P4-f3): production stores
/// attach the core's file read-only and have no SQL for moved tables, so the write is refused
/// instead of run. Only a DEBUG seeding store (`CoreStoreSeeding`) or a store with no core file
/// attached runs the SQL.
public enum CoreWriteBoundaryError: Error, Equatable, Sendable, CustomStringConvertible {
    /// `function` writes a moved table and no core writer is installed for this store's core file
    /// (or the core has no command for it).
    case noCoreWriter(function: String)

    public var description: String {
        switch self {
        case .noCoreWriter(let function):
            return "\(function) writes mail the core owns, and no core writer is installed for this store"
        }
    }
}
