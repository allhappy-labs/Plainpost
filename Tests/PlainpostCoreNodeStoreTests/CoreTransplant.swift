import Foundation
import GRDB
import PlainpostCoreBridge
import PlainpostProtocolTypes
import PlainpostTestSupport
@testable import PlainpostCoreNodeStore
@testable import PlainpostDB
import XCTest
import PlainpostNodeSeeding

/// Runs the Node mail mode store tests (Tests/PlainpostDBTests) against the core's store commands
/// (P4-e2). The tests seed and read through an app-DB `SQLiteMailStore` as before; each write goes
/// to `writer` (a `CoreNodeMirrorStore` on a real core in a temp dir) instead. Around every core
/// call the moved tables are transplanted: the app DB's rows are copied into `core-mail.sqlite`
/// before the call and the core's rows back after it, changed rows only. The core and app DDL of
/// those tables is column-compatible (decision 3), so the same assertions read what the core wrote.
/// The app DB here keeps its own copies of the moved tables (`coreStore: .none`, never split, P4-f0): the
/// transplant attaches the core's file itself. Tests whose store reads the core's tables (P5-r5's sources) use a
/// split store instead (`appStore(path:)`), on whose core the transplant has nothing to copy. Until P4-t seeds through the core, this is how the ported tests reach both the old fixtures and
/// the new writer.
final class CoreTransplant: @unchecked Sendable {
    let store: SQLiteMailStore
    let core: PlainpostCore
    let writer: CoreNodeMirrorStore
    let dataDirectory: URL
    /// The ops the core ran, in order (raw request envelopes).
    private(set) var calls: [Data] = []
    private let lock = NSLock()

    var corePath: String { dataDirectory.appendingPathComponent("core-mail.sqlite").path }
    private let appDatabase: URL
    private var reader: TransplantReader?
    /// A split store's transplant (`appStore(path:)`): the store's moved tables are the core's, so nothing is copied.
    private let split: Bool

    /// The writer cores of split stores (`appStore(path:)`), by data directory, with the transplants using each.
    nonisolated(unsafe) private static var sharedCores: [String: (core: PlainpostCore, users: Int)] = [:]
    private static let sharedCoresLock = NSLock()

    /// A split test store at `path` (its core file `<path>.core/core-mail.sqlite`, seeded through the DEBUG seeding
    /// attach) whose writer core, opened here first as a host's is, the transplants on it share. The store's reads of
    /// the core's tables (`coreReads()`, phase 5) go to that core.
    static func appStore(
        path: String,
        accountDeletionFailpoint: (@Sendable (AccountDeletionFailpoint) throws -> Void)? = nil
    ) throws -> SQLiteMailStore {
        let directory = URL(fileURLWithPath: TestCoreStore.directory(forDatabaseAt: path))
        try sharedCoresLock.withLock {
            guard sharedCores[directory.path] == nil else { return }
            try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
            let opened = try PlainpostCore(configuration: .init(dataDirectory: directory, role: .writer, debugHooks: true))
            try openCoreStore(opened)
            sharedCores[directory.path] = (opened, 0)
            CoreMailStoreReaders.install({ try opened.callRaw($0) }, forCoreFile: directory.appendingPathComponent("core-mail.sqlite"))
        }
        guard let accountDeletionFailpoint else { return try SQLiteMailStore(path: path) }
        return try SQLiteMailStore(path: path, accountDeletionFailpoint: accountDeletionFailpoint)
    }

    init(store: SQLiteMailStore) throws {
        self.store = store
        appDatabase = URL(fileURLWithPath: store.databasePool.path)
        let shared = store.coreStorePath.map { URL(fileURLWithPath: $0).deletingLastPathComponent() }
        if let shared, let opened = Self.sharedCoresLock.withLock({ () -> PlainpostCore? in
            guard let entry = Self.sharedCores[shared.path] else { return nil }
            Self.sharedCores[shared.path] = (entry.core, entry.users + 1)
            return entry.core
        }) {
            split = true
            dataDirectory = shared
            core = opened
        } else {
            split = false
            // The transplant and its writer hold each other, so `deinit` rarely runs: the directory goes with the
            // test process's folder too (`SQLiteTestFiles`).
            dataDirectory = SQLiteTestFiles.directory("core-node-store")
            core = try PlainpostCore(configuration: .init(dataDirectory: dataDirectory, role: .writer, debugHooks: true))
        }
        let core = core
        let box = TransplantBox()
        writer = CoreNodeMirrorStore(appStore: store) { request in
            try box.transplant?.round(request) { try core.callRaw($0) } ?? core.callRaw(request)
        }
        box.transplant = self
        try Self.openCoreStore(core)
        guard !split else { return }
        // The store's reads of the moved tables (P5-r4's ownership and deletion facts) go to this core, through the
        // transplant like every other call, keyed by the unsplit app DB's file (a DEBUG test install).
        let reader = TransplantReader { request in
            try box.transplant?.read(request) { try core.callRaw($0) } ?? core.callRaw(request)
        }
        self.reader = reader
        CoreMailStoreReaders.install(reader, forCoreFile: appDatabase)
    }

    deinit {
        guard split else {
            let reader = reader
            CoreMailStoreReaders.uninstall(forCoreFile: appDatabase) { ($0 as? TransplantReader) === reader }
            core.close()
            try? FileManager.default.removeItem(at: dataDirectory)
            return
        }
        let directory = dataDirectory.path
        let last = Self.sharedCoresLock.withLock { () -> Bool in
            guard let entry = Self.sharedCores[directory] else { return false }
            guard entry.users <= 1 else {
                Self.sharedCores[directory] = (entry.core, entry.users - 1)
                return false
            }
            Self.sharedCores[directory] = nil
            return true
        }
        // The last transplant on a split store: its core goes; the store's directory is the test's to remove.
        if last {
            CoreMailStoreReaders.uninstall(forCoreFile: URL(fileURLWithPath: corePath))
            core.close()
        }
    }

    /// The core opens its store on the first Node op: one that writes nothing creates the file.
    private static func openCoreStore(_ core: PlainpostCore) throws {
        let request = Data(#"{"request":{"kind":"ApplyMirrorBatch","ops":[{"kind":"ScheduleMirrorAuditRetry","accountID":"-","nodeMessageIDs":["-"],"at":0}]}}"#.utf8)
        let response = try core.callRaw(request)
        let envelope = try JSONDecoder().decode(CoreAPIV1Envelope.self, from: response)
        guard envelope.ok else {
            throw NSError(domain: "CoreTransplant", code: 1, userInfo: [NSLocalizedDescriptionKey: String(decoding: response, as: UTF8.self)])
        }
    }

    fileprivate func round(_ request: Data, _ call: (Data) throws -> Data) throws -> Data {
        lock.lock()
        defer { lock.unlock() }
        calls.append(request)
        guard !split else { return try call(request) }
        try copy(from: "main", to: "core")
        let response = try call(request)
        try copy(from: "core", to: "main")
        return response
    }

    /// The core's reads (P5-r1) of the app DB's current rows, copied in first: the store here is unsplit
    /// (`coreStore: .none`), so it has no core reader of its own and its core reads throw `noCoreReader`.
    var reads: CoreReadClient {
        CoreReadClient(transport: { [unowned self] request in try round(request) { try core.callRaw($0) } })
    }

    /// A read of the store's (P5-r4): the app DB's committed rows go to the core first, on a connection of its own
    /// (the read may come from inside one of the store's own transactions), and nothing comes back.
    fileprivate func read(_ request: Data, _ call: (Data) throws -> Data) throws -> Data {
        lock.lock()
        defer { lock.unlock() }
        // A deferred transaction that writes only the core file: it never takes the app DB's write lock, which the
        // store's own transaction may hold.
        let queue = try DatabaseQueue(path: store.databasePool.path)
        try queue.writeWithoutTransaction { try self.copy(from: "main", to: "core", in: $0, kind: .deferred) }
        try queue.close()
        return try call(request)
    }

    /// The core's change log, oldest first (kind, ids).
    func coreChanges() throws -> [(kind: String, ids: [String])] {
        let queue = try DatabaseQueue(path: corePath, configuration: { var c = Configuration(); c.readonly = true; return c }())
        return try queue.read { database in
            try Row.fetchAll(database, sql: "SELECT kind, ids FROM core_changes ORDER BY seq").map { row in
                let ids = try JSONDecoder().decode([String].self, from: Data((row["ids"] as String).utf8))
                return (row["kind"], ids)
            }
        }
    }

    /// Copies the changed rows of every table both files have (the moved tables) from one schema to
    /// the other: rows the target has and the source doesn't go, then the source's new rows come in.
    /// Foreign keys are off for the copy (the app DB's moved tables reference app-only tables).
    private func copy(from source: String, to target: String) throws {
        try store.databasePool.writeWithoutTransaction { try copy(from: source, to: target, in: $0) }
    }

    private func copy(from source: String, to target: String, in database: Database, kind: Database.TransactionKind? = nil) throws {
        do {
            try database.execute(sql: "PRAGMA foreign_keys = OFF")
            defer { try? database.execute(sql: "PRAGMA foreign_keys = ON") }
            try database.execute(sql: "ATTACH DATABASE ? AS core", arguments: [corePath])
            defer { try? database.execute(sql: "DETACH DATABASE core") }
            try database.inTransaction(kind) {
                for table in try Self.sharedTables(database) {
                    let columns = try Self.sharedColumns(database, table: table)
                    guard !columns.isEmpty else { continue }
                    let list = columns.map { "\"\($0)\"" }.joined(separator: ", ")
                    let same = columns.map { "s.\"\($0)\" IS t.\"\($0)\"" }.joined(separator: " AND ")
                    try database.execute(sql: """
                        DELETE FROM \(target)."\(table)" AS t
                        WHERE NOT EXISTS (SELECT 1 FROM \(source)."\(table)" AS s WHERE \(same))
                        """)
                    try database.execute(sql: """
                        INSERT INTO \(target)."\(table)" (\(list))
                        SELECT \(list) FROM \(source)."\(table)" EXCEPT SELECT \(list) FROM \(target)."\(table)"
                        """)
                }
                return .commit
            }
        }
    }

    private static func sharedTables(_ database: Database) throws -> [String] {
        let core = try String.fetchAll(database, sql: """
            SELECT name FROM core.sqlite_master WHERE type = 'table'
              AND name NOT LIKE 'sqlite\\_%' ESCAPE '\\' AND name NOT LIKE 'mail\\_search\\_fts%' ESCAPE '\\'
              AND name != 'core_changes'
            ORDER BY name
            """)
        let main = Set(try String.fetchAll(database, sql: "SELECT name FROM main.sqlite_master WHERE type = 'table'"))
        return core.filter(main.contains)
    }

    private static func sharedColumns(_ database: Database, table: String) throws -> [String] {
        let core = try String.fetchAll(database, sql: "SELECT name FROM pragma_table_info(?, 'core')", arguments: [table])
        let main = Set(try String.fetchAll(database, sql: "SELECT name FROM pragma_table_info(?, 'main')", arguments: [table]))
        return core.filter(main.contains)
    }
}

/// The store's reader of this transplant's core (one object, so a transplant uninstalls only its own).
private final class TransplantReader: CoreMailStoreReading, @unchecked Sendable {
    private let reader: CoreCallReader
    init(_ transport: @escaping @Sendable (Data) throws -> Data) { reader = CoreCallReader(transport) }
    func callRaw(_ request: Data) throws -> Data { try reader.callRaw(request) }
    func submitRaw(_ request: Data) async throws -> CoreAPIV1.ResponseEnvelope { try await reader.submitRaw(request) }
}

private final class TransplantBox: @unchecked Sendable {
    weak var transplant: CoreTransplant?
}

private struct CoreAPIV1Envelope: Decodable {
    let ok: Bool
}
