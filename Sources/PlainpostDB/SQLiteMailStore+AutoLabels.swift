import Foundation
import GRDB
import PlainpostCore
import PlainpostProtocolTypes

/// Built-in labels and Auto Done. `mail_labels.auto_done_since` is when this device first knew
/// of Auto Done on a label (triggers, so an edit here and a pulled record count alike): only
/// mail sent after it is marked Done, so turning it on doesn't sweep the Inbox.
extension SQLiteMailStore {
    package func migrateAutoLabels() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v102-auto-labels", foreignKeyChecks: .immediate) { database in
            try database.execute(sql: """
                ALTER TABLE mail_labels ADD COLUMN auto_done INTEGER NOT NULL DEFAULT 0;
                ALTER TABLE mail_labels ADD COLUMN auto_done_since REAL;
                CREATE TABLE IF NOT EXISTS auto_done_log (
                    message_id TEXT PRIMARY KEY,
                    label_id TEXT NOT NULL,
                    account_id TEXT NOT NULL,
                    done_at REAL NOT NULL
                );
                CREATE TRIGGER mail_labels_auto_done_on
                AFTER UPDATE OF auto_done ON mail_labels
                WHEN NEW.auto_done = 1 AND OLD.auto_done = 0
                BEGIN
                    UPDATE mail_labels SET auto_done_since = CAST(strftime('%s', 'now') AS REAL) WHERE id = NEW.id;
                END;
                CREATE TRIGGER mail_labels_auto_done_added
                AFTER INSERT ON mail_labels
                WHEN NEW.auto_done = 1
                BEGIN
                    UPDATE mail_labels SET auto_done_since = CAST(strftime('%s', 'now') AS REAL) WHERE id = NEW.id;
                END;
                """)
            try Self.seedBuiltInLabels(database: database)
        }
        try migrator.migrate(databasePool)
    }

    /// Skips a title already in use, and whatever would pass the Smart Inbox label limit. No
    /// outbox entries: these aren't edits. The first upload to a Node sends what it doesn't have.
    private static func seedBuiltInLabels(database: Database) throws {
        let global = try Int.fetchOne(
            database, sql: "SELECT COUNT(*) FROM mail_labels WHERE smart_inbox_enabled = 1 AND scope_account_id IS NULL"
        ) ?? 0
        let busiestAccount = try Int.fetchOne(database, sql: """
            SELECT COALESCE(MAX(enabled), 0) FROM (
                SELECT COUNT(*) AS enabled FROM mail_labels
                WHERE smart_inbox_enabled = 1 AND scope_account_id IS NOT NULL
                GROUP BY scope_account_id
            )
            """) ?? 0
        var room = 24 - global - busiestAccount
        for label in MailLabelDefinition.builtIns where room > 0 {
            let inUse = try Bool.fetchOne(
                database, sql: "SELECT EXISTS(SELECT 1 FROM mail_labels WHERE normalized_title = ?)",
                arguments: [label.normalizedTitle]
            ) ?? false
            guard !inUse else { continue }
            try upsertMailLabel(label, database: database)
            room -= 1
        }
    }

    /// Turns Auto Done on or off for a label; the change syncs with the label.
    public func setMailLabelAutoDone(id: String, isEnabled: Bool) throws {
        do {
            try writeMovingLabelsToCore { database in
                guard let stored = try mailLabel(id: id) else {
                    throw MailLabelValidationError.unknownLabel
                }
                let validated = try MailLabelDefinition.validated(
                    id: stored.id, title: stored.title, description: stored.description,
                    isSmartInboxEnabled: stored.isSmartInboxEnabled, autoDone: isEnabled,
                    scope: stored.scope, createdAt: stored.createdAt, updatedAt: Date()
                )
                try writeMailLabelRow(validated, database: database)
                try Self.queueUserRecordChange(
                    kind: MailLabelRecordV1.kind, recordID: id,
                    payload: try MailLabelRecordV1.encode(validated), database: database
                )
            }
        } catch let error as MailLabelValidationError {
            throw error
        } catch {
            throw databaseError(error)
        }
        MailStoreChangeSignal.post(scope: .all)
    }

    /// Inbox messages Auto Done should act on, newest first: the Smart Inbox pass gave them a
    /// label with Auto Done after it was turned on, and:
    /// - they haven't been auto-done before, and the user didn't take the label off;
    /// - their conversation isn't one the user wrote in, or one they moved back from Done;
    /// - their sender isn't pinned Always Important.
    public func autoDoneCandidates(limit: Int, accountIDs: [AccountID]? = nil) throws -> [(messageID: MessageID, accountID: AccountID, labelID: String)] {
        if let accountIDs, accountIDs.isEmpty { return [] }
        let reads = try coreReads()
        // The core's AutoDoneCandidates (P5-T1), with the app DB's triage definitions (written in, pinned senders).
        return try reads.autoDoneCandidates(
            triage: coreTriageContext(), limit: limit, accountIDs: accountIDs
        )
    }

    /// Written once the message is Done. It's never auto-done again, so ⇧E sticks.
    /// Without a core writer: test seeding only (DEBUG); release builds throw `CoreWriteBoundaryError`
    /// (P4-f3), as production writes it through the core's `MarkAutoDone`.
    public func recordAutoDone(messageID: MessageID, labelID: String, accountID: AccountID, now: Date) throws {
        if let coreMailWriter {
            try coreMailWriter.markAutoDone(messageID: messageID, labelID: labelID, accountID: accountID)
            return
        }
        #if DEBUG
        try requireSwiftCoreTableWrites()
        try databasePool.write { database in
            try database.execute(
                sql: "INSERT OR IGNORE INTO auto_done_log(message_id, label_id, account_id, done_at) VALUES (?, ?, ?, ?)",
                arguments: [messageID.rawValue, labelID, accountID.rawValue, now.timeIntervalSince1970]
            )
        }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// Tells the core's Auto Done what only the app knows (docs/plans/2026-11-29-auto-done-in-core-design.md,
    /// decision 7): this device's AI switch, and the conversations the person has open or a parked reply names, held
    /// for `holdSeconds` unless renewed (nil: until the next call, for a core in the app's own process). Without a
    /// core writer (a test store) it goes nowhere.
    public func setAutoDoneHost(enabled: Bool, messageIDs: [String], conversationKeys: [String], holdSeconds: Int?) throws {
        try coreMailWriter?.setAutoDoneHost(.init(
            enabled: enabled, messageIDs: messageIDs, conversationKeys: conversationKeys, holdSeconds: holdSeconds
        ))
    }

    /// Whether the core's Auto Done couldn't mark some mail Done and waits to try again (false without a writer).
    public func autoDoneIsFailing() throws -> Bool {
        try coreMailWriter?.autoDoneIsFailing() ?? false
    }

    /// Those of `ids` auto-done before.
    public func autoDoneLogged(_ ids: [MessageID]) throws -> Set<MessageID> {
        guard !ids.isEmpty else { return [] }
        return try coreReads().autoDoneLogged(ids)
    }
}

extension SQLiteMailStore {
    /// Whether anything keeps these messages (one conversation's) from Auto Done for `labelID`:
    /// the user wrote in it, a sender is pinned Always Important, or one predates Auto Done on
    /// the label or had the label taken off.
    public func autoDoneConversationIsBlocked(_ ids: [MessageID], labelID: String) throws -> Bool {
        guard !ids.isEmpty else { return false }
        let reads = try coreReads()
        return try reads.autoDoneConversation(ids, labelID: labelID, triage: coreTriageContext()).blocked
    }

    /// What a saved reply draft names these messages by: their thread, or the message itself.
    public func autoDoneConversationKeys(_ ids: [MessageID]) throws -> Set<String> {
        guard !ids.isEmpty else { return [] }
        // The keys don't depend on the triage definitions: none are read.
        return Set(try coreReads().autoDoneConversation(ids, labelID: "", triage: CoreReadMapping.noTriage).conversationKeys)
    }

    /// Whether every copy of the message is in Trash or Spam.
    public func messageIsInTrashOrSpam(_ id: MessageID) throws -> Bool {
        try coreReads().messagesInTrashOrSpam([id]).contains(id)
    }
}
