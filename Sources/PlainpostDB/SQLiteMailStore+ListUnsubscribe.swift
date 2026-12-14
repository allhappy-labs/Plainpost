import Foundation
import GRDB
import PlainpostCore

/// A message's `List-Unsubscribe` links (`messages.list_unsubscribe_json`) and the senders
/// the user unsubscribed from on this device (`unsubscribed_senders`), both from v88.
extension SQLiteMailStore {
    /// Records a message's `List-Unsubscribe` links. A copy that doesn't carry them (a Node
    /// that doesn't send them yet) never erases what another copy recorded.
    /// Test seeding only (DEBUG): production messages are the core's, which records the links with
    /// the message (P4-f2); release builds throw `CoreWriteBoundaryError` (P4-f3).
    static func recordListUnsubscribe(_ value: ListUnsubscribe?, messageID: MessageID, database: Database) throws {
        #if DEBUG
        guard let value else { return }
        let json = String(decoding: try JSONEncoder().encode(value), as: UTF8.self)
        try database.execute(
            sql: "UPDATE messages SET list_unsubscribe_json = ? WHERE id = ?",
            arguments: [json, messageID.rawValue]
        )
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// Remembers that the user unsubscribed from `address`, and how (`method`, such as
    /// "oneClick" or "mailto"). Unsubscribing again replaces the time and method.
    public func markUnsubscribed(address: String, method: String, at date: Date) throws {
        try databasePool.write { database in
            try database.execute(
                sql: """
                    INSERT INTO unsubscribed_senders (address, unsubscribed_at, method) VALUES (?, ?, ?)
                    ON CONFLICT(address) DO UPDATE SET
                        unsubscribed_at = excluded.unsubscribed_at, method = excluded.method
                    """,
                arguments: [Self.unsubscribedSenderKey(address), date.timeIntervalSince1970, method]
            )
        }
    }

    /// Whether the user unsubscribed from `address` on this device. Addresses compare
    /// ignoring case.
    public func isUnsubscribed(address: String) throws -> Bool {
        try databasePool.read { database in
            try Bool.fetchOne(
                database,
                sql: "SELECT EXISTS(SELECT 1 FROM unsubscribed_senders WHERE address = ?)",
                arguments: [Self.unsubscribedSenderKey(address)]
            ) ?? false
        }
    }

    /// The messages from `address` (ignoring case) in an Inbox of one of `accountIDs`, newest
    /// first, each with the account whose Inbox has it: the mail Unsubscribe's "Also mark
    /// their existing mail Done" marks Done. A Sync Node account's mirrored mail counts too.
    public func inboxMessages(
        fromAddress address: String, accountIDs: Set<AccountID>
    ) throws -> [(messageID: MessageID, accountID: AccountID)] {
        guard !Self.unsubscribedSenderKey(address).isEmpty, !accountIDs.isEmpty else { return [] }
        return try coreReads().unsubscribeCandidates(address: address, accountIDs: accountIDs)
    }

    private static func unsubscribedSenderKey(_ address: String) -> String {
        EmailAddress.normalized(address)
    }
}
