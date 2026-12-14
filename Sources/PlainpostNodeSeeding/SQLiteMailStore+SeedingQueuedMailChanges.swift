// DEBUG test seeding (P6-f): the Swift Node-mode store writers production deleted, kept for tests that seed
// Node-backed accounts and mirrored rows. Not a twin of the core: seeding only.
#if DEBUG
import Foundation
import GRDB
import PlainpostDB
import PlainpostCore

/// A Sync Node account's Done, Trash, Move, Spam or star shows on the device the moment it is
/// journaled, not when its Node answers. A Node that is away (no tunnel, no signal) used to
/// leave the change `pending` with nothing written locally: the row came back on the next
/// reload or launch, though the change was still on its way. Read state already worked this
/// way (`message_seen_intents`).
///
/// The change is written through the confirmed-change hold (`recordConfirmedChange`, route
/// `node`), so stale Node reads never undo it and a read that reflects it ends the hold, as
/// for a confirmed change. `mail_queued_changes` keeps, per operation, the provider copies it
/// took out of place (with their flags) and the star the message had, so a change that ends
/// without taking effect puts exactly those back (`withdrawQueuedMailChange`), and a direct
/// fallback dispatch can act on the real copies (`restoreQueuedMailChangeForDirect`).
public extension SQLiteMailStore {
    /// Shows journaled operation `operationID` now. Nothing for a kind that isn't a placement
    /// or star, for a message that's gone, or for an operation already shown. Returns whether
    /// it showed.
    /// Test seeding only (DEBUG): production writes go through `CoreNodeMirrorStore` (P4-f3).
    @discardableResult
    func showQueuedMailChange(
        operationID: String, kind: MailIntentKind, messageID: MessageID, folder: String?, now: Date = Date()
    ) throws -> Bool {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        guard Self.queuedChangeKinds.contains(kind),
              try nodeModeSchemaStatus(migration: Self.nodeModeConfirmedChangesMigration) == .available
        else { return false }
        let shown = try databasePool.write { database -> Bool in
            guard try database.tableExists(Self.queuedChangesTable),
                  try Row.fetchOne(database, sql: "SELECT 1 FROM mail_queued_changes WHERE operation_id = ?",
                                   arguments: [operationID]) == nil
            else { return false }
            let before = try Self.queuedMembershipRows(database, messageID: messageID)
            let wasFlagged = before.contains { Self.isFlagged($0.flags) }
            guard try Self.recordConfirmedChange(
                database, operationID: operationID, kind: kind, messageID: messageID, folder: folder, route: .node,
                before: before.map(\.key), now: now
            ) else { return false }
            let after = Set(try Self.mailboxKeys(database, messageID: messageID))
            let removed = before.filter { $0.key.uidValidity > 0 && !after.contains($0.key) }
            try database.execute(
                sql: """
                    INSERT INTO mail_queued_changes (operation_id, message_id, kind, removed_keys, was_flagged, shown_at)
                    VALUES (?, ?, ?, ?, ?, ?)
                    """,
                arguments: [operationID, messageID.rawValue, kind.rawValue, Self.encodeQueuedRows(removed), wasFlagged,
                            now.timeIntervalSince1970]
            )
            return true
        }
        if shown { MailStoreChangeSignal.post(scope: .mailbox) }
        return shown
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// The operation took effect (confirmed): its hold now lives on as a confirmed change.
    /// Test seeding only (DEBUG): production writes go through `CoreNodeMirrorStore` (P4-f3).
    func settleQueuedMailChange(operationID: String) throws {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        try databasePool.write { database in
            guard try database.tableExists(Self.queuedChangesTable) else { return }
            try database.execute(sql: "DELETE FROM mail_queued_changes WHERE operation_id = ?", arguments: [operationID])
        }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// The operation ended without taking effect (refused, failed, unconfirmed): the copies
    /// it took out come back and the star goes back to what it was, unless a newer change of
    /// the same sort (a placement, or a star) to the message is still on its way or took
    /// effect, which is kept. The mirror reads the message again at once either way, so the
    /// Node's state leads. Returns whether anything was put back.
    /// Test seeding only (DEBUG): production writes go through `CoreNodeMirrorStore` (P4-f3).
    @discardableResult
    func withdrawQueuedMailChange(operationID: String, now: Date = Date()) throws -> Bool {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        let withdrawn = try databasePool.write { database -> Bool in
            guard let queued = try Self.takeQueuedChange(database, operationID: operationID) else { return false }
            let restored = try Self.putBack(database, queued, keepingNewer: true)
            try database.execute(
                sql: """
                    UPDATE node_mirror_message_links SET audit_retry_at = MIN(COALESCE(audit_retry_at, ?), ?)
                    WHERE message_id = ?
                    """,
                arguments: [now.timeIntervalSince1970, now.timeIntervalSince1970, queued.messageID.rawValue]
            )
            return restored
        }
        if withdrawn { MailStoreChangeSignal.post(scope: .mailbox) }
        return withdrawn
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// A shown operation about to go straight to the provider (an account in fallback): the
    /// provider copies it took out are put back, so the direct route acts on them rather than
    /// on the local placeholder. The direct result then shows as any confirmed direct change.
    /// A deferral shows it again (`showQueuedMailChange`). Returns whether it put anything back.
    /// Test seeding only (DEBUG): production writes go through `CoreNodeMirrorStore` (P4-f3).
    @discardableResult
    func restoreQueuedMailChangeForDirect(operationID: String) throws -> Bool {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        return try databasePool.write { database -> Bool in
            guard let queued = try Self.takeQueuedChange(database, operationID: operationID),
                  Self.placementKinds.contains(queued.kind)
            else { return false }
            return try Self.putBack(database, queued, keepingNewer: false)
        }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// Operations shown early whose journal row has ended since (a pass that marked rows
    /// unconfirmed, a restart): confirmed ones settle, the rest are withdrawn; a row whose
    /// journal entry is gone settles. Returns how many were withdrawn.
    /// Test seeding only (DEBUG): production writes go through `CoreNodeMirrorStore` (P4-f3).
    @discardableResult
    func reconcileQueuedMailChanges(now: Date = Date()) throws -> Int {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        let rows = try databasePool.read { database -> [(String, String?)] in
            guard try database.tableExists(Self.queuedChangesTable), try database.tableExists("mail_intent_journal") else { return [] }
            return try Row.fetchAll(
                database,
                sql: """
                    SELECT q.operation_id, j.state FROM mail_queued_changes q
                    LEFT JOIN mail_intent_journal j ON j.operation_id = q.operation_id
                    WHERE j.state IS NULL OR j.state IN ('confirmed', 'failed', 'unconfirmed', 'unconfirmed_after_removal')
                    """
            ).map { ($0["operation_id"], $0["state"]) }
        }
        var withdrawn = 0
        for (operationID, state) in rows {
            if state == nil || state == MailIntentState.confirmed.rawValue {
                try settleQueuedMailChange(operationID: operationID)
            } else if try withdrawQueuedMailChange(operationID: operationID, now: now) {
                withdrawn += 1
            }
        }
        return withdrawn
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    #if DEBUG
    /// Whether operation `operationID` is shown early and not settled yet.
    func isQueuedMailChangeShown(operationID: String) throws -> Bool {
        try databasePool.read { database in
            guard try database.tableExists(Self.queuedChangesTable) else { return false }
            return try Row.fetchOne(database, sql: "SELECT 1 FROM mail_queued_changes WHERE operation_id = ?",
                                    arguments: [operationID]) != nil
        }
    }
    #endif
}

extension SQLiteMailStore {
    static let queuedChangesTable = "mail_queued_changes"
    static let placementKinds: Set<MailIntentKind> = [.archive, .delete, .move]
    static let queuedChangeKinds: Set<MailIntentKind> = [.archive, .delete, .move, .flag, .unflag]


    /// One provider copy and its flags.
    struct QueuedMembership: Equatable {
        let key: StableMessageKey
        let flags: String
    }

    struct QueuedChange {
        let operationID: String
        let messageID: MessageID
        let kind: MailIntentKind
        let removed: [QueuedMembership]
        let wasFlagged: Bool
    }

    #if DEBUG
    static func queuedMembershipRows(_ database: Database, messageID: MessageID) throws -> [QueuedMembership] {
        try Row.fetchAll(
            database,
            sql: """
                SELECT account_id, mailbox_path, uid_validity, uid, flags FROM mailbox_messages
                WHERE message_id = ? ORDER BY mailbox_path, uid_validity, uid
                """,
            arguments: [messageID.rawValue]
        ).map {
            QueuedMembership(
                key: StableMessageKey(accountID: AccountID($0["account_id"] as String), mailboxPath: $0["mailbox_path"],
                                      uidValidity: $0["uid_validity"], uid: $0["uid"]),
                flags: $0["flags"] as String? ?? ""
            )
        }
    }
    #endif

    static func isFlagged(_ flags: String) -> Bool { flags.lowercased().contains("flagged") }

    #if DEBUG
    /// Reads and deletes the operation's row.
    private static func takeQueuedChange(_ database: Database, operationID: String) throws -> QueuedChange? {
        guard try database.tableExists(queuedChangesTable),
              let row = try Row.fetchOne(database, sql: "SELECT * FROM mail_queued_changes WHERE operation_id = ?",
                                         arguments: [operationID]),
              let kind = MailIntentKind(rawValue: row["kind"] as String)
        else { return nil }
        try database.execute(sql: "DELETE FROM mail_queued_changes WHERE operation_id = ?", arguments: [operationID])
        let messageID = MessageID(row["message_id"] as String)
        let account: String? = try String.fetchOne(database, sql: "SELECT account_id FROM messages WHERE id = ?",
                                                   arguments: [messageID.rawValue])
        let accountID = AccountID(account ?? "")
        let removedKeys: String = row["removed_keys"]
        let wasFlagged: Bool = row["was_flagged"]
        return QueuedChange(
            operationID: operationID, messageID: messageID, kind: kind,
            removed: decodeQueuedRows(removedKeys, accountID: accountID), wasFlagged: wasFlagged
        )
    }
    #endif

    #if DEBUG
    /// Puts the operation's placement or star back. `keepingNewer`: a newer change of the
    /// same sort still on its way, or that took effect, keeps its own state.
    private static func putBack(_ database: Database, _ queued: QueuedChange, keepingNewer: Bool) throws -> Bool {
        let isPlacement = placementKinds.contains(queued.kind)
        if keepingNewer, try hasNewerChange(database, queued, placement: isPlacement) {
            // The newer change stands. If it is still on its way and ends without effect too,
            // what this one took out comes back with it.
            try handOver(database, queued, placement: isPlacement)
            return false
        }
        guard var change = try confirmedChange(database, messageID: queued.messageID) else {
            // Nothing held any more: the Node already shows a later state, which the audit read brings.
            return false
        }
        var restored = false
        if isPlacement {
            let present = Set(try mailboxKeys(database, messageID: queued.messageID))
            let missing = queued.removed.filter { !present.contains($0.key) }
            if !missing.isEmpty {
                // The local placeholders the change made (UIDVALIDITY 0) go; the real copies return.
                try database.execute(sql: "DELETE FROM mailbox_messages WHERE message_id = ? AND uid_validity = 0",
                                     arguments: [queued.messageID.rawValue])
                for membership in missing {
                    try database.execute(
                        sql: """
                            INSERT OR IGNORE INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id, flags)
                            VALUES (?, ?, ?, ?, ?, ?)
                            """,
                        arguments: [membership.key.accountID.rawValue, membership.key.mailboxPath, membership.key.uidValidity,
                                    membership.key.uid, queued.messageID.rawValue, membership.flags]
                    )
                }
                // The message's own folder follows its copies, INBOX first, as the mirror sets it.
                let path = inboxFirstMemberships(try mailboxKeys(database, messageID: queued.messageID)
                    .map { MirroredMembership(key: $0, flags: []) }).first?.key.mailboxPath
                try database.execute(sql: "UPDATE messages SET is_deleted = 0, mailbox_path = COALESCE(?, mailbox_path) WHERE id = ?",
                                     arguments: [path, queued.messageID.rawValue])
                restored = true
            }
            let returned = Set(queued.removed.map(\.key))
            let held = (change.removedKeys ?? []).filter { !returned.contains($0) }
            change.removedKeys = held.isEmpty ? nil : held
            if held.isEmpty {
                change.destination = nil
                change.destinationKeys = []
                change.expiresAt = nil
            }
        } else if change.flagged == (queued.kind == .flag) {
            try setFlagged(database, messageID: queued.messageID, flagged: queued.wasFlagged)
            change.flagged = nil
            restored = true
        }
        try saveConfirmedChange(database, change)
        try SQLiteMailSearchProjectionWriter.refresh(messageID: queued.messageID, database: database)
        return restored
    }
    /// A change of the same sort to the message journaled after this one, not ended without effect.
    /// DEBUG only, like its one caller (`putBack`).
    private static func hasNewerChange(_ database: Database, _ queued: QueuedChange, placement: Bool) throws -> Bool {
        guard try database.tableExists("mail_intent_journal"),
              let createdAt = try Double.fetchOne(
                  database, sql: "SELECT created_at FROM mail_intent_journal WHERE operation_id = ?",
                  arguments: [queued.operationID]
              )
        else { return false }
        let kinds = placement ? ["archive", "delete", "move"] : ["flag", "unflag"]
        return try Bool.fetchOne(
            database,
            sql: """
                SELECT EXISTS(
                    SELECT 1 FROM mail_intent_journal
                    WHERE message_id = ? AND operation_id != ? AND created_at > ?
                      AND kind IN (\(kinds.map { "'\($0)'" }.joined(separator: ",")))
                      AND state NOT IN ('failed', 'unconfirmed', 'unconfirmed_after_removal')
                )
                """,
            arguments: [queued.messageID.rawValue, queued.operationID, createdAt]
        ) ?? false
    }
    /// Gives the copies `queued` took out, and the star the message had before it, to the
    /// newest change of the same sort still shown early, so that one puts them back if it
    /// ends without effect as well.
    private static func handOver(_ database: Database, _ queued: QueuedChange, placement: Bool) throws {
        guard let createdAt = try Double.fetchOne(
            database, sql: "SELECT created_at FROM mail_intent_journal WHERE operation_id = ?", arguments: [queued.operationID]
        ) else { return }
        let kinds = (placement ? ["archive", "delete", "move"] : ["flag", "unflag"]).map { "'\($0)'" }.joined(separator: ",")
        guard let newer = try Row.fetchOne(
            database,
            sql: """
                SELECT q.operation_id, q.removed_keys FROM mail_queued_changes q
                JOIN mail_intent_journal j ON j.operation_id = q.operation_id
                WHERE q.message_id = ? AND q.kind IN (\(kinds)) AND j.created_at > ?
                ORDER BY j.created_at DESC LIMIT 1
                """,
            arguments: [queued.messageID.rawValue, createdAt]
        ) else { return }
        let operationID: String = newer["operation_id"]
        if placement {
            let text: String = newer["removed_keys"]
            var merged = decodeQueuedRows(text, accountID: queued.removed.first?.key.accountID ?? AccountID(""))
            for membership in queued.removed where !merged.contains(where: { $0.key == membership.key }) {
                merged.append(membership)
            }
            try database.execute(sql: "UPDATE mail_queued_changes SET removed_keys = ? WHERE operation_id = ?",
                                 arguments: [encodeQueuedRows(merged), operationID])
        } else {
            try database.execute(sql: "UPDATE mail_queued_changes SET was_flagged = ? WHERE operation_id = ?",
                                 arguments: [queued.wasFlagged, operationID])
        }
    }
    #endif

    /// `[[path, uidValidity, uid, flags], …]`.
    private static func encodeQueuedRows(_ rows: [QueuedMembership]) -> String {
        let json: [[Any]] = rows.map { [$0.key.mailboxPath, $0.key.uidValidity, $0.key.uid, $0.flags] }
        let data = (try? JSONSerialization.data(withJSONObject: json)) ?? Data("[]".utf8)
        return String(decoding: data, as: UTF8.self)
    }

    private static func decodeQueuedRows(_ text: String, accountID: AccountID) -> [QueuedMembership] {
        guard let rows = (try? JSONSerialization.jsonObject(with: Data(text.utf8))) as? [[Any]] else { return [] }
        return rows.compactMap { row in
            guard row.count == 4, let path = row[0] as? String, let validity = row[1] as? Int, let uid = row[2] as? Int,
                  let flags = row[3] as? String else { return nil }
            return QueuedMembership(key: StableMessageKey(accountID: accountID, mailboxPath: path, uidValidity: validity, uid: uid),
                                    flags: flags)
        }
    }
}
#endif
