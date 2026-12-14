import Foundation
import PlainpostCore
import Synchronization

/// Where tests put SQLite stores: each in a fresh directory of its own, never straight in the temp directory.
///
/// A store keeps files beside its database: `-wal`/`-shm`, its test core directory (`<database>.core/`) and its
/// audit log (`RotatingAuditLog`: `<database's directory>/Audit/`). Stores made straight in `$TMPDIR` all shared
/// `$TMPDIR/Audit`, which grew to hundreds of thousands of files that every store's audit recovery listed, and
/// that concurrent test runs in other worktrees deleted from under each other.
///
/// Every directory made here sits in this process's folder, `$TMPDIR/ppt/<pid>-<id>/` (`TestProcessFolder`), which
/// goes when the process exits; `FileManager.removeSQLiteDatabase(at:)` removes a store's directory as soon as a test
/// is done with it. The folder of a test process that died before exiting goes with the next test process's first call.
/// `TestStorePathSourceTests` fails on a test that makes a `.sqlite` file straight in the temp directory.
public enum SQLiteTestFiles {
    /// A fresh, empty directory of this process's: `<process folder>/<n>/`. `prefix` only reads well at the call
    /// site: the path stays short, because a runtime puts its Local API socket beside its database
    /// (`<directory>/LocalAPI-v1.sock`) and a socket path has at most 103 bytes.
    public static func directory(_ prefix: String = "test") -> URL {
        let number = counter.withLock { value in
            value += 1
            return value
        }
        let url = processDirectory.appendingPathComponent(String(number), isDirectory: true)
        try? FileManager.default.createDirectory(at: url, withIntermediateDirectories: true)
        return url
    }

    /// A database path in a fresh directory of its own: `<process folder>/<n>/<name>.sqlite`. Nothing is created
    /// at the path itself.
    public static func databaseURL(_ name: String = "plainpost") -> URL {
        directory(name).appendingPathComponent("\(name).sqlite")
    }

    /// The directory every test process's folder sits in (short: see `directory(_:)`).
    public static var parentDirectory: URL { TestProcessFolder.parentDirectory }

    private static let counter = Mutex(0)

    /// This process's folder (`TestProcessFolder`, shared with the test core and its template), made on first use
    /// and removed when the process exits.
    public static var processDirectory: URL { TestProcessFolder.directory }

    /// Whether `url` is a directory `directory(_:)` or `databaseURL(_:)` made.
    static func isOwnedDirectory(_ url: URL) -> Bool {
        url.standardizedFileURL.deletingLastPathComponent().path == processDirectory.standardizedFileURL.path
    }
}

extension FileManager {
    /// Removes a test SQLite database: everything in its directory when `SQLiteTestFiles` made it (the `Audit/`
    /// folder and anything else beside the database; the empty directory stays, so a test may make a store at the
    /// same path again, and goes with the process folder), otherwise the database, its `-wal`/`-shm` sidecars and
    /// its core directory (`<database>.core/`, with its `core-mail.sqlite` and sidecars, P5-r0b).
    public func removeSQLiteDatabase(at url: URL) {
        let directory = url.deletingLastPathComponent()
        if SQLiteTestFiles.isOwnedDirectory(directory) {
            for name in (try? contentsOfDirectory(atPath: directory.path)) ?? [] {
                try? removeItem(at: directory.appendingPathComponent(name))
            }
            return
        }
        for suffix in ["", "-wal", "-shm"] {
            try? removeItem(atPath: url.path + suffix)
        }
        try? removeItem(atPath: TestCoreStore.directory(forDatabaseAt: url.path))
    }
}
