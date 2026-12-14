import CryptoKit
import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostOperations
import PlainpostTestSupport
import SQLite3

/// A legacy `account_sync_readiness` row, as the Swift inbox-sync job left it before P4-g. Nothing
/// in the apps reads the table any more (R4 m5); the tests that still seed it keep their fixtures.
func seedSyncReadiness(
    store: SQLiteMailStore,
    databaseURL: URL,
    accountID: AccountID,
    state: String = "ready"
) throws {
    let preferences = try store.syncPreferences(accountID: accountID)
    let selectedModes = MailboxSyncSelection.effectiveModes(
        availableMailboxes: try store.mailboxes(limit: 10_000, accountID: accountID),
        preferences: try store.mailboxSyncPreferences(accountID: accountID)
    )
    .filter { $0.value != .off }
    .sorted { $0.key < $1.key }
    var data = Data()
    let values = [
        "sync-scope-v1",
        String(preferences.recentMessageLimit),
        preferences.downloadCompleteHistory ? "complete" : "recent",
    ] + selectedModes.flatMap { [$0.key, $0.value.rawValue] }
    for value in values {
        let bytes = Data(value.utf8)
        var length = UInt64(bytes.count).bigEndian
        withUnsafeBytes(of: &length) { data.append(contentsOf: $0) }
        data.append(bytes)
    }
    let fingerprint = SHA256.hash(data: data).map { String(format: "%02x", $0) }.joined()
    try executeReadinessSQL(
        """
        INSERT INTO account_sync_readiness (account_id, state, sync_job_id, scope_fingerprint, updated_at)
        VALUES ('\(accountID.rawValue)', '\(state)', 'seeded-sync-\(UUID().uuidString)', '\(fingerprint)', \(Date().timeIntervalSince1970))
        ON CONFLICT(account_id) DO UPDATE SET
            state = excluded.state, sync_job_id = excluded.sync_job_id,
            scope_fingerprint = excluded.scope_fingerprint, updated_at = excluded.updated_at
        """,
        at: databaseURL
    )
}

private func executeReadinessSQL(_ sql: String, at url: URL) throws {
    var database: OpaquePointer?
    guard sqlite3_open(url.path, &database) == SQLITE_OK, let database else {
        throw NSError(domain: "SyncReadinessSeeding", code: 1)
    }
    defer { sqlite3_close(database) }
    sqlite3_busy_timeout(database, 5_000)
    // The moved tables live in the test store's core file (`TestCoreStore`).
    TestCoreStore.attach(database, databasePath: url.path)
    var message: UnsafeMutablePointer<CChar>?
    guard sqlite3_exec(database, sql, nil, nil, &message) == SQLITE_OK else {
        let text = message.map { String(cString: $0) } ?? "unknown"
        sqlite3_free(message)
        throw NSError(domain: "SyncReadinessSeeding", code: 2, userInfo: [NSLocalizedDescriptionKey: text])
    }
}
