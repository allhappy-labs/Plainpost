import Foundation
import GRDB
import PlainpostCore
import PlainpostProtocolTypes
import SQLite3

#if DEBUG
// The DEBUG seeding writers' reads of the core's tables inside their own app-DB transactions (P5-r1, P5-r4): the rows
// they just wrote aren't committed yet, so they can't ask the core. Production reads these through the store's
// core (`SQLiteMailStore+MessageReads`); `CoreReadBoundarySourceTests` lists each as allow-debug.
extension SQLiteMailStore {
    package func desiredSeenState(messageID: MessageID, database: Database) throws -> Bool? {
        try Bool.fetchOne(
            database,
            sql: "SELECT desired_seen FROM message_seen_intents WHERE message_id = ?",
            arguments: [messageID.rawValue]
        )
    }

    func inboxMembership(
        messageID: MessageID, accountID: AccountID, database: Database
    ) throws -> Row {
        guard let membership = try Row.fetchOne(
            database,
            sql: """
                SELECT mm.mailbox_path, mm.uid_validity, mm.uid
                FROM mailbox_messages mm
                LEFT JOIN mailboxes mb
                  ON mb.account_id = mm.account_id AND mb.path = mm.mailbox_path
                WHERE mm.message_id = ? AND mm.account_id = ?
                  AND (
                    mm.mailbox_path = 'INBOX' COLLATE NOCASE
                    OR mb.special_use = ? COLLATE NOCASE
                  )
                ORDER BY CASE WHEN mb.special_use = ? COLLATE NOCASE THEN 0 ELSE 1 END,
                    mm.mailbox_path, mm.uid
                LIMIT 1
                """,
            arguments: [messageID.rawValue, accountID.rawValue, "\\Inbox", "\\Inbox"]
        ) else {
            throw PlainpostError.notFound("Inbox mailbox membership was not found.")
        }
        return membership
    }
    /// Whether `mailboxPath` is the Inbox of `accountID`: `INBOX`, or a folder flagged `\Inbox`.
    static func isInboxPath(accountID: AccountID, path: String, database: Database) throws -> Bool {
        try Bool.fetchOne(
            database,
            sql: """
                SELECT ? = 'INBOX' COLLATE NOCASE OR EXISTS(
                    SELECT 1 FROM mailboxes
                    WHERE account_id = ? AND path = ? COLLATE NOCASE AND special_use = '\\Inbox' COLLATE NOCASE
                )
                """,
            arguments: [path, accountID.rawValue, path]
        ) ?? false
    }

    static func accountMailboxes(accountID: AccountID, database: Database) throws -> [Mailbox] {
        try Row.fetchAll(
            database,
            sql: "SELECT id, account_id, name, path, special_use, is_selectable FROM mailboxes WHERE account_id = ? ORDER BY path",
            arguments: [accountID.rawValue]
        ).map { row in
            Mailbox(
                id: MailboxID(row["id"]), accountID: AccountID(row["account_id"]),
                name: row["name"], path: row["path"], specialUse: row["special_use"],
                isSelectable: row["is_selectable"] ?? true
            )
        }
    }

    static func allocateLocalMailboxUID(
        accountID: String,
        mailboxPath: String,
        database: Database
    ) throws -> Int {
        let minimumUID = try Int.fetchOne(
            database,
            sql: """
                SELECT MIN(uid) FROM mailbox_messages
                WHERE account_id = ? AND mailbox_path = ? COLLATE NOCASE
                  AND uid_validity = 0 AND uid < 0
                """,
            arguments: [accountID, mailboxPath]
        ) ?? 0
        return minimumUID - 1
    }
}

/// Test seeding only (DEBUG): the owner facts of a DEBUG Swift writer's own transaction (P5-r4).
///
/// The DEBUG seeding writers write the moved tables over the writable seeding attach and, in the same app-DB
/// transaction, resolve what they wrote (an audit entry's owner, a send request they just changed). A reader core
/// sees only what was committed, so while the transaction has written the core schema (`SQLITE_TXN_WRITE` on
/// `core`), the facts `MessageOwners` (messages, threads, labels), `Drafts` and `SendRequests` by id are answered on
/// that connection instead, with the core's semantics; every other request still goes to the reader core. Release
/// builds never write the core in an app-DB transaction (P4-f3), so this never runs there.
struct SeedingTransactionReader: CoreMailStoreReading, @unchecked Sendable {
    let database: Database
    /// Where the moved tables are on this connection: `core` (the seeding attach), or `main` (a test's unsplit store).
    let schema: String
    let core: any CoreMailStoreReading

    static func isWriting(_ database: Database, schema: String) -> Bool {
        sqlite3_txn_state(database.sqliteConnection, schema) == SQLITE_TXN_WRITE
    }

    func callRaw(_ request: Data) throws -> Data {
        let envelope = try JSONDecoder().decode(CoreAPIV1.RequestEnvelope.self, from: request)
        let result: CoreAPIV1.Result
        switch envelope.request {
        case .messageOwners(let r) where (r.conversations ?? []).isEmpty:
            result = .messageOwnersResult(try messageOwners(r))
        case .drafts(let r) where r.ids != nil && r.answers != true:
            result = .draftsResult(.init(drafts: try rows(table: "drafts", ids: r.ids ?? [], withRevision: true)))
        case .sendRequests(let r) where r.ids != nil:
            result = .sendRequestsResult(.init(sendRequests: try rows(table: "send_requests", ids: r.ids ?? [])))
        default:
            return try core.callRaw(request)
        }
        return try JSONEncoder().encode(CoreAPIV1.ResponseEnvelope(ok: true, result: result))
    }

    func submitRaw(_ request: Data) async throws -> CoreAPIV1.ResponseEnvelope {
        try JSONDecoder().decode(CoreAPIV1.ResponseEnvelope.self, from: callRaw(request))
    }

    private func rows(table: String, ids: [String], withRevision: Bool = false) throws -> [CoreAPIV1.DraftRow] {
        try Row.fetchAll(
            database,
            sql: """
                SELECT id, payload_json, owner_account_id, ownership_kind\(withRevision ? ", revision" : "")
                FROM \(schema).\(table)
                WHERE id IN (SELECT value FROM json_each(?)) ORDER BY id
                """,
            arguments: [String(decoding: try JSONEncoder().encode(ids), as: UTF8.self)]
        ).map {
            CoreAPIV1.DraftRow(id: $0["id"], payloadJSON: $0["payload_json"], ownerAccountID: $0["owner_account_id"],
                               ownershipKind: $0["ownership_kind"],
                               revision: withRevision ? $0["revision"] : nil)
        }
    }

    private func messageOwners(_ r: CoreAPIV1.MessageOwners) throws -> CoreAPIV1.MessageOwnersResult {
        var seen: Set<String> = []
        var messages: [CoreAPIV1.MessageOwner] = []
        for id in r.messageIDs ?? [] where seen.insert(id).inserted {
            guard let row = try Row.fetchOne(database, sql: """
                SELECT m.id, m.account_id, m.thread_id, (SELECT t.account_id FROM \(schema).threads t WHERE t.id = m.thread_id) AS thread_account_id,
                       m.mailbox_path, m.subject, m.rfc_message_id, m.sent_at, m.is_deleted
                FROM \(schema).messages m WHERE m.id = ?
                """, arguments: [id]) else { continue }
            let memberships = try Row.fetchAll(database, sql: """
                SELECT account_id, mailbox_path, uid_validity, uid FROM \(schema).mailbox_messages WHERE message_id = ?
                ORDER BY account_id, mailbox_path COLLATE BINARY, uid_validity, uid
                """, arguments: [id]).map {
                CoreAPIV1.MessageMembershipRow(accountID: $0["account_id"], mailboxPath: $0["mailbox_path"],
                                               uidValidity: $0["uid_validity"], uid: $0["uid"])
            }
            messages.append(.init(
                id: row["id"], accountID: row["account_id"], threadID: row["thread_id"],
                threadAccountID: row["thread_account_id"], mailboxPath: row["mailbox_path"], subject: row["subject"],
                rfcMessageID: row["rfc_message_id"], sentAt: row["sent_at"], isDeleted: row["is_deleted"],
                memberships: memberships
            ))
        }
        let threads = try (r.threadIDs ?? []).compactMap { id in
            try String.fetchOne(database, sql: "SELECT account_id FROM \(schema).threads WHERE id = ?", arguments: [id])
                .map { CoreAPIV1.ThreadOwner(id: id, accountID: $0) }
        }
        let labels = try (r.labelIDs ?? []).compactMap { id in
            try Row.fetchOne(database, sql: "SELECT scope_account_id FROM \(schema).mail_labels WHERE id = ?", arguments: [id])
                .map { CoreAPIV1.LabelOwner(id: id, scopeAccountID: $0["scope_account_id"]) }
        }
        return .init(messages: messages, threads: threads, labels: labels, conversations: [])
    }
}

extension SQLiteMailStore {
    /// A message's label account (its first membership's, Inbox first, else its own, else its thread's): only
    /// `messageAccountID` below reads it now (P5-r3/P5-r6); the core's twin is `LabelAssignments`' accounts.
    static func smartInboxMessageAccountExpression(messageAlias: String) -> String {
        """
        COALESCE(
            (
                SELECT NULLIF(trim(mm.account_id), '')
                FROM mailbox_messages mm
                WHERE mm.message_id = \(messageAlias).id
                ORDER BY CASE
                    WHEN mm.mailbox_path = 'INBOX' COLLATE NOCASE THEN 0 ELSE 1
                END, mm.mailbox_path, mm.uid
                LIMIT 1
            ),
            NULLIF(trim(\(messageAlias).account_id), ''),
            (
                SELECT NULLIF(trim(t.account_id), '')
                FROM threads t
                WHERE t.id = \(messageAlias).thread_id
                LIMIT 1
            )
        )
        """
    }

    /// The DEBUG seeding writers' read of a message they just wrote in the same transaction (so it reads the
    /// seeding attach, not the core: the row isn't committed yet). Production reads the label account through
    /// the core (`LabelAssignments`' accounts, P5-r3).
    func messageAccountID(database: Database, messageID: String) throws -> String? {
        let accountExpression = Self.smartInboxMessageAccountExpression(messageAlias: "m")
        guard let row = try Row.fetchOne(
            database,
            sql: """
                SELECT \(accountExpression) AS account_id
                FROM messages m
                WHERE m.id = ?
                """,
            arguments: [messageID]
        ) else {
            throw PlainpostError.notFound("Message not found.")
        }
        return row["account_id"]
    }
}
#endif
