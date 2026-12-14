import Foundation
import GRDB
import XCTest
import PlainpostCore
import PlainpostTestSupport
@testable import PlainpostDB

/// `messages.list_unsubscribe_json` (v88) and `unsubscribed_senders`.
final class SQLiteMailStoreListUnsubscribeTests: XCTestCase {
    private let account = AccountID("acct")
    private let header = ListUnsubscribe.parse(
        listUnsubscribe: "<https://lists.example.com/u?id=42>, <mailto:leave@lists.example.com>",
        listUnsubscribePost: "List-Unsubscribe=One-Click"
    )

    func testHeadersRoundTripOnAStoredMessage() throws {
        let store = try makeStore()
        try commit(store, "m1", uid: 1, listUnsubscribe: header)

        XCTAssertNotNil(header)
        XCTAssertEqual(try store.messageSummary(id: MessageID("m1"))?.listUnsubscribe, header)
        XCTAssertEqual(try store.messageSummaries(threadID: ThreadID("t1")).first?.listUnsubscribe, header)
        XCTAssertEqual(try store.messageSummaries(ids: [MessageID("m1")]).first?.listUnsubscribe, header)
    }

    func testACopyWithoutTheHeaderKeepsTheStoredOne() throws {
        let store = try makeStore()
        try commit(store, "m1", uid: 1, listUnsubscribe: header)
        try commit(store, "m1", uid: 2, listUnsubscribe: nil)

        XCTAssertEqual(try store.messageSummary(id: MessageID("m1"))?.listUnsubscribe, header)
    }

    func testCachedMessageStoresTheHeaders() throws {
        let store = try makeStore()
        try store.cacheMessage(message("m2", listUnsubscribe: header))

        XCTAssertEqual(try store.messageSummary(id: MessageID("m2"))?.listUnsubscribe, header)
    }

    func testMessageWithoutTheHeaderHasNone() throws {
        let store = try makeStore()
        try commit(store, "m3", uid: 1, listUnsubscribe: nil)

        XCTAssertNil(try store.messageSummary(id: MessageID("m3"))?.listUnsubscribe)
    }

    func testUnsubscribedSendersRoundTrip() throws {
        let store = try makeStore()
        XCTAssertFalse(try store.isUnsubscribed(address: "news@lists.example.com"))

        try store.markUnsubscribed(address: " News@Lists.Example.com ", method: "oneClick", at: Date(timeIntervalSince1970: 10))
        try store.markUnsubscribed(address: "news@lists.example.com", method: "mailto", at: Date(timeIntervalSince1970: 20))

        XCTAssertTrue(try store.isUnsubscribed(address: "news@lists.example.com"))
        XCTAssertTrue(try store.isUnsubscribed(address: "NEWS@lists.example.com"))
        XCTAssertFalse(try store.isUnsubscribed(address: "other@lists.example.com"))
        let row = try store.databasePool.read { database in
            try Row.fetchOne(database, sql: "SELECT address, unsubscribed_at, method FROM unsubscribed_senders")
        }
        XCTAssertEqual(row?["address"] as String?, "news@lists.example.com")
        XCTAssertEqual(row?["unsubscribed_at"] as Double?, 20)
        XCTAssertEqual(row?["method"] as String?, "mailto")
    }

    func testMigrationAddsTheColumnAndTableToAnOlderDatabase() throws {
        // Re-runs a pre-split migration: an unsplit store (P4-f0).
        let store = try makeStore(coreStore: .none)
        // A database from before v88.
        try store.databasePool.write { database in
            try database.execute(sql: "ALTER TABLE messages DROP COLUMN list_unsubscribe_json")
            try database.execute(sql: "DROP TABLE unsubscribed_senders")
            try database.execute(sql: "DELETE FROM grdb_migrations WHERE identifier LIKE 'v88-%'")
        }

        try store.migrate()

        try commit(store, "m1", uid: 1, listUnsubscribe: header)
        XCTAssertEqual(try store.unsplitMessage(id: MessageID("m1"))?.listUnsubscribe, header)
        try store.markUnsubscribed(address: "news@lists.example.com", method: "oneClick", at: Date())
        XCTAssertTrue(try store.isUnsubscribed(address: "news@lists.example.com"))
    }

    private func makeStore(coreStore: SQLiteMailStore.CoreStoreAttachment = .automatic) throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("plainpost-list-unsubscribe")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path, coreStore: coreStore)
        try store.migrate()
        return store
    }

    private func message(_ id: String, listUnsubscribe: ListUnsubscribe?) -> MessageSummary {
        MessageSummary(
            id: MessageID(id), threadID: ThreadID("t1"), from: EmailAddress("news@lists.example.com"),
            subject: "Weekly", preview: "p", smartCategory: .newsletter, labels: [], isSeen: false,
            mailboxPath: "INBOX", isDeleted: false, sentAt: Date(timeIntervalSince1970: 1)
        ).withListUnsubscribe(listUnsubscribe)
    }

    private func commit(_ store: SQLiteMailStore, _ id: String, uid: Int, listUnsubscribe: ListUnsubscribe?) throws {
        _ = try store.commitIncomingMessage(
            message(id, listUnsubscribe: listUnsubscribe),
            metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: account, mailboxPath: "INBOX", uidValidity: 1, uid: uid, notificationEligible: false
        )
    }
}
