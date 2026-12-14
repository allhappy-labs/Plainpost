import GRDB
import PlainpostCore

/// A message's bodies in the core file (core schema 25, ST-8): `body_text` and `body_html` live in
/// `message_bodies`, out of the `messages` row, so a list or a count that reads no body does not
/// page through them. The Go core owns the table (`core/store/sqlite/message_bodies.go`) and is its
/// one reader and writer in the apps; this is the DEBUG seeding store's side of it, compiled out of
/// a release build. An unsplit store (no core file) keeps the two columns in its own `messages`.
#if DEBUG
extension SQLiteMailStore {
    /// Whether this connection's `messages` holds its bodies itself: the app DB's own table of an unsplit store
    /// (no core file: the pre-split migrations and their tests), which keeps the two columns.
    package static func messagesHoldBodies(_ database: Database) throws -> Bool {
        try Bool.fetchOne(
            database, sql: "SELECT EXISTS(SELECT 1 FROM pragma_table_info('messages') WHERE name = 'body_text')"
        ) ?? false
    }

    /// The two body columns, `body_text` and `body_html`, for a read of the `messages` rows named `row` (the table,
    /// or its alias): a lookup by primary key for the rows the read returns. A message without a bodies row reads
    /// as an empty text and no HTML. On an unsplit store they are the row's own columns.
    public static func messageBodyColumnsSQL(_ database: Database, of row: String = "messages") throws -> String {
        if try messagesHoldBodies(database) { return "\(row).body_text, \(row).body_html" }
        return """
            COALESCE((SELECT body_text FROM message_bodies WHERE message_id = \(row).id), '') AS body_text, \
            (SELECT body_html FROM message_bodies WHERE message_id = \(row).id) AS body_html
            """
    }

    /// Writes `message`'s text and HTML (or NULL).
    static func writeBodies(of message: MessageSummary, database: Database) throws {
        if try messagesHoldBodies(database) {
            return try database.execute(
                sql: "UPDATE messages SET body_text = ?, body_html = ? WHERE id = ?",
                arguments: [message.body, message.bodyHTML, message.id.rawValue]
            )
        }
        try database.execute(
            sql: """
                INSERT INTO message_bodies (message_id, body_text, body_html) VALUES (?, ?, ?)
                ON CONFLICT(message_id) DO UPDATE SET body_text = excluded.body_text, body_html = excluded.body_html
                """,
            arguments: [message.id.rawValue, message.body, message.bodyHTML]
        )
    }

    /// Writes one of a message's bodies and keeps the other: `column` is `body_text` or `body_html`.
    package static func writeBody(_ column: String, _ value: String?, messageID: MessageID, database: Database) throws {
        precondition(column == "body_text" || column == "body_html")
        if try messagesHoldBodies(database) {
            return try database.execute(
                sql: "UPDATE messages SET \(column) = ? WHERE id = ?", arguments: [value, messageID.rawValue]
            )
        }
        try database.execute(
            sql: """
                INSERT INTO message_bodies (message_id, \(column)) VALUES (?, ?)
                ON CONFLICT(message_id) DO UPDATE SET \(column) = excluded.\(column)
                """,
            arguments: [messageID.rawValue, value]
        )
    }
}

extension SQLiteMailStore {
    /// Seeding only: `sql`, written for a `messages` row that holds its bodies (as the app DB's did before core
    /// schema 25), as a script for the core's file. `body_text` and `body_html` are columns of `messages` while it
    /// runs, filled from `message_bodies`; what it leaves in them goes back there, a row per message that has a
    /// body. The Go core's `ExecAppScript` is the same thing for its fixtures.
    public static func appMailScript(_ sql: String) -> String {
        """
        ALTER TABLE messages ADD COLUMN body_text TEXT NOT NULL DEFAULT '';
        ALTER TABLE messages ADD COLUMN body_html TEXT;
        UPDATE messages SET (body_text, body_html) = (
            SELECT b.body_text, b.body_html FROM message_bodies b WHERE b.message_id = messages.id
        ) WHERE id IN (SELECT message_id FROM message_bodies);
        \(sql)
        ;
        DELETE FROM message_bodies
        WHERE message_id NOT IN (SELECT id FROM messages WHERE body_text <> '' OR body_html IS NOT NULL);
        INSERT INTO message_bodies (message_id, body_text, body_html)
            SELECT id, body_text, body_html FROM messages WHERE body_text <> '' OR body_html IS NOT NULL
            ON CONFLICT(message_id) DO UPDATE SET body_text = excluded.body_text, body_html = excluded.body_html
            WHERE message_bodies.body_text IS NOT excluded.body_text OR message_bodies.body_html IS NOT excluded.body_html;
        ALTER TABLE messages DROP COLUMN body_html;
        ALTER TABLE messages DROP COLUMN body_text;
        """
    }
}

extension Database {
    /// Seeding only: runs SQL written for a `messages` row that holds its bodies (`appMailScript`). On an unsplit
    /// store, whose `messages` still has the columns, the SQL runs as it is.
    public func executeAppMail(sql: String, arguments: StatementArguments = StatementArguments()) throws {
        guard try !SQLiteMailStore.messagesHoldBodies(self) else { return try execute(sql: sql, arguments: arguments) }
        try inSavepoint {
            try execute(sql: SQLiteMailStore.appMailScript(sql), arguments: arguments)
            return .commit
        }
    }
}
#endif
