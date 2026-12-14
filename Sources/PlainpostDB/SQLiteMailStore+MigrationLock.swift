import Darwin
import Foundation

extension SQLiteMailStore {
    /// One `migrate()` at a time per database, across processes and across stores of one process
    /// (R4 M8): an exclusive `flock(2)` on `<database>.migrate-lock` beside it.
    ///
    /// GRDB's migrator reads the applied identifiers before it opens each migration's transaction,
    /// so two migrates of one database (the Mac app and Plainpost Service on an upgrade, or the
    /// CLI beside them) could both decide to run a migration, and the second's
    /// `ALTER TABLE … ADD COLUMN` would throw. Under the lock the second sees the first's work and
    /// does nothing. The lock goes with the file descriptor, so a process that dies holding it
    /// releases it at once.
    enum MigrationLock {
        /// How long a migrate waits for another one to finish before it gives up.
        static let timeout: Duration = .seconds(120)

        static func lockPath(besideDatabaseAt path: String) -> String { path + ".migrate-lock" }

        /// The held lock, until `release()` (or its file descriptor closes with the process).
        final class Held {
            private var descriptor: Int32?
            init(descriptor: Int32?) { self.descriptor = descriptor }
            func release() {
                guard let descriptor else { return }
                flock(descriptor, LOCK_UN)
                close(descriptor)
                self.descriptor = nil
            }
            deinit { release() }
        }

        /// Takes the lock for a migrate that releases it when done (`Held.release()`).
        static func acquire(besideDatabaseAt databasePath: String, timeout: Duration = timeout) throws -> Held {
            guard !databasePath.isEmpty, databasePath != ":memory:", !databasePath.hasPrefix("file::memory:") else {
                return Held(descriptor: nil)
            }
            let descriptor = open(lockPath(besideDatabaseAt: databasePath), O_RDWR | O_CREAT | O_CLOEXEC, 0o600)
            guard descriptor >= 0 else { return Held(descriptor: nil) }
            let clock = ContinuousClock()
            let deadline = clock.now + timeout
            while flock(descriptor, LOCK_EX | LOCK_NB) != 0 {
                let code = errno
                guard code == EWOULDBLOCK || code == EINTR else {
                    close(descriptor)
                    throw MigrationLockError.unavailable(errno: code)
                }
                guard clock.now < deadline else {
                    close(descriptor)
                    throw MigrationLockError.timedOut
                }
                usleep(20_000)
            }
            return Held(descriptor: descriptor)
        }

        static func withLock<T>(
            besideDatabaseAt databasePath: String, timeout: Duration = timeout, _ body: () throws -> T
        ) throws -> T {
            let held = try acquire(besideDatabaseAt: databasePath, timeout: timeout)
            defer { held.release() }
            return try body()
        }
    }
}

/// Another process kept migrating the database for longer than `SQLiteMailStore.MigrationLock.timeout`.
public enum MigrationLockError: Error, Equatable, Sendable, CustomStringConvertible {
    case timedOut
    case unavailable(errno: Int32)

    public var description: String {
        switch self {
        case .timedOut: "Another Plainpost process is still preparing the mail database."
        case .unavailable(let code): "The mail database's migration lock is unavailable (\(code))."
        }
    }
}

#if DEBUG
extension SQLiteMailStore {
    /// Tests only: migrates as `migrate()` does up to and including the migration `identifier`, then
    /// stops (no split, nothing after it), so a test can build an app DB as an older release left it.
    func migrateForTesting(stoppingAfter identifier: String) throws {
        migrationStopForTesting.value = identifier
        defer { migrationStopForTesting.value = nil }
        try migrate()
    }
}

/// Where a test's `migrateForTesting` stops.
final class MigrationStop: @unchecked Sendable {
    private let lock = NSLock()
    private var identifier: String?
    var value: String? {
        get { lock.withLock { identifier } }
        set { lock.withLock { identifier = newValue } }
    }
}
#endif
