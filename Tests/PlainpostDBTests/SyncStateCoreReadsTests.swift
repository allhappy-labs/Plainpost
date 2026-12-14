import Foundation
import SQLite3
import XCTest
@testable import PlainpostCore
@testable import PlainpostDB
@testable import PlainpostOperations
import PlainpostTestSupport

/// The store's sync-state reads through its core (P5-r5) answer what the Swift SQL answered over the same rows: every
/// `store` case of `query-fixture-sync-state-expected.json` (written by the Swift store before the switch), on a
/// split store whose core file holds `query-fixture-sync-state-seed.sql` and whose app DB holds the accounts. The
/// rows themselves are checked against the Go core in `query_sync_state_test.go`.
final class SyncStateCoreReadsTests: XCTestCase {
    private static let testdata = URL(fileURLWithPath: #filePath)
        .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        .appendingPathComponent("Services/PlainpostGo/core/store/sqlite/testdata").path

    func testStoreAnswersMatchTheSwiftCapture() throws {
        let url = SQLiteTestFiles.databaseURL("sync-state-reads")
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let path = url.path
        let store = try SQLiteMailStore(path: path)
        try store.migrate()
        try Self.execute(path: TestCoreStore.path(forDatabaseAt: path), file: "query-fixture-sync-state-seed.sql")
        // The accounts are the core registry's (CR-6; the app DB has none since v117, CR-10): the fixture's app-DB
        // accounts (`query-fixture-sync-state-app.sql`, the capture's) as registry rows.
        CoreAttachSeedingForTesting.isOn = true
        let seeding = try SQLiteMailStore(path: path)
        for letter in ["a", "b", "c", "d", "e", "f"] {
            try seeding.seedRegistryAccount(Account(
                id: AccountID("acc-\(letter)"), displayName: letter.uppercased(), email: EmailAddress("\(letter)@example.com"),
                username: letter, sentMailbox: "Sent", imapHost: "imap.example.com", imapPort: 993,
                smtpHost: "smtp.example.com", smtpPort: 587))
        }
        CoreAttachSeedingForTesting.isOn = false

        let data = try Data(contentsOf: URL(fileURLWithPath: "\(Self.testdata)/query-fixture-sync-state-expected.json"))
        let fixture = try XCTUnwrap(try JSONSerialization.jsonObject(with: data) as? [String: Any])
        let cases = try XCTUnwrap(fixture["cases"] as? [[String: Any]]).filter { $0["kind"] as? String == "store" }
        XCTAssertGreaterThan(cases.count, 70)
        var ops: Set<String> = []
        for entry in cases {
            let name = entry["name"] as! String
            let op = entry["op"] as! String
            ops.insert(op)
            let id = (entry["accountID"] as? String).map { AccountID($0) }
            var got: Any
            do {
                got = try Self.answer(store, op: op, accountID: id, now: entry["now"] as? Double)
            } catch {
                got = ["error": String(describing: error)]
            }
            let expected: Any = entry["result"] ?? ["error": entry["error"] as Any]
            XCTAssertEqual(try Self.canonical(got), try Self.canonical(expected), name)
        }
        XCTAssertEqual(ops.count, 13, "\(ops.sorted())")
    }

    private static func answer(_ store: SQLiteMailStore, op: String, accountID: AccountID?, now: Double?) throws -> Any {
        let source = CoreSyncStateFixtureJSON.self
        switch op {
        case "mailSources": return try store.mailSources().map(source.source)
        case "directSyncAccounts": return store.directSyncAccounts.map(\.id.rawValue)
        case "everyAccountFinishedFirstSync": return try store.everyAccountFinishedFirstSync()
        case "accountSyncProgress":
            return try store.accountSyncProgress(now: Date(timeIntervalSince1970: now!)).map(source.progress)
        case "lastSuccessfulMailboxSyncAt":
            return source.optional(try store.lastSuccessfulMailboxSyncAt(accountID: accountID)?.timeIntervalSince1970)
        default: break
        }
        let id = accountID!
        switch op {
        case "syncPreferences": return source.preferences(try store.syncPreferences(accountID: id))
        case "mailboxSyncPreferences":
            return try store.mailboxSyncPreferences(accountID: id).map {
                ["accountID": $0.accountID.rawValue, "mailboxPath": $0.mailboxPath, "mode": $0.mode.rawValue]
            }
        case "mailboxSyncStatuses": return try store.mailboxSyncStatuses(accountID: id).map(source.status)
        case "mailSource": return source.source(try store.mailSource(accountID: id))
        case "explicitMailSource": return source.optional(try store.explicitMailSource(accountID: id).map(source.source))
        case "requireDirectMailSource":
            try store.requireDirectMailSource(accountID: id)
            return "ok"
        case "requireDirectSyncSource":
            try store.requireDirectSyncSource(accountID: id)
            return "ok"
        case "runsDirectSync": return store.runsDirectSync(accountID: id)
        default: throw CocoaError(.featureUnsupported, userInfo: [NSDebugDescriptionErrorKey: op])
        }
    }

    private static func canonical(_ value: Any) throws -> String {
        let data = try JSONSerialization.data(withJSONObject: ["v": value], options: [.sortedKeys, .fragmentsAllowed])
        return String(decoding: data, as: UTF8.self)
    }

    private static func execute(path: String, file: String) throws {
        let sql = try String(contentsOfFile: "\(testdata)/\(file)", encoding: .utf8)
        var handle: OpaquePointer?
        guard sqlite3_open_v2(path, &handle, SQLITE_OPEN_READWRITE, nil) == SQLITE_OK, let db = handle else {
            throw NSError(domain: "sqlite", code: 1, userInfo: [NSLocalizedDescriptionKey: "open \(path)"])
        }
        defer { sqlite3_close(db) }
        var message: UnsafeMutablePointer<CChar>?
        guard sqlite3_exec(db, sql, nil, nil, &message) == SQLITE_OK else {
            let text = message.map { String(cString: $0) } ?? "unknown"
            sqlite3_free(message)
            throw NSError(domain: "sqlite", code: 2, userInfo: [NSLocalizedDescriptionKey: "\(file): \(text)"])
        }
    }
}

/// The fixture's spelling of the store's answers (as `CoreSyncStateQueryFixtureTests` wrote them).
enum CoreSyncStateFixtureJSON {
    static func optional(_ value: Any?) -> Any { value ?? NSNull() }

    static func source(_ source: AccountMailSource) -> [String: Any] {
        [
            "accountID": source.accountID.rawValue, "kind": source.kind.rawValue,
            "mode": optional(source.mode?.rawValue), "nodeID": optional(source.nodeID),
            "logicalMailboxID": optional(source.logicalMailboxID), "providerIdentity": optional(source.providerIdentity),
            "generation": source.generation,
        ]
    }

    static func preferences(_ preferences: MailSyncPreferences) -> [String: Any] {
        [
            "accountID": preferences.accountID.rawValue, "downloadCompleteHistory": preferences.downloadCompleteHistory,
            "recentMessageLimit": preferences.recentMessageLimit,
            "realTimeMonitoringEnabled": preferences.realTimeMonitoringEnabled,
        ]
    }

    static func status(_ status: MailboxSyncStatus) -> [String: Any] {
        [
            "accountID": status.accountID.rawValue, "mailboxPath": status.mailboxPath, "phase": status.phase.rawValue,
            "downloaded": status.downloaded, "estimatedTotal": optional(status.estimatedTotal),
            "complete": status.complete, "lastError": optional(status.lastError),
            "updatedAt": status.updatedAt.timeIntervalSince1970,
        ]
    }

    static func progress(_ progress: AccountSyncProgress) -> [String: Any] {
        [
            "accountID": progress.accountID.rawValue, "completed": optional(progress.completed),
            "total": optional(progress.total), "isFirstSync": progress.isFirstSync,
        ]
    }
}
