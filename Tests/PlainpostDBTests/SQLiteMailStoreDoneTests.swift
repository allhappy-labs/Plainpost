import XCTest
import SQLite3
import PlainpostCore
import PlainpostTestSupport
@testable import PlainpostDB

/// The Done view's query: a conversation is Done when a message has a copy in the account's
/// archive, none in its Inbox, Junk or Trash, and its thread isn't the user's sent mail alone.
final class SQLiteMailStoreDoneTests: XCTestCase {
    private let imap = AccountID("imap")
    private let gmail = AccountID("gmail")

    private var imapPaths: DoneMailboxPaths {
        DoneMailboxPaths(accountID: imap, archive: "Archive", excluded: ["INBOX", "Junk", "Trash"], sent: "Sent")
    }

    private var gmailPaths: DoneMailboxPaths {
        DoneMailboxPaths(
            accountID: gmail, archive: "[Gmail]/All Mail",
            excluded: ["INBOX", "[Gmail]/Spam", "[Gmail]/Trash"], sent: "[Gmail]/Sent Mail"
        )
    }

    func testIMAPArchiveFolderMessagesAreDone() throws {
        let store = try makeStore()
        try commit(store, "archived", thread: "t1", paths: ["Archive"], account: imap, at: 1)
        try commit(store, "inbox", thread: "t2", paths: ["INBOX"], account: imap, at: 2)
        try commit(store, "folder", thread: "t3", paths: ["Receipts"], account: imap, at: 3)

        XCTAssertEqual(try ids(store, [imapPaths]), ["archived"])
    }

    func testGmailAllMailMinusInboxIsDone() throws {
        let store = try makeStore()
        try commit(store, "in-inbox", thread: "t1", paths: ["INBOX", "[Gmail]/All Mail"], account: gmail, at: 1)
        try commit(store, "archived", thread: "t2", paths: ["[Gmail]/All Mail"], account: gmail, at: 2)

        XCTAssertEqual(try ids(store, [gmailPaths]), ["archived"])
    }

    func testSpamAndTrashCopiesAreExcluded() throws {
        let store = try makeStore()
        try commit(store, "spam", thread: "t1", paths: ["[Gmail]/All Mail", "[Gmail]/Spam"], account: gmail, at: 1)
        try commit(store, "trash", thread: "t2", paths: ["[Gmail]/All Mail", "[Gmail]/Trash"], account: gmail, at: 2)
        try commit(store, "done", thread: "t3", paths: ["[Gmail]/All Mail"], account: gmail, at: 3)
        try commit(store, "deleted", thread: "t4", paths: ["[Gmail]/All Mail"], account: gmail, at: 4, deleted: true)

        XCTAssertEqual(try ids(store, [gmailPaths]), ["done"])
    }

    func testSentOnlyThreadIsExcluded() throws {
        let store = try makeStore()
        // Gmail files the user's own mail in All Mail as well as Sent Mail.
        try commit(store, "sent-1", thread: "mine", paths: ["[Gmail]/Sent Mail", "[Gmail]/All Mail"], account: gmail, at: 1)
        try commit(store, "sent-2", thread: "mine", paths: ["[Gmail]/All Mail", "[Gmail]/Sent Mail"], account: gmail, at: 2)
        try commit(store, "sent-alone", thread: nil, paths: ["[Gmail]/Sent Mail", "[Gmail]/All Mail"], account: gmail, at: 3)
        try commit(store, "imap-sent", thread: "imap-mine", paths: ["Sent"], account: imap, at: 4)

        XCTAssertEqual(try ids(store, [gmailPaths, imapPaths]), [])
    }

    func testThreadWithAReplyIsIncluded() throws {
        let store = try makeStore()
        try commit(store, "received", thread: "talk", paths: ["[Gmail]/All Mail"], account: gmail, at: 1)
        try commit(store, "reply", thread: "talk", paths: ["[Gmail]/Sent Mail", "[Gmail]/All Mail"], account: gmail, at: 2)
        try commit(store, "older", thread: "other", paths: ["[Gmail]/All Mail"], account: gmail, at: 0)

        // One row per conversation: its newest Done message.
        XCTAssertEqual(try ids(store, [gmailPaths]), ["reply", "older"])
    }

    /// A conversation is in the Inbox or Done, never both: one message still in the Inbox,
    /// Spam or Trash keeps every archived message of its thread out of Done.
    func testThreadWithAMessageStillInInboxIsNotDone() throws {
        let store = try makeStore()
        try commit(store, "old", thread: "talk", paths: ["[Gmail]/All Mail"], account: gmail, at: 1)
        try commit(store, "new", thread: "talk", paths: ["INBOX", "[Gmail]/All Mail"], account: gmail, at: 2)
        try commit(store, "spam-old", thread: "junk", paths: ["[Gmail]/All Mail"], account: gmail, at: 3)
        try commit(store, "spam-new", thread: "junk", paths: ["[Gmail]/Spam"], account: gmail, at: 4)
        // A deleted message's Inbox copy doesn't count.
        try commit(store, "kept", thread: "gone", paths: ["[Gmail]/All Mail"], account: gmail, at: 5)
        try commit(store, "deleted", thread: "gone", paths: ["INBOX"], account: gmail, at: 6, deleted: true)

        XCTAssertEqual(try ids(store, [gmailPaths]), ["kept"])
    }

    /// A deleted received message doesn't make the user's own thread more than sent mail.
    func testDeletedMessageDoesNotRescueASentOnlyThread() throws {
        let store = try makeStore()
        try commit(store, "mine", thread: "t", paths: ["[Gmail]/Sent Mail", "[Gmail]/All Mail"], account: gmail, at: 1)
        try commit(store, "gone", thread: "t", paths: ["[Gmail]/All Mail"], account: gmail, at: 0, deleted: true)

        XCTAssertEqual(try ids(store, [gmailPaths]), [])
    }

    func testAccountScopeFiltersToThatAccount() throws {
        let store = try makeStore()
        try commit(store, "imap-done", thread: "t1", paths: ["Archive"], account: imap, at: 1)
        try commit(store, "gmail-done", thread: "t2", paths: ["[Gmail]/All Mail"], account: gmail, at: 2)
        // An IMAP account's Archive path means nothing for the Gmail account.
        try commit(store, "gmail-archive-name", thread: "t3", paths: ["Archive"], account: gmail, at: 3)

        XCTAssertEqual(try ids(store, [imapPaths, gmailPaths]), ["gmail-done", "imap-done"])
        XCTAssertEqual(try ids(store, [imapPaths]), ["imap-done"])
        XCTAssertEqual(try ids(store, [gmailPaths]), ["gmail-done"])
        XCTAssertEqual(try ids(store, []), [])
    }

    func testLimitCountsConversations() throws {
        let store = try makeStore()
        for index in 0..<4 {
            try commit(store, "a\(index)", thread: "a", paths: ["Archive"], account: imap, at: Double(index))
        }
        try commit(store, "b", thread: "b", paths: ["Archive"], account: imap, at: 10)

        XCTAssertEqual(try store.doneListMessages(paths: [imapPaths], limit: 2).map(\.id.rawValue), ["b", "a3"])
    }

    // MARK: - Helpers

    private func ids(_ store: SQLiteMailStore, _ paths: [DoneMailboxPaths]) throws -> [String] {
        try store.doneListMessages(paths: paths, limit: 50).map(\.id.rawValue)
    }

    private var nextUID = 0
    private var storeURL = URL(fileURLWithPath: "/dev/null")

    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("plainpost-done")
        storeURL = url
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        return store
    }

    /// One message with a copy in each of `paths`.
    private func commit(
        _ store: SQLiteMailStore, _ id: String, thread: String?, paths: [String], account: AccountID,
        at: Double, deleted: Bool = false
    ) throws {
        for path in paths {
            nextUID += 1
            _ = try store.commitIncomingMessage(
                MessageSummary(id: MessageID(id), threadID: thread.map { ThreadID($0) },
                               from: EmailAddress("x@example.com"), subject: "s", preview: "p",
                               smartCategory: .personal, labels: [], isSeen: true, mailboxPath: paths[0],
                               isDeleted: deleted, sentAt: Date(timeIntervalSince1970: at)),
                metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
                accountID: account, mailboxPath: path, uidValidity: 1, uid: nextUID, notificationEligible: false
            )
        }
        XCTAssertEqual(Set(try store.mailboxPaths(forMessage: MessageID(id))), Set(paths), "fixture: \(id)'s copies")
    }
}
