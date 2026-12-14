import Foundation
import GRDB
import PlainpostCore

/// The writing style waiting for the Sync Node: its payload, or nil when it was cleared.
public struct WritingStyleOutboxEntry: Equatable, Sendable {
    public let operationID: String
    public let payload: Data?
}

/// The user's one writing style (spec §4): the `WritingStyle` JSON in a single row, the change
/// waiting for the Sync Node, what the Node last sent, and the learning state.
extension SQLiteMailStore {
    package func migrateWritingStyle() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v86-writing-style", foreignKeyChecks: .immediate) { database in
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS writing_style (
                    id TEXT PRIMARY KEY CHECK (id = 'default'),
                    payload_json TEXT NOT NULL
                );
                CREATE TABLE IF NOT EXISTS writing_style_outbox (
                    record_id TEXT PRIMARY KEY,
                    operation_id TEXT NOT NULL,
                    payload_json TEXT,
                    queued_at REAL NOT NULL
                );
                CREATE TABLE IF NOT EXISTS writing_style_remote (
                    record_id TEXT PRIMARY KEY,
                    revision INTEGER NOT NULL,
                    deleted INTEGER NOT NULL CHECK (deleted IN (0, 1)),
                    undecodable_payload TEXT
                );
                CREATE TABLE IF NOT EXISTS writing_style_state (
                    id INTEGER PRIMARY KEY CHECK (id = 1),
                    auto_learn_disabled INTEGER NOT NULL DEFAULT 0 CHECK (auto_learn_disabled IN (0, 1)),
                    last_automatic_attempt_at REAL,
                    node_checked INTEGER NOT NULL DEFAULT 0 CHECK (node_checked IN (0, 1)),
                    last_failure TEXT
                );
                """)
        }
        try migrator.migrate(databasePool)
    }

    public func writingStyle() throws -> WritingStyle? {
        try databasePool.read { try Self.storedWritingStyle(in: $0) }
    }

    /// Saves the style (validated) and queues it for the Sync Node. A saved style clears the
    /// last learning failure.
    public func saveWritingStyle(_ style: WritingStyle) throws {
        let validated = try style.validated()
        try databasePool.write { database in
            try Self.writeWritingStyle(validated, in: database)
            try Self.queueWritingStyleChange(payload: validated.payload(), in: database)
            try Self.updateWritingStyleState(in: database, sql: "last_failure = NULL")
        }
    }

    /// Deletes the style, queues the deletion for the Sync Node, and turns off automatic
    /// learning: clearing means "don't learn on your own".
    public func clearWritingStyle() throws {
        try databasePool.write { database in
            try database.execute(sql: "DELETE FROM writing_style")
            try Self.queueWritingStyleChange(payload: nil, in: database)
            try Self.updateWritingStyleState(in: database, sql: "auto_learn_disabled = 1")
        }
    }

    public func writingStyleState() throws -> WritingStyleState {
        try databasePool.read { database in
            guard let row = try Row.fetchOne(database, sql: "SELECT * FROM writing_style_state WHERE id = 1") else {
                return WritingStyleState(autoLearnDisabled: false, lastAutomaticAttemptAt: nil, nodeChecked: false, lastFailure: nil)
            }
            let attempt: Double? = row["last_automatic_attempt_at"]
            let failure: String? = row["last_failure"]
            return WritingStyleState(
                autoLearnDisabled: row["auto_learn_disabled"],
                lastAutomaticAttemptAt: attempt.map(Date.init(timeIntervalSince1970:)),
                nodeChecked: row["node_checked"],
                lastFailure: failure.flatMap(WritingStyleLearningFailure.init(rawValue:))
            )
        }
    }

    public func recordWritingStyleAutomaticAttempt(at date: Date) throws {
        try databasePool.write { database in
            try Self.updateWritingStyleState(in: database, sql: "last_automatic_attempt_at = ?", arguments: [date.timeIntervalSince1970])
        }
    }

    public func recordWritingStyleFailure(_ failure: WritingStyleLearningFailure?) throws {
        try databasePool.write { database in
            try Self.updateWritingStyleState(in: database, sql: "last_failure = ?", arguments: [failure?.rawValue])
        }
    }

    // MARK: - Sync Node (writing_style.v1 user record)

    public func writingStylePendingChange() throws -> WritingStyleOutboxEntry? {
        try databasePool.read { database in
            try Row.fetchOne(database, sql: "SELECT operation_id, payload_json FROM writing_style_outbox").map(Self.outboxEntry)
        }
    }

    /// The Node confirmed these operations. A change queued after them stays.
    public func acknowledgeWritingStyleChanges(operationIDs: [String]) throws {
        guard !operationIDs.isEmpty else { return }
        try databasePool.write { database in
            for operationID in operationIDs {
                try database.execute(sql: "DELETE FROM writing_style_outbox WHERE operation_id = ?", arguments: [operationID])
            }
        }
    }

    /// Applies pulled records in revision order (last write wins) and returns whether the local
    /// style changed.
    /// - A revision no newer than the one applied is skipped.
    /// - Before the first pull from this Node is done, the Node's record wins and a change
    ///   waiting here is dropped, so a device joining later never overwrites a style the user
    ///   edited elsewhere. After it, a waiting change wins: it reaches the Node next.
    /// - A tombstone deletes the style and turns off automatic learning.
    /// - A payload that doesn't decode is kept as it came and changes nothing.
    @discardableResult
    public func applyRemoteWritingStyle(_ records: [(revision: Int64, payload: Data?, deleted: Bool)]) throws -> Bool {
        try databasePool.write { database in
            var changed = false
            let nodeChecked = try Bool.fetchOne(database, sql: "SELECT node_checked FROM writing_style_state WHERE id = 1") ?? false
            for record in records.sorted(by: { $0.revision < $1.revision }) {
                if let applied = try Int64.fetchOne(
                    database, sql: "SELECT revision FROM writing_style_remote WHERE record_id = ?", arguments: [WritingStyle.recordID]
                ), applied >= record.revision { continue }
                let deleted = record.deleted || record.payload == nil
                var keptPayload: String?
                let decoded = record.payload.flatMap { try? WritingStyle.decode(payload: $0) }
                let pending = try Bool.fetchOne(database, sql: "SELECT 1 FROM writing_style_outbox") ?? false
                if !deleted, decoded == nil {
                    keptPayload = record.payload.map { String(decoding: $0, as: UTF8.self) }
                } else if !(pending && nodeChecked) {
                    try database.execute(sql: "DELETE FROM writing_style_outbox")
                    if deleted {
                        try database.execute(sql: "DELETE FROM writing_style")
                        changed = changed || database.changesCount > 0
                        try Self.updateWritingStyleState(in: database, sql: "auto_learn_disabled = 1")
                    } else if let decoded, try Self.storedWritingStyle(in: database) != decoded {
                        try Self.writeWritingStyle(decoded, in: database)
                        changed = true
                    }
                }
                try database.execute(
                    sql: """
                        INSERT INTO writing_style_remote (record_id, revision, deleted, undecodable_payload)
                        VALUES (?, ?, ?, ?)
                        ON CONFLICT(record_id) DO UPDATE SET
                            revision = excluded.revision,
                            deleted = excluded.deleted,
                            undecodable_payload = excluded.undecodable_payload
                        """,
                    arguments: [WritingStyle.recordID, record.revision, deleted, keptPayload]
                )
            }
            return changed
        }
    }

    /// The one-time upload after the first pull from a Sync Node. Marks the Node checked and
    /// returns the local style only when the Node has no record at all (a Node tombstone counts
    /// as having one). A waiting deletion of a style the Node never had is dropped.
    public func prepareWritingStyleInitialUpload() throws -> WritingStyleOutboxEntry? {
        try databasePool.write { database in
            try Self.updateWritingStyleState(in: database, sql: "node_checked = 1")
            let nodeHasOne = try Bool.fetchOne(database, sql: "SELECT 1 FROM writing_style_remote") ?? false
            if nodeHasOne { return nil }
            guard let style = try Self.storedWritingStyle(in: database) else {
                try database.execute(sql: "DELETE FROM writing_style_outbox")
                return nil
            }
            try Self.queueWritingStyleChange(payload: style.payload(), in: database)
            return try Row.fetchOne(database, sql: "SELECT operation_id, payload_json FROM writing_style_outbox").map(Self.outboxEntry)
        }
    }

    /// Forgets the Node's side (a different Node, or one restored from a backup). The local
    /// style and a change waiting to send stay.
    public func resetWritingStyleRemoteState() throws {
        try databasePool.write { database in
            try database.execute(sql: "DELETE FROM writing_style_remote")
            try Self.updateWritingStyleState(in: database, sql: "node_checked = 0")
        }
    }

    private static func queueWritingStyleChange(payload: Data?, in database: Database) throws {
        try database.execute(
            sql: """
                INSERT INTO writing_style_outbox (record_id, operation_id, payload_json, queued_at)
                VALUES (?, ?, ?, ?)
                ON CONFLICT(record_id) DO UPDATE SET
                    operation_id = excluded.operation_id,
                    payload_json = excluded.payload_json,
                    queued_at = excluded.queued_at
                """,
            arguments: [
                WritingStyle.recordID,
                UUID().uuidString.lowercased(),
                payload.map { String(decoding: $0, as: UTF8.self) },
                Date().timeIntervalSince1970,
            ]
        )
    }

    private static func updateWritingStyleState(in database: Database, sql assignment: String, arguments: StatementArguments = []) throws {
        try database.execute(sql: "INSERT OR IGNORE INTO writing_style_state (id) VALUES (1)")
        try database.execute(sql: "UPDATE writing_style_state SET \(assignment) WHERE id = 1", arguments: arguments)
    }

    private static func outboxEntry(_ row: Row) -> WritingStyleOutboxEntry {
        let json: String? = row["payload_json"]
        return WritingStyleOutboxEntry(operationID: row["operation_id"], payload: json.map { Data($0.utf8) })
    }

    private static func writeWritingStyle(_ style: WritingStyle, in database: Database) throws {
        try database.execute(
            sql: """
                INSERT INTO writing_style (id, payload_json) VALUES (?, ?)
                ON CONFLICT(id) DO UPDATE SET payload_json = excluded.payload_json
                """,
            arguments: [WritingStyle.recordID, String(decoding: try style.payload(), as: UTF8.self)]
        )
    }

    private static func storedWritingStyle(in database: Database) throws -> WritingStyle? {
        guard let json = try String.fetchOne(database, sql: "SELECT payload_json FROM writing_style WHERE id = 'default'") else {
            return nil
        }
        return try? WritingStyle.decode(payload: Data(json.utf8))
    }
}
