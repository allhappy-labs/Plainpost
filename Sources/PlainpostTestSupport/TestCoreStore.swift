import Foundation
import SQLite3

/// A test store's core file (`SQLiteMailStore.testCoreStorePath`, P4-f0; in a directory of its own since P5-r0b):
/// `<database>.core/core-mail.sqlite`, made by the store under XCTest. The moved tables live there once the store
/// split, so a plain SQLite connection a test opens on the app DB attaches it to see them (unqualified names resolve
/// `main`, then `core`). A reader core opens `<database>.core` as its data directory.
public enum TestCoreStore {
    public static func directory(forDatabaseAt databasePath: String) -> String { databasePath + ".core" }

    public static func path(forDatabaseAt databasePath: String) -> String {
        directory(forDatabaseAt: databasePath) + "/core-mail.sqlite"
    }

    /// Attaches the database's test core file as `core` on `database`, when the file exists.
    @discardableResult
    public static func attach(_ database: OpaquePointer?, databasePath: String) -> Bool {
        let core = path(forDatabaseAt: databasePath)
        guard FileManager.default.fileExists(atPath: core) else { return false }
        let quoted = core.replacingOccurrences(of: "'", with: "''")
        return sqlite3_exec(database, "ATTACH DATABASE '\(quoted)' AS core", nil, nil, nil) == SQLITE_OK
    }
}
