import Foundation
import GRDB
import XCTest
import PlainpostTestSupport
@testable import PlainpostCore
@testable import PlainpostDB

/// A label's list: its conversations everywhere but Trash and Spam.
final class LabelListMessagesTests: XCTestCase {
    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("label-list")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.seedTestAccounts([("a", "A", "me@a.test"), ("b", "B", "me@b.test")])
        return store
    }

    private func insert(
        _ id: String, thread: String?, account: String = "a", path: String = "INBOX", at time: Double = 1, labelled: Bool = true, in store: SQLiteMailStore
    ) throws {
        try store.databasePool.write { database in
            try database.executeAppMail(sql: """
                INSERT INTO messages(id, account_id, thread_id, from_email, subject, preview, body_text, smart_category, mailbox_path, sent_at)
                VALUES (?, ?, ?, 'x@x.example', 'S', '', '', 'personal', ?, ?)
                """, arguments: [id, account, thread, path, time])
            if labelled {
                try database.execute(sql: """
                    INSERT INTO message_label_assignments(message_id, label_id, source_kind, source_id, created_at)
                    VALUES (?, 'builtin.news', 'smartInbox', '', 0)
                    """, arguments: [id])
            }
        }
    }

    private func ids(_ store: SQLiteMailStore, accounts: [String]? = nil, limit: Int = 50) throws -> [String] {
        try store.labelListMessages(labelID: "builtin.news", accountIDs: accounts?.map { AccountID($0) }, limit: limit).map(\.id.rawValue)
    }

    func testLabelListShowsDoneMailButNotTrash() throws {
        let store = try makeStore()
        try insert("inbox", thread: "t1", at: 5, in: store)
        try insert("done", thread: "t2", path: "Archive", at: 4, in: store)
        try insert("trash", thread: "t3", path: "Trash", at: 3, in: store)
        try insert("spam", thread: "t4", path: "Junk", at: 2, in: store)
        try insert("unlabelled", thread: "t5", at: 1, labelled: false, in: store)
        try insert("deleted", thread: "t6", in: store)
        try store.databasePool.write { try $0.execute(sql: "UPDATE messages SET is_deleted = 1 WHERE id = 'deleted'") }
        XCTAssertEqual(try ids(store), ["inbox", "done"])
    }

    func testMembershipsDecideTheFolderWhenThereAreAny() throws {
        let store = try makeStore()
        try insert("in-trash", thread: "t1", path: "INBOX", in: store)
        try store.databasePool.write { database in
            try database.execute(sql: """
                INSERT INTO mailbox_messages(account_id, mailbox_path, uid_validity, uid, message_id)
                VALUES ('a', 'Trash', 1, 1, 'in-trash')
                """)
        }
        XCTAssertEqual(try ids(store), [])
    }

    func testOneRowPerConversationNewestLabelled() throws {
        let store = try makeStore()
        try insert("old", thread: "t1", at: 1, in: store)
        try insert("new", thread: "t1", at: 2, in: store)
        try insert("newest-unlabelled", thread: "t1", at: 3, labelled: false, in: store)
        try insert("alone", thread: nil, at: 0.5, in: store)
        XCTAssertEqual(try ids(store), ["new", "alone"])
    }

    func testExcludedMessageIsLeftOut() throws {
        let store = try makeStore()
        try insert("m", thread: "t1", in: store)
        try store.databasePool.write { try $0.execute(sql: "INSERT INTO message_label_exclusions(message_id, label_id, created_at) VALUES ('m', 'builtin.news', 0)") }
        XCTAssertEqual(try ids(store), [])
    }

    func testScopesToTheAccount() throws {
        let store = try makeStore()
        try insert("mine", thread: "t1", account: "a", in: store)
        try insert("other", thread: "t1", account: "b", in: store)
        XCTAssertEqual(try ids(store, accounts: ["a"]), ["mine"])
        XCTAssertEqual(Set(try ids(store)), ["mine", "other"], "the same thread id in two accounts is two conversations")
        XCTAssertEqual(try ids(store, accounts: []), [])
    }

    func testLabelListPagesBeyondFirstPage() throws {
        let store = try makeStore()
        for index in 0..<250 { try insert("m\(index)", thread: "t\(index)", at: Double(index), in: store) }
        XCTAssertEqual(try ids(store, limit: 200).count, 200)
        XCTAssertEqual(try ids(store, limit: 400).count, 250)
        XCTAssertEqual(try ids(store, limit: 200).first, "m249")
    }
}
