import XCTest
import GRDB
import PlainpostCore
import PlainpostTestSupport
@testable import PlainpostDB

/// The Muted view's query: messages whose Message-ID, In-Reply-To or References carry a muted
/// root, one row per conversation, newest first.
final class SQLiteMailStoreThreadMessagesTests: XCTestCase {
    private let a = AccountID("a")
    private let b = AccountID("b")
    private var nextUID = 0

    func testRootRepliesAndReferencesMatchOneRowPerConversation() throws {
        let store = try makeStore()
        try commit(store, "root", thread: "t1", messageID: "<Root@x>", at: 1)
        try commit(store, "reply", thread: "t1", messageID: "<r2@x>", inReplyTo: "<root@x>", at: 2)
        try commit(store, "later", thread: "t1", messageID: "<r3@x>", references: ["<other@x>", "<ROOT@x>"], at: 3)
        try commit(store, "unrelated", thread: "t2", messageID: "<u@x>", references: ["<else@x>"], at: 9)
        // Dropped References, only an In-Reply-To of a thread message, and no thread id.
        try commit(store, "orphan", thread: nil, messageID: "<o@x>", inReplyTo: "root@x", at: 4)

        XCTAssertEqual(try ids(store, ["root@x"], [a]), ["orphan", "later"])
    }

    /// References is JSON, which stores "/" as "\/": a root with a slash is still found.
    func testRootWithSlashInReferencesOnly() throws {
        let store = try makeStore()
        try commit(store, "slash", thread: "t1", messageID: "<s@x>", references: ["<ab/cd+e@x.example>"], at: 1)
        try commit(store, "reply-to", thread: "t2", messageID: "<s2@x>", inReplyTo: "<ab/cd+e@x.example>", at: 2)
        XCTAssertEqual(try ids(store, ["ab/cd+e@x.example"], [a]), ["reply-to", "slash"])
    }

    /// A Message-ID with several bracket pairs: MailRule.normalizedMessageID strips every pair,
    /// so the Mute rule wrote "root@x.com" and the view must find the message.
    func testNestedBracketPairsAreAllStripped() throws {
        let store = try makeStore()
        try commit(store, "nested", thread: "t1", messageID: "<<Root@X.com>>", at: 1)
        try commit(store, "nested-reply", thread: "t2", messageID: "<n2@x>", inReplyTo: "<<Root@X.com>>", at: 2)
        try commit(store, "nested-ref", thread: "t3", messageID: "<n3@x>", references: ["<< root@x.com >>"], at: 3)
        XCTAssertEqual(MailRule.normalizedMessageID("<<Root@X.com>>"), "root@x.com")
        XCTAssertEqual(try ids(store, [MailRule.normalizedMessageID("<<Root@X.com>>")], [a]), ["nested-ref", "nested-reply", "nested"])
    }

    /// The SQL normalizes as MailRule.normalizedMessageID does: whitespace, every bracket pair, case.
    func testNormalizationMatchesTheRulesOwn() throws {
        let store = try makeStore()
        try commit(store, "spaced", thread: "t1", messageID: " <Root@X> ", at: 1)
        try commit(store, "bare", thread: "t2", messageID: "ROOT@x", at: 2)
        try commit(store, "inner", thread: "t3", messageID: "< root@x >", at: 3)
        try commit(store, "unmatched", thread: "t4", messageID: "<root@x", at: 4)
        try commit(store, "double", thread: "t5", messageID: "<<root@x>>", at: 5)
        for id in ["spaced", "bare", "inner", "unmatched", "double"] {
            let normalized = MailRule.normalizedMessageID(
                ["spaced": " <Root@X> ", "bare": "ROOT@x", "inner": "< root@x >", "unmatched": "<root@x", "double": "<<root@x>>"][id]!)
            XCTAssertEqual(normalized == "root@x", try ids(store, ["root@x"], [a]).contains(id), id)
        }
    }

    func testAccountsAndDeletedMessagesAreFiltered() throws {
        let store = try makeStore()
        try commit(store, "in-a", thread: "t1", messageID: "<m@x>", account: a, at: 1)
        try commit(store, "in-b", thread: "t2", messageID: "<m@x>", account: b, at: 2)
        try commit(store, "gone", thread: "t3", messageID: "<m@x>", account: a, at: 3, deleted: true)

        XCTAssertEqual(try ids(store, ["m@x"], [a]), ["in-a"])
        XCTAssertEqual(try ids(store, ["m@x"], [a, b]), ["in-b", "in-a"])
        XCTAssertEqual(try ids(store, [], [a]), [])
        XCTAssertEqual(try ids(store, ["m@x"], []), [])
    }

    func testLimitCountsConversations() throws {
        let store = try makeStore()
        for index in 0..<3 {
            try commit(store, "a\(index)", thread: "a", messageID: "<a\(index)@x>", references: ["<root@x>"], at: Double(index))
        }
        try commit(store, "b", thread: "b", messageID: "<b@x>", references: ["<root@x>"], at: 10)
        XCTAssertEqual(try store.messagesInThreads(rootMessageIDs: ["root@x"], accountIDs: [a], limit: 2).map(\.id.rawValue), ["b", "a2"])
    }

    private func ids(_ store: SQLiteMailStore, _ roots: [String], _ accounts: [AccountID]) throws -> [String] {
        try store.messagesInThreads(rootMessageIDs: roots, accountIDs: accounts, limit: 50).map(\.id.rawValue)
    }

    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("plainpost-muted")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        return store
    }

    private func commit(
        _ store: SQLiteMailStore, _ id: String, thread: String?, messageID: String, inReplyTo: String? = nil,
        references: [String] = [], account: AccountID? = nil, at: Double, deleted: Bool = false
    ) throws {
        nextUID += 1
        _ = try store.commitIncomingMessage(
            MessageSummary(id: MessageID(id), threadID: thread.map { ThreadID($0) },
                           from: EmailAddress("x@example.com"), subject: "s", preview: "p",
                           smartCategory: .personal, labels: [], isSeen: true, mailboxPath: "INBOX",
                           isDeleted: deleted, body: "b", sentAt: Date(timeIntervalSince1970: at),
                           rfcMessageID: messageID, inReplyTo: inReplyTo, references: references),
            metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: account ?? a, mailboxPath: "INBOX", uidValidity: 1, uid: nextUID, notificationEligible: false
        )
    }
}
