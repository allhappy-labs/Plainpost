import GRDB
import XCTest
import PlainpostTestSupport
@testable import PlainpostDB

final class DirectNotificationProducerRemovalMigrationTests: XCTestCase {
    private static let producerTables = [
        "local_notification_deliveries",
        "local_notification_publications",
        "local_notification_watermarks",
        "local_notification_mailboxes",
    ]

    func testV87DropsTheProducerTablesAndKeepsTheMacNewMailAlerts() throws {
        let url = SQLiteTestFiles.databaseURL("plainpost-v87-producer")
        defer { FileManager.default.removeSQLiteDatabase(at: url) }

        var store: SQLiteMailStore? = try SQLiteMailStore(path: url.path)
        try store?.migrate()
        XCTAssertEqual(try Self.tables(in: XCTUnwrap(store).databasePool), ["mac_new_mail_deliveries", "mac_new_mail_events"])
        store = nil

        // A store that ran v52-v56 but not yet v87: the producer tables are there again.
        let database = try DatabaseQueue(path: url.path)
        try database.write { db in
            try db.execute(sql: """
                CREATE TABLE local_notification_publications (id TEXT PRIMARY KEY);
                CREATE TABLE local_notification_deliveries (
                    id TEXT PRIMARY KEY,
                    publication_id TEXT NOT NULL REFERENCES local_notification_publications(id)
                );
                CREATE TABLE local_notification_watermarks (id TEXT PRIMARY KEY);
                CREATE TABLE local_notification_mailboxes (id TEXT PRIMARY KEY);
                INSERT INTO local_notification_publications (id) VALUES ('p');
                INSERT INTO local_notification_deliveries (id, publication_id) VALUES ('d', 'p');
                """)
            try db.execute(
                sql: "DELETE FROM grdb_migrations WHERE identifier = ?",
                arguments: ["v87-remove-direct-notification-producer"]
            )
        }

        let reopened = try SQLiteMailStore(path: url.path)
        try reopened.migrate()
        XCTAssertEqual(try Self.tables(in: reopened.databasePool), ["mac_new_mail_deliveries", "mac_new_mail_events"])
    }

    private static func tables(in reader: some DatabaseReader) throws -> [String] {
        try reader.read { db in
            try String.fetchAll(db, sql: """
                SELECT name FROM sqlite_master
                WHERE type = 'table' AND (name LIKE 'local_notification_%' OR name LIKE 'mac_new_mail_%')
                ORDER BY name
                """)
        }
    }
}
