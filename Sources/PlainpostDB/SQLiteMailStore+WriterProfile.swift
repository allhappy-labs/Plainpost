import Foundation
import GRDB
import PlainpostCore

/// The writer profile (who the user writes as): one row of `WriterProfile` JSON. Every save
/// queues the `writer_profile.v1` record through the shared user-record outbox
/// (`SQLiteMailStore+UserRecordSync`).
extension SQLiteMailStore {
    package func migrateWriterProfile() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v94-writer-profile", foreignKeyChecks: .immediate) { database in
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS writer_profile (
                    id TEXT PRIMARY KEY CHECK (id = 'default'),
                    payload_json TEXT NOT NULL,
                    updated_at REAL NOT NULL
                );
                """)
        }
        try migrator.migrate(databasePool)
    }

    public func writerProfile() throws -> WriterProfile? {
        try databasePool.read { try Self.storedWriterProfilePayload(in: $0).flatMap { try? WriterProfileRecordV1.decode($0) } }
    }

    /// Saves the profile (validated) and queues it for the Sync Node.
    public func saveWriterProfile(_ profile: WriterProfile) throws {
        let validated = try profile.validated()
        let payload = try WriterProfileRecordV1.encode(validated)
        try databasePool.write { database in
            try Self.writeWriterProfile(payload: payload, updatedAt: validated.updatedAt, in: database)
            try Self.queueUserRecordChange(
                kind: WriterProfile.recordKind, recordID: WriterProfile.recordID, payload: payload, database: database
            )
        }
    }

    static func storedWriterProfilePayload(in database: Database) throws -> Data? {
        try String.fetchOne(database, sql: "SELECT payload_json FROM writer_profile WHERE id = 'default'").map { Data($0.utf8) }
    }

    static func writeWriterProfile(payload: Data, updatedAt: Date, in database: Database) throws {
        try database.execute(
            sql: """
                INSERT INTO writer_profile (id, payload_json, updated_at) VALUES ('default', ?, ?)
                ON CONFLICT(id) DO UPDATE SET payload_json = excluded.payload_json, updated_at = excluded.updated_at
                """,
            arguments: [String(decoding: payload, as: UTF8.self), updatedAt.timeIntervalSince1970]
        )
    }
}
