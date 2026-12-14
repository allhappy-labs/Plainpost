import Foundation
import GRDB
@testable import PlainpostDB
import XCTest

/// The Mac's migration order on a fresh install (P4-f2): the service is the app DB's writer and splits it; the
/// app (and the CLI on the installed store) migrates with `splitsStore: false` only once
/// `SQLiteMailStore.writerHasMigrated` says the writer went past every step that creates a moved table, so
/// the app never creates one in `main` that would shadow the core's.
final class StoreSplitWriterOrderTests: XCTestCase {
    private var directories: [URL] = []

    override func tearDown() {
        for directory in directories { try? FileManager.default.removeItem(at: directory) }
        directories = []
    }

    private func freshPath() throws -> String {
        let directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("store-split-order-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        directories.append(directory)
        return directory.appendingPathComponent("Plainpost.sqlite").path
    }

    private static func schemas(of name: String, in store: SQLiteMailStore) throws -> [String] {
        try store.databasePool.read {
            try String.fetchAll($0, sql: "SELECT schema FROM pragma_table_list WHERE name = ? ORDER BY schema", arguments: [name])
        }
    }

    /// Every migration that creates a moved table runs before `lastMigrationBeforeSplit`: on a fresh install it is
    /// the migration the writer applies just before v109.
    func testTheLastMigrationBeforeTheSplitIsPinned() throws {
        let path = try freshPath()
        let store = try SQLiteMailStore(path: path)
        try store.migrate(splitsStore: true)
        XCTAssertEqual(try store.storeSplitStatus(), .split)
        let applied = try store.databasePool.read {
            try String.fetchAll($0, sql: "SELECT identifier FROM main.grdb_migrations ORDER BY rowid")
        }
        let split = try XCTUnwrap(applied.firstIndex(of: SQLiteMailStore.storeSplitMigration))
        XCTAssertEqual(applied[split - 1], SQLiteMailStore.lastMigrationBeforeSplit)
    }

    /// Without the wait the app's migrate creates every moved table in `main` (the bug); `writerHasMigrated`
    /// says no until a writer migrated.
    func testANonWriterMigrateOnAFreshDatabaseWouldCreateTheMovedTables() throws {
        let path = try freshPath()
        XCTAssertFalse(SQLiteMailStore.writerHasMigrated(databaseAt: path), "no database yet")
        XCTAssertFalse(SQLiteMailStore.waitForWriterMigration(databaseAt: path, timeout: .milliseconds(120), poll: .milliseconds(20)))
        XCTAssertFalse(FileManager.default.fileExists(atPath: path), "waiting creates nothing")

        let app = try SQLiteMailStore(path: path)
        XCTAssertFalse(SQLiteMailStore.writerHasMigrated(databaseAt: path), "an empty database")
        try app.migrate(splitsStore: false)
        XCTAssertEqual(try Self.schemas(of: "messages", in: app), ["core", "main"], "main's copy shadows the core's")
    }

    /// The service migrates and splits while the app waits; the app then migrates and every moved name resolves
    /// to the core.
    func testTheAppMigratesAfterTheServiceSplitAndReadsTheCore() async throws {
        let path = try freshPath()
        let waited = Task.detached {
            SQLiteMailStore.waitForWriterMigration(databaseAt: path, timeout: .seconds(30), poll: .milliseconds(10))
        }
        try await Task.sleep(for: .milliseconds(100))
        let service = try SQLiteMailStore(path: path)
        try service.migrate(splitsStore: true)
        guard case .split = service.storeSplitOutcome else { return XCTFail("\(service.storeSplitOutcome)") }
        let ready = await waited.value
        XCTAssertTrue(ready)

        let app = try SQLiteMailStore(path: path)
        try app.migrate(splitsStore: false)
        XCTAssertEqual(app.storeSplitOutcome, .notAttempted)
        for name in SQLiteMailStore.movedToCore {
            XCTAssertEqual(try Self.schemas(of: name, in: app), ["core"], name)
        }
        // A later launch of either keeps it that way.
        try service.migrate(splitsStore: true)
        try SQLiteMailStore(path: path).migrate(splitsStore: false)
        XCTAssertEqual(try Self.schemas(of: "messages", in: app), ["core"])
    }

    /// A store migrated before the split (or one whose split waits for sends) has every moved table already: the
    /// app goes ahead at once.
    func testAStoreMigratedBeforeTheSplitIsReady() throws {
        let path = try freshPath()
        try SQLiteMailStore(path: path, coreStore: .none).migrate()
        XCTAssertTrue(SQLiteMailStore.writerHasMigrated(databaseAt: path))
    }
}
