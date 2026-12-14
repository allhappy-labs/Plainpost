import CryptoKit
import Foundation
import GRDB
import PlainpostCore

/// The one-line summary shown under a conversation's subject: one row per conversation, for the
/// message set it was written from. Local only. v117 recreated the table empty without v101's key to `accounts`
/// (CR-10): an account's summaries go with `AccountJanitor`.
extension SQLiteMailStore {
    package func migrateThreadSummaries() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v101-thread-summaries", foreignKeyChecks: .immediate) { database in
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS thread_summaries (
                    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
                    thread_key TEXT NOT NULL,
                    version TEXT NOT NULL,
                    text TEXT NOT NULL,
                    provider_id TEXT NOT NULL,
                    model_id TEXT NOT NULL,
                    created_at REAL NOT NULL,
                    PRIMARY KEY (account_id, thread_key)
                );
                """)
        }
        try migrator.migrate(databasePool)
    }

    /// The SHA-256 of the sorted IDs a summary may read (`promptConversation`): a new or removed
    /// message, or one going to Trash or Spam, makes a new version. `threadKey` is `MailThreading.listGroupKey`.
    public func threadVersion(accountID: AccountID, threadKey: String) throws -> String {
        let ids = try promptConversation(threadKey: threadKey, accountID: accountID).map(\.id.rawValue).sorted()
        return SHA256.hash(data: Data(ids.joined(separator: "\n").utf8)).map { String(format: "%02x", $0) }.joined()
    }

    public func threadSummary(accountID: AccountID, threadKey: String, version: String) throws -> String? {
        try databasePool.read { database in
            try String.fetchOne(
                database,
                sql: "SELECT text FROM thread_summaries WHERE account_id = ? AND thread_key = ? AND version = ?",
                arguments: [accountID.rawValue, threadKey, version]
            )
        }
    }

    /// Replaces the conversation's summary: only the newest version is kept.
    public func saveThreadSummary(
        accountID: AccountID, threadKey: String, version: String, text: String, providerID: String, modelID: String, now: Date
    ) throws {
        try databasePool.write { database in
            try database.execute(
                sql: """
                    INSERT OR REPLACE INTO thread_summaries(account_id, thread_key, version, text, provider_id, model_id, created_at)
                    VALUES (?, ?, ?, ?, ?, ?, ?)
                    """,
                arguments: [accountID.rawValue, threadKey, version, text, providerID, modelID, now.timeIntervalSince1970]
            )
        }
    }
}
