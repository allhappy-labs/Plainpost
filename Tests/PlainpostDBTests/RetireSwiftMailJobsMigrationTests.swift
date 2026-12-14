import GRDB
import PlainpostOperations
import PlainpostTestSupport
import XCTest
@testable import PlainpostDB

/// v113 (P4-g): the Swift mail job kinds are gone, so their rows and schedules go too, and a Smart
/// Inbox run paused waiting for Swift mail sync is requeued (nothing will ever resume it otherwise).
final class RetireSwiftMailJobsMigrationTests: XCTestCase {
    func testV113DeletesLegacyMailJobsAndRequeuesSmartInboxRunsPausedForSync() throws {
        let url = SQLiteTestFiles.databaseURL("plainpost-v113")
        defer { FileManager.default.removeSQLiteDatabase(at: url) }

        var store: SQLiteMailStore? = try SQLiteMailStore(path: url.path)
        try store?.migrate()
        store = nil

        // A store that hasn't run v113 yet, with a job and a schedule of every legacy kind beside
        // the surviving ones.
        let database = try DatabaseQueue(path: url.path)
        try database.write { db in
            for (index, kind) in PlainpostOperationKind.legacyMailJobKinds.enumerated() {
                try Self.insertJob(db, id: "legacy-\(index)", kind: kind, state: "queued")
                try db.execute(
                    sql: """
                        INSERT INTO operation_schedules (id, kind, payload_json, interval_seconds, next_run_at)
                        VALUES (?, ?, '{}', 60, 0)
                        """,
                    arguments: ["schedule-\(index)", kind]
                )
            }
            // A Swift inbox sync left its scope row behind, as on a real Mac upgraded from before P4-g. Migrations run
            // with foreign keys off, so ON DELETE CASCADE never fires; v113 has to remove it itself or the
            // migration's closing foreign-key check fails and the store never opens.
            let inboxSync = try XCTUnwrap(PlainpostOperationKind.legacyMailJobKinds.firstIndex(of: "inbox-sync"))
            try db.execute(sql: """
                INSERT INTO sync_job_scopes (job_id, scope_fingerprint, mailbox_paths_json, recent_message_limit,
                    download_complete_history, incremental_only, establishes_readiness)
                VALUES (?, 'fingerprint', '[]', 50, 0, 0, 1)
                """, arguments: ["legacy-\(inboxSync)"])
            try Self.insertJob(db, id: "paused-sync", kind: "ai-operation", state: "paused", pauseReason: "mail-sync", attempt: 2)
            try Self.insertJob(
                db, id: "paused-sync-failed", kind: "ai-operation", state: "paused", pauseReason: "mail-sync-failed", attempt: 0
            )
            try Self.insertJob(db, id: "paused-user", kind: "ai-operation", state: "paused", pauseReason: "user", attempt: 1)
            try Self.insertJob(db, id: "delivery", kind: "approved-delivery", state: "queued")
            try db.execute(sql: """
                INSERT INTO operation_schedules (id, kind, payload_json, interval_seconds, next_run_at)
                VALUES ('schedule-ai', 'ai-operation', '{}', 60, 0)
                """)
            try db.execute(
                sql: "DELETE FROM grdb_migrations WHERE identifier = ?", arguments: ["v113-retire-swift-mail-jobs"]
            )
        }
        try database.close()

        let before = Date().timeIntervalSince1970
        let reopened = try SQLiteMailStore(path: url.path)
        try reopened.migrate()

        try reopened.databasePool.read { db in
            XCTAssertEqual(
                try String.fetchAll(db, sql: "SELECT id FROM durable_jobs ORDER BY id"),
                ["delivery", "paused-sync", "paused-sync-failed", "paused-user"]
            )
            XCTAssertEqual(try String.fetchAll(db, sql: "SELECT id FROM operation_schedules ORDER BY id"), ["schedule-ai"])
            XCTAssertEqual(try Int.fetchOne(db, sql: "SELECT COUNT(*) FROM sync_job_scopes"), 0)
            XCTAssertEqual(try Row.fetchAll(db, sql: "PRAGMA foreign_key_check").count, 0)

            let requeued = try Row.fetchAll(
                db, sql: "SELECT id, state, pause_reason, attempt, available_at FROM durable_jobs WHERE id LIKE 'paused-sync%' ORDER BY id"
            )
            XCTAssertEqual(requeued.map { $0["state"] as String }, ["queued", "queued"])
            XCTAssertEqual(requeued.map { $0["pause_reason"] as String? }, [nil, nil])
            XCTAssertEqual(requeued.map { $0["attempt"] as Int }, [1, 0], "the pause's attempt is given back, never below 0")
            XCTAssertTrue(requeued.allSatisfy { ($0["available_at"] as Double) >= before - 1 })

            let userPaused = try XCTUnwrap(Row.fetchOne(db, sql: "SELECT state, pause_reason FROM durable_jobs WHERE id = 'paused-user'"))
            XCTAssertEqual(userPaused["state"] as String, "paused", "only a pause for Swift mail sync is lifted")
            XCTAssertEqual(userPaused["pause_reason"] as String?, "user")
        }
    }

    private static func insertJob(
        _ db: Database, id: String, kind: String, state: String, pauseReason: String? = nil, attempt: Int = 0
    ) throws {
        try db.execute(
            sql: """
                INSERT INTO durable_jobs (id, kind, payload_json, state, available_at, attempt, idempotency_key,
                    pause_reason, created_at, updated_at)
                VALUES (?, ?, '{}', ?, 0, ?, ?, ?, 0, 0)
                """,
            arguments: [id, kind, state, attempt, "key-\(id)", pauseReason]
        )
    }
}
