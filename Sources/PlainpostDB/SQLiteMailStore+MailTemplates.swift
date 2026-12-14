import Foundation
import GRDB
import PlainpostCore

/// A template change waiting for the Sync Node: an upsert's payload, or nil for a delete.
public struct MailTemplateOutboxEntry: Equatable, Sendable {
    public let recordID: String
    public let operationID: String
    public let payload: Data?
}

/// A `template.v1` record pulled from the Sync Node.
public struct MailTemplateRemoteRecord: Equatable, Sendable {
    public let recordID: String
    public let revision: Int64
    public let payload: Data?
    public let deleted: Bool

    public init(recordID: String, revision: Int64, payload: Data?, deleted: Bool) {
        self.recordID = recordID
        self.revision = revision
        self.payload = payload
        self.deleted = deleted
    }
}

public struct MailTemplateRemoteApplyResult: Equatable, Sendable {
    /// A local template was added, changed or deleted.
    public let changed: Bool
    /// Records kept as they came because they didn't decode or were over 64 KB.
    public let undecodableRecordIDs: [String]
}

/// Mail templates: one row per template, the `MailTemplate` JSON in `payload_json` (like
/// `drafts`), so later fields need no migration. The table is the working copy on every
/// device; Sync Node users also sync it as `template.v1` user records.
extension SQLiteMailStore: MailTemplateStore {
    package func migrateMailTemplates() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v76-mail-templates", foreignKeyChecks: .immediate) { database in
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS mail_templates (
                    id TEXT PRIMARY KEY,
                    payload_json TEXT NOT NULL,
                    updated_at REAL NOT NULL
                )
                """)
        }
        migrator.registerMigration("v77-mail-template-sync", foreignKeyChecks: .immediate) { database in
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS mail_template_outbox (
                    record_id TEXT PRIMARY KEY,
                    operation_id TEXT NOT NULL,
                    payload_json TEXT,
                    queued_at REAL NOT NULL
                );
                CREATE TABLE IF NOT EXISTS mail_template_remote (
                    record_id TEXT PRIMARY KEY,
                    revision INTEGER NOT NULL,
                    deleted INTEGER NOT NULL CHECK(deleted IN (0, 1)),
                    undecodable_payload TEXT
                );
                """)
        }
        // `use_only`: the change waiting is only that the template was used (`lastUsedAt`).
        // It must not shield a newer edit pulled from the Node (see `applyRemoteMailTemplates`).
        migrator.registerMigration("v85-mail-template-use-only", foreignKeyChecks: .immediate) { database in
            try database.execute(sql: """
                ALTER TABLE mail_template_outbox
                ADD COLUMN use_only INTEGER NOT NULL DEFAULT 0 CHECK (use_only IN (0, 1))
                """)
        }
        try migrator.migrate(databasePool)
    }

    public func mailTemplates() throws -> [MailTemplate] {
        try databasePool.read { try Self.allMailTemplates(in: $0) }
    }

    public func mailTemplate(id: String) throws -> MailTemplate? {
        try databasePool.read { try Self.storedMailTemplate(id: id, in: $0) }
    }

    public func saveMailTemplate(_ template: MailTemplate) throws {
        let validated = try template.validated()
        try databasePool.write { database in
            try Self.writeMailTemplate(validated, in: database)
            try Self.queueMailTemplateChange(recordID: validated.id, payload: validated.payload(), useOnly: false, in: database)
        }
    }

    public func deleteMailTemplate(id: String) throws {
        try databasePool.write { database in
            try database.execute(sql: "DELETE FROM mail_templates WHERE id = ?", arguments: [id])
            guard database.changesCount > 0 else { return }
            try Self.queueMailTemplateChange(recordID: id, payload: nil, useOnly: false, in: database)
        }
    }

    public func markMailTemplateUsed(id: String, at date: Date) throws {
        try databasePool.write { database in
            guard var template = try Self.storedMailTemplate(id: id, in: database) else { return }
            template.lastUsedAt = date
            try Self.writeMailTemplate(template, in: database)
            try Self.queueMailTemplateChange(recordID: id, payload: template.payload(), useOnly: true, in: database)
        }
    }

    // MARK: - Sync Node (template.v1 user records)

    /// Local changes the Sync Node hasn't confirmed, oldest first. One per template: a newer
    /// edit replaces an older one under a new operation id.
    public func mailTemplatePendingChanges() throws -> [MailTemplateOutboxEntry] {
        try databasePool.read { database in
            try Row.fetchAll(database, sql: """
                SELECT record_id, operation_id, payload_json FROM mail_template_outbox
                ORDER BY queued_at, record_id
                """).map(Self.outboxEntry)
        }
    }

    /// The Node confirmed these operations. A change queued after one of them stays.
    public func acknowledgeMailTemplateChanges(operationIDs: [String]) throws {
        guard !operationIDs.isEmpty else { return }
        try databasePool.write { database in
            for operationID in operationIDs {
                try database.execute(sql: "DELETE FROM mail_template_outbox WHERE operation_id = ?", arguments: [operationID])
            }
        }
    }

    /// Applies pulled records in revision order (last write wins).
    /// - A record no newer than one already applied is skipped.
    /// - A template with a local edit still waiting keeps it: that edit reaches the Node
    ///   later, so it wins there too.
    /// - A change that only says the template was used here (`lastUsedAt`) doesn't shield it:
    ///   the pulled content applies, keeping the later of the two "last used" dates, and the
    ///   merged copy is what goes back (only if this device's date is the later one). A pulled
    ///   tombstone, or a record this version can't read, drops that change.
    /// - A tombstone deletes the local copy, so a device that was offline never brings it back.
    /// - A payload that doesn't decode, or is over 64 KB, is kept as it came and changes nothing.
    @discardableResult
    public func applyRemoteMailTemplates(_ records: [MailTemplateRemoteRecord]) throws -> MailTemplateRemoteApplyResult {
        try databasePool.write { database in
            var changed = false
            var undecodable: [String] = []
            for record in records.sorted(by: { $0.revision < $1.revision }) {
                if let applied = try Int64.fetchOne(
                    database, sql: "SELECT revision FROM mail_template_remote WHERE record_id = ?", arguments: [record.recordID]
                ), applied >= record.revision { continue }
                let pendingUseOnly = try Bool.fetchOne(
                    database, sql: "SELECT use_only FROM mail_template_outbox WHERE record_id = ?", arguments: [record.recordID]
                )
                var keptPayload: String?
                if pendingUseOnly == true {
                    if try Self.mergeRemoteOverLocalUse(record, in: database, keptPayload: &keptPayload, undecodable: &undecodable) {
                        changed = true
                    }
                } else if pendingUseOnly == nil {
                    if record.deleted || record.payload == nil {
                        try database.execute(sql: "DELETE FROM mail_templates WHERE id = ?", arguments: [record.recordID])
                        changed = changed || database.changesCount > 0
                    } else if let payload = record.payload,
                              let template = try? MailTemplate.decode(payload: payload, expectedID: record.recordID) {
                        if try Self.storedMailTemplate(id: record.recordID, in: database) != template {
                            try Self.writeMailTemplate(template, in: database)
                            changed = true
                        }
                    } else {
                        keptPayload = record.payload.map { String(decoding: $0, as: UTF8.self) }
                        undecodable.append(record.recordID)
                    }
                }
                try database.execute(
                    sql: """
                        INSERT INTO mail_template_remote (record_id, revision, deleted, undecodable_payload)
                        VALUES (?, ?, ?, ?)
                        ON CONFLICT(record_id) DO UPDATE SET
                            revision = excluded.revision,
                            deleted = excluded.deleted,
                            undecodable_payload = excluded.undecodable_payload
                        """,
                    arguments: [record.recordID, record.revision, record.deleted || record.payload == nil, keptPayload]
                )
            }
            return MailTemplateRemoteApplyResult(changed: changed, undecodableRecordIDs: undecodable)
        }
    }

    /// The one-time upload when this device first connects a Sync Node (spec §6), run after
    /// the first pull. It returns only the local-only templates, as changes.
    /// - A template the pull brought down is already on the Node: it is not uploaded again.
    /// - A local template with the same name and body as one the Node already sent is merged
    ///   into it: deleted here, not uploaded.
    /// - Deletes of templates the Node never had are dropped.
    /// - A change waiting for a template the Node has stays queued.
    public func prepareMailTemplateInitialUpload() throws -> [MailTemplateOutboxEntry] {
        try databasePool.write { database in
            let remoteIDs = Set(try String.fetchAll(database, sql: "SELECT record_id FROM mail_template_remote WHERE deleted = 0"))
            let templates = try Self.allMailTemplates(in: database).sorted { $0.id < $1.id }
            let remoteKeys = Set(templates.filter { remoteIDs.contains($0.id) }.map(Self.mergeKey))
            for row in try Row.fetchAll(database, sql: "SELECT record_id FROM mail_template_outbox") {
                let recordID: String = row["record_id"]
                if !remoteIDs.contains(recordID) {
                    try database.execute(sql: "DELETE FROM mail_template_outbox WHERE record_id = ?", arguments: [recordID])
                }
            }
            var entries: [MailTemplateOutboxEntry] = []
            for template in templates where !remoteIDs.contains(template.id) {
                if remoteKeys.contains(Self.mergeKey(template)) {
                    try database.execute(sql: "DELETE FROM mail_templates WHERE id = ?", arguments: [template.id])
                    continue
                }
                try Self.queueMailTemplateChange(recordID: template.id, payload: template.payload(), useOnly: false, in: database)
                if let row = try Row.fetchOne(
                    database,
                    sql: "SELECT record_id, operation_id, payload_json FROM mail_template_outbox WHERE record_id = ?",
                    arguments: [template.id]
                ) {
                    entries.append(Self.outboxEntry(row))
                }
            }
            return entries
        }
    }

    /// Forgets the Node's side: the revisions applied and which templates it has. A different
    /// Node (or one restored from a backup) has its own history, so none of it carries over.
    /// Local templates and the changes waiting to send stay.
    public func resetMailTemplateRemoteState() throws {
        try databasePool.write { database in
            try database.execute(sql: "DELETE FROM mail_template_remote")
        }
    }

    /// Queues the template's current state under a new operation id. A use (`useOnly`) on top
    /// of a waiting edit stays an edit.
    private static func queueMailTemplateChange(recordID: String, payload: Data?, useOnly: Bool, in database: Database) throws {
        try database.execute(
            sql: """
                INSERT INTO mail_template_outbox (record_id, operation_id, payload_json, queued_at, use_only)
                VALUES (?, ?, ?, ?, ?)
                ON CONFLICT(record_id) DO UPDATE SET
                    operation_id = excluded.operation_id,
                    payload_json = excluded.payload_json,
                    queued_at = excluded.queued_at,
                    use_only = min(excluded.use_only, mail_template_outbox.use_only)
                """,
            arguments: [
                recordID,
                UUID().uuidString.lowercased(),
                payload.map { String(decoding: $0, as: UTF8.self) },
                Date().timeIntervalSince1970,
                useOnly,
            ]
        )
    }

    /// A pulled record over a template whose only waiting change is a use here. Returns
    /// whether the local copy changed.
    private static func mergeRemoteOverLocalUse(
        _ record: MailTemplateRemoteRecord, in database: Database, keptPayload: inout String?, undecodable: inout [String]
    ) throws -> Bool {
        let dropUse = { try database.execute(sql: "DELETE FROM mail_template_outbox WHERE record_id = ?", arguments: [record.recordID]) }
        if record.deleted || record.payload == nil {
            try dropUse()
            try database.execute(sql: "DELETE FROM mail_templates WHERE id = ?", arguments: [record.recordID])
            return database.changesCount > 0
        }
        guard let payload = record.payload,
              var merged = try? MailTemplate.decode(payload: payload, expectedID: record.recordID) else {
            // Made by a newer Plainpost: sending this device's older copy back would overwrite it.
            try dropUse()
            keptPayload = record.payload.map { String(decoding: $0, as: UTF8.self) }
            undecodable.append(record.recordID)
            return false
        }
        let local = try storedMailTemplate(id: record.recordID, in: database)
        let usedHere = local?.lastUsedAt
        if let usedHere, merged.lastUsedAt.map({ usedHere > $0 }) ?? true {
            merged.lastUsedAt = usedHere
            try queueMailTemplateChange(recordID: record.recordID, payload: merged.payload(), useOnly: true, in: database)
        } else {
            try dropUse()
        }
        guard local != merged else { return false }
        try writeMailTemplate(merged, in: database)
        return true
    }

    private static func outboxEntry(_ row: Row) -> MailTemplateOutboxEntry {
        let json: String? = row["payload_json"]
        return MailTemplateOutboxEntry(
            recordID: row["record_id"],
            operationID: row["operation_id"],
            payload: json.map { Data($0.utf8) }
        )
    }

    /// "Identical name and body" (spec §6), ignoring spaces around the name.
    private static func mergeKey(_ template: MailTemplate) -> String {
        "\(template.name.trimmingCharacters(in: .whitespacesAndNewlines))\u{0}\(template.bodyMarkdown)"
    }

    package static func writeMailTemplate(_ template: MailTemplate, in database: Database) throws {
        let payload = try template.payload()
        try database.execute(
            sql: """
                INSERT INTO mail_templates (id, payload_json, updated_at) VALUES (?, ?, ?)
                ON CONFLICT(id) DO UPDATE SET
                    payload_json = excluded.payload_json,
                    updated_at = excluded.updated_at
                """,
            arguments: [template.id, String(decoding: payload, as: UTF8.self), template.updatedAt.timeIntervalSince1970]
        )
    }

    package static func storedMailTemplate(id: String, in database: Database) throws -> MailTemplate? {
        guard let json = try String.fetchOne(
            database, sql: "SELECT payload_json FROM mail_templates WHERE id = ?", arguments: [id]
        ) else { return nil }
        return try? MailTemplate.decode(payload: Data(json.utf8), expectedID: id)
    }

    /// Every template that decodes. A row that doesn't is skipped, so one bad row never hides
    /// the rest.
    package static func allMailTemplates(in database: Database) throws -> [MailTemplate] {
        try Row.fetchAll(database, sql: "SELECT id, payload_json FROM mail_templates").compactMap { row in
            let id: String = row["id"]
            let json: String = row["payload_json"]
            return try? MailTemplate.decode(payload: Data(json.utf8), expectedID: id)
        }
    }
}
