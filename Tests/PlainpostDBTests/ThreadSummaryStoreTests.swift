import Foundation
import GRDB
import XCTest
import PlainpostTestSupport
@testable import PlainpostCore
@testable import PlainpostDB

/// The one-line summary cache (v101): one row per conversation, for its current message set.
final class ThreadSummaryStoreTests: XCTestCase {
    private let account = AccountID("acc")
    private let now = Date(timeIntervalSince1970: 1_800_000_000)

    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("thread-summaries")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.seedTestAccount("acc", displayName: "Me", email: "me@x.example")
        return store
    }

    private func insert(_ id: String, thread: String?, in store: SQLiteMailStore) throws {
        try store.databasePool.write { database in
            try database.executeAppMail(sql: """
                INSERT INTO messages(id, account_id, thread_id, from_email, subject, preview, body_text, smart_category)
                VALUES (?, 'acc', ?, 'a@x.example', 'S', '', '', 'personal')
                """, arguments: [id, thread])
        }
    }

    /// The version covers what a summary may read: a sibling going to Trash or Spam is a new set.
    func testVersionFollowsWhatPromptsMayRead() throws {
        let store = try makeStore()
        try insert("m1", thread: "t1", in: store)
        let alone = try store.threadVersion(accountID: account, threadKey: "t1")
        try insert("m2", thread: "t1", in: store)
        XCTAssertNotEqual(try store.threadVersion(accountID: account, threadKey: "t1"), alone)
        try store.databasePool.write { try $0.execute(sql: "UPDATE messages SET mailbox_path = 'Trash' WHERE id = 'm2'") }
        XCTAssertEqual(try store.threadVersion(accountID: account, threadKey: "t1"), alone)
    }

    func testVersionChangesWithNewOrRemovedMessage() throws {
        let store = try makeStore()
        try insert("m1", thread: "t1", in: store)
        try insert("m2", thread: "t1", in: store)
        let two = try store.threadVersion(accountID: account, threadKey: "t1")
        XCTAssertFalse(two.isEmpty)
        XCTAssertEqual(try store.threadVersion(accountID: account, threadKey: "t1"), two, "stable")

        try insert("m3", thread: "t1", in: store)
        let three = try store.threadVersion(accountID: account, threadKey: "t1")
        XCTAssertNotEqual(three, two, "a new message")

        try store.databasePool.write { try $0.execute(sql: "UPDATE messages SET is_deleted = 1 WHERE id = 'm3'") }
        XCTAssertEqual(try store.threadVersion(accountID: account, threadKey: "t1"), two, "a removed message")
    }

    func testThreadlessMessageHasItsOwnVersion() throws {
        let store = try makeStore()
        try insert("m9", thread: nil, in: store)
        XCTAssertFalse(try store.threadVersion(accountID: account, threadKey: "message_m9").isEmpty)
        XCTAssertNotEqual(
            try store.threadVersion(accountID: account, threadKey: "message_m9"),
            try store.threadVersion(accountID: account, threadKey: "message_gone")
        )
    }

    func testSummaryReplacedOnNewVersion() throws {
        let store = try makeStore()
        try store.saveThreadSummary(accountID: account, threadKey: "t1", version: "v1", text: "First", providerID: "p", modelID: "m", now: now)
        XCTAssertEqual(try store.threadSummary(accountID: account, threadKey: "t1", version: "v1"), "First")
        XCTAssertNil(try store.threadSummary(accountID: account, threadKey: "t1", version: "v2"))

        try store.saveThreadSummary(accountID: account, threadKey: "t1", version: "v2", text: "Second", providerID: "p", modelID: "m", now: now)
        XCTAssertEqual(try store.threadSummary(accountID: account, threadKey: "t1", version: "v2"), "Second")
        XCTAssertNil(try store.threadSummary(accountID: account, threadKey: "t1", version: "v1"), "the old row is replaced")
        let rows = try store.databasePool.read { try Int.fetchOne($0, sql: "SELECT COUNT(*) FROM thread_summaries") }
        XCTAssertEqual(rows, 1)
    }

    /// CR-10: no `accounts` cascade; the janitor drops the summaries of an account the registry doesn't have.
    func testDeletingTheAccountDropsItsSummaries() async throws {
        let store = try makeStore()
        let gone = AccountID("gone")
        try store.saveThreadSummary(accountID: account, threadKey: "t1", version: "v1", text: "First", providerID: "p", modelID: "m", now: now)
        try store.saveThreadSummary(accountID: gone, threadKey: "t1", version: "v1", text: "Gone", providerID: "p", modelID: "m", now: now)
        let outcome = await AccountJanitor(store: store).run()
        XCTAssertEqual(outcome, .cleaned([gone]))
        XCTAssertNil(try store.threadSummary(accountID: gone, threadKey: "t1", version: "v1"))
        XCTAssertEqual(try store.threadSummary(accountID: account, threadKey: "t1", version: "v1"), "First")
    }
}
