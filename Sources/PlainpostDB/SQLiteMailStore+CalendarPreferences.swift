import Foundation
import GRDB
import PlainpostCore
import PlainpostProtocolTypes

/// The calendar preferences (one row) and the links from events to the emails they came from.
/// Every save queues its user record (`calendar_preferences.v1`, `calendar_event_link.v1`) in the
/// same transaction, through the shared outbox (`SQLiteMailStore+UserRecordSync`).
extension SQLiteMailStore {
    package func migrateCalendarPreferences() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v105-calendar-preferences", foreignKeyChecks: .immediate) { database in
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS calendar_preferences (
                    id TEXT PRIMARY KEY CHECK (id IN ('default', 'zoom')),
                    payload_json TEXT NOT NULL,
                    updated_at REAL NOT NULL
                );
                """)
        }
        migrator.registerMigration("v106-calendar-event-links", foreignKeyChecks: .immediate) { database in
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS calendar_event_links (
                    event_id TEXT PRIMARY KEY,
                    record_id TEXT NOT NULL UNIQUE,
                    payload_json TEXT NOT NULL,
                    created_at REAL NOT NULL
                );
                """)
        }
        try migrator.migrate(databasePool)
    }

    /// The saved preferences, from their two records; the defaults for what isn't there.
    public func calendarPreferences() throws -> CalendarPreferences {
        try databasePool.read { try Self.storedCalendarPreferences(in: $0) }
    }

    /// Writes and queues only the record that changed: the calendar choices or the Zoom link.
    public func saveCalendarPreferences(_ preferences: CalendarPreferences) throws {
        try databasePool.write { database in
            let current = try Self.storedCalendarPreferences(in: database)
            if preferences.defaultCalendarID != current.defaultCalendarID || preferences.lastCalendarID != current.lastCalendarID
                || preferences.lastMeeting != current.lastMeeting {
                let payload = try CalendarPreferencesRecordV1.encode(preferences)
                try Self.writeCalendarPreferences(id: CalendarPreferences.recordID, payload: payload, updatedAt: preferences.updatedAt, in: database)
                try Self.queueUserRecordChange(
                    kind: CalendarPreferences.recordKind, recordID: CalendarPreferences.recordID, payload: payload, database: database
                )
            }
            if preferences.zoomLink != current.zoomLink {
                let payload = try CalendarPreferencesRecordV1.encodeZoomLink(preferences.zoomLink, updatedAt: preferences.updatedAt)
                try Self.writeCalendarPreferences(id: CalendarPreferences.zoomRecordID, payload: payload, updatedAt: preferences.updatedAt, in: database)
                try Self.queueUserRecordChange(
                    kind: CalendarPreferences.recordKind, recordID: CalendarPreferences.zoomRecordID, payload: payload, database: database
                )
            }
        }
    }

    /// The event is gone: the link goes on every device.
    public func deleteCalendarEventLink(eventID: String) throws {
        try databasePool.write { database in
            guard let recordID = try String.fetchOne(
                database, sql: "SELECT record_id FROM calendar_event_links WHERE event_id = ?", arguments: [eventID]
            ) else { return }
            try database.execute(sql: "DELETE FROM calendar_event_links WHERE event_id = ?", arguments: [eventID])
            try Self.queueUserRecordChange(kind: CalendarEventLink.recordKind, recordID: recordID, payload: nil, database: database)
        }
    }

    public func saveCalendarEventLink(_ link: CalendarEventLink) throws {
        let payload = try CalendarEventLinkRecordV1.encode(link)
        try databasePool.write { database in
            try Self.writeCalendarEventLink(link, payload: payload, in: database)
            try Self.queueUserRecordChange(kind: CalendarEventLink.recordKind, recordID: link.recordID, payload: payload, database: database)
        }
    }

    public func calendarEventLink(eventID: String) throws -> CalendarEventLink? {
        try databasePool.read { database in
            try String.fetchOne(database, sql: "SELECT payload_json FROM calendar_event_links WHERE event_id = ?", arguments: [eventID])
                .flatMap { try? CalendarEventLinkRecordV1.decode(Data($0.utf8)) }
        }
    }

    /// The newest live message with this RFC Message-ID in that account: another account's copy
    /// isn't the conversation the event came from. Headers keep their angle brackets; the ID may
    /// come with or without them.
    public func localMessageID(forRFCMessageID rfcMessageID: String, accountID: String) throws -> (accountID: String, messageID: MessageID)? {
        let trimmed = rfcMessageID.trimmingCharacters(in: .whitespacesAndNewlines)
        let bare = trimmed.hasPrefix("<") && trimmed.hasSuffix(">") ? String(trimmed.dropFirst().dropLast()) : trimmed
        guard !bare.isEmpty, accountID.utf8.count <= CoreAPIV1.messagesFilterAccountIDMaxLength else { return nil }
        // The account's live messages under either spelling (`MessagesQuery{rfcMessageID}`, through
        // `messages_account_rfc_message_id`); the newest by send time (none as the oldest), then id, wins.
        let reads = try coreReads()
        let candidates = try ["<\(bare)>", bare]
            .filter { $0.utf8.count <= CoreAPIV1.messagesFilterRfcMessageIDMaxLength }
            .flatMap { spelling in
                try reads.messages(
                    .init(kind: .rfcMessageID, accountID: accountID, rfcMessageID: spelling), order: .oldestFirst
                )
            }
        let newest = candidates.max { lhs, rhs in
            let left = lhs.sentAt?.timeIntervalSince1970 ?? -.infinity
            let right = rhs.sentAt?.timeIntervalSince1970 ?? -.infinity
            return left != right ? left < right : lhs.id.rawValue.utf8.lexicographicallyPrecedes(rhs.id.rawValue.utf8)
        }
        return newest.map { (accountID: accountID, messageID: $0.id) }
    }

    // MARK: - User records

    private static func storedCalendarPreferencesPayload(id: String, in database: Database) throws -> Data? {
        try String.fetchOne(database, sql: "SELECT payload_json FROM calendar_preferences WHERE id = ?", arguments: [id]).map { Data($0.utf8) }
    }

    private static func storedCalendarPreferences(in database: Database) throws -> CalendarPreferences {
        let epoch = Date(timeIntervalSince1970: 0)
        var result = try storedCalendarPreferencesPayload(id: CalendarPreferences.recordID, in: database)
            .flatMap { try? CalendarPreferencesRecordV1.decode($0) } ?? CalendarPreferences(updatedAt: epoch)
        if let zoom = try storedCalendarPreferencesPayload(id: CalendarPreferences.zoomRecordID, in: database),
           let link = try? CalendarPreferencesRecordV1.decodeZoomLink(zoom), let date = try? CalendarPreferencesRecordV1.zoomLinkDate(zoom) {
            result.zoomLink = link
            result.updatedAt = max(result.updatedAt, date)
        }
        return result
    }

    /// Nil: this device can't use the record, so it is parked. Otherwise whether anything changed.
    static func applyRemoteCalendarPreferences(recordID: String, payload: Data, database: Database) throws -> Bool? {
        let canonical: Data
        let updatedAt: Date
        switch recordID {
        case CalendarPreferences.recordID:
            guard let choices = try? CalendarPreferencesRecordV1.decode(payload) else { return nil }
            canonical = try CalendarPreferencesRecordV1.encode(choices)
            updatedAt = choices.updatedAt
        case CalendarPreferences.zoomRecordID:
            guard let link = try? CalendarPreferencesRecordV1.decodeZoomLink(payload),
                  let date = try? CalendarPreferencesRecordV1.zoomLinkDate(payload) else { return nil }
            canonical = try CalendarPreferencesRecordV1.encodeZoomLink(link, updatedAt: date)
            updatedAt = date
        default:
            return nil
        }
        guard try storedCalendarPreferencesPayload(id: recordID, in: database) != canonical else { return false }
        try writeCalendarPreferences(id: recordID, payload: canonical, updatedAt: updatedAt, in: database)
        return true
    }

    /// Nil: unreadable or not this record's event. Otherwise whether anything changed.
    static func applyRemoteCalendarEventLink(recordID: String, payload: Data, database: Database) throws -> Bool? {
        guard let link = try? CalendarEventLinkRecordV1.decode(payload), link.recordID == recordID else { return nil }
        let canonical = try CalendarEventLinkRecordV1.encode(link)
        let current = try String.fetchOne(database, sql: "SELECT payload_json FROM calendar_event_links WHERE record_id = ?", arguments: [recordID])
        guard current.map({ Data($0.utf8) }) != canonical else { return false }
        try writeCalendarEventLink(link, payload: canonical, in: database)
        return true
    }

    /// A link for an account this device doesn't have, which leaves nothing here (no subject,
    /// Message-ID or account) and is pulled again once an account is added. Records for this
    /// device, and ones it can't read, are for `applyRemoteCalendarEventLink`.
    static func dropCalendarEventLinkOfMissingAccount(recordID: String, payload: Data, database: Database) throws -> Bool {
        guard let link = try? CalendarEventLinkRecordV1.decode(payload), link.recordID == recordID,
              try !registryHasAccount(link.accountID, in: database)
        else { return false }
        try database.execute(
            sql: "DELETE FROM user_record_remote WHERE kind = ? AND record_id = ?", arguments: [CalendarEventLink.recordKind, recordID]
        )
        try scheduleUserRecordRepullAfterAccountDeletion(kinds: [CalendarEventLinkRecordV1.kind], database: database)
        return true
    }

    static func localCalendarPreferencesRecords(in database: Database) throws -> [(String, Data)] {
        try [CalendarPreferences.recordID, CalendarPreferences.zoomRecordID].compactMap { id in
            try storedCalendarPreferencesPayload(id: id, in: database).map { (id, $0) }
        }
    }

    static func localCalendarEventLinkRecords(in database: Database) throws -> [(String, Data)] {
        try Row.fetchAll(database, sql: "SELECT record_id, payload_json FROM calendar_event_links ORDER BY record_id").map {
            ($0["record_id"], Data(($0["payload_json"] as String).utf8))
        }
    }

    /// In the account-deletion transaction, before the account's row goes: its links here and
    /// their sync state. The Node keeps its copies. True when there were any, so that they are
    /// pulled again once an account is added.
    static func forgetCalendarEventLinks(accountID: String, database: Database) throws -> Bool {
        let recordIDs = try String.fetchAll(
            database,
            sql: "SELECT record_id FROM calendar_event_links WHERE json_extract(payload_json, '$.accountID') = ?",
            arguments: [accountID]
        )
        for recordID in recordIDs {
            try database.execute(sql: "DELETE FROM calendar_event_links WHERE record_id = ?", arguments: [recordID])
            for table in ["user_record_outbox", "user_record_remote"] {
                try database.execute(
                    sql: "DELETE FROM \(table) WHERE kind = ? AND record_id = ?",
                    arguments: [CalendarEventLink.recordKind, recordID]
                )
            }
        }
        return !recordIDs.isEmpty
    }

    private static func writeCalendarPreferences(id: String, payload: Data, updatedAt: Date, in database: Database) throws {
        try database.execute(
            sql: """
                INSERT INTO calendar_preferences (id, payload_json, updated_at) VALUES (?, ?, ?)
                ON CONFLICT(id) DO UPDATE SET payload_json = excluded.payload_json, updated_at = excluded.updated_at
                """,
            arguments: [id, String(decoding: payload, as: UTF8.self), updatedAt.timeIntervalSince1970]
        )
    }

    private static func writeCalendarEventLink(_ link: CalendarEventLink, payload: Data, in database: Database) throws {
        try database.execute(
            sql: """
                INSERT INTO calendar_event_links (event_id, record_id, payload_json, created_at) VALUES (?, ?, ?, ?)
                ON CONFLICT(event_id) DO UPDATE SET payload_json = excluded.payload_json, created_at = excluded.created_at
                """,
            arguments: [link.eventID, link.recordID, String(decoding: payload, as: UTF8.self), link.createdAt.timeIntervalSince1970]
        )
    }
}
