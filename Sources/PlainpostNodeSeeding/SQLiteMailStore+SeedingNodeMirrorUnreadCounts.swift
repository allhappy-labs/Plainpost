// DEBUG test seeding (P6-f): the Swift Node-mode store writers production deleted, kept for tests that seed
// Node-backed accounts and mirrored rows. Not a twin of the core: seeding only.
#if DEBUG
import Foundation
import GRDB
import PlainpostDB
import PlainpostCore

/// The Sync Node's unread count of one folder of a mirrored account, and the inbox's unread
/// conversations when the Node counts them.
public struct NodeMirrorUnreadCount: Equatable, Sendable {
    public let mailboxPath: String
    public let unread: Int
    public let inbox: Bool
    public let conversations: Int?

    public init(mailboxPath: String, unread: Int, inbox: Bool, conversations: Int? = nil) {
        self.mailboxPath = mailboxPath
        self.unread = unread
        self.inbox = inbox
        self.conversations = conversations
    }
}

// A device that mirrors only an account's recent mail from its Sync Node holds
// only some of its unread messages, so its own count of a folder is too low:
// the badge (the Node's inbox count) said 455 while the app said 388. For such
// an account the mirror stores the Node's count of each folder, and
// `folderUnreadCounts` shows it, moved by whatever changed locally since it
// was read (a message read here lowers it at once). An account that mirrors
// its whole history has no stored counts: its own rows are exact.
//
// Every API probes only `node-mode-v6-mirror-unread-counts`. While that table
// is absent, reads find nothing, so folders show local counts, and a save
// throws `schemaUnavailable`. No API posts a change signal; the mirror posts
// one when what the folders show changed.
public extension SQLiteMailStore {
    /// Replaces the account's stored Node counts with `counts`, read for the
    /// account's current binding (`scope`; a changed binding refuses with
    /// `mirrorScopeChanged`). Paths name folders as local counts group them
    /// (`FolderUnread.folderKey`: exact, INBOX in any case is one folder). The inbox's `conversations`, when given,
    /// are kept as the core's mirror keeps them (`node_mirror.unread_conversations.<account>` in `core_store_meta`,
    /// with the device's own count now), so the account's Inbox counts the Node's conversations. Returns whether any
    /// folder's shown count changed.
    /// Test seeding only (DEBUG): production writes go through `CoreNodeMirrorStore` (P4-f3).
    @discardableResult
    func saveNodeMirrorUnreadCounts(_ counts: [NodeMirrorUnreadCount], scope: NodeMirrorScope, readAt: Date = Date()) throws -> Bool {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        guard try nodeMirrorUnreadCountsStatus() == .available else { throw NodeMailModeStoreError.schemaUnavailable }
        guard counts.allSatisfy({ !$0.mailboxPath.isEmpty && $0.mailboxPath.count <= 1024 && $0.unread >= 0 }) else {
            throw NodeMailModeStoreError.invalidMirrorPayload
        }
        var merged: [String: NodeMirrorUnreadCount] = [:]
        for count in counts {
            let key = Self.nodeMirrorUnreadPathKey(count.mailboxPath)
            let earlier = merged[key]
            merged[key] = NodeMirrorUnreadCount(
                mailboxPath: earlier?.mailboxPath ?? count.mailboxPath,
                unread: (earlier?.unread ?? 0) + count.unread,
                inbox: (earlier?.inbox ?? false) || count.inbox,
                conversations: count.conversations.map { $0 + (earlier?.conversations ?? 0) } ?? earlier?.conversations
            )
        }
        let conversations = merged.values.filter(\.inbox).compactMap(\.conversations)
        do {
            let conversationsKey = "node_mirror.unread_conversations.\(scope.accountID.rawValue)"
            try databasePool.write { database in
                try database.execute(sql: "DELETE FROM core_store_meta WHERE key = ?", arguments: [conversationsKey])
            }
            let changed = try databasePool.write { database in
                try Self.requireMirrorScopeForUnreadCounts(database, scope)
                let local = try Self.localFolderUnreadCounts(database, accountID: scope.accountID)
                let before = try Self.nodeMirrorUnreadCountsApplied(database, accountID: scope.accountID, to: local)
                var localByKey: [String: Int] = [:]
                for (path, unread) in local { localByKey[Self.nodeMirrorUnreadPathKey(path), default: 0] += unread }
                try database.execute(sql: "DELETE FROM node_mirror_unread_counts WHERE account_id = ?", arguments: [scope.accountID.rawValue])
                for (key, count) in merged {
                    try database.execute(
                        sql: """
                            INSERT INTO node_mirror_unread_counts (
                                account_id, path_key, mailbox_path, node_id, logical_mailbox_id,
                                is_inbox, server_unread, local_unread, read_at
                            ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
                            """,
                        arguments: [scope.accountID.rawValue, key, count.mailboxPath, scope.nodeID, scope.logicalMailboxID,
                                    count.inbox, count.unread, localByKey[key] ?? 0, readAt.timeIntervalSince1970]
                    )
                }
                return try Self.nodeMirrorUnreadCountsApplied(database, accountID: scope.accountID, to: local) != before
            }
            if !conversations.isEmpty {
                // With the device's own count now (the record above is gone, so the core reads it unmoved).
                let local = try coreReads().unreadConversations(path: "INBOX", accounts: .accounts([scope.accountID]), query: "")
                let record: [String: Any] = [
                    "nodeID": scope.nodeID, "logicalMailboxID": scope.logicalMailboxID,
                    "server": conversations.reduce(0, +), "local": local, "readAt": readAt.timeIntervalSince1970,
                ]
                let json = try JSONSerialization.data(withJSONObject: record, options: [.sortedKeys])
                try databasePool.write { database in
                    try database.execute(
                        sql: "INSERT INTO core_store_meta (key, value) VALUES (?, ?)",
                        arguments: [conversationsKey, String(decoding: json, as: UTF8.self)]
                    )
                }
            }
            return changed
        } catch let error as NodeMailModeStoreError {
            throw error
        } catch {
            throw databaseError(error)
        }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// Drops the account's stored Node counts, so its folders show local
    /// counts again. Returns whether any folder's shown count changed.
    /// Test seeding only (DEBUG): production writes go through `CoreNodeMirrorStore` (P4-f3).
    @discardableResult
    func clearNodeMirrorUnreadCounts(accountID: AccountID) throws -> Bool {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        guard try nodeMirrorUnreadCountsStatus() == .available else { return false }
        do {
            // Every pass clears the counts of each complete-history account: write only when there are some.
            let stored = try databasePool.read { database in
                try Bool.fetchOne(database, sql: "SELECT EXISTS(SELECT 1 FROM node_mirror_unread_counts WHERE account_id = ?)",
                                  arguments: [accountID.rawValue]) ?? false
            }
            guard stored else { return false }
            return try databasePool.write { database in
                let local = try Self.localFolderUnreadCounts(database, accountID: accountID)
                let before = try Self.nodeMirrorUnreadCountsApplied(database, accountID: accountID, to: local)
                try database.execute(sql: "DELETE FROM node_mirror_unread_counts WHERE account_id = ?", arguments: [accountID.rawValue])
                try database.execute(
                    sql: "DELETE FROM core_store_meta WHERE key = ?",
                    arguments: ["node_mirror.unread_conversations.\(accountID.rawValue)"]
                )
                return before != local
            }
        } catch {
            throw databaseError(error)
        }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    #if DEBUG
    #endif
}

extension SQLiteMailStore {
    func nodeMirrorUnreadCountsStatus() throws -> NodeModeSchemaStatus {
        try nodeModeSchemaStatus(migration: Self.nodeModeMirrorUnreadCountsMigration)
    }

    static func nodeMirrorUnreadPathKey(_ path: String) -> String { FolderUnread.folderKey(path) }

    #if DEBUG
    /// `local` with each folder the Node counted shown as the Node's count,
    /// moved by the local change since it was read; a folder the Node did not
    /// count keeps its local count.
    static func nodeMirrorUnreadCountsApplied(_ database: Database, accountID: AccountID, to local: [String: Int]) throws -> [String: Int] {
        let rows = try applicableNodeMirrorUnreadRows(database, accountID: accountID)
        guard !rows.isEmpty else { return local }
        var stored: [String: (server: Int, local: Int)] = [:]
        for row in rows { stored[row["path_key"]] = (row["server_unread"], row["local_unread"]) }
        var shown = local
        for (path, unread) in local {
            guard let count = stored[nodeMirrorUnreadPathKey(path)] else { continue }
            shown[path] = max(0, count.server + unread - count.local)
        }
        return shown
    }
    #endif

    #if DEBUG
    private static func applicableNodeMirrorUnreadRows(_ database: Database, accountID: AccountID) throws -> [Row] {
        try Row.fetchAll(
            database,
            sql: """
                SELECT counts.path_key, counts.mailbox_path, counts.is_inbox, counts.server_unread, counts.local_unread
                FROM node_mirror_unread_counts counts
                JOIN account_mail_sources source ON source.account_id = counts.account_id
                    AND source.kind = ? AND source.mode = ?
                    AND source.node_id = counts.node_id AND source.logical_mailbox_id = counts.logical_mailbox_id
                WHERE counts.account_id = ?
                """,
            arguments: [AccountMailSourceKind.nodeBacked.rawValue, NodeBackedMode.node.rawValue, accountID.rawValue]
        )
    }
    #endif

    #if DEBUG
    private static func requireMirrorScopeForUnreadCounts(_ database: Database, _ scope: NodeMirrorScope) throws {
        guard let row = try Row.fetchOne(
            database,
            sql: "SELECT kind, mode, node_id, logical_mailbox_id FROM account_mail_sources WHERE account_id = ?",
            arguments: [scope.accountID.rawValue]
        ),
            (row["kind"] as String) == AccountMailSourceKind.nodeBacked.rawValue,
            (row["mode"] as String?) == NodeBackedMode.node.rawValue,
            (row["node_id"] as String?) == scope.nodeID,
            (row["logical_mailbox_id"] as String?) == scope.logicalMailboxID
        else { throw NodeMailModeStoreError.mirrorScopeChanged }
    }
    #endif
}

extension SQLiteMailStore {
    static func localFolderUnreadCounts(_ database: Database, accountID: AccountID) throws -> [String: Int] {
        let hasAnyMembership = try Bool.fetchOne(database, sql: "SELECT EXISTS(SELECT 1 FROM mailbox_messages LIMIT 1)") ?? false
        let rows: [Row]
        if hasAnyMembership {
            rows = try Row.fetchAll(
                database,
                sql: """
                SELECT \(FolderUnread.folderKeySQL("mm.mailbox_path")) AS path,
                    COUNT(DISTINCT CASE
                        WHEN \(FolderUnread.condition(path: "mm.mailbox_path"))
                        THEN m.id
                    END) AS unread
                FROM mailbox_messages mm
                JOIN messages m ON m.id = mm.message_id AND m.account_id = mm.account_id
                WHERE mm.account_id = ?
                GROUP BY 1
                """,
                arguments: [accountID.rawValue]
            )
        } else {
            rows = try Row.fetchAll(
                database,
                sql: """
                SELECT \(FolderUnread.folderKeySQL("m.mailbox_path")) AS path,
                    COUNT(CASE
                        WHEN \(FolderUnread.condition(path: "m.mailbox_path"))
                        THEN 1
                    END) AS unread
                FROM messages m
                LEFT JOIN threads t ON t.id = m.thread_id
                WHERE COALESCE(m.account_id, t.account_id) = ?
                GROUP BY 1
                """,
                arguments: [accountID.rawValue]
            )
        }
        return Dictionary(
            rows.map { row -> (String, Int) in (row["path"], row["unread"]) },
            uniquingKeysWith: +
        )
    }
}

extension FolderUnread {
    /// Moved here from FolderUnread.swift by P5-r3: its only caller is `localFolderUnreadCounts` above, reached from the
    /// DEBUG seeding writers `saveNodeMirrorUnreadCounts`/`clearNodeMirrorUnreadCounts` (release reads unread counts
    /// through the core's `FolderUnreadCounts`, which has this rule-hold clause).
    /// The SQL twin of `countsTowardUnread` over `messages m` and the row's folder `path`.
    static func condition(path: String) -> String {
        let actions = inboxHoldingRuleActions.map { "'\($0.rawValue)'" }.joined(separator: ", ")
        return """
            m.is_seen = 0 AND m.is_deleted = 0\(SQLiteMailStore.nodeBulkHiddenExclusion)
                AND NOT (
                    \(path) = 'INBOX' COLLATE NOCASE
                    AND EXISTS (
                        SELECT 1 FROM mail_rule_message_actions ra
                        WHERE ra.message_id = m.id AND ra.action IN (\(actions)) AND ra.released_at IS NULL
                    )
                )
            """
    }
}
#endif
