import Foundation
import GRDB
import PlainpostCore
@testable import PlainpostDB
import SQLite3
import XCTest

/// The app DB beside the core's `core-mail.sqlite` (phase 4 plan, decision 5; P4-e1), on macOS and the iOS simulator:
/// GRDB (the app's `SQLiteMailStore`) and the Go core's mattn driver in one process, both on the system SQLite. Since
/// P6-f (phase 6 plan, decision 8) a production store's connections don't attach the core's file.
final class CoreStoreAttachTests: XCTestCase {
    private var worlds: [CoreStoreTestWorld] = []
    private var directories: [URL] = []

    override func tearDown() {
        for world in worlds { world.removeFiles() }
        for directory in directories { try? FileManager.default.removeItem(at: directory) }
        worlds = []
        directories = []
    }

    private func world() throws -> CoreStoreTestWorld {
        let world = try CoreStoreTestWorld()
        worlds.append(world)
        return world
    }

    private func appPath() throws -> String {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("core-attach-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        directories.append(directory)
        return directory.appendingPathComponent("app.sqlite").path
    }

    private static func wait(_ semaphore: DispatchSemaphore) async {
        await withCheckedContinuation { continuation in
            DispatchQueue.global().async {
                semaphore.wait()
                continuation.resume()
            }
        }
    }

    private static func schemas(_ store: SQLiteMailStore) throws -> [String] {
        try store.databasePool.read { try String.fetchAll($0, sql: "SELECT name FROM pragma_database_list WHERE name <> 'temp' ORDER BY seq") }
    }

    private static func writerSchemas(_ store: SQLiteMailStore) throws -> [String] {
        try store.databasePool.write { try String.fetchAll($0, sql: "SELECT name FROM pragma_database_list WHERE name <> 'temp'") }
    }

    /// The core file a reader connection and the writer's name (`plainpost_core_store_path()`).
    private static func namedCoreFiles(_ store: SQLiteMailStore) throws -> [String?] {
        [try store.databasePool.read { SQLiteMailStore.coreStorePath(of: $0) },
         try store.databasePool.write { SQLiteMailStore.coreStorePath(of: $0) }]
    }

    func testWithoutACoreStoreNothingIsAttached() throws {
        let store = try SQLiteMailStore(path: try appPath(), coreStore: .none)
        try store.migrate()
        XCTAssertNil(store.coreStorePath)
        XCTAssertEqual(try Self.schemas(store), ["main"])
        XCTAssertEqual(try store.databasePool.write { try String.fetchAll($0, sql: "SELECT name FROM pragma_database_list WHERE name <> 'temp'") }, ["main"])
    }

    /// A production store (its core file given, not a DEBUG seeding store) attaches nothing (phase 6 plan,
    /// decision 8; P6-f): its reader and writer connections have `main` only, the app's migrations run without it,
    /// and the core's commits are the core's file's alone.
    func testAProductionStoreDoesNotAttachItsCoreFile() async throws {
        let world = try world()
        let store = try SQLiteMailStore(path: try appPath(), coreStorePath: world.corePath)
        try store.migrate() // the app's own migrations, PRAGMA optimize included
        XCTAssertEqual(store.coreStorePath, world.corePath)
        XCTAssertEqual(try Self.schemas(store), ["main"])
        XCTAssertEqual(try Self.writerSchemas(store), ["main"])
        try await world.sync(messages: 40)
        XCTAssertEqual(try Self.schemas(store), ["main"])
        XCTAssertEqual(try CoreStoreTestWorld.scalar("SELECT count(*) FROM messages", path: world.corePath), 40)
        // The connection still names its store's core file, for the static reads inside a transaction.
        XCTAssertEqual(try Self.namedCoreFiles(store), [world.corePath, world.corePath])
    }

    /// The core's writer never waits on a Swift write transaction (with the old read-write attach it waited out its
    /// busy timeout, 5 s, and failed with SQLITE_BUSY; with none, nothing ties the two files).
    func testASwiftWriteTransactionDoesNotHoldUpTheCoreWriter() async throws {
        let world = try world()
        let store = try SQLiteMailStore(path: try appPath(), coreStorePath: world.corePath)
        try store.migrate()
        let client = world.client
        let entered = DispatchSemaphore(value: 0)
        let release = DispatchSemaphore(value: 0)
        let writing = Task.detached { try CoreStoreTestWorld.holdWrite(store, entered: entered, release: release) }
        await Self.wait(entered)
        let start = ContinuousClock.now
        // A core write transaction (BEGIN IMMEDIATE on core-mail.sqlite) while Swift's is open.
        XCTAssertEqual(try client.trimChangeLog(below: 1), 0)
        try await world.sync(messages: 5)
        let elapsed = ContinuousClock.now - start
        release.signal()
        try await writing.value
        XCTAssertLessThan(elapsed, .seconds(4), "the core writer waited on Swift's write transaction")
        XCTAssertEqual(try CoreStoreTestWorld.scalar("SELECT count(*) FROM messages", path: world.corePath), 5)
        XCTAssertEqual(try store.coreChangeAck(consumer: "swift"), 1)
    }

    /// Unqualified names read the app DB alone: before v109 its own copies of the moved tables, after it none (the
    /// core's rows are read through the core, never by name).
    func testUnqualifiedNamesReadOnlyTheAppDatabase() async throws {
        let world = try world()
        let store = try SQLiteMailStore(path: try appPath(), coreStorePath: world.corePath)
        try store.migrate()
        try await world.sync(messages: 3)
        XCTAssertEqual(try CoreStoreTestWorld.int(store, "SELECT count(*) FROM messages"), 0)
        XCTAssertEqual(try CoreStoreTestWorld.strings(store, "SELECT schema FROM pragma_table_list WHERE name = 'messages'"), ["main"])

        let path = try appPath()
        try CoreStoreTestWorld.splitAppDatabase(at: path)
        let split = try SQLiteMailStore(path: path, coreStorePath: world.corePath)
        for table in CoreStoreTestWorld.movedTables {
            XCTAssertEqual(try CoreStoreTestWorld.strings(split, "SELECT schema FROM pragma_table_list WHERE name = ?", [table]), [], table)
        }
    }
}
