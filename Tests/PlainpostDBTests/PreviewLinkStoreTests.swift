import Foundation
import GRDB
import XCTest
import PlainpostTestSupport
@testable import PlainpostCore
@testable import PlainpostDB

/// v92 re-makes link-laden previews; a re-sync never undoes an AI category.
final class PreviewLinkStoreTests: XCTestCase {
    private func makeStore(coreStore: SQLiteMailStore.CoreStoreAttachment = .automatic) throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("preview-links")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path, coreStore: coreStore)
        try store.migrate()
        try store.seedTestAccount("a", displayName: "A", email: "me@a.test")
        return store
    }

    func testV92RenormalizesLinkPreviews() throws {
        // Runs pre-split migrations or reads the app DB's own schema: an unsplit store (P4-f0).
        let store = try makeStore(coreStore: .none)
        try store.databasePool.write { database in
            try database.executeAppMail(sql: """
                INSERT INTO messages(id, account_id, from_email, subject, preview, body_text, smart_category) VALUES
                  ('link', 'a', 'n@x.test', 'S', 'Hi https://x.test/a?utm_source=n there', 'Hi https://x.test/a?utm_source=n there', 'newsletter'),
                  ('view', 'a', 'n@x.test', 'S', 'View this email in your browser. Big sale', 'View this email in your browser. Big sale', 'newsletter'),
                  ('subject', 'a', 'n@x.test', 'See www.x.test', 'See www.x.test', '', 'unknown'),
                  ('plain', 'a', 'p@x.test', 'S', 'Lunch at noon?', 'Lunch at noon? https://maps.x.test', 'personal');
                DELETE FROM grdb_migrations WHERE identifier = 'v92-preview-links';
                """)
        }
        try store.migrate()
        let previews = try store.databasePool.read { database in
            Dictionary(uniqueKeysWithValues: try Row.fetchAll(database, sql: "SELECT id, preview FROM messages").map {
                ($0["id"] as String, $0["preview"] as String)
            })
        }
        XCTAssertEqual(previews["link"], "Hi there")
        XCTAssertEqual(previews["view"], "Big sale")
        XCTAssertEqual(previews["subject"], "See www.x.test", "no body to make it from")
        XCTAssertEqual(previews["plain"], "Lunch at noon?", "only previews holding a link are made again")
    }

    func testResyncKeepsAICategory() throws {
        let store = try makeStore()
        let message = MessageSummary(
            id: MessageID("m1"), threadID: nil, from: EmailAddress("deals@shop.test"), subject: "Your order",
            preview: "Thanks", smartCategory: .unknown
        )
        func commit() throws {
            _ = try store.commitIncomingMessage(
                message, metadata: .init(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
                accountID: AccountID("a"), mailboxPath: "INBOX", uidValidity: 1, uid: 7, notificationEligible: false
            )
        }
        try commit()
        // What the AI pass writes (`applySmartInboxWork`).
        try store.databasePool.write { database in
            try database.execute(sql: "UPDATE messages SET smart_category = 'receipt', smart_confidence = 0.95 WHERE id = 'm1'")
        }
        try commit()
        let category = try store.databasePool.read { database in
            try String.fetchOne(database, sql: "SELECT smart_category FROM messages WHERE id = 'm1'")
        }
        XCTAssertEqual(category, "receipt")
    }

    /// 20,000 link-heavy 25 KB bodies are re-made in a bounded time (debug build).
    func testV92TimingOnALargeMailbox() throws {
        // Runs pre-split migrations or reads the app DB's own schema: an unsplit store (P4-f0).
        let store = try makeStore(coreStore: .none)
        let line = "Read more https://news.example.test/a/very/long/path?utm_source=news&utm_medium=email&utm_campaign=fall&id=1234567890 and "
        let body = String(String(repeating: line, count: 200).prefix(25_000))
        let preview = String(body.prefix(500))
        try store.databasePool.write { database in
            let statement = try database.makeStatement(sql: """
                INSERT INTO messages(id, account_id, from_email, subject, preview, body_text, smart_category)
                VALUES (?, 'a', 'n@x.test', 'S', ?, ?, 'newsletter')
                """)
            for index in 0..<20_000 {
                try statement.execute(arguments: ["m\(index)", preview, body])
            }
            try database.execute(sql: "DELETE FROM grdb_migrations WHERE identifier = 'v92-preview-links'")
        }
        // Best of two: a machine busy with a full parallel run can slow one pass, not the code.
        func timedMigration() throws -> TimeInterval {
            let start = Date()
            try store.migrate()
            return Date().timeIntervalSince(start)
        }
        var elapsed = try timedMigration()
        print("v92-preview-links: 20000 rows in \(String(format: "%.2f", elapsed)) s")
        if elapsed >= 60 {
            try store.databasePool.write { database in
                try database.execute(sql: "UPDATE messages SET preview = ?", arguments: [preview])
                try database.execute(sql: "DELETE FROM grdb_migrations WHERE identifier = 'v92-preview-links'")
            }
            elapsed = min(elapsed, try timedMigration())
            print("v92-preview-links, second pass: best \(String(format: "%.2f", elapsed)) s")
        }
        XCTAssertLessThan(elapsed, 60, "debug-build budget: ~15 s alone, ~32 s under a full parallel run")
        let sample = try store.databasePool.read { try String.fetchOne($0, sql: "SELECT preview FROM messages WHERE id = 'm7'") }
        XCTAssertEqual(sample?.hasPrefix("Read more and Read more and"), true)
        XCTAssertEqual(sample?.contains("http"), false)
    }
}
