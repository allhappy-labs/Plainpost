import Foundation
import GRDB
import PlainpostCore
import PlainpostProtocolTypes

/// A local change waiting for the Sync Node: a record's payload, or nil for a delete.
public struct UserRecordOutboxEntry: Equatable, Sendable {
    public let recordID: String
    public let operationID: String
    public let payload: Data?

    public init(recordID: String, operationID: String, payload: Data?) {
        self.recordID = recordID
        self.operationID = operationID
        self.payload = payload
    }
}

/// A record pulled from the Sync Node.
public struct UserRecordRemote: Equatable, Sendable {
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

/// The store-backed record kinds Swift keeps, through the Sync Node, one path for all: Smart Inbox label definitions
/// (`mail_label.v1`), the writer profile (`writer_profile.v1`), the calendar's preferences and event links
/// (`calendar_preferences.v1`, `calendar_event_link.v1`), and signatures with their per-account defaults
/// (`signature.v1`, `signature_defaults.v1`). Last write wins by arrival at the Node, as for every user record. The
/// splits, sender overrides and returned reminders (`inbox_split.v1`, `sender_split.v1`, `reminder_return.v1`,
/// `reminder_seen.v1`) are the core's definitions and sync (phase 6 plan, decision 14; P6-u3): their rows here are
/// only the one-time import's source.
///
/// - `user_record_outbox`: local changes the Node hasn't confirmed, one per record (a newer
///   change replaces an older one under a new operation id). Every local save, delete and
///   move queues one in its own write transaction.
/// - `user_record_remote`: the Node's side per record: the last revision applied, whether it
///   is deleted there, and its bytes when this device couldn't apply them (made by a newer
///   Plainpost, or a label for an account this device doesn't have). Forgotten for a new Node.
/// - `mail_labels.synced`: labels made in Settings or the split library (`saveMailLabel`).
///   Labels imported from the provider's folders stay 0 and never sync.
extension SQLiteMailStore {
    static let userRecordKinds: Set<String> = [
        MailLabelRecordV1.kind, WriterProfileRecordV1.kind,
        CalendarPreferencesRecordV1.kind, CalendarEventLinkRecordV1.kind,
        MailSignatureRecordV1.kind, SignatureDefaultsRecordV1.kind,
    ]

    private enum RemoteOutcome {
        case changed, unchanged, parked
    }

    package func migrateUserRecordSync() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v91-user-record-sync", foreignKeyChecks: .immediate) { database in
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS user_record_outbox (
                    kind TEXT NOT NULL,
                    record_id TEXT NOT NULL,
                    operation_id TEXT NOT NULL,
                    payload_json TEXT,
                    queued_at REAL NOT NULL,
                    PRIMARY KEY (kind, record_id)
                );
                CREATE TABLE IF NOT EXISTS user_record_remote (
                    kind TEXT NOT NULL,
                    record_id TEXT NOT NULL,
                    revision INTEGER NOT NULL,
                    deleted INTEGER NOT NULL CHECK (deleted IN (0, 1)),
                    undecodable_payload TEXT,
                    PRIMARY KEY (kind, record_id)
                );
                CREATE TABLE IF NOT EXISTS user_record_repull (
                    kind TEXT PRIMARY KEY,
                    account_ids_json TEXT NOT NULL
                );
                """)
            try database.execute(sql: "ALTER TABLE mail_labels ADD COLUMN synced INTEGER NOT NULL DEFAULT 0")
            // Labels someone described or gave to Smart Inbox were made here, not imported.
            try database.execute(sql: "UPDATE mail_labels SET synced = 1 WHERE description <> '' OR smart_inbox_enabled = 1")
        }
        try migrator.migrate(databasePool)
    }

    // MARK: - Local changes

    /// Changes of `kind` the Node hasn't confirmed, oldest first.
    public func userRecordPendingChanges(kind: String) throws -> [UserRecordOutboxEntry] {
        try databasePool.read { database in
            try Self.pendingUserRecordChanges(kind: kind, database: database)
        }
    }

    /// These operations are done with: the Node took them, or refused them for good (the sync
    /// acknowledges both). A change queued after one of them stays. What the Node holds is
    /// learnt only from the pull that follows every push, never from this.
    public func acknowledgeUserRecordChanges(kind: String, operationIDs: [String]) throws {
        guard !operationIDs.isEmpty else { return }
        try databasePool.write { database in
            for operationID in operationIDs {
                try database.execute(
                    sql: "DELETE FROM user_record_outbox WHERE kind = ? AND operation_id = ?",
                    arguments: [kind, operationID]
                )
            }
        }
    }

    /// Queues `payload` (nil: a delete) as the record's one waiting change. Called inside the
    /// write that made the change.
    static func queueUserRecordChange(kind: String, recordID: String, payload: Data?, database: Database) throws {
        try database.execute(
            sql: """
                INSERT INTO user_record_outbox (kind, record_id, operation_id, payload_json, queued_at)
                VALUES (?, ?, ?, ?, ?)
                ON CONFLICT(kind, record_id) DO UPDATE SET
                    operation_id = excluded.operation_id,
                    payload_json = excluded.payload_json,
                    queued_at = excluded.queued_at
                """,
            arguments: [
                kind, recordID, UUID().uuidString.lowercased(),
                payload.map { String(decoding: $0, as: UTF8.self) }, Date().timeIntervalSince1970,
            ]
        )
    }

    // MARK: - Pulled records

    /// Applies pulled records of `kind` in revision order. True when local data changed.
    /// - A revision no newer than one already applied is skipped.
    /// - A record with a change still waiting here is never overwritten: that change is
    ///   pushed next and, arriving last, wins on every device.
    /// - A tombstone deletes the local copy (a removed default split stays removed).
    /// - A record this version can't read, or a label for an account this device doesn't
    ///   have, is kept as it came and changes nothing; `retryParkedUserRecords` tries again.
    /// - Nothing applied is queued, so a pull is never pushed back.
    @discardableResult
    public func applyRemoteUserRecords(kind: String, _ records: [UserRecordRemote]) throws -> Bool {
        guard Self.userRecordKinds.contains(kind) else { return false }
        var changed = false
        for record in records.sorted(by: { $0.revision < $1.revision }) {
            let outcome = try writeMovingLabelsToCore { database in
                try applyRemoteUserRecord(kind: kind, record, skippingApplied: true, database: database)
            }
            changed = changed || outcome == .changed
        }
        if changed { try? flushAuditOutbox() }
        return changed
    }

    /// Applies the parked records that this device can now use (their account was added).
    /// True when local data changed.
    @discardableResult
    public func retryParkedUserRecords(kind: String) throws -> Bool {
        let rows = try databasePool.read { database in
            try Row.fetchAll(
                database,
                sql: """
                    SELECT r.record_id, r.revision, r.undecodable_payload FROM user_record_remote r
                    WHERE r.kind = ? AND r.deleted = 0 AND r.undecodable_payload IS NOT NULL
                      AND NOT EXISTS (SELECT 1 FROM user_record_outbox o WHERE o.kind = r.kind AND o.record_id = r.record_id)
                    ORDER BY r.revision, r.record_id
                    """,
                arguments: [kind]
            )
        }
        var changed = false
        for row in rows {
            let record = UserRecordRemote(
                recordID: row["record_id"], revision: row["revision"],
                payload: Data((row["undecodable_payload"] as String).utf8), deleted: false
            )
            let outcome = try writeMovingLabelsToCore { database in
                try applyRemoteUserRecord(kind: kind, record, skippingApplied: false, database: database)
            }
            changed = changed || outcome == .changed
        }
        if changed { try? flushAuditOutbox() }
        return changed
    }

    // MARK: - First upload

    /// The one-time upload to a Sync Node, run after the first pull. It returns only the
    /// records the Node doesn't have, queued as changes.
    /// - A record the pull brought down, or its tombstone, is the Node's: a seeded default
    ///   split it has (or deleted) is not uploaded.
    /// - A waiting delete stays queued, even of a record the Node never had: the Node keeps
    ///   the tombstone, so a default deleted here before connecting isn't seeded back by a
    ///   fresh device.
    /// - A local label with the same title and scope as one the Node has is merged into it.
    /// - Provider-imported labels never sync.
    public func prepareUserRecordInitialUpload(kind: String) throws -> [UserRecordOutboxEntry] {
        guard Self.userRecordKinds.contains(kind) else { return [] }
        return try writeMovingLabelsToCore { database in
            if kind == MailLabelRecordV1.kind {
                try mergeLocalLabelsIntoNodeLabels(database: database)
            }
            // Labels merged away above are still in the core until this write commits.
            let mergedAway = openCoreBatch(database)?.deletedLabelIDs ?? []
            let known = Set(try String.fetchAll(
                database, sql: "SELECT record_id FROM user_record_remote WHERE kind = ?", arguments: [kind]
            ))
            var uploaded: Set<String> = []
            for (recordID, payload) in try localUserRecords(kind: kind, database: database)
            where !known.contains(recordID) && !(kind == MailLabelRecordV1.kind && mergedAway.contains(recordID)) {
                try Self.queueUserRecordChange(kind: kind, recordID: recordID, payload: payload, database: database)
                uploaded.insert(recordID)
            }
            return try Self.pendingUserRecordChanges(kind: kind, database: database).filter { uploaded.contains($0.recordID) }
        }
    }

    /// Forgets the Node's side of `kind`: revisions applied, which records it has, parked
    /// records. A different Node, or one restored from a backup, has its own history. Local
    /// records and their waiting changes stay.
    public func resetUserRecordRemoteState(kind: String) throws {
        try databasePool.write { database in
            try database.execute(sql: "DELETE FROM user_record_remote WHERE kind = ?", arguments: [kind])
        }
    }

    // MARK: - Re-pull after an account comes back

    /// Called in the account-deletion transaction with the kinds the account had records of: its
    /// labels with their `label.<id>` splits, its calendar event links, its signature defaults. They are gone here (nothing
    /// of the account is kept), so once an account is added again those kinds are pulled from the
    /// Node again.
    static func scheduleUserRecordRepullAfterAccountDeletion(
        kinds: [String], deletedAccountID: String? = nil, database: Database
    ) throws {
        guard try database.tableExists("user_record_repull") else { return }
        // The registry without the deleted account (a seeding store deletes its row in this transaction, which the
        // core's reader doesn't see yet).
        let ids = try registryAccountIDs(in: database).subtracting(deletedAccountID.map { [$0] } ?? []).sorted()
        let json = String(decoding: try JSONEncoder().encode(ids), as: UTF8.self)
        for kind in kinds {
            try database.execute(
                sql: """
                    INSERT INTO user_record_repull (kind, account_ids_json) VALUES (?, ?)
                    ON CONFLICT(kind) DO UPDATE SET account_ids_json = excluded.account_ids_json
                    """,
                arguments: [kind, json]
            )
        }
    }

    /// True once per kind, when an account has been added since an account's labels were
    /// deleted: the consumer then starts the kind over for the Node, pulling it all again.
    /// Whether `takeUserRecordRepullIfAccountAdded` would take a re-pull now, without taking it (P6-u4: the core is
    /// told to restart the kind first, and the re-pull is taken only once it was).
    public func userRecordRepullIsDue(kind: String) throws -> Bool {
        try databasePool.read { database in
            guard let json = try String.fetchOne(
                database, sql: "SELECT account_ids_json FROM user_record_repull WHERE kind = ?", arguments: [kind]
            ) else { return false }
            let before = Set((try? JSONDecoder().decode([String].self, from: Data(json.utf8))) ?? [])
            return !(try Self.registryAccountIDs(in: database)).subtracting(before).isEmpty
        }
    }

    public func takeUserRecordRepullIfAccountAdded(kind: String) throws -> Bool {
        // Asked on every sync pass: a read first, and a write only when a re-pull is recorded.
        let recorded = try databasePool.read { database in
            try Bool.fetchOne(database, sql: "SELECT EXISTS(SELECT 1 FROM user_record_repull WHERE kind = ?)", arguments: [kind]) ?? false
        }
        guard recorded else { return false }
        return try databasePool.write { database in
            guard let json = try String.fetchOne(
                database, sql: "SELECT account_ids_json FROM user_record_repull WHERE kind = ?", arguments: [kind]
            ) else { return false }
            let before = Set((try? JSONDecoder().decode([String].self, from: Data(json.utf8))) ?? [])
            let now = try Self.registryAccountIDs(in: database)
            guard !now.subtracting(before).isEmpty else {
                // Removing more accounts keeps the list current.
                if now != before {
                    try database.execute(
                        sql: "UPDATE user_record_repull SET account_ids_json = ? WHERE kind = ?",
                        arguments: [String(decoding: try JSONEncoder().encode(now.sorted()), as: UTF8.self), kind]
                    )
                }
                return false
            }
            try database.execute(sql: "DELETE FROM user_record_repull WHERE kind = ?", arguments: [kind])
            return true
        }
    }

    // MARK: - Internals

    private func applyRemoteUserRecord(
        kind: String, _ record: UserRecordRemote, skippingApplied: Bool, database: Database
    ) throws -> RemoteOutcome {
        if skippingApplied, let applied = try Int64.fetchOne(
            database, sql: "SELECT revision FROM user_record_remote WHERE kind = ? AND record_id = ?",
            arguments: [kind, record.recordID]
        ), applied >= record.revision {
            return .unchanged
        }
        let payload = record.deleted ? nil : record.payload
        func remember(parked: Data? = nil) throws {
            try database.execute(
                sql: """
                    INSERT INTO user_record_remote (kind, record_id, revision, deleted, undecodable_payload)
                    VALUES (?, ?, ?, ?, ?)
                    ON CONFLICT(kind, record_id) DO UPDATE SET
                        revision = excluded.revision, deleted = excluded.deleted,
                        undecodable_payload = excluded.undecodable_payload
                    """,
                arguments: [
                    kind, record.recordID, record.revision, payload == nil,
                    parked.map { String(decoding: $0, as: UTF8.self) },
                ]
            )
        }
        if try Bool.fetchOne(
            database,
            sql: "SELECT EXISTS(SELECT 1 FROM user_record_outbox WHERE kind = ? AND record_id = ?)",
            arguments: [kind, record.recordID]
        ) == true {
            try remember()
            return .unchanged
        }
        guard let payload else {
            try remember()
            return try deleteLocalUserRecord(kind: kind, recordID: record.recordID, database: database) ? .changed : .unchanged
        }
        let outcome: RemoteOutcome
        switch kind {
        case WriterProfileRecordV1.kind:
            guard record.recordID == WriterProfile.recordID, let profile = try? WriterProfileRecordV1.decode(payload) else {
                outcome = .parked
                break
            }
            let canonical = try WriterProfileRecordV1.encode(profile)
            if try Self.storedWriterProfilePayload(in: database) == canonical {
                outcome = .unchanged
            } else {
                try Self.writeWriterProfile(payload: canonical, updatedAt: profile.updatedAt, in: database)
                outcome = .changed
            }
        case CalendarPreferencesRecordV1.kind:
            let applied = try Self.applyRemoteCalendarPreferences(recordID: record.recordID, payload: payload, database: database)
            outcome = applied.map { $0 ? .changed : .unchanged } ?? .parked
        case CalendarEventLinkRecordV1.kind:
            if try Self.dropCalendarEventLinkOfMissingAccount(recordID: record.recordID, payload: payload, database: database) {
                return .parked
            }
            let applied = try Self.applyRemoteCalendarEventLink(recordID: record.recordID, payload: payload, database: database)
            outcome = applied.map { $0 ? .changed : .unchanged } ?? .parked
        case MailSignatureRecordV1.kind:
            let applied = try Self.applyRemoteMailSignature(recordID: record.recordID, payload: payload, database: database)
            outcome = applied.map { $0 ? .changed : .unchanged } ?? .parked
        case SignatureDefaultsRecordV1.kind:
            let applied = try Self.applyRemoteSignatureDefaults(recordID: record.recordID, payload: payload, database: database)
            outcome = applied.map { $0 ? .changed : .unchanged } ?? .parked
        default:
            guard let label = try? MailLabelRecordV1.decode(payload), label.id == record.recordID else {
                outcome = .parked
                break
            }
            outcome = try writeRemoteMailLabel(label, database: database)
        }
        try remember(parked: outcome == .parked ? payload : nil)
        return outcome
    }

    /// Removes the local copy for a pulled tombstone. True when something went.
    private func deleteLocalUserRecord(kind: String, recordID: String, database: Database) throws -> Bool {
        switch kind {
        case WriterProfileRecordV1.kind:
            try database.execute(sql: "DELETE FROM writer_profile WHERE id = ?", arguments: [recordID])
            return database.changesCount > 0
        case CalendarPreferencesRecordV1.kind:
            try database.execute(sql: "DELETE FROM calendar_preferences WHERE id = ?", arguments: [recordID])
            return database.changesCount > 0
        case CalendarEventLinkRecordV1.kind:
            try database.execute(sql: "DELETE FROM calendar_event_links WHERE record_id = ?", arguments: [recordID])
            return database.changesCount > 0
        case MailSignatureRecordV1.kind:
            try database.execute(sql: "DELETE FROM mail_signatures WHERE id = ?", arguments: [recordID])
            return database.changesCount > 0
        case SignatureDefaultsRecordV1.kind:
            try database.execute(sql: "DELETE FROM signature_defaults WHERE record_id = ?", arguments: [recordID])
            return database.changesCount > 0
        default:
            guard try mailLabel(id: recordID) != nil else { return false }
            // The device that deleted it sent its `label.<id>` splits' tombstones too.
            try removeMailLabel(id: recordID, database: database, actorID: "sync-node", journal: false)
            return true
        }
    }

    /// Saves a pulled label without queueing it. A label here with the same title and scope
    /// that the Node doesn't have is merged into it. A label this device can't hold yet (its
    /// account isn't here, or another label here takes its title) is parked.
    ///
    /// The account ID v2 rescope (conversation-state design §5.4, owner decision O2 A): a label
    /// scoped to an account that isn't here, whose ID is the v1 ID of the address of one that is
    /// (the owner removed the account and added it again under its v2 ID), moves to that account
    /// and is queued for the Node, so every device sees the new scope. A parked label moves when
    /// its account is added (`retryParkedUserRecords`); one pulled later moves as it arrives.
    private func writeRemoteMailLabel(_ pulled: MailLabelDefinition, database: Database) throws -> RemoteOutcome {
        var label = pulled
        var rescoped = false
        if let accountID = label.scope.accountID, try !Self.registryHasAccount(accountID.rawValue, in: database) {
            guard let heir = try Self.accountHoldingV1ID(accountID, database: database) else { return .parked }
            label = MailLabelDefinition(
                id: pulled.id, title: pulled.title, description: pulled.description,
                isSmartInboxEnabled: pulled.isSmartInboxEnabled, autoDone: pulled.autoDone, scope: .account(heir),
                createdAt: pulled.createdAt, updatedAt: pulled.updatedAt
            )
            rescoped = true
        }
        let outcome = try writeRemoteMailLabelInScope(label, database: database)
        if rescoped, outcome != .parked {
            try Self.queueUserRecordChange(
                kind: MailLabelRecordV1.kind, recordID: label.id, payload: try MailLabelRecordV1.encode(label),
                database: database
            )
        }
        return outcome
    }

    /// The one account here whose address had `v1ID` before account ID v2 (`AccountID.stableAccountIDv1`); nil when
    /// none, or when two share it (a.b@ and a_b@: which one the label meant can't be told).
    static func accountHoldingV1ID(_ v1ID: AccountID, database: Database) throws -> AccountID? {
        let heirs = try registryAccounts(in: database).compactMap { row -> AccountID? in
            let id = AccountID(row.accountID)
            return AccountID.stableAccountIDv1(email: row.email) == v1ID && id != v1ID ? id : nil
        }
        return heirs.count == 1 ? heirs[0] : nil
    }

    private func writeRemoteMailLabelInScope(_ label: MailLabelDefinition, database: Database) throws -> RemoteOutcome {
        if let existing = try storedMailLabel(id: label.id) {
            guard existing.scopeAccountID == label.scope.accountID?.rawValue else { return .parked }
            if existing.synced,
               (try? MailLabelRecordV1.encode(CoreReadMapping.label(existing))) == (try? MailLabelRecordV1.encode(label)) {
                return .unchanged
            }
        }
        // With a core writer the label ops wait for the commit (`coreBatch`): the checks leave out
        // the labels the merge takes away (the core still has them until then), and a rollback takes
        // the queued ops back too.
        let batch = try coreBatch(database)
        let mark = batch?.mark
        let definitionQueue = Self.openDefinitionQueue(database)
        let definitionMark = definitionQueue?.mark
        do {
            // Saved, merged, then checked: a title or Smart Inbox limit clash that the merge
            // didn't resolve rolls it all back and parks the record.
            try database.inSavepoint {
                try writeMailLabelRow(label, database: database)
                for id in try sameTitleLocalOnlyLabels(as: label, database: database) {
                    try mergeMailLabel(id, into: label.id, database: database)
                }
                let mergedAway = batch?.deletedLabelIDs ?? []
                try validateEffectiveTitleUniqueness(database: database, label: label, excluding: mergedAway)
                try validateEffectiveSmartInboxLimit(database: database, replacing: label, excluding: mergedAway)
                return .commit
            }
        } catch is MailLabelValidationError {
            if let batch, let mark { batch.rollBack(to: mark) }
            if let definitionQueue, let definitionMark { definitionQueue.rollBack(to: definitionMark) }
            return .parked
        }
        try rebuildEffectiveLabelProjection(database: database, labelID: label.id)
        return .changed
    }

    /// The labels made here (synced, or imported) with `label`'s title and scope that the Node
    /// doesn't have: merged into it rather than kept as a second label of the same name.
    private func sameTitleLocalOnlyLabels(as label: MailLabelDefinition, database: Database) throws -> [String] {
        let mergedAway = openCoreBatch(database)?.deletedLabelIDs ?? []
        let nodeLabels = try Self.nodeLabelIDs(database: database)
        return try coreReads().labels().filter {
            $0.id != label.id && $0.normalizedTitle == label.normalizedTitle
                && $0.scopeAccountID == label.scope.accountID?.rawValue
                && !nodeLabels.contains($0.id) && !mergedAway.contains($0.id)
        }.map(\.id).sorted()
    }

    /// The labels the Node holds (`user_record_remote`, the app DB's).
    private static func nodeLabelIDs(database: Database) throws -> Set<String> {
        Set(try String.fetchAll(
            database,
            sql: "SELECT record_id FROM user_record_remote WHERE kind = ? AND deleted = 0",
            arguments: [MailLabelRecordV1.kind]
        ))
    }

    /// The first upload's half of the merge: a local synced label whose title and scope match
    /// a label the Node has goes into that one.
    private func mergeLocalLabelsIntoNodeLabels(database: Database) throws {
        let nodeLabelIDs = try Self.nodeLabelIDs(database: database)
        let nodeLabels = nodeLabelIDs.isEmpty ? [] : try coreReads().labels(ids: nodeLabelIDs.sorted())
            .sorted { $0.id < $1.id }.map(CoreReadMapping.label)
        for label in nodeLabels {
            for id in try sameTitleLocalOnlyLabels(as: label, database: database) {
                try mergeMailLabel(id, into: label.id, database: database)
            }
            try rebuildEffectiveLabelProjection(database: database, labelID: label.id)
        }
    }

    /// Moves everything that names label `from` to `into`: assignments, exclusions, the rules naming it and its
    /// `label.<id>` split, then removes `from` with its waiting change. The rules, splits and overrides are the
    /// core's definitions (P6-u3): their rewrite is queued as `DefinitionWrite` ops (each queued for the Node), sent
    /// once the transaction commits, never written to the app DB. The moved-table half goes to the core's batch
    /// (`MergeMailLabel`); without a core writer it is test seeding only (DEBUG), and release builds throw
    /// `CoreWriteBoundaryError` before writing anything (P4-f3).
    private func mergeMailLabel(_ from: String, into: String, database: Database) throws {
        let messageIDs = try labelMessageIDs(labelID: from)
        let batch = try coreBatch(database)
        if let batch {
            batch.add(.merge(from: from, into: into))
        } else {
            #if DEBUG
            try requireSwiftCoreTableWrites()
            try database.execute(
                sql: """
                    INSERT OR IGNORE INTO message_label_assignments (message_id, label_id, source_kind, source_id, created_at)
                    SELECT message_id, ?, source_kind, source_id, created_at FROM message_label_assignments WHERE label_id = ?;
                    INSERT OR IGNORE INTO message_label_exclusions (message_id, label_id, created_at)
                    SELECT message_id, ?, created_at FROM message_label_exclusions WHERE label_id = ?;
                    """,
                arguments: [into, from, into, from]
            )
            #else
            throw CoreWriteBoundaryError.noCoreWriter(function: #function)
            #endif
        }
        try changeDefinitions(database: database, .merge(from: from, into: into))
        #if DEBUG
        if batch == nil {
            try database.execute(sql: "DELETE FROM mail_labels WHERE id = ?", arguments: [from])
        }
        #endif
        try database.execute(
            sql: "DELETE FROM user_record_outbox WHERE kind = ? AND record_id = ?",
            arguments: [MailLabelRecordV1.kind, from]
        )
        try rebuildEffectiveLabelProjections(database: database, messageIDs: messageIDs)
    }

    /// The definitions' half of a label merge: rules name `into` for `from` (their update time kept, as a label
    /// change isn't an edit of the rule), `from`'s split becomes `into`'s (unless `into` has one), filter splits
    /// that named `from` and overrides pinned to its split follow it.
    static func mergeLabel(_ from: String, into: String, in definitions: inout DefinitionsWorkingCopy, now: Date) {
        for index in definitions.rules.indices where definitions.rules[index].labelIDs.contains(from) {
            definitions.rules[index].labelIDs = Array(Set(definitions.rules[index].labelIDs.map { $0 == from ? into : $0 })).sorted()
        }
        let fromSplit = InboxSplitCatalog.labelSplitID(labelID: from)
        let intoSplit = InboxSplitCatalog.labelSplitID(labelID: into)
        if let old = definitions.splits.first(where: { $0.id == fromSplit }) {
            if !definitions.splits.contains(where: { $0.id == intoSplit }) {
                definitions.splits.append(InboxSplit(
                    id: intoSplit, title: old.title, source: .label(id: into), position: old.position,
                    alsoShowInImportant: old.alsoShowInImportant, updatedAt: now
                ))
            }
            definitions.splits.removeAll { $0.id == fromSplit }
        }
        for index in definitions.splits.indices {
            guard case .filter(let criteria) = definitions.splits[index].source,
                  criteria.contains(where: { $0.field == .label && $0.value == from }) else { continue }
            definitions.splits[index].source = .filter(criteria.map {
                $0.field == .label && $0.value == from ? InboxSplitFilterCriterion(field: .label, value: into) : $0
            })
            definitions.splits[index].updatedAt = now
        }
        for index in definitions.overrides.indices where definitions.overrides[index].target.splitID == fromSplit {
            definitions.overrides[index] = SenderSplitOverride(
                address: definitions.overrides[index].address, target: .split(intoSplit), updatedAt: now
            )
        }
    }

    static func upsertMailLabel(_ label: MailLabelDefinition, database: Database) throws {
        try database.execute(
            sql: """
                INSERT INTO mail_labels (
                    id, title, normalized_title, description, smart_inbox_enabled, auto_done,
                    scope_account_id, created_at, updated_at, synced
                ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 1)
                ON CONFLICT(id) DO UPDATE SET
                    title = excluded.title,
                    normalized_title = excluded.normalized_title,
                    description = excluded.description,
                    smart_inbox_enabled = excluded.smart_inbox_enabled,
                    auto_done = excluded.auto_done,
                    updated_at = excluded.updated_at,
                    synced = 1
                """,
            arguments: [
                label.id, label.title, label.normalizedTitle, label.description, label.isSmartInboxEnabled, label.autoDone,
                label.scope.accountID?.rawValue, label.createdAt.timeIntervalSince1970, label.updatedAt.timeIntervalSince1970,
            ]
        )
    }

    /// Every local record of `kind`, as it would be sent.
    private func localUserRecords(kind: String, database: Database) throws -> [(String, Data)] {
        switch kind {
        case WriterProfileRecordV1.kind:
            return try Self.storedWriterProfilePayload(in: database).map { [(WriterProfile.recordID, $0)] } ?? []
        case CalendarPreferencesRecordV1.kind:
            return try Self.localCalendarPreferencesRecords(in: database)
        case CalendarEventLinkRecordV1.kind:
            return try Self.localCalendarEventLinkRecords(in: database)
        case MailSignatureRecordV1.kind:
            return try Self.localMailSignatureRecords(in: database)
        case SignatureDefaultsRecordV1.kind:
            return try Self.localSignatureDefaultsRecords(in: database)
        default:
            return try coreReads().labels().filter(\.synced).sorted { $0.id < $1.id }.compactMap { row in
                let label = CoreReadMapping.label(row)
                return (try? MailLabelRecordV1.encode(label)).map { (label.id, $0) }
            }
        }
    }

    static func pendingUserRecordChanges(kind: String, database: Database) throws -> [UserRecordOutboxEntry] {
        try Row.fetchAll(
            database,
            sql: """
                SELECT record_id, operation_id, payload_json FROM user_record_outbox
                WHERE kind = ? ORDER BY queued_at, record_id
                """,
            arguments: [kind]
        ).map { row in
            UserRecordOutboxEntry(
                recordID: row["record_id"], operationID: row["operation_id"],
                payload: (row["payload_json"] as String?).map { Data($0.utf8) }
            )
        }
    }
}
