import XCTest
import SQLite3
import PlainpostCore
import PlainpostTestSupport
@testable import PlainpostDB

/// The Contact pane's queries: a sender's conversations, one row each, and their messages with
/// attachments, newest first, within the given accounts.
final class ConversationsWithAddressTests: XCTestCase {
    private let a = AccountID("a")
    private let b = AccountID("b")
    private var nextUID = 0
    private var storeURL = URL(fileURLWithPath: "/dev/null")

    func testRecentConversationsAreFiveNewestOnePerConversation() throws {
        let store = try makeStore()
        // Seven conversations from Ada; t1 has two of her messages.
        try commit(store, "t1-old", thread: "t1", from: "ada@example.com", at: 1)
        try commit(store, "t1-new", thread: "t1", from: "ADA@Example.com", at: 9)
        for index in 2...6 { try commit(store, "t\(index)", thread: "t\(index)", from: "ada@example.com", at: Double(index)) }
        try commit(store, "lone", thread: nil, from: "ada@example.com", at: 7)
        // Someone else, a deleted message, and another account's mail.
        try commit(store, "other", thread: "t1", from: "bob@example.com", at: 20)
        try commit(store, "gone", thread: "t8", from: "ada@example.com", at: 30, deleted: true)
        try commit(store, "in-b", thread: "t9", from: "ada@example.com", account: b, at: 40)

        // A conversation's row is its newest live message, whoever wrote it: Bob's reply in t1.
        let rows = try store.conversationsWith(address: " Ada <Ada@Example.com> ", accountIDs: [a], limit: 5)
        XCTAssertEqual(rows.map(\.id.rawValue), ["other", "lone", "t6", "t5", "t4"])
        XCTAssertEqual(try store.conversationsWith(address: "ada@example.com", accountIDs: [a, b], limit: 2).map(\.id.rawValue),
                       ["in-b", "other"])
        XCTAssertEqual(try store.conversationsWith(address: "ada@example.com", accountIDs: [], limit: 5), [])
        XCTAssertEqual(try store.conversationsWith(address: " ", accountIDs: [a], limit: 5), [])
    }

    /// "Your last 5 conversations with them" includes threads where only the user wrote to
    /// them (To or Cc, exactly), ranked by each conversation's newest message.
    func testConversationsTheUserWroteToThemCountAndRankByNewestMessage() throws {
        let store = try makeStore()
        // Ada wrote t1 long ago; a colleague's later reply makes it the newest conversation.
        try commit(store, "t1-ada", thread: "t1", from: "ada@example.com", at: 1)
        try commit(store, "t1-reply", thread: "t1", from: "carol@example.com", at: 50)
        // The user wrote to Ada (To), and Cc'd her on a lone message.
        try commit(store, "t2-me", thread: "t2", from: "Me@Example.com", to: ["bob@example.com", "ADA@example.com"], at: 20)
        try commit(store, "lone-me", thread: nil, from: "me@example.com", cc: ["ada@example.com"], at: 30)
        // Not her: a near miss, someone else writing to her, and the user writing to others.
        try commit(store, "t3-me", thread: "t3", from: "me@example.com", to: ["notada@example.com", "ada@example.com.au"], at: 40)
        try commit(store, "t4-bob", thread: "t4", from: "bob@example.com", to: ["ada@example.com"], at: 45)

        let rows = try store.conversationsWith(address: "ada@example.com", ownAddresses: ["me@example.com"], accountIDs: [a], limit: 5)
        XCTAssertEqual(rows.map(\.id.rawValue), ["t1-reply", "lone-me", "t2-me"])
        // Without the user's addresses only her own conversations count.
        XCTAssertEqual(try store.conversationsWith(address: "ada@example.com", accountIDs: [a], limit: 5).map(\.id.rawValue),
                       ["t1-reply"])
    }

    func testRecentAttachmentMessagesNewestFirstWithAttachmentsOnly() throws {
        let store = try makeStore()
        try commit(store, "plain", thread: "t1", from: "ada@example.com", at: 5)
        try commit(store, "old", thread: "t2", from: "ada@example.com", at: 1, attachments: ["a.pdf"])
        try commit(store, "new", thread: "t3", from: "Ada@example.com", at: 3, attachments: ["b.png", "c.txt"])
        try commit(store, "bob", thread: "t4", from: "bob@example.com", at: 4, attachments: ["d.pdf"])
        try commit(store, "in-b", thread: "t5", from: "ada@example.com", account: b, at: 6, attachments: ["e.pdf"])

        XCTAssertEqual(try store.recentAttachmentMessages(from: "ada@example.com", accountIDs: [a], limit: 6).map(\.id.rawValue),
                       ["new", "old"])
        XCTAssertEqual(try store.recentAttachmentMessages(from: "ada@example.com", accountIDs: [a, b], limit: 1).map(\.id.rawValue),
                       ["in-b"])
    }

    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("plainpost-contact")
        storeURL = url
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        return store
    }

    private func commit(
        _ store: SQLiteMailStore, _ id: String, thread: String?, from: String, to: [String] = [], cc: [String] = [],
        account: AccountID? = nil, at: Double, deleted: Bool = false, attachments: [String] = []
    ) throws {
        nextUID += 1
        let payloads = attachments.enumerated().map { index, name in
            IncomingMessageAttachmentPayload(partPath: "\(index + 2)", filename: name, mimeType: "application/octet-stream",
                                             data: Data(name.utf8))
        }
        _ = try store.commitIncomingMessage(
            MessageSummary(id: MessageID(id), threadID: thread.map { ThreadID($0) },
                           from: EmailAddress(from), subject: "s \(id)", preview: "p",
                           smartCategory: .personal, labels: [], isSeen: true, mailboxPath: "INBOX",
                           isDeleted: deleted, body: "b", sentAt: Date(timeIntervalSince1970: at),
                           rfcMessageID: "<\(id)@x>", to: to.map { EmailAddress($0) }, cc: cc.map { EmailAddress($0) }),
            metadata: IncomingMessageSearchMetadata(
                to: to.map { EmailAddress($0) }, cc: cc.map { EmailAddress($0) }, bcc: [],
                attachments: payloads.map { .init(filename: $0.filename, mimeType: $0.mimeType) },
                messageIdentifiers: []
            ),
            attachments: payloads,
            accountID: account ?? a, mailboxPath: "INBOX", uidValidity: 1, uid: nextUID, notificationEligible: false
        )
    }
}
