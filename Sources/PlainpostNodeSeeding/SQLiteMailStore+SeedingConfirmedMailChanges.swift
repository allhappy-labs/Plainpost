// DEBUG test seeding (P6-f): the Swift Node-mode store writers production deleted, kept for tests that seed
// Node-backed accounts and mirrored rows. Not a twin of the core: seeding only.
#if DEBUG
import Foundation
import GRDB
import PlainpostDB
import PlainpostCore

/// A Sync Node account's message change that its provider or its Node confirmed is the
/// device's state from that moment: it is written locally at confirmation, whatever the
/// route, and the mirror never undoes it with a Node copy that has not caught up yet.
///
/// The rule for "newer". The Node offers no per-message modification sequence, but IMAP
/// does the ordering for a placement change: a UID is never reused in a mailbox under one
/// UIDVALIDITY, so a provider coordinate the change removed (the INBOX copy a delete moved
/// to Trash) can only come back in a read from before the change. While a Node read of the
/// message still lists one of those coordinates, it is older than the change for that
/// folder: those coordinates are left out, the rest of the read applies, and with nothing
/// left the local placement stays. A read that lists none of them reflects the change or
/// something newer (moved back to INBOX on another device is a new INBOX UID, which shows):
/// the change is forgotten and the Node leads again. A flag holds until a Node read shows
/// it; from then on the Node's flag leads. A tombstone or a sweep that removes the message
/// on the Node forgets the change too. Read state is held the same way by
/// `message_seen_intents`.
///
/// A placement the Node was only asked to make (a rule run's Junk move, the core's `ShowNodeMailRuleRun`)
/// may never happen: the Node skips mail a rule already acted on. That hold ends at its
/// `expiresAt` whatever the Node shows, and the mirror looks at the message again then, so
/// the Node's placement leads again.
public extension SQLiteMailStore {
    /// The message's copies (provider coordinates, and local placeholders with UIDVALIDITY 0).
    func mailboxKeys(of messageID: MessageID) throws -> [StableMessageKey] {
        try databasePool.read { database in try Self.mailboxKeys(database, messageID: messageID) }
    }

    /// Records a message change its route confirmed, and shows it now.
    ///
    /// - `before`: the message's copies before the change left. A `direct` route already
    ///   wrote the provider's result locally, so the coordinates it removed are `before`
    ///   minus what is there now. A `node` route wrote nothing: the copies leave here, to
    ///   the destination folder under a local placeholder the mirror later replaces with the
    ///   Node's coordinate (or, with no known destination, they go).
    /// - Read state is not recorded here: the caller wrote its seen intent before dispatch.
    /// Test seeding only (DEBUG): production writes go through `CoreNodeMirrorStore` (P4-f3).
    func recordConfirmedMailChange(
        operationID: String, kind: MailIntentKind, messageID: MessageID, folder: String?,
        route: MailIntentRoute, before: [StableMessageKey], now: Date = Date()
    ) throws {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        guard [.archive, .delete, .move, .flag, .unflag].contains(kind),
              try nodeModeSchemaStatus(migration: Self.nodeModeConfirmedChangesMigration) == .available
        else { return }
        let changed = try databasePool.write { database in
            try Self.recordConfirmedChange(
                database, operationID: operationID, kind: kind, messageID: messageID, folder: folder,
                route: route, before: before, now: now
            )
        }
        if changed { MailStoreChangeSignal.post(scope: .mailbox) }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }
}

extension SQLiteMailStore {
    #if DEBUG
    /// The mirror cleared the link's audit retry after a Node read; a hold that read left
    /// in place (it still ends at `expiresAt`) keeps its look at that time.
    static func keepConfirmedChangeExpiryAudit(
        _ database: Database, accountID: AccountID, nodeMessageID: String, messageID: MessageID
    ) throws {
        guard try database.tableExists("mail_confirmed_changes"), try holdsExpire(database),
              let expiresAt = try Double?.fetchOne(
                  database,
                  sql: "SELECT expires_at FROM mail_confirmed_changes WHERE message_id = ? AND removed_keys IS NOT NULL",
                  arguments: [messageID.rawValue]
              ) ?? nil
        else { return }
        try database.execute(
            sql: """
                UPDATE node_mirror_message_links SET audit_retry_at = MIN(COALESCE(audit_retry_at, ?), ?)
                WHERE account_id = ? AND node_message_id = ?
                """,
            arguments: [expiresAt, expiresAt, accountID.rawValue, nodeMessageID]
        )
    }
    #endif

    #if DEBUG
    /// `recordConfirmedMailChange` inside the caller's write. `expiresAt` bounds the placement
    /// hold (nil: until a Node read shows it); a flag change leaves an earlier bound as it is.
    /// Returns whether the message exists.
    static func recordConfirmedChange(
        _ database: Database, operationID: String, kind: MailIntentKind, messageID: MessageID, folder: String?,
        route: MailIntentRoute, before: [StableMessageKey], now: Date, expiresAt: Date? = nil
    ) throws -> Bool {
        guard let account = try String.fetchOne(
            database, sql: "SELECT account_id FROM messages WHERE id = ?", arguments: [messageID.rawValue]
        ) else { return false }
        let accountID = AccountID(account)
        var change = try confirmedChange(database, messageID: messageID)
            ?? ConfirmedMailChange(messageID: messageID, accountID: accountID)
        change.operationID = operationID
        switch kind {
        case .flag, .unflag:
            try setFlagged(database, messageID: messageID, flagged: kind == .flag)
            change.flagged = kind == .flag
        default:
            let current = try mailboxKeys(database, messageID: messageID)
            let removed: [StableMessageKey]
            let destination: String?
            if route == .direct {
                removed = before.filter { !current.contains($0) }
                let landed = current.first { !before.contains($0) }?.mailboxPath
                destination = try landed ?? confirmedDestination(database, accountID: accountID, kind: kind, folder: folder)
            } else {
                destination = try confirmedDestination(database, accountID: accountID, kind: kind, folder: folder)
                removed = copiesLeaving(current, kind: kind, destination: destination)
                try moveLocally(database, removed, messageID: messageID, to: destination)
            }
            // An earlier held coordinate stays held unless this change put the message back there.
            let held = (change.removedKeys ?? []) + removed.filter { $0.uidValidity > 0 }
            let kept = held.filter { $0.mailboxPath != destination }
            change.removedKeys = kept.isEmpty ? nil : Array(Set(kept))
            change.destination = kept.isEmpty ? nil : destination
            change.destinationKeys = before.filter { $0.mailboxPath == destination && $0.uidValidity > 0 }
            change.expiresAt = kept.isEmpty ? nil : expiresAt
        }
        change.confirmedAt = now
        try saveConfirmedChange(database, change)
        try SQLiteMailSearchProjectionWriter.refresh(messageID: messageID, database: database)
        return true
    }
    #endif
}

/// One message's confirmed change the Node may not show yet.
struct ConfirmedMailChange: Equatable {
    let messageID: MessageID
    let accountID: AccountID
    var operationID = ""
    /// The folder a placement change put the message in; nil when it is not known.
    var destination: String?
    /// Provider coordinates the placement change removed; nil when no placement is held.
    var removedKeys: [StableMessageKey]?
    /// The provider coordinates already in `destination` before the change.
    var destinationKeys: [StableMessageKey] = []
    /// The flag the user set; nil when no flag is held.
    var flagged: Bool?
    var confirmedAt = Date()
    /// When the placement stops being held whatever the Node shows; nil holds it until a
    /// Node read shows it.
    var expiresAt: Date?

    var isEmpty: Bool { removedKeys == nil && flagged == nil }
}

extension SQLiteMailStore {
    #if DEBUG
    /// The mirror's side of the rule above, inside the mirror's write: the memberships of a
    /// Node read of `messageID` that may be written. A read older than the held change
    /// loses the coordinates the change removed (possibly all of them: the local placement
    /// then stays as it is) and shows the held flag; a read that reflects the change, or
    /// is newer, forgets it. A placement past its `expiresAt` is forgotten whatever the read.
    static func holdingConfirmedChanges(
        _ database: Database, messageID: MessageID, memberships: [MirroredMembership], now: Date = Date()
    ) throws -> [MirroredMembership] {
        guard try database.tableExists("mail_confirmed_changes"),
              var change = try confirmedChange(database, messageID: messageID)
        else { return memberships }
        var kept = memberships
        if let removed = change.removedKeys.map(Set.init) {
            // A new copy in the destination doesn't make the read current: a generic IMAP Node
            // finds a Trash copy on its next page but the INBOX expunge only on a reconcile,
            // minutes later. Only a read without the removed coordinates ends the hold.
            let stale = Set(memberships.map(\.key)).intersection(removed)
            let expired = change.expiresAt.map { $0 <= now } ?? false
            if stale.isEmpty || expired {
                change.removedKeys = nil
                change.destination = nil
                change.destinationKeys = []
                change.expiresAt = nil
            } else {
                kept = memberships.filter { !stale.contains($0.key) }
            }
        }
        if let flagged = change.flagged, let preferred = inboxFirstMemberships(kept).first {
            if preferred.flags.contains("flagged") == flagged {
                change.flagged = nil
            } else {
                kept = kept.map { membership in
                    let others = membership.flags.filter { $0 != "flagged" }
                    return MirroredMembership(key: membership.key, flags: flagged ? others + ["flagged"] : others)
                }
            }
        }
        try saveConfirmedChange(database, change)
        return kept
    }
    #endif

    #if DEBUG
    /// The Node removed the message: whatever was held for it is settled.
    static func forgetConfirmedChange(_ database: Database, messageID: MessageID) throws {
        guard try database.tableExists("mail_confirmed_changes") else { return }
        try database.execute(sql: "DELETE FROM mail_confirmed_changes WHERE message_id = ?",
                             arguments: [messageID.rawValue])
    }
    #endif

    static func inboxFirstMemberships(_ memberships: [MirroredMembership]) -> [MirroredMembership] {
        memberships.sorted { left, right in
            let leftInbox = left.key.mailboxPath.caseInsensitiveCompare("INBOX") == .orderedSame
            let rightInbox = right.key.mailboxPath.caseInsensitiveCompare("INBOX") == .orderedSame
            if leftInbox != rightInbox { return leftInbox }
            if left.key.mailboxPath != right.key.mailboxPath {
                return Array(left.key.mailboxPath.utf8).lexicographicallyPrecedes(Array(right.key.mailboxPath.utf8))
            }
            if left.key.uidValidity != right.key.uidValidity { return left.key.uidValidity < right.key.uidValidity }
            return left.key.uid < right.key.uid
        }
    }

    static func mailboxKeys(_ database: Database, messageID: MessageID) throws -> [StableMessageKey] {
        try Row.fetchAll(
            database,
            sql: """
                SELECT account_id, mailbox_path, uid_validity, uid FROM mailbox_messages
                WHERE message_id = ? ORDER BY mailbox_path, uid_validity, uid
                """,
            arguments: [messageID.rawValue]
        ).map {
            StableMessageKey(accountID: AccountID($0["account_id"] as String), mailboxPath: $0["mailbox_path"],
                             uidValidity: $0["uid_validity"], uid: $0["uid"])
        }
    }

    #if DEBUG
    /// Where the change puts the message: a move's folder; an archive's requested folder,
    /// else the account's Archive (or Gmail's All Mail); a delete's Trash. Nil when the
    /// account has no such folder.
    private static func confirmedDestination(
        _ database: Database, accountID: AccountID, kind: MailIntentKind, folder: String?
    ) throws -> String? {
        if let folder, !folder.isEmpty, kind != .delete { return folder }
        let uses = kind == .delete ? ["\\Trash"] : kind == .archive ? ["\\Archive", "\\All"] : []
        for use in uses {
            if let path = try String.fetchOne(
                database,
                sql: "SELECT path FROM mailboxes WHERE account_id = ? AND special_use = ? COLLATE NOCASE ORDER BY path LIMIT 1",
                arguments: [accountID.rawValue, use]
            ) { return path }
        }
        return nil
    }
    #endif

    #if DEBUG
    /// The account's one Junk folder here (`JunkMailbox`), nil when it has none or two.
    private static func junkFolder(_ database: Database, accountID: AccountID) throws -> String? {
        let mailboxes = try Row.fetchAll(
            database, sql: "SELECT id, name, path, special_use, is_selectable FROM mailboxes WHERE account_id = ?",
            arguments: [accountID.rawValue]
        ).map {
            Mailbox(id: MailboxID($0["id"] as String), accountID: accountID, name: $0["name"], path: $0["path"],
                    specialUse: $0["special_use"], isSelectable: $0["is_selectable"] ?? true)
        }
        return JunkMailbox.path(in: mailboxes)
    }
    #endif

    /// The copies a Node change takes out of where they are: an archive leaves the Inbox; a
    /// delete or a move takes every copy outside its destination.
    private static func copiesLeaving(
        _ current: [StableMessageKey], kind: MailIntentKind, destination: String?
    ) -> [StableMessageKey] {
        if kind == .archive {
            return current.filter {
                $0.mailboxPath.caseInsensitiveCompare("INBOX") == .orderedSame && $0.mailboxPath != destination
            }
        }
        return current.filter { $0.mailboxPath != destination }
    }

    #if DEBUG
    private static func moveLocally(
        _ database: Database, _ keys: [StableMessageKey], messageID: MessageID, to destination: String?
    ) throws {
        for key in keys {
            if let destination {
                try moveConfirmedMembership(
                    MailboxMessageMembership(accountID: key.accountID, mailboxPath: key.mailboxPath,
                                             uidValidity: key.uidValidity, uid: key.uid, messageID: messageID),
                    to: destination, providerKey: nil, database: database
                )
            } else {
                try database.execute(
                    sql: """
                        DELETE FROM mailbox_messages
                        WHERE message_id = ? AND account_id = ? AND mailbox_path = ? AND uid_validity = ? AND uid = ?
                        """,
                    arguments: [messageID.rawValue, key.accountID.rawValue, key.mailboxPath, key.uidValidity, key.uid]
                )
            }
        }
        try database.execute(
            sql: """
                UPDATE messages SET is_deleted = 1 WHERE id = ?
                AND NOT EXISTS (SELECT 1 FROM mailbox_messages WHERE message_id = ?)
                """,
            arguments: [messageID.rawValue, messageID.rawValue]
        )
    }
    #endif

    #if DEBUG
    static func setFlagged(_ database: Database, messageID: MessageID, flagged: Bool) throws {
        let rows = try Row.fetchAll(
            database,
            sql: "SELECT account_id, mailbox_path, uid_validity, uid, flags FROM mailbox_messages WHERE message_id = ?",
            arguments: [messageID.rawValue]
        )
        for row in rows {
            var flags = Set((row["flags"] as String? ?? "").split(separator: " ").map { $0.lowercased() })
            if flagged { flags.insert("\\flagged") } else { flags = flags.filter { !$0.hasSuffix("flagged") } }
            try database.execute(
                sql: """
                    UPDATE mailbox_messages SET flags = ?
                    WHERE account_id = ? AND mailbox_path = ? AND uid_validity = ? AND uid = ?
                    """,
                arguments: [flags.sorted().joined(separator: " "), row["account_id"] as String, row["mailbox_path"] as String,
                            row["uid_validity"] as Int, row["uid"] as Int]
            )
        }
    }
    #endif

    #if DEBUG
    static func confirmedChange(_ database: Database, messageID: MessageID) throws -> ConfirmedMailChange? {
        guard let row = try Row.fetchOne(
            database, sql: "SELECT * FROM mail_confirmed_changes WHERE message_id = ?", arguments: [messageID.rawValue]
        ) else { return nil }
        let accountID = AccountID(row["account_id"] as String)
        return ConfirmedMailChange(
            messageID: messageID, accountID: accountID, operationID: row["operation_id"],
            destination: row["destination"],
            removedKeys: (row["removed_keys"] as String?).map { decodeKeys($0, accountID: accountID) },
            destinationKeys: decodeKeys(row["destination_keys"] as String? ?? "[]", accountID: accountID),
            flagged: row["flagged"], confirmedAt: Date(timeIntervalSince1970: row["confirmed_at"]),
            expiresAt: (row["expires_at"] as Double?).map(Date.init(timeIntervalSince1970:))
        )
    }
    #endif

    #if DEBUG
    /// Whether the table has `expires_at` (`nodeModeConfirmedChangeExpiryMigration`). Without
    /// it, every hold lasts until a Node read shows it, as before.
    private static func holdsExpire(_ database: Database) throws -> Bool {
        try database.columns(in: "mail_confirmed_changes").contains { $0.name == "expires_at" }
    }
    #endif

    #if DEBUG
    static func saveConfirmedChange(_ database: Database, _ change: ConfirmedMailChange) throws {
        guard !change.isEmpty else {
            try database.execute(sql: "DELETE FROM mail_confirmed_changes WHERE message_id = ?",
                                 arguments: [change.messageID.rawValue])
            return
        }
        try database.execute(
            sql: """
                INSERT INTO mail_confirmed_changes (
                    message_id, account_id, operation_id, destination, removed_keys, destination_keys, flagged, confirmed_at
                ) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
                ON CONFLICT(message_id) DO UPDATE SET
                    account_id = excluded.account_id, operation_id = excluded.operation_id,
                    destination = excluded.destination, removed_keys = excluded.removed_keys,
                    destination_keys = excluded.destination_keys, flagged = excluded.flagged,
                    confirmed_at = excluded.confirmed_at
                """,
            arguments: [change.messageID.rawValue, change.accountID.rawValue, change.operationID, change.destination,
                        change.removedKeys.map(encodeKeys), encodeKeys(change.destinationKeys), change.flagged,
                        change.confirmedAt.timeIntervalSince1970]
        )
        if try holdsExpire(database) {
            try database.execute(
                sql: "UPDATE mail_confirmed_changes SET expires_at = ? WHERE message_id = ?",
                arguments: [change.expiresAt?.timeIntervalSince1970, change.messageID.rawValue]
            )
        }
    }
    #endif

    /// `[[path, uidValidity, uid], …]`, sorted.
    private static func encodeKeys(_ keys: [StableMessageKey]) -> String {
        let rows: [[Any]] = keys
            .sorted { ($0.mailboxPath, $0.uidValidity, $0.uid) < ($1.mailboxPath, $1.uidValidity, $1.uid) }
            .map { [$0.mailboxPath, $0.uidValidity, $0.uid] }
        let data = (try? JSONSerialization.data(withJSONObject: rows)) ?? Data("[]".utf8)
        return String(decoding: data, as: UTF8.self)
    }

    private static func decodeKeys(_ text: String, accountID: AccountID) -> [StableMessageKey] {
        guard let rows = (try? JSONSerialization.jsonObject(with: Data(text.utf8))) as? [[Any]] else { return [] }
        return rows.compactMap { row in
            guard row.count == 3, let path = row[0] as? String, let validity = row[1] as? Int, let uid = row[2] as? Int else {
                return nil
            }
            return StableMessageKey(accountID: accountID, mailboxPath: path, uidValidity: validity, uid: uid)
        }
    }
}
#endif
